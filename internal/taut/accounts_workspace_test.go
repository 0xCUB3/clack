package taut

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/workspaces"
)

func newAccountsTaut(t *testing.T) *Taut {
	t.Helper()
	return &Taut{data: newDataStore(t.TempDir())}
}

func wsAccount(userID, team string, token string) storedAccount {
	return storedAccount{
		UserID:    userID,
		TeamID:    team,
		UpdatedAt: 1,
		Creds:     slack.Creds{Token: token, Cookie: "xoxd-" + team, Team: team, UserID: userID},
	}
}

// The same Slack user ID in two workspaces is two accounts.
func TestAccountsSameUserTwoWorkspacesBothKept(t *testing.T) {
	tt := newAccountsTaut(t)
	m := map[string]storedAccount{}
	for _, a := range []storedAccount{wsAccount("U1", "T1", "xoxc-a"), wsAccount("U1", "T2", "xoxc-b")} {
		m[accountKey(a)] = a
	}
	if err := tt.saveAccounts(m); err != nil {
		t.Fatal(err)
	}
	got, err := tt.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("saved %d accounts, want 2: %v", len(got), got)
	}
	for _, k := range []string{"T1/U1", "T2/U1"} {
		if _, ok := got[k]; !ok {
			t.Errorf("missing key %s in %v", k, got)
		}
	}
	if got["T1/U1"].Creds.Token != "xoxc-a" || got["T2/U1"].Creds.Token != "xoxc-b" {
		t.Errorf("tokens crossed between workspaces: %v", got)
	}
}

// Secrets written before workspace keys (keyed by user ID) load under the
// new keys, and the migrated secret is written back.
func TestAccountsLegacyUserKeysMigrate(t *testing.T) {
	tt := newAccountsTaut(t)
	legacy := map[string]storedAccount{
		"U1": wsAccount("U1", "T1", "xoxc-a"),
		"U2": wsAccount("U2", "T9", "xoxc-c"),
	}
	b, _ := json.Marshal(legacy)
	tt.data.writeSecret(accountsSecret, string(b))

	got, err := tt.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["T1/U1"]; !ok || len(got) != 2 {
		t.Fatalf("migrated keys: %v", got)
	}
	raw, _ := tt.data.readSecret(accountsSecret)
	var disk map[string]storedAccount
	if err := json.Unmarshal([]byte(raw), &disk); err != nil {
		t.Fatal(err)
	}
	if _, ok := disk["U1"]; ok {
		t.Errorf("legacy key still on disk: %s", raw)
	}
	if _, ok := disk["T1/U1"]; !ok {
		t.Errorf("migrated key not on disk: %s", raw)
	}
}

func TestResolveAccount(t *testing.T) {
	m := map[string]storedAccount{
		"T1/U1": wsAccount("U1", "T1", "a"),
		"T2/U1": wsAccount("U1", "T2", "b"),
		"T3/U3": wsAccount("U3", "T3", "c"),
	}
	if k, err := resolveAccount(m, "T2/U1"); err != nil || k != "T2/U1" {
		t.Errorf("key: %q %v", k, err)
	}
	if k, err := resolveAccount(m, "U3"); err != nil || k != "T3/U3" {
		t.Errorf("unique user id: %q %v", k, err)
	}
	if _, err := resolveAccount(m, "U1"); err == nil {
		t.Error("ambiguous user id resolved; want an error asking for the key")
	}
	if k, err := resolveAccount(m, "U9"); err != nil || k != "" {
		t.Errorf("missing: %q %v", k, err)
	}
}

func TestForgetRemovesOnlyTheNamedWorkspace(t *testing.T) {
	tt := newAccountsTaut(t)
	m := map[string]storedAccount{"T1/U1": wsAccount("U1", "T1", "a"), "T2/U1": wsAccount("U1", "T2", "b")}
	if err := tt.saveAccounts(m); err != nil {
		t.Fatal(err)
	}
	if _, err := tt.accounts(context.Background(), "forget", "T1/U1"); err != nil {
		t.Fatal(err)
	}
	got, _ := tt.loadAccounts()
	if _, ok := got["T1/U1"]; ok || len(got) != 1 {
		t.Errorf("after forget: %v", got)
	}
	if _, ok := got["T2/U1"]; !ok {
		t.Errorf("other workspace's account was dropped: %v", got)
	}
}

// list goes to the plugin: it carries the account's key and Taut's shape,
// and never Clack's creds.
func TestAccountsListHidesClackCreds(t *testing.T) {
	tt := newAccountsTaut(t)
	a := wsAccount("U1", "T1", "xoxc-secret-token")
	a.Creds.Cookies = "lc=secret-lc; uc=secret-uc"
	a.Creds.Session = slack.SessionDesktop
	if err := tt.saveAccounts(map[string]storedAccount{accountKey(a): a}); err != nil {
		t.Fatal(err)
	}
	out, err := tt.accounts(context.Background(), "list", "")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	s := string(b)
	for _, leak := range []string{"clackCreds", "secret-lc", "secret-uc", "desktop"} {
		if strings.Contains(s, leak) {
			t.Errorf("list leaks %q: %s", leak, s)
		}
	}
	if !strings.Contains(s, `"key":"T1/U1"`) || !strings.Contains(s, `"userId":"U1"`) {
		t.Errorf("list lacks key or userId: %s", s)
	}
}

// A desktop session can't be checked from here, so "unknown" must not stop
// a switch to it. A pasted session still needs a reachable check.
func TestSwitchableDesktopUnknownNotRejected(t *testing.T) {
	desk := storedAccount{Creds: slack.Creds{Token: "x", Cookie: "y", Session: slack.SessionDesktop}}
	pasted := storedAccount{Creds: slack.Creds{Token: "x", Cookie: "y"}}
	if err := switchable("unknown", desk); err != nil {
		t.Errorf("desktop unknown rejected: %v", err)
	}
	if err := switchable("unknown", pasted); err == nil {
		t.Error("pasted unknown accepted; want rejection")
	}
	if err := switchable("invalid", desk); err == nil {
		t.Error("desktop invalid accepted")
	}
	if err := switchable("valid", pasted); err != nil {
		t.Errorf("valid rejected: %v", err)
	}
}

// checkAuth makes no request for a desktop session (its cookies rotate and
// only its own Client follows them) and reports it unknown.
func TestCheckAuthDesktopIsUnknownWithoutRequest(t *testing.T) {
	called := false
	tt := &Taut{opts: Options{Fetch: func(ctx context.Context, req *http.Request) (*http.Response, error) {
		called = true
		return nil, context.Canceled
	}}}
	a := storedAccount{Creds: slack.Creds{Token: "xoxc-1", Cookie: "xoxd-1", TeamURL: "https://hackclub.slack.com/", Session: slack.SessionDesktop}}
	if s := tt.checkAuth(context.Background(), a); s != "unknown" {
		t.Errorf("checkAuth(desktop) = %s, want unknown", s)
	}
	if called {
		t.Error("checkAuth sent a request for a desktop session")
	}
}

// switchRig is a Taut whose app is signed in as someone else (the current
// session), with the switch hook recorded and Slack's auth.test answering ok.
type switchRig struct {
	tt       *Taut
	switched []slack.Creds
	fetches  int
	credsDir string
}

func newSwitchRig(t *testing.T) *switchRig {
	t.Helper()
	r := &switchRig{credsDir: t.TempDir()}
	app := core.New(slack.New(slack.Creds{Token: "xoxc-cur", Cookie: "xoxd-cur", Team: "TCUR", UserID: "UCUR", TeamURL: "https://cur.slack.com/"}), store.New(""))
	t.Cleanup(app.Shutdown)
	r.tt = &Taut{app: app, data: newDataStore(t.TempDir()), opts: Options{
		CredsPath: filepath.Join(r.credsDir, "creds.json"),
		Fetch: func(ctx context.Context, req *http.Request) (*http.Response, error) {
			r.fetches++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Request: req}, nil
		},
		UI: UIHooks{SwitchAccount: func(c slack.Creds) { r.switched = append(r.switched, c) }},
	}}
	return r
}

func (r *switchRig) save(t *testing.T, accts ...storedAccount) {
	t.Helper()
	m := map[string]storedAccount{}
	for _, a := range accts {
		m[accountKey(a)] = a
	}
	if err := r.tt.saveAccounts(m); err != nil {
		t.Fatal(err)
	}
}

// Regression: switchTo used to write creds.json itself and then call the
// app's SwitchAccount, which writes it again. Only SwitchAccount commits now.
func TestSwitchToCommitsOnlyThroughSwitchAccount(t *testing.T) {
	r := newSwitchRig(t)
	a := wsAccount("U1", "T1", "xoxc-a")
	a.Creds.TeamURL = "https://t1.slack.com/"
	r.save(t, a)
	if _, err := r.tt.accounts(context.Background(), "switchTo", "T1/U1"); err != nil {
		t.Fatal(err)
	}
	if len(r.switched) != 1 || r.switched[0].Token != "xoxc-a" {
		t.Fatalf("SwitchAccount calls = %v, want exactly one with the target creds", r.switched)
	}
	if _, err := os.Stat(filepath.Join(r.credsDir, "creds.json")); !os.IsNotExist(err) {
		t.Errorf("switchTo wrote creds.json itself (stat err %v)", err)
	}
}

// A non-Slack host is refused before the app is asked to switch.
func TestSwitchToRefusesNonSlackHostBeforeSwitching(t *testing.T) {
	r := newSwitchRig(t)
	a := wsAccount("U1", "T1", "xoxc-a")
	a.Creds.TeamURL = "https://evil.example/"
	r.save(t, a)
	if _, err := r.tt.accounts(context.Background(), "switchTo", "T1/U1"); err == nil {
		t.Fatal("switched to a non-Slack account")
	}
	if len(r.switched) != 0 {
		t.Errorf("SwitchAccount called for a refused account: %v", r.switched)
	}
}

// Regression: a desktop session can't be auth-checked, so switchTo must not
// reject it. It switches with no auth request.
func TestSwitchToDesktopSessionNotRejected(t *testing.T) {
	r := newSwitchRig(t)
	a := wsAccount("U1", "T1", "xoxc-a")
	a.Creds.TeamURL = "https://t1.slack.com/"
	a.Creds.Session = slack.SessionDesktop
	r.save(t, a)
	if _, err := r.tt.accounts(context.Background(), "switchTo", "T1/U1"); err != nil {
		t.Fatalf("desktop switch rejected: %v", err)
	}
	if len(r.switched) != 1 {
		t.Fatalf("SwitchAccount calls = %d, want 1", len(r.switched))
	}
	if r.fetches != 0 {
		t.Errorf("desktop switch sent %d auth request(s), want none", r.fetches)
	}
}

// A bare user ID shared by two workspaces is refused; the key picks one.
func TestSwitchToAmbiguousUserIDNeedsKey(t *testing.T) {
	r := newSwitchRig(t)
	a := wsAccount("U1", "T1", "xoxc-a")
	b := wsAccount("U1", "T2", "xoxc-b")
	a.Creds.TeamURL, b.Creds.TeamURL = "https://t1.slack.com/", "https://t2.slack.com/"
	r.save(t, a, b)
	if _, err := r.tt.accounts(context.Background(), "switchTo", "U1"); err == nil {
		t.Fatal("ambiguous user ID switched")
	}
	if len(r.switched) != 0 {
		t.Fatalf("SwitchAccount called on ambiguous ID: %v", r.switched)
	}
	if _, err := r.tt.accounts(context.Background(), "switchTo", "T2/U1"); err != nil {
		t.Fatal(err)
	}
	if len(r.switched) != 1 || r.switched[0].Token != "xoxc-b" {
		t.Errorf("key switched to %v, want T2's token", r.switched)
	}
}

func gridAccount(user, team, ent, token string, updated int64) storedAccount {
	return storedAccount{UserID: user, TeamID: ent, UpdatedAt: updated, Creds: slack.Creds{
		Token: token, Cookie: "xoxd-" + token, Team: team, UserID: user, EnterpriseID: ent}}
}

// The key is exactly the workspace store's identity, Grid included.
func TestAccountKeyIsWorkspacesKey(t *testing.T) {
	g := gridAccount("U1", "T1", "E1", "tok-g", 1)
	p := wsAccount("U1", "T1", "tok-p")
	if got, want := accountKey(g), workspaces.Key(g.Creds); got != want || got != "E1/T1/U1" {
		t.Errorf("grid key = %q, workspaces.Key = %q", got, want)
	}
	if got := accountKey(p); got != "T1/U1" {
		t.Errorf("plain key = %q, want T1/U1", got)
	}
}

// Entries saved under TEAM/USER (no enterprise) rekey to the Grid key.
func TestLegacyTeamKeyRekeysToEnterpriseKey(t *testing.T) {
	tt := newAccountsTaut(t)
	b, _ := json.Marshal(map[string]storedAccount{"T1/U1": gridAccount("U1", "T1", "E1", "tok-g", 1)})
	tt.data.writeSecret(accountsSecret, string(b))
	got, err := tt.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["E1/T1/U1"]; !ok || len(got) != 1 {
		t.Fatalf("rekeyed = %v", got)
	}
	raw, _ := tt.data.readSecret(accountsSecret)
	if strings.Contains(raw, `"T1/U1"`) {
		t.Errorf("old key still on disk: %s", raw)
	}
}

// Entries missing a team or user ID are kept, never dropped, and survive reloads.
func TestMissingIDsAreKeptNotDropped(t *testing.T) {
	tt := newAccountsTaut(t)
	stored := map[string]storedAccount{
		"orphan": {Creds: slack.Creds{Token: "xoxc-orphan", Cookie: "xoxd-orphan"}},
		"noteam": {UserID: "U5", Creds: slack.Creds{Token: "xoxc-noteam", Cookie: "xoxd-noteam", UserID: "U5"}},
	}
	b, _ := json.Marshal(stored)
	tt.data.writeSecret(accountsSecret, string(b))

	first, err := tt.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 {
		t.Fatalf("kept %d of 2 entries missing IDs: %v", len(first), first)
	}
	raw, _ := tt.data.readSecret(accountsSecret)
	for _, tok := range []string{"xoxc-orphan", "xoxc-noteam"} {
		if !strings.Contains(raw, tok) {
			t.Errorf("credential %s was dropped from the secret", tok)
		}
	}
	second, err := tt.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	for k := range first {
		if _, ok := second[k]; !ok || !strings.HasPrefix(k, "unkeyed/") {
			t.Errorf("key %q not stable across reload: %v", k, second)
		}
	}
}

// Two different credentials that claim one identity: both are kept, newest
// under the identity key.
func TestSameIdentityDifferentCredsKeepsBoth(t *testing.T) {
	tt := newAccountsTaut(t)
	old := wsAccount("U1", "T1", "tok-old")
	old.UpdatedAt = 1
	nu := wsAccount("U1", "T1", "tok-new")
	nu.UpdatedAt = 2
	b, _ := json.Marshal(map[string]storedAccount{"a": old, "b": nu})
	tt.data.writeSecret(accountsSecret, string(b))
	got, err := tt.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("kept %d, want 2: %v", len(got), got)
	}
	if got["T1/U1"].Creds.Token != "tok-new" {
		t.Errorf("identity key holds %q, want the newer tok-new", got["T1/U1"].Creds.Token)
	}
	raw, _ := tt.data.readSecret(accountsSecret)
	if !strings.Contains(raw, "tok-old") {
		t.Error("older credential dropped")
	}
}

// Identical copies (same token and cookie) merge: nothing is lost.
func TestIdenticalCopiesMerge(t *testing.T) {
	tt := newAccountsTaut(t)
	a := wsAccount("U1", "T1", "tok-same")
	b := wsAccount("U1", "T1", "tok-same")
	b.UpdatedAt = 9
	raw, _ := json.Marshal(map[string]storedAccount{"x": a, "y": b})
	tt.data.writeSecret(accountsSecret, string(raw))
	got, err := tt.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["T1/U1"].UpdatedAt != 9 {
		t.Errorf("merge gave %v", got)
	}
}

// Sign-out cleanup removes the workspace's canonical copy and any copy under
// another key with the same token, and leaves other workspaces alone.
func TestForgetWorkspaceRemovesCanonicalAndTokenCopies(t *testing.T) {
	tt := newAccountsTaut(t)
	stray := storedAccount{UpdatedAt: 1, Creds: slack.Creds{Token: "tok-a", Cookie: "xoxd-a"}}
	m := map[string]storedAccount{
		"T1/U1": wsAccount("U1", "T1", "tok-a"),
		"stray": stray,
		"T2/U1": wsAccount("U1", "T2", "tok-b"),
	}
	if err := tt.saveAccounts(m); err != nil {
		t.Fatal(err)
	}
	if err := tt.ForgetWorkspace(slack.Creds{Team: "T1", UserID: "U1", Token: "tok-a"}); err != nil {
		t.Fatal(err)
	}
	got, _ := tt.loadAccounts()
	if len(got) != 1 {
		t.Fatalf("after sign-out: %v", got)
	}
	if _, ok := got["T2/U1"]; !ok {
		t.Errorf("other workspace dropped: %v", got)
	}
}

// A Grid sign-out doesn't touch the plain workspace with the same team and user.
func TestForgetWorkspaceKeepsNonGridSameTeamUser(t *testing.T) {
	tt := newAccountsTaut(t)
	m := map[string]storedAccount{
		"E1/T1/U1": gridAccount("U1", "T1", "E1", "tok-g", 1),
		"T1/U1":    wsAccount("U1", "T1", "tok-p"),
	}
	if err := tt.saveAccounts(m); err != nil {
		t.Fatal(err)
	}
	if err := tt.ForgetWorkspace(slack.Creds{Team: "T1", UserID: "U1", EnterpriseID: "E1", Token: "tok-g"}); err != nil {
		t.Fatal(err)
	}
	got, _ := tt.loadAccounts()
	if _, ok := got["T1/U1"]; !ok || len(got) != 1 {
		t.Errorf("after grid sign-out: %v", got)
	}
}

// Signing out a workspace that was never saved is a no-op, not an error.
func TestForgetWorkspaceAbsentIsNoop(t *testing.T) {
	tt := newAccountsTaut(t)
	if err := tt.ForgetWorkspace(slack.Creds{Team: "T9", UserID: "U9", Token: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := tt.data.readSecret(accountsSecret); ok {
		t.Error("a no-op sign-out wrote the secret")
	}
}
