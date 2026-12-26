package node

import (
	"encoding/json"
	"errors"
	"net"
	"sort"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/nexusriot/rezoagwe/pkg/discovery/diagnostics"
	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

// maxQueuedRepairs caps the keys waiting for one peer. What does not fit is
// found again by a later anti-entropy round.
const maxQueuedRepairs = 1024

// repairQueues sends repairs, each peer's from a queue and a goroutine of its
// own, so that one peer taking its time costs the others nothing.
//
// Keys are queued rather than entries: a queue holds no values, a key asked for
// twice is sent once, and what is sent is the entry as it is by then.
type repairQueues struct {
	mu     sync.Mutex
	peers  map[string]*repairQueue
	closed bool

	// rate is the most bytes a second all queues together may send, 0 for no
	// limit. One frame may overdraw tokens, and the next waits until that is
	// paid off, so frames larger than a second's worth still go.
	rate   float64
	tokens float64
	filled time.Time
	// turn is the share of the queue sent from last; one that starts sending
	// starts there, not at zero, or it would be owed all it never asked for.
	turn float64
}

type repairQueue struct {
	addr string
	keys []queuedKey
	held map[string]bool // queued, or being sent
	// share is the bytes this queue has been granted; the lowest goes next.
	share     float64
	waiting   bool // for its turn
	running   bool
	cancelled chan struct{}
	conn      net.Conn // the stream being written, for cancelling

	since    time.Time // when it last started sending
	oldest   time.Time // when the first key of the frame being sent was queued
	runBytes uint64
	bps      float64 // of the last run
	bytes    uint64
	deferred uint64
	failed   uint64
}

type queuedKey struct {
	key string
	at  time.Time
}

func newRepairQueues(rate int) *repairQueues {
	return &repairQueues{
		peers: make(map[string]*repairQueue), rate: float64(rate),
		filled: time.Now(),
	}
}

// queueRepair puts keys in line for a peer.
func (n *Node) queueRepair(addr string, keys []string) {
	if left := n.repairs.add(n, addr, keys); left > 0 {
		n.Metrics.AEDeferred.Add(uint64(left))
		// Not under the lock: whoever is told may ask for the queues.
		n.logActivity("repair queue for %s is full; %d entr%s left for a later round",
			n.peerName(addr), left, plural(left))
	}
}

// add returns how many keys did not fit.
func (r *repairQueues) add(n *Node, addr string, keys []string) (left int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || addr == "" || len(keys) == 0 {
		return 0
	}
	q := r.peers[addr]
	if q == nil {
		q = &repairQueue{addr: addr, held: map[string]bool{}, cancelled: make(chan struct{})}
		r.peers[addr] = q
	}
	now := time.Now()
	for _, k := range keys {
		switch {
		case q.held[k]:
		case len(q.held) >= maxQueuedRepairs:
			left++
		default:
			q.held[k] = true
			q.keys = append(q.keys, queuedKey{k, now})
		}
	}
	q.deferred += uint64(left)
	if !q.running && len(q.keys) > 0 {
		q.running, q.since, q.runBytes = true, now, 0
		q.share = max(q.share, r.turn)
		n.loop(func() { n.runRepairs(q) })
	}
	return left
}

// cancel drops what is queued for a peer, and cuts off what is being sent.
func (r *repairQueues) cancel(addr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if q := r.peers[addr]; q != nil {
		r.drop(q)
	}
}

// close cancels everything, for good.
func (r *repairQueues) close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	for _, q := range r.peers {
		r.drop(q)
	}
}

func (r *repairQueues) drop(q *repairQueue) {
	delete(r.peers, q.addr)
	close(q.cancelled)
	if q.conn != nil {
		q.conn.Close()
	}
}

func (q *repairQueue) isCancelled() bool {
	select {
	case <-q.cancelled:
		return true
	default:
		return false
	}
}

// runRepairs sends one peer's queue until it is empty.
func (n *Node) runRepairs(q *repairQueue) {
	r := n.repairs
	var noStreams time.Time // until when the peer takes no connection
	for {
		batch, keys, more := n.nextRepairs(q)
		for _, kind := range []pb.MessageKind{pb.KindKVBatch, pb.KindTyped} {
			var updates []pb.KVUpdate
			for _, u := range batch {
				// Typed values travel under a kind of their own (pb.KindTyped).
				if (u.Type != "") == (kind == pb.KindTyped) {
					updates = append(updates, u)
				}
			}
			if len(updates) == 0 || q.isCancelled() {
				continue
			}
			// One frame, unless this peer may be from before encryption. None
			// when it is and every value here is binary: it cannot take them.
			pkts := n.framesFor(n.codec.Message(kind, pb.KVBatch{Updates: updates}), q.addr, kind)
			sent, ok := 0, len(pkts) == 0
			for _, pkt := range pkts {
				if len(pkt) > transport.MaxDatagramPayload && time.Now().Before(noStreams) {
					continue
				}
				if !r.take(q, len(pkt)) {
					return
				}
				if n.sendRepair(q, kind, pkt, &noStreams) {
					ok = true
					sent += len(pkt)
				}
			}
			r.mu.Lock()
			if ok {
				q.bytes += uint64(sent)
				q.runBytes += uint64(sent)
				n.Metrics.RepairBytes.Add(uint64(sent))
			} else {
				q.failed += uint64(len(updates))
			}
			r.mu.Unlock()
		}
		r.mu.Lock()
		for _, k := range keys {
			delete(q.held, k)
		}
		if took := time.Since(q.since).Seconds(); took > 0 {
			q.bps = float64(q.runBytes) / took
		}
		if !more && len(q.keys) == 0 || q.isCancelled() {
			q.running = false
			if !n.Model.HasPeer(q.addr) && !q.isCancelled() {
				r.drop(q) // no departure will
			}
			r.mu.Unlock()
			return
		}
		r.mu.Unlock()
	}
}

// nextRepairs takes one frame's worth of keys off a queue and reads what the
// store holds for them now.
func (n *Node) nextRepairs(q *repairQueue) (batch []pb.KVUpdate, keys []string, more bool) {
	r := n.repairs
	n.limitsMu.Lock()
	limits := n.peerLimits[q.addr]
	n.limitsMu.Unlock()
	size := 0
	for len(keys) < batchEntries {
		r.mu.Lock()
		if len(q.keys) == 0 {
			r.mu.Unlock()
			return batch, keys, false
		}
		key := q.keys[0].key // nothing else takes keys off the queue
		if len(keys) == 0 {
			q.oldest = q.keys[0].at
		}
		r.mu.Unlock()
		found := n.provable(n.Model.Store.UpdatesFor([]string{key}))
		for _, u := range found {
			if u.Action == pb.KVSet && limits.MaxValueBytes > 0 && len(u.Value) > limits.MaxValueBytes {
				continue // the peer would refuse it
			}
			encoded, _ := json.Marshal(u)
			if len(batch) > 0 && size+len(encoded)+1 > batchBytes {
				return batch, keys, true
			}
			size += len(encoded) + 1
			batch = append(batch, u)
		}
		r.mu.Lock()
		q.keys = q.keys[1:]
		r.mu.Unlock()
		keys = append(keys, key)
	}
	return batch, keys, true
}

// take waits until a queue may send size bytes. It returns false if the queue
// was cancelled first.
//
// Of the queues waiting, the one that has been granted the fewest bytes goes
// first, so a peer that needs large values gets no more than one that does not.
func (r *repairQueues) take(q *repairQueue, size int) bool {
	for {
		r.mu.Lock()
		wait := r.grant(q, float64(size), time.Now())
		r.mu.Unlock()
		if wait == 0 {
			return !q.isCancelled()
		}
		select {
		case <-q.cancelled:
			return false
		case <-time.After(wait):
		}
	}
}

// grant gives a queue its turn, or says when to ask again.
func (r *repairQueues) grant(q *repairQueue, size float64, now time.Time) time.Duration {
	if r.rate <= 0 {
		return 0
	}
	// A tenth of a second is the most that builds up while nothing is sent.
	r.tokens = min(r.rate/10, r.tokens+r.rate*now.Sub(r.filled).Seconds())
	r.filled = now
	q.waiting = true
	if r.tokens <= 0 {
		return max(time.Duration(-r.tokens/r.rate*float64(time.Second)), time.Millisecond)
	}
	for _, other := range r.peers {
		if other != q && other.waiting && other.share < q.share {
			return 2 * time.Millisecond // it is about to wake and take its turn
		}
	}
	q.waiting = false
	r.turn = q.share
	q.share += size
	r.tokens -= size
	return 0
}

// noStreamsFor is how long large entries are skipped for a peer that would not
// take a connection. Each attempt can cost the whole dial timeout, and what fits
// a datagram must not wait for that. A later round finds the skipped ones again.
const noStreamsFor = 30 * time.Second

// sendRepair sends one frame and reports whether it left.
func (n *Node) sendRepair(q *repairQueue, kind pb.MessageKind, pkt []byte, noStreams *time.Time) bool {
	err := n.tr.Send(q.addr, pkt)
	if errors.Is(err, transport.ErrPacketTooLarge) && n.tr.StreamsAvailable() {
		conn, dialErr := n.tr.Dial(q.addr)
		if dialErr != nil {
			*noStreams = time.Now().Add(noStreamsFor)
		} else {
			if n.writeRepair(q, conn, kind, pkt) {
				return true
			}
			if q.isCancelled() {
				return false
			}
		}
	}
	if err != nil {
		n.Metrics.SendFailed(model.NormalizeAddr(q.addr), kind, err, time.Now().Unix())
		log.Debugf("send %s to %s: %s", kind, q.addr, err)
		return false
	}
	n.Metrics.SentTo(model.NormalizeAddr(q.addr), kind, len(pkt))
	return true
}

func (n *Node) writeRepair(q *repairQueue, conn net.Conn, kind pb.MessageKind, pkt []byte) bool {
	defer conn.Close()
	r := n.repairs
	r.mu.Lock()
	if q.isCancelled() {
		r.mu.Unlock()
		return false
	}
	q.conn = conn
	r.mu.Unlock()
	err := transport.WriteFrameTo(conn, streamTimeout, pkt)
	r.mu.Lock()
	q.conn = nil
	r.mu.Unlock()
	if err != nil {
		if !q.isCancelled() {
			n.Metrics.StreamErrors.Add(1)
			log.Debugf("stream write %s to %s: %s", kind, q.addr, err)
		}
		return false
	}
	n.Metrics.SentTo(model.NormalizeAddr(q.addr), kind, len(pkt))
	return true
}

// Repairs describes the queues, by address.
func (n *Node) Repairs() []diagnostics.Repair {
	r := n.repairs
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	out := make([]diagnostics.Repair, 0, len(r.peers))
	for _, q := range r.peers {
		d := diagnostics.Repair{
			Addr: q.addr, Queued: len(q.held), Bytes: q.bytes, BytesPerSec: uint64(q.bps),
			Deferred: q.deferred, Failed: q.failed,
		}
		if q.running {
			if !q.oldest.IsZero() {
				d.OldestSec = int64(now.Sub(q.oldest).Seconds())
			}
			if took := now.Sub(q.since).Seconds(); took > 0 {
				d.BytesPerSec = uint64(float64(q.runBytes) / took)
			}
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Addr < out[j].Addr })
	return out
}

// queuedRepairs is how many entries wait for all peers together.
func (r *repairQueues) queued() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	total := 0
	for _, q := range r.peers {
		total += len(q.held)
	}
	return total
}
