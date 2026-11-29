package main

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/workspaces"
)

// When an earlier sign-out can't be finished, every sign-in, switch and
// sign-out returns the same safe, actionable error: no OS error, no file
// name, no "sign out again" (the login card has no sign-out to retry).

// unsafeFragments are words the user must never see in that message.
var unsafeFragments = []string{"sign out again", "didn't finish", "signout", "creds.json", "record", "unreadable", "permission", "no such file", "/"}

func assertSafeSettleError(t *testing.T, err error, dir string) {
	t.Helper()
	if !errors.Is(err, errSettleFailed) && err != errSettleFailed {
		t.Fatalf("error = %v; want the safe settle error", err)
	}
	msg := err.Error()
	if msg != errSettleFailed.Error() {
		t.Fatalf("message = %q; want exactly the safe text", msg)
	}
	for _, bad := range unsafeFragments {
		if strings.Contains(strings.ToLower(msg), bad) {
			t.Fatalf("message %q leaks %q", msg, bad)
		}
	}
	if dir != "" && strings.Contains(msg, dir) {
		t.Fatal("message contains a local path")
	}
	if !strings.Contains(msg, "Restart Clack") {
		t.Fatalf("message %q isn't actionable", msg)
	}
}

// A typed sign-in while a sign-out is stuck: the login card gets the safe
// error, and nothing changes (no live account, no file written).
func TestTypedSignInWithStuckSignOutGetsSafeError(t *testing.T) {
	l, _ := failedSignOut(t) // c2 stuck: the hub's saved set refuses removals
	_, _, err := l.hub.signIn(stubBuild, tcreds(3), true)
	assertSafeSettleError(t, err, l.dir)
	if l.hub.liveKey() != "" {
		t.Fatal("a refused sign-in made an account live")
	}
	if l.activeKey() != "" {
		t.Fatal("a refused sign-in wrote creds.json")
	}
	if _, err := os.Stat(l.hub.pendingPath); err != nil {
		t.Fatal("the sign-out record must stay for the retry")
	}
}

// A switch while the record is unreadable gets the same safe error.
func TestSwitchWithUnreadableRecordGetsSafeError(t *testing.T) {
	l := newLifecycle(t)
	mustSignIn(t, l.hub, tcreds(1))
	if err := os.WriteFile(l.hub.pendingPath, []byte("{garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := l.hub.switchTo(stubBuild, tcreds(2))
	assertSafeSettleError(t, err, l.dir)
	if l.hub.liveKey() != workspaces.Key(tcreds(1)) {
		t.Fatal("a refused switch changed the live account")
	}
}

// A sign-out that can't first finish the earlier one returns the same safe
// error, and the live account stays as it was.
func TestSignOutWithStuckEarlierSignOutGetsSafeError(t *testing.T) {
	l, _ := failedSignOut(t)
	// a live account to sign out of (a sign-in can't run while the sign-out is stuck)
	c3 := tcreds(3)
	l.hub.mu.Lock()
	l.hub.live, l.hub.acct = slack.New(c3), workspaceRef{key: workspaces.Key(c3), name: "team3"}
	l.hub.mu.Unlock()
	err := l.hub.signOut()
	assertSafeSettleError(t, err, l.dir)
	if l.hub.liveKey() != workspaces.Key(tcreds(3)) {
		t.Fatal("a refused sign-out froze the live account")
	}
}

// The detail stays out of the message but is still available to the log:
// the settle error from a broken record is not the safe text.
func TestSettleDetailStaysInLog(t *testing.T) {
	l := newLifecycle(t)
	if err := os.WriteFile(l.hub.pendingPath, []byte("{garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := l.hub.settleLocked()
	if err == nil || err.Error() == errSettleFailed.Error() {
		t.Fatal("the detail must remain on the internal error, not be replaced silently")
	}
	if strings.Contains(err.Error(), "garbage") {
		t.Fatal("the internal error must not echo record bytes")
	}
}
