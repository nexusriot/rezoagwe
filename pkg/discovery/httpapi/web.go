package httpapi

import (
	"embed"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
)

// The web page is a client of this gateway like any other: it sends the token,
// which its user types in, with every request. There is no cookie, so another
// site has nothing to ride on, and what the page is made of holds nothing secret,
// so it is served to anybody.

//go:embed ui
var uiFiles embed.FS

// ErrWebNeedsToken refuses a web page that anybody could use.
var ErrWebNeedsToken = errors.New("the web page needs a token (-http-token-file, or $REZOAGWE_HTTP_TOKEN)")

const uiPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// web serves the files of the page and lets everything else through.
func (s *Server) web(api http.Handler) http.Handler {
	files, err := fs.Sub(uiFiles, "ui")
	if err != nil {
		panic(err) // it is part of the program
	}
	static := http.StripPrefix("/ui/", http.FileServerFS(files))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			api.ServeHTTP(w, r)
			return
		}
		switch path := r.URL.Path; {
		case path == "/":
			http.Redirect(w, r, "/ui/", http.StatusFound)
		case strings.HasPrefix(path, "/ui/"):
			h := w.Header()
			h.Set("Content-Security-Policy", uiPolicy)
			h.Set("X-Frame-Options", "DENY")
			h.Set("Referrer-Policy", "no-referrer")
			h.Set("Cache-Control", "no-cache")
			static.ServeHTTP(w, r)
		default:
			api.ServeHTTP(w, r)
		}
	})
}

// ownPage reports whether a browser's request comes from the page served here.
func (s *Server) ownPage(r *http.Request) bool {
	if !s.cfg.Web {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return false
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
}

// handleSession says what the page can offer.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"read_only": s.cfg.ReadOnly, "version": s.node.Version(), "status": s.node.Status(),
	})
}

// eventPause keeps a busy store from sending an event for every write.
const eventPause = 300 * time.Millisecond

// handleEvents streams which parts of the node changed, without what is in them:
// the reader fetches what it shows.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	follower := s.node.Follow()
	defer follower.Close()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	// Everything counts as changed: the reader may have missed something before.
	if !writeEvent(w, "change", []node.Change{node.ChangeKV, node.ChangePeers, node.ChangeChat, node.ChangeActivity}) {
		return
	}
	flusher.Flush()
	ping := time.NewTicker(watchPing)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
		case <-follower.C:
			if what := follower.Take(); len(what) > 0 && !writeEvent(w, "change", what) {
				return
			}
			flusher.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(eventPause):
			}
			continue
		}
		flusher.Flush()
	}
}
