// Package workspaces persists the Slack workspaces Clack is signed into.
//
// The whole set lives in one JSON file that holds session secrets, so it is
// written owner-only (see slack.WriteSecretFile). Every write is a
// read-modify-write under an exclusive lock, so concurrent Stores, in this
// process or another, never lose each other's changes. Reads see either the
// old or the new file, never a partial one, because writes rename into place.
//
// Nothing in this package logs. Errors name files, fields, and IDs, never
// token or cookie values.
package workspaces

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/some-du6e/clack/internal/slack"
)

// Account is one signed-in workspace. ID is Key(Creds).
type Account struct {
	ID    string
	Name  string
	Creds slack.Creds
}

// Store is a persistent, concurrency-safe set of Accounts keyed by ID.
type Store struct {
	path     string
	mu       sync.Mutex
	accounts []Account // sorted by ID; last known contents of the file
}

const (
	// formatVersion is the only file layout this build reads or writes.
	// Any other version is rejected rather than guessed at.
	formatVersion = 1
	maxNameRunes  = 200
)

var (
	teamRE       = regexp.MustCompile(`^T[A-Z0-9]{1,31}$`)
	enterpriseRE = regexp.MustCompile(`^E[A-Z0-9]{1,31}$`)
	userRE       = regexp.MustCompile(`^[UW][A-Z0-9]{1,31}$`)

	errNotFound = errors.New("workspaces: no account with that id")
)

// fileFormat is the on-disk layout, version 1.
type fileFormat struct {
	Version  int           `json:"version"`
	Accounts []fileAccount `json:"accounts"`
}

type fileAccount struct {
	ID    string      `json:"id"`
	Name  string      `json:"name"`
	Creds slack.Creds `json:"creds"`
}

// Open loads the store at path. A missing file is an empty store; it is
// created on the first Upsert. An existing file is tightened to owner-only.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("workspaces: empty path")
	}
	accs, err := load(path)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err == nil {
		_ = slack.RestrictFile(path) // best effort, e.g. FAT volumes have no ACLs
	}
	return &Store{path: path, accounts: accs}, nil
}

// List returns the accounts sorted by ID. The result is a copy. It rereads
// the file, so changes made through other Stores on the same path show up.
func (s *Store) List() []Account {
	s.mu.Lock()
	defer s.mu.Unlock()
	if accs, err := load(s.path); err == nil {
		s.accounts = accs
	}
	return append([]Account(nil), s.accounts...)
}

// Upsert adds the workspace identified by creds, or replaces its credentials
// and name if an account with the same Key already exists.
func (s *Store) Upsert(creds slack.Creds, name string) error {
	if err := validateCreds(creds); err != nil {
		return err
	}
	n, err := cleanName(name)
	if err != nil {
		return err
	}
	id := Key(creds)
	return s.mutate(func(cur []Account) ([]Account, error) {
		next := make([]Account, 0, len(cur)+1)
		replaced := false
		for _, a := range cur {
			if a.ID == id {
				a = Account{ID: id, Name: n, Creds: creds}
				replaced = true
			}
			next = append(next, a)
		}
		if !replaced {
			next = append(next, Account{ID: id, Name: n, Creds: creds})
		}
		return sortAccounts(next), nil
	})
}

// Remove deletes the account with the given ID. A malformed ID is rejected
// without touching the file.
func (s *Store) Remove(id string) error {
	if !validID(id) {
		return errors.New("workspaces: malformed account id")
	}
	return s.mutate(func(cur []Account) ([]Account, error) {
		next := make([]Account, 0, len(cur))
		for _, a := range cur {
			if a.ID != id {
				next = append(next, a)
			}
		}
		if len(next) == len(cur) {
			return nil, errNotFound
		}
		return next, nil
	})
}

// Key returns the identity of a workspace: "TEAM/USER" for a plain
// workspace, and "ENTERPRISE/TEAM/USER" for a Grid member workspace. The
// enterprise segment keeps a Grid session and a non-Grid session for the same
// team and user apart. Key does not validate its input; Upsert does.
func Key(creds slack.Creds) string {
	if creds.EnterpriseID != "" {
		return creds.EnterpriseID + "/" + creds.Team + "/" + creds.UserID
	}
	return creds.Team + "/" + creds.UserID
}

// mutate runs a read-modify-write of the file. fn gets the current accounts
// and returns the next set, or an error to abort without writing.
func (s *Store) mutate(fn func([]Account) ([]Account, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return fmt.Errorf("workspaces: create directory: %w", err)
	}
	unlock, err := lockFile(s.path + ".lock")
	if err != nil {
		return fmt.Errorf("workspaces: lock: %w", err)
	}
	defer unlock()

	cur, err := load(s.path)
	if err != nil {
		return err
	}
	next, err := fn(cur)
	if err != nil {
		return err
	}
	if err := save(s.path, next); err != nil {
		return fmt.Errorf("workspaces: save: %w", err)
	}
	s.accounts = next
	return nil
}

// load reads and validates the file. A missing file is an empty set.
func load(path string) ([]Account, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("workspaces: read: %w", err)
	}
	// The JSON error is dropped on purpose: its text can quote file bytes.
	var f fileFormat
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("workspaces: %s is not valid JSON", path)
	}
	if f.Version != formatVersion {
		return nil, fmt.Errorf("workspaces: %s has unsupported version %d (want %d)", path, f.Version, formatVersion)
	}
	seen := make(map[string]bool, len(f.Accounts))
	out := make([]Account, 0, len(f.Accounts))
	for i, fa := range f.Accounts {
		if err := validateCreds(fa.Creds); err != nil {
			return nil, fmt.Errorf("workspaces: account %d: %w", i, err)
		}
		name, err := cleanName(fa.Name)
		if err != nil {
			return nil, fmt.Errorf("workspaces: account %d: %w", i, err)
		}
		id := Key(fa.Creds)
		if fa.ID != id {
			return nil, fmt.Errorf("workspaces: account %d: id does not match its credentials", i)
		}
		if seen[id] {
			return nil, fmt.Errorf("workspaces: account %d: duplicate id %s", i, id)
		}
		seen[id] = true
		out = append(out, Account{ID: id, Name: name, Creds: fa.Creds})
	}
	return sortAccounts(out), nil
}

// save writes accs atomically and owner-only.
func save(path string, accs []Account) error {
	f := fileFormat{Version: formatVersion, Accounts: make([]fileAccount, 0, len(accs))}
	for _, a := range accs {
		f.Accounts = append(f.Accounts, fileAccount{ID: a.ID, Name: a.Name, Creds: a.Creds})
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return slack.WriteSecretFile(path, append(b, '\n'))
}

// validID reports whether id is exactly a Key output: two or three
// segments, each with its Slack ID prefix.
func validID(id string) bool {
	parts := strings.Split(id, "/")
	switch len(parts) {
	case 2:
		return teamRE.MatchString(parts[0]) && userRE.MatchString(parts[1])
	case 3:
		return enterpriseRE.MatchString(parts[0]) && teamRE.MatchString(parts[1]) && userRE.MatchString(parts[2])
	}
	return false
}

func validateCreds(c slack.Creds) error {
	if c.Token == "" {
		return errors.New("workspaces: token is empty")
	}
	if !teamRE.MatchString(c.Team) {
		return errors.New("workspaces: team id is malformed")
	}
	if !userRE.MatchString(c.UserID) {
		return errors.New("workspaces: user id is malformed")
	}
	if c.EnterpriseID != "" && !enterpriseRE.MatchString(c.EnterpriseID) {
		return errors.New("workspaces: enterprise id is malformed")
	}
	return nil
}

func cleanName(name string) (string, error) {
	n := strings.TrimSpace(name)
	if n == "" {
		return "", errors.New("workspaces: name is empty")
	}
	if utf8.RuneCountInString(n) > maxNameRunes {
		return "", fmt.Errorf("workspaces: name is longer than %d characters", maxNameRunes)
	}
	for _, r := range n {
		if unicode.IsControl(r) {
			return "", errors.New("workspaces: name contains control characters")
		}
	}
	return n, nil
}

func sortAccounts(accs []Account) []Account {
	sort.Slice(accs, func(i, j int) bool { return accs[i].ID < accs[j].ID })
	return accs
}
