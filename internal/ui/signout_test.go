package ui

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/taut"
	"github.com/some-du6e/clack/internal/workspaces"
)

// signOutRig is an attached session on a fake workspace, with the calls
// Taut's cleanup and the stored-credentials callback make recorded.
type signOutRig struct {
	a        *App
	steps    []string // in order: "taut", "stored"
	tautErr  error
	storeErr error
	tautCred slack.Creds
	savedDir string // the folder the offline edit was asked for
	savedErr error
}

func newSignOutRig(t *testing.T, withTaut bool) *signOutRig {
	t.Helper()
	fs, cache, a := fakeWorkspaceApp(t)
	r := &signOutRig{a: a}
	a.Attach(core.New(slack.New(fs.Creds()), store.New(cache)), cache)
	if withTaut {
		dir := t.TempDir()
		tt, err := taut.New(taut.Options{App: a.Core(), Dir: dir, CredsPath: filepath.Join(dir, "creds.json")})
		if err != nil {
			t.Fatalf("taut.New: %v", err)
		}
		a.data.taut = tt
	}
	prev := tautForget
	tautForget = func(_ *taut.Taut, c slack.Creds) error {
		r.steps = append(r.steps, "taut")
		r.tautCred = c
		return r.tautErr
	}
	t.Cleanup(func() { tautForget = prev })
	prevSaved := tautForgetSaved
	tautForgetSaved = func(dir string, _ slack.Creds) error {
		r.steps = append(r.steps, "saved")
		r.savedDir = dir
		return r.savedErr
	}
	t.Cleanup(func() { tautForgetSaved = prevSaved })
	a.opts.SignOut = func() error {
		r.steps = append(r.steps, "stored")
		return r.storeErr
	}
	return r
}

// Success: Taut's copy goes first, then the stored credentials, then the
// session is torn down and the sign-in card shows.
func TestSignOutOrderOnSuccess(t *testing.T) {
	r := newSignOutRig(t, true)
	fsCreds := r.a.Core().C.Creds
	r.a.signOut()
	if len(r.steps) != 2 || r.steps[0] != "taut" || r.steps[1] != "stored" {
		t.Fatalf("steps %v, want [taut stored]", r.steps)
	}
	if r.tautCred.Team != fsCreds.Team || r.tautCred.UserID != fsCreds.UserID {
		t.Errorf("Taut forgot %+v, the open workspace is %+v", r.tautCred, fsCreds)
	}
	if r.a.data != nil || r.a.login == nil {
		t.Errorf("signed out: session %v, card %v", r.a.data != nil, r.a.login != nil)
	}
}

// Taut's copy fails: nothing is forgotten, the session stays open, and the
// sign-in card isn't shown.
func TestSignOutTautFailureKeepsSession(t *testing.T) {
	r := newSignOutRig(t, true)
	r.tautErr = errors.New("disk full")
	r.a.signOut()
	if len(r.steps) != 1 || r.steps[0] != "taut" {
		t.Errorf("steps %v, want only the Taut step", r.steps)
	}
	if r.a.data == nil || r.a.login != nil {
		t.Errorf("after a Taut failure: session %v, card %v; want the session kept", r.a.data != nil, r.a.login != nil)
	}
}

// The stored credentials can't be forgotten: the session stays open. A later
// retry works.
func TestSignOutStoreFailureKeepsSession(t *testing.T) {
	r := newSignOutRig(t, true)
	r.storeErr = errors.New("locked")
	r.a.signOut()
	if r.a.data == nil || r.a.login != nil {
		t.Fatalf("after a store failure: session %v, card %v; want the session kept", r.a.data != nil, r.a.login != nil)
	}
	r.storeErr = nil
	r.a.signOut()
	if r.a.data != nil || r.a.login == nil {
		t.Errorf("retry: session %v, card %v; want signed out", r.a.data != nil, r.a.login != nil)
	}
}

// Taut isn't running (it failed to start): sign-out still forgets the
// stored credentials and tears down, and Taut's step is skipped.
func TestSignOutWithoutTaut(t *testing.T) {
	r := newSignOutRig(t, false)
	r.a.signOut()
	if len(r.steps) != 2 || r.steps[0] != "saved" || r.steps[1] != "stored" {
		t.Errorf("steps %v, want [saved stored]", r.steps)
	}
	if r.savedDir != "" {
		t.Errorf("offline folder %q, want \"\" (Taut's default)", r.savedDir)
	}
	if r.a.data != nil {
		t.Error("session still open after sign-out")
	}
}

// A running runtime does the Taut step itself: the offline edit isn't used.
func TestSignOutRuntimeActiveUsesRuntime(t *testing.T) {
	r := newSignOutRig(t, true)
	r.a.signOut()
	if len(r.steps) != 2 || r.steps[0] != "taut" || r.steps[1] != "stored" {
		t.Errorf("steps %v, want [taut stored]: no offline edit while a runtime is up", r.steps)
	}
}

// No runtime, nothing starting or closing: the saved copy is edited offline,
// in the inert folder's taut dir (the normal app: Taut's default, "").
func TestSignOutRuntimeAbsentEditsOffline(t *testing.T) {
	r := newSignOutRig(t, false)
	dir := t.TempDir()
	r.a.inert, r.a.opts.ConfigDir = true, dir
	r.a.signOut()
	if len(r.steps) != 2 || r.steps[0] != "saved" || r.steps[1] != "stored" {
		t.Fatalf("steps %v, want [saved stored]", r.steps)
	}
	if want := filepath.Join(dir, "taut"); r.savedDir != want {
		t.Errorf("offline folder %q, want %q", r.savedDir, want)
	}
	if r.a.data != nil {
		t.Error("session still open after sign-out")
	}
}

// Taut still starting (its runtime may be built and write back): no offline
// edit, no stored-credentials step, and the session stays.
func TestSignOutRefusesWhileTautStarts(t *testing.T) {
	r := newSignOutRig(t, false)
	r.a.data.tautStarting = true
	r.a.signOut()
	if len(r.steps) != 0 {
		t.Errorf("steps %v, want none while Taut starts", r.steps)
	}
	if r.a.data == nil || r.a.login != nil {
		t.Errorf("session %v, card %v; want the session kept", r.a.data != nil, r.a.login != nil)
	}
}

// A detached runtime still closing (counted until closeTaut returns): same
// refusal.
func TestSignOutRefusesWhileTautCloses(t *testing.T) {
	r := newSignOutRig(t, false)
	tautClosing.Add(1)
	defer tautClosing.Add(-1)
	r.a.signOut()
	if len(r.steps) != 0 {
		t.Errorf("steps %v, want none while a runtime closes", r.steps)
	}
	if r.a.data == nil {
		t.Error("session torn down while a runtime was closing")
	}
}

// The offline edit fails: nothing is forgotten, the session stays.
func TestSignOutOfflineFailureKeepsSession(t *testing.T) {
	r := newSignOutRig(t, false)
	r.savedErr = errors.New("taut: secrets.json is unreadable")
	r.a.signOut()
	if len(r.steps) != 1 || r.steps[0] != "saved" {
		t.Errorf("steps %v, want only the offline step", r.steps)
	}
	if r.a.data == nil || r.a.login != nil {
		t.Errorf("session %v, card %v; want the session kept", r.a.data != nil, r.a.login != nil)
	}
}

// The real offline edit on disk, no runtime: this workspace's saved account
// goes, the other workspace's entry and the other secrets stay byte for byte.
func TestSignOutOfflineRemovesOnlyThisWorkspace(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	dir := t.TempDir()
	a.inert, a.opts.ConfigDir = true, dir
	sdir := filepath.Join(dir, "taut")
	if err := os.MkdirAll(sdir, 0o700); err != nil {
		t.Fatal(err)
	}
	creds := fs.Creds()
	key := workspaces.Key(creds)
	accounts := map[string]any{
		key:     map[string]any{"userId": creds.UserID, "teamId": creds.Team, "xoxd": "xoxd-secret", "clackCreds": creds},
		"T9/U9": map[string]any{"userId": "U9", "teamId": "T9", "xoxd": "xoxd-keep", "clackCreds": slack.Creds{Team: "T9", UserID: "U9", Token: "keep"}},
	}
	raw, _ := json.Marshal(accounts)
	secrets := map[string]string{"accounts": string(raw), "other": "untouched"}
	b, _ := json.Marshal(secrets)
	path := filepath.Join(sdir, "secrets.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	a.Attach(core.New(slack.New(creds), store.New(cache)), cache)
	a.signOut()
	if a.data != nil {
		t.Fatal("session still open after sign-out")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got), "xoxd-secret") {
		t.Error("this workspace's saved secret is still on disk")
	}
	var after map[string]string
	if err := json.Unmarshal(got, &after); err != nil {
		t.Fatal(err)
	}
	if after["other"] != "untouched" {
		t.Errorf("other secret changed: %q", after["other"])
	}
	var accs map[string]json.RawMessage
	if err := json.Unmarshal([]byte(after["accounts"]), &accs); err != nil {
		t.Fatal(err)
	}
	if _, ok := accs[key]; ok {
		t.Errorf("this workspace's entry %q is still saved", key)
	}
	if _, ok := accs["T9/U9"]; !ok || !strings.Contains(after["accounts"], "xoxd-keep") {
		t.Error("the other workspace's entry was lost")
	}
}

// Both failure paths say the sign-out didn't finish, in the plain words the
// UI uses; neither claims the user is still signed in or signed out.
func TestSignOutFailureText(t *testing.T) {
	const want = "Couldn't finish signing out. Try again."
	r := newSignOutRig(t, true)
	r.tautErr = errors.New("disk full")
	r.a.signOut()
	if r.a.toast.text != want {
		t.Errorf("Taut failure toast %q, want %q", r.a.toast.text, want)
	}
	r = newSignOutRig(t, true)
	r.storeErr = errors.New("locked")
	r.a.signOut()
	if r.a.toast.text != want {
		t.Errorf("stored-credentials failure toast %q, want %q", r.a.toast.text, want)
	}
	if strings.Contains(r.a.toast.text, "signed in") {
		t.Error("the failure text claims a signed-in state")
	}
}
