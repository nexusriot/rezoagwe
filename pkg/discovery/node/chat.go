package node

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

func (n *Node) appendChat(e pb.ChatEntry) {
	if e.TS == 0 {
		e.TS = time.Now().Unix()
	}
	n.Model.AppendChat(e)
	n.ev.ChatChanged()
}

// system records a local-only notice (joins, renames, command output). System
// lines are part of the chat log — they are what makes the pane readable — but
// they carry no sender.
func (n *Node) system(format string, args ...interface{}) {
	n.appendChat(pb.ChatEntry{Text: fmt.Sprintf(format, args...), Kind: pb.ChatSystem})
}

func (n *Node) announceJoin(addr, nick string) {
	if nick == "" {
		n.system("%s joined", addr)
		return
	}
	n.system("%s (%s) joined", nick, addr)
}

func (n *Node) announceLeave(addr, nick string) {
	if nick == "" {
		n.system("%s left", addr)
		return
	}
	n.system("%s (%s) left", nick, addr)
}

// SendChat broadcasts a message to every peer and records it locally.
func (n *Node) SendChat(text string) {
	n.sendChatMessage(text, false)
}

// SendAction broadcasts a /me emote.
func (n *Node) SendAction(text string) {
	n.sendChatMessage(text, true)
}

func (n *Node) sendChatMessage(text string, action bool) {
	m := pb.ChatMessage{
		Sender: n.cfg.AdvertiseAddr,
		Nick:   n.Model.Nick(),
		Text:   text,
		TS:     time.Now().Unix(),
		Action: action,
		Seq:    n.Model.NextChatSeq(),
		Node:   n.Model.NodeID,
	}
	kind := pb.ChatMsg
	if action {
		kind = pb.ChatAction
	}
	// The sequence goes into the log as well as onto the wire: this node is
	// the only one that can answer a ChatPull for its own Seq 7, and it
	// answers it out of here.
	n.Members.Identity().SignChat(&m)
	n.appendChat(pb.ChatEntry{
		TS: m.TS, Sender: m.Sender, Nick: m.Nick, Text: text, Kind: kind, Seq: m.Seq, Node: m.Node,
		Key: m.Key, Sig: m.Sig,
	})
	n.broadcast(pb.KindChat, m)
}

// pullChatGaps asks each author for the lines of its own that never arrived.
//
// It rides the gossip tick rather than firing on the gap itself: a missing
// sequence is most often a reordering that resolves on its own within
// milliseconds, and asking immediately would turn every reorder into a
// round trip.
func (n *Node) pullChatGaps() {
	plans, lost := n.chatGaps.PullPlans(n.Model.HasPeer, func(author, addr string) bool { return n.historian(author, addr) != "" })
	if lost > 0 {
		n.Metrics.ChatLost.Add(uint64(lost))
		n.logActivity("gave up on %d chat line(s) this node missed: nobody here has them", lost)
	}
	for _, plan := range plans {
		if len(plan.Seqs) > 0 {
			n.Metrics.ChatPullsSent.Add(1)
			n.send(plan.Addr, pb.KindChatPull, pb.ChatPull{From: n.cfg.AdvertiseAddr, Seqs: plan.Seqs})
		}
		if len(plan.Others) > 0 {
			n.Metrics.ChatPullsSent.Add(1)
			n.send(n.historian(plan.Author, plan.Addr), pb.KindChatPull,
				pb.ChatPull{From: n.cfg.AdvertiseAddr, Seqs: plan.Others, Author: plan.Author})
		}
	}
}

// historian is a peer, any one, that can be asked for the lines of an author.
// Lines are asked for by node id, so there is none for an author without.
func (n *Node) historian(author, addr string) string {
	if author == addr {
		return ""
	}
	peers := n.Model.GetNodes()
	n.rndMu.Lock()
	n.rnd.Shuffle(len(peers), func(i, j int) { peers[i], peers[j] = peers[j], peers[i] })
	n.rndMu.Unlock()
	for _, p := range peers {
		if _, can := n.peerCan(p, pb.CapHistory); can && p != addr {
			return p
		}
	}
	return ""
}

// answerForAuthor passes on lines of another author, as they were signed.
func (n *Node) answerForAuthor(req pb.ChatPull) {
	reply := pb.ChatBacklog{From: n.cfg.AdvertiseAddr, Author: req.Author}
	for _, e := range n.Model.ChatOf(req.Author, req.Seqs) {
		reply.Messages = append(reply.Messages, e.Message())
	}
	if len(reply.Messages) > 0 {
		n.Metrics.ChatPullsServed.Add(1)
		n.send(req.From, pb.KindChatBacklog, reply)
	}
}

// takeForAuthor takes lines of an author from somebody else, if they are missing
// here and prove themselves. Without administrators that means the key which the
// author is known by: at its address, or on a line that is already here.
func (n *Node) takeForAuthor(reply pb.ChatBacklog) {
	known := ""
	for _, m := range reply.Messages {
		if m.Node == "" || m.Node != reply.Author || !n.chatGaps.Waiting(m.Node, m.Seq) {
			n.Metrics.ChatUnsolicited.Add(1)
			continue
		}
		author := m.Author()
		if n.Members.Managed() {
			if !n.Members.Wrote(m.Node, author) {
				n.Metrics.MemberDrops.Add(1)
				continue
			}
		} else {
			if known == "" {
				if known = n.Model.ChatMember(m.Node); known == "" {
					known = n.Members.MemberAt(model.NormalizeAddr(n.Model.AddrOfID(m.Node)))
				}
			}
			if author == "" || author != known {
				n.Metrics.ChatUnsolicited.Add(1)
				n.logActivity("ignored a chat line that %s says is by %s: it does not prove it",
					n.peerName(reply.From), n.Model.WriterName(m.Node))
				continue
			}
		}
		n.acceptChat(m)
	}
}

// ChatGaps reports what each author's stream looks like from here: lines still
// being asked for, lines given up on, and lines a pull recovered.
func (n *Node) ChatGaps() []ChatGapStat {
	stats := n.chatGaps.Stats()
	for i := range stats {
		stats[i].Nick = n.Model.NickOf(stats[i].Addr)
	}
	return stats
}

// searchChat shows the newest lines of the history that hold a text. What a
// search showed before is no part of the next one's answer.
func (n *Node) searchChat(text string) {
	const most = 20
	var found []string
	for before := ""; len(found) <= most; {
		lines, next, err := n.Model.ChatPage(before, text, 200)
		if err != nil {
			break
		}
		for i := len(lines) - 1; i >= 0 && len(found) <= most; i-- {
			if e := lines[i]; e.Kind != pb.ChatSystem {
				found = append(found, fmt.Sprintf("%s <%s> %s", time.Unix(e.TS, 0).Format("2006-01-02 15:04"), n.senderOf(e), e.Text))
			}
		}
		if before = next; before == "" {
			break
		}
	}
	if len(found) == 0 {
		n.system("nothing here holds %q", preview(text))
		return
	}
	more := ""
	if len(found) > most {
		found, more = found[:most], fmt.Sprintf(", the newest %d", most)
	}
	n.system("lines with %q%s:", preview(text), more)
	for i := len(found) - 1; i >= 0; i-- {
		n.system("%s", found[i])
	}
}

func (n *Node) senderOf(e pb.ChatEntry) string {
	if e.Nick != "" {
		return e.Nick
	}
	return e.Sender
}

// SendDM delivers a message to one peer only, addressed by nickname or
// address.
func (n *Node) SendDM(target, text string) error {
	addr := n.resolvePeer(target)
	if addr == "" {
		return fmt.Errorf("no such peer: %s", target)
	}
	m := pb.ChatMessage{
		Sender: n.cfg.AdvertiseAddr,
		Nick:   n.Model.Nick(),
		Text:   text,
		TS:     time.Now().Unix(),
		To:     addr,
	}
	n.send(addr, pb.KindDirectMessage, m)
	n.appendChat(pb.ChatEntry{
		TS:     m.TS,
		Sender: n.cfg.AdvertiseAddr,
		Nick:   m.Nick,
		Text:   text,
		Kind:   pb.ChatDirect,
		To:     addr,
	})
	return nil
}

// resolvePeer maps a nickname or an address to a known peer address.
func (n *Node) resolvePeer(target string) string {
	if n.Model.HasPeer(target) {
		return target
	}
	for _, addr := range n.Model.GetNodes() {
		if strings.EqualFold(n.Model.NickOf(addr), target) {
			return addr
		}
	}
	return ""
}

// SetNick renames this node and tells the cluster.
func (n *Node) SetNick(nick string) {
	prev := n.Model.SetOwnNick(nick)
	n.system("%s is now known as %s", prev, nick)
	n.helloAllPeers()
	n.SendChat(fmt.Sprintf("(was %s)", prev))
}

// Submit handles one line of chat input, including slash commands. Commands
// live here rather than in a front end so the TUI, the HTTP gateway and the
// Android app all understand the same vocabulary.
func (n *Node) Submit(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	if !strings.HasPrefix(text, "/") {
		n.SendChat(text)
		return
	}
	cmd, rest := split2(text[1:])
	switch strings.ToLower(cmd) {
	case "help", "?":
		n.system("commands: /nick <name>  /me <text>  /msg <peer> <text>  /peers  " +
			"/keys  /get <key>  /set <key> <value>  /setttl <key> <seconds> <value>  /del <key>  " +
			"/incr <key> [amount]  /sadd <key> <element>  /srem <key> <element>  /hset <key> <field> <value>  /hdel <key> <field>  /confirm <key>  /search <text>  /members  /approve <member> [reader]  /remove <member> [key]  /invite [reader|rendezvous]  /invites  /uninvite <id>  /key  /changekey  /rules  /rule <prefix> <member…|anyone|admins|off>  /private [<prefix> <member…|admins|off>]  /vouch")
	case "nick":
		if rest == "" {
			n.system("usage: /nick <name>")
			return
		}
		n.SetNick(rest)
	case "me":
		if rest == "" {
			n.system("usage: /me <text>")
			return
		}
		n.SendAction(rest)
	case "msg", "dm":
		target, body := split2(rest)
		if target == "" || body == "" {
			n.system("usage: /msg <peer> <text>")
			return
		}
		if err := n.SendDM(target, body); err != nil {
			n.system("%s", err)
		}
	case "peers":
		peers := n.Model.GetNodes()
		if len(peers) == 0 {
			n.system("no peers known")
			return
		}
		sort.Strings(peers)
		var b strings.Builder
		for i, p := range peers {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(n.peerName(p))
			if nick := n.Model.NickOf(p); nick != "" {
				fmt.Fprintf(&b, " (%s)", p)
			}
		}
		n.system("peers: %s", b.String())
	case "keys":
		entries := n.Model.Store.Entries()
		if len(entries) == 0 {
			n.system("store is empty")
			return
		}
		keys := make([]string, 0, len(entries))
		for _, e := range entries {
			keys = append(keys, e.Key)
		}
		n.system("keys: %s", strings.Join(keys, ", "))
	case "get":
		if rest == "" {
			n.system("usage: /get <key>")
			return
		}
		if e, ok := n.Entry(rest); ok {
			n.system("%s = %s", rest, ShownValue(e))
		} else {
			n.system("%s is not set", rest)
		}
	case "set":
		key, value := split2(rest)
		if key == "" {
			n.system("usage: /set <key> <value>")
			return
		}
		if _, err := n.Set(key, value, 0); err != nil {
			n.system("%s was not set: %s", preview(key), err)
			return
		}
		n.system("set %s", key)
	case "setttl":
		key, remainder := split2(rest)
		secs, value := split2(remainder)
		ttl, err := strconv.Atoi(secs)
		if key == "" || err != nil || ttl <= 0 {
			n.system("usage: /setttl <key> <seconds> <value>")
			return
		}
		if _, err := n.Set(key, value, time.Duration(ttl)*time.Second); err != nil {
			n.system("%s was not set: %s", preview(key), err)
			return
		}
		n.system("set %s (expires in %ds)", key, ttl)
	case "incr":
		key, by := split2(rest)
		delta := int64(1)
		var err error
		if by != "" {
			delta, err = strconv.ParseInt(by, 10, 64)
		}
		if key == "" || err != nil {
			n.system("usage: /incr <key> [amount]")
			return
		}
		e, err := n.Increment(key, delta)
		n.reportTyped(key, e, err)
	case "sadd":
		key, elem := split2(rest)
		if key == "" || elem == "" {
			n.system("usage: /sadd <key> <element>")
			return
		}
		e, err := n.AddElement(key, elem)
		n.reportTyped(key, e, err)
	case "srem":
		key, elem := split2(rest)
		if key == "" || elem == "" {
			n.system("usage: /srem <key> <element>")
			return
		}
		e, err := n.RemoveElement(key, elem)
		n.reportTyped(key, e, err)
	case "hset":
		key, more := split2(rest)
		name, value := split2(more)
		if key == "" || name == "" {
			n.system("usage: /hset <key> <field> <value>")
			return
		}
		e, err := n.SetField(key, name, value)
		n.reportTyped(key, e, err)
	case "hdel":
		key, name := split2(rest)
		if key == "" || name == "" {
			n.system("usage: /hdel <key> <field>")
			return
		}
		e, err := n.RemoveField(key, name)
		n.reportTyped(key, e, err)
	case "confirm":
		if rest == "" {
			n.system("usage: /confirm <key>")
			return
		}
		go func() { // it waits for peers
			if c, ok := n.ConfirmKey(rest, ConfirmOptions{}); ok {
				n.system("%s: %s", preview(rest), c)
			} else {
				n.system("%s is not set", preview(rest))
			}
		}()
	case "search":
		if rest == "" {
			n.system("usage: /search <text>")
			return
		}
		n.searchChat(rest)
	case "del", "delete":
		if rest == "" {
			n.system("usage: /del <key>")
			return
		}
		if _, err := n.Delete(rest); err != nil {
			n.system("%s was not deleted: %s", preview(rest), err)
			return
		}
		n.system("deleted %s", rest)
	case "members":
		n.describeMembers()
	case "approve", "remove":
		member, role := split2(rest)
		if role == "" {
			role = pb.RoleWriter
		}
		withKey := false
		if cmd = strings.ToLower(cmd); cmd == "remove" {
			withKey = role == "key"
			if !withKey && role != pb.RoleWriter {
				member = ""
			}
			role = pb.RoleRemoved
		}
		if member == "" || role == pb.RoleRemoved && cmd == "approve" {
			n.system("usage: /approve <member> [reader], or /remove <member> [key] (key also changes the pre-shared key)")
			return
		}
		var r pb.MemberRecord
		var err error
		if role == pb.RoleRemoved {
			r, err = n.RemoveMember(member, withKey)
		} else {
			r, err = n.SetMember(member, role)
		}
		if err != nil {
			n.system("nothing was changed: %s", err)
			return
		}
		n.system("%s %s is now: %s", preview(r.Nick), r.Member, r.Role)
	case "invite":
		i, err := n.Invite(strings.ToLower(rest), 0, nil)
		if err != nil {
			n.system("nothing was changed: %s", err)
			return
		}
		// Not here: other members are given these lines with the chat history.
		n.logActivity("the code of invitation %s: %s", i.ID, i.Code)
		n.system("invitation %s lets in one %s, once, until %s; its code is in the activity feed", i.ID, i.Role,
			time.Unix(i.Expires, 0).Format("2006-01-02 15:04"))
	case "invites":
		list := n.Members.Overview().Invites
		if len(list) == 0 {
			n.system("no invitations")
		}
		for _, i := range list {
			switch {
			case i.Used != 0:
				n.system("%s  %s  used by %s", i.ID, i.Role, preview(i.Nick))
			case i.Open(time.Now()):
				n.system("%s  %s  open until %s", i.ID, i.Role, time.Unix(i.Expires, 0).Format("2006-01-02 15:04"))
			default:
				n.system("%s  %s  expired", i.ID, i.Role)
			}
		}
	case "uninvite":
		if err := n.CancelInvite(rest); err != nil {
			n.system("nothing was changed: %s", err)
			return
		}
		n.system("invitation %s cannot be used any more", rest)
	case "key", "changekey":
		status := n.KeyStatus()
		if strings.EqualFold(cmd, "changekey") {
			var err error
			if status, err = n.ChangeKey(); err != nil {
				n.system("nothing was changed: %s", err)
				return
			}
		}
		for _, line := range strings.Split(strings.TrimSpace(status.String()), "\n") {
			n.system("%s", line)
		}
	case "rules":
		n.describeRules()
	case "rule":
		words := strings.Fields(rest)
		if len(words) < 2 {
			n.system("usage: /rule <prefix> <member…|anyone|admins|off>; the prefix * is every key")
			return
		}
		prefix := words[0]
		if prefix == "*" {
			prefix = "" // a line cannot show an empty word
		}
		writers, off, err := members.ParseWriters(words[1:])
		if err == nil {
			var r RuleReport
			if r, err = n.SetRule(prefix, writers, off); err == nil && r.Adopted > 0 {
				n.system("%d value(s) that others wrote there were signed as this node's, so that they still count", r.Adopted)
			}
		}
		if err != nil {
			n.system("nothing was changed: %s", err)
			return
		}
		n.describeRules()
	case "vouch":
		r, err := n.Vouch(nil)
		if err != nil {
			n.system("nothing was signed: %s", err)
			return
		}
		n.system("%s", r)
	case "private":
		if rest == "" {
			n.describePrivate()
			return
		}
		prefix, who := split2(rest)
		readers, off, err := members.ParseReaders(strings.Fields(who))
		if err == nil {
			var r ReadersReport
			if r, err = n.SetReaders(prefix, readers, off); err == nil {
				n.system("%s", r)
			}
		}
		if err != nil {
			n.system("%s", err)
		}
	default:
		n.system("unknown command: /%s (try /help)", cmd)
	}
}

// reportTyped answers a command that operated on a counter or a set.
func (n *Node) describeMembers() {
	o := n.Members.Overview()
	n.system("this node is member %s", o.Self)
	if !o.Managed {
		n.system("no administrator is set (-admin), so everybody with the pre-shared key belongs")
	}
	for _, m := range o.Members {
		n.system("%s  %s  %s", m.Member, m.Role, preview(m.Nick))
	}
	for _, w := range o.Waiting {
		n.system("%s  waiting  %s (%s)", w.Member, preview(w.Nick), w.Addr)
	}
}

func (n *Node) describeRules() {
	rules := n.Members.Overview().Rules
	if len(rules) == 0 {
		n.system("no write rules: every writer may change every key")
	}
	for _, r := range rules {
		n.system("keys that start with %q: %s", preview(r.Prefix), n.Members.WritersOf(r))
	}
}

func (n *Node) describePrivate() {
	rules := n.Members.Overview().Private
	if len(rules) == 0 {
		n.system("nothing is private: every member can read every value")
	}
	for _, r := range rules {
		n.system("values under %q: only %s can read them", preview(r.Prefix), n.Members.ReadersOf(pb.PrivateRule{Readers: r.Readers}))
	}
}

// ShownValue is what to show a person of an entry.
func ShownValue(e model.Entry) string {
	if e.Private == model.PrivateLocked {
		return "(private: this node is not one of its readers)"
	}
	return pb.DescribeValue(e.Value)
}

func (n *Node) reportTyped(key string, e model.Entry, err error) {
	switch {
	case err != nil:
		n.system("%s was not changed: %s", preview(key), err)
	case e.Key == "":
		n.system("%s is not set", key)
	default:
		n.system("%s = %s", key, pb.DescribeValue(e.Value))
	}
}

// split2 splits off the first whitespace-delimited word.
func split2(s string) (string, string) {
	s = strings.TrimSpace(s)
	i := strings.IndexAny(s, " \t")
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimSpace(s[i+1:])
}
