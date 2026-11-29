package ui

import (
	"image"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gioui.org/io/key"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/fakeslack"
	"github.com/some-du6e/clack/internal/imgcache"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/ui/popups"
	"github.com/some-du6e/clack/internal/ui/theme"
	"github.com/some-du6e/clack/internal/ui/theme/pixeltest"
	"github.com/some-du6e/clack/internal/workspaces"
)

// wsHandlers records the switcher's calls: add notifications and the keys
// switchTo was asked for.
type wsHandlers struct {
	mu       sync.Mutex
	adds     int
	switched []string
}

func (h *wsHandlers) wire(a *App, list []Workspace) {
	a.SetWorkspaceHandlers(
		func() []Workspace { return list },
		func() { h.mu.Lock(); h.adds++; h.mu.Unlock() },
		h.switch_,
	)
}

func (h *wsHandlers) switch_(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.switched = append(h.switched, id)
}

func (h *wsHandlers) switchedTo() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.switched...)
}

func (h *wsHandlers) addCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.adds
}

// menuRow finds the switcher row with key in rows (including submenu items).
func menuRow(rows []popups.MenuItem, key string) (popups.MenuItem, bool) {
	for _, r := range rows {
		if r.Key == key {
			return r, true
		}
		if sub, ok := menuRow(r.Sub, key); ok {
			return sub, true
		}
	}
	return popups.MenuItem{}, false
}

var twoWorkspaces = []Workspace{
	{ID: "T111/U1", Name: "Acme", Domain: "acme.slack.com"},
	{ID: "T222/U1", Name: "Hack Club", Domain: "hackclub.enterprise.slack.com"},
}

// cardEnv draws the sign-in card of a, which must have a login screen.
func cardEnv(t *testing.T, a *App, sz image.Point) *signInEnv {
	t.Helper()
	a.motionOverride = -1
	if a.login == nil {
		a.login = newLoginScreen()
	}
	s := &signInEnv{introEnv: newIntroEnv(t, a, sz)}
	stubBrowser(t, &s.opened)
	prevOS := loginOS
	loginOS = "linux"
	t.Cleanup(func() { loginOS = prevOS })
	a.login.rec = &s.strs
	s.run(time.Second)
	return s
}

// waitFor drains the UI's posted work until ok holds or the deadline passes.
func wsWait(t *testing.T, a *App, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		a.drain()
		time.Sleep(5 * time.Millisecond)
	}
	a.drain()
}

// The team menu's switcher: a "Switch workspaces" submenu holding rich Slack
// workspace rows (with icons, domains, badges, and Mod+1..9 hints) and
// "Add a workspace"; nothing without handlers or sign-in.
func TestWorkspaceMenuRows(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	a.login = nil // signed in: the menu's rows
	h := &wsHandlers{}
	h.wire(a, twoWorkspaces)
	a.SetCurrentWorkspaceID(func() string { return "T111/U1" })
	a.SetBackgroundUnread("T222/U1", core.UnreadSummary{Desktop: core.DesktopUnreads{Count: 3, HasUnreads: true}})

	rows := a.workspaceMenuRows()
	if len(rows) != 1 || rows[0].Key != "switch-workspaces" || rows[0].Label != "Switch workspaces" {
		t.Fatalf("rows = %+v, want single Switch workspaces submenu", rows)
	}
	if rows[0].BadgeCount != 3 {
		t.Errorf("Switch workspaces badge = %d, want 3", rows[0].BadgeCount)
	}
	sub := rows[0].Sub
	for _, w := range twoWorkspaces {
		r, ok := menuRow(sub, "workspace-"+w.ID)
		if !ok || r.Label != w.Name || r.Widget == nil || r.Disabled {
			t.Errorf("row for %s: %+v (found %v)", w.ID, r, ok)
		}
	}
	if _, ok := menuRow(rows, "workspaces-note"); ok {
		t.Error("unexpected verbose workspaces-note row in team menu")
	}
	add, ok := menuRow(sub, "add-workspace")
	if !ok || add.Label != "Add a workspace" || add.Do == nil || add.Widget == nil {
		t.Fatalf("Add a workspace row: %+v (found %v)", add, ok)
	}
	if sub[len(sub)-1].Key != "add-workspace" {
		t.Errorf("Add a workspace isn't last: %q", sub[len(sub)-1].Key)
	}

	// Rail switcher entries carry domain, unread counts, and shortcut hints.
	entries := a.workspaceEntriesFor("T111/U1")
	if len(entries) != 2 || !entries[0].Current || entries[0].Shortcut == "" || entries[1].Mentions != 3 || entries[1].Domain != "hackclub.enterprise.slack.com" {
		t.Fatalf("entries = %+v", entries)
	}
	a.toggleWorkspaceSwitcher(image.Rect(17, 48, 53, 84))
	if !a.workspaceSwitcherOpen() {
		t.Fatal("toggleWorkspaceSwitcher did not open the rail switcher popover")
	}
	a.toggleWorkspaceSwitcher(image.Rect(17, 48, 53, 84))
	if a.workspaceSwitcherOpen() {
		t.Fatal("second toggleWorkspaceSwitcher did not close the rail switcher popover")
	}
}

func TestWorkspaceMenuRowsWithoutHandlers(t *testing.T) {
	a := loginApp(t, nil)
	a.login = nil
	if rows := a.workspaceMenuRows(); len(rows) != 0 {
		t.Errorf("no handlers, no sign-in: rows %+v", rows)
	}
	a.opts.Login = func(slack.SignInInput) error { return nil }
	rows := a.workspaceMenuRows()
	if len(rows) != 1 || rows[0].Key != "add-workspace" {
		t.Errorf("sign-in without a list: rows %+v", rows)
	}
	a.SetWorkspaceHandlers(func() []Workspace { return twoWorkspaces }, nil, nil)
	if r, _ := menuRow(a.workspaceMenuRows(), "workspace-T111/U1"); !r.Disabled {
		t.Error("a workspace row without a switchTo handler isn't disabled")
	}
}

// Picking another workspace from the menu asks the caller for its key; the
// open one and an empty key ask for nothing.
func TestWorkspacePickAsksCaller(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	a.login = nil
	h := &wsHandlers{}
	h.wire(a, twoWorkspaces)
	a.SetCurrentWorkspaceID(func() string { return "T111/U1" })
	r, _ := menuRow(a.workspaceMenuRows(), "workspace-T222/U1")
	r.Do()
	if r, _ := menuRow(a.workspaceMenuRows(), "workspace-T111/U1"); !r.Checked {
		t.Error("the open workspace isn't checked")
	}
	a.requestSwitch("T111/U1") // the open one: nothing
	a.requestSwitch("")
	if got := h.switchedTo(); len(got) != 1 || got[0] != "T222/U1" {
		t.Errorf("switchTo asked for %v, want [T222/U1]", got)
	}
}

// The open workspace's key comes from the caller only: a Grid session's
// key is checked on its row, the plain key of the same team and user is not,
// and with no caller key nothing is checked and Back isn't offered.
func TestCurrentWorkspaceIDFromMain(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	a.login = nil
	h := &wsHandlers{}
	grid := workspaces.Key(slack.Creds{Team: "T1", EnterpriseID: "E1", UserID: "U1"})
	plain := workspaces.Key(slack.Creds{Team: "T1", UserID: "U1"})
	if grid != "E1/T1/U1" || plain != "T1/U1" {
		t.Fatalf("keys %q, %q", grid, plain)
	}
	h.wire(a, []Workspace{{ID: grid, Name: "Org"}, {ID: plain, Name: "Same team, plain"}})
	a.SetCurrentWorkspaceID(func() string { return grid })
	rows := a.workspaceMenuRows()
	if r, _ := menuRow(rows, "workspace-"+grid); !r.Checked {
		t.Error("the open Grid workspace isn't checked")
	}
	if r, _ := menuRow(rows, "workspace-"+plain); r.Checked {
		t.Error("the plain workspace of the same team and user is checked")
	}

	// no key from main: nothing checked, and adding leaves no Back
	a.SetCurrentWorkspaceID(func() string { return "" })
	if r, _ := menuRow(a.workspaceMenuRows(), "workspace-"+grid); r.Checked {
		t.Error("checked with no key from main")
	}
	a.BeginAddWorkspace()
	waitFor(t, a, "the add card", func() bool { return a.login != nil && a.login.adding })
	if a.canBackFromAdd(a.login) {
		t.Error("Back offered with no key from main")
	}
}

// Add workspace opens the sign-in card: the caller hears about it first and
// the card is up with empty fields.
func TestBeginAddWorkspaceShowsCard(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	a.login = nil
	h := &wsHandlers{}
	h.wire(a, twoWorkspaces)
	a.BeginAddWorkspace()
	waitFor(t, a, "the add card", func() bool { return a.login != nil && a.login.adding })
	if h.addCount() != 1 {
		t.Errorf("add hook ran %d times, want 1", h.addCount())
	}
}

// Back, Esc and the back button go to the workspace the card came from, once.
func TestAddWorkspaceBackAsksCallerOnce(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	h := &wsHandlers{}
	h.wire(a, twoWorkspaces)
	l := a.login
	l.adding, l.backTo, l.backName = true, "T111/U1", "Acme"
	s := cardEnv(t, a, image.Pt(1440, 900))
	l.back.Click()
	s.frame(time.Second / 60)
	a.drain()
	s.frame(time.Second / 60)
	if got := h.switchedTo(); len(got) != 1 || got[0] != "T111/U1" {
		t.Fatalf("Back asked switchTo for %v, want [T111/U1]", got)
	}
	a.backFromAddWorkspace()
	if got := h.switchedTo(); len(got) != 1 {
		t.Errorf("second Back asked again: %v", got)
	}
}

// Esc closes Advanced first; on the card itself it goes back.
func TestAddWorkspaceEscGoesBack(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	h := &wsHandlers{}
	h.wire(a, twoWorkspaces)
	l := a.login
	l.adding, l.backTo, l.backName = true, "T111/U1", "Acme"
	l.advanced = true
	s := cardEnv(t, a, image.Pt(1440, 900))
	s.key(key.NameEscape)
	s.run(time.Second)
	if got := h.switchedTo(); len(got) != 0 || l.advanced || !l.adding {
		t.Fatalf("Esc with Advanced open: switched %v, advanced %v, adding %v", got, l.advanced, l.adding)
	}
	s.key(key.NameEscape)
	s.run(time.Second)
	if got := h.switchedTo(); len(got) != 1 || got[0] != "T111/U1" {
		t.Errorf("Esc on the card: switched %v, want [T111/U1]", got)
	}
}

// Back is not offered with nothing to return to, and a busy card ignores it.
func TestAddWorkspaceBackGuards(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	h := &wsHandlers{}
	h.wire(a, twoWorkspaces)
	l := a.login
	l.adding = true // no backTo
	a.backFromAddWorkspace()
	l.backTo, l.busy = "T111/U1", true
	a.backFromAddWorkspace()
	if got := h.switchedTo(); len(got) != 0 {
		t.Errorf("guarded Back asked for %v", got)
	}
}

// End to end, on a real session: Attach opens one workspace, Add workspace
// ends it, Back reconnects it through the caller, and the caller's
// SwitchAccount attaches it. The card is gone at the end and shows
// "Opening…" in between.
func TestBackFromAddEndToEnd(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	key := workspaces.Key(fs.Creds())
	a.Attach(core.New(slack.New(fs.Creds()), store.New(cache)), cache)
	a.SetCurrentWorkspaceID(func() string {
		if a.data == nil {
			return ""
		}
		return key
	})
	var switched []string
	a.SetWorkspaceHandlers(func() []Workspace { return []Workspace{{ID: key, Name: "Acme"}} }, nil, func(id string) {
		switched = append(switched, id)
		a.SwitchWorkspace(fs.Creds()) // main loads the creds, then calls this
	})
	attaches := 0
	a.SetSwitchAccount(func(c slack.Creds) {
		a.Post(func() {
			attaches++
			a.Attach(core.New(slack.New(c), store.New(cache)), cache)
		})
	})
	a.BeginAddWorkspace()
	waitFor(t, a, "the add card", func() bool { return a.login != nil && a.login.adding })
	if a.data != nil || a.login.backTo != key {
		t.Fatalf("add: session %v, backTo %q; want no session, backTo %q", a.data != nil, a.login.backTo, key)
	}
	s := cardEnv(t, a, image.Pt(1440, 900))
	s.a.login.back.Click()
	s.frame(time.Second / 60)
	if !s.drew("Opening ") || !s.drew("Clack is signing in to that workspace.") {
		t.Errorf("Back: the card doesn't say a workspace is opening: %q", s.strs)
	}
	waitFor(t, a, "Attach to end the card", func() bool { return a.data != nil })
	if a.login != nil {
		t.Errorf("Attach left the sign-in card up")
	}
	if len(switched) != 1 || switched[0] != key || attaches != 1 {
		t.Errorf("switchTo %v, SwitchAccount attaches %d; want [%s] and 1", switched, attaches, key)
	}
	if a.login != nil || a.data == nil || a.data.core == nil {
		t.Errorf("after the switch: card %v, session %v", a.login != nil, a.data != nil)
	}
}

// When the switch fails, the card says why and stays for another choice or
// a sign-in; no session is opened.
func TestSwitchFailureReturnsToCard(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	a.login = nil
	const msg = "Clack couldn't open Acme. Try again, or sign in."
	a.SetWorkspaceHandlers(func() []Workspace { return twoWorkspaces }, nil, func(id string) {
		a.SwitchWorkspace(slack.Creds{Token: "xoxc-test", Team: "T111", UserID: "U1"})
	})
	a.SetSwitchAccount(func(c slack.Creds) { a.SwitchWorkspaceFailed(msg) })
	s := cardEnv(t, a, image.Pt(1440, 900))
	waitFor(t, a, "the choices", func() bool { return len(a.login.choices) == 2 })
	s.frame(time.Second / 60)
	a.login.choiceBtns[0].Click()
	s.frame(time.Second / 60)
	waitFor(t, a, "the failure", func() bool { return !a.login.switching })
	s.frame(time.Second / 60)
	if a.login == nil || a.data != nil || a.login.err != msg {
		t.Fatalf("after failure: card %v, session %v, err %q", a.login != nil, a.data != nil, a.login.err)
	}
	if !s.drew(msg) || !s.drew("Continue to Acme") {
		t.Errorf("the card doesn't show the failure and its choices: %q", s.strs)
	}
}

// A switch that never reports back gives up after switchTimeout.
func TestSwitchTimesOut(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	a.login = nil
	a.SetWorkspaceHandlers(func() []Workspace { return twoWorkspaces }, nil, func(string) {})
	a.SetSwitchAccount(func(slack.Creds) {}) // main's: this one never reports back
	s := cardEnv(t, a, image.Pt(1440, 900))
	a.SwitchWorkspace(slack.Creds{Token: "xoxc-test", Team: "T111"})
	waitFor(t, a, "the card to open the workspace", func() bool { return a.login != nil && a.login.switching })
	s.frame(time.Second / 60)
	a.login.switchAt = a.login.now.Add(-switchTimeout - time.Second)
	s.frame(time.Second / 60)
	if a.login.switching || a.login.err == "" {
		t.Errorf("after the timeout: switching %v, err %q", a.login.switching, a.login.err)
	}
}

// The saved workspaces are on the sign-in card after sign-out or a session
// end, one button each. Nothing is signed in by itself: a button does it.
func TestChoicesOnSignInCard(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	h := &wsHandlers{}
	h.wire(a, twoWorkspaces)
	s := cardEnv(t, a, image.Pt(1440, 900))
	if !s.drew("Continue to Acme") || !s.drew("Continue to Hack Club") {
		t.Fatalf("the card doesn't offer the saved workspaces: %q", s.strs)
	}
	s.run(3 * time.Second)
	if got := h.switchedTo(); len(got) != 0 {
		t.Fatalf("switched without a click: %v", got)
	}
	a.login.choiceBtns[1].Click()
	s.frame(time.Second / 60)
	if got := h.switchedTo(); len(got) != 1 || got[0] != "T222/U1" {
		t.Errorf("the Hack Club button asked for %v", got)
	}
	if !a.login.switching || !s.drew("Opening Hack Club") {
		t.Errorf("the card doesn't show Hack Club opening: %q", s.strs)
	}
}

// Session end: the card is rebuilt, and the saved choices come back on it.
func TestChoicesAfterSessionEnd(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	a.login = nil
	h := &wsHandlers{}
	h.wire(a, twoWorkspaces)
	a.sessionEnded()
	s := cardEnv(t, a, image.Pt(1440, 900))
	if !s.drew("Continue to Acme") {
		t.Errorf("no choices after the session ended: %q", s.strs)
	}
}

// With several saved workspaces the card still fits a small window.
func TestChoicesFitSmallWindow(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	var many []Workspace
	for i := 0; i < 5; i++ {
		many = append(many, Workspace{ID: "T" + string(rune('1'+i)) + "/U1", Name: "Workspace " + string(rune('A'+i))})
	}
	h := &wsHandlers{}
	h.wire(a, many)
	sz := image.Pt(800, 500)
	s := cardEnv(t, a, sz)
	if c := a.login.card; c.Empty() || !c.In(image.Rectangle{Max: sz}) {
		t.Errorf("%v: card %v doesn't fit with %d workspaces", sz, c, len(many))
	}
	if !s.drew("Continue to Workspace E") {
		t.Errorf("the last choice isn't drawn: %q", s.strs)
	}
}

// A failure from the menu path (no card: the session is still open) is a
// toast, and it leaves no card behind.
func TestSwitchFailureFromMenuIsToast(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	a.login = nil
	a.SwitchWorkspaceFailed("Clack couldn't open Acme.")
	waitFor(t, a, "the failure to post", func() bool { return true })
	if a.login != nil {
		t.Errorf("a menu switch failure opened the sign-in card")
	}
}

// Sign-in links from outside Clack are not used while the add card is up,
// unless the card is waiting after Open Slack sign-in.
func TestAddWorkspaceIgnoresOutsideLink(t *testing.T) {
	var mu sync.Mutex
	var signedIn []string
	a := loginApp(t, func(in slack.SignInInput) error {
		mu.Lock()
		defer mu.Unlock()
		signedIn = append(signedIn, in.Link)
		return nil
	})
	l := a.login
	l.adding = true
	a.SignInWithLink(testMagicLink)
	a.drain()
	time.Sleep(20 * time.Millisecond)
	a.drain()
	mu.Lock()
	defer mu.Unlock()
	if len(signedIn) != 0 {
		t.Errorf("an outside link signed in while adding: %v", signedIn)
	}
	if a.login != l || l.busy || l.link.Text() != "" {
		t.Errorf("card changed: login %v, busy %v, link %q", a.login == l, l.busy, l.link.Text())
	}
}

// After Open Slack sign-in (the card is waiting), the link that comes back
// from the browser is accepted on the add card.
func TestAddWorkspaceAllowsLinkAfterOpenSignIn(t *testing.T) {
	var mu sync.Mutex
	var signedIn []string
	a := loginApp(t, func(in slack.SignInInput) error {
		mu.Lock()
		defer mu.Unlock()
		signedIn = append(signedIn, in.Link)
		return nil
	})
	l := a.login
	l.adding, l.waiting = true, true
	a.SignInWithLink(testMagicLink)
	waitFor(t, a, "the link to sign in", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(signedIn) > 0
	})
	mu.Lock()
	defer mu.Unlock()
	if len(signedIn) != 1 || signedIn[0] != testMagicLink {
		t.Errorf("link after Open Slack sign-in: signed in with %v", signedIn)
	}
}

// The window coming to the front doesn't read the clipboard for a link while
// the add card is up (unless it's waiting).
func TestAddWorkspaceNoClipboardCheck(t *testing.T) {
	a := loginApp(t, nil)
	l := a.login
	l.adding = true
	a.loginWindowFocused()
	if l.clipAsk {
		t.Error("the window's focus asked for the clipboard while adding a workspace")
	}
}

// A link the user pastes on the add card still signs in.
func TestAddWorkspacePasteStillSignsIn(t *testing.T) {
	var mu sync.Mutex
	var signedIn []string
	a := loginApp(t, func(in slack.SignInInput) error {
		mu.Lock()
		defer mu.Unlock()
		signedIn = append(signedIn, in.Link)
		return nil
	})
	a.login.adding = true
	a.startLogin(slack.SignInInput{Link: testMagicLink})
	waitFor(t, a, "the pasted link to sign in", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(signedIn) > 0
	})
	mu.Lock()
	defer mu.Unlock()
	if len(signedIn) != 1 || signedIn[0] != testMagicLink {
		t.Errorf("the pasted link: signed in with %v", signedIn)
	}
}

// While a switch is opening, the card takes no sign-in.
func TestSwitchingCardRefusesSignIn(t *testing.T) {
	var mu sync.Mutex
	n := 0
	a := loginApp(t, func(slack.SignInInput) error {
		mu.Lock()
		defer mu.Unlock()
		n++
		return nil
	})
	a.login.switching = true
	a.startLogin(slack.SignInInput{Link: testMagicLink})
	a.drain()
	mu.Lock()
	defer mu.Unlock()
	if n != 0 {
		t.Errorf("sign-in ran while a workspace was opening")
	}
}

// SwitchWorkspace with empty credentials shows the sign-in card, as
// switchAccount does; with credentials it reaches SwitchAccount.
func TestSwitchWorkspaceCallsSwitchAccount(t *testing.T) {
	a := loginApp(t, nil)
	a.login = nil
	var mu sync.Mutex
	var got []slack.Creds
	a.opts.SwitchAccount = func(c slack.Creds) { mu.Lock(); got = append(got, c); mu.Unlock() }
	a.SwitchWorkspace(slack.Creds{Token: "xoxc-test", Team: "T222"})
	waitFor(t, a, "SwitchAccount", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) > 0
	})
	mu.Lock()
	if len(got) != 1 || got[0].Team != "T222" {
		t.Errorf("SwitchAccount got %+v", got)
	}
	mu.Unlock()
	a.SwitchWorkspace(slack.Creds{})
	waitFor(t, a, "the sign-in card", func() bool { return a.login != nil })
}

// fakeWorkspaceApp is a fresh app on a fake Slack workspace, with its cache
// and no session open.
func fakeWorkspaceApp(t *testing.T) (*fakeslack.Server, string, *App) {
	t.Helper()
	fs, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	home := t.TempDir()
	cache := filepath.Join(home, "cache")
	images := imgcache.New(fs.Fetch, "", nil)
	a := New(Options{ConfigDir: home, NoRealtime: true}, images)
	t.Cleanup(func() {
		if a.data != nil {
			<-a.data.stop()
			a.data = nil
		}
	})
	sh := theme.NewShaper()
	a.th.SetShapers(sh, sh)
	a.SetLogin(func(slack.SignInInput) error { return nil })
	a.intro = nil
	return fs, cache, a
}

// A switch that fails and restores the previous session: the failure stays as
// a toast after the restoring Attach clears the card.
func TestSwitchFailureSurvivesRestore(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	const msg = "Couldn't open Acme. Still signed in to Hack Club."
	a.SetWorkspaceHandlers(func() []Workspace { return twoWorkspaces }, nil, func(string) {})
	a.SetSwitchAccount(func(slack.Creds) {
		a.Post(func() {
			a.SwitchWorkspaceFailed(msg)
			a.Attach(core.New(slack.New(fs.Creds()), store.New(cache)), cache) // the previous session comes back
		})
	})
	a.login = nil
	a.SwitchWorkspace(slack.Creds{Token: "xoxc-test", Team: "T111"})
	wsWait(t, a, "the restored session and its toast", func() bool { return a.data != nil && a.toast.text == msg })
	if a.login != nil {
		t.Error("the restored session left the card up")
	}
	if a.toast.text != msg {
		t.Errorf("toast %q, want the failure after the restore", a.toast.text)
	}
}

// A menu switch that fails before the session ends shows its message as a
// toast, and leaves no card.
func TestSwitchFailureToastText(t *testing.T) {
	a := loginApp(t, func(slack.SignInInput) error { return nil })
	a.login = nil
	const msg = "Couldn't open Acme. Still signed in to Hack Club."
	a.SwitchWorkspaceFailed(msg)
	wsWait(t, a, "the toast", func() bool { return a.toast.text == msg })
	if a.login != nil {
		t.Error("a menu switch failure opened the card")
	}
}

// TestWorkspaceSwitcherShots renders the Slack IA4 rail workspace switcher
// popover and the team menu with Switch workspaces when WS_SHOTS_DIR is set.
func TestWorkspaceSwitcherShots(t *testing.T) {
	dir := os.Getenv("WS_SHOTS_DIR")
	if dir == "" {
		t.Skip("WS_SHOTS_DIR is unset")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	fs, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	e := startEnv(t, fs, t.TempDir())
	if e.gpu == nil {
		w, err := pixeltest.NewWindow(e.size.X, e.size.Y)
		if err != nil {
			t.Skipf("no GPU renderer: %v", err)
		}
		e.gpu = w
	}
	e.waitReady()
	wsList := []Workspace{
		{ID: "E01ACME/T01ACME/U01", Name: "Acme Corp", Domain: "acme.enterprise.slack.com"},
		{ID: "T02LABS/U02", Name: "Northstar Labs", Domain: "northstar.slack.com"},
		{ID: "T03STUDIO/U03", Name: "Studio Collective", Domain: "studio.slack.com"},
	}
	e.a.opts.Login = func(slack.SignInInput) error { return nil }
	e.a.SetCurrentWorkspaceID(func() string { return wsList[0].ID })
	e.a.SetWorkspaceHandlers(func() []Workspace { return wsList }, func() {}, func(string) {})
	e.a.SetBackgroundUnread(wsList[1].ID, core.UnreadSummary{Desktop: core.DesktopUnreads{Count: 3, HasUnreads: true}})
	e.a.SetBackgroundUnread(wsList[2].ID, core.UnreadSummary{Desktop: core.DesktopUnreads{HasUnreads: true}})
	e.a.drain()
	e.settle(300 * time.Millisecond)

	grab := func(name string) {
		e.frame()
		e.frame()
		img := image.NewRGBA(image.Rectangle{Max: e.size})
		if err := e.gpu.Screenshot(img); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := png.Encode(f, img); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Rail workspace switcher popover (light)
	e.a.openWorkspaceSwitcher(e.a.ws.railRect)
	grab("workspace-switcher-rail-light.png")
	e.a.closeWorkspaceSwitcher()

	// 2. Team menu with Switch workspaces submenu (light)
	e.a.openTeamMenu(image.Pt(58, 91))
	grab("workspace-team-menu-light.png")
	e.a.dismissTop()

	// 3. Rail workspace switcher popover (dark)
	e.setDark(true)
	e.a.openWorkspaceSwitcher(e.a.ws.railRect)
	grab("workspace-switcher-rail-dark.png")
	e.a.closeWorkspaceSwitcher()
	e.setDark(false)
}
