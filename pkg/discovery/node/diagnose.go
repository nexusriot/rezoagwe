package node

import (
	"net"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/diagnostics"
	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
)

// Diagnostics assembles everything the health rules read.
//
// It is built here rather than inside the diagnostics package so that package
// stays a pure function of a struct: every rule is a claim about the protocol,
// and a claim is only testable if the state it reads can be fabricated.
func (n *Node) Diagnostics() diagnostics.Snapshot {
	snap := n.Metrics.Snapshot()

	peers := make([]diagnostics.Peer, 0)
	for _, p := range n.Peers() {
		dp := diagnostics.Peer{Addr: p.Addr, Nick: p.Nick, LastSeen: p.LastSeen}
		if c, ok := n.Metrics.PeerCounters(model.NormalizeAddr(p.Addr)); ok {
			dp.PeerCount = c
		}
		peers = append(peers, dp)
	}

	strangers := make([]diagnostics.Stranger, 0)
	for _, s := range n.Strangers() {
		strangers = append(strangers, diagnostics.Stranger{
			Addr:      s.Addr,
			LastSeen:  s.LastSeen,
			PacketsIn: s.PacketsIn,
			Rejected:  s.Rejected,
		})
	}

	advertise := ""
	if n.cfg.AdvertiseAddr != n.cfg.NodeAddr {
		advertise = n.cfg.AdvertiseAddr
	}

	chatGaps := make([]diagnostics.ChatGap, 0)
	for _, g := range n.ChatGaps() {
		chatGaps = append(chatGaps, diagnostics.ChatGap{
			Addr: g.Addr, Nick: g.Nick, Outstanding: g.Outstanding,
			Lost: g.Lost, Recovered: g.Recovered,
		})
	}
	idConflicts := make([]diagnostics.IDConflict, 0)
	for _, c := range n.Model.IDConflicts() {
		idConflicts = append(idConflicts, diagnostics.IDConflict{
			ID: c.ID, Addrs: c.Addrs, Flips: c.Flips, At: c.At,
		})
	}
	return diagnostics.Snapshot{
		ReplicationWarnings: n.ReplicationWarnings(),
		Persistence:         n.Model.PersistenceHealth(),
		Addr:                n.cfg.AdvertiseAddr,
		BindAddr:            n.cfg.NodeAddr,
		AdvertiseAddr:       advertise,
		LocalIPv4:           LocalIPv4(),
		Nick:                n.Model.Nick(),
		NodeID:              n.Model.NodeID,
		Cluster:             n.cfg.Cluster,
		KeyFingerprint:      n.codec.KeyFingerprint(),
		PSKSet:              n.Members.Keys().Current != "",
		Key:                 keyChange(n.KeyStatus()),
		RosterRefused:       n.rosterRefused(),
		AllowUnencrypted:    n.cfg.AllowUnencrypted,
		AcceptedKeys:        n.codec.AcceptedKeys(),
		Links:               n.codec.Links(),
		Version:             n.cfg.Version,
		UptimeSec:           int64(n.Uptime().Seconds()),
		StreamListener:      n.tr.StreamsAvailable(),
		MDNS:                n.cfg.MDNS,
		SeenAt:              n.SeenAt(),
		AdvertiseMismatch:   n.AdvertiseMismatch(),
		DataPath:            n.Model.DataPath,
		LoadError:           n.Model.LoadError,
		ChatError:           n.Model.ChatError,
		PlainFiles:          n.plainFiles(),
		Members:             n.Members.Overview(),
		Unchecking:          n.unchecking(),
		Unproven:            n.unproven(),
		Barred:              n.Model.Store.Barred(),
		Unruled:             n.unruled(),
		Exposed:             n.exposed(),
		Unprivate:           n.unprivate(),
		Hooks:               n.HookStatus(),
		Seeds:               append([]string(nil), n.cfg.BootstrapAddrs...),
		Peers:               peers,
		Strangers:           strangers,
		IDConflicts:         idConflicts,
		Impostors:           n.Model.Impostors(),
		ChatGaps:            chatGaps,
		Repairs:             n.Repairs(),
		RepairRate:          n.cfg.RepairRate,
		Metrics:             snap,
		Gauges:              snap.Gauges,
		Topology:            n.Topology(),
		GossipInterval:      n.cfg.GossipInterval,
		HeartbeatInterval:   n.cfg.HeartbeatInterval,
		EvictThreshold:      n.cfg.EvictThreshold,
		TombstoneTTL:        n.cfg.TombstoneTTL,
	}
}

// HealthChecks runs the rules over a fresh snapshot.
func keyChange(k KeyStatus) diagnostics.KeyChange {
	out := diagnostics.KeyChange{Seq: k.Seq, At: k.At, Away: k.Away}
	for _, x := range k.Behind {
		switch {
		case x.Rendezvous:
			out.Rendezvous = append(out.Rendezvous, x.Addr)
		case x.Old:
			out.Old = append(out.Old, x.Addr)
		default:
			out.Behind = append(out.Behind, x.Addr)
		}
	}
	return out
}

func (n *Node) rosterRefused() string {
	n.refusedMu.Lock()
	defer n.refusedMu.Unlock()
	return n.refused
}

func (n *Node) HealthChecks() []diagnostics.Check {
	return diagnostics.Checks(n.Diagnostics(), time.Now())
}

// DiagnosticsReport renders the snapshot and its findings as text.
func (n *Node) DiagnosticsReport() string {
	return diagnostics.Report(n.Diagnostics(), time.Now())
}

// LocalIPv4 is this machine's first routable IPv4 address, or "" when there is
// none. It exists to answer "you are advertising X, but you are at Y", which is
// the single most common reason a LAN cluster never forms.
func LocalIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() || ipnet.IP.IsLinkLocalUnicast() {
			continue
		}
		if v4 := ipnet.IP.To4(); v4 != nil {
			return v4.String()
		}
	}
	return ""
}
