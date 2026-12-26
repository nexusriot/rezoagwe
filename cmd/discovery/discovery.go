package main

import (
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/nexusriot/rezoagwe/pkg/discovery/controller"
	"github.com/nexusriot/rezoagwe/pkg/discovery/httpapi"
	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	"github.com/nexusriot/rezoagwe/pkg/hooks"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/secret"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// version is injected at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	bootstrapAddr := flag.String("bootstrap", ":9999", "bootstrap address, or a comma-separated list of seeds")
	nodeAddr := flag.String("node", ":3137", "address to bind")
	advertise := flag.String("advertise", "", "address peers should use to reach this node; \"auto\" asks bootstrap (default: -node)")
	nick := flag.String("nick", "anon", "chat nickname")
	data := flag.String("data", "", "state file (default: <config dir>/rezoagwe/profiles/<cluster hash>/<node>.json; \"-\" disables)")
	psk := flag.String("psk", "", "pre-shared key encrypting every packet")
	pskSecret := secret.NewFlag(flag.CommandLine, psk, "psk", "REZOAGWE_PSK", "the pre-shared key")
	acceptPSKs := secret.Accept(flag.CommandLine)
	storageKey := secret.NewFlag(flag.CommandLine, nil, "storage-key", "REZOAGWE_STORAGE_KEY", "encrypt what is stored with this key")
	oldStorageKey := secret.NewFlag(flag.CommandLine, nil, "storage-key-old", "REZOAGWE_STORAGE_KEY_OLD", "the key stored data was encrypted with before; it is encrypted again with the new one, or no longer if there is none")
	allowUnencrypted := flag.Bool("allow-unencrypted", false, "also talk to nodes from before encryption, while upgrading them")
	var admins []string
	flag.Func("admin", "member id of an administrator, or \"self\"; only members they approve are talked to (repeatable, or a comma-separated list)", func(v string) error {
		for _, a := range strings.Split(v, ",") {
			if a = strings.TrimSpace(a); a != members.Self {
				var err error
				if a, err = pb.ParseMember(a); err != nil {
					return err
				}
			}
			admins = append(admins, a)
		}
		return nil
	})
	joinCode := flag.String("join", "", "join the cluster of this invitation code the first time; later starts need no more than -cluster")
	join := secret.NewFlag(flag.CommandLine, joinCode, "join", "REZOAGWE_JOIN", "the invitation code")
	durability := flag.String("durability", "snapshot", "persistence mode: snapshot, journal, journal-sync, disk, disk-sync")
	chatHistory := flag.Int("chat-history", 5000, fmt.Sprintf("lines of chat kept beside the state file (0 keeps only the recent ones; most %d)", pb.MaxChatHistory))
	cluster := flag.String("cluster", "rezoagwe", "cluster name; nodes only talk to their own cluster")
	httpAddr := flag.String("http", "", "serve the HTTP gateway on this address, e.g. :8080")
	httpToken := flag.String("http-token", "", "require this bearer token on every gateway request")
	tokenSecret := secret.NewFlag(flag.CommandLine, httpToken, "http-token", "REZOAGWE_HTTP_TOKEN", "the gateway's bearer token")
	httpCert := flag.String("http-tls-cert", "", "serve the gateway over TLS with this certificate; \"auto\" makes one")
	httpKey := flag.String("http-tls-key", "", "private key for -http-tls-cert")
	httpReadOnly := flag.Bool("http-readonly", false, "refuse every mutating gateway request")
	web := flag.Bool("web", false, "with -http: also serve a page to use the node from a browser, at /ui/ (needs a token)")
	maxValue := flag.Int("max-value-bytes", 0, "refuse values longer than this (0 disables)")
	maxKeys := flag.Int("max-keys", 0, "refuse writes that would exceed this many live keys (0 disables)")
	repairRate := flag.Int("repair-rate", 0, "most bytes a second anti-entropy may send, all peers together (0 disables)")
	doctor := flag.Bool("doctor", false, "start a node, join, print a diagnostics report, then exit")
	tombstoneTTL := flag.Duration("tombstone-ttl", 0, "reclaim tombstones older than this (0 disables GC)")
	snapshotDir := flag.String("snapshot-dir", "", "write periodic store exports to this directory (empty disables)")
	snapshotEvery := flag.Duration("snapshot-interval", time.Hour, "how often to write a snapshot")
	snapshotKeep := flag.Int("snapshot-keep", 24, "how many snapshots to retain")
	hooksFile := flag.String("hooks", "", "run commands or call web addresses when keys change, as this JSON file says")
	useMDNS := flag.Bool("mdns", false, "find peers on the LAN with no seeds configured")
	headless := flag.Bool("headless", false, "run without the TUI (pair with -http to drive the node)")
	debug := flag.Bool("debug", false, "enable debug logging (requires -logfile)")
	logFile := flag.String("logfile", "", "write logs to this file instead of discarding them")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("rezoagwe-discovery", version)
		return
	}

	// The TUI owns the terminal: anything written to stderr scribbles over it.
	// Logs go to a file or nowhere at all.
	pskValue := secretValue(pskSecret)
	keyValue, oldKeyValue := secretValue(storageKey), secretValue(oldStorageKey)
	tokenValue := secretValue(tokenSecret)

	invitation := invitationOf(join, cluster)
	given := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { given[f.Name] = true })
	seeds, defaultSeeds := splitSeeds(*bootstrapAddr), []string(nil)
	if !given["bootstrap"] {
		seeds, defaultSeeds = nil, seeds
	}

	closeLog, err := setupLogging(*debug, *logFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "logging:", err)
		os.Exit(1)
	}
	defer closeLog()

	dataPath := *data
	switch dataPath {
	case "":
		var err error
		dataPath, err = model.ProfileDataPath(model.DefaultDataPath(*nodeAddr), *cluster)
		if err != nil {
			fmt.Fprintln(os.Stderr, "cluster profile:", err)
			os.Exit(1)
		}
	case "-":
		dataPath = "" // persistence disabled
	}

	autoAdvertise := *advertise == "auto"
	if autoAdvertise {
		*advertise = ""
	}

	var onChange []hooks.Hook
	if *hooksFile != "" && !*doctor {
		if onChange, err = hooks.Load(*hooksFile); err != nil {
			fmt.Fprintln(os.Stderr, "-hooks:", err)
			os.Exit(1)
		}
	}

	cfg := node.Config{
		Hooks:            onChange,
		BootstrapAddrs:   seeds,
		DefaultSeeds:     defaultSeeds,
		NodeAddr:         *nodeAddr,
		AdvertiseAddr:    *advertise,
		Nick:             *nick,
		DataPath:         dataPath,
		Durability:       *durability,
		ChatHistory:      *chatHistory,
		PSK:              pskValue,
		AcceptPSKs:       acceptPSKs(),
		Vault:            vault.New(keyValue, oldKeyValue),
		AllowUnencrypted: *allowUnencrypted,
		Admins:           admins,
		Cluster:          *cluster,
		Version:          version,
		TombstoneTTL:     *tombstoneTTL,
		Limits:           model.Limits{MaxValueBytes: *maxValue, MaxKeys: *maxKeys},
		RepairRate:       *repairRate,
		MDNS:             *useMDNS,
		Snapshot: node.SnapshotConfig{
			Dir:      *snapshotDir,
			Interval: *snapshotEvery,
			Keep:     *snapshotKeep,
		},
	}
	httpCfg := httpapi.Config{
		Addr:     *httpAddr,
		Token:    tokenValue,
		TLSCert:  *httpCert,
		TLSKey:   *httpKey,
		Vault:    cfg.Vault,
		ReadOnly: *httpReadOnly,
		Web:      *web,
	}

	if dataPath != "" {
		httpCfg.TLSFile = dataPath + ".tls"
	}
	if *web && (httpCfg.Addr == "" || httpCfg.Token == "") {
		fmt.Fprintln(os.Stderr, "-web needs -http, and a token to sign in with (-http-token-file)")
		os.Exit(1)
	}

	if invitation != nil {
		if err := node.UseInvitation(cfg, *invitation, 15*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "-join:", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "joined; from now on -cluster %q is enough in place of -join\n", cfg.Cluster)
	}

	// Before anything is built: the advertised address is read without a lock
	// by every loop in the engine and is the node's own identity in the peer
	// table, so it has to be settled while nothing is running.
	if autoAdvertise {
		resolved, err := node.ResolveAdvertise(cfg, 5*time.Second)
		switch {
		case err != nil:
			fmt.Fprintf(os.Stderr, "-advertise auto: %s; advertising %s instead\n", err, cfg.NodeAddr)
		case resolved == "":
			fmt.Fprintf(os.Stderr, "-advertise auto: no seed reported an address; advertising %s instead\n",
				cfg.NodeAddr)
		default:
			cfg.AdvertiseAddr = resolved
		}
	}

	if *doctor {
		if err := runDoctor(cfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if *headless {
		if err := runHeadless(cfg, httpCfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	ctrl, err := controller.NewController(cfg, version)
	if err != nil {
		fmt.Fprintln(os.Stderr, "start node:", err)
		os.Exit(1)
	}

	if httpCfg.Addr != "" {
		srv, err := httpapi.Serve(httpCfg, ctrl.Node())
		if err != nil {
			fmt.Fprintln(os.Stderr, "start http gateway:", err)
			os.Exit(1)
		}
		defer srv.Close()
		// The full URL (so TLS shows as https) plus the same warning the
		// headless startup line gives: an open gateway must not be silent here.
		ctrl.SetHTTPAddr(srv.URL() + gatewayNote(httpCfg))
		if cert, pin := srv.Certificate(); cert != "" {
			ctrl.Node().Note("certificate of the web gateway, as a browser shows it: %s", cert)
			ctrl.Node().Note("for rezoagwectl: -tls-pin %s", pin)
		}
	}

	if err := ctrl.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "run:", err)
		os.Exit(1)
	}
}

// gatewayNote says out loud what the gateway will and will not refuse, since
// an unauthenticated write surface is not something to discover later.
func gatewayNote(cfg httpapi.Config) string {
	var notes []string
	if cfg.Token == "" {
		notes = append(notes, "no token: anyone who can reach it can write")
	}
	if cfg.Web {
		notes = append(notes, "web page at /ui/")
	}
	if cfg.TLSCert == "" && !local(cfg.Addr) {
		notes = append(notes, "not encrypted: use -http-tls-cert auto")
	}
	if cfg.ReadOnly {
		notes = append(notes, "read-only")
	}
	if len(notes) == 0 {
		return ""
	}
	return " (" + strings.Join(notes, ", ") + ")"
}

// local reports whether a gateway address is only reached from this machine.
func local(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	return err == nil && (host == "localhost" || ip != nil && ip.IsLoopback())
}

// splitSeeds parses a comma-separated seed list. Several seeds mean the
// rendezvous service is no longer a single point of failure for joiners.
func splitSeeds(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// invitationOf reads the invitation to join with, if there is one, and has the
// cluster be the one it is for.
func invitationOf(f *secret.Flag, cluster *string) *pb.Invitation {
	code := secretValue(f)
	if code == "" {
		return nil
	}
	v, err := pb.ParseInvitation(code)
	if err != nil {
		fmt.Fprintln(os.Stderr, "-join:", err)
		os.Exit(1)
	}
	*cluster = v.Cluster
	return &v
}

// secretValue resolves a secret, or ends the program: starting without a key that
// was asked for would run, and store, in the clear.
func secretValue(f *secret.Flag) string {
	v, err := f.Get()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	return v
}

// setupLogging points logrus at a file (or discards it) and sets the level.
//
// -debug used to be inert: the level was never raised, and even if it had been,
// stderr output would have corrupted the tview screen.
func setupLogging(debug bool, path string) (func(), error) {
	level := log.InfoLevel
	if debug {
		level = log.DebugLevel
	}
	log.SetLevel(level)
	if path == "" {
		log.SetOutput(io.Discard)
		return func() {}, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	log.SetOutput(f)
	log.SetFormatter(&log.TextFormatter{FullTimestamp: true, TimestampFormat: time.RFC3339})
	return func() { f.Close() }, nil
}

// runDoctor starts a node, gives it long enough to hear from the cluster, and
// prints what is wrong with it.
//
// The most common rezoagwe problem is a node that starts cleanly and joins
// nothing, and the evidence for why has always been spread across a counter, a
// log line and a peer list. This puts it on one screen without a TUI.
func runDoctor(cfg node.Config) error {
	n, err := node.New(cfg, nil)
	if err != nil {
		return fmt.Errorf("start node: %w", err)
	}
	defer n.Stop()
	n.Start()
	n.Join()

	// Long enough for a heartbeat and a gossip reply; a report taken before
	// then says "no peers" about every healthy node there is.
	settle := cfg.HeartbeatInterval
	if settle <= 0 {
		settle = 5 * time.Second
	}
	time.Sleep(settle * 2)

	fmt.Print(n.DiagnosticsReport())
	return nil
}

// runHeadless serves a node with no terminal UI, which is what makes a node
// scriptable: pair it with -http and the store is a REST service.
func runHeadless(cfg node.Config, httpCfg httpapi.Config) error {
	n, err := node.New(cfg, nil)
	if err != nil {
		return fmt.Errorf("start node: %w", err)
	}
	n.Start()
	go n.Join()
	defer n.Stop()

	if httpCfg.Addr != "" {
		srv, err := httpapi.Serve(httpCfg, n)
		if err != nil {
			return fmt.Errorf("start http gateway: %w", err)
		}
		defer srv.Close()
		fmt.Printf("rezoagwe-discovery %s on %s (cluster %s), gateway on %s%s\n",
			version, cfg.NodeAddr, cfg.Cluster, srv.URL(), gatewayNote(httpCfg))
		if cert, pin := srv.Certificate(); cert != "" {
			fmt.Printf("certificate, as a browser shows it: %s\nfor rezoagwectl: -tls-pin %s\n", cert, pin)
		}
	} else {
		fmt.Printf("rezoagwe-discovery %s on %s (cluster %s)\n", version, cfg.NodeAddr, cfg.Cluster)
	}

	// Ctrl+C has to reach Stop, or peers wait out the eviction timeout instead
	// of being told this node left.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	return nil
}
