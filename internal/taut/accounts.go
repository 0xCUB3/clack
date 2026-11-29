package taut

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/workspaces"
)

// api.accounts (Taut's AccountSwitcher) over Clack's sign-in: saved
// accounts are Clack creds (team token, org token, `d` cookie) kept in the
// secret store; switching writes creds.json and asks the UI to restart the
// session (UIHooks.SwitchAccount). The JS side sees Taut's StoredAccount
// shape: {userId, teamId, team: {id, name, domain, user_id, token, url},
// xoxd, updatedAt}.

const accountsSecret = "accounts"

// accountKey is a saved account's key: workspaces.Key of its creds, the same
// identity the workspace store uses ("ENTERPRISE/TEAM/USER" for Grid,
// "TEAM/USER" otherwise). An entry without a team or user ID can't have that
// identity, so it is kept under unkeyedKey instead of being dropped.
func accountKey(a storedAccount) string {
	c := a.Creds
	if c.UserID == "" {
		c.UserID = a.UserID
	}
	if c.Team == "" || c.UserID == "" {
		return unkeyedKey(a)
	}
	return workspaces.Key(c)
}

// unkeyedKey keys an entry by a hash of its credentials, so it stays stable
// across loads and the key list returns doesn't show the token.
func unkeyedKey(a storedAccount) string {
	h := sha256.Sum256([]byte(a.Creds.Token + "\x00" + a.Creds.Cookie))
	return "unkeyed/" + hex.EncodeToString(h[:8])
}

// ForgetWorkspace is the sign-out cleanup: it drops the saved Taut copy of the
// workspace creds belong to, matched by workspaces.Key and by token, so a copy
// stored under another key (an unkeyed one) can't come back stale. A copy that
// isn't saved is a no-op.
func (t *Taut) ForgetWorkspace(creds slack.Creds) error {
	m, err := t.loadAccounts()
	if err != nil {
		return err
	}
	if !forgetMatching(m, creds) {
		return nil
	}
	return t.saveAccounts(m)
}

// accountView is what the plugin sees: Taut's StoredAccount shape plus key,
// which forget and switchTo take. Clack's own creds (clackCreds: the token,
// d cookie and rotated cookies) never leave Go.
type accountView struct {
	Key       string          `json:"key"`
	UserID    string          `json:"userId"`
	TeamID    string          `json:"teamId"`
	Team      json.RawMessage `json:"team"`
	Xoxd      string          `json:"xoxd"`
	UpdatedAt int64           `json:"updatedAt"`
}

func viewOf(a storedAccount) accountView {
	return accountView{Key: accountKey(a), UserID: a.UserID, TeamID: a.TeamID, Team: a.Team, Xoxd: a.Xoxd, UpdatedAt: a.UpdatedAt}
}

// resolveAccount returns the key of the account arg names: a key from list,
// or a bare user ID that only one saved account has. "" if none does.
func resolveAccount(m map[string]storedAccount, arg string) (string, error) {
	if _, ok := m[arg]; ok {
		return arg, nil
	}
	key := ""
	for k, a := range m {
		if a.UserID != arg {
			continue
		}
		if key != "" {
			return "", fmt.Errorf("more than one saved account is user %s: pass its key", arg)
		}
		key = k
	}
	return key, nil
}

// switchable says whether a saved account can be signed in as, given its
// checkAuth result. A desktop session is always "unknown" (checkAuth can't
// verify it from here), so that is not a rejection for one.
func switchable(status string, a storedAccount) error {
	switch status {
	case "invalid":
		return errors.New("that account is signed out, add it again")
	case "unknown":
		if a.Creds.Desktop() {
			return nil
		}
		return errors.New("couldn't reach Slack to check that account")
	}
	return nil
}

type storedAccount struct {
	UserID    string          `json:"userId"`
	TeamID    string          `json:"teamId"`
	Team      json.RawMessage `json:"team"`
	Xoxd      string          `json:"xoxd"`
	UpdatedAt int64           `json:"updatedAt"`
	Creds     slack.Creds     `json:"clackCreds"`
}

func (t *Taut) loadAccounts() (map[string]storedAccount, error) {
	raw, _ := t.data.readSecret(accountsSecret)
	out := map[string]storedAccount{}
	if raw == "" {
		return out, nil
	}
	var stored map[string]storedAccount
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return nil, errors.New("saved accounts are unreadable")
	}
	// Rekey entries saved under older keys (user ID alone, or TEAM/USER
	// without the enterprise). Nothing is dropped: an entry whose key is
	// taken by different credentials keeps the older copy under its own
	// unkeyed key, and only an identical copy (same token and cookie) is
	// merged. The secret is written back once so the next save keeps the keys.
	migrated := false
	for k, a := range stored {
		key := accountKey(a)
		if key != k {
			migrated = true
		}
		prev, dup := out[key]
		switch {
		case !dup:
			out[key] = a
		case prev.Creds.Token == a.Creds.Token && prev.Creds.Cookie == a.Creds.Cookie:
			if a.UpdatedAt > prev.UpdatedAt {
				out[key] = a
			}
		default:
			newer, older := a, prev
			if prev.UpdatedAt > a.UpdatedAt {
				newer, older = prev, a
			}
			out[key] = newer
			out[unkeyedKey(older)] = older
			migrated = true
		}
	}
	if migrated {
		if err := t.saveAccounts(out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (t *Taut) saveAccounts(m map[string]storedAccount) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	t.data.writeSecret(accountsSecret, string(b))
	return t.data.flush()
}

func (t *Taut) currentAccount() storedAccount {
	c := t.app.C.SessionCreds() // a desktop session's cookies as rotated
	t.app.S.RLock()
	name, domain := t.app.S.TeamName, t.app.S.TeamDomain
	t.app.S.RUnlock()
	teamID := c.Team
	if c.EnterpriseID != "" {
		teamID = c.EnterpriseID
	}
	team, _ := json.Marshal(map[string]any{"id": teamID, "name": name, "domain": domain, "user_id": c.UserID, "token": c.Token,
		"url": firstNonEmpty(c.EnterpriseURL, c.TeamURL), "enterprise_id": c.EnterpriseID})
	xoxd := c.Cookie
	if d, err := url.QueryUnescape(xoxd); err == nil {
		xoxd = d
	}
	return storedAccount{UserID: c.UserID, TeamID: teamID, Team: team, Xoxd: xoxd, UpdatedAt: time.Now().UnixMilli(), Creds: c}
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func (t *Taut) accounts(ctx context.Context, op, arg string) (any, error) {
	switch op {
	case "list":
		m, err := t.loadAccounts()
		if err != nil {
			return nil, err
		}
		out := make([]accountView, 0, len(m))
		for _, a := range m {
			out = append(out, viewOf(a))
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
		return out, nil
	case "forget":
		m, err := t.loadAccounts()
		if err != nil {
			return nil, err
		}
		key, err := resolveAccount(m, arg)
		if err != nil {
			return nil, err
		}
		delete(m, key) // "" (not saved) is a no-op
		return nil, t.saveAccounts(m)
	case "captureCurrent":
		a := t.currentAccount()
		if a.UserID == "" || a.Creds.Token == "" {
			return nil, nil
		}
		m, err := t.loadAccounts()
		if err != nil {
			return nil, err
		}
		m[accountKey(a)] = a
		if err := t.saveAccounts(m); err != nil {
			return nil, err
		}
		return viewOf(a), nil
	case "validate":
		m, err := t.loadAccounts()
		if err != nil {
			return nil, err
		}
		kept, dropped := []string{}, []string{}
		for id, a := range m {
			switch t.checkAuth(ctx, a) {
			case "valid":
				kept = append(kept, id)
			case "invalid":
				dropped = append(dropped, id)
				delete(m, id)
			}
		}
		if len(dropped) > 0 {
			if err := t.saveAccounts(m); err != nil {
				return nil, err
			}
		}
		return map[string]any{"kept": kept, "dropped": dropped}, nil
	case "switchTo":
		if t.opts.UI.SwitchAccount == nil {
			return nil, errors.New("account switching is not supported here")
		}
		m, err := t.loadAccounts()
		if err != nil {
			return nil, err
		}
		key, err := resolveAccount(m, arg)
		if err != nil {
			return nil, err
		}
		a, ok := m[key]
		if !ok || a.Creds.Token == "" {
			return nil, fmt.Errorf("no usable saved account for %s", arg)
		}
		if err := switchable(t.checkAuth(ctx, a), a); err != nil {
			return nil, err
		}
		if _, err := t.accounts(ctx, "captureCurrent", ""); err != nil {
			return nil, err
		}
		// Only the app commits creds.json (its SwitchAccount saves and
		// reconnects). Checking the hosts here just refuses bad creds early.
		if err := slack.CheckCredsHosts(a.Creds); err != nil {
			return nil, err
		}
		t.opts.UI.SwitchAccount(a.Creds)
		return nil, nil
	case "addAccount":
		if t.opts.UI.SwitchAccount == nil {
			return nil, errors.New("account switching is not supported here")
		}
		if _, err := t.accounts(ctx, "captureCurrent", ""); err != nil {
			return nil, err
		}
		t.opts.UI.SwitchAccount(slack.Creds{}) // empty: show the sign-in screen
		return nil, nil
	}
	return nil, fmt.Errorf("accounts: unknown %q", op)
}

// checkAuth runs auth.test with a saved account's own token and cookie.
func (t *Taut) checkAuth(ctx context.Context, a storedAccount) string {
	c := a.Creds
	if c.Token == "" || c.Cookie == "" {
		return "invalid"
	}
	if c.Desktop() {
		// A desktop session's cookies rotate with every answer and only
		// its own Client follows them (and its DPoP binding): a one-off
		// check from here would send stale ones with the wrong identity.
		return "unknown"
	}
	base := strings.TrimSuffix(firstNonEmpty(c.TeamURL, "https://slack.com/"), "/") + "/api/auth.test"
	// A saved account's cookie only goes to slack.com (or the API origin
	// this session already talks to, as in tests).
	if !slack.CookieURL(base) && (t.app == nil || t.app.C == nil || !t.app.C.CredentialsOK(base)) {
		return "invalid"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base, strings.NewReader("token="+url.QueryEscape(c.Token)))
	if err != nil {
		return "unknown"
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	cookie := c.Cookie
	if !strings.Contains(cookie, "%") {
		cookie = url.QueryEscape(cookie)
	}
	// d only, never d-s: see slack.Client.cookieHeader.
	req.Header.Set("Cookie", "d="+cookie)
	slack.HonestHeaders(req.Header) // Clack's own User-Agent, as on every Slack request
	res, err := t.opts.Fetch(ctx, req)
	if err != nil {
		return "unknown"
	}
	defer res.Body.Close()
	var j struct {
		OK bool `json:"ok"`
	}
	if json.NewDecoder(res.Body).Decode(&j) != nil {
		return "unknown"
	}
	if j.OK {
		return "valid"
	}
	return "invalid"
}

// writeCreds saves creds owner-only like cmd/clack's creds.json (0600/0700,
// an owner-only ACL on Windows), and only for https slack.com hosts. Not on
// the switch path any more (the app's SwitchAccount commits creds.json);
// accounts_security_test.go pins it.
func writeCreds(path string, c slack.Creds) error {
	if err := slack.CheckCredsHosts(c); err != nil {
		return err
	}
	return slack.WriteCreds(path, c)
}
