// Package client is a Go client for a node's HTTP gateway.
//
// It exists because looking at a cluster used to mean joining it. The TUI, the
// phone and the desktop app are all full peers: they gossip, they hold a
// replica, they appear in everyone's peer list. There was no way to ask a
// running node a question without becoming a member of its cluster, so the
// documented answer was curl with hand-written headers — and the conditional
// headers that make a compare-and-swap work are not something to write by hand
// twice.
package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/model"
	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	"github.com/nexusriot/rezoagwe/pkg/hooks"
	"github.com/nexusriot/rezoagwe/pkg/members"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
)

// Client talks to one node's gateway.
type Client struct {
	base  string
	token string
	http  *http.Client
	// Confirming
	confirm *Confirm
	synced  bool
}

// Config describes a client.
type Config struct {
	// BaseURL is the gateway root, e.g. "http://127.0.0.1:8080".
	BaseURL string
	// Token, when set, is sent as a bearer token on every request.
	Token string
	// Timeout bounds a request. Zero means 30 seconds — long enough for
	// /consistency, which dials every peer and is the slowest route by design.
	Timeout time.Duration
	// TLSPin is the SHA-256 of the public key the gateway has to have, in hex, as a
	// node prints it for a certificate it made itself. With it no authority and no
	// name counts.
	TLSPin string
	// HTTPClient overrides the transport, for tests and for TLS settings.
	HTTPClient *http.Client
}

// New builds a client.
func New(cfg Config) *Client {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "http://127.0.0.1:8080"
	}
	if !strings.Contains(cfg.BaseURL, "://") {
		cfg.BaseURL = "http://" + cfg.BaseURL
	}
	hc := cfg.HTTPClient
	if hc == nil {
		timeout := cfg.Timeout
		if timeout == 0 {
			timeout = 30 * time.Second
		}
		hc = &http.Client{Timeout: timeout}
		if cfg.TLSPin != "" {
			hc.Transport = pinned(cfg.TLSPin)
		}
	}
	return &Client{
		base:  strings.TrimSuffix(cfg.BaseURL, "/"),
		token: cfg.Token,
		http:  hc,
	}
}

// ErrPin refuses a gateway with another key than the one pinned.
var ErrPin = errors.New("the gateway has another key than -tls-pin says: this is not that node, or its certificate file was replaced")

func pinned(pin string) http.RoundTripper {
	want := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(pin), ":", ""))
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = &tls.Config{
		InsecureSkipVerify: true, // the pin is checked instead, on every handshake
		VerifyConnection: func(s tls.ConnectionState) error {
			if len(s.PeerCertificates) > 0 && keyHash(s.PeerCertificates[0]) == want {
				return nil
			}
			return ErrPin
		},
	}
	return pinnedOnly{t}
}

func keyHash(c *x509.Certificate) string {
	sum := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

// pinnedOnly keeps a pin that somebody asked for from being ignored.
type pinnedOnly struct{ next http.RoundTripper }

func (p pinnedOnly) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != "https" {
		return nil, errors.New("-tls-pin needs a gateway address that starts with https://")
	}
	return p.next.RoundTrip(r)
}

// Error is a non-2xx answer from the gateway.
//
// The status is kept alongside the message because the gateway uses status
// codes to say things its body does not: 412 is a lost compare-and-swap, 409 a
// divergent cluster, 507 a store at its key limit. A caller that only reads the
// text cannot tell "someone got there first" from "this will never work".
type Error struct {
	Status  int
	Message string
	// Confirmation is set for a write that was made but not confirmed.
	Confirmation *node.Confirmation
}

func (e *Error) Error() string {
	if e.Message == "" {
		return http.StatusText(e.Status)
	}
	return e.Message
}

// Status reports the HTTP status behind an error, or 0 when it was not one the
// gateway produced (a dial failure, say).
func Status(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

// NotFound reports whether an error is a 404, which is the one status a caller
// routinely wants to treat as an ordinary answer.
func NotFound(err error) bool { return Status(err) == http.StatusNotFound }

// Conflict reports whether an error is a failed precondition — a
// compare-and-swap that lost.
func Conflict(err error) bool { return Status(err) == http.StatusPreconditionFailed }

func (c *Client) request(method, path string, body io.Reader, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequest(method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		return nil, readError(resp)
	}
	return resp, nil
}

// readError turns an error response into an Error, preferring the gateway's
// own message over the status text.
func readError(resp *http.Response) *Error {
	e := &Error{Status: resp.StatusCode}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil || len(data) == 0 {
		e.Message = http.StatusText(resp.StatusCode)
		return e
	}
	var payload struct {
		Error        string             `json:"error"`
		Confirmation *node.Confirmation `json:"confirmation"`
	}
	if json.Unmarshal(data, &payload) == nil && payload.Error != "" {
		e.Confirmation = payload.Confirmation
		e.Message = payload.Error
		return e
	}
	e.Message = strings.TrimSpace(string(data))
	return e
}

func (c *Client) getJSON(path string, out interface{}) error {
	resp, err := c.request(http.MethodGet, path, nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

// Entry is a key as the gateway reports it.
type Entry struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	Version   string `json:"version"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	// Type is empty for an ordinary value, or "counter", "set" or
	// "map".
	Type string `json:"type,omitempty"`
	// Private is "open" for a private value, and "locked" for one the node cannot
	// read. Value is empty then.
	Private string `json:"private,omitempty"`
}

type plainEntry Entry

type wireEntry struct {
	plainEntry
	Enc string `json:"enc,omitempty"`
}

// MarshalJSON writes a value that is not text the way the gateway does: in
// base64, beside "enc":"b64".
func (e Entry) MarshalJSON() ([]byte, error) {
	w := wireEntry{plainEntry: plainEntry(e)}
	w.Value, w.Enc = pb.EncodeValue(e.Value)
	return json.Marshal(w)
}

func (e *Entry) UnmarshalJSON(data []byte) error {
	var w wireEntry
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	value, err := pb.DecodeValue(w.Value, w.Enc)
	if err != nil {
		return err
	}
	*e = Entry(w.plainEntry)
	e.Value = value
	return nil
}

// Get reads a key, returning its value and version.
func (c *Client) Get(key string) (value, version string, err error) {
	resp, err := c.request(http.MethodGet, "/kv/"+escapeKey(key), nil, nil)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", "", err
	}
	return string(data), strings.Trim(resp.Header.Get("ETag"), `"`), nil
}

// List returns every key with the given prefix; an empty prefix lists the
// whole store.
func (c *Client) List(prefix string) ([]Entry, error) {
	path := "/kv"
	if prefix != "" {
		path += "?prefix=" + queryEscape(prefix)
	}
	var out []Entry
	if err := c.getJSON(path, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// Page is a part of a listing.
type Page struct {
	Entries []Entry `json:"entries"`
	// Next is the after of the page that follows, or empty when there is none.
	Next string `json:"next"`
}

// ErrNoPages means that the gateway is from before pages.
var ErrNoPages = errors.New("this node's version cannot list keys in pages")

// Page lists up to limit keys that follow after, which is empty for the first
// page. Keys that are there all the time are listed exactly once, whatever is
// written meanwhile.
func (c *Client) Page(prefix, contains, after string, limit int) (Page, error) {
	var out struct {
		Entries []Entry `json:"entries"`
		Next    *string `json:"next"`
	}
	err := c.getJSON(fmt.Sprintf("/kv?prefix=%s&contains=%s&after=%s&limit=%d",
		queryEscape(prefix), queryEscape(contains), queryEscape(after), limit), &out)
	if err == nil && out.Next == nil {
		err = ErrNoPages // it took this for its older kind
	}
	if err != nil {
		return Page{}, err
	}
	return Page{Entries: out.Entries, Next: *out.Next}, nil
}

// Confirm asks other nodes to save a write before it is answered.
type Confirm struct {
	// Copies is how many of them, or 0 for all that the node knows.
	Copies int
	// Timeout is how long they get, or 0 for the node's default.
	Timeout time.Duration
}

func (o *Confirm) headers(h map[string]string) {
	if o == nil {
		return
	}
	h["X-Rezoagwe-Confirm"] = "all"
	if o.Copies > 0 {
		h["X-Rezoagwe-Confirm"] = strconv.Itoa(o.Copies)
	}
	if o.Timeout > 0 {
		h["X-Rezoagwe-Confirm-Timeout"] = o.Timeout.String()
	}
}

// ConfirmKey has other nodes save what the node holds for a key. A result that
// is not OK comes with an error.
func (c *Client) ConfirmKey(key string, o Confirm, synced bool) (node.Confirmation, error) {
	h := map[string]string{}
	o.headers(h)
	path := fmt.Sprintf("/confirm/%s?copies=%s&synced=%t", escapeKey(key), h["X-Rezoagwe-Confirm"], synced)
	if o.Timeout > 0 {
		path += "&timeout=" + o.Timeout.String()
	}
	resp, err := c.request(http.MethodPost, path, nil, nil)
	if err != nil {
		var e *Error
		if errors.As(err, &e) && e.Confirmation != nil {
			return *e.Confirmation, err
		}
		return node.Confirmation{}, err
	}
	defer resp.Body.Close()
	var out node.Confirmation
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

// Unconfirmed reports whether an error means that a write was made, but too few
// other nodes said that they saved it.
func Unconfirmed(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Confirmation != nil
}

// PutOptions modifies a write.
type PutOptions struct {
	// Durable requests an fsync acknowledgement; requires journal-sync on the server.
	Durable bool
	// TTL expires the key on every replica at the same instant.
	TTL time.Duration
	// IfMatch turns the write into a compare-and-swap against this version.
	// The literal "*" requires the key to be absent.
	IfMatch string
	// Confirm waits until other nodes saved it. With Durable, only copies that
	// survive a power cut there count.
	Confirm *Confirm
}

// Put writes a key and returns the version it landed at.
func (c *Client) Put(key, value string, opt PutOptions) (string, error) {
	headers := map[string]string{}
	if opt.Durable {
		headers["X-Rezoagwe-Durability"] = "durable"
	}
	if opt.TTL < 0 {
		return "", fmt.Errorf("ttl must not be negative, got %s", opt.TTL)
	}
	if opt.TTL > 0 {
		headers["X-Rezoagwe-TTL"] = ttlHeader(opt.TTL)
	}
	if opt.IfMatch != "" {
		headers["If-Match"] = opt.IfMatch
	}
	opt.Confirm.headers(headers)
	resp, err := c.request(http.MethodPut, "/kv/"+escapeKey(key), strings.NewReader(value), headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	return strings.Trim(resp.Header.Get("ETag"), `"`), nil
}

// Increment adds by to a counter, creating it at zero, and returns the new
// total as this node sees it. Concurrent increments elsewhere all count.
func (c *Client) Increment(key string, by int64) (string, error) {
	return c.operate(fmt.Sprintf("/counter/%s?by=%d", escapeKey(key), by), "")
}

// AddElement adds an element to a set, creating it empty, and returns the
// elements as a JSON array.
func (c *Client) AddElement(key, elem string) (string, error) {
	return c.operate("/set/"+escapeKey(key), elem)
}

// SetField gives one field of a map a value, creating the map empty, and returns
// the fields as a JSON object.
func (c *Client) SetField(key, field, value string) (string, error) {
	return c.operate("/map/"+escapeKey(key)+"?field="+queryEscape(field), value)
}

// RemoveField removes one field of a map and returns the rest.
func (c *Client) RemoveField(key, field string) (string, error) {
	return c.operate("/map/"+escapeKey(key)+"?op=remove&field="+queryEscape(field), "")
}

// RemoveElement removes an element from a set and returns the rest.
func (c *Client) RemoveElement(key, elem string) (string, error) {
	return c.operate("/set/"+escapeKey(key)+"?op=remove", elem)
}

// Confirming is this client with counter, set and map operations that wait until
// other nodes saved the result; with synced, so that it survives a power cut there.
func (c *Client) Confirming(o *Confirm, synced bool) *Client {
	out := *c
	out.confirm, out.synced = o, synced
	return &out
}

func (c *Client) operate(path, body string) (string, error) {
	headers := map[string]string{}
	c.confirm.headers(headers)
	if c.confirm != nil && c.synced {
		headers["X-Rezoagwe-Durability"] = "durable"
	}
	resp, err := c.request(http.MethodPost, path, strings.NewReader(body), headers)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return string(data), err
}

// Delete removes a key. A non-empty ifMatch makes it a compare-and-delete.
func (c *Client) Delete(key, ifMatch string) error {
	return c.Remove(key, DeleteOptions{IfMatch: ifMatch})
}

// DeleteOptions modifies a delete, as PutOptions does a write. Durable is about
// the copies that Confirm counts.
type DeleteOptions struct {
	IfMatch string
	Durable bool
	Confirm *Confirm
}

// Remove is Delete with options.
func (c *Client) Remove(key string, opt DeleteOptions) error {
	headers := map[string]string{}
	if opt.IfMatch != "" {
		headers["If-Match"] = opt.IfMatch
	}
	if opt.Durable && opt.Confirm != nil {
		headers["X-Rezoagwe-Durability"] = "durable"
	}
	opt.Confirm.headers(headers)
	resp, err := c.request(http.MethodDelete, "/kv/"+escapeKey(key), nil, headers)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// Peers lists the node's peers.
func (c *Client) Peers() ([]node.PeerInfo, error) {
	var out []node.PeerInfo
	return out, c.getJSON("/peers", &out)
}

// Members is who belongs to the cluster, and who asks to.
func (c *Client) Members() (members.Overview, error) {
	var out members.Overview
	return out, c.getJSON("/members", &out)
}

// SetMember gives a member a role, through an administrator's node. The start of
// a member id is enough where it is known.
func (c *Client) SetMember(member, role string) (pb.MemberRecord, error) {
	var out pb.MemberRecord
	return out, c.post("/members/"+url.PathEscape(member), map[string]any{"role": role}, &out)
}

// RemoveMember shuts a member out, and with changeKey changes the pre-shared key
// too, so that the one it has is worth nothing.
func (c *Client) RemoveMember(member string, changeKey bool) (pb.MemberRecord, error) {
	var out pb.MemberRecord
	return out, c.post("/members/"+url.PathEscape(member), map[string]any{"role": pb.RoleRemoved, "change_key": changeKey}, &out)
}

// Invite makes an invitation for one device, through an administrator's node
// (node.Node.Invite). Zero values take the defaults.
func (c *Client) Invite(role string, life time.Duration, addrs []string) (node.Invitation, error) {
	var out node.Invitation
	return out, c.post("/invites", map[string]any{"role": role, "seconds": int64(life / time.Second), "addrs": addrs}, &out)
}

// CancelInvite takes an invitation back.
func (c *Client) CancelInvite(id string) error {
	resp, err := c.request(http.MethodDelete, "/invites/"+url.PathEscape(id), nil, nil)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// KeyStatus says how far a change of the pre-shared key has come.
func (c *Client) KeyStatus() (node.KeyStatus, error) {
	var out node.KeyStatus
	return out, c.getJSON("/key", &out)
}

// ChangeKey makes a new pre-shared key, through an administrator's node.
func (c *Client) ChangeKey() (node.KeyStatus, error) {
	var out node.KeyStatus
	return out, c.post("/key", struct{}{}, &out)
}

func (c *Client) post(path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, err := c.request(http.MethodPost, path, bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.NewDecoder(resp.Body).Decode(out)
}

// Rules lists the write rules in force.
func (c *Client) Rules() ([]pb.WriteRule, error) {
	var out []pb.WriteRule
	return out, c.getJSON("/rules", &out)
}

// SetRule decides who may change the keys under a prefix, through an
// administrator's node (node.Node.SetRule).
func (c *Client) SetRule(prefix string, writers []string, off bool) (node.RuleReport, error) {
	var out node.RuleReport
	req := map[string]any{"prefix": prefix, "off": off}
	if !off {
		req["writers"] = append([]string{}, writers...)
	}
	return out, c.post("/rules", req, &out)
}

// Private lists the prefixes whose values only some can read.
func (c *Client) Private() ([]members.Private, error) {
	var out []members.Private
	return out, c.getJSON("/private", &out)
}

// SetReaders decides who can read the values under a prefix, through an
// administrator's node (node.Node.SetReaders).
func (c *Client) SetReaders(prefix string, readers []string, off bool) (node.ReadersReport, error) {
	var out node.ReadersReport
	req := map[string]any{"prefix": prefix, "off": off}
	if !off {
		req["readers"] = append([]string{}, readers...)
	}
	return out, c.post("/private", req, &out)
}

// Hooks says how what the node runs when keys change is doing.
func (c *Client) Hooks() ([]hooks.Status, error) {
	var out []hooks.Status
	return out, c.getJSON("/hooks", &out)
}

// Status is the node's own view of itself.
func (c *Client) Status() (node.Status, error) {
	var out node.Status
	return out, c.getJSON("/health", &out)
}

// History returns the recorded versions of a key.
func (c *Client) History(key string) ([]map[string]interface{}, error) {
	var out []map[string]interface{}
	return out, c.getJSON("/history/"+escapeKey(key), &out)
}

// Signature says who a stored value is from.
func (c *Client) Signature(key string) (node.Signature, error) {
	var out node.Signature
	return out, c.getJSON("/signature/"+escapeKey(key), &out)
}

// Vouch has the node sign values nobody is shown to have written as its own: the
// ones named, or all of them.
func (c *Client) Vouch(keys []string) (node.VouchReport, error) {
	var out node.VouchReport
	var body io.Reader
	if len(keys) > 0 {
		data, err := json.Marshal(map[string][]string{"keys": keys})
		if err != nil {
			return out, err
		}
		body = bytes.NewReader(data)
	}
	resp, err := c.request(http.MethodPost, "/vouch", body, map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

// Activity returns the replication activity feed.
func (c *Client) Activity() ([]string, error) {
	var out []string
	return out, c.getJSON("/activity", &out)
}

// Chat returns the conversation.
func (c *Client) Chat() ([]map[string]interface{}, error) {
	var out []map[string]interface{}
	return out, c.getJSON("/chat", &out)
}

// ChatPage is a part of the conversation, oldest line first.
type ChatPage struct {
	Lines []pb.ChatEntry `json:"lines"`
	// Next is the before of the page with the lines before these, or empty.
	Next string `json:"next"`
}

// ChatPage returns up to limit lines before a cursor that hold a text, or the
// newest ones when before is empty.
func (c *Client) ChatPage(before, query string, limit int) (ChatPage, error) {
	var out ChatPage
	return out, c.getJSON(fmt.Sprintf("/chat?before=%s&q=%s&limit=%d", queryEscape(before), queryEscape(query), limit), &out)
}

// Say sends a chat line.
//
// The body is the text itself, not JSON around it: the gateway hands whatever
// arrives to the same submit path the TUI uses, so a line beginning with "/"
// is a slash command here exactly as it is there.
func (c *Client) Say(text string) error {
	resp, err := c.request(http.MethodPost, "/chat", strings.NewReader(text),
		map[string]string{"Content-Type": "text/plain; charset=utf-8"})
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// Doctor returns the diagnostics report as text.
func (c *Client) Doctor() (string, error) {
	resp, err := c.request(http.MethodGet, "/diagnostics?format=text", nil, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return string(data), err
}

// Topology returns the cluster graph.
func (c *Client) Topology() (map[string]interface{}, error) {
	var out map[string]interface{}
	return out, c.getJSON("/topology", &out)
}

// Consistency asks every peer what it holds.
//
// A divergent cluster answers 409, which is not a failed request: the report is
// the answer. Converged says which it was, so a caller does not have to decide
// from a status code whether it got one.
func (c *Client) Consistency() (report map[string]interface{}, converged bool, err error) {
	resp, err := c.request(http.MethodGet, "/consistency", nil, nil)
	if err != nil {
		if Status(err) == http.StatusConflict {
			// The body of a 409 is the report, and request consumed it.
			// Re-ask, reading it this time.
			return c.consistencyBody()
		}
		return nil, false, err
	}
	defer resp.Body.Close()
	err = json.NewDecoder(resp.Body).Decode(&report)
	return report, true, err
}

func (c *Client) consistencyBody() (map[string]interface{}, bool, error) {
	req, err := http.NewRequest(http.MethodGet, c.base+"/consistency", nil)
	if err != nil {
		return nil, false, err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	var report map[string]interface{}
	if err := json.NewDecoder(resp.Body).Decode(&report); err != nil {
		return nil, false, err
	}
	converged, _ := report["converged"].(bool)
	return report, converged, nil
}

// Export returns the whole store as an interchange file.
func (c *Client) Export() ([]byte, error) {
	resp, err := c.request(http.MethodGet, "/export", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(resp.Body)
}

// Import loads an export. seed re-stamps every entry as a fresh local write so
// it wins; otherwise the exported versions are preserved and the data merges
// under the usual last-write-wins rule.
func (c *Client) Import(data []byte, seed bool) (int, error) {
	res, err := c.ImportEntries(data, seed)
	return res.Applied, err
}

// ImportResult is what the node did with an import's entries.
type ImportResult struct {
	Applied int `json:"applied"`
	// Refused counts entries the node would not store at all, and Refusal
	// explains the first of them. A gateway too old to report either leaves
	// both empty.
	Refused int    `json:"refused"`
	Refusal string `json:"refusal"`
}

// ImportEntries is Import, and additionally reports what the node refused.
func (c *Client) ImportEntries(data []byte, seed bool) (ImportResult, error) {
	var out ImportResult
	path := "/import"
	if seed {
		path += "?mode=seed"
	}
	resp, err := c.request(http.MethodPost, path, bytes.NewReader(data), nil)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, err
}

// Repair makes this node's copy of the named keys authoritative across the
// cluster. See Node.Repair: run against the wrong replica it spreads the wrong
// value, which is why the keys are named rather than inferred.
func (c *Client) Repair(keys []string) (map[string]interface{}, error) {
	body, err := json.Marshal(map[string][]string{"keys": keys})
	if err != nil {
		return nil, err
	}
	resp, err := c.request(http.MethodPost, "/repair", bytes.NewReader(body),
		map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

// RepairDivergent runs the consistency check and repairs every key it names,
// which means "make this node's copy win wherever the replicas disagree".
func (c *Client) RepairDivergent() (map[string]interface{}, error) {
	resp, err := c.request(http.MethodPost, "/repair?divergent=true", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var out map[string]interface{}
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

// Snapshot asks the node to write an out-of-band snapshot.
func (c *Client) Snapshot() (string, error) {
	resp, err := c.request(http.MethodPost, "/snapshot", nil, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		Path string `json:"path"`
	}
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out.Path, err
}

// Metrics returns the Prometheus exposition text.
func (c *Client) Metrics() (string, error) {
	resp, err := c.request(http.MethodGet, "/metrics", nil, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return string(data), err
}

// WatchEvent is one event from a watch stream.
type WatchEvent struct {
	ID string
	// Resnapshot says that events were missed: on a "resnapshot" event, which
	// ends a Watch, and on the snapshot that Follow then fetches by itself.
	Resnapshot bool
	// Name is the server-sent event name: "snapshot" for the opening baseline,
	// "kv" for a mutation, "dropped" when the stream fell behind.
	Name string
	// Snapshot is set on the opening event.
	Snapshot []Entry
	// Event is set on a mutation.
	Event model.KVEvent
	// Dropped is how many events were lost, on a "dropped" event.
	Dropped uint64
}

// Watch streams store mutations until the context-free stop channel is closed
// or the connection ends. Events are delivered in order on the returned
// channel, which is closed when the stream ends; any error is sent last on
// errCh.
//
// The first event is always the baseline snapshot, taken *after* the
// subscription opened — so a write racing the call is delivered rather than
// lost, at the cost of possibly appearing twice. Every event names its version,
// which is what makes the duplicate recognisable.
func (c *Client) Watch(prefix string, stop <-chan struct{}) (<-chan WatchEvent, <-chan error) {
	return c.WatchFrom(prefix, "", stop)
}

// WatchFrom resumes from a previously delivered ID. HTTP 409 requires a fresh
// Watch. Follow does both, and reconnects.
func (c *Client) WatchFrom(prefix, cursor string, stop <-chan struct{}) (<-chan WatchEvent, <-chan error) {
	events := make(chan WatchEvent)
	errCh := make(chan error, 1)

	go func() {
		defer close(events)
		defer close(errCh)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		err := c.stream(ctx, prefix, cursor, 0, func(ev WatchEvent) error {
			select {
			case events <- ev:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		if ctx.Err() == nil && err != nil {
			errCh <- err
		}
	}()
	return events, errCh
}

// scanEvents parses the server-sent event stream, until it ends or emit refuses.
func scanEvents(r io.Reader, emit func(WatchEvent) error) error {
	br := bufio.NewReader(r)
	var name, data, id string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, ":"):
			// A comment; the keep-alive ping is one.
		case strings.HasPrefix(line, "id: "):
			id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		case line == "":
			if name == "" {
				continue
			}
			ev, err := parseEvent(name, data)
			ev.ID = id
			name, data, id = "", "", ""
			if errors.Is(err, errUnknownEvent) {
				continue // something newer than this client
			}
			if err != nil {
				return fmt.Errorf("unreadable %s event: %w", ev.Name, err)
			}
			if err := emit(ev); err != nil {
				return err
			}
		}
	}
}

var errUnknownEvent = errors.New("unknown event")

func parseEvent(name, data string) (WatchEvent, error) {
	ev := WatchEvent{Name: name}
	switch name {
	case "ready":
		return ev, nil
	case "resnapshot":
		ev.Resnapshot = true
		return ev, nil
	case "snapshot":
		return ev, json.Unmarshal([]byte(data), &ev.Snapshot)
	case "kv":
		return ev, json.Unmarshal([]byte(data), &ev.Event)
	case "dropped":
		var payload struct {
			Events uint64 `json:"events"`
		}
		err := json.Unmarshal([]byte(data), &payload)
		ev.Dropped = payload.Events
		return ev, err
	}
	return ev, errUnknownEvent
}

// escapeKey encodes a key for the path segment of a URL.
//
// Keys are arbitrary strings — a slash, a space and a question mark are all
// legal — and the gateway routes /kv/{key...}, which takes the rest of the path
// verbatim after unescaping. Encode slashes and dots too: ServeMux cleans
// literal repeated slashes and dot segments before routing, redirecting the
// request to a different key (or even the listing endpoint).
func escapeKey(key string) string {
	var b strings.Builder
	for i := 0; i < len(key); i++ {
		ch := key[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9':
			b.WriteByte(ch)
		case ch == '-' || ch == '_' || ch == '~':
			b.WriteByte(ch)
		default:
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

// queryEscape encodes a query-string value.
func queryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9':
			b.WriteByte(ch)
		case ch == '-' || ch == '_' || ch == '.' || ch == '~':
			b.WriteByte(ch)
		default:
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

// PreviewRepair returns a page of values and versions without changing state.
func (c *Client) PreviewRepair(keys []string, divergent bool, offset, limit int) (node.RepairPlan, error) {
	body, err := json.Marshal(map[string]interface{}{"keys": keys, "divergent": divergent, "offset": offset, "limit": limit})
	if err != nil {
		return node.RepairPlan{}, err
	}
	resp, err := c.request(http.MethodPost, "/repair/preview", bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return node.RepairPlan{}, err
	}
	defer resp.Body.Close()
	var out node.RepairPlan
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, err
}
func (c *Client) ApplyRepairPlan(plan node.RepairPlan) (node.RepairReport, error) {
	body, err := json.Marshal(plan)
	if err != nil {
		return node.RepairReport{}, err
	}
	resp, err := c.request(http.MethodPost, "/repair/apply", bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return node.RepairReport{}, err
	}
	defer resp.Body.Close()
	var out node.RepairReport
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, err
}

func (c *Client) RepairPlanPage(id string, offset, limit int) (node.RepairPlan, error) {
	body, _ := json.Marshal(map[string]interface{}{"id": id, "offset": offset, "limit": limit})
	resp, err := c.request(http.MethodPost, "/repair/preview", bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return node.RepairPlan{}, err
	}
	defer resp.Body.Close()
	var out node.RepairPlan
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, err
}

// PreviewRestore inspects a backup without mutating the store.
func (c *Client) PreviewRestore(backup json.RawMessage, deleteMissing, allowCrossCluster bool) (node.RepairPlan, error) {
	body, err := json.Marshal(map[string]interface{}{"backup": backup, "delete_missing": deleteMissing, "allow_cross_cluster": allowCrossCluster})
	if err != nil {
		return node.RepairPlan{}, err
	}
	resp, err := c.request(http.MethodPost, "/restore/preview", bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return node.RepairPlan{}, err
	}
	defer resp.Body.Close()
	var out node.RepairPlan
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, err
}
func (c *Client) ApplyRestore(id string, keys []string) (node.RepairReport, error) {
	body, _ := json.Marshal(map[string]interface{}{"id": id, "keys": keys})
	resp, err := c.request(http.MethodPost, "/restore/apply", bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return node.RepairReport{}, err
	}
	defer resp.Body.Close()
	var out node.RepairReport
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, err
}

// StartRestore applies the named keys of a restore preview, or all of them, as a
// job that runs on the node. It returns as soon as the job has started.
func (c *Client) StartRestore(planID string, keys []string, all bool) (node.RestoreJob, error) {
	body, err := json.Marshal(map[string]interface{}{"id": planID, "keys": keys, "all": all})
	if err != nil {
		return node.RestoreJob{}, err
	}
	return c.restoreJob(http.MethodPost, "/restore/jobs", body)
}

// RestoreJobs lists the jobs the node remembers, newest first, without results.
func (c *Client) RestoreJobs() ([]node.RestoreJob, error) {
	var out []node.RestoreJob
	err := c.getJSON("/restore/jobs", &out)
	return out, err
}

// RestoreJob returns a job's progress and a page of its per-key results, only
// those with the given status unless it is empty.
func (c *Client) RestoreJob(id string, offset, limit int, status node.RepairStatus) (node.RestoreJob, error) {
	return c.restoreJob(http.MethodGet, fmt.Sprintf("/restore/jobs/%s?offset=%d&limit=%d&status=%s",
		escapeKey(id), offset, limit, queryEscape(string(status))), nil)
}

// CancelRestore stops a job before its next key. Keys already written stay.
func (c *Client) CancelRestore(id string) (node.RestoreJob, error) {
	return c.restoreJob(http.MethodPost, "/restore/jobs/"+escapeKey(id)+"/cancel", nil)
}

func (c *Client) restoreJob(method, path string, body []byte) (node.RestoreJob, error) {
	resp, err := c.request(method, path, bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return node.RestoreJob{}, err
	}
	defer resp.Body.Close()
	var out node.RestoreJob
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, err
}

// ttlHeader renders a TTL in the whole seconds the gateway takes, rounding up.
// Truncating sent "0" for anything under a second, which the gateway reads as
// "no expiry" — so `-ttl 500ms` wrote a key that never expired — and shaved
// the fraction off every other TTL.
func ttlHeader(d time.Duration) string {
	secs := int64(d / time.Second)
	if d%time.Second != 0 {
		secs++
	}
	return strconv.FormatInt(secs, 10)
}
