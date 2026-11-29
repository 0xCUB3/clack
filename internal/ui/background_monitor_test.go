package ui

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/fakeslack"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
)

// bgRec is a decider that records what the monitor sends it, in order. It
// also counts overlapping calls and Close calls.
type bgRec struct {
	mu       sync.Mutex
	lines    []string
	inFlight atomic.Int32
	maxIn    atomic.Int32
	closes   atomic.Int32
}

func (r *bgRec) enter() func() {
	n := r.inFlight.Add(1)
	for {
		m := r.maxIn.Load()
		if n <= m || r.maxIn.CompareAndSwap(m, n) {
			break
		}
	}
	return func() { r.inFlight.Add(-1) }
}

func (r *bgRec) add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, s)
}

func (r *bgRec) Submit(ev core.Event) bool {
	defer r.enter()()
	r.add("submit " + ev.Channel + "/" + ev.TS)
	return true
}

func (r *bgRec) DNDOverride(ev core.Event) bool {
	defer r.enter()()
	r.add("dnd " + ev.Channel + "/" + ev.TS)
	return true
}

func (r *bgRec) Thread(ev core.Event) bool {
	defer r.enter()()
	r.add("thread " + ev.Channel)
	return true
}

func (r *bgRec) Saved(ev core.Event) bool {
	defer r.enter()()
	if ev.Saved == nil {
		r.add("saved <nil>")
		return true
	}
	r.add("saved " + ev.Saved.ItemID)
	return true
}

func (r *bgRec) Handoff(context.Context) (*BGHandoff, error) {
	return nil, errors.New("recorder has no state to hand off")
}

func (r *bgRec) Close() { r.closes.Add(1) }

func (r *bgRec) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.lines...)
}

// bgFeed stands in for core.Subscribe: the test sends events on ch. Ending it
// (by the core, or by the monitor's unsubscribe) closes ch once; unsubs counts
// the unsubscribe calls the monitor made.
type bgFeed struct {
	ch     chan core.Event
	unsubs atomic.Int32
	once   sync.Once
}

func newBGFeed() *bgFeed { return &bgFeed{ch: make(chan core.Event, 256)} }

func (f *bgFeed) subscribe() (<-chan core.Event, func()) {
	return f.ch, func() {
		f.unsubs.Add(1)
		f.end()
	}
}

// end closes the feed as the core does when it releases a subscription.
func (f *bgFeed) end() { f.once.Do(func() { close(f.ch) }) }

// bgTestCore is an account core that never reaches the network: its team
// URL is a closed loopback port, and the monitor's own DND and unread reads
// are injected by the tests.
func bgTestCore(t *testing.T) *core.App {
	t.Helper()
	c := core.New(slack.New(slack.Creds{
		Token: "xoxc-test", Cookie: "test", Team: "T1", UserID: "U1",
		TeamURL: "http://127.0.0.1:1/",
	}), store.New(t.TempDir()))
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func bgNoDND(context.Context) error { return nil }

func bgWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// bgSentinel feeds one event and waits until the recorder has the sentinel line,
// so every earlier event has been dispatched (the pump is serial).
func bgSentinel(t *testing.T, f *bgFeed, r *bgRec, ev core.Event, want string) {
	t.Helper()
	f.ch <- ev
	bgWaitFor(t, want, func() bool {
		for _, l := range r.got() {
			if l == want {
				return true
			}
		}
		return false
	})
}

func TestBGMonitorDispatchOrderAndTypes(t *testing.T) {
	c := bgTestCore(t)
	f, r := newBGFeed(), &bgRec{}
	m, err := startBGMonitor(BGMonitorConfig{Account: "acct-a", Core: c, subscribe: f.subscribe, loadDND: bgNoDND}, r)
	if err != nil {
		t.Fatal(err)
	}
	const ch = "C1"
	f.ch <- bgMsg(ch, "1.1", "U2", "a")
	f.ch <- core.Event{Type: "update", Channel: ch, TS: "1.2", Msg: &core.Message{TS: "1.2"}} // not finished
	f.ch <- core.Event{Type: "update", Channel: ch, TS: "1.3", StreamDone: true, Msg: &core.Message{TS: "1.3"}}
	f.ch <- core.Event{Type: "dnd_override", Channel: ch, TS: "1.4"}
	f.ch <- core.Event{Type: "desktop_notification", Channel: ch, TS: "1.5"} // followed thread: routed to Thread
	f.ch <- core.Event{Type: "saved", Name: "due", Channel: ch, TS: "1.6"}   // due without an item: ignored
	f.ch <- core.Event{Type: "typing", Channel: ch}
	f.ch <- core.Event{Type: "presence", UserID: "U2"}
	bgSentinel(t, f, r, bgMsg(ch, "1.9", "U2", "z"), "submit C1/1.9")

	want := []string{"submit C1/1.1", "submit C1/1.3", "dnd C1/1.4", "thread C1", "submit C1/1.9"}
	got := r.got()
	if len(got) != len(want) {
		t.Fatalf("dispatched %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dispatched %v, want %v", got, want)
		}
	}
	if r.maxIn.Load() > 1 {
		t.Fatalf("decider calls overlapped (max %d)", r.maxIn.Load())
	}
	m.Stop()
	if r.closes.Load() != 1 || f.unsubs.Load() != 1 {
		t.Fatalf("stop: closes=%d unsubs=%d, want 1 and 1", r.closes.Load(), f.unsubs.Load())
	}
}

func TestBGMonitorStreamingOffHoldsFinishedUpdate(t *testing.T) {
	c := bgTestCore(t)
	c.SetExperimentGroup(bgStreamingExperiment, "off")
	f, r := newBGFeed(), &bgRec{}
	m, err := startBGMonitor(BGMonitorConfig{Account: "acct-a", Core: c, subscribe: f.subscribe, loadDND: bgNoDND}, r)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	f.ch <- core.Event{Type: "update", Channel: "C1", TS: "2.1", StreamDone: true, Msg: &core.Message{TS: "2.1"}}
	bgSentinel(t, f, r, bgMsg("C1", "2.2", "U2", "z"), "submit C1/2.2")
	if got := r.got(); len(got) != 1 {
		t.Fatalf("with streaming deferral off the finished update must not be dispatched: %v", got)
	}
}

func TestBGMonitorManyEventsStayInOrder(t *testing.T) {
	c := bgTestCore(t)
	f, r := newBGFeed(), &bgRec{}
	m, err := startBGMonitor(BGMonitorConfig{Account: "acct-a", Core: c, subscribe: f.subscribe, loadDND: bgNoDND}, r)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	var want []string
	for i := range 200 {
		ts := "3." + strconv.Itoa(i)
		if i%3 == 0 {
			f.ch <- core.Event{Type: "dnd_override", Channel: "C1", TS: ts}
			want = append(want, "dnd C1/"+ts)
		} else {
			f.ch <- bgMsg("C1", ts, "U2", "x")
			want = append(want, "submit C1/"+ts)
		}
	}
	bgWaitFor(t, "all 200", func() bool { return len(r.got()) == len(want) })
	got := r.got()
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d out of order: got %q want %q", i, got[i], want[i])
		}
	}
}

func TestBGMonitorLoadDNDDoesNotHoldPump(t *testing.T) {
	c := bgTestCore(t)
	f, r := newBGFeed(), &bgRec{}
	started := make(chan struct{}, 1)
	ended := make(chan error, 1)
	load := func(ctx context.Context) error {
		started <- struct{}{}
		<-ctx.Done() // a dnd.info that never answers
		ended <- ctx.Err()
		return ctx.Err()
	}
	m, err := startBGMonitor(BGMonitorConfig{Account: "acct-a", Core: c, subscribe: f.subscribe, loadDND: load}, r)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	bgSentinel(t, f, r, bgMsg("C1", "4.1", "U2", "x"), "submit C1/4.1") // delivered while LoadDND is pending
	m.Stop()
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("LoadDND's context was not cancelled by Stop")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not cancel the pending LoadDND")
	}
}

func TestBGMonitorUnreadOffPumpAndDelivered(t *testing.T) {
	c := bgTestCore(t)
	f, r := newBGFeed(), &bgRec{}
	release := make(chan struct{})
	var calls atomic.Int32
	unread := func() core.UnreadSummary {
		n := calls.Add(1)
		<-release // a summary waiting for the account's boot
		return core.UnreadSummary{HomeCount: int(n)}
	}
	type delivery struct {
		account string
		home    int
	}
	got := make(chan delivery, 16)
	m, err := startBGMonitor(BGMonitorConfig{
		Account: "acct-a", Core: c, subscribe: f.subscribe, loadDND: bgNoDND,
		OnUnread: func(a string, s core.UnreadSummary) { got <- delivery{a, s.HomeCount} },
		unread:   unread,
	}, r)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	// the summary is blocked; events still dispatch
	bgSentinel(t, f, r, bgMsg("C1", "5.1", "U2", "x"), "submit C1/5.1")
	close(release)
	select {
	case d := <-got:
		if d.account != "acct-a" || d.home < 1 {
			t.Fatalf("delivery %+v", d)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no unread summary delivered")
	}
}

func TestBGMonitorAuthFailedMarksOnlyThatAccount(t *testing.T) {
	cA, cB := bgTestCore(t), bgTestCore(t)
	fA, fB := newBGFeed(), newBGFeed()
	rA, rB := &bgRec{}, &bgRec{}
	life := make(chan BGLifecycle, 4)
	mA, err := startBGMonitor(BGMonitorConfig{Account: "acct-a", Core: cA, subscribe: fA.subscribe, loadDND: bgNoDND,
		OnLifecycle: func(l BGLifecycle) { life <- l }}, rA)
	if err != nil {
		t.Fatal(err)
	}
	mB, err := startBGMonitor(BGMonitorConfig{Account: "acct-b", Core: cB, subscribe: fB.subscribe, loadDND: bgNoDND}, rB)
	if err != nil {
		t.Fatal(err)
	}
	defer mB.Stop()

	fA.ch <- core.Event{Type: "auth_failed", Name: "invalid_auth"}
	select {
	case l := <-life:
		if l.Account != "acct-a" || l.State != BGAccountSignedOut || l.Code != "invalid_auth" {
			t.Fatalf("lifecycle %+v", l)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no sign-out lifecycle")
	}
	<-mA.Done()
	if mA.State() != BGAccountSignedOut || fA.unsubs.Load() != 1 || rA.closes.Load() != 1 {
		t.Fatalf("acct-a: state %v unsubs %d closes %d", mA.State(), fA.unsubs.Load(), rA.closes.Load())
	}
	if mB.State() != BGAccountActive || fB.unsubs.Load() != 0 || rB.closes.Load() != 0 {
		t.Fatalf("acct-b touched: state %v unsubs %d closes %d", mB.State(), fB.unsubs.Load(), rB.closes.Load())
	}
	bgSentinel(t, fB, rB, bgMsg("C1", "6.1", "U2", "x"), "submit C1/6.1")
	mA.Stop() // no change once signed out
	if mA.State() != BGAccountSignedOut {
		t.Fatalf("stop changed a signed-out account to %v", mA.State())
	}
}

func TestBGMonitorStopIsIdempotentAndQuiet(t *testing.T) {
	c := bgTestCore(t)
	f, r := newBGFeed(), &bgRec{}
	var summaries atomic.Int32
	m, err := startBGMonitor(BGMonitorConfig{
		Account: "acct-a", Core: c, subscribe: f.subscribe, loadDND: bgNoDND,
		OnUnread: func(string, core.UnreadSummary) { summaries.Add(1) },
		unread:   func() core.UnreadSummary { return core.UnreadSummary{} },
	}, r)
	if err != nil {
		t.Fatal(err)
	}
	bgSentinel(t, f, r, bgMsg("C1", "7.1", "U2", "x"), "submit C1/7.1")
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); m.Stop() }()
	}
	wg.Wait()
	if m.State() != BGAccountStopped {
		t.Fatalf("state %v after stop", m.State())
	}
	if f.unsubs.Load() != 1 || r.closes.Load() != 1 {
		t.Fatalf("unsubs %d closes %d, want 1 and 1", f.unsubs.Load(), r.closes.Load())
	}
	select {
	case <-m.Done():
	default:
		t.Fatal("pump still running after Stop")
	}
	after := summaries.Load()
	time.Sleep(50 * time.Millisecond)
	if summaries.Load() != after {
		t.Fatal("a summary was delivered after Stop")
	}
}

func TestBGMonitorCoreEndsSubscriptionEnds(t *testing.T) {
	c := bgTestCore(t)
	f, r := newBGFeed(), &bgRec{}
	endedCh := make(chan BGLifecycle, 1)
	m, err := startBGMonitor(BGMonitorConfig{
		Account: "acct-a", Core: c, subscribe: f.subscribe, loadDND: bgNoDND,
		OnLifecycle: func(ev BGLifecycle) { endedCh <- ev },
	}, r)
	if err != nil {
		t.Fatal(err)
	}
	f.end() // the core released the subscription
	<-m.Done()
	if m.State() != BGAccountEnded {
		t.Fatalf("state %v, want ended", m.State())
	}
	select {
	case ev := <-endedCh:
		if ev.State != BGAccountEnded || ev.Account != "acct-a" {
			t.Fatalf("lifecycle = %+v, want BGAccountEnded for acct-a", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnLifecycle did not receive BGAccountEnded when core closed subscription")
	}
	if f.unsubs.Load() != 1 || r.closes.Load() != 1 {
		t.Fatalf("unsubs %d closes %d", f.unsubs.Load(), r.closes.Load())
	}
}

func TestBGMonitorRefusesIncompleteConfig(t *testing.T) {
	c := bgTestCore(t)
	sink := &bgFakeSink{}
	gate := bgGateOn()
	cases := map[string]BGMonitorConfig{
		"no account": {Core: c, Sink: sink, Gate: gate},
		"no core":    {Account: "a", Sink: sink, Gate: gate},
		"no sink":    {Account: "a", Core: c, Gate: gate},
		"no gate":    {Account: "a", Core: c, Sink: sink},
	}
	for name, cfg := range cases {
		if m, err := StartBGMonitor(cfg); err == nil {
			m.Stop()
			t.Fatalf("%s: started", name)
		}
	}
}

// TestBGMonitorAttachedBackgroundEndToEnd: a foreground window on account A,
// and account B attached as a background workspace through AttachBackground,
// with B's monitor fed fake events. B's toast carries B's key and activation,
// the registry lists B, and the foreground's core and route are untouched.
func TestBGMonitorAttachedBackgroundEndToEnd(t *testing.T) {
	e, _ := bgEnv(t, bgLoudPrefs(t))
	fg := e.a
	fgCore := fg.data.core

	fsB, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fsB.Close() })
	fsB.SetPrefs(map[string]any{"all_notifications_prefs": bgLoudPrefs(t)(fsB.ChannelIDs())})
	// fakeslack fixes its team id, so B gets its own team in creds and store
	credsB := fsB.Creds()
	credsB.Team, credsB.EnterpriseID, credsB.EnterpriseToken = "T0BFAKE002", "", ""
	cB := core.New(slack.New(credsB), store.New(t.TempDir()))
	t.Cleanup(func() { _ = cB.Close() })
	cB.S.Lock()
	cB.S.TeamID = "T0BFAKE002"
	cB.S.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := cB.RefreshPrefs(ctx); err != nil {
		t.Fatal(err)
	}
	key := WorkspaceKey(cB)
	if key == "" || key == WorkspaceKey(fgCore) {
		t.Fatalf("account B key %q must differ from the foreground's", key)
	}
	if err := fg.AttachBackground(key, cB); err != nil {
		t.Fatal(err)
	}
	if got := fg.BackgroundKeys(); len(got) != 1 || got[0] != key {
		t.Fatalf("registry %v, want [%s]", got, key)
	}

	sink := &bgFakeSink{}
	routed := make(chan BGActivation, 4)
	routes := NewBGRoutes(func(a BGActivation) { routed <- a })
	f := newBGFeed() // fake events in place of cB's own subscription
	n, err := NewBGNotifier(BGSession{Account: key, Core: cB, SelfID: fakeslack.SelfID}, sink, routes, bgGateOn())
	if err != nil {
		t.Fatal(err)
	}
	m, err := startBGMonitor(BGMonitorConfig{Account: key, Core: cB, subscribe: f.subscribe, loadDND: bgNoDND}, n)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()

	loud := fsB.ChannelIDs()[5]
	const ts = "1762900000.000300"
	f.ch <- bgMsg(loud, ts, fsB.UserIDs()[7], "b-secret")
	bgWaitFor(t, "B's toast", func() bool { return len(sink.toasts()) == 1 })
	t0 := sink.toasts()[0]
	if t0.Account != key || t0.Activation.Account != key || t0.Activation.TS != ts {
		t.Fatalf("toast %+v", t0)
	}
	if !routes.Activate(BGClick{Account: key, ID: t0.ID, Team: t0.Team}) {
		t.Fatal("B's own click did not route")
	}
	if a := <-routed; a.Account != key {
		t.Fatalf("routed to %q", a.Account)
	}
	if routes.Activate(BGClick{Account: "someone-else", ID: t0.ID, Team: t0.Team}) {
		t.Fatal("a click from another account routed")
	}

	// the foreground is untouched: same core, no B toast or route
	if fg.data.core != fgCore {
		t.Fatal("foreground core changed")
	}
	if fg.router.Current().Channel() == loud {
		t.Fatal("foreground route moved to B's channel")
	}

	m.Stop()
	if _, err := fg.DetachBackground(key); err != nil {
		t.Fatal(err)
	}
}

// TestBGMonitorRealNotifierViaFakeEvents runs the monitor over the real
// notifier and an account core booted on the loopback fake workspace. Events
// come from the test's feed, not the core's.
func TestBGMonitorRealNotifierViaFakeEvents(t *testing.T) {
	e, fs := bgEnv(t, bgLoudPrefs(t))
	c := e.a.data.core
	chs := fs.ChannelIDs()
	loud, quiet := chs[5], chs[4]
	sink := &bgFakeSink{}
	routes := NewBGRoutes(nil)
	n, err := NewBGNotifier(BGSession{Account: "acct-real", Core: c, SelfID: fakeslack.SelfID}, sink, routes, bgGateOn())
	if err != nil {
		t.Fatal(err)
	}
	f := newBGFeed()
	summary := make(chan string, 8)
	m, err := startBGMonitor(BGMonitorConfig{
		Account: "acct-real", Core: c, subscribe: f.subscribe,
		OnUnread: func(a string, _ core.UnreadSummary) { summary <- a },
	}, n)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()

	f.ch <- bgMsg(quiet, "1762900000.000100", fs.UserIDs()[7], "quiet")
	const ts = "1762900000.000200"
	f.ch <- bgMsg(loud, ts, fs.UserIDs()[7], "loud")
	bgWaitFor(t, "the loud channel's toast", func() bool { return len(sink.toasts()) >= 1 })
	m.Stop()
	toasts := sink.toasts()
	if len(toasts) != 1 {
		t.Fatalf("toasts %d, want 1 (the loud channel only)", len(toasts))
	}
	if toasts[0].Account != "acct-real" || toasts[0].Activation.Account != "acct-real" || toasts[0].Activation.TS != ts {
		t.Fatalf("toast %+v", toasts[0])
	}
	select {
	case a := <-summary:
		if a != "acct-real" {
			t.Fatalf("summary for %q", a)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no unread summary")
	}
}

// bgSavedMsg is a Later reminder of a message, as core hands it to saved.
func bgSavedMsg(ch, ts string) core.Event {
	return core.Event{Type: "saved", Name: "due", Saved: &core.SavedItem{
		ItemID: "Sv" + ts, ItemType: "message", Channel: ch, TS: ts,
		Msg: &core.Message{TS: ts, Channel: ch, User: "U2", Text: "reminder"},
	}}
}

// bgThreadReply is the server's desktop_notification for a followed thread's
// reply: its own ts, its thread root, and the body as the server wrote it.
func bgThreadReply(ch, ts, root, text string) core.Event {
	raw, _ := json.Marshal(map[string]any{"channel": ch, "ts": ts, "msg": ts, "thread_ts": root,
		"user": "U2", "text": text})
	return core.Event{Type: "desktop_notification", Channel: ch, TS: ts, Raw: raw}
}

// bgSeedStore takes ts into the store's notifications max ts, as a history
// page would, so a reply is not "newer than the store" (desktop check 19).
func bgSeedStore(c *core.App, ch, ts string) {
	c.S.UpsertHeard(ch, slack.Message{TS: ts, Channel: ch, User: "U2", Text: "seed"})
}

func TestBGMonitorRoutesThreadAndReminderEvents(t *testing.T) {
	c := bgTestCore(t)
	f, r := newBGFeed(), &bgRec{}
	m, err := startBGMonitor(BGMonitorConfig{Account: "acct-a", Core: c, subscribe: f.subscribe, loadDND: bgNoDND}, r)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	f.ch <- bgThreadReply("C1", "8.2", "8.1", "t")
	f.ch <- core.Event{Type: "saved", Name: "new", Saved: &core.SavedItem{ItemID: "Sx"}} // not a due: ignored
	f.ch <- bgSavedMsg("C1", "8.3")
	bgSentinel(t, f, r, bgMsg("C1", "8.9", "U2", "z"), "submit C1/8.9")
	want := []string{"thread C1", "saved Sv8.3", "submit C1/8.9"}
	got := r.got()
	if len(got) != len(want) {
		t.Fatalf("dispatched %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dispatched %v, want %v", got, want)
		}
	}
}

// TestBGMonitorResyncIsConservative: an overflow resync replays nothing and
// invents nothing; the parent gets a Gap notice, and later events still flow.
func TestBGMonitorResyncIsConservative(t *testing.T) {
	c := bgTestCore(t)
	f, r := newBGFeed(), &bgRec{}
	gaps := make(chan BGLifecycle, 2)
	m, err := startBGMonitor(BGMonitorConfig{Account: "acct-a", Core: c, subscribe: f.subscribe, loadDND: bgNoDND,
		OnLifecycle: func(l BGLifecycle) { gaps <- l }}, r)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()
	f.ch <- core.Event{Type: "resync"}
	select {
	case l := <-gaps:
		if !l.Gap || l.Account != "acct-a" || l.State != BGAccountActive {
			t.Fatalf("gap notice %+v", l)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no gap notice after resync")
	}
	bgSentinel(t, f, r, bgMsg("C1", "9.1", "U2", "after"), "submit C1/9.1")
	if got := r.got(); len(got) != 1 {
		t.Fatalf("resync must not replay or invent decisions: %v", got)
	}
}

// TestBGGateIsPerAccountAndRaceSafe: goroutines flip and read one account's
// gate while another account's stays on. Under -race this must be clean, and
// the other account is never affected.
func TestBGGateIsPerAccountAndRaceSafe(t *testing.T) {
	a, b := NewBGGate(true), NewBGGate(true)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := range 500 {
				a.Set((j+i)%2 == 0)
			}
		}()
		go func() {
			defer wg.Done()
			for range 500 {
				_ = a.Allow()
			}
		}()
	}
	wg.Wait()
	if !b.Allow() {
		t.Fatal("account B's gate changed with account A's")
	}
	a.Set(false)
	if a.Allow() || !b.Allow() {
		t.Fatal("gate switch not per account")
	}
}

// TestBGMonitorThreadReplyAndReminderEndToEnd: the real notifier on a booted
// account (loopback fake workspace, no internet) decides a followed thread's
// reply and a due reminder. Both carry the account's own team and key, the
// body is hidden under the account's no_text_in_notifications, and the
// account's gate decides delivery.
func TestBGMonitorThreadReplyAndReminderEndToEnd(t *testing.T) {
	e, fs := bgEnv(t, bgLoudPrefs(t))
	c := e.a.data.core
	loud := fs.ChannelIDs()[5]
	const secret = "synthbgthreadsecret"
	logs := captureLog(t)
	sink := &bgFakeSink{}
	routes := NewBGRoutes(nil)
	gate := NewBGGate(true)
	n, err := NewBGNotifier(BGSession{Account: "acct-e2e", Core: c, SelfID: fakeslack.SelfID}, sink, routes, gate.Allow)
	if err != nil {
		t.Fatal(err)
	}
	f := newBGFeed()
	m, err := startBGMonitor(BGMonitorConfig{Account: "acct-e2e", Core: c, subscribe: f.subscribe, loadDND: bgNoDND}, n)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop()

	bgSeedStore(c, loud, "1762900000.000900")
	const reply = "1762900000.000800"
	f.ch <- bgThreadReply(loud, reply, "1762900000.000100", secret)
	bgWaitFor(t, "the thread reply's toast", func() bool { return len(sink.toasts()) == 1 })
	tt := sink.toasts()[0]
	team := c.S.TeamID
	if tt.Account != "acct-e2e" || tt.Team != team || tt.Activation.Account != "acct-e2e" ||
		tt.Activation.TS != reply || tt.Activation.ThreadTS != "1762900000.000100" || tt.Activation.Channel != loud {
		t.Fatalf("thread toast %+v", tt)
	}
	if strings.Contains(tt.Body, secret) || strings.Contains(tt.Title, secret) {
		t.Fatalf("thread toast leaked the hidden text: %+v", tt)
	}

	// the reminder, under the same account's rules
	f.ch <- bgSavedMsg(loud, "1762900000.000700")
	bgWaitFor(t, "the reminder's toast", func() bool { return len(sink.toasts()) == 2 })
	rt := sink.toasts()[1]
	if rt.Title != "Reminder due" || rt.Body != "" || rt.Account != "acct-e2e" || rt.Team != team {
		t.Fatalf("reminder toast %+v", rt)
	}

	// switch off: the decisions still run (logged as shown), nothing is delivered
	gate.Set(false)
	const offThread, offSaved, sentinel = "1762900000.000950", "1762900000.000960", "1762900000.000999"
	f.ch <- bgThreadReply(loud, offThread, "1762900000.000100", "later")
	f.ch <- bgSavedMsg(loud, offSaved)
	f.ch <- bgMsg(loud, sentinel, "U2", "sentinel")
	bgWaitFor(t, "the sentinel's decision", func() bool { return bgDecided(logs, noteShow, loud, sentinel) })
	if len(sink.toasts()) != 2 {
		t.Fatalf("gate off: toasts %d, want 2", len(sink.toasts()))
	}
	// switch on again: the next reminder is delivered
	gate.Set(true)
	f.ch <- bgSavedMsg(loud, "1762900000.000970")
	bgWaitFor(t, "a toast after the gate is back on", func() bool { return len(sink.toasts()) == 3 })
}

// TestBGMonitorHandoffCarriesShownState: the predecessor shows a message, hands
// off, and the successor never shows it again. The predecessor's later Stop
// must not close the successor's notifier.
func TestBGMonitorHandoffCarriesShownState(t *testing.T) {
	e, fs := bgEnv(t, bgLoudPrefs(t))
	c := e.a.data.core
	loud := fs.ChannelIDs()[5]
	sink1, sink2 := &bgFakeSink{}, &bgFakeSink{}
	routes := NewBGRoutes(nil)
	n, err := NewBGNotifier(BGSession{Account: "acct-h", Core: c, SelfID: fakeslack.SelfID}, sink1, routes, bgGateOn())
	if err != nil {
		t.Fatal(err)
	}
	f1 := newBGFeed()
	m1, err := startBGMonitor(BGMonitorConfig{Account: "acct-h", Core: c, subscribe: f1.subscribe, loadDND: bgNoDND}, n)
	if err != nil {
		t.Fatal(err)
	}
	const shown = "1762900000.001000"
	f1.ch <- bgMsg(loud, shown, fs.UserIDs()[7], "first")
	bgWaitFor(t, "the predecessor's toast", func() bool { return len(sink1.toasts()) == 1 })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h, err := m1.Handoff(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if m1.State() != BGAccountStopped {
		t.Fatalf("predecessor state %v after handoff", m1.State())
	}

	f2 := newBGFeed()
	m2, err := StartBGMonitorFrom(h, BGMonitorConfig{Account: "acct-h", Core: c, Sink: sink2, Routes: routes,
		Gate: bgGateOn(), subscribe: f2.subscribe, loadDND: bgNoDND})
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Stop()
	// the same message again, then a new one
	f2.ch <- bgMsg(loud, shown, fs.UserIDs()[7], "first")
	const next = "1762900000.001100"
	f2.ch <- bgMsg(loud, next, fs.UserIDs()[7], "second")
	bgWaitFor(t, "the successor's toast", func() bool { return len(sink2.toasts()) == 1 })
	if got := sink2.toasts()[0].Activation.TS; got != next {
		t.Fatalf("successor showed %s, want only %s", got, next)
	}
	m1.Stop() // the predecessor's stop must leave the successor's notifier alone
	f2.ch <- bgMsg(loud, "1762900000.001200", fs.UserIDs()[7], "third")
	bgWaitFor(t, "the successor still running after the predecessor's stop", func() bool { return len(sink2.toasts()) == 2 })
}

// TestBGMonitorHandoffRefusals: a handoff moves only to its own account, and
// only once.
func TestBGMonitorHandoffRefusals(t *testing.T) {
	e, fs := bgEnv(t, bgLoudPrefs(t))
	c := e.a.data.core
	n, err := NewBGNotifier(BGSession{Account: "acct-r", Core: c, SelfID: fakeslack.SelfID},
		&bgFakeSink{}, NewBGRoutes(nil), bgGateOn())
	if err != nil {
		t.Fatal(err)
	}
	f := newBGFeed()
	m, err := startBGMonitor(BGMonitorConfig{Account: "acct-r", Core: c, subscribe: f.subscribe, loadDND: bgNoDND}, n)
	if err != nil {
		t.Fatal(err)
	}
	_ = fs
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h, err := m.Handoff(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StartBGMonitorFrom(h, BGMonitorConfig{Account: "acct-other", Core: c,
		Sink: &bgFakeSink{}, Gate: bgGateOn()}); err == nil {
		t.Fatal("a handoff for another account was accepted")
	}
	m2, err := StartBGMonitorFrom(h, BGMonitorConfig{Account: "acct-r", Core: c,
		Sink: &bgFakeSink{}, Gate: bgGateOn(), subscribe: newBGFeed().subscribe, loadDND: bgNoDND})
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Stop()
	if _, err := StartBGMonitorFrom(h, BGMonitorConfig{Account: "acct-r", Core: c,
		Sink: &bgFakeSink{}, Gate: bgGateOn()}); err == nil {
		t.Fatal("a second use of the handoff was accepted")
	}
}
