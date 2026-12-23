package controller

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"github.com/nexusriot/rezoagwe/pkg/discovery/node"
	pb "github.com/nexusriot/rezoagwe/pkg/proto"
	"github.com/nexusriot/rezoagwe/pkg/transport"
)

// newRunningController builds a controller whose real tview app runs against a
// simulation screen, so handlers that call QueueUpdateDraw have a live event
// loop to drain. The node engine sits on an in-memory network and is never
// started, so nothing reaches a socket.
func newRunningController(t *testing.T) *Controller {
	t.Helper()
	net := transport.NewMemNet(1)
	c, err := NewController(node.Config{
		NodeAddr:  "10.0.0.1:3137",
		Nick:      "self",
		Transport: net.Node("10.0.0.1:3137"),
	}, "test")
	if err != nil {
		t.Fatalf("new controller: %v", err)
	}
	c.view.App.SetScreen(tcell.NewSimulationScreen(""))
	c.setInput() // the key bindings, as Start installs them
	go func() { _ = c.view.App.Run() }()
	// refreshLoop is what key handlers signal to repaint; Start runs it too.
	go c.refreshLoop()
	t.Cleanup(func() {
		close(c.done)
		c.view.App.Stop()
	})
	// Let the event loop start draining the update queue before we enqueue.
	time.Sleep(100 * time.Millisecond)
	return c
}

// runHandler runs a refresh helper off the test goroutine with a watchdog, so a
// stalled event loop fails fast instead of hanging. These helpers queue their
// own widget updates, so they are safe to call from anywhere.
func runHandler(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler timed out — event loop not draining updates")
	}
}

// onUI runs fn on the tview event loop. Anything that touches a widget
// directly — opening a modal, reading a list row — has to go through here: in
// the running program those paths are key handlers, which the event loop
// already owns.
func onUI(t *testing.T, c *Controller, fn func()) {
	t.Helper()
	runHandler(t, func() { c.view.App.QueueUpdateDraw(fn) })
}

func TestKeyListRendersStore(t *testing.T) {
	c := newRunningController(t)
	c.node.Set("alpha", "one", 0)
	c.node.Set("beta", "two", time.Minute)

	runHandler(t, c.fillStore)

	var count int
	var main, secondary string
	onUI(t, c, func() {
		count = c.view.List.GetItemCount()
		if count > 1 {
			main, secondary = c.view.List.GetItemText(1)
		}
	})

	if count != 2 {
		t.Fatalf("list has %d items, want 2", count)
	}
	if !strings.HasPrefix(main, "beta") {
		t.Fatalf("second row = %q, want beta", main)
	}
	// A key with a TTL is marked, and its remaining lifetime shown.
	if !strings.Contains(main, ttlMarker) {
		t.Fatalf("row %q is missing the expiry marker", main)
	}
	if !strings.Contains(secondary, "expires in") {
		t.Fatalf("row detail = %q, want a remaining lifetime", secondary)
	}
}

// The marker must not become part of the key when the row is acted on.
func TestSelectedKeyStripsExpiryMarker(t *testing.T) {
	c := newRunningController(t)
	c.node.Set("beta", "two", time.Minute)
	runHandler(t, c.fillStore)

	var got string
	onUI(t, c, func() { got = c.currentSelectedKey() })
	if got != "beta" {
		t.Fatalf("selected key = %q, want beta", got)
	}
}

// eventually polls cond on the event loop until it holds or 2 s pass.
func eventually(t *testing.T, c *Controller, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		var ok bool
		onUI(t, c, func() { ok = cond() })
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// pressKeys delivers keystrokes the way a terminal does: through the event
// loop, where key handlers run. A handler that blocks on the loop deadlocks
// here exactly as it would in the real program.
func pressKeys(t *testing.T, c *Controller, evs ...*tcell.EventKey) {
	t.Helper()
	for _, ev := range evs {
		c.view.App.QueueEvent(ev)
	}
	// A frozen loop never runs this, so the watchdog in onUI catches it.
	onUI(t, c, func() {})
}

func runeKey(r rune) *tcell.EventKey { return tcell.NewEventKey(tcell.KeyRune, r, tcell.ModNone) }

func TestFilterNarrowsTheList(t *testing.T) {
	c := newRunningController(t)
	c.node.Set("alpha", "one", 0)
	c.node.Set("beta", "two", 0)

	runHandler(t, func() { c.setFilter("alph") })
	eventually(t, c, "filter by key", func() bool { return c.view.List.GetItemCount() == 1 })

	runHandler(t, func() { c.setFilter("two") }) // filters on values too
	eventually(t, c, "filter by value", func() bool {
		main, _ := c.view.List.GetItemText(0)
		return c.view.List.GetItemCount() == 1 && strings.HasPrefix(main, "beta")
	})
}

// Typing into the filter used to freeze the TUI on the first character: the
// changed-func ran on the event loop and waited on that same loop to repaint.
func TestTypingInTheFilterDoesNotFreezeTheUI(t *testing.T) {
	c := newRunningController(t)
	c.node.Set("alpha", "one", 0)
	c.node.Set("beta", "two", 0)
	runHandler(t, c.fillStore)

	onUI(t, c, func() { c.view.App.SetFocus(c.view.Filter) })
	pressKeys(t, c, runeKey('b'), runeKey('e'))
	eventually(t, c, "typed filter to apply", func() bool { return c.view.List.GetItemCount() == 1 })

	// Esc clears the field, which fires the same changed-func.
	pressKeys(t, c, tcell.NewEventKey(tcell.KeyEsc, 0, tcell.ModNone))
	eventually(t, c, "cleared filter to apply", func() bool { return c.view.List.GetItemCount() == 2 })
}

// 'a' on the key list toggled the feed by repainting from inside the handler.
func TestActivityHotkeyDoesNotFreezeTheUI(t *testing.T) {
	c := newRunningController(t)
	onUI(t, c, func() { c.view.App.SetFocus(c.view.List) })
	// Polled, not asserted: tview takes key events and queued updates from two
	// channels, so the barrier in pressKeys can run before the key does.
	pressKeys(t, c, runeKey('a'))
	eventually(t, c, "'a' to switch to the activity feed", c.activityShown)
	eventually(t, c, "activity feed to paint", func() bool {
		return strings.Contains(c.view.Feed.GetText(true), "nothing replicated yet")
	})
	pressKeys(t, c, runeKey('a'))
	eventually(t, c, "second 'a' to switch back to chat", func() bool { return !c.activityShown() })
}

func TestFeedRendersChatAndTogglesToActivity(t *testing.T) {
	c := newRunningController(t)
	c.node.Model.AppendChat(pb.ChatEntry{
		TS: time.Now().Unix(), Sender: "10.0.0.2:3137", Nick: "bob", Text: "hello",
	})

	runHandler(t, c.fillFeed)
	var body string
	onUI(t, c, func() { body = c.view.Feed.GetText(true) })
	if !strings.Contains(body, "bob") || !strings.Contains(body, "hello") {
		t.Fatalf("chat pane = %q", body)
	}

	runHandler(t, func() { c.toggleFeed() })
	if !c.activityShown() {
		t.Fatal("toggle did not switch to the activity feed")
	}
	eventually(t, c, "activity view", func() bool {
		body = c.view.Feed.GetText(true)
		return !strings.Contains(body, "hello")
	})
}

// Own messages, emotes and system lines must be distinguishable.
func TestRenderChatVariants(t *testing.T) {
	c := newRunningController(t)
	now := time.Now().Unix()

	own := c.renderChat(pb.ChatEntry{TS: now, Sender: c.node.Addr(), Text: "mine"})
	if !strings.Contains(own, "you") {
		t.Fatalf("own message = %q, want a 'you' tag", own)
	}
	system := c.renderChat(pb.ChatEntry{TS: now, Text: "bob joined", Kind: pb.ChatSystem})
	if !strings.Contains(system, "»") {
		t.Fatalf("system line = %q", system)
	}
	action := c.renderChat(pb.ChatEntry{
		TS: now, Sender: "10.0.0.2:3137", Nick: "bob", Text: "waves", Kind: pb.ChatAction,
	})
	if !strings.Contains(action, "*") || !strings.Contains(action, "waves") {
		t.Fatalf("action line = %q", action)
	}
	dm := c.renderChat(pb.ChatEntry{
		TS: now, Sender: "10.0.0.2:3137", Nick: "bob", Text: "psst", Kind: pb.ChatDirect,
	})
	if !strings.Contains(dm, "dm") {
		t.Fatalf("direct message line = %q", dm)
	}
}

// Colour tags in a message must not be interpreted as markup.
func TestChatMarkupIsEscaped(t *testing.T) {
	c := newRunningController(t)
	line := c.renderChat(pb.ChatEntry{
		TS: time.Now().Unix(), Sender: "10.0.0.2:3137", Text: "[red]not a colour[-]",
	})
	if !strings.Contains(line, "[red[") {
		t.Fatalf("message markup was not escaped: %q", line)
	}
}

func TestHistoryModalListsVersions(t *testing.T) {
	c := newRunningController(t)
	c.node.Set("k", "v1", 0)
	c.node.Set("k", "v2", 0)
	runHandler(t, c.fillStore)

	var open bool
	onUI(t, c, func() {
		c.history()
		open = c.view.Pages.HasPage("modal")
		c.closeModal()
	})
	if !open {
		t.Fatal("history modal did not open")
	}
}

func TestMetricsModalOpens(t *testing.T) {
	c := newRunningController(t)
	c.node.Set("k", "v", 0)

	var open bool
	onUI(t, c, func() {
		c.metrics()
		open = c.view.Pages.HasPage("modal")
		c.closeModal()
	})
	if !open {
		t.Fatal("metrics modal did not open")
	}
}

func TestHelpModalOpens(t *testing.T) {
	c := newRunningController(t)
	var open bool
	onUI(t, c, func() {
		c.help()
		open = c.view.Pages.HasPage("modal")
		c.closeModal()
	})
	if !open {
		t.Fatal("help modal did not open")
	}
}

// A guarded save against a stale version must be refused and reported, not
// applied silently.
func TestGuardedWriteRefusedOnStaleVersion(t *testing.T) {
	c := newRunningController(t)
	c.node.Set("k", "current", 0)
	stale := pb.Version{Counter: 1, Node: "someone-else"}

	runHandler(t, func() { c.store("k", "overwrite", 0, true, &stale) })

	if v, _ := c.node.Get("k"); v != "current" {
		t.Fatalf("value = %q, want the guarded write to be refused", v)
	}
	var reported bool
	for _, e := range c.node.Chat() {
		if strings.Contains(e.Text, "refused") {
			reported = true
		}
	}
	if !reported {
		t.Fatalf("refusal not reported in the feed: %+v", c.node.Chat())
	}
}

func TestStatusBarShowsPeersAndKeys(t *testing.T) {
	c := newRunningController(t)
	c.node.Set("k", "v", 0)
	c.node.Model.AddPeer("10.0.0.2:3137")

	runHandler(t, c.refreshStatus)
	var status string
	onUI(t, c, func() { status = c.view.Status.GetText(true) })

	if !strings.Contains(status, "CONNECTED") {
		t.Fatalf("status = %q, want CONNECTED with a peer known", status)
	}
	if !strings.Contains(status, "keys:1") {
		t.Fatalf("status = %q, want the key count", status)
	}
}

// A key is arbitrary UTF-8, and the list draws one line per row. The value has
// always been escaped here; the key was the one field that was not, so a key
// holding a newline read as two keys — the same trap the store's own
// documentation warns about for key listings.
func TestKeyListEscapesControlCharactersInAKey(t *testing.T) {
	c := newRunningController(t)
	c.node.Set("line1\nline2\ttabbed", "two-line key", 0)

	runHandler(t, c.fillStore)

	var main string
	onUI(t, c, func() { main, _ = c.view.List.GetItemText(0) })

	if strings.ContainsAny(main, "\n\t") {
		t.Fatalf("row label %q still carries a control character", main)
	}
	if !strings.Contains(main, "⏎") {
		t.Fatalf("row label %q does not show the newline", main)
	}
}

// And acting on that row has to reach the real key, not the drawn one.
func TestSelectedKeyIsTheRealKeyNotTheLabel(t *testing.T) {
	c := newRunningController(t)
	const key = "line1\nline2"
	c.node.Set(key, "v", 0)

	runHandler(t, c.fillStore)

	var got string
	onUI(t, c, func() { got = c.currentSelectedKey() })
	if got != key {
		t.Fatalf("selected key = %q, want %q — edit/delete would act on the wrong key", got, key)
	}
}

// A key may legally end in the string used to mark an expiry. Reading the key
// back out of the label trimmed that marker off and resolved to a key that
// does not exist.
func TestSelectedKeyIsNotConfusedByAKeyEndingInTheExpiryMarker(t *testing.T) {
	c := newRunningController(t)
	const key = "report" + ttlMarker
	c.node.Set(key, "v", 0)

	runHandler(t, c.fillStore)

	var got string
	onUI(t, c, func() { got = c.currentSelectedKey() })
	if got != key {
		t.Fatalf("selected key = %q, want %q", got, key)
	}
}

// Slicing a UTF-8 string by byte cuts a multi-byte rune in half, and tcell
// draws the broken tail as a replacement glyph: a long unicode value came out
// mangled rather than merely shortened.
func TestLongUnicodeIsTruncatedOnARuneBoundary(t *testing.T) {
	long := strings.Repeat("日", 200)

	for name, got := range map[string]string{
		"previewValue": previewValue(long),
		"truncate":     truncate(long, 28),
		"displayKey":   displayKey(long),
	} {
		if strings.ContainsRune(got, '�') {
			t.Errorf("%s produced a replacement glyph: %q", name, got)
		}
		if !utf8.ValidString(got) {
			t.Errorf("%s produced invalid UTF-8: %q", name, got)
		}
	}
}

// A nickname, key or value is someone else's text. tview reads "[red]" as a
// colour tag, so drawn raw it vanished and recoloured whatever followed.
func TestForeignTextIsNotReadAsMarkup(t *testing.T) {
	c := newRunningController(t)
	c.node.Set("[red]key", "[blue]value", 0)
	runHandler(t, c.fillStore)
	var main, secondary string
	onUI(t, c, func() { main, secondary = c.view.List.GetItemText(0) })
	if main != tview.Escape("[red]key") || secondary != tview.Escape("[blue]value") {
		t.Fatalf("row drawn as %q / %q", main, secondary)
	}

	c.node.Model.AppendChat(pb.ChatEntry{TS: 1, Sender: "10.0.0.2:3137", Nick: "[red]bob", Text: "hi"})
	runHandler(t, c.fillFeed)
	var body string
	onUI(t, c, func() { body = c.view.Feed.GetText(true) })
	if !strings.Contains(body, "[red]bob") {
		t.Fatalf("nickname was read as markup: %q", body)
	}

	report := renderConsistency(node.ConsistencyReport{Peers: []node.PeerConsistency{{
		Reachable: true, Nick: "[red]eve", Addr: "10.0.0.3:3137",
		Differences: []node.KeyDifference{{Key: "[blue]k"}},
	}}})
	for _, want := range []string{"[red]eve", "[blue]k"} {
		if !strings.Contains(report, tview.Escape(want)) {
			t.Errorf("consistency report does not escape %q", want)
		}
	}
}
