package httpapi

import (
	"bufio"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func webServer(t *testing.T, change func(*Config)) *Server {
	t.Helper()
	_, a, _ := pair(t)
	cfg := Config{Addr: "127.0.0.1:0", Token: "secret", Web: true}
	if change != nil {
		change(&cfg)
	}
	s, err := Serve(cfg, a)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestTheWebPageNeedsAToken(t *testing.T) {
	_, a, _ := pair(t)
	if _, err := Serve(Config{Addr: "127.0.0.1:0", Web: true}, a); !errors.Is(err, ErrWebNeedsToken) {
		t.Fatalf("served to everybody: %v", err)
	}
}

func TestTheWebPageIsServedAndNothingElseOpens(t *testing.T) {
	s := webServer(t, nil)
	for path, holds := range map[string]string{"/": "app.js", "/ui/": "app.js", "/ui/app.js": "sessionStorage", "/ui/style.css": "color-scheme"} {
		// However it is reached: a link from elsewhere is fine.
		r, body := call(t, s, "GET", path, "", "Sec-Fetch-Site", "cross-site")
		if r.StatusCode != 200 || !strings.Contains(body, holds) {
			t.Errorf("%s: %d", path, r.StatusCode)
		}
		if p := r.Header.Get("Content-Security-Policy"); !strings.Contains(p, "default-src 'none'") || !strings.Contains(p, "frame-ancestors 'none'") || strings.Contains(p, "unsafe") {
			t.Errorf("%s: policy %q", path, p)
		}
	}
	if r, _ := call(t, s, "GET", "/ui/../kv", ""); r.StatusCode != 404 {
		t.Errorf("%d", r.StatusCode)
	}

	own, token := s.URL(), []string{"X-Rezoagwe-Token", "secret"}
	for _, c := range []struct {
		name    string
		headers []string
		code    int
	}{
		{"the page", append([]string{"Origin", own, "Sec-Fetch-Site", "same-origin"}, token...), 200},
		{"the page's reads, which have no Origin", append([]string{"Sec-Fetch-Site", "same-origin"}, token...), 200},
		{"the page without a token", []string{"Origin", own, "Sec-Fetch-Site", "same-origin"}, 401},
		{"another site that knows the token", append([]string{"Origin", "https://evil.example"}, token...), 403},
		{"another port of this computer", append([]string{"Origin", "http://127.0.0.1:1"}, token...), 403},
		{"another port, seen as the same site", append([]string{"Sec-Fetch-Site", "same-site"}, token...), 403},
		{"a page of no origin", append([]string{"Origin", "null"}, token...), 403},
		{"cross-site", append([]string{"Origin", own, "Sec-Fetch-Site", "cross-site"}, token...), 403},
	} {
		if r, body := call(t, s, "GET", "/kv", "", c.headers...); r.StatusCode != c.code {
			t.Errorf("%s: %d %s", c.name, r.StatusCode, body)
		}
	}
	// Another name for this address, which is how a page elsewhere gets here.
	req, _ := http.NewRequest("GET", s.URL()+"/ui/", nil)
	req.Host = "evil.example"
	if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("%v %v", r, err)
	}
}

func TestBrowsersStayOutWithoutTheWebPage(t *testing.T) {
	s := webServer(t, func(c *Config) { c.Web = false })
	if r, _ := call(t, s, "GET", "/ui/", "", "X-Rezoagwe-Token", "secret"); r.StatusCode != 404 {
		t.Errorf("the page is there: %d", r.StatusCode)
	}
	if r, _ := call(t, s, "GET", "/kv", "", "X-Rezoagwe-Token", "secret", "Origin", s.URL()); r.StatusCode != 403 {
		t.Errorf("%d", r.StatusCode)
	}
}

func TestEventsSayWhatChanged(t *testing.T) {
	s := webServer(t, nil)
	req, _ := http.NewRequest("GET", s.URL()+"/events", nil)
	req.Header.Set("X-Rezoagwe-Token", "secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	lines := make(chan string, 100)
	go func() {
		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				lines <- d
			}
		}
	}()
	want := func(part string) {
		t.Helper()
		for {
			select {
			case l := <-lines:
				if strings.Contains(l, part) {
					return
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("no event names %s", part)
			}
		}
	}
	want(`"kv"`)
	time.Sleep(50 * time.Millisecond)
	s.node.Set("k", "private", 0)
	want(`"kv"`)
	s.node.SendChat("hello")
	want(`"chat"`)
}

func TestTheSessionSaysWhatIsOffered(t *testing.T) {
	s := webServer(t, func(c *Config) { c.ReadOnly = true })
	if _, body := call(t, s, "GET", "/session", "", "X-Rezoagwe-Token", "secret"); !strings.Contains(body, `"read_only":true`) {
		t.Fatal(body)
	}
	if r, _ := call(t, s, "PUT", "/kv/k", "v", "X-Rezoagwe-Token", "secret", "Origin", s.URL()); r.StatusCode != 403 {
		t.Fatalf("%d", r.StatusCode)
	}
}
