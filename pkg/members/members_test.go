package members

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

func open(t *testing.T, cfg Config) *List {
	t.Helper()
	if cfg.Cluster == "" {
		cfg.Cluster = "c"
	}
	l, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func self(l *List) string { return l.self.Member() }

const alice = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestDecisionsConvergeInAnyOrder(t *testing.T) {
	a := open(t, Config{Admins: []string{Self}, Node: "a"})
	b := open(t, Config{Admins: []string{Self, self(a)}, Node: "b"})
	a.admins[self(b)] = true
	a.index()
	// Both decide about the same member at once.
	ra, err := a.Decide(alice, pb.RoleWriter)
	if err != nil {
		t.Fatal(err)
	}
	rb, _ := b.Decide(alice, pb.RoleRemoved)
	reader := func(order ...pb.MemberRecord) *List {
		l := open(t, Config{Admins: []string{self(a), self(b)}})
		for _, r := range order {
			if _, err := l.Merge([]pb.MemberRecord{r}); err != nil {
				t.Fatal(err)
			}
		}
		return l
	}
	x, y := reader(ra, rb), reader(rb, ra)
	if x.Role(alice) != y.Role(alice) || x.Hash() != y.Hash() || x.Role(alice) == "" {
		t.Errorf("roles %q and %q", x.Role(alice), y.Role(alice))
	}
	// A later decision holds, and an earlier one that arrives again does not.
	a.Merge([]pb.MemberRecord{rb})
	rc, _ := a.Decide(alice, pb.RoleReader)
	x.Merge([]pb.MemberRecord{rc})
	if changed, _ := x.Merge([]pb.MemberRecord{ra, rb, rc}); changed || x.Role(alice) != pb.RoleReader {
		t.Errorf("an old decision came back: %q", x.Role(alice))
	}
}

func TestOnlyAdministratorsAreBelieved(t *testing.T) {
	admin := open(t, Config{Admins: []string{Self}})
	mallory := open(t, Config{Admins: []string{Self}})
	l := open(t, Config{Admins: []string{self(admin)}})
	good, _ := admin.Decide(alice, pb.RoleReader)
	forged := good
	forged.Role = pb.RoleWriter
	forged.Seq++
	own, _ := mallory.Decide(alice, pb.RoleWriter)
	elsewhere := admin.self.SignMember("another cluster", pb.MemberRecord{Member: alice, Role: pb.RoleWriter, Seq: 9})
	selfMade := admin.self.SignMember("c", pb.MemberRecord{Member: self(mallory), Role: pb.RoleAdmin, Seq: 1})
	for what, r := range map[string]pb.MemberRecord{"altered": forged, "by another": own, "for another cluster": elsewhere} {
		if changed, _ := l.Merge([]pb.MemberRecord{r}); changed {
			t.Errorf("a record %s was believed", what)
		}
	}
	l.Merge([]pb.MemberRecord{good, selfMade})
	if l.Role(alice) != pb.RoleReader {
		t.Errorf("role %q", l.Role(alice))
	}
	if l.Role(self(mallory)) != "" {
		t.Error("a record made somebody an administrator")
	}
	if _, err := l.Decide(alice, pb.RoleWriter); !errors.Is(err, ErrNotAdmin) {
		t.Errorf("a node that is no administrator decided: %v", err)
	}
	if _, err := admin.Decide(self(admin), pb.RoleRemoved); err == nil {
		t.Error("an administrator removed itself")
	}
	if _, err := admin.Decide(alice, "owner"); err == nil {
		t.Error("a role nobody knows was given")
	}
}

func TestAnAdministratorNoLongerNamed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.members")
	old, new := open(t, Config{Admins: []string{Self}}), open(t, Config{Admins: []string{Self}})
	for range 5 {
		old.Decide(alice, pb.RoleWriter)
	}
	l := open(t, Config{Path: path, Admins: []string{self(old)}})
	l.Merge(old.Records())
	l = open(t, Config{Path: path, Admins: []string{self(new)}})
	if l.Role(alice) != "" {
		t.Error("the decision still holds")
	}
	// Whatever its number, it does not stand in the way of the new one's.
	new.Decide(alice, pb.RoleReader)
	l.Merge(new.Records())
	if l.Role(alice) != pb.RoleReader {
		t.Errorf("role %q", l.Role(alice))
	}
}

func TestTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "n.members")
	key := vault.New("k")
	l := open(t, Config{Path: path, Admins: []string{Self}, Node: "n"})
	l.Decide(alice, pb.RoleWriter)
	who := self(l)
	again := func(v *vault.Vault) *List {
		t.Helper()
		l := open(t, Config{Path: path, Admins: []string{Self}, Node: "n", Vault: v})
		if self(l) != who || l.Role(alice) != pb.RoleWriter || l.LoadError != "" {
			t.Fatalf("lost: %s, %q, %q", self(l), l.Role(alice), l.LoadError)
		}
		return l
	}
	again(nil)
	again(key) // encrypts it
	data, _ := os.ReadFile(path)
	if !vault.Sealed(data) || strings.Contains(string(data), l.self.Secret()) {
		t.Error("the key can be read")
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode())
	}
	if _, err := Open(Config{Path: path, Cluster: "c"}); !errors.Is(err, vault.ErrLocked) {
		t.Errorf("without the storage key: %v", err)
	}
	again(key)

	os.WriteFile(path, []byte("{"), 0o600)
	l = open(t, Config{Path: path})
	if l.LoadError == "" || self(l) == who {
		t.Error("a damaged file went unnoticed")
	}
	if aside, _ := filepath.Glob(path + ".corrupt-*"); len(aside) != 1 {
		t.Errorf("set aside: %v", aside)
	}
}

func TestNodeIDsAndAddressesHaveOneOwner(t *testing.T) {
	now := time.Unix(1e9, 0)
	l := open(t, Config{Admins: []string{Self}, Node: "mine"})
	l.now = func() time.Time { return now }
	bob := strings.Repeat("b", 32)
	if l.Claim("mine", alice) {
		t.Error("somebody took this node's own id")
	}
	if !l.Claim("n1", alice) || !l.Claim("n1", alice) || l.Claim("n1", bob) {
		t.Error("a node id went to two members")
	}
	l.Wait(Waiting{Member: bob, Node: "n2"})
	l.Decide(bob, pb.RoleWriter)
	if l.Claim("n2", alice) {
		t.Error("the id a member was approved with went to another")
	}
	// The same node after it lost its key: approved again, its id goes along.
	now = now.Add(time.Minute)
	bob2 := strings.Repeat("c", 32)
	l.Wait(Waiting{Member: bob2, Node: "n2"})
	l.Decide(bob2, pb.RoleWriter)
	if !l.Claim("n2", bob2) || l.Claim("n2", bob) {
		t.Error("the id did not follow the approval")
	}

	if !l.At("h:1", alice) || l.At("h:1", bob) {
		t.Error("an address went to two members")
	}
	now = now.Add(addrMemory)
	if l.MemberAt("h:1") != "" || !l.At("h:1", bob) {
		t.Error("an address nobody uses any more is not given up")
	}
}

func TestFindingAMember(t *testing.T) {
	l := open(t, Config{Admins: []string{Self}})
	for _, m := range []string{"abcdef11111111111111111111111111", "abcdef22222222222222222222222222"} {
		l.Wait(Waiting{Member: m})
	}
	for in, ok := range map[string]bool{"abcdef1": true, "ABCD-EF2": true, "abcdef": false, "abc": false, "999999": false} {
		if _, err := l.Decide(in, pb.RoleReader); (err == nil) != ok {
			t.Errorf("%q: %v", in, err)
		}
	}
	if o := l.Overview(); len(o.Waiting) != 0 || len(o.Members) != 3 {
		t.Errorf("%+v", o)
	}
	if _, err := Open(Config{Admins: []string{"nonsense"}}); err == nil {
		t.Error("an administrator that is no member id was taken")
	}
}

func TestTheWaitingListIsBounded(t *testing.T) {
	l := open(t, Config{})
	for i := range maxWaiting + 50 {
		l.Wait(Waiting{Member: strings.Repeat("0", 28) + string(rune('a'+i%26)) + string(rune('a'+i/26))})
	}
	if n := len(l.waiting); n > maxWaiting {
		t.Errorf("%d waiting", n)
	}
}

func TestAFailedSaveIsMadeUpFor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.members")
	blocker := path + ".tmp" // where the file is written first
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Path: path, Admins: []string{Self}}
	l := open(t, cfg)
	if l.Overview().SaveError == "" || l.Flush() {
		t.Error("nothing says that the key is not saved")
	}
	if _, err := l.Decide(alice, pb.RoleWriter); err == nil || l.Role(alice) != "" {
		t.Error("a decision that could not be saved was taken")
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if !l.Flush() || l.Overview().SaveError != "" {
		t.Error("the save was not made up for")
	}
	if again := open(t, cfg); again.Identity().Member() != l.Identity().Member() {
		t.Error("the key changed")
	}
}

func TestARemovalOutlastsAnOlderInvitation(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	l := open(t, Config{Admins: []string{Self}})
	l.now = func() time.Time { return now }
	invited := func(secret string) string {
		i, err := l.Invite(pb.RoleWriter, time.Hour, []byte(secret))
		if err != nil {
			t.Fatal(err)
		}
		return i.ID
	}
	first := invited("0123456789abcdef")
	now = now.Add(time.Second)
	if _, err := l.Decide(alice, pb.RoleRemoved); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Redeem(first, alice, pb.Join{}); err == nil || l.Role(alice) != pb.RoleRemoved {
		t.Errorf("a removed device came back with a code from before: %v", err)
	}
	now = now.Add(time.Second)
	if _, err := l.Redeem(invited("fedcba9876543210"), alice, pb.Join{}); err != nil || l.Role(alice) != pb.RoleWriter {
		t.Errorf("a new code does not count: %v", err)
	}
}
