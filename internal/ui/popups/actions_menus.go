package popups

import (
	"context"
	"image"
	"log"
	"net/url"
	"strings"
	"time"

	"gioui.org/layout"
	"gioui.org/widget"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/i18n"
	"github.com/some-du6e/clack/internal/ui/slackc"
	"github.com/some-du6e/clack/internal/ui/theme"
)

// Hooks the ui root sets (installHooks, before the window opens; nil
// only in this package's tests, where the items they back do nothing).
var (
	// OpenChannelDetails opens the channel details pane for convID.
	OpenChannelDetails func(convID string)
	// OpenChannelSettings opens channel details on its Settings tab (the
	// channel menu's "Edit settings").
	OpenChannelSettings func(convID string)
	// MoveChannel opens the "Move to…" section picker for convID at anchor
	// (window coordinates; the channel menu's "Move channel").
	MoveChannel func(convID string, anchor image.Point)
	// OpenPreferences opens the preferences view.
	OpenPreferences func()
	// SignOut signs out (forgets credentials).
	SignOut func()
	// OpenOwnProfile opens the viewer's full profile.
	OpenOwnProfile func()
	// CheckForUpdates is the workspace menu's update item (Linux and
	// Windows, where Clack has no menu bar). Nil: no item.
	CheckForUpdates func()
	// UpdateItemLabel is that item's title for the update's state (Slack's
	// "Check for Updates…", "Downloading Update", "Restart to Apply
	// Update"…) and whether it can be chosen. Nil: "Check for Updates…".
	UpdateItemLabel func() (string, bool)
)

// actDNDUntil is when the viewer's notification snooze ends (zero = not
// snoozed), as set by this package. UI goroutine only.
var actDNDUntil time.Time

func actPaused(now time.Time) bool { return !actDNDUntil.IsZero() && now.Before(actDNDUntil) }

func actPreferences(h Host) func() {
	return func() {
		if OpenPreferences != nil {
			OpenPreferences()
		}
	}
}

func actSignOut(h Host) func() {
	return func() {
		if SignOut != nil {
			SignOut()
			return
		}
		h.Toast("Sign out isn't available here")
	}
}

func actCopy(h Host, s, msg string) func(gtx layout.Context) {
	return func(gtx layout.Context) {
		copyText(gtx, s)
		if msg != "" {
			h.Toast(msg)
		}
	}
}

// ---- channel menu (header ⋮) ----

// NewChannelMenu builds the channel header menu (right-aligned to anchor).
func NewChannelMenu(h Host, anchor image.Point, convID string) *Menu {
	return newChannelMenu(h, anchor, convID, true)
}

func newChannelMenu(h Host, anchor image.Point, convID string, alignRight bool) *Menu {
	var c core.Conv
	if a := h.Core(); a != nil {
		c, _ = a.Conv(convID)
	}
	if c.ID == "" {
		c.ID = convID
	}
	name := convTitle(h, c)
	if name == "" {
		name = convID
	}
	dm := c.Kind == "im" || c.Kind == "mpim" || strings.HasPrefix(convID, "D")
	details := func() {
		if OpenChannelDetails != nil {
			OpenChannelDetails(convID)
		}
	}
	link := "https://" + teamDomain(h) + ".slack.com/archives/" + convID

	// the channel context menu's templates (getDetailsTemplate,
	// getCopyTemplate, getChannelSectionsTemplate, …: the menu I18n)
	detailsLabel := "Channel details"
	detailSub := []MenuItem{
		MenuItem{Label: "Open channel details", Do: details}.In(nsMenu),
		MenuItem{Label: "View members", Do: details}.In(nsMenu),
		MenuItem{Label: "Copy channel ID", DoCtx: actCopy(h, convID, "Channel ID copied")}.In(nsChDetails),
	}
	if dm {
		detailsLabel = "Conversation details"
		detailSub = []MenuItem{
			MenuItem{Label: "Open conversation details", Do: details}.In(nsMenu),
			{Label: "Copy conversation ID", DoCtx: actCopy(h, convID, "Conversation ID copied")},
		}
	}
	noun := "channel"
	if dm {
		noun = "conversation"
	}
	starLabel, unstarLabel := "Star channel", "Unstar channel"
	muteLabel, unmuteLabel := "Mute channel", "Unmute channel"
	if dm {
		starLabel, unstarLabel = "Star conversation", "Unstar conversation"
		muteLabel, unmuteLabel = "Mute conversation", "Unmute conversation"
	}
	items := []MenuItem{
		MenuItem{Label: detailsLabel, Sub: detailSub}.In(nsMenu),
		MenuItem{Label: "Copy", Sub: []MenuItem{
			MenuItem{Label: "Copy link", DoCtx: actCopy(h, link, "Link copied")}.In(nsMenu),
			MenuItem{Label: "Copy name", DoCtx: actCopy(h, name, "Name copied")}.In(nsMenu),
		}}.In(nsMenu),
		{Widget: actLabelRow(h, func() string {
			if cxStarred(h, convID) {
				return nsMenu.T(unstarLabel)
			}
			return nsMenu.T(starLabel)
		}), Do: func() { actToggleStar(h, convID, noun) }},
	}
	if !dm && !c.Preview {
		items = append(items, MenuItem{Label: "Move channel", Do: func() {
			if MoveChannel != nil {
				MoveChannel(convID, anchor)
			}
		}}.In(nsMenu))
	}
	if c.Preview {
		// Slack's menu for a channel you aren't in: no Star, Move or Leave
		// (C08E083LZ9A, 2026-11-08).
		items = items[:2]
	}
	items = append(append(items, Sep()), addWorkflowItems(h, convID, dm, c.Kind == "private", c.Preview)...) // workflows.go
	items = append(items,
		MenuItem{Label: "Edit settings", Do: func() {
			if OpenChannelSettings != nil {
				OpenChannelSettings(convID)
				return
			}
			details()
		}}.In(nsMenu),
		Sep(),
		channelSplitItem(h, convID, c.Kind), // getTilesTemplate (split.go)
		Sep(),
	)
	if dm { // Slack's channel menu has no mute row (that's the header bell)
		items = append(items, MenuItem{Widget: actLabelRow(h, func() string {
			if actIsMuted(h, convID) {
				return nsMenuMute.T(unmuteLabel)
			}
			return nsMenuMute.T(muteLabel)
		}), Do: func() { actToggleMute(h, convID, noun) }})
	}
	switch {
	case c.Preview:
		items = items[:len(items)-1] // the trailing separator: no Leave
	case dm:
		items = append(items, MenuItem{Label: "Close conversation", Do: func() { actClose(h, convID) }}.In(nsMenu))
	default:
		items = append(items, MenuItem{Label: "Leave channel", Danger: true, Do: func() { leaveChannel(h, convID, c.Kind, name, c.IsGeneral) }}.In(nsMenu))
	}
	m := NewMenuOpts(h, items, MenuOpts{Anchor: pointRect(anchor), AlignRight: alignRight, Wraps: []MenuWrap{
		// Slack's channel context menu: ChatTabs marks the channel, then
		// extends the trigger's getTemplate ("Open in new Slick tab")
		{Name: "ChannelContextMenu", Props: slackc.Props{"id": convID}},
		{Name: "ContextMenuTriggerWithKeyboardFocus", Props: slackc.Props{
			"desktopAppOnly": false, "showSlackKitContextMenuOnDesktop": true, "overrideDefaultMenu": true,
			"menuAriaLabel": nsMenu.T("Channel options"), "width": "300px",
		}},
	}})
	tautMenu(h, m, "getContextMenuTemplate", convID) // QuickJoin et al.; free without plugins
	return m
}

// ---- sidebar conversation menu (the shell's row right-click) ----

// ChannelMenuInfo is what Slack's sidebar conversation menu depends on.
// ChannelMenuAction is what popups' channel menu does for a sidebar menu
// key, exactly as NewChannelMenu's rows do it: toggle_star and
// toggle_mute through Slack (stars.add/remove, users.prefs) with their
// toasts, leave after Slack's "Leave #name?" confirmation (private
// channels warn that rejoining needs an invite), close for DMs. nil for
// the keys the caller handles itself.
func ChannelMenuAction(h Host, convID, key string) func() {
	var c core.Conv
	if a := h.Core(); a != nil {
		c, _ = a.Conv(convID)
	}
	dm := c.Kind == "im" || c.Kind == "mpim" || c.Kind == "app" || strings.HasPrefix(convID, "D")
	noun := "channel"
	if dm {
		noun = "conversation"
	}
	switch key {
	case "toggle_star":
		return func() { actToggleStar(h, convID, noun) }
	case "toggle_mute":
		return func() { actToggleMute(h, convID, noun) }
	case "close":
		return func() { actClose(h, convID) }
	case "leave":
		if dm {
			return func() { actClose(h, convID) }
		}
		name := convTitle(h, c)
		if name == "" {
			name = convID
		}
		return func() { leaveChannel(h, convID, c.Kind, name, c.IsGeneral) }
	}
	return nil
}

type ChannelMenuInfo struct {
	ID, Kind       string // Kind: core's ("channel", "private", "im", "mpim", "app")
	Muted, Starred bool

	// The section rows (Slack's getChannelSectionsTemplate, sidebar):
	// NoSections drops them (archived, or not a member); Custom is
	// whether the viewer has a custom section; MoveToSection is the
	// channel_ia_header_refinements experiment; Move are the Move to…
	// rows (the header's section picker) the submenus show.
	NoSections, Custom, MoveToSection bool
	Move                              []MenuItem
	// Organize is the sidebar's organize mode: the Move row acts on its
	// MoveCount picks ("Move channels" past one; "conversations" with a
	// DM among them, MoveDM) instead of the row's conversation.
	Organize  bool
	MoveCount int
	MoveDM    bool
}

func (c ChannelMenuInfo) dm() bool { return c.Kind == "im" || c.Kind == "mpim" || c.Kind == "app" }

// ChannelMenuItems are Slack's sidebar conversation menu for c, with
// stable keys (view_details, copy_link, copy_name, the section rows,
// toggle_mute, mark_read, leave or close, and separators). do, when
// non-nil, gives each key's action. Pure: safe on any goroutine, so a
// getTemplate JS calls can build its template from it.
//
// The section rows are getChannelSectionsTemplate's (boot-render, the
// sidebar case): with channel_ia_header_refinements, "Move to section" ▸;
// else without a custom section, toggle_star and "Move channel" (or
// "conversation"; move_to_new_section: Create a section with it); with
// one, "Move channel" ▸ instead of the star ("Move channels" over
// organize mode's picks). The ▸ rows are c.Move.
func ChannelMenuItems(c ChannelMenuInfo, do func(key string) func()) []MenuItem {
	// the channel context menu's templates (the menu I18n)
	details, star, mute, move := "View channel details", "Star channel", "Mute channel", "Move channel"
	if c.Starred {
		star = "Unstar channel"
	}
	if c.Muted {
		mute = "Unmute channel"
	}
	if c.dm() {
		details, star, mute, move = "View conversation details", "Star conversation", "Mute conversation", "Move conversation"
		if c.Starred {
			star = "Unstar conversation"
		}
		if c.Muted {
			mute = "Unmute conversation"
		}
	}
	t := nsMenu.T
	items := []MenuItem{
		{Key: "view_details", Label: t(details)},
		{Key: "copy_link", Label: t("Copy link")},
		{Key: "copy_name", Label: t("Copy name")},
		{Key: "separator_1", Separator: true},
	}
	switch {
	case c.NoSections:
	case c.MoveToSection:
		items = append(items, MenuItem{Key: "move_to_section", Label: t("Move to section"), Sub: c.Move})
	case c.Custom:
		// getChannelSectionsTemplate: "Move {itemCount, plural, …}" over the
		// row, or organize mode's picks
		n, dm := 1, c.dm()
		if c.Organize {
			n, dm = c.MoveCount, c.MoveDM
		}
		label := t("Move {itemCount, plural, =1 {channel} other {channels}}", "itemCount", n)
		if dm {
			label = t("Move {itemCount, plural, =1 {conversation} other {conversations}}", "itemCount", n)
		}
		items = append(items, MenuItem{Key: "move", Label: label, Sub: c.Move})
	default:
		// no custom section: Star, and "Move channel" opening Create a
		// section with it (channel_ctx_menu_move_to_new_section)
		items = append(items, MenuItem{Key: "toggle_star", Label: t(star)},
			MenuItem{Key: "move_to_new_section", Label: t(move)})
	}
	items = append(items,
		MenuItem{Key: "toggle_mute", Label: nsMenuMute.T(mute)},
		MenuItem{Key: "mark_read", Label: t("Mark as read")},
		MenuItem{Key: "separator_2", Separator: true},
	)
	if c.dm() {
		items = append(items, MenuItem{Key: "close", Label: t("Close conversation")})
	} else {
		items = append(items, MenuItem{Key: "leave", Label: t("Leave channel"), Danger: true})
	}
	if do != nil {
		for i := range items {
			if !items[i].Separator && len(items[i].Sub) == 0 {
				items[i].Do = do(items[i].Key)
			}
		}
	}
	return items
}

// MenuTemplate is items as Slack's MenuTemplateItem[] in plain data (no
// click functions): what a ContextMenuTriggerWithKeyboardFocus's
// getTemplate returns for a plugin to extend. Keys are the items' Key, or
// a slug of their label.
func MenuTemplate(items []MenuItem) []map[string]any { return tautTemplate(items) }

// ItemsFromTemplate turns a MenuTemplateItem[] a plugin returned (from a
// getTemplate it wrapped) back into items: base's by key, keeping their
// actions, and the plugin's own with their click (MenuFromTemplate's
// conversion).
func ItemsFromTemplate(th *theme.Theme, list []any, base []MenuItem) []MenuItem {
	return menuFromTemplate(th, list, base)
}

// actMuteSet remembers mutes done here until core's conversation catches
// up (UI goroutine only).
var actMuteSet = map[string]bool{}

func actIsMuted(h Host, ch string) bool {
	if m, ok := actMuteSet[ch]; ok {
		return m
	}
	return cxMuted(h, ch)
}

// actToggleStar stars/unstars ch (cxStar, then cxNoteStar on success).
func actToggleStar(h Host, ch, noun string) {
	if h.Core() == nil {
		h.Toast("Not connected yet")
		return
	}
	star := !cxStarred(h, ch)
	run(h, func(ctx context.Context) (struct{}, error) { return struct{}{}, cxStar(ctx, h, ch, star) }, func(_ struct{}, err error) {
		if err != nil {
			log.Printf("popups: stars.add/remove: %v", err) // updateStar: the local star reverts, no toast
			return
		}
		cxNoteStar(ch, star)
		msg := strings.ToUpper(noun[:1]) + noun[1:] + " unstarred"
		if star {
			msg = strings.ToUpper(noun[:1]) + noun[1:] + " starred"
		}
		h.Toast(msg)
	})
}

// actToggleMute mutes/unmutes ch through cxMute.
func actToggleMute(h Host, ch, noun string) {
	if h.Core() == nil {
		h.Toast("Not connected yet")
		return
	}
	mute := !actIsMuted(h, ch)
	run(h, func(ctx context.Context) (struct{}, error) { return struct{}{}, cxMute(ctx, h, ch, mute) }, func(_ struct{}, err error) {
		if err != nil {
			log.Printf("popups: mute: %v", err) // setChannelNotificationOverrideAndCallApi: reverted and logged, no toast
			return
		}
		actMuteSet[ch] = mute
		msg := strings.ToUpper(noun[:1]) + noun[1:] + " unmuted"
		if mute {
			msg = strings.ToUpper(noun[:1]) + noun[1:] + " muted"
		}
		h.Toast(msg)
	})
}

// actLabelRow is a plain 28px menu row whose label is read every frame
// (Star/Unstar flips when stars.list arrives).
func actLabelRow(h Host, label func() string) func(gtx layout.Context, hl bool) layout.Dimensions {
	return func(gtx layout.Context, hl bool) layout.Dimensions {
		th := h.Theme()
		cl := colorsOf(th)
		sz := image.Pt(gtx.Constraints.Max.X, dp(gtx, 28))
		fg := cl.Fg
		if hl {
			fill(gtx, image.Rectangle{Max: sz}, cl.Highlight)
			fg = cl.HighText
		}
		at(gtx, image.Pt(dp(gtx, 24), 0), func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints = layout.Constraints{Max: image.Pt(maxInt(1, sz.X-dp(gtx, 48)), sz.Y)}
			return vcenter(gtx, sz.Y, func(gtx layout.Context) layout.Dimensions {
				return text(gtx, th, 15, theme.Regular, fg, label())
			})
		})
		return layout.Dimensions{Size: sz}
	}
}

// leaveChannel is Slack's maybeLeaveChannel (boot-shared): the workspace's
// general channel can't be left (LeaveChannelError CANT_LEAVE_GENERAL: an
// alert, OK only); a public channel is left at once; a private one asks
// first with LeaveChannel ("Leave <name>", Cancel / Leave Channel).
func leaveChannel(h Host, convID, kind, name string, general bool) {
	msg := "You left #" + name
	if kind == "private" {
		msg = "You left " + name
	}
	MaybeLeaveChannel(h, name, kind, general, func() { actLeave(h, convID, name, msg) })
}

// MaybeLeaveChannel is maybeLeaveChannel's asking part: the #general
// alert, leave (the caller's) at once for a public channel, or the
// LeaveChannel confirmation for a private one. The channel browser's
// Leave button runs it too (useChannelExplorer onClickLeave).
func MaybeLeaveChannel(h Host, name, kind string, general bool, leave func()) {
	if general {
		// LeaveChannelError (the channels I18n): renderAlert, a
		// DeprecatedDialog with truncateTitle false (c-dialog metrics, the
		// close button first, the title wrapping), its title the channel's
		// InlineChannelEntity (a public channel's hash icon and name)
		pre, post := entityTitle(nsChannels.RT("Membership is required in {channelName}", "channelName", "#"), "channelName")
		m := NewModal(h, ModalOpts{Title: pre, TitleIcon: "hash", TitleAfter: name + post, CDialog: true, CloseFirst: true, EnterSubmits: true,
			Body: func(gtx layout.Context) layout.Dimensions {
				th := h.Theme()
				return para(gtx, th, 15, 22, theme.Regular, colorsOf(th).Fg,
					nsChannels.T("Every workspace has one channel that contains all the members of this workspace — this is that channel for you."), 0)
			},
			Buttons: []*ModalButton{{Label: nsDialog.T("OK"), Kind: BtnPrimary, Do: func() bool { return true }}}})
		h.ShowOverlay(m)
		return
	}
	if kind != "private" {
		leave()
		return
	}
	// LeaveChannel (the groups I18n): a c-sk-modal whose ModalTitleBar
	// title is "Leave {group}" with the channel's InlineChannelEntity (a
	// private channel's lock and name), Cancel and the autofocused danger
	// Leave Channel
	pre, post := entityTitle(nsGroups.RT("Leave {group}", "group", "#"), "group")
	ok := &ModalButton{Label: nsGroups.T("Leave Channel"), Kind: BtnDanger, Do: func() bool { leave(); return true }}
	th := h.Theme()
	h.ShowOverlay(NewModal(h, ModalOpts{Title: pre, TitleIcon: "lock", TitleAfter: name + post, AutoFocus: ok,
		Body: func(gtx layout.Context) layout.Dimensions {
			return para(gtx, th, 15, 22, theme.Regular, colorsOf(th).Fg,
				nsGroups.T("When you leave a private channel, you’ll no longer be able to see any of its messages. To rejoin this channel later, you’ll need to be invited."), 0)
		},
		Buttons: []*ModalButton{{Label: nsDialog.T("Cancel"), Kind: BtnOutline}, ok}}))
}

// entityTitle is an i18n title's text before and after its arg (a channel
// entity the modal draws as TitleIcon and TitleAfter).
func entityTitle(parts []i18n.Part, arg string) (pre, post string) {
	seen := false
	for _, p := range parts {
		switch {
		case p.Arg == arg:
			seen = true
		case seen:
			post += p.Text
		default:
			pre += p.Text
		}
	}
	return pre, post
}

// LeaveConversation is /leave's submitLeave for convID (the composer's;
// core.LeaveCommand picked it): close, for a DM or group DM, is
// closeChannelApi (actClose); a channel goes through maybeLeaveChannel
// (leaveChannel: the #general alert, a private channel's confirmation).
func LeaveConversation(h Host, convID string, close bool) {
	if close {
		actClose(h, convID)
		return
	}
	var c core.Conv
	if a := h.Core(); a != nil {
		c, _ = a.Conv(convID)
	}
	name := convTitle(h, c)
	if name == "" {
		name = convID
	}
	leaveChannel(h, convID, c.Kind, name, c.IsGeneral)
}

// actClose is closeChannelApi for a DM or group DM (core.CloseConversation:
// conversations.close, submitClose's "Close an MPIM, IM, or code
// channel"): Close conversation, and /leave in one. A failed close is
// submitClose's, which nothing catches: no alert (Clack logs it).
func actClose(h Host, convID string) {
	a := h.Core()
	if a == nil {
		h.Toast("Not connected yet")
		return
	}
	run(h, func(ctx context.Context) (struct{}, error) { return struct{}{}, a.CloseConversation(ctx, convID) }, func(_ struct{}, err error) {
		if err != nil {
			log.Printf("popups: conversations.close: %v", err)
			return
		}
		h.Toast("Conversation closed")
		h.Navigate("threads")
	})
}

// actLeave leaves channel convID (name). A failed leave is
// maybeLeaveChannel's leaveAndHandleErrors (LeaveChannelError,
// LeaveFailed); name "" (no caller now: DMs close through actClose) only
// logs, as submitClose's failures do.
func actLeave(h Host, convID, name, okMsg string) {
	a := h.Core()
	if a == nil {
		h.Toast("Not connected yet")
		return
	}
	leave := func(ctx context.Context) error { return a.Leave(ctx, convID) }
	run(h, func(ctx context.Context) (struct{}, error) { return struct{}{}, leave(ctx) }, func(_ struct{}, err error) {
		if err != nil {
			if name == "" {
				log.Printf("popups: conversations.close: %v", err)
				return
			}
			LeaveFailed(h, convID, name, err, leave)
			return
		}
		h.Toast(okMsg)
		h.Navigate("threads")
	})
}

// ---- team menu (Hack Club ▾) ----

// NewTeamMenu builds the workspace menu (320 wide) below anchor. switcher
// rows (ui's workspace list and Add workspace) go under the header, then a
// divider; they have no divider of their own.
func NewTeamMenu(h Host, anchor image.Point, switcher ...MenuItem) *Menu {
	snap, _ := actSnapshot(h)
	team := snap.Team
	if team.Name == "" {
		team.Name = "Hack Club"
	}
	domain := workspaceMenuDomain(h, snap)
	header := func(gtx layout.Context, hl bool) layout.Dimensions {
		th := h.Theme()
		cl := colorsOf(th)
		sz := image.Pt(gtx.Constraints.Max.X, dp(gtx, 52))
		fg, fg2, chev := cl.Fg, cl.Fg2, cl.Fg2
		if hl {
			fill(gtx, image.Rectangle{Max: sz}, cl.Highlight)
			fg, fg2, chev = cl.HighText, cl.HighText, cl.HighText
		}
		x := dp(gtx, 24)
		at(gtx, image.Pt(x, (sz.Y-dp(gtx, 36))/2), func(gtx layout.Context) layout.Dimensions {
			return workspaceTile(gtx, h, team.ID, team.Name, team.Icon, 36)
		})
		x += dp(gtx, 48)
		tw := maxInt(1, sz.X-x-dp(gtx, 24+15+8))
		at(gtx, image.Pt(x, dp(gtx, 6)), func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints = layout.Constraints{Max: image.Pt(tw, dp(gtx, 22))}
			return text(gtx, th, 15, theme.Bold, fg, team.Name)
		})
		at(gtx, image.Pt(x, dp(gtx, 27)), func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints = layout.Constraints{Max: image.Pt(tw, dp(gtx, 20))}
			return text(gtx, th, 13, theme.Regular, fg2, domain)
		})
		at(gtx, image.Pt(sz.X-dp(gtx, 24+15), (sz.Y-dp(gtx, 15))/2), func(gtx layout.Context) layout.Dimensions {
			return icon(gtx, "chevron-right", 15, chev)
		})
		return layout.Dimensions{Size: sz}
	}
	// the workspace menu's strings (makeMenuItemIcon, useSwitchWorkspaceMenu)
	//
	// The team blurb: Slack's HomeHeaderMenu (q56z, build 1359418bd580)
	// clicks it only on a non-Grid team for an admin ("Edit workspace
	// details"). On Grid under workspace_switcher_improvements (on for the
	// account) it is the workspace-switcher submenu, the org's workspaces
	// as sidebar filters, which needs the org's workspace list; Clack
	// doesn't load it, so the row does nothing.
	items := []MenuItem{
		{Key: "team-blurb-menu-item", Widget: header},
		Sep(),
	}
	if len(switcher) > 0 {
		items = append(items, switcher...)
		items = append(items, Sep())
	}
	// "Invite people to …" (key invite-people, show: canUserSeeInviteModal)
	// opens the invite modal from the team menu (invite.go)
	if CanInvite(h) {
		items = append(items,
			MenuItem{Key: LabelKey("Invite people to " + team.Name), Label: nsIa4.T("Invite people to {teamDisplayName}", "teamDisplayName", team.Name),
				Do: func() { OpenInviteModal(h, InviteFromTeamMenu) }},
			Sep())
	}
	items = append(items, MenuItem{Label: "Preferences", Do: actPreferences(h)}.In(nsIa4))
	if f := CheckForUpdates; f != nil {
		label, ok := "Check for Updates…", true
		if UpdateItemLabel != nil {
			label, ok = UpdateItemLabel()
		}
		items = append(items, MenuItem{Key: "check-for-updates", Label: label, Disabled: !ok, Do: f})
	}
	if tools := teamMenuTools(h); len(tools) > 0 {
		// "tools-and-settings-submenu": titled "Tools" when it holds only
		// tools (Clack draws none of the admin settings rows)
		items = append(items, MenuItem{Key: "tools-and-settings-submenu", Label: nsIa4.T("Tools"), Sub: tools})
	}
	items = append(items, Sep())
	// qr-code-signin-mobile ("Sign in on mobile") opens Slack's QR code
	// modal (auth.magicLogins.create drawn as a QR code), which Clack
	// doesn't have, so the row is left out. Join or leave workspaces is a
	// link to the team's site, on Grid for anyone but frontline members.
	// open-desktop-app ("Open the Slack App") is web-only (!isDesktop).
	if snap.EnterpriseID != "" && !actSelf(h).Frontline {
		items = append(items, MenuItem{Key: "join-leave-workspaces", Label: nsIa4.T("Join or leave workspaces"), External: true,
			Do: func() { menuOpenTeamPage(h, "") }})
	}
	items = append(items, MenuItem{Key: "sign-out", Label: nsIa4.T("Sign out"), Do: actSignOut(h)})
	return NewMenuOpts(h, items, MenuOpts{Anchor: pointRect(anchor), Width: 320})
}

// workspaceMenuDomain returns the workspace or Enterprise Grid host shown under
// the workspace name in the team menu header (e.g. mercor.enterprise.slack.com
// rather than a sub-workspace subdomain on Enterprise Grid).
func workspaceMenuDomain(h Host, snap core.Snapshot) string {
	if c := h.Core(); c != nil && c.C != nil {
		if snap.EnterpriseID != "" {
			if host := hostOfURL(c.C.Creds.EnterpriseURL); host != "" {
				return host
			}
		}
		if host := hostOfURL(c.C.Creds.TeamURL); host != "" {
			return host
		}
	}
	if snap.EnterpriseID != "" || snap.Team.Domain == "" || snap.Team.Domain == "hackclub" {
		return teamDomain(h) + ".enterprise.slack.com"
	}
	return teamDomain(h) + ".slack.com"
}

func hostOfURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if !strings.HasSuffix(host, ".slack.com") && !strings.HasSuffix(host, ".slack-gov.com") {
		return ""
	}
	return host
}

// teamMenuTools is HomeHeaderMenu's tools list (a2) as far as Clack draws
// it. Left out: "Customize workspace" (its gate is the team's custom
// prefs Clack doesn't read), "Organization analytics" (org admins), and
// "Workflow Builder" (key launch-workflow-builder, for non-guests), which
// opens Slack's in-client Workflows › Managed by you view
// (toWorkflowsTabbedView), a view Clack doesn't have.
//
// "Workspace analytics" (key workspace-analytics) shows when the viewer
// may see the workspace's analytics (A8Mg P: not a guest; an admin, or
// anyone while the stats_only_admins team pref is off; Clack can't read
// VIEW_OVERVIEW_ANALYTICS grants). On a workspace (a T… team, all Clack
// signs in to) it is a link to the gantry page /manage/{team}/analytics
// on app.slack.com (buildGantryUrl); only an org-level client opens the
// workspace picker instead.
func teamMenuTools(h Host) []MenuItem {
	a := h.Core()
	if a == nil {
		return nil
	}
	self := actSelf(h)
	if self.Guest {
		return nil
	}
	team := a.Interactive().TeamID()
	if team == "" {
		return nil
	}
	if v, ok := a.TeamPref("stats_only_admins"); ok && !self.IsAdmin && !self.IsOwner {
		switch strings.TrimSpace(string(v)) {
		case "false", "0", `""`: // !!getTeamPref is false
		default:
			return nil
		}
	}
	return []MenuItem{{Key: "workspace-analytics", Label: nsIa4.T("Workspace analytics"), External: true,
		Do: func() { menuOpenURL(h, "https://app.slack.com/manage/"+team+"/analytics") }}}
}

// actSelf is the viewer (zero before boot).
func actSelf(h Host) core.User {
	if a := h.Core(); a != nil {
		return a.Self()
	}
	return core.User{}
}

// menuOpenURL opens a menu row's link in the browser (tests swap it).
var menuOpenURL = srOpenLink

// menuOpenTeamPage is openAuthenticatedUrlInBrowser / an href to the
// team's site: the workspace's web address plus path.
func menuOpenTeamPage(h Host, path string) {
	a := h.Core()
	if a == nil || a.TeamURL() == "" {
		return
	}
	menuOpenURL(h, a.TeamURL()+strings.TrimPrefix(path, "/"))
}

// ---- user menu (avatar, bottom-left; opens upward) ----

// NewUserMenu builds the viewer's menu (300 wide) above anchor.
func NewUserMenu(h Host, anchor image.Point) *Menu {
	var self core.User
	if a := h.Core(); a != nil {
		self = a.Self()
	}
	snap, _ := actSnapshot(h)
	teamName := snap.Team.Name
	if teamName == "" {
		teamName = "Hack Club"
	}
	away := self.Presence == "away"
	hasStatus := self.StatusText != "" || self.StatusEmoji != ""
	now := time.Now()
	paused := actPaused(now)

	var menu *Menu
	var clearBtn widget.Clickable
	cleared := false
	clearStatus := func() {
		cleared = true
		actDo(h, nsClassicNav.T("Status cleared"), func(ctx context.Context, a *core.App) error { return a.SetStatus(ctx, "", "", 0) })
	}

	header := func(gtx layout.Context, _ bool) layout.Dimensions {
		th := h.Theme()
		cl := colorsOf(th)
		sz := image.Pt(gtx.Constraints.Max.X, dp(gtx, 56))
		x := dp(gtx, 24)
		at(gtx, image.Pt(x, dp(gtx, 10)), func(gtx layout.Context) layout.Dimensions {
			return avatar(gtx, h, self.Avatar, 36)
		})
		x += dp(gtx, 48)
		tw := maxInt(1, sz.X-x-dp(gtx, 24))
		at(gtx, image.Pt(x, dp(gtx, 9)), func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints = layout.Constraints{Max: image.Pt(tw, dp(gtx, 22))}
			return text(gtx, th, 15, theme.Black, cl.Fg, userName(self))
		})
		label := nsClassicNav.T("Active")
		if away {
			label = nsClassicNav.T("Away")
		}
		at(gtx, image.Pt(x, dp(gtx, 30)), func(gtx layout.Context) layout.Dimensions {
			h20 := dp(gtx, 18)
			at(gtx, image.Pt(0, (h20-dp(gtx, 8))/2), func(gtx layout.Context) layout.Dimensions {
				return presenceDot(gtx, th, !away, 8)
			})
			at(gtx, image.Pt(dp(gtx, 14), 0), func(gtx layout.Context) layout.Dimensions {
				return vcenter(gtx, h20, func(gtx layout.Context) layout.Dimensions {
					return text(gtx, th, 13, theme.Regular, cl.Fg2, label)
				})
			})
			return layout.Dimensions{}
		})
		return layout.Dimensions{Size: sz}
	}

	status := func(gtx layout.Context, hl bool) layout.Dimensions {
		th := h.Theme()
		cl := colorsOf(th)
		sz := image.Pt(gtx.Constraints.Max.X, dp(gtx, 55))
		box := image.Rect(dp(gtx, 20), dp(gtx, 8), sz.X-dp(gtx, 20), dp(gtx, 48))
		border := cl.InputBorder
		if hl {
			border = cl.Focus
		}
		rrect(gtx, box, dp(gtx, 4), border)
		rrect(gtx, box.Inset(border1(gtx)), dp(gtx, 4)-border1(gtx), cl.Bg)
		bh := box.Dy()
		x := box.Min.X + dp(gtx, 12)
		right := box.Max.X - dp(gtx, 12)
		if hasStatus {
			if clearBtn.Clicked(gtx) && !cleared {
				clearStatus()
				if menu != nil {
					menu.closeAll()
				}
			}
			cs := dp(gtx, 24)
			right = box.Max.X - dp(gtx, 6) - cs
			at(gtx, image.Pt(right, box.Min.Y+(bh-cs)/2), func(gtx layout.Context) layout.Dimensions {
				return iconButton(gtx, &clearBtn, "close-small", 24, 16, cl.Fg2, cl.BgHover, 4)
			})
			right -= dp(gtx, 4)
			if self.StatusEmoji != "" {
				at(gtx, image.Pt(x, box.Min.Y+(bh-dp(gtx, 20))/2), func(gtx layout.Context) layout.Dimensions {
					return emojiImage(gtx, h, self.StatusEmoji, 20)
				})
			}
		} else {
			at(gtx, image.Pt(x, box.Min.Y+(bh-dp(gtx, 20))/2), func(gtx layout.Context) layout.Dimensions {
				return icon(gtx, "emoji", 20, cl.Fg3)
			})
		}
		x += dp(gtx, 28)
		label, col := nsClassicNav.T("Update your status"), cl.Fg3
		if hasStatus {
			label, col = self.StatusText, cl.Fg
			if label == "" {
				label = strings.Trim(self.StatusEmoji, ":")
			}
		}
		at(gtx, image.Pt(x, box.Min.Y), func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints = layout.Constraints{Max: image.Pt(maxInt(1, right-x), bh)}
			return vcenter(gtx, bh, func(gtx layout.Context) layout.Dimensions {
				return text(gtx, th, 15, theme.Regular, col, label)
			})
		})
		return layout.Dimensions{Size: sz}
	}

	// PresenceToggle (classic_nav): "Set yourself as <strong>{presenceLabel}</strong>"
	setAs := func(label string) func(gtx layout.Context, hl bool) layout.Dimensions {
		return actRichRow(h, nsClassicNav.RT("Set yourself as <strong>{presenceLabel}</strong>", "presenceLabel", nsClassicNav.T(label)))
	}
	presence := MenuItem{Widget: setAs("away"), Do: func() {
		actDo(h, "You're set to away", func(ctx context.Context, a *core.App) error { return a.SetPresence(ctx, "away") })
	}}
	if away {
		presence = MenuItem{Widget: setAs("active"), Do: func() {
			actDo(h, "You're set to active", func(ctx context.Context, a *core.App) error { return a.SetPresence(ctx, "auto") })
		}}
	}

	snooze := func(minutes func(now time.Time) int) func() {
		return func() { actSnooze(h, minutes(time.Now())) }
	}
	fixed := func(n int) func(time.Time) int { return func(time.Time) int { return n } }
	var notif []MenuItem
	if paused {
		notif = append(notif, MenuItem{Key: LabelKey("Resume notifications"), Label: nsDND.T("Resume notifications"), Do: func() {
			a := h.Core()
			if a == nil {
				h.Toast("Not connected yet")
				return
			}
			run(h, func(ctx context.Context) (struct{}, error) { return struct{}{}, a.SetDND(ctx, 0) }, func(_ struct{}, err error) {
				if err != nil {
					log.Printf("popups: dnd.endSnooze: %v", err) // endDndSnooze logs "Failed to turn off DND (SNOOZE)", no toast
					return
				}
				actDNDUntil = time.Time{}
				h.Toast("Notifications resumed")
			})
		}}, Sep())
	}
	// the do_not_disturb menu's strings
	notif = append(notif, inAll(nsDND, []MenuItem{
		{Header: "Pause notifications for…"},
		{Label: "30 minutes", Do: snooze(fixed(30))},
		{Label: "1 hour", Do: snooze(fixed(60))},
		{Label: "2 hours", Do: snooze(fixed(120))},
		{Label: "Until tomorrow", Do: snooze(func(now time.Time) int { return actMinutesUntil(now, actTomorrow9(now)) })},
		{Label: "Until next week", Do: snooze(func(now time.Time) int { return actMinutesUntil(now, actNextMonday9(now)) })},
		{Label: "Custom…", Do: func() { h.ShowOverlay(actNewPauseModal(h)) }},
		Sep(),
		{Label: "Edit your working hours", Do: func() { openPreferences(h, "availability") }},
	})...)
	// "You can choose to always allow notifications from VIPs <Link>in
	// preferences.</Link>", as the menu's footnote
	notif = append(notif, MenuItem{Key: LabelKey("You can choose to always allow notifications from VIPs in preferences."),
		Note: i18n.Plain(nsDND.RT("You can choose to always allow notifications from VIPs <Link>in preferences.</Link>"))})
	notifState := nsClassicNav.T("On")
	if paused {
		notifState = nsClassicNav.T("Paused")
	}

	items := []MenuItem{
		{Widget: header},
		{Widget: status, DoCtx: func(gtx layout.Context) {
			if hasStatus && (cleared || clearBtn.Clicked(gtx)) {
				if !cleared {
					clearStatus()
				}
				return
			}
			h.ShowOverlay(NewSetStatusModal(h))
		}},
		presence,
		MenuItem{Label: "Notifications", Right: notifState, Sub: notif}.In(nsClassicNav),
		Sep(),
		MenuItem{Label: "Profile", Do: func() {
			if OpenOwnProfile != nil {
				OpenOwnProfile()
				return
			}
			// a host without the ui root's hooks (OpenOwnProfile unset):
			// the same full profile, through the host's pane
			pfOpenFull(h, actSelfID(h))
		}}.In(nsClassicNav),
		MenuItem{Label: "Preferences", Do: actPreferences(h)}.In(nsClassicNav),
		// account-settings: openAuthenticatedUrlInBrowser(team, "/account/settings")
		{Key: "account-settings", Label: nsClassicNav.T("Account settings"), External: true, Do: func() { menuOpenTeamPage(h, "account/settings") }},
		Sep(),
		{Key: "sign-out", Label: nsClassicNav.T("Sign out of {teamDisplayName}", "teamDisplayName", teamName), Do: actSignOut(h)},
	}
	menu = NewMenuOpts(h, items, MenuOpts{Anchor: pointRect(anchor), Side: Above})
	return menu
}

// actSnooze pauses notifications for n minutes (core.SetDND).
func actSnooze(h Host, n int) {
	a := h.Core()
	if a == nil {
		h.Toast("Not connected yet")
		return
	}
	run(h, func(ctx context.Context) (struct{}, error) { return struct{}{}, a.SetDND(ctx, n) }, func(_ struct{}, err error) {
		if err != nil {
			log.Printf("popups: dnd.setSnooze: %v", err) // snoozeNotifications logs "Failed to snooze notifications", no toast
			return
		}
		actDNDUntil = time.Now().Add(time.Duration(n) * time.Minute)
		h.Toast("Notifications paused")
	})
}

// actNewPauseModal is Slack's "Pause Notifications" dialog (pause.png):
// 520 wide, "Pause notifications until…" + a full-width 36px date field
// ("November 6th, 2026", input look), "Time" + a full-width time select,
// footer with only Save → core.SetDND(minutes until then).
func actNewPauseModal(h Host) *Modal {
	now := time.Now()
	start := dtCeil(now, 60)
	day := &dtDate{Day: dtDay(start), Min: dtDay(now), Style: dtLong, Plain: true}
	tm := &dtTime{Mins: dtMins(start), NoIcon: true}
	tm.From = func() int {
		if n := time.Now(); dtSameDay(day.Day, n) {
			return dtMins(n)
		}
		return 0
	}
	var m *Modal
	body := func(gtx layout.Context) layout.Dimensions {
		th := h.Theme()
		cl := colorsOf(th)
		org := dtModalOrigin(gtx, m)
		w := gtx.Constraints.Max.X
		lbl := func(y int, s string) {
			at(gtx, image.Pt(0, y), func(gtx layout.Context) layout.Dimensions {
				return vcenter(gtx, dp(gtx, 22), func(gtx layout.Context) layout.Dimensions {
					return text(gtx, th, 15, theme.Bold, cl.Fg, s)
				})
			})
		}
		lbl(dp(gtx, 2), nsDND.T("Pause notifications until…"))
		y := dp(gtx, 34)
		at(gtx, image.Pt(0, y), func(gtx layout.Context) layout.Dimensions {
			return day.Layout(gtx, h, org.Add(image.Pt(0, y)), w, dtLarge)
		})
		lbl(dp(gtx, 90), nsDND.T("Time"))
		y = dp(gtx, 120)
		at(gtx, image.Pt(0, y), func(gtx layout.Context) layout.Dimensions {
			return tm.Layout(gtx, h, org.Add(image.Pt(0, y)), w, dtLarge)
		})
		return layout.Dimensions{Size: image.Pt(w, dp(gtx, 176))}
	}
	m = NewModal(h, ModalOpts{Title: nsDND.T("Pause Notifications"), CDialog: true, PadX: 24, HeadH: 66, Body: body, Buttons: []*ModalButton{
		{Label: nsDND.T("Save"), Kind: BtnPrimary, Do: func() bool {
			until, n := dtAt(day.Day, tm.Mins), time.Now()
			if !until.After(n) {
				h.Toast("Choose a time in the future")
				return false
			}
			actSnooze(h, actMinutesUntil(n, until))
			return true
		}},
	}})
	return m
}

// actRichRow is a 28px menu row of an rt() string's parts, its <strong>
// and <b> runs bold, with Slack's highlight.
func actRichRow(h Host, parts []i18n.Part) func(gtx layout.Context, hl bool) layout.Dimensions {
	return func(gtx layout.Context, hl bool) layout.Dimensions {
		th := h.Theme()
		cl := colorsOf(th)
		sz := image.Pt(gtx.Constraints.Max.X, dp(gtx, 28))
		fg := cl.Fg
		if hl {
			fill(gtx, image.Rectangle{Max: sz}, cl.Highlight)
			fg = cl.HighText
		}
		x := dp(gtx, 24)
		for _, p := range parts {
			w, s := theme.Regular, p.Text
			if p.Tag == "strong" || p.Tag == "b" {
				w = theme.Bold
			}
			at(gtx, image.Pt(x, 0), func(gtx layout.Context) layout.Dimensions {
				return vcenter(gtx, sz.Y, func(gtx layout.Context) layout.Dimensions {
					return text(gtx, th, 15, w, fg, s)
				})
			})
			x += textW(gtx, th, 15, w, s)
		}
		return layout.Dimensions{Size: sz}
	}
}
