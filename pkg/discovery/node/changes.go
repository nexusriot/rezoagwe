package node

import "sync"

// Change names a part of a node that is not as it was.
type Change string

const (
	ChangeKV       Change = "kv"
	ChangePeers    Change = "peers" // and members
	ChangeChat     Change = "chat"
	ChangeActivity Change = "activity"
)

// changes passes the events of a node on to its front end and to whoever else
// follows it.
type changes struct {
	front Events

	mu        sync.Mutex
	followers map[*Follower]struct{}
}

// Follower collects what changed until it is asked.
type Follower struct {
	// C has a value while there is something to take.
	C chan struct{}

	from    *changes
	pending map[Change]bool // under from.mu
}

// Follow tells what changes from now on. The follower has to be closed.
func (n *Node) Follow() *Follower {
	f := &Follower{C: make(chan struct{}, 1), from: n.changes, pending: map[Change]bool{}}
	n.changes.mu.Lock()
	n.changes.followers[f] = struct{}{}
	n.changes.mu.Unlock()
	return f
}

// Take returns what changed since the last time, in a fixed order.
func (f *Follower) Take() (out []Change) {
	f.from.mu.Lock()
	defer f.from.mu.Unlock()
	for _, c := range []Change{ChangeKV, ChangePeers, ChangeChat, ChangeActivity} {
		if f.pending[c] {
			out = append(out, c)
		}
	}
	clear(f.pending)
	return out
}

func (f *Follower) Close() {
	f.from.mu.Lock()
	delete(f.from.followers, f)
	f.from.mu.Unlock()
}

func (c *changes) tell(what Change) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for f := range c.followers {
		f.pending[what] = true
		select {
		case f.C <- struct{}{}:
		default:
		}
	}
}

func (c *changes) KVChanged()       { c.tell(ChangeKV); c.front.KVChanged() }
func (c *changes) PeersChanged()    { c.tell(ChangePeers); c.front.PeersChanged() }
func (c *changes) ChatChanged()     { c.tell(ChangeChat); c.front.ChatChanged() }
func (c *changes) ActivityChanged() { c.tell(ChangeActivity); c.front.ActivityChanged() }
