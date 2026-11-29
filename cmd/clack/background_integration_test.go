package main

// Integration tests for main.go's background wiring: the switch hook, the
// startup gate, the bounded shutdown, and the orchestrator over the real pool.
// Real hubs, pools and cores (no network, nothing booted against Slack).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/desktop"
	"github.com/some-du6e/clack/internal/fakeslack"
	"github.com/some-du6e/clack/internal/imgcache"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/ui"
	"github.com/some-du6e/clack/internal/workspaces"
)

// integBuild is main's build: a desktop client with the hub's persister and a
// real core and cache store. Nothing is sent.
func integBuild(t *testing.T, h *accountHub) func(slack.Creds) session {
	return func(c slack.Creds) session {
		cl := slack.New(c)
		if c.Desktop() {
			cl.PersistSession(h.persist(cl))
		}
		dir := t.TempDir()
		st := store.New(dir)
		svc := core.New(cl, st)
		t.Cleanup(func() { svc.Release() })
		return session{c: cl, svc: svc, st: st, creds: c, dir: dir}
	}
}

// credsTeam is the team creds.json names.
func credsTeam(t *testing.T, path string) string {
	t.Helper()
	c, err := slack.ReadCreds(path)
	if err != nil {
		t.Fatalf("creds.json: %v", err)
	}
	return c.Team
}

// integWindow is a bgWire whose attach records what it was asked to show.
type integWindow struct {
	mu    sync.Mutex
	shown []string
}

func (w *integWindow) attach(s session) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.shown = append(w.shown, workspaces.Key(s.c.SessionCreds()))
}

func (w *integWindow) log() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.shown...)
}

func TestStartAfterBootGate(t *testing.T) {
	ok := func() error { return nil }
	live := func() bool { return false }
	t.Run("starts once the boot succeeded", func(t *testing.T) {
		ready, stop := make(chan struct{}), make(chan struct{})
		ran := make(chan bool, 1)
		go func() { ran <- startAfterBoot(ready, stop, ok, live, func() {}) }()
		select {
		case <-ran:
			t.Fatal("started before the window's boot")
		case <-time.After(30 * time.Millisecond):
		}
		close(ready)
		if !<-ran {
			t.Fatal("did not start after a successful boot")
		}
	})
	t.Run("a failed boot never starts the background", func(t *testing.T) {
		ready := make(chan struct{})
		close(ready)
		bad := func() error { return errors.New("boot failed") }
		if startAfterBoot(ready, make(chan struct{}), bad, live, func() { t.Error("started after a failed boot") }) {
			t.Fatal("reported a start after a failed boot")
		}
	})
	t.Run("a released core never starts the background", func(t *testing.T) {
		ready := make(chan struct{})
		close(ready)
		released := func() bool { return true }
		if startAfterBoot(ready, make(chan struct{}), ok, released, func() { t.Error("started on a released core") }) {
			t.Fatal("reported a start on a released core")
		}
	})
	t.Run("shutdown before the boot abandons the wait", func(t *testing.T) {
		stop := make(chan struct{})
		close(stop)
		if startAfterBoot(make(chan struct{}), stop, ok, live, func() { t.Error("started during shutdown") }) {
			t.Fatal("started during shutdown")
		}
	})
}

// blockingCloser stands for a background Close that never finishes.
type blockingCloser struct {
	release chan struct{}
	err     error
}

func (b blockingCloser) Close() error {
	<-b.release
	return b.err
}

func TestCloseBackgroundIsBoundedAndCleans(t *testing.T) {
	t.Run("a stuck close is reported at the bound", func(t *testing.T) {
		b := blockingCloser{release: make(chan struct{})}
		t.Cleanup(func() { close(b.release) })
		stopped := false
		start := time.Now()
		err := closeBackground(b, func() { stopped = true }, 50*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), "didn't stop") {
			t.Fatalf("err %v, want the bound reported", err)
		}
		if !stopped {
			t.Error("the pending start wasn't abandoned")
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("close took %v, the bound is 50ms", d)
		}
	})
	t.Run("a finished close reports its own error", func(t *testing.T) {
		want := errors.New("saving a cookie failed")
		err := closeBackground(blockingCloserDone{err: want}, func() {}, time.Second)
		if !errors.Is(err, want) {
			t.Fatalf("err %v, want the close's error", err)
		}
	})
	t.Run("a clean close returns nil", func(t *testing.T) {
		if err := closeBackground(blockingCloserDone{}, func() {}, time.Second); err != nil {
			t.Fatalf("err %v", err)
		}
	})
}

type blockingCloserDone struct{ err error }

func (b blockingCloserDone) Close() error { return b.err }

// integSetup is a hub with its saved set and a real pool. c1 is the window's
// live account, signed in through the hub.
func integSetup(t *testing.T) (*lifecycle, *accountPool, session) {
	t.Helper()
	l, p := poolSetup(t)
	live, _, err := l.hub.signIn(integBuild(t, l.hub), poolDeskCreds(1), true)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	t.Cleanup(func() { live.c.PersistSession(nil) })
	return l, p, live
}

func TestHandoffPassesThroughUnpooledTarget(t *testing.T) {
	l, p, _ := integSetup(t)
	w := &bgWire{hub: l.hub, pool: p}
	out, err := w.handoff(workspaces.Key(poolDeskCreds(2)), nil)
	if err != nil || out.Taken {
		t.Fatalf("unpooled target: taken %v, err %v; want the plain switch", out.Taken, err)
	}
}

func TestHandoffPromotesPooledAndParksTheWindow(t *testing.T) {
	l, p, live := integSetup(t)
	c2 := poolDeskCreds(2)
	key1, key2 := workspaces.Key(poolDeskCreds(1)), workspaces.Key(c2)
	if err := p.Park(integBuild(t, l.hub)(c2), true); err != nil {
		t.Fatalf("park: %v", err)
	}
	win := &integWindow{}
	w := &bgWire{hub: l.hub, pool: p, attach: win.attach}
	w.fg.set(live, key1)

	out, err := w.handoff(key2, live.svc)
	if err != nil || !out.Taken || out.Attach == nil {
		t.Fatalf("handoff: taken %v, attach %v, err %v", out.Taken, out.Attach != nil, err)
	}
	if got := l.hub.liveKey(); got != key2 {
		t.Fatalf("live account %s, want the promoted %s", got, key2)
	}
	if !p.Has(key1) {
		t.Fatal("the window's account wasn't parked in the pool")
	}
	if live.svc.Released() {
		t.Fatal("the parked window core was released")
	}
	if got := credsTeam(t, l.creds); got != c2.Team {
		t.Fatalf("creds.json names %s, want the promoted team %s", got, c2.Team)
	}
	out.Attach()
	if got := win.log(); len(got) != 1 || got[0] != key2 {
		t.Fatalf("window attached %v, want [%s]", got, key2)
	}
}

func TestHandoffRefusesWindowThatIsNotTheLiveCore(t *testing.T) {
	l, p, live := integSetup(t)
	c2 := poolDeskCreds(2)
	key1 := workspaces.Key(poolDeskCreds(1))
	if err := p.Park(integBuild(t, l.hub)(c2), true); err != nil {
		t.Fatalf("park: %v", err)
	}
	w := &bgWire{hub: l.hub, pool: p}
	w.fg.set(live, key1)
	out, err := w.handoff(workspaces.Key(c2), &core.App{}) // some other core
	if err == nil || out.Taken {
		t.Fatalf("a foreign core was accepted: taken %v, err %v", out.Taken, err)
	}
	if !p.Has(workspaces.Key(c2)) || l.hub.liveKey() != key1 {
		t.Fatal("a refused handoff changed the pool or the live account")
	}
}

func TestHandoffPromoteFailureKeepsTheWindow(t *testing.T) {
	l, p, live := integSetup(t)
	c2 := poolDeskCreds(2)
	key1, key2 := workspaces.Key(poolDeskCreds(1)), workspaces.Key(c2)
	if err := p.Park(integBuild(t, l.hub)(c2), true); err != nil {
		t.Fatalf("park: %v", err)
	}
	refusing := &poolRefuseStore{Store: l.ws}
	refusing.setRefuse(key2)
	l.hub.ws = refusing
	w := &bgWire{hub: l.hub, pool: p}
	w.fg.set(live, key1)

	out, err := w.handoff(key2, live.svc)
	if err == nil || out.Taken {
		t.Fatalf("a refused promotion was taken: taken %v, err %v", out.Taken, err)
	}
	if l.hub.liveKey() != key1 || !p.Has(key2) || p.Has(key1) {
		t.Fatal("the failed promotion moved an account")
	}
	if live.svc.Released() {
		t.Fatal("the window's core was released by a failed promotion")
	}
	if got := credsTeam(t, l.creds); got != poolDeskCreds(1).Team {
		t.Fatalf("creds.json names %s after a failed promotion", got)
	}
}

// Grid org+user and d cookie identities: a pooled account holds them, and a
// plain switch or sign-in to another key that shares one is refused.
func TestSharedIdentityIsRefusedAgainstPooledAccount(t *testing.T) {
	l, p, _ := integSetup(t)
	bg, err := newBackgroundSessions(bgTestDeps(newBGFake(), nil, false))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bg.Close() })
	w := &bgWire{hub: l.hub, pool: p, bg: bg}

	c3 := poolDeskCreds(3)
	c3.EnterpriseID = "E0000001"
	c3.UserID = "U0000003"
	if err := p.Park(integBuild(t, l.hub)(c3), true); err != nil {
		t.Fatalf("park: %v", err)
	}
	if _, ok := bg.claims.claim(workspaces.Key(c3), c3); !ok {
		t.Fatal("claiming the pooled account's identities failed")
	}

	grid := poolDeskCreds(4) // another team in the same Grid org, same user
	grid.EnterpriseID, grid.UserID = c3.EnterpriseID, c3.UserID
	if id, bad := w.pooledConflict(grid); !bad || id.Kind != "org+user" {
		t.Fatalf("grid conflict = %+v, %v; want org+user", id, bad)
	}
	cookie := poolDeskCreds(5) // another workspace, the same d cookie
	cookie.Cookie = c3.Cookie
	if id, bad := w.pooledConflict(cookie); !bad || id.Kind != "cookie" {
		t.Fatalf("cookie conflict = %+v, %v; want cookie", id, bad)
	}
	if _, bad := w.pooledConflict(c3); bad {
		t.Fatal("the pooled account conflicts with itself")
	}

	if err := l.ws.Upsert(grid, "grid"); err != nil {
		t.Fatal(err)
	}
	if out, err := w.handoff(workspaces.Key(grid), nil); err == nil || out.Taken {
		t.Fatalf("a Grid conflict switched: taken %v, err %v", out.Taken, err)
	}
}

// The orchestrator over the real pool and the real hub: parks happen before a
// boot, no realtime when it's disabled, one client per account, and each
// account's rotated cookies persist to its own saved entry.
func TestBackgroundParksPerAccountWithRotationsAndNoRealtime(t *testing.T) {
	l, p, _ := integSetup(t)
	c2, c3 := poolDeskCreds(2), poolDeskCreds(3)
	for _, c := range []slack.Creds{c2, c3} {
		if err := l.ws.Upsert(c, workspaceName(c)); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	parkedAtBoot := map[string]bool{}
	var realtime []bool
	builds := map[string]int{}
	deps := bgDeps{
		Pool:    p,
		Saved:   l.hub.accounts,
		Blocked: l.hub.blocks,
		Build: func(c slack.Creds) session {
			mu.Lock()
			builds[workspaces.Key(c)]++
			mu.Unlock()
			return poolBuild(l.hub)(c)
		},
		Prepare:  func(s session) {},
		Activate: func(s session) {},
		SetRealtime: func(s session, on bool) {
			mu.Lock()
			realtime = append(realtime, on)
			mu.Unlock()
		},
		Boot: func(ctx context.Context, s session) error {
			mu.Lock()
			parkedAtBoot[workspaces.Key(s.creds)] = p.Has(workspaces.Key(s.creds))
			mu.Unlock()
			return nil
		},
		NoRealtime: true,
	}
	bg, err := newBackgroundSessions(deps)
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := bg.NoteLive(poolDeskCreds(1)); !ok {
		t.Fatalf("the live account conflicts: %s", id.reason())
	}
	bg.StartSaved()
	bg.StartSaved() // one-shot: nothing new
	if err := bg.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	key2, key3 := workspaces.Key(c2), workspaces.Key(c3)
	for _, k := range []string{key2, key3} {
		if builds[k] != 1 {
			t.Errorf("%s built %d times, want 1", k, builds[k])
		}
		if !parkedAtBoot[k] {
			t.Errorf("%s booted before it was parked", k)
		}
	}
	if builds[workspaces.Key(poolDeskCreds(1))] != 0 {
		t.Error("the live account was started in the background")
	}
	if len(realtime) != 2 || realtime[0] || realtime[1] {
		t.Errorf("realtime %v with -no-realtime, want two offs", realtime)
	}
}

func TestBackgroundRotationsPersistPerAccount(t *testing.T) {
	l, p, _ := integSetup(t)
	c2 := poolDeskCreds(2)
	if err := p.Park(integBuild(t, l.hub)(c2), true); err != nil {
		t.Fatal(err)
	}
	key2 := workspaces.Key(c2)
	p.h.mu.Lock()
	s := p.entries[key2].s
	p.h.mu.Unlock()
	poolRotate(s, "xoxd-rotated")
	if got, ok := poolStored(l, key2); !ok || got != "xoxd-rotated" {
		t.Fatalf("saved cookie %q, want the rotation", got)
	}
	if got := poolCredsCookie(t, l); got != poolDeskCreds(1).Cookie {
		t.Fatalf("creds.json cookie changed by a background rotation: %s", got)
	}
}

// A saved account whose d cookie another saved account already holds is refused
// before anything is built, and so is one with a shared Grid org+user.
func TestStartSavedRefusesSharedIdentityBeforeBuild(t *testing.T) {
	c6, c7 := poolDeskCreds(6), poolDeskCreds(7)
	c7.Cookie = c6.Cookie
	c8, c9 := poolDeskCreds(8), poolDeskCreds(9)
	c8.EnterpriseID, c8.UserID = "E0000002", "U0000008"
	c9.EnterpriseID, c9.UserID = c8.EnterpriseID, c8.UserID
	saved := []workspaces.Account{bgAcct("six", c6), bgAcct("seven", c7), bgAcct("eight", c8), bgAcct("nine", c9)}

	f := newBGFake()
	b, err := newBackgroundSessions(bgTestDeps(f, saved, false))
	if err != nil {
		t.Fatal(err)
	}
	b.StartSaved()
	_ = b.Close()

	st := map[string]string{}
	for _, s := range b.Status() {
		st[s.Key] = s.State
	}
	for _, pair := range [][2]workspaces.Account{{saved[0], saved[1]}, {saved[2], saved[3]}} {
		refused := 0
		for _, a := range pair {
			if st[a.ID] == BGSwitch {
				refused++
				if f.buildCount(a.ID) != 0 {
					t.Errorf("%s was built though it was refused", a.ID)
				}
			}
		}
		if refused != 1 {
			t.Errorf("pair %v: %d refused, want exactly one", fmt.Sprint(pair[0].ID, pair[1].ID), refused)
		}
	}
}

// ---- background notifications: monitors, the OS sink, the click route ----

// bgTestMon is a monitor that records its Stop. No network: startFn is faked.
type bgTestMon struct{ stops int }

func (m *bgTestMon) Stop() { m.stops++ }

// bgTestMons is a manager whose starts are recorded instead of running a monitor.
func bgTestMons(t *testing.T) (*bgMonitors, *[]ui.BGMonitorConfig, *[]*bgTestMon) {
	t.Helper()
	var cfgs []ui.BGMonitorConfig
	var mons []*bgTestMon
	m := newBGMonitors(nil, nil, func() bool { return true }, nil, nil, nil, nil)
	m.startFn = func(cfg ui.BGMonitorConfig) (bgMonitor, error) {
		cfgs = append(cfgs, cfg)
		mon := &bgTestMon{}
		mons = append(mons, mon)
		return mon, nil
	}
	return m, &cfgs, &mons
}

// bgTestSession is a session with a real (offline) core and no boot.
func bgTestSession(t *testing.T, c slack.Creds) session {
	t.Helper()
	cl := slack.New(c)
	svc := core.New(cl, store.New(t.TempDir()))
	t.Cleanup(func() { _ = svc.Close() })
	return session{c: cl, svc: svc, creds: c}
}

func TestBGNotifyRoutableChecksAppNotifier(t *testing.T) {
	if ok, why := bgNotifyRoutable(nil); ok || why == "" {
		t.Fatalf("nil app should not be routable: ok=%v why=%q", ok, why)
	}
	a := ui.New(ui.Options{ConfigDir: t.TempDir(), NoRealtime: true}, imgcache.New(nil, "", nil))
	ok, why := bgNotifyRoutable(a)
	if !desktop.UserNotificationsAvailable() {
		// Outside Clack.app on macOS (or unsupported OS), UNUserNotificationCenter
		// is unavailable and bgNotifyRoutable must fail closed with a clear reason.
		if ok {
			t.Fatal("bare macOS binary without Clack.app must fail closed")
		}
		if why == "" {
			t.Fatal("missing reason when OS notifications are unavailable")
		}
		if _, err := a.NewBGOSSink(ui.NewBGRoutes(nil), func(string) bool { return false }); err == nil {
			t.Fatal("NewBGOSSink should refuse when no OS notifier is available")
		}
	}
}

func TestBGMonitorsDefaultGateFollowsDeviceGate(t *testing.T) {
	on := true
	var cfgs []ui.BGMonitorConfig
	m := newBGMonitors(nil, nil, func() bool { return on }, nil, nil, nil, nil)
	m.startFn = func(cfg ui.BGMonitorConfig) (bgMonitor, error) {
		cfgs = append(cfgs, cfg)
		return &bgTestMon{}, nil
	}
	a := bgTestSession(t, slack.Creds{Token: "xoxc-fake", Cookie: "xoxd-fake", Team: "T1", UserID: "U1"})
	if err := m.start("T1/U1", a); err != nil {
		t.Fatal(err)
	}
	if !cfgs[0].Gate() {
		t.Fatal("background monitor gate should allow delivery when device notifications are on")
	}
	on = false
	if cfgs[0].Gate() {
		t.Fatal("background monitor gate must stop delivery when device notifications turn off")
	}
}

func TestBGMonitorsOnePerAccountAndStopAll(t *testing.T) {
	m, cfgs, mons := bgTestMons(t)
	a := bgTestSession(t, slack.Creds{Token: "xoxc-fake", Cookie: "xoxd-fake", Team: "T1", UserID: "U1"})
	b := bgTestSession(t, slack.Creds{Token: "xoxc-fake", Cookie: "xoxd-other", Team: "T2", UserID: "U2"})

	if err := m.start("T1/U1", a); err != nil {
		t.Fatal(err)
	}
	if err := m.start("T1/U1", a); err == nil {
		t.Fatal("a second monitor for the same account must be refused")
	}
	if err := m.start("T2/U2", b); err != nil {
		t.Fatal(err)
	}
	if len(*cfgs) != 2 {
		t.Fatalf("want 2 monitors started, got %d", len(*cfgs))
	}
	m.stop("T1/U1")
	if (*mons)[0].stops != 1 {
		t.Fatalf("stop should end T1's monitor once, got %d", (*mons)[0].stops)
	}
	if err := m.start("T1/U1", a); err != nil {
		t.Fatalf("after stop the account may be monitored again: %v", err)
	}
	m.stopAll()
	if (*mons)[1].stops != 1 || (*mons)[2].stops != 1 {
		t.Fatalf("stopAll should end every live monitor, got %d and %d", (*mons)[1].stops, (*mons)[2].stops)
	}
	if err := m.start("T2/U2", b); err == nil {
		t.Fatal("a stopped manager must refuse new monitors")
	}
}

func TestBGMonitorsRefuseSessionWithoutCore(t *testing.T) {
	m, cfgs, _ := bgTestMons(t)
	if err := m.start("T1/U1", session{}); err == nil {
		t.Fatal("a session with no core must not be monitored")
	}
	if len(*cfgs) != 0 {
		t.Fatal("no monitor should be started without a core")
	}
}

func TestBGMonitorSignedOutReachesManagerForItsAccountOnly(t *testing.T) {
	m, cfgs, _ := bgTestMons(t)
	var gone []string
	m.signedOut = func(key string) { gone = append(gone, key) }
	a := bgTestSession(t, slack.Creds{Token: "xoxc-fake", Cookie: "xoxd-fake", Team: "T1", UserID: "U1"})
	if err := m.start("T1/U1", a); err != nil {
		t.Fatal(err)
	}
	cfg := (*cfgs)[0]
	cfg.OnLifecycle(ui.BGLifecycle{Account: "T1/U1", State: ui.BGAccountActive, Gap: true})
	if len(gone) != 0 {
		t.Fatal("a gap notice is not a sign-out")
	}
	cfg.OnLifecycle(ui.BGLifecycle{Account: "T1/U1", State: ui.BGAccountSignedOut, Code: "invalid_auth"})
	if len(gone) != 1 || gone[0] != "T1/U1" {
		t.Fatalf("sign-out should name only its own account, got %v", gone)
	}
}

func TestBGMonitorReRegistrationAfterSignedOutAndEndedWithGenerationGuard(t *testing.T) {
	m, cfgs, _ := bgTestMons(t)
	var gone, cleared []string
	m.signedOut = func(key string) { gone = append(gone, key) }
	m.clearUnread = func(key string) { cleared = append(cleared, key) }

	s1 := bgTestSession(t, slack.Creds{Token: "xoxc-1", Cookie: "xoxd-1", Team: "T1", UserID: "U1"})
	s2 := bgTestSession(t, slack.Creds{Token: "xoxc-2", Cookie: "xoxd-2", Team: "T1", UserID: "U1"})
	s3 := bgTestSession(t, slack.Creds{Token: "xoxc-3", Cookie: "xoxd-3", Team: "T1", UserID: "U1"})

	// Gen 1 signs out -> live entry removed so gen 2 can register.
	if err := m.start("T1/U1", s1); err != nil {
		t.Fatalf("start gen 1: %v", err)
	}
	cfg1 := (*cfgs)[0]
	cfg1.OnLifecycle(ui.BGLifecycle{Account: "T1/U1", State: ui.BGAccountSignedOut, Code: "invalid_auth"})
	if len(gone) != 1 || len(cleared) != 1 {
		t.Fatalf("gen 1 sign-out: gone=%v cleared=%v, want 1 each", gone, cleared)
	}

	if err := m.start("T1/U1", s2); err != nil {
		t.Fatalf("re-register after sign-out failed: %v", err)
	}
	cfg2 := (*cfgs)[1]

	// Late stale callback from gen 1 must not remove gen 2 or re-trigger sign-out.
	cfg1.OnLifecycle(ui.BGLifecycle{Account: "T1/U1", State: ui.BGAccountSignedOut, Code: "invalid_auth"})
	cfg1.OnLifecycle(ui.BGLifecycle{Account: "T1/U1", State: ui.BGAccountEnded})
	if len(gone) != 1 || len(cleared) != 1 {
		t.Fatalf("stale gen 1 callback affected gen 2: gone=%v cleared=%v", gone, cleared)
	}
	if err := m.start("T1/U1", s3); err == nil {
		t.Fatal("gen 2 should still be active after stale gen 1 callbacks")
	}

	// Ordinary core release (BGAccountEnded) on gen 2 removes it so gen 3 can register.
	cfg2.OnLifecycle(ui.BGLifecycle{Account: "T1/U1", State: ui.BGAccountEnded})
	if len(cleared) != 2 || len(gone) != 1 {
		t.Fatalf("gen 2 ended: gone=%v cleared=%v, want 1 sign-out and 2 clears", gone, cleared)
	}
	if err := m.start("T1/U1", s3); err != nil {
		t.Fatalf("re-register after core ended failed: %v", err)
	}
	m.stopAll()
}

func TestForegroundCookieRotationUpdatesClaims(t *testing.T) {
	l, p, live := integSetup(t)
	bg, err := newBackgroundSessions(bgTestDeps(newBGFake(), nil, false))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bg.Close() })
	l.hub.onRotate = func(c slack.Creds) { bg.UpdateClaims(c) }
	w := &bgWire{hub: l.hub, pool: p, bg: bg}
	w.noteForeground(live)

	oldCreds := live.c.SessionCreds()
	poolRotate(live, "xoxd-fg-rotated")
	newCreds := live.c.SessionCreds()

	if !bg.HasClaims(newCreds) {
		t.Fatal("foreground cookie rotation did not update socketClaims")
	}
	if bg.claims.holds(workspaces.Key(oldCreds), oldCreds) {
		t.Fatal("stale foreground cookie hash remained claimed after rotation")
	}
	other := poolDeskCreds(2)
	other.Cookie = "xoxd-fg-rotated"
	if conf, ok := bg.claims.claim(workspaces.Key(other), other); ok || conf.Kind != "cookie" {
		t.Fatalf("other account claimed rotated foreground cookie: conf=%+v ok=%v", conf, ok)
	}
}

func TestMoveMonitorsGivesWindowMonitorToItsAccount(t *testing.T) {
	m, cfgs, mons := bgTestMons(t)
	var cleared []string
	m.clearUnread = func(k string) { cleared = append(cleared, k) }
	w := &bgWire{mons: m}
	a := bgTestSession(t, slack.Creds{Token: "xoxc-fake", Cookie: "xoxd-fake", Team: "T1", UserID: "U1"})
	b := bgTestSession(t, slack.Creds{Token: "xoxc-fake", Cookie: "xoxd-other", Team: "T2", UserID: "U2"})
	if err := m.start("T2/U2", b); err != nil {
		t.Fatal(err)
	}
	// the window moves from T1 to T2; T1's session is parked and needs a monitor
	w.moveMonitors("T2/U2", a)
	if (*mons)[0].stops != 1 {
		t.Fatal("the target account's monitor should stop: the window owns it now")
	}
	if len(cleared) != 1 || cleared[0] != "T2/U2" {
		t.Fatalf("stopping target monitor should clear its background unread, got %v", cleared)
	}
	if len(*cfgs) != 2 || (*cfgs)[1].Account != "T1/U1" {
		t.Fatalf("the parked session should get a monitor, got %d starts", len(*cfgs))
	}
	m.stopAll()
}

func TestRealtimeAllowedRespectsClaimsAndNoRealtime(t *testing.T) {
	l, p, live := integSetup(t)
	bg, err := newBackgroundSessions(bgTestDeps(newBGFake(), nil, false))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bg.Close() })
	w := &bgWire{hub: l.hub, pool: p, bg: bg}

	// Before claiming, realtimeAllowed refuses opening a socket.
	if w.realtimeAllowed(live.svc) {
		t.Fatal("realtimeAllowed must refuse a core that does not hold its claims")
	}
	w.noteForeground(live)
	if !w.realtimeAllowed(live.svc) {
		t.Fatal("realtimeAllowed must allow the foreground core once it holds its claims")
	}
	// Another session sharing live's cookie is refused by noteForeground and kept off realtime.
	c2 := poolDeskCreds(2)
	c2.Cookie = live.c.SessionCreds().Cookie
	s2 := integBuild(t, l.hub)(c2)
	s2.svc.SetRealtime(true)
	if err := p.Park(integBuild(t, l.hub)(poolDeskCreds(3)), true); err != nil {
		t.Fatal(err)
	}
	// Put live in pool so noteForeground(s2) keeps live's claims and conflicts with s2.
	if err := p.Park(live, true); err == nil {
		t.Fatal("expected live park error")
	}
	// Claim c2's cookie under a third pooled account and verify noteForeground denies realtime on s2.
	c3 := poolDeskCreds(3)
	c3.Cookie = c2.Cookie
	bg.claims.release(workspaces.Key(live.c.SessionCreds()))
	if _, ok := bg.claims.claim(workspaces.Key(c3), c3); !ok {
		t.Fatal("claim c3 failed")
	}
	w.noteForeground(s2)
	if s2.svc.Realtime() {
		t.Fatal("noteForeground left realtime on despite an identity conflict")
	}
	if w.realtimeAllowed(s2.svc) {
		t.Fatal("realtimeAllowed must return false when another account holds the claims")
	}
	bg.deps.NoRealtime = true
	if w.realtimeAllowed(live.svc) {
		t.Fatal("realtimeAllowed must return false when -no-realtime is set")
	}
}

// fakeBGSink records delivered background toasts for end-to-end tests.
type fakeBGSink struct {
	mu     sync.Mutex
	toasts []ui.BGToast
}

func (s *fakeBGSink) Show(t ui.BGToast) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.toasts = append(s.toasts, t)
	return nil
}

func (s *fakeBGSink) snapshot() []ui.BGToast {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ui.BGToast(nil), s.toasts...)
}

// rewriteHostRT routes requests for a test https://*.slack.com host to a local
// fakeslack loopback server so CheckCredsHosts stays intact during e2e tests.
type rewriteHostRT struct {
	base   http.RoundTripper
	target *url.URL
}

func (r rewriteHostRT) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	u := *clone.URL
	u.Scheme = r.target.Scheme
	u.Host = r.target.Host
	if strings.EqualFold(clone.Header.Get("Upgrade"), "websocket") {
		u.Path = "/ws"
	}
	clone.URL = &u
	clone.Host = r.target.Host
	return r.base.RoundTrip(clone)
}

// TestEndToEndBackgroundWorkspaceNotificationsBadgesAndClickSwitch exercises
// two real fakeslack servers, real accountHub/accountPool/backgroundSessions,
// bgMonitors, ui.App, BGRoutes, unread badges, cookie rotation, click-to-switch
// promotion without duplicate builds, and cross-workspace dedup.
func TestEndToEndBackgroundWorkspaceNotificationsBadgesAndClickSwitch(t *testing.T) {
	fsA, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fsA.Close() })
	fsB, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fsB.Close() })

	urlA, err := url.Parse(fsA.Creds().TeamURL)
	if err != nil {
		t.Fatal(err)
	}
	urlB, err := url.Parse(fsB.Creds().TeamURL)
	if err != nil {
		t.Fatal(err)
	}

	// Configure workspace B with loud prefs on its channels so background messages notify.
	chB := fsB.ChannelIDs()[0]
	fsB.SetPrefs(map[string]any{
		"all_notifications_prefs": fmt.Sprintf(`{"channels":{"%s":{"muted":false,"desktop":"all"}},"global":{"desktop":"all"}}`, chB),
	})

	l, p := poolSetup(t)
	credsA := fsA.Creds()
	credsA.Team, credsA.UserID, credsA.EnterpriseID = "T0E2EAAA", "U0E2EAAA", ""
	credsA.TeamURL, credsA.EnterpriseURL = "https://e2e-a.slack.com/", ""
	credsA.Session = slack.SessionDesktop
	credsA.Cookie = "xoxd-e2e-aaa"
	credsB := fsB.Creds()
	credsB.Team, credsB.UserID, credsB.EnterpriseID = "T0E2EBBB", "U0E2EBBB", ""
	credsB.TeamURL, credsB.EnterpriseURL = "https://e2e-b.slack.com/", ""
	credsB.Session = slack.SessionDesktop
	credsB.Cookie = "xoxd-e2e-bbb"
	keyA, keyB := workspaces.Key(credsA), workspaces.Key(credsB)

	if err := l.ws.Upsert(credsB, "Workspace B"); err != nil {
		t.Fatal(err)
	}

	targets := map[string]*url.URL{keyA: urlA, keyB: urlB}
	var mu sync.Mutex
	builds := map[string]int{}
	build := func(c slack.Creds) session {
		key := workspaces.Key(c)
		mu.Lock()
		builds[key]++
		mu.Unlock()
		s := integBuild(t, l.hub)(c)
		if u := targets[key]; u != nil {
			s.c.HTTP.Transport = rewriteHostRT{base: s.c.HTTP.Transport, target: u}
			s.c.EdgeURL = strings.TrimSuffix(u.String(), "/") + "/api/edge/"
		}
		return s
	}

	home := t.TempDir()
	app := ui.New(ui.Options{ConfigDir: home}, imgcache.New(nil, "", nil))
	bgw := &bgWire{app: app, hub: l.hub, pool: p}
	sink := &fakeBGSink{}
	routes := ui.NewBGRoutes(func(act ui.BGActivation) {
		out, err := bgw.handoff(act.Account, app.Core())
		if err != nil {
			t.Errorf("click handoff failed: %v", err)
			return
		}
		if !out.Taken || out.Attach == nil {
			t.Errorf("click handoff was not taken: %+v", out)
			return
		}
		out.Attach()
	})

	var unreadsMu sync.Mutex
	unreadB := core.UnreadSummary{}
	bgw.mons = newBGMonitors(
		sink, routes, app.BackgroundNotifyGate(), app.NotificationLedger(),
		func(account string, s core.UnreadSummary) {
			app.SetBackgroundUnread(account, s)
			if account == keyB {
				unreadsMu.Lock()
				unreadB = s
				unreadsMu.Unlock()
			}
		},
		app.ClearBackgroundUnread,
		func(key string) {
			app.PurgeNotificationAccount(p.Core(key))
			app.ClearBackgroundUnread(key)
			if bgw.bg != nil {
				bgw.bg.DropClaims(key)
			}
			_ = p.Drop(key)
		},
	)
	p.onRotate = func(c slack.Creds) {
		if bgw.bg != nil {
			bgw.bg.UpdateClaims(c)
		}
	}

	bg, err := newBackgroundSessions(bgDeps{
		Pool:        p,
		Saved:       l.hub.accounts,
		Blocked:     l.hub.blocks,
		Build:       build,
		Prepare:     func(session) {},
		Activate:    func(s session) { s.c.FlushSession() },
		SetRealtime: setSessionRealtime,
		Boot: func(ctx context.Context, s session) error {
			if err := bootSessionCore(ctx, s); err != nil {
				return err
			}
			// Keep fakeslack's team id distinct per server for routing checks.
			s.svc.S.Lock()
			s.svc.S.TeamID = s.c.SessionCreds().Team
			s.svc.S.TeamName = "Workspace B"
			s.svc.S.Unlock()
			return bgw.mons.start(workspaces.Key(s.c.SessionCreds()), s)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	bgw.bg = bg
	t.Cleanup(func() {
		bgw.mons.stopAll()
		_ = bg.Close()
	})

	attach := func(s session) {
		bgw.noteForeground(s)
		app.Attach(s.svc, home)
	}
	bgw.attach = attach
	app.SetSwitchHandoff(bgw.handoff)
	app.SetRealtimeAllowed(bgw.realtimeAllowed)
	app.SetCurrentWorkspaceID(l.hub.liveKey)
	app.SetSwitchAccount(func(slack.Creds) {
		t.Error("SwitchAccount must not be called when promoting a pooled background session")
	})
	app.SetWorkspaceHandlers(
		func() []ui.Workspace {
			return []ui.Workspace{{ID: keyA, Name: "Workspace A"}, {ID: keyB, Name: "Workspace B"}}
		},
		func() {},
		func(id string) {
			if acc, ok := resolveAccount(l.hub.accounts(), id); ok {
				app.SwitchWorkspace(acc.Creds)
			}
		},
	)

	// 1. Sign in and boot Workspace A in the foreground.
	sessA, _, err := l.hub.signIn(build, credsA, true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := sessA.svc.Boot(ctx); err != nil {
		t.Fatalf("boot A: %v", err)
	}
	attach(sessA)

	// 2. Start saved background Workspace B and wait until ready & connected.
	bg.StartSaved()
	waitFor(t, "workspace B ready", func() bool {
		for _, st := range bg.Status() {
			if st.Key == keyB && st.State == BGReady {
				return true
			}
		}
		return false
	})
	coreB := p.Core(keyB)
	if coreB == nil {
		t.Fatal("workspace B core is not pooled")
	}
	waitFor(t, "workspace B websocket connected", func() bool { return coreB.Snapshot().Connected })

	// 3. Inject a realtime message on Workspace B mentioning the viewer.
	const msgTS = "1762900123.000400"
	fsB.Push(map[string]any{
		"type":    "message",
		"channel": chB,
		"user":    "U0OTHERUSER",
		"text":    "hello <@" + coreB.S.SelfID() + "> from B",
		"ts":      msgTS,
	})
	waitFor(t, "background toast for workspace B", func() bool { return len(sink.snapshot()) >= 1 })
	toasts := sink.snapshot()
	toast := toasts[0]
	if toast.Account != keyB || toast.Team != "T0E2EBBB" || toast.Activation.Channel != chB || toast.Activation.TS != msgTS {
		t.Fatalf("unexpected background toast: %+v", toast)
	}
	waitFor(t, "background unread summary for workspace B", func() bool {
		unreadsMu.Lock()
		defer unreadsMu.Unlock()
		return unreadB.Desktop.HasUnreads || unreadB.Desktop.Count > 0 || unreadB.HomeUnread || unreadB.DMUnread
	})

	// 4. Rotate cookie on background Workspace B: persists to workspaces.json,
	// does not touch creds.json, and updates socketClaims.
	p.h.mu.Lock()
	sessB := p.entries[keyB].s
	p.h.mu.Unlock()
	poolRotate(sessB, "xoxd-e2e-bbb-rotated")
	if got, ok := poolStored(l, keyB); !ok || got != "xoxd-e2e-bbb-rotated" {
		t.Fatalf("rotated B cookie = %q (ok %v)", got, ok)
	}
	if got := poolCredsCookie(t, l); got != "xoxd-e2e-aaa" {
		t.Fatalf("creds.json cookie modified by background rotation: %q", got)
	}
	if !bg.HasClaims(sessB.c.SessionCreds()) {
		t.Fatal("socketClaims did not update for rotated B cookie")
	}

	// 5. Click the OS toast: promotes B in-place (zero duplicate build),
	// parks A alive in the pool, and keeps B's core intact.
	if !routes.Activate(ui.BGClick{Account: toast.Account, ID: toast.ID, Team: toast.Team}) {
		t.Fatal("BGRoutes.Activate refused a valid background toast click")
	}
	// Run posted UI closures synchronously on this goroutine using a small drain loop.
	waitFor(t, "click-to-switch promotion to B", func() bool {
		// App has no window loop running here; drain via Post barrier is internal,
		// so test promotion via handoff directly if Post queue isn't drained externally.
		return l.hub.liveKey() == keyB || app.Core() == coreB
	})
	if !p.Has(keyA) {
		t.Fatal("workspace A was not parked in the pool on promotion")
	}
	if sessA.svc.Released() {
		t.Fatal("parked workspace A core was released")
	}
	mu.Lock()
	bBuilds := builds[keyB]
	mu.Unlock()
	if bBuilds != 1 {
		t.Fatalf("workspace B built %d times, want 1 (in-place promotion)", bBuilds)
	}
	// Ledger must already record (chB, msgTS) so promotion cannot duplicate it.
	if !app.NotificationLedger().Shown(ui.WorkspaceAccountFor(coreB), chB, msgTS) {
		t.Fatal("shared notification ledger did not record background toast")
	}
}
