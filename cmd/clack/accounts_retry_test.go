package main

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/some-du6e/clack/internal/workspaces"
)

// Fail-then-retry sign-out, and what the list and switches show meanwhile.
// Every case runs on real files in a temp dir; only the saved set's removal
// is made to fail (noRemove), or a step is made to stop (step).

// failedSignOut sets up c1 and c2 (c2 live) and signs c2 out on a hub whose
// saved set refuses removals. The sign-out stops after creds.json has gone
// and the record is on disk. It returns the lifecycle and c2's key.
func failedSignOut(t *testing.T) (*lifecycle, string) {
	t.Helper()
	l := newLifecycle(t)
	l.hub = newAccountHub(l.creds, noRemove{l.ws})
	c1, c2 := tcreds(1), tcreds(2)
	mustSignIn(t, l.hub, c1)
	mustSignIn(t, l.hub, c2)
	err := l.hub.signOut()
	if err == nil {
		t.Fatal("a refused saved-account removal must fail the sign-out")
	}
	if !strings.Contains(err.Error(), "didn't finish signing out") {
		t.Fatalf("failure text doesn't say the sign-out is unfinished: %v", err)
	}
	return l, workspaces.Key(c2)
}

// After a failed sign-out: the account is hidden, nothing is live, the
// record exists, and the saved entry is still on disk.
func TestPartialSignOutHidesAccountAndRecordsIt(t *testing.T) {
	l, key := failedSignOut(t)
	rec, err := readSignOut(l.hub.pendingPath)
	if err != nil || rec.Key != key {
		t.Fatalf("record = %+v, %v; want the pending account", rec, err)
	}
	if l.activeKey() != "" {
		t.Fatal("creds.json should be gone after the failed sign-out's first step")
	}
	if l.hub.liveKey() != "" {
		t.Fatal("nothing may be live after a failed sign-out")
	}
	visible := savedKeys(l.hub.accounts())
	if !sameKeys(visible, workspaces.Key(tcreds(1))) {
		t.Fatalf("list shows %v; the pending account must be hidden", visible)
	}
	if !sameKeys(savedKeys(l.ws.List()), workspaces.Key(tcreds(1)), key) {
		t.Fatalf("the saved set must still hold the pending account until it is finished: %v", savedKeys(l.ws.List()))
	}
}

// Switching to the pending account is refused (commit settles the sign-out
// first, so the stale copy can't bring the account back), and the
// refusal is the sign-out finishing, not a silent switch.
func TestSwitchToPendingAccountIsRefusedAndFinishesSignOut(t *testing.T) {
	l, key := failedSignOut(t)
	h := l.reopen(nil)
	_, _, err := h.switchTo(stubBuild, tcreds(2))
	if !errors.Is(err, errSignedOut) {
		t.Fatalf("switch to the pending account = %v; want refusal", err)
	}
	if h.liveKey() != "" {
		t.Fatal("a refused switch must not make the pending account live")
	}
	if has(l.ws.List(), key) {
		t.Fatal("the refused switch should have finished the pending sign-out")
	}
	if _, err := os.Stat(l.hub.pendingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the record must be gone once the sign-out is finished")
	}
}

// A retry of Sign out finishes the pending sign-out and reports success only
// once every step is done; a second retry is a no-op.
func TestRetryAfterSavedRemovalFailureFinishes(t *testing.T) {
	l, key := failedSignOut(t)
	h := l.reopen(nil)
	if err := h.signOut(); err != nil {
		t.Fatalf("retry = %v; want the sign-out finished", err)
	}
	if has(l.ws.List(), key) {
		t.Fatal("retry didn't remove the pending account")
	}
	if _, err := os.Stat(h.pendingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("retry left the record behind")
	}
	if !sameKeys(savedKeys(h.accounts()), workspaces.Key(tcreds(1))) {
		t.Fatal("retry removed an account other than the pending one")
	}
	if err := h.signOut(); err != nil {
		t.Fatalf("a second retry must be a no-op, got %v", err)
	}
	if err := h.recoverPending(); err != nil {
		t.Fatalf("recovery after a finished sign-out: %v", err)
	}
}

// A retry after a DPoP-key step that stopped removes the key too.
func TestRetryAfterKeyStepFailureRemovesKey(t *testing.T) {
	l := newLifecycle(t)
	key := accountKeyFile(l.dir, keyIDb)
	writeKeyFile(t, key)
	c1, c2 := tcreds(1), withDPoP(tcreds(2), keyIDb)
	mustSignIn(t, l.hub, c1)
	mustSignIn(t, l.hub, c2)
	l.hub.step = func(name string) error {
		if name == "forget" {
			return errCrash
		}
		return nil
	}
	if err := l.hub.signOut(); !errors.Is(err, errCrash) {
		t.Fatalf("signOut = %v; want the stopped step", err)
	}
	if !keyExists(key) {
		t.Fatal("the key must still exist when the sign-out stopped before its step")
	}
	if err := l.reopen(nil).signOut(); err != nil {
		t.Fatalf("retry = %v", err)
	}
	if keyExists(key) {
		t.Fatal("retry left the account's DPoP key behind")
	}
	if !sameKeys(savedKeys(l.ws.List()), workspaces.Key(c1)) {
		t.Fatalf("saved set after retry: %v", savedKeys(l.ws.List()))
	}
}

// A record that can't be read hides every account and refuses switching
// and signing in until it is dealt with.
func TestUnreadableRecordHidesAllAndRefusesChanges(t *testing.T) {
	l := newLifecycle(t)
	c1, c2 := tcreds(1), tcreds(2)
	mustSignIn(t, l.hub, c1)
	mustSignIn(t, l.hub, c2)
	if err := os.WriteFile(l.hub.pendingPath, []byte("{garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := l.hub.accounts(); got != nil {
		t.Fatalf("list with an unreadable record = %v; want nothing offered", savedKeys(got))
	}
	if _, _, err := l.hub.switchTo(stubBuild, c1); err == nil {
		t.Fatal("switch must be refused while the record is unreadable")
	}
	if _, _, err := l.hub.signIn(stubBuild, tcreds(3), true); err == nil {
		t.Fatal("sign-in must be refused while the record is unreadable")
	}
	if l.hub.liveKey() != workspaces.Key(c2) {
		t.Fatal("a refused change altered the live account")
	}
}

// A commit of another account settles the pending sign-out first, and then
// goes through.
func TestCommitSettlesOtherPendingFirst(t *testing.T) {
	l, key := failedSignOut(t)
	h := l.reopen(nil)
	if _, _, err := h.signIn(stubBuild, tcreds(3), false); err != nil {
		t.Fatalf("switch to another account = %v", err)
	}
	if has(l.ws.List(), key) {
		t.Fatal("the other account's commit left the pending sign-out unfinished")
	}
	if !sameKeys(savedKeys(l.ws.List()), workspaces.Key(tcreds(1)), workspaces.Key(tcreds(3))) {
		t.Fatalf("saved set: %v", savedKeys(l.ws.List()))
	}
	if h.liveKey() != workspaces.Key(tcreds(3)) {
		t.Fatal("the new account isn't live")
	}
}

// A sign-in the user types for the pending account is a new choice: the
// old sign-out finishes, and the account comes back as a fresh sign-in.
func TestFreshSignInOfPendingAccountGoesThrough(t *testing.T) {
	l, key := failedSignOut(t)
	h := l.reopen(nil)
	if _, _, err := h.signIn(stubBuild, tcreds(2), true); err != nil {
		t.Fatalf("fresh sign-in = %v", err)
	}
	if !has(l.ws.List(), key) || h.liveKey() != key {
		t.Fatal("the fresh sign-in isn't saved and live")
	}
	if _, err := os.Stat(h.pendingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the fresh sign-in left the record behind")
	}
}

// A crash at each step of a sign-out, then a retry on a restarted process,
// always ends in the same clean state: the account gone, the others kept,
// no record, no creds, its key removed.
func TestCrashAtEachStepThenRetryEndsClean(t *testing.T) {
	for _, point := range []string{"marker", "creds", "forget", "dpop"} {
		t.Run(point, func(t *testing.T) {
			l := newLifecycle(t)
			key := accountKeyFile(l.dir, keyIDb)
			writeKeyFile(t, key)
			c1, c2 := tcreds(1), withDPoP(tcreds(2), keyIDb)
			mustSignIn(t, l.hub, c1)
			mustSignIn(t, l.hub, c2)
			l.hub.step = func(name string) error {
				if name == point {
					return errCrash
				}
				return nil
			}
			if err := l.hub.signOut(); err == nil {
				t.Fatal("the injected crash must fail the sign-out")
			}
			h := l.reopen(nil)
			if err := h.signOut(); err != nil {
				t.Fatalf("retry after crash at %s = %v", point, err)
			}
			if has(l.ws.List(), workspaces.Key(c2)) {
				t.Fatal("the account came back")
			}
			if !sameKeys(savedKeys(l.ws.List()), workspaces.Key(c1)) {
				t.Fatalf("saved set after retry: %v", savedKeys(l.ws.List()))
			}
			if l.activeKey() != "" {
				t.Fatal("creds.json remains")
			}
			if keyExists(key) {
				t.Fatal("the account's DPoP key remains")
			}
			if _, err := os.Stat(h.pendingPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("the record remains")
			}
		})
	}
}

// The outcome line for a failed switch says what the user is left with, and
// never carries the raw error text.
func TestSwitchOutcomeMessages(t *testing.T) {
	cases := []struct {
		hadPrev, restored bool
		want              string
	}{
		{true, true, "open again"},
		{true, false, "couldn't be reopened"},
		{false, false, "Sign in to continue"},
	}
	for _, c := range cases {
		got := switchOutcome(c.hadPrev, c.restored)
		if !strings.Contains(got, c.want) {
			t.Fatalf("switchOutcome(%v,%v) = %q; want it to say %q", c.hadPrev, c.restored, got, c.want)
		}
	}
	for _, c := range cases {
		if strings.Contains(switchOutcome(c.hadPrev, c.restored), "creds.json") {
			t.Fatal("the outcome line carries file details")
		}
	}
}

// has reports whether the accounts include key.
func has(accs []workspaces.Account, key string) bool {
	for _, a := range accs {
		if a.ID == key {
			return true
		}
	}
	return false
}
