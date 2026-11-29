package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/workspaces"
)

// bgFake is the shared state of the fake steps: an ordered event log and
// per-key knobs. Every step notes its name, so tests can check the order.
type bgFake struct {
	mu          sync.Mutex
	events      []string
	builds      map[string]int
	parked      map[string]bool
	blocked     map[string]bool
	parkErr     map[string]error
	bootErr     map[string]error
	rt          map[string]bool
	dropErr     error
	teardowns   int
	teardownErr error
	gate        chan struct{} // nil: boots return at once; else a boot waits for gate or its ctx
}

func newBGFake() *bgFake {
	return &bgFake{
		builds: map[string]int{}, parked: map[string]bool{}, blocked: map[string]bool{},
		parkErr: map[string]error{}, bootErr: map[string]error{}, rt: map[string]bool{},
	}
}

func (f *bgFake) note(e string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
}

func (f *bgFake) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.events...)
}

// pos is the index of the first event equal to e, or -1.
func pos(events []string, e string) int {
	for i, x := range events {
		if x == e {
			return i
		}
	}
	return -1
}

// touched lists the events that name key, so a refused account's steps can be
// checked: there must be none.
func touched(events []string, key string) []string {
	var out []string
	for _, e := range events {
		if strings.Contains(e, key) {
			out = append(out, e)
		}
	}
	return out
}

func (f *bgFake) buildCount(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.builds[key]
}

func (f *bgFake) realtimeOf(key string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rt[key]
}

// bgFakePool implements bgPool with the Park contract of accountPool: one
// client per key, and Has reports pooled keys.
type bgFakePool struct{ f *bgFake }

func (p *bgFakePool) Park(s session, fresh bool) error {
	key := workspaces.Key(s.creds)
	p.f.note(fmt.Sprintf("park:%s:fresh=%t", key, fresh))
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	if err := p.f.parkErr[key]; err != nil {
		return err
	}
	if p.f.parked[key] {
		return errors.New("already parked")
	}
	p.f.parked[key] = true
	return nil
}

func (p *bgFakePool) Has(key string) bool {
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	return p.f.parked[key]
}

func (p *bgFakePool) Drop(key string) error {
	p.f.note("drop:" + key)
	p.f.mu.Lock()
	defer p.f.mu.Unlock()
	delete(p.f.parked, key)
	return p.f.dropErr
}

func (p *bgFakePool) Teardown() error {
	p.f.mu.Lock()
	p.f.teardowns++
	err := p.f.teardownErr
	p.f.mu.Unlock()
	p.f.note("teardown")
	return err
}

// bgTestDeps wires fakes for every step. Each step notes "<step>:<key>".
func bgTestDeps(f *bgFake, saved []workspaces.Account, noRealtime bool) bgDeps {
	return bgDeps{
		Pool:  &bgFakePool{f: f},
		Saved: func() []workspaces.Account { return saved },
		Blocked: func(c slack.Creds) bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.blocked[workspaces.Key(c)]
		},
		Build: func(c slack.Creds) session {
			key := workspaces.Key(c)
			f.mu.Lock()
			f.builds[key]++
			f.mu.Unlock()
			f.note("build:" + key)
			return session{creds: c}
		},
		Prepare: func(s session) { f.note("prepare:" + workspaces.Key(s.creds)) },
		Activate: func(s session) {
			f.note("activate:" + workspaces.Key(s.creds))
		},
		SetRealtime: func(s session, on bool) {
			key := workspaces.Key(s.creds)
			f.mu.Lock()
			f.rt[key] = on
			f.mu.Unlock()
			f.note(fmt.Sprintf("realtime:%s:%t", key, on))
		},
		Boot: func(ctx context.Context, s session) error {
			key := workspaces.Key(s.creds)
			f.note("boot:" + key)
			f.mu.Lock()
			err := f.bootErr[key]
			gate := f.gate
			f.mu.Unlock()
			if gate != nil {
				select {
				case <-gate:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return err
		},
		NoRealtime: noRealtime,
	}
}

func bgAcct(name string, c slack.Creds) workspaces.Account {
	return workspaces.Account{ID: workspaces.Key(c), Name: name, Creds: c}
}

// gridCreds is a Grid account: its org, team, user and d cookie.
func gridCreds(org, team, user, cookie string) slack.Creds {
	return slack.Creds{EnterpriseID: org, Team: team, UserID: user, Cookie: cookie}
}

func mustBG(t *testing.T, d bgDeps) *backgroundSessions {
	t.Helper()
	b, err := newBackgroundSessions(d)
	if err != nil {
		t.Fatalf("newBackgroundSessions: %v", err)
	}
	return b
}

func statusOf(t *testing.T, b *backgroundSessions, key string) BackgroundStatus {
	t.Helper()
	for _, st := range b.Status() {
		if st.Key == key {
			return st
		}
	}
	t.Fatalf("no status for %s; have %+v", key, b.Status())
	return BackgroundStatus{}
}

// waitFor polls cond for up to 5 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestBackgroundStartOrderParkFirst(t *testing.T) {
	f := newBGFake()
	c := slack.Creds{Team: "T1", UserID: "U1", Cookie: "xoxd-1"}
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("one", c)}, false))
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	key := workspaces.Key(c)
	ev := f.log()
	want := []string{
		"build:" + key,
		fmt.Sprintf("park:%s:fresh=false", key),
		"prepare:" + key,
		"activate:" + key,
		fmt.Sprintf("realtime:%s:true", key),
		"boot:" + key,
	}
	last := -1
	for _, w := range want {
		p := pos(ev, w)
		if p <= last {
			t.Fatalf("event %q at %d; want after %d. log: %v", w, p, last, ev)
		}
		last = p
	}
	if st := statusOf(t, b, key); st.State != BGReady || !st.Realtime {
		t.Fatalf("status = %+v; want ready with realtime", st)
	}
}

func TestBackgroundNoRealtimeStillBootsWithoutSocket(t *testing.T) {
	f := newBGFake()
	c := gridCreds("E1", "T1", "U1", "xoxd-1")
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("one", c)}, true))
	b.StartSaved()
	if _, ok := b.NoteLive(gridCreds("E2", "T9", "U9", "xoxd-live")); !ok {
		t.Fatal("NoteLive refused a clean identity under -no-realtime")
	}
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	key := workspaces.Key(c)
	if f.realtimeOf(key) {
		t.Fatal("socket opened under -no-realtime")
	}
	st := statusOf(t, b, key)
	if st.State != BGReady || st.Realtime || pos(f.log(), "boot:"+key) < 0 {
		t.Fatalf("status = %+v; want ready (polling) with no socket", st)
	}
}

func TestBackgroundDistinctOrgsEachGetOneSocket(t *testing.T) {
	f := newBGFake()
	a := gridCreds("E1", "T1", "U1", "xoxd-a")
	c := gridCreds("E2", "T1", "U1", "xoxd-c") // same user, other org
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("a", a), bgAcct("c", c)}, false))
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, cr := range []slack.Creds{a, c} {
		if key := workspaces.Key(cr); !statusOf(t, b, key).Realtime || !f.realtimeOf(key) {
			t.Fatalf("%s: want its own socket", key)
		}
	}
}

// A second Grid org+user is refused before anything is built, with or
// without -no-realtime: polling is API traffic too.
func TestBackgroundGridOrgUserDuplicateRefusedBeforeAnyCall(t *testing.T) {
	for _, noRT := range []bool{false, true} {
		f := newBGFake()
		liveCreds := gridCreds("E1", "T1", "U1", "xoxd-live")
		other := gridCreds("E1", "T2", "U1", "xoxd-other") // same org and user, other team
		b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("other", other)}, noRT))
		if _, ok := b.NoteLive(liveCreds); !ok {
			t.Fatal("the foreground should claim on a clean start")
		}
		b.StartSaved()
		if err := b.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		key := workspaces.Key(other)
		if n := f.buildCount(key); n != 0 {
			t.Fatalf("noRT=%t: built %d times for a refused account", noRT, n)
		}
		if ev := touched(f.log(), key); len(ev) != 0 {
			t.Fatalf("noRT=%t: refused account touched: %v", noRT, ev)
		}
		st := statusOf(t, b, key)
		if st.State != "switch to connect" || st.Realtime {
			t.Fatalf("noRT=%t: status = %+v; want switch to connect", noRT, st)
		}
		if !strings.Contains(st.Reason, "Grid org and user") || !strings.Contains(st.Reason, workspaces.Key(liveCreds)) {
			t.Fatalf("noRT=%t: reason %q doesn't name the holder", noRT, st.Reason)
		}
	}
}

// A shared d cookie is refused, and the cookie's spelling doesn't matter:
// the browser's URL encoding and the decoded form are the same session.
func TestBackgroundSharedCookieRefusedBeforeAnyCall(t *testing.T) {
	f := newBGFake()
	live := slack.Creds{Team: "T1", UserID: "U1", Cookie: "xoxd%2Babc%2Fdef"}
	other := slack.Creds{Team: "T2", UserID: "U2", Cookie: "xoxd+abc/def"}
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("other", other)}, false))
	b.NoteLive(live)
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	key := workspaces.Key(other)
	if n := f.buildCount(key); n != 0 {
		t.Fatalf("built %d times for a shared cookie", n)
	}
	st := statusOf(t, b, key)
	if st.State != BGSwitch || !strings.Contains(st.Reason, "this Slack session") {
		t.Fatalf("status = %+v; want switch to connect", st)
	}
	for _, s := range []string{"xoxd", "abc", "def"} {
		if strings.Contains(st.Reason, s) {
			t.Fatalf("reason leaked cookie text %q", s)
		}
	}
}

func TestNormalizeCookieDedupesSpellings(t *testing.T) {
	same := []string{"xoxd%2Babc%2Fdef", "xoxd+abc/def", `"xoxd+abc/def"`, "  xoxd+abc/def  "}
	for _, s := range same {
		if got := normalizeCookie(s); got != "xoxd+abc/def" {
			t.Fatalf("normalizeCookie(%q) = %q", s, got)
		}
	}
	// a value that doesn't decode is used as it is
	if got := normalizeCookie("xoxd%zz"); got != "xoxd%zz" {
		t.Fatalf("undecodable cookie = %q", got)
	}
	if a, b := socketIdentities(slack.Creds{Cookie: "xoxd%2Ba"}), socketIdentities(slack.Creds{Cookie: "xoxd+a"}); len(a) != 1 || a[0] != b[0] {
		t.Fatalf("identities differ: %v vs %v", a, b)
	}
}

func TestBackgroundLiveDroppedClaimsFreeIdentity(t *testing.T) {
	f := newBGFake()
	liveCreds := gridCreds("E1", "T1", "U1", "xoxd-live")
	other := gridCreds("E1", "T2", "U1", "xoxd-other")
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("other", other)}, false))
	b.NoteLive(liveCreds)
	b.DropClaims(workspaces.Key(liveCreds)) // the live client was retired
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !f.realtimeOf(workspaces.Key(other)) {
		t.Fatalf("still refused after the holder was dropped: %+v", statusOf(t, b, workspaces.Key(other)))
	}
}

func TestBackgroundSkipsLivePooledAndBlockedWithoutBuilding(t *testing.T) {
	f := newBGFake()
	live := slack.Creds{Team: "T1", UserID: "U1"}
	pooled := slack.Creds{Team: "T2", UserID: "U2"}
	blocked := slack.Creds{Team: "T3", UserID: "U3"}
	normal := slack.Creds{Team: "T4", UserID: "U4"}
	f.parked[workspaces.Key(pooled)] = true
	f.blocked[workspaces.Key(blocked)] = true
	saved := []workspaces.Account{bgAcct("live", live), bgAcct("pooled", pooled), bgAcct("blocked", blocked), bgAcct("normal", normal)}
	b := mustBG(t, bgTestDeps(f, saved, false))
	b.NoteLive(live)
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, c := range []slack.Creds{live, pooled, blocked} {
		if n := f.buildCount(workspaces.Key(c)); n != 0 {
			t.Fatalf("%s built %d times; want none", workspaces.Key(c), n)
		}
	}
	if f.buildCount(workspaces.Key(normal)) != 1 {
		t.Fatal("the normal account was not started")
	}
	if st := statusOf(t, b, workspaces.Key(blocked)); st.State != BGSkipped || !strings.Contains(st.Reason, "sign-out") {
		t.Fatalf("blocked status = %+v", st)
	}
	if st := statusOf(t, b, workspaces.Key(live)); st.State != BGSkipped || !strings.Contains(st.Reason, "active") {
		t.Fatalf("live status = %+v", st)
	}
}

func TestBackgroundUnreadableSignOutRecordBlocksEverything(t *testing.T) {
	f := newBGFake()
	c1 := slack.Creds{Team: "T1", UserID: "U1"}
	c2 := slack.Creds{Team: "T2", UserID: "U2"}
	deps := bgTestDeps(f, []workspaces.Account{bgAcct("1", c1), bgAcct("2", c2)}, false)
	deps.Blocked = func(slack.Creds) bool { return true } // hub.blocks on an unreadable record
	b := mustBG(t, deps)
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if f.buildCount(workspaces.Key(c1))+f.buildCount(workspaces.Key(c2)) != 0 {
		t.Fatal("an account was built while the sign-out record was unreadable")
	}
}

func TestBackgroundParkFailureIsolatedAndDropsNothing(t *testing.T) {
	f := newBGFake()
	bad := gridCreds("E1", "T1", "U1", "xoxd-bad")
	good := slack.Creds{Team: "T2", UserID: "U2"}
	f.parkErr[workspaces.Key(bad)] = errors.New("refused")
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("bad", bad), bgAcct("good", good)}, false))
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	ev := f.log()
	if ev := touched(ev, workspaces.Key(bad)); len(ev) != 2 { // build and park only
		t.Fatalf("a failed park went on: %v", ev)
	}
	if pos(ev, "drop:"+workspaces.Key(bad)) >= 0 {
		t.Fatal("a failed park was dropped; Park already discards its own session")
	}
	if st := statusOf(t, b, workspaces.Key(bad)); st.State != BGFailed {
		t.Fatalf("status = %+v; want failed", st)
	}
	if st := statusOf(t, b, workspaces.Key(good)); st.State != BGReady {
		t.Fatalf("a failed neighbour stopped the next account: %+v", st)
	}
	if n := b.claims.count(); n != 0 {
		t.Fatalf("claims = %d after a failed park; want 0", n)
	}
}

func TestBackgroundStartSavedIsOneShot(t *testing.T) {
	f := newBGFake()
	c := slack.Creds{Team: "T1", UserID: "U1"}
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("one", c)}, false))
	b.StartSaved()
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := f.buildCount(workspaces.Key(c)); n != 1 {
		t.Fatalf("built %d sessions for one key; want 1", n)
	}
}

// A failed boot drops the pooled client (before teardown), gives its claims
// back, and never starts the account again.
func TestBackgroundBootFailureDropsPooledClientAndReleasesClaims(t *testing.T) {
	f := newBGFake()
	c := gridCreds("E1", "T1", "U1", "xoxd-1")
	key := workspaces.Key(c)
	f.bootErr[key] = errors.New("network down")
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("one", c)}, false))
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st := statusOf(t, b, key)
	if st.State != BGFailed || !strings.Contains(st.Reason, "network down") {
		t.Fatalf("status = %+v; want failed with the boot error", st)
	}
	ev := f.log()
	if pos(ev, "drop:"+key) < 0 || pos(ev, "drop:"+key) > pos(ev, "teardown") {
		t.Fatalf("drop missing or after teardown: %v", ev)
	}
	if n := b.claims.count(); n != 0 {
		t.Fatalf("claims kept after a failed boot: %d", n)
	}
	if b.deps.Pool.Has(key) {
		t.Fatal("pool still has the failed client")
	}
}

func TestBackgroundOkBootIsNotDropped(t *testing.T) {
	f := newBGFake()
	c := slack.Creds{Team: "T1", UserID: "U1"}
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("one", c)}, false))
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if pos(f.log(), "drop:"+workspaces.Key(c)) >= 0 {
		t.Fatal("a booted account was dropped")
	}
}

func TestBackgroundDropErrorReported(t *testing.T) {
	f := newBGFake()
	f.dropErr = errors.New("disk full")
	c := slack.Creds{Team: "T1", UserID: "U1"}
	f.bootErr[workspaces.Key(c)] = errors.New("network down")
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("one", c)}, false))
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if st := statusOf(t, b, workspaces.Key(c)); !strings.Contains(st.Reason, "disk full") {
		t.Fatalf("status = %+v; want the drop error reported", st)
	}
}

func TestBackgroundCloseCancelsBootsThenTearsDown(t *testing.T) {
	f := newBGFake()
	f.gate = make(chan struct{}) // never opened: boots run until Close cancels them
	c := slack.Creds{Team: "T1", UserID: "U1"}
	key := workspaces.Key(c)
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("one", c)}, false))
	b.StartSaved()
	waitFor(t, "boot to start", func() bool { return pos(f.log(), "boot:"+key) >= 0 })

	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	ev := f.log()
	if ev[len(ev)-1] != "teardown" {
		t.Fatalf("last event = %q; want teardown after the boots stopped. log: %v", ev[len(ev)-1], ev)
	}
	if st := statusOf(t, b, key); st.State != BGFailed || st.Reason != "stopped by shutdown" {
		t.Fatalf("status = %+v; want stopped by shutdown", st)
	}
	f.mu.Lock()
	td := f.teardowns
	f.mu.Unlock()
	if td != 1 {
		t.Fatalf("teardowns = %d; want 1", td)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	b.StartSaved()
	if n := f.buildCount(key); n != 1 {
		t.Fatalf("StartSaved after Close built again: %d", n)
	}
	f.mu.Lock()
	td = f.teardowns
	f.mu.Unlock()
	if td != 1 {
		t.Fatalf("teardowns after second Close = %d; want 1", td)
	}
}

func TestBackgroundCloseReturnsTeardownError(t *testing.T) {
	f := newBGFake()
	f.teardownErr = errors.New("flush failed")
	b := mustBG(t, bgTestDeps(f, nil, false))
	if err := b.Close(); err == nil || err.Error() != "flush failed" {
		t.Fatalf("Close = %v; want the teardown error", err)
	}
	if err := b.Close(); err == nil || err.Error() != "flush failed" {
		t.Fatalf("second Close = %v; want the same error", err)
	}
}

func TestBackgroundNewRejectsMissingDeps(t *testing.T) {
	f := newBGFake()
	full := bgTestDeps(f, nil, false)
	if _, err := newBackgroundSessions(bgDeps{}); err == nil {
		t.Fatal("empty deps accepted")
	}
	noBoot := full
	noBoot.Boot = nil
	if _, err := newBackgroundSessions(noBoot); err == nil || !strings.Contains(err.Error(), "Boot") {
		t.Fatalf("missing Boot: err = %v", err)
	}
	if _, err := newBackgroundSessions(full); err != nil {
		t.Fatalf("full deps rejected: %v", err)
	}
}

func TestBackgroundStatusSortedAndCoversEveryAccount(t *testing.T) {
	f := newBGFake()
	saved := []workspaces.Account{
		bgAcct("z", slack.Creds{Team: "TZ", UserID: "UZ"}),
		bgAcct("a", slack.Creds{Team: "TA", UserID: "UA"}),
	}
	b := mustBG(t, bgTestDeps(f, saved, false))
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st := b.Status()
	if len(st) != 2 || st[0].Key != "TA/UA" || st[1].Key != "TZ/UZ" {
		t.Fatalf("Status = %+v; want two entries sorted by key", st)
	}
}

func TestSocketClaimsRefusePartialClaims(t *testing.T) {
	s := &socketClaims{held: map[string]string{}}
	if _, ok := s.claim("a", gridCreds("E1", "T1", "U1", "xoxd-a")); !ok {
		t.Fatal("first claim refused")
	}
	// Shares the org+user with a, and has its own cookie: must take nothing.
	if conf, ok := s.claim("b", gridCreds("E1", "T2", "U1", "xoxd-b")); ok || conf.Kind != "org+user" || conf.Owner != "a" {
		t.Fatalf("conflict = %+v ok=%t; want org+user held by a", conf, ok)
	}
	// The refused cookie was not taken by b, so an unrelated owner gets it.
	if _, ok := s.claim("c", slack.Creds{Cookie: "xoxd-b"}); !ok {
		t.Fatal("a refused claim left its cookie behind")
	}
	s.release("a")
	s.release("c")
	if _, ok := s.claim("b", gridCreds("E1", "T2", "U1", "xoxd-b")); !ok {
		t.Fatal("identity not freed by release")
	}
	// The same owner claiming again is a no-op, not a conflict.
	if _, ok := s.claim("b", gridCreds("E1", "T2", "U1", "xoxd-b")); !ok {
		t.Fatal("re-claim by the same owner refused")
	}
}

func TestBackgroundConcurrentStartAndCloseRace(t *testing.T) {
	f := newBGFake()
	var saved []workspaces.Account
	for i := 0; i < 8; i++ {
		saved = append(saved, bgAcct(fmt.Sprint(i), gridCreds("E1", fmt.Sprintf("T%d", i), "U1", fmt.Sprintf("xoxd-%d", i))))
	}
	f.gate = make(chan struct{})
	b := mustBG(t, bgTestDeps(f, saved, false))
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); b.StartSaved() }()
	}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = b.Close() }()
	}
	wg.Wait()
	total := 0
	for _, acc := range saved {
		n := f.buildCount(workspaces.Key(acc.Creds))
		if n > 1 {
			t.Fatalf("%s built %d times", workspaces.Key(acc.Creds), n)
		}
		total += n
	}
	// All eight share one Grid org+user: at most one of them may ever be built.
	if total > 1 {
		t.Fatalf("%d sessions built for one Grid org+user", total)
	}
}

// The tests below use the real accountPool and accountHub (desktop clients,
// temp files, no network). Only Boot is faked.

// realBGDeps wires the real pool and hub. builds counts Build calls.
func realBGDeps(l *lifecycle, p *accountPool, saved []workspaces.Account, boot func(context.Context, session) error, builds *int) bgDeps {
	return bgDeps{
		Pool:    p,
		Saved:   func() []workspaces.Account { return saved },
		Blocked: l.hub.blocks,
		Build: func(c slack.Creds) session {
			*builds++
			return poolBuild(l.hub)(c)
		},
		Prepare:     func(session) {},
		Activate:    func(s session) { s.c.FlushSession() },
		SetRealtime: setSessionRealtime,
		Boot:        boot,
	}
}

func TestRealPoolDropKeepsSavedAccount(t *testing.T) {
	l, p := poolSetup(t)
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	poolLive(t, l, c1)
	poolPark(t, p, c2)
	before := poolFileBytes(t, l.creds)
	if err := p.Drop(workspaces.Key(c2)); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	if p.Has(workspaces.Key(c2)) {
		t.Fatal("dropped client still pooled")
	}
	if _, ok := poolStored(l, workspaces.Key(c2)); !ok {
		t.Fatal("Drop deleted the saved account")
	}
	if poolFileBytes(t, l.creds) != before {
		t.Fatal("Drop changed creds.json")
	}
	if err := p.Drop(workspaces.Key(c2)); err != nil {
		t.Fatalf("Drop of an unknown key: %v", err)
	}
	if err := p.Drop(workspaces.Key(c1)); !errors.Is(err, errActiveAccount) {
		t.Fatalf("Drop of the active account: %v", err)
	}
}

// Drop saves the client's last rotation first, and a rotation after the drop
// saves nothing.
func TestRealPoolDropFlushesRotationFirst(t *testing.T) {
	l, p := poolSetup(t)
	c1, c2 := poolDeskCreds(1), poolDeskCreds(2)
	poolLive(t, l, c1)
	s2 := poolPark(t, p, c2)
	key := workspaces.Key(c2)
	s2.c.SetSessionCookie("xoxd-2-rotated") // not flushed yet
	if err := p.Drop(key); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	if got, ok := poolStored(l, key); !ok || got != "xoxd-2-rotated" {
		t.Fatalf("saved cookie = %q (ok %t); want the rotation Drop flushed", got, ok)
	}
	poolRotate(s2, "xoxd-2-late")
	if got, _ := poolStored(l, key); got != "xoxd-2-rotated" {
		t.Fatalf("a rotation after Drop saved: %q", got)
	}
}

// Real orchestrator: a Grid org+user already connected refuses the second
// account before anything is built, and the live account is untouched.
func TestRealOrchestratorRefusesGridDuplicateBeforeBuild(t *testing.T) {
	l, p := poolSetup(t)
	live := poolDeskCreds(1)
	live.EnterpriseID, live.UserID = "E1", "UGRID"
	dup := poolDeskCreds(2)
	dup.EnterpriseID, dup.UserID = "E1", "UGRID"
	poolLive(t, l, live)
	builds := 0
	boot := func(context.Context, session) error { return nil }
	b := mustBG(t, realBGDeps(l, p, []workspaces.Account{bgAcct("dup", dup)}, boot, &builds))
	if _, ok := b.NoteLive(live); !ok {
		t.Fatal("the foreground should claim")
	}
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if builds != 0 || p.Has(workspaces.Key(dup)) {
		t.Fatalf("builds=%d pooled=%t for a refused duplicate", builds, p.Has(workspaces.Key(dup)))
	}
	if st := statusOf(t, b, workspaces.Key(dup)); st.State != "switch to connect" {
		t.Fatalf("status = %+v", st)
	}
	if _, ok := poolStored(l, workspaces.Key(live)); !ok {
		t.Fatal("the live account's saved entry is gone")
	}
}

// Real orchestrator: a failed boot removes the pooled client and keeps the
// saved account, so it can be switched to later.
func TestRealOrchestratorFailedBootKeepsSavedAccount(t *testing.T) {
	l, p := poolSetup(t)
	c := poolDeskCreds(3)
	if err := l.ws.Upsert(c, "three"); err != nil {
		t.Fatal(err)
	}
	builds := 0
	boot := func(context.Context, session) error { return errors.New("network down") }
	b := mustBG(t, realBGDeps(l, p, []workspaces.Account{bgAcct("three", c)}, boot, &builds))
	b.StartSaved()
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	key := workspaces.Key(c)
	if builds != 1 {
		t.Fatalf("builds = %d; want 1", builds)
	}
	if p.Has(key) {
		t.Fatal("failed boot left the client pooled")
	}
	if _, ok := poolStored(l, key); !ok {
		t.Fatal("failed boot deleted the saved account")
	}
	if st := statusOf(t, b, key); st.State != BGFailed {
		t.Fatalf("status = %+v; want failed", st)
	}
}

func TestBackgroundTransientBootFailureRetriesAndRecovers(t *testing.T) {
	f := newBGFake()
	c := gridCreds("E1", "T1", "U1", "xoxd-retry")
	key := workspaces.Key(c)
	attempts := 0
	deps := bgTestDeps(f, []workspaces.Account{bgAcct("one", c)}, false)
	deps.RetryDelays = []time.Duration{5 * time.Millisecond, 10 * time.Millisecond}
	deps.Boot = func(ctx context.Context, s session) error {
		f.mu.Lock()
		attempts++
		n := attempts
		f.mu.Unlock()
		if n == 1 {
			return errors.New("temporary dns error")
		}
		return nil
	}
	b := mustBG(t, deps)
	b.StartSaved()
	waitFor(t, "retry to succeed", func() bool {
		for _, st := range b.Status() {
			if st.Key == key && st.State == BGReady {
				return true
			}
		}
		return false
	})
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := f.buildCount(key); n != 2 {
		t.Fatalf("builds = %d, want 2 (initial + 1 retry)", n)
	}
}

func TestBackgroundBootRetryStopsAtLimit(t *testing.T) {
	f := newBGFake()
	c := gridCreds("E1", "T1", "U1", "xoxd-fail")
	key := workspaces.Key(c)
	f.bootErr[key] = errors.New("persistent error")
	deps := bgTestDeps(f, []workspaces.Account{bgAcct("one", c)}, false)
	deps.RetryDelays = []time.Duration{2 * time.Millisecond, 2 * time.Millisecond}
	b := mustBG(t, deps)
	b.StartSaved()
	waitFor(t, "retries exhausted", func() bool {
		return f.buildCount(key) == 3 && !b.deps.Pool.Has(key) && b.claims.count() == 0
	})
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if st := statusOf(t, b, key); st.State != BGFailed || !strings.Contains(st.Reason, "persistent error") {
		t.Fatalf("status = %+v; want failed after retries exhausted", st)
	}
}

func TestBackgroundAuthFailureDoesNotRetry(t *testing.T) {
	f := newBGFake()
	c := slack.Creds{Team: "T1", UserID: "U1", Cookie: "xoxd-auth"}
	key := workspaces.Key(c)
	deps := bgTestDeps(f, []workspaces.Account{bgAcct("one", c)}, false)
	deps.RetryDelays = []time.Duration{2 * time.Millisecond, 2 * time.Millisecond}
	deps.Boot = func(context.Context, session) error { return errSignedOut }
	b := mustBG(t, deps)
	b.StartSaved()
	time.Sleep(30 * time.Millisecond)
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := f.buildCount(key); n != 1 {
		t.Fatalf("auth failure retried: builds = %d, want 1", n)
	}
}

func TestSocketClaimsReplaceUpdatesRotatedCookie(t *testing.T) {
	s := &socketClaims{held: map[string]string{}}
	c1 := gridCreds("E1", "T1", "U1", "xoxd-old")
	if _, ok := s.replace("E1/T1/U1", c1); !ok {
		t.Fatal("initial replace failed")
	}
	c1Rot := gridCreds("E1", "T1", "U1", "xoxd-new")
	if _, ok := s.replace("E1/T1/U1", c1Rot); !ok {
		t.Fatal("cookie rotation replace failed")
	}
	if !s.holds("E1/T1/U1", c1Rot) {
		t.Fatal("owner should hold rotated cookie")
	}
	if s.holds("E1/T1/U1", c1) {
		t.Fatal("stale cookie hash should have been replaced")
	}
	// Another owner taking the rotated cookie must be refused.
	if conf, ok := s.claim("T2/U2", slack.Creds{Cookie: "xoxd-new"}); ok || conf.Kind != "cookie" {
		t.Fatalf("expected cookie conflict on rotated hash, got %+v ok=%v", conf, ok)
	}
}

// Repro: live=B, StartSaved skips B; then B leaves foreground (DropClaims(B),
// NoteLive(C)), and StartSaved must start B in the background without creating
// duplicates on repeated calls.
func TestBackgroundFormerActiveAccountStartsAfterSwitch(t *testing.T) {
	f := newBGFake()
	cB := slack.Creds{Team: "TB", UserID: "UB", Cookie: "xoxd-b"}
	cC := slack.Creds{Team: "TC", UserID: "UC", Cookie: "xoxd-c"}
	keyB := workspaces.Key(cB)
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("B", cB), bgAcct("C", cC)}, false))
	t.Cleanup(func() { _ = b.Close() })

	if _, ok := b.NoteLive(cB); !ok {
		t.Fatal("NoteLive(B) refused")
	}
	b.StartSaved()
	waitFor(t, "C ready", func() bool { return statusOf(t, b, workspaces.Key(cC)).State == BGReady })
	if n := f.buildCount(keyB); n != 0 {
		t.Fatalf("active account B was built %d times", n)
	}
	if st := statusOf(t, b, keyB); st.State != BGSkipped {
		t.Fatalf("active account B status = %+v, want skipped", st)
	}

	// Switch foreground from B to C (non-pooled / Add workspace transition).
	b.DropClaims(keyB)
	if _, ok := b.NoteLive(cC); !ok {
		t.Fatal("NoteLive(C) refused")
	}
	b.StartSaved()
	waitFor(t, "former active B ready in background", func() bool {
		return statusOf(t, b, keyB).State == BGReady
	})
	// Repeat StartSaved must not duplicate B.
	b.StartSaved()
	if n := f.buildCount(keyB); n != 1 {
		t.Fatalf("B built %d times, want 1", n)
	}
}

// A Grid-conflicting account refused with BGSwitch can start once the holder
// releases its claims.
func TestBackgroundRefusedAccountStartsAfterHolderDrops(t *testing.T) {
	f := newBGFake()
	cA := gridCreds("E1", "T1", "U1", "xoxd-a")
	cB := gridCreds("E1", "T2", "U1", "xoxd-b")
	keyA, keyB := workspaces.Key(cA), workspaces.Key(cB)
	b := mustBG(t, bgTestDeps(f, []workspaces.Account{bgAcct("B", cB)}, false))
	t.Cleanup(func() { _ = b.Close() })

	if _, ok := b.NoteLive(cA); !ok {
		t.Fatal("NoteLive(A) refused")
	}
	b.StartSaved()
	if st := statusOf(t, b, keyB); st.State != BGSwitch {
		t.Fatalf("B status = %+v, want switch to connect", st)
	}
	if f.buildCount(keyB) != 0 {
		t.Fatal("refused B was built")
	}

	b.DropClaims(keyA)
	b.StartSaved()
	waitFor(t, "B ready after A dropped", func() bool {
		return statusOf(t, b, keyB).State == BGReady
	})
	if n := f.buildCount(keyB); n != 1 {
		t.Fatalf("B built %d times, want 1", n)
	}
}

// Exhausting boot retries leaves the account eligible for a later StartSaved
// once network conditions recover, rather than stuck until process restart.
func TestBackgroundExhaustedRetriesCanRestartOnNextStartSaved(t *testing.T) {
	f := newBGFake()
	c := slack.Creds{Team: "T1", UserID: "U1", Cookie: "xoxd-recover"}
	key := workspaces.Key(c)
	f.bootErr[key] = errors.New("offline")
	deps := bgTestDeps(f, []workspaces.Account{bgAcct("one", c)}, false)
	deps.RetryDelays = []time.Duration{2 * time.Millisecond}
	b := mustBG(t, deps)
	t.Cleanup(func() { _ = b.Close() })

	b.StartSaved()
	waitFor(t, "retries exhausted", func() bool {
		b.mu.Lock()
		busy := b.inFlight[key]
		b.mu.Unlock()
		return f.buildCount(key) == 2 && !busy && !b.deps.Pool.Has(key)
	})

	f.mu.Lock()
	delete(f.bootErr, key)
	f.mu.Unlock()

	b.StartSaved()
	waitFor(t, "recovered after next StartSaved", func() bool {
		return statusOf(t, b, key).State == BGReady
	})
	if n := f.buildCount(key); n != 3 {
		t.Fatalf("builds = %d, want 3 (2 failed + 1 recovered)", n)
	}
}
