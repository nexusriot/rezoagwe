package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/qr"
)

func (c *command) members() (int, error) {
	o, err := c.client.Members()
	if err != nil {
		return exitError, err
	}
	if c.asJSON {
		return exitOK, writeJSON(o)
	}
	fmt.Printf("this node: %s\n", o.Self)
	if !o.Managed {
		fmt.Println("no administrator is set (-admin), so everybody with the pre-shared key belongs")
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, m := range o.Members {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", m.Member, m.Role, strconv.Quote(m.Nick), m.Addr)
	}
	for _, m := range o.Waiting {
		fmt.Fprintf(w, "%s\twaiting\t%s\t%s\n", m.Member, strconv.Quote(m.Nick), m.Addr)
	}
	return exitOK, w.Flush()
}

func (c *command) setMember(role string) (int, error) {
	if len(c.args) != 1 {
		return exitError, errors.New("name one member; `rezoagwectl members` lists them")
	}
	var r pb.MemberRecord
	var err error
	if role == pb.RoleRemoved {
		r, err = c.client.RemoveMember(c.args[0], c.changeKey)
	} else {
		r, err = c.client.SetMember(c.args[0], role)
	}
	if err != nil {
		return exitError, err
	}
	if c.asJSON {
		return exitOK, writeJSON(r)
	}
	fmt.Printf("%s %s: %s\n", r.Member, strconv.Quote(r.Nick), r.Role)
	if role == pb.RoleRemoved && c.changeKey {
		fmt.Println("the pre-shared key was changed too; `rezoagwectl key` shows who has the new one")
	}
	return exitOK, nil
}

func (c *command) invite() (int, error) {
	if len(c.args) != 0 {
		return exitError, errors.New("invite takes no name: the device brings its own")
	}
	role := pb.RoleWriter
	switch {
	case c.readOnly && c.rendezvous:
		return exitError, errors.New("give -read-only or -rendezvous, not both")
	case c.readOnly:
		role = pb.RoleReader
	case c.rendezvous:
		role = pb.RoleRendezvous
	}
	var addrs []string
	for _, a := range strings.Split(c.address, ",") {
		if a = strings.TrimSpace(a); a != "" {
			addrs = append(addrs, a)
		}
	}
	i, err := c.client.Invite(role, c.valid, addrs)
	if err != nil {
		return exitError, err
	}
	if c.asJSON {
		return exitOK, writeJSON(i)
	}
	// On its own on standard output, for a script to take.
	if info, err := os.Stdout.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 && role != pb.RoleRendezvous {
		if code, err := qr.Encode(i.Code); err == nil {
			fmt.Print(code.Terminal())
		}
	}
	fmt.Println(i.Code)
	program := "rezoagwe-discovery"
	if role == pb.RoleRendezvous {
		program = "rezoagwe-bootstrap"
	}
	fmt.Fprintf(os.Stderr, "\ninvitation %s lets in one %s, once, until %s\nuse it in the apps under Join, or with: %s -join CODE\nthis node has to be running then, and reachable at %s\nwhoever has the code can use it: `rezoagwectl uninvite %s` takes it back\n",
		i.ID, i.Role, time.Unix(i.Expires, 0).Format("2006-01-02 15:04"), program, strings.Join(i.Addrs, " or "), i.ID)
	return exitOK, nil
}

func (c *command) invites() (int, error) {
	o, err := c.client.Members()
	if err != nil {
		return exitError, err
	}
	if c.asJSON {
		return exitOK, writeJSON(o.Invites)
	}
	if len(o.Invites) == 0 {
		fmt.Println("no invitations")
		return exitOK, nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, i := range o.Invites {
		state := "open until " + time.Unix(i.Expires, 0).Format("2006-01-02 15:04")
		switch {
		case i.Used != 0:
			state = fmt.Sprintf("used by %s %s", i.Member, strconv.Quote(i.Nick))
		case !i.Open(time.Now()):
			state = "expired"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", i.ID, i.Role, state)
	}
	return exitOK, w.Flush()
}

func (c *command) uninvite() (int, error) {
	if len(c.args) != 1 {
		return exitError, errors.New("name one invitation; `rezoagwectl invites` lists them")
	}
	return exitOK, c.client.CancelInvite(c.args[0])
}

func (c *command) key(get func() (node.KeyStatus, error)) (int, error) {
	k, err := get()
	if err != nil {
		return exitError, err
	}
	if c.asJSON {
		return exitOK, writeJSON(k)
	}
	fmt.Print(k)
	return exitOK, nil
}

func (c *command) signer() (int, error) {
	if len(c.args) != 1 {
		return exitError, errors.New("name one key")
	}
	s, err := c.client.Signature(c.args[0])
	if err != nil {
		return exitError, err
	}
	if c.asJSON {
		return exitOK, writeJSON(s)
	}
	fmt.Println(s)
	return exitOK, nil
}

func (c *command) vouch() (int, error) {
	r, err := c.client.Vouch(c.args)
	if err != nil {
		return exitError, err
	}
	code := exitOK
	if r.Refused > 0 {
		code = exitError
	}
	if c.asJSON {
		return code, writeJSON(r)
	}
	fmt.Println(r)
	return code, nil
}

func (c *command) rules() (int, error) {
	o, err := c.client.Members()
	if err != nil {
		return exitError, err
	}
	if c.asJSON {
		return exitOK, writeJSON(o.Rules)
	}
	if len(o.Rules) == 0 {
		fmt.Println("no write rules: every writer may change every key")
		return exitOK, nil
	}
	nicks := map[string]string{}
	for _, m := range o.Members {
		nicks[m.Member] = m.Nick
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, r := range o.Rules {
		who := []string{}
		for _, m := range r.Writers {
			if m == pb.AnyWriter {
				who = append(who, "anyone")
			} else {
				who = append(who, fmt.Sprintf("%s %s", m, strconv.Quote(nicks[m])))
			}
		}
		if len(who) == 0 {
			who = append(who, "admins")
		}
		fmt.Fprintf(w, "%s\t%s\n", strconv.Quote(r.Prefix), strings.Join(who, ", "))
	}
	return exitOK, w.Flush()
}

func (c *command) setRule() (int, error) {
	if len(c.args) < 2 {
		return exitError, errors.New("give a prefix (\"\" is every key) and who may change it: members, or anyone, admins or off")
	}
	writers, off, err := members.ParseWriters(c.args[1:])
	if err != nil {
		return exitError, err
	}
	r, err := c.client.SetRule(c.args[0], writers, off)
	if err != nil {
		return exitError, err
	}
	if c.asJSON {
		return exitOK, writeJSON(r)
	}
	if off {
		fmt.Printf("%q: no rule any more\n", r.Rule.Prefix)
		return exitOK, nil
	}
	fmt.Printf("%q: rule set\n", r.Rule.Prefix)
	if r.Adopted > 0 {
		fmt.Printf("%d value(s) that others wrote there were signed as this node's, so that they still count\n", r.Adopted)
	}
	return exitOK, nil
}

func (c *command) private() (int, error) {
	if len(c.args) == 0 {
		return c.listPrivate()
	}
	readers, off, err := members.ParseReaders(c.args[1:])
	if err != nil {
		return exitError, err
	}
	r, err := c.client.SetReaders(c.args[0], readers, off)
	if err != nil {
		return exitError, err
	}
	code := exitOK
	if r.Failed > 0 {
		code = exitError
	}
	if c.asJSON {
		return code, writeJSON(r)
	}
	fmt.Println(r)
	return code, nil
}

func (c *command) listPrivate() (int, error) {
	o, err := c.client.Members()
	if err != nil {
		return exitError, err
	}
	if c.asJSON {
		return exitOK, writeJSON(o.Private)
	}
	if len(o.Private) == 0 {
		fmt.Println("nothing is private: every member can read every value")
		return exitOK, nil
	}
	nicks := map[string]string{}
	for _, m := range o.Members {
		nicks[m.Member] = m.Nick
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	for _, p := range o.Private {
		who := []string{}
		for _, m := range p.Readers {
			who = append(who, fmt.Sprintf("%s %s", m, strconv.Quote(nicks[m])))
		}
		if len(who) == 0 {
			who = append(who, "admins")
		}
		here := "not readable here"
		if p.Readable {
			here = "readable here"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", strconv.Quote(p.Prefix), strings.Join(who, ", "), here)
	}
	return exitOK, w.Flush()
}
