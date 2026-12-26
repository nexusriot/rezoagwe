// Package httpapi exposes a node over HTTP, which is what makes the store
// scriptable — and what makes the cluster testable end to end without driving
// a terminal UI.
package httpapi

import (
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nexusriot/rezoagwe/pkg/discovery/diagnostics"
	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/vault"
)

// maxBody caps a request body: a PUT value or an import file.
const maxBody = 32 << 20

// readBody reads a request body, refusing one past maxBody rather than
// truncating it.
//
// io.LimitReader stops at the limit and reports no error, so a PUT one byte
// over used to store the first maxBody bytes and answer 204: the client is
// told its value was written, and what the cluster replicates is a prefix of
// it. A body that does not fit has to be refused, not silently shortened.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, http.StatusRequestEntityTooLarge, "body exceeds %d bytes", maxBody)
			return nil, false
		}
		writeErr(w, http.StatusBadRequest, "read body: %s", err)
		return nil, false
	}
	return body, true
}

// Config describes the gateway.
//
// The gateway is a full read/write control surface on a cluster that
// authenticates every packet on the wire, and for a long time it authenticated
// nothing at all: anything that could reach the port could rewrite the whole
// store through POST /import?mode=seed. Token and TLS exist so binding it to
// anything but loopback is a defensible thing to do.
type Config struct {
	Addr string
	// Token, when set, is required on every request as either
	// "Authorization: Bearer <token>" or "X-Rezoagwe-Token: <token>".
	Token string
	// TLSCert and TLSKey serve HTTPS. A token over plain HTTP is a token on the
	// wire, so the two belong together on any network worth authenticating on.
	//
	// TLSAuto as TLSCert, without a TLSKey, makes a certificate and keeps it in
	// TLSFile, encrypted by Vault if there is one. With no TLSFile it lasts as long
	// as the gateway.
	TLSCert string
	TLSKey  string
	TLSFile string
	Vault   *vault.Vault
	// ReadOnly refuses every mutating request, which is what makes a gateway
	// safe to expose to a dashboard or a scraper.
	ReadOnly bool
	// Web serves a page for browsers under /ui/. It needs a Token.
	Web bool
}

// Server wraps an http.Server bound to a node.
type Server struct {
	node *node.Node
	http *http.Server
	addr string
	cfg  Config
	// loopback is set when the listener only accepts local connections, which
	// is what lets refuseBrowsers pin the Host header.
	loopback bool
	own      *ownCert // with TLSAuto
}

// Serve starts the gateway and returns immediately.
func Serve(cfg Config, n *node.Node) (*Server, error) {
	auto := cfg.TLSCert == TLSAuto && cfg.TLSKey == ""
	if !auto && (cfg.TLSCert == "") != (cfg.TLSKey == "") {
		return nil, fmt.Errorf("TLS needs both a certificate and a key")
	}
	if cfg.Web && cfg.Token == "" {
		return nil, ErrWebNeedsToken
	}
	var tlsConfig *tls.Config
	var own *ownCert
	if auto {
		var err error
		if own, err = newOwnCert(cfg.TLSFile, cfg.Vault, certHosts(n.Addr())); err != nil {
			return nil, fmt.Errorf("make a gateway TLS certificate: %w", err)
		}
		tlsConfig = &tls.Config{GetCertificate: own.get}
	} else if cfg.TLSCert != "" {
		cert, err := tls.LoadX509KeyPair(cfg.TLSCert, cfg.TLSKey)
		if err != nil {
			return nil, fmt.Errorf("load gateway TLS certificate: %w", err)
		}
		tlsConfig = &tls.Config{Certificates: []tls.Certificate{cert}}
	}
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return nil, err
	}
	s := &Server{node: n, addr: ln.Addr().String(), cfg: cfg, own: own}
	s.loopback = isLoopbackListener(ln.Addr())
	s.http = &http.Server{
		Handler:           s.mux(),
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         tlsConfig,
	}
	if cfg.TLSCert != "" {
		go s.http.ServeTLS(ln, "", "")
	} else {
		go s.http.Serve(ln)
	}
	return s, nil
}

// TLS reports whether the gateway is serving HTTPS.
func (s *Server) TLS() bool { return s.cfg.TLSCert != "" }

// Certificate says how to recognise a certificate this node made: its fingerprint,
// as browsers show it, and the pin for rezoagwectl. Both are empty without TLSAuto.
func (s *Server) Certificate() (fingerprint, pin string) {
	if s.own == nil {
		return "", ""
	}
	return s.own.fingerprints()
}

// URL is the base address a client should use.
func (s *Server) URL() string {
	if s.TLS() {
		return "https://" + s.addr
	}
	return "http://" + s.addr
}

// Addr is the resolved listen address, useful when the caller asked for :0.
func (s *Server) Addr() string { return s.addr }

func (s *Server) Close() error { return s.http.Close() }

func (s *Server) mux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.HandleFunc("GET /peers", s.handlePeers)
	mux.HandleFunc("GET /activity", s.handleActivity)
	mux.HandleFunc("GET /kv", s.handleList)
	mux.HandleFunc("GET /kv/{key...}", s.handleGet)
	mux.HandleFunc("PUT /kv/{key...}", s.handlePut)
	mux.HandleFunc("DELETE /kv/{key...}", s.handleDelete)
	mux.HandleFunc("POST /counter/{key...}", s.handleCounter)
	mux.HandleFunc("POST /set/{key...}", s.handleSet)
	mux.HandleFunc("POST /map/{key...}", s.handleMap)
	mux.HandleFunc("POST /confirm/{key...}", s.handleConfirm)
	mux.HandleFunc("GET /history/{key...}", s.handleHistory)
	mux.HandleFunc("GET /signature/{key...}", s.handleSignature)
	mux.HandleFunc("POST /vouch", s.handleVouch)
	mux.HandleFunc("GET /chat", s.handleChatGet)
	mux.HandleFunc("POST /chat", s.handleChatPost)
	mux.HandleFunc("GET /export", s.handleExport)
	mux.HandleFunc("POST /import", s.handleImport)
	mux.HandleFunc("POST /snapshot", s.handleSnapshot)
	mux.HandleFunc("POST /repair", s.handleRepair)
	mux.HandleFunc("POST /repair/preview", s.handleRepairPreview)
	mux.HandleFunc("POST /restore/preview", s.handleRestorePreview)
	mux.HandleFunc("POST /restore/apply", s.handleRestoreApply)
	mux.HandleFunc("GET /restore/jobs", s.handleRestoreJobs)
	mux.HandleFunc("POST /restore/jobs", s.handleRestoreStart)
	mux.HandleFunc("GET /restore/jobs/{id}", s.handleRestoreJob)
	mux.HandleFunc("POST /restore/jobs/{id}/cancel", s.handleRestoreCancel)
	mux.HandleFunc("POST /repair/apply", s.handleRepairApply)
	mux.HandleFunc("GET /members", s.handleMembers)
	mux.HandleFunc("POST /members/{member}", s.handleSetMember)
	mux.HandleFunc("POST /invites", s.handleInvite)
	mux.HandleFunc("DELETE /invites/{id}", s.handleUninvite)
	mux.HandleFunc("GET /key", s.handleKey)
	mux.HandleFunc("POST /key", s.handleChangeKey)
	mux.HandleFunc("GET /rules", s.handleRules)
	mux.HandleFunc("POST /rules", s.handleSetRule)
	mux.HandleFunc("GET /private", s.handlePrivate)
	mux.HandleFunc("POST /private", s.handleSetReaders)
	mux.HandleFunc("GET /hooks", s.handleHooks)
	mux.HandleFunc("GET /topology", s.handleTopology)
	mux.HandleFunc("GET /diagnostics", s.handleDiagnostics)
	mux.HandleFunc("GET /consistency", s.handleConsistency)
	mux.HandleFunc("GET /session", s.handleSession)
	mux.HandleFunc("GET /events", s.handleEvents)
	api := s.refuseBrowsers(s.authenticate(s.guardWrites(mux)))
	if s.cfg.Web {
		api = s.web(api)
	}
	return s.count(s.thisHost(api))
}

// refuseBrowsers keeps web pages off the gateway.
//
// With no token (the default) every route is open to anything that can reach
// the port — and a browser on the same machine can always reach 127.0.0.1. A
// page the user merely visits could send a "simple" cross-origin POST (a
// text/plain body needs no CORS preflight) to /import, /repair or /chat and
// rewrite the cluster, without ever reading a response. DNS rebinding goes
// further: the page's own hostname is re-pointed at 127.0.0.1, the request is
// then same-origin, and GET /export can be read back.
//
// The only browser with business here is the one showing the gateway's own page
// (web.go), when that is on. Its requests come from this origin and carry the
// token. rezoagwectl, the Go client, curl and Prometheus send no Origin. So:
//   - any request carrying an Origin header, or a Sec-Fetch-Site other than
//     "none", is refused, unless it is from that page;
//   - on a loopback-only listener the Host header must name a loopback
//     address or "localhost", which is what defeats rebinding there.
//
// A gateway bound to a LAN address cannot know every name it is reached by,
// so only the first rule applies to it; that is what -http-token is for.
func (s *Server) refuseBrowsers(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.ownPage(r) {
			h.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Origin") != "" {
			writeErr(w, http.StatusForbidden, "browser requests are refused (Origin %q)", r.Header.Get("Origin"))
			return
		}
		if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "none" {
			writeErr(w, http.StatusForbidden, "browser requests are refused (Sec-Fetch-Site %q)", site)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// thisHost refuses requests for another name on a loopback listener.
func (s *Server) thisHost(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if s.loopback && !loopbackHost(r.Host) {
			writeErr(w, http.StatusMisdirectedRequest, "host %q is not this loopback gateway", r.Host)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// isLoopbackListener reports whether addr is bound to a loopback IP (and so
// not to a wildcard or a LAN address).
func isLoopbackListener(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP != nil && tcp.IP.IsLoopback()
}

// loopbackHost reports whether a Host header names this machine by a loopback
// literal or "localhost", with or without a port.
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) count(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.node.Metrics.HTTPRequests.Add(1)
		h.ServeHTTP(w, r)
	})
}

// authenticate refuses every request without the token, including /health and
// /metrics. There is deliberately no exemption: an unauthenticated route is a
// route somebody eventually hangs something else off, and a liveness probe can
// carry a header as easily as a browser can.
func (s *Server) authenticate(h http.Handler) http.Handler {
	if s.cfg.Token == "" {
		return h
	}
	want := []byte(s.cfg.Token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("X-Rezoagwe-Token")
		if got == "" {
			if after, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
				got = after
			}
		}
		// Constant time, so a wrong token cannot be found one byte at a time.
		if subtle.ConstantTimeCompare([]byte(got), want) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="rezoagwe"`)
			writeErr(w, http.StatusUnauthorized, "missing or invalid token")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// guardWrites refuses anything that would change the store or the cluster.
func (s *Server) guardWrites(h http.Handler) http.Handler {
	if !s.cfg.ReadOnly {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			h.ServeHTTP(w, r)
		default:
			writeErr(w, http.StatusForbidden, "gateway is read-only")
		}
	})
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, format string, args ...interface{}) {
	writeJSON(w, code, map[string]string{"error": fmt.Sprintf(format, args...)})
}

// formatVersion renders a version as an ETag-friendly "counter.node".
func formatVersion(v pb.Version) string {
	return strconv.FormatUint(v.Counter, 10) + "." + v.Node
}

// parseVersion reads the form produced by formatVersion. The empty string and
// "*" both mean "the key must not exist", matching the If-Match convention.
func parseVersion(s string) (pb.Version, error) {
	s = strings.Trim(s, `"`)
	if s == "" || s == "*" {
		return pb.Version{}, nil
	}
	s, _, _ = strings.Cut(s, "+") // the revision of a typed value; see etagOf
	counter, node, ok := strings.Cut(s, ".")
	if !ok {
		return pb.Version{}, fmt.Errorf("malformed version %q", s)
	}
	c, err := strconv.ParseUint(counter, 10, 64)
	if err != nil {
		return pb.Version{}, fmt.Errorf("malformed version %q", s)
	}
	return pb.Version{Counter: c, Node: node}, nil
}

// condition reads a conditional header, reporting whether the client sent it
// at all.
//
// http.Header.Get cannot tell "no If-Match" from "If-Match:" with an empty
// value, and the two mean opposite things here: no header is an unconditional
// write, while an empty value is a condition — parseVersion reads it as the
// zero version, i.e. "the key must not exist". Testing the value for
// emptiness, as this used to, silently turned the second into the first, so a
// client that built its header from the ETag of a key that did not exist yet
// got an unconditional overwrite from the one request it wrote specifically to
// avoid one. A malformed If-Match is already refused with 400; an empty one
// has to fail closed too, not open.
func condition(r *http.Request, name string) (string, bool) {
	values, ok := r.Header[textproto.CanonicalMIMEHeaderKey(name)]
	if !ok || len(values) == 0 {
		return "", false
	}
	return values[0], true
}

// etagMatches implements the If-None-Match list form, including "*".
//
// Quotes are trimmed from both sides. If-Match on this same gateway goes
// through parseVersion, which tolerates the bare form — and the version a
// client reads from GET /kv is unquoted JSON — so being strict on only one of
// the two conditional headers would be an inconsistency of ours, not the
// client's.
func etagMatches(header, etag string) bool {
	want := strings.Trim(etag, `"`)
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.Trim(strings.TrimSpace(candidate), `"`)
		if candidate == "*" || candidate == want {
			return true
		}
	}
	return false
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.node.Status())
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	io.WriteString(w, s.node.Metrics.Snapshot().Prometheus())
}

func (s *Server) handlePeers(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.node.Peers())
}

func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.node.Activity())
}

// handleRepair makes this node's copy of the named keys authoritative.
//
// A write surface in the strongest sense: it overwrites those keys on every
// replica. The keys have to be named — or `?divergent=true` has to be passed,
// which names them from this node's own consistency check — because "repair
// everything" on the wrong node is how a cluster is overwritten with stale
// data, and nothing in the protocol can tell which replica was right.
func (s *Server) handleRepair(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("divergent") == "true" {
		consistency, repair := s.node.RepairDivergent()
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"consistency": consistency,
			"repair":      repair,
		})
		return
	}

	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		Keys []string `json:"keys"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed body: %s", err)
		return
	}
	if len(req.Keys) == 0 {
		writeErr(w, http.StatusBadRequest,
			"name the keys to repair, or pass ?divergent=true to use this node's consistency check")
		return
	}
	writeJSON(w, http.StatusOK, s.node.Repair(req.Keys))
}

// handleSnapshot writes an out-of-band snapshot, for a backup taken before a
// risky change rather than on the timer.
func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	path, err := s.node.WriteSnapshot()
	if err != nil {
		writeErr(w, http.StatusConflict, "%s", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"path": path})
}

func (s *Server) handleTopology(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.node.Topology())
}

// handleDiagnostics answers with the findings by default and the whole snapshot
// on request, because the findings are what a person reads and the snapshot is
// what they paste into a bug report.
func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	snap := s.node.Diagnostics()
	now := time.Now()
	if r.URL.Query().Get("format") == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, diagnostics.Report(snap, now))
		return
	}
	checks := diagnostics.Checks(snap, now)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"worst":    diagnostics.Worst(checks),
		"checks":   checks,
		"snapshot": snap,
	})
}

// handleConsistency asks every peer what it holds and reports who disagrees.
// It dials peers, so it is slower than every other route here by design.
func (s *Server) handleConsistency(w http.ResponseWriter, r *http.Request) {
	report := s.node.CheckConsistency()
	code := http.StatusOK
	if !report.Converged {
		// A divergent cluster is not a failed request, but a script polling
		// this should be able to branch on the status alone.
		code = http.StatusConflict
	}
	writeJSON(w, code, report)
}

// kvItem is one key in a listing.
type kvItem struct {
	Truncated bool   `json:"truncated,omitempty"`
	Key       string `json:"key"`
	Value     string `json:"value"`
	Version   string `json:"version"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	Type      string `json:"type,omitempty"`
	// Enc is "b64" when Value is base64, because the bytes are not text.
	Enc string `json:"enc,omitempty"`
	// Private is "open" for a private value, and "locked" for one this node cannot
	// read. Value is empty then.
	Private string `json:"private,omitempty"`
}

func newItem(e model.Entry) kvItem {
	it := kvItem{Key: e.Key, Version: formatVersion(e.Version), ExpiresAt: e.ExpiresAt, Type: e.Type, Private: string(e.Private)}
	it.Value, it.Enc = pb.EncodeValue(e.Value)
	return it
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	prefix := r.URL.Query().Get("prefix")
	if watch := r.URL.Query().Get("watch"); watch != "" && watch != "0" && watch != "false" {
		s.handleWatch(w, r, prefix)
		return
	}
	q := r.URL.Query()
	if q.Has("after") {
		s.handlePage(w, r, prefix)
		return
	}
	if q.Has("contains") {
		writeErr(w, 400, "contains needs a page: give after, empty for the first one")
		return
	}
	if q.Has("limit") {
		limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
		if err != nil || limit < 1 || limit > 500 {
			writeErr(w, 400, "limit must be 1–500")
			return
		}
		offset := 0
		if raw := r.URL.Query().Get("offset"); raw != "" {
			offset, err = strconv.Atoi(raw)
			if err != nil || offset < 0 {
				writeErr(w, 400, "offset must be nonnegative")
				return
			}
		}
		entries, total := s.node.Model.Store.PageAt(prefix, offset, limit)
		writeJSON(w, 200, map[string]interface{}{"entries": items(entries, q.Get("preview") == "true"),
			"total": total, "offset": min(offset, total), "limit": limit})
		return
	}
	entries := s.node.Entries()
	if prefix != "" {
		entries = slices.DeleteFunc(entries, func(e model.Entry) bool { return !strings.HasPrefix(e.Key, prefix) })
	}
	writeJSON(w, http.StatusOK, items(entries, false))
}

// pageLimit reads the size of a page.
func pageLimit(w http.ResponseWriter, r *http.Request) (int, bool) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return 100, true
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > 500 {
		writeErr(w, 400, "limit must be 1–500")
		return 0, false
	}
	return limit, true
}

// handlePage lists the keys after one of them, so that writes between two pages
// neither hide a key nor show one twice.
func (s *Server) handlePage(w http.ResponseWriter, r *http.Request, prefix string) {
	limit, ok := pageLimit(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	page := s.node.Model.Store.PageAfter(prefix, q.Get("contains"), q.Get("after"), limit)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"entries": items(page.Entries, q.Get("preview") == "true"), "next": page.Next, "limit": limit})
}

// items renders entries, with preview only the start of long values.
func items(entries []model.Entry, preview bool) []kvItem {
	out := make([]kvItem, 0, len(entries))
	for _, e := range entries {
		it := newItem(e)
		if preview && len(it.Value) > 512 {
			v := it.Value[:512] // still whole base64: a multiple of four
			for !utf8.ValidString(v) {
				v = v[:len(v)-1]
			}
			it.Value, it.Truncated = v, true
		}
		out = append(out, it)
	}
	return out
}

// watchPing is how often an idle stream writes a comment. A watch on a quiet
// prefix is indistinguishable from a dead connection otherwise, and anything
// between the client and the node will eventually reclaim one.
const watchPing = 20 * time.Second

// handleWatch streams store mutations as server-sent events.
//
// The subscription is opened *before* the baseline is read, so a write that
// lands between the two is delivered rather than lost. That can re-send an
// entry the snapshot already carried; every event names its version, so a
// client discards the duplicate with a comparison it has to make anyway. The
// other order drops the write silently, which is the bug this endpoint exists
// to stop people writing by hand against a poll.
func (s *Server) handleWatch(w http.ResponseWriter, r *http.Request, prefix string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	cursor := r.Header.Get("Last-Event-ID")
	watcher, replay, err := s.node.WatchFrom(prefix, cursor)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "resnapshot_required"})
		return
	}
	defer watcher.Close()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// Nothing here is a byte stream a proxy should buffer up for efficiency.
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	if cursor == "" {
		entries := s.node.Entries()
		baseline := make([]kvItem, 0, len(entries))
		for _, e := range entries {
			if prefix != "" && !strings.HasPrefix(e.Key, prefix) {
				continue
			}
			baseline = append(baseline, newItem(e))
		}
		fmt.Fprintf(w, "id: %s\n", watcher.Cursor)
		if !writeEvent(w, "snapshot", baseline) {
			return
		}
	} else {
		for _, ev := range replay {
			fmt.Fprintf(w, "id: %s\n", watcher.Token(ev.ID))
			if !writeEvent(w, "kv", ev) {
				return
			}
		}
		fmt.Fprintf(w, "id: %s\n", watcher.Cursor)
		if !writeEvent(w, "ready", map[string]string{"cursor": watcher.Cursor}) {
			return
		}
	}
	flusher.Flush()

	ping := time.NewTicker(watchPing)
	defer ping.Stop()
	ctx := r.Context()
	// Drops are reported on the stream itself. A client told nothing cannot
	// tell a key that did not change from one it was too slow to hear about.
	reported := uint64(0)
	for {
		select {
		case <-ctx.Done():
			return
		case ev, open := <-watcher.C:
			if !open {
				return
			}
			if dropped := watcher.Dropped(); dropped > reported {
				reported = dropped
				if !writeEvent(w, "dropped", map[string]uint64{"events": dropped}) {
					return
				}
				writeEvent(w, "resnapshot", map[string]string{"reason": "consumer fell behind"})
				flusher.Flush()
				return
			}
			fmt.Fprintf(w, "id: %s\n", watcher.Token(ev.ID))
			if !writeEvent(w, "kv", ev) {
				return
			}
			flusher.Flush()
		case <-ping.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// writeEvent frames one server-sent event, reporting whether the client is
// still there.
func writeEvent(w http.ResponseWriter, name string, v interface{}) bool {
	payload, err := json.Marshal(v)
	if err != nil {
		return false
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, payload)
	return err == nil
}

// etagOf identifies what a read of the entry returned. For a typed value
// the version is not enough: merging a peer's state can change the value under
// the same one, and a poller would be told nothing had happened.
func etagOf(e model.Entry) string {
	if e.Type != "" {
		return `"` + formatVersion(e.Version) + "+" + e.Rev + `"`
	}
	return `"` + formatVersion(e.Version) + `"`
}

// handleCounter adds to a counter and answers with the new total.
func (s *Server) handleCounter(w http.ResponseWriter, r *http.Request) {
	by := int64(1)
	if raw := r.URL.Query().Get("by"); raw != "" {
		var err error
		if by, err = strconv.ParseInt(raw, 10, 64); err != nil {
			writeErr(w, http.StatusBadRequest, "malformed by: %q", raw)
			return
		}
	}
	key := r.PathValue("key")
	ask, ok := confirmOf(w, r)
	if !ok {
		return
	}
	e, err := s.node.Increment(key, by)
	s.finishTyped(w, key, e, err, ask)
}

// handleSet adds the body to a set, or removes it with ?op=remove, and answers
// with the elements.
func (s *Server) handleSet(w http.ResponseWriter, r *http.Request) {
	op := s.node.AddElement
	switch raw := r.URL.Query().Get("op"); raw {
	case "", "add":
	case "remove":
		op = s.node.RemoveElement
	default:
		writeErr(w, http.StatusBadRequest, "op must be add or remove, got %q", raw)
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	key := r.PathValue("key")
	ask, ok := confirmOf(w, r)
	if !ok {
		return
	}
	e, err := op(key, string(body))
	s.finishTyped(w, key, e, err, ask)
}

// handleMap gives the field named in ?field= the body as its value, or removes it
// with ?op=remove, and answers with the fields.
func (s *Server) handleMap(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	op := s.node.SetField
	switch raw := q.Get("op"); raw {
	case "", "set":
	case "remove":
		op = func(key, name, _ string) (model.Entry, error) { return s.node.RemoveField(key, name) }
	default:
		writeErr(w, http.StatusBadRequest, "op must be set or remove, got %q", raw)
		return
	}
	if !q.Has("field") {
		writeErr(w, http.StatusBadRequest, "name the field with ?field=")
		return
	}
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	ask, ok := confirmOf(w, r)
	if !ok {
		return
	}
	key := r.PathValue("key")
	e, err := op(key, q.Get("field"), string(body))
	s.finishTyped(w, key, e, err, ask)
}

// confirmOf reads how many other nodes have to save a write before it is
// answered. Nil means none.
func confirmOf(w http.ResponseWriter, r *http.Request) (*node.ConfirmOptions, bool) {
	want, timeout := r.Header.Get("X-Rezoagwe-Confirm"), r.Header.Get("X-Rezoagwe-Confirm-Timeout")
	if want == "" {
		return nil, true
	}
	return parseConfirm(w, want, timeout, r.Header.Get("X-Rezoagwe-Durability") == "durable")
}

func parseConfirm(w http.ResponseWriter, want, timeout string, synced bool) (*node.ConfirmOptions, bool) {
	opt := &node.ConfirmOptions{Synced: synced}
	if want != "all" {
		n, err := strconv.Atoi(want)
		if err != nil || n < 1 {
			writeErr(w, http.StatusBadRequest, "how many nodes have to confirm must be a number from 1, or all; got %q", want)
			return nil, false
		}
		opt.Copies = n
	}
	if timeout != "" {
		d, err := time.ParseDuration(timeout)
		if err != nil || d <= 0 || d > node.MaxConfirmTimeout {
			writeErr(w, http.StatusBadRequest, "malformed confirm timeout %q: up to %s", timeout, node.MaxConfirmTimeout)
			return nil, false
		}
		opt.Timeout = d
	}
	return opt, true
}

// answerConfirmation reports a write whose confirmation was asked for. The write
// itself stands either way.
func answerConfirmation(w http.ResponseWriter, c node.Confirmation) {
	w.Header().Set("X-Rezoagwe-Confirmed", strconv.Itoa(c.Confirmed))
	if !c.OK {
		writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
			"error":        "written here, but not confirmed: " + c.String(),
			"confirmation": c,
		})
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// handleConfirm has other nodes save what this one holds for a key.
func (s *Server) handleConfirm(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	copies := q.Get("copies")
	if copies == "" {
		copies = "all"
	}
	opt, ok := parseConfirm(w, copies, q.Get("timeout"), q.Get("synced") == "true")
	if !ok {
		return
	}
	key := r.PathValue("key")
	c, ok := s.node.ConfirmKey(key, *opt)
	if !ok {
		writeErr(w, http.StatusNotFound, "no such key: %s", key)
		return
	}
	answerConfirmation(w, c)
}

func (s *Server) finishTyped(w http.ResponseWriter, key string, e model.Entry, err error, ask *node.ConfirmOptions) {
	if err != nil {
		writeRefusal(w, key, err)
		return
	}
	if e.Key == "" {
		writeErr(w, http.StatusNotFound, "no such key: %s", key)
		return
	}
	// Read back rather than echoed: it carries the revision the ETag needs.
	if cur, ok := s.node.Entry(key); ok && cur.Version.Equal(e.Version) {
		e = cur
		w.Header().Set("ETag", etagOf(e))
	}
	w.Header().Set("X-Rezoagwe-Type", e.Type)
	if ask != nil {
		c, _ := s.node.ConfirmKey(key, *ask)
		if !c.OK {
			answerConfirmation(w, c)
			return
		}
		w.Header().Set("X-Rezoagwe-Confirmed", strconv.Itoa(c.Confirmed))
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	io.WriteString(w, e.Value)
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	e, ok := s.node.Entry(key)
	if !ok {
		writeErr(w, http.StatusNotFound, "no such key: %s", key)
		return
	}
	etag := etagOf(e)
	w.Header().Set("ETag", etag)
	if e.Type != "" {
		w.Header().Set("X-Rezoagwe-Type", e.Type)
	}
	if e.Private != model.NotPrivate {
		w.Header().Set("X-Rezoagwe-Private", string(e.Private))
	}
	if e.Private == model.PrivateLocked {
		// An empty value would be a wrong one.
		writeErr(w, http.StatusForbidden, "%s is private, and this node is not one of its readers", key)
		return
	}
	if e.ExpiresAt > 0 {
		w.Header().Set("X-Rezoagwe-Expires", strconv.FormatInt(e.ExpiresAt, 10))
	}
	// The version is already the ETag, so a poller can ask "has this changed?"
	// instead of re-fetching a value it holds.
	if match := r.Header.Get("If-None-Match"); match != "" && etagMatches(match, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if pb.IsBinary(e.Value) {
		w.Header().Set("Content-Type", "application/octet-stream")
	} else {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	io.WriteString(w, e.Value)
}

func (s *Server) handlePut(w http.ResponseWriter, r *http.Request) {
	durable := r.Header.Get("X-Rezoagwe-Durability")
	if durable != "" && durable != "memory" && durable != "durable" {
		writeErr(w, 400, "unknown durability request")
		return
	}
	if durable == "durable" && !s.node.Model.SyncsToDisk() {
		writeErr(w, 409, "durable acknowledgement requires journal-sync or disk-sync persistence")
		return
	}
	key := r.PathValue("key")
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	ask, ok := confirmOf(w, r)
	if !ok {
		return
	}
	var ttl time.Duration
	if raw := r.Header.Get("X-Rezoagwe-TTL"); raw != "" {
		secs, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || secs < 0 || secs > int64((1<<63-1)/time.Second) {
			writeErr(w, http.StatusBadRequest, "malformed X-Rezoagwe-TTL: %q", raw)
			return
		}
		ttl = time.Duration(secs) * time.Second
	}

	// If-Match turns the write into a compare-and-swap. Without it the write is
	// unconditional, which is the behaviour a plain PUT should have.
	if match, sent := condition(r, "If-Match"); sent {
		expect, err := parseVersion(match)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "%s", err)
			return
		}
		u, err := s.node.CompareAndSet(key, string(body), ttl, expect)
		if err != nil {
			writeRefusal(w, key, err)
			return
		}
		w.Header().Set("ETag", `"`+formatVersion(u.Version)+`"`)
		s.finishPut(w, r, u, ask)
		return
	}
	u, err := s.node.Set(key, string(body), ttl)
	if err != nil {
		writeRefusal(w, key, err)
		return
	}
	w.Header().Set("ETag", `"`+formatVersion(u.Version)+`"`)
	s.finishPut(w, r, u, ask)
}

// writeRefusal turns the reason a write did not land into a status a client
// can act on.
//
// All of these used to be a 204 with an ETag of the zero version: Set's result
// was discarded, so a value over the size limit, or a key past the key limit,
// was dropped and reported as written. A client has no way to notice that, and
// the three cases need different answers — retry with less, free some keys, or
// re-read and try again.
func writeRefusal(w http.ResponseWriter, key string, err error) {
	switch {
	case errors.Is(err, members.ErrNotWriter):
		writeErr(w, http.StatusForbidden, "%s", err)
	case errors.Is(err, model.ErrVersionMismatch):
		writeErr(w, http.StatusPreconditionFailed, "version mismatch for %s", key)
	case errors.Is(err, model.ErrWrongType), errors.Is(err, members.ErrPrivate):
		writeErr(w, http.StatusConflict, "%s: %s", key, err)
	case errors.Is(err, pb.ErrCountOverflow):
		writeErr(w, http.StatusUnprocessableEntity, "%s: %s", key, err)
	case errors.Is(err, model.ErrNotRepresentable):
		// 422, not 400: the request is well-formed. What cannot be processed is
		// storing it — every replica would hold it under another name.
		writeErr(w, http.StatusUnprocessableEntity,
			"%s (key %q): only values may hold bytes that are not valid UTF-8, not keys, "+
				"elements of a set or fields of a map", err, key)
	case errors.Is(err, model.ErrBinaryNotYet), errors.Is(err, node.ErrNoMaps):
		writeErr(w, http.StatusConflict, "%s: %s", key, err)
	case errors.Is(err, model.ErrUnshippable):
		writeErr(w, http.StatusRequestEntityTooLarge,
			"value for %s is too large to replicate: at most %d bytes once encoded",
			key, pb.MaxReplicableValueBytes)
	case errors.Is(err, model.ErrTooLarge):
		writeErr(w, http.StatusRequestEntityTooLarge, "value for %s exceeds this node's size limit", key)
	case errors.Is(err, model.ErrTooManyKeys):
		writeErr(w, http.StatusInsufficientStorage, "store is at its key limit; %s was not written", key)
	default:
		writeErr(w, http.StatusInternalServerError, "write %s: %s", key, err)
	}
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	ask, ok := confirmOf(w, r)
	if !ok {
		return
	}
	if match, sent := condition(r, "If-Match"); sent {
		expect, err := parseVersion(match)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "%s", err)
			return
		}
		u, err := s.node.CompareAndDelete(key, expect)
		if err != nil {
			writeRefusal(w, key, err)
			return
		}
		s.finishWrite(w, u, ask)
		return
	}
	// The result is not discarded here for the same reason it is not discarded
	// on a PUT: a delete the store will not take is a delete that did not
	// happen, and answering 204 tells the client otherwise. A key that is not
	// valid UTF-8 is the case that reaches this — the tombstone would land on
	// a different key on every replica.
	u, err := s.node.Delete(key)
	if err != nil {
		writeRefusal(w, key, err)
		return
	}
	s.finishWrite(w, u, ask)
}

func (s *Server) finishWrite(w http.ResponseWriter, u pb.KVUpdate, ask *node.ConfirmOptions) {
	if ask != nil {
		answerConfirmation(w, s.node.Confirm(u, *ask))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type historyItem struct {
	Version string `json:"version"`
	Value   string `json:"value,omitempty"`
	Enc     string `json:"enc,omitempty"`
	Deleted bool   `json:"deleted,omitempty"`
	Private string `json:"private,omitempty"`
	Local   bool   `json:"local"`
	At      int64  `json:"at"`
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	h := s.node.History(key)
	out := make([]historyItem, 0, len(h))
	for _, e := range h {
		value, enc := pb.EncodeValue(e.Value)
		out = append(out, historyItem{
			Version: formatVersion(e.Version),
			Value:   value,
			Enc:     enc,
			Deleted: e.Deleted,
			Private: string(e.Private),
			Local:   e.Local,
			At:      e.At.Unix(),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleSignature says who a stored value is from.
func (s *Server) handleSignature(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	sig, ok := s.node.Signature(key)
	if !ok {
		writeErr(w, http.StatusNotFound, "no such key: %s", key)
		return
	}
	writeJSON(w, http.StatusOK, sig)
}

// handleVouch signs values nobody is shown to have written as this node's own:
// the ones named, or with an empty body all of them.
func (s *Server) handleVouch(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		Keys []string `json:"keys"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "malformed list of keys: %s", err)
			return
		}
		if len(req.Keys) == 0 {
			writeErr(w, http.StatusBadRequest, "no keys named; send no body to sign all of them")
			return
		}
	}
	report, err := s.node.Vouch(req.Keys)
	if err != nil {
		writeRefusal(w, "", err)
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleChatGet(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !q.Has("before") && !q.Has("q") && !q.Has("limit") {
		writeJSON(w, http.StatusOK, s.node.Chat())
		return
	}
	limit, ok := pageLimit(w, r)
	if !ok {
		return
	}
	lines, next, err := s.node.Model.ChatPage(q.Get("before"), q.Get("q"), limit)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "%s", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"lines": lines, "next": next})
}

func (s *Server) handleChatPost(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	text := strings.TrimSpace(string(body))
	if text == "" {
		writeErr(w, http.StatusBadRequest, "empty message")
		return
	}
	// Chat crosses the wire as JSON too, so the same bytes are mangled the
	// same way (§5.9). This is the only path that can carry arbitrary ones:
	// every other front end feeds this from a keyboard, which is UTF-8 by
	// construction.
	if !utf8.ValidString(text) {
		writeErr(w, http.StatusUnprocessableEntity,
			"message is not valid UTF-8; it would reach every peer with the invalid bytes "+
				"replaced by U+FFFD while this node kept the original")
		return
	}
	// Submit, not SendChat: the HTTP client gets the same slash commands the
	// TUI has.
	s.node.Submit(text)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	data, err := s.node.Export()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "export: %s", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="rezoagwe-export.json"`)
	w.Write(data)
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	data, ok := readBody(w, r)
	if !ok {
		return
	}
	// mode=seed re-stamps every entry as a local write so it outranks whatever
	// the cluster holds; the default merges by version.
	//
	// An unrecognised mode is refused rather than quietly read as "merge": the
	// two modes differ by whether the file overwrites the whole cluster, so a
	// typo ("mode=SEED") used to answer 200 for a restore that never happened.
	mode := r.URL.Query().Get("mode")
	if mode != "" && mode != "merge" && mode != "seed" {
		writeErr(w, http.StatusBadRequest, "unknown import mode %q: want \"merge\" or \"seed\"", mode)
		return
	}
	seed := mode == "seed"
	res, err := s.node.ImportEntries(data, seed)
	if errors.Is(err, members.ErrNotWriter) {
		writeErr(w, http.StatusForbidden, "%s", err)
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "import: %s", err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRepairPreview(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		ID        string   `json:"id"`
		Keys      []string `json:"keys"`
		Divergent bool     `json:"divergent"`
		Offset    int      `json:"offset"`
		Limit     int      `json:"limit"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, 400, "malformed preview: %s", err)
		return
	}
	if req.ID != "" {
		p := s.node.RepairPlanPage(req.ID, req.Offset, req.Limit)
		if p.Error != "" {
			writeErr(w, 409, "%s", p.Error)
			return
		}
		writeJSON(w, 200, p)
		return
	}
	if req.Divergent {
		req.Keys = s.node.DivergentKeys(s.node.CheckConsistency())
	}
	writeJSON(w, 200, s.node.PreviewRepair(req.Keys, req.Offset, req.Limit))
}
func (s *Server) handleRepairApply(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var plan node.RepairPlan
	if err := json.Unmarshal(body, &plan); err != nil {
		writeErr(w, 400, "malformed plan: %s", err)
		return
	}
	if plan.NodeID == "" || len(plan.Items) == 0 || len(plan.Items) > 500 {
		writeErr(w, 400, "plan must name its source and 1–500 items")
		return
	}
	writeJSON(w, 200, s.node.ApplyRepairPlan(plan))
}

func (s *Server) handleRestorePreview(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		Backup            json.RawMessage `json:"backup"`
		Keys              []string        `json:"keys"`
		DeleteMissing     bool            `json:"delete_missing"`
		AllowCrossCluster bool            `json:"allow_cross_cluster"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, 400, "%s", err)
		return
	}
	plan, err := s.node.PreviewRestore(req.Backup, req.Keys, req.DeleteMissing, req.AllowCrossCluster)
	if err != nil {
		writeErr(w, 400, "%s", err)
		return
	}
	writeJSON(w, 200, plan)
}
func (s *Server) handleRestoreApply(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		ID   string   `json:"id"`
		Keys []string `json:"keys"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, 400, "%s", err)
		return
	}
	report, err := s.node.ApplyRestore(req.ID, req.Keys)
	if err != nil {
		writeErr(w, 409, "%s", err)
		return
	}
	writeJSON(w, 200, report)
}

func (s *Server) handleMembers(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.node.Members.Overview())
}

// handleSetMember records an administrator's decision. The node has to be an
// administrator's: the gateway cannot lend it that.
func (s *Server) handleSetMember(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		Role      string `json:"role"`
		ChangeKey bool   `json:"change_key"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed role: %s", err)
		return
	}
	if req.ChangeKey && req.Role != pb.RoleRemoved {
		writeErr(w, http.StatusBadRequest, "change_key goes with the role %s", pb.RoleRemoved)
		return
	}
	var record pb.MemberRecord
	var err error
	if req.Role == pb.RoleRemoved {
		record, err = s.node.RemoveMember(r.PathValue("member"), req.ChangeKey)
	} else {
		record, err = s.node.SetMember(r.PathValue("member"), req.Role)
	}
	decided(w, record, err)
}

// decided answers what only an administrator's node can do.
func decided(w http.ResponseWriter, v any, err error) {
	switch {
	case errors.Is(err, members.ErrNotAdmin), errors.Is(err, members.ErrNoReader):
		writeErr(w, http.StatusForbidden, "%s", err)
	case errors.Is(err, members.ErrUnknown):
		writeErr(w, http.StatusNotFound, "%s", err)
	case err != nil:
		writeErr(w, http.StatusBadRequest, "%s", err)
	default:
		writeJSON(w, http.StatusOK, v)
	}
}

// handleInvite makes an invitation for one device. The answer is the only time its
// code is shown.
func (s *Server) handleInvite(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		Role    string   `json:"role"`
		Seconds int64    `json:"seconds"`
		Addrs   []string `json:"addrs"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Seconds < 0 || req.Seconds > int64(members.MaxInvite/time.Second) {
		writeErr(w, http.StatusBadRequest, "malformed invitation, or good for too long: %v", err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	i, err := s.node.Invite(req.Role, time.Duration(req.Seconds)*time.Second, req.Addrs)
	decided(w, i, err)
}

func (s *Server) handleUninvite(w http.ResponseWriter, r *http.Request) {
	if err := s.node.CancelInvite(r.PathValue("id")); err != nil {
		decided(w, nil, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleKey says how far a change of the pre-shared key has come, not the key.
func (s *Server) handleKey(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.node.KeyStatus())
}

func (s *Server) handleChangeKey(w http.ResponseWriter, r *http.Request) {
	status, err := s.node.ChangeKey()
	decided(w, status, err)
}

// handleRules lists the write rules in force.
func (s *Server) handleRules(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.node.Members.Overview().Rules)
}

// handleSetRule decides who may change the keys under a prefix, on an
// administrator's node.
func (s *Server) handleSetRule(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		Prefix  *string   `json:"prefix"`
		Writers *[]string `json:"writers"`
		Off     bool      `json:"off"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed rule: %s", err)
		return
	}
	// Left out, either would mean something far-reaching.
	if req.Prefix == nil || (req.Writers == nil) != req.Off {
		writeErr(w, http.StatusBadRequest, "a rule needs a prefix, and either writers or off")
		return
	}
	var writers []string
	if req.Writers != nil {
		writers = *req.Writers
	}
	report, err := s.node.SetRule(*req.Prefix, writers, req.Off)
	decided(w, report, err)
}

// handlePrivate lists the prefixes whose values only some can read.
func (s *Server) handlePrivate(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.node.Members.Overview().Private)
}

// handleSetReaders decides who can read the values under a prefix, on an
// administrator's node.
func (s *Server) handleSetReaders(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		Prefix  *string   `json:"prefix"`
		Readers *[]string `json:"readers"`
		Off     bool      `json:"off"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed request: %s", err)
		return
	}
	// Left out, either would mean something far-reaching.
	if req.Prefix == nil || (req.Readers == nil) != req.Off {
		writeErr(w, http.StatusBadRequest, "give a prefix, and either readers or off")
		return
	}
	var readers []string
	if req.Readers != nil {
		readers = *req.Readers
	}
	report, err := s.node.SetReaders(*req.Prefix, readers, req.Off)
	decided(w, report, err)
}

// handleHooks says how what runs when keys change is doing.
func (s *Server) handleHooks(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.node.HookStatus())
}

func (s *Server) handleRestoreJobs(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.node.RestoreJobs())
}

// handleRestoreStart answers 202: the job goes on after the response, whether or
// not the caller stays.
func (s *Server) handleRestoreStart(w http.ResponseWriter, r *http.Request) {
	body, ok := readBody(w, r)
	if !ok {
		return
	}
	var req struct {
		ID   string   `json:"id"`
		Keys []string `json:"keys"`
		All  bool     `json:"all"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "malformed restore job: %s", err)
		return
	}
	job, err := s.node.StartRestore(req.ID, req.Keys, req.All)
	if err != nil {
		writeErr(w, http.StatusConflict, "%s", err)
		return
	}
	writeJSON(w, http.StatusAccepted, job)
}

func (s *Server) handleRestoreJob(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	number := func(name string) (int, bool) {
		raw := q.Get(name)
		if raw == "" {
			return 0, true
		}
		v, err := strconv.Atoi(raw)
		if err != nil || v < 0 {
			writeErr(w, http.StatusBadRequest, "%s must be a whole number, not %q", name, raw)
			return 0, false
		}
		return v, true
	}
	offset, ok := number("offset")
	if !ok {
		return
	}
	limit, ok := number("limit")
	if !ok {
		return
	}
	status := node.RepairStatus(q.Get("status"))
	switch status {
	case "", node.RepairRewritten, node.RepairChanged, node.RepairRefused, node.RestorePending, node.RestoreNotAttempted:
	default:
		// An unknown status matches nothing, which reads as "no key was refused".
		writeErr(w, http.StatusBadRequest, "unknown status %q", status)
		return
	}
	job, err := s.node.RestoreJobPage(r.PathValue("id"), offset, limit, status)
	if err != nil {
		writeErr(w, http.StatusNotFound, "%s", err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) handleRestoreCancel(w http.ResponseWriter, r *http.Request) {
	job, err := s.node.CancelRestore(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "%s", err)
		return
	}
	writeJSON(w, http.StatusOK, job)
}

func (s *Server) finishPut(w http.ResponseWriter, r *http.Request, u pb.KVUpdate, ask *node.ConfirmOptions) {
	w.Header().Set("X-Rezoagwe-Accepted", "memory")
	if r.Header.Get("X-Rezoagwe-Durability") == "durable" {
		if err := s.node.Model.FlushDurable(); err != nil {
			writeErr(w, 503, "write accepted in memory; durable save not confirmed: %s", err)
			return
		}
		w.Header().Set("X-Rezoagwe-Accepted", "durable")
	}
	s.finishWrite(w, u, ask)
}
