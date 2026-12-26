package proto

import (
	"crypto/rand"
	"encoding/base64"
	"strconv"
)

// An administrator can change the pre-shared key while the cluster runs. The new
// key is a KeyRecord they signed. Each node that has it says so in its Hello, and
// hands it to every member that says it does not, under that member's temporary
// key. So nobody who was removed gets it, whatever they record.
//
// A member that was away proves with its own key that it belongs, and is given the
// new one. That is why nodes go on opening frames of the keys replaced last.

const keyDomain = "rezoagwe/key/v1"

// MaxOlderKeys is how many replaced keys a node goes on opening frames of. A member
// that was away for more changes than this has to be invited again.
const MaxOlderKeys = 4

// KeyRecord is a pre-shared key an administrator made. Like a MemberRecord it
// proves itself.
type KeyRecord struct {
	Seq uint64 `json:"seq"`
	Key string `json:"key"`
	At  int64  `json:"at"`
	By  string `json:"by"`
	Sig string `json:"sig"`
}

func (r KeyRecord) signedParts(cluster string) [][]byte {
	return fields(cluster, strconv.FormatUint(r.Seq, 10), r.Key, strconv.FormatInt(r.At, 10))
}

// SignKey makes r a decision of this identity.
func (i *Identity) SignKey(cluster string, r KeyRecord) KeyRecord {
	r.By = base64.StdEncoding.EncodeToString(i.public)
	r.Sig = base64.StdEncoding.EncodeToString(i.sign(keyDomain, r.signedParts(cluster)...))
	return r
}

// Admin is the member who signed the record, or "" if nobody verifiably did.
func (r KeyRecord) Admin(cluster string) string {
	return signer(r.By, r.Sig, keyDomain, r.signedParts(cluster)...)
}

// Newer reports whether r replaces o, the way MemberRecord.Newer does.
func (r KeyRecord) Newer(o KeyRecord) bool {
	if r.Seq != o.Seq {
		return r.Seq > o.Seq
	}
	return r.Sig > o.Sig
}

// NewPSK makes a pre-shared key nobody can guess.
func NewPSK() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// Keys hands over pre-shared keys, newest first. It only travels under temporary
// keys.
type Keys struct {
	From    string      `json:"from"`
	Records []KeyRecord `json:"records"`
}

// KeyState names a pre-shared key without giving it away.
type KeyState struct {
	Seq uint64 `json:"seq"`
	ID  string `json:"id"` // its fingerprint
}
