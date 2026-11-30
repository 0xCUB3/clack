package main

// Background workspace sessions: the startup orchestration that keeps the
// saved accounts other than the live one connected in the background, on
// top of accountPool. It owns the order of the steps, the identity rules
// and the shutdown of what it started. It never removes a saved account
// (Forget, Promote and signOut stay with accounts.go and the UI), and it
// never touches the UI.
//
// Identity rule: one Slack session per Enterprise Grid org+user and per
// d cookie. A saved account whose org+user or cookie an active client
// already holds is refused entirely (state BGSwitch, "switch to connect"):
// nothing is built, parked or booted for it, so it makes no calls that could
// race the holder's. The rule applies with or without -no-realtime, since
// polling is API traffic too.
//
// For each saved account, once, in order:
//  1. skip it when it is the live account, already pooled, already started,
//     or when a sign-out for it is pending (blocked; an unreadable sign-out
//     record blocks every account)
//  2. reserve its identities; refuse it (BGSwitch) if another client holds one
//  3. build its client, core and store (no network yet)
//  4. Park: the pool installs its persister before anything else runs
//  5. prepare, then activate (DPoP setup, flushed through the persister)
//  6. realtime: the socket opens only when -no-realtime is off; otherwise
//     the core stays on polling
//  7. boot, on the orchestrator's context, in its own goroutine. A failed
//     boot drops the pooled client (Drop); the saved entry stays.
//
// Shutdown (Close): the context is cancelled and the goroutines here finish,
// then the pool tears its clients down. The pool owns each core's Shutdown.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/workspaces"
)

// defaultBGRetryDelays bounds background boot retries after transient errors.
var defaultBGRetryDelays = []time.Duration{
	5 * time.Second,
	15 * time.Second,
	45 * time.Second,
	2 * time.Minute,
}

// bgPool is the part of *accountPool the orchestrator uses.
type bgPool interface {
	Park(s session, fresh bool) error
	Has(key string) bool
	Drop(key string) error
	Teardown() error
}

// bgDeps are the injected steps. Every field is required (newBackgroundSessions
// checks). The real wiring is in main.go; tests use fakes.
type bgDeps struct {
	Pool bgPool
	// Saved is the saved set, read-only. The orchestrator never removes from it.
	Saved func() []workspaces.Account
	// Blocked reports a pending sign-out for creds, or an unreadable record
	// (hub.blocks).
	Blocked  func(slack.Creds) bool
	Build    func(slack.Creds) session
	Prepare  func(session)
	Activate func(session)
	// SetRealtime is called once per started session, before Boot, with the decision.
	SetRealtime func(s session, on bool)
	// Boot starts the session's core. ctx is the orchestrator's and is
	// cancelled by Close.
	Boot func(ctx context.Context, s session) error
	// NoRealtime is the -no-realtime setting: when true, no socket opens.
	NoRealtime bool
	// RetryDelays optionally overrides the backoff schedule for transient boot
	// failures (nil uses defaultBGRetryDelays; an empty non-nil slice disables retries).
	RetryDelays []time.Duration
}

// Status values for BackgroundStatus.State.
const (
	BGBooting = "booting"
	BGReady   = "ready"
	BGSkipped = "skipped"
	BGFailed  = "failed"
	// BGSwitch: the account's Grid org+user or d cookie is already connected
	// by another client. Nothing was built for it; switch to that account.
	BGSwitch = "switch to connect"
)

// BackgroundStatus is one saved account's outcome, for the parent to show or log.
// Reason is set for skipped, switch-to-connect and failed accounts.
type BackgroundStatus struct {
	Key, Name string
	State     string
	Realtime  bool
	Reason    string
}

// socketClaims records which active client holds an identity: an Enterprise
// Grid org+user, or a d cookie. Each identity has at most one owner (the
// client's workspaces key). Owners are keys, not objects, so a client moved
// between live and pooled (Promote) keeps its claims. Claims are taken
// whatever the realtime setting, because every client makes API calls.
type socketClaims struct {
	mu   sync.Mutex
	held map[string]string // identity -> owner key
}

// identityConflict says which claim refused a client and who holds it. It
// carries no secret: a cookie is only ever seen as a hash.
type identityConflict struct {
	Kind, Owner string
}

func (c identityConflict) reason() string {
	switch c.Kind {
	case "org+user":
		return fmt.Sprintf("this Grid org and user are already connected in Clack (%s): switch to it to connect", c.Owner)
	case "cookie":
		return fmt.Sprintf("this Slack session is already connected in Clack (%s): switch to it to connect", c.Owner)
	}
	return "already connected in Clack: switch to it to connect"
}

// normalizeCookie makes two spellings of one d cookie compare equal: the
// browser's URL encoding (%2B for +, %2F for /) and the decoded form, with
// surrounding space and quotes dropped. PathUnescape keeps a literal "+".
// A value that doesn't decode is used as it is.
func normalizeCookie(raw string) string {
	s := strings.Trim(strings.TrimSpace(raw), `"`)
	if u, err := url.PathUnescape(s); err == nil {
		s = u
	}
	return strings.TrimSpace(s)
}

// socketIdentities are the identities a client claims. An Enterprise Grid
// org+user claims its org-wide session. The d cookie claims the Slack session
// itself: two clients on one cookie are one session to Slack.
func socketIdentities(c slack.Creds) []string {
	var out []string
	if c.EnterpriseID != "" && c.UserID != "" {
		out = append(out, "org+user:"+strings.TrimSpace(c.EnterpriseID)+"/"+strings.TrimSpace(c.UserID))
	}
	if ck := normalizeCookie(c.Cookie); ck != "" {
		sum := sha256.Sum256([]byte(ck))
		out = append(out, "cookie:"+hex.EncodeToString(sum[:]))
	}
	return out
}

// claim takes every identity of c for owner. It takes nothing when another
// owner holds one of them: no partial claims. Taking the same identity again
// for the same owner is a no-op.
func (s *socketClaims) claim(owner string, c slack.Creds) (identityConflict, bool) {
	ids := socketIdentities(c)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if o, ok := s.held[id]; ok && o != owner {
			kind, _, _ := strings.Cut(id, ":")
			return identityConflict{Kind: kind, Owner: o}, false
		}
	}
	for _, id := range ids {
		s.held[id] = owner
	}
	return identityConflict{}, true
}

// replace atomically updates owner's claims to c's current identities (so a
// rotated d cookie replaces the previous cookie hash without releasing owner's
// claims in between). If another owner holds any identity of c, nothing changes.
func (s *socketClaims) replace(owner string, c slack.Creds) (identityConflict, bool) {
	ids := socketIdentities(c)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if o, ok := s.held[id]; ok && o != owner {
			kind, _, _ := strings.Cut(id, ":")
			return identityConflict{Kind: kind, Owner: o}, false
		}
	}
	for id, o := range s.held {
		if o == owner {
			delete(s.held, id)
		}
	}
	for _, id := range ids {
		s.held[id] = owner
	}
	return identityConflict{}, true
}

// holds reports whether owner holds every identity of c.
func (s *socketClaims) holds(owner string, c slack.Creds) bool {
	ids := socketIdentities(c)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if s.held[id] != owner {
			return false
		}
	}
	return true
}

// release drops every claim of owner.
func (s *socketClaims) release(owner string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, o := range s.held {
		if o == owner {
			delete(s.held, id)
		}
	}
}

// clear drops every claim. Used at shutdown, once no client is left running.
func (s *socketClaims) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held = map[string]string{}
}

// count reports how many identities are claimed (tests).
func (s *socketClaims) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.held)
}

// backgroundSessions is the orchestrator. Its methods are safe for
// concurrent use. StartSaved does blocking work (Park, Activate, Build), so
// call it off the UI goroutine.
type backgroundSessions struct {
	deps   bgDeps
	claims *socketClaims
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup // StartSaved and the boots it starts

	closeOnce sync.Once
	closeErr  error

	mu       sync.Mutex
	closed   bool
	liveKey  string
	inFlight map[string]bool // keys currently starting, booting, or retrying
	status   map[string]*BackgroundStatus
}

// newBackgroundSessions checks deps and returns an idle orchestrator.
func newBackgroundSessions(d bgDeps) (*backgroundSessions, error) {
	var missing string
	switch {
	case d.Pool == nil:
		missing = "Pool"
	case d.Saved == nil:
		missing = "Saved"
	case d.Blocked == nil:
		missing = "Blocked"
	case d.Build == nil:
		missing = "Build"
	case d.Prepare == nil:
		missing = "Prepare"
	case d.Activate == nil:
		missing = "Activate"
	case d.SetRealtime == nil:
		missing = "SetRealtime"
	case d.Boot == nil:
		missing = "Boot"
	}
	if missing != "" {
		return nil, errors.New("background sessions: missing " + missing)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &backgroundSessions{
		deps: d, claims: &socketClaims{held: map[string]string{}},
		ctx: ctx, cancel: cancel,
		inFlight: map[string]bool{}, status: map[string]*BackgroundStatus{},
	}, nil
}

// NoteLive records the live (foreground) account and claims its identities,
// whatever the realtime setting: the foreground polls or sockets either way.
// Call it after the foreground starts and before StartSaved. It returns the
// conflict and false when a background client already holds an identity; the
// foreground keeps running and the parent should log it.
func (b *backgroundSessions) NoteLive(c slack.Creds) (identityConflict, bool) {
	key := workspaces.Key(c)
	b.mu.Lock()
	b.liveKey = key
	b.mu.Unlock()
	return b.claims.replace(key, c)
}

// UpdateClaims refreshes the identity claims of an already-live or pooled
// account after a cookie rotation.
func (b *backgroundSessions) UpdateClaims(c slack.Creds) (identityConflict, bool) {
	key := workspaces.Key(c)
	if key == "" {
		return identityConflict{}, false
	}
	return b.claims.replace(key, c)
}

// HasClaims reports whether c's account currently holds all of its realtime
// identity claims.
func (b *backgroundSessions) HasClaims(c slack.Creds) bool {
	key := workspaces.Key(c)
	if key == "" {
		return false
	}
	return b.claims.holds(key, c)
}

// DropClaims releases the identity claims of key. Call it when the live
// client of key is retired (sign-out, or a fresh sign-in replacing it).
// Promote needs no call: the client keeps its key.
func (b *backgroundSessions) DropClaims(key string) {
	b.mu.Lock()
	if b.liveKey == key {
		b.liveKey = ""
	}
	b.mu.Unlock()
	b.claims.release(key)
}

// StartSaved starts every saved account that is not live, pooled, blocked,
// refused or already starting/booting, one at a time, in the saved order. It
// returns once the parks and preparations are done. Boots run in their own
// goroutines and Close waits for them. Repeated calls are safe (already-pooled
// or in-flight accounts are never duplicated), while accounts that were
// previously active, refused, or exhausted retries can start once eligible.
func (b *backgroundSessions) StartSaved() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.wg.Add(1)
	b.mu.Unlock()
	defer b.wg.Done()
	for _, acc := range b.deps.Saved() {
		b.startOne(acc)
	}
}

func (b *backgroundSessions) clearInFlight(key string) {
	b.mu.Lock()
	delete(b.inFlight, key)
	b.mu.Unlock()
}

// startOne runs the steps for one saved account (see the file comment).
func (b *backgroundSessions) startOne(acc workspaces.Account) {
	c := acc.Creds
	key := workspaces.Key(c)
	b.mu.Lock()
	if b.closed || b.inFlight[key] {
		b.mu.Unlock()
		return
	}
	liveKey := b.liveKey
	st := b.status[key]
	if st == nil {
		st = &BackgroundStatus{Key: key, Name: acc.Name}
		b.status[key] = st
	} else {
		st.Name = acc.Name
	}
	b.inFlight[key] = true
	b.mu.Unlock()

	releaseInFlight := true
	defer func() {
		if releaseInFlight {
			b.clearInFlight(key)
		}
	}()

	switch {
	case acc.ID != key:
		b.setState(st, BGSkipped, "the saved entry doesn't match its credentials")
		return
	case key == liveKey:
		b.setState(st, BGSkipped, "it is the active account")
		return
	case b.deps.Pool.Has(key):
		// Preserve BGReady on repeat StartSaved calls for already-connected accounts.
		b.mu.Lock()
		alreadyReady := st.State == BGReady
		b.mu.Unlock()
		if !alreadyReady {
			b.setState(st, BGSkipped, "it is already connected in the background")
		}
		return
	case b.deps.Blocked(c):
		b.setState(st, BGSkipped, "a sign-out for it is pending, or the sign-out record can't be read")
		return
	}

	// Reserve the identities before anything is built: a refused account
	// makes no call of any kind. The closed, liveKey and claim checks share one
	// lock, so once Close or NoteLive has run, no conflicting account can build.
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		b.setState(st, BGSkipped, "shut down before it started")
		return
	}
	if b.liveKey == key {
		b.mu.Unlock()
		b.setState(st, BGSkipped, "it is the active account")
		return
	}
	conflict, ok := b.claims.claim(key, c)
	b.mu.Unlock()
	if !ok {
		b.setState(st, BGSwitch, conflict.reason())
		return
	}

	s := b.deps.Build(c)
	if s.svc != nil {
		s.svc.SetBackgroundMode(true)
	}
	if err := b.deps.Pool.Park(s, false); err != nil {
		b.claims.release(key)
		b.setState(st, BGFailed, "couldn't keep it in the background: "+err.Error())
		return
	}
	if b.isClosed() {
		// Parked, so Teardown owns the session now. Its claim stays until then.
		b.setState(st, BGSkipped, "shut down before it started")
		return
	}
	b.deps.Prepare(s)
	b.deps.Activate(s)

	realtime := !b.deps.NoRealtime
	b.deps.SetRealtime(s, realtime)
	b.mu.Lock()
	st.State = BGBooting
	st.Realtime = realtime
	if !realtime {
		st.Reason = "realtime is off (-no-realtime): polling"
	} else {
		st.Reason = ""
	}
	b.mu.Unlock()

	releaseInFlight = false
	b.wg.Add(1)
	go b.boot(st, key, s, 0)
}

// retryDelays returns the backoff schedule for transient boot failures.
func (b *backgroundSessions) retryDelays() []time.Duration {
	if b.deps.RetryDelays != nil {
		return b.deps.RetryDelays
	}
	return defaultBGRetryDelays
}

// bootRetryable reports whether a failed boot may be retried after backoff.
// Shutdown, released cores, and auth failures never retry.
func (b *backgroundSessions) bootRetryable(s session, err error) bool {
	if err == nil || b.isClosed() || b.ctx.Err() != nil {
		return false
	}
	if errors.Is(err, core.ErrReleased) || errors.Is(err, errSignedOut) || errors.Is(err, context.Canceled) {
		return false
	}
	if s.svc != nil && s.svc.SignedOut() {
		return false
	}
	if s.c != nil && s.c.SignedOut() {
		return false
	}
	return true
}

// boot runs the session's core start and retries transient failures with
// bounded backoff. A failed boot drops the pooled client and gives its
// identities back immediately; each retry builds and parks a fresh session.
// The saved account is left as it was.
func (b *backgroundSessions) boot(st *BackgroundStatus, key string, s session, attempt int) {
	defer b.wg.Done()
	defer b.clearInFlight(key)
	for {
		err := b.deps.Boot(b.ctx, s)
		if err == nil {
			b.setState(st, BGReady, "")
			return
		}
		reason := "boot failed: " + err.Error()
		if b.ctx.Err() != nil && errors.Is(err, b.ctx.Err()) {
			reason = "stopped by shutdown"
		}
		if derr := b.deps.Pool.Drop(key); derr != nil {
			reason += "; saving its last changes failed: " + derr.Error()
		}
		b.claims.release(key)
		b.setState(st, BGFailed, reason)

		delays := b.retryDelays()
		if attempt >= len(delays) || !b.bootRetryable(s, err) {
			return
		}
		timer := time.NewTimer(delays[attempt])
		select {
		case <-b.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		attempt++
		next, ok := b.prepareRetry(st, key)
		if !ok {
			return
		}
		s = next
	}
}

// prepareRetry re-checks eligibility, claims identities, builds, parks, and
// prepares a fresh session for key before the next boot attempt.
func (b *backgroundSessions) prepareRetry(st *BackgroundStatus, key string) (session, bool) {
	if b.isClosed() || b.ctx.Err() != nil {
		return session{}, false
	}
	acc, found := resolveAccount(b.deps.Saved(), key)
	if !found {
		return session{}, false
	}
	c := acc.Creds
	b.mu.Lock()
	closed, liveKey := b.closed, b.liveKey
	b.mu.Unlock()
	switch {
	case closed, key == liveKey, b.deps.Pool.Has(key), b.deps.Blocked(c):
		return session{}, false
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return session{}, false
	}
	conflict, ok := b.claims.claim(key, c)
	b.mu.Unlock()
	if !ok {
		b.setState(st, BGSwitch, conflict.reason())
		return session{}, false
	}
	s := b.deps.Build(c)
	if s.svc != nil {
		s.svc.SetBackgroundMode(true)
	}
	if err := b.deps.Pool.Park(s, false); err != nil {
		b.claims.release(key)
		b.setState(st, BGFailed, "couldn't keep it in the background: "+err.Error())
		return session{}, false
	}
	if b.isClosed() {
		return session{}, false
	}
	b.deps.Prepare(s)
	b.deps.Activate(s)
	realtime := !b.deps.NoRealtime
	b.deps.SetRealtime(s, realtime)
	b.mu.Lock()
	st.State = BGBooting
	st.Realtime = realtime
	if !realtime {
		st.Reason = "realtime is off (-no-realtime): polling"
	} else {
		st.Reason = ""
	}
	b.mu.Unlock()
	return s, true
}

// setState sets an outcome under the lock. Skips, refusals and failures are
// logged with the account's key only (no credentials).
func (b *backgroundSessions) setState(st *BackgroundStatus, state, reason string) {
	b.mu.Lock()
	st.State = state
	if reason != "" {
		st.Reason = reason
	}
	b.mu.Unlock()
	if state != BGReady {
		log.Printf("background session %s: %s: %s", st.Key, state, st.Reason)
	}
}

func (b *backgroundSessions) isClosed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.closed
}

// Status lists every account the orchestrator has looked at, sorted by key.
func (b *backgroundSessions) Status() []BackgroundStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]BackgroundStatus, 0, len(b.status))
	for _, st := range b.status {
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// Close shuts the background sessions down, once. It cancels the context,
// waits for StartSaved and its boots, then has the pool tear down its
// clients (which shuts their cores down and flushes their last rotations).
// Later calls return the same result.
func (b *backgroundSessions) Close() error {
	b.closeOnce.Do(func() { b.closeErr = b.close() })
	return b.closeErr
}

func (b *backgroundSessions) close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	b.cancel()
	b.wg.Wait()
	err := b.deps.Pool.Teardown()
	b.claims.clear()
	return err
}

// Drop stops and removes the background client of key, without touching disk:
// the saved entry, creds.json and the account's DPoP key stay. It is Teardown's
// per-entry path: stop traffic, drain and save the client's last rotations,
// then cut its persister and release its core. The whole drop runs under
// adoptMu, so a Promote or Forget can't move the client between the steps.
// The client leaves the pool even when its save fails; that error is returned.
// An unknown key is a no-op. The live account is refused.
func (p *accountPool) Drop(key string) error {
	h := p.h
	h.adoptMu.Lock()
	defer h.adoptMu.Unlock()
	h.mu.Lock()
	e := p.entries[key]
	active := h.acct.key == key
	h.mu.Unlock()
	switch {
	case active:
		return errActiveAccount
	case e == nil:
		return nil
	}
	h.mu.Lock()
	svc := claimLocked(e) // nil if a Forget or Teardown already owns the core
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), p.drainTimeout)
	defer cancel()
	err := p.closeEntry(ctx, e, svc)
	h.mu.Lock()
	p.removeLocked(e)
	h.mu.Unlock()
	return err
}

// bootSessionCore and setSessionRealtime are the real core steps, for main.go.
func bootSessionCore(ctx context.Context, s session) error {
	if s.svc == nil {
		return errors.New("no core to boot")
	}
	return s.svc.Boot(ctx)
}

func setSessionRealtime(s session, on bool) {
	if s.svc != nil {
		s.svc.SetRealtime(on)
	}
}
