package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"

	"github.com/nexusriot/rezoagwe/pkg/bootstrap/controller"
	"github.com/nexusriot/rezoagwe/pkg/bootstrap/model"
	"github.com/nexusriot/rezoagwe/pkg/bootstrap/server"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/secret"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// version is injected at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	port := flag.Int("port", 9999, "listen port (UDP and TCP)")
	timeout := flag.Duration("timeout", 30*time.Second, "drop a node that has not registered within this window")
	data := flag.String("data", "", "roster file (default: <config dir>/rezoagwe/bootstrap-<port>.json; \"-\" disables)")
	psk := flag.String("psk", "", "pre-shared key encrypting every packet")
	pskSecret := secret.NewFlag(flag.CommandLine, psk, "psk", "REZOAGWE_PSK", "the pre-shared key")
	acceptPSKs := secret.Accept(flag.CommandLine)
	storageKey := secret.NewFlag(flag.CommandLine, nil, "storage-key", "REZOAGWE_STORAGE_KEY", "encrypt what is stored with this key")
	oldStorageKey := secret.NewFlag(flag.CommandLine, nil, "storage-key-old", "REZOAGWE_STORAGE_KEY_OLD", "the key stored data was encrypted with before; it is encrypted again with the new one, or no longer if there is none")
	allowUnencrypted := flag.Bool("allow-unencrypted", false, "also talk to nodes from before encryption, while upgrading them")
	joinCode := flag.String("join", "", "join the cluster of this invitation code (rezoagwectl invite -rendezvous) the first time; later starts need no more than -cluster")
	join := secret.NewFlag(flag.CommandLine, joinCode, "join", "REZOAGWE_JOIN", "the invitation code")
	var admins []string
	flag.Func("admin", "member id of an administrator; only members they approve get the list of nodes (repeatable, or a comma-separated list)", func(v string) error {
		for _, a := range strings.Split(v, ",") {
			id, err := pb.ParseMember(a)
			if err != nil {
				return err
			}
			admins = append(admins, id)
		}
		return nil
	})
	cluster := flag.String("cluster", "rezoagwe", "cluster name; must match the nodes")
	debug := flag.Bool("debug", false, "enable debug logging (requires -logfile)")
	logFile := flag.String("logfile", "", "write logs to this file instead of discarding them")
	headless := flag.Bool("headless", false, "run without the TUI")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println("rezoagwe-bootstrap", version)
		return
	}

	if *timeout <= 0 {
		// A non-positive window evicts every node on each sweep.
		fmt.Fprintln(os.Stderr, "-timeout must be positive")
		os.Exit(1)
	}

	pskValue := secretValue(pskSecret)
	keyValue, oldKeyValue := secretValue(storageKey), secretValue(oldStorageKey)

	code := secretValue(join)

	closeLog, err := setupLogging(*debug, *logFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "logging:", err)
		os.Exit(1)
	}
	defer closeLog()

	dataPath := *data
	switch dataPath {
	case "":
		dataPath = model.DefaultDataPath(*port)
	case "-":
		dataPath = ""
	}

	cfg := server.Config{
		Port:             *port,
		NodeTimeout:      *timeout,
		DataPath:         dataPath,
		PSK:              pskValue,
		AcceptPSKs:       acceptPSKs(),
		Vault:            vault.New(keyValue, oldKeyValue),
		AllowUnencrypted: *allowUnencrypted,
		Cluster:          *cluster,
		Admins:           admins,
	}
	if code != "" {
		v, err := pb.ParseInvitation(code)
		if err == nil {
			cfg.Cluster = v.Cluster
			err = server.UseInvitation(cfg, v, 15*time.Second)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "-join:", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "joined; from now on -cluster %q is enough in place of -join\n", cfg.Cluster)
	}

	if *headless {
		if err := runHeadless(cfg); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	ctrl, err := controller.NewController(cfg, version)
	if err != nil {
		fmt.Fprintln(os.Stderr, "start bootstrap:", err)
		os.Exit(1)
	}
	if err := ctrl.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "run:", err)
		os.Exit(1)
	}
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
// The TUI owns the terminal, so stderr logging is never an option.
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

// runHeadless serves the rendezvous role with no terminal UI, for a machine
// that has no terminal to give it.
func runHeadless(cfg server.Config) error {
	srv, err := server.New(cfg)
	if err != nil {
		return fmt.Errorf("start bootstrap: %w", err)
	}
	srv.Start()
	defer srv.Stop()
	fmt.Printf("rezoagwe-bootstrap %s on udp+tcp :%d (cluster %s)\n", version, cfg.Port, cfg.Cluster)
	if srv.Members.Managed() {
		fmt.Println("only members get the list of nodes; this rendezvous is member", srv.Members.Identity().Member())
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	return nil
}
