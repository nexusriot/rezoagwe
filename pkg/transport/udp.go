package transport

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

// maxDatagram is the largest datagram we are willing to read. Anything larger
// cannot be sent over UDP anyway.
const maxDatagram = 65535

// DialTimeout bounds a stream dial so an unreachable peer cannot stall the
// caller (state sync runs on a background goroutine, but a joiner waits on it).
// Exported because it is the cost a caller pays per unreachable peer, which is
// what the fan-out in broadcast exists to avoid paying N times over.
const DialTimeout = 5 * time.Second

// UDPTransport sends and receives datagrams on a single shared socket, and
// accepts reliable streams on the same address over TCP.
//
// One socket for both directions matters: opening a fresh socket per packet
// (as this code used to) burns a file descriptor and an ephemeral port per
// message, and makes every packet appear to come from a different port.
type UDPTransport struct {
	conn     *net.UDPConn
	listener net.Listener
	addr     string

	packets chan Packet
	streams chan net.Conn

	resolveMu sync.Mutex
	resolved  map[string]resolvedAddr
	lookup    func(addr string) (*net.UDPAddr, error)

	closeOnce sync.Once
	closed    chan struct{}
}

// resolveTTL is how long a hostname's address is reused before it is looked up
// again. A literal address never needs that.
const resolveTTL = 30 * time.Second

// retryDelay paces a loop whose socket keeps failing, so a condition that does
// not clear by itself — out of file descriptors, say — does not spin a core
// and flood the log.
const retryDelay = 50 * time.Millisecond

// resolvedAddr is a cached lookup. A zero expiry never lapses.
type resolvedAddr struct {
	addr    *net.UDPAddr
	expires time.Time
}

// ListenUDP binds addr for datagrams and, when possible, the same address for
// streams. A failure to bind the stream listener is not fatal: the node still
// works, falling back to datagram state sync.
func ListenUDP(addr string) (*UDPTransport, error) {
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return nil, err
	}
	t := &UDPTransport{
		conn:     conn,
		addr:     addr,
		packets:  make(chan Packet, 256),
		streams:  make(chan net.Conn, 16),
		resolved: make(map[string]resolvedAddr),
		lookup:   func(a string) (*net.UDPAddr, error) { return net.ResolveUDPAddr("udp", a) },
		closed:   make(chan struct{}),
	}
	if ln, err := net.Listen("tcp", addr); err != nil {
		log.Errorf("stream listener on %s unavailable, falling back to datagram state sync: %s", addr, err)
	} else {
		t.listener = ln
		go t.acceptLoop()
	}
	go t.readLoop()
	return t, nil
}

func (t *UDPTransport) LocalAddr() string { return t.addr }

func (t *UDPTransport) Packets() <-chan Packet { return t.packets }

func (t *UDPTransport) Streams() <-chan net.Conn { return t.streams }

// StreamsAvailable reports whether the TCP listener bound.
func (t *UDPTransport) StreamsAvailable() bool { return t.listener != nil }

func (t *UDPTransport) Send(addr string, data []byte) error {
	if len(data) > MaxDatagramPayload {
		return ErrPacketTooLarge
	}
	udpAddr, err := t.resolve(addr)
	if err != nil {
		return err
	}
	_, err = t.conn.WriteToUDP(data, udpAddr)
	return err
}

func (t *UDPTransport) Dial(addr string) (net.Conn, error) {
	if t.listener == nil {
		return nil, errors.New("stream transport unavailable")
	}
	return net.DialTimeout("tcp", addr, DialTimeout)
}

func (t *UDPTransport) Close() error {
	var err error
	t.closeOnce.Do(func() {
		close(t.closed)
		if t.listener != nil {
			t.listener.Close()
		}
		err = t.conn.Close()
	})
	return err
}

// resolve caches address lookups: peer addresses repeat on every gossip tick,
// and resolving each time turns a hostname peer into a DNS query per packet.
//
// A hostname is looked up again once its entry lapses. Cached for good, a seed
// or peer that moved to another address was sent to at the old one until this
// node restarted. A lookup that fails keeps the last address that worked, and
// none of it happens under the lock: one slow name server would otherwise hold
// up the sends to every other peer.
func (t *UDPTransport) resolve(addr string) (*net.UDPAddr, error) {
	t.resolveMu.Lock()
	cached, ok := t.resolved[addr]
	t.resolveMu.Unlock()
	if ok && (cached.expires.IsZero() || time.Now().Before(cached.expires)) {
		return cached.addr, nil
	}
	a, err := t.lookup(addr)
	if err != nil {
		if !ok {
			return nil, err
		}
		a = cached.addr
	}
	entry := resolvedAddr{addr: a}
	if !literalAddr(addr) {
		entry.expires = time.Now().Add(resolveTTL)
	}
	t.resolveMu.Lock()
	t.resolved[addr] = entry
	t.resolveMu.Unlock()
	return a, nil
}

// literalAddr reports whether addr names an IP or the wildcard rather than a
// hostname.
func literalAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	_, err = netip.ParseAddr(host)
	return host == "" || err == nil
}

// pause waits out retryDelay, reporting false when the transport closed.
func (t *UDPTransport) pause() bool {
	select {
	case <-t.closed:
		return false
	case <-time.After(retryDelay):
		return true
	}
}

func (t *UDPTransport) readLoop() {
	defer close(t.packets)
	buf := make([]byte, maxDatagram)
	for {
		n, from, err := t.conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Errorf("read udp: %s", err)
			if !t.pause() {
				return
			}
			continue
		}
		data := make([]byte, n)
		copy(data, buf[:n])
		pkt := Packet{From: from.String(), Data: data}
		select {
		case t.packets <- pkt:
		case <-t.closed:
			return
		}
	}
}

func (t *UDPTransport) acceptLoop() {
	defer close(t.streams)
	for {
		conn, err := t.listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Errorf("accept stream: %s", err)
			if !t.pause() {
				return
			}
			continue
		}
		select {
		case t.streams <- conn:
		case <-t.closed:
			conn.Close()
			return
		}
	}
}
