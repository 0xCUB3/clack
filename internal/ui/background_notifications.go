package ui

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/some-du6e/clack/internal/core"
)

// Headless desktop notifications for a signed-in account that isn't the
// foreground window's (a background workspace).
//
// The decision is the foreground's, not a copy of it: a background session
// runs backend.noteRun, the same function maybeNotifyAfter runs, with its
// own flow (noteFlow). Lookups (noteResolveVia) and the per-conversation
// queue (noteOrder) are the same code too, posted through the session's
// queue instead of the UI goroutine. What differs is the flow:
//
//   - app: bgNoFocus, an unfocused App, so the on-screen rule answers false
//     before it reads a router or selected tab. The foreground's focus and
//     route never reach a background decision.
//   - post and show: the session's own serial queue and its own delivery
//     (BGSink). Nothing reaches the foreground's Taut, Slick, uipref, dock,
//     or notifier. Message text goes only into this session's toast.
//   - gate: the caller's switch, which must be the App's noteGate (inert
//     and Notifications), and safe to call off the UI goroutine.
//
// Each session's state (shown, held, ignored, pending lookups, queue
// order) lives on its own backend shim, so two accounts can't dedupe,
// hold, or override each other. A stop cancels the shim's context, which
// cancels its lookups and drops its queue.

// bgNoFocus is the App a background decision is made against. It is never
// focused, so noteOnScreen returns false before it reads the router.
var bgNoFocus = &App{}

// bgRoutesMax bounds the activation targets a registry remembers (the
// oldest goes first), as noteShownMax bounds the shown notifications.
const bgRoutesMax = 256

// BGSession is one account's input to the background notifier.
type BGSession struct {
	Account string    // the account's stable key; unique per session, required
	Core    *core.App // the account's own core, required; never the foreground's
	SelfID  string    // the viewer's user id (backend.selfID)
	Ledger  *Ledger   // optional shared cross-workspace dedup ledger
}

// BGSink is the OS side: it shows one toast. It is called on the session's
// queue, in the order the notifications were decided.
type BGSink interface {
	Show(t BGToast) error
}

// BGActivation is where a click on a background toast goes. Account names
// the session that showed it; the caller routes the click to that
// session's workspace and to no other.
type BGActivation struct {
	Account  string
	Team     string
	Channel  string
	TS       string
	ThreadTS string
	SavedKey string // non-empty for a Later reminder (core.SavedItemID)
}

// BGToast is one message notification as its own session decided it
// (notifyTitle, notifyBody, the sound prefs and the notification ids).
type BGToast struct {
	Account   string // the owning account
	ID        string // the toast's tag (buildNotificationID, or shellNoteID)
	GroupID   string // its group, "" when none
	Title     string
	Body      string // already hidden under no_text_in_notifications
	Team      string
	Workspace string // the team's name: the attribution line
	// SoundFile is the desktop_sound (priority_desktop_sound for a VIP's
	// message) to play, "" for none: mute_sounds, or the value "none". The
	// sink plays it once Do Not Disturb allows (canPlaySound), unless
	// ThroughDND: a VIP's message plays through it (shouldOverrideDndForMessage).
	SoundFile  string
	ThroughDND bool
	Activation BGActivation
}

// BGRoutes is the activation registry for background toasts. One can be
// shared by every background session: the key holds the account, so a
// click can only reach the target its own account's toast was issued with.
type BGRoutes struct {
	mu     sync.Mutex
	open   func(BGActivation)
	issued map[string]BGActivation
	order  []string
}

// NewBGRoutes returns a registry whose valid clicks call open with the
// target. open must route to target.Account's session only, and must not
// touch the foreground window's router.
func NewBGRoutes(open func(BGActivation)) *BGRoutes {
	return &BGRoutes{open: open, issued: map[string]BGActivation{}}
}

// BGClick is what the OS reports for a toast click: the account and the
// notification id it came from, and the team its arguments name. The
// registry routes by the target it issued, never by the click's own text.
type BGClick struct {
	Account string
	ID      string
	Team    string
}

// Activate routes a click if the registry issued its id to that account,
// the team matches, and the id names the same message. Unknown, evicted,
// cross-account or cross-team clicks route nowhere and report false.
func (r *BGRoutes) Activate(c BGClick) bool {
	if r == nil || c.Account == "" || c.ID == "" {
		return false
	}
	r.mu.Lock()
	t, ok := r.issued[bgRouteKey(c.Account, c.ID)]
	r.mu.Unlock()
	if !ok || t.Account != c.Account || t.Team == "" || t.Team != c.Team || !bgIDNamesTarget(c.ID, t) {
		return false
	}
	if r.open != nil {
		r.open(t)
	}
	return true
}

// bgIDNamesTarget checks a message id's payload (parseNotificationID) against
// the target it was issued for. A shell id (team_ts) has no payload here; the
// exact-id lookup covers it.
func bgIDNamesTarget(id string, t BGActivation) bool {
	_, typ, payload, truncated := parseNotificationID(id)
	if typ != noteTypeMessage || truncated {
		return true
	}
	return len(payload) >= 2 && payload[0] == t.Channel && payload[1] == t.TS &&
		(len(payload) < 3 || payload[2] == t.ThreadTS)
}

// remember records the target of toast t before it goes to the sink, so a
// click that arrives at once can be routed.
func (r *BGRoutes) remember(t BGToast) {
	if r == nil || t.ID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	k := bgRouteKey(t.Account, t.ID)
	if _, ok := r.issued[k]; !ok {
		if len(r.order) >= bgRoutesMax {
			delete(r.issued, r.order[0])
			r.order = r.order[1:]
		}
		r.order = append(r.order, k)
	}
	r.issued[k] = t.Activation
}

func bgRouteKey(account, id string) string { return account + "\x00" + id }

// BGNotifier decides and delivers one account's message notifications.
// Submit queues an event; the queue runs one event at a time, in order,
// with the lookups and the per-conversation queue posting back into it.
type BGNotifier struct {
	key    string
	b      *backend
	sink   BGSink
	routes *BGRoutes
	gate   func() bool
	ledger *Ledger

	mu      sync.Mutex // q, running, stopped
	q       []func()
	running bool
	stopped bool // Submit is refused: handed off or closed
}

// NewBGNotifier binds one account's session to a sink and a registry.
// gate is the owning App's noteGate; nil is refused, so a missing switch
// never shows.
func NewBGNotifier(s BGSession, sink BGSink, routes *BGRoutes, gate func() bool) (*BGNotifier, error) {
	if err := bgCheck(s, sink, gate); err != nil {
		return nil, err
	}
	return newBGNotifier(s.Account, &backend{core: s.Core, selfID: s.SelfID}, sink, routes, gate, s.Ledger), nil
}

func bgCheck(s BGSession, sink BGSink, gate func() bool) error {
	switch {
	case s.Account == "":
		return errors.New("background notifier: no account key")
	case s.Core == nil || s.Core.S == nil:
		return errors.New("background notifier: no account core")
	case sink == nil:
		return errors.New("background notifier: no sink")
	case gate == nil:
		return errors.New("background notifier: no delivery gate")
	}
	return nil
}

// newBGNotifier starts the session's queue on b, with a fresh context: the
// lookups and continuations of b run under it.
func newBGNotifier(key string, b *backend, sink BGSink, routes *BGRoutes, gate func() bool, ledger *Ledger) *BGNotifier {
	b.ctx, b.cancel = context.WithCancel(context.Background())
	return &BGNotifier{key: key, b: b, sink: sink, routes: routes, gate: gate, ledger: ledger}
}

// Account is the session's key.
func (n *BGNotifier) Account() string { return n.key }

// Submit queues the message event ev (a message, or an update with
// StreamDone) for Slack's decision. It reports false once the session is
// handed off or closed.
func (n *BGNotifier) Submit(ev core.Event) bool {
	return n.submit(func() { n.b.noteRun(n.flow(), ev, false) }, true)
}

// DNDOverride is a sender's "notify anyway" for a message this session's
// Do Not Disturb held (noteDNDOverrideHeld, the foreground's bookkeeping),
// decided again on the queue. It reports false when the session is closed.
func (n *BGNotifier) DNDOverride(ev core.Event) bool {
	return n.submit(func() {
		if held, ok := n.b.noteDNDOverrideHeld(ev); ok {
			n.b.noteRun(n.flow(), held, false)
		}
	}, true)
}

// flow is the background's noteFlow.
func (n *BGNotifier) flow() noteFlow {
	return noteFlow{app: bgNoFocus, post: n.post, show: n.show}
}

// post is the continuations' way back onto the queue (noteResolveVia,
// noteOrder). It always queues: noteOrder counts a posted continuation until
// it runs, so dropping one would leave the queue busy forever. A cancelled
// session's continuations run with nothing to deliver (show checks the
// context).
func (n *BGNotifier) post(f func()) { n.submit(f, false) }

// submit queues f on the session's serial queue. needOpen refuses new work
// once the session is stopped or cancelled.
func (n *BGNotifier) submit(f func(), needOpen bool) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if needOpen && (n.stopped || n.b.ctx.Err() != nil) {
		return false
	}
	n.q = append(n.q, f)
	if !n.running {
		n.running = true
		go n.drain()
	}
	return true
}

// drain runs the queue one item at a time until it is empty.
func (n *BGNotifier) drain() {
	for {
		n.mu.Lock()
		if len(n.q) == 0 {
			n.running = false
			n.mu.Unlock()
			return
		}
		f := n.q[0]
		n.q[0] = nil
		n.q = n.q[1:]
		n.mu.Unlock()
		f()
	}
}

// Flush waits until the queue is empty and no lookup is pending, or ctx ends.
func (n *BGNotifier) Flush(ctx context.Context) error {
	for {
		if n.idle() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Millisecond):
		}
	}
}

func (n *BGNotifier) idle() bool {
	n.mu.Lock()
	q := len(n.q) == 0 && !n.running
	n.mu.Unlock()
	o := &n.b.notes
	o.mu.Lock()
	w := len(o.waits) == 0 && len(o.posted) == 0
	o.mu.Unlock()
	return q && w
}

// Close stops the session: no more submits, and its lookups and queued
// work are cancelled.
func (n *BGNotifier) Close() {
	n.mu.Lock()
	n.stopped = true
	n.mu.Unlock()
	n.b.cancel()
}

// show delivers a notification the decision showed: the toast from this
// session's own state, the decision line, the app's gate, then the sink.
func (n *BGNotifier) show(ev core.Event, c *convInfo) {
	if n.b.ctx.Err() != nil {
		return // closed or handed off meanwhile: nothing is delivered
	}
	b, cr := n.b, n.b.core
	team, ws := n.team()
	t := BGToast{
		Account:    n.key,
		Title:      b.notifyTitle(ev, c),
		Body:       b.notifyBody(ev, c), // hidden under no_text_in_notifications
		Team:       team,
		Workspace:  ws,
		ThroughDND: b.noteVIPOverride(ev, c),
		Activation: BGActivation{Account: n.key, Team: team, Channel: ev.Channel, TS: ev.TS, ThreadTS: ev.Msg.ThreadTS},
	}
	if !cr.PrefBool("mute_sounds", false) {
		pref := "desktop_sound"
		if b.notePrioritySound(ev, c) {
			pref = "priority_desktop_sound"
		}
		if f := messageSound(cr.GlobalNotifyString(pref)); f != "none" {
			t.SoundFile = f
		}
	}
	if cr.Experiment("desktop_notification_actions") == "on" {
		t.ID = buildNotificationID(team, noteTypeMessage, messageNotificationPayload(ev.Channel, ev.TS, ev.Msg.ThreadTS)...)
		t.GroupID = buildNotificationID(team, noteTypeMessage, ev.Channel)
	} else {
		t.ID = shellNoteID(team, ev.TS)
	}
	if !n.gate() {
		noteDecided(ev.Channel, ev.TS, noteShow)
		return
	}
	if !n.deliverDedup(t, ev.Channel, ev.TS, true) {
		noteDecided(ev.Channel, ev.TS, noteSkipShown)
		return
	}
	noteDecided(ev.Channel, ev.TS, noteShow)
}

// team is the session's team id and name (the store's, under its lock).
func (n *BGNotifier) team() (id, name string) {
	s := n.b.core.S
	s.RLock()
	defer s.RUnlock()
	return s.TeamID, s.TeamName
}

// BGHandoff is a session's state, moved to its successor (the same
// account, on a new core or in a new window). It holds the shown, held and
// ignored sets, so the successor never shows again what this session
// showed.
type BGHandoff struct {
	account string
	b       *backend
	mu      sync.Mutex
	used    bool
}

// Handoff stops the session and returns its state once its queue is empty
// and its lookups have answered, or ctx ends (the session then keeps
// running). A handed-off session refuses submits.
func (n *BGNotifier) Handoff(ctx context.Context) (*BGHandoff, error) {
	n.mu.Lock()
	if n.stopped {
		n.mu.Unlock()
		return nil, errors.New("background notifier: already handed off or closed")
	}
	n.stopped = true
	n.mu.Unlock()
	if err := n.Flush(ctx); err != nil {
		n.mu.Lock()
		n.stopped = false
		n.mu.Unlock()
		return nil, err
	}
	n.b.cancel()
	return &BGHandoff{account: n.key, b: n.b}, nil
}

// NewBGNotifierFrom starts the successor of a handed-off session on the same
// account: s names its new core and viewer, and the state carries over. A
// handoff of another account is refused, and so is a second use of one.
func NewBGNotifierFrom(h *BGHandoff, s BGSession, sink BGSink, routes *BGRoutes, gate func() bool) (*BGNotifier, error) {
	if h == nil {
		return nil, errors.New("background notifier: no handoff")
	}
	if err := bgCheck(s, sink, gate); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case s.Account != h.account:
		return nil, errors.New("background notifier: handoff is for another account")
	case h.used:
		return nil, errors.New("background notifier: handoff already used")
	}
	h.used = true
	h.b.core, h.b.selfID = s.Core, s.SelfID
	return newBGNotifier(s.Account, h.b, sink, routes, gate, s.Ledger), nil
}
