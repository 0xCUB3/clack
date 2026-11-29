package ui

import (
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/fakeslack"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
)

// staleOldTheme is the old workspace's ia_theme (jade). The fake default,
// which the new workspace keeps, is aubergine.
const staleOldTheme = `{"primary":{"palette":"jade"},"highlight1":{"palette":"jade"},"highlight2":{"palette":"aubergine"},"important":{"palette":"jade"},"brightness":6,"sidebarInverted":true,"useCustomHex":false}`

// staleSentinel is a theme no workspace has: an apply of any workspace's
// prefs overwrites it.
const staleSentinel = "stale-sentinel"

func staleQueued(a *App) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.pending)
}

// staleWaitBooted drains posted work until the current session has booted.
func staleWaitBooted(t *testing.T, a *App, what string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for a.data == nil || a.data.booted.IsZero() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: session never booted", what)
		}
		a.drain()
		time.Sleep(10 * time.Millisecond)
	}
}

// staleOldSession attaches and boots the old workspace (ia_theme jade) and
// checks its theme landed.
func staleOldSession(t *testing.T) (*App, *backend) {
	t.Helper()
	fsOld, cacheOld, a := fakeWorkspaceApp(t)
	fsOld.SetPrefs(map[string]any{"ia_theme": staleOldTheme})
	a.Attach(core.New(slack.New(fsOld.Creds()), store.New(cacheOld)), cacheOld)
	old := a.data
	old.start(a)
	staleWaitBooted(t, a, "the old session")
	if a.prefs.AcctTheme != staleOldTheme {
		t.Fatalf("old session theme %q, want the old workspace's; the check proves nothing", a.prefs.AcctTheme)
	}
	return a, old
}

// staleWatchDrain runs the posted work one closure at a time and reports
// whether the theme bad was showing after any of them. The new session's
// own closures apply its theme, so only the old workspace's can show bad.
func staleWatchDrain(a *App, bad string) bool {
	a.mu.Lock()
	p := a.pending
	a.pending = nil
	a.mu.Unlock()
	saw := false
	for _, f := range p {
		f()
		if a.prefs.AcctTheme == bad {
			saw = true
		}
	}
	return saw
}

// staleSwitch ends the old session the way switchAccount does (stop, then
// drop it). The stop's background saves finish before the test's temp
// dirs are removed.
func staleSwitch(t *testing.T, a *App, old *backend) {
	t.Helper()
	done := old.stop()
	a.data = nil
	t.Cleanup(func() { <-done })
}

// A resnapshot queued by the old workspace before the switch and drained
// after it must not apply the old workspace's prefs (its theme) once the
// switch has ended that session.
func TestStaleResnapshotQueuedBeforeSwitchKeepsTheme(t *testing.T) {
	a, old := staleOldSession(t)
	time.Sleep(300 * time.Millisecond) // boot's own posts settle (they apply the old theme, while live)
	a.drain()
	a.prefs.AcctTheme = staleSentinel

	old.resnapshot(a) // its apply is posted after 150 ms
	deadline := time.Now().Add(5 * time.Second)
	for staleQueued(a) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the old resnapshot never posted its apply")
		}
		time.Sleep(10 * time.Millisecond)
	}

	staleSwitch(t, a, old)
	a.drain() // the old apply runs after the switch

	if got := a.prefs.AcctTheme; got != staleSentinel {
		t.Errorf("after the switch, the old workspace's queued apply set the theme to %q; want it untouched (%q)", got, staleSentinel)
	}
}

// Once the new workspace is up and settled, an old-backend resnapshot that
// fires after the switch must not change the new session's theme, team, or
// sidebar.
func TestStaleOldResnapshotAfterSwitchLeavesNewWorkspaceAlone(t *testing.T) {
	a, old := staleOldSession(t)
	fsNew, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fsNew.Close() })
	cacheNew := t.TempDir()

	staleSwitch(t, a, old)
	a.Attach(core.New(slack.New(fsNew.Creds()), store.New(cacheNew)), cacheNew)
	newSess := a.data
	newSess.start(a)
	t.Cleanup(func() { <-newSess.stop() })
	staleWaitBooted(t, a, "the new session")
	time.Sleep(500 * time.Millisecond) // the new session's own posts settle
	a.drain()

	newTheme := a.prefs.AcctTheme
	newTeam, newConvs := newSess.teamID, len(newSess.m.Convs)
	if newTheme == "" || newTheme == staleOldTheme {
		t.Fatalf("new session theme %q; want the new workspace's own (the check proves nothing)", newTheme)
	}

	old.resnapshot(a)
	time.Sleep(400 * time.Millisecond) // its apply lands after resnapshot's 150 ms
	if staleWatchDrain(a, staleOldTheme) {
		t.Errorf("the old backend's apply set the new session's theme to the old workspace's (%q)", staleOldTheme)
	}
	if got := a.prefs.AcctTheme; got != newTheme {
		t.Errorf("theme %q after the old apply, want the new session's %q", got, newTheme)
	}
	if a.data != newSess {
		t.Fatal("the new session was replaced")
	}
	if a.data.teamID != newTeam {
		t.Errorf("team %q after the old apply, want the new session's %q", a.data.teamID, newTeam)
	}
	if n := len(a.data.m.Convs); n != newConvs {
		t.Errorf("sidebar has %d conversations after the old apply, want %d", n, newConvs)
	}
}

// The event subscription posts each event's handling. A users.prefs event
// the old session got before the switch and drained after it must not
// apply the old workspace's theme.
func TestStaleSubscriptionEventAfterSwitchKeepsTheme(t *testing.T) {
	a, old := staleOldSession(t)
	time.Sleep(300 * time.Millisecond) // boot's own posts settle
	a.drain()
	a.prefs.AcctTheme = staleSentinel

	ev := core.Event{Type: "prefs", Prefs: &core.Prefs{IATheme: staleOldTheme}}
	old.post(a, func() { old.handle(a, ev) }) // what the subscription goroutine posts
	staleSwitch(t, a, old)
	a.drain()

	if got := a.prefs.AcctTheme; got != staleSentinel {
		t.Errorf("after the switch, the old workspace's queued event set the theme to %q; want it untouched (%q)", got, staleSentinel)
	}
}
