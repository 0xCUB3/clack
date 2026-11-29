package core

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/some-du6e/clack/internal/slack"
)

// The per-workspace unread summary (UnreadSummary, app_badge.go) against
// ui recount (ui/backend.go): the DM branch, muted and archived
// conversations, the bot DMs' skips, the open archived row, duplicate IDs,
// the bullet, and concurrent reads. Synthetic conversations only.

// unreadEnv is testApp, ready (Snapshot waits for boot), with the activity
// inbox on or off.
func unreadEnv(t *testing.T, inbox bool) *App {
	t.Helper()
	a, _ := testApp(t)
	close(a.ready)
	group := "off"
	if inbox {
		group = "on"
	}
	a.SetExperimentGroup("activity_inbox", group)
	if a.ActivityInbox() != inbox {
		t.Fatalf("the activity inbox is %v, want %v", a.ActivityInbox(), inbox)
	}
	return a
}

// seedUnread stores c with its counts (nil: none yet) and its mute.
func seedUnread(t *testing.T, a *App, c slack.Conversation, cnt *slack.CountEntry, muted bool) {
	t.Helper()
	a.S.PutConv(c)
	a.S.Lock()
	defer a.S.Unlock()
	if cnt != nil {
		a.S.Counts[c.ID] = cnt
	}
	if muted {
		a.S.Muted[c.ID] = true
	}
}

// seedWorkspace is one workspace's conversations: every kind recount
// reads, the bot DMs, a muted DM and an archived one.
func seedWorkspace(t *testing.T, a *App) {
	t.Helper()
	unread := func(id string, mentions int) *slack.CountEntry {
		return &slack.CountEntry{ID: id, HasUnreads: true, MentionCount: mentions}
	}
	seedUnread(t, a, slack.Conversation{ID: "C1", Name: "general", IsChannel: true}, unread("C1", 0), false)
	seedUnread(t, a, slack.Conversation{ID: "C2", Name: "muted", IsChannel: true}, unread("C2", 3), true)
	seedUnread(t, a, slack.Conversation{ID: "C3", Name: "old", IsChannel: true, IsArchived: true}, unread("C3", 0), false)
	seedUnread(t, a, slack.Conversation{ID: "C4", Name: "pinged", IsChannel: true},
		&slack.CountEntry{ID: "C4", MentionCount: 2}, false)
	seedUnread(t, a, slack.Conversation{ID: "D1", IsIM: true, User: "U1"}, unread("D1", 0), false)
	seedUnread(t, a, slack.Conversation{ID: "D2", IsIM: true, User: "U2"}, unread("D2", 3), false)
	seedUnread(t, a, slack.Conversation{ID: "D3", IsIM: true, User: "UB"}, unread("D3", 0), false)
	seedUnread(t, a, slack.Conversation{ID: "D4", IsIM: true, User: SlackbotUserID}, unread("D4", 2), false)
	seedUnread(t, a, slack.Conversation{ID: "D5", IsIM: true, User: "U2"}, unread("D5", 5), true)
	seedUnread(t, a, slack.Conversation{ID: "D6", IsIM: true, User: "U1", IsArchived: true}, unread("D6", 4), false)
	seedUnread(t, a, slack.Conversation{ID: "G1", IsMPIM: true, Members: []string{"USELF", "U1", "U2"}},
		unread("G1", 2), false)
}

// convsByID indexes a summary's conversations by ID.
func convsByID(s UnreadSummary) map[string]UnreadConv {
	m := make(map[string]UnreadConv, len(s.Convs))
	for _, u := range s.Convs {
		m[u.ID] = u
	}
	return m
}

func TestUnreadSummaryMirrorsRecount(t *testing.T) {
	a := unreadEnv(t, false) // classic badges, where the app badge is the highlights
	seedWorkspace(t, a)
	s := a.UnreadSummary("")
	got := convsByID(s)

	// archived rows (C3, D6) are out of recount's list; muted (C2, D5) stay
	// listed but count nothing
	for _, id := range []string{"C3", "D6"} {
		if _, ok := got[id]; ok {
			t.Errorf("archived %s is in the summary", id)
		}
	}
	if len(s.Convs) != 9 {
		t.Errorf("%d conversations, want 9", len(s.Convs))
	}
	if !got["C2"].Muted || got["C2"].Highlights != 0 || got["C2"].HomeUnread {
		t.Errorf("muted channel C2 counted: %+v", got["C2"])
	}
	if got["D5"].Highlights != 0 || got["D5"].DMUnread || got["D5"].DMHighlights != 0 {
		t.Errorf("muted DM D5 counted: %+v", got["D5"])
	}

	// the DMs: a DM's highlights are its mention count, or 1 when it's only unread
	if h := got["D1"].Highlights; h != 1 {
		t.Errorf("unread DM D1 highlights %d, want 1", h)
	}
	if h := got["D2"].Highlights; h != 3 {
		t.Errorf("DM D2 with 3 mentions highlights %d, want 3", h)
	}
	if h := got["G1"].Highlights; h != 2 {
		t.Errorf("group DM G1 highlights %d, want 2", h)
	}
	// bot DMs: Slackbot's and a bot's are out of the app badge (DUy0 G)
	// and the DMs tab's highlights (rHEx dmsBadgeCount), but Slackbot's
	// still makes the DMs tab's conversation count (6Z4k Sm)
	if d3 := got["D3"]; !d3.BotDM || d3.Highlights != 0 || d3.DMHighlights != 0 || d3.DMUnreadConv || !d3.DMUnread {
		t.Errorf("bot DM D3: %+v", d3)
	}
	if d4 := got["D4"]; !d4.BotDM || d4.Highlights != 0 || d4.DMHighlights != 0 || !d4.DMUnreadConv {
		t.Errorf("Slackbot DM D4: %+v", d4)
	}
	// a channel's mention alone is not an unread (the channel_badges count it)
	if c4 := got["C4"]; c4.HomeUnread || c4.Highlights != 0 || c4.DM {
		t.Errorf("channel C4 with only a mention: %+v", c4)
	}

	// the sums: app highlights D1 1 + D2 3 + G1 2; DMs tab highlights the same
	// without the bot DMs; DM conversations D1, D2, D4 and G1 (not the bot's D3)
	if s.HomeCount != 6 {
		t.Errorf("HomeCount %d, want 6", s.HomeCount)
	}
	if s.DMHighlights != 6 {
		t.Errorf("DMHighlights %d, want 6", s.DMHighlights)
	}
	if s.DMUnreadConvs != 4 {
		t.Errorf("DMUnreadConvs %d, want 4", s.DMUnreadConvs)
	}
	if !s.DMUnread || !s.HomeUnread {
		t.Errorf("DMUnread %v HomeUnread %v, want both", s.DMUnread, s.HomeUnread)
	}
	if s.ActivityCount != 0 || s.ActivityDot || s.ChannelHighlights != 0 {
		t.Errorf("classic channel badges without channel_badges: %+v", s)
	}
	// classic: the app badge is the highlights, and unread anything shows the dot
	if s.Desktop.Count != 6 || !s.Desktop.HasUnreads || !s.Desktop.Bullet {
		t.Errorf("classic desktop %+v, want count 6, unread, bullet", s.Desktop)
	}
}

func TestUnreadSummaryInboxAppBadgeIsActivity(t *testing.T) {
	a := unreadEnv(t, true)
	seedWorkspace(t, a)
	s := a.UnreadSummary("")
	// recount still sums the DMs for Home, but the inbox's app badge is the
	// Activity badge (getAppBadgeCount under activity_inbox)
	if s.HomeCount != 6 {
		t.Errorf("HomeCount %d, want 6 (the DMs' own count)", s.HomeCount)
	}
	if s.Desktop.Count != 0 || !s.Desktop.HasUnreads {
		t.Errorf("inbox desktop %+v, want no count, unread with the bullet", s.Desktop)
	}
	a.setActivityBadges(map[string]int{"at_user": 2})
	s = a.UnreadSummary("")
	if s.ActivityCount != 2 || s.Desktop.Count != 2 {
		t.Errorf("Activity %d, app badge %d, want 2 and 2", s.ActivityCount, s.Desktop.Count)
	}
	// the bullet is mac_ssb_bullet: off, nothing counted means nothing shown
	a.setActivityBadges(map[string]int{})
	a.installPrefs(map[string]json.RawMessage{"mac_ssb_bullet": raw(false)})
	s = a.UnreadSummary("")
	if s.Desktop.Bullet || s.Desktop.HasUnreads {
		t.Errorf("bullet off: %+v, want no bullet and no unread mark", s.Desktop)
	}
}

func TestUnreadSummaryOpenArchivedRow(t *testing.T) {
	a := unreadEnv(t, false)
	seedWorkspace(t, a)
	// the UI keeps the open archived conversation's row, and its count
	s := a.UnreadSummary("D6")
	got := convsByID(s)
	if d6, ok := got["D6"]; !ok || d6.Highlights != 4 {
		t.Errorf("open archived D6: present %v, %+v", ok, got["D6"])
	}
	if _, ok := got["C3"]; ok {
		t.Errorf("another archived row C3 is in the summary")
	}
	if s.HomeCount != 10 {
		t.Errorf("HomeCount %d with the open archived DM, want 10", s.HomeCount)
	}
}

// Duplicate IDs take recount's map semantics: the last entry replaces the
// first, and an archived entry never does.
func TestUnreadOfDuplicateIDs(t *testing.T) {
	im := func(id string, archived bool, mentions int) Conv {
		return Conv{ID: id, Kind: "im", User: "U1", IsArchived: archived}
	}
	count := func(id string, n int) map[string]Count { return map[string]Count{id: {Unread: true, Mentions: n}} }
	cases := []struct {
		name   string
		convs  []Conv
		counts map[string]Count
		want   int // HomeCount
	}{
		{"later entry wins", []Conv{im("D9", false, 0), im("D9", false, 0)}, count("D9", 5), 5},
		{"archived never replaces", []Conv{im("D9", false, 0), im("D9", true, 0)}, count("D9", 9), 9},
		{"archived first is skipped", []Conv{im("D9", true, 0), im("D9", false, 0)}, count("D9", 2), 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := unreadOf(tc.convs, tc.counts, "")
			if len(s.Convs) != 1 {
				t.Fatalf("%d entries for one ID", len(s.Convs))
			}
			if s.HomeCount != tc.want {
				t.Errorf("HomeCount %d, want %d", s.HomeCount, tc.want)
			}
		})
	}
}

// Reads from many goroutines, with the store changing under them: each
// summary is one snapshot, so its sums agree with its own entries.
func TestUnreadSummaryConcurrentReads(t *testing.T) {
	a := unreadEnv(t, false)
	seedWorkspace(t, a)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 200 {
			a.S.Lock()
			a.S.Counts["D1"] = &slack.CountEntry{ID: "D1", HasUnreads: true, MentionCount: i % 4}
			a.S.Counts["C1"] = &slack.CountEntry{ID: "C1", HasUnreads: i%2 == 0}
			a.S.Unlock()
		}
	}()
	errs := make(chan string, 64)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				s := a.UnreadSummary("")
				home, tab, convs := 0, 0, 0
				seen := map[string]bool{}
				for _, u := range s.Convs {
					if seen[u.ID] {
						errs <- "duplicate " + u.ID
					}
					seen[u.ID] = true
					home += u.Highlights
					tab += u.DMHighlights
					if u.DMUnreadConv {
						convs++
					}
				}
				if home != s.HomeCount || tab != s.DMHighlights || convs != s.DMUnreadConvs {
					errs <- "sums disagree with entries"
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}
