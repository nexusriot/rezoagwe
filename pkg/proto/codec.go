package proto

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// A sealed frame, which is what every packet is:
//
//	byte[0]     = sealedMagic
//	byte[1..4]  = key id
//	byte[5..28] = nonce
//	byte[29..]  = XAES-256-GCM of kind || unix timestamp (big endian) || body,
//	              authenticating the five bytes before the nonce too
//
// A sealed frame starting with memberMagic also says which member sent it: the
// public key and a signature stand between the timestamp and the body. The
// signature covers the nonce, so nobody can send the message on as new.
//
// A signed frame is what nodes sent before encryption existed. It is
// authenticated, but anyone on the network can read it. One is only made or
// accepted while CodecOptions.AllowUnencrypted is set:
//
//	byte[0]      = kind
//	byte[1..8]   = nonce
//	byte[9..16]  = unix timestamp
//	byte[17..48] = HMAC-SHA256 tag over the rest
//	byte[49..]   = body
const (
	// sealedMagic is no message kind, so a first byte tells the two apart.
	sealedMagic = 0xE3
	memberMagic = 0xE4
	keyIDLen    = 4
	sealHeadLen = 1 + keyIDLen
	tsLen       = 8
	// sealedOverhead is what sealing adds to a body.
	sealedOverhead = sealHeadLen + sealNonceLen + 1 + tsLen + sealTagLen
	proofLen       = PublicKeyLen + SignatureLen

	signNonceLen  = 8
	signHeaderLen = 1 + signNonceLen + tsLen + sha256.Size

	// The domains separate these key derivations from any other use of a psk.
	sealDomain = "rezoagwe/wire/v3"
	signDomain = "rezoagwe/wire/v2"

	// DefaultCluster labels a cluster that did not pick a name.
	DefaultCluster = "rezoagwe"

	// DefaultSkew bounds how far a packet's timestamp may sit from local time.
	// It has to cover real clock drift between nodes and the time a packet
	// spends in flight, while staying short enough that the replay window is
	// small.
	DefaultSkew = 30 * time.Second

	// linkMemory is how long what a peer last sent decides what it is sent.
	// Several heartbeats, so one lost packet changes nothing, and short enough
	// that a node put back on an old version is soon talked to again.
	linkMemory = 30 * time.Second
	// maxLinks bounds the peers remembered.
	maxLinks = 4096
)

var (
	ErrShortFrame = errors.New("frame shorter than header")
	ErrBadMAC     = errors.New("authentication failed")
	ErrClockSkew  = errors.New("timestamp outside accepted skew")
	ErrReplay     = errors.New("nonce already seen")
	// ErrUnencrypted refuses a genuine frame of this cluster because it is not
	// encrypted: its sender runs a version from before encryption.
	ErrUnencrypted = errors.New("unencrypted frame refused")
	// ErrTwin drops the second form of a message sent both ways. It is not a
	// fault and nothing should count it as one.
	ErrTwin = errors.New("already received in its other form")
)

// CodecOptions configures a Codec.
type CodecOptions struct {
	PSK     string
	Cluster string
	// Accept are further keys whose frames are opened but never made, so a
	// cluster can move to a new key one node at a time.
	Accept []string
	// AllowUnencrypted also talks to nodes from before encryption, for as long
	// as it takes to upgrade them. What those are sent can be read on the
	// network, as can what is sent to a peer that has not been heard from yet.
	AllowUnencrypted bool
	// Identity signs what is sent to nodes that understand it. With AlwaysSign
	// that is everybody, which a cluster with administrators needs.
	Identity   *Identity
	AlwaysSign bool
	// Key replaces the pre-shared key by one that is not a passphrase, for the
	// packets of an invitation.
	Key []byte
}

// keyring is replaced whole when the keys change (SetKeys).
type keyring struct {
	keys []codecKey // the first is the one frames are made with
	// older are the names of those that a key change replaced.
	older map[string]bool
}

type codecKey struct {
	id   [keyIDLen]byte
	seal []byte
	sign []byte
}

func (k codecKey) name() string { return hex.EncodeToString(k.id[:]) }

// Codec seals, opens and replay-checks packets, and remembers how each peer was
// last heard so that it is answered in a form it understands. It is safe for
// concurrent use.
type Codec struct {
	keys  atomic.Pointer[keyring]
	allow bool
	self  *Identity
	// always signs for peers not known to understand it too.
	always bool
	skew   time.Duration

	// now is overridable so tests can drive clock-skew and replay-expiry paths
	// without sleeping.
	now func() time.Time

	mu sync.Mutex
	// session is this node's temporary key and lastSession the one before it;
	// sessions are those of the peers, by address. See session.go.
	session     *sessionKey
	lastSession *sessionKey
	sessions    map[string]peerSession

	seen      map[[signNonceLen]byte]seenNonce
	lastPrune time.Time
	links     map[string]link
}

type seenNonce struct {
	at     time.Time
	sealed bool
}

type link struct {
	sealed, signed time.Time
	proves         time.Time // it understands frames that name their member
	key            string    // the one it last used
	says           string    // the one it said is its newest
}

// NewCodec is a Codec with one key that only speaks encrypted frames.
func NewCodec(psk, cluster string) *Codec {
	return NewCodecWith(CodecOptions{PSK: psk, Cluster: cluster})
}

func NewCodecWith(o CodecOptions) *Codec {
	c := &Codec{
		allow:  o.AllowUnencrypted,
		self:   o.Identity,
		always: o.Identity != nil && o.AlwaysSign,
		skew:   DefaultSkew,
		now:    time.Now,
		seen:   make(map[[signNonceLen]byte]seenNonce),
		links:  make(map[string]link),

		sessions: make(map[string]peerSession),
	}
	if o.Key != nil {
		c.keys.Store(&keyring{keys: []codecKey{newCodecKey(o.Key, nil)}})
		return c
	}
	c.SetKeys(o.Cluster, o.PSK, nil, o.Accept)
	return c
}

func newCodecKey(seal, sign []byte) codecKey {
	k := codecKey{seal: seal, sign: sign}
	sum := sha256.Sum256(seal)
	copy(k.id[:], sum[:])
	return k
}

// SetKeys replaces the pre-shared keys: the one to use, those it replaced, and
// further ones to accept. A peer that does not have the new one yet is still
// talked to with an older one (keyFor).
func (c *Codec) SetKeys(cluster, psk string, older, accept []string) {
	ring := &keyring{older: map[string]bool{}}
	known := make(map[string]bool)
	for i, k := range slices.Concat([]string{psk}, older, accept) {
		if known[k] {
			continue
		}
		known[k] = true
		key := newCodecKey(DeriveKey(k, cluster), deriveSignKey(k, cluster))
		ring.keys = append(ring.keys, key)
		if i > 0 && i <= len(older) {
			ring.older[key.name()] = true
		}
	}
	c.keys.Store(ring)
}

func (r *keyring) find(name string) (codecKey, bool) {
	for _, k := range r.keys {
		if k.name() == name {
			return k, true
		}
	}
	return codecKey{}, false
}

// Replaced reports whether a key, by its fingerprint, is one that a key change
// replaced. Whoever only has such a key may have been shut out since.
func (c *Codec) Replaced(key string) bool { return c.keys.Load().older[key] }

// SaysKey records which key a peer said is its newest, by its fingerprint.
func (c *Codec) SaysKey(addr, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.linkLocked(addr)
	l.says = key
	c.links[addr] = l
}

// KeyOf is the newest key a peer heard lately is known to have, or "".
func (c *Codec) KeyOf(addr string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.links[addr]
	if !l.sealed.After(c.now().Add(-linkMemory)) {
		return ""
	}
	return cmp.Or(l.says, l.key)
}

// keyFor is the key to talk to a peer with. Until the keys were changed that is
// the only one frames are made with. After that it is the newest that both have:
// the peer's own newest if it is known here, or else the one it was last heard
// with, or for one not heard lately the newest.
func (c *Codec) keyFor(addr string) (key codecKey, heard bool) {
	ring := c.keys.Load()
	if len(ring.older) == 0 {
		return ring.keys[0], true
	}
	c.mu.Lock()
	l := c.links[addr]
	heard = l.sealed.After(c.now().Add(-linkMemory))
	c.mu.Unlock()
	if heard {
		for _, name := range []string{l.says, l.key} {
			if k, ok := ring.find(name); ok {
				return k, true
			}
		}
	}
	return ring.keys[0], false
}

// firstContact reports whether a message is how nodes meet, or meet again.
func firstContact(kind MessageKind) bool {
	return kind == KindHello || kind == KindBootstrapRegister || kind == KindBootstrapDiscover
}

// keysFor are the keys to send a message to addr with, each in a frame of its
// own. A greeting for somebody not heard lately goes out with all of them: it may
// have been away while the key was changed.
func (c *Codec) keysFor(addr string, kind MessageKind) []codecKey {
	key, heard := c.keyFor(addr)
	ring := c.keys.Load()
	if heard || !firstContact(kind) {
		return []codecKey{key}
	}
	out := []codecKey{ring.keys[0]}
	for _, k := range ring.keys[1:] {
		if ring.older[k.name()] {
			out = append(out, k)
		}
	}
	return out
}

// KeyFingerprint is a short, non-secret label for the key frames are sealed
// with, and the key id they carry.
//
// Two nodes that cannot talk usually differ in the psk or the cluster name, and
// neither is printable — one is a secret, the other looks right until you
// compare them character by character. A fingerprint is comparable at a glance
// and gives nothing away.
func (c *Codec) KeyFingerprint() string { return c.keys.Load().keys[0].name() }

// AcceptedKeys are the fingerprints of the other keys whose frames are opened,
// without those that a key change replaced.
func (c *Codec) AcceptedKeys() []string {
	var out []string
	ring := c.keys.Load()
	for _, k := range ring.keys[1:] {
		if !ring.older[k.name()] {
			out = append(out, k.name())
		}
	}
	return out
}

// AllowsUnencrypted reports whether nodes from before encryption are talked to.
func (c *Codec) AllowsUnencrypted() bool { return c.allow }

// Encode marshals v into a sealed frame.
func (c *Codec) Encode(kind MessageKind, v interface{}) ([]byte, error) {
	return c.Message(kind, v).Sealed()
}

// Message prepares v for sending to any number of peers.
func (c *Codec) Message(kind MessageKind, v interface{}) *Message {
	return &Message{c: c, kind: kind, v: v}
}

// Message is one message in whichever forms its receivers need. Each form is
// made once, so every peer sees the same nonce; that is harmless, since the
// replay cache is per receiver. It is not safe for concurrent use.
//
// Both forms begin their nonce with the same bytes, which is what lets a
// receiver that understands both take the message once.
type Message struct {
	c      *Codec
	kind   MessageKind
	v      interface{}
	nonce  []byte
	sealed map[string][]byte // by key
	proven map[string][]byte
	signed []byte
	bare   bool // there is no signed form
	// session is what goes to peers with a temporary key, without and with proof.
	session [2]*content
}

// Frames are what to send addr so that it understands the message: normally the
// sealed frame alone. While unencrypted nodes are allowed, one that was last
// heard unencrypted gets the signed frame, and one not heard at all gets both,
// sealed first.
//
// It is empty when the message holds nothing the peer could read: a binary
// value, for a node that would store the text it is encoded as.
func (m *Message) Frames(addr string) ([][]byte, error) {
	sealed, signed := true, false
	if m.c.allow {
		sealed, signed = m.c.speaks(addr)
	}
	var out [][]byte
	if sealed {
		session := m.c.sessionWith(addr, m.kind)
		if session != nil {
			signed = false // whoever gives a key encrypts
		}
		for _, key := range m.c.keysFor(addr, m.kind) {
			var pkt []byte
			var err error
			switch {
			case session != nil:
				pkt, err = m.forSession(key, session, m.c.proves(addr))
			case m.c.proves(addr):
				pkt, err = m.provenWith(key)
			default:
				pkt, err = m.sealedWith(key)
			}
			if err != nil {
				return nil, err
			}
			out = append(out, pkt)
		}
	}
	if signed {
		pkt, err := m.unencrypted()
		if err != nil {
			return nil, err
		}
		if pkt != nil {
			out = append(out, pkt)
		}
	}
	return out, nil
}

// Reply is the frame to answer f with: whoever sent it understands its form, and
// has its key.
func (m *Message) Reply(f Frame) ([]byte, error) {
	key, ok := m.c.keys.Load().find(f.Key)
	if !ok || !m.c.Replaced(f.Key) {
		key = m.c.keys.Load().keys[0]
	}
	if f.session != nil && sessionKind(m.kind) {
		return m.forSession(key, f.session, f.Member != "" || m.c.always)
	}
	if f.Member != "" || m.c.always {
		return m.provenWith(key)
	}
	if f.Encrypted {
		return m.sealedWith(key)
	}
	return m.unencrypted()
}

// ForSession is the frame for a peer that just gave its temporary key, whatever
// was known about its address before. It is nil when that is no such key.
func (m *Message) ForSession(addr, session string) ([]byte, error) {
	public := unbase64(session)
	if len(public) != PublicKeyLen {
		return nil, nil
	}
	key, _ := m.c.keyFor(addr)
	return m.forSession(key, public, true)
}

func (m *Message) prepare() error {
	if m.nonce != nil {
		return nil
	}
	nonce := make([]byte, sealNonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	m.nonce = nonce
	return nil
}

// Sealed is the encrypted frame.
func (m *Message) Sealed() ([]byte, error) { return m.sealedWith(m.c.keys.Load().keys[0]) }

func (m *Message) sealedWith(key codecKey) ([]byte, error) {
	if pkt := m.sealed[key.name()]; pkt != nil {
		return pkt, nil
	}
	body, err := json.Marshal(m.v)
	if err != nil {
		return nil, err
	}
	if err := m.prepare(); err != nil {
		return nil, err
	}
	out, err := key.frame(sealedMagic, m.nonce, m.c.header(m.kind), body)
	if m.sealed == nil {
		m.sealed = map[string][]byte{}
	}
	m.sealed[key.name()] = out
	return out, err
}

// Proven is the encrypted frame that says which member sent it. A rendezvous only
// cares when there are administrators, and may otherwise be too old to read it, so
// what goes there is then Sealed. The nonce is its own: this is another plaintext
// under the same key.
func (m *Message) Proven() ([]byte, error) { return m.provenWith(m.c.keys.Load().keys[0]) }

func (m *Message) provenWith(key codecKey) ([]byte, error) {
	if m.c.self == nil || forRendezvous(m.kind) && !m.c.always {
		return m.sealedWith(key)
	}
	if pkt := m.proven[key.name()]; pkt != nil {
		return pkt, nil
	}
	body, err := json.Marshal(m.v)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, sealNonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	head := m.c.header(m.kind)
	sig := m.c.self.sign(frameDomain, nonce, head, body)
	out, err := key.frame(memberMagic, nonce, head, m.c.self.public, sig, body)
	if m.proven == nil {
		m.proven = map[string][]byte{}
	}
	m.proven[key.name()] = out
	return out, err
}

func forRendezvous(kind MessageKind) bool {
	return kind >= KindBootstrapRegister && kind <= KindBootstrapRoster
}

// header is what precedes a body inside a sealed frame.
func (c *Codec) header(kind MessageKind) []byte {
	return binary.BigEndian.AppendUint64([]byte{byte(kind)}, uint64(c.now().Unix()))
}

func (key codecKey) frame(magic byte, nonce []byte, parts ...[]byte) ([]byte, error) {
	aead, err := XAES(key.seal, nonce)
	if err != nil {
		return nil, err
	}
	const head = sealHeadLen + sealNonceLen
	size := head + sealTagLen
	for _, p := range parts {
		size += len(p)
	}
	out := make([]byte, 0, size)
	out = append(append(append(out, magic), key.id[:]...), nonce...)
	for _, p := range parts {
		out = append(out, p...)
	}
	return aead.Seal(out[:head], nonce[12:], out[head:], out[:sealHeadLen]), nil
}

func (m *Message) unencrypted() ([]byte, error) {
	if m.signed != nil || m.bare {
		return m.signed, nil
	}
	v, ok := withoutBinary(m.v)
	if !ok {
		m.bare = true
		return nil, nil
	}
	body, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if err := m.prepare(); err != nil {
		return nil, err
	}
	m.signed = m.c.sign(m.kind, m.nonce[:signNonceLen], body)
	return m.signed, nil
}

func (c *Codec) sign(kind MessageKind, nonce, body []byte) []byte {
	out := make([]byte, signHeaderLen+len(body))
	out[0] = byte(kind)
	copy(out[1:], nonce)
	binary.BigEndian.PutUint64(out[1+signNonceLen:], uint64(c.now().Unix()))
	copy(out[signHeaderLen:], body)
	copy(out[1+signNonceLen+tsLen:], signature(c.keys.Load().keys[0].sign, out))
	return out
}

func signature(key, frame []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(frame[:1+signNonceLen+tsLen])
	mac.Write(frame[signHeaderLen:])
	return mac.Sum(nil)
}

// withoutBinary is v without the binary values, which a node from before
// encryption cannot tell from text. It reports false when nothing is left.
func withoutBinary(v interface{}) (interface{}, bool) {
	text := func(in []KVUpdate) []KVUpdate {
		for i := range in {
			if !IsBinary(in[i].Value) {
				continue
			}
			out := append([]KVUpdate{}, in[:i]...)
			for _, u := range in[i+1:] {
				if !IsBinary(u.Value) {
					out = append(out, u)
				}
			}
			return out
		}
		return in
	}
	switch b := v.(type) {
	case KVUpdate:
		return b, !IsBinary(b.Value)
	case KVBatch:
		b.Updates = text(b.Updates)
		return b, len(b.Updates) > 0
	case StateResponse:
		b.KV = text(b.KV)
		return b, true
	}
	return v, true
}

// Frame is an opened packet.
type Frame struct {
	Kind MessageKind
	Body []byte
	// Encrypted is false for a frame from before encryption, and Key is the
	// fingerprint of the key that opened it.
	Encrypted bool
	Key       string
	// Member is who sent it, proven by a signature, or "" when it has none.
	Member string
	// Public is their public key in base64.
	Public string
	// session is the temporary key of the sender, for the answer.
	session []byte
}

// Decode opens a frame and returns its kind and body.
func (c *Codec) Decode(frame []byte) (MessageKind, []byte, error) {
	f, err := c.Open(frame)
	return f.Kind, f.Body, err
}

// Open authenticates a frame. Frames that fail authentication, sit outside the
// accepted clock skew, reuse a nonce or are not encrypted when they have to be
// are rejected — the caller drops the packet and counts it.
//
// ErrUnencrypted comes with the frame's body, which is genuine, so that the
// caller can say who sent it.
func (c *Codec) Open(frame []byte) (Frame, error) {
	if len(frame) > 0 && frame[0] == sessionMagic {
		return c.openSession(frame)
	}
	if len(frame) > 0 && (frame[0] == sealedMagic || frame[0] == memberMagic) {
		return c.openSealed(frame)
	}
	return c.openSigned(frame)
}

func (c *Codec) openSealed(frame []byte) (Frame, error) {
	if len(frame) < sealedOverhead {
		return Frame{}, ErrShortFrame
	}
	nonce := frame[sealHeadLen : sealHeadLen+sealNonceLen]
	for _, k := range c.keys.Load().keys {
		if string(k.id[:]) != string(frame[1:sealHeadLen]) {
			continue
		}
		aead, err := XAES(k.seal, nonce)
		if err != nil {
			return Frame{}, err
		}
		sealed := frame[sealHeadLen+sealNonceLen:]
		plain, err := aead.Open(nil, nonce[12:], sealed, frame[:sealHeadLen])
		if err != nil {
			continue
		}
		return c.unwrap(plain, nonce, frame[0] == memberMagic, k.name(), nil)
	}
	return Frame{}, ErrBadMAC
}

func (c *Codec) openSigned(frame []byte) (Frame, error) {
	if len(frame) < signHeaderLen {
		return Frame{}, ErrShortFrame
	}
	for _, k := range c.keys.Load().keys {
		if hmac.Equal(frame[1+signNonceLen+tsLen:signHeaderLen], signature(k.sign, frame)) {
			f := Frame{Kind: MessageKind(frame[0]), Body: frame[signHeaderLen:], Key: k.name()}
			return c.admit(f, frame[1+signNonceLen:1+signNonceLen+tsLen], frame[1:1+signNonceLen])
		}
	}
	return Frame{Kind: MessageKind(frame[0])}, ErrBadMAC
}

// admit applies the checks an authentic frame still has to pass.
func (c *Codec) admit(f Frame, tsBytes, nonce []byte) (Frame, error) {
	rejected := Frame{Kind: f.Kind, Encrypted: f.Encrypted, Key: f.Key, Member: f.Member}
	ts := time.Unix(int64(binary.BigEndian.Uint64(tsBytes)), 0)
	now := c.now()
	if delta := now.Sub(ts); delta > c.skew || delta < -c.skew {
		return rejected, ErrClockSkew
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// Entries older than twice the skew can never be accepted again on
	// timestamp grounds, so they are pruned rather than kept forever.
	if now.Sub(c.lastPrune) > c.skew {
		cutoff := now.Add(-2 * c.skew)
		for k, s := range c.seen {
			if s.at.Before(cutoff) {
				delete(c.seen, k)
			}
		}
		c.lastPrune = now
	}
	var id [signNonceLen]byte
	copy(id[:], nonce)
	if s, dup := c.seen[id]; dup {
		if s.sealed != f.Encrypted {
			return rejected, ErrTwin
		}
		return rejected, ErrReplay
	}
	if !f.Encrypted && !c.allow {
		// Not remembered: a sender that does not know this node yet follows it
		// with the sealed form, which has to get through.
		f.Body = append([]byte(nil), f.Body...)
		return f, ErrUnencrypted
	}
	c.seen[id] = seenNonce{at: now, sealed: f.Encrypted}
	return f, nil
}

// DecodeInto decodes a frame and unmarshals its body in one step.
func (c *Codec) DecodeInto(frame []byte, v interface{}) (MessageKind, error) {
	kind, body, err := c.Decode(frame)
	if err != nil {
		return kind, err
	}
	return kind, json.Unmarshal(body, v)
}

// Heard records how a peer was last heard. addr must be spelled the way Frames
// will be asked about it.
func (c *Codec) Heard(addr string, f Frame) {
	if addr == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.linkLocked(addr)
	if f.Encrypted {
		l.sealed = c.now()
	} else {
		l.signed = c.now()
	}
	if f.Member != "" {
		l.proves = c.now()
	}
	l.key = f.Key
	c.links[addr] = l
}

// Understands records that a peer said it can open sealed frames, even though
// it said so in the other form. Without it, two nodes that each lost the
// other's sealed greeting would go on talking in the clear.
func (c *Codec) Understands(addr string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.linkLocked(addr)
	l.sealed = c.now()
	c.links[addr] = l
}

// UnderstandsSigned records that a peer said it opens frames that name their
// member. Until it does it gets frames that every encrypting version reads.
func (c *Codec) UnderstandsSigned(addr string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.linkLocked(addr)
	l.sealed, l.proves = c.now(), c.now()
	c.links[addr] = l
}

func (c *Codec) proves(addr string) bool {
	if c.self == nil || c.always {
		return c.always
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.links[addr].proves.After(c.now().Add(-linkMemory))
}

func (c *Codec) linkLocked(addr string) link {
	if _, ok := c.links[addr]; !ok && len(c.links) >= maxLinks {
		cutoff := c.now().Add(-linkMemory)
		for a, l := range c.links {
			if l.sealed.Before(cutoff) && l.signed.Before(cutoff) {
				delete(c.links, a)
			}
		}
		if len(c.links) >= maxLinks {
			clear(c.links) // only costs sending both forms for a moment
		}
	}
	return c.links[addr]
}

func (c *Codec) speaks(addr string) (sealed, signed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l := c.links[addr]
	cutoff := c.now().Add(-linkMemory)
	switch {
	case l.sealed.After(cutoff):
		return true, false
	case l.signed.After(cutoff):
		return false, true
	}
	return true, true
}

// Link says how a peer was heard within the last half minute.
type Link struct {
	Addr      string `json:"addr"`
	Encrypted bool   `json:"encrypted"`
	// Key is the fingerprint of the key it last used.
	Key string `json:"key,omitempty"`
	// Temporary means that what it is sent goes under a temporary key, which
	// protects recorded packets from whoever learns the pre-shared key later.
	Temporary bool `json:"temporary"`
}

// Links lists the peers heard within the last half minute.
func (c *Codec) Links() []Link {
	c.mu.Lock()
	defer c.mu.Unlock()
	cutoff := c.now().Add(-linkMemory)
	out := []Link{}
	for a, l := range c.links {
		if l.sealed.After(cutoff) || l.signed.After(cutoff) {
			out = append(out, Link{Addr: a, Encrypted: l.sealed.After(cutoff), Key: l.key,
				Temporary: c.now().Sub(c.sessions[a].at) < sessionMemory})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr < out[j].Addr })
	return out
}
