package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/workspaces"
)

// Regressions for the review blockers: same-key reconnect, freshest creds,
// refused switches, sign-out failures, recovery that doesn't hide another
// account, exact-key resolution, and per-account DPoP keys.

// A same-key reconnect signs in with the live account's cookies, not the
// caller's (or the store's) older copy.
func TestSameKeyReconnectUsesLiveCreds(t *testing.T) {
	l := newLifecycle(t)
	c1 := tcreds(1)
	mustSignIn(t, l.hub, c1)

	stale := c1
	stale.Cookie = "xoxd-stale"
	s, _, err := l.hub.switchTo(stubBuild, stale)
	if err != nil {
		t.Fatal(err)
	}
	if s.creds.Cookie != c1.Cookie {
		t.Fatalf("reconnect built from stale creds %q; want the live %q", s.creds.Cookie, c1.Cookie)
	}
	if cur, _ := slack.ReadCreds(l.creds); cur.Cookie != c1.Cookie {
		t.Fatal("creds.json was overwritten with stale creds")
	}
}

// Taut's copy never beats the saved entry for an account that isn't live.
func TestFreshestPrefersSavedEntryOverCallerCopy(t *testing.T) {
	l := newLifecycle(t)
	c1, c2 := tcreds(1), tcreds(2)
	mustSignIn(t, l.hub, c1)
	mustSignIn(t, l.hub, c2) // c1 is saved, not live

	taut := c1
	taut.Cookie = "xoxd-taut-copy"
	if got := l.hub.freshest(taut); got.Cookie != c1.Cookie {
		t.Fatalf("freshest = %q; want the saved entry %q", got.Cookie, c1.Cookie)
	}
	unknown := tcreds(3)
	if got := l.hub.freshest(unknown); got.Cookie != unknown.Cookie {
		t.Fatal("an account nothing else knows keeps the caller's creds")
	}
}

// For the live account, the live client's cookies win over a stale caller copy.
func TestFreshestPrefersLiveOverCallerCopy(t *testing.T) {
	l := newLifecycle(t)
	c1 := tcreds(1)
	mustSignIn(t, l.hub, c1)
	stale := c1
	stale.Cookie = "xoxd-old"
	if got := l.hub.freshest(stale); got.Cookie != c1.Cookie {
		t.Fatalf("freshest = %q; want the live %q", got.Cookie, c1.Cookie)
	}
}

// Without a saved set, a switch away from a live account is refused: its
// cookies would have nowhere to go, and nothing changes.
func TestSwitchRefusedWhenStoreUnavailable(t *testing.T) {
	dir := t.TempDir()
	h := newAccountHub(filepath.Join(dir, "creds.json"), nil)
	c1, c2 := tcreds(1), tcreds(2)
	mustSignIn(t, h, c1) // first sign-in has nothing to lose
	if _, _, err := h.signIn(stubBuild, c2, true); !errors.Is(err, errSavedUnavailable) {
		t.Fatalf("switch with no saved set = %v; want refusal", err)
	}
	if h.liveKey() != workspaces.Key(c1) {
		t.Fatal("the live account changed on a refused switch")
	}
	if cur, _ := slack.ReadCreds(h.credsPath); workspaces.Key(cur) != workspaces.Key(c1) {
		t.Fatal("creds.json changed on a refused switch")
	}
}

// If the old account's last cookies can't be saved, the switch is refused,
// not done with the cookies lost.
func TestSwitchRefusedWhenOldAccountCannotBeSaved(t *testing.T) {
	ws := &fakeStore{}
	h := newAccountHub(filepath.Join(t.TempDir(), "creds.json"), ws)
	c1, c2 := tcreds(1), tcreds(2)
	mustSignIn(t, h, c1)
	ws.refuse = workspaces.Key(c1)
	if _, _, err := h.signIn(stubBuild, c2, true); err == nil {
		t.Fatal("switch must be refused when the old account can't be saved")
	}
	if h.liveKey() != workspaces.Key(c1) {
		t.Fatal("the live account changed although the old one wasn't saved")
	}
}

// A sign-out whose record can't be written reports the failure and keeps
// the account exactly as it was on disk.
func TestSignOutRecordFailureKeepsAccount(t *testing.T) {
	l := newLifecycle(t)
	c1 := tcreds(1)
	mustSignIn(t, l.hub, c1)
	if err := os.Mkdir(l.hub.pendingPath, 0o700); err != nil { // the record can't go here
		t.Fatal(err)
	}
	if err := l.hub.signOut(); err == nil {
		t.Fatal("a sign-out that couldn't start must report it")
	}
	if l.activeKey() != workspaces.Key(c1) || !sameKeys(savedKeys(l.ws.List()), workspaces.Key(c1)) {
		t.Fatal("a failed sign-out changed the account on disk")
	}
}

// A sign-out whose saved entry can't be removed reports the failure, and
// the next start finishes it: the account doesn't come back.
func TestSignOutFailureReportsAndNextStartFinishes(t *testing.T) {
	l := newLifecycle(t)
	c1, c2 := tcreds(1), tcreds(2)
	mustSignIn(t, l.hub, c1)
	mustSignIn(t, l.hub, c2)
	h := l.reopen(func(ws *workspaces.Store) accountStore { return noRemove{ws} })
	// the live account must be c2 on this hub
	h.live, h.acct = slack.New(c2), workspaceRef{key: workspaces.Key(c2), name: "team2"}
	if err := h.signOut(); err == nil {
		t.Fatal("a refused saved-entry removal must fail the sign-out")
	}
	if h.liveKey() != "" {
		t.Fatal("the signed-out account must not stay live after a failed sign-out")
	}
	if err := l.reopen(nil).recoverPending(); err != nil {
		t.Fatal(err)
	}
	if !sameKeys(savedKeys(l.ws.List()), workspaces.Key(c1)) {
		t.Fatalf("next start didn't finish the sign-out: %v", savedKeys(l.ws.List()))
	}
	if l.activeKey() != "" {
		t.Fatal("creds.json came back after the sign-out was finished")
	}
}

// A failed recovery for one account doesn't block a valid creds.json for
// another: startup may connect it.
func TestRecoveryFailureDoesNotHideOtherAccount(t *testing.T) {
	l := newLifecycle(t)
	c1, c2 := tcreds(1), tcreds(2)
	mustSignIn(t, l.hub, c1)
	mustSignIn(t, l.hub, c2) // creds.json names c2
	if err := writeSignOut(l.hub.pendingPath, signOutRecord{Key: workspaces.Key(c1)}); err != nil {
		t.Fatal(err)
	}
	h := l.reopen(func(ws *workspaces.Store) accountStore { return noRemove{ws} })
	if err := h.recoverPending(); err == nil {
		t.Fatal("the refused removal must be reported")
	}
	if h.blocks(c2) {
		t.Fatal("a pending sign-out for another account blocked a valid creds.json")
	}
	if !h.blocks(c1) {
		t.Fatal("the pending account must stay blocked while its record exists")
	}
	if l.activeKey() != workspaces.Key(c2) {
		t.Fatal("recovery removed creds.json of an account it doesn't name")
	}
}

// An unreadable record blocks startup entirely: nothing is known to be safe.
func TestUnreadableRecordBlocksStartup(t *testing.T) {
	l := newLifecycle(t)
	if err := os.WriteFile(l.hub.pendingPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !l.hub.blocks(tcreds(1)) {
		t.Fatal("an unreadable sign-out record must block startup")
	}
}

// Exact-key resolution only, end to end: the team id of a saved account
// doesn't switch to it.
func TestResolveAccountIsExactKeyOnly(t *testing.T) {
	c1, c2 := tcreds(1), tcreds(2)
	sameTeam := c1
	sameTeam.UserID = "U0000099"
	accs := []workspaces.Account{
		{ID: workspaces.Key(c1), Name: "a", Creds: c1},
		{ID: workspaces.Key(c2), Name: "b", Creds: c2},
		{ID: workspaces.Key(sameTeam), Name: "c", Creds: sameTeam},
	}
	if a, ok := resolveAccount(accs, workspaces.Key(c2)); !ok || a.ID != workspaces.Key(c2) {
		t.Fatal("an exact key must resolve")
	}
	for _, id := range []string{"", c1.Team, c2.Team, c2.UserID, "T9999999"} {
		if _, ok := resolveAccount(accs, id); ok {
			t.Fatalf("%q must not resolve: only exact keys do", id)
		}
	}
}

// Sign-out removes the live account's own DPoP key and never the legacy
// shared key.
func TestSignOutRemovesOnlyAccountDPoPKey(t *testing.T) {
	l := newLifecycle(t)
	const id = "9f2c0e7a4b1d8c3e5f6a7b8c9d0e1f20"
	accountKey := filepath.Join(l.dir, "dpop-keys", "accounts", id+".pem")
	shared := filepath.Join(l.dir, "dpop-keys", "slack.com.pem")
	for _, p := range []string{accountKey, shared} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("key"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	c1 := tcreds(1)
	c1.DPoP = "slack.com:" + id
	mustSignIn(t, l.hub, c1)
	if err := l.hub.signOut(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(accountKey); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("sign-out left the account's own DPoP key behind")
	}
	if _, err := os.Stat(shared); err != nil {
		t.Fatal("sign-out removed the shared legacy DPoP key")
	}
}

// A crash after the account's record is written still removes its DPoP key
// at the next start.
func TestDPoPKeyRemovedAfterCrashAtForget(t *testing.T) {
	l := newLifecycle(t)
	const id = "0123456789abcdef0123456789abcdef"
	key := filepath.Join(l.dir, "dpop-keys", "accounts", id+".pem")
	if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	c1 := tcreds(1)
	c1.DPoP = "slack.com:" + id
	mustSignIn(t, l.hub, c1)
	l.hub.step = func(name string) error {
		if name == "forget" {
			return errCrash
		}
		return nil
	}
	if err := l.hub.signOut(); !errors.Is(err, errCrash) {
		t.Fatalf("signOut = %v, want the crash", err)
	}
	if err := l.reopen(nil).recoverPending(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(key); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("recovery left the account's DPoP key behind")
	}
}
