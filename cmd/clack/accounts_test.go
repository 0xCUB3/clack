package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/workspaces"
)

// These tests drive accountHub with real files (a workspaces store and a
// creds.json in a temp dir). Clients are pasted-session clients built with
// slack.New; nothing here talks to Slack.

var errCrash = errors.New("crash")

func tcreds(n int) slack.Creds {
	return slack.Creds{
		Token:   fmt.Sprintf("xoxc-%d", n),
		Cookie:  fmt.Sprintf("xoxd-%d", n),
		Team:    fmt.Sprintf("T%07d", n),
		UserID:  fmt.Sprintf("U%07d", n),
		TeamURL: fmt.Sprintf("https://team%d.slack.com/", n),
	}
}

func stubBuild(c slack.Creds) session {
	return session{c: slack.New(c), creds: c}
}

// fakeStore is a saved set whose saves can be made to fail.
type fakeStore struct {
	accs   []workspaces.Account
	refuse string // Upsert of this key fails
}

func (f *fakeStore) List() []workspaces.Account {
	return append([]workspaces.Account(nil), f.accs...)
}

func (f *fakeStore) Upsert(c slack.Creds, name string) error {
	id := workspaces.Key(c)
	if id == f.refuse {
		return errors.New("disk full")
	}
	for i := range f.accs {
		if f.accs[i].ID == id {
			f.accs[i] = workspaces.Account{ID: id, Name: name, Creds: c}
			return nil
		}
	}
	f.accs = append(f.accs, workspaces.Account{ID: id, Name: name, Creds: c})
	return nil
}

func (f *fakeStore) Remove(id string) error {
	for i := range f.accs {
		if f.accs[i].ID == id {
			f.accs = append(f.accs[:i], f.accs[i+1:]...)
			return nil
		}
	}
	return nil
}

// noRemove is the real store with deletes refused.
type noRemove struct{ *workspaces.Store }

func (noRemove) Remove(string) error { return errors.New("disk offline") }

type lifecycle struct {
	t      *testing.T
	dir    string
	creds  string
	ws     *workspaces.Store
	hub    *accountHub
	cfgDir string
}

func newLifecycle(t *testing.T) *lifecycle {
	t.Helper()
	dir := t.TempDir()
	ws, err := workspaces.Open(filepath.Join(dir, "workspaces.json"))
	if err != nil {
		t.Fatal(err)
	}
	l := &lifecycle{t: t, dir: dir, creds: filepath.Join(dir, "creds.json"), ws: ws, cfgDir: t.TempDir()}
	l.hub = newAccountHub(l.creds, ws)
	return l
}

// reopen simulates a restart: a new store and hub over the same files.
func (l *lifecycle) reopen(wrap func(*workspaces.Store) accountStore) *accountHub {
	l.t.Helper()
	ws, err := workspaces.Open(filepath.Join(l.dir, "workspaces.json"))
	if err != nil {
		l.t.Fatal(err)
	}
	var st accountStore = ws
	if wrap != nil {
		st = wrap(ws)
	}
	return newAccountHub(l.creds, st)
}

// activeKey is the key creds.json names, "" when the file is absent.
func (l *lifecycle) activeKey() string {
	l.t.Helper()
	c, err := slack.ReadCreds(l.creds)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		l.t.Fatalf("creds.json unreadable: %v", err)
	}
	return workspaces.Key(c)
}

// savedKeys is the saved set's keys, in order.
func savedKeys(accs []workspaces.Account) []string {
	var out []string
	for _, a := range accs {
		out = append(out, a.ID)
	}
	return out
}

func sameKeys(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func mustSignIn(t *testing.T, h *accountHub, c slack.Creds) (session, uint64) {
	t.Helper()
	s, gen, err := h.signIn(stubBuild, c, true)
	if err != nil {
		t.Fatalf("sign in %s: %v", workspaces.Key(c), err)
	}
	return s, gen
}

func TestSignInSwitchAndLateWritesStayInStep(t *testing.T) {
	l := newLifecycle(t)
	c1, c2 := tcreds(1), tcreds(2)
	s1, g1 := mustSignIn(t, l.hub, c1)
	s2, g2 := mustSignIn(t, l.hub, c2)

	if got := l.activeKey(); got != workspaces.Key(c2) {
		t.Fatalf("creds.json names %q, want the switched-to account", got)
	}
	if !sameKeys(savedKeys(l.ws.List()), workspaces.Key(c1), workspaces.Key(c2)) {
		t.Fatalf("saved set %v: both accounts must survive a switch", savedKeys(l.ws.List()))
	}
	if l.hub.current(g1) || !l.hub.current(g2) {
		t.Fatal("only the newest generation is current")
	}

	// The old client's late rotation saves nothing: not to creds.json, not
	// to its saved entry.
	late := c1
	late.Cookie = "xoxd-1-late"
	if err := l.hub.persist(s1.c)(late); err != nil {
		t.Fatal(err)
	}
	if cur, _ := slack.ReadCreds(l.creds); cur.Cookie != c2.Cookie {
		t.Fatalf("late write from the old client changed creds.json")
	}
	for _, a := range l.ws.List() {
		if a.ID == workspaces.Key(c1) && a.Creds.Cookie != c1.Cookie {
			t.Fatalf("late write changed the old account's saved cookie")
		}
	}

	// The live client's rotation is kept in both places.
	rot := c2
	rot.Cookie = "xoxd-2-rotated"
	if err := l.hub.persist(s2.c)(rot); err != nil {
		t.Fatal(err)
	}
	if cur, _ := slack.ReadCreds(l.creds); cur.Cookie != rot.Cookie {
		t.Fatalf("rotation not written to creds.json")
	}
	for _, a := range l.ws.List() {
		if a.ID == workspaces.Key(c2) && a.Creds.Cookie != rot.Cookie {
			t.Fatalf("rotation not written to the saved entry")
		}
	}

	// A rotation naming another identity is refused.
	if err := l.hub.persist(s2.c)(c1); err != nil {
		t.Fatal(err)
	}
	if got := l.activeKey(); got != workspaces.Key(c2) {
		t.Fatalf("identity guard let %q replace the live account", got)
	}
}

func TestCommitRollsBackCredsFileWhenSavedSetRefuses(t *testing.T) {
	dir := t.TempDir()
	ws := &fakeStore{}
	h := newAccountHub(filepath.Join(dir, "creds.json"), ws)
	c1, c2 := tcreds(1), tcreds(2)
	s1, _ := mustSignIn(t, h, c1)
	before, err := os.ReadFile(h.credsPath)
	if err != nil {
		t.Fatal(err)
	}

	ws.refuse = workspaces.Key(c2)
	if _, _, err := h.signIn(stubBuild, c2, true); err == nil {
		t.Fatal("a refused save must fail the switch")
	}
	after, _ := os.ReadFile(h.credsPath)
	if !bytes.Equal(before, after) {
		t.Fatal("creds.json changed although the switch failed (not atomic)")
	}
	if h.liveKey() != workspaces.Key(c1) || h.live != s1.c {
		t.Fatal("the live account changed although the switch failed")
	}
	if len(ws.List()) != 1 {
		t.Fatalf("saved set gained the refused account: %v", savedKeys(ws.List()))
	}
}

func TestCommitFailsWhenCredsFileCannotBeWritten(t *testing.T) {
	dir := t.TempDir()
	credsDir := filepath.Join(dir, "creds.json")
	if err := os.Mkdir(credsDir, 0o700); err != nil { // a directory where the file goes
		t.Fatal(err)
	}
	ws := &fakeStore{}
	h := newAccountHub(credsDir, ws)
	if _, _, err := h.signIn(stubBuild, tcreds(1), true); err == nil {
		t.Fatal("sign-in must fail when creds.json can't be written")
	}
	if len(ws.List()) != 0 || h.liveKey() != "" {
		t.Fatal("a failed sign-in must save and activate nothing")
	}
}

func TestSwitchFailureRestoresPreviousAccount(t *testing.T) {
	ws := &fakeStore{}
	h := newAccountHub(filepath.Join(t.TempDir(), "creds.json"), ws)
	c1, c2 := tcreds(1), tcreds(2)
	mustSignIn(t, h, c1)
	ws.refuse = workspaces.Key(c2)

	s, gen, err := h.switchTo(stubBuild, c2)
	if err == nil {
		t.Fatal("the switch to a refused account must report its error")
	}
	if s.c == nil || h.liveKey() != workspaces.Key(c1) {
		t.Fatal("the previous account must come back after a failed switch")
	}
	if !h.current(gen) {
		t.Fatal("the restored session must be the current generation")
	}
	if cur, _ := slack.ReadCreds(h.credsPath); workspaces.Key(cur) != workspaces.Key(c1) {
		t.Fatal("creds.json must name the restored account")
	}
}

func TestSwitchFailureWithNothingLiveShowsSignIn(t *testing.T) {
	ws := &fakeStore{refuse: workspaces.Key(tcreds(1))}
	h := newAccountHub(filepath.Join(t.TempDir(), "creds.json"), ws)
	s, _, err := h.switchTo(stubBuild, tcreds(1))
	if err == nil || s.c != nil {
		t.Fatal("with no previous account, a failed switch returns no session")
	}
	if h.liveKey() != "" {
		t.Fatal("nothing may be live after a failed first sign-in")
	}
}

func TestMigrationAddsUnknownActiveAndNeverOverwrites(t *testing.T) {
	l := newLifecycle(t)
	c1 := tcreds(1)
	if err := slack.WriteCreds(l.creds, c1); err != nil {
		t.Fatal(err)
	}
	l.hub.adoptStartup(slack.New(c1), c1)
	if !sameKeys(savedKeys(l.ws.List()), workspaces.Key(c1)) {
		t.Fatalf("migration must add the active account: %v", savedKeys(l.ws.List()))
	}

	// A saved copy that is newer than creds.json is kept as it is.
	newer := c1
	newer.Cookie = "xoxd-1-newer"
	if err := l.ws.Upsert(newer, "team1"); err != nil {
		t.Fatal(err)
	}
	l.hub.adoptStartup(slack.New(c1), c1)
	if got := l.ws.List()[0].Creds.Cookie; got != newer.Cookie {
		t.Fatalf("migration overwrote a saved account with older creds: %q", got)
	}
}

func TestSignOutForgetsOnlyTheActiveAccount(t *testing.T) {
	l := newLifecycle(t)
	c1, c2 := tcreds(1), tcreds(2)
	mustSignIn(t, l.hub, c1)
	s2, _ := mustSignIn(t, l.hub, c2)

	if err := l.hub.signOut(); err != nil {
		t.Fatal(err)
	}
	if !sameKeys(savedKeys(l.ws.List()), workspaces.Key(c1)) {
		t.Fatalf("saved set after sign-out: %v; want only the other account", savedKeys(l.ws.List()))
	}
	if l.activeKey() != "" {
		t.Fatal("creds.json must go with the signed-out account")
	}
	if _, err := os.Stat(l.hub.pendingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the sign-out record must be gone once sign-out completes")
	}
	if l.hub.liveKey() != "" {
		t.Fatal("nothing may be live after sign-out")
	}
	// A late rotation from the signed-out client doesn't bring creds back.
	rot := c2
	rot.Cookie = "xoxd-2-late"
	if err := l.hub.persist(s2.c)(rot); err != nil {
		t.Fatal(err)
	}
	if l.activeKey() != "" {
		t.Fatal("a late write recreated creds.json after sign-out")
	}
}

// A crash at any point in sign-out must not leave the account to come back.
func TestSignOutCrashAtEachStepNeverReAddsAccount(t *testing.T) {
	for _, point := range []string{"marker", "creds", "forget", "dpop"} {
		t.Run(point, func(t *testing.T) {
			l := newLifecycle(t)
			c1, c2 := tcreds(1), tcreds(2)
			mustSignIn(t, l.hub, c1)
			mustSignIn(t, l.hub, c2)
			l.hub.step = func(name string) error {
				if name == point {
					return errCrash
				}
				return nil
			}
			if err := l.hub.signOut(); !errors.Is(err, errCrash) {
				t.Fatalf("signOut = %v, want the injected crash", err)
			}

			// restart: recovery first, then startup as main does it
			h2 := l.reopen(nil)
			if err := h2.recoverPending(); err != nil {
				t.Fatalf("recovery: %v", err)
			}
			if cur, err := slack.ReadCreds(l.creds); err == nil {
				h2.adoptStartup(slack.New(cur), cur)
			}

			if !sameKeys(savedKeys(h2.accounts()), workspaces.Key(c1)) {
				t.Fatalf("after crash at %s: saved set %v, want only the other account", point, savedKeys(h2.accounts()))
			}
			if l.activeKey() != "" {
				t.Fatalf("after crash at %s: creds.json still names an account", point)
			}
			if h2.liveKey() != "" {
				t.Fatalf("after crash at %s: the signed-out account came back live", point)
			}
			if _, err := os.Stat(h2.pendingPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("after crash at %s: sign-out record left behind", point)
			}
		})
	}
}

// While a sign-out record is pending, a stale creds.json for the forgotten
// account must not be added back at startup.
func TestPendingRecordBlocksStartupReAdd(t *testing.T) {
	l := newLifecycle(t)
	c1, c2 := tcreds(1), tcreds(2)
	mustSignIn(t, l.hub, c1)
	mustSignIn(t, l.hub, c2)
	l.hub.step = func(name string) error {
		if name == "forget" {
			return errCrash
		}
		return nil
	}
	if err := l.hub.signOut(); !errors.Is(err, errCrash) {
		t.Fatalf("signOut = %v, want the injected crash", err)
	}
	// a stale creds.json for c2 is still around (as an old copy could be)
	if err := slack.WriteCreds(l.creds, c2); err != nil {
		t.Fatal(err)
	}
	h2 := l.reopen(nil) // no recovery yet: the record is still pending
	h2.adoptStartup(slack.New(c2), c2)
	if !sameKeys(savedKeys(h2.accounts()), workspaces.Key(c1)) {
		t.Fatalf("startup re-added the forgotten account while its record was pending: %v", savedKeys(h2.accounts()))
	}
}

// If recovery can't delete the saved entry, the record stays for the next
// start, and startup doesn't change the saved set.
func TestFailedRecoveryKeepsRecord(t *testing.T) {
	l := newLifecycle(t)
	c1, c2 := tcreds(1), tcreds(2)
	mustSignIn(t, l.hub, c1)
	mustSignIn(t, l.hub, c2)
	l.hub.step = func(name string) error {
		if name == "creds" {
			return errCrash
		}
		return nil
	}
	if err := l.hub.signOut(); !errors.Is(err, errCrash) {
		t.Fatalf("signOut = %v, want the injected crash", err)
	}

	h2 := l.reopen(func(ws *workspaces.Store) accountStore { return noRemove{ws} })
	if err := h2.recoverPending(); err == nil {
		t.Fatal("recovery must report the refused delete")
	}
	if _, err := os.Stat(h2.pendingPath); err != nil {
		t.Fatal("the record must stay for the next start")
	}
	before := savedKeys(h2.accounts())
	h2.adoptStartup(slack.New(c1), c1)
	if after := savedKeys(h2.accounts()); !sameKeys(after, before...) {
		t.Fatalf("startup changed the saved set while recovery was pending: %v -> %v", before, after)
	}
}

// A record that names another account than creds.json keeps creds.json.
func TestRecoveryKeepsCredsFileOfAnotherAccount(t *testing.T) {
	l := newLifecycle(t)
	c1, c2 := tcreds(1), tcreds(2)
	mustSignIn(t, l.hub, c2)
	if err := writeSignOut(l.hub.pendingPath, signOutRecord{Key: workspaces.Key(c1)}); err != nil {
		t.Fatal(err)
	}
	if err := slack.WriteCreds(l.creds, c2); err != nil { // signed in as c2 since
		t.Fatal(err)
	}
	h2 := l.reopen(nil)
	if err := h2.recoverPending(); err != nil {
		t.Fatal(err)
	}
	if l.activeKey() != workspaces.Key(c2) {
		t.Fatal("recovery removed creds.json of an account the record doesn't name")
	}
}

func TestSessionThatNeverGoesLiveLeavesAccountDirAlone(t *testing.T) {
	l := newLifecycle(t)
	c1 := tcreds(1)
	acct := filepath.Join(l.cfgDir, "acct")
	if err := os.MkdirAll(acct, 0o700); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(acct, store.SignedOutMark)
	if err := os.WriteFile(mark, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := session{c: slack.New(c1), st: store.New(acct), creds: c1, dir: acct}

	bad := &fakeStore{refuse: workspaces.Key(c1)}
	h := newAccountHub(l.creds, bad)
	if _, err := h.commit(s, true); err == nil {
		t.Fatal("commit must fail for the refused account")
	}
	if _, err := os.Stat(mark); err != nil {
		t.Fatal("a failed commit touched the account's signed-out mark")
	}

	// Once it is live and prepared, the mark is cleared for this sign-in.
	if _, err := newAccountHub(l.creds, &fakeStore{}).commit(s, true); err != nil {
		t.Fatal(err)
	}
	prepareSession(l.cfgDir, s)
	if _, err := os.Stat(mark); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("prepare didn't clear the signed-out mark for a live account")
	}
}

func TestWorkspaceNamePrefersEnterpriseURL(t *testing.T) {
	grid := slack.Creds{
		Team:          "T01SUB",
		TeamURL:       "https://sub-class.slack.com/",
		EnterpriseID:  "E01MIT",
		EnterpriseURL: "https://mit.enterprise.slack.com/",
	}
	if got := workspaceName(grid); got != "mit" {
		t.Errorf("workspaceName(grid) = %q, want mit", got)
	}
	if got := workspaceDomain(grid); got != "mit.enterprise.slack.com" {
		t.Errorf("workspaceDomain(grid) = %q, want mit.enterprise.slack.com", got)
	}
	plain := slack.Creds{Team: "T01PLAIN", TeamURL: "https://acme.slack.com/"}
	if got := workspaceName(plain); got != "acme" {
		t.Errorf("workspaceName(plain) = %q, want acme", got)
	}
	if got := workspaceDomain(plain); got != "acme.slack.com" {
		t.Errorf("workspaceDomain(plain) = %q, want acme.slack.com", got)
	}
}

func TestWorkspaceMetaReadsBootDataFallback(t *testing.T) {
	croot := t.TempDir()
	creds := slack.Creds{
		Team:          "T01SUB",
		UserID:        "U01ALICE",
		EnterpriseID:  "E01MERCOR",
		EnterpriseURL: "https://mercor.enterprise.slack.com/",
		TeamURL:       "https://sub.slack.com/",
	}
	dir := store.AccountDir(croot, creds.Team, creds.UserID)
	st := store.New(dir)
	if err := st.WriteBootData(&store.BootData{
		Team:       creds.EnterpriseID,
		User:       creds.UserID,
		TeamID:     creds.EnterpriseID,
		TeamName:   "Mercor",
		TeamDomain: "mercor",
		TeamIcon:   "https://avatars.invalid/mercor-88.png",
		Convs:      []slack.Conversation{{ID: "C01GEN", Name: "general"}},
	}); err != nil {
		t.Fatal(err)
	}
	acc := workspaces.Account{ID: workspaces.Key(creds), Name: "mercor", Creds: creds}
	meta := newWorkspaceMeta(croot)
	name, domain, icon := meta.resolve(acc, nil, nil)
	if name != "Mercor" || domain != "mercor.enterprise.slack.com" || icon != "https://avatars.invalid/mercor-88.png" {
		t.Fatalf("resolve = (%q, %q, %q), want (Mercor, mercor.enterprise.slack.com, https://avatars.invalid/mercor-88.png)", name, domain, icon)
	}
}
