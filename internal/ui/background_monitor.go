package ui

import (
	"context"
	"errors"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/some-du6e/clack/internal/core"
)

// The background monitor is one account's event pump for the background
// notifier (background_notifications.go). It runs with no window:
//
//   - Subscription: one core.Subscribe per account. The pump reads that
//     account's events in order and never reads another account's.
//   - Dispatch: a message, a finished stream (update with StreamDone, and
//     only under defer_notification_3p_streaming, as the window does) and a
//     dnd_override go to the notifier's serial queue in arrival order. Every
//     other event is left to the core.
//   - LoadDND: asked once at start, off the pump, so a slow dnd.info never
//     holds back a message. core keeps the answer current after that.
//   - Unread: a change that can move the account's counts asks for a
//     summary. Summaries are computed on the summary goroutine, coalesced
//     (one pending at a time), and handed to OnUnread there. Nothing on the
//     window's goroutine is touched.
//   - auth_failed: marks this account only. The account's subscription and
//     notifier are closed and OnLifecycle gets BGAccountSignedOut. No other
//     account's monitor is touched.
//   - Stop: unsubscribes, closes the notifier (cancelling its lookups), and
//     cancels the LoadDND and summary work. Stop waits for the pump to exit.
//
// Followed-thread replies ("desktop_notification") and Later reminders
// ("saved" with name "due") are decided by background_events.go, with the
// account's own rules. Resync (events dropped on overflow) is conservative:
// nothing is replayed or invented, and OnLifecycle gets a Gap notice.
//
// Handoff: Handoff stops the pump and moves the notifier's shown, held and
// ignored state into a BGHandoff; StartBGMonitorFrom starts a successor on
// the same account from it. It does not move state into the foreground window,
// whose backend is not reachable from here.

// bgStreamingExperiment is the experiment that defers a streamed message's
// notification to the stream's end (backend.go, the window's "update" case).
const bgStreamingExperiment = "defer_notification_3p_streaming"

// bgLoadDNDTimeout bounds the start-up dnd.info read.
const bgLoadDNDTimeout = 15 * time.Second

// bgUnreadEvents are the event types that can move the account's unread
// counts or conversations (a summary is asked for after each).
var bgUnreadEvents = map[string]bool{
	"message": true, "update": true, "marked": true, "counts": true,
	"conv": true, "conv_removed": true, "resync": true,
}

// bgDecider is the notifier's input: BGNotifier satisfies it. A test stands
// a recorder in for it.
type bgDecider interface {
	Submit(ev core.Event) bool
	DNDOverride(ev core.Event) bool
	Thread(ev core.Event) bool
	Saved(ev core.Event) bool
	Handoff(ctx context.Context) (*BGHandoff, error)
	Close()
}

// BGGate is one account's notification switch. It is safe to Set and read
// from any goroutine. Pass g.Allow as the monitor's Gate: each account has its
// own, so one account's switch never changes another's.
type BGGate struct{ on atomic.Bool }

// NewBGGate returns a gate that is on when on is true.
func NewBGGate(on bool) *BGGate {
	g := &BGGate{}
	g.on.Store(on)
	return g
}

// Set turns the account's notifications on or off. Decisions already queued
// are re-checked at delivery, so an off switch wins over them.
func (g *BGGate) Set(on bool) { g.on.Store(on) }

// Allow reports whether the account's notifications are on.
func (g *BGGate) Allow() bool { return g.on.Load() }

// BGAccountState is where a monitored account stands.
type BGAccountState int

const (
	// BGAccountActive: the monitor is subscribed and delivering.
	BGAccountActive BGAccountState = iota + 1
	// BGAccountSignedOut: core reported auth_failed for this account.
	BGAccountSignedOut
	// BGAccountStopped: Stop was called.
	BGAccountStopped
	// BGAccountEnded: core closed the subscription (the core was released).
	BGAccountEnded
)

// BGLifecycle is a change in one account's monitor.
type BGLifecycle struct {
	Account string
	State   BGAccountState
	Code    string // auth_failed's code, "" otherwise
	// Gap: core dropped events for this account (a resync after an overflow).
	// Nothing was replayed; the parent may want to re-check the account.
	Gap bool
}

// BGMonitorConfig is one account's monitor. Account, Core, Sink, Routes and
// Gate are as BGSession and NewBGNotifier take them. Gate must be this
// account's switch, never the foreground window's (App.noteGate reads the
// window's prefs, so it does not qualify).
type BGMonitorConfig struct {
	Account string
	Core    *core.App
	Sink    BGSink
	Routes  *BGRoutes
	Gate    func() bool
	Ledger  *Ledger // optional shared cross-workspace dedup ledger

	// OnUnread gets the account's unread summary after each change that can
	// move it. It runs on the monitor's summary goroutine, never on the
	// window's, and calls for one account are serial. Nil: no summaries.
	OnUnread func(account string, s core.UnreadSummary)
	// OnLifecycle gets this account's sign-out. It runs on its own goroutine,
	// so it may block or call Stop.
	OnLifecycle func(BGLifecycle)

	// Test seams: nil means the core's own call.
	subscribe func() (<-chan core.Event, func())
	loadDND   func(context.Context) error
	unread    func() core.UnreadSummary
}

// BGMonitor is one account's running monitor. It is safe for concurrent use.
type BGMonitor struct {
	account string
	core    *core.App
	dec     bgDecider
	events  <-chan core.Event
	unsub   func()
	unread  func() core.UnreadSummary
	onUnrd  func(string, core.UnreadSummary)
	onLife  func(BGLifecycle)

	ctx    context.Context
	cancel context.CancelFunc
	dirty  chan struct{} // one pending summary request
	done   chan struct{} // closed when the pump has exited
	halted sync.Once

	mu    sync.Mutex
	state BGAccountState
}

// StartBGMonitor starts the monitor for cfg.Account: it subscribes to the
// core, starts the notifier's queue, and asks for the viewer's DND status.
// It refuses an incomplete config and an account that is already signed out.
// The caller owns the returned monitor and must Stop it.
func StartBGMonitor(cfg BGMonitorConfig) (*BGMonitor, error) {
	if cfg.Account == "" {
		return nil, errors.New("background monitor: no account key")
	}
	if cfg.Core == nil || cfg.Core.S == nil {
		return nil, errors.New("background monitor: no account core")
	}
	if err := bgCheck(BGSession{Account: cfg.Account, Core: cfg.Core}, cfg.Sink, cfg.Gate); err != nil {
		return nil, err
	}
	n, err := NewBGNotifier(BGSession{Account: cfg.Account, Core: cfg.Core, SelfID: cfg.Core.S.SelfID(), Ledger: cfg.Ledger},
		cfg.Sink, cfg.Routes, cfg.Gate)
	if err != nil {
		return nil, err
	}
	m, err := startBGMonitor(cfg, n)
	if err != nil {
		n.Close()
		return nil, err
	}
	return m, nil
}

// startBGMonitor is StartBGMonitor over an arbitrary decider (tests pass a
// recorder).
func startBGMonitor(cfg BGMonitorConfig, dec bgDecider) (*BGMonitor, error) {
	if cfg.Account == "" || cfg.Core == nil {
		return nil, errors.New("background monitor: no account or core")
	}
	if cfg.Core.SignedOut() {
		return nil, errors.New("background monitor: the account is already signed out")
	}
	sub := cfg.subscribe
	if sub == nil {
		sub = cfg.Core.Subscribe
	}
	events, unsub := sub()
	load := cfg.loadDND
	if load == nil {
		load = cfg.Core.LoadDND
	}
	unread := cfg.unread
	if unread == nil {
		unread = func() core.UnreadSummary { return cfg.Core.UnreadSummary("") }
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &BGMonitor{
		account: cfg.Account, core: cfg.Core, dec: dec, events: events, unsub: unsub,
		unread: unread, onUnrd: cfg.OnUnread, onLife: cfg.OnLifecycle,
		ctx: ctx, cancel: cancel, dirty: make(chan struct{}, 1), done: make(chan struct{}),
		state: BGAccountActive,
	}
	go m.loadDNDOnce(load)
	if m.onUnrd != nil {
		go m.summaries()
		m.kick() // the account's first summary, at start
	}
	go m.pump()
	return m, nil
}

// Account is the monitored account's key.
func (m *BGMonitor) Account() string { return m.account }

// State is where the account stands.
func (m *BGMonitor) State() BGAccountState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

// Done is closed once the pump has exited (after Stop, auth_failed, or the
// subscription's end).
func (m *BGMonitor) Done() <-chan struct{} { return m.done }

// Stop ends the account's monitor: no more dispatch, no more summaries, the
// subscription ended, and the notifier's lookups cancelled. It is idempotent
// and waits for the pump to exit. It does not change an account already
// signed out, and after a Handoff it does not close the moved state.
func (m *BGMonitor) Stop() {
	m.setState(BGAccountStopped)
	m.halt(true)
	<-m.done
}

// Handoff stops the account's pump and moves its notifier state into a
// BGHandoff, once its queue and lookups have answered (or ctx ends, which
// fails the handoff and closes this monitor's notifier). The monitor is then
// Stopped. Hand the BGHandoff to StartBGMonitorFrom for the same account.
func (m *BGMonitor) Handoff(ctx context.Context) (*BGHandoff, error) {
	m.halt(false) // unsubscribe and stop the pump; the notifier keeps its state
	<-m.done
	m.setState(BGAccountStopped)
	h, err := m.dec.Handoff(ctx)
	if err != nil {
		m.dec.Close() // a failed handoff leaves no running notifier behind
		return nil, err
	}
	return h, nil
}

// StartBGMonitorFrom starts the successor of a handed-off account: cfg names
// its new core (same account key), sink, routes and gate. The shown, held and
// ignored state carry over, so the successor never shows again what the
// predecessor showed.
func StartBGMonitorFrom(h *BGHandoff, cfg BGMonitorConfig) (*BGMonitor, error) {
	if cfg.Core == nil || cfg.Core.S == nil {
		return nil, errors.New("background monitor: no account core")
	}
	n, err := NewBGNotifierFrom(h, BGSession{Account: cfg.Account, Core: cfg.Core, SelfID: cfg.Core.S.SelfID(), Ledger: cfg.Ledger},
		cfg.Sink, cfg.Routes, cfg.Gate)
	if err != nil {
		return nil, err
	}
	m, err := startBGMonitor(cfg, n)
	if err != nil {
		n.Close()
		return nil, err
	}
	return m, nil
}

// pump reads the account's events in order and dispatches them until the
// monitor stops.
func (m *BGMonitor) pump() {
	defer close(m.done)
	for {
		select {
		case <-m.ctx.Done():
			return
		case ev, ok := <-m.events:
			if !ok {
				ended := m.setState(BGAccountEnded)
				m.halt(true)
				if ended && m.onLife != nil {
					go m.onLife(BGLifecycle{Account: m.account, State: BGAccountEnded})
				}
				return
			}
			if m.ctx.Err() != nil {
				return
			}
			m.dispatch(ev)
		}
	}
}

// dispatch routes one event. Called only from the pump, so the notifier sees
// messages, finished streams and DND overrides in arrival order.
func (m *BGMonitor) dispatch(ev core.Event) {
	switch ev.Type {
	case "auth_failed":
		m.signOut(ev.Name)
		return
	case "message":
		m.dec.Submit(ev)
	case "update":
		if ev.StreamDone && m.streamingDeferred() {
			m.dec.Submit(ev)
		}
	case "dnd_override":
		m.dec.DNDOverride(ev)
	case "desktop_notification":
		m.dec.Thread(ev)
	case "saved":
		if ev.Name == "due" && ev.Saved != nil {
			m.dec.Saved(ev)
		}
	case "resync":
		m.gap()
	}
	if bgUnreadEvents[ev.Type] {
		m.kick()
	}
}

// gap tells the parent that core dropped events for this account. Nothing is
// replayed: the dropped events are unknown, so no notification is invented.
func (m *BGMonitor) gap() {
	log.Printf("notify: background account resynced after dropped events; nothing replayed")
	if m.onLife != nil {
		go m.onLife(BGLifecycle{Account: m.account, State: BGAccountActive, Gap: true})
	}
}

// streamingDeferred reports whether the account defers a streamed message's
// notification to the stream's end (the window's own check).
func (m *BGMonitor) streamingDeferred() bool {
	return m.core.Experiment(bgStreamingExperiment) == "on"
}

// signOut handles auth_failed for this account only.
func (m *BGMonitor) signOut(code string) {
	if !m.setState(BGAccountSignedOut) {
		return
	}
	log.Printf("notify: background account signed out (%s): its notifications stop", code)
	m.halt(true)
	if m.onLife != nil {
		go m.onLife(BGLifecycle{Account: m.account, State: BGAccountSignedOut, Code: code})
	}
}

// halt stops the pump's input: the monitor's context and the subscription.
// closeDec also closes the notifier (its lookups cancelled); a handoff passes
// false, since the successor now owns the notifier's state. Idempotent: the
// first call decides, so a Stop after a Handoff closes nothing.
func (m *BGMonitor) halt(closeDec bool) {
	m.halted.Do(func() {
		m.cancel()
		if m.unsub != nil {
			m.unsub()
		}
		if closeDec {
			m.dec.Close()
		}
	})
}

// setState moves an active monitor to s. It reports whether it did.
func (m *BGMonitor) setState(s BGAccountState) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state != BGAccountActive {
		return false
	}
	m.state = s
	return true
}

// loadDNDOnce asks dnd.info for the viewer, off the pump. A failure is logged;
// the notifier then reads DNDHeld as core has it.
func (m *BGMonitor) loadDNDOnce(load func(context.Context) error) {
	ctx, cancel := context.WithTimeout(m.ctx, bgLoadDNDTimeout)
	defer cancel()
	if err := load(ctx); err != nil && m.ctx.Err() == nil {
		log.Printf("notify: background DND status not loaded: %v", err)
	}
}

// kick asks for a summary. It never blocks: a request already pending covers
// this change too.
func (m *BGMonitor) kick() {
	if m.onUnrd == nil {
		return
	}
	select {
	case m.dirty <- struct{}{}:
	default:
	}
}

// summaries computes the account's unread summary on request and hands it to
// OnUnread. The computation runs on its own goroutine so a summary waiting
// for the account's boot never holds this loop, and Stop does not wait for it.
func (m *BGMonitor) summaries() {
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-m.dirty:
		}
		res := make(chan core.UnreadSummary, 1)
		go func() { res <- m.unread() }()
		select {
		case <-m.ctx.Done():
			return
		case s := <-res:
			if !m.deliverable() {
				return
			}
			m.onUnrd(m.account, s)
		}
	}
}

// deliverable reports whether a summary may still be handed out: the monitor
// is active and not stopped.
func (m *BGMonitor) deliverable() bool {
	if m.ctx.Err() != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state == BGAccountActive
}
