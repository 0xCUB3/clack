package ui

import (
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/slick"
	"github.com/some-du6e/clack/internal/taut"
	"github.com/some-du6e/clack/internal/ui/blockkit"
	"github.com/some-du6e/clack/internal/ui/composer"
	"github.com/some-du6e/clack/internal/ui/messages"
	"github.com/some-du6e/clack/internal/ui/richview"
	"github.com/some-du6e/clack/internal/workspaces"
)

// Background workspaces: a signed-in account whose core keeps running after
// the window stops showing it.
//
// Detaching the foreground does the UI half of stop(): the window's event
// subscription, presence tickles, Taut and Slick (their runtime closes off
// the UI goroutine), Blockkit, the global readers the window installed for
// this core (member reads, huddle rooms, the expander), and the per-core
// caches the UI keeps. It does not release the core, stop its traffic, or
// touch Boot: the caller gets the core back and owns it from then on.
//
// Everything here runs on the UI goroutine (App methods). The detach handler
// and the lifecycle callback are opt-in: with no handler set, detach refuses.

// WorkspaceKey is the key a workspace is kept under: workspaces.Key of the
// core's credentials (TEAM/USER, or ENTERPRISE/TEAM/USER on a Grid org).
func WorkspaceKey(c *core.App) string {
	if c == nil || c.C == nil {
		return ""
	}
	return workspaces.Key(c.C.Creds)
}

// BackgroundKind is what happened to a workspace's attachment.
type BackgroundKind int

const (
	// BackgroundAttached: the core is registered as a background workspace.
	BackgroundAttached BackgroundKind = iota + 1
	// BackgroundDetached: the workspace left the window (DetachForeground) or
	// the registry (DetachBackground). The caller owns the core from then on.
	BackgroundDetached
)

// BackgroundEvent is one lifecycle change, delivered synchronously on the UI
// goroutine (nothing is dropped: the callback must not block).
type BackgroundEvent struct {
	Kind BackgroundKind
	Key  string
}

// bgSessions is the App's background registry and its opt-in callbacks.
type bgSessions struct {
	cores     map[string]*core.App
	detach    func(key string, c *core.App) error
	handoff   SwitchHandoff
	rtAllow   func(*core.App) bool
	hasParked func(key string) bool // reports whether key is parked alive in the caller's pool
	events    func(BackgroundEvent)
	// waiting is the one detach queued until the open workspace has started
	// (DetachForegroundWhenReady); nil when none is queued.
	waiting *bgWait

	notifyMu      sync.Mutex // guards lazy initialization of App.notify
	notifyAllowed atomic.Bool

	pluginMu    sync.RWMutex
	pluginTaut  *taut.Taut
	pluginSlick *slick.Slick
	pluginState bgPluginState

	ledgerMu sync.Mutex
	ledger   *Ledger

	unreadMu sync.Mutex
	unreads  map[string]core.UnreadSummary // background account key -> latest unread summary

	pendingNav *pendingBGNav // click target waiting for switch/boot/attach
}

// SetBackgroundAccountCheck registers a predicate reporting whether account key
// is currently parked alive in the background pool, so clicking an older
// foreground-issued toast for that parked account can route back to it safely.
func (a *App) SetBackgroundAccountCheck(f func(key string) bool) {
	a.bgs.hasParked = f
}

// bgPluginState tracks whether the foreground workspace's notification/privacy
// plugin state is known and settled. Detach and startup transitions fail closed
// so a background toast can never slip past StreamerMode or a Slick filter
// while workspaces are switching or plugins are initializing.
type bgPluginState uint8

const (
	bgPluginsNone     bgPluginState = iota // before any foreground session has started plugins
	bgPluginsPending                       // foreground session is starting or loading enabled plugins (fail closed)
	bgPluginsDetached                      // foreground detached or switching; next session's filters unknown (fail closed)
	bgPluginsReady                         // active foreground session's enabled plugins have finished starting
)

func (a *App) setBGPluginPending() {
	a.bgs.pluginMu.Lock()
	a.bgs.pluginTaut = nil
	a.bgs.pluginSlick = nil
	a.bgs.pluginState = bgPluginsPending
	a.bgs.pluginMu.Unlock()
}

func (a *App) setBGPluginDetached() {
	a.bgs.pluginMu.Lock()
	a.bgs.pluginTaut = nil
	a.bgs.pluginSlick = nil
	a.bgs.pluginState = bgPluginsDetached
	a.bgs.pluginMu.Unlock()
}

func (a *App) setBGPluginReady(t *taut.Taut, s *slick.Slick) {
	a.bgs.pluginMu.Lock()
	a.bgs.pluginTaut = t
	a.bgs.pluginSlick = s
	a.bgs.pluginState = bgPluginsReady
	a.bgs.pluginMu.Unlock()
}

// bgNotificationFiltersBlocked reports whether active, starting, or switching
// foreground notification/privacy plugin state requires suppressing background
// OS toasts rather than bypassing user privacy filters or leaking another
// workspace's text into the foreground plugin runtime. Safe from any goroutine.
func (a *App) bgNotificationFiltersBlocked() (bool, string) {
	if a == nil {
		return true, "no app"
	}
	a.bgs.pluginMu.RLock()
	t, s, st := a.bgs.pluginTaut, a.bgs.pluginSlick, a.bgs.pluginState
	a.bgs.pluginMu.RUnlock()
	switch st {
	case bgPluginsPending:
		return true, "foreground plugins are still starting"
	case bgPluginsDetached:
		return true, "workspace is switching; privacy plugins have not settled"
	}
	if s.HasNotificationFilters() {
		return true, "active Slick notification filter"
	}
	if t != nil && t.ThunkPatched("showNotification") {
		return true, "active Taut showNotification plugin"
	}
	return false, ""
}

// SetBackgroundUnread records the latest unread summary for a background
// workspace and refreshes the Dock badge, taskbar overlay, tray icon, and
// workspace switcher. Safe from any goroutine.
func (a *App) SetBackgroundUnread(account string, s core.UnreadSummary) {
	if account == "" {
		return
	}
	a.bgs.unreadMu.Lock()
	if a.bgs.unreads == nil {
		a.bgs.unreads = map[string]core.UnreadSummary{}
	}
	prev, existed := a.bgs.unreads[account]
	a.bgs.unreads[account] = s
	a.bgs.unreadMu.Unlock()
	if existed && prev.Desktop == s.Desktop && prev.HomeUnread == s.HomeUnread && prev.DMUnread == s.DMUnread {
		return
	}
	a.Post(func() {
		a.updateDock()
		a.Invalidate()
	})
}

// ClearBackgroundUnread removes a background workspace's unread summary (on
// promotion to foreground, sign-out, auth failure, or shutdown) and refreshes
// the desktop badges. Safe from any goroutine.
func (a *App) ClearBackgroundUnread(account string) {
	if account == "" {
		return
	}
	a.bgs.unreadMu.Lock()
	_, existed := a.bgs.unreads[account]
	delete(a.bgs.unreads, account)
	a.bgs.unreadMu.Unlock()
	if !existed {
		return
	}
	a.Post(func() {
		a.updateDock()
		a.Invalidate()
	})
}

// backgroundUnread returns the cached unread summary for account, if any.
func (a *App) backgroundUnread(account string) (core.UnreadSummary, bool) {
	a.bgs.unreadMu.Lock()
	defer a.bgs.unreadMu.Unlock()
	s, ok := a.bgs.unreads[account]
	return s, ok
}

// backgroundUnreadTotals aggregates mentions and unread presence across all
// background workspaces, excluding skipKey (the active foreground workspace).
func (a *App) backgroundUnreadTotals(skipKey string) (mentions int, hasUnreads bool) {
	a.bgs.unreadMu.Lock()
	defer a.bgs.unreadMu.Unlock()
	for k, s := range a.bgs.unreads {
		if k == skipKey {
			continue
		}
		mentions += s.Desktop.Count
		if s.Desktop.HasUnreads || s.HomeUnread || s.DMUnread {
			hasUnreads = true
		}
	}
	return mentions, hasUnreads
}

// pendingBGNav holds a background notification click target until the target
// workspace attaches and applies its snapshot. waitingSwitch is true when the
// click arrived while the current foreground workspace was still booting, so
// the switch itself waits until the foreground finishes starting.
type pendingBGNav struct {
	act           BGActivation
	at            time.Time
	waitingSwitch bool
}

const pendingBGNavTTL = 30 * time.Second

// syncNotifyGate updates the atomic notification gate read by background
// monitors. Call on the UI goroutine whenever prefs.Notifications changes.
func (a *App) syncNotifyGate() {
	a.bgs.notifyAllowed.Store(a.noteGate())
}

// BackgroundNotifyGate returns a concurrency-safe gate reflecting the device's
// Notifications setting and non-inert state.
func (a *App) BackgroundNotifyGate() func() bool {
	return a.bgs.notifyAllowed.Load
}

// OpenBackgroundNotification brings Clack forward and opens act's target:
// immediately if act.Account is already the open workspace, queued if the
// current workspace is still booting, or after switching to act.Account via
// the workspace switch handler. Safe from any goroutine.
func (a *App) OpenBackgroundNotification(act BGActivation) {
	if act.Account == "" {
		return
	}
	a.Post(func() {
		if a.winLive.Load() != nil {
			a.Raise()
		}
		if a.isOpenAccount(act.Account) {
			a.bgs.pendingNav = nil
			a.openBGActivation(act)
			return
		}
		if a.data != nil && a.data.starting() {
			a.bgs.pendingNav = &pendingBGNav{act: act, at: time.Now(), waitingSwitch: true}
			return
		}
		a.bgs.pendingNav = &pendingBGNav{act: act, at: time.Now()}
		a.requestSwitch(act.Account)
	})
}

// runQueuedBGSwitch starts a background notification switch that was queued
// while b was still starting. Call on the UI goroutine whenever b's starting
// conditions clear (booted, installTaut, startDeferredTaut).
func (a *App) runQueuedBGSwitch(b *backend) {
	if a.data != b || b == nil || b.starting() {
		return
	}
	p := a.bgs.pendingNav
	if p == nil || !p.waitingSwitch {
		return
	}
	if time.Since(p.at) > pendingBGNavTTL {
		a.bgs.pendingNav = nil
		return
	}
	p.waitingSwitch = false
	if a.isOpenAccount(p.act.Account) {
		a.bgs.pendingNav = nil
		a.openBGActivation(p.act)
		return
	}
	a.requestSwitch(p.act.Account)
}

func (a *App) isOpenAccount(account string) bool {
	if account == "" {
		return false
	}
	if a.data != nil && a.data.core != nil && WorkspaceKey(a.data.core) == account {
		return true
	}
	return a.currentWorkspaceID() == account
}

func (a *App) consumePendingBGNav(b *backend) bool {
	p := a.bgs.pendingNav
	if p == nil || p.waitingSwitch || b == nil || b.core == nil {
		return false
	}
	if time.Since(p.at) > pendingBGNavTTL {
		a.bgs.pendingNav = nil
		return false
	}
	if WorkspaceKey(b.core) != p.act.Account && a.currentWorkspaceID() != p.act.Account {
		return false
	}
	a.bgs.pendingNav = nil
	a.openBGActivation(p.act)
	return true
}

func (a *App) openBGActivation(act BGActivation) {
	if act.SavedKey != "" {
		if sch, sts, ok := core.ParseSavedItemID(act.SavedKey); ok {
			a.openSavedForLater(sch, sts, act.ThreadTS)
			return
		}
	}
	if act.Channel == "" {
		return
	}
	a.withVia("a background notification's click", func() {
		a.notificationClicked(act.Channel, act.TS, act.ThreadTS, "")
	})
}

// NotificationLedger returns the App's shared cross-workspace notification
// dedup ledger, initializing it on first use. Safe from any goroutine.
func (a *App) NotificationLedger() *Ledger {
	a.bgs.ledgerMu.Lock()
	defer a.bgs.ledgerMu.Unlock()
	if a.bgs.ledger == nil {
		a.bgs.ledger = NewLedger(LedgerLimit)
	}
	return a.bgs.ledger
}

// PurgeNotificationAccount removes all notification dedup entries claimed by
// core c's account (used when an account signs out). Safe from any goroutine.
func (a *App) PurgeNotificationAccount(c *core.App) int {
	if c == nil {
		return 0
	}
	return a.NotificationLedger().PurgeAccount(WorkspaceAccountFor(c))
}

// bgWait is a queued detach and where its result goes.
type bgWait struct {
	key  string
	done func(*core.App, error)
}

var (
	errNoDetachHandler = errors.New("no detach handler set: the caller decides what happens to a detached workspace")
	errDetachBooting   = errors.New("the workspace is still starting (booting or its plugins): detach it once it has loaded")
	errNoForeground    = errors.New("no workspace is open")
	errNotForeground   = errors.New("that key isn't the open workspace")
	errBgKeyMismatch   = errors.New("the background key doesn't match the core's workspace key")
	errBgDuplicate     = errors.New("a background workspace has that key already")
	errBgIsForeground  = errors.New("the open workspace can't also be a background one")
	errBgNoCore        = errors.New("no core to attach")
	errNoBackgroundKey = errors.New("no background workspace has that key")
	errDetachQueued    = errors.New("a detach is already waiting for the open workspace to start")
	errDetachSwitched  = errors.New("the workspace ended before its queued detach ran")
	errSwitchBooting   = errors.New("the open workspace is still starting: try the switch again once it has loaded")
)

// SwitchHandoff is the caller's pre-teardown step for a switch to another
// workspace (SetSwitchHandoff). target is the workspaces key the switch goes
// to; live is the open core, nil on the sign-in card with no session open.
//
// It runs on the UI goroutine, synchronously, before anything is torn down,
// so nothing else in the window can run between the decision and the act. It
// must not block for long, must not call Attach itself, and must not call
// the switch (SwitchAccount): see SwitchOutcome.
type SwitchHandoff func(target string, live *core.App) (SwitchOutcome, error)

// SwitchOutcome says what a SwitchHandoff did with the open session.
//
//   - Taken false, error nil: nothing was moved. The switch goes on as it
//     always did: the open session is stopped and SwitchAccount runs.
//   - Taken true, error nil: the caller now owns live (parked, still running)
//     and has promoted target. The window lets go of live WITHOUT stopping it,
//     then calls Attach on the UI goroutine to show target. SwitchAccount is
//     not called: it would sign in a second client for target. Attach is
//     required; with no open core (live nil) it is the whole step.
//   - An error (Taken ignored): the switch is refused. The open session is
//     untouched, SwitchAccount is not called, and the error text is shown.
//     Write it for the user.
type SwitchOutcome struct {
	Taken  bool
	Attach func()
}

// SetSwitchHandoff sets the pre-teardown hook of a switch. Without one, a
// switch stops the open session and calls SwitchAccount as before.
func (a *App) SetSwitchHandoff(f SwitchHandoff) {
	a.bgs.handoff = f
}

// SetRealtimeAllowed sets an optional gate checked before the foreground
// backend enables Slack's realtime websocket (for example, to enforce
// background identity claims when attaching or promoting a session).
func (a *App) SetRealtimeAllowed(f func(*core.App) bool) {
	a.bgs.rtAllow = f
}

// SetDetachHandler sets the caller's decision point for DetachForeground. It
// is called with the key and the core before anything is torn down; an error
// keeps the workspace open exactly as it was.
func (a *App) SetDetachHandler(f func(key string, c *core.App) error) {
	a.bgs.detach = f
}

// SetBackgroundEvents sets the lifecycle callback (see BackgroundEvent).
func (a *App) SetBackgroundEvents(f func(BackgroundEvent)) {
	a.bgs.events = f
}

func (s *bgSessions) emit(e BackgroundEvent) {
	if s.events != nil {
		s.events(e)
	}
}

// DetachForeground ends the open workspace's window attachment and returns its
// core, still running. It fails closed: no handler, a key that isn't the open
// workspace, a workspace still booting, or Taut or the plugins still starting
// all refuse, and a refusal changes nothing. The handler runs before teardown;
// its error also changes nothing. Afterwards the window shows the sign-in
// card, as after a sign-out, and the route is dropped as on a switch.
func (a *App) DetachForeground(key string) (*core.App, error) {
	b := a.data
	switch {
	case b == nil:
		return nil, errNoForeground
	case key != WorkspaceKey(b.core):
		return nil, errNotForeground
	case a.bgs.detach == nil:
		return nil, errNoDetachHandler
	case b.booted.IsZero(), b.tautStarting, b.tautDeferJS:
		return nil, errDetachBooting
	}
	if err := a.bgs.detach(key, b.core); err != nil {
		return nil, err
	}
	return a.releaseForeground(key), nil
}

// releaseForeground ends the open workspace's window attachment and leaves its
// core running: the window half of DetachForeground, after its checks. The
// caller checked that a session is open.
func (a *App) releaseForeground(key string) *core.App {
	b := a.data
	b.detachUI(a)
	a.closeInspectSession() // the session's views, as endSession closes them
	a.closeVideos()
	composer.CloseClips()
	a.CloseSplit()
	a.data = nil
	a.resetSessionViews(false) // the route, recents and pane go, as on a switch
	a.beginSwitch("")          // the opening state, not the sign-in card: the next session attaches over it
	a.bgs.emit(BackgroundEvent{Kind: BackgroundDetached, Key: key})
	a.Invalidate()
	return b.core
}

// DetachForegroundWhenReady is DetachForeground for a workspace that may still
// be starting: when it can't detach yet, the detach waits (one at a time) for
// its boot to finish, and done gets the core or the reason it didn't detach. A
// workspace that ends before that gives done errDetachSwitched, so a switch
// never waits on a boot that won't finish.
func (a *App) DetachForegroundWhenReady(key string, done func(*core.App, error)) {
	b := a.data
	if b == nil || key != WorkspaceKey(b.core) || a.bgs.detach == nil || !b.starting() {
		c, err := a.DetachForeground(key)
		done(c, err)
		return
	}
	if a.bgs.waiting != nil {
		done(nil, errDetachQueued)
		return
	}
	a.bgs.waiting = &bgWait{key: key, done: done}
}

// starting reports whether the workspace is still coming up: its boot, or its
// Taut runtime (the window's plugins), has not finished.
func (b *backend) starting() bool {
	return b.booted.IsZero() || b.tautStarting || b.tautDeferJS
}

// runQueuedDetach runs a queued detach once b (the open workspace) has booted.
// backend's boot calls it; nothing runs for a different session.
func (a *App) runQueuedDetach(b *backend) {
	w := a.bgs.waiting
	if w == nil || a.data != b {
		return
	}
	a.bgs.waiting = nil
	c, err := a.DetachForeground(w.key)
	w.done(c, err)
}

// failWaitingDetach fails a queued detach when its workspace is gone. The
// session's views are reset on every end (a switch, a sign-in, a detach).
func (a *App) failWaitingDetach() {
	if w := a.bgs.waiting; w != nil {
		a.bgs.waiting = nil
		w.done(nil, errDetachSwitched)
	}
}

// detachUI is stop()'s UI half without the core's: it leaves every UI global
// and per-core cache that points at this core, and hands the Taut runtime to a
// background close (plugins' stop hooks can be slow, as in stop).
func (b *backend) detachUI(a *App) {
	a.tickler.CompareAndSwap(b.core, nil)
	if b.unsub != nil {
		b.unsub()
	}
	if b.cancel != nil {
		b.cancel()
	}
	s, t := b.slick, b.taut
	b.detachTaut()
	b.stopBlockkit()
	uninstallMemberRead(b.core)
	b.core.SetSelected("")        // the window's open conversation: none once the window lets go
	b.core.SetOpenFilesSaver(nil) // the window's open-files prefs are not the background's to write
	b.core.SetHuddleChannels(nil) // the huddle UI's rooms are the window's, not the background's
	richview.SetExpander(nil)     // the stores the views read: back to the process's own
	messages.ForgetCore(b.core)
	blockkit.ForgetCore(b.core)
	composer.ForgetCore(b.core)
	forgetCreditNames(b.core.S)
	go closeTaut(s, t)
}

// AttachBackground registers c as a background workspace under key, which must
// be c's WorkspaceKey and must not be the open workspace's or another
// background's key. c stays the caller's: the registry only names it.
func (a *App) AttachBackground(key string, c *core.App) error {
	switch {
	case c == nil:
		return errBgNoCore
	case key == "" || key != WorkspaceKey(c):
		return errBgKeyMismatch
	case a.data != nil && WorkspaceKey(a.data.core) == key:
		return errBgIsForeground
	}
	if _, ok := a.bgs.cores[key]; ok {
		return errBgDuplicate
	}
	if a.bgs.cores == nil {
		a.bgs.cores = map[string]*core.App{}
	}
	a.bgs.cores[key] = c
	a.bgs.emit(BackgroundEvent{Kind: BackgroundAttached, Key: key})
	return nil
}

// DetachBackground removes key from the background registry and returns its
// core, still running. The caller owns the core from then on.
func (a *App) DetachBackground(key string) (*core.App, error) {
	c, ok := a.bgs.cores[key]
	if !ok {
		return nil, errNoBackgroundKey
	}
	delete(a.bgs.cores, key)
	a.bgs.emit(BackgroundEvent{Kind: BackgroundDetached, Key: key})
	return c, nil
}

// BackgroundKeys lists the background workspaces' keys, sorted.
func (a *App) BackgroundKeys() []string {
	keys := make([]string, 0, len(a.bgs.cores))
	for k := range a.bgs.cores {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
