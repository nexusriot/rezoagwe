// Package hooks runs a command, or calls a web address, when keys change.
//
// A hook is told which key changed and gets its value as it is when the hook runs.
// Several changes of a key while an earlier one is being handled become one: what
// counts is that a hook has seen the latest state, not how often it changed.
package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"
)

// What happened to a key.
const (
	Set    = "set"
	Delete = "delete"
	Expire = "expire"
)

const (
	defaultTimeout = 30 * time.Second
	attempts       = 5
	firstWait      = time.Second // doubles
	// maxQueued bounds what a hook that never finishes can hold.
	maxQueued = 10_000
	maxOutput = 1 << 10
)

// Hook is one entry of the file given with -hooks.
type Hook struct {
	Name   string `json:"name"`
	Prefix string `json:"prefix"`
	// On is what it reacts to: set, delete, expire. None means all.
	On []string `json:"on,omitempty"`
	// From is "others" to ignore what this node wrote itself, or "any".
	From string `json:"from,omitempty"`
	// Run is a program with its arguments. No shell reads it.
	Run []string `json:"run,omitempty"`
	// Post is an address that gets the change as JSON.
	Post    string            `json:"post,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	// Timeout is how long one attempt can take, 30s if empty.
	Timeout string `json:"timeout,omitempty"`
	// CatchUp has it run for every key there is, whenever the node cannot say what
	// changed since it last ran: the first time, and after a crash.
	CatchUp bool `json:"catch_up,omitempty"`

	timeout time.Duration
}

// Load reads a file with a JSON array of hooks.
func Load(path string) ([]Hook, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return out, nil
}

// Parse checks everything that can be checked before a key changes.
func Parse(data []byte) ([]Hook, error) {
	var out []Hook
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields() // a misspelt "form" would otherwise react to everything
	if err := d.Decode(&out); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("there is something after the list of hooks")
	}
	names := map[string]bool{}
	for i := range out {
		h := &out[i]
		if h.Name == "" || names[h.Name] {
			return nil, fmt.Errorf("hook %d needs a name of its own", i+1)
		}
		names[h.Name] = true
		if err := h.check(); err != nil {
			return nil, fmt.Errorf("hook %q: %w", h.Name, err)
		}
	}
	return out, nil
}

func (h *Hook) check() error {
	if (len(h.Run) == 0) == (h.Post == "") {
		return errors.New(`give either "run" or "post"`)
	}
	if len(h.Run) > 0 {
		if _, err := exec.LookPath(h.Run[0]); err != nil {
			return err
		}
		if len(h.Headers) > 0 {
			return errors.New(`"headers" go with "post"`)
		}
	} else if u, err := url.Parse(h.Post); err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return errors.New(`"post" is a whole http or https address`)
	}
	for _, on := range h.On {
		if !slices.Contains([]string{Set, Delete, Expire}, on) {
			return fmt.Errorf(`"on" is set, delete or expire, not %q`, on)
		}
	}
	if !slices.Contains([]string{"", "any", "others"}, h.From) {
		return fmt.Errorf(`"from" is any or others, not %q`, h.From)
	}
	h.timeout = defaultTimeout
	if h.Timeout != "" {
		d, err := time.ParseDuration(h.Timeout)
		if err != nil || d <= 0 {
			return fmt.Errorf(`"timeout" is a time such as 10s, not %q`, h.Timeout)
		}
		h.timeout = d
	}
	return nil
}

// Change is a key that has to be handled.
type Change struct {
	Key string `json:"key"`
	// Source is "local" for what this node wrote.
	Source  string `json:"source"`
	Expired bool   `json:"expired,omitempty"`
}

// Event is what a hook gets, as JSON with "post".
type Event struct {
	Hook   string `json:"hook"`
	Key    string `json:"key"`
	Action string `json:"action"`
	Value  string `json:"value"`
	// Enc is "b64" when Value is base64, because the bytes are not text.
	Enc       string `json:"enc,omitempty"`
	Type      string `json:"type,omitempty"`
	Version   string `json:"version,omitempty"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	Source    string `json:"source"`
	// Private is "open" for a private value and "locked" for one this node cannot
	// read, which is empty here.
	Private string `json:"private,omitempty"`
	Node    string `json:"node"`

	raw string
}

// WithValue sets the value and how it is written in JSON.
func (e Event) WithValue(raw, text, enc string) Event {
	e.raw, e.Value, e.Enc = raw, text, enc
	return e
}

// Status is how a hook is doing.
type Status struct {
	Name   string `json:"name"`
	Queued int    `json:"queued"`
	Runs   uint64 `json:"runs"`
	// Failed counts changes it gave up on, and Dropped those there was no room for.
	Failed  uint64 `json:"failed"`
	Dropped uint64 `json:"dropped"`
	// Error is why the last attempt failed, or empty when it did not.
	Error string `json:"error,omitempty"`
}

// Runner runs hooks. It is safe for concurrent use.
type Runner struct {
	workers []*worker
	// read describes a key as it is now: Action is Set, or Delete when it is gone.
	read func(key string) Event
	log  func(format string, args ...any)
	http *http.Client
	wait time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type worker struct {
	hook Hook
	wake chan struct{}

	mu     sync.Mutex
	order  []string
	queued map[string]Change
	status Status
}

// New prepares the hooks; Start runs them.
func New(list []Hook, read func(string) Event, log func(string, ...any)) *Runner {
	ctx, cancel := context.WithCancel(context.Background())
	r := &Runner{read: read, log: log, ctx: ctx, cancel: cancel, wait: firstWait, http: &http.Client{
		// Headers can hold a secret, which is for the address in the file only.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	for _, h := range list {
		r.workers = append(r.workers, &worker{hook: h, wake: make(chan struct{}, 1), queued: map[string]Change{}})
	}
	return r
}

func (r *Runner) Start() {
	for _, w := range r.workers {
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			r.loop(w)
		}()
	}
}

// Stop ends what is running. Changes that were not handled are in Pending.
func (r *Runner) Stop() {
	r.cancel()
	r.wg.Wait()
}

// Offer passes a change on to the hooks it concerns. It never blocks.
func (r *Runner) Offer(c Change) {
	for _, w := range r.workers {
		if strings.HasPrefix(c.Key, w.hook.Prefix) {
			w.offer(c)
		}
	}
}

// Resume takes back what Pending returned before a restart. A hook that was not there
// then, or any with nil, may have missed something: one that wants to catch up gets
// all keys.
func (r *Runner) Resume(pending map[string][]Change, keys func() []string) {
	for _, w := range r.workers {
		list, known := pending[w.hook.Name]
		if !known && w.hook.CatchUp {
			for _, k := range keys() {
				list = append(list, Change{Key: k, Source: "start"})
			}
		}
		for _, c := range list {
			if strings.HasPrefix(c.Key, w.hook.Prefix) { // the file may have changed
				w.offer(c)
			}
		}
	}
}

// Pending is what is still to be handled, by the name of the hook. Every hook is in it.
func (r *Runner) Pending() map[string][]Change {
	out := map[string][]Change{}
	for _, w := range r.workers {
		w.mu.Lock()
		out[w.hook.Name] = []Change{}
		for _, k := range w.order {
			out[w.hook.Name] = append(out[w.hook.Name], w.queued[k])
		}
		w.mu.Unlock()
	}
	return out
}

func (r *Runner) Status() []Status {
	out := []Status{}
	for _, w := range r.workers {
		w.mu.Lock()
		s := w.status
		s.Name, s.Queued = w.hook.Name, len(w.order)
		w.mu.Unlock()
		out = append(out, s)
	}
	return out
}

func (w *worker) offer(c Change) {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, waiting := w.queued[c.Key]
	if w.hook.From == "others" && c.Source == "local" {
		if waiting { // this node has replaced what others wrote
			w.removeLocked(c.Key)
		}
		return
	}
	if !waiting {
		if len(w.order) >= maxQueued {
			w.status.Dropped++
			return
		}
		w.order = append(w.order, c.Key)
	}
	w.queued[c.Key] = c
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *worker) removeLocked(key string) {
	delete(w.queued, key)
	w.order = slices.DeleteFunc(w.order, func(k string) bool { return k == key })
}

func (w *worker) take() (Change, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.order) == 0 {
		return Change{}, false
	}
	c := w.queued[w.order[0]]
	w.order[0] = ""
	w.order = w.order[1:]
	delete(w.queued, c.Key)
	return c, true
}

// putBack returns a change that was not finished, unless there is a newer one.
func (w *worker) putBack(c Change) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, ok := w.queued[c.Key]; !ok {
		w.queued[c.Key] = c
		w.order = append([]string{c.Key}, w.order...)
	}
}

func (r *Runner) loop(w *worker) {
	for {
		if r.ctx.Err() != nil {
			return
		}
		c, ok := w.take()
		if !ok {
			select {
			case <-r.ctx.Done():
				return
			case <-w.wake:
			}
			continue
		}
		if !r.handle(w, c) {
			w.putBack(c)
			return
		}
	}
}

// handle reports false when the runner stopped before the change was handled.
func (r *Runner) handle(w *worker, c Change) bool {
	wait := r.wait
	for try := 1; ; try++ {
		ev := r.read(c.Key) // each time: it may have changed meanwhile
		if ev.Action == Delete && c.Expired {
			ev.Action = Expire
		}
		if len(w.hook.On) > 0 && !slices.Contains(w.hook.On, ev.Action) {
			return true
		}
		ev.Hook, ev.Source = w.hook.Name, c.Source
		err := r.run(w.hook, ev)
		if r.ctx.Err() != nil {
			return err == nil
		}
		w.mu.Lock()
		w.status.Runs++
		w.status.Error = ""
		if err != nil {
			w.status.Error = err.Error()
			if try == attempts {
				w.status.Failed++
			}
		}
		w.mu.Unlock()
		if err == nil {
			return true
		}
		if try == attempts {
			r.log("hook %q gave up on %q: %s", w.hook.Name, c.Key, err)
			return true
		}
		timer := time.NewTimer(wait)
		select {
		case <-r.ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		wait *= 2
	}
}

func (r *Runner) run(h Hook, ev Event) error {
	ctx, cancel := context.WithTimeout(r.ctx, h.timeout)
	defer cancel()
	err := r.command(ctx, h, ev)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("it took longer than %s", h.timeout)
	}
	return err
}

func (r *Runner) command(ctx context.Context, h Hook, ev Event) error {
	if h.Post != "" {
		return r.post(ctx, h, ev)
	}
	cmd := exec.CommandContext(ctx, h.Run[0], h.Run[1:]...)
	cmd.WaitDelay = time.Second // a child of it can hold the output open
	cmd.Stdin = strings.NewReader(ev.raw)
	var out tail
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.Env = environment(ev)
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrWaitDelay) {
			return nil // it finished, and left something running
		}
		if text := strings.TrimSpace(strings.ToValidUTF8(string(out.data), "?")); text != "" {
			return fmt.Errorf("%w: %s", err, text)
		}
		return err
	}
	return nil
}

// environment is this process's without what is meant for the node alone: the
// pre-shared key and the like can be given in it.
func environment(ev Event) []string {
	env := slices.DeleteFunc(os.Environ(), func(v string) bool {
		return strings.HasPrefix(strings.ToUpper(v), "REZOAGWE_")
	})
	add := func(name, value string) {
		if !strings.Contains(value, "\x00") {
			env = append(env, "REZOAGWE_"+name+"="+value)
		}
	}
	add("HOOK", ev.Hook)
	add("KEY", ev.Key)
	add("ACTION", ev.Action)
	add("VERSION", ev.Version)
	add("TYPE", ev.Type)
	add("SOURCE", ev.Source)
	add("NODE", ev.Node)
	if ev.Private != "" {
		add("PRIVATE", ev.Private)
	}
	return env
}

func (r *Runner) post(ctx context.Context, h Hook, ev Event) error {
	body, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.Post, bytes.NewReader(body))
	if err != nil {
		return errors.New("the address cannot be used")
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range h.Headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := r.http.Do(req)
	if err != nil {
		var u *url.Error
		if errors.As(err, &u) {
			err = u.Err // without the address, which can hold a secret
		}
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the address answered %s", resp.Status)
	}
	return nil
}

// tail keeps the end of what a command says, where the reason usually is.
type tail struct{ data []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.data = append(t.data, p...)
	if len(t.data) > maxOutput {
		t.data = append([]byte(nil), t.data[len(t.data)-maxOutput:]...)
	}
	return len(p), nil
}
