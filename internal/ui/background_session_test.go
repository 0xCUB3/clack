package ui

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/workspaces"
)

// bgRecorder collects the detach handler's calls and the lifecycle events.
type bgRecorder struct {
	calls  []string
	events []BackgroundEvent
	err    error
}

func (r *bgRecorder) install(a *App) {
	a.SetDetachHandler(func(key string, c *core.App) error {
		r.calls = append(r.calls, key)
		return r.err
	})
	a.SetBackgroundEvents(func(e BackgroundEvent) { r.events = append(r.events, e) })
}

// A detach hands the running core to the caller: same core, not released,
// still answering, and the old session's UI callbacks no longer apply.
func TestDetachForegroundKeepsCoreRunning(t *testing.T) {
	a, old, _ := themeOldSession(t)
	c := a.Core()
	t.Cleanup(func() { _ = c.Close() })
	var r bgRecorder
	r.install(a)
	key := WorkspaceKey(c)

	got, err := a.DetachForeground(key)
	if err != nil {
		t.Fatalf("DetachForeground: %v", err)
	}
	if got != c {
		t.Errorf("detach returned a different core than the session's")
	}
	if !reflect.DeepEqual(r.calls, []string{key}) {
		t.Errorf("detach handler calls %v, want [%s]", r.calls, key)
	}
	if c.Released() {
		t.Error("detach released the core")
	}
	if n := len(c.Snapshot().Convs); n == 0 {
		t.Error("the detached core no longer answers with its conversations")
	}
	if a.data != nil {
		t.Error("the window still holds a session after detach")
	}
	ran := false
	old.post(a, func() { ran = true })
	a.drain()
	if ran {
		t.Error("a callback of the detached session ran on the window")
	}
	if want := []BackgroundEvent{{Kind: BackgroundDetached, Key: key}}; !reflect.DeepEqual(r.events, want) {
		t.Errorf("lifecycle events %+v, want %+v", r.events, want)
	}
}

// Without a handler the caller hasn't decided: detach refuses and the session
// stays.
func TestDetachForegroundRefusesWithoutHandler(t *testing.T) {
	a, old, _ := themeOldSession(t)
	_, err := a.DetachForeground(WorkspaceKey(a.Core()))
	if !errors.Is(err, errNoDetachHandler) {
		t.Fatalf("err %v, want errNoDetachHandler", err)
	}
	if a.data != old || !old.live(a) {
		t.Error("the refused detach changed the open session")
	}
}

// The handler's refusal keeps the workspace exactly as it was.
func TestDetachForegroundHandlerRefusalKeepsSession(t *testing.T) {
	a, old, _ := themeOldSession(t)
	var r bgRecorder
	r.err = errors.New("keep it open")
	r.install(a)
	_, err := a.DetachForeground(WorkspaceKey(a.Core()))
	if !errors.Is(err, r.err) {
		t.Fatalf("err %v, want the handler's refusal", err)
	}
	if a.data != old || !old.live(a) {
		t.Error("a refused detach changed the open session")
	}
	if len(r.events) != 0 {
		t.Errorf("a refused detach emitted %+v", r.events)
	}
}

// A workspace still booting keeps its Boot: detach refuses.
func TestDetachForegroundRefusesWhileBooting(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	a.Attach(core.New(slack.New(fs.Creds()), store.New(cache)), cache) // not started: Boot hasn't run
	c := a.Core()
	t.Cleanup(func() { _ = c.Close() })
	var r bgRecorder
	r.install(a)
	_, err := a.DetachForeground(WorkspaceKey(c))
	if !errors.Is(err, errDetachBooting) {
		t.Fatalf("err %v, want errDetachBooting", err)
	}
	if a.data == nil || len(r.calls) != 0 {
		t.Errorf("a booting detach reached the handler or dropped the session (calls %v)", r.calls)
	}
}

// The key must name the open workspace.
func TestDetachForegroundKeyMustBeOpen(t *testing.T) {
	a, _, _ := themeOldSession(t)
	var r bgRecorder
	r.install(a)
	if _, err := a.DetachForeground("T999:U999"); !errors.Is(err, errNotForeground) {
		t.Fatalf("err %v, want errNotForeground", err)
	}
	if len(r.calls) != 0 || a.data == nil {
		t.Error("a wrong key reached the handler or closed the session")
	}
}

// Background registry: keys are the core's WorkspaceKey, unique, never the
// open workspace's, and a detach hands the core back.
func TestBackgroundRegistry(t *testing.T) {
	a, _, _ := themeOldSession(t)
	var r bgRecorder
	r.install(a)

	fsBg := themeNewWorkspace(t)
	bgCreds := fsBg.Creds() // a different workspace and viewer than the open one
	bgCreds.Team, bgCreds.UserID = "T-BG", "U-BG"
	bg := core.New(slack.New(bgCreds), store.New(t.TempDir()))
	t.Cleanup(func() { _ = bg.Close() })
	key := WorkspaceKey(bg)

	if err := a.AttachBackground("wrong", bg); !errors.Is(err, errBgKeyMismatch) {
		t.Errorf("wrong key: %v, want errBgKeyMismatch", err)
	}
	if err := a.AttachBackground(WorkspaceKey(a.Core()), a.Core()); !errors.Is(err, errBgIsForeground) {
		t.Errorf("the open workspace as background: %v, want errBgIsForeground", err)
	}
	if err := a.AttachBackground(key, bg); err != nil {
		t.Fatalf("AttachBackground: %v", err)
	}
	if err := a.AttachBackground(key, bg); !errors.Is(err, errBgDuplicate) {
		t.Errorf("duplicate: %v, want errBgDuplicate", err)
	}
	if got := a.BackgroundKeys(); !reflect.DeepEqual(got, []string{key}) {
		t.Errorf("BackgroundKeys %v, want [%s]", got, key)
	}
	got, err := a.DetachBackground(key)
	if err != nil || got != bg {
		t.Fatalf("DetachBackground: %v (same core %v)", err, got == bg)
	}
	if _, err := a.DetachBackground(key); !errors.Is(err, errNoBackgroundKey) {
		t.Errorf("second detach: %v, want errNoBackgroundKey", err)
	}
	if bg.Released() {
		t.Error("detaching the background workspace released its core")
	}
	want := []BackgroundEvent{{Kind: BackgroundAttached, Key: key}, {Kind: BackgroundDetached, Key: key}}
	if !reflect.DeepEqual(r.events, want) {
		t.Errorf("lifecycle events %+v, want %+v", r.events, want)
	}
}

// A detached workspace can be reattached as a background one under the same
// key, so a Park then a Promote round-trip keeps the same identity.
func TestDetachedWorkspaceReattachesUnderSameKey(t *testing.T) {
	a, _, _ := themeOldSession(t)
	c := a.Core()
	t.Cleanup(func() { _ = c.Close() })
	a.SetDetachHandler(func(string, *core.App) error { return nil })
	key := WorkspaceKey(c)

	if _, err := a.DetachForeground(key); err != nil {
		t.Fatalf("DetachForeground: %v", err)
	}
	if err := a.AttachBackground(key, c); err != nil {
		t.Fatalf("AttachBackground after detach: %v", err)
	}
	if got, err := a.DetachBackground(key); err != nil || got != c {
		t.Errorf("reattached workspace: %v", err)
	}
}

// The key is workspaces.Key exactly: TEAM/USER, or ENTERPRISE/TEAM/USER on a
// Grid org. The same user in two teams, or in one team under two orgs, is two
// workspaces.
func TestWorkspaceKeyMatchesWorkspacesKey(t *testing.T) {
	cases := []struct {
		name  string
		creds slack.Creds
		want  string
	}{
		{"plain", slack.Creds{Team: "T1", UserID: "U1"}, "T1/U1"},
		{"grid", slack.Creds{EnterpriseID: "E1", Team: "T1", UserID: "U1"}, "E1/T1/U1"},
		{"same user, other team", slack.Creds{Team: "T2", UserID: "U1"}, "T2/U1"},
		{"same team and user, other org", slack.Creds{EnterpriseID: "E2", Team: "T1", UserID: "U1"}, "E2/T1/U1"},
	}
	for _, tc := range cases {
		c := core.New(slack.New(tc.creds), store.New(t.TempDir()))
		t.Cleanup(func() { _ = c.Close() })
		if got := WorkspaceKey(c); got != tc.want {
			t.Errorf("%s: key %q, want %q", tc.name, got, tc.want)
		}
		if got := WorkspaceKey(c); got != workspaces.Key(tc.creds) {
			t.Errorf("%s: key %q differs from workspaces.Key %q", tc.name, got, workspaces.Key(tc.creds))
		}
	}
}

// Those four workspaces are distinct to the registry, so none is refused.
func TestBackgroundRegistryKeepsGridAndDuplicateUsersApart(t *testing.T) {
	a, _, _ := themeOldSession(t)
	creds := []slack.Creds{
		{Team: "T1", UserID: "U1"},
		{EnterpriseID: "E1", Team: "T1", UserID: "U1"},
		{Team: "T2", UserID: "U1"},
	}
	var keys []string
	for _, cr := range creds {
		c := core.New(slack.New(cr), store.New(t.TempDir()))
		t.Cleanup(func() { _ = c.Close() })
		k := WorkspaceKey(c)
		if err := a.AttachBackground(k, c); err != nil {
			t.Fatalf("AttachBackground(%s): %v", k, err)
		}
		keys = append(keys, k)
	}
	if got := a.BackgroundKeys(); len(got) != 3 || !reflect.DeepEqual(got, []string{"E1/T1/U1", "T1/U1", "T2/U1"}) {
		t.Errorf("BackgroundKeys %v, want the three distinct keys (attached %v)", got, keys)
	}
}

// A workspace still starting refuses detach, and a refusal changes nothing.
func TestDetachForegroundRefusesWhileTautStarts(t *testing.T) {
	a, old, _ := themeOldSession(t)
	var r bgRecorder
	r.install(a)
	old.tautStarting = true
	_, err := a.DetachForeground(WorkspaceKey(a.Core()))
	old.tautStarting = false
	if !errors.Is(err, errDetachBooting) {
		t.Fatalf("err %v, want errDetachBooting while Taut starts", err)
	}
	if a.data != old || len(r.calls) != 0 {
		t.Error("a refused detach reached the handler or closed the session")
	}
}

// Detach leaves no UI global or Taut runtime pointing at the old core, and the
// route goes as on a switch.
func TestDetachForegroundClearsGlobalsAndRoute(t *testing.T) {
	a, old, _ := themeOldSession(t)
	c := a.Core()
	t.Cleanup(func() { _ = c.Close() })
	var r bgRecorder
	r.install(a)
	a.router.Push(Route("c/" + wsOldChannel))

	memberReadOwner.mu.Lock()
	owned := memberReadOwner.c == c
	memberReadOwner.mu.Unlock()
	if !owned {
		t.Fatal("the window's member reads don't name the session's core; the check proves nothing")
	}

	if _, err := a.DetachForeground(WorkspaceKey(c)); err != nil {
		t.Fatalf("DetachForeground: %v", err)
	}
	memberReadOwner.mu.Lock()
	stillOwned := memberReadOwner.c == c
	memberReadOwner.mu.Unlock()
	if stillOwned {
		t.Error("the member-read hook still points at the detached core")
	}
	if tautOwner.Load() != nil {
		t.Error("the Taut bridge still belongs to the detached session")
	}
	if old.taut != nil || old.slick != nil {
		t.Error("the detached session still holds its Taut or Slick runtime")
	}
	deadline := time.Now().Add(10 * time.Second)
	for tautClosing.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the detached Taut runtime never finished closing (count %d)", tautClosing.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cur := a.router.Current(); cur != "" {
		t.Errorf("route after detach is %q; the detached workspace's route must go", cur)
	}
	if c.Released() {
		t.Error("detach released the core")
	}
}

// After a detach the window shows the opening state (the switch card), not the
// sign-in card, so the next session attaches over it as a switch does.
func TestDetachForegroundShowsOpeningState(t *testing.T) {
	a, _, _ := themeOldSession(t)
	var r bgRecorder
	r.install(a)
	if _, err := a.DetachForeground(WorkspaceKey(a.Core())); err != nil {
		t.Fatalf("DetachForeground: %v", err)
	}
	if a.login == nil || !a.login.switching {
		t.Errorf("after detach the card is %+v, want the switching (opening) state", a.login)
	}
}

// The detached core's open-files saver is cleared: its later changes don't
// write the window's prefs. Before the detach the saver does write them.
func TestDetachForegroundStopsOpenFilesSaver(t *testing.T) {
	a, _, _ := themeOldSession(t)
	c := a.Core()
	t.Cleanup(func() { _ = c.Close() })
	var r bgRecorder
	r.install(a)
	team := c.C.Creds.Team

	c.AddOpenFile("F0OPENBEFORE")
	a.drain()
	if _, ok := a.prefs.OpenFiles[team]; !ok {
		t.Fatal("the saver didn't write the open files before the detach; the check proves nothing")
	}
	if _, err := a.DetachForeground(WorkspaceKey(c)); err != nil {
		t.Fatalf("DetachForeground: %v", err)
	}
	before := a.prefs.OpenFiles
	c.AddOpenFile("F0OPENAFTER")
	a.drain()
	if !reflect.DeepEqual(a.prefs.OpenFiles, before) {
		t.Errorf("the detached core's open-files change reached the window's prefs: %+v", a.prefs.OpenFiles)
	}
}

// A detach asked for while the workspace starts runs once it has booted.
func TestQueuedDetachRunsAfterBoot(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	a.Attach(core.New(slack.New(fs.Creds()), store.New(cache)), cache) // not started yet
	b := a.data
	c := b.core
	t.Cleanup(func() { _ = c.Close() })
	var r bgRecorder
	r.install(a)
	key := WorkspaceKey(c)

	var gotCore *core.App
	var gotErr error
	called := 0
	a.DetachForegroundWhenReady(key, func(cc *core.App, err error) { called++; gotCore, gotErr = cc, err })
	if called != 0 || a.data != b {
		t.Fatal("a detach queued while starting ran or closed the session at once")
	}
	if err := a.bgs.waiting; err == nil {
		t.Fatal("nothing is queued")
	}
	b.booted = time.Now() // the boot finished (backend's boot calls runQueuedDetach)
	a.runQueuedDetach(b)
	if called != 1 || gotErr != nil || gotCore != c {
		t.Fatalf("queued detach: called %d, err %v, core ok %v", called, gotErr, gotCore == c)
	}
	if a.data != nil || c.Released() {
		t.Error("the queued detach left the session open or released the core")
	}
}

// A workspace that ends before its queued detach runs fails the detach; the
// switch never waits on it.
func TestQueuedDetachFailsWhenSessionEnds(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	a.Attach(core.New(slack.New(fs.Creds()), store.New(cache)), cache)
	c := a.Core()
	t.Cleanup(func() { _ = c.Close() })
	var r bgRecorder
	r.install(a)

	var gotErr error
	a.DetachForegroundWhenReady(WorkspaceKey(c), func(_ *core.App, err error) { gotErr = err })
	a.endSession(false)                // the switch ends the session
	time.Sleep(300 * time.Millisecond) // stop's background saves finish before the temp dir goes

	if !errors.Is(gotErr, errDetachSwitched) {
		t.Errorf("queued detach err %v, want errDetachSwitched", gotErr)
	}
	if a.bgs.waiting != nil {
		t.Error("the failed detach is still queued")
	}
}

// One queued detach at a time: a second is refused at once.
func TestQueuedDetachRefusesSecond(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	a.Attach(core.New(slack.New(fs.Creds()), store.New(cache)), cache)
	c := a.Core()
	t.Cleanup(func() { _ = c.Close() })
	var r bgRecorder
	r.install(a)
	key := WorkspaceKey(c)
	a.DetachForegroundWhenReady(key, func(*core.App, error) {})
	var gotErr error
	a.DetachForegroundWhenReady(key, func(_ *core.App, err error) { gotErr = err })
	if !errors.Is(gotErr, errDetachQueued) {
		t.Errorf("second queued detach err %v, want errDetachQueued", gotErr)
	}
	a.failWaitingDetach()
}
