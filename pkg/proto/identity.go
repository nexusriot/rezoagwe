package proto

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/big"
	"strconv"
	"strings"
)

// Everybody in a cluster has the pre-shared key, so it cannot say which of them
// sent something. Each node therefore has a key pair of its own (P-256, which
// every platform here can do) and signs what it sends.

const (
	// PublicKeyLen is a public key: the two coordinates, 32 bytes each.
	PublicKeyLen = 64
	// SignatureLen is a signature: r and s, 32 bytes each.
	SignatureLen = 64

	memberLen = 32 // hex digits of a member id

	frameDomain  = "rezoagwe/frame/v1"
	chatDomain   = "rezoagwe/chat/v1"
	memberDomain = "rezoagwe/member/v1"
)

// Identity is a node's own key pair.
type Identity struct {
	key    *ecdsa.PrivateKey
	public []byte
}

func NewIdentity() (*Identity, error) {
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return identityOf(k), nil
}

// LoadIdentity restores the identity Secret returned.
func LoadIdentity(secret string) (*Identity, error) {
	raw, err := hex.DecodeString(secret)
	if err != nil {
		return nil, errors.New("not a member key")
	}
	k, err := ecdh.P256().NewPrivateKey(raw)
	if err != nil {
		return nil, errors.New("not a member key")
	}
	return identityOf(k), nil
}

func identityOf(k *ecdh.PrivateKey) *Identity {
	public := k.PublicKey().Bytes()[1:]
	return &Identity{public: public, key: &ecdsa.PrivateKey{
		PublicKey: *ecdsaKey(public), D: new(big.Int).SetBytes(k.Bytes()),
	}}
}

func ecdsaKey(public []byte) *ecdsa.PublicKey {
	return &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(public[:32]),
		Y:     new(big.Int).SetBytes(public[32:]),
	}
}

// Secret is the private key, to be stored.
func (i *Identity) Secret() string {
	return hex.EncodeToString(i.key.D.FillBytes(make([]byte, 32)))
}

func (i *Identity) Public() []byte { return i.public }

// Member is the id others know this key by.
func (i *Identity) Member() string { return MemberOf(i.public) }

// MemberOf is the id of a public key: enough of its hash that nobody can make
// another key with the same one, and short enough to compare by eye.
func MemberOf(public []byte) string {
	sum := sha256.Sum256(public)
	return hex.EncodeToString(sum[:])[:memberLen]
}

// ParseMember reads a member id as a person may have copied it.
func ParseMember(s string) (string, error) {
	id := strings.ToLower(strings.NewReplacer("-", "", " ", "").Replace(s))
	if _, err := hex.DecodeString(id); err != nil || len(id) != memberLen {
		return "", errors.New("a member id is 32 hexadecimal digits")
	}
	return id, nil
}

// signed is what a signature covers. Each part goes with its length, so that no
// two messages read the same.
func signed(domain string, parts ...[]byte) []byte {
	h := sha256.New()
	h.Write([]byte(domain + "\x00"))
	for _, p := range parts {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(p)))
		h.Write(n[:])
		h.Write(p)
	}
	return h.Sum(nil)
}

func (i *Identity) sign(domain string, parts ...[]byte) []byte {
	r, s, err := ecdsa.Sign(rand.Reader, i.key, signed(domain, parts...))
	if err != nil {
		panic(err) // no source of randomness: nothing here can be made safe
	}
	out := make([]byte, SignatureLen)
	r.FillBytes(out[:32])
	s.FillBytes(out[32:])
	return out
}

func verify(public, sig []byte, domain string, parts ...[]byte) bool {
	if len(public) != PublicKeyLen || len(sig) != SignatureLen {
		return false
	}
	if _, err := ecdh.P256().NewPublicKey(append([]byte{4}, public...)); err != nil {
		return false // not a point of the curve
	}
	return ecdsa.Verify(ecdsaKey(public), signed(domain, parts...),
		new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
}

func fields(in ...string) [][]byte {
	out := make([][]byte, len(in))
	for i, s := range in {
		out[i] = []byte(s)
	}
	return out
}

func (m ChatMessage) signedParts() [][]byte {
	return fields(m.Node, strconv.FormatUint(m.Seq, 10), strconv.FormatInt(m.TS, 10),
		m.Sender, m.Nick, m.Text, strconv.FormatBool(m.Action))
}

// SignChat signs a line as its author, for the peers it reaches through others.
func (i *Identity) SignChat(m *ChatMessage) {
	m.Key = base64.StdEncoding.EncodeToString(i.public)
	m.Sig = base64.StdEncoding.EncodeToString(i.sign(chatDomain, m.signedParts()...))
}

// Author is the member who signed the line, or "" if nobody verifiably did.
func (m ChatMessage) Author() string {
	return signer(m.Key, m.Sig, chatDomain, m.signedParts()...)
}

func signer(key, sig, domain string, parts ...[]byte) string {
	public, s := unbase64(key), unbase64(sig)
	if !verify(public, s, domain, parts...) {
		return ""
	}
	return MemberOf(public)
}

// unbase64 takes only the one way to write it: every port has to accept the same.
func unbase64(s string) []byte {
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil || base64.StdEncoding.EncodeToString(data) != s {
		return nil
	}
	return data
}

// Roles a member record can give.
const (
	RoleAdmin   = "admin"   // only of a member the nodes name as one (-admin)
	RoleWriter  = "writer"  // may do everything
	RoleReader  = "reader"  // sees everything and may chat, changes nothing
	RoleRemoved = "removed" // is not talked to
	// RoleRendezvous is a rendezvous: it learns who belongs and the pre-shared key
	// when that changes, and is not sent anything the cluster holds.
	RoleRendezvous = "rendezvous"
)

// MemberRecord is an administrator's decision about one member. It proves itself,
// so it does not matter who passes it on.
type MemberRecord struct {
	Member string `json:"member"`
	Role   string `json:"role"`
	Nick   string `json:"nick,omitempty"`
	// Node is the node id the member writes under. Nobody else may use it.
	Node string `json:"node,omitempty"`
	// Seq orders decisions about one member: the highest holds.
	Seq uint64 `json:"seq"`
	At  int64  `json:"at"`
	// By is the public key of the administrator, and Sig their signature.
	By  string `json:"by"`
	Sig string `json:"sig"`
}

func (r MemberRecord) signedParts(cluster string) [][]byte {
	return fields(cluster, r.Member, r.Role, r.Nick, r.Node,
		strconv.FormatUint(r.Seq, 10), strconv.FormatInt(r.At, 10))
}

// SignMember makes r a decision of this identity.
func (i *Identity) SignMember(cluster string, r MemberRecord) MemberRecord {
	r.By = base64.StdEncoding.EncodeToString(i.public)
	r.Sig = base64.StdEncoding.EncodeToString(i.sign(memberDomain, r.signedParts(cluster)...))
	return r
}

// Admin is the member who signed the record, or "" if nobody verifiably did.
func (r MemberRecord) Admin(cluster string) string {
	return signer(r.By, r.Sig, memberDomain, r.signedParts(cluster)...)
}

// Newer reports whether r replaces o. Two administrators can decide at once; the
// signature settles that the same way everywhere.
func (r MemberRecord) Newer(o MemberRecord) bool {
	if r.Seq != o.Seq {
		return r.Seq > o.Seq
	}
	return r.Sig > o.Sig
}

// Members passes on what administrators decided.
type Members struct {
	From    string         `json:"from"`
	Records []MemberRecord `json:"records"`
	Rules   []WriteRule    `json:"rules,omitempty"`
	Private []PrivateRule  `json:"private,omitempty"`
}
