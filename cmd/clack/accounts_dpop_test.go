package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/workspaces"
)

// DPoP key ownership. A per-account key ("domain:id") belongs to one
// sign-in. It is removed when that sign-in never goes live, or is superseded
// before it is saved, and only then. A key a saved account or the live
// session uses stays, and the legacy shared key ("domain") is never removed.

const (
	keyIDa = "9f2c0e7a4b1d8c3e5f6a7b8c9d0e1f20"
	keyIDb = "0123456789abcdef0123456789abcdef"
)

// accountKeyFile is the file of an account key under dir.
func accountKeyFile(dir, id string) string {
	return filepath.Join(dir, "dpop-keys", "accounts", id+".pem")
}

func writeKeyFile(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func keyExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// withDPoP is c bound to the account key id.
func withDPoP(c slack.Creds, id string) slack.Creds {
	c.DPoP = "slack.com:" + id
	return c
}

// An unsaved session discarded before going live takes its own key with it.
func TestDiscardRemovesUnusedAccountKey(t *testing.T) {
	l := newLifecycle(t)
	key := accountKeyFile(l.dir, keyIDa)
	writeKeyFile(t, key)
	l.hub.discard(session{c: slack.New(withDPoP(tcreds(1), keyIDa))})
	if keyExists(key) {
		t.Fatal("a discarded session's unused account key was left behind")
	}
}

// A legacy shared key is never removed, whatever is discarded.
func TestDiscardNeverRemovesSharedLegacyKey(t *testing.T) {
	l := newLifecycle(t)
	shared := filepath.Join(l.dir, "dpop-keys", "slack.com.pem")
	writeKeyFile(t, shared)
	c := tcreds(1)
	c.DPoP = "slack.com"
	l.hub.discard(session{c: slack.New(c)})
	if !keyExists(shared) {
		t.Fatal("discarding a session removed the shared legacy DPoP key")
	}
}

// A key a saved account uses stays, even for a session discarded later.
func TestDiscardKeepsKeySavedByAnAccount(t *testing.T) {
	l := newLifecycle(t)
	key := accountKeyFile(l.dir, keyIDa)
	writeKeyFile(t, key)
	c1 := withDPoP(tcreds(1), keyIDa)
	if err := l.ws.Upsert(c1, "team1"); err != nil {
		t.Fatal(err)
	}
	l.hub.discard(session{c: slack.New(c1)})
	if !keyExists(key) {
		t.Fatal("a key a saved account uses was removed")
	}
}

// A key the live session uses stays.
func TestDiscardKeepsKeyOfLiveSession(t *testing.T) {
	l := newLifecycle(t)
	key := accountKeyFile(l.dir, keyIDa)
	writeKeyFile(t, key)
	c1 := withDPoP(tcreds(1), keyIDa)
	mustSignIn(t, l.hub, c1)
	l.hub.discard(session{c: slack.New(c1)})
	if !keyExists(key) {
		t.Fatal("a key the live session uses was removed")
	}
}

// A sign-in whose save is refused leaves no key behind: its own key was made
// for it alone.
func TestFailedSignInRemovesItsOwnKey(t *testing.T) {
	dir := t.TempDir()
	c1 := withDPoP(tcreds(1), keyIDa)
	h := newAccountHub(filepath.Join(dir, "creds.json"), &fakeStore{refuse: workspaces.Key(c1)})
	key := accountKeyFile(dir, keyIDa)
	writeKeyFile(t, key)
	if _, _, err := h.signIn(stubBuild, c1, true); err == nil {
		t.Fatal("sign-in must fail when the save is refused")
	}
	if keyExists(key) {
		t.Fatal("a failed sign-in left its own DPoP key behind")
	}
}

// A sign-in refused before anything is built (bad host) also drops its key.
func TestRefusedSignInRemovesItsOwnKey(t *testing.T) {
	dir := t.TempDir()
	c1 := withDPoP(tcreds(1), keyIDa)
	c1.TeamURL = "http://evil.example/"
	h := newAccountHub(filepath.Join(dir, "creds.json"), &fakeStore{})
	key := accountKeyFile(dir, keyIDa)
	writeKeyFile(t, key)
	if _, _, err := h.signIn(stubBuild, c1, true); err == nil {
		t.Fatal("a non-slack.com host must be refused")
	}
	if keyExists(key) {
		t.Fatal("a refused sign-in left its own DPoP key behind")
	}
}

// A session superseded before it was saved: its key goes, the live one's
// stays.
func TestSupersededUnsavedSessionKeyRemoved(t *testing.T) {
	l := newLifecycle(t)
	live := withDPoP(tcreds(1), keyIDa)
	mustSignIn(t, l.hub, live)
	ghostKey := accountKeyFile(l.dir, keyIDb)
	writeKeyFile(t, ghostKey)
	superseded := session{c: slack.New(withDPoP(tcreds(2), keyIDb))}
	mustSignIn(t, l.hub, tcreds(3)) // a newer account has taken over
	l.hub.discard(superseded)
	if keyExists(ghostKey) {
		t.Fatal("a superseded session's unsaved key was left behind")
	}
}

// A superseded session whose key was already saved keeps it: the saved
// account still uses it.
func TestSupersededSavedSessionKeyKept(t *testing.T) {
	l := newLifecycle(t)
	key := accountKeyFile(l.dir, keyIDa)
	writeKeyFile(t, key)
	s1, _ := mustSignIn(t, l.hub, withDPoP(tcreds(1), keyIDa))
	mustSignIn(t, l.hub, tcreds(2)) // supersedes s1; its saved entry remains
	l.hub.discard(s1)
	if !keyExists(key) {
		t.Fatal("a superseded session's saved key was removed")
	}
	if a, ok := resolveAccount(l.ws.List(), workspaces.Key(tcreds(1))); !ok || a.Creds.DPoP == "" {
		t.Fatal("the saved account lost its key reference")
	}
}

// A session without a per-account key has nothing to drop.
func TestDiscardWithoutKeyIsNoop(t *testing.T) {
	l := newLifecycle(t)
	l.hub.discard(session{c: slack.New(tcreds(1))})
	l.hub.discard(session{})
	if _, err := os.Stat(l.dir); err != nil {
		t.Fatal("discard touched the directory")
	}
}

// Removing a key that is in use is never possible through dropKey, even when
// called with the reference directly.
func TestDropKeyRefusesInUseKey(t *testing.T) {
	l := newLifecycle(t)
	key := accountKeyFile(l.dir, keyIDb)
	writeKeyFile(t, key)
	c := withDPoP(tcreds(1), keyIDb)
	if err := l.ws.Upsert(c, "team1"); err != nil {
		t.Fatal(err)
	}
	l.hub.dropKey(c.DPoP)
	if !keyExists(key) {
		t.Fatal("dropKey removed a key a saved account uses")
	}
}
