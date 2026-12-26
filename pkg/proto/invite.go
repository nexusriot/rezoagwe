package proto

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"unicode/utf8"
)

// An invitation lets one device into a cluster. It is a code that says where an
// administrator's node is and holds a secret only that node knows. The device asks
// there, in frames sealed with a key made from the secret, and is approved and given
// the pre-shared key under its temporary key. The code itself does not hold the
// pre-shared key: once it was used or has expired it is worth nothing.
//
//	code     = "rezoagwe:" base64url(content || first 4 bytes of sha256(content))
//	content  = 1 || expires(4) || secret(16) || administrator(16) ||
//	           cluster || count(1) || address...
//
// where the cluster and each address are preceded by their length in one byte.

const (
	invitePrefix = "rezoagwe:"
	inviteDomain = "rezoagwe/invite/v1"
	inviteVer    = 1
	inviteSumLen = 4

	// InviteSecretLen is the length of an invitation's secret.
	InviteSecretLen = 16
	// MaxInviteAddrs bounds the addresses, so that the code fits a QR code.
	MaxInviteAddrs = 4
	maxInviteText  = 255
)

// ErrInvite means that a text is no invitation, or not all of one.
var ErrInvite = errors.New("not a complete invitation code")

// Invitation is what a code says.
type Invitation struct {
	Cluster string
	// Admin is the member id of the administrator whose node answers.
	Admin string
	// Addrs are where that node may be reached.
	Addrs   []string
	Secret  []byte
	Expires int64
}

// Code writes the invitation down.
func (v Invitation) Code() (string, error) {
	admin, err := hex.DecodeString(v.Admin)
	if err != nil || len(admin) != memberLen/2 || len(v.Secret) != InviteSecretLen ||
		v.Expires < 0 || v.Expires > 1<<32-1 || len(v.Addrs) == 0 || len(v.Addrs) > MaxInviteAddrs {
		return "", ErrInvite
	}
	out := binary.BigEndian.AppendUint32([]byte{inviteVer}, uint32(v.Expires))
	out = append(append(out, v.Secret...), admin...)
	for i, s := range append([]string{v.Cluster}, v.Addrs...) {
		if i == 1 {
			out = append(out, byte(len(v.Addrs)))
		}
		if s == "" || len(s) > maxInviteText || !utf8.ValidString(s) {
			return "", errors.New("a cluster name or an address in an invitation is text of at most 255 bytes")
		}
		out = append(append(out, byte(len(s))), s...)
	}
	sum := sha256.Sum256(out)
	return invitePrefix + base64.RawURLEncoding.EncodeToString(append(out, sum[:inviteSumLen]...)), nil
}

// ParseInvitation reads a code as somebody may have copied it.
func ParseInvitation(code string) (Invitation, error) {
	var v Invitation
	code = strings.Join(strings.Fields(code), "")
	if len(code) < len(invitePrefix) || !strings.EqualFold(code[:len(invitePrefix)], invitePrefix) {
		return v, ErrInvite
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(strings.TrimPrefix(code[len(invitePrefix):], "//"))
	if err != nil || len(data) < 1+4+InviteSecretLen+memberLen/2+inviteSumLen {
		return v, ErrInvite
	}
	data, check := data[:len(data)-inviteSumLen], data[len(data)-inviteSumLen:]
	if sum := sha256.Sum256(data); !bytes.Equal(sum[:inviteSumLen], check) {
		return v, ErrInvite
	}
	if data[0] != inviteVer {
		return v, errors.New("this invitation is from a newer version")
	}
	v.Expires = int64(binary.BigEndian.Uint32(data[1:]))
	data = data[5:]
	v.Secret, data = data[:InviteSecretLen], data[InviteSecretLen:]
	v.Admin, data = hex.EncodeToString(data[:memberLen/2]), data[memberLen/2:]
	text := func() string {
		if len(data) == 0 || len(data) <= int(data[0]) {
			data = nil
			return ""
		}
		s := string(data[1 : 1+data[0]])
		data = data[1+data[0]:]
		return s
	}
	v.Cluster = text()
	if len(data) == 0 {
		return Invitation{}, ErrInvite
	}
	count := int(data[0])
	data = data[1:]
	for range count {
		v.Addrs = append(v.Addrs, text())
	}
	if len(data) != 0 {
		return Invitation{}, ErrInvite
	}
	if again, err := v.Code(); err != nil || again == "" {
		return Invitation{}, ErrInvite
	}
	return v, nil
}

// InviteKey is what the frames of an invitation are sealed with.
func InviteKey(secret []byte, cluster string) []byte {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(inviteDomain + "\x00" + cluster))
	return mac.Sum(nil)
}

// FrameKey is the fingerprint of the key a frame says it is sealed with, or "".
func FrameKey(frame []byte) string {
	if len(frame) < sealHeadLen || frame[0] != memberMagic {
		return ""
	}
	return hex.EncodeToString(frame[1:sealHeadLen])
}

// HasSession reports whether the answer to f goes under a temporary key.
func (f *Frame) HasSession() bool { return f.session != nil }

// Join asks to be let in, in a frame that proves the member who asks.
type Join struct {
	Nick string `json:"nick,omitempty"`
	Node string `json:"node,omitempty"`
	// Rendezvous says that this is one, and no node.
	Rendezvous bool   `json:"rendezvous,omitempty"`
	Session    string `json:"session"`
}

// Joined answers a Join, under the temporary key that came with it.
type Joined struct {
	// Refused says why not. Nothing else is set then.
	Refused string `json:"refused,omitempty"`
	Role    string `json:"role,omitempty"`
	// First is the pre-shared key from before any change, and Keys are the changes.
	// Bare says that there was none then.
	First string      `json:"first,omitempty"`
	Bare  bool        `json:"bare,omitempty"`
	Keys  []KeyRecord `json:"keys,omitempty"`
	// Admins, Seeds and Peers are how the administrator's node is set up, and whom
	// it knows.
	Admins  []string       `json:"admins,omitempty"`
	Seeds   []string       `json:"seeds,omitempty"`
	Peers   []string       `json:"peers,omitempty"`
	Records []MemberRecord `json:"records,omitempty"`
	Rules   []WriteRule    `json:"rules,omitempty"`
	Private []PrivateRule  `json:"private,omitempty"`
}
