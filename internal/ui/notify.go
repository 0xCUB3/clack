package ui

import (
	"context"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/desktop"
	"github.com/some-du6e/clack/internal/i18n"
	"github.com/some-du6e/clack/internal/logtag"
	"github.com/some-du6e/clack/internal/slick"
	"github.com/some-du6e/clack/internal/ui/composer"
	"github.com/some-du6e/clack/internal/ui/huddleui"
	"github.com/some-du6e/clack/internal/ui/uipref"
	"github.com/some-du6e/clack/internal/workspaces"
)

// notifier posts desktop notifications (D-Bus on Linux, WinRT toasts on
// Windows, Notification Center on macOS, no-op elsewhere).
type notifier interface {
	Notify(title, body string) error
	// NotifyActions is Notify with buttons: actions is key/label pairs;
	// on gets the key of the one clicked.
	NotifyActions(title, body string, actions []string, on func(key string)) error
}

// noteNotifier is a notifier that shows the whole notification (the
// Windows toast: its workspace line, its buttons, where a click goes).
type noteNotifier interface {
	NotifyNote(n *desktopNote) error
}

type nopNotifier struct{}

func (nopNotifier) Notify(string, string) error { return nil }
func (nopNotifier) NotifyActions(string, string, []string, func(string)) error {
	return nil
}

// nsGrowl is the namespace of Slack's notification strings (gaJC's eA).
var nsGrowl = i18n.NS("growl")

// startNotifier initializes the platform notification center at app startup
// (installing the response delegate and requesting authorization before the
// first message arrives, instead of dropping the first alert while a prompt
// is pending).
func (a *App) startNotifier() {
	if !a.noteGate() {
		return
	}
	if st, ok := a.osNotifier().(interface{ Start() }); ok {
		st.Start()
	}
}

// Notify shows a desktop notification if enabled.
func (a *App) Notify(title, body string) { a.notifyShow(title, body, nil) }

// notifyMessage is a new message's desktop notification with its sound:
// Slack's desktopNotificationOptions hands the shell desktop_sound (a
// global notification pref) and the shell plays it with the banner,
// unless mute_sounds (canPlayMessageSound), Do Not Disturb (canPlaySound)
// or the value is "none", and on Windows unless the shell says no
// (soundPlayback: Clack's toasts off, or Focus Assist on). n is the
// payload for a notifier that shows it (messageNote, made on the UI
// goroutine before the showNotification thunk ran).
func (a *App) notifyMessage(title, body string, n *desktopNote) bool {
	if !a.notifyShow(title, body, n) {
		return false
	}
	c := a.Core()
	if c == nil || c.PrefBool("mute_sounds", false) {
		return true
	}
	// getNewMsgSoundPath: a VIP's message plays priority_desktop_sound
	// (Mvkl Tk); canPlaySound: one that came through Do Not Disturb plays
	// through it too (shouldOverrideDndForMessage)
	pref, throughDND := "desktop_sound", false
	if n != nil {
		throughDND = n.soundThroughDND
		if n.prioritySound {
			pref = "priority_desktop_sound"
		}
	}
	file := messageSound(c.GlobalNotifyString(pref))
	t := a.Taut()
	ch, thread := "", ""
	if n != nil {
		ch, thread = n.Channel, n.ThreadTS
	}
	debounce := c.Experiment("message_sound_debounce") == "on"
	go func() { // dnd.info the first time: off the UI goroutine
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// canPlaySound's order: the system, Do Not Disturb, then the
		// debounce (shouldSuppressConsecutiveMessageSound); then
		// maybePlayNewMsgSound plays nothing while a huddle is on
		// (getActiveHuddleCallId, isLiveVoiceCallRunning)
		if (throughDND || !c.DNDActive(ctx)) && soundPlayback() && !(debounce && a.soundDebounced(ch, thread)) && !inHuddle(a) {
			// Slack's sound playback (Ofe8 play) on the plugins' page while
			// they run, where a plugin may swap the sound (CustomSounds);
			// else Clack plays it itself
			if t == nil || !t.PlaySound(huddleui.SoundURL(file)) {
				huddleui.PlaySlackSound(file)
			}
		}
	}()
	return true
}

// inHuddle reports whether the viewer is in a huddle, when Slack's
// maybePlayNewMsgSound plays no message sound (tests swap it).
var inHuddle = func(a *App) bool {
	h := a.hudLive.Load()
	return h != nil && h.Session() != nil
}

// soundDebounce is message_sound_debounce's quiet stretch (Slack's 5 s
// debounce; tests shorten it).
var soundDebounce = 5 * time.Second

// soundDebounced is shouldSuppressConsecutiveMessageSound (client-boot
// Fpyc): under message_sound_debounce one message sound per thread, or
// conversation, until soundDebounce passes without another; each one in
// between starts the stretch again (lodash debounce) and plays nothing.
func (a *App) soundDebounced(ch, thread string) bool {
	k := ch
	if thread != "" {
		k = ch + "/" + thread
	}
	a.soundMu.Lock()
	defer a.soundMu.Unlock()
	if t, ok := a.soundQuiet[k]; ok {
		t.Reset(soundDebounce)
		return true
	}
	if a.soundQuiet == nil {
		a.soundQuiet = map[string]*time.Timer{}
	}
	var t *time.Timer
	t = time.AfterFunc(soundDebounce, func() {
		a.soundMu.Lock() // soundDebounced holds it until t is set
		defer a.soundMu.Unlock()
		a.soundQuietOverLocked(k, t)
	})
	a.soundQuiet[k] = t
	return false
}

// soundQuietOver ends the quiet stretch timer t started for k, unless a
// newer stretch holds k now: a Reset that comes as t fires runs t's func
// again once more, and that run found the newer stretch's entry and
// deleted it, so the next message in that stretch played a sound.
func (a *App) soundQuietOver(k string, t *time.Timer) {
	a.soundMu.Lock()
	defer a.soundMu.Unlock()
	a.soundQuietOverLocked(k, t)
}

// soundQuietOverLocked is soundQuietOver with soundMu held.
func (a *App) soundQuietOverLocked(k string, t *time.Timer) {
	if a.soundQuiet[k] == t {
		delete(a.soundQuiet, k)
	}
}

// soundPlayback is the shell's answer to SHOULD_PLAY_SOUND, which the web
// client asks before a notification sound (main.bundle.cjs 4.53.276
// win32 @1376514): checkNotificationState("sound playback") (dt
// @1003789), isWindowsToastNotificationEnabled() && !isFocusAssistActive()
// (Clack's notificationPresentationCheck is Slack's default, null, and
// its notificationPlayback "web"). Elsewhere both always allow it. It
// may wait up to 2 s for Focus Assist: never the UI goroutine. Tests swap
// it.
var soundPlayback = func() bool { return toastsEnabled() && !focusAssistActive() }

// focusAssistActive is desktop's (tests swap it).
var focusAssistActive = desktop.FocusAssistActive

// messageSound is the desktop_sound file to play ("" unset: Slack's
// default, Knock Brush).
func messageSound(v string) string {
	if v == "" {
		return "knock_brush.mp3"
	}
	return v
}

func (a *App) notifyShow(title, body string, n *desktopNote) bool {
	// Notifications > Desktop notifications; a message's own conversation
	// decided already (desktop_push_enabled: notePushOn)
	if !a.noteGate() || (n == nil || !n.pushChecked) && uipref.Get().NoDesktopPush {
		return false
	}
	if uipref.Get().NoTextInNotifications && (n == nil || !n.textChecked) { // Notifications: no message preview
		body = ""
	}
	nf := a.osNotifier()
	sl := a.Slick()
	acct := a.noteAccount() // the account this toast is for (filters see it too)
	if nn, ok := nf.(noteNotifier); ok {
		if n == nil {
			n = a.plainNote()
		}
		n.Title, n.Body = title, body
		sendNote(func() { // in order (notify_conv.go)
			if slickAllows(sl, n) {
				_ = nn.NotifyNote(n)
			}
		})
	} else {
		sendNote(func() {
			if slickAllows(sl, &desktopNote{Title: title, Body: body, Account: acct}) {
				_ = nf.Notify(title, body)
			}
		})
	}
	a.bounceDock()        // mac_ssb_bounce
	a.notificationShown() // Windows: the frame flash (windowFlashBehavior)
	return true
}

// NotifyActions shows a huddle notification with Slack's buttons (the
// incoming invite's Join / Decline, the missed one's View), if enabled.
// With message previews off it says only PlainBody, like Slack's
// shouldHideNotificationText. Any goroutine.
func (a *App) NotifyActions(n huddleui.Notification) {
	a.Post(func() { a.notifyActions(n) })
}

func (a *App) notifyActions(n huddleui.Notification) {
	if !a.notifyOn() {
		return
	}
	a.bounceDock() // showHuddleNotification and showHuddleMissedNotification: maybeBounceDockIcon
	body := n.Body
	if uipref.Get().NoTextInNotifications && n.PlainBody != "" {
		body = n.PlainBody
	}
	nf := a.osNotifier()
	sl := a.Slick()
	if n.Sound != "" { // a suggestion's desktop_sound, which the macOS app plays with it
		go huddleui.PlaySlackSound(n.Sound)
	}
	if nn, ok := nf.(noteNotifier); ok && n.Channel != "" {
		dn := a.huddleNote(n)
		dn.Body = body
		go func() {
			if slickAllows(sl, dn) {
				_ = nn.NotifyNote(dn)
			}
		}()
		a.notificationShown()
		return
	}
	var keys []string
	for _, ac := range n.Actions {
		keys = append(keys, ac.Key, ac.Label)
	}
	acts := n.Actions
	account := a.noteAccount() // the account the toast was made for
	a.notificationShown()
	go func() {
		if !slickAllows(sl, &desktopNote{Title: n.Title, Body: body, Account: account}) {
			return
		}
		_ = nf.NotifyActions(n.Title, body, keys, func(key string) {
			a.Post(func() { // the open workspace decides, on the UI goroutine
				if !a.noteForOpenWorkspace(account) {
					log.Printf("notify: dropped a notification's button: it is from a workspace that isn't open")
					return
				}
				for _, ac := range acts {
					if ac.Key == key && ac.Do != nil {
						ac.Do()
					}
				}
			})
		})
	}()
}

// slickAllows is Slick's notification filters over toast n, just before
// it goes to the system (slick.AllowNotification): Slick patches
// Electron's Notification.prototype.show, so its filters see what is
// about to show, and keep only the toast from showing (the sound and the
// dock bounce Slack's renderer started stay). Off the UI goroutine.
func slickAllows(sl *slick.Slick, n *desktopNote) bool {
	if sl == nil || sl.AllowNotification(context.Background(), slick.NotificationOptions{Title: n.Title, Subtitle: n.Subtitle, Body: n.Body, Silent: n.Silent}) {
		return true
	}
	log.Printf("notify: a Slick filter kept %s/%s from showing", logtag.ID(n.Channel), logtag.ID(n.Msg))
	return false
}

// ---- the payloads (UI goroutine) ----

// noteTeam is the signed-in team's id and name (teamId, and the
// shell's win32.workspaceName).
func (a *App) noteTeam() (id, name string) {
	c := a.Core()
	if c == nil {
		return "", ""
	}
	c.S.RLock()
	defer c.S.RUnlock()
	return c.S.TeamID, c.S.TeamName
}

// noteAccount is the open account's identity: its enterprise, team and
// user IDs as workspaces.Key joins them, never a token or cookie. "" with
// no session, or without a team or user to name the account, so a toast
// made then is never taken for any account.
func (a *App) noteAccount() string {
	c := a.Core()
	if c == nil || c.C == nil || c.C.Creds.Team == "" || c.C.Creds.UserID == "" {
		return ""
	}
	return workspaces.Key(c.C.Creds)
}

// noteActionsOn is desktop_notification_actions (awVE's Ky): Slack's
// notification ids, groups and translated buttons.
func (a *App) noteActionsOn() bool {
	c := a.Core()
	return c != nil && c.Experiment("desktop_notification_actions") == "on"
}

// plainNote is a notification with nothing to open (App.Notify).
func (a *App) plainNote() *desktopNote {
	team, ws := a.noteTeam()
	n := &desktopNote{Team: team, Workspace: ws, Account: a.noteAccount()}
	n.ID = shellNoteID(team, "")
	n.Activated = func(act toastActivation) { a.Post(func() { a.toastActivated(n, act) }) }
	return n
}

// messageNote is desktopNotificationOptions for a message in ch (ts, in
// the thread at thread when it's a reply).
func (a *App) messageNote(ch, ts, thread string) *desktopNote {
	team, ws := a.noteTeam()
	// silent: the webapp plays the sound (notifyMessage); hasReply: the
	// message wasn't one of yours that failed to send
	n := &desktopNote{Team: team, Workspace: ws, Account: a.noteAccount(), Channel: ch, Msg: ts, ThreadTS: thread, HasReply: true, Silent: true}
	if a.noteActionsOn() {
		n.ID = buildNotificationID(team, noteTypeMessage, messageNotificationPayload(ch, ts, thread)...)
		n.GroupID = buildNotificationID(team, noteTypeMessage, ch)
	} else {
		n.ID = shellNoteID(team, ts)
	}
	n.Activated = func(act toastActivation) { a.Post(func() { a.toastActivated(n, act) }) }
	return n
}

// huddleNote is desktopHuddleNotificationOptions (with
// sharedHuddleNotificationOptions' text, which huddleui wrote) for an
// invite or a missed one.
func (a *App) huddleNote(h huddleui.Notification) *desktopNote {
	team, ws := a.noteTeam()
	now := time.Now()
	// no reply box; silent: an invite's and a missed one's come from an
	// invite (notifIsFromInvite), which rings in its own window; a
	// suggestion's sound, when the macOS app has one, Clack plays
	// (notifyActions)
	n := &desktopNote{Team: team, Workspace: ws, Account: a.noteAccount(), Channel: h.Channel, Subtitle: h.Subtitle, Msg: huddleNotificationTag(h.Channel, now), Silent: true}
	typ := noteTypeHuddle
	if h.Missed {
		// showHuddleMissedNotification's title; an invite has none
		// (sharedHuddleNotificationOptions; notifyBrowser passes title "")
		typ, n.Title = noteTypeHuddleMissed, h.Title
	}
	switch {
	case h.Recommend && a.noteActionsOn():
		// desktopHuddleRecommendNotificationOptions: the conversation and
		// the minute
		n.ID = buildNotificationID(team, noteTypeHuddleRecommend, h.Channel, notificationMinuteBucket(now))
	case h.Recommend:
		n.ID = shellNoteID(team, n.Msg)
	case a.noteActionsOn():
		call := h.Call
		if call == "" {
			call = "t" + strconv.FormatInt(now.UnixMilli(), 10) // notificationDedupKey
		}
		n.ID = buildNotificationID(team, typ, h.Channel, call)
	default:
		n.ID = shellNoteID(team, n.Msg)
	}
	for _, b := range h.Buttons {
		n.Buttons = append(n.Buttons, noteButton{Content: b.Label, LaunchURI: b.URI, Do: b.Do})
	}
	n.Activated = func(act toastActivation) { a.Post(func() { a.toastActivated(n, act) }) }
	return n
}

// ---- clicks (UI goroutine) ----

// noteForOpenWorkspace reports whether a toast made for account (note.Account)
// is for the account the window is on now. Replies and action buttons belong
// only to the open core and are dropped when another workspace is open; a body
// click on an older toast whose owning workspace is parked alive in the
// background routes back to that workspace via OpenBackgroundNotification.
// UI goroutine.
func (a *App) noteForOpenWorkspace(account string) bool {
	return account != "" && a.noteAccount() == account
}

func (a *App) canRouteParkedAccount(account string) bool {
	if account == "" || a.ws.switchTo == nil {
		return false
	}
	if a.bgs.hasParked != nil && a.bgs.hasParked(account) {
		return true
	}
	return a.bgs.cores[account] != nil
}

// parkedToastActivation converts a body click on an older foreground-issued
// toast into a BGActivation for its owning account. Returns false if the toast
// has no navigable target (channel or saved item).
func parkedToastActivation(n *desktopNote, act toastActivation) (BGActivation, bool) {
	if n == nil || n.Account == "" {
		return BGActivation{}, false
	}
	ch, msg, thread := act.Channel, act.MessageID, act.ThreadTS
	if ch == "" {
		ch = n.Channel
	}
	if msg == "" {
		msg = n.Msg
	}
	if thread == "" {
		thread = n.ThreadTS
	}
	if ch == "" && act.NotificationID != "" {
		if _, typ, payload, truncated := parseNotificationID(act.NotificationID); !truncated && typ == noteTypeMessage && len(payload) > 0 {
			ch = payload[0]
			if len(payload) > 1 && msg == "" {
				msg = payload[1]
			}
			if len(payload) > 2 && thread == "" {
				thread = payload[2]
			}
		}
	}
	var savedKey string
	if _, _, ok := core.ParseSavedItemID(msg); ok {
		savedKey = msg
		msg = ""
	} else if strings.HasPrefix(msg, "huddle") {
		msg = ""
	}
	if ch == "" && savedKey == "" {
		return BGActivation{}, false
	}
	return BGActivation{
		Account:  n.Account,
		Team:     n.Team,
		Channel:  ch,
		TS:       msg,
		ThreadTS: thread,
		SavedKey: savedKey,
	}, true
}

// toastActivated is handleToastActivation for one of Clack's toasts, and
// the macOS shell's routing of a notification's events (notify_mac.go):
// the notification itself (notificationClicked), its reply box
// (replyToNotification), a button (its launch URI as a deep link, else the
// webapp's handleNotificationAction; Clack runs the button's own action).
// A click and a link bring the window to the front, as notifyBrowser's
// onclick (window.focus) and the shell's deep-link handler do (the mac
// shell's CLICK_NOTIFICATION is FOCUS_MAIN_WINDOW's: show, restore if
// minimized, focus; a window a close hid comes back too, Raise's
// ActionRaise); a reply and a button without a link leave it where it is.
func (a *App) toastActivated(n *desktopNote, act toastActivation) {
	if !a.noteForOpenWorkspace(n.Account) {
		if act.Type == "notification" && a.canRouteParkedAccount(n.Account) {
			if bgAct, ok := parkedToastActivation(n, act); ok {
				logActivation(act)
				a.OpenBackgroundNotification(bgAct)
				return
			}
		}
		log.Printf("notify: dropped a notification's %s: it is from a workspace that isn't open", act.Type)
		return
	}
	raise := func() {
		if a.winLive.Load() != nil { // Run made the window (shown or hidden)
			a.Raise()
		}
	}
	logActivation(act)
	switch act.Type {
	case "notification":
		raise()
		a.withVia("a notification's click", func() {
			a.notificationClicked(act.Channel, act.MessageID, act.ThreadTS, act.NotificationID)
		})
	case "reply":
		a.replyFromNotification(act)
	case "action":
		if isSlackURI(act.LaunchURI) { // every Windows button that activates Clack has one
			raise()
		}
		if act.Index >= 0 && act.Index < len(n.Buttons) && n.Buttons[act.Index].Do != nil {
			n.Buttons[act.Index].Do()
			return
		}
		if isSlackURI(act.LaunchURI) {
			a.OpenURL(act.LaunchURI)
		}
	}
}

// logActivation is clack.log's line for what the user did with one of
// Clack's notifications (navlog.go: ids as tags, never the text): what
// the payload named, the message, its thread and its id's type, or the
// button.
func logActivation(act toastActivation) {
	switch act.Type {
	case "notification", "reply":
		_, typ, _, _ := parseNotificationID(act.NotificationID)
		msg := logTag(act.MessageID)
		if strings.HasPrefix(act.MessageID, "huddle") {
			msg = "huddle" // a huddle notification's tag, which names its conversation
		}
		what := "clicked"
		if act.Type == "reply" {
			what = "replied to" // the text isn't logged
		}
		log.Printf("notify: %s a notification: %s %s thread %s (id type %q)", what, logTag(act.Channel), msg, logTag(act.ThreadTS), typ)
	case "action":
		log.Printf("notify: a notification's button %d (a link: %t)", act.Index, isSlackURI(act.LaunchURI))
	}
}

// notificationClicked is the webapp's notificationClicked (boot-shared
// rFJr, notificationClickedInVisitOrigin) for what Clack notifies about: a
// huddle's notification opens its conversation (the msg starts "huddle",
// or the id says so); a message's is jumpToMessage({channelId, ts: the
// msg when it is a timestamp, threadTs}): its conversation at the message,
// highlighted, or for a reply its thread at the reply (jump.go). Without a
// channel the id's route (parseMessageNotificationRoute) gives the
// channel, the message and the thread.
func (a *App) notificationClicked(ch, msg, thread, id string) {
	if _, typ, payload, truncated := parseNotificationID(id); ch == "" && !truncated && typ == noteTypeMessage && len(payload) > 0 {
		// parseMessageNotificationRoute: the id names the conversation
		ch = payload[0]
		if len(payload) > 1 && msg == "" {
			msg = payload[1]
		}
		if len(payload) > 2 && thread == "" {
			thread = payload[2]
		}
	}
	if ch == "" {
		return
	}
	if strings.HasPrefix(msg, "huddle") {
		a.Navigate("c/" + ch)
		return
	}
	if sch, sts, ok := core.ParseSavedItemID(msg); ok {
		// a Later reminder's (looksLikeSavedItemId: openSavedForLaterView)
		a.openSavedForLater(sch, sts, thread)
		return
	}
	ts := ""
	if slackTSRE.MatchString(msg) { // (0,M.A)(V) ? V : void 0
		ts = msg
	}
	if !slackTSRE.MatchString(thread) {
		thread = ""
	}
	// a canvas's file channel without a thread: notificationClickedInVisitOrigin
	// opens the document itself (openDoc, no section) before any
	// jumpToMessage (a list goes the jump's way: Slack's openDoc there is
	// the canvas viewer's)
	if c := a.Core(); thread == "" && c != nil {
		if fid, kind, _ := c.FileChannelKind(ch, ts); kind == "canvas" {
			a.canvasNavigated()
			a.OpenCanvasAt(fid, "", true)
			return
		}
	}
	a.jumpMessage(ch, ts, thread, lookupStore, false) // the payload has a reply's thread_ts: the store only
}

// replyFromNotification is delegate_replyToNotification (boot-render): the
// text typed into a notification's reply box goes to its conversation (the
// one its id names when the payload doesn't), in the thread when the
// notification was for a reply, through the composer's send. The window
// stays where it is.
func (a *App) replyFromNotification(act toastActivation) {
	ch, thread := act.Channel, act.ThreadTS
	if ch == "" && act.NotificationID != "" {
		if _, typ, payload, truncated := parseNotificationID(act.NotificationID); !truncated && typ == noteTypeMessage && len(payload) > 0 {
			ch = payload[0]
			if thread == "" && len(payload) > 2 {
				thread = payload[2]
			}
		}
	}
	c := a.Core()
	if c == nil || ch == "" {
		return
	}
	text := act.Reply
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := composer.SendText(ctx, c, ch, thread, text); err != nil {
			log.Printf("notify: the reply typed into a notification wasn't sent: %v", err)
		}
	}()
}
