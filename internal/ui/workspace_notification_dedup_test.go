package ui

import (
	"fmt"
	"sync"
	"testing"
)

// Grid fixture: one enterprise user (EU1) in three workspaces of E1, and a
// second person (EU2) in T-B.
var (
	gridA     = WorkspaceAccount{Enterprise: "E1", Team: "T-A", User: "U-A1", EnterpriseUser: "EU1"}
	gridB     = WorkspaceAccount{Enterprise: "E1", Team: "T-B", User: "U-B1", EnterpriseUser: "EU1"}
	gridC     = WorkspaceAccount{Enterprise: "E1", Team: "T-C", User: "U-C1", EnterpriseUser: "EU1"}
	otherUser = WorkspaceAccount{Enterprise: "E1", Team: "T-B", User: "U-B2", EnterpriseUser: "EU2"}
	nonGrid   = WorkspaceAccount{Team: "T-N", User: "U-N1"}
)

func eligible(a WorkspaceAccount) Candidate { return Candidate{Account: a, Eligible: true} }
func muted(a WorkspaceAccount) Candidate    { return Candidate{Account: a, Eligible: false} }

func mustRecipient(t *testing.T, a WorkspaceAccount) Recipient {
	t.Helper()
	r, ok := a.Recipient()
	if !ok {
		t.Fatalf("Recipient(%+v): no identity", a)
	}
	return r
}

func TestRecipientUsesEnterpriseUser(t *testing.T) {
	if mustRecipient(t, gridA) != mustRecipient(t, gridB) {
		t.Error("one enterprise user in two of the org's workspaces has two recipients")
	}
	if mustRecipient(t, gridA) == mustRecipient(t, otherUser) {
		t.Error("two enterprise users share a recipient")
	}
	other := gridA
	other.Enterprise = "E2"
	if mustRecipient(t, gridA) == mustRecipient(t, other) {
		t.Error("the same enterprise user ID under two enterprises shares a recipient")
	}
}

func TestRecipientWithoutEnterpriseUserIsOneAccount(t *testing.T) {
	a := WorkspaceAccount{Enterprise: "E1", Team: "T-A", User: "U-X"}
	b := WorkspaceAccount{Enterprise: "E1", Team: "T-B", User: "U-X"}
	if mustRecipient(t, a) == mustRecipient(t, b) {
		t.Error("two teams' accounts without enterprise_user.id share a recipient")
	}
}

func TestRecipientNoIdentity(t *testing.T) {
	for _, a := range []WorkspaceAccount{{}, {Enterprise: "E1"}, {Team: "T-A"}} {
		if _, ok := a.Recipient(); ok {
			t.Errorf("Recipient(%+v) ok; want no identity", a)
		}
	}
	if _, ok := (WorkspaceAccount{EnterpriseUser: "EU1"}).Recipient(); !ok {
		t.Error("an enterprise user ID alone has no recipient")
	}
}

// No metadata: ownership is undecided, so an eligible account shows, and an
// ineligible one doesn't. Eligible peers of the same person don't suppress
// it either.
func TestShouldShowNoMetadataShowsEligible(t *testing.T) {
	var none ChannelTeams
	if !ShouldShow(eligible(gridA), nil, none) {
		t.Error("no metadata, no peers: eligible account didn't show")
	}
	if !ShouldShow(eligible(gridA), []Candidate{eligible(gridB)}, none) {
		t.Error("no metadata: a peer suppressed an eligible account")
	}
	if ShouldShow(muted(gridA), []Candidate{eligible(gridB)}, none) {
		t.Error("an ineligible account showed")
	}
}

func TestShouldShowNonGridIgnoresOwnership(t *testing.T) {
	ch := ChannelTeams{Host: "T-N", Internal: []string{"T-N"}}
	if !ShouldShow(eligible(nonGrid), nil, ch) {
		t.Error("non-Grid eligible account didn't show")
	}
	if ShouldShow(muted(nonGrid), nil, ch) {
		t.Error("non-Grid ineligible account showed")
	}
	// A non-Grid account is never suppressed by a peer.
	peer := WorkspaceAccount{Team: "T-N", User: "U-N1", EnterpriseUser: "EU1"}
	if !ShouldShow(eligible(nonGrid), []Candidate{eligible(peer)}, ch) {
		t.Error("a non-Grid account was suppressed by a peer")
	}
}

func TestShouldShowDMsNoTeamMetadata(t *testing.T) {
	// A DM carries no team fields: nothing is suppressed for ownership.
	var dm ChannelTeams
	if !ShouldShow(eligible(gridB), []Candidate{eligible(gridA)}, dm) {
		t.Error("a DM was suppressed for a peer's ownership")
	}
	if !ShouldShow(eligible(gridA), []Candidate{eligible(gridB), eligible(gridC)}, dm) {
		t.Error("a DM was suppressed when all peers were eligible")
	}
	if ShouldShow(muted(gridA), nil, dm) {
		t.Error("an ineligible DM showed")
	}
}

// The primary is muted, so it can't show. The other workspace must still
// show. This was the lost-notification bug.
func TestShouldShowMutedPrimaryDoesNotLose(t *testing.T) {
	ch := ChannelTeams{Host: "T-B", Internal: []string{"T-A", "T-B"}}
	peers := []Candidate{muted(gridB)}
	if !ShouldShow(eligible(gridA), peers, ch) {
		t.Error("the muted primary's workspace suppressed the only eligible one")
	}
	if ShouldShow(muted(gridB), []Candidate{eligible(gridA)}, ch) {
		t.Error("the muted primary showed")
	}
}

func TestShouldShowEligiblePrimaryOwns(t *testing.T) {
	ch := ChannelTeams{Host: "T-B", Internal: []string{"T-A", "T-B"}}
	peers := []Candidate{eligible(gridB)}
	if ShouldShow(eligible(gridA), peers, ch) {
		t.Error("a non-primary eligible workspace showed beside the eligible primary")
	}
	if !ShouldShow(eligible(gridB), []Candidate{eligible(gridA)}, ch) {
		t.Error("the eligible primary didn't show")
	}
}

func TestShouldShowOwnerOrder(t *testing.T) {
	cases := []struct {
		name string
		ch   ChannelTeams
		want WorkspaceAccount
	}{
		{"host over context and internal", ChannelTeams{Context: "T-A", Host: "T-C", Internal: []string{"T-A", "T-B", "T-C"}}, gridC},
		{"context over internal", ChannelTeams{Context: "T-B", Host: "E1", Internal: []string{"T-A", "T-B", "T-C"}}, gridB},
		{"lowest team among internal", ChannelTeams{Context: "T-Z", Host: "E1", Internal: []string{"T-C", "T-B", "T-A"}}, gridA},
	}
	all := []Candidate{eligible(gridA), eligible(gridB), eligible(gridC)}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, c := range all {
				if got := ShouldShow(c, all, tc.ch); got != (c.Account == tc.want) {
					t.Errorf("ShouldShow(%s) = %v, want owner %s", c.Account.Team, got, tc.want.Team)
				}
			}
		})
	}
}

// A workspace without access hands the message to an eligible owner, but
// keeps it when no eligible owner exists.
func TestShouldShowNoAccessYieldsOnlyToEligibleOwner(t *testing.T) {
	ch := ChannelTeams{Host: "T-B", Internal: []string{"T-B"}}
	if ShouldShow(eligible(gridA), []Candidate{eligible(gridB)}, ch) {
		t.Error("a workspace without access showed beside an eligible owner")
	}
	if !ShouldShow(eligible(gridA), []Candidate{muted(gridB)}, ch) {
		t.Error("a workspace without access was suppressed by a muted owner")
	}
	if !ShouldShow(eligible(gridA), nil, ch) {
		t.Error("a workspace without access, alone, didn't show")
	}
}

func TestShouldShowNoAccessAnywhereShows(t *testing.T) {
	ch := ChannelTeams{Context: "T-Z", Host: "T-Z", Internal: []string{"T-Z"}}
	if !ShouldShow(eligible(gridA), []Candidate{eligible(gridB)}, ch) {
		t.Error("no signed-in workspace has access, yet the message was suppressed")
	}
}

func TestShouldShowCrossUserNeverSuppresses(t *testing.T) {
	// otherUser is the host's eligible member, but a different person.
	ch := ChannelTeams{Host: "T-B", Internal: []string{"T-A", "T-B"}}
	if !ShouldShow(eligible(gridA), []Candidate{eligible(otherUser)}, ch) {
		t.Error("another person's eligible workspace suppressed this person's notification")
	}
}

func TestShouldShowNoIdentityShows(t *testing.T) {
	ch := ChannelTeams{Host: "T-B"}
	if !ShouldShow(eligible(WorkspaceAccount{Enterprise: "E1"}), nil, ch) {
		t.Error("an account without identity was suppressed")
	}
}

func TestAdmitClaimsOnlyAfterEligibility(t *testing.T) {
	l := NewLedger(10)
	var none ChannelTeams
	if l.Admit(muted(gridA), nil, none, "C1", "1.1") {
		t.Fatal("an ineligible account showed")
	}
	if l.Shown(gridA, "C1", "1.1") {
		t.Fatal("an ineligible account's attempt was recorded")
	}
	// The muted attempt left nothing behind, so an eligible one still shows.
	if !l.Admit(eligible(gridA), nil, none, "C1", "1.1") {
		t.Error("a recorded-nothing attempt blocked the eligible one")
	}
	if l.Admit(eligible(gridA), nil, none, "C1", "1.1") {
		t.Error("the repeat was shown again")
	}
}

func TestAdmitDedupsAcrossOwnWorkspaces(t *testing.T) {
	// No metadata: both workspaces are eligible and both decide to show.
	// The ledger lets only the first claim through, for the same person.
	l := NewLedger(10)
	var none ChannelTeams
	if !l.Admit(eligible(gridA), []Candidate{eligible(gridB)}, none, "C-SHARED", "1.1") {
		t.Fatal("first workspace suppressed")
	}
	if l.Admit(eligible(gridB), []Candidate{eligible(gridA)}, none, "C-SHARED", "1.1") {
		t.Error("the same person's second workspace showed the message again")
	}
	if !l.Admit(eligible(otherUser), nil, none, "C-SHARED", "1.1") {
		t.Error("another person's notification was deduplicated")
	}
}

func TestAdmitHandoffAfterSwitch(t *testing.T) {
	// Shown through T-A. The person switches to T-B, which is primary now.
	// T-B must not show it again.
	l := NewLedger(10)
	ch := ChannelTeams{Host: "T-B", Internal: []string{"T-A", "T-B"}}
	if !l.Admit(eligible(gridA), []Candidate{muted(gridB)}, ch, "C1", "1.1") {
		t.Fatal("T-A's muted-primary case suppressed")
	}
	if l.Admit(eligible(gridB), []Candidate{eligible(gridA)}, ch, "C1", "1.1") {
		t.Error("switching to the primary re-showed an already shown notification")
	}
	if !HandOff(gridA, gridB) {
		t.Error("HandOff within one person = false")
	}
}

func TestAdmitOwnerSuppressedRecordsNothing(t *testing.T) {
	l := NewLedger(10)
	ch := ChannelTeams{Host: "T-B", Internal: []string{"T-A", "T-B"}}
	if l.Admit(eligible(gridA), []Candidate{eligible(gridB)}, ch, "C1", "1.1") {
		t.Fatal("non-owner showed")
	}
	if l.Shown(gridA, "C1", "1.1") {
		t.Error("a suppressed non-owner recorded a claim")
	}
	if !l.Admit(eligible(gridB), []Candidate{eligible(gridA)}, ch, "C1", "1.1") {
		t.Error("the owner couldn't show after a suppressed peer")
	}
}

func TestClaimNoIdentityNotDeduped(t *testing.T) {
	l := NewLedger(10)
	for i := 0; i < 2; i++ {
		if !l.Claim(WorkspaceAccount{}, "C1", "1.1") {
			t.Error("an account without identity was deduplicated")
		}
		if !l.Claim(gridA, "", "1.1") || !l.Claim(gridA, "C1", "") {
			t.Error("a notification without channel or ts was deduplicated")
		}
	}
	if l.Shown(gridA, "", "1.1") || l.Shown(WorkspaceAccount{}, "C1", "1.1") {
		t.Error("Shown true for an unidentifiable notification")
	}
}

func TestReleaseUndoesOwnClaim(t *testing.T) {
	l := NewLedger(10)
	if !l.Claim(gridA, "C1", "1.1") {
		t.Fatal("first claim suppressed")
	}
	if !l.Release(gridA, "C1", "1.1") {
		t.Fatal("Release of own claim removed nothing")
	}
	if !l.Claim(gridA, "C1", "1.1") {
		t.Error("a released notification can't be shown again")
	}
}

func TestReleaseOtherAccountsClaimLeftAlone(t *testing.T) {
	l := NewLedger(10)
	l.Claim(gridA, "C1", "1.1")
	if l.Release(gridB, "C1", "1.1") {
		t.Error("another workspace of the same person released gridA's claim")
	}
	if !l.Shown(gridA, "C1", "1.1") {
		t.Error("the claim is gone after a foreign release")
	}
	if l.Release(WorkspaceAccount{}, "C1", "1.1") || l.Release(gridA, "", "1.1") {
		t.Error("Release with no identity or no channel removed something")
	}
}

func TestPurgeAccountRemovesOnlyThatWorkspace(t *testing.T) {
	l := NewLedger(10)
	l.Claim(gridA, "C1", "1.1")
	l.Claim(gridA, "C1", "1.2")
	l.Claim(gridB, "C1", "1.3")
	l.Claim(otherUser, "C1", "1.1")

	if n := l.PurgeAccount(gridA); n != 2 {
		t.Fatalf("PurgeAccount(gridA) removed %d, want 2", n)
	}
	if l.Shown(gridA, "C1", "1.1") || l.Shown(gridA, "C1", "1.2") {
		t.Error("purged entries still shown")
	}
	if !l.Shown(gridB, "C1", "1.3") {
		t.Error("the same person's other workspace lost its claim")
	}
	if !l.Shown(otherUser, "C1", "1.1") {
		t.Error("another person's claim was purged")
	}
	// The purged entry can show again through the other workspace. That
	// errs toward a duplicate, never toward a lost notification.
	if !l.Claim(gridB, "C1", "1.1") {
		t.Error("a purged notification was suppressed")
	}
	if n := l.PurgeAccount(WorkspaceAccount{}); n != 0 {
		t.Errorf("purging an account without identity removed %d", n)
	}
}

func TestLedgerHandoffKeepsEntriesAcrossSwitch(t *testing.T) {
	l := NewLedger(10)
	l.Claim(gridA, "C-SHARED", "1.1")
	if !l.Shown(gridB, "C-SHARED", "1.1") {
		t.Error("the shown state didn't reach the same person's other workspace")
	}
	if l.Shown(otherUser, "C-SHARED", "1.1") {
		t.Error("another person sees the first person's shown state")
	}
	if HandOff(gridA, otherUser) {
		t.Error("HandOff across people = true")
	}
	if HandOff(WorkspaceAccount{}, WorkspaceAccount{}) {
		t.Error("two empty accounts hand off")
	}
}

func TestLedgerBoundedPerRecipient(t *testing.T) {
	const limit = 3
	l := NewLedger(limit)
	l.Claim(otherUser, "C-OTHER", "9.9")
	for i := 1; i <= limit+1; i++ {
		if !l.Claim(gridA, "C1", fmt.Sprint(i)) {
			t.Fatalf("claim %d suppressed", i)
		}
	}
	if l.Shown(gridA, "C1", "1") {
		t.Error("oldest entry still shown after passing the limit")
	}
	for i := 2; i <= limit+1; i++ {
		if !l.Shown(gridA, "C1", fmt.Sprint(i)) {
			t.Errorf("entry %d dropped too early", i)
		}
	}
	if !l.Shown(otherUser, "C-OTHER", "9.9") {
		t.Error("another recipient's entry was evicted by this one's traffic")
	}
}

func TestLedgerDefaultLimit(t *testing.T) {
	l := NewLedger(0)
	for i := 0; i < LedgerLimit; i++ {
		l.Claim(gridA, "C", fmt.Sprint(i))
	}
	if !l.Shown(gridA, "C", "0") {
		t.Fatal("first entry dropped before the default limit")
	}
	l.Claim(gridA, "C", "extra")
	if l.Shown(gridA, "C", "0") {
		t.Error("default limit isn't LedgerLimit")
	}
}

// Several workspaces of one person race to show the same message: exactly one
// wins, and other people's claims aren't blocked. Run with -race.
func TestAdmitConcurrentRace(t *testing.T) {
	l := NewLedger(1000)
	var none ChannelTeams
	all := []Candidate{eligible(gridA), eligible(gridB), eligible(gridC), eligible(otherUser)}
	const entries = 200

	var mu sync.Mutex
	wins := make(map[string]int)
	var wg sync.WaitGroup
	for _, self := range all {
		wg.Add(1)
		go func(self Candidate) {
			defer wg.Done()
			for i := 0; i < entries; i++ {
				ts := fmt.Sprint(i)
				if l.Admit(self, all, none, "C-SHARED", ts) {
					mu.Lock()
					key := fmt.Sprintf("%s/%s", self.Account.EnterpriseUser, ts)
					wins[key]++
					mu.Unlock()
				}
			}
		}(self)
	}
	wg.Wait()

	// Two people, one winner each per ts.
	if len(wins) != 2*entries {
		t.Fatalf("%d distinct winners, want %d", len(wins), 2*entries)
	}
	for k, n := range wins {
		if n != 1 {
			t.Errorf("%s won %d times, want 1", k, n)
		}
	}
}

// Claims, releases and purges interleave without a race or a panic.
func TestLedgerMixedOpsRace(t *testing.T) {
	l := NewLedger(20)
	accts := []WorkspaceAccount{gridA, gridB, otherUser}
	var wg sync.WaitGroup
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				a := accts[(w+i)%len(accts)]
				ts := fmt.Sprint(i % 15)
				switch i % 4 {
				case 0:
					l.Claim(a, "C1", ts)
				case 1:
					l.Shown(a, "C1", ts)
				case 2:
					l.Release(a, "C1", ts)
				case 3:
					if i%40 == 3 {
						l.PurgeAccount(a)
					}
				}
			}
		}(w)
	}
	wg.Wait()
}
