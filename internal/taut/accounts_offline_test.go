package taut

import (
	"encoding/json"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"testing"

	"github.com/some-du6e/clack/internal/slack"
)

// writeSecretsFile writes a secrets.json with the given accounts map and one
// unrelated secret, and returns its path.
func writeSecretsFile(t *testing.T, dir string, accts map[string]storedAccount) string {
	t.Helper()
	acctJSON, err := json.Marshal(accts)
	if err != nil {
		t.Fatal(err)
	}
	secrets := map[string]string{accountsSecret: string(acctJSON), "opt:other": "keep-me"}
	b, _ := json.MarshalIndent(secrets, "", "  ")
	path := filepath.Join(dir, "secrets.json")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// readAccountsFile loads the accounts entry through the same reader Taut uses.
func readAccountsFile(t *testing.T, dir string) (map[string]storedAccount, map[string]string) {
	t.Helper()
	tt := &Taut{data: newDataStore(dir)}
	got, err := tt.loadAccounts()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := tt.data.readSecret("opt:other")
	return got, map[string]string{"opt:other": raw}
}

func TestForgetSavedAccountRemovesOnlyTheWorkspace(t *testing.T) {
	dir := t.TempDir()
	writeSecretsFile(t, dir, map[string]storedAccount{
		"T1/U1": wsAccount("U1", "T1", "tok-a"),
		"stray": {UpdatedAt: 1, Creds: slack.Creds{Token: "tok-a", Cookie: "xoxd-a"}},
		"T2/U1": wsAccount("U1", "T2", "tok-b"),
	})
	err := ForgetSavedAccount(dir, slack.Creds{Team: "T1", UserID: "U1", Token: "tok-a"})
	if err != nil {
		t.Fatal(err)
	}
	got, other := readAccountsFile(t, dir)
	if len(got) != 1 || got["T2/U1"].Creds.Token != "tok-b" {
		t.Fatalf("after offline sign-out: %v", got)
	}
	if other["opt:other"] != "keep-me" {
		t.Errorf("unrelated secret changed: %q", other["opt:other"])
	}
	fi, err := os.Stat(filepath.Join(dir, "secrets.json"))
	if err != nil {
		t.Fatal(err)
	}
	if goruntime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("secrets.json mode %v, want 0600", fi.Mode().Perm())
	}
}

// A Grid sign-out leaves the plain workspace with the same team and user.
func TestForgetSavedAccountGridLeavesPlainWorkspace(t *testing.T) {
	dir := t.TempDir()
	writeSecretsFile(t, dir, map[string]storedAccount{
		"E1/T1/U1": gridAccount("U1", "T1", "E1", "tok-g", 1),
		"T1/U1":    wsAccount("U1", "T1", "tok-p"),
	})
	if err := ForgetSavedAccount(dir, slack.Creds{Team: "T1", UserID: "U1", EnterpriseID: "E1", Token: "tok-g"}); err != nil {
		t.Fatal(err)
	}
	got, _ := readAccountsFile(t, dir)
	if _, ok := got["T1/U1"]; !ok || len(got) != 1 {
		t.Fatalf("after grid sign-out: %v", got)
	}
}

// A copy saved under the old TEAM/USER key still matches its Grid workspace.
func TestForgetSavedAccountMatchesLegacyKey(t *testing.T) {
	dir := t.TempDir()
	writeSecretsFile(t, dir, map[string]storedAccount{"T1/U1": gridAccount("U1", "T1", "E1", "tok-g", 1)})
	if err := ForgetSavedAccount(dir, slack.Creds{Team: "T1", UserID: "U1", EnterpriseID: "E1", Token: "other"}); err != nil {
		t.Fatal(err)
	}
	got, _ := readAccountsFile(t, dir)
	if len(got) != 0 {
		t.Fatalf("legacy-keyed copy survived: %v", got)
	}
}

// A workspace that isn't saved leaves the file byte for byte as it was.
func TestForgetSavedAccountNoMatchDoesNotWrite(t *testing.T) {
	dir := t.TempDir()
	path := writeSecretsFile(t, dir, map[string]storedAccount{"T1/U1": wsAccount("U1", "T1", "tok-a")})
	before, _ := os.ReadFile(path)
	if err := ForgetSavedAccount(dir, slack.Creds{Team: "T9", UserID: "U9", Token: "nope"}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Error("file rewritten although nothing matched")
	}
}

// Missing files are a no-op: no file is created.
func TestForgetSavedAccountMissingFileIsNoop(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "taut")
	if err := ForgetSavedAccount(dir, slack.Creds{Team: "T1", UserID: "U1", Token: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "secrets.json")); !os.IsNotExist(err) {
		t.Errorf("created secrets.json: %v", err)
	}
}

// Empty creds match nothing, even an entry with empty IDs. Without this, a
// bad sign-out could take every unkeyed copy with it.
func TestForgetSavedAccountEmptyCredsMatchNothing(t *testing.T) {
	dir := t.TempDir()
	path := writeSecretsFile(t, dir, map[string]storedAccount{
		"orphan": {Creds: slack.Creds{Token: "xoxc-orphan", Cookie: "xoxd-orphan"}},
		"T1/U1":  wsAccount("U1", "T1", "tok-a"),
	})
	before, _ := os.ReadFile(path)
	if err := ForgetSavedAccount(dir, slack.Creds{}); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Error("empty creds changed the saved accounts")
	}
}

// A corrupt secrets file is refused, not overwritten.
func TestForgetSavedAccountRefusesCorruptSecrets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secrets.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ForgetSavedAccount(dir, slack.Creds{Team: "T1", UserID: "U1", Token: "a"}); err == nil {
		t.Fatal("corrupt secrets accepted")
	}
	if b, _ := os.ReadFile(path); string(b) != "{not json" {
		t.Errorf("corrupt secrets overwritten: %q", b)
	}
}

// Unreadable saved accounts are refused and the file is left as it was.
func TestForgetSavedAccountRefusesCorruptAccounts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secrets.json")
	raw, _ := json.Marshal(map[string]string{accountsSecret: "{broken"})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ForgetSavedAccount(dir, slack.Creds{Team: "T1", UserID: "U1", Token: "a"}); err == nil {
		t.Fatal("corrupt accounts accepted")
	}
	if b, _ := os.ReadFile(path); string(b) != string(raw) {
		t.Errorf("corrupt accounts overwritten: %s", b)
	}
}

// The offline path and the open-instance path agree on what to remove.
func TestForgetSavedAccountAgreesWithForgetWorkspace(t *testing.T) {
	accts := map[string]storedAccount{
		"T1/U1":    wsAccount("U1", "T1", "tok-a"),
		"unkeyed1": {UpdatedAt: 1, Creds: slack.Creds{Token: "tok-a", Cookie: "xoxd-a"}},
		"T2/U1":    wsAccount("U1", "T2", "tok-b"),
	}
	creds := slack.Creds{Team: "T1", UserID: "U1", Token: "tok-a"}

	offDir := t.TempDir()
	writeSecretsFile(t, offDir, accts)
	if err := ForgetSavedAccount(offDir, creds); err != nil {
		t.Fatal(err)
	}
	offline, _ := readAccountsFile(t, offDir)

	onDir := t.TempDir()
	tt := &Taut{data: newDataStore(onDir)}
	if err := tt.saveAccounts(accts); err != nil {
		t.Fatal(err)
	}
	if err := tt.ForgetWorkspace(creds); err != nil {
		t.Fatal(err)
	}
	open, _ := tt.loadAccounts()

	if len(offline) != len(open) {
		t.Fatalf("offline kept %v, open kept %v", keysOf(offline), keysOf(open))
	}
	for k := range open {
		if _, ok := offline[k]; !ok {
			t.Errorf("open kept %q, offline removed it", k)
		}
	}
	if strings.Contains(strings.Join(keysOf(offline), " "), "tok-a") {
		t.Error("key leaks a token")
	}
}

func keysOf(m map[string]storedAccount) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
