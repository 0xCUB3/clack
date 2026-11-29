package ui

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/desktop"
	"github.com/some-du6e/clack/internal/fakeslack"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/slick"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/taut"
	"github.com/some-du6e/clack/internal/workspaces"
)

// TestBackgroundOSClickSwitchesWorkspaceAndNavigates verifies the full UI
// click-to-switch path through App.NewBGOSSink, BGRoutes, and
// OpenBackgroundNotification: clicking a background workspace's OS toast
// switches to that workspace and navigates directly to the message/thread (or
// Later reminder) once attached, and toggling device Notifications live-gates
// background delivery.
func TestBackgroundOSClickSwitchesWorkspaceAndNavigates(t *testing.T) {
	fsA, cacheA, a := fakeWorkspaceApp(t)
	fsB, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fsB.Close() })
	cacheB := t.TempDir()

	// Install a fake shared OS notifier so this test is platform-independent
	// (macOS go-test runs outside Clack.app where UNUserNotificationCenter is off).
	fake := &bgosNoteFake{}
	a.notify = fake

	if ok, why := a.BackgroundNotificationsAvailable(); !ok {
		t.Fatalf("BackgroundNotificationsAvailable = false (%q), want true with fake notifier", why)
	}

	credsA := fsA.Creds()
	credsA.Team, credsA.UserID, credsA.EnterpriseID = "T0BGAAA1", "U0BGAAA1", ""
	credsB := fsB.Creds()
	credsB.Team, credsB.UserID, credsB.EnterpriseID = "T0BGBBB2", "U0BGBBB2", ""
	keyA, keyB := workspaces.Key(credsA), workspaces.Key(credsB)

	coreA := core.New(slack.New(credsA), store.New(cacheA))
	t.Cleanup(func() { _ = coreA.Close() })
	coreB := core.New(slack.New(credsB), store.New(cacheB))
	t.Cleanup(func() { _ = coreB.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := coreB.Boot(ctx); err != nil {
		t.Fatalf("boot B: %v", err)
	}
	coreB.S.Lock()
	coreB.S.TeamID = credsB.Team
	coreB.S.TeamName = "Beta Workspace"
	coreB.S.Unlock()

	curKey := keyA
	a.SetCurrentWorkspaceID(func() string { return curKey })
	a.SetSwitchAccount(func(slack.Creds) {
		t.Error("SwitchAccount should not run when handoff promotes B")
	})
	a.SetSwitchHandoff(func(target string, live *core.App) (SwitchOutcome, error) {
		if target != keyB {
			return SwitchOutcome{}, nil
		}
		return SwitchOutcome{Taken: true, Attach: func() {
			curKey = keyB
			a.Attach(coreB, cacheB)
			if a.data != nil {
				a.data.start(a)
			}
		}}, nil
	})
	a.SetWorkspaceHandlers(
		func() []Workspace {
			return []Workspace{{ID: keyA, Name: "Alpha"}, {ID: keyB, Name: "Beta Workspace"}}
		},
		func() {},
		func(id string) {
			if id == keyB {
				a.SwitchWorkspace(credsB)
			}
		},
	)

	a.Attach(coreA, cacheA)
	a.data.booted = time.Now() // workspace A has finished booting so handoff is allowed

	// Device Notifications gate follows toggleNotify() live.
	gate := a.BackgroundNotifyGate()
	if !gate() {
		t.Fatal("BackgroundNotifyGate should start true")
	}
	a.toggleNotify()
	if gate() {
		t.Fatal("BackgroundNotifyGate should turn false after toggleNotify")
	}
	a.toggleNotify()
	if !gate() {
		t.Fatal("BackgroundNotifyGate should turn true again")
	}

	routes := NewBGRoutes(a.OpenBackgroundNotification)
	sink, err := a.NewBGOSSink(routes, func(string) bool { return false })
	if err != nil {
		t.Fatalf("NewBGOSSink: %v", err)
	}

	chB := fsB.ChannelIDs()[0]
	const tsB = "1762900555.000100"
	toast := BGToast{
		Account:    keyB,
		ID:         buildNotificationID(credsB.Team, noteTypeMessage, messageNotificationPayload(chB, tsB, "")...),
		GroupID:    buildNotificationID(credsB.Team, noteTypeMessage, chB),
		Title:      "New message in #general",
		Body:       "ping from beta",
		Team:       credsB.Team,
		Workspace:  "Beta Workspace",
		Activation: BGActivation{Account: keyB, Team: credsB.Team, Channel: chB, TS: tsB},
	}
	routes.remember(toast)
	if err := sink.Show(toast); err != nil {
		t.Fatalf("BGOSSink.Show: %v", err)
	}
	notes := fake.all()
	if len(notes) != 1 {
		t.Fatalf("notes shown = %d, want 1", len(notes))
	}

	// Simulate clicking the OS toast while A is open.
	notes[0].Activated(toastActivation{Type: "notification"})
	wsWait(t, a, "switch and navigate to B's message", func() bool {
		return a.Core() == coreB && a.router.Current() == Route("c/"+chB+"/m/"+tsB)
	})

	// Clicking a Later reminder toast for the now-active workspace opens Later.
	savedKey := chB + "-" + tsB
	savedToast := BGToast{
		Account:    keyB,
		ID:         buildNotificationID(credsB.Team, noteTypeSaved, savedKey, "1"),
		Title:      "Reminder due",
		Body:       "check this",
		Team:       credsB.Team,
		Workspace:  "Beta Workspace",
		Activation: BGActivation{Account: keyB, Team: credsB.Team, Channel: chB, TS: tsB, SavedKey: savedKey},
	}
	routes.remember(savedToast)
	if err := sink.Show(savedToast); err != nil {
		t.Fatalf("Show saved toast: %v", err)
	}
	notes = fake.all()
	notes[1].Activated(toastActivation{Type: "notification"})
	wsWait(t, a, "navigate to Later", func() bool {
		return a.router.Current().Page() == "later"
	})
}

// TestBackgroundUnreadsAggregateDockTrayAndSwitcher verifies that background
// workspace unread summaries aggregate into Dock/taskbar/tray counts and
// switcher rows without double-counting the foreground workspace or polluting
// the foreground window title.
func TestBackgroundUnreadsAggregateDockTrayAndSwitcher(t *testing.T) {
	fsA, cacheA, a := fakeWorkspaceApp(t)
	a.notify = &bgosNoteFake{}
	credsA := fsA.Creds()
	credsA.Team, credsA.UserID, credsA.EnterpriseID = "T0UNRAAA", "U0UNRAAA", ""
	keyA := workspaces.Key(credsA)
	const keyB = "T0UNRBBB/U0UNRBBB"
	const keyC = "T0UNRCCC/U0UNRCCC"

	coreA := core.New(slack.New(credsA), store.New(cacheA))
	t.Cleanup(func() { _ = coreA.Close() })
	a.Attach(coreA, cacheA)
	a.data.booted = time.Now() // workspace A has finished booting so handoff is allowed
	a.SetCurrentWorkspaceID(func() string { return keyA })
	a.SetWorkspaceHandlers(
		func() []Workspace {
			return []Workspace{
				{ID: keyA, Name: "Alpha"},
				{ID: keyB, Name: "Beta"},
				{ID: keyC, Name: "Gamma"},
			}
		},
		func() {},
		func(string) {},
	)

	a.SetBackgroundUnread(keyB, core.UnreadSummary{Desktop: core.DesktopUnreads{Count: 3, HasUnreads: true, Bullet: true}, HomeUnread: true})
	a.SetBackgroundUnread(keyC, core.UnreadSummary{Desktop: core.DesktopUnreads{Count: 0, HasUnreads: true, Bullet: true}, HomeUnread: true})
	// Even if a stale entry for the foreground key were passed, desktopUnreads must not double-count it.
	a.SetBackgroundUnread(keyA, core.UnreadSummary{Desktop: core.DesktopUnreads{Count: 99, HasUnreads: true, Bullet: true}})
	a.drain()

	du := a.desktopUnreads()
	if du.Count != 3 || !du.HasUnreads {
		t.Fatalf("desktopUnreads = %+v, want Count=3 HasUnreads=true", du)
	}
	if fg := a.foregroundDesktopUnreads(); fg.Count != 0 {
		t.Fatalf("foregroundDesktopUnreads polluted by background: %+v", fg)
	}
	if state, tip := trayState(du); state != desktop.TrayHighlight || tip != TrayTooltip(3, true) {
		t.Fatalf("trayState = (%v, %q)", state, tip)
	}

	rows := a.workspaceRowsFor(keyA)
	if r, ok := menuRow(rows, "workspace-"+keyB); !ok || r.Right != "3" {
		t.Fatalf("workspace B row = %+v (ok %v), want Right=\"3\"", r, ok)
	}
	if r, ok := menuRow(rows, "workspace-"+keyC); !ok || r.Right != "•" {
		t.Fatalf("workspace C row = %+v (ok %v), want Right=\"•\"", r, ok)
	}
	if r, ok := menuRow(rows, "workspace-"+keyA); !ok || r.Right != "" {
		t.Fatalf("active workspace A row = %+v, want empty Right", r)
	}

	a.ClearBackgroundUnread(keyB)
	a.drain()
	du = a.desktopUnreads()
	if du.Count != 0 || !du.HasUnreads {
		t.Fatalf("after clearing B: desktopUnreads = %+v, want Count=0 HasUnreads=true", du)
	}
	a.ClearBackgroundUnread(keyC)
	a.drain()
	du = a.desktopUnreads()
	if du.Count != 0 || du.HasUnreads {
		t.Fatalf("after clearing C: desktopUnreads = %+v, want zero", du)
	}
}

// TestCrossWorkspaceLedgerDedupAcrossBackgroundAndForeground verifies that a
// notification delivered in the background is suppressed in the foreground
// after promotion (and vice versa), a sink error releases the claim, and
// PurgeNotificationAccount clears claims on sign-out.
func TestCrossWorkspaceLedgerDedupAcrossBackgroundAndForeground(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	creds := fs.Creds()
	creds.Team, creds.UserID, creds.EnterpriseID = "T0DEDUP1", "U0DEDUP1", ""
	key := workspaces.Key(creds)

	c := core.New(slack.New(creds), store.New(cache))
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := c.Boot(ctx); err != nil {
		t.Fatalf("boot: %v", err)
	}
	ch := fs.ChannelIDs()[0]

	failSink := &bgErrSink{err: errors.New("os refused")}
	okSink := &bgFakeSink{}
	ledger := a.NotificationLedger()

	// 1. A sink failure releases the ledger claim so a retry is not suppressed.
	nFail, err := NewBGNotifier(BGSession{Account: key, Core: c, SelfID: c.S.SelfID(), Ledger: ledger}, failSink, nil, bgGateOn())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nFail.Close)
	nFail.deliverDedup(BGToast{Account: key, ID: "id-1", Team: creds.Team}, ch, "1762900001.000100", true)
	if ledger.Shown(WorkspaceAccountFor(c), ch, "1762900001.000100") {
		t.Fatal("failed sink delivery should release its ledger claim")
	}

	// 2. A successful background delivery records in the shared ledger and
	// suppresses a duplicate claim for the same recipient/channel/ts.
	nOK, err := NewBGNotifier(BGSession{Account: key, Core: c, SelfID: c.S.SelfID(), Ledger: ledger}, okSink, nil, bgGateOn())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nOK.Close)
	if !nOK.deliverDedup(BGToast{Account: key, ID: "id-2", Team: creds.Team}, ch, "1762900002.000100", true) {
		t.Fatal("first delivery was unexpectedly suppressed")
	}
	if nOK.deliverDedup(BGToast{Account: key, ID: "id-2", Team: creds.Team}, ch, "1762900002.000100", true) {
		t.Fatal("duplicate delivery for same account/channel/ts should be suppressed")
	}
	if got := len(okSink.toasts()); got != 1 {
		t.Fatalf("sink deliveries = %d, want 1", got)
	}

	// 3. Sign-out purge removes the account's entries.
	if removed := a.PurgeNotificationAccount(c); removed != 1 {
		t.Fatalf("PurgeNotificationAccount removed %d, want 1", removed)
	}
	if ledger.Shown(WorkspaceAccountFor(c), ch, "1762900002.000100") {
		t.Fatal("purged entry still present in ledger")
	}
}

type bgErrSink struct{ err error }

func (s *bgErrSink) Show(BGToast) error { return s.err }

// TestRealtimeAllowedGatePreventsBackendOverride verifies that SetRealtimeAllowed
// prevents backend.start from enabling realtime when the caller's claim gate
// refuses it.
func TestRealtimeAllowedGatePreventsBackendOverride(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	a.opts.NoRealtime = false // normally backend.start would call SetRealtime(true)
	c := core.New(slack.New(fs.Creds()), store.New(cache))
	t.Cleanup(func() { _ = c.Close() })
	a.SetRealtimeAllowed(func(*core.App) bool { return false })
	a.Attach(c, cache)
	a.data.start(a)
	if c.Realtime() {
		t.Fatal("backend.start enabled realtime despite SetRealtimeAllowed returning false")
	}
}

// TestBackgroundNotificationClickQueuedWhileBooting verifies that clicking a
// background notification while the current foreground workspace is still
// booting queues the switch instead of refusing and dropping it, then promotes
// and navigates once the foreground finishes starting.
func TestBackgroundNotificationClickQueuedWhileBooting(t *testing.T) {
	fsA, cacheA, a := fakeWorkspaceApp(t)
	fsB, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fsB.Close() })
	cacheB := t.TempDir()

	credsA := fsA.Creds()
	credsA.Team, credsA.UserID, credsA.EnterpriseID = "T0QAAA1", "U0QAAA1", ""
	credsB := fsB.Creds()
	credsB.Team, credsB.UserID, credsB.EnterpriseID = "T0QBBB2", "U0QBBB2", ""
	keyA, keyB := workspaces.Key(credsA), workspaces.Key(credsB)

	coreA := core.New(slack.New(credsA), store.New(cacheA))
	t.Cleanup(func() { _ = coreA.Close() })
	coreB := core.New(slack.New(credsB), store.New(cacheB))
	t.Cleanup(func() { _ = coreB.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := coreB.Boot(ctx); err != nil {
		t.Fatalf("boot B: %v", err)
	}

	curKey := keyA
	a.SetCurrentWorkspaceID(func() string { return curKey })
	a.SetSwitchAccount(func(slack.Creds) {
		t.Error("SwitchAccount should not run for a pooled promotion")
	})
	a.SetSwitchHandoff(func(target string, live *core.App) (SwitchOutcome, error) {
		if target != keyB {
			return SwitchOutcome{}, nil
		}
		return SwitchOutcome{Taken: true, Attach: func() {
			curKey = keyB
			a.Attach(coreB, cacheB)
			if a.data != nil {
				a.data.start(a)
			}
		}}, nil
	})
	a.SetWorkspaceHandlers(
		func() []Workspace { return []Workspace{{ID: keyA, Name: "A"}, {ID: keyB, Name: "B"}} },
		func() {},
		func(id string) {
			if id == keyB {
				a.SwitchWorkspace(credsB)
			}
		},
	)

	// Attach A while still booting (a.data.booted is zero -> starting() == true).
	a.Attach(coreA, cacheA)
	chB := fsB.ChannelIDs()[0]
	const tsB = "1762900777.000100"

	a.OpenBackgroundNotification(BGActivation{Account: keyB, Team: credsB.Team, Channel: chB, TS: tsB})
	a.drain()
	if a.Core() != coreA {
		t.Fatal("switch should wait while workspace A is still booting")
	}
	if a.bgs.pendingNav == nil || !a.bgs.pendingNav.waitingSwitch {
		t.Fatal("notification click should be queued with waitingSwitch=true while booting")
	}

	// Workspace A finishes booting -> queued switch runs, promotes B, and navigates.
	a.data.booted = time.Now()
	a.runQueuedBGSwitch(a.data)
	wsWait(t, a, "queued click switch and navigate to B", func() bool {
		return a.Core() == coreB && a.router.Current() == Route("c/"+chB+"/m/"+tsB)
	})
}

// TestBackgroundPrivacyFilterFailsClosedWithActivePlugins verifies that
// App.NewBGOSSink allows background toasts when no notification/privacy plugins
// are active, and fails closed without passing background message text to the
// foreground plugin runtime when plugins are starting or when a Taut
// showNotification plugin (such as StreamerMode) or Slick notification filter
// is active.
func TestBackgroundPrivacyFilterFailsClosedWithActivePlugins(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	c := core.New(slack.New(fs.Creds()), store.New(cache))
	t.Cleanup(func() { _ = c.Close() })
	fake := &bgosNoteFake{}
	a.notify = fake
	routes := NewBGRoutes(nil)
	sink, err := a.NewBGOSSink(routes, func(string) bool { return false })
	if err != nil {
		t.Fatalf("NewBGOSSink: %v", err)
	}

	const acct = "T0PRIV1/U0PRIV1"
	mkToast := func(ts, body string) BGToast {
		return BGToast{
			Account:    acct,
			ID:         buildNotificationID("T0PRIV1", noteTypeMessage, messageNotificationPayload("C1", ts, "")...),
			Title:      "New message in #secret",
			Body:       body,
			Team:       "T0PRIV1",
			Workspace:  "Secret Co",
			Activation: BGActivation{Account: acct, Team: "T0PRIV1", Channel: "C1", TS: ts},
		}
	}

	// 1. No active notification plugins -> allowed.
	if err := sink.Show(mkToast("1.1", "allowed body")); err != nil {
		t.Fatalf("Show with no plugins: %v", err)
	}
	if len(fake.all()) != 1 {
		t.Fatalf("notes = %d, want 1 with no plugins active", len(fake.all()))
	}

	// 2. Plugins still starting -> fail closed.
	a.setBGPluginPending()
	if err := sink.Show(mkToast("1.2", "secret while starting")); err != nil {
		t.Fatalf("Show while starting: %v", err)
	}
	if len(fake.all()) != 1 {
		t.Fatalf("notes = %d, want 1 (must fail closed while plugins are starting)", len(fake.all()))
	}

	// 3. Active Taut showNotification plugin (like StreamerMode) -> fail closed
	// and never pass the background message text into the foreground JS runtime.
	tt, err := taut.New(taut.Options{App: c, Dir: t.TempDir(), CredsPath: t.TempDir() + "/creds.json"})
	if err != nil {
		t.Fatalf("taut.New: %v", err)
	}
	t.Cleanup(func() { _ = tt.Close() })
	rt, err := tt.JS()
	if err != nil {
		t.Fatalf("tt.JS: %v", err)
	}
	if _, err := rt.Eval("test.js", `globalThis.__seen = []; globalThis.TautAPI.redux.patchThunk('showNotification', (orig) => (arg) => { globalThis.__seen.push(arg); return orig(arg); });`); err != nil {
		t.Fatalf("patch showNotification: %v", err)
	}
	wsWait(t, a, "showNotification patched", func() bool { return tt.ThunkPatched("showNotification") })
	a.setBGPluginReady(tt, nil)
	if err := sink.Show(mkToast("1.3", "TOP-SECRET-BG-TEXT")); err != nil {
		t.Fatalf("Show with active showNotification plugin: %v", err)
	}
	if len(fake.all()) != 1 {
		t.Fatalf("notes = %d, want 1 (must suppress when showNotification plugin is active)", len(fake.all()))
	}
	v, err := rt.Eval("check.js", `String(globalThis.__seen.length)`)
	if err != nil {
		t.Fatalf("check __seen: %v", err)
	}
	if got := v.String(); got != "0" {
		t.Fatalf("foreground plugin runtime saw %s background toast(s); must never leak across workspaces", got)
	}

	// 4. Clearing plugin state (unpatched / no filters) allows delivery again.
	sl, err := slick.New(slick.Options{Dir: t.TempDir(), Taut: tt})
	if err != nil {
		t.Fatalf("slick.New: %v", err)
	}
	t.Cleanup(func() { _ = sl.Close() })
	a.setBGPluginReady(nil, sl)
	if err := sink.Show(mkToast("1.4", "allowed again")); err != nil {
		t.Fatalf("Show with idle Slick: %v", err)
	}
	if len(fake.all()) != 2 {
		t.Fatalf("notes = %d, want 2 once no notification plugins are active", len(fake.all()))
	}
}

// TestParkedForegroundToastClickRoutesBackToOwningWorkspace verifies that
// clicking an older foreground-issued toast after its workspace was parked in
// the background routes back to that workspace and navigates to the message,
// while replies, buttons, and unparked-account toasts remain safely dropped.
func TestParkedForegroundToastClickRoutesBackToOwningWorkspace(t *testing.T) {
	fsA, cacheA, a := fakeWorkspaceApp(t)
	fsB, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fsB.Close() })
	cacheB := t.TempDir()

	credsA := fsA.Creds()
	credsA.Team, credsA.UserID, credsA.EnterpriseID = "T0PARK1", "U0PARK1", ""
	credsB := fsB.Creds()
	credsB.Team, credsB.UserID, credsB.EnterpriseID = "T0PARK2", "U0PARK2", ""
	keyA, keyB := workspaces.Key(credsA), workspaces.Key(credsB)

	coreA := core.New(slack.New(credsA), store.New(cacheA))
	t.Cleanup(func() { _ = coreA.Close() })
	coreB := core.New(slack.New(credsB), store.New(cacheB))
	t.Cleanup(func() { _ = coreB.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := coreA.Boot(ctx); err != nil {
		t.Fatalf("boot A: %v", err)
	}
	if err := coreB.Boot(ctx); err != nil {
		t.Fatalf("boot B: %v", err)
	}

	curKey := keyA
	parked := map[string]bool{}
	a.SetCurrentWorkspaceID(func() string { return curKey })
	a.SetBackgroundAccountCheck(func(k string) bool { return parked[k] })
	a.SetSwitchAccount(func(slack.Creds) {
		t.Error("SwitchAccount must not run when promoting parked A")
	})
	a.SetSwitchHandoff(func(target string, live *core.App) (SwitchOutcome, error) {
		if target == keyA && parked[keyA] {
			delete(parked, keyA)
			parked[keyB] = true
			return SwitchOutcome{Taken: true, Attach: func() {
				curKey = keyA
				a.Attach(coreA, cacheA)
				if a.data != nil {
					a.data.start(a)
				}
			}}, nil
		}
		return SwitchOutcome{}, nil
	})
	a.SetWorkspaceHandlers(
		func() []Workspace { return []Workspace{{ID: keyA, Name: "A"}, {ID: keyB, Name: "B"}} },
		func() {},
		func(id string) {
			if id == keyA {
				a.SwitchWorkspace(credsA)
			}
		},
	)

	// Workspace A is open and issues a foreground toast.
	a.Attach(coreA, cacheA)
	chA := fsA.ChannelIDs()[0]
	const tsA = "1762900888.000100"
	noteA := a.messageNote(chA, tsA, "")
	btnRan := 0
	noteA.Buttons = []noteButton{{Content: "Mark read", Do: func() { btnRan++ }}}

	// Switch to B and mark A as parked alive in the pool.
	curKey = keyB
	parked[keyA] = true
	a.Attach(coreB, cacheB)
	a.data.booted = time.Now()

	// Replies and action buttons on parked A's older toast must stay dropped.
	a.toastActivated(noteA, toastActivation{Type: "reply", Channel: chA, MessageID: tsA, NotificationID: noteA.ID, Reply: "nope"})
	a.toastActivated(noteA, toastActivation{Type: "action", Index: 0})
	a.drain()
	if btnRan != 0 || a.Core() != coreB {
		t.Fatalf("reply/action on parked toast ran unexpectedly: btnRan=%d openCore=%v", btnRan, a.Core() == coreB)
	}

	// Clicking the body of parked A's older toast routes back to A and opens the message.
	a.toastActivated(noteA, toastActivation{Type: "notification", Channel: chA, MessageID: tsA, NotificationID: noteA.ID})
	wsWait(t, a, "switch back to parked A and navigate", func() bool {
		return a.Core() == coreA && a.router.Current() == Route("c/"+chA+"/m/"+tsA)
	})
}

// TestBackgroundPrivacyDoesNotFailOpenDuringSwitch exercises a real workspace
// switch/handoff sequence while a Taut showNotification privacy plugin (such as
// StreamerMode) is active on the outgoing workspace, and verifies that no
// background toast leaks during detachTaut, between detach and Attach, or while
// the incoming workspace's plugins are still starting.
func TestBackgroundPrivacyDoesNotFailOpenDuringSwitch(t *testing.T) {
	fsA, cacheA, a := fakeWorkspaceApp(t)
	fsB, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fsB.Close() })
	cacheB := t.TempDir()

	fake := &bgosNoteFake{}
	a.notify = fake
	sink, err := a.NewBGOSSink(NewBGRoutes(nil), func(string) bool { return false })
	if err != nil {
		t.Fatalf("NewBGOSSink: %v", err)
	}

	credsA := fsA.Creds()
	credsA.Team, credsA.UserID, credsA.EnterpriseID = "T0SWAAA1", "U0SWAAA1", ""
	credsB := fsB.Creds()
	credsB.Team, credsB.UserID, credsB.EnterpriseID = "T0SWBBB2", "U0SWBBB2", ""
	keyA, keyB := workspaces.Key(credsA), workspaces.Key(credsB)

	coreA := core.New(slack.New(credsA), store.New(cacheA))
	t.Cleanup(func() { _ = coreA.Close() })
	coreB := core.New(slack.New(credsB), store.New(cacheB))
	t.Cleanup(func() { _ = coreB.Close() })

	// Start workspace A with an active Taut showNotification privacy patch.
	a.Attach(coreA, cacheA)
	a.data.app = a
	a.data.booted = time.Now()
	ttA, err := taut.New(taut.Options{App: coreA, Dir: t.TempDir(), CredsPath: t.TempDir() + "/creds.json"})
	if err != nil {
		t.Fatalf("taut.New A: %v", err)
	}
	t.Cleanup(func() { _ = ttA.Close() })
	rtA, err := ttA.JS()
	if err != nil {
		t.Fatalf("ttA.JS: %v", err)
	}
	if _, err := rtA.Eval("streamer.js", `globalThis.TautAPI.redux.patchThunk('showNotification', (orig) => (arg) => orig(arg));`); err != nil {
		t.Fatalf("patch showNotification A: %v", err)
	}
	wsWait(t, a, "A showNotification patched", func() bool { return ttA.ThunkPatched("showNotification") })
	a.data.installTaut(a, ttA, nil)

	const bgAcct = "T0SWBG3/U0SWBG3"
	mkBGToast := func(ts, body string) BGToast {
		return BGToast{
			Account:    bgAcct,
			ID:         buildNotificationID("T0SWBG3", noteTypeMessage, messageNotificationPayload("C1", ts, "")...),
			Title:      "New message in #private",
			Body:       body,
			Team:       "T0SWBG3",
			Workspace:  "Private BG",
			Activation: BGActivation{Account: bgAcct, Team: "T0SWBG3", Channel: "C1", TS: ts},
		}
	}

	// Sanity: before switch, active privacy plugin suppresses background toast.
	if err := sink.Show(mkBGToast("1.0", "SECRET-BEFORE-SWITCH")); err != nil {
		t.Fatalf("Show before switch: %v", err)
	}
	if got := len(fake.all()); got != 0 {
		t.Fatalf("before switch: %d notes leaked, want 0", got)
	}

	// Real switchAccount -> handOff -> releaseForeground -> detachTaut -> Attach(B).
	// Probe background toast delivery right inside out.Attach BEFORE Attach(B) runs
	// (the exact window after detachTaut and before the new session's plugins settle).
	leakedDuringHandoff := -1
	leakedRightAfterAttach := -1
	a.SetSwitchAccount(func(slack.Creds) {
		t.Error("SwitchAccount should not run on a taken handoff")
	})
	a.SetSwitchHandoff(func(target string, live *core.App) (SwitchOutcome, error) {
		if target != keyB || live != coreA {
			t.Fatalf("handoff got (%q, %p), want (%q, %p)", target, live, keyB, coreA)
		}
		return SwitchOutcome{Taken: true, Attach: func() {
			// Window 1: detachTaut has already run inside releaseForeground,
			// and coreB has not attached or started plugins yet.
			if err := sink.Show(mkBGToast("2.0", "SECRET-BETWEEN-DETACH-AND-ATTACH")); err != nil {
				t.Errorf("Show between detach and attach: %v", err)
			}
			leakedDuringHandoff = len(fake.all())

			a.Attach(coreB, cacheB)
			// Window 2: coreB attached, before its plugin runtime has settled.
			if err := sink.Show(mkBGToast("3.0", "SECRET-BEFORE-NEW-PLUGINS-SETTLE")); err != nil {
				t.Errorf("Show before B plugins settle: %v", err)
			}
			leakedRightAfterAttach = len(fake.all())
		}}, nil
	})
	a.SetCurrentWorkspaceID(func() string { return keyA })

	a.switchAccount(credsB)

	if leakedDuringHandoff != 0 {
		t.Fatalf("fail-open privacy leak between detachTaut and Attach: %d toast(s) escaped", leakedDuringHandoff)
	}
	if leakedRightAfterAttach != 0 {
		t.Fatalf("fail-open privacy leak after Attach before new plugins settled: %d toast(s) escaped", leakedRightAfterAttach)
	}

	// Once workspace B starts with an isolated clean plugin home (no privacy
	// plugins enabled), plugins settle and background toasts resume cleanly.
	t.Setenv("CLACK_HOME", t.TempDir())
	a.data.start(a)
	wsWait(t, a, "workspace B plugins settled", func() bool {
		blocked, _ := a.bgNotificationFiltersBlocked()
		return !blocked
	})
	if err := sink.Show(mkBGToast("4.0", "ALLOWED-AFTER-CLEAN-SETTLE")); err != nil {
		t.Fatalf("Show after B plugins settled cleanly: %v", err)
	}
	if got := len(fake.all()); got != 1 {
		t.Fatalf("after clean settle: notes = %d, want 1", got)
	}
}
