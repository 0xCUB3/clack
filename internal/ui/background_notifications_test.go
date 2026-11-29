package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/fakeslack"
	"github.com/some-du6e/clack/internal/logtag"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
)

// bgFakeSink records the toasts it was asked to show, in order.
type bgFakeSink struct {
	mu   sync.Mutex
	got  []BGToast
	fail error
}

func (s *bgFakeSink) Show(t BGToast) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail != nil {
		return s.fail
	}
	s.got = append(s.got, t)
	return nil
}

func (s *bgFakeSink) toasts() []BGToast {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]BGToast(nil), s.got...)
}

// bgHold keeps the fake workspace's users.info requests open until release,
// so a notification's lookups stay pending for as long as a test needs.
type bgHold struct {
	on   atomic.Bool
	ch   chan struct{}
	once sync.Once
}

func newBGHold(fs *fakeslack.Server) *bgHold {
	h := &bgHold{ch: make(chan struct{})}
	fs.SetHook(func(method string, _ url.Values) (any, bool) {
		// member lookups are Edge calls ("edge/users/info") in the fake
		if strings.HasSuffix(method, "users/info") && h.on.Load() {
			<-h.ch
		}
		return nil, false // fall through to the fake's own answer
	})
	return h
}

func (h *bgHold) hold()    { h.on.Store(true) }
func (h *bgHold) release() { h.on.Store(false); h.once.Do(func() { close(h.ch) }) }

// bgMsg is a message event of ch from user at ts, as core hands it.
func bgMsg(ch, ts, user, text string) core.Event {
	return core.Event{Type: "message", Channel: ch, TS: ts, UserID: user, ConvKind: "channel",
		Msg: &core.Message{TS: ts, Channel: ch, User: user, Text: text}}
}

// bgPrefs is the account's all_notifications_prefs: the global levels, and
// the channel overrides the tests name.
func bgPrefs(t *testing.T, global map[string]any, channels map[string]any) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"global": global, "channels": channels})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// bgEnv is a live client of a fakeslack, started the way notifyRulesEnv
// starts one, with the account's own prefs. Only the fake server is reached.
func bgEnv(t *testing.T, prefs func(chs []string) string) (*perfEnv, *fakeslack.Server) {
	t.Helper()
	t.Setenv("CLACK_HOME", t.TempDir())
	fs, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	fs.SetPrefs(map[string]any{"all_notifications_prefs": prefs(fs.ChannelIDs())})
	e := startEnv(t, fs, t.TempDir())
	e.waitReady()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := e.a.data.core.RefreshPrefs(ctx); err != nil {
		t.Fatal(err)
	}
	return e, fs
}

// bgLoudPrefs: the mentions level everywhere, Everything in chs[5] (the loud
// channel the tests use), no text in notifications.
func bgLoudPrefs(t *testing.T) func(chs []string) string {
	return func(chs []string) string {
		return bgPrefs(t,
			map[string]any{"global_desktop": "mentions_dms", "global_mpdm_desktop": "mentions_dms", "no_text_in_notifications": true},
			map[string]any{chs[5]: map[string]any{"desktop": "everything"}})
	}
}

// bgSecondAccount is a second signed-in account: its own core on its own
// fake workspace, with its own team id and prefs.
func bgSecondAccount(t *testing.T, prefs, team string) *core.App {
	t.Helper()
	fs, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	fs.SetPrefs(map[string]any{"all_notifications_prefs": prefs})
	c := core.New(slack.New(fs.Creds()), store.New(t.TempDir()))
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := c.RefreshPrefs(ctx); err != nil {
		t.Fatal(err)
	}
	c.S.Lock()
	c.S.TeamID = team
	c.S.Unlock()
	return c
}

func bgGateOn() func() bool { return func() bool { return true } }

// bgNotifierFor is a session over core c with its own sink and gate, closed
// with the test.
func bgNotifierFor(t *testing.T, account string, c *core.App, self string, sink BGSink, routes *BGRoutes, gate func() bool) *BGNotifier {
	t.Helper()
	n, err := NewBGNotifier(BGSession{Account: account, Core: c, SelfID: self}, sink, routes, gate)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	return n
}

// bgFlush waits for n's queue and its lookups to finish.
func bgFlush(t *testing.T, n *BGNotifier, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	if err := n.Flush(ctx); err != nil {
		t.Fatalf("flush: %v", err)
	}
}

// bgDecided reports whether the decision line for ch/ts was written: why is
// Slack's skip reason, or noteShow for a show.
func bgDecided(logs *logLines, why noteSkip, ch, ts string) bool {
	verb := "skip " + string(why)
	if why == noteShow {
		verb = "show"
	}
	want := "notify: " + verb + " " + logtag.ID(ch) + "/" + logtag.ID(ts)
	for _, l := range logs.matching("notify: ") {
		if strings.Contains(l, want) {
			return true
		}
	}
	return false
}

func bgTS(toasts []BGToast) []string {
	var out []string
	for _, t := range toasts {
		out = append(out, t.Activation.TS)
	}
	return out
}

// TestBGDecisionsFollowSlackRules: the session runs the foreground's rules.
// A loud channel's message shows once; the repeat is held as shown already;
// the mentions-level and own-message holds; a no-message event is no
// decision; the gate and the sink's failure are reported; the toast carries
// only this account's team and no text under no_text_in_notifications.
func TestBGDecisionsFollowSlackRules(t *testing.T) {
	e, fs := bgEnv(t, bgLoudPrefs(t))
	c := e.a.data.core
	chs := fs.ChannelIDs()
	loud, quiet := chs[5], chs[4]
	logs := captureLog(t)
	sink := &bgFakeSink{}
	n := bgNotifierFor(t, "acct-a", c, fakeslack.SelfID, sink, nil, bgGateOn())
	const secret = "synthbgsecretphrase"

	ev := bgMsg(loud, "1762900000.000100", fs.UserIDs()[7], secret)
	n.Submit(ev)
	bgFlush(t, n, 10*time.Second)
	got := sink.toasts()
	if len(got) != 1 {
		t.Fatalf("shown %d toasts, want 1", len(got))
	}
	tt := got[0]
	if tt.Account != "acct-a" || tt.Team != c.S.TeamID || tt.Activation.Channel != loud || tt.Activation.TS != ev.TS {
		t.Errorf("toast identity: %+v", tt)
	}
	if tt.SoundFile == "" {
		t.Errorf("sound: none, but desktop_sound unset is the default file")
	}
	if strings.Contains(tt.Title, secret) || strings.Contains(tt.Body, secret) {
		t.Errorf("message text leaked under no_text_in_notifications: %q / %q", tt.Title, tt.Body)
	}

	n.Submit(ev) // shown already (noteWasShown)
	bgFlush(t, n, 10*time.Second)
	if len(sink.toasts()) != 1 || !bgDecided(logs, noteSkipShown, loud, ev.TS) {
		t.Errorf("repeat of a shown message: %d toasts, want the held line", len(sink.toasts()))
	}

	n.Submit(bgMsg(quiet, "1762900000.000200", fs.UserIDs()[7], "plain"))
	n.Submit(bgMsg(loud, "1762900000.000300", fakeslack.SelfID, "mine"))
	n.Submit(core.Event{Type: "message", Channel: loud, TS: "1762900000.000400"}) // no message: no decision
	bgFlush(t, n, 10*time.Second)
	if !bgDecided(logs, noteSkipNoMention, quiet, "1762900000.000200") {
		t.Errorf("a mentions-level channel's plain message wasn't held as 1")
	}
	if !bgDecided(logs, noteSkipOwn, loud, "1762900000.000300") {
		t.Errorf("the viewer's own message wasn't held as 11")
	}
	if len(sink.toasts()) != 1 {
		t.Errorf("held messages reached the sink: %d toasts", len(sink.toasts()))
	}

	n.DNDOverride(bgMsg(loud, "1762900000.000500", fs.UserIDs()[7], "later"))
	bgFlush(t, n, 10*time.Second)
	if len(sink.toasts()) != 1 {
		t.Errorf("a DND override for a message nothing held showed one")
	}

	off := &bgFakeSink{}
	gateOff := bgNotifierFor(t, "acct-a", c, fakeslack.SelfID, off, nil, func() bool { return false })
	gateOff.Submit(bgMsg(loud, "1762900000.000600", fs.UserIDs()[7], "x"))
	bgFlush(t, gateOff, 10*time.Second)
	if len(off.toasts()) != 0 || !bgDecided(logs, noteShow, loud, "1762900000.000600") {
		t.Errorf("a closed gate: %d toasts, or no show line", len(off.toasts()))
	}

	bad := &bgFakeSink{fail: fmt.Errorf("fake sink down")}
	failing := bgNotifierFor(t, "acct-a", c, fakeslack.SelfID, bad, nil, bgGateOn())
	failing.Submit(bgMsg(loud, "1762900000.000700", fs.UserIDs()[7], "x"))
	bgFlush(t, failing, 10*time.Second)
	if len(bad.toasts()) != 0 {
		t.Errorf("failing sink recorded a toast")
	}
}

// TestBGForegroundFocusDoesNotHold: the account's foreground window shows
// the very conversation. Slack's on-screen rule (16) would hold the message
// there, but the background never reads the foreground's focus or route.
// The same rule asked of the foreground App does hold it.
func TestBGForegroundFocusDoesNotHold(t *testing.T) {
	e, fs := bgEnv(t, bgLoudPrefs(t))
	c := e.a.data.core
	ch := fs.ChannelIDs()[5]
	ev := bgMsg(ch, "1762900001.000100", fs.UserIDs()[7], "on screen")

	e.a.focused = true
	e.a.router.Push(Route("c/" + ch))
	if !e.a.data.noteOnScreen(e.a, ev, false) {
		t.Fatal("setup: the foreground rule doesn't see the conversation on screen")
	}
	sink := &bgFakeSink{}
	n := bgNotifierFor(t, "acct-a", c, fakeslack.SelfID, sink, nil, bgGateOn())
	n.Submit(ev)
	bgFlush(t, n, 10*time.Second)
	if len(sink.toasts()) != 1 {
		t.Fatal("background held a message because the foreground window shows it")
	}
}

// TestBGLookupTimeoutStillDelivers: a sender the store doesn't know has a
// lookup that never answers. The notification still shows, after
// noteResolveWait, from what the store has, and the session's queue drains.
func TestBGLookupTimeoutStillDelivers(t *testing.T) {
	e, fs := bgEnv(t, bgLoudPrefs(t))
	loud := fs.ChannelIDs()[5]
	hold := newBGHold(fs)
	t.Cleanup(hold.release)
	hold.hold()
	sink := &bgFakeSink{}
	n := bgNotifierFor(t, "acct-a", e.a.data.core, fakeslack.SelfID, sink, nil, bgGateOn())

	start := time.Now()
	n.Submit(bgMsg(loud, "1762900004.000100", "U0LATETIMEOUT", "late"))
	bgFlush(t, n, noteResolveWait+20*time.Second)
	if elapsed := time.Since(start); elapsed < noteResolveWait-time.Second {
		t.Errorf("shown after %v, before its lookup's timeout (the lookup didn't wait)", elapsed)
	}
	if got := bgTS(sink.toasts()); len(got) != 1 || got[0] != "1762900004.000100" {
		t.Fatalf("toasts after the timeout: %v", got)
	}
}

// TestBGDuplicateWhilePendingShowsOnce: a second copy of a message arrives
// while its first is still waiting for lookups. It is held as shown, and
// the resolved continuation runs once, so the sink gets one toast.
func TestBGDuplicateWhilePendingShowsOnce(t *testing.T) {
	e, fs := bgEnv(t, bgLoudPrefs(t))
	loud := fs.ChannelIDs()[5]
	logs := captureLog(t)
	hold := newBGHold(fs)
	t.Cleanup(hold.release)
	hold.hold()
	sink := &bgFakeSink{}
	n := bgNotifierFor(t, "acct-a", e.a.data.core, fakeslack.SelfID, sink, nil, bgGateOn())

	ev := bgMsg(loud, "1762900005.000100", "U0DUPLICATE1", "dup")
	n.Submit(ev)
	n.Submit(ev)
	hold.release()
	bgFlush(t, n, 20*time.Second)
	if got := bgTS(sink.toasts()); len(got) != 1 {
		t.Fatalf("duplicate while pending: %d toasts, want 1", len(got))
	}
	if !bgDecided(logs, noteSkipShown, loud, ev.TS) {
		t.Errorf("the second copy wasn't held as shown")
	}
}

// TestBGOrderingAcrossPendingLookups: two messages wait for lookups in one
// conversation, and a third needs none. They show in the order they came,
// the third behind the pending ones.
func TestBGOrderingAcrossPendingLookups(t *testing.T) {
	e, fs := bgEnv(t, bgLoudPrefs(t))
	loud := fs.ChannelIDs()[5]
	hold := newBGHold(fs)
	t.Cleanup(hold.release)
	hold.hold()
	sink := &bgFakeSink{}
	n := bgNotifierFor(t, "acct-a", e.a.data.core, fakeslack.SelfID, sink, nil, bgGateOn())

	n.Submit(bgMsg(loud, "1762900006.000100", "U0ORDER0001", "one"))
	n.Submit(bgMsg(loud, "1762900006.000200", "U0ORDER0002", "two"))
	n.Submit(bgMsg(loud, "1762900006.000300", fs.UserIDs()[7], "three")) // no lookups: queued behind
	hold.release()
	bgFlush(t, n, 20*time.Second)
	want := []string{"1762900006.000100", "1762900006.000200", "1762900006.000300"}
	got := bgTS(sink.toasts())
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("order: %v, want %v", got, want)
	}
}

// TestBGHandoffCarriesStateAndDrains: the successor session inherits what
// the first showed (no second toast for it), a notification still waiting
// for lookups when the handoff starts is delivered before the handoff
// returns, and each handoff state is usable once, by its own account.
func TestBGHandoffCarriesStateAndDrains(t *testing.T) {
	e, fs := bgEnv(t, bgLoudPrefs(t))
	c := e.a.data.core
	loud := fs.ChannelIDs()[5]
	hold := newBGHold(fs)
	t.Cleanup(hold.release)
	sink := &bgFakeSink{}
	gate := bgGateOn()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	n1 := bgNotifierFor(t, "acct-a", c, fakeslack.SelfID, sink, nil, gate)
	n1.Submit(bgMsg(loud, "1762900007.000100", "U0HANDOFF1", "one"))
	bgFlush(t, n1, 10*time.Second)
	h, err := n1.Handoff(ctx)
	if err != nil {
		t.Fatalf("handoff: %v", err)
	}
	if n1.Submit(bgMsg(loud, "1762900007.000150", "U0HANDOFF1", "x")) {
		t.Errorf("a handed-off session accepted a submit")
	}
	if _, err := NewBGNotifierFrom(h, BGSession{Account: "acct-b", Core: c, SelfID: fakeslack.SelfID}, sink, nil, gate); err == nil {
		t.Errorf("another account took the handoff")
	}
	n2, err := NewBGNotifierFrom(h, BGSession{Account: "acct-a", Core: c, SelfID: fakeslack.SelfID}, sink, nil, gate)
	if err != nil {
		t.Fatalf("successor: %v", err)
	}
	if _, err := NewBGNotifierFrom(h, BGSession{Account: "acct-a", Core: c, SelfID: fakeslack.SelfID}, sink, nil, gate); err == nil {
		t.Errorf("a handoff was used twice")
	}
	n2.Submit(bgMsg(loud, "1762900007.000100", "U0HANDOFF1", "one")) // shown by n1
	bgFlush(t, n2, 10*time.Second)
	if got := bgTS(sink.toasts()); len(got) != 1 {
		t.Fatalf("the successor showed a message its predecessor showed: %v", got)
	}

	// a notification still waiting for lookups when the handoff starts
	hold.hold()
	n2.Submit(bgMsg(loud, "1762900007.000200", "U0HANDOFF2", "two"))
	go func() {
		time.Sleep(300 * time.Millisecond)
		hold.release()
	}()
	h2, err := n2.Handoff(ctx)
	if err != nil {
		t.Fatalf("second handoff: %v", err)
	}
	if got := bgTS(sink.toasts()); len(got) != 2 {
		t.Fatalf("handoff returned before the pending notification was delivered: %v", got)
	}
	n3, err := NewBGNotifierFrom(h2, BGSession{Account: "acct-a", Core: c, SelfID: fakeslack.SelfID}, sink, nil, gate)
	if err != nil {
		t.Fatalf("third session: %v", err)
	}
	n3.Submit(bgMsg(loud, "1762900007.000200", "U0HANDOFF2", "two"))
	bgFlush(t, n3, 10*time.Second)
	if got := bgTS(sink.toasts()); len(got) != 2 {
		t.Errorf("the third session re-showed a handed-over message: %v", got)
	}
}

// TestBGCloseCancelsPendingLookups: a closed session cancels the lookups it
// waits for, and what they were to show is never delivered.
func TestBGCloseCancelsPendingLookups(t *testing.T) {
	e, fs := bgEnv(t, bgLoudPrefs(t))
	loud := fs.ChannelIDs()[5]
	hold := newBGHold(fs)
	t.Cleanup(hold.release)
	hold.hold()
	sink := &bgFakeSink{}
	n, err := NewBGNotifier(BGSession{Account: "acct-a", Core: e.a.data.core, SelfID: fakeslack.SelfID}, sink, nil, bgGateOn())
	if err != nil {
		t.Fatal(err)
	}
	n.Submit(bgMsg(loud, "1762900008.000100", "U0CLOSE0001", "closing"))
	time.Sleep(50 * time.Millisecond) // let its lookups start
	n.Close()
	hold.release()
	bgFlush(t, n, 20*time.Second)
	if got := sink.toasts(); len(got) != 0 {
		t.Errorf("a closed session delivered %d toasts", len(got))
	}
	if n.Submit(bgMsg(loud, "1762900008.000200", "U0CLOSE0002", "after")) {
		t.Errorf("a closed session accepted a submit")
	}
}

// TestBGInertAndSwitchGates: the App's gate is noteGate. An inert App (the
// preview renderer) and an App with Notifications off decide but never
// deliver; an App that is neither delivers.
func TestBGInertAndSwitchGates(t *testing.T) {
	e, fs := bgEnv(t, bgLoudPrefs(t))
	c := e.a.data.core
	loud := fs.ChannelIDs()[5]
	logs := captureLog(t)
	off := false
	inert := &App{inert: true}
	switched := &App{}
	switched.prefs.Notifications = &off
	live := &App{}
	cases := []struct {
		name string
		app  *App
		want int
	}{{"inert", inert, 0}, {"switched off", switched, 0}, {"live", live, 1}}
	for i, tc := range cases {
		sink := &bgFakeSink{}
		n := bgNotifierFor(t, "acct-a", c, fakeslack.SelfID, sink, nil, tc.app.noteGate)
		ts := fmt.Sprintf("1762900009.00%04d", i)
		n.Submit(bgMsg(loud, ts, fs.UserIDs()[7], "gate"))
		bgFlush(t, n, 10*time.Second)
		if got := len(sink.toasts()); got != tc.want {
			t.Errorf("%s: %d toasts, want %d", tc.name, got, tc.want)
		}
		if !bgDecided(logs, noteShow, loud, ts) {
			t.Errorf("%s: the decision line is missing", tc.name)
		}
	}
	if inert.noteGate() {
		t.Errorf("an inert App's gate is open")
	}
}

// TestBGAccountsAreIsolated: two accounts see the same messages. Each
// decides on its own viewer, prefs and dedupe; each toast goes only to its
// own sink; and a click routes only to the account whose toast it was.
func TestBGAccountsAreIsolated(t *testing.T) {
	const ch, ts1, ts2 = "C0SYNTHLOUD", "1762900002.000100", "1762900002.000200"
	const others = "U0OTHERPERSON"
	prefs := bgPrefs(t, map[string]any{"global_desktop": "everything"}, map[string]any{})
	ca := bgSecondAccount(t, prefs, "T0ACCTA")
	cb := bgSecondAccount(t, prefs, "T0ACCTB")
	sinkA, sinkB := &bgFakeSink{}, &bgFakeSink{}
	var clicked []BGActivation
	var mu sync.Mutex
	routes := NewBGRoutes(func(a BGActivation) { mu.Lock(); clicked = append(clicked, a); mu.Unlock() })
	na := bgNotifierFor(t, "acct-a", ca, "U0SELFA", sinkA, routes, bgGateOn())
	nb := bgNotifierFor(t, "acct-b", cb, "U0SELFB", sinkB, routes, bgGateOn())

	na.Submit(bgMsg(ch, ts1, "U0SELFA", "a")) // A's own message
	nb.Submit(bgMsg(ch, ts1, "U0SELFA", "a")) // a stranger to B
	na.Submit(bgMsg(ch, ts2, others, "b"))
	nb.Submit(bgMsg(ch, ts2, others, "b"))
	bgFlush(t, na, 20*time.Second)
	bgFlush(t, nb, 20*time.Second)

	ga, gb := sinkA.toasts(), sinkB.toasts()
	if len(ga) != 1 || ga[0].Account != "acct-a" || ga[0].Team != "T0ACCTA" || ga[0].Activation.TS != ts2 {
		t.Fatalf("A's sink: %+v", ga)
	}
	if len(gb) != 2 || gb[0].Account != "acct-b" || gb[0].Team != "T0ACCTB" || bgTS(gb)[0] != ts1 || bgTS(gb)[1] != ts2 {
		t.Fatalf("B's sink: %+v", gb)
	}

	idA := ga[0].ID
	if routes.Activate(BGClick{Account: "acct-b", ID: idA, Team: "T0ACCTA"}) {
		t.Errorf("a click with another account's id routed")
	}
	if routes.Activate(BGClick{Account: "acct-a", ID: idA, Team: "T0ACCTB"}) {
		t.Errorf("a click with another team routed")
	}
	if !routes.Activate(BGClick{Account: "acct-a", ID: idA, Team: "T0ACCTA"}) {
		t.Fatalf("A's own click didn't route")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(clicked) != 1 || clicked[0].Account != "acct-a" || clicked[0].Channel != ch || clicked[0].TS != ts2 {
		t.Errorf("routed clicks: %+v", clicked)
	}
}

// TestBGClickIdentity: a click routes only when the registry issued its id to
// that account and team, and the id names the same message it was issued for.
func TestBGClickIdentity(t *testing.T) {
	var got []BGActivation
	r := NewBGRoutes(func(a BGActivation) { got = append(got, a) })
	tgt := BGActivation{Account: "acct-a", Team: "T1", Channel: "C1", TS: "1.1"}
	id := buildNotificationID("T1", noteTypeMessage, "C1", "1.1")
	r.remember(BGToast{Account: "acct-a", ID: id, Activation: tgt})
	if !r.Activate(BGClick{Account: "acct-a", ID: id, Team: "T1"}) || len(got) != 1 {
		t.Fatal("the issued id didn't route to its target")
	}

	wrong := buildNotificationID("T1", noteTypeMessage, "C1", "9.9")
	r.remember(BGToast{Account: "acct-a", ID: wrong, Activation: tgt})
	if r.Activate(BGClick{Account: "acct-a", ID: wrong, Team: "T1"}) {
		t.Errorf("an id that names another message routed")
	}
	if r.Activate(BGClick{Account: "acct-a", ID: "never-issued", Team: "T1"}) {
		t.Errorf("an id never issued routed")
	}
	if r.Activate(BGClick{Account: "acct-a", ID: id, Team: ""}) {
		t.Errorf("a click without a team routed")
	}
	if len(got) != 1 {
		t.Errorf("rejected clicks reached open: %d", len(got))
	}
}

// TestBGRoutesEvictOldest: the registry is bounded, and an id pushed out of
// it routes nowhere.
func TestBGRoutesEvictOldest(t *testing.T) {
	var got []BGActivation
	r := NewBGRoutes(func(a BGActivation) { got = append(got, a) })
	first := BGToast{Account: "acct-a", ID: "first", Activation: BGActivation{Account: "acct-a", Team: "T0ACCTA", Channel: "C1", TS: "1"}}
	r.remember(first)
	for i := 0; i < bgRoutesMax; i++ {
		r.remember(BGToast{Account: "acct-a", ID: fmt.Sprint("n", i), Activation: BGActivation{Account: "acct-a", Team: "T0ACCTA"}})
	}
	if r.Activate(BGClick{Account: "acct-a", ID: "first", Team: "T0ACCTA"}) {
		t.Errorf("an evicted id routed")
	}
	if !r.Activate(BGClick{Account: "acct-a", ID: "n0", Team: "T0ACCTA"}) || len(got) != 1 {
		t.Errorf("the newest id didn't route once")
	}
}

// TestBGNotifierRefusesIncompleteSessions: no account, core, sink or gate is
// an error, so a missing piece never shows a notification.
func TestBGNotifierRefusesIncompleteSessions(t *testing.T) {
	c := core.New(slack.New(slack.Creds{}), store.New(t.TempDir()))
	t.Cleanup(func() { _ = c.Close() })
	on := bgGateOn()
	cases := map[string]struct {
		s    BGSession
		sink BGSink
		gate func() bool
	}{
		"no account": {BGSession{Core: c}, &bgFakeSink{}, on},
		"no core":    {BGSession{Account: "acct-a"}, &bgFakeSink{}, on},
		"no sink":    {BGSession{Account: "acct-a", Core: c}, nil, on},
		"no gate":    {BGSession{Account: "acct-a", Core: c}, &bgFakeSink{}, nil},
	}
	for name, tc := range cases {
		if _, err := NewBGNotifier(tc.s, tc.sink, nil, tc.gate); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	n, err := NewBGNotifier(BGSession{Account: "acct-a", Core: c}, &bgFakeSink{}, nil, on)
	if err != nil || n.Account() != "acct-a" {
		t.Errorf("a complete session: %v", err)
	}
	n.Close()
}
