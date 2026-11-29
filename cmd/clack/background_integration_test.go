package main

// Integration tests for main.go's background wiring: the switch hook, the
// startup gate, the bounded shutdown, and the orchestrator over the real pool.
// Real hubs, pools and cores (no network, nothing booted against Slack).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/desktop"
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
	m := newBGMonitors(nil, nil, nil)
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
	return session{c: cl, svc: core.New(cl, store.New(t.TempDir())), creds: c}
}

func TestBGNotifyRoutableStaysClosed(t *testing.T) {
	ok, why := bgNotifyRoutable()
	if ok {
		t.Fatal("background sessions must stay off until the click route is verified")
	}
	if !strings.Contains(why, "click") {
		t.Fatalf("the reason should name the click route, got %q", why)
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

func TestBGSinkWithoutOSRouteShowsNothing(t *testing.T) {
	s := &bgOSSink{shown: map[string][]ui.BGActivation{}}
	err := s.Show(ui.BGToast{ID: "x", Activation: ui.BGActivation{Account: "T1/U1", Team: "T1"}})
	if !errors.Is(err, errBGNoOSRoute) {
		t.Fatalf("no OS route should refuse the toast, got %v", err)
	}
	if len(s.shown) != 0 {
		t.Fatal("a toast that wasn't shown must not be recorded for a click")
	}
}

func TestBGClickResolvesOnlyToOneAccount(t *testing.T) {
	s := &bgOSSink{shown: map[string][]ui.BGActivation{}}
	s.shown["one"] = []ui.BGActivation{{Account: "T1/U1", Team: "T1", Channel: "C1", TS: "1.0"}}
	s.shown["two"] = []ui.BGActivation{{Account: "T1/U1", Team: "T1"}, {Account: "T2/U2", Team: "T2"}}

	c, ok := s.clickFor("one")
	if !ok || c.Account != "T1/U1" || c.Team != "T1" || c.ID != "one" {
		t.Fatalf("a single-account toast should resolve to that account, got %+v %v", c, ok)
	}
	if _, ok := s.clickFor("two"); ok {
		t.Fatal("a toast shown for two accounts must route nowhere")
	}
	if _, ok := s.clickFor("missing"); ok {
		t.Fatal("an unknown toast must route nowhere")
	}
	// the registry never issued these, so nothing is opened
	routed := 0
	routes := ui.NewBGRoutes(func(ui.BGActivation) { routed++ })
	if routeBGClick(s, routes, desktop.UserNotificationEvent{ID: "one", Kind: "click"}) || routed != 0 {
		t.Fatal("a click the registry didn't issue must not open anything")
	}
}

func TestMoveMonitorsGivesWindowMonitorToItsAccount(t *testing.T) {
	m, cfgs, mons := bgTestMons(t)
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
	if len(*cfgs) != 2 || (*cfgs)[1].Account != "T1/U1" {
		t.Fatalf("the parked session should get a monitor, got %d starts", len(*cfgs))
	}
	m.stopAll()
}
