package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Desktop-style sign-in (docs/DESKTOP-SIGNIN.md). The user signs in in their
// own browser, and Slack's page hands the desktop app a one-time slack://
// magic-login link. Clack trades that link for a session of its own with
// auth.loginMagicBulk, the way Slack desktop 4.53.276 does: Slack answers
// with a fresh d cookie (and lc) in Set-Cookie, minted for this client. The
// browser's cookie is never copied, so this session is Clack's alone.

// MagicTokenSet is one base domain's worth of magic-login tokens from a
// slack:// link.
type MagicTokenSet struct {
	Tokens       []string // as sent in magic_tokens (z-app-<TEAM>-<tok> for the classic form)
	BaseDomain   string   // host the exchange goes to, e.g. slack.com
	RequiresDPoP bool     // the link said dpop=1 (see dpop.go)
}

// SlackDesktopVersion is the Slack desktop release whose sign-in flow Clack
// follows (docs/DESKTOP-SIGNIN.md); the browser sign-in page takes it as v=.
// It is never part of Clack's User-Agent (ua.go).
const SlackDesktopVersion = "4.53.276"

// teamIDPattern is Slack desktop's team id pattern (module 66008 in
// 4.53.276: (E|T)[A-Z0-9]{8,50}). It is matched case-insensitively and
// upper-cased, as Slack does, because KDE's kde-open lowercases the host of
// slack://T…/magic-login/… links.
var classicMagic = regexp.MustCompile(`(?i)\b((?:E|T)[A-Z0-9]{8,50})/magic-login/([A-Za-z0-9_-]+)/?`)

// magicToken is what a token in a link may contain. Slack's own regex is
// [A-z0-9-] (which, as an ASCII range, also lets through [\]^_`); Clack
// allows letters, digits, '-' and '_' only, so a token can't smuggle
// anything into the query string.
var magicToken = regexp.MustCompile(`^[A-Za-z0-9_-]{1,512}$`)

// IsMagicLink reports whether raw is a slack:// sign-in link (either form)
// rather than a navigation deep link. It doesn't validate it: ParseMagicLink
// does.
func IsMagicLink(raw string) bool {
	raw = strings.TrimSpace(raw)
	if len(raw) < 8 || !strings.EqualFold(raw[:8], "slack://") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Host, "login-v2") || strings.Contains(strings.ToLower(u.Path), "/magic-login/")
}

// ErrNotMagicLink is returned by ParseMagicLink for anything that isn't a
// slack:// sign-in link.
var ErrNotMagicLink = errors.New("that isn't a Slack sign-in link; it should start with slack:// and contain magic-login or login-v2")

// ParseMagicLink reads both sign-in link shapes Slack desktop accepts:
//
//	slack://<TEAM>/magic-login/<token>[?host=<basedomain>][&dpop=1]
//	slack://login-v2/?0.host=<basedomain>&0.tokens=<a>_<b>&0.dpop=1&1.host=…
//
// Every base domain must be slack.com or a subdomain of it (CookieHost):
// the exchange's answer is a session cookie, and a link is untrusted input
// (anyone can send you one).
func ParseMagicLink(raw string) ([]MagicTokenSet, error) {
	raw = strings.TrimSpace(raw)
	if !IsMagicLink(raw) {
		return nil, ErrNotMagicLink
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, ErrNotMagicLink
	}
	q := u.Query()
	if strings.EqualFold(u.Host, "login-v2") {
		var sets []MagicTokenSet
		for i := 0; i < 16; i++ {
			p := strconv.Itoa(i) + "."
			host, toks := q.Get(p+"host"), q.Get(p+"tokens")
			if host == "" && toks == "" {
				break
			}
			if host == "" || toks == "" {
				return nil, fmt.Errorf("the sign-in link's token set %d is incomplete; copy the whole link again", i)
			}
			base, err := magicBase(host)
			if err != nil {
				return nil, err
			}
			var list []string
			for _, t := range strings.Split(toks, "_") {
				if t == "" {
					continue
				}
				if !magicToken.MatchString(t) {
					return nil, errors.New("the sign-in link has a malformed token; copy the whole link again")
				}
				list = append(list, t)
			}
			if len(list) == 0 {
				return nil, fmt.Errorf("the sign-in link's token set %d has no tokens", i)
			}
			sets = append(sets, MagicTokenSet{Tokens: list, BaseDomain: base, RequiresDPoP: q.Get(p+"dpop") == "1"})
		}
		if len(sets) == 0 {
			return nil, errors.New("the sign-in link has no tokens; copy the whole link again")
		}
		return sets, nil
	}
	// Classic form. Slack matches the regex against the whole URL; the team
	// id is the URL's host here, which Go (like KDE) has lower-cased.
	m := classicMagic.FindAllStringSubmatch(u.Host+u.Path, -1)
	if len(m) == 0 {
		return nil, errors.New("couldn't read the team and token from the sign-in link; copy the whole link again")
	}
	base, err := magicBase(q.Get("host"))
	if err != nil {
		return nil, err
	}
	set := MagicTokenSet{BaseDomain: base, RequiresDPoP: q.Get("dpop") == "1"}
	for _, x := range m {
		if !magicToken.MatchString(x[2]) {
			return nil, errors.New("the sign-in link has a malformed token; copy the whole link again")
		}
		set.Tokens = append(set.Tokens, "z-app-"+strings.ToUpper(x[1])+"-"+x[2])
	}
	return []MagicTokenSet{set}, nil
}

// magicBase validates a link's host= value. Empty means slack.com, Slack
// desktop's default (commercial) environment.
func magicBase(h string) (string, error) {
	if h == "" {
		return "slack.com", nil
	}
	n, ok := normHost(h)
	if !ok || !CookieHost(n) {
		return "", fmt.Errorf("refusing a sign-in link for %q: Clack only signs in to slack.com", Redact(h))
	}
	return n, nil
}

// MagicConfig is optional context for LoginMagic.
type MagicConfig struct {
	// DPoPDir is where DPoP keys live (next to creds.json), one per sign-in
	// (dpop_account.go). A link that asks for DPoP fails to sign in without one.
	DPoPDir string
}

// Sign-in failures the sign-in card has a few words for (errors.Is). The
// errors themselves keep their whole text, for clack login and the log.
var (
	// ErrMagicLinkUsed: Slack refused the link as expired or already used.
	ErrMagicLinkUsed = errors.New("sign-in link expired or already used")
	// ErrSlackUnreachable: the sign-in request got no answer from Slack.
	ErrSlackUnreachable = errors.New("couldn't reach Slack")
	// ErrSessionRejected: Slack answered that the pasted token and cookie
	// aren't a session.
	ErrSessionRejected = errors.New("Slack rejected the token and cookie")
)

// kindError is err, also matching kind with errors.Is; its text is err's.
type kindError struct{ err, kind error }

func (e *kindError) Error() string   { return e.err.Error() }
func (e *kindError) Unwrap() []error { return []error{e.err, e.kind} }

// MagicRedirectError means a workspace wants the browser to finish signing in
// (SSO/SAML): Slack answered with auth_redir instead of a session.
type MagicRedirectError struct {
	URL string // https on a Slack host, or "" if Slack's URL wasn't
}

func (e *MagicRedirectError) Error() string {
	if e.URL == "" {
		return "that workspace needs you to finish signing in in your browser (single sign-on). Sign in there, then copy the new slack:// link"
	}
	return "that workspace needs you to finish signing in in your browser (single sign-on): open " + e.URL + " , sign in, then copy the new slack:// link"
}

// magicTransport is the transport LoginMagic's own client uses (nil: a
// fresh one). Tests point it at an httptest server.
var magicTransport http.RoundTripper

// magicClient is the sign-in exchange's own client: its own cookie jar,
// the API transport (newTransport: OpenSSL ClientHello, HTTP/1.1).
func magicClient(jar http.CookieJar) *http.Client {
	tr := magicTransport
	if tr == nil {
		tr = newTransport()
	}
	return &http.Client{Jar: jar, Transport: honestTransport{tr}, Timeout: magicTimeout, CheckRedirect: magicRedirect}
}

// magicTimeout bounds each request of the sign-in exchange.
const magicTimeout = 30 * time.Second

// magicResult is one entry of auth.loginMagicBulk's token_results, with the
// fields Slack desktop reads (main.bundle.cjs @952921 onwards).
type magicResult struct {
	Team *struct {
		ID   string `json:"id"`
		URL  string `json:"url"`
		Name string `json:"name"`
	} `json:"team"`
	AuthRedir string          `json:"auth_redir"`
	Redir     string          `json:"redir"`
	Reason    string          `json:"reason"`
	User      json.RawMessage `json:"user"`
	// Token/APIToken: not read by Slack desktop and not seen in the
	// evidence. If Slack ever includes one, it saves loading the boot page.
	Token    string `json:"token"`
	APIToken string `json:"api_token"`
}

// LoginMagic trades the link's tokens for Clack's own session. For each
// token set it GETs https://<base>/api/auth.loginMagicBulk?magic_tokens=…&ssb=1
// with a dedicated client and cookie jar (Slack desktop's request, but with
// Clack's own User-Agent, ua.go, and a DPoP binding proof when the set asks
// for one), keeps the
// cookies Slack vends, then finds the session's xoxc token (bootToken) and
// checks it with auth.test. The returned Creds hold only what Slack issued
// to this client: no cookie or token from the browser.
func LoginMagic(ctx context.Context, sets []MagicTokenSet, cfg MagicConfig) (out Creds, err error) {
	if len(sets) == 0 {
		return Creds{}, errors.New("the sign-in link has no tokens")
	}
	// Every DPoP key this sign-in saved. A failed sign-in deletes them all;
	// a successful one keeps only the key of the session it returns.
	var made []*dpopKey
	var keep *dpopKey
	defer func() {
		for _, k := range made {
			if err != nil || k != keep {
				k.discard()
			}
		}
	}()
	jar, _ := cookiejar.New(nil)
	hc := magicClient(jar)
	var (
		res     *magicResult
		resBase string
		dpop    *dpopKey
	)
	for _, s := range sets {
		if _, err := magicBase(s.BaseDomain); err != nil || s.BaseDomain == "" {
			return Creds{}, fmt.Errorf("refusing a sign-in link for %q: Clack only signs in to slack.com", Redact(s.BaseDomain))
		}
		if len(s.Tokens) == 0 {
			return Creds{}, errors.New("the sign-in link has no tokens")
		}
		for _, t := range s.Tokens {
			// already checked by ParseMagicLink; they go into the URL unescaped,
			// as Slack desktop sends them
			if !magicToken.MatchString(t) {
				return Creds{}, errors.New("the sign-in link has a malformed token; copy the whole link again")
			}
		}
		var key *dpopKey
		if s.RequiresDPoP && cfg.DPoPDir == "" {
			return Creds{}, errors.New("this sign-in link asks for a DPoP key, and Clack has nowhere to keep one (no config directory)")
		}
		if s.RequiresDPoP {
			k, err := newAccountDPoPKey(cfg.DPoPDir, s.BaseDomain)
			if err != nil {
				return Creds{}, fmt.Errorf("couldn't set up the DPoP key Slack asked for: %w", err)
			}
			made = append(made, k)
			key = k
		}
		r, err := magicExchange(ctx, hc, s, key)
		if err != nil {
			return Creds{}, err
		}
		if res == nil && r != nil {
			res, resBase, dpop = r, s.BaseDomain, key
		}
	}
	if res == nil {
		return Creds{}, errors.New("Slack accepted the link but didn't say which workspace it signed in to; get a new link and try again")
	}
	cookies := jarCookies(jar, "https://"+resBase+"/", res.Team.URL)
	d := cookieValue(cookies, "d")
	if d == "" {
		return Creds{}, errors.New("Slack accepted the link but didn't give Clack a session cookie; get a new link and try again")
	}
	c := Creds{
		Session: SessionDesktop, Cookie: d, TeamURL: res.Team.URL, Team: res.Team.ID,
	}
	if dpop != nil {
		c.DPoP = dpop.ref
		keep = dpop
	}
	c.Cookies = encodeCookies(withoutCookie(cookies, "d")) // d lives in Cookie
	sess := &magicSession{hc: hc, dpop: dpop}
	var toks pageTokens
	for _, t := range []string{res.Token, res.APIToken} {
		if strings.HasPrefix(t, "xoxc-") {
			toks.Team = append(toks.Team, t)
		}
	}
	if len(toks.Team) == 0 {
		var err error
		if toks, err = sess.bootTokens(ctx, res.Team.ID); err != nil {
			return Creds{}, err
		}
	}
	if err := sess.fillFromAuthTest(ctx, &c, toks); err != nil {
		return Creds{}, err
	}
	// The cookies again: the token page and auth.test may have rotated them.
	all := jarCookies(jar, "https://"+resBase+"/", c.TeamURL, c.EnterpriseURL)
	if v := cookieValue(all, "d"); v != "" {
		c.Cookie = v
	}
	c.Cookies = encodeCookies(withoutCookie(all, "d"))
	return c, nil
}

// magicRedirect follows redirects only within https slack.com. The
// exchange's own client carries the newly vended session, so a hop
// anywhere else is refused outright.
func magicRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("slack: stopped after 10 redirects")
	}
	if !cookieURL(req.URL) {
		return fmt.Errorf("slack: refusing redirect off Slack to %q", req.URL.Hostname())
	}
	if bannedPage(req.URL) {
		return errors.New("slack: Slack redirected sign-in to its /ssb/redirect page (or a path a server could read as it), which Clack never loads with a session cookie (docs/SIGNOUT-AUDIT.md)")
	}
	return nil
}

// bannedPage reports whether u is a team's /ssb/redirect page, which Clack
// never loads with a session cookie, even when a redirect points there. The
// path is read every way plainPath reads it. A path plainPath refuses (a
// dot segment however it is encoded, a byte that could decode to a dot or
// a separator) counts as banned. Otherwise each form a normalising server
// reads (readForms: as sent, after each decode up to maxDecodes, and
// NFKC-normalised, so a fullwidth slash U+FF0F or a fullwidth percent
// U+FF05 that decodes to one is folded) is compared lower-cased, split on
// '/' and '\', with ";…" segment parameters cut and empty segments
// dropped: /ssb//redirect, /ssb;x/redirect, /ssb/%252fredirect,
// /ssb/%2572edirect, /%2573sb/redirect and /ssb%EF%BC%852fredirect are all
// the page.
func bannedPage(u *url.URL) bool {
	if !plainPath(u) {
		return true
	}
	forms, _ := readForms(u) // ok: plainPath already checked it
	for _, f := range forms {
		if strings.HasPrefix("/"+strings.Join(pathSegments(f), "/"), "/ssb/redirect") {
			return true
		}
	}
	return false
}

// BannedPage is bannedPage for requests outside this package that carry a
// session cookie or token, such as a Taut plugin's fetch.
func BannedPage(u *url.URL) bool { return u != nil && bannedPage(u) }

func magicExchange(ctx context.Context, hc *http.Client, s MagicTokenSet, key *dpopKey) (*magicResult, error) {
	u := "https://" + s.BaseDomain + "/api/auth.loginMagicBulk?magic_tokens=" + strings.Join(s.Tokens, ",") + "&ssb=1"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, scrubErr(err)
	}
	HonestHeaders(req.Header)
	if key != nil {
		// The binding proof carries the public key (Slack desktop passes it
		// to loadURL as an extra header; main.bundle.cjs @952921).
		p, err := key.proof(http.MethodGet, req.URL, false)
		if err != nil {
			return nil, &DPoPError{Reason: "Clack couldn't sign the binding proof (" + err.Error() + ")"}
		}
		req.Header.Set("Dpop", p)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, &kindError{fmt.Errorf("couldn't reach Slack to finish signing in: %w", scrubErr(err)), ErrSlackUnreachable}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if err != nil {
		return nil, scrubErr(err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Slack answered the sign-in link with HTTP %d; get a new link and try again", resp.StatusCode)
	}
	var j struct {
		OK           bool                   `json:"ok"`
		Error        string                 `json:"error"`
		TokenResults map[string]magicResult `json:"token_results"`
	}
	if err := json.Unmarshal(body, &j); err != nil {
		return nil, errors.New("Slack's answer to the sign-in link wasn't JSON; get a new link and try again")
	}
	if !j.OK {
		return nil, magicError(j.Error)
	}
	ids := make([]string, 0, len(j.TokenResults))
	for id := range j.TokenResults {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	// Slack desktop: any auth_redir wins (the browser has to finish), else
	// the first result with a team URL.
	for _, id := range ids {
		if r := j.TokenResults[id]; r.AuthRedir != "" {
			e := &MagicRedirectError{}
			if p, err := url.Parse(r.AuthRedir); err == nil && p.Scheme == "https" && slackOwnedURL(p) {
				e.URL = p.String()
			}
			return nil, e
		}
	}
	for _, id := range ids {
		r := j.TokenResults[id]
		if r.Team != nil && r.Team.URL != "" {
			if !slackURL(r.Team.URL, "https") {
				return nil, fmt.Errorf("refusing to sign in to %q: not an https slack.com address", Redact(r.Team.URL))
			}
			if !strings.HasSuffix(r.Team.URL, "/") {
				r.Team.URL += "/"
			}
			return &r, nil
		}
	}
	for _, id := range ids {
		if r := j.TokenResults[id]; r.Reason != "" {
			return nil, magicError(r.Reason)
		}
	}
	return nil, nil
}

// magicError turns an exchange failure code into something to act on.
func magicError(code string) error {
	switch {
	case code == "":
		return errors.New("Slack didn't accept the sign-in link; get a new one and try again")
	case strings.Contains(code, "expired"), strings.Contains(code, "invalid"), strings.Contains(code, "used"), code == "not_found":
		return &kindError{fmt.Errorf("that sign-in link has expired or was already used (%s). Links work once and only for a few minutes: get a new one", code), ErrMagicLinkUsed}
	}
	return fmt.Errorf("Slack didn't accept the sign-in link (%s); get a new one and try again", code)
}

// magicSession is the sign-in exchange's client after the cookies landed.
type magicSession struct {
	hc   *http.Client
	dpop *dpopKey
	// cookie, when set, is the only cookie sent (as "d=…"), for a client
	// with no jar: the cookie-only sign-in (cookie_signin.go) sends the
	// pasted d and nothing else, and keeps nothing Slack sets
	cookie string
}

func (s *magicSession) do(req *http.Request) (*http.Response, error) {
	if s.cookie != "" {
		req.Header.Set("Cookie", "d="+s.cookie)
	}
	if s.dpop != nil && dpopApplies(req) {
		p, err := s.dpop.proof(req.Method, req.URL, false)
		if err != nil {
			return nil, &DPoPError{Reason: "Clack couldn't sign a proof (" + err.Error() + ")"}
		}
		req.Header.Set("Dpop", p)
	}
	resp, err := s.hc.Do(req)
	if err == nil && s.dpop != nil && resp.StatusCode == http.StatusUnauthorized &&
		strings.Contains(strings.ToLower(resp.Header.Get("WWW-Authenticate")), "dpop") {
		resp.Body.Close()
		return nil, &DPoPError{Reason: "Slack rejected its proof while signing in (HTTP 401)"}
	}
	return resp, err
}

// authPage is the hidden page Slack's web client loads, with nothing but the
// session cookie, to learn the session's tokens ("auth_fetch" then
// "lc_ingest" in its beacons). Slack desktop's window runs that same web
// client, so after the exchange this is how its session gets a token.
// Observed live on 2026-11-08 with a freshly vended session in a clean
// browser: the page sets sessionStorage.incomingConfig to the same
// {"teams": {id: {id, url, domain, token, …}}} map Slack keeps in
// localStorage.localConfig_v2; Grid adds enterprise_api_token.
func authPage(teamID string) string {
	return "https://app.slack.com/auth?app=client&return_to=" + url.QueryEscape("/client/"+teamID) + "&teams=&iframe=1"
}

// incomingConfigRe finds the start of the config object on authPage.
var incomingConfigRe = regexp.MustCompile(`incomingConfig\s*=\s*JSON\.stringify\(`)

// bootTokens loads authPage with this session's cookie and Clack's own
// User-Agent, over the API transport (tlsfp's recorded OpenSSL
// ClientHello: never Go's crypto/tls hello, the real sign-out cause,
// docs/SIGNOUT-AUDIT.md), and returns the xoxc tokens it hands out:
// teamID's workspace token first (or, teamID empty, the one on host, the
// workspace the user named), then the org (E) token. The cookie is the
// freshly vended one after a magic link, or the d cookie pasted under
// Advanced (cookie_signin.go). It is the one Slack web page Clack loads
// with a session cookie. No other page is tried, in particular never
// <team>/ssb/redirect (bannedPage).
func (s *magicSession) bootTokens(ctx context.Context, teamID string) (pageTokens, error) {
	return s.bootTokensFor(ctx, teamID, "")
}

// errNoPageTokens: the token page answered without a token (a cookie
// Slack doesn't take gets its sign-in page instead).
var errNoPageTokens = errors.New("Slack's token page had no tokens")

func (s *magicSession) bootTokensFor(ctx context.Context, teamID, host string) (pageTokens, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, authPage(teamID), nil)
	if err != nil {
		return pageTokens{}, scrubErr(err)
	}
	HonestHeaders(req.Header)
	resp, err := s.do(req)
	if err != nil {
		return pageTokens{}, &kindError{fmt.Errorf("Clack has a session cookie but couldn't load Slack's token page (app.slack.com/auth): %w", scrubErr(err)), ErrSlackUnreachable}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	if err != nil {
		return pageTokens{}, scrubErr(err)
	}
	toks := parseIncomingConfigFor(b, teamID, host)
	if len(toks.Team) == 0 {
		return pageTokens{}, &kindError{fmt.Errorf("Slack's token page (app.slack.com/auth, HTTP %d) had no tokens for this session cookie, so Clack has no token to call Slack with. "+
			"Clack doesn't try any other page", resp.StatusCode), errNoPageTokens}
	}
	return toks, nil
}

// pageTokens is what the token page hands a session: workspace token(s),
// teamID's first, and the org's token and address on Grid.
type pageTokens struct {
	Team    []string
	TeamURL string // Team[0]'s address, when the page gave an https slack.com one
	Org     string
	OrgURL  string
	// Orgs holds every Enterprise Grid org (E…) entry seen on the page, so
	// fillFromAuthTest / signInCookie can pick the org that matches
	// auth.test's enterprise_id when a session spans more than one org.
	Orgs map[string]orgTokens
}

type orgTokens struct {
	Token string
	URL   string
}

var domainLabelRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// enterpriseURLFromDomain builds https://<domain>.enterprise.slack.com/ when
// domain is a plain DNS label, else "".
func enterpriseURLFromDomain(domain string) string {
	d := strings.ToLower(strings.TrimSpace(domain))
	if !domainLabelRe.MatchString(d) {
		return ""
	}
	return "https://" + d + ".enterprise.slack.com/"
}

// orgFor returns the org token and URL for enterpriseID: the matching E… entry
// when known, else the single/fallback org parsed alongside Team[0].
func (p pageTokens) orgFor(enterpriseID string) (tok, u string) {
	if enterpriseID != "" && len(p.Orgs) > 0 {
		if o, ok := p.Orgs[strings.ToUpper(enterpriseID)]; ok {
			tok, u = o.Token, o.URL
		}
	}
	if tok == "" {
		tok = p.Org
	}
	if u == "" {
		u = p.OrgURL
	}
	return tok, u
}

// parseIncomingConfig reads the teams map from authPage's
// "incomingConfig = JSON.stringify({...})". Only xoxc- tokens count, and an
// org address only on an https enterprise.slack.com host.
func parseIncomingConfig(page []byte, teamID string) pageTokens {
	return parseIncomingConfigFor(page, teamID, "")
}

// parseIncomingConfigFor is parseIncomingConfig, with the workspace on
// host first when teamID is empty.
func parseIncomingConfigFor(page []byte, teamID, host string) pageTokens {
	var out pageTokens
	loc := incomingConfigRe.FindIndex(page)
	if loc == nil {
		return out
	}
	var cfg struct {
		Teams map[string]struct {
			ID               string `json:"id"`
			URL              string `json:"url"`
			Token            string `json:"token"`
			Enterprise       string `json:"enterprise_api_token"`
			EnterpriseID     string `json:"enterprise_id"`
			EnterpriseDomain string `json:"enterprise_domain"`
		} `json:"teams"`
	}
	if err := json.NewDecoder(bytes.NewReader(page[loc[1]:])).Decode(&cfg); err != nil {
		return out
	}
	keys := make([]string, 0, len(cfg.Teams))
	for k := range cfg.Teams {
		keys = append(keys, k)
	}
	sort.Strings(keys) // map order is random; keep the choice stable

	type teamEntry struct {
		id, url, token     string
		entID, entTok, ent string
	}
	var orgOrder []string
	orgs := map[string]orgTokens{}
	var teams []teamEntry
	wantOrg := ""
	if strings.HasPrefix(strings.ToUpper(teamID), "E") {
		wantOrg = strings.ToUpper(teamID)
	}
	for _, k := range keys {
		t := cfg.Teams[k]
		id := t.ID
		if id == "" {
			id = k
		}
		if strings.HasPrefix(id, "E") {
			uid := strings.ToUpper(id)
			o := orgs[uid]
			if strings.HasPrefix(t.Token, "xoxc-") && o.Token == "" {
				o.Token = t.Token
			}
			if slackURL(t.URL, "https") && strings.Contains(strings.ToLower(t.URL), ".enterprise.slack.com") && o.URL == "" {
				o.URL = strings.TrimSuffix(t.URL, "/") + "/"
			}
			if _, seen := orgs[uid]; !seen {
				orgOrder = append(orgOrder, uid)
			}
			orgs[uid] = o
			if wantOrg == "" && host != "" && o.URL != "" && strings.EqualFold(urlHost(o.URL), host) {
				wantOrg = uid
			}
			continue
		}
		if strings.HasPrefix(t.Token, "xoxc-") {
			u := ""
			if slackURL(t.URL, "https") {
				u = strings.TrimSuffix(t.URL, "/") + "/"
			}
			e := teamEntry{
				id: id, url: u, token: t.Token,
				entID: strings.ToUpper(strings.TrimSpace(t.EnterpriseID)),
				ent:   enterpriseURLFromDomain(t.EnterpriseDomain),
			}
			if strings.HasPrefix(t.Enterprise, "xoxc-") {
				e.entTok = t.Enterprise
			}
			if e.entID != "" && (e.entTok != "" || e.ent != "") {
				o := orgs[e.entID]
				if o.Token == "" && e.entTok != "" {
					o.Token = e.entTok
				}
				if o.URL == "" && e.ent != "" {
					o.URL = e.ent
				}
				if _, seen := orgs[e.entID]; !seen {
					orgOrder = append(orgOrder, e.entID)
				}
				orgs[e.entID] = o
			}
			teams = append(teams, e)
		} else if strings.HasPrefix(t.Enterprise, "xoxc-") && out.Org == "" {
			out.Org = t.Enterprise
		}
	}
	var first, others []teamEntry
	for _, e := range teams {
		matched := (teamID != "" && !strings.HasPrefix(strings.ToUpper(teamID), "E") && strings.EqualFold(e.id, teamID)) ||
			(wantOrg != "" && e.entID != "" && strings.EqualFold(e.entID, wantOrg)) ||
			(teamID == "" && host != "" && e.url != "" && strings.EqualFold(urlHost(e.url), host))
		if matched {
			first = append(first, e)
		} else {
			others = append(others, e)
		}
	}
	ordered := append(first, others...)
	for _, e := range ordered {
		out.Team = append(out.Team, e.token)
	}
	if len(ordered) > 0 {
		chosen := ordered[0]
		out.TeamURL = chosen.url
		entID := chosen.entID
		if entID == "" {
			entID = wantOrg
		}
		if entID != "" {
			if o, ok := orgs[entID]; ok {
				out.Org, out.OrgURL = o.Token, o.URL
			}
		}
		if out.Org == "" && chosen.entTok != "" {
			out.Org = chosen.entTok
		}
		if out.OrgURL == "" && chosen.ent != "" {
			out.OrgURL = chosen.ent
		}
	}
	if out.Org == "" || out.OrgURL == "" {
		for _, uid := range orgOrder {
			o := orgs[uid]
			if out.Org == "" && o.Token != "" {
				out.Org = o.Token
			}
			if out.OrgURL == "" && o.URL != "" {
				out.OrgURL = o.URL
			}
		}
	}
	if out.Org == "" {
		for _, e := range ordered {
			if e.entTok != "" {
				out.Org = e.entTok
				break
			}
		}
	}
	if out.OrgURL == "" {
		for _, e := range ordered {
			if e.ent != "" {
				out.OrgURL = e.ent
				break
			}
		}
	}
	if len(orgs) > 0 {
		out.Orgs = orgs
	}
	return out
}

// urlHost is u's host name, lower-cased ("" if u doesn't parse).
func urlHost(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return strings.ToLower(p.Hostname())
}

// fillFromAuthTest checks the workspace token with one auth.test on the team
// host and fills in the ids. The org token is never sent to auth.test: every
// Grid sign-out so far, this live test's included (docs/DESKTOP-SIGNIN.md),
// followed an auth.test with the org token on the workspace host, and Slack's
// own client never makes that call. The workspace's auth.test names the org.
func (s *magicSession) fillFromAuthTest(ctx context.Context, c *Creds, pt pageTokens) error {
	if len(pt.Team) == 0 {
		return errors.New("Clack got its own Slack session, but only for the org, not a workspace. Sign in to a workspace in the browser and get a new link")
	}
	testURL := c.TeamURL
	if pt.TeamURL != "" && (strings.HasPrefix(strings.ToUpper(c.Team), "E") || strings.Contains(strings.ToLower(testURL), ".enterprise.slack.com")) {
		testURL = pt.TeamURL
	}
	a, err := s.authTest(ctx, testURL, pt.Team[0])
	if err != nil {
		return err
	}
	if strings.HasPrefix(a.TeamID, "E") {
		return errors.New("Slack's token page gave the org token where the workspace token should be; get a new link and try again")
	}
	c.Token, c.Team, c.UserID, c.EnterpriseID = pt.Team[0], a.TeamID, a.UserID, a.EnterpriseID
	if slackURL(a.URL, "https") {
		c.TeamURL = a.URL
	} else if pt.TeamURL != "" && strings.Contains(strings.ToLower(c.TeamURL), ".enterprise.slack.com") {
		c.TeamURL = pt.TeamURL
	}
	if orgTok, orgURL := pt.orgFor(a.EnterpriseID); orgTok != "" && a.EnterpriseID != "" && orgURL != "" {
		c.EnterpriseToken, c.EnterpriseURL = orgTok, orgURL
	}
	return nil
}

func (s *magicSession) authTest(ctx context.Context, teamURL, tok string) (*AuthInfo, error) {
	u := strings.TrimSuffix(teamURL, "/") + "/api/auth.test"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(url.Values{"token": {tok}}.Encode()))
	if err != nil {
		return nil, scrubErr(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	HonestHeaders(req.Header)
	resp, err := s.do(req)
	if err != nil {
		return nil, scrubErr(err)
	}
	defer resp.Body.Close()
	var a struct {
		AuthInfo
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a); err != nil {
		return nil, fmt.Errorf("auth.test: http %d", resp.StatusCode)
	}
	if !a.OK {
		return nil, fmt.Errorf("Slack rejected the new session's token: %s", a.Error)
	}
	return &a.AuthInfo, nil
}

// jarCookies lists the cookies the jar would send to each of urls (by name,
// first wins), so host-only cookies of the team host are kept too.
func jarCookies(jar http.CookieJar, urls ...string) []StoredCookie {
	var out []StoredCookie
	seen := map[string]bool{}
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || raw == "" {
			continue
		}
		for _, k := range jar.Cookies(u) {
			if !seen[k.Name] {
				seen[k.Name] = true
				out = append(out, StoredCookie{Name: k.Name, Value: k.Value})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func cookieValue(cs []StoredCookie, name string) string {
	for _, k := range cs {
		if k.Name == name {
			return k.Value
		}
	}
	return ""
}

func withoutCookie(cs []StoredCookie, name string) []StoredCookie {
	out := cs[:0:0]
	for _, k := range cs {
		if k.Name != name {
			out = append(out, k)
		}
	}
	return out
}
