package workspaces

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/some-du6e/clack/internal/slack"
)

// secret is planted in every token and cookie so tests can prove that no
// error message ever echoes credential material.
const secret = "SECRET-SENTINEL"

func mk(team, user string) slack.Creds {
	return slack.Creds{
		Token:  "xoxc-" + secret + "-" + team + "-" + user,
		Cookie: "xoxd-" + secret,
		Team:   team,
		UserID: user,
	}
}

func testPath(t *testing.T) string {
	t.Helper()
	// The parent directory does not exist yet, so Upsert must create it.
	return filepath.Join(t.TempDir(), "ws", "workspaces.json")
}

func mustOpen(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%s): %v", path, err)
	}
	return s
}

func mustUpsert(t *testing.T, s *Store, creds slack.Creds, name string) {
	t.Helper()
	if err := s.Upsert(creds, name); err != nil {
		t.Fatalf("Upsert(%s): %v", Key(creds), err)
	}
}

func noLeak(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("want error, got nil")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks secret material: %v", err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func writeRaw(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func ids(accs []Account) []string {
	out := []string{}
	for _, a := range accs {
		out = append(out, a.ID)
	}
	return out
}

func TestKeyDistinguishesWorkspaces(t *testing.T) {
	keys := map[string]slack.Creds{
		"T1/U1":    {Team: "T1", UserID: "U1"},
		"T2/U1":    {Team: "T2", UserID: "U1"},
		"T1/U2":    {Team: "T1", UserID: "U2"},
		"E1/T1/U1": {Team: "T1", UserID: "U1", EnterpriseID: "E1"},
		"E2/T1/U1": {Team: "T1", UserID: "U1", EnterpriseID: "E2"},
		"E1/T1/U2": {Team: "T1", UserID: "U2", EnterpriseID: "E1"},
	}
	seen := map[string]bool{}
	for want, c := range keys {
		got := Key(c)
		if got != want {
			t.Errorf("Key(%+v) = %q, want %q", c, got, want)
		}
		if seen[got] {
			t.Errorf("duplicate key %q", got)
		}
		seen[got] = true
	}
	// Token, cookie, and name do not change identity.
	a := Key(slack.Creds{Token: "a", Cookie: "b", Team: "T1", UserID: "U1"})
	b := Key(slack.Creds{Token: "c", Cookie: "d", Team: "T1", UserID: "U1"})
	if a != b {
		t.Errorf("token/cookie changed key: %q vs %q", a, b)
	}
}

func TestUpsertPersistsFullCredsAcrossOpen(t *testing.T) {
	path := testPath(t)
	s := mustOpen(t, path)
	full := slack.Creds{
		Token:           "xoxc-" + secret + "-full",
		Cookie:          "xoxd-" + secret,
		CookieDS:        "legacy",
		Team:            "T0266FRGM",
		EnterpriseToken: "xoxc-" + secret + "-org",
		EnterpriseID:    "E0266FRGM",
		UserID:          "U0266FRGM",
		TeamURL:         "https://acme.slack.com/",
		EnterpriseURL:   "https://acme.enterprise.slack.com/",
		UserAgent:       "legacy-ua",
		Session:         slack.SessionDesktop,
		Cookies:         "lc=1; uc=2",
		DPoP:            "slack.com",
	}
	mustUpsert(t, s, full, "Acme Grid")

	got := mustOpen(t, path).List()
	if len(got) != 1 {
		t.Fatalf("want 1 account, got %d", len(got))
	}
	want := Account{ID: "E0266FRGM/T0266FRGM/U0266FRGM", Name: "Acme Grid", Creds: full}
	if !reflect.DeepEqual(got[0], want) {
		t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", got[0], want)
	}
}

func TestUpsertTrimsNameAndReplacesSameWorkspaceUser(t *testing.T) {
	path := testPath(t)
	s := mustOpen(t, path)
	mustUpsert(t, s, mk("T1", "U1"), "Old")

	updated := mk("T1", "U1")
	updated.Token = "xoxc-" + secret + "-rotated"
	mustUpsert(t, s, updated, "  New Name  ")

	for _, st := range []*Store{s, mustOpen(t, path)} {
		got := st.List()
		if len(got) != 1 {
			t.Fatalf("replacement duplicated the account: %v", ids(got))
		}
		if got[0].Name != "New Name" {
			t.Errorf("name = %q, want trimmed %q", got[0].Name, "New Name")
		}
		if got[0].Creds.Token != updated.Token {
			t.Errorf("token was not replaced")
		}
	}
}

func TestWorkspaceCollisions(t *testing.T) {
	grid := func(ent, team, user string) slack.Creds {
		c := mk(team, user)
		c.EnterpriseID = ent
		return c
	}
	cases := []struct {
		name  string
		creds []slack.Creds
	}{
		{"same team, different users", []slack.Creds{mk("T1", "U1"), mk("T1", "U2")}},
		{"same user, different teams", []slack.Creds{mk("T1", "U1"), mk("T2", "U1")}},
		{"plain vs Grid, same team and user", []slack.Creds{mk("T1", "U1"), grid("E1", "T1", "U1")}},
		{"two Grids, same team and user", []slack.Creds{grid("E1", "T1", "U1"), grid("E2", "T1", "U1")}},
		{"Grid, same enterprise, different users", []slack.Creds{grid("E1", "T1", "U1"), grid("E1", "T1", "U2")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := mustOpen(t, testPath(t))
			for _, c := range tc.creds {
				mustUpsert(t, s, c, "Same Name")
			}
			got := s.List()
			if len(got) != len(tc.creds) {
				t.Fatalf("collision merged accounts: got %v", ids(got))
			}
			// Identical display names must not merge either.
			for _, a := range got {
				if a.Name != "Same Name" {
					t.Errorf("name changed: %q", a.Name)
				}
			}
		})
	}
}

func TestListIsSortedCopy(t *testing.T) {
	s := mustOpen(t, testPath(t))
	mustUpsert(t, s, mk("T2", "U1"), "b")
	mustUpsert(t, s, mk("T1", "U9"), "a")
	mustUpsert(t, s, mk("T1", "U2"), "c")

	got := s.List()
	want := []string{"T1/U2", "T1/U9", "T2/U1"}
	if !reflect.DeepEqual(ids(got), want) {
		t.Fatalf("order = %v, want %v", ids(got), want)
	}
	got[0].Name = "mutated"
	if again := s.List(); again[0].Name != "c" {
		t.Fatalf("List result aliases store state: %+v", again[0])
	}
}

func TestListSeesOtherStoreWrites(t *testing.T) {
	path := testPath(t)
	s1 := mustOpen(t, path)
	s2 := mustOpen(t, path)
	mustUpsert(t, s1, mk("T1", "U1"), "from s1")
	if got := s2.List(); len(got) != 1 || got[0].Name != "from s1" {
		t.Fatalf("second Store is stale: %+v", got)
	}
}

func TestRemove(t *testing.T) {
	path := testPath(t)
	s := mustOpen(t, path)
	mustUpsert(t, s, mk("T1", "U1"), "keep")
	mustUpsert(t, s, mk("T1", "U2"), "drop")

	if err := s.Remove("T1/U2"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got := ids(mustOpen(t, path).List()); !reflect.DeepEqual(got, []string{"T1/U1"}) {
		t.Fatalf("after remove: %v", got)
	}

	before := readFile(t, path)
	if err := s.Remove("T1/U2"); err == nil {
		t.Fatal("removing an absent account should fail")
	}
	if !reflect.DeepEqual(before, readFile(t, path)) {
		t.Fatal("failed Remove rewrote the file")
	}
}

func TestRemoveGridAccountByEnterpriseID(t *testing.T) {
	path := testPath(t)
	s := mustOpen(t, path)
	plain := mk("T1", "U1")
	grid := mk("T1", "U1")
	grid.EnterpriseID = "E1"
	mustUpsert(t, s, plain, "plain")
	mustUpsert(t, s, grid, "grid")

	if err := s.Remove("E1/T1/U1"); err != nil {
		t.Fatalf("Remove grid: %v", err)
	}
	if got := ids(mustOpen(t, path).List()); !reflect.DeepEqual(got, []string{"T1/U1"}) {
		t.Fatalf("removing Grid account also removed plain one: %v", got)
	}
}

func TestRejectMalformedRemoveIDs(t *testing.T) {
	path := testPath(t)
	s := mustOpen(t, path)
	mustUpsert(t, s, mk("T1", "U1"), "x")
	before := readFile(t, path)

	bad := []string{
		"", "T1", "U1", "T1/", "/U1", "/T1/U1", "T1/U1/", "T1//U1",
		"t1/U1", "T1/u1", "X1/U1", "T1/X1", "E1/U1", "T1/U1/E1",
		"E1/T1/U1/", "E1/T1/U1/W1", "T/U1", "T1/U", "T1/U1 ", " T1/U1",
		"T1/U1\n", "T1/U1\x00", "../../etc/passwd", "T1\\U1", "E1/t1/U1",
	}
	for _, id := range bad {
		if err := s.Remove(id); err == nil {
			t.Errorf("Remove(%q) accepted a malformed id", id)
		}
	}
	if !reflect.DeepEqual(before, readFile(t, path)) {
		t.Fatal("malformed Remove touched the file")
	}
}

func TestRejectMalformedCreds(t *testing.T) {
	bad := map[string]slack.Creds{
		"empty token":        {Token: "", Team: "T1", UserID: "U1", Cookie: secret},
		"empty team":         {Token: secret, Team: "", UserID: "U1"},
		"lowercase team":     {Token: secret, Team: "t1", UserID: "U1"},
		"slash in team":      {Token: secret, Team: "T1/x", UserID: "U1"},
		"team wrong prefix":  {Token: secret, Team: "U1", UserID: "U1"},
		"empty user":         {Token: secret, Team: "T1", UserID: ""},
		"user wrong prefix":  {Token: secret, Team: "T1", UserID: "X1"},
		"user is team id":    {Token: secret, Team: "T1", UserID: "T1"},
		"bad enterprise":     {Token: secret, Team: "T1", UserID: "U1", EnterpriseID: "T1"},
		"lowercase ent":      {Token: secret, Team: "T1", UserID: "U1", EnterpriseID: "e1"},
		"slash in ent":       {Token: secret, Team: "T1", UserID: "U1", EnterpriseID: "E1/x"},
		"whitespace in user": {Token: secret, Team: "T1", UserID: "U1 "},
	}
	for name, c := range bad {
		t.Run(name, func(t *testing.T) {
			path := testPath(t)
			s := mustOpen(t, path)
			err := s.Upsert(c, "name")
			noLeak(t, err)
			if len(s.List()) != 0 {
				t.Fatal("rejected creds were stored")
			}
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatalf("rejected Upsert created the file: %v", statErr)
			}
		})
	}
}

func TestRejectMalformedNames(t *testing.T) {
	bad := []string{
		"", "   ", "\t", strings.Repeat("a", 201),
		"a\x00b", "a\nb", "a\tb", "\x1b[31mred",
	}
	for _, n := range bad {
		s := mustOpen(t, testPath(t))
		if err := s.Upsert(mk("T1", "U1"), n); err == nil {
			t.Errorf("Upsert accepted name %q", n)
		}
	}
	// The limit is 200 characters, counted in runes not bytes.
	s := mustOpen(t, testPath(t))
	if err := s.Upsert(mk("T1", "U1"), strings.Repeat("é", 200)); err != nil {
		t.Errorf("200-rune name rejected: %v", err)
	}
}

func TestOpenEmptyPath(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("Open(\"\") should fail")
	}
}

func TestMissingFileIsEmptyStore(t *testing.T) {
	s := mustOpen(t, testPath(t))
	if got := s.List(); len(got) != 0 {
		t.Fatalf("want empty store, got %v", ids(got))
	}
}

func TestPermissionsOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode bits are not meaningful on Windows; slack.RestrictFile sets an ACL")
	}
	path := testPath(t)
	s := mustOpen(t, path)
	mustUpsert(t, s, mk("T1", "U1"), "x")

	assertMode(t, path, 0o600)
	assertMode(t, filepath.Dir(path), 0o700)
	assertMode(t, path+".lock", 0o600)
}

func TestOpenTightensLoosePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode bits are not meaningful on Windows")
	}
	path := testPath(t)
	s := mustOpen(t, path)
	mustUpsert(t, s, mk("T1", "U1"), "x")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	mustOpen(t, path)
	assertMode(t, path, 0o600)
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Errorf("%s mode = %o, want %o", filepath.Base(path), got, want)
	}
}

func TestAtomicWriteLeavesNoTempFiles(t *testing.T) {
	path := testPath(t)
	s := mustOpen(t, path)
	for i := 0; i < 5; i++ {
		mustUpsert(t, s, mk("T1", fmt.Sprintf("U%04d", i)), "x")
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		switch e.Name() {
		case "workspaces.json", "workspaces.json.lock":
		default:
			t.Errorf("stray file left behind: %s", e.Name())
		}
	}
}

func TestFailedWriteKeepsPreviousState(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a non-root Unix user to make a directory read-only")
	}
	path := testPath(t)
	dir := filepath.Dir(path)
	s := mustOpen(t, path)
	mustUpsert(t, s, mk("T1", "U1"), "original")

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	if err := s.Upsert(mk("T1", "U2"), "doomed"); err == nil {
		t.Fatal("Upsert into read-only directory should fail")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	got := mustOpen(t, path).List()
	if len(got) != 1 || got[0].Name != "original" {
		t.Fatalf("failed write damaged the store: %v", ids(got))
	}
}

func TestCorruptFilesAreRejected(t *testing.T) {
	validEntry := `{"id":"T1/U1","name":"x","creds":{"token":"xoxc-` + secret + `","team":"T1","user_id":"U1"}}`
	cases := map[string]string{
		"not JSON":              `{"version":1,"accounts":[` + secret,
		"missing version":       `{"accounts":[` + validEntry + `]}`,
		"future version":        `{"version":2,"accounts":[` + validEntry + `]}`,
		"version zero":          `{"version":0,"accounts":[]}`,
		"id mismatch":           `{"version":1,"accounts":[{"id":"T1/U9","name":"x","creds":{"token":"xoxc-` + secret + `","team":"T1","user_id":"U1"}}]}`,
		"duplicate id":          `{"version":1,"accounts":[` + validEntry + `,` + validEntry + `]}`,
		"malformed team":        `{"version":1,"accounts":[{"id":"t1/U1","name":"x","creds":{"token":"xoxc-` + secret + `","team":"t1","user_id":"U1"}}]}`,
		"empty token":           `{"version":1,"accounts":[{"id":"T1/U1","name":"x","creds":{"token":"","team":"T1","user_id":"U1"}}]}`,
		"empty name":            `{"version":1,"accounts":[{"id":"T1/U1","name":"","creds":{"token":"xoxc-` + secret + `","team":"T1","user_id":"U1"}}]}`,
		"wrong type for fields": `{"version":1,"accounts":[{"id":"T1/U1","name":"x","creds":{"token":42,"team":"T1","user_id":"U1"}}]}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			path := testPath(t)
			writeRaw(t, path, content)
			_, err := Open(path)
			noLeak(t, err)
		})
	}
}

func TestValidFileLoadsAndMatchesKey(t *testing.T) {
	path := testPath(t)
	writeRaw(t, path, `{"version":1,"accounts":[{"id":"E1/T1/U1","name":"grid","creds":{"token":"xoxc-`+secret+`","team":"T1","user_id":"U1","enterprise_id":"E1"}}]}`)
	got := mustOpen(t, path).List()
	if len(got) != 1 || got[0].ID != "E1/T1/U1" || got[0].Name != "grid" {
		t.Fatalf("valid file did not load: %+v", got)
	}
}

func TestConcurrentUpsertsOneStore(t *testing.T) {
	path := testPath(t)
	s := mustOpen(t, path)
	const n = 64
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs <- s.Upsert(mk("T1", fmt.Sprintf("U%04d", i)), "ws")
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := len(mustOpen(t, path).List()); got != n {
		t.Fatalf("lost updates: have %d accounts, want %d", got, n)
	}
}

func TestConcurrentUpsertsAcrossStores(t *testing.T) {
	// Two Stores on one file, each with its own mutex, so only the file lock
	// keeps their read-modify-writes from clobbering each other.
	path := testPath(t)
	s1 := mustOpen(t, path)
	s2 := mustOpen(t, path)
	const per = 40
	var wg sync.WaitGroup
	errs := make(chan error, 2*per)
	for _, job := range []struct {
		s    *Store
		user string
	}{{s1, "U1"}, {s2, "U2"}} {
		for i := 0; i < per; i++ {
			wg.Add(1)
			go func(s *Store, user string, i int) {
				defer wg.Done()
				errs <- s.Upsert(mk("T1", fmt.Sprintf("%s%04d", user, i)), "ws")
			}(job.s, job.user, i)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := len(mustOpen(t, path).List()); got != 2*per {
		t.Fatalf("cross-store writes lost: have %d, want %d", got, 2*per)
	}
}

func TestConcurrentSameAccountAndReaders(t *testing.T) {
	path := testPath(t)
	s := mustOpen(t, path)
	mustUpsert(t, s, mk("T1", "U1"), "seed")

	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for i := 0; i < 32; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			errs <- s.Upsert(mk("T1", "U1"), fmt.Sprintf("name-%d", i))
		}(i)
		go func() {
			defer wg.Done()
			s.List()
			// A reader must never see a partially written file.
			if _, err := Open(path); err != nil {
				errs <- fmt.Errorf("reader saw bad file: %w", err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got := mustOpen(t, path).List()
	if len(got) != 1 {
		t.Fatalf("same-workspace upserts duplicated: %v", ids(got))
	}
	if !strings.HasPrefix(got[0].Name, "name-") {
		t.Fatalf("unexpected name %q", got[0].Name)
	}
}

func TestConcurrentRemoveAndUpsert(t *testing.T) {
	path := testPath(t)
	s := mustOpen(t, path)
	const n = 32
	for i := 0; i < n; i++ {
		mustUpsert(t, s, mk("T1", fmt.Sprintf("U%04d", i)), "x")
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2*n)
	for i := 0; i < n; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			errs <- s.Remove(fmt.Sprintf("T1/U%04d", i))
		}(i)
		go func(i int) {
			defer wg.Done()
			errs <- s.Upsert(mk("T2", fmt.Sprintf("U%04d", i)), "y")
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got := mustOpen(t, path).List()
	if len(got) != n {
		t.Fatalf("want %d accounts after swap, got %d", n, len(got))
	}
	for _, a := range got {
		if !strings.HasPrefix(a.ID, "T2/") {
			t.Errorf("old account survived removal: %s", a.ID)
		}
	}
}
