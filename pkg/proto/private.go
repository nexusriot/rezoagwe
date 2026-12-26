package proto

import (
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The values under a prefix can be private: every node stores them and passes them
// on, and only chosen members can read them. An administrator makes a key pair for
// the prefix. Whoever writes there encrypts for its public half, so a writer need
// not be a reader. The private half is in the PrivateRule, encrypted once for each
// reader and each administrator.
//
// An encrypted value is an ordinary string, so that versions, signatures, repairs,
// files and nodes that know nothing of this handle it like any other.

const (
	privateDomain = "rezoagwe/private/v1"
	boxDomain     = "rezoagwe/box/v1"

	// privateMark starts an encrypted value, which goes on with the id of the
	// prefix's key, a colon and a box in base64.
	privateMark = "rezoagwe:private:"

	// MaxPrivateRules, MaxPrivateReaders and MaxPrivateKeys bound what one node can
	// make the others keep. The last is how many replaced keys of a prefix its
	// readers keep, for values a node that was away wrote with one.
	MaxPrivateRules   = 256
	MaxPrivateReaders = 128 // administrators included
	MaxPrivateKeys    = 8

	scalarLen   = 32
	boxHeadLen  = PublicKeyLen + sealNonceLen
	boxOverhead = boxHeadLen + sealTagLen
)

// ErrNotPrivate means that something is no box this key opens.
var ErrNotPrivate = errors.New("cannot be decrypted")

// BoxKey is a key pair that values or keys are encrypted for.
type BoxKey struct {
	priv   *ecdh.PrivateKey
	public []byte
}

// NewBoxKey makes one.
func NewBoxKey() (*BoxKey, error) {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &BoxKey{k, k.PublicKey().Bytes()[1:]}, nil
}

func loadBoxKey(scalar []byte) (*BoxKey, error) {
	k, err := ecdh.P256().NewPrivateKey(scalar)
	if err != nil {
		return nil, ErrNotPrivate
	}
	return &BoxKey{k, k.PublicKey().Bytes()[1:]}, nil
}

// BoxKey is the identity's key pair as one to encrypt for.
func (i *Identity) BoxKey() *BoxKey {
	k, err := loadBoxKey(i.key.D.FillBytes(make([]byte, scalarLen)))
	if err != nil {
		panic(err) // it is a key already
	}
	return k
}

// Public is the public half in base64, and ID its fingerprint.
func (k *BoxKey) Public() string { return base64.StdEncoding.EncodeToString(k.public) }
func (k *BoxKey) ID() string     { return KeyID(k.public) }

// agree is the key of a box that sender made for receiver. One of the two is k.
//
//	HMAC-SHA256(ECDH(P-256), domain || 0x00 || sender || receiver)
func (k *BoxKey) agree(other, sender, receiver []byte) ([]byte, error) {
	if len(other) != PublicKeyLen {
		return nil, ErrNotPrivate
	}
	theirs, err := ecdh.P256().NewPublicKey(append([]byte{4}, other...))
	if err != nil {
		return nil, ErrNotPrivate // not a point of the curve
	}
	shared, err := k.priv.ECDH(theirs)
	if err != nil {
		return nil, ErrNotPrivate
	}
	mac := hmac.New(sha256.New, shared)
	mac.Write([]byte(boxDomain + "\x00"))
	mac.Write(sender)
	mac.Write(receiver)
	return mac.Sum(nil), nil
}

// A box is the sender's public key, a nonce and XAES-256-GCM of the content. The
// context is authenticated and not part of it: a box only opens where it belongs.
func sealBox(key, sender, nonce, context, plain []byte) ([]byte, error) {
	aead, err := XAES(key, nonce)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, boxOverhead+len(plain))
	out = append(append(out, sender...), nonce...)
	return aead.Seal(out, nonce[12:], plain, context), nil
}

func openBox(key, box, context []byte) ([]byte, error) {
	aead, err := XAES(key, box[PublicKeyLen:boxHeadLen])
	if err != nil {
		return nil, err
	}
	plain, err := aead.Open(nil, box[PublicKeyLen+12:boxHeadLen], box[boxHeadLen:], context)
	if err != nil {
		return nil, ErrNotPrivate
	}
	return plain, nil
}

func boxFor(receiver, context, plain []byte) (string, error) {
	own, err := NewBoxKey()
	if err != nil {
		return "", err
	}
	key, err := own.agree(receiver, own.public, receiver)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, sealNonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	box, err := sealBox(key, own.public, nonce, context, plain)
	return base64.StdEncoding.EncodeToString(box), err
}

func (k *BoxKey) open(text string, context []byte) ([]byte, error) {
	box := unbase64(text)
	if len(box) < boxOverhead {
		return nil, ErrNotPrivate
	}
	key, err := k.agree(box[:PublicKeyLen], box[:PublicKeyLen], k.public)
	if err != nil {
		return nil, err
	}
	return openBox(key, box, context)
}

// PrivateSender encrypts values for one public key. Agreeing on a key is most of
// the work, so all its values share one: the nonces are long enough to be random.
type PrivateSender struct {
	own *BoxKey
	key []byte
	id  string
}

// NewPrivateSender takes the public key of a PrivateRule.
func NewPrivateSender(public string) (*PrivateSender, error) {
	own, err := NewBoxKey()
	if err != nil {
		return nil, err
	}
	return newPrivateSender(own, public)
}

func newPrivateSender(own *BoxKey, public string) (*PrivateSender, error) {
	receiver := unbase64(public)
	key, err := own.agree(receiver, own.public, receiver)
	if err != nil {
		return nil, err
	}
	return &PrivateSender{own, key, KeyID(receiver)}, nil
}

func valueContext(cluster, key string) []byte { return signed(privateDomain, fields(cluster, key)...) }

// Seal encrypts the value of a key, for that key only.
func (s *PrivateSender) Seal(cluster, key, value string) (string, error) {
	nonce := make([]byte, sealNonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return s.sealWith(nonce, cluster, key, value)
}

func (s *PrivateSender) sealWith(nonce []byte, cluster, key, value string) (string, error) {
	box, err := sealBox(s.key, s.own.public, nonce, valueContext(cluster, key), []byte(value))
	if err != nil {
		return "", err
	}
	return privateMark + s.id + ":" + base64.StdEncoding.EncodeToString(box), nil
}

// PrivateKeyOf is the id of the key a value is encrypted for, or "" when it is not.
func PrivateKeyOf(value string) string {
	rest, ok := strings.CutPrefix(value, privateMark)
	if !ok || len(rest) < 2*keyIDLen+1 || rest[2*keyIDLen] != ':' {
		return ""
	}
	return rest[:2*keyIDLen]
}

// PrivateReader opens values with the keys of the rules a node reads by.
type PrivateReader struct {
	keys   map[string]*BoxKey
	agreed map[string][]byte // key id + sender -> key
}

// NewPrivateReader is not safe for concurrent use.
func NewPrivateReader() *PrivateReader {
	return &PrivateReader{map[string]*BoxKey{}, map[string][]byte{}}
}

func (r *PrivateReader) Add(k *BoxKey) { r.keys[k.ID()] = k }

// Has reports whether it can open what is encrypted for a key.
func (r *PrivateReader) Has(id string) bool { return r.keys[id] != nil }

// Open is the value of a key as it was written.
func (r *PrivateReader) Open(cluster, key, value string) (string, error) {
	id := PrivateKeyOf(value)
	k := r.keys[id]
	if k == nil {
		return "", ErrNotPrivate
	}
	box := unbase64(value[len(privateMark)+len(id)+1:])
	if len(box) < boxOverhead {
		return "", ErrNotPrivate
	}
	sender := box[:PublicKeyLen]
	agreed := r.agreed[id+string(sender)]
	fresh := agreed == nil
	if fresh {
		var err error
		if agreed, err = k.agree(sender, sender, k.public); err != nil {
			return "", err
		}
	}
	plain, err := openBox(agreed, box, valueContext(cluster, key))
	if err != nil {
		return "", err
	}
	if fresh {
		if len(r.agreed) >= maxPairKeys {
			clear(r.agreed)
		}
		r.agreed[id+string(sender)] = agreed
	}
	return string(plain), nil
}

// PrivateBox is the private key of a rule, for one member.
type PrivateBox struct {
	Member string `json:"member"`
	Box    string `json:"box"`
}

// PrivateRule says who can read the values under a prefix. Of the rules that fit a
// key the one with the longest prefix holds, alone. Like a WriteRule it is an
// administrator's decision and proves itself.
type PrivateRule struct {
	Prefix string `json:"prefix"`
	// Readers are the member ids that were chosen, in order. Administrators read
	// too and are not named.
	Readers []string `json:"readers"`
	// Off means that new values are not encrypted any more. The keys stay for those
	// that are.
	Off bool `json:"off,omitempty"`
	// Public is what values are encrypted for.
	Public string `json:"public"`
	// Boxes hold the private half, by member id in order.
	Boxes []PrivateBox `json:"boxes"`
	// Older holds the private keys that were replaced, newest first, encrypted for
	// Public.
	Older string `json:"older,omitempty"`
	Seq   uint64 `json:"seq"`
	At    int64  `json:"at"`
	By    string `json:"by"`
	Sig   string `json:"sig"`
}

func (r PrivateRule) signedParts(cluster string) [][]byte {
	boxes := make([]string, len(r.Boxes))
	for i, b := range r.Boxes {
		boxes[i] = b.Member + ":" + b.Box
	}
	return fields(cluster, r.Prefix, strconv.FormatBool(r.Off), strings.Join(r.Readers, ","), r.Public,
		strings.Join(boxes, ","), r.Older, strconv.FormatUint(r.Seq, 10), strconv.FormatInt(r.At, 10))
}

// SignPrivate makes r a decision of this identity.
func (i *Identity) SignPrivate(cluster string, r PrivateRule) PrivateRule {
	r.By = base64.StdEncoding.EncodeToString(i.public)
	r.Sig = base64.StdEncoding.EncodeToString(i.sign(privateDomain, r.signedParts(cluster)...))
	return r
}

// Admin is the member who signed the rule, or "" if nobody verifiably did.
func (r PrivateRule) Admin(cluster string) string {
	return signer(r.By, r.Sig, privateDomain, r.signedParts(cluster)...)
}

// Newer reports whether r replaces o, the way MemberRecord.Newer does.
func (r PrivateRule) Newer(o PrivateRule) bool {
	if r.Seq != o.Seq {
		return r.Seq > o.Seq
	}
	return r.Sig > o.Sig
}

func orderedMembers(ids []string) bool {
	for i, m := range ids {
		if id, err := ParseMember(m); err != nil || id != m || i > 0 && ids[i-1] >= m {
			return false
		}
	}
	return true
}

// Check says what is wrong with the form of a rule. There is one way to write each.
func (r PrivateRule) Check() error {
	boxed := make([]string, len(r.Boxes))
	for i, b := range r.Boxes {
		if boxed[i] = b.Member; len(unbase64(b.Box)) != boxOverhead+scalarLen {
			return errors.New("a private rule has a box of the wrong size")
		}
	}
	older := unbase64(r.Older)
	switch {
	case len(r.Prefix) > MaxRulePrefix || !utf8.ValidString(r.Prefix):
		return errors.New("a prefix is text of at most 512 bytes")
	case len(r.Readers) > MaxPrivateReaders || len(r.Boxes) > MaxPrivateReaders:
		return errors.New("a private rule has at most 128 readers")
	case r.Off && len(r.Readers) > 0:
		return errors.New("a rule that is off names nobody")
	case !orderedMembers(r.Readers) || !orderedMembers(boxed):
		return errors.New("a private rule names members by their ids, in order, each once")
	case len(unbase64(r.Public)) != PublicKeyLen:
		return errors.New("a private rule needs a public key")
	case r.Older != "" && (len(older) <= boxOverhead || (len(older)-boxOverhead)%scalarLen != 0 ||
		len(older) > boxOverhead+MaxPrivateKeys*scalarLen):
		return errors.New("the older keys of a private rule have the wrong size")
	}
	return nil
}

// Reads reports whether a member was given the key.
func (r PrivateRule) Reads(member string) bool {
	return slices.ContainsFunc(r.Boxes, func(b PrivateBox) bool { return b.Member == member })
}

func ruleContext(cluster, prefix, member string) []byte {
	return signed(boxDomain, fields(cluster, prefix, member)...)
}

// Fill puts the keys into a rule: the newest first, the private half of it for each
// reader. readers maps member ids to public keys in base64.
func (r *PrivateRule) Fill(cluster string, keys []*BoxKey, readers map[string]string) error {
	newest := keys[0]
	r.Public, r.Boxes, r.Older = newest.Public(), []PrivateBox{}, ""
	for member, public := range readers {
		p := unbase64(public)
		if len(p) != PublicKeyLen || MemberOf(p) != member {
			return errors.New("not the public key of " + member)
		}
		box, err := boxFor(p, ruleContext(cluster, r.Prefix, member), newest.priv.Bytes())
		if err != nil {
			return err
		}
		r.Boxes = append(r.Boxes, PrivateBox{member, box})
	}
	slices.SortFunc(r.Boxes, func(a, b PrivateBox) int { return strings.Compare(a.Member, b.Member) })
	var older []byte
	for _, k := range keys[1:min(len(keys), MaxPrivateKeys+1)] {
		older = append(older, k.priv.Bytes()...)
	}
	if len(older) == 0 {
		return nil
	}
	var err error
	r.Older, err = boxFor(newest.public, ruleContext(cluster, r.Prefix, ""), older)
	return err
}

// Keys are the keys of a rule, newest first, or none if self is not a reader.
func (r PrivateRule) Keys(cluster string, self *BoxKey) []*BoxKey {
	member := MemberOf(self.public)
	for _, b := range r.Boxes {
		if b.Member != member {
			continue
		}
		scalar, err := self.open(b.Box, ruleContext(cluster, r.Prefix, member))
		if err != nil {
			return nil
		}
		newest, err := loadBoxKey(scalar)
		if err != nil || newest.Public() != r.Public {
			return nil
		}
		keys := []*BoxKey{newest}
		if r.Older == "" {
			return keys
		}
		older, err := newest.open(r.Older, ruleContext(cluster, r.Prefix, ""))
		if err != nil {
			return keys
		}
		for ; len(older) >= scalarLen; older = older[scalarLen:] {
			if k, err := loadBoxKey(older[:scalarLen]); err == nil {
				keys = append(keys, k)
			}
		}
		return keys
	}
	return nil
}
