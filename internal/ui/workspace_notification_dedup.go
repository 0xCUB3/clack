package ui

import (
	"slices"
	"sync"

	"github.com/some-du6e/clack/internal/core"
)

// Grid notification ownership and duplicate suppression. Pure decision
// logic plus an in-memory ledger shared by foreground and background
// notification paths (backend.go, notify_threads.go, notify_saved.go,
// background_notifications.go, background_events.go).
//
// Order of a decision, for one signed-in account's view of one message:
//
//  1. The account's own rules decide Eligible (mute, DND, level, on screen,
//     push pref). An ineligible account never suppresses another account.
//  2. ShouldShow applies ownership. It only suppresses when another
//     eligible account of the same person has access to the channel and
//     ranks as its owner. Unknown ownership shows.
//  3. Only then does the ledger claim the entry (Admit). A claim made
//     before eligibility would block a notification nobody showed.
//
// What comes from Slack, and what is Clack's own policy:
//
//   - Access. A workspace may show a channel only when the channel's team
//     fields list it: context_team_id, conversation_host_id, or
//     internal_team_ids. This follows docs/NOTIFY-RULES.md rule 24 (another
//     workspace's channel) and rule 17 (an org channel another signed-in
//     workspace of the org shows). Slack's exact predicate
//     (shouldSuppressOrgChannel) is not in this repo and has not been
//     verified against it.
//   - Owner. When several of one person's eligible workspaces have access,
//     the owner is chosen by the host, then the context team, then the
//     other internal teams, ties broken by team and user ID. This order is
//     Clack's policy. The docs don't say which workspace Slack shows.
//   - Dedup. A recipient's shown notifications are remembered per channel
//     and ts, across that recipient's workspaces, bounded per recipient
//     (LedgerLimit, the size of Clack's own shown list, noteShownMax).
//     This is Clack's design, not a Slack rule.
//
// Cross-user suppression never happens. Ownership and dedup only look at
// candidates whose Recipient is the same person.

// WorkspaceAccountFor derives the notification dedup identity of core c from
// its credentials and self user (including EnterpriseUser on Enterprise Grid).
func WorkspaceAccountFor(c *core.App) WorkspaceAccount {
	if c == nil {
		return WorkspaceAccount{}
	}
	var acct WorkspaceAccount
	if c.C != nil {
		cr := c.C.SessionCreds()
		acct.Enterprise = cr.EnterpriseID
		acct.Team = cr.Team
		acct.User = cr.UserID
	}
	if c.S != nil {
		c.S.RLock()
		if acct.Team == "" {
			acct.Team = c.S.TeamID
		}
		if acct.User == "" {
			acct.User = c.S.Self.ID
		}
		if eu := c.S.Self.EnterpriseUser; eu != nil {
			if acct.Enterprise == "" {
				acct.Enterprise = eu.EnterpriseID
			}
			acct.EnterpriseUser = eu.ID
		}
		c.S.RUnlock()
	}
	return acct
}

// channelTeamsFor reads channel chID's Grid team metadata from c's store.
func channelTeamsFor(c *core.App, chID string) ChannelTeams {
	if c == nil || c.S == nil || chID == "" {
		return ChannelTeams{}
	}
	conv, ok := c.S.Conv(chID)
	if !ok {
		return ChannelTeams{}
	}
	return ChannelTeams{
		Context:  conv.ContextTeamID,
		Host:     conv.ConversationHostID,
		Internal: conv.InternalTeamIDs,
	}
}

// LedgerLimit is how many shown notifications one recipient's ledger keeps.
const LedgerLimit = 100

// WorkspaceAccount is one signed-in workspace session. Enterprise is
// enterprise_id ("" outside Enterprise Grid), Team the team ID, User the
// workspace user ID (a per-team ID), and EnterpriseUser the enterprise user
// ID (enterprise_user.id) when Slack sent one.
type WorkspaceAccount struct {
	Enterprise     string
	Team           string
	User           string
	EnterpriseUser string
}

// Recipient is the person a notification is for. With an enterprise user ID
// it is that one enterprise user, so one person's workspaces of a Grid share
// it. Without one it is the single workspace account, which never merges
// two accounts. The zero Recipient is invalid.
type Recipient struct {
	Enterprise string
	subject    string
}

// Recipient returns the account's recipient, and false when the account has
// no identity to use (no enterprise user ID, and no team and user).
func (a WorkspaceAccount) Recipient() (Recipient, bool) {
	if a.EnterpriseUser != "" {
		return Recipient{Enterprise: a.Enterprise, subject: "enterprise_user:" + a.EnterpriseUser}, true
	}
	if a.Team != "" && a.User != "" {
		return Recipient{Enterprise: a.Enterprise, subject: "account:" + a.Team + "/" + a.User}, true
	}
	return Recipient{}, false
}

// ChannelTeams are the team fields a channel carries: context_team_id (the
// workspace the channel belongs to), conversation_host_id (the host, which
// may be an enterprise ID rather than a team), and internal_team_ids (the
// org workspaces with access).
type ChannelTeams struct {
	Context  string
	Host     string
	Internal []string
}

// Known reports whether the channel carries any team field. DMs and
// conversations without metadata don't, so no ownership is decided for them.
func (c ChannelTeams) Known() bool {
	return c.Context != "" || c.Host != "" || len(c.Internal) > 0
}

// ownerRank is the position of team in the owner order: 0 for the host, 1
// for the context team, 2 for another internal team. ok is false when the
// team has no access to the channel.
func (c ChannelTeams) ownerRank(team string) (rank int, ok bool) {
	switch {
	case team == "":
		return 0, false
	case team == c.Host:
		return 0, true
	case team == c.Context:
		return 1, true
	case slices.Contains(c.Internal, team):
		return 2, true
	}
	return 0, false
}

// Candidate is one signed-in account's view of a message: the account, and
// whether its own rules (mute, DND, level, on screen, push pref) would show
// the message. Eligible is decided by the caller, before ownership.
type Candidate struct {
	Account  WorkspaceAccount
	Eligible bool
}

// ownerBefore orders two owner candidates: lower rank first, then the lower
// team, enterprise and user IDs.
func ownerBefore(a WorkspaceAccount, ar int, b WorkspaceAccount, br int) bool {
	if ar != br {
		return ar < br
	}
	if a.Team != b.Team {
		return a.Team < b.Team
	}
	if a.Enterprise != b.Enterprise {
		return a.Enterprise < b.Enterprise
	}
	return a.User < b.User
}

// ShouldShow reports whether self should show the message, given the other
// signed-in candidates (self may be in others too, and it's harmless). It
// never suppresses on missing data:
//
//   - self not eligible: false.
//   - self without a recipient, outside Grid (Enterprise ""), or with no
//     team metadata on the channel (a DM, say): true. No owner is decided.
//   - otherwise, among eligible candidates of self's recipient with access
//     to the channel, the owner is the one ordered first. If there is none,
//     self shows: nobody else is going to. If the owner is another account,
//     self is suppressed.
//
// The owner is only chosen among eligible candidates, so a muted or DND
// primary can't cause a notification to be lost. Candidates of another
// recipient are ignored. ShouldShow doesn't record anything; use Admit for
// the claim.
func ShouldShow(self Candidate, others []Candidate, ch ChannelTeams) bool {
	if !self.Eligible {
		return false
	}
	me, ok := self.Account.Recipient()
	if !ok || self.Account.Enterprise == "" || !ch.Known() {
		return true
	}
	var owner WorkspaceAccount
	ownerRank, found := 0, false
	consider := func(c Candidate) {
		if !c.Eligible {
			return
		}
		if r, ok := c.Account.Recipient(); !ok || r != me {
			return
		}
		rank, ok := ch.ownerRank(c.Account.Team)
		if !ok {
			return
		}
		if !found || ownerBefore(c.Account, rank, owner, ownerRank) {
			owner, ownerRank, found = c.Account, rank, true
		}
	}
	consider(self)
	for _, o := range others {
		consider(o)
	}
	if !found {
		return true
	}
	return owner == self.Account
}

// HandOff reports whether a notification shown through from still counts as
// shown after switching to to. It does only when both accounts belong to the
// same recipient. The Ledger is keyed by recipient, so a switch between one
// person's workspaces keeps its entries, and a switch to another person's
// account never does.
func HandOff(from, to WorkspaceAccount) bool {
	rf, okf := from.Recipient()
	rt, okt := to.Recipient()
	return okf && okt && rf == rt
}

// Ledger remembers the notifications each recipient has been shown, so one
// message that reaches a person through several of their workspaces shows
// once. Each recipient keeps at most its limit of entries, and the oldest is
// dropped first. Each entry remembers the account that claimed it, so
// PurgeAccount can remove one workspace's claims. Entries of one recipient
// never affect another's. Safe for concurrent use. Make one with NewLedger.
type Ledger struct {
	mu    sync.Mutex
	limit int
	by    map[Recipient]*shownSet
}

type shownRef struct {
	channel string
	ts      string
}

type shownEntry struct {
	ref shownRef
	by  WorkspaceAccount
}

type shownSet struct {
	seen  map[shownRef]WorkspaceAccount
	order []shownEntry // oldest first
}

// NewLedger returns an empty ledger that keeps up to limit entries per
// recipient. A limit below 1 becomes LedgerLimit.
func NewLedger(limit int) *Ledger {
	if limit < 1 {
		limit = LedgerLimit
	}
	return &Ledger{limit: limit, by: make(map[Recipient]*shownSet)}
}

// Claim records that account a showed the notification for channel and ts,
// and reports whether that's new. false means it was already shown, so it
// must be suppressed. Claim is atomic: when several goroutines claim the
// same entry, exactly one gets true. An account without an identity, or a
// missing channel or ts, can't be deduplicated: Claim returns true and
// records nothing (Slack keys such a notification by its clock, so it never
// repeats; noteShownKey).
func (l *Ledger) Claim(a WorkspaceAccount, channel, ts string) bool {
	r, ok := a.Recipient()
	if !ok || channel == "" || ts == "" {
		return true
	}
	ref := shownRef{channel, ts}
	l.mu.Lock()
	defer l.mu.Unlock()
	set := l.by[r]
	if set == nil {
		set = &shownSet{seen: make(map[shownRef]WorkspaceAccount)}
		l.by[r] = set
	}
	if _, dup := set.seen[ref]; dup {
		return false
	}
	if len(set.order) >= l.limit {
		delete(set.seen, set.order[0].ref)
		set.order = set.order[1:]
	}
	set.seen[ref] = a
	set.order = append(set.order, shownEntry{ref, a})
	return true
}

// Admit is the whole decision in its required order. It applies ShouldShow
// and claims the entry only when the candidate would show. An ineligible
// candidate, or one that loses ownership, records nothing. It returns true
// when self should show the notification now.
func (l *Ledger) Admit(self Candidate, others []Candidate, ch ChannelTeams, channel, ts string) bool {
	if !ShouldShow(self, others, ch) {
		return false
	}
	return l.Claim(self.Account, channel, ts)
}

// Shown reports whether a's recipient has a recorded notification for
// channel and ts. It records nothing.
func (l *Ledger) Shown(a WorkspaceAccount, channel, ts string) bool {
	r, ok := a.Recipient()
	if !ok || channel == "" || ts == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	set := l.by[r]
	if set == nil {
		return false
	}
	_, shown := set.seen[shownRef{channel, ts}]
	return shown
}

// Release removes the claim account a made for channel and ts, so the
// notification can be shown again. Use it when a claimed notification
// wasn't actually shown. A claim made by another account of the same person
// is left alone. Release reports whether it removed anything. This helper
// tracks no click state; a click is the caller's to handle.
func (l *Ledger) Release(a WorkspaceAccount, channel, ts string) bool {
	r, ok := a.Recipient()
	if !ok || channel == "" || ts == "" {
		return false
	}
	ref := shownRef{channel, ts}
	l.mu.Lock()
	defer l.mu.Unlock()
	set := l.by[r]
	if set == nil || set.seen[ref] != a {
		return false
	}
	delete(set.seen, ref)
	set.order = slices.DeleteFunc(set.order, func(e shownEntry) bool { return e.ref == ref })
	if len(set.seen) == 0 {
		delete(l.by, r)
	}
	return true
}

// PurgeAccount removes every claim made through account a, and returns how
// many it removed. Other workspaces of the same person keep their claims, and
// so does every other person. Use it when an account is signed out. Entries
// it leaves behind make a duplicate suppressed, and purged ones can show
// again. That errs toward a duplicate, never toward a lost notification.
func (l *Ledger) PurgeAccount(a WorkspaceAccount) int {
	r, ok := a.Recipient()
	if !ok {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	set := l.by[r]
	if set == nil {
		return 0
	}
	removed := 0
	kept := make([]shownEntry, 0, len(set.order))
	for _, e := range set.order {
		if set.seen[e.ref] == a {
			delete(set.seen, e.ref)
			removed++
			continue
		}
		kept = append(kept, e)
	}
	set.order = kept
	if len(set.seen) == 0 {
		delete(l.by, r)
	}
	return removed
}
