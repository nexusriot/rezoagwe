// Command rezoagwectl drives a running node through its HTTP gateway.
//
// Unlike every other front end in this repository it is not a peer: it holds no
// replica, joins no cluster and appears in nobody's peer list. That is the
// point — looking at a cluster should not mean becoming a member of it.
package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/client"
	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/secret"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// version is injected at build time with -ldflags "-X main.version=...".
var version = "dev"

// Exit codes. A script branching on what happened should not have to parse
// prose: 2 is "no such key", 3 is "someone got there first", 4 is "the cluster
// does not agree with itself", 5 is "part of the state is gone".
const (
	exitOK        = 0
	exitError     = 1
	exitNotFound  = 2
	exitConflict  = 3
	exitDivergent = 4
	exitDamaged   = 5
	// The write is there; too few other nodes said that they have saved it.
	exitUnconfirmed = 6
)

const usage = `rezoagwectl — drive a rezoagwe node through its HTTP gateway

usage: rezoagwectl [flags] <command> [arguments]

store
  get <key>                 print a value
  put <key> [value]         write a value (reads stdin when omitted)
  del <key>                 delete a key
  incr <key> [amount]       add to a counter, creating it (default 1; to subtract: incr k -- -1)
  sadd <key> <element>      add an element to a set, creating it
  srem <key> <element>      remove an element from a set
  hset <key> <field> [value]  give a field of a map a value, creating the map
                            (reads stdin when omitted)
  hdel <key> <field>        remove a field from a map
  confirm <key>             have the other nodes save the value, and say which did
  ls [prefix]               list keys
  watch [prefix]            stream changes as they happen
  history <key>             the recorded versions of a key
  signer <key>              who signed the value, and whether they are a member
  activity                  the node's replication feed

cluster
  peers                     who this node can see
  health                    this node's own status
  members                   who belongs, with which rights, and who asks to join
  approve <member>          let a member in, or back in (-read-only: it changes nothing)
  remove <member>           shut a member out; with -change-key, also change the key
                            it has
  invite                    a code (and QR code) that lets one device in, once, without
                            typing a key: rezoagwe-discovery -join CODE, or in the apps
  invites                   the invitations of this node
  uninvite <id>             take one back
  key                       which nodes have the newest pre-shared key
  change-key                make a new one; the members get it by themselves
  rules                     who may change which keys
  rule <prefix> <who>...    let only these members, and administrators, change keys
                            that start with prefix. For who also: anyone that may
                            write, admins alone, or off for no rule
  private                   whose values only some members can read
  private <prefix> <who>... encrypt the values under prefix, so that only these members,
                            and administrators, can read them. For who also: admins
                            alone, or off to end it
  vouch [key]...            sign values no member signed as this node's (default: all)
  topology                  the cluster as a graph
  hooks                     how the commands that run when keys change are doing
  doctor                    what is actually wrong, in prose
  check                     ask every replica whether they agree
  repair <key>...           make THIS node's copy of those keys win everywhere
  repair -divergent         repair every key this node's check calls divergent

data
  export [file]             write the whole store out (stdout when omitted)
  import <file>             merge an export back in
  snapshot                  ask the node to write a snapshot now
  restore -preview <file>   inspect a backup diff without writing
  restore -plan ID <keys…>  restore selected keys from that preview

chat
  chat                      print the recent conversation; with -search, -before or
                            -limit, a page of the history
  say <text>                send a line

offline: files of a node that is stopped; nothing here changes them
  (encrypted ones need -storage-key-file; what recover writes is then encrypted too)
  inspect <state file>      what it holds, what is damaged, what a node would do with it
  recover <state file> <new file>  write what can be read to a new state file

  metrics                   Prometheus exposition text
  version                   print the version and exit

flags (before or after the command):
  -server URL    gateway address (default http://127.0.0.1:8080, $REZOAGWE_SERVER)
  -token TOKEN   bearer token                                  ($REZOAGWE_TOKEN)
  -tls-pin PIN   trust exactly the gateway with this key, as a node with
                 -http-tls-cert auto prints it                ($REZOAGWE_TLS_PIN)
  -durable       require journal-sync or disk-sync fsync acknowledgement for put
  -delete-missing include local-only keys as deletes in restore preview
  -cross-cluster allow a restore preview from another cluster
  -confirm N     with put, del, incr, sadd, srem, hset, hdel and confirm: wait until N
                 other nodes, or "all", have saved it; with -durable, so that it
                 survives a power cut there. The write stays even if they do not
  -confirm-timeout D  how long they get (default 5s, at most 1m)
  -file F        with put: the value is this file; with get: save the value there
  -large         allow put -file from 8 MiB on: every node keeps a copy
  -contains T    with ls: only keys with T in them
  -search T      with chat: only lines with T in them, or in the nickname
  -before C      with chat: the page before cursor C, which the last page named
  -ttl DURATION  expiry for put, e.g. 60s
  -if-match VER  make put/del a compare-and-swap; "*" means "only if absent"
  -password-file F  with export: encrypt it with the password in F; with import and
                 restore -preview: open one that is encrypted. A node's snapshot
                 opens with its storage key  ($REZOAGWE_EXPORT_PASSWORD)
  -storage-key-file F  the storage key of an encrypted state   ($REZOAGWE_STORAGE_KEY)
  -seed          make import win over what the cluster holds
  -plan ID       fetch a stable preview page, or select a restore plan to apply
  -preview       with repair or restore: emit a reviewable page, without writes
  -apply-plan F  with repair: apply saved preview JSON, guarding concurrent changes
  -offset N      existing repair/restore preview offset (default 0)
  -limit N       repair/existing restore preview or chat page size (default 100,
                 maximum 500)
  -divergent     with repair: use this node's consistency check to pick the keys
  -reconnect     with watch: carry on after a disconnect, from where it stopped
  -all           with restore -plan: every difference, as a job on the node;
                 Ctrl+C cancels it
  -detach        with restore -plan: start the job and return at once
  -jobs          with restore: list the node's recent jobs
  -job ID        with restore: show a job and a page of its per-key results
  -status S      with -job: only results with this status (rewritten, changed,
                 refused, pending, not-attempted)
  -cancel        with -job: stop it before its next key
  -results F     with -job: save every per-key result, without values
  -read-only     with approve: it may read and chat, but not change the store
                 with invite: so may the device that uses it
  -rendezvous    with invite: it is for a rezoagwe-bootstrap
  -valid D       with invite: how long the code can be used (default 24h, at most 720h)
  -address A     with invite: where the new device reaches this node, if not at the
                 address the node advertises; several with commas
  -change-key    with remove: change the pre-shared key as well
  -records       with inspect: list every intact record
  -json          machine-readable output where there is a choice
  -timeout DUR   per-request timeout (default 30s)

exit codes: 0 ok, 1 error, 2 no such key, 3 version mismatch, 4 replicas disagree,
            5 the state is damaged or incomplete, 6 written but not confirmed
`

func main() {
	os.Exit(run())
}

func run() int {
	var (
		server        = flag.String("server", envOr("REZOAGWE_SERVER", "http://127.0.0.1:8080"), "gateway address")
		token         = flag.String("token", os.Getenv("REZOAGWE_TOKEN"), "bearer token")
		tlsPin        = flag.String("tls-pin", os.Getenv("REZOAGWE_TLS_PIN"), "trust exactly the gateway whose key has this SHA-256")
		durable       = flag.Bool("durable", false, "require durable local put acknowledgement")
		deleteMissing = flag.Bool("delete-missing", false, "include keys absent from backup as restore deletions")
		crossCluster  = flag.Bool("cross-cluster", false, "allow restore across clusters")
		confirm       = flag.String("confirm", "", "wait until this many other nodes, or all, have saved a write")
		confirmFor    = flag.Duration("confirm-timeout", 0, "how long other nodes get to confirm")
		file          = flag.String("file", "", "file to put, or to save a value in")
		large         = flag.Bool("large", false, "allow a file of 8 MiB or more")
		contains      = flag.String("contains", "", "only keys with this text in them")
		search        = flag.String("search", "", "only chat lines with this text in them")
		before        = flag.String("before", "", "the page of chat before this cursor")
		ttl           = flag.Duration("ttl", 0, "expiry for put")
		ifMatch       = flag.String("if-match", "", "compare-and-swap against this version")
		seed          = flag.Bool("seed", false, "make import win over what the cluster holds")
		planID        = flag.String("plan", "", "existing preview ID for paging or selected restore apply")
		preview       = flag.Bool("preview", false, "preview repair or restore without writing")
		applyPlan     = flag.String("apply-plan", "", "apply saved repair preview JSON")
		offset        = flag.Int("offset", 0, "repair preview page offset")
		limit         = flag.Int("limit", 100, "repair preview page size (max 500)")
		divergent     = flag.Bool("divergent", false, "repair every key the consistency check names")
		reconnect     = flag.Bool("reconnect", false, "carry on watching after a disconnect")
		records       = flag.Bool("records", false, "list every intact record of a state")
		readOnly      = flag.Bool("read-only", false, "approve a member that may not change the store")
		rendezvous    = flag.Bool("rendezvous", false, "invite a rendezvous")
		valid         = flag.Duration("valid", 0, "how long an invitation can be used")
		address       = flag.String("address", "", "where an invited device reaches this node")
		changeKey     = flag.Bool("change-key", false, "change the pre-shared key when a member is removed")
		all           = flag.Bool("all", false, "restore every difference in the plan, as a job")
		detach        = flag.Bool("detach", false, "start a restore job without waiting for it")
		listJobs      = flag.Bool("jobs", false, "list recent restore jobs")
		jobID         = flag.String("job", "", "restore job to show, cancel or save")
		status        = flag.String("status", "", "only restore job results with this status")
		cancel        = flag.Bool("cancel", false, "cancel a restore job")
		results       = flag.String("results", "", "file to save a restore job's results in")
		asJSON        = flag.Bool("json", false, "machine-readable output")
		timeout       = flag.Duration("timeout", 30*time.Second, "per-request timeout")
	)
	password := secret.NewFlag(flag.CommandLine, nil, "password", "REZOAGWE_EXPORT_PASSWORD", "password of an export")
	storageKey := secret.NewFlag(flag.CommandLine, nil, "storage-key", "REZOAGWE_STORAGE_KEY", "storage key of an encrypted state")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	// ContinueOnError so a bad flag returns here instead of exiting 2 from
	// inside the flag package — 2 is "no such key" in this tool's contract,
	// and a typo in a flag name is not that.
	flag.CommandLine.Init(os.Args[0], flag.ContinueOnError)
	verb, positionals, err := splitArgs(flag.CommandLine, os.Args[1:])
	if err != nil {
		flag.Usage()
		return exitError
	}
	if verb == "" {
		flag.Usage()
		return exitError
	}
	args := append([]string{verb}, positionals...)
	if verb == "version" {
		fmt.Println("rezoagwectl", version)
		return exitOK
	}

	exportVault, err := vaultOf(password)
	if err != nil {
		fmt.Fprintln(os.Stderr, "rezoagwectl:", err)
		return exitError
	}
	stateVault, err := vaultOf(storageKey)
	if err != nil {
		fmt.Fprintln(os.Stderr, "rezoagwectl:", err)
		return exitError
	}

	wait, err := parseConfirm(*confirm, *confirmFor)
	if err != nil {
		fmt.Fprintln(os.Stderr, "rezoagwectl:", err)
		return exitError
	}
	limitGiven := false
	flag.Visit(func(f *flag.Flag) { limitGiven = limitGiven || f.Name == "limit" })

	c := client.New(client.Config{BaseURL: *server, Token: *token, Timeout: *timeout, TLSPin: *tlsPin})
	cmd := &command{
		client: c, args: args[1:], asJSON: *asJSON,
		durable: *durable, deleteMissing: *deleteMissing, crossCluster: *crossCluster,
		ttl: *ttl, ifMatch: *ifMatch, seed: *seed, divergent: *divergent,
		preview: *preview, applyPlan: *applyPlan, offset: *offset, limit: *limit, planID: *planID,
		reconnect: *reconnect, records: *records, exports: exportVault, states: stateVault,
		readOnly: *readOnly, rendezvous: *rendezvous, valid: *valid, address: *address, changeKey: *changeKey,
		confirm: wait, file: *file, large: *large, contains: *contains,
		search: *search, before: *before, limitGiven: limitGiven,
		all: *all, detach: *detach, listJobs: *listJobs, jobID: *jobID, status: *status, cancel: *cancel, results: *results,
	}
	code, err := cmd.dispatch(args[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "rezoagwectl:", err)
		var unknown x509.UnknownAuthorityError
		if errors.As(err, &unknown) {
			fmt.Fprintln(os.Stderr, "If the node made its certificate itself, give the pin it printed when it started: -tls-pin PIN")
		}
	}
	return exitCode(code, err)
}

// exitCode never reports success alongside an error. Many commands end in
// `return exitOK, writeJSON(...)` or `return exitOK, os.WriteFile(...)`, so a
// failed write of the output — an export to a full or read-only disk — printed
// an error and exited 0, and a cron backup recorded a backup that never
// happened.
func exitCode(code int, err error) int {
	if err != nil && code == exitOK {
		return exitError
	}
	return code
}

// writeFileAtomic replaces path only once the new content is safely on disk.
// Writing in place truncated the previous export first, so an error partway
// through (ENOSPC, Ctrl+C) destroyed the last good backup along with the new
// one.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name) // a no-op once the rename has happened
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, perm); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// splitArgs separates the command and its positionals from flags that may
// appear anywhere among them.
//
// Go's flag package stops at the first positional, so `repair -divergent` and
// `put k v -ttl 60s` — which is how anyone writes them — left the flag sitting
// in the argument list as another key, silently. Parsing resumes after each
// positional: take one, parse what follows, repeat. A positional that really
// begins with "-" goes after "--", which the flag package already honours.
func splitArgs(fs *flag.FlagSet, argv []string) (verb string, positionals []string, err error) {
	if err := fs.Parse(argv); err != nil {
		return "", nil, err
	}
	rest := fs.Args()
	if len(rest) == 0 {
		return "", nil, nil
	}
	verb, rest = rest[0], rest[1:]
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return "", nil, err
		}
		rest = fs.Args()
		if len(rest) == 0 {
			break
		}
		positionals = append(positionals, rest[0])
		rest = rest[1:]
	}
	return verb, positionals, nil
}

type command struct {
	durable, deleteMissing, crossCluster      bool
	planID                                    string
	preview                                   bool
	applyPlan                                 string
	offset, limit                             int
	client                                    *client.Client
	args                                      []string
	asJSON                                    bool
	ttl                                       time.Duration
	ifMatch                                   string
	seed                                      bool
	divergent                                 bool
	reconnect, records, rendezvous, changeKey bool
	valid                                     time.Duration
	address                                   string
	readOnly                                  bool
	all, detach, listJobs, cancel             bool
	jobID, status, results                    string
	exports, states                           *vault.Vault
	confirm                                   *client.Confirm
	file, contains, search, before            string
	large, limitGiven                         bool
}

func vaultOf(f *secret.Flag) (*vault.Vault, error) {
	key, err := f.Get()
	return vault.New(key), err
}

// openExport decrypts an export here, so that neither its password nor the need
// for one ever reaches the node.
func (c *command) openExport(data []byte) ([]byte, error) {
	plain, _, err := c.exports.Open(vault.Export, data)
	switch {
	case errors.Is(err, vault.ErrNoKey):
		return nil, errors.New("this export is encrypted: give its password with -password-file, or the storage key if a node wrote it as a snapshot")
	case errors.Is(err, vault.ErrWrongKey):
		return nil, errors.New("this is not the password of this export")
	case err != nil:
		return nil, fmt.Errorf("export: %w", err)
	}
	return plain, nil
}

func (c *command) dispatch(name string) (int, error) {
	switch name {
	case "get":
		return c.get()
	case "put", "set":
		return c.put()
	case "del", "delete", "rm":
		return c.del()
	case "incr":
		return c.incr()
	case "sadd":
		return c.element(c.write().AddElement)
	case "srem":
		return c.element(c.write().RemoveElement)
	case "hset":
		return c.hset()
	case "hdel":
		return c.element(c.write().RemoveField)
	case "confirm":
		return c.confirmKey()
	case "ls", "list", "keys":
		return c.list()
	case "watch":
		return c.watch()
	case "inspect":
		return c.inspect()
	case "recover":
		return c.recoverState()
	case "history":
		return c.history()
	case "peers":
		return c.simple(func() (interface{}, error) { return c.client.Peers() })
	case "members":
		return c.members()
	case "approve":
		if c.readOnly {
			return c.setMember(pb.RoleReader)
		}
		return c.setMember(pb.RoleWriter)
	case "remove":
		return c.setMember(pb.RoleRemoved)
	case "invite":
		return c.invite()
	case "invites":
		return c.invites()
	case "uninvite":
		return c.uninvite()
	case "key":
		return c.key(c.client.KeyStatus)
	case "change-key":
		return c.key(c.client.ChangeKey)
	case "signer":
		return c.signer()
	case "vouch":
		return c.vouch()
	case "rules":
		return c.rules()
	case "rule":
		return c.setRule()
	case "private":
		return c.private()
	case "hooks":
		return c.simple(func() (interface{}, error) { return c.client.Hooks() })
	case "health", "status":
		return c.simple(func() (interface{}, error) { return c.client.Status() })
	case "topology":
		return c.simple(func() (interface{}, error) { return c.client.Topology() })
	case "activity":
		return c.activity()
	case "doctor":
		return c.doctor()
	case "check", "consistency":
		return c.check()
	case "repair":
		return c.repair()
	case "export":
		return c.export()
	case "restore":
		return c.restore()
	case "import":
		return c.importFile()
	case "snapshot":
		return c.snapshot()
	case "chat":
		return c.chat()
	case "say":
		return c.say()
	case "metrics":
		return c.metrics()
	default:
		flag.Usage()
		return exitError, fmt.Errorf("unknown command %q", name)
	}
}

// arg returns positional argument i, or "".
func (c *command) arg(i int) string {
	if i < len(c.args) {
		return c.args[i]
	}
	return ""
}

func (c *command) get() (int, error) {
	key := c.arg(0)
	if key == "" {
		return exitError, fmt.Errorf("get needs a key")
	}
	value, version, err := c.client.Get(key)
	if err != nil {
		return codeFor(err), err
	}
	if c.asJSON {
		return exitOK, writeJSON(client.Entry{Key: key, Value: value, Version: version})
	}
	if c.file != "" {
		return exitOK, writeFileAtomic(c.file, []byte(value), 0o600)
	}
	// No trailing newline: a value is bytes, and `$(rezoagwectl get k)` should
	// be the value rather than the value plus whatever this chose to add.
	_, err = io.WriteString(os.Stdout, value)
	return exitOK, err
}

func (c *command) put() (int, error) {
	key := c.arg(0)
	if key == "" {
		return exitError, fmt.Errorf("put needs a key")
	}
	value := c.arg(1)
	switch {
	case c.file != "" && len(c.args) > 1:
		return exitError, fmt.Errorf("give a value or -file, not both")
	case c.file != "":
		data, err := readValueFile(c.file, c.large)
		if err != nil {
			return exitError, err
		}
		value = string(data)
	case len(c.args) < 2:
		// Reading stdin is what makes `... | rezoagwectl put k` work, and what
		// lets a value contain the characters a shell would otherwise eat.
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return exitError, err
		}
		value = string(data)
	}
	version, err := c.client.Put(key, value, client.PutOptions{TTL: c.ttl, IfMatch: c.ifMatch, Durable: c.durable, Confirm: c.confirm})
	if err != nil {
		return codeFor(err), err
	}
	fmt.Println(version)
	return exitOK, nil
}

func (c *command) incr() (int, error) {
	key := c.arg(0)
	if key == "" {
		return exitError, fmt.Errorf("incr needs a key")
	}
	by := int64(1)
	if len(c.args) > 1 {
		var err error
		if by, err = strconv.ParseInt(c.args[1], 10, 64); err != nil {
			return exitError, fmt.Errorf("malformed amount %q", c.args[1])
		}
	}
	return c.typed(c.write().Increment(key, by))
}

func (c *command) element(op func(key, elem string) (string, error)) (int, error) {
	if len(c.args) < 2 {
		return exitError, fmt.Errorf("give a key and an element, or a field")
	}
	return c.typed(op(c.args[0], c.args[1]))
}

// write is the client whose typed operations wait for the confirmation asked for.
func (c *command) write() *client.Client { return c.client.Confirming(c.confirm, c.durable) }

func (c *command) hset() (int, error) {
	if len(c.args) < 2 {
		return exitError, fmt.Errorf("hset needs a key and a field")
	}
	value := c.arg(2)
	if len(c.args) < 3 {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return exitError, err
		}
		value = string(data)
	}
	return c.typed(c.write().SetField(c.args[0], c.args[1], value))
}

// confirmKey has other nodes save what this one holds, whoever wrote it.
func (c *command) confirmKey() (int, error) {
	key := c.arg(0)
	if key == "" {
		return exitError, fmt.Errorf("confirm needs a key")
	}
	ask := client.Confirm{}
	if c.confirm != nil {
		ask = *c.confirm
	}
	out, err := c.client.ConfirmKey(key, ask, c.durable)
	if err != nil && !client.Unconfirmed(err) {
		return codeFor(err), err
	}
	if c.asJSON {
		if err := writeJSON(out); err != nil {
			return exitError, err
		}
	} else {
		fmt.Println(out)
	}
	if err != nil {
		return codeFor(err), nil
	}
	return exitOK, nil
}

func parseConfirm(copies string, timeout time.Duration) (*client.Confirm, error) {
	switch {
	case timeout < 0:
		return nil, fmt.Errorf("-confirm-timeout must not be negative")
	case copies == "" && timeout == 0:
		return nil, nil
	case copies == "" || copies == "all":
		return &client.Confirm{Timeout: timeout}, nil
	}
	n, err := strconv.Atoi(copies)
	if err != nil || n < 1 {
		return nil, fmt.Errorf("-confirm takes a number of nodes or all, got %q", copies)
	}
	return &client.Confirm{Copies: n, Timeout: timeout}, nil
}

func readValueFile(path string, large bool) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() >= pb.LargeFileBytes && !large {
		return nil, fmt.Errorf("%s is %d bytes; every node would keep a copy, so files from %d MiB on need -large",
			path, info.Size(), pb.LargeFileBytes>>20)
	}
	return os.ReadFile(path)
}

func (c *command) typed(value string, err error) (int, error) {
	if err != nil {
		return codeFor(err), err
	}
	fmt.Println(value)
	return exitOK, nil
}

func (c *command) del() (int, error) {
	key := c.arg(0)
	if key == "" {
		return exitError, fmt.Errorf("del needs a key")
	}
	if err := c.client.Remove(key, client.DeleteOptions{IfMatch: c.ifMatch, Durable: c.durable, Confirm: c.confirm}); err != nil {
		return codeFor(err), err
	}
	return exitOK, nil
}

func (c *command) list() (int, error) {
	entries := []client.Entry{}
	for after := ""; ; {
		page, err := c.client.Page(c.arg(0), c.contains, after, 500)
		if errors.Is(err, client.ErrNoPages) && c.contains == "" {
			page.Entries, err = c.client.List(c.arg(0))
			page.Next = ""
		}
		if err != nil {
			return codeFor(err), err
		}
		if c.asJSON {
			entries = append(entries, page.Entries...)
		} else {
			printEntries(page.Entries)
		}
		if after = page.Next; after == "" {
			break
		}
	}
	if c.asJSON {
		return exitOK, writeJSON(entries)
	}
	return exitOK, nil
}

func describe(value, private string) string {
	if private == string(model.PrivateLocked) {
		return lockedValue
	}
	return pb.DescribeValue(value)
}

const lockedValue = "(private: this node is not one of its readers)"

func printEntries(entries []client.Entry) {
	for _, e := range entries {
		line := e.Key + "\t" + describe(e.Value, e.Private)
		if e.ExpiresAt > 0 {
			line += fmt.Sprintf("\t(expires in %s)", time.Until(time.Unix(e.ExpiresAt, 0)).Round(time.Second))
		}
		fmt.Println(line)
	}
}

func (c *command) watch() (int, error) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if c.reconnect {
		err := c.client.Follow(ctx, client.FollowOptions{
			Prefix: c.arg(0),
			OnDisconnect: func(err error, wait time.Duration) {
				fmt.Fprintf(os.Stderr, "rezoagwectl: disconnected (%v), trying again in %s\n", err, wait.Round(time.Millisecond))
			},
		}, c.printWatch)
		if errors.Is(err, context.Canceled) {
			return exitOK, nil
		}
		return codeFor(err), err
	}

	events, errCh := c.client.Watch(c.arg(0), ctx.Done())
	for ev := range events {
		if err := c.printWatch(ev); err != nil {
			return exitError, err
		}
	}
	if err := <-errCh; err != nil {
		return codeFor(err), err
	}
	return exitOK, nil
}

// printWatch writes one event, with -json as one line: a stream is read as it
// comes, and a reader has to know where an event ends.
func (c *command) printWatch(ev client.WatchEvent) error {
	switch ev.Name {
	case "snapshot":
		if ev.Resnapshot {
			// Loudly, and on stderr: a watch with a hole in it that says
			// nothing is worse than no watch.
			fmt.Fprintln(os.Stderr, "rezoagwectl: some changes were missed; what follows replaces everything before it")
		}
		if c.asJSON {
			out := map[string]interface{}{"event": "snapshot", "entries": ev.Snapshot}
			if ev.Resnapshot {
				out["reset"] = true
			}
			return json.NewEncoder(os.Stdout).Encode(out)
		}
		for _, e := range ev.Snapshot {
			if _, err := fmt.Printf("= %s\t%s\n", e.Key, describe(e.Value, e.Private)); err != nil {
				return err
			}
		}
	case "dropped":
		fmt.Fprintf(os.Stderr, "rezoagwectl: %d event(s) dropped; this stream has holes in it\n", ev.Dropped)
	case "kv":
		if c.asJSON {
			return json.NewEncoder(os.Stdout).Encode(ev.Event)
		}
		u := ev.Event.Update
		mark := "+"
		if u.Action == "delete" {
			mark = "-"
		}
		_, err := fmt.Printf("%s %s\t%s\t(%s)\n", mark, u.Key, describe(u.Value, string(ev.Event.Private)), ev.Event.Source)
		return err
	}
	return nil
}

func (c *command) history() (int, error) {
	key := c.arg(0)
	if key == "" {
		return exitError, fmt.Errorf("history needs a key")
	}
	out, err := c.client.History(key)
	if err != nil {
		return codeFor(err), err
	}
	return exitOK, writeJSON(out)
}

func (c *command) activity() (int, error) {
	lines, err := c.client.Activity()
	if err != nil {
		return codeFor(err), err
	}
	if c.asJSON {
		return exitOK, writeJSON(lines)
	}
	for _, l := range lines {
		fmt.Println(l)
	}
	return exitOK, nil
}

func (c *command) simple(get func() (interface{}, error)) (int, error) {
	v, err := get()
	if err != nil {
		return codeFor(err), err
	}
	return exitOK, writeJSON(v)
}

func (c *command) doctor() (int, error) {
	report, err := c.client.Doctor()
	if err != nil {
		return codeFor(err), err
	}
	fmt.Print(report)
	return exitOK, nil
}

// check exits 4 on a divergent cluster, so a cron job can branch on it without
// reading the report.
func (c *command) check() (int, error) {
	report, converged, err := c.client.Consistency()
	if err != nil {
		return codeFor(err), err
	}
	if err := writeJSON(report); err != nil {
		return exitError, err
	}
	if !converged {
		return exitDivergent, nil
	}
	return exitOK, nil
}

// repair is the one command here that can make a cluster worse, so it says
// what it is about to do and names the node it will do it from.
func (c *command) repair() (int, error) {
	if c.applyPlan != "" {
		data, err := os.ReadFile(c.applyPlan)
		if err != nil {
			return exitError, err
		}
		var plan node.RepairPlan
		if err := json.Unmarshal(data, &plan); err != nil {
			return exitError, err
		}
		out, err := c.client.ApplyRepairPlan(plan)
		if err != nil {
			return codeFor(err), err
		}
		if err := writeJSON(out); err != nil {
			return exitError, err
		}
		if !out.Complete {
			return 4, nil
		}
		return exitOK, nil
	}
	if c.preview && c.planID != "" {
		out, err := c.client.RepairPlanPage(c.planID, c.offset, c.limit)
		if err != nil {
			return codeFor(err), err
		}
		return exitOK, writeJSON(out)
	}
	if c.preview {
		out, err := c.client.PreviewRepair(c.args, c.divergent, c.offset, c.limit)
		if err != nil {
			return codeFor(err), err
		}
		return exitOK, writeJSON(out)
	}
	if c.divergent {
		out, err := c.client.RepairDivergent()
		if err != nil {
			return codeFor(err), err
		}
		return exitOK, writeJSON(out)
	}
	if len(c.args) == 0 {
		return exitError, fmt.Errorf(
			"repair needs the keys to repair, or -divergent to use this node's consistency check")
	}
	out, err := c.client.Repair(c.args)
	if err != nil {
		return codeFor(err), err
	}
	return exitOK, writeJSON(out)
}

func (c *command) export() (int, error) {
	data, err := c.client.Export()
	if err != nil {
		return codeFor(err), err
	}
	data = c.exports.Seal(vault.Export, data)
	if path := c.arg(0); path != "" {
		if err := writeFileAtomic(path, data, 0o600); err != nil {
			// The temp file's name is an implementation detail; say which
			// export failed.
			return exitError, fmt.Errorf("write export to %s: %w", path, err)
		}
		return exitOK, nil
	}
	_, err = os.Stdout.Write(data)
	return exitOK, err
}

func (c *command) importFile() (int, error) {
	path := c.arg(0)
	var data []byte
	var err error
	if path == "" || path == "-" {
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(path)
	}
	if err == nil {
		data, err = c.openExport(data)
	}
	if err != nil {
		return exitError, err
	}
	res, err := c.client.ImportEntries(data, c.seed)
	if err != nil {
		return codeFor(err), err
	}
	fmt.Printf("%d entr%s applied\n", res.Applied, plural(res.Applied))
	if res.Refused > 0 {
		return exitError, fmt.Errorf("%d entr%s refused, first %s", res.Refused, plural(res.Refused), res.Refusal)
	}
	return exitOK, nil
}

func (c *command) snapshot() (int, error) {
	path, err := c.client.Snapshot()
	if err != nil {
		return codeFor(err), err
	}
	fmt.Println(path)
	return exitOK, nil
}

func (c *command) chat() (int, error) {
	if c.search != "" || c.before != "" || c.limitGiven {
		page, err := c.client.ChatPage(c.before, c.search, c.limit)
		if err != nil {
			return codeFor(err), err
		}
		if c.asJSON {
			return exitOK, writeJSON(page)
		}
		for _, e := range page.Lines {
			nick := e.Nick
			if nick == "" {
				nick = e.Sender
			}
			fmt.Printf("%s <%s> %s\n", time.Unix(e.TS, 0).Format("2006-01-02 15:04"), nick, e.Text)
		}
		if page.Next != "" {
			fmt.Fprintf(os.Stderr, "rezoagwectl: older lines: -before %s\n", page.Next)
		}
		return exitOK, nil
	}
	log, err := c.client.Chat()
	if err != nil {
		return codeFor(err), err
	}
	if c.asJSON {
		return exitOK, writeJSON(log)
	}
	for _, e := range log {
		nick, _ := e["nick"].(string)
		if nick == "" {
			nick, _ = e["sender"].(string)
		}
		text, _ := e["text"].(string)
		fmt.Printf("<%s> %s\n", nick, text)
	}
	return exitOK, nil
}

func (c *command) say() (int, error) {
	text := strings.Join(c.args, " ")
	if text == "" {
		return exitError, fmt.Errorf("say needs something to say")
	}
	if err := c.client.Say(text); err != nil {
		return codeFor(err), err
	}
	return exitOK, nil
}

func (c *command) metrics() (int, error) {
	out, err := c.client.Metrics()
	if err != nil {
		return codeFor(err), err
	}
	fmt.Print(out)
	return exitOK, nil
}

// codeFor maps an error to the exit code a script should branch on.
func codeFor(err error) int {
	switch {
	case client.NotFound(err):
		return exitNotFound
	case client.Unconfirmed(err):
		return exitUnconfirmed
	case client.Conflict(err):
		return exitConflict
	default:
		return exitError
	}
}

func writeJSON(v interface{}) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func plural(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}
