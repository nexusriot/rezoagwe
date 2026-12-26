package proto

import (
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"
)

// Whoever records packets and learns the pre-shared key one day can read every
// frame sealed with it. So what the cluster holds travels under keys that nobody
// has by then: each node makes a key pair that stays in memory, says its public
// half in its Hello, and throws the pair away after an hour. A frame to it is
//
//	byte[0]      = sessionMagic
//	byte[1..4]   = id of the receiver's key
//	byte[5..28]  = nonce
//	byte[29..92] = the sender's public key
//	byte[93..]   = XAES-256-GCM of form || kind || unix timestamp || body,
//	               authenticating the first five bytes too
//
// where form is 1 if a public key and a signature stand before the body, as in a
// frame starting with memberMagic, and else 0. The key is
//
//	HMAC-SHA256(pre-shared key, domain || 0x00 || ECDH(P-256) || sender || receiver)
//
// so it takes the pre-shared key as well to make or read one.
const (
	sessionMagic    = 0xE5
	sessionDomain   = "rezoagwe/session/v1"
	sessionHeadLen  = sealHeadLen + sealNonceLen + PublicKeyLen
	sessionOverhead = sessionHeadLen + 1 + 1 + tsLen + sealTagLen

	// sessionLife is how long a node uses a key pair, and sessionGrace how much
	// longer it opens what is sealed for it.
	sessionLife  = time.Hour
	sessionGrace = 2 * time.Minute
	// sessionMemory is how long a peer's key is used after it last said it. It has
	// to be less than the grace.
	sessionMemory = 90 * time.Second
	maxPairKeys   = 8192
)

// ErrOldSession means that a frame is sealed for a key this node does not have any
// more, or never had: the sender knows this node from before it restarted.
var ErrOldSession = errors.New("sealed for a temporary key this node no longer has")

type sessionKey struct {
	priv   *ecdh.PrivateKey
	public []byte
	id     string
	until  time.Time // when it is replaced
	sends  map[string][]byte
	opens  map[string][]byte
}

type peerSession struct {
	public []byte
	at     time.Time
}

func newSessionKey(k *ecdh.PrivateKey, until time.Time) *sessionKey {
	public := k.PublicKey().Bytes()[1:]
	return &sessionKey{
		priv: k, public: public, id: sessionID(public), until: until,
		sends: map[string][]byte{}, opens: map[string][]byte{},
	}
}

func sessionID(public []byte) string {
	sum := sha256.Sum256(public)
	return string(sum[:keyIDLen])
}

// derive is the key for frames from sender to receiver, one of which is k.
func (k *sessionKey) derive(psk, other, sender, receiver []byte) ([]byte, error) {
	theirs, err := ecdh.P256().NewPublicKey(append([]byte{4}, other...))
	if err != nil {
		return nil, ErrBadMAC // not a point of the curve
	}
	shared, err := k.priv.ECDH(theirs)
	if err != nil {
		return nil, err
	}
	mac := hmac.New(sha256.New, psk)
	mac.Write([]byte(sessionDomain + "\x00"))
	mac.Write(shared)
	mac.Write(sender)
	mac.Write(receiver)
	return mac.Sum(nil), nil
}

// rotateLocked replaces the key pair when its time is up, and forgets the one
// before it. It runs on everything that is sent or opened.
func (c *Codec) rotateLocked() *sessionKey {
	now := c.now()
	if c.session == nil || !now.Before(c.session.until) {
		k, err := ecdh.P256().GenerateKey(rand.Reader)
		if err != nil {
			panic(err) // no source of randomness: nothing here can be made safe
		}
		c.lastSession, c.session = c.session, newSessionKey(k, now.Add(sessionLife))
	}
	if c.lastSession != nil && now.After(c.lastSession.until.Add(sessionGrace)) {
		c.lastSession = nil
	}
	return c.session
}

// SessionKey is the public half of this node's temporary key, for its Hello.
func (c *Codec) SessionKey() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return base64.StdEncoding.EncodeToString(c.rotateLocked().public)
}

// LearnSession records the temporary key a peer gave, and reports whether it is
// another than before. An empty one means that its version has none.
func (c *Codec) LearnSession(addr, key string) bool {
	public := unbase64(key)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(public) != PublicKeyLen {
		delete(c.sessions, addr)
		return false
	}
	old, known := c.sessions[addr]
	if !known && len(c.sessions) >= maxLinks {
		clear(c.sessions) // each peer says its own again within seconds
	}
	c.sessions[addr] = peerSession{public, c.now()}
	return string(old.public) != string(public)
}

// sessionWith is the key to seal a message for addr with, or nil when it gave none
// lately or the message has to be readable without.
func (c *Codec) sessionWith(addr string, kind MessageKind) []byte {
	if !sessionKind(kind) {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.sessions[addr]; ok && c.now().Sub(s.at) < sessionMemory {
		return s.public
	}
	return nil
}

// sessionKind reports whether a message goes under temporary keys. Those that do
// not are how nodes meet, or come from one that is about to leave.
func sessionKind(kind MessageKind) bool {
	switch kind {
	case KindHello, KindGoodbye, KindMembers, KindStateRequest:
		return false
	}
	return kind < KindBootstrapRegister || kind == KindKeys || kind == KindJoined
}

// sealSession seals what Proven or Sealed made, for one receiver.
func (c *Codec) sealSession(psk codecKey, receiver []byte, form byte, nonce []byte, parts ...[]byte) ([]byte, error) {
	c.mu.Lock()
	own := c.rotateLocked()
	at := string(receiver) + psk.name()
	key := own.sends[at]
	if key == nil {
		var err error
		if key, err = own.derive(psk.seal, receiver, own.public, receiver); err != nil {
			c.mu.Unlock()
			return nil, err
		}
		if len(own.sends) >= maxPairKeys {
			clear(own.sends)
		}
		own.sends[at] = key
	}
	c.mu.Unlock()
	return sealSessionWith(key, own.public, receiver, form, nonce, parts...)
}

func sealSessionWith(key, sender, receiver []byte, form byte, nonce []byte, parts ...[]byte) ([]byte, error) {
	aead, err := XAES(key, nonce)
	if err != nil {
		return nil, err
	}
	size := sessionOverhead
	for _, p := range parts {
		size += len(p)
	}
	out := make([]byte, 0, size)
	out = append(append(append(out, sessionMagic), sessionID(receiver)...), nonce...)
	out = append(append(out, sender...), form)
	for _, p := range parts {
		out = append(out, p...)
	}
	return aead.Seal(out[:sessionHeadLen], nonce[12:], out[sessionHeadLen:], out[:sealHeadLen]), nil
}

func (c *Codec) openSession(frame []byte) (Frame, error) {
	if len(frame) < sessionOverhead {
		return Frame{}, ErrShortFrame
	}
	nonce := frame[sealHeadLen : sealHeadLen+sealNonceLen]
	sender := frame[sealHeadLen+sealNonceLen : sessionHeadLen]
	id := string(frame[1:sealHeadLen])
	c.mu.Lock()
	c.rotateLocked()
	own := []*sessionKey{c.session, c.lastSession}
	c.mu.Unlock()
	known := false
	for _, k := range own {
		if k == nil || k.id != id {
			continue
		}
		known = true
		for _, psk := range c.keys.Load().keys {
			at := string(sender) + psk.name()
			c.mu.Lock()
			key := k.opens[at]
			c.mu.Unlock()
			fresh := key == nil
			if fresh {
				var err error
				if key, err = k.derive(psk.seal, sender, sender, k.public); err != nil {
					return Frame{}, err
				}
			}
			aead, err := XAES(key, nonce)
			if err != nil {
				return Frame{}, err
			}
			plain, err := aead.Open(nil, nonce[12:], frame[sessionHeadLen:], frame[:sealHeadLen])
			if err != nil {
				continue
			}
			if fresh { // only now: anybody can send a key
				c.mu.Lock()
				if len(k.opens) >= maxPairKeys {
					clear(k.opens)
				}
				k.opens[at] = key
				c.mu.Unlock()
			}
			if plain[0] > 1 {
				return Frame{}, ErrShortFrame
			}
			return c.unwrap(plain[1:], nonce, plain[0] == 1, psk.name(), sender)
		}
	}
	if !known {
		return Frame{}, ErrOldSession
	}
	return Frame{}, ErrBadMAC
}

// content is a message in the parts a frame seals. The signature covers the nonce,
// so a frame that has one shares it with no other plaintext under the same key:
// temporary keys are another key for each receiver.
type content struct {
	form  byte
	nonce []byte
	parts [][]byte
}

// contents prepares a message for temporary keys, once for all receivers.
func (m *Message) contents(signed bool) (*content, error) {
	signed = signed && m.c.self != nil
	i := 0
	if signed {
		i = 1
	}
	if m.session[i] != nil {
		return m.session[i], nil
	}
	body, err := json.Marshal(m.v)
	if err != nil {
		return nil, err
	}
	out := &content{form: byte(i), nonce: make([]byte, sealNonceLen)}
	if _, err := rand.Read(out.nonce); err != nil {
		return nil, err
	}
	head := m.c.header(m.kind)
	out.parts = [][]byte{head, body}
	if signed {
		out.parts = [][]byte{head, m.c.self.public, m.c.self.sign(frameDomain, out.nonce, head, body), body}
	}
	m.session[i] = out
	return out, nil
}

// forSession is the frame that only the holder of a temporary key can open.
func (m *Message) forSession(key codecKey, receiver []byte, signed bool) ([]byte, error) {
	p, err := m.contents(signed)
	if err != nil {
		return nil, err
	}
	return m.c.sealSession(key, receiver, p.form, p.nonce, p.parts...)
}

func (c *Codec) unwrap(plain, nonce []byte, signed bool, key string, session []byte) (Frame, error) {
	head, body := plain[:1+tsLen], plain[1+tsLen:]
	f := Frame{Kind: MessageKind(head[0]), Encrypted: true, Key: key, session: session}
	if signed {
		if len(body) < proofLen {
			return Frame{}, ErrShortFrame
		}
		public, sig := body[:PublicKeyLen], body[PublicKeyLen:proofLen]
		body = body[proofLen:]
		if !verify(public, sig, frameDomain, nonce, head, body) {
			return Frame{}, ErrBadMAC
		}
		f.Member, f.Public = MemberOf(public), base64.StdEncoding.EncodeToString(public)
	}
	f.Body = body
	return c.admit(f, head[1:], nonce[:signNonceLen])
}

// AnswerTo has the answer to a request sealed for the temporary key that came with
// it, if one did.
func (f *Frame) AnswerTo(key string) {
	if public := unbase64(key); len(public) == PublicKeyLen {
		f.session = append([]byte(nil), public...)
	}
}
