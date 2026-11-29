package taut

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/workspaces"
)

// DefaultDir is the Taut directory taut.New uses when Options.Dir is "".
func DefaultDir() string { return filepath.Join(clackHome(), "taut") }

// ForgetSavedAccount removes the saved Taut copy of the workspace creds belong
// to, straight from secrets.json in dir, with no Taut runtime. dir is the Dir
// the Taut instance uses ("" means DefaultDir). Only the "accounts" entry is
// rewritten; other secrets stay byte for byte. A file that can't be parsed is
// left alone, and no match means no write.
//
// Call it only when no open Taut instance has dir. An open one keeps the
// secrets in memory and flushes them back, which would restore the copy. With
// an open instance use (*Taut).ForgetWorkspace.
func ForgetSavedAccount(dir string, creds slack.Creds) error {
	if dir == "" {
		dir = DefaultDir()
	}
	path := newDataStore(dir).secretsPath()
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("taut: read secrets: %w", err)
	}
	secrets := map[string]string{}
	if err := json.Unmarshal(b, &secrets); err != nil {
		return errors.New("taut: secrets.json is unreadable; saved accounts left as they are")
	}
	raw := secrets[accountsSecret]
	if raw == "" {
		return nil
	}
	m := map[string]storedAccount{}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return errors.New("taut: saved accounts are unreadable; left as they are")
	}
	if !forgetMatching(m, creds) {
		return nil
	}
	out, err := json.Marshal(m)
	if err != nil {
		return err
	}
	secrets[accountsSecret] = string(out)
	nb, err := json.MarshalIndent(secrets, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, nb, 0o600)
}

// forgetMatching deletes from m every account that belongs to creds and reports
// whether it deleted any.
func forgetMatching(m map[string]storedAccount, creds slack.Creds) bool {
	changed := false
	for k, a := range m {
		if matchesWorkspace(a, creds) {
			delete(m, k)
			changed = true
		}
	}
	return changed
}

// matchesWorkspace reports whether a saved account is the workspace creds
// name: the same exact token, or the same workspaces.Key. The key match needs
// a team and a user, so empty creds never match a saved account.
func matchesWorkspace(a storedAccount, creds slack.Creds) bool {
	if creds.Token != "" && a.Creds.Token == creds.Token {
		return true
	}
	if creds.Team == "" || creds.UserID == "" {
		return false
	}
	return accountKey(a) == workspaces.Key(creds)
}
