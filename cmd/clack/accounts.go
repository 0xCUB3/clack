package main

// The saved accounts and the live one. creds.json is the active account;
// the workspaces store (internal/workspaces) is the saved set. accountHub
// keeps them in step: every change to either goes through it, under one
// lock, in an order a crash can't turn into a re-added or lost account.
// Nothing here touches the UI; main.go's closures attach what it returns.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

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
	gen      uint64            // bumps whenever the live account changes or ends
	pool     *accountPool      // nil until newAccountPool; guarded by mu
	onRotate func(slack.Creds) // optional: notified off mu after a live rotation saves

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
		if h.live != c || workspaces.Key(nc) != h.acct.key {
			h.mu.Unlock()
			return nil
		}
		// A rotation is kept even when the saved set refuses it: the
		// cookie in creds.json is the one Slack now accepts.
		if err := slack.WriteCreds(h.credsPath, nc); err != nil {
			h.mu.Unlock()
			return err
		}
		var err error
		if h.ws != nil {
			err = h.ws.Upsert(nc, h.acct.name)
		}
		cb := h.onRotate
		h.mu.Unlock()
		if cb != nil {
			cb(nc)
		}
		return err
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
	if err := h.refusePooled(workspaces.Key(nc), fresh); err != nil {
		return 0, err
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
	// A pooled client of this account is superseded by s. It is retired only
	// now, after creds.json and the saved set took s, so a failure above keeps it.
	h.retireLocked(ref.key)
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
	h.dropPooled(rec.Key) // a background client of this account stops first
	if cur, err := slack.ReadCreds(h.credsPath); err != nil || workspaces.Key(cur) == rec.Key {
		if err := removeFile(h.credsPath); err != nil {
			return partialSignOut("removing creds.json", err)
		}
	}
	if err := h.checkpoint("creds"); err != nil {
		return partialSignOut("after creds.json", err)
	}
	return h.finishSavedLocked(rec)
}

// finishSavedLocked is the part of finishLocked after creds.json: the saved
// entry, the account's DPoP key, then the record.
func (h *accountHub) finishSavedLocked(rec signOutRecord) error {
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
	if h.pool != nil {
		for _, e := range h.pool.entries {
			if e.s.c.SessionCreds().DPoP == ref {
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

// workspaceName is an account's name in the switcher: its Slack org or
// workspace subdomain ("mit" for mit.enterprise.slack.com, "hackclub" for
// hackclub.slack.com), else its org or team id.
func workspaceName(c slack.Creds) string {
	for _, raw := range []string{c.EnterpriseURL, c.TeamURL} {
		if u, err := url.Parse(raw); err == nil {
			if host, _, ok := strings.Cut(u.Hostname(), "."); ok && host != "" {
				return host
			}
		}
	}
	return firstNonEmpty(c.EnterpriseID, c.Team, "Slack")
}

// workspaceDomain is an account's Slack host for the switcher subtitle
// ("mercor.enterprise.slack.com", "mit.slack.com"), preferring the Enterprise
// Grid host when present.
func workspaceDomain(c slack.Creds) string {
	for _, raw := range []string{c.EnterpriseURL, c.TeamURL} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "://") {
			raw = "https://" + raw
		}
		if u, err := url.Parse(raw); err == nil {
			if host := strings.ToLower(strings.TrimSpace(u.Hostname())); host != "" {
				return host
			}
		}
	}
	return ""
}

// workspaceMeta caches display name and icon URL for saved accounts so the
// workspace switcher shows real Slack names/icons without re-reading disk on
// every frame or shortcut press. Live and pooled cores override cached values.
type workspaceMeta struct {
	mu    sync.Mutex
	croot string
	disk  map[string]wsDiskMeta
}

type wsDiskMeta struct {
	name, domain, icon string
}

func newWorkspaceMeta(croot string) *workspaceMeta {
	return &workspaceMeta{croot: croot, disk: map[string]wsDiskMeta{}}
}

func (m *workspaceMeta) resolve(acc workspaces.Account, live, pooled *core.App) (name, domain, icon string) {
	name = acc.Name
	domain = workspaceDomain(acc.Creds)
	applyCore := func(c *core.App) {
		if c == nil || c.S == nil {
			return
		}
		c.S.RLock()
		tn, ti, td := c.S.TeamName, c.S.TeamIcon, c.S.TeamDomain
		c.S.RUnlock()
		if tn != "" {
			name = tn
		}
		if ti != "" {
			icon = ti
		}
		if domain == "" && td != "" {
			if acc.Creds.EnterpriseID != "" {
				domain = td + ".enterprise.slack.com"
			} else {
				domain = td + ".slack.com"
			}
		}
	}
	if live != nil {
		applyCore(live)
	} else if pooled != nil {
		applyCore(pooled)
	}
	if m != nil && (icon == "" || name == "" || name == acc.Name) {
		dm := m.fromDisk(acc)
		if (name == "" || name == acc.Name) && dm.name != "" {
			name = dm.name
		}
		if icon == "" && dm.icon != "" {
			icon = dm.icon
		}
		if domain == "" && dm.domain != "" {
			domain = dm.domain
		}
	}
	if m != nil && (name != "" || icon != "" || domain != "") {
		m.mu.Lock()
		prev := m.disk[acc.ID]
		if name != "" && name != acc.Name {
			prev.name = name
		}
		if icon != "" {
			prev.icon = icon
		}
		if domain != "" {
			prev.domain = domain
		}
		m.disk[acc.ID] = prev
		m.mu.Unlock()
	}
	return name, domain, icon
}

func (m *workspaceMeta) fromDisk(acc workspaces.Account) wsDiskMeta {
	m.mu.Lock()
	if dm, ok := m.disk[acc.ID]; ok {
		m.mu.Unlock()
		return dm
	}
	m.mu.Unlock()
	var dm wsDiskMeta
	if m.croot != "" {
		dir := store.AccountDir(m.croot, firstNonEmpty(acc.Creds.Team, acc.Creds.EnterpriseID), acc.Creds.UserID)
		st := store.New(dir)
		var d *store.BootData
		if acc.Creds.EnterpriseID != "" {
			d = st.ReadBootData(acc.Creds.EnterpriseID, acc.Creds.UserID)
		}
		if d == nil && acc.Creds.Team != "" {
			d = st.ReadBootData(acc.Creds.Team, acc.Creds.UserID)
		}
		if d != nil {
			dm.name = d.TeamName
			dm.icon = d.TeamIcon
			if d.TeamDomain != "" {
				if acc.Creds.EnterpriseID != "" {
					dm.domain = d.TeamDomain + ".enterprise.slack.com"
				} else {
					dm.domain = d.TeamDomain + ".slack.com"
				}
			}
		}
	}
	m.mu.Lock()
	if _, ok := m.disk[acc.ID]; !ok {
		m.disk[acc.ID] = dm
	} else {
		dm = m.disk[acc.ID]
	}
	m.mu.Unlock()
	return dm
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

// errPooled refuses a plain (non-fresh) sign-in or switch to an account that
// is already connected in the background: Promote it instead.
var errPooled = errors.New("that workspace is already connected in the background: switch to it instead of signing in again")

var (
	errPoolClosed      = errors.New("the background sessions were shut down")
	errNotPooled       = errors.New("that workspace isn't connected in the background")
	errAlreadyAccount  = errors.New("that workspace is already connected")
	errNotLiveSession  = errors.New("the session passed as the live one isn't the live account")
	errNotSavedAccount = errors.New("that workspace isn't saved on this computer")
	errActiveAccount   = errors.New("that workspace is the active one")
)

// poolDrainTimeout bounds how long Teardown waits for answers in flight.
const poolDrainTimeout = 5 * time.Second

// pooledSession is a background account: a client kept signed in while
// another account is the active one. Its rotations update its own saved
// entry and nothing else (persistFn).
//
// Ownership: the pool owns s.c and s.svc from Park until the entry is
// removed. The core is handed out exactly once (claimLocked) to whichever
// caller closes it: Teardown, or removeLocked's async stop.
type pooledSession struct {
	key, name string
	s         session
	saveErr   error // the last background save's failure; a good save clears it (guarded by h.mu)
	svcTaken  bool  // the core was handed out (guarded by h.mu)
}

// accountPool keeps other accounts signed in in the background, one client
// per workspaces key. A key is live or pooled, never both: Park and Promote
// move a client, they never copy it. Lifecycle steps run under adoptMu, the
// same lock as the hub's; entries are guarded by h.mu. Nothing here touches
// the UI. A pool is nil (and the hub unchanged) until newAccountPool.
type accountPool struct {
	h            *accountHub
	entries      map[string]*pooledSession // guarded by h.mu
	closed       bool                      // guarded by h.mu; Teardown sets it
	drainTimeout time.Duration             // Teardown's bound on answers in flight
	onRotate     func(slack.Creds)         // optional: notified off h.mu after a pooled rotation saves
	bg           sync.WaitGroup            // cores being released off the lock
}

// newAccountPool attaches a pool to h. Call it once, before any account is
// signed in or connected.
func newAccountPool(h *accountHub) *accountPool {
	p := &accountPool{h: h, entries: map[string]*pooledSession{}, drainTimeout: poolDrainTimeout}
	h.mu.Lock()
	h.pool = p
	h.mu.Unlock()
	return p
}

// persistFn is the persist callback of a pooled client. A rotation updates
// its own saved entry and nothing else: creds.json never changes. It is
// dropped (saves nothing) when the entry has left the pool, the rotation
// names another identity, the account is now live (hub.persist owns that),
// or a sign-out is pending for it. It never adds an account the saved set
// no longer holds, so a late rotation can't resurrect a removed workspace.
// Called without h.mu; takes it.
func (p *accountPool) persistFn(e *pooledSession) func(slack.Creds) error {
	return func(nc slack.Creds) error {
		h := p.h
		h.mu.Lock()
		if p.entries[e.key] != e || workspaces.Key(nc) != e.key || h.acct.key == e.key {
			h.mu.Unlock()
			return nil
		}
		rec, err := readSignOut(h.pendingPath)
		if err != nil {
			e.saveErr = err
			h.mu.Unlock()
			return err
		}
		if rec.Key == e.key || !h.has(e.key) {
			h.mu.Unlock()
			return nil
		}
		if err := h.ws.Upsert(nc, e.name); err != nil {
			e.saveErr = err
			h.mu.Unlock()
			return err
		}
		e.saveErr = nil
		cb := p.onRotate
		h.mu.Unlock()
		if cb != nil {
			cb(nc)
		}
		return nil
	}
}

// claimLocked hands e's core to the caller, once. Nil when it was already
// handed out or there is none. Caller holds h.mu.
func claimLocked(e *pooledSession) *core.App {
	if e.svcTaken || e.s.svc == nil {
		return nil
	}
	e.svcTaken = true
	return e.s.svc
}

// removeLocked cuts e: its persister saves nothing from now on, and it leaves
// the pool. If its core is unclaimed, the pool takes it and releases it off
// the lock, with no cache save (releaseCore): the account's cache directory
// may be the one a new session for it is about to load. Caller holds h.mu.
func (p *accountPool) removeLocked(e *pooledSession) {
	if p.entries[e.key] == e {
		delete(p.entries, e.key)
	}
	e.s.c.PersistSession(nil)
	if svc := claimLocked(e); svc != nil {
		p.bg.Add(1)
		go func() {
			defer p.bg.Done()
			releaseCore(svc)
		}()
	}
}

// releaseCore stops a core that is not being Closed: its background work ends
// (Shutdown), and Release drops its process-wide state and ends its
// subscribers. Nothing is saved.
func releaseCore(svc *core.App) {
	svc.StopTraffic()
	svc.Shutdown()
	svc.Release()
}

// coreBooted reports whether svc's Boot finished. Only a booted core's caches
// are worth saving on Close.
func coreBooted(svc *core.App) bool {
	select {
	case <-svc.Ready():
		return true
	default:
		return false
	}
}

// Has reports whether key is connected in the background.
func (p *accountPool) Has(key string) bool {
	p.h.mu.Lock()
	defer p.h.mu.Unlock()
	return p.entries[key] != nil
}

// Core returns the pooled core for key, or nil if key is not pooled.
func (p *accountPool) Core(key string) *core.App {
	p.h.mu.Lock()
	defer p.h.mu.Unlock()
	if e := p.entries[key]; e != nil {
		return e.s.svc
	}
	return nil
}

// Keys lists the background accounts' keys, sorted.
func (p *accountPool) Keys() []string {
	p.h.mu.Lock()
	defer p.h.mu.Unlock()
	out := make([]string, 0, len(p.entries))
	for k := range p.entries {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Park keeps s's account connected in the background. s's client becomes a
// pooled entry (no second client is made), and its saved entry is written
// from s. fresh is true for a sign-in the user just made; false for an
// account resumed from the saved set, which is refused if it isn't saved.
// A non-fresh Park is refused while a sign-out for the account is pending.
//
// Ownership: Park takes s. On any error s is discarded: its core is released
// and its DPoP key dropped if unused, as signIn does for a failed sign-in.
//
// Precondition: s must not have made network requests yet. A rotation that
// happens before Park installs the background persister goes through
// hub.persist, which drops it (the account isn't live).
func (p *accountPool) Park(s session, fresh bool) error {
	if err := p.park(s, fresh); err != nil {
		if s.svc != nil {
			releaseCore(s.svc)
		}
		if s.c != nil {
			p.h.dropKey(s.c.SessionCreds().DPoP)
		}
		return err
	}
	return nil
}

func (p *accountPool) park(s session, fresh bool) error {
	if s.c == nil {
		return errors.New("no client to keep in the background")
	}
	h := p.h
	creds := s.c.SessionCreds()
	if err := slack.CheckCredsHosts(creds); err != nil {
		return err
	}
	key, name := workspaces.Key(creds), workspaceName(creds)
	h.adoptMu.Lock()
	defer h.adoptMu.Unlock()
	settled, err := h.settleLocked()
	if err != nil {
		return settleFailed(err)
	}
	if settled == key && !fresh {
		return errSignedOut
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case p.closed:
		return errPoolClosed
	case h.acct.key == key, p.entries[key] != nil:
		return errAlreadyAccount
	case h.ws == nil:
		return errSavedUnavailable
	case !fresh && !h.has(key):
		return errNotSavedAccount
	}
	if err := h.ws.Upsert(creds, name); err != nil {
		return fmt.Errorf("saving %s in the background: %w", name, err)
	}
	e := &pooledSession{key: key, name: name, s: s}
	p.entries[key] = e
	s.c.PersistSession(p.persistFn(e))
	if s.svc != nil {
		s.svc.SetBackgroundMode(true)
	}
	return nil
}

// Promote makes the pooled account key the active one, and parks cur, the
// session that is live now, in the pool in its place. cur must be the live
// session (or the zero session when nothing is live). The pooled client
// moves to live and cur's client moves to the pool: no client is copied.
//
// Order, under adoptMu: any unfinished sign-out settles; both clients flush
// their last rotations (outside h.mu, since their persist takes it); then
// under h.mu the live account's saved entry is written, creds.json is
// written for the promoted account (writeActive restores it on failure, so
// a failed promotion changes nothing), and the swap happens in one critical
// section. The old client's persist is switched before the live pointer
// moves, so no rotation can fall between the two. Returns the promoted
// session and its generation; the caller attaches the session.
func (p *accountPool) Promote(key string, cur session) (session, uint64, error) {
	h := p.h
	h.adoptMu.Lock()
	defer h.adoptMu.Unlock()
	settled, err := h.settleLocked()
	if err != nil {
		return session{}, 0, settleFailed(err)
	}
	if settled == key {
		return session{}, 0, errSignedOut
	}
	h.mu.Lock()
	e := p.entries[key]
	live, acct, closed := h.live, h.acct, p.closed
	h.mu.Unlock()
	switch {
	case closed:
		return session{}, 0, errPoolClosed
	case e == nil:
		return session{}, 0, errNotPooled
	case acct.key == key:
		return session{}, 0, errActiveAccount
	case cur.c != live:
		return session{}, 0, errNotLiveSession
	case live != nil && h.ws == nil:
		return session{}, 0, errSavedUnavailable
	}
	if live != nil {
		live.FlushSession() // its rotations reach hub.persist while it's live
	}
	e.s.c.FlushSession()

	h.mu.Lock()
	if live != nil {
		if err := h.ws.Upsert(live.SessionCreds(), acct.name); err != nil {
			h.mu.Unlock()
			return session{}, 0, fmt.Errorf("saving %s before switching: %w", acct.name, err)
		}
	}
	if err := writeActive(h.credsPath, h.ws, e.s.c.SessionCreds(), e.name); err != nil {
		h.mu.Unlock()
		return session{}, 0, err
	}
	delete(p.entries, key)
	if live != nil {
		oe := &pooledSession{key: acct.key, name: acct.name, s: cur}
		p.entries[acct.key] = oe
		live.PersistSession(p.persistFn(oe)) // before the live pointer moves
	}
	h.live, h.acct = e.s.c, workspaceRef{key: key, name: e.name}
	h.gen++
	gen := h.gen
	e.s.c.PersistSession(h.persist(e.s.c))
	h.mu.Unlock()
	if e.s.svc != nil {
		e.s.svc.SetBackgroundMode(false)
	}
	if live != nil && cur.svc != nil {
		cur.svc.SetBackgroundMode(true)
		requestMemoryTrim()
	}
	return e.s, gen, nil
}

// Forget signs out a background account. The record names the account
// first. Then its persister is cut, and its core is released off the lock,
// before anything is deleted. Then the saved entry and its DPoP key go, and
// the record last. A failure after the record leaves it, so the account
// stays hidden until a retry or the next settle finishes it.
func (p *accountPool) Forget(key string) error {
	h := p.h
	h.adoptMu.Lock()
	defer h.adoptMu.Unlock()
	if _, err := h.settleLocked(); err != nil {
		return settleFailed(err)
	}
	h.mu.Lock()
	e := p.entries[key]
	active, closed := h.acct.key, p.closed
	h.mu.Unlock()
	switch {
	case closed:
		return errPoolClosed
	case key == active:
		return errActiveAccount
	case e == nil:
		return errNotPooled
	}
	rec := signOutRecord{Key: key, DPoP: e.s.c.SessionCreds().DPoP}
	if err := writeSignOut(h.pendingPath, rec); err != nil {
		return fmt.Errorf("couldn't start signing out, and nothing was removed: %w", err)
	}
	h.mu.Lock()
	p.removeLocked(e)
	h.mu.Unlock()
	if err := h.checkpoint("marker"); err != nil {
		return partialSignOut("starting", err)
	}
	return h.finishSavedLocked(rec)
}

// FlushAll saves every background client's pending rotations now. Errors are
// returned joined. A save that failed and hasn't been retried since is still
// reported, so a flush can't hide it.
func (p *accountPool) FlushAll() error {
	p.h.adoptMu.Lock()
	defer p.h.adoptMu.Unlock()
	return p.flushLocked()
}

// flushLocked flushes each entry's client, then reports each entry whose
// latest save failed. Caller holds adoptMu, not h.mu: FlushSession calls the
// persist callback, which takes h.mu.
func (p *accountPool) flushLocked() error {
	h := p.h
	h.mu.Lock()
	list := make([]*pooledSession, 0, len(p.entries))
	for _, e := range p.entries {
		list = append(list, e)
	}
	h.mu.Unlock()
	var errs []error
	for _, e := range list {
		e.s.c.FlushSession()
		h.mu.Lock()
		if e.saveErr != nil {
			errs = append(errs, fmt.Errorf("saving %s: %w", e.name, e.saveErr))
		}
		h.mu.Unlock()
	}
	return errors.Join(errs...)
}

// Teardown ends the background sessions for good.
//
// Phase 1 (adoptMu, h.mu): refuse new work and claim each core the pool still
// owns. Persisters stay attached.
// Phase 2 (no hub lock; entries in parallel, one shared drain deadline): per
// entry, StopTraffic (no new sends); CloseSession(ctx) (waits for the answers
// in flight, flushes, then cuts the persister); then release the core. A
// booted core is Closed, which saves its caches as quit does. An unbooted one
// is only released, so it can't write empty caches over the account's real
// ones.
// Phase 3 (adoptMu, h.mu): drop the entries. Phase 4: wait for cores released
// off the lock.
//
// The drain is bounded. If it times out, or a save fails, the error says the
// account's last cookies may not be saved. Nothing reports them as saved in
// that case. Phase 2 runs without adoptMu, which is safe: a commit that
// replaces a pooled account writes its new creds and retires the entry in one
// critical section, so a late flush of the old client can't land after it.
func (p *accountPool) Teardown() error {
	h := p.h
	type item struct {
		e   *pooledSession
		svc *core.App // non-nil: this Teardown closes it
	}
	h.adoptMu.Lock()
	h.mu.Lock()
	p.closed = true
	items := make([]item, 0, len(p.entries))
	for _, e := range p.entries {
		items = append(items, item{e: e, svc: claimLocked(e)})
	}
	h.mu.Unlock()
	h.adoptMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), p.drainTimeout)
	defer cancel()
	errs := make([]error, len(items))
	var wg sync.WaitGroup
	for i, it := range items {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = p.closeEntry(ctx, it.e, it.svc)
		}()
	}
	wg.Wait()

	h.adoptMu.Lock()
	h.mu.Lock()
	for _, it := range items {
		p.removeLocked(it.e) // cut already; claimed cores were closed above
	}
	h.mu.Unlock()
	h.adoptMu.Unlock()
	p.bg.Wait()
	return errors.Join(errs...)
}

// closeEntry is one entry's part of Teardown, in order: stop traffic, drain
// and save and cut, then release (Close for a booted core, else
// releaseCore). svc is nil when another path owns the core.
func (p *accountPool) closeEntry(ctx context.Context, e *pooledSession, svc *core.App) error {
	h := p.h
	if svc != nil {
		svc.StopTraffic()
	}
	drainErr := e.s.c.CloseSession(ctx)
	h.mu.Lock()
	saveErr := e.saveErr
	h.mu.Unlock()
	var errs []error
	if drainErr != nil {
		errs = append(errs, fmt.Errorf("%s: the wait for its answers in flight ended early (%w), so its last cookies may not have been saved", e.name, drainErr))
	}
	if saveErr != nil {
		errs = append(errs, fmt.Errorf("saving %s: %w", e.name, saveErr))
	}
	if svc != nil {
		if coreBooted(svc) {
			if err := svc.Close(); err != nil {
				errs = append(errs, fmt.Errorf("closing %s: %w", e.name, err))
			}
		} else {
			releaseCore(svc)
		}
	}
	return errors.Join(errs...)
}

// refusePooled runs before a commit for key, and changes nothing. A plain
// (non-fresh) switch to a pooled account is refused with errPooled: Promote
// it instead. A fresh sign-in is allowed, and retireLocked retires the
// pooled client once the new one is written. Caller holds adoptMu.
func (h *accountHub) refusePooled(key string, fresh bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.pool == nil || fresh {
		return nil
	}
	if h.pool.entries[key] != nil {
		return errPooled
	}
	return nil
}

// retireLocked removes the pooled client of key, if any: its persister is cut
// and its core released off the lock (removeLocked). Caller holds h.mu.
func (h *accountHub) retireLocked(key string) {
	if h.pool == nil {
		return
	}
	if e := h.pool.entries[key]; e != nil {
		h.pool.removeLocked(e)
	}
}

// dropPooled stops the background client of key, if there is one, without
// touching disk. Used when a sign-out for key is being finished. Caller holds
// adoptMu.
func (h *accountHub) dropPooled(key string) {
	h.mu.Lock()
	h.retireLocked(key)
	h.mu.Unlock()
}
