package diagnostics

import (
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

func TestMembershipFindings(t *testing.T) {
	for want, d := range map[string]Snapshot{
		"This cluster has administrators":     {Members: members.Overview{Self: "me", Invited: "boss"}},
		"This node is waiting to be approved": {Members: members.Overview{Managed: true, Self: "me"}},
		"An administrator removed this node":  {Members: members.Overview{Managed: true, Role: pb.RoleRemoved}},
		"This node is read-only":              {Members: members.Overview{Managed: true, Role: pb.RoleReader}},
		"1 node(s) ask to join": {Members: members.Overview{Managed: true, Role: pb.RoleAdmin, Admin: true,
			Waiting: []members.Waiting{{Member: "x", Nick: "n", Addr: "a:1"}}}},
		"1 member(s) check nobody":            {Members: members.Overview{Managed: true, Role: pb.RoleWriter}, Unchecking: []string{"a:1"}},
		"1 member(s) do not know write rules": {Members: members.Overview{Managed: true, Role: pb.RoleWriter}, Unruled: []string{"a:1"}},
		"2 value(s) here are not by anybody":  {Members: members.Overview{Managed: true, Role: pb.RoleWriter}, Barred: []string{"a", "b"}},
		"1 node(s) use no temporary keys": {Peers: []Peer{{Addr: "a:1"}, {Addr: "b:1"}},
			Links: []pb.Link{{Addr: "a:1", Encrypted: true}, {Addr: "b:1", Encrypted: true, Temporary: true}, {Addr: "gone:1", Encrypted: true}}},
		"member key could not be read": {Members: members.Overview{LoadError: "damaged"}},
	} {
		if got := Report(d, time.Now()); strings.Count(got, want) != 1 {
			t.Errorf("%q is not reported once:\n%s", want, got)
		}
	}
	quiet := Snapshot{Members: members.Overview{Managed: true, Role: pb.RoleWriter}}
	if got := len(Checks(quiet, time.Now())) - len(Checks(Snapshot{}, time.Now())); got != 0 {
		t.Errorf("a cluster in order has %d findings more", got)
	}
}
