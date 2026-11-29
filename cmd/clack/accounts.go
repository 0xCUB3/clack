package main

// The saved accounts and the live one. creds.json is the active account;
// the workspaces store (internal/workspaces) is the saved set. accountHub
// keeps them in step: every change to either goes through it, under one
// lock, in an order a crash can't turn into a re-added or lost account.
// Nothing here touches the UI; main.go's closures attach what it returns.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/workspaces"
)

// errSavedUnavailable refuses a switch away from a live account when the
// saved set can't be read or written: the live account's last cookies
// would have nowhere to go.
var errSavedUnavailable = errors.New("the saved accounts are unavailable, so the current account can't be switched away from safely")

// errSettleFailed is what a sign-in, switch or sign-out returns when an
// earlier sign-out can't be finished. It is the only text shown for that
// case: the detail (a file name, an OS error) goes to the log, and the
// message doesn't assume the caller has a sign-out to retry (the login card
// doesn't).
var errSettleFailed = errors.New("Clack couldn't finish an earlier sign-out, so nothing was changed. Restart Clack, then try again.")

// settleFailed logs the detail of a failed settle and returns the safe error.
func settleFailed(err error) error {
	log.Printf("accounts: an earlier sign-out didn't finish: %v", err)
	return errSettleFailed
}

// errSignedOut refuses a switch to an account whose sign-out is unfinished.
var errSignedOut = errors.New("that workspace is signed out, and its sign-out is still finishing: sign out of it again to finish, then sign in")

// accountStore is the saved set: *workspaces.Store, or a fake in tests.
type accountStore interface {
	List() []workspaces.Account
	Upsert(c slack.Creds, name string) error
	Remove(id string) error
}

// workspaceRef names an account: its workspaces key and its switcher name.
type workspaceRef struct{ key, name string }

// session is a built client that may go live: its client, core, cache
// store and folder. The UI attaches it only once it is live.
type session struct {
	c     *slack.Client
	svc   *core.App
	st    *store.Store
	creds slack.Creds
	dir   string // the account's cache directory
}

// signOutFile is the record of a sign-out in progress (signOut). It names
// the account being forgotten and its own DPoP key ("" for none). While it
// exists, that account is hidden from the list and refused for switching.
const signOutFile = "signout.pending"

type signOutRecord struct {
	Key  string `json:"key"`
	DPoP string `json:"dpop,omitempty"`
}

type accountHub struct {
	credsPath   string
	pendingPath string
	ws          accountStore // nil: one account, nothing saved

	adoptMu sync.Mutex // serializes sign-in, switch, sign-out and settling
	mu      sync.Mutex // guards the fields below and every save of the live account
	live    *slack.Client
	acct    workspaceRef
	gen     uint64 // bumps whenever the live account changes or ends

	// step, set by tests, runs between the steps of a sign-out. An error
	// there stops it where a crash would.
	step func(name string) error
}

func newAccountHub(credsPath string, ws accountStore) *accountHub {
	return &accountHub{credsPath: credsPath, pendingPath: filepath.Join(filepath.Dir(credsPath), signOutFile), ws: ws}
}

func (h *accountHub) checkpoint(name string) error {
	if h.step != nil {
		return h.step(name)
	}
	return nil
}

// has reports whether the saved set holds the account key (pending or not).
func (h *accountHub) has(key string) bool {
	if h.ws == nil {
		return false
	}
	for _, a := range h.ws.List() {
		if a.ID == key {
			return true
		}
	}
	return false
}

// accounts is the switcher's list: the saved set without an account whose
// sign-out is unfinished. An unreadable record hides every account, since
// none can be shown as safe to use.
func (h *accountHub) accounts() []workspaces.Account {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ws == nil {
		return nil
	}
	rec, err := readSignOut(h.pendingPath)
	if err != nil {
		return nil
	}
	var out []workspaces.Account
	for _, a := range h.ws.List() {
		if rec.Key == "" || a.ID != rec.Key {
			out = append(out, a)
		}
	}
	return out
}

// liveKey is the live account's workspaces key ("" when none).
func (h *accountHub) liveKey() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.acct.key
}

// current reports whether gen is still the live account's generation: a
// later sign-in, switch or sign-out has superseded anything older.
func (h *accountHub) current(gen uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.gen == gen
}

// flush writes the live desktop session's last rotated cookies.
func (h *accountHub) flush() {
	h.mu.Lock()
	c := h.live
	h.mu.Unlock()
	if c != nil {
		c.FlushSession()
	}
}

// persist is the persist callback of c's desktop session. A client that
// isn't the live one, or whose identity isn't the live account's, saves
// nothing: a late rotation can't bring old credentials back.
func (h *accountHub) persist(c *slack.Client) func(slack.Creds) error {
	return func(nc slack.Creds) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.live != c || workspaces.Key(nc) != h.acct.key {
			return nil
		}
		// A rotation is kept even when the saved set refuses it: the
		// cookie in creds.json is the one Slack now accepts.
		if err := slack.WriteCreds(h.credsPath, nc); err != nil {
			return err
		}
		if h.ws != nil {
			return h.ws.Upsert(nc, h.acct.name)
		}
		return nil
	}
}

// writeActive makes c the active account: creds.json first, then the saved
// set. If the saved set refuses, creds.json goes back to what it was, so a
// failed switch changes nothing.
func writeActive(credsPath string, ws accountStore, c slack.Creds, name string) error {
	prev, rerr := os.ReadFile(credsPath)
	if rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		return rerr // can't restore what we'd overwrite: don't write
	}
	if err := slack.WriteCreds(credsPath, c); err != nil {
		return err
	}
	if ws == nil {
		return nil
	}
	if err := ws.Upsert(c, name); err != nil {
		if rerr == nil {
			_ = slack.WriteSecretFile(credsPath, prev)
		} else {
			_ = removeFile(credsPath)
		}
		return err
	}
	return nil
}

// freshest is the creds to sign in with for an account c names. The live
// account's are its client's own, rotations included (flushed first). A
// saved account's are the saved entry, which rotations keep current; a
// caller's copy (Taut's, say) only counts for an account nothing else knows.
func (h *accountHub) freshest(c slack.Creds) slack.Creds {
	key := workspaces.Key(c)
	h.mu.Lock()
	live, acct := h.live, h.acct
	h.mu.Unlock()
	if live != nil && acct.key == key {
		live.FlushSession()
		return live.SessionCreds()
	}
	if h.ws != nil {
		for _, a := range h.ws.List() {
			if a.ID == key {
				return a.Creds
			}
		}
	}
	return c
}

// commit makes s the live account, or changes nothing and returns the
// error. Under adoptMu, any sign-out left unfinished is settled first. The
// old account's cookies are saved next, and that save must succeed (a
// switch that would lose them is refused); then writeActive; then the swap.
// Only after that is the old client frozen. A non-fresh commit refuses an
// account whose sign-out was just settled (a stale copy must not bring it
// back); a fresh sign-in is the user's new choice and goes through.
func (h *accountHub) commit(s session, fresh bool) (uint64, error) {
	h.adoptMu.Lock()
	defer h.adoptMu.Unlock()
	settled, err := h.settleLocked()
	if err != nil {
		return 0, settleFailed(err)
	}
	nc := s.c.SessionCreds()
	if settled != "" && settled == workspaces.Key(nc) && !fresh {
		return 0, errSignedOut
	}
	h.mu.Lock()
	old, oldAcct := h.live, h.acct
	h.mu.Unlock()
	if old != nil {
		old.FlushSession() // its rotations reach persist while it's still live
	}
	ref := workspaceRef{key: workspaces.Key(nc), name: workspaceName(nc)}
	h.mu.Lock()
	if old != nil {
		if h.ws == nil {
			h.mu.Unlock()
			return 0, errSavedUnavailable
		}
		if err := h.ws.Upsert(old.SessionCreds(), oldAcct.name); err != nil {
			h.mu.Unlock()
			return 0, fmt.Errorf("saving %s before switching: %w", oldAcct.name, err)
		}
	}
	if err := writeActive(h.credsPath, h.ws, nc, ref.name); err != nil {
		h.mu.Unlock()
		return 0, err
	}
	h.live, h.acct = s.c, ref
	h.gen++
	gen := h.gen
	h.mu.Unlock()
	if old != nil {
		old.PersistSession(nil) // from here its persists are dropped anyway
	}
	return gen, nil
}

// signIn commits a sign-in or a switch target built as s. On failure the
// session is discarded and the live account is unchanged. fresh is true
// for a sign-in the user typed; false for a switch to a saved account.
func (h *accountHub) signIn(build func(slack.Creds) session, c slack.Creds, fresh bool) (session, uint64, error) {
	if err := slack.CheckCredsHosts(c); err != nil {
		h.dropKey(c.DPoP) // a sign-in that never got going: its key is ours alone
		return session{}, 0, err
	}
	s := build(c)
	gen, err := h.commit(s, fresh)
	if err != nil {
		h.discard(s)
		return session{}, 0, err
	}
	return s, gen, nil
}

// switchTo signs in as c in place of the live account (the UI has already
// stopped that one). c is replaced by its freshest copy (freshest). An
// account whose sign-out is unfinished is refused by commit, after that
// sign-out is settled. If the switch fails, the previous account comes back
// from its saved creds, and the returned session is that one, with c's
// error. With no previous account and a failure, the session is zero.
func (h *accountHub) switchTo(build func(slack.Creds) session, c slack.Creds) (session, uint64, error) {
	h.mu.Lock()
	cur := h.live
	h.mu.Unlock()
	var prev slack.Creds
	if cur != nil {
		prev = cur.SessionCreds()
	}
	s, gen, err := h.signIn(build, h.freshest(c), false)
	// A stuck earlier sign-out blocks the restore too: report that alone.
	if err == nil || cur == nil || errors.Is(err, errSettleFailed) {
		return s, gen, err
	}
	ps, pg, perr := h.signIn(build, h.freshest(prev), false)
	if perr != nil {
		return session{}, 0, errors.Join(err, fmt.Errorf("restoring the previous account: %w", perr))
	}
	return ps, pg, err
}

// adoptStartup makes c the live account at startup, from creds.json as it
// is; nothing is rewritten. The saved set learns the account only if it
// doesn't know it, and never while a sign-out for it is pending.
func (h *accountHub) adoptStartup(c *slack.Client, creds slack.Creds) uint64 {
	h.adoptMu.Lock()
	defer h.adoptMu.Unlock()
	ref := workspaceRef{key: workspaces.Key(creds), name: workspaceName(creds)}
	rec, _ := readSignOut(h.pendingPath)
	if h.ws != nil && rec.Key != ref.key && !h.has(ref.key) {
		if err := h.ws.Upsert(creds, ref.name); err != nil {
			log.Printf("workspaces: %v", err)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.live, h.acct = c, ref
	h.gen++
	return h.gen
}

// blocks reports whether startup must not connect creds: a sign-out is
// pending for that account, or its record can't be read (then nothing is
// known to be safe). Another account's record doesn't block it.
func (h *accountHub) blocks(creds slack.Creds) bool {
	rec, err := readSignOut(h.pendingPath)
	if err != nil {
		return true
	}
	return rec.Key != "" && rec.Key == workspaces.Key(creds)
}

// signOut forgets the live account: its creds.json, its saved entry and its
// own DPoP key. A sign-out a failure left unfinished is finished first
// (settleLocked), whatever is live now, so a retry can't report success
// over a record still on disk. Then, in order, so no crash or error can
// bring the account back:
//  1. the record names the account (nothing is deleted before it exists)
//  2. the live client is frozen: its late rotations save nothing
//  3. creds.json goes, then the saved entry, then the account's DPoP key
//     (never a shared legacy key), then the record
//
// A failure after step 1 leaves the record, so the account stays hidden
// until a retry (Sign out again, or the next start) finishes it. The error
// says so.
func (h *accountHub) signOut() error {
	h.adoptMu.Lock()
	defer h.adoptMu.Unlock()
	if _, err := h.settleLocked(); err != nil {
		return settleFailed(err)
	}
	h.mu.Lock()
	old, ref := h.live, h.acct
	h.mu.Unlock()
	if ref.key == "" {
		return removeFile(h.credsPath)
	}
	rec := signOutRecord{Key: ref.key}
	if old != nil {
		rec.DPoP = old.SessionCreds().DPoP
	}
	if err := writeSignOut(h.pendingPath, rec); err != nil {
		return fmt.Errorf("couldn't start signing out, and nothing was removed: %w", err)
	}
	if err := h.checkpoint("marker"); err != nil {
		return partialSignOut("starting", err)
	}
	h.freeze(old)
	return h.finishLocked(rec)
}

// recoverPending finishes a sign-out a crash or an error left unfinished. It
// runs first at startup, before anything reads creds.json. Only the account
// the record names is affected.
func (h *accountHub) recoverPending() error {
	h.adoptMu.Lock()
	defer h.adoptMu.Unlock()
	_, err := h.settleLocked()
	return err
}

// settleLocked finishes an unfinished sign-out on disk, if there is one, and
// returns the key it finished ("" when none). If the live session is that
// account, it is frozen first. Caller holds adoptMu.
func (h *accountHub) settleLocked() (string, error) {
	rec, err := readSignOut(h.pendingPath)
	if err != nil {
		return "", fmt.Errorf("the sign-out record can't be read: %w", err)
	}
	if rec.Key == "" {
		return "", nil
	}
	h.mu.Lock()
	var old *slack.Client
	if h.acct.key == rec.Key {
		old = h.live
		h.freezeLocked()
	}
	h.mu.Unlock()
	if old != nil {
		old.PersistSession(nil)
	}
	if err := h.finishLocked(rec); err != nil {
		return "", err
	}
	return rec.Key, nil
}

// freeze clears the live account and stops old's persists. Caller holds adoptMu.
func (h *accountHub) freeze(old *slack.Client) {
	h.mu.Lock()
	h.freezeLocked()
	h.mu.Unlock()
	if old != nil {
		old.PersistSession(nil) // its late rotations save nothing
	}
}

// freezeLocked is freeze's state change. Caller holds h.mu.
func (h *accountHub) freezeLocked() {
	h.live, h.acct = nil, workspaceRef{}
	h.gen++
}

// finishLocked runs what is left of a sign-out, in order. Every step can be
// repeated: creds.json goes only if it names the account (or can't be read),
// and the saved entry and the account's DPoP key go only if still present.
// The record goes last. A failure names its step and keeps the record.
func (h *accountHub) finishLocked(rec signOutRecord) error {
	if cur, err := slack.ReadCreds(h.credsPath); err != nil || workspaces.Key(cur) == rec.Key {
		if err := removeFile(h.credsPath); err != nil {
			return partialSignOut("removing creds.json", err)
		}
	}
	if err := h.checkpoint("creds"); err != nil {
		return partialSignOut("after creds.json", err)
	}
	if err := h.forget(rec.Key); err != nil {
		return partialSignOut("removing the saved account", err)
	}
	if err := h.checkpoint("forget"); err != nil {
		return partialSignOut("after the saved account", err)
	}
	if err := h.dropDPoP(rec.DPoP); err != nil {
		return partialSignOut("removing its DPoP key", err)
	}
	if err := h.checkpoint("dpop"); err != nil {
		return partialSignOut("after the DPoP key", err)
	}
	if err := removeFile(h.pendingPath); err != nil {
		return partialSignOut("clearing the sign-out record", err)
	}
	return nil
}

// partialSignOut is the error for a sign-out a step stopped: the account is
// hidden and stays so until a retry finishes it.
func partialSignOut(step string, err error) error {
	return fmt.Errorf("Clack didn't finish signing out (%s: %w). The account stays hidden; sign out again to finish.", step, err)
}

// dropDPoP removes an account's own DPoP key. A legacy shared reference
// ("slack.com", no account id) is left alone: other sessions may use it.
func (h *accountHub) dropDPoP(ref string) error {
	if !strings.Contains(ref, ":") {
		return nil
	}
	return slack.RemoveAccountDPoPKey(filepath.Dir(h.credsPath), ref)
}

// forget removes key from the saved set. Absent is not an error.
func (h *accountHub) forget(key string) error {
	if h.ws == nil || !h.has(key) {
		return nil
	}
	return h.ws.Remove(key)
}

// resolveAccount finds the saved account with exactly this workspaces key.
// Team or enterprise ids don't resolve: two accounts can share a team.
func resolveAccount(accs []workspaces.Account, key string) (workspaces.Account, bool) {
	for _, a := range accs {
		if key != "" && a.ID == key {
			return a, true
		}
	}
	return workspaces.Account{}, false
}

// prepareSession readies a committed account before it is shown: the
// legacy cache moves into its folder, the boot snapshot goes, and this
// sign-in clears the signed-out mark. Only a session that goes live gets it.
func prepareSession(cfg string, s session) {
	migrateLegacyCache(cfg, s.dir, s.creds.UserID)
	go store.RemoveBootFiles(s.dir)
	if s.st != nil {
		s.st.ClearSignedOut()
	}
}

// discard ends a session that never went live (a failed sign-in, or one
// superseded before it attached). Its core shuts down (Shutdown, not Close:
// Close would save caches for an account that never loaded), and the DPoP
// key it may have made or moved goes unless something uses it (dropKey).
func (h *accountHub) discard(s session) {
	if s.svc != nil {
		go s.svc.Shutdown()
	}
	if s.c != nil {
		h.dropKey(s.c.SessionCreds().DPoP)
	}
}

// referenced reports whether a DPoP reference is in use: by the live
// session, or by a saved account. Those keys are never removed.
func (h *accountHub) referenced(ref string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.live != nil && h.live.SessionCreds().DPoP == ref {
		return true
	}
	if h.ws != nil {
		for _, a := range h.ws.List() {
			if a.Creds.DPoP == ref {
				return true
			}
		}
	}
	return false
}

// dropKey removes an account's own DPoP key once nothing uses it. Only the
// per-account form ("domain:id") is ever considered, and RemoveAccountDPoPKey
// refuses a legacy shared key. adoptMu keeps a commit from saving the key
// while it is checked.
func (h *accountHub) dropKey(ref string) {
	if !strings.Contains(ref, ":") {
		return
	}
	h.adoptMu.Lock()
	defer h.adoptMu.Unlock()
	if h.referenced(ref) {
		return
	}
	if err := slack.RemoveAccountDPoPKey(filepath.Dir(h.credsPath), ref); err != nil {
		log.Printf("slack: removing an unused DPoP key: %v", err)
	}
}

// readSignOut reads the sign-out record; an absent one is the zero record.
func readSignOut(path string) (signOutRecord, error) {
	var rec signOutRecord
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return rec, nil
	}
	if err != nil {
		return rec, err
	}
	if json.Unmarshal(b, &rec) != nil || rec.Key == "" {
		return signOutRecord{}, fmt.Errorf("sign-out record %s is unreadable", filepath.Base(path))
	}
	return rec, nil
}

func writeSignOut(path string, rec signOutRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return slack.WriteSecretFile(path, b)
}

func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// workspaceName is an account's name in the switcher: its Slack subdomain
// ("hackclub" for hackclub.slack.com), else its team or org id.
func workspaceName(c slack.Creds) string {
	if u, err := url.Parse(c.TeamURL); err == nil {
		if host, _, ok := strings.Cut(u.Hostname(), "."); ok && host != "" {
			return host
		}
	}
	return firstNonEmpty(c.Team, c.EnterpriseID, "Slack")
}

// saveSignIn stores a `clack login` sign-in: creds.json and the saved set
// move together (writeActive), so a refused save leaves the file as it was.
func saveSignIn(path string, c slack.Creds) error {
	ws, err := workspaces.Open(filepath.Join(filepath.Dir(path), "workspaces.json"))
	if err != nil {
		return err
	}
	return writeActive(path, ws, c, workspaceName(c))
}

// switchOutcome is the line the UI shows when a switch fails. It says what
// the user is left with, and never the raw error (that goes to the log).
func switchOutcome(hadPrev, restored bool) string {
	switch {
	case restored:
		return "Couldn't switch workspaces. Your previous workspace is open again."
	case hadPrev:
		return "Couldn't switch workspaces, and your previous workspace couldn't be reopened. Sign in to continue."
	}
	return "Couldn't switch workspaces. Sign in to continue."
}

// preflight says whether a switch away from the live account can go ahead
// before the UI tears that session down: it can't without a saved set, and
// it can't while the record can't be read.
func (h *accountHub) preflight() error {
	if _, err := readSignOut(h.pendingPath); err != nil {
		return settleFailed(err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.live != nil && h.ws == nil {
		return errSavedUnavailable
	}
	return nil
}
