package ui

import (
	"context"
	"net/url"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/fakeslack"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/ui/theme"
)

// themeOldSession is staleOldSession with its fake workspace returned, so a
// test can hold and fail its writes.
func themeOldSession(t *testing.T) (*App, *backend, *fakeslack.Server) {
	t.Helper()
	fsOld, cacheOld, a := fakeWorkspaceApp(t)
	fsOld.SetPrefs(map[string]any{"ia_theme": staleOldTheme})
	a.Attach(core.New(slack.New(fsOld.Creds()), store.New(cacheOld)), cacheOld)
	old := a.data
	old.start(a)
	staleWaitBooted(t, a, "the old session")
	return a, old, fsOld
}

// themeNewWorkspace is a second fake workspace; its prefs keep the fake
// defaults unless set.
func themeNewWorkspace(t *testing.T) *fakeslack.Server {
	t.Helper()
	fs, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	return fs
}

// holdPrefsSet holds the first users.prefs.set of pref until release, then
// fails it. arrived closes once the write has reached the workspace.
func holdPrefsSet(t *testing.T, fs *fakeslack.Server, pref string) (arrived <-chan struct{}, release func()) {
	t.Helper()
	arr := make(chan struct{})
	rel := make(chan struct{})
	var arrOnce, relOnce sync.Once
	release = func() { relOnce.Do(func() { close(rel) }) }
	t.Cleanup(release)
	fs.SetHook(func(method string, form url.Values) (any, bool) {
		if method != "users.prefs.set" || form.Get("name") != pref {
			return nil, false
		}
		arrOnce.Do(func() { close(arr) })
		<-rel
		return map[string]any{"ok": false, "error": "internal_error"}, true
	})
	t.Cleanup(func() { fs.SetHook(nil) })
	return arr, release
}

// themeSwitchTo ends the old session and boots a settled session on fs.
func themeSwitchTo(t *testing.T, a *App, old *backend, fs *fakeslack.Server) *backend {
	t.Helper()
	staleSwitch(t, a, old)
	cacheNew := t.TempDir()
	nc := core.New(slack.New(fs.Creds()), store.New(cacheNew))
	t.Cleanup(func() { _ = nc.Close() })
	a.Attach(nc, cacheNew)
	sess := a.data
	sess.start(a)
	t.Cleanup(func() { <-sess.stop() })
	staleWaitBooted(t, a, "the new session")
	time.Sleep(500 * time.Millisecond) // the new session's own posts settle
	a.drain()
	return sess
}

// A theme write the old workspace fails after the switch must not put the
// old account's theme back on the new session.
func TestThemeRollbackAfterSwitchKeepsNewAccountTheme(t *testing.T) {
	a, old, fsOld := themeOldSession(t)
	fsNew := themeNewWorkspace(t)
	time.Sleep(300 * time.Millisecond)
	a.drain()

	picked, ok := theme.ParseIATheme(`{"primary":{"palette":"ruby"},"highlight1":{"palette":"ruby"},"highlight2":{"palette":"jade"},"important":{"palette":"ruby"},"brightness":6,"sidebarInverted":true,"useCustomHex":false}`)
	if !ok {
		t.Fatal("the test theme did not parse")
	}
	oldAcct := a.acct
	arrived, release := holdPrefsSet(t, fsOld, "ia_theme")
	a.setAccountTheme(picked)
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the theme write never reached the old workspace")
	}

	themeSwitchTo(t, a, old, fsNew)
	newAcct := a.acct
	if reflect.DeepEqual(newAcct, oldAcct) {
		t.Fatal("the new session has the old account's theme; the check proves nothing")
	}

	release()
	time.Sleep(300 * time.Millisecond) // the failed write's rollback, if any, is posted
	a.drain()

	if !reflect.DeepEqual(a.acct, newAcct) {
		t.Errorf("the old workspace's failed theme write changed the new session's account theme (%+v -> %+v); want %+v", newAcct, a.acct, newAcct)
	}
}

// Same for window gradients: the old account's gradients must not come back
// on the new session after its write fails.
func TestGradientRollbackAfterSwitchKeepsNewAccountGradients(t *testing.T) {
	a, old, fsOld := themeOldSession(t)
	fsNew := themeNewWorkspace(t)
	fsNew.SetPrefs(map[string]any{"window_background_gradients": false})
	time.Sleep(300 * time.Millisecond)
	a.drain()
	oldGrad := a.acct.gradients

	arrived, release := holdPrefsSet(t, fsOld, "window_background_gradients")
	a.setWindowGradients(!oldGrad)
	select {
	case <-arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("the gradients write never reached the old workspace")
	}

	themeSwitchTo(t, a, old, fsNew)
	newGrad := a.acct.gradients
	if newGrad == oldGrad {
		t.Fatal("both workspaces have the same gradients setting; the check proves nothing")
	}

	release()
	time.Sleep(300 * time.Millisecond)
	a.drain()

	if got := a.acct.gradients; got != newGrad {
		t.Errorf("the old workspace's failed gradients write set the new session's gradients to %v, want %v", got, newGrad)
	}
}

// resnapshotWaiting reports whether a goroutine is parked in resnapshot.
func resnapshotWaiting() bool {
	buf := make([]byte, 1<<21)
	n := runtime.Stack(buf, true)
	return strings.Contains(string(buf[:n]), "(*backend).resnapshot.func")
}

// A resnapshot waiting for the sidebar data must give up when its session
// ends: a session that never gets data (the boot never finished) must not
// park a goroutine for good.
func TestResnapshotStopsWaitingWhenSessionEnds(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	b := newBackend(core.New(slack.New(fs.Creds()), store.New(cache)), cache)
	ctx, cancel := context.WithCancel(context.Background())
	b.ctx, b.cancel = ctx, cancel
	a.data = b // never booted, so DataReady stays open
	t.Cleanup(func() { <-b.stop() })

	b.resnapshot(a)
	time.Sleep(400 * time.Millisecond) // past resnapshot's 150 ms: it now waits for the data
	if !resnapshotWaiting() {
		t.Fatal("the resnapshot is not waiting for the data; the check proves nothing")
	}

	// The session ends. Core is not released here (it would release
	// DataReady itself): only the backend's own context ends.
	cancel()
	time.Sleep(200 * time.Millisecond)
	if resnapshotWaiting() {
		t.Error("the resnapshot still waits for the sidebar data after its session ended")
	}
}
