package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/workspaces"
)

// Pool tests: desktop clients (so their persist callbacks really run) with
// real files in a temp dir. Nothing here talks to Slack. Rotations are
// simulated with SetSessionCookie and saved with FlushSession.

// poolRefuseStore is the real store, with saves of one key refused on demand.
type poolRefuseStore struct {
	*workspaces.Store
	mu     sync.Mutex
	refuse string
}

func (r *poolRefuseStore) setRefuse(key string) {
	r.mu.Lock()
	r.refuse = key
	r.mu.Unlock()
}

func (r *poolRefuseStore) Upsert(c slack.Creds, name string) error {
	r.mu.Lock()
	refused := r.refuse != "" && workspaces.Key(c) == r.refuse
	r.mu.Unlock()
	if refused {
		return errors.New("disk full")
	}
	return r.Store.Upsert(c, name)
}

func poolDeskCreds(n int) slack.Creds {
	c := tcreds(n)
	c.Session = slack.SessionDesktop
	c.Cookie = fmt.Sprintf("xoxd-%d", n)
	return c
}

// poolBuild builds a session the way main.go's build does: a desktop client
// with the hub's live persist attached.
func poolBuild(h *accountHub) func(slack.Creds) session {
	return func(c slack.Creds) session {
		cl := slack.New(c)
		if c.Desktop() {
			cl.PersistSession(h.persist(cl))
		}
		return session{c: cl, creds: c}
	}
}

func poolSetup(t *testing.T) (*lifecycle, *accountPool) {
	t.Helper()
	l := newLifecycle(t)
	p := newAccountPool(l.hub)
	t.Cleanup(func() { _ = p.Teardown() })
	return l, p
}

func poolLive(t *testing.T, l *lifecycle, c slack.Creds) session {
	t.Helper()
	s, _, err := l.hub.signIn(poolBuild(l.hub), c, true)
	if err != nil {
		t.Fatalf("sign in %s: %v", workspaces.Key(c), err)
	}
	t.Cleanup(func() { s.c.PersistSession(nil) })
	return s
}

func poolPark(t *testing.T, p *accountPool, c slack.Creds) session {
	t.Helper()
	s := poolBuild(p.h)(c)
	if err := p.Park(s, true); err != nil {
		t.Fatalf("park %s: %v", workspaces.Key(c), err)
	}
	return s
}

// poolRotate simulates a rotation by the client and saves it now.
func poolRotate(s session, cookie string) {
	s.c.SetSessionCookie(cookie)
	s.c.FlushSession()
}

// poolStored is the saved entry's cookie for key, and whether the entry exists.
func poolStored(l *lifecycle, key string) (string, bool) {
	for _, a := range l.ws.List() {
		if a.ID == key {
			return a.Creds.Cookie, true
		}
	}
	return "", false
}

func poolCredsCookie(t *testing.T, l *lifecycle) string {
	t.Helper()
	c, err := slack.ReadCreds(l.creds)
	if err != nil {
		t.Fatalf("creds.json: %v", err)
	}
	return c.Cookie
}

func poolFileBytes(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestParkRotationsUpdateSavedSetOnly(t *testing.T) {
	l, p := poolSetup(t)
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	poolLive(t, l, c1)
	s2 := poolPark(t, p, c2)

	before := poolFileBytes(t, l.creds)
	poolRotate(s2, "xoxd-2-r1")
	if after := poolFileBytes(t, l.creds); after != before {
		t.Fatal("a background rotation changed creds.json")
	}
	if got, ok := poolStored(l, workspaces.Key(c2)); !ok || got != "xoxd-2-r1" {
		t.Fatalf("background rotation not in the saved entry: %q, %v", got, ok)
	}
	if l.activeKey() != workspaces.Key(c1) {
		t.Fatal("parking changed the active account")
	}
}

func TestParkRefusals(t *testing.T) {
	l, p := poolSetup(t)
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	poolLive(t, l, c1)
	poolPark(t, p, c2)

	if err := p.Park(poolBuild(l.hub)(c1), true); !errors.Is(err, errAlreadyAccount) {
		t.Fatalf("parking the live account: %v", err)
	}
	if err := p.Park(poolBuild(l.hub)(c2), true); !errors.Is(err, errAlreadyAccount) {
		t.Fatalf("parking a pooled account twice: %v", err)
	}
	if err := p.Park(poolBuild(l.hub)(tcreds(3)), false); !errors.Is(err, errNotSavedAccount) {
		t.Fatalf("a non-fresh park of an unsaved account: %v", err)
	}

	nl := newAccountHub(l.creds, nil)
	np := newAccountPool(nl)
	if err := np.Park(poolBuild(nl)(poolDeskCreds(4)), true); !errors.Is(err, errSavedUnavailable) {
		t.Fatalf("parking without a saved set: %v", err)
	}
	if !sameKeys(p.Keys(), workspaces.Key(c2)) {
		t.Fatalf("refused parks changed the pool: %v", p.Keys())
	}
}

func TestPromoteSwapsClientsWithoutCopy(t *testing.T) {
	l, p := poolSetup(t)
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	s1 := poolLive(t, l, c1)
	s2 := poolPark(t, p, c2)

	got, gen, err := p.Promote(workspaces.Key(c2), s1)
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	if got.c != s2.c {
		t.Fatal("promotion made a copy of the pooled client instead of moving it")
	}
	if !l.hub.current(gen) || l.hub.liveKey() != workspaces.Key(c2) {
		t.Fatal("promoted account isn't the live one")
	}
	if !sameKeys(p.Keys(), workspaces.Key(c1)) {
		t.Fatalf("pool after promotion: %v, want only the old live account", p.Keys())
	}
	if l.activeKey() != workspaces.Key(c2) {
		t.Fatal("creds.json doesn't name the promoted account")
	}

	// The demoted client is background now: its rotation touches its saved
	// entry only.
	before := poolFileBytes(t, l.creds)
	poolRotate(s1, "xoxd-1-bg")
	if after := poolFileBytes(t, l.creds); after != before {
		t.Fatal("a demoted client's rotation changed creds.json")
	}
	if got, _ := poolStored(l, workspaces.Key(c1)); got != "xoxd-1-bg" {
		t.Fatalf("demoted client's rotation not saved: %q", got)
	}

	// The promoted client is live: its rotation updates creds.json.
	poolRotate(s2, "xoxd-2-live")
	if got := poolCredsCookie(t, l); got != "xoxd-2-live" {
		t.Fatalf("live rotation not in creds.json: %q", got)
	}
}

func TestPromoteRefusedChangesNothing(t *testing.T) {
	l, p := poolSetup(t)
	c1, c2, c3 := poolDeskCreds(1), poolDeskCreds(2), poolDeskCreds(3)
	s1 := poolLive(t, l, c1)
	poolPark(t, p, c2)

	if _, _, err := p.Promote(workspaces.Key(c2), session{}); !errors.Is(err, errNotLiveSession) {
		t.Fatalf("promote with the wrong live session: %v", err)
	}
	if _, _, err := p.Promote(workspaces.Key(c3), s1); !errors.Is(err, errNotPooled) {
		t.Fatalf("promote of an unpooled account: %v", err)
	}
	if l.hub.liveKey() != workspaces.Key(c1) || !p.Has(workspaces.Key(c2)) || l.activeKey() != workspaces.Key(c1) {
		t.Fatal("refused promotions changed the state")
	}
}

func TestPromoteRollsBackWhenSavedSetRefuses(t *testing.T) {
	l := newLifecycle(t)
	rs := &poolRefuseStore{Store: l.ws}
	l.hub = newAccountHub(l.creds, rs)
	p := newAccountPool(l.hub)
	t.Cleanup(func() { _ = p.Teardown() })
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	s1 := poolLive(t, l, c1)
	poolPark(t, p, c2)

	before := poolFileBytes(t, l.creds)
	rs.setRefuse(workspaces.Key(c2))
	if _, _, err := p.Promote(workspaces.Key(c2), s1); err == nil {
		t.Fatal("a refused saved-set write must fail the promotion")
	}
	if l.hub.liveKey() != workspaces.Key(c1) || !p.Has(workspaces.Key(c2)) || p.Has(workspaces.Key(c1)) {
		t.Fatal("failed promotion changed the live account or the pool")
	}
	if after := poolFileBytes(t, l.creds); after != before {
		t.Fatal("failed promotion left creds.json changed")
	}

	// Retry once the saved set accepts writes: it goes through.
	rs.setRefuse("")
	if _, _, err := p.Promote(workspaces.Key(c2), s1); err != nil {
		t.Fatalf("retry after the store recovered: %v", err)
	}
	if l.hub.liveKey() != workspaces.Key(c2) {
		t.Fatal("retry didn't promote")
	}
}

func TestForgetStopsBackgroundAndRemovesAccount(t *testing.T) {
	l, p := poolSetup(t)
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	poolLive(t, l, c1)
	s2 := poolPark(t, p, c2)

	if err := p.Forget(workspaces.Key(c2)); err != nil {
		t.Fatalf("forget: %v", err)
	}
	if p.Has(workspaces.Key(c2)) {
		t.Fatal("forgotten account still pooled")
	}
	if _, ok := poolStored(l, workspaces.Key(c2)); ok {
		t.Fatal("forgotten account still saved")
	}
	// A rotation from the stopped client resurrects nothing and touches no file.
	before := poolFileBytes(t, l.creds)
	poolRotate(s2, "xoxd-2-after")
	if _, ok := poolStored(l, workspaces.Key(c2)); ok {
		t.Fatal("a late rotation re-added a signed-out account")
	}
	if after := poolFileBytes(t, l.creds); after != before {
		t.Fatal("a late rotation changed creds.json")
	}
	if _, err := os.Stat(filepath.Join(l.dir, signOutFile)); !os.IsNotExist(err) {
		t.Fatalf("sign-out record left behind: %v", err)
	}
	if l.activeKey() != workspaces.Key(c1) {
		t.Fatal("forgetting a background account changed the active one")
	}
	if err := p.Forget(workspaces.Key(c1)); !errors.Is(err, errActiveAccount) {
		t.Fatalf("forget of the active account: %v", err)
	}
	if err := p.Forget(workspaces.Key(c2)); !errors.Is(err, errNotPooled) {
		t.Fatalf("second forget: %v", err)
	}
}

func TestForgetCrashAtEachStepThenRecoverNeverResurrects(t *testing.T) {
	for _, step := range []string{"marker", "forget", "dpop"} {
		t.Run(step, func(t *testing.T) {
			l, p := poolSetup(t)
			c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
			poolLive(t, l, c1)
			s2 := poolPark(t, p, c2)
			l.hub.step = func(name string) error {
				if name == step {
					return errCrash
				}
				return nil
			}
			if err := p.Forget(workspaces.Key(c2)); err == nil {
				t.Fatalf("crash at %s didn't fail the sign-out", step)
			}
			for _, a := range l.hub.accounts() {
				if a.ID == workspaces.Key(c2) {
					t.Fatal("an unfinished sign-out is still listed")
				}
			}
			if p.Has(workspaces.Key(c2)) {
				t.Fatalf("a failed sign-out (at %s) left the client pooled and running", step)
			}
			poolRotate(s2, "xoxd-2-late")
			if got, ok := poolStored(l, workspaces.Key(c2)); ok && got == "xoxd-2-late" {
				t.Fatal("a rotation during an unfinished sign-out was saved")
			}

			l.hub.step = nil
			if err := l.hub.recoverPending(); err != nil {
				t.Fatalf("recovery: %v", err)
			}
			if p.Has(workspaces.Key(c2)) {
				t.Fatal("recovery left the background client pooled")
			}
			if _, ok := poolStored(l, workspaces.Key(c2)); ok {
				t.Fatal("recovery didn't finish the sign-out")
			}
			poolRotate(s2, "xoxd-2-after")
			if _, ok := poolStored(l, workspaces.Key(c2)); ok {
				t.Fatal("a rotation after recovery re-added the account")
			}
			if l.activeKey() != workspaces.Key(c1) {
				t.Fatal("active account changed")
			}
		})
	}
}

func TestPendingSignOutBlocksLateRotation(t *testing.T) {
	l, p := poolSetup(t)
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	poolLive(t, l, c1)
	s2 := poolPark(t, p, c2)

	// A record from a sign-out that never ran (a crash): the rotation is blocked.
	if err := writeSignOut(filepath.Join(l.dir, signOutFile), signOutRecord{Key: workspaces.Key(c2)}); err != nil {
		t.Fatal(err)
	}
	poolRotate(s2, "xoxd-2-late")
	if got, _ := poolStored(l, workspaces.Key(c2)); got == "xoxd-2-late" {
		t.Fatal("a rotation during a pending sign-out was saved")
	}
	if err := l.hub.recoverPending(); err != nil {
		t.Fatalf("recovery: %v", err)
	}
	if p.Has(workspaces.Key(c2)) {
		t.Fatal("recovery left the account pooled")
	}
	poolRotate(s2, "xoxd-2-later")
	if _, ok := poolStored(l, workspaces.Key(c2)); ok {
		t.Fatal("a rotation after recovery re-added the account")
	}
}

func TestPromoteFinishesPendingSignOutFirst(t *testing.T) {
	l, p := poolSetup(t)
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	s1 := poolLive(t, l, c1)
	poolPark(t, p, c2)

	if err := writeSignOut(filepath.Join(l.dir, signOutFile), signOutRecord{Key: workspaces.Key(c2)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := p.Promote(workspaces.Key(c2), s1); !errors.Is(err, errSignedOut) {
		t.Fatalf("promote of an account being signed out: %v", err)
	}
	if p.Has(workspaces.Key(c2)) || l.hub.liveKey() != workspaces.Key(c1) {
		t.Fatal("promotion of a signed-out account changed the pool or the live account")
	}
	if _, ok := poolStored(l, workspaces.Key(c2)); ok {
		t.Fatal("settling the pending sign-out left the account saved")
	}

	// A non-fresh park of an account whose sign-out is pending is refused too.
	if err := writeSignOut(filepath.Join(l.dir, signOutFile), signOutRecord{Key: workspaces.Key(c2)}); err != nil {
		t.Fatal(err)
	}
	if err := p.Park(poolBuild(l.hub)(c2), false); !errors.Is(err, errSignedOut) {
		t.Fatalf("non-fresh park of a signed-out account: %v", err)
	}
	if _, ok := poolStored(l, workspaces.Key(c2)); ok {
		t.Fatal("a refused park re-added a signed-out account")
	}
}

func TestTeardownFlushesThenCloses(t *testing.T) {
	l, p := poolSetup(t)
	c1, c2, c3 := poolDeskCreds(1), poolDeskCreds(2), poolDeskCreds(3)
	poolLive(t, l, c1)
	s2 := poolPark(t, p, c2)

	// Pending, not yet saved: Teardown must save it.
	s2.c.SetSessionCookie("xoxd-2-t")
	if err := p.Teardown(); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if got, _ := poolStored(l, workspaces.Key(c2)); got != "xoxd-2-t" {
		t.Fatalf("teardown didn't save the pending rotation: %q", got)
	}
	poolRotate(s2, "xoxd-2-after")
	if got, _ := poolStored(l, workspaces.Key(c2)); got != "xoxd-2-t" {
		t.Fatalf("a client closed by teardown still saved: %q", got)
	}
	if err := p.Park(poolBuild(l.hub)(c3), true); !errors.Is(err, errPoolClosed) {
		t.Fatalf("park after teardown: %v", err)
	}
	if p.Has(workspaces.Key(c2)) || len(p.Keys()) != 0 {
		t.Fatal("teardown left entries")
	}
}

func TestFlushAllReportsSaveFailure(t *testing.T) {
	l := newLifecycle(t)
	rs := &poolRefuseStore{Store: l.ws}
	l.hub = newAccountHub(l.creds, rs)
	p := newAccountPool(l.hub)
	t.Cleanup(func() { _ = p.Teardown() })
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	poolLive(t, l, c1)
	s2 := poolPark(t, p, c2)

	rs.setRefuse(workspaces.Key(c2))
	s2.c.SetSessionCookie("xoxd-2-f")
	if err := p.FlushAll(); err == nil {
		t.Fatal("a refused background save wasn't reported")
	}
	rs.setRefuse("")
	if err := p.FlushAll(); err != nil {
		t.Fatalf("flush after recovery: %v", err)
	}
	if got, _ := poolStored(l, workspaces.Key(c2)); got != "xoxd-2-f" {
		t.Fatalf("pending rotation not saved on retry: %q", got)
	}
}

func TestFreshSignInReplacesPooledAndPlainSwitchIsRefused(t *testing.T) {
	l, p := poolSetup(t)
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	poolLive(t, l, c1)
	old := poolPark(t, p, c2)

	if _, _, err := l.hub.signIn(poolBuild(l.hub), c2, false); !errors.Is(err, errPooled) {
		t.Fatalf("plain switch to a pooled account: %v", err)
	}
	if !p.Has(workspaces.Key(c2)) || l.hub.liveKey() != workspaces.Key(c1) {
		t.Fatal("refused switch changed the state")
	}

	fresh := poolDeskCreds(2)
	fresh.Cookie = "xoxd-2-new"
	s, _, err := l.hub.signIn(poolBuild(l.hub), fresh, true)
	if err != nil {
		t.Fatalf("fresh sign-in of a pooled account: %v", err)
	}
	t.Cleanup(func() { s.c.PersistSession(nil) })
	if p.Has(workspaces.Key(c2)) {
		t.Fatal("the account has a second, pooled client")
	}
	if l.hub.liveKey() != workspaces.Key(c2) || s.c == old.c {
		t.Fatal("fresh sign-in didn't make a new live client")
	}

	// The replaced client's late rotation saves nothing.
	poolRotate(old, "xoxd-2-stale")
	if got, _ := poolStored(l, workspaces.Key(c2)); got != "xoxd-2-new" {
		t.Fatalf("a replaced client's rotation reached the saved set: %q", got)
	}
	if poolCredsCookie(t, l) != "xoxd-2-new" {
		t.Fatal("a replaced client's rotation reached creds.json")
	}
}

// The race test: rotations on every client run while the lifecycle promotes
// accounts around the pool. Invariants at the end: each account has one
// client, the active account is the last promoted one, and the saved
// entries (and creds.json) hold exactly each client's latest cookie.
func TestPromotionRaceWithRotationsAndNoStaleWrites(t *testing.T) {
	l, p := poolSetup(t)
	ks := []string{
		workspaces.Key(poolDeskCreds(1)),
		workspaces.Key(poolDeskCreds(2)),
		workspaces.Key(poolDeskCreds(3)),
	}
	sess := map[string]session{}
	clients := map[string]*slack.Client{}
	sess[ks[0]] = poolLive(t, l, poolDeskCreds(1))
	for n := 2; n <= 3; n++ {
		sess[ks[n-1]] = poolPark(t, p, poolDeskCreds(n))
	}
	for _, k := range ks {
		clients[k] = sess[k].c
	}

	var wg sync.WaitGroup
	done := make(chan struct{})
	for _, k := range ks {
		wg.Add(1)
		go func(k string, c *slack.Client) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-done:
					return
				default:
				}
				c.SetSessionCookie(fmt.Sprintf("xoxd-%s-%d", k, i))
				c.FlushSession()
			}
		}(k, clients[k])
	}

	cur := ks[0]
	var lifecycleErr error
	for i := 0; i < 40 && lifecycleErr == nil; i++ {
		next := ks[(i+1)%3]
		got, _, err := p.Promote(next, sess[cur])
		if err != nil {
			lifecycleErr = fmt.Errorf("promote %s: %w", next, err)
			break
		}
		if got.c != clients[next] {
			lifecycleErr = fmt.Errorf("promotion of %s didn't keep its client", next)
			break
		}
		sess[next] = got
		cur = next
		if i%5 == 0 {
			if err := p.FlushAll(); err != nil {
				lifecycleErr = fmt.Errorf("flush: %w", err)
			}
		}
	}
	close(done)
	wg.Wait()
	if lifecycleErr != nil {
		t.Fatal(lifecycleErr)
	}

	if l.hub.liveKey() != cur || l.activeKey() != cur {
		t.Fatalf("live %q / creds.json %q, want %q", l.hub.liveKey(), l.activeKey(), cur)
	}
	if len(p.Keys()) != 2 {
		t.Fatalf("pool holds %v, want the two background accounts", p.Keys())
	}
	if err := p.FlushAll(); err != nil {
		t.Fatalf("final flush: %v", err)
	}
	l.hub.flush()
	for _, k := range ks {
		want := clients[k].SessionCookie()
		if got, ok := poolStored(l, k); !ok || got != want {
			t.Fatalf("saved entry for %s holds %q, client has %q", k, got, want)
		}
	}
	if got := poolCredsCookie(t, l); got != clients[cur].SessionCookie() {
		t.Fatalf("creds.json holds %q, the active client has %q", got, clients[cur].SessionCookie())
	}
}

// A saved-set refusal during a fresh sign-in of a pooled account fails the
// sign-in and changes nothing: the pooled client stays, creds.json stays,
// and the pooled client still saves its rotations.
func TestCommitFailureKeepsPooledAccountAndItsPersister(t *testing.T) {
	l := newLifecycle(t)
	rs := &poolRefuseStore{Store: l.ws}
	l.hub = newAccountHub(l.creds, rs)
	p := newAccountPool(l.hub)
	t.Cleanup(func() { _ = p.Teardown() })
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	poolLive(t, l, c1)
	s2 := poolPark(t, p, c2)

	before := poolFileBytes(t, l.creds)
	fresh := poolDeskCreds(2)
	fresh.Cookie = "xoxd-2-new"
	rs.setRefuse(workspaces.Key(c2))
	if _, _, err := l.hub.signIn(poolBuild(l.hub), fresh, true); err == nil {
		t.Fatal("a refused saved-set write must fail the sign-in")
	}
	if !p.Has(workspaces.Key(c2)) || l.hub.liveKey() != workspaces.Key(c1) {
		t.Fatal("a failed sign-in retired the pooled account or changed the live one")
	}
	if poolFileBytes(t, l.creds) != before {
		t.Fatal("a failed sign-in changed creds.json")
	}
	rs.setRefuse("")
	poolRotate(s2, "xoxd-2-after-fail")
	if got, _ := poolStored(l, workspaces.Key(c2)); got != "xoxd-2-after-fail" {
		t.Fatalf("pooled client's persister was cut by a failed sign-in: %q", got)
	}
}

// Park runs the same https/slack.com host check as sign-in, and a refused
// session is discarded: nothing is pooled or saved.
func TestParkRefusesNonSlackHost(t *testing.T) {
	l, p := poolSetup(t)
	poolLive(t, l, poolDeskCreds(1))
	bad := poolDeskCreds(5)
	bad.TeamURL = "http://evil.example.com/"
	if err := p.Park(poolBuild(l.hub)(bad), true); err == nil {
		t.Fatal("a non-Slack host was parked")
	}
	if p.Has(workspaces.Key(bad)) {
		t.Fatal("a refused park left a pooled client")
	}
	if _, ok := poolStored(l, workspaces.Key(bad)); ok {
		t.Fatal("a refused park saved the account")
	}
}

// A save that failed stays reported until a later save succeeds: a second
// flush must not hide it.
func TestFlushAllStillReportsUnretriedSaveFailure(t *testing.T) {
	l := newLifecycle(t)
	rs := &poolRefuseStore{Store: l.ws}
	l.hub = newAccountHub(l.creds, rs)
	p := newAccountPool(l.hub)
	t.Cleanup(func() { _ = p.Teardown() })
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	poolLive(t, l, c1)
	s2 := poolPark(t, p, c2)

	rs.setRefuse(workspaces.Key(c2))
	poolRotate(s2, "xoxd-2-x")
	if err := p.FlushAll(); err == nil {
		t.Fatal("first flush hid a failed save")
	}
	if err := p.FlushAll(); err == nil {
		t.Fatal("second flush hid a save that is still failing")
	}
	rs.setRefuse("")
	if err := p.FlushAll(); err != nil {
		t.Fatalf("flush after recovery: %v", err)
	}
	if got, _ := poolStored(l, workspaces.Key(c2)); got != "xoxd-2-x" {
		t.Fatalf("pending rotation not saved after recovery: %q", got)
	}
}

// Teardown with a real core: the core is shut down, then the pending
// rotation is saved, and a second Teardown is a no-op.
func TestTeardownWithRealCoreSavesPending(t *testing.T) {
	l := newLifecycle(t)
	p := newAccountPool(l.hub)
	t.Cleanup(func() { _ = p.Teardown() })
	poolLive(t, l, poolDeskCreds(1))
	c2 := poolDeskCreds(2)
	cl := slack.New(c2)
	dir := t.TempDir()
	st := store.New(dir)
	s := session{c: cl, svc: core.New(cl, st), st: st, creds: c2, dir: dir}
	if err := p.Park(s, true); err != nil {
		t.Fatalf("park: %v", err)
	}
	cl.SetSessionCookie("xoxd-2-core")
	if err := p.Teardown(); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if got, _ := poolStored(l, workspaces.Key(c2)); got != "xoxd-2-core" {
		t.Fatalf("teardown with a core lost the pending rotation: %q", got)
	}
	if err := p.Teardown(); err != nil {
		t.Fatalf("second teardown: %v", err)
	}
}

// Race regression: a fresh sign-in of a pooled account runs while the pool is
// torn down and its client keeps rotating. Whatever the order, the final saved
// entry is the fresh sign-in's cookie: no stale rotation lands after it, and
// the pooled account has one client at the end.
func TestTeardownRacesFreshSignInWithoutStaleSave(t *testing.T) {
	l, p := poolSetup(t)
	c1 := poolDeskCreds(1)
	poolLive(t, l, c1)
	s2 := poolPark(t, p, poolDeskCreds(2))
	cl := s2.c

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			default:
			}
			cl.SetSessionCookie(fmt.Sprintf("xoxd-2-%d", i))
			cl.FlushSession()
		}
	}()
	var tdErr error
	tdDone := make(chan struct{})
	go func() {
		defer close(tdDone)
		tdErr = p.Teardown()
	}()

	fresh := poolDeskCreds(2)
	fresh.Cookie = "xoxd-2-new"
	s, _, err := l.hub.signIn(poolBuild(l.hub), fresh, true)
	if err != nil {
		t.Fatalf("fresh sign-in during teardown: %v", err)
	}
	t.Cleanup(func() { s.c.PersistSession(nil) })
	<-tdDone
	close(done)
	wg.Wait()

	if tdErr != nil {
		t.Fatalf("teardown: %v", tdErr)
	}
	if got, _ := poolStored(l, workspaces.Key(c1)); got == "" {
		t.Fatal("the active account's saved entry disappeared")
	}
	if got, _ := poolStored(l, workspaces.Key(fresh)); got != "xoxd-2-new" {
		t.Fatalf("a stale rotation landed after the fresh sign-in: %q", got)
	}
	if p.Has(workspaces.Key(fresh)) {
		t.Fatal("the account has a second client after the fresh sign-in")
	}
}

// poolHeld is a loopback stand-in for Slack. "held.method" answers only once
// release is closed, with a rotated d. arrived is closed when that request
// reaches the server. Nothing here talks to Slack.
type poolHeld struct {
	srv     *httptest.Server
	arrived chan struct{}
	release chan struct{}
	arrOnce sync.Once
	relOnce sync.Once
}

func newPoolHeld(t *testing.T) *poolHeld {
	t.Helper()
	h := &poolHeld{arrived: make(chan struct{}), release: make(chan struct{})}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "held.method") {
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		h.arrOnce.Do(func() { close(h.arrived) })
		<-h.release
		http.SetCookie(w, &http.Cookie{Name: "d", Value: "xoxd-rotated", Domain: ".slack.com", Path: "/", Secure: true, HttpOnly: true})
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(func() {
		h.free()
		h.srv.Close()
	})
	return h
}

func (h *poolHeld) free() { h.relOnce.Do(func() { close(h.release) }) }

// poolRealSession builds a session with a real core on a temp store, as the
// startup path does (the core isn't Booted).
func poolRealSession(t *testing.T, c slack.Creds) session {
	t.Helper()
	cl := slack.New(c)
	dir := t.TempDir()
	st := store.New(dir)
	return session{c: cl, svc: core.New(cl, st), st: st, creds: c, dir: dir}
}

// poolRegisterRaw pools s without Park's host check, for a loopback fake. It
// writes the saved entry Park would have written.
func poolRegisterRaw(t *testing.T, p *accountPool, s session) {
	t.Helper()
	h := p.h
	creds := s.c.SessionCreds()
	name := workspaceName(creds)
	if err := h.ws.Upsert(creds, name); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := &pooledSession{key: workspaces.Key(creds), name: name, s: s}
	p.entries[e.key] = e
	s.c.PersistSession(p.persistFn(e))
}

// poolSubscriberEnded reports whether ev closes within a few seconds.
func poolSubscriberEnded(ev <-chan core.Event) bool {
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-ev:
			if !ok {
				return true
			}
		case <-deadline:
			return false
		}
	}
}

// Teardown releases a pooled core: it is Released, and its event subscriber
// ends (the goroutine ranging over it doesn't leak).
func TestTeardownReleasesCoreAndEndsSubscribers(t *testing.T) {
	l, p := poolSetup(t)
	poolLive(t, l, poolDeskCreds(1))
	srv := newPoolHeld(t)
	c2 := poolDeskCreds(2)
	c2.TeamURL = srv.srv.URL
	s := poolRealSession(t, c2)
	ev, _ := s.svc.Subscribe()
	poolRegisterRaw(t, p, s)

	if err := p.Teardown(); err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if !s.svc.Released() {
		t.Fatal("teardown left the pooled core unreleased")
	}
	if !poolSubscriberEnded(ev) {
		t.Fatal("the pooled core's subscriber never ended")
	}
}

// An answer in flight when teardown starts is drained, saved, and only then
// is the persister cut: the rotated d lands in the saved set.
func TestTeardownDrainsAnswerInFlightBeforeCut(t *testing.T) {
	l, p := poolSetup(t)
	poolLive(t, l, poolDeskCreds(1))
	srv := newPoolHeld(t)
	c2 := poolDeskCreds(2)
	c2.TeamURL = srv.srv.URL
	s := poolRealSession(t, c2)
	poolRegisterRaw(t, p, s)

	call := make(chan error, 1)
	go func() { call <- s.c.Call(context.Background(), "held.method", nil, nil) }()
	<-srv.arrived

	td := make(chan error, 1)
	go func() { td <- p.Teardown() }()
	time.Sleep(100 * time.Millisecond) // teardown reaches the drain
	srv.free()
	if err := <-call; err != nil {
		t.Fatalf("held call: %v", err)
	}
	if err := <-td; err != nil {
		t.Fatalf("teardown: %v", err)
	}
	if got, _ := poolStored(l, workspaces.Key(c2)); got != "xoxd-rotated" {
		t.Fatalf("answer in flight was not saved before the cut: %q", got)
	}
	if !s.svc.Released() {
		t.Fatal("core not released after teardown")
	}
}

// A drain that times out is reported, never as saved: the answer arriving
// after the cut keeps its rotation in memory only, and the saved set keeps the
// old cookie.
func TestTeardownDrainTimeoutReportsPossibleLoss(t *testing.T) {
	l, p := poolSetup(t)
	poolLive(t, l, poolDeskCreds(1))
	p.drainTimeout = 200 * time.Millisecond
	srv := newPoolHeld(t)
	c2 := poolDeskCreds(2)
	c2.TeamURL = srv.srv.URL
	s := poolRealSession(t, c2)
	poolRegisterRaw(t, p, s)

	call := make(chan error, 1)
	go func() { call <- s.c.Call(context.Background(), "held.method", nil, nil) }()
	<-srv.arrived

	err := p.Teardown()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("teardown with an answer still out: %v, want deadline exceeded", err)
	}
	if !strings.Contains(err.Error(), "may not have been saved") {
		t.Fatalf("timeout error doesn't warn about lost cookies: %v", err)
	}

	srv.free()
	<-call
	if got, _ := poolStored(l, workspaces.Key(c2)); got != "xoxd-2" {
		t.Fatalf("an answer after the cut reached the saved set: %q", got)
	}
	if !s.svc.Released() {
		t.Fatal("core not released after a timed-out teardown")
	}
}

// Sign-out of a background account releases its core, and the subscriber ends.
func TestForgetReleasesCore(t *testing.T) {
	l, p := poolSetup(t)
	poolLive(t, l, poolDeskCreds(1))
	c2 := poolDeskCreds(2)
	s := poolRealSession(t, c2)
	ev, _ := s.svc.Subscribe()
	if err := p.Park(s, true); err != nil {
		t.Fatalf("park: %v", err)
	}
	if err := p.Forget(workspaces.Key(c2)); err != nil {
		t.Fatalf("forget: %v", err)
	}
	p.bg.Wait()
	if !s.svc.Released() {
		t.Fatal("forgotten account's core isn't released")
	}
	if !poolSubscriberEnded(ev) {
		t.Fatal("forgotten account's subscriber never ended")
	}
}

// A fresh sign-in that replaces a pooled account releases the replaced core.
func TestSupersedingSignInReleasesPooledCore(t *testing.T) {
	l, p := poolSetup(t)
	poolLive(t, l, poolDeskCreds(1))
	c2 := poolDeskCreds(2)
	s := poolRealSession(t, c2)
	if err := p.Park(s, true); err != nil {
		t.Fatalf("park: %v", err)
	}
	fresh := poolDeskCreds(2)
	fresh.Cookie = "xoxd-2-new"
	ns, _, err := l.hub.signIn(poolBuild(l.hub), fresh, true)
	if err != nil {
		t.Fatalf("fresh sign-in: %v", err)
	}
	t.Cleanup(func() { ns.c.PersistSession(nil) })
	p.bg.Wait()
	if !s.svc.Released() {
		t.Fatal("the replaced pooled core isn't released")
	}
	if p.Has(workspaces.Key(c2)) {
		t.Fatal("the replaced account is still pooled")
	}
}

// A refused Park releases the core it was given.
func TestRefusedParkReleasesItsCore(t *testing.T) {
	l, p := poolSetup(t)
	poolLive(t, l, poolDeskCreds(1))
	bad := poolDeskCreds(5)
	bad.TeamURL = "http://evil.example.com/"
	s := poolRealSession(t, bad)
	if err := p.Park(s, true); err == nil {
		t.Fatal("a non-Slack host was parked")
	}
	if !s.svc.Released() {
		t.Fatal("a refused park left its core unreleased")
	}
}
