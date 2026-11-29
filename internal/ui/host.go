package ui

import (
	"image"
	"net/url"
	"strings"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/imgcache"
	"github.com/some-du6e/clack/internal/richtext"
	"github.com/some-du6e/clack/internal/ui/messages"
	"github.com/some-du6e/clack/internal/ui/popups"
	"github.com/some-du6e/clack/internal/ui/shortcut"
	"github.com/some-du6e/clack/internal/ui/theme"
	"github.com/some-du6e/clack/internal/ui/uipref"
)

// ---- shared Host methods (docs/NATIVE.md) ----

// Theme returns the shared theme.
func (a *App) Theme() *theme.Theme { return a.th }

// PrimaryChannel is the channel the primary view shows ("" when it isn't a
// channel): the thread header hides its channel name for it
// (messages.PrimaryHost).
func (a *App) PrimaryChannel() string {
	if r := a.router.Current(); r.Page() == "c" {
		return r.Channel()
	}
	return ""
}

// UserAttention is messages.AttentionHost: Slack's
// isUserAttentionOnThread (the window has the focus and no overlay is
// open) gates marking a thread read.
func (a *App) UserAttention() bool {
	if !a.focused {
		return false
	}
	for _, o := range a.overlays {
		if !o.Dismissed() && !invisible(o) {
			return false
		}
	}
	return true
}

// AttentionLost counts the times UserAttention went false: the window
// lost the focus, or an overlay that counts opened. A view comparing the
// attention of the frames it draws learns of a change it drew no frame
// for (a minimized or hidden window draws none), as Slack's
// componentDidUpdate sees every change of isUserAttentionOnThreadsView.
func (a *App) AttentionLost() uint64 { return a.attLost }

// setFocused is the window's focus as a ConfigEvent has it (a loss
// counts: AttentionLost).
func (a *App) setFocused(on bool) {
	if s := a.Slick(); s != nil {
		s.SetFocused(on) // Electron's browser-window-focus for main halves
	}
	if on {
		if !a.focused {
			a.tickle("focus")     // handleWindowFocusEvent (presence_activity.go)
			go a.refreshLibrary() // a Library index past its TTL, fetched again (library_prefs.go)
		}
		a.focused = true
		return
	}
	a.loseFocus()
}

// loseFocus is the window losing the focus (AttentionLost).
func (a *App) loseFocus() {
	if a.focused {
		a.attLost++
	}
	a.focused = false
}

// Images returns the shared image cache.
func (a *App) Images() *imgcache.Cache { return a.images }

// Navigate switches the primary view and pushes history.
func (a *App) Navigate(route string) {
	r := Route(route)
	if r == "" {
		return
	}
	a.canvasNavigated() // a navigation still waiting for its file or message is dropped (canvas_open.go)
	split := r.Channel() != "" && a.SplitViewOK()
	// a jump to a message or thread of a file channel (a link, a search
	// result, a notification) is Slack's jumpToMessage (canvas_open.go): a
	// canvas's opens the canvas (a mention at its section, a comment with
	// its thread), a list's the list at the record, in the container the
	// click came from (getTargetContainer: from the split view, its own
	// stand-ins). The split modifier click on such a link is the same
	// jump: openPermalinkInClient's "message" case doesn't pass
	// shouldOpenInSplitView on
	if ch, th, ts := r.Channel(), r.Thread(), r.Message(); ch != "" && (th != "" || ts != "") &&
		a.jumpInstead(ch, th, ts, a.jumpWhere(), func() { a.Navigate(route) }) {
		return
	}
	// Slack's split modifier click (maybeOpenInSurface) opens the route
	// in the split view, a file channel's toChannel as the split view's
	// RedirectFileChannel says (OpenSplit); a conversation opened from
	// inside the split view stays there
	if split && (a.splitClick() || a.pane == paneSplit) {
		a.OpenSplit(route)
		return
	}
	// the main view's toChannel into a file channel is its canvas or its
	// list (RedirectFileChannel's toCanvas, toList)
	if ch := r.Channel(); ch != "" && r.Thread() == "" && r.Message() == "" && a.redirectInstead(ch, "", fileTo{
		canvas: a.OpenCanvasFull,
		list:   a.OpenListFull,
	}, func() { a.Navigate(route) }, nil) {
		return
	}
	if r.Page() == "search" {
		a.searchQuery = r.Query() // routes carry it URL-escaped (popups' search)
		if q, err := url.QueryUnescape(a.searchQuery); err == nil {
			a.searchQuery = q
		}
	}
	prev := a.router.Current()
	a.router.Push(r)
	a.switchAt, a.switchTo = time.Now(), r
	a.afterRoute(prev, r)
}

// openDefault picks the first route after boot: the last channel, else the
// first sidebar channel.
func (a *App) openDefault() {
	m := a.model()
	if a.lastChannel != "" && m.conv(a.lastChannel) != nil {
		a.Navigate("c/" + a.lastChannel)
		return
	}
	for _, s := range m.Sections {
		for _, id := range s.Rows {
			if c := m.conv(id); c != nil && c.Kind == "channel" {
				a.Navigate("c/" + id)
				return
			}
		}
	}
	a.Navigate("threads")
}

// Back goes back in history.
func (a *App) Back() {
	a.canvasNavigated() // a navigation still waiting for its file is dropped (canvas_open.go)
	prev := a.router.Current()
	for {
		r, ok := a.router.Back()
		if !ok {
			return
		}
		// outside Simplified layout mode the history skips the BBM tab's
		// entries (B69+ getStackWithoutBBMEntries)
		if isBBMRoute(r) && !a.bbmOn() && a.router.CanBack() {
			continue
		}
		a.afterRoute(prev, r)
		return
	}
}

// Forward goes forward in history.
func (a *App) Forward() {
	a.canvasNavigated() // a navigation still waiting for its file is dropped (canvas_open.go)
	prev := a.router.Current()
	for {
		r, ok := a.router.Forward()
		if !ok {
			return
		}
		if isBBMRoute(r) && !a.bbmOn() && a.router.CanForward() {
			continue
		}
		a.afterRoute(prev, r)
		return
	}
}

// onPlace, set by mount_features.go, feeds the search popover's Recent
// places (Slack's navigation history: conversations and pages).
var onPlace func(id, title, icon string)

func (a *App) afterRoute(prev, r Route) {
	a.leaveJoinBanner(prev, r) // maybeHideChannelJoinBanner (joinbanner.go)
	// The cached views outlive a visit; a page that keeps state for one
	// visit (Slack's components unmount on a route change) hears that it
	// was left.
	if prev != r {
		if old, ok := a.views[prev].(interface{ PageLeft() }); ok {
			old.PageLeft()
		}
	}
	a.slickRoute(r)
	a.bbmAfterRoute(prev, r) // Simplified layout mode's container (bbm.go)
	if onPlace != nil {
		switch p := r.Page(); {
		case r.Channel() != "":
			onPlace(r.Channel(), "", "")
		case p != "" && p != "search" && p != "c" && pageTitle(r) != "":
			onPlace("view:"+p, pageTitle(r), pageIcon(p))
		}
	}
	ch := r.Channel()
	a.fileOpenedRoute(r) // FileOpenSubscriber: Recently viewed (files_open.go)
	a.trackPreviewRoute(prev, r)
	if a.data != nil && a.data.core != nil {
		a.data.core.SetSelected(ch) // Slack's currentlySelectedId: a previewed channel gets a sidebar row
		// maybeRecordRecentNavigationEvent (desktop_search_recents_write)
		if id := ch; id != "" || core.SlackPageIDs[r.Page()] != "" {
			if id == "" {
				id = core.SlackPageIDs[r.Page()]
			}
			a.data.core.RecordRecentNavigation(id, "")
		}
	}
	a.leavePageSecondary(r) // secondary_channel.go
	if prev.Channel() != ch {
		// leaving a channel closes its thread/details pane (Slack keeps the
		// pane only within the same conversation).
		if a.secondary.kind != secNone && a.secondary.channel != ch {
			w := a.secondary.width
			a.secondary = secondaryState{width: w}
		}
	}
	if ch != "" && r.Message() == "" && prev.Channel() != ch && !a.navHasStart {
		// entered with no message to start at (a sidebar click, Back):
		// Slack's determineTimestamps, the newest messages when there are
		// unreads, else where the conversation was left (ChannelView.Entered)
		if e, ok := a.convoFor(ch, "").list.(interface{ Entered() }); ok {
			e.Entered()
		}
	}
	if ts := r.Thread(); ts != "" {
		a.OpenThread(ch, ts)
	}
	if ts := r.Message(); ts != "" {
		// a permalink: the channel scrolled to the message, flashed
		// (ChannelView.Highlight; a thread pane on ch stays open)
		if h, ok := a.convoFor(ch, "").list.(interface{ Highlight(string) }); ok {
			h.Highlight(ts)
		}
	}
	if ch != "" {
		a.lastChannel = ch
		if a.data != nil {
			a.data.opened(ch)
		}
	}
	if r.Page() != "search" {
		a.searchQuery = ""
	}
	a.focusAfterNavigate(prev, r)
	a.savePrefsSoon()
	a.Invalidate()
}

// focusAfterNavigate is Slack's TRANSITION_FOCUS_NAVIGATE_LISTENER
// (client-boot, build 2cd9270e786c): after a navigation the focus moves
// to the view that changed, unless an overlay is open (n7.ZV) or the view
// asked for preventMoveFocus (toChannel's default is false). For a
// channel in the primary view getFocusKeyForView (IWmV) picks
// MESSAGE_PANE_MESSAGE_INPUT, or the message list for a permalink (ts) or
// a remembered list focus (lastFocusTs); shouldForceFocus (odUS) forces
// it where you can post (9a8+ C: canUserPostInChannel), and MessagePane-
// Input's onFocusTransition focuses the input. A preview or an archived
// channel has a footer in place of the input, so nothing takes the focus.
// Threads (r.Thread) are OpenThread's.
func (a *App) focusAfterNavigate(prev, r Route) {
	ch := r.Channel()
	if ch == "" || prev == r || r.Thread() != "" || r.Message() != "" {
		return
	}
	a.focusChannelComposer(ch)
}

// focusChannelComposer is the channel view's onFocusTransition: its
// message input takes the focus, unless an overlay is open or the channel
// has a footer in its place (a preview, an archived channel).
func (a *App) focusChannelComposer(ch string) {
	if a.data == nil || a.data.core == nil {
		return // no workspace (a shell under test): nothing to mount
	}
	if a.overlayOpen() {
		return
	}
	c := a.convoFor(ch, "")
	switch a.footerFor(c) {
	case footNone:
	case footPending: // the input mounts once membership is known (layoutConvo)
		c.focusKnown = true
		return
	default:
		return
	}
	switch {
	case c.edit != nil && !c.edit.Done():
		c.edit.Focus()
	case c.comp != nil:
		c.comp.Focus()
	}
}

// overlayOpen reports an overlay still up (n7.ZV: no focus move then).
func (a *App) overlayOpen() bool {
	for _, o := range a.overlays {
		if !o.Dismissed() && !invisible(o) {
			return true
		}
	}
	return false
}

// visibleOverlays reports whether the overlay list holds anything but
// invisible pumps, dismissed ones included (they still draw while they
// go). popups' runFor keeps a pump in the list while a closed modal's
// request finishes, up to 3 minutes for a profile photo's upload, and no
// such pump may hold the focus, the read marks or the split view.
func (a *App) visibleOverlays() bool {
	for _, o := range a.overlays {
		if !invisible(o) {
			return true
		}
	}
	return false
}

// ApplyCoreEvent shows a core event in the message views now, on the UI
// goroutine (a reaction picked this frame; popups.React).
func (a *App) ApplyCoreEvent(ev core.Event) {
	if a.data != nil && a.data.core != nil {
		messages.ApplyEvent(a.data.core, ev)
	}
}

// OpenQuickSwitcher opens the jumper. The composer calls it after Mod+K
// with text selected: Slack's SlackKeyboard binding shows the coachmark
// (onCmdKWhenSelected) and returns true, so the key goes on to the jumper.
func (a *App) OpenQuickSwitcher() { a.openSwitcher() }

// activeRail maps the current route to a rail tab.
func (a *App) activeRail() string {
	switch p := a.router.Current().Page(); p {
	case "dms":
		return "dms"
	case "activity":
		return "activity"
	case "files":
		return "files"
	case "later":
		return "later"
	case "more", "directories", "huddles", "workflows":
		if p == "more" {
			return "platform"
		}
	}
	return "home"
}

// railClick opens a rail tab; org is the button's window position.
func (a *App) railClick(key string, org image.Point) {
	switch key {
	case "home":
		if a.routeTab(a.router.Current()) == "home" { // Home on Home: useHomeTabProps resets the sidebar filter
			a.ResetSidebarTextFilter()
		}
		if a.lastChannel != "" {
			a.Navigate("c/" + a.lastChannel)
		} else {
			a.Navigate("threads")
		}
	case "platform": // Agents & tools: Clack's tools menu stands in for Slack's page
		a.openMoreMenu(image.Pt(a.px(70), org.Y))
	case "browse": // the More button itself peeks (rail_peek.go); this is Ctrl+number
		a.openRailMorePeek(true)
	default:
		a.Navigate(key)
	}
}

// railMoreItems is Slack's More menu (BrowsePeekMenu): the tabs that are
// not in the rail, with their subtitles and tab-number shortcuts, then
// "Customize navigation bar". It opens from the More button's peek
// (rail_peek.go).
func (a *App) railMoreItems() []MenuItem {
	r := a.model().Rail
	anchor := a.peek.trig.Min
	items := []MenuItem{{Label: "More", Disabled: true}}
	for _, id := range a.railOverflow {
		t := a.railTabFor(id)
		hint := ""
		if i := indexOf(r.Rail, id); i >= 0 && i < 9 { // shortcut: position among the rail tabs
			// Slack: ^1 on macOS (Control), Ctrl Shift 1 elsewhere
			if shortcut.Mac() {
				hint = shortcut.Format("Ctrl+" + itoa(i+1))
			} else {
				hint = shortcut.Format("Ctrl+Shift+" + itoa(i+1))
			}
		}
		key := t.key
		items = append(items, MenuItem{Label: t.label, Subtitle: t.sub, Icon: t.icon, Hint: hint, Do: func() {
			a.railClick(key, anchor)
		}})
	}
	items = append(items, MenuItem{Divider: true},
		MenuItem{Label: "Customize navigation bar", Do: func() { a.openPrefsSection("navigation") }})
	return items
}

func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return -1
}

func (a *App) railBadge(key string) (int, bool) {
	m := a.model()
	switch key {
	case "home":
		if uipref.Get().NoHomeDot { // home_unread_dot off: +oIJ hides Home's dot and badge
			return 0, false
		}
		return m.Rail.HomeBadge(m.HomeUnread, m.DMHighlights, m.ActivityDMs)
	case "dms": // InjD: a count while rHEx dmsBadgeCount is above 0, never a dot
		return m.Rail.DMsBadge(m.DMHighlights, m.DMUnreadConvs), false
	case "activity": // InjD: without the inbox a dot while only threads it doesn't count are unread
		return m.ActivityCount, m.ActivityDot
	case "browse": // yEMG: badges of what is under More
		n := 0
		for _, id := range a.railOverflow {
			switch railKey(id) {
			case "dms":
				if !(m.Rail.ActivityInbox && !m.Rail.DMsOptOut) && m.Rail.DMsInRail {
					n += m.DMHighlights // yEMG adds dmsBadgeCount
				}
			case "activity":
				n += m.ActivityCount
			}
		}
		return n, false
	}
	return 0, false
}

func (a *App) teamName() string {
	if n := a.model().TeamName; n != "" {
		return n
	}
	return AppName
}

func (a *App) teamIconURL() string { return a.model().TeamIcon }
func (a *App) selfAvatar() string  { return a.model().SelfAvatar }
func (a *App) selfName() string    { return a.model().SelfName }
func (a *App) selfActive() bool    { return a.model().SelfActive }

func (a *App) userAvatar(id string) string {
	if a.data == nil || id == "" { // "" = facepile placeholder
		return ""
	}
	return a.data.avatar(id)
}

// windowTitle mirrors Slack: "<conv> (Channel) - <Team> - N new items - Slack".
func (a *App) windowTitle() string {
	m := a.model()
	var b strings.Builder
	r := a.router.Current()
	if c := m.conv(r.Channel()); c != nil {
		b.WriteString(c.displayName())
		switch c.Kind {
		case "im", "app":
			b.WriteString(" (DM)")
		case "mpim":
			b.WriteString(" (Group DM)")
		default:
			b.WriteString(" (Channel)")
		}
		b.WriteString(" - ")
	} else if p := pageTitle(r); p != "" {
		b.WriteString(p)
		b.WriteString(" - ")
	}
	b.WriteString(a.teamName())
	if n := a.foregroundDesktopUnreads().Count; n > 0 { // DocumentTitle: appBadgeCount for the open workspace
		b.WriteString(" - ")
		b.WriteString(itoa(n))
		if n == 1 {
			b.WriteString(" new item")
		} else {
			b.WriteString(" new items")
		}
	}
	if a.opts.Demo != "" {
		b.WriteString(" (Demo)")
	}
	b.WriteString(" - " + AppName)
	return b.String()
}

// foregroundDesktopUnreads is Slack's getDesktopUnreads for the open workspace.
func (a *App) foregroundDesktopUnreads() core.DesktopUnreads {
	m := a.model()
	bullet := !uipref.Get().NoMacBullet
	if a.data == nil || a.data.core == nil {
		return core.DesktopUnreads{Count: m.HomeCount, HasUnreads: m.HomeUnread || m.DMUnread, Bullet: bullet}
	}
	return a.data.core.DesktopUnreads(m.HomeCount, m.HomeUnread || m.DMUnread, bullet)
}

// desktopUnreads is Slack's getDesktopUnreads summed across the open workspace
// and all connected background workspaces: the app badge count the Dock, the
// Windows taskbar overlay and the tray icon show (core app_badge.go).
func (a *App) desktopUnreads() core.DesktopUnreads {
	du := a.foregroundDesktopUnreads()
	skip := ""
	if a.data != nil && a.data.core != nil {
		skip = WorkspaceKey(a.data.core)
	}
	if skip == "" {
		skip = a.currentWorkspaceID()
	}
	bgMentions, bgUnread := a.backgroundUnreadTotals(skip)
	du.Count += bgMentions
	if bgUnread {
		du.HasUnreads = true
	}
	return du
}

// pageIcon is a page's Recent places icon.
func pageIcon(page string) string {
	switch page {
	case "later":
		return "todos"
	case "dms":
		return "dms"
	case "files":
		return "files"
	case "drafts":
		return "send"
	case "directories":
		return "directories"
	case "unreads":
		return "unreads"
	}
	return page
}

func pageTitle(r Route) string {
	switch r.Page() {
	case "activity":
		return "Activity"
	case "dms":
		return "DMs"
	case "later":
		return "To-dos"
	case "files":
		return "Files"
	case "threads":
		return "Threads"
	case "huddles":
		return "Huddles"
	case "drafts":
		return "Drafts & sent"
	case "directories":
		return "Directories"
	case "search":
		return "Search"
	case "saved":
		return "Saved"
	case "unreads":
		return "All unreads"
	}
	return ""
}

func (a *App) px(dp int) int {
	if a.win == nil {
		return dp
	}
	return int(float32(dp)*a.pxPerDp + .5)
}

// ---- popup entry points (Host contract); ui-popups provides the widgets ----

var (
	mkProfileCard func(a *App, anchor image.Point, userID string) Overlay
	mkMessageMenu func(a *App, anchor image.Point, m core.Message) Overlay
	mkLightbox    func(a *App, img richtext.Image, m core.Message) Overlay
)

// OpenEmojiPicker opens the emoji picker anchored at anchor.
func (a *App) OpenEmojiPicker(anchor image.Point, onPick func(name string)) {
	if mkEmojiPicker != nil {
		a.ShowOverlay(mkEmojiPicker(a, anchor, onPick))
		return
	}
	a.Toast("Emoji picker arrives with ui-popups")
}

// OpenEmojiGifPicker is the composer's emoji and GIF picker: a picked GIF
// goes to onGif (the composer adds it to its draft, handleSelectGif)
// instead of being sent. gifs opens it on the GIFs tab above anchor (the
// + menu's GIF row: EmojiAndGIFPickerPopover with selectedTabId GIFS at
// the menu's targetBounds, position top-left).
func (a *App) OpenEmojiGifPicker(anchor image.Rectangle, onPick func(name string), onGif func(popups.Gif), gifs bool) {
	if mkEmojiPicker == nil {
		a.Toast("Emoji picker arrives with ui-popups")
		return
	}
	ov := mkEmojiPicker(a, anchor.Min, onPick)
	if p, ok := ov.(*popups.EmojiPicker); ok {
		p.SetGifHandler(onGif)
		if gifs {
			p.ShowGifs()
			if !anchor.Empty() {
				p.SetAnchorRect(anchor)
			}
		}
	}
	a.ShowOverlay(ov)
}

// OpenProfile is a click on a person: an @mention, a message sender's
// name or avatar, a member row. Slack opens the member's profile in the
// secondary pane, not a card (web client, 2026-11): MemberSlug's onClick
// (boot-shared ld4x) navigates to toProfile; the sender's name (TwxH) and
// avatars (client-boot xc3R BaseAvatar) call openProfile (rLTI, "Shows
// the flexpane profile for humans"); Activity names, search's people,
// the People directory, list cells, canvases and channel details call
// showMemberProfile (boot-shared Pyak). Every one navigates to the
// Profile view, which goes in the secondary container (client-boot +zKh
// aK, L1Ms getTargetContainer). The profile card is the hover card only
// (HoverCardTrigger 0oEe: openOnClick off, and a click closes it).
//
// An app opens its App details flexpane instead (toAppDetails): MemberSlug
// does when getBotIdFromMember (GzI9) finds the member's bot, which needs
// isAppOrBot (is_app_user, is_bot or USLACK) and profile.bot_id, unless
// the member is an Agentforce agent or the channel-expert app. A member
// the store doesn't hold yet has no bot id there, so Slack's click opens
// toProfile, as here.
func (a *App) OpenProfile(anchor image.Point, userID string) {
	if userID == "" {
		return
	}
	if c := a.Core(); c != nil {
		if u, ok := c.User(userID); ok && memberBotID(u) != "" && !u.Agentforce {
			a.OpenAppDetails(userID, memberBotID(u))
			return
		}
	}
	a.OpenUserProfile(userID)
}

// OpenSender is a message sender's click (messages.SenderOpener;
// BaseMessageSender onClick → openProfile {memberId, serviceId}): botID is
// the bot the sender's hover card asks for (core.App.SenderBot), so the
// click opens the same app. A member that is an app's or a bot
// (getBotIdFromMember finds its bot, as OpenProfile reads it) opens App
// details for that bot; a bot with no member opens its App details; a
// person, an Agentforce agent or a member the store doesn't hold yet opens
// the profile.
func (a *App) OpenSender(anchor image.Point, userID, botID string) {
	if userID == "" {
		if botID != "" {
			a.OpenAppDetails("", botID)
		}
		return
	}
	if c := a.Core(); c != nil {
		if u, ok := c.User(userID); ok && memberBotID(u) != "" && !u.Agentforce {
			a.OpenAppDetails(userID, firstNonEmptyStr(botID, memberBotID(u)))
			return
		}
	}
	a.OpenUserProfile(userID)
}

// memberBotID is getBotIdFromMember: an app or bot member's
// profile.bot_id ("" for a person).
func memberBotID(u core.User) string {
	if !(u.IsBot || u.AppUser || u.ID == "USLACK") || u.Deleted {
		return ""
	}
	return u.BotID
}

// OpenAppDetails shows an app's App details view in the secondary pane
// (toAppDetails: popups.AppDetailsView) for its bot user userID and bot
// botID. Like a profile, it keeps a thread or search it opened over as
// its back stack.
func (a *App) OpenAppDetails(userID, botID string) {
	cur := a.secondary
	if cur.kind == secProfile && cur.user == userID && cur.open() {
		// the same app's view already open: nothing to do. Another bot (a
		// user-less bot's view and another's click, or a bot user's view
		// and its member's message posted with another bot) is another app
		if v, ok := cur.view.(*popups.AppDetailsView); ok && v.Bot() == botID {
			return
		}
	}
	var prev *secondaryState
	if cur.open() && cur.kind != secProfile && (cur.kind == secSearch || a.navSrc != srcPrimary) {
		p := cur
		prev = &p
	}
	if cur.kind == secThread && cur.open() {
		a.leaveThreadRoute(cur.channel, cur.ts)
	}
	a.secondary = secondaryState{kind: secProfile, user: userID, width: cur.width, prev: prev}
	a.secondary.view = popups.NewAppDetailsView(a, userID, botID)
	a.Invalidate()
}

// OpenProfileCard opens the profile card as a click popover: Slack's
// ProfileCardTrigger (boot-shared 4WSP), which the channel details' apps
// rows use (By70 AppsSectionItem), and Clack's app card for bot users.
func (a *App) OpenProfileCard(anchor image.Point, userID string) {
	if mkProfileCard != nil {
		a.ShowOverlay(mkProfileCard(a, anchor, userID))
		return
	}
	a.OpenUserProfile(userID)
}

// OpenMessageMenu opens the "more actions" menu for a message.
func (a *App) OpenMessageMenu(anchor image.Point, m core.Message) {
	if mkMessageMenu != nil {
		a.ShowOverlay(mkMessageMenu(a, anchor, m))
		return
	}
	a.menu(anchor, []MenuItem{
		{Label: "Reply in thread", Icon: "threads", Do: func() { a.OpenThread(m.Channel, threadRoot(m)) }},
		{Label: "Copy link", Icon: "link", Do: func() {
			if a.data != nil {
				a.copyText(a.data.permalink(m.Channel, m.TS))
				a.Toast("Link copied")
			}
		}},
		{Label: "Copy text", Icon: "copy", Do: func() { a.copyText(m.Text) }},
	})
}

// OpenLightbox shows an image full-window.
func (a *App) OpenLightbox(img richtext.Image, m core.Message) {
	if mkLightbox != nil {
		a.ShowOverlay(mkLightbox(a, img, m))
		return
	}
	openURL(img.URL)
}

func threadRoot(m core.Message) string {
	if m.ThreadTS != "" {
		return m.ThreadTS
	}
	return m.TS
}
