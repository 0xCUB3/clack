package slack

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Per-account DPoP keys.
//
// The shared layout (dpop.go) keeps one key per base domain, so every
// workspace signed in on slack.com shares <config>/dpop-keys/slack.com.pem,
// and a dpop-unbind on one account deletes the key under all of them. A
// sign-in made with newAccountDPoPKey instead gets a key of its own, and
// Creds.DPoP names it as
//
//	<domain>:<32 lowercase hex digits>   e.g. slack.com:9f2c…
//
// stored at <config>/dpop-keys/accounts/<id>.pem. A Creds.DPoP with no colon
// is a legacy shared binding (slack.com) and keeps using
// <config>/dpop-keys/slack.com.pem, as before.
//
// EnableDPoPIsolated moves a legacy binding onto a file of its own. The copy
// holds the same key material: Slack bound the session to that public key,
// so a new key would be refused. The shared file is never deleted by the
// move, because other legacy sessions may still read it.

// accountIDRe is the only shape an account id may take. It is also what
// keeps a Creds.DPoP value from naming any path but its own file.
var accountIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// dpopAccountKeyPath is where the key with account id lives under dir.
func dpopAccountKeyPath(dir, id string) string {
	return filepath.Join(dir, "dpop-keys", "accounts", id+".pem")
}

// parseDPoPRef splits a Creds.DPoP value into its base domain and account
// id. id is "" for a legacy shared binding.
func parseDPoPRef(ref string) (domain, id string, err error) {
	domain = ref
	if i := strings.IndexByte(ref, ':'); i >= 0 {
		domain, id = ref[:i], ref[i+1:]
		if !accountIDRe.MatchString(id) {
			return "", "", errors.New("slack: malformed DPoP key reference")
		}
	}
	d, ok := normHost(domain)
	if !ok || !CookieHost(d) {
		return "", "", fmt.Errorf("slack: no DPoP key for %q", Redact(domain))
	}
	return d, id, nil
}

// loadDPoPRef loads the key that a Creds.DPoP value names. It returns
// os.ErrNotExist (wrapped or not) when that key's file is gone.
func loadDPoPRef(dir, ref string) (*dpopKey, error) {
	domain, id, err := parseDPoPRef(ref)
	if err != nil {
		return nil, err
	}
	p := dpopAccountKeyPath(dir, id)
	if id == "" {
		if p, err = dpopKeyPath(dir, domain); err != nil {
			return nil, err
		}
	}
	k, err := loadDPoPKey(p)
	if err != nil {
		return nil, err
	}
	k.ref = ref
	return k, nil
}

// newAccountDPoPKey makes a fresh key for one sign-in to domain, saved under
// its own name. Put k.ref in Creds.DPoP when the sign-in succeeds, and call
// k.discard if it fails.
func newAccountDPoPKey(dir, domain string) (*dpopKey, error) {
	d, ok := normHost(domain)
	if !ok || !CookieHost(d) {
		return nil, fmt.Errorf("slack: no DPoP key for %q", Redact(domain))
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	return saveAccountDPoPKey(dir, d, priv)
}

// saveAccountDPoPKey writes priv as a new account key for domain d (already
// normalised and checked).
func saveAccountDPoPKey(dir, d string, priv *ecdsa.PrivateKey) (*dpopKey, error) {
	b, err := encodeDPoPPEM(priv)
	if err != nil {
		return nil, err
	}
	idb := make([]byte, 16)
	if _, err := rand.Read(idb); err != nil {
		return nil, err
	}
	id := hex.EncodeToString(idb)
	p := dpopAccountKeyPath(dir, id)
	if err := WriteSecretFile(p, b); err != nil {
		return nil, err
	}
	_ = RestrictDir(filepath.Join(dir, "dpop-keys"))
	_ = RestrictDir(filepath.Dir(p))
	k := newDPoPKey(priv, p)
	k.ref = d + ":" + id
	return k, nil
}

// discard removes an account key that was made but never bound, such as
// after a sign-in that failed. It never touches a legacy shared key.
func (k *dpopKey) discard() {
	if k != nil && strings.Contains(k.ref, ":") {
		_ = os.Remove(k.path)
	}
}

// RemoveAccountDPoPKey deletes the key of an account that is being removed
// from Clack. It refuses a legacy shared reference: that file may belong to
// other sessions.
func RemoveAccountDPoPKey(dir, ref string) error {
	_, id, err := parseDPoPRef(ref)
	if err != nil {
		return err
	}
	if id == "" {
		return errors.New("slack: refusing to remove the shared DPoP key for " + Redact(ref))
	}
	err = os.Remove(dpopAccountKeyPath(dir, id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// EnableDPoPIsolated is EnableDPoP for a bound session that may still use
// the legacy shared key: it first gives the session a key of its own, then
// loads that. Use it wherever EnableDPoP is used today. If the move fails
// for any reason, nothing changes and the session loads the shared key as
// EnableDPoP would. After a successful move, the caller must save the new
// Creds.DPoP (the session's persist callback, followed by FlushSession).
func (c *Client) EnableDPoPIsolated(dir string) error {
	if c.dpop == nil || c.sess == nil {
		return c.EnableDPoP(dir)
	}
	domain, id, err := parseDPoPRef(c.Creds.DPoP)
	if err != nil || id != "" {
		return c.EnableDPoP(dir)
	}
	shared, err := loadDPoPRef(dir, c.Creds.DPoP)
	if err != nil {
		return c.EnableDPoP(dir) // reports the missing or bad key as before
	}
	moved, err := saveAccountDPoPKey(dir, domain, shared.priv)
	if err != nil {
		return c.EnableDPoP(dir) // stays on the shared key
	}
	c.Creds.DPoP = moved.ref
	c.sess.setDPoP(moved.ref)
	return c.EnableDPoP(dir)
}

// setDPoP points the session at the key named by ref and marks it to be saved.
func (s *desktopSession) setDPoP(ref string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.base.DPoP = ref
	s.changedLocked(true)
}
