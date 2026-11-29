package slack

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// accountRef is a well-formed account reference for test use.
const accountRef = "slack.com:0123456789abcdef0123456789abcdef"

func refClient(t *testing.T, s *dpopServer, ref string) *Client {
	t.Helper()
	cr := desktopCreds(s.srv.URL)
	cr.DPoP = ref
	return New(cr)
}

func unbindResponse() *http.Response {
	return &http.Response{Header: http.Header{"Dpop-Unbind": []string{"true"}}}
}

// accountKeyFiles lists the per-sign-in key files under dir.
func accountKeyFiles(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dir, "dpop-keys", "accounts"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

func keyFileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func TestParseDPoPRef(t *testing.T) {
	good := []string{"slack.com", "hackclub.enterprise.slack.com", accountRef}
	for _, r := range good {
		if _, _, err := parseDPoPRef(r); err != nil {
			t.Errorf("%q: %v", r, err)
		}
	}
	bad := []string{
		"", "evil.com", "../slack.com", "slack.com/../../x", "a/slack.com",
		"slack.com:", "slack.com:0123", "slack.com:0123456789ABCDEF0123456789ABCDEF",
		"slack.com:../../../../etc/passwd", "slack.com:0123456789abcdef0123456789abcdef/../x",
		"evil.com:0123456789abcdef0123456789abcdef", ":0123456789abcdef0123456789abcdef",
	}
	for _, r := range bad {
		if _, _, err := parseDPoPRef(r); err == nil {
			t.Errorf("accepted %q", r)
		}
	}
	if d, id, _ := parseDPoPRef(accountRef); d != "slack.com" || id != "0123456789abcdef0123456789abcdef" {
		t.Errorf("parsed %q %q", d, id)
	}
	if d, id, _ := parseDPoPRef("slack.com"); d != "slack.com" || id != "" {
		t.Errorf("legacy parsed %q %q", d, id)
	}
}

// Two sign-ins to slack.com get two keys. One account's unbind deletes only
// its own key file, and the other account keeps signing with its key.
func TestAccountKeysAreIsolated(t *testing.T) {
	s := newDPoPServer(t)
	dir := t.TempDir()
	ka, err := newAccountDPoPKey(dir, "slack.com")
	if err != nil {
		t.Fatal(err)
	}
	kb, err := newAccountDPoPKey(dir, "slack.com")
	if err != nil {
		t.Fatal(err)
	}
	if ka.ref == kb.ref || ka.path == kb.path || ka.priv.PublicKey.Equal(&kb.priv.PublicKey) {
		t.Fatal("two sign-ins share a key or a name")
	}
	if !strings.HasPrefix(ka.ref, "slack.com:") {
		t.Errorf("ref %q isn't an account reference", ka.ref)
	}
	if keyFileExists(filepath.Join(dir, "dpop-keys", "slack.com.pem")) {
		t.Error("a sign-in wrote the shared slack.com key")
	}

	ca := refClient(t, s, ka.ref)
	cb := refClient(t, s, kb.ref)
	if err := ca.EnableDPoP(dir); err != nil {
		t.Fatal(err)
	}
	if err := cb.EnableDPoP(dir); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := cb.Call(NoBackoff(ctx), "plain.method", nil, nil); err != nil {
		t.Fatal(err)
	}
	_, pubB := checkProof(t, s.lastProof(), "POST", s.srv.URL+"/api/plain.method")
	if !pubB.Equal(&kb.priv.PublicKey) {
		t.Fatal("account B signed with another key")
	}

	// Account A is unbound by Slack.
	ca.dpop.observe(unbindResponse())
	if keyFileExists(ka.path) {
		t.Error("A's key file survived its own unbind")
	}
	if !keyFileExists(kb.path) {
		t.Fatal("A's unbind deleted B's key")
	}
	if err := cb.Call(NoBackoff(ctx), "plain.method", nil, nil); err != nil {
		t.Fatalf("B broke after A's unbind: %v", err)
	}
	_, pubB = checkProof(t, s.lastProof(), "POST", s.srv.URL+"/api/plain.method")
	if !pubB.Equal(&kb.priv.PublicKey) {
		t.Error("B's proof changed key")
	}
}

// Legacy: the key is copied, not replaced, so Slack's binding still holds.
// The shared file stays for other legacy sessions.
func TestLegacyMigrationKeepsSlackBinding(t *testing.T) {
	s := newDPoPServer(t)
	dir := t.TempDir()
	legacy, err := loadOrCreateDPoPKey(dir, "slack.com")
	if err != nil {
		t.Fatal(err)
	}
	c := refClient(t, s, "slack.com")
	var saved Creds
	c.PersistSession(func(nc Creds) error { saved = nc; return nil })

	if err := c.EnableDPoPIsolated(dir); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(c.Creds.DPoP, "slack.com:") {
		t.Fatalf("still on the shared key: %q", c.Creds.DPoP)
	}
	if err := c.Call(NoBackoff(context.Background()), "plain.method", nil, nil); err != nil {
		t.Fatal(err)
	}
	_, pub := checkProof(t, s.lastProof(), "POST", s.srv.URL+"/api/plain.method")
	if !pub.Equal(&legacy.priv.PublicKey) {
		t.Fatal("the migrated session presents a different key than Slack bound")
	}
	if !keyFileExists(filepath.Join(dir, "dpop-keys", "slack.com.pem")) {
		t.Error("migration removed the shared key")
	}
	c.FlushSession()
	if saved.DPoP != c.Creds.DPoP {
		t.Errorf("saved DPoP %q, want the new reference", saved.DPoP)
	}
}

// Legacy sessions sharing the old key: after one migrates and unbinds,
// the other still loads the shared key and signs.
func TestLegacyMigrationDoesNotBreakOtherLegacySession(t *testing.T) {
	s := newDPoPServer(t)
	dir := t.TempDir()
	shared, err := loadOrCreateDPoPKey(dir, "slack.com")
	if err != nil {
		t.Fatal(err)
	}
	a := refClient(t, s, "slack.com")
	b := refClient(t, s, "slack.com")
	if err := a.EnableDPoPIsolated(dir); err != nil {
		t.Fatal(err)
	}
	_, aid, _ := parseDPoPRef(a.Creds.DPoP)
	aPath := dpopAccountKeyPath(dir, aid)
	if !keyFileExists(aPath) {
		t.Fatal("A has no key file of its own")
	}
	a.dpop.observe(unbindResponse())
	if keyFileExists(aPath) {
		t.Error("A's unbind left its key file")
	}
	if err := b.EnableDPoP(dir); err != nil {
		t.Fatalf("B lost its shared key: %v", err)
	}
	if err := b.Call(NoBackoff(context.Background()), "plain.method", nil, nil); err != nil {
		t.Fatal(err)
	}
	_, pub := checkProof(t, s.lastProof(), "POST", s.srv.URL+"/api/plain.method")
	if !pub.Equal(&shared.priv.PublicKey) {
		t.Error("B signs with another key")
	}
}

// If the move can't happen, the session keeps its shared key exactly as
// EnableDPoP would load it.
func TestLegacyMigrationFallsBack(t *testing.T) {
	t.Run("no shared key", func(t *testing.T) {
		s := newDPoPServer(t)
		dir := t.TempDir()
		c := refClient(t, s, "slack.com")
		err := c.EnableDPoPIsolated(dir)
		var de *DPoPError
		if !errors.As(err, &de) || !strings.Contains(err.Error(), "missing") {
			t.Fatalf("err %v", err)
		}
		if c.Creds.DPoP != "slack.com" || keyFileExists(filepath.Join(dir, "dpop-keys", "accounts")) {
			t.Error("made an account key without a shared one")
		}
		if err := c.Call(context.Background(), "plain.method", nil, nil); err == nil || s.hits.Load() != 0 {
			t.Errorf("sent without a key: %v", err)
		}
	})
	t.Run("account directory blocked", func(t *testing.T) {
		s := newDPoPServer(t)
		dir := t.TempDir()
		legacy, err := loadOrCreateDPoPKey(dir, "slack.com")
		if err != nil {
			t.Fatal(err)
		}
		// A file where the accounts directory should go.
		if err := os.WriteFile(filepath.Join(dir, "dpop-keys", "accounts"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		c := refClient(t, s, "slack.com")
		if err := c.EnableDPoPIsolated(dir); err != nil {
			t.Fatal(err)
		}
		if c.Creds.DPoP != "slack.com" {
			t.Fatalf("moved to %q despite the failed write", c.Creds.DPoP)
		}
		if err := c.Call(NoBackoff(context.Background()), "plain.method", nil, nil); err != nil {
			t.Fatal(err)
		}
		_, pub := checkProof(t, s.lastProof(), "POST", s.srv.URL+"/api/plain.method")
		if !pub.Equal(&legacy.priv.PublicKey) {
			t.Error("fallback changed the key")
		}
	})
}

// A reference to a missing account key sends nothing and says so, like a
// missing legacy key.
func TestAccountRefMissingKey(t *testing.T) {
	s := newDPoPServer(t)
	dir := t.TempDir()
	c := refClient(t, s, accountRef)
	err := c.EnableDPoP(dir)
	var de *DPoPError
	if !errors.As(err, &de) || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("err %v", err)
	}
	if err := c.Call(context.Background(), "plain.method", nil, nil); err == nil || s.hits.Load() != 0 {
		t.Errorf("sent without a key: %v", err)
	}
}

// A sign-in that fails leaves no key behind, whether it fails at the
// exchange or after it.
func TestLoginMagicFailureRemovesKeys(t *testing.T) {
	sets, _ := ParseMagicLink("slack://T08PSQ7BQ/magic-login/abc?dpop=1")
	cases := map[string]func(w http.ResponseWriter, r *http.Request){
		"exchange refused": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `DPoP error="invalid_dpop_proof"`)
			w.WriteHeader(http.StatusUnauthorized)
		},
		"no workspace in answer": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"ok":true,"token_results":{}}`))
		},
		"no session cookie": func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"ok":true,"token_results":{"x":{"team":{"id":"T08PSQ7BQ","url":"https://hackclub.slack.com/"}}}}`))
		},
	}
	for name, answer := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeDesktopSlack(t)
			f.exchange = answer
			dir := t.TempDir()
			if _, err := LoginMagic(context.Background(), sets, MagicConfig{DPoPDir: dir}); err == nil {
				t.Fatal("sign-in succeeded")
			}
			if n := accountKeyFiles(t, dir); len(n) != 0 {
				t.Errorf("failed sign-in left %d key file(s)", len(n))
			}
		})
	}
}

// Two sets, both asking for DPoP: the sign-in keeps only the key of the
// session it returns.
func TestLoginMagicKeepsOnlyWinningKey(t *testing.T) {
	f := newFakeDesktopSlack(t)
	sets := []MagicTokenSet{
		{Tokens: []string{"z-app-T08PSQ7BQ-abc"}, BaseDomain: "slack.com", RequiresDPoP: true},
		{Tokens: []string{"z-app-T08PSQ7BQ-def"}, BaseDomain: "slack.com", RequiresDPoP: true},
	}
	dir := t.TempDir()
	c, err := LoginMagic(context.Background(), sets, MagicConfig{DPoPDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.requests()) < 2 {
		t.Fatal("both sets should have been exchanged")
	}
	kept := accountKeyFiles(t, dir)
	_, id, _ := parseDPoPRef(c.DPoP)
	if len(kept) != 1 || kept[0] != id+".pem" {
		t.Errorf("key files %v, want only %s.pem", kept, id)
	}
}

// Two sign-ins into one config directory: each unbind removes only its own
// key, and the other sign-in still loads its key.
func TestTwoSignInsUnbindIndependently(t *testing.T) {
	newFakeDesktopSlack(t)
	sets, _ := ParseMagicLink("slack://T08PSQ7BQ/magic-login/abc?dpop=1")
	dir := t.TempDir()
	c1, err := LoginMagic(context.Background(), sets, MagicConfig{DPoPDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := LoginMagic(context.Background(), sets, MagicConfig{DPoPDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if c1.DPoP == c2.DPoP {
		t.Fatal("two sign-ins got the same key reference")
	}
	cl1, cl2 := New(c1), New(c2)
	if err := cl1.EnableDPoP(dir); err != nil {
		t.Fatal(err)
	}
	if err := cl2.EnableDPoP(dir); err != nil {
		t.Fatal(err)
	}
	cl1.dpop.observe(unbindResponse())
	if len(accountKeyFiles(t, dir)) != 1 {
		t.Fatalf("after one unbind: %v", accountKeyFiles(t, dir))
	}
	if cl2.dpop.key == nil || cl2.dpop.failed != nil {
		t.Error("the other sign-in lost its key")
	}
}

// Malformed or path-escaping references never reach the file system.
func TestAccountRefRejected(t *testing.T) {
	s := newDPoPServer(t)
	dir := t.TempDir()
	for _, ref := range []string{
		"slack.com:../../../x", "slack.com:0123456789ABCDEF0123456789ABCDEF",
		"slack.com:0123", "evil.com:0123456789abcdef0123456789abcdef",
	} {
		c := refClient(t, s, ref)
		if err := c.EnableDPoP(dir); err == nil {
			t.Errorf("accepted %q", ref)
		}
	}
	if err := RemoveAccountDPoPKey(dir, "slack.com"); err == nil {
		t.Error("RemoveAccountDPoPKey accepted the shared key")
	}
}

func TestAccountKeyRoundTripAndFileModes(t *testing.T) {
	dir := t.TempDir()
	k, err := newAccountDPoPKey(dir, "SLACK.com")
	if err != nil {
		t.Fatal(err)
	}
	k2, err := loadDPoPRef(dir, k.ref)
	if err != nil {
		t.Fatal(err)
	}
	if !k2.priv.PublicKey.Equal(&k.priv.PublicKey) || k2.header != k.header || k2.ref != k.ref {
		t.Error("account key didn't reload")
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(k.path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("key file %v %v", fi, err)
		}
		if fi, _ := os.Stat(filepath.Join(dir, "dpop-keys", "accounts")); fi.Mode().Perm() != 0o700 {
			t.Errorf("accounts dir mode %v", fi.Mode().Perm())
		}
	}
}

// Only an account key is ever removed by discard or RemoveAccountDPoPKey.
func TestRemoveOnlyAccountKeys(t *testing.T) {
	dir := t.TempDir()
	shared, err := loadOrCreateDPoPKey(dir, "slack.com")
	if err != nil {
		t.Fatal(err)
	}
	shared.discard()
	if !keyFileExists(shared.path) {
		t.Fatal("discard removed the shared key")
	}
	if err := RemoveAccountDPoPKey(dir, "slack.com"); err == nil || !keyFileExists(shared.path) {
		t.Fatalf("RemoveAccountDPoPKey on the shared key: %v", err)
	}

	k, err := newAccountDPoPKey(dir, "slack.com")
	if err != nil {
		t.Fatal(err)
	}
	k.discard()
	if keyFileExists(k.path) {
		t.Error("discard kept an account key")
	}
	k, _ = newAccountDPoPKey(dir, "slack.com")
	if err := RemoveAccountDPoPKey(dir, k.ref); err != nil || keyFileExists(k.path) {
		t.Errorf("RemoveAccountDPoPKey: %v", err)
	}
	if err := RemoveAccountDPoPKey(dir, k.ref); err != nil {
		t.Errorf("second removal: %v", err)
	}
	if !keyFileExists(shared.path) {
		t.Error("removing an account key touched the shared one")
	}
}

// The unchanged API keeps loading account references, so sign-in code can
// move to newAccountDPoPKey without touching the load path.
func TestEnableDPoPLoadsAccountRef(t *testing.T) {
	s := newDPoPServer(t)
	dir := t.TempDir()
	k, err := newAccountDPoPKey(dir, "slack.com")
	if err != nil {
		t.Fatal(err)
	}
	c := refClient(t, s, k.ref)
	c.PersistSession(func(Creds) error { return nil })
	if err := c.EnableDPoP(dir); err != nil {
		t.Fatal(err)
	}
	if err := c.Call(NoBackoff(context.Background()), "plain.method", nil, nil); err != nil {
		t.Fatal(err)
	}
	_, pub := checkProof(t, s.lastProof(), "POST", s.srv.URL+"/api/plain.method")
	if !pub.Equal(&k.priv.PublicKey) {
		t.Error("wrong key")
	}
}
