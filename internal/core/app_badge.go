package core

// The app badge: one count for the window title's "N new items", the
// macOS Dock and the Windows taskbar overlay, as Slack has it (boot-render
// build fa938a086569):
//
//   - WorkspaceDocumentTitle (m935) passes appBadgeCount (3x6A ER
//     getAppBadgeCount) to DocumentTitle (OrkB), whose "{n} new item(s)"
//     shows appBadgeCount ?? totalUnreadHighlights.
//   - getDesktopUnreads (eoP) hands the desktop shell unreadHighlights =
//     getAppBadgeCount, showBullet = mac_ssb_bullet and hasUnreads: under
//     activity_inbox count > 0 || (showBullet && anything unread), else
//     anything unread. The Dock's badge and the Windows overlay read
//     unreadHighlights.
//   - getAppBadgeCount under activity_inbox (5Ns/ Lh): the Activity badge
//     (getActivityBadgeCount), plus the overdue to-dos (YeRq BK
//     getSavedOverdueCount) when reminders aren't in Activity (5Ns/ ah)
//     and Later is in the rail (5ydT b, default true; or swdb G$
//     slack6_todo_badging), plus activity_v2's dm when DMs aren't in
//     Activity (5Ns/ Vn). Without the inbox: the total unread highlights
//     (ZVw+ P getTotalUnreadHighlights) plus the overdue to-dos (+Knw ay).
//     ZVw+ sums the unread DMs' and group DMs' highlights except bot DMs
//     (DUy0 G: Slackbot's, the Slack system user's, a bot's IM; the
//     caller's highlights) and adds channel_badges' channels,
//     thread_mentions and app_dms, with thread_unreads when threads count
//     (classic_badges.go channelBadgeHighlights). (E0VC g_, quip's
//     sidebar badge count, adds 0: Clack has none.)

// AppBadgeCount is getAppBadgeCount; highlights is the unread DMs' and
// group DMs' highlights but the bot DMs' (getTotalUnreadHighlights' own
// sum), which the inbox-off count is built from.
func (a *App) AppBadgeCount(highlights int) int {
	overdue := a.SavedOverdueCount()
	if !a.ActivityInbox() {
		return highlights + a.channelBadgeHighlights() + overdue
	}
	n := a.ActivityBadgeCount()
	if !a.GlobalNotifyBool("global_reminders_in_activity", true) {
		if later, ok := a.RailCustomization()["later"]; !ok || later || a.experiment("slack6_todo_badging") == "on" {
			n += overdue
		}
	}
	if a.PrefBool("activity_dms_opt_out", false) { // 5Ns/ Vn false: DMs aren't in Activity
		a.mu.Lock()
		n += a.actBadges["dm"]
		a.mu.Unlock()
	}
	return n
}

// DesktopUnreads is getDesktopUnreads for the shell's badge: the count
// and whether to show the "•" without one.
type DesktopUnreads struct {
	Count      int  // unreadHighlights (AppBadgeCount)
	HasUnreads bool // hasUnreads
	Bullet     bool // showBullet: mac_ssb_bullet
}

// DesktopUnreads is eoP: unread is whether anything is unread (o6 Z6 > 0),
// bullet the mac_ssb_bullet pref.
func (a *App) DesktopUnreads(highlights int, unread, bullet bool) DesktopUnreads {
	n := a.AppBadgeCount(highlights)
	has := unread
	if a.ActivityInbox() {
		has = n > 0 || bullet && unread
	}
	return DesktopUnreads{Count: n, HasUnreads: has, Bullet: bullet}
}

// SavedOverdueCount is saved.list's counts.uncompleted_overdue_count, the
// last one an answer carried (0 before any).
func (a *App) SavedOverdueCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.savedOverdue
}

// The experiment the app badge reads (TestExperimentReadsListed): swdb G$
// todo badging, which puts the overdue to-dos in the count.
func init() { experimentReads["slack6_todo_badging"] = on }

// UnreadConv is one conversation's share of the badges, as ui recount
// (ui/backend.go) reads it from the snapshot. A share is 0 where recount
// adds nothing, so a conversation counted somewhere else can be taken out
// of the sums by subtracting its share.
type UnreadConv struct {
	ID, Name, Kind, User string
	Unread               bool // Count.HasUnreads (the snapshot's counts)
	Mentions             int  // Count.MentionCount
	Muted                bool
	BotDM                bool // Conv.BotDM: DUy0 G, left out of Highlights
	NoDMsBadge           bool // Conv.NoDMsBadge: left out of DMHighlights
	NoDMsCount           bool // Conv.NoDMsCount: left out of DMUnreadConv

	// DM is recount's DM branch: an im or an mpim (recount's "app" kind is
	// a bot's im, which the snapshot already reports as an im).
	DM bool
	// DMUnread: an unmuted DM that is unread or has mentions (DMUnread).
	DMUnread bool
	// HomeUnread: an unmuted conversation outside the DM branch that is
	// unread (HomeUnread).
	HomeUnread bool
	// Highlights is HomeCount's share: max(Mentions, 1) for a DMUnread
	// conversation that isn't BotDM.
	Highlights int
	// DMHighlights is the DMs tab's share: the same count, unless NoDMsBadge.
	DMHighlights int
	// DMUnreadConv is DMUnreadConvs' share: a DMUnread conversation that
	// isn't NoDMsCount.
	DMUnreadConv bool
}

// UnreadSummary is recount's state for one snapshot, and the app badge
// the desktop shell reads from it.
type UnreadSummary struct {
	// Convs has one entry per conversation recount sees: the snapshot's
	// conversations, archived ones left out unless they're the open one,
	// unique by ID in first-seen order (a repeated ID takes its last
	// entry, as recount's map does).
	Convs []UnreadConv

	DMUnread          bool // DMUnread: a DM or group DM is unread or mentioned
	DMHighlights      int  // DMHighlights: the DMs tab's count (Rail DMsBadge)
	DMUnreadConvs     int  // DMUnreadConvs: getTotalUnreadDmsMpims
	HomeCount         int  // HomeCount: the app badge's highlights before channel_badges
	HomeUnread        bool // HomeUnread: an unread channel or the like
	ActivityCount     int  // ActivityCount: the Activity tab's count (ActivityBadgeCount)
	ActivityDot       bool // ActivityDot
	ActivityDMs       int  // ActivityDMs: activity_v2's dm count (ActivityTabCounts[1])
	ChannelHighlights int  // ChannelHighlights: ChannelBadgeHighlights

	// Desktop is the shell's app badge: Desktop.Count is getAppBadgeCount
	// (the title, Dock and taskbar), with hasUnreads and the bullet
	// (mac_ssb_bullet) from the account's prefs.
	Desktop DesktopUnreads
}

// UnreadSummary is recount's derivation for the core, from a fresh
// Snapshot (which waits for boot, as Snapshot does) and the badge state
// core keeps. open is the conversation the UI has open: its archived row
// stays in recount's list, as the UI keeps it. Headless callers pass "".
// Snapshot can queue a user lookup for an unknown IM partner (it never
// makes a network call here).
func (a *App) UnreadSummary(open string) UnreadSummary {
	s := a.Snapshot()
	out := unreadOf(s.Convs, s.Counts, open)
	out.ActivityCount = a.ActivityBadgeCount()
	out.ActivityDot = a.ActivityDot()
	c, _ := a.ActivityTabCounts()
	out.ActivityDMs = c[1]
	out.ChannelHighlights = a.ChannelBadgeHighlights()
	out.Desktop = a.DesktopUnreads(out.HomeCount, out.HomeUnread || out.DMUnread, !s.Prefs.NoMacBullet)
	return out
}

// unreadOf is recount's loop over the conversations and counts, without
// the core's badge reads (the UI's m.Convs is the snapshot's list minus
// the archived ones, and its unread and mentions are the snapshot's
// counts).
func unreadOf(convs []Conv, counts map[string]Count, open string) UnreadSummary {
	var out UnreadSummary
	at := map[string]int{} // ID to its place in out.Convs
	for i := range convs {
		c := &convs[i]
		if c.IsArchived && c.ID != open {
			continue
		}
		u := UnreadConv{ID: c.ID, Name: c.Name, Kind: c.Kind, User: c.User, Muted: c.Muted,
			BotDM: c.BotDM, NoDMsBadge: c.NoDMsBadge, NoDMsCount: c.NoDMsCount}
		if n, ok := counts[c.ID]; ok {
			u.Unread, u.Mentions = n.Unread, n.Mentions
		}
		u.DM = c.Kind == "im" || c.Kind == "mpim"
		switch {
		case u.Muted: // recount skips a muted conversation entirely
		case u.DM && (u.Unread || u.Mentions > 0):
			n := max(u.Mentions, 1)
			u.DMUnread = true
			if !u.BotDM {
				u.Highlights = n
			}
			if !u.NoDMsBadge {
				u.DMHighlights = n
			}
			u.DMUnreadConv = !u.NoDMsCount
		case !u.DM && u.Unread:
			u.HomeUnread = true
		}
		if j, dup := at[u.ID]; dup {
			out.Convs[j] = u
		} else {
			at[u.ID] = len(out.Convs)
			out.Convs = append(out.Convs, u)
		}
	}
	for _, u := range out.Convs {
		if u.DMUnread {
			out.DMUnread = true
		}
		if u.HomeUnread {
			out.HomeUnread = true
		}
		out.HomeCount += u.Highlights
		out.DMHighlights += u.DMHighlights
		if u.DMUnreadConv {
			out.DMUnreadConvs++
		}
	}
	return out
}
