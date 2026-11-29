package desktop

import (
	"errors"
	"fmt"
	"math/rand"
	"regexp"
	"sync"
	"testing"
	"time"
)

// fakeCenter stands in for UNUserNotificationCenter: it records what was
// added and answers with fail (nil: added). No OS calls, no permission prompts.
type fakeCenter struct {
	mu    sync.Mutex
	shown []UserNotification
	fail  error
}

func (f *fakeCenter) show(n UserNotification, done func(error)) {
	f.mu.Lock()
	f.shown = append(f.shown, n)
	fail := f.fail
	f.mu.Unlock()
	if done != nil {
		done(fail)
	}
}

func (f *fakeCenter) setFail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = err
}

func (f *fakeCenter) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.shown)
}

// recorder collects the events one handler got.
type recorder struct {
	mu     sync.Mutex
	events []UserNotificationEvent
}

func (c *recorder) handle(ev UserNotificationEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, ev)
}

func (c *recorder) ids() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, ev := range c.events {
		out = append(out, ev.ID)
	}
	return out
}

func newTestRouter() (*userNotifyRouter, *fakeCenter) {
	f := &fakeCenter{}
	return newUserNotifyRouter(f.show), f
}

func mustSubscribe(t *testing.T, r *userNotifyRouter, c *recorder) *UserNotificationSubscription {
	t.Helper()
	u, err := r.subscribe(c.handle)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	return u
}

func mustShow(t *testing.T, u *UserNotificationSubscription, id string) {
	t.Helper()
	var got error = errors.New("done never called")
	u.Show(UserNotification{ID: id, Title: "t"}, func(err error) { got = err })
	if got != nil {
		t.Fatalf("show %q: %v", id, got)
	}
}

func click(id string) UserNotificationEvent {
	return UserNotificationEvent{ID: id, Kind: "click", Index: -1}
}

// checkRouterInvariants: the owner map and the pending order agree, every
// owner is live, and both bounded sets stay within their caps.
func checkRouterInvariants(t *testing.T, r *userNotifyRouter) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.owner) != len(r.pending) {
		t.Fatalf("owner %d != pending %d", len(r.owner), len(r.pending))
	}
	for _, id := range r.pending {
		s, ok := r.owner[id]
		if !ok {
			t.Fatalf("pending %q has no owner", id)
		}
		if s.closed {
			t.Fatalf("pending %q owned by a closed subscription", id)
		}
	}
	if len(r.pending) > maxUserNotifyPending {
		t.Fatalf("pending %d exceeds %d", len(r.pending), maxUserNotifyPending)
	}
	if len(r.retired) != len(r.retiredOrder) || len(r.retired) > maxUserNotifyRetired {
		t.Fatalf("retired %d (order %d), cap %d", len(r.retired), len(r.retiredOrder), maxUserNotifyRetired)
	}
	if len(r.subs) > maxUserNotifySubs {
		t.Fatalf("subs %d exceeds %d", len(r.subs), maxUserNotifySubs)
	}
}

// The foreground path: with no subscriptions, the handler gets exactly what
// it got before, the event unchanged.
func TestLegacyHandlerGetsUnownedEvents(t *testing.T) {
	r, _ := newTestRouter()
	var got []UserNotificationEvent
	r.setLegacy(func(ev UserNotificationEvent) { got = append(got, ev) })

	r.showPlain(UserNotification{ID: "plain-1"}, nil)
	ev := UserNotificationEvent{ID: "plain-1", Kind: "reply", Index: -1, Reply: "on my way"}
	r.deliver(ev)
	r.deliver(UserNotificationEvent{ID: "", Kind: "click", Index: -1})

	if len(got) != 2 || got[0] != ev || got[1].Kind != "click" {
		t.Fatalf("legacy got %+v", got)
	}
}

func TestLegacyNilClearsAndReplaces(t *testing.T) {
	r, _ := newTestRouter()
	var first, second int
	r.setLegacy(func(UserNotificationEvent) { first++ })
	r.setLegacy(func(UserNotificationEvent) { second++ })
	r.deliver(click("x"))
	r.setLegacy(nil)
	r.deliver(click("x"))
	if first != 0 || second != 1 {
		t.Fatalf("first %d second %d", first, second)
	}
}

// Each subscription gets only its own responses; the foreground handler gets
// none of them.
func TestResponsesRouteToOwnerOnly(t *testing.T) {
	r, _ := newTestRouter()
	var a, b, legacy recorder
	ua := mustSubscribe(t, r, &a)
	ub := mustSubscribe(t, r, &b)
	r.setLegacy(legacy.handle)

	mustShow(t, ua, "acct-a/msg-1")
	mustShow(t, ub, "acct-b/msg-1")
	r.deliver(click("acct-a/msg-1"))
	r.deliver(click("acct-b/msg-1"))

	if got := a.ids(); len(got) != 1 || got[0] != "acct-a/msg-1" {
		t.Fatalf("a got %v", got)
	}
	if got := b.ids(); len(got) != 1 || got[0] != "acct-b/msg-1" {
		t.Fatalf("b got %v", got)
	}
	if got := legacy.ids(); len(got) != 0 {
		t.Fatalf("foreground handler stole %v", got)
	}
}

// An ID no subscription owns is never broadcast to subscriptions.
func TestUnownedIDNotBroadcastToSubscriptions(t *testing.T) {
	r, _ := newTestRouter()
	var a recorder
	mustSubscribe(t, r, &a)
	r.deliver(click("someone-else"))
	if got := a.ids(); len(got) != 0 {
		t.Fatalf("subscription got an unowned ID: %v", got)
	}
}

// Another subscription can't take an ID that is pending, and the owner's
// route is untouched; a plain Show can't either.
func TestIDCollisionRefused(t *testing.T) {
	r, c := newTestRouter()
	var a, b, legacy recorder
	ua := mustSubscribe(t, r, &a)
	ub := mustSubscribe(t, r, &b)
	r.setLegacy(legacy.handle)

	mustShow(t, ua, "dup")
	var err error
	ub.Show(UserNotification{ID: "dup"}, func(e error) { err = e })
	if !errors.Is(err, errUserNotifyIDInUse) {
		t.Fatalf("b's show: %v", err)
	}
	r.showPlain(UserNotification{ID: "dup"}, func(e error) { err = e })
	if !errors.Is(err, errUserNotifyIDInUse) {
		t.Fatalf("plain show: %v", err)
	}
	if n := c.count(); n != 1 {
		t.Fatalf("OS saw %d adds, want 1", n)
	}

	r.deliver(click("dup"))
	if got := a.ids(); len(got) != 1 {
		t.Fatalf("owner got %v", got)
	}
	if got := b.ids(); len(got) != 0 {
		t.Fatalf("other got %v", got)
	}
	if got := legacy.ids(); len(got) != 0 {
		t.Fatalf("foreground got %v", got)
	}
}

// An owner may update its own notification by ID.
func TestOwnerCanReplaceOwnID(t *testing.T) {
	r, c := newTestRouter()
	var a recorder
	u := mustSubscribe(t, r, &a)
	mustShow(t, u, "k")
	mustShow(t, u, "k")
	if c.count() != 2 {
		t.Fatalf("OS adds %d, want 2", c.count())
	}
	checkRouterInvariants(t, r)
	r.deliver(click("k"))
	if got := a.ids(); len(got) != 1 {
		t.Fatalf("got %v", got)
	}
}

// A failed add releases the ID, so it can be used again.
func TestFailedShowReleasesID(t *testing.T) {
	r, c := newTestRouter()
	var a recorder
	u := mustSubscribe(t, r, &a)
	c.setFail(errors.New("UNErrorDomain 1"))
	var err error
	u.Show(UserNotification{ID: "f"}, func(e error) { err = e })
	if err == nil {
		t.Fatal("want the center's error")
	}
	checkRouterInvariants(t, r)
	c.setFail(nil)
	mustShow(t, u, "f")
	r.deliver(click("f"))
	if got := a.ids(); len(got) != 1 {
		t.Fatalf("got %v", got)
	}
}

// Empty IDs get fresh UUIDs (version 4) that reach the center as given.
func TestEmptyIDGetsUUID(t *testing.T) {
	r, c := newTestRouter()
	var a recorder
	u := mustSubscribe(t, r, &a)
	mustShow(t, u, "")
	mustShow(t, u, "")
	re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if len(c.shown) != 2 || !re.MatchString(c.shown[0].ID) || c.shown[0].ID == c.shown[1].ID {
		t.Fatalf("ids %+v", c.shown)
	}
	r.deliver(click(c.shown[0].ID))
	if got := a.ids(); len(got) != 1 || got[0] != c.shown[0].ID {
		t.Fatalf("got %v", got)
	}
}

// After Unsubscribe nothing reaches the handler, its pending notifications
// are dropped (not passed to the foreground handler), it can't Show, and a
// second Unsubscribe is harmless.
func TestUnsubscribeStopsAndDrops(t *testing.T) {
	r, c := newTestRouter()
	var a, legacy recorder
	u := mustSubscribe(t, r, &a)
	r.setLegacy(legacy.handle)
	mustShow(t, u, "u1")
	mustShow(t, u, "u2")

	u.Unsubscribe()
	u.Unsubscribe()
	r.deliver(click("u1"))
	r.deliver(click("u2"))

	if got := a.ids(); len(got) != 0 {
		t.Fatalf("closed subscription got %v", got)
	}
	if got := legacy.ids(); len(got) != 0 {
		t.Fatalf("unsubscribed IDs leaked to foreground: %v", got)
	}
	var err error
	u.Show(UserNotification{ID: "late"}, func(e error) { err = e })
	if !errors.Is(err, errUserNotifyClosed) {
		t.Fatalf("show after unsubscribe: %v", err)
	}
	if c.count() != 2 {
		t.Fatalf("OS adds %d, want 2", c.count())
	}
	checkRouterInvariants(t, r)
	if len(r.pending) != 0 {
		t.Fatalf("pending not freed: %v", r.pending)
	}
}

// A response is delivered once; a repeat of it is dropped, not passed on.
func TestResponseRetiresID(t *testing.T) {
	r, _ := newTestRouter()
	var a, legacy recorder
	u := mustSubscribe(t, r, &a)
	r.setLegacy(legacy.handle)
	mustShow(t, u, "r")
	r.deliver(click("r"))
	r.deliver(click("r"))
	if got := a.ids(); len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	if got := legacy.ids(); len(got) != 0 {
		t.Fatalf("repeat leaked: %v", got)
	}
}

// A plain Show of a retired ID is a fresh notification: its responses go to
// the foreground handler again.
func TestPlainShowUnretiresID(t *testing.T) {
	r, _ := newTestRouter()
	var a, legacy recorder
	u := mustSubscribe(t, r, &a)
	r.setLegacy(legacy.handle)
	mustShow(t, u, "reuse")
	r.deliver(click("reuse"))
	r.showPlain(UserNotification{ID: "reuse"}, nil)
	r.deliver(click("reuse"))
	if got := legacy.ids(); len(got) != 1 {
		t.Fatalf("legacy got %v", got)
	}
}

// Pending notifications are bounded: the oldest is evicted, and the latest
// maxUserNotifyRetired evicted or answered IDs are remembered, so their late
// responses are dropped. Older than that they are unknown and reach the
// foreground handler, which is the documented limit of bounded memory.
func TestPendingAndRetiredBounded(t *testing.T) {
	r, _ := newTestRouter()
	var a, legacy recorder
	u := mustSubscribe(t, r, &a)
	r.setLegacy(legacy.handle)

	total := maxUserNotifyPending + 3*maxUserNotifyRetired
	for i := 0; i < total; i++ {
		mustShow(t, u, fmt.Sprintf("p-%d", i))
		if i%7 == 0 {
			checkRouterInvariants(t, r)
		}
	}
	checkRouterInvariants(t, r)
	last := total - 1
	r.deliver(click(fmt.Sprintf("p-%d", last)))
	if got := a.ids(); len(got) != 1 || got[0] != fmt.Sprintf("p-%d", last) {
		t.Fatalf("a got %v", got)
	}
	// The newest evicted ID is still remembered, so it is dropped.
	recentEvicted := fmt.Sprintf("p-%d", total-maxUserNotifyPending-1)
	r.deliver(click(recentEvicted))
	if got := legacy.ids(); len(got) != 0 {
		t.Fatalf("evicted ID leaked to foreground: %v", got)
	}
	if got := a.ids(); len(got) != 1 {
		t.Fatalf("evicted ID reached its old owner: %v", got)
	}
	checkRouterInvariants(t, r)
}

func TestSubscriptionCap(t *testing.T) {
	r, _ := newTestRouter()
	var subs []*UserNotificationSubscription
	var c recorder
	for i := 0; i < maxUserNotifySubs; i++ {
		u, err := r.subscribe(c.handle)
		if err != nil {
			t.Fatalf("subscribe %d: %v", i, err)
		}
		subs = append(subs, u)
	}
	if _, err := r.subscribe(c.handle); !errors.Is(err, errUserNotifySubsFull) {
		t.Fatalf("over cap: %v", err)
	}
	subs[0].Unsubscribe()
	if _, err := r.subscribe(c.handle); err != nil {
		t.Fatalf("after unsubscribe: %v", err)
	}
	checkRouterInvariants(t, r)
}

func TestNilHandlerRejected(t *testing.T) {
	r, _ := newTestRouter()
	if _, err := r.subscribe(nil); !errors.Is(err, errUserNotifyNilHandler) {
		t.Fatalf("nil handler: %v", err)
	}
}

// A handler may Unsubscribe and Show from inside its callback.
func TestHandlerMayReenter(t *testing.T) {
	r, _ := newTestRouter()
	var b recorder
	ub := mustSubscribe(t, r, &b)
	done := make(chan error, 1)
	var ua *UserNotificationSubscription
	ua, _ = r.subscribe(func(ev UserNotificationEvent) {
		ua.Unsubscribe()
		ub.Show(UserNotification{ID: "from-callback"}, func(err error) { done <- err })
	})
	mustShow(t, ua, "re")
	go r.deliver(click("re"))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("re-entrant show: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler re-entering the router deadlocked")
	}
	r.deliver(click("from-callback"))
	if got := b.ids(); len(got) != 1 {
		t.Fatalf("b got %v", got)
	}
}

// Concurrent subscribe, show, respond and unsubscribe, for -race. The
// invariants hold at the end and nothing is delivered to a closed handler.
func TestConcurrentChurn(t *testing.T) {
	r, _ := newTestRouter()
	var legacy recorder
	r.setLegacy(legacy.handle)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(g)))
			for i := 0; i < 300; i++ {
				var c recorder
				u, err := r.subscribe(c.handle)
				if err != nil {
					continue
				}
				for k := 0; k < 3; k++ {
					id := fmt.Sprintf("g%d-%d-%d", g, i, k)
					u.Show(UserNotification{ID: id}, nil)
					if rng.Intn(2) == 0 {
						r.deliver(click(id))
					}
				}
				r.deliver(click(fmt.Sprintf("g%d-%d-0", g, rng.Intn(i+1))))
				u.Unsubscribe()
			}
		}(g)
	}
	wg.Wait()
	checkRouterInvariants(t, r)
	if len(r.subs) != 0 {
		t.Fatalf("%d subscriptions left", len(r.subs))
	}
}
