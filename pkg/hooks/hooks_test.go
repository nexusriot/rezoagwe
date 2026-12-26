package hooks

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func wait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func one(t *testing.T, text string) []Hook {
	t.Helper()
	list, err := Parse([]byte("[" + text + "]"))
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestWhatAFileCanSay(t *testing.T) {
	for text, want := range map[string]string{
		`[{"name":"a","run":["sh"]},{"name":"b","post":"https://x.test/y","headers":{"A":"b"},"timeout":"5s","on":["set"],"from":"others"}]`: "",
		`[]`:               "",
		`{}`:               "cannot unmarshal",
		`[] x`:             "after",
		`[{"run":["sh"]}]`: "name",
		`[{"name":"a","run":["sh"]},{"name":"a","run":["sh"]}]`: "name",
		`[{"name":"a"}]`: "either",
		`[{"name":"a","run":["sh"],"post":"http://x"}]`:   "either",
		`[{"name":"a","run":["/no/such/program"]}]`:       "no such file",
		`[{"name":"a","run":["sh"],"form":"others"}]`:     "form",
		`[{"name":"a","run":["sh"],"from":"other"}]`:      "from",
		`[{"name":"a","run":["sh"],"on":["change"]}]`:     "change",
		`[{"name":"a","run":["sh"],"timeout":"5"}]`:       "timeout",
		`[{"name":"a","run":["sh"],"timeout":"-5s"}]`:     "timeout",
		`[{"name":"a","run":["sh"],"headers":{"A":"b"}}]`: "headers",
		`[{"name":"a","post":"file:///etc/passwd"}]`:      "address",
		`[{"name":"a","post":"example.test"}]`:            "address",
	} {
		_, err := Parse([]byte(text))
		if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", text, err)
		}
	}
}

// store is what a hook reads.
type store struct {
	sync.Mutex
	m map[string]string
}

func (s *store) read(key string) Event {
	s.Lock()
	defer s.Unlock()
	v, ok := s.m[key]
	if !ok {
		return Event{Key: key, Action: Delete}
	}
	return Event{Key: key, Action: Set, Version: "1.n"}.WithValue(v, v, "")
}

func (s *store) set(key, v string) {
	s.Lock()
	defer s.Unlock()
	s.m[key] = v
}

func quiet(string, ...any) {}

func TestTheProgramGetsTheValueAndNoSecrets(t *testing.T) {
	t.Setenv("REZOAGWE_PSK", "swordfish")
	t.Setenv("OTHER", "stays")
	out := filepath.Join(t.TempDir(), "out")
	s := &store{m: map[string]string{"k; echo no": "va\x00lue"}}
	r := New(one(t, `{"name":"h","run":["sh","-c","cat > `+out+`.value; env > `+out+`"]}`), s.read, quiet)
	r.Start()
	defer r.Stop()
	r.Offer(Change{Key: "k; echo no", Source: "local"})
	wait(t, "a run", func() bool { return r.Status()[0].Runs == 1 })
	env, _ := os.ReadFile(out)
	for _, want := range []string{"REZOAGWE_KEY=k; echo no\n", "REZOAGWE_ACTION=set\n", "REZOAGWE_HOOK=h\n", "REZOAGWE_SOURCE=local\n", "OTHER=stays\n"} {
		if !strings.Contains(string(env), want) {
			t.Errorf("no %q in\n%s", want, env)
		}
	}
	if strings.Contains(string(env), "swordfish") {
		t.Error("the program got the pre-shared key")
	}
	if v, _ := os.ReadFile(out + ".value"); string(v) != "va\x00lue" {
		t.Errorf("%q", v)
	}
}

// Changes made while a hook runs become one, with the latest value.
func TestManyChangesBecomeOne(t *testing.T) {
	var mu sync.Mutex
	var got []string
	started, release := make(chan struct{}, 100), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var ev Event
		json.Unmarshal(body, &ev)
		mu.Lock()
		got = append(got, ev.Action+" "+ev.Key+" "+ev.Value)
		mu.Unlock()
		if r.Header.Get("X-Token") != "t" {
			t.Error("no header")
		}
		started <- struct{}{}
		<-release
	}))
	defer srv.Close()
	s := &store{m: map[string]string{"a": "0", "b": "b"}}
	r := New(one(t, `{"name":"h","post":"`+srv.URL+`","headers":{"X-Token":"t"}}`), s.read, quiet)
	r.Start()
	defer r.Stop()
	r.Offer(Change{Key: "a"})
	<-started
	for i := range 50 {
		s.set("a", fmt.Sprint(i+1))
		r.Offer(Change{Key: "a"})
		r.Offer(Change{Key: "b"})
	}
	if q := r.Status()[0].Queued; q != 2 {
		t.Errorf("%d queued", q)
	}
	close(release)
	wait(t, "all", func() bool { return r.Status()[0].Runs == 3 })
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got, []string{"set a 0", "set a 50", "set b b"}) {
		t.Errorf("%q", got)
	}
}

func TestItTriesAgainAndGivesUp(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ev Event
		json.NewDecoder(r.Body).Decode(&ev)
		mu.Lock()
		defer mu.Unlock()
		calls[ev.Key]++
		switch {
		case ev.Key == "moved":
			http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		case ev.Key == "bad" || calls[ev.Key] < 3:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	var said []string
	s := &store{m: map[string]string{"late": "x", "bad": "x", "moved": "x"}}
	r := New(one(t, `{"name":"h","post":"`+srv.URL+`"}`), s.read, func(f string, a ...any) { said = append(said, fmt.Sprintf(f, a...)) })
	r.wait = time.Millisecond
	r.Start()
	for _, k := range []string{"late", "bad", "moved"} {
		r.Offer(Change{Key: k})
	}
	wait(t, "the end", func() bool { return r.Status()[0].Failed == 2 })
	r.Stop()
	if calls["late"] != 3 || calls["bad"] != attempts || calls["moved"] != attempts || len(calls) != 3 {
		t.Errorf("%v", calls)
	}
	if len(said) != 2 || !strings.Contains(said[0], "500") || !strings.Contains(said[1], "307") {
		t.Errorf("%q", said)
	}
}

func TestWhatAHookIgnores(t *testing.T) {
	dir := t.TempDir()
	list, err := Parse([]byte(`[
		{"name":"deletes","on":["delete"],"run":["sh","-c","echo $REZOAGWE_KEY >> ` + dir + `/deletes"]},
		{"name":"expiries","on":["expire"],"run":["sh","-c","echo $REZOAGWE_KEY >> ` + dir + `/expiries"]},
		{"name":"others","from":"others","run":["sh","-c","echo $REZOAGWE_KEY >> ` + dir + `/others"]}]`))
	if err != nil {
		t.Fatal(err)
	}
	s := &store{m: map[string]string{"here": "x", "mine": "x"}}
	r := New(list, s.read, quiet)
	r.Offer(Change{Key: "mine", Source: "remote"})
	r.Offer(Change{Key: "mine", Source: "local"}) // replaces it
	r.Offer(Change{Key: "here", Source: "remote"})
	r.Offer(Change{Key: "gone", Source: "remote"})
	r.Offer(Change{Key: "old", Source: "expiry", Expired: true})
	r.Start()
	wait(t, "the queues", func() bool {
		return !slices.ContainsFunc(r.Status(), func(s Status) bool { return s.Queued > 0 })
	})
	wait(t, "the runs", func() bool { s := r.Status(); return s[0].Runs == 1 && s[1].Runs == 1 && s[2].Runs == 3 })
	r.Stop()
	for name, want := range map[string]string{"deletes": "gone\n", "expiries": "old\n", "others": "here\ngone\nold\n"} {
		if data, _ := os.ReadFile(filepath.Join(dir, name)); string(data) != want {
			t.Errorf("%s: %q", name, data)
		}
	}
}

func TestATimeLimitAndAStop(t *testing.T) {
	s := &store{m: map[string]string{"k": "x"}}
	r := New(one(t, `{"name":"h","timeout":"30ms","run":["sleep","20"]}`), s.read, quiet)
	r.wait = time.Millisecond
	r.Start()
	r.Offer(Change{Key: "k"})
	wait(t, "the limit", func() bool { return strings.Contains(r.Status()[0].Error, "longer than 30ms") })
	r.Stop()

	r = New(one(t, `{"name":"h","run":["sleep","20"]}`), s.read, quiet)
	r.Start()
	r.Offer(Change{Key: "k"})
	r.Offer(Change{Key: "k2"})
	wait(t, "a run", func() bool { return r.Status()[0].Queued == 1 })
	began := time.Now()
	r.Stop()
	if d := time.Since(began); d > 3*time.Second {
		t.Errorf("stopping took %s", d)
	}
	left := r.Pending()["h"]
	if len(left) != 2 || left[0].Key != "k" {
		t.Errorf("left: %v", left)
	}
	again := New(one(t, `{"name":"h","run":["true"]}`), s.read, quiet)
	again.Resume(map[string][]Change{"h": left}, nil)
	again.Start()
	wait(t, "the rest", func() bool { return again.Status()[0].Runs == 2 })
	again.Stop()
}
