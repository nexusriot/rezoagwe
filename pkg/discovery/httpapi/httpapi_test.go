package httpapi

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

func newGateway(t *testing.T) (*node.Node, string) {
	t.Helper()
	net := transport.NewMemNet(1)
	n, err := node.New(node.Config{
		NodeAddr:          "10.0.0.1:3137",
		Nick:              "alice",
		Transport:         net.Node("10.0.0.1:3137"),
		GossipInterval:    time.Hour,
		HeartbeatInterval: time.Hour,
		EvictThreshold:    time.Hour,
		SweepInterval:     time.Hour,
	}, nil)
	if err != nil {
		t.Fatalf("new node: %v", err)
	}
	n.Start()
	t.Cleanup(n.Stop)

	srv, err := Serve(Config{Addr: "127.0.0.1:0"}, n)
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	t.Cleanup(func() { srv.Close() })
	return n, srv.URL()
}

func do(t *testing.T, method, url, body string, headers map[string]string) *http.Response {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp
}

func bodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(data)
}

func TestKVCrud(t *testing.T) {
	n, base := newGateway(t)

	resp := do(t, http.MethodPut, base+"/kv/colour", "blue", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT status = %d, want 204: %s", resp.StatusCode, bodyOf(t, resp))
	}
	resp.Body.Close()
	if v, ok := n.Get("colour"); !ok || v != "blue" {
		t.Fatalf("store after PUT = (%q, %v)", v, ok)
	}

	resp = do(t, http.MethodGet, base+"/kv/colour", "", nil)
	if got := bodyOf(t, resp); got != "blue" {
		t.Fatalf("GET body = %q, want blue", got)
	}

	resp = do(t, http.MethodDelete, base+"/kv/colour", "", nil)
	resp.Body.Close()
	if _, ok := n.Get("colour"); ok {
		t.Fatal("key survived DELETE")
	}

	resp = do(t, http.MethodGet, base+"/kv/colour", "", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET of a deleted key = %d, want 404", resp.StatusCode)
	}
	resp.Body.Close()
}

// If-Match turns a PUT into a compare-and-swap; a mismatch has to be refused
// rather than silently overwrite a concurrent write.
func TestConditionalPut(t *testing.T) {
	n, base := newGateway(t)

	resp := do(t, http.MethodPut, base+"/kv/lock", "alice", map[string]string{"If-Match": "*"})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("claim status = %d, want 204", resp.StatusCode)
	}
	etag := resp.Header.Get("ETag")
	resp.Body.Close()
	if etag == "" {
		t.Fatal("no ETag on a successful write")
	}

	resp = do(t, http.MethodPut, base+"/kv/lock", "bob", map[string]string{"If-Match": "*"})
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("second claim = %d, want 412", resp.StatusCode)
	}
	resp.Body.Close()

	resp = do(t, http.MethodPut, base+"/kv/lock", "bob", map[string]string{"If-Match": etag})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("matched CAS = %d, want 204", resp.StatusCode)
	}
	resp.Body.Close()
	if v, _ := n.Get("lock"); v != "bob" {
		t.Fatalf("value = %q, want bob", v)
	}

	resp = do(t, http.MethodPut, base+"/kv/lock", "eve", map[string]string{"If-Match": "not-a-version"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed If-Match = %d, want 400", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestPutWithTTL(t *testing.T) {
	n, base := newGateway(t)

	resp := do(t, http.MethodPut, base+"/kv/session", "token",
		map[string]string{"X-Rezoagwe-TTL": "60"})
	resp.Body.Close()

	e, ok := n.Entry("session")
	if !ok || e.ExpiresAt == 0 {
		t.Fatalf("entry = %+v, want an expiry", e)
	}

	resp = do(t, http.MethodGet, base+"/kv/session", "", nil)
	if resp.Header.Get("X-Rezoagwe-Expires") == "" {
		t.Fatal("no expiry header on a key with a TTL")
	}
	resp.Body.Close()

	resp = do(t, http.MethodPut, base+"/kv/x", "v", map[string]string{"X-Rezoagwe-TTL": "soon"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed TTL = %d, want 400", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestListWithPrefix(t *testing.T) {
	n, base := newGateway(t)
	n.Set("app/one", "1", 0)
	n.Set("app/two", "2", 0)
	n.Set("other", "3", 0)

	resp := do(t, http.MethodGet, base+"/kv?prefix=app/", "", nil)
	var items []kvItem
	if err := json.Unmarshal([]byte(bodyOf(t, resp)), &items); err != nil {
		t.Fatalf("unmarshal listing: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("listing = %d items, want 2: %+v", len(items), items)
	}
	for _, it := range items {
		if !strings.HasPrefix(it.Key, "app/") {
			t.Fatalf("prefix filter leaked %q", it.Key)
		}
		if it.Version == "" {
			t.Fatalf("listing item has no version: %+v", it)
		}
	}
}

func TestHealthAndMetrics(t *testing.T) {
	n, base := newGateway(t)
	n.Set("k", "v", 0)

	resp := do(t, http.MethodGet, base+"/health", "", nil)
	var status node.Status
	if err := json.Unmarshal([]byte(bodyOf(t, resp)), &status); err != nil {
		t.Fatalf("unmarshal health: %v", err)
	}
	if status.Keys != 1 || status.Nick != "alice" {
		t.Fatalf("health = %+v", status)
	}

	resp = do(t, http.MethodGet, base+"/metrics", "", nil)
	body := bodyOf(t, resp)
	if !strings.Contains(body, "rezoagwe_kv_local_writes_total 1") {
		t.Fatalf("metrics missing the local write counter:\n%s", body)
	}
}

func TestHistoryEndpoint(t *testing.T) {
	n, base := newGateway(t)
	n.Set("k", "v1", 0)
	n.Set("k", "v2", 0)

	resp := do(t, http.MethodGet, base+"/history/k", "", nil)
	var items []historyItem
	if err := json.Unmarshal([]byte(bodyOf(t, resp)), &items); err != nil {
		t.Fatalf("unmarshal history: %v", err)
	}
	if len(items) != 2 || items[1].Value != "v2" || !items[1].Local {
		t.Fatalf("history = %+v", items)
	}
}

func TestExportImport(t *testing.T) {
	n, base := newGateway(t)
	n.Set("k", "v", 0)

	resp := do(t, http.MethodGet, base+"/export", "", nil)
	dump := bodyOf(t, resp)

	n.Delete("k")
	if _, ok := n.Get("k"); ok {
		t.Fatal("key not deleted")
	}

	// A plain merge must lose to the newer tombstone; seeding must win.
	resp = do(t, http.MethodPost, base+"/import", dump, nil)
	resp.Body.Close()
	if _, ok := n.Get("k"); ok {
		t.Fatal("merge import resurrected a newer delete")
	}

	resp = do(t, http.MethodPost, base+"/import?mode=seed", dump, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seed import = %d", resp.StatusCode)
	}
	resp.Body.Close()
	if v, ok := n.Get("k"); !ok || v != "v" {
		t.Fatalf("seed import did not restore the key: (%q, %v)", v, ok)
	}
}

// The HTTP client gets the same vocabulary as the TUI, commands included.
func TestChatEndpointUnderstandsCommands(t *testing.T) {
	n, base := newGateway(t)

	resp := do(t, http.MethodPost, base+"/chat", "/set via-http yes", nil)
	resp.Body.Close()
	if v, ok := n.Get("via-http"); !ok || v != "yes" {
		t.Fatalf("command over HTTP did not run: (%q, %v)", v, ok)
	}

	resp = do(t, http.MethodPost, base+"/chat", "hello", nil)
	resp.Body.Close()

	resp = do(t, http.MethodGet, base+"/chat", "", nil)
	if !strings.Contains(bodyOf(t, resp), "hello") {
		t.Fatal("chat message not in the log")
	}
}

func TestPeersEndpoint(t *testing.T) {
	n, base := newGateway(t)
	n.Model.AddPeer("10.0.0.2:3137")
	n.Model.SetNick("10.0.0.2:3137", "bob")

	resp := do(t, http.MethodGet, base+"/peers", "", nil)
	var peers []node.PeerInfo
	if err := json.Unmarshal([]byte(bodyOf(t, resp)), &peers); err != nil {
		t.Fatalf("unmarshal peers: %v", err)
	}
	if len(peers) != 1 || peers[0].Nick != "bob" {
		t.Fatalf("peers = %+v", peers)
	}
}

// readAll drains a response body as a string.
func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

// newLimitedGateway is a node that will refuse things, so the gateway's answer
// to a refusal can be asserted at all.
func newLimitedGateway(t *testing.T, limits model.Limits) (*node.Node, string) {
	t.Helper()
	net := transport.NewMemNet(7)
	n, err := node.New(node.Config{
		NodeAddr:          "10.0.0.1:3137",
		Nick:              "alice",
		Transport:         net.Node("10.0.0.1:3137"),
		Limits:            limits,
		GossipInterval:    time.Hour,
		HeartbeatInterval: time.Hour,
		EvictThreshold:    time.Hour,
		SweepInterval:     time.Hour,
	}, nil)
	if err != nil {
		t.Fatalf("new node: %v", err)
	}
	n.Start()
	t.Cleanup(n.Stop)
	srv, err := Serve(Config{Addr: "127.0.0.1:0"}, n)
	if err != nil {
		t.Fatalf("serve: %v", err)
	}
	t.Cleanup(func() { srv.Close() })
	return n, srv.URL()
}

// A write the store refused must not be reported as a write.
//
// Found by end-to-end testing: Set's result was discarded here, so a value
// over the size limit, and every key past the key limit, came back 204 with an
// ETag of the zero version — the client is told it succeeded and has no way to
// learn otherwise.
func TestARefusedWriteIsNotReportedAsSuccess(t *testing.T) {
	_, base := newLimitedGateway(t, model.Limits{MaxValueBytes: 8})

	resp := do(t, http.MethodPut, base+"/kv/k", "123456789", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("over the size limit = %d, want 413", resp.StatusCode)
	}
	if etag := resp.Header.Get("ETag"); etag != "" {
		t.Errorf("a refused write returned an ETag: %q", etag)
	}
	if got := do(t, http.MethodGet, base+"/kv/k", "", nil).StatusCode; got != http.StatusNotFound {
		t.Errorf("GET after a refused write = %d, want 404", got)
	}
}

// The key limit needs its own status: "try a smaller value" is the wrong
// advice when the value was never the problem.
func TestAWriteBeyondTheKeyLimitSaysTheStoreIsFull(t *testing.T) {
	_, base := newLimitedGateway(t, model.Limits{MaxKeys: 2})

	for _, k := range []string{"a", "b"} {
		if got := do(t, http.MethodPut, base+"/kv/"+k, "v", nil).StatusCode; got != http.StatusNoContent {
			t.Fatalf("PUT %s = %d, want 204", k, got)
		}
	}
	resp := do(t, http.MethodPut, base+"/kv/c", "v", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInsufficientStorage {
		t.Fatalf("past the key limit = %d, want 507", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "key limit") {
		t.Errorf("body does not say why: %s", body)
	}
}

// A body past the gateway's own cap is refused, not quietly shortened.
//
// io.LimitReader stopped at the limit and reported no error, so a PUT one byte
// over stored the first maxBody bytes and answered 204 with an ETag: the
// client was told its value was written, and the cluster replicated a prefix
// of it. Nothing anywhere said so.
func TestAnOversizeBodyIsRefusedRatherThanTruncated(t *testing.T) {
	n, base := newGateway(t)

	resp := do(t, http.MethodPut, base+"/kv/big", strings.Repeat("x", maxBody+1000), nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("body over the cap = %d, want 413", resp.StatusCode)
	}
	if v, ok := n.Get("big"); ok {
		t.Fatalf("a truncated value was stored anyway: %d bytes", len(v))
	}
}

// The gateway's body cap sits below the protocol's ceiling, so a value that
// could never replicate cannot arrive this way at all. The ceiling is still
// the store's to enforce — this pins the ordering so that raising the cap
// later does not quietly open the path.
func TestTheBodyCapStaysBelowTheReplicationCeiling(t *testing.T) {
	if maxBody > pb.MaxReplicableValueBytes {
		t.Fatalf("maxBody = %d is above the %d-byte replication ceiling: the gateway would "+
			"accept a value the store must refuse", maxBody, pb.MaxReplicableValueBytes)
	}
}

// A lost compare-and-swap is still a 412, not a size complaint: the two mean
// different things to a caller holding a lock.
func TestAFailedSwapIsStillAPreconditionFailure(t *testing.T) {
	_, base := newLimitedGateway(t, model.Limits{MaxValueBytes: 64})

	if got := do(t, http.MethodPut, base+"/kv/lock", "alice", map[string]string{"If-Match": "*"}).StatusCode; got != http.StatusNoContent {
		t.Fatalf("first claim = %d, want 204", got)
	}
	if got := do(t, http.MethodPut, base+"/kv/lock", "bob", map[string]string{"If-Match": "*"}).StatusCode; got != http.StatusPreconditionFailed {
		t.Fatalf("second claim = %d, want 412", got)
	}
}

// An If-Match the client actually sent is a condition even when its value is
// empty. The guard used to be `header != ""`, which cannot tell that request
// apart from one carrying no If-Match at all, so the single request a client
// writes to avoid clobbering a concurrent write was the one that clobbered it.
func TestAnEmptyIfMatchIsStillACondition(t *testing.T) {
	n, base := newGateway(t)

	resp := do(t, http.MethodPut, base+"/kv/lock", "first", nil)
	resp.Body.Close()

	// Empty means the zero version, which parseVersion defines as "must be
	// absent" — so against a key that exists it has to be refused.
	resp = do(t, http.MethodPut, base+"/kv/lock", "clobber", map[string]string{"If-Match": ""})
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("PUT with an empty If-Match = %d, want 412", resp.StatusCode)
	}
	resp.Body.Close()
	if v, _ := n.Get("lock"); v != "first" {
		t.Fatalf("value = %q, want first — the empty condition did not hold", v)
	}

	// And on a key that does not exist it is the create-if-absent it claims.
	resp = do(t, http.MethodPut, base+"/kv/fresh", "created", map[string]string{"If-Match": ""})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("PUT with an empty If-Match on an absent key = %d, want 204", resp.StatusCode)
	}
	resp.Body.Close()

	// DELETE shares the guard, so it shares the hazard.
	resp = do(t, http.MethodDelete, base+"/kv/lock", "", map[string]string{"If-Match": ""})
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("DELETE with an empty If-Match = %d, want 412", resp.StatusCode)
	}
	resp.Body.Close()
	if _, ok := n.Get("lock"); !ok {
		t.Fatal("the key was deleted by a condition that could not hold")
	}
}

// A request with no If-Match at all is still the unconditional write a plain
// PUT should be — the fix above must not turn every PUT into a CAS.
func TestAPutWithNoIfMatchStaysUnconditional(t *testing.T) {
	n, base := newGateway(t)

	do(t, http.MethodPut, base+"/kv/k", "one", nil).Body.Close()
	resp := do(t, http.MethodPut, base+"/kv/k", "two", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("second unconditional PUT = %d, want 204", resp.StatusCode)
	}
	resp.Body.Close()
	if v, _ := n.Get("k"); v != "two" {
		t.Fatalf("value = %q, want two", v)
	}
}

// The two import modes differ by whether the file overwrites the whole
// cluster, so a mode the server does not recognise has to be refused rather
// than read as the gentler of the two.
func TestImportRefusesAnUnknownMode(t *testing.T) {
	_, base := newGateway(t)
	const file = `{"entries":[{"action":"set","key":"k","value":"v","version":{"counter":1,"node":"n"}}]}`

	for _, mode := range []string{"SEED", "overwrite", "sed"} {
		resp := do(t, http.MethodPost, base+"/import?mode="+mode, file, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("import mode=%s = %d, want 400", mode, resp.StatusCode)
		}
		resp.Body.Close()
	}
	for _, mode := range []string{"", "merge", "seed"} {
		url := base + "/import"
		if mode != "" {
			url += "?mode=" + mode
		}
		resp := do(t, http.MethodPost, url, file, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("import mode=%q = %d, want 200", mode, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

// Bytes in, the same bytes out, and in JSON they are marked as base64 rather
// than replaced.
func TestABinaryValueThroughTheGateway(t *testing.T) {
	const blob = "\x00\xff\xfe\x80A"
	_, base := newGateway(t)
	resp := do(t, http.MethodPut, base+"/kv/blob", blob, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	read := func(path string) (string, http.Header) {
		resp := do(t, http.MethodGet, base+path, "", nil)
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body), resp.Header
	}
	got, head := read("/kv/blob")
	if got != blob || head.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("got %q as %s", got, head.Get("Content-Type"))
	}
	const encoded = `"value":"AP/+gEE=","enc":"b64"`
	for _, path := range []string{"/history/blob", "/export"} {
		if body, _ := read(path); !strings.Contains(strings.ReplaceAll(strings.ReplaceAll(body, "\n", ""), " ", ""), `"enc":"b64"`) ||
			!strings.Contains(body, "AP/+gEE=") {
			t.Errorf("%s: %s", path, body)
		}
	}
	if body, _ := read("/kv"); !strings.Contains(strings.ReplaceAll(body, " ", ""), `"value":"AP/+gEE="`) || !strings.Contains(body, "b64") {
		t.Errorf("listing: %s, want %s", body, encoded)
	}

	do(t, http.MethodPut, base+"/kv/big", strings.Repeat("\xff", 5000), nil).Body.Close()
	var page struct {
		Entries []struct {
			Key, Value, Enc string
			Truncated       bool
		}
	}
	body, _ := read("/kv?limit=10&preview=true&prefix=big")
	if err := json.Unmarshal([]byte(body), &page); err != nil || len(page.Entries) != 1 {
		t.Fatalf("%v: %s", err, body)
	}
	e := page.Entries[0]
	if v, err := pb.DecodeValue(e.Value, e.Enc); err != nil || !e.Truncated || !strings.HasPrefix(strings.Repeat("\xff", 5000), v) {
		t.Errorf("a cut preview does not decode: %v", err)
	}
}

func TestABinaryKeyIsRefusedOnEveryMethod(t *testing.T) {
	_, base := newGateway(t)
	// %FF is not valid UTF-8 once the path is decoded.
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		resp := do(t, method, base+"/kv/key-%FF", "value", nil)
		code := resp.StatusCode
		resp.Body.Close()
		if code != http.StatusUnprocessableEntity {
			t.Errorf("%s with a binary key: status = %d, want 422", method, code)
		}
	}
}

// A delete the store will not take is a delete that did not happen; answering
// 204 is the same bug a PUT had before writeRefusal existed.
func TestAnUnrepresentableDeleteIsNotReportedAsDone(t *testing.T) {
	_, base := newGateway(t)
	resp := do(t, http.MethodDelete, base+"/kv/gone-%FF", "", nil)
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		t.Error("a refused delete answered 204")
	}
}

func TestABinaryChatMessageIsRefused(t *testing.T) {
	n, base := newGateway(t)
	resp := do(t, http.MethodPost, base+"/chat", "hello \xff\xfe", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", resp.StatusCode)
	}
	for _, e := range n.Chat() {
		if strings.Contains(e.Text, "hello") {
			t.Errorf("the message was sent anyway: %q", e.Text)
		}
	}
}

// Everything that can survive the wire must still go through unchanged — the
// refusal is about bytes that cannot, not about bytes that look unusual.
func TestAwkwardButValidValuesRoundTripThroughTheGateway(t *testing.T) {
	_, base := newGateway(t)
	for name, value := range map[string]string{
		"emoji":    "🙂🙃",
		"accented": "héllo",
		"control":  "\x00\x01\x02",
		"quotes":   `"x" \y\`,
		"newline":  "a\nb",
	} {
		resp := do(t, http.MethodPut, base+"/kv/"+name, value, nil)
		code := resp.StatusCode
		resp.Body.Close()
		if code != http.StatusNoContent {
			t.Errorf("%s: PUT status = %d", name, code)
			continue
		}
		read := do(t, http.MethodGet, base+"/kv/"+name, "", nil)
		got, _ := io.ReadAll(read.Body)
		read.Body.Close()
		if string(got) != value {
			t.Errorf("%s: read back % x, want % x", name, got, value)
		}
	}
}

func TestRepairRewritesTheNamedKeys(t *testing.T) {
	n, base := newGateway(t)
	if _, err := n.Set("colour", "blue", 0); err != nil {
		t.Fatalf("set: %v", err)
	}
	before, _ := n.Entry("colour")

	resp := do(t, http.MethodPost, base+"/repair", `{"keys":["colour"]}`, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var report struct {
		From      string `json:"from"`
		Rewritten int    `json:"rewritten"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&report); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if report.Rewritten != 1 {
		t.Errorf("rewrote %d keys, want 1", report.Rewritten)
	}
	if report.From == "" {
		t.Error("the report does not name the node whose copy was made authoritative")
	}
	after, _ := n.Entry("colour")
	if after.Version.Counter <= before.Version.Counter {
		t.Error("the version did not advance, so nothing would win anywhere")
	}
}

// "Repair everything" on the wrong node overwrites a cluster with stale data,
// so the keys have to be named or explicitly derived.
func TestRepairWithNoKeysIsRefused(t *testing.T) {
	_, base := newGateway(t)
	resp := do(t, http.MethodPost, base+"/repair", `{"keys":[]}`, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "divergent") {
		t.Errorf("the refusal does not mention the deliberate alternative: %s", body)
	}
}

func TestRepairIsAWriteAndAReadOnlyGatewayRefusesIt(t *testing.T) {
	_, base := guarded(t, Config{ReadOnly: true})
	resp := do(t, http.MethodPost, base+"/repair", `{"keys":["colour"]}`, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("status = %d, want 403", resp.StatusCode)
	}
}

func TestRepairDivergentAnswersBothReports(t *testing.T) {
	_, base := newGateway(t)
	resp := do(t, http.MethodPost, base+"/repair?divergent=true", "", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var out map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, key := range []string{"consistency", "repair"} {
		if _, ok := out[key]; !ok {
			t.Errorf("the answer has no %q section: %v", key, out)
		}
	}
}

// A web page must not be able to drive an open gateway: a cross-origin
// text/plain POST needs no preflight, and used to write keys through /chat.
func TestBrowserRequestsAreRefused(t *testing.T) {
	n, base := newGateway(t)

	resp := do(t, "POST", base+"/chat", "/set pwn 1", map[string]string{
		"Origin":       "http://evil.example",
		"Content-Type": "text/plain",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST = %d, want 403", resp.StatusCode)
	}
	resp = do(t, "GET", base+"/export", "", map[string]string{"Sec-Fetch-Site": "cross-site"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Sec-Fetch-Site cross-site = %d, want 403", resp.StatusCode)
	}
	if _, ok := n.Get("pwn"); ok {
		t.Fatal("a refused request still wrote the key")
	}

	// A direct navigation (Sec-Fetch-Site: none) and a plain client are fine.
	resp = do(t, "GET", base+"/health", "", map[string]string{"Sec-Fetch-Site": "none"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("plain GET /health = %d, want 200", resp.StatusCode)
	}
}

// DNS rebinding: the attacker's hostname resolves to 127.0.0.1, so the request
// is same-origin and carries no Origin — only the Host header gives it away.
func TestLoopbackGatewayRefusesForeignHost(t *testing.T) {
	_, base := newGateway(t)
	req, _ := http.NewRequest("GET", base+"/export", nil)
	req.Host = "evil.example:48080"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("rebinding Host = %d, want 421", resp.StatusCode)
	}
	for _, h := range []string{"localhost:1", "LOCALHOST", "127.0.0.1:9", "[::1]:9", "a.localhost"} {
		if !loopbackHost(h) {
			t.Errorf("loopbackHost(%q) = false", h)
		}
	}
	for _, h := range []string{"evil.example", "10.0.0.1:80", "localhost.evil.example"} {
		if loopbackHost(h) {
			t.Errorf("loopbackHost(%q) = true", h)
		}
	}
}
