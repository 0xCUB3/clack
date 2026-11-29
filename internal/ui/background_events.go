package ui

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/store"
)

// Background decisions for a followed thread's reply (the server's
// desktop_notification) and a Later reminder coming due (saved "due"). They
// are the window's rules (notify_threads.go desktopNotificationAfter,
// notify_saved.go savedDue) run on the account's own backend and queue:
//
//   - The window's on-screen check reads the foreground pane, so it is not
//     run here: a background account has no pane, and the foreground's pane
//     never suppresses another account's reply.
//   - The window's delivery (a.showNotification, a.notifyShow, a.messageNote)
//     reads App state, so the toast is built here and goes to the sink.
//   - The per-account gate replaces the window's notifyOn (the foreground's
//     Notifications pref). The per-account prefs (push, global desktop,
//     no_text_in_notifications) are the core's, as for messages.
//
// Each decision writes its decision line (notify_decisions.go).

// Thread queues a followed thread's desktop_notification event. It reports
// false once the session is closed or handed off.
func (n *BGNotifier) Thread(ev core.Event) bool {
	return n.submit(func() { n.threadRun(ev, false) }, true)
}

// Saved queues a saved-item event whose name is "due". It reports false once
// the session is closed or handed off.
func (n *BGNotifier) Saved(ev core.Event) bool {
	return n.submit(func() { n.savedRun(ev) }, true)
}

// threadRun is desktopNotificationAfter for the background. resolved: the
// conversation was looked up already.
func (n *BGNotifier) threadRun(ev core.Event, resolved bool) {
	b := n.b
	var e struct {
		Channel         string  `json:"channel"`
		TS              string  `json:"ts"`
		Msg             string  `json:"msg"`
		ThreadTS        string  `json:"thread_ts"`
		IsChannelInvite bool    `json:"is_channel_invite"`
		User            string  `json:"user"`
		Text            *string `json:"text"`
	}
	if json.Unmarshal(ev.Raw, &e) != nil || e.Channel == "" {
		noteDecided(ev.Channel, "", noteSkipNoModel)
		return
	}
	ts := e.TS
	at := e.TS
	if at == "" {
		at = e.Msg
	}
	skip := func(why noteSkip) { noteDecided(e.Channel, at, why) }
	key := noteShownKey(e.Channel, e.Msg)
	if b.noteWasShown(key) {
		skip(noteSkipShown)
		return
	}
	if !b.notePushOn(e.Channel) {
		skip(noteSkipPushOff)
		return
	}
	if !e.IsChannelInvite {
		if e.ThreadTS == "" || e.ThreadTS == ts {
			skip(noteSkipNotReply)
			return
		}
		// no on-screen check: this account has no window (see the file's note)
		if b.core.UserHidden(e.User) {
			skip(noteSkipHidden)
			return
		}
		if ts != "" && b.core.S.NotificationAhead(ts) {
			skip(noteSkipTooNew)
			return
		}
		if root, ok := b.core.S.Find(e.Channel, e.ThreadTS); ok && ts != "" && root.LastRead != "" && !store.TSLess(root.LastRead, ts) {
			skip(noteSkipRead)
			return
		}
	}
	c, named := b.noteConv(e.Channel)
	if !named && !resolved {
		b.noteResolveVia(n.post, e.Channel, []string{e.Channel}, nil, nil, func() { n.threadRun(ev, true) })
		return
	}
	if !resolved && b.notes.later(n.post, e.Channel, func() { n.threadRun(ev, true) }) {
		return
	}
	if c == nil {
		skip(noteSkipNoModel)
		return
	}
	if c.Preview {
		skip(noteSkipNotMember)
		return
	}
	title := nsGrowl.T("New message in {channel}", "channel", notifyChannelName(c))
	if c.Kind == "im" || c.Kind == "app" {
		title = nsGrowl.T("New message from {name}", "name", c.Name)
	}
	text := ""
	if e.Text != nil {
		text = *e.Text
	}
	// the body is the server's text, hidden under no_text_in_notifications
	// (the core's pref, this account's own)
	body := b.notifyBody(core.Event{Type: "message", Channel: e.Channel, TS: at, UserID: e.User, ConvKind: c.Kind,
		Msg: &core.Message{TS: at, Channel: e.Channel, User: e.User, Text: text, ThreadTS: e.ThreadTS}}, c)
	b.noteMarkShown(key)
	skip(noteShow)
	team, ws := n.team()
	t := BGToast{
		Account: n.key, Title: title, Body: body, Team: team, Workspace: ws,
		SoundFile:  n.soundFile("desktop_sound"),
		Activation: BGActivation{Account: n.key, Team: team, Channel: e.Channel, TS: at, ThreadTS: e.ThreadTS},
	}
	if b.core.Experiment("desktop_notification_actions") == "on" {
		t.ID = buildNotificationID(team, noteTypeMessage, messageNotificationPayload(e.Channel, at, e.ThreadTS)...)
		t.GroupID = buildNotificationID(team, noteTypeMessage, e.Channel)
	} else {
		t.ID = shellNoteID(team, at)
	}
	n.deliverDedup(t, e.Channel, at, true)
}

// savedRun is savedDue for the background.
func (n *BGNotifier) savedRun(ev core.Event) {
	it := ev.Saved
	b := n.b
	if it == nil {
		return
	}
	switch {
	case !n.gate(): // this account's switch, not the window's
		savedDecided(it, noteSkipPermission)
		return
	case b.core.Prefs().GlobalDesktop == "nothing":
		savedDecided(it, noteSkipGlobalOff)
		return
	case it.ItemType == "message":
		if _, ok := b.core.Conv(it.Channel); !ok || it.Msg == nil {
			savedDecided(it, noteSkipNoModel)
			return
		}
	}
	savedDecided(it, noteShow)
	team, ws := n.team()
	key := core.SavedItemID(it)
	t := BGToast{
		Account: n.key, Title: nsGrowl.T("Reminder due"), Body: b.savedBody(it), Team: team, Workspace: ws,
		Activation: BGActivation{Account: n.key, Team: team, TS: it.TS, SavedKey: key},
	}
	if it.ItemType == "message" {
		t.Activation.Channel = it.Channel
	}
	if it.Msg != nil {
		t.Activation.ThreadTS = it.Msg.ThreadTS
	}
	if b.core.Experiment("desktop_notification_actions") == "on" {
		t.ID = buildNotificationID(team, noteTypeSaved, key, notificationMinuteBucket(time.Now()))
	} else {
		t.ID = shellNoteID(team, key)
	}
	if id := b.savedFileID(it); id != "" {
		// a file's title is the reminder's text: fetched off the queue, then
		// delivered in order (post queues; deliver re-checks the gate)
		c := b.core
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			title, _ := c.FileTitle(ctx, id)
			cancel()
			n.post(func() {
				t.Body = title
				n.deliverDedup(t, "saved", key, false)
			})
		}()
		return
	}
	n.deliverDedup(t, "saved", key, false)
}

// deliverDedup hands one decided toast to the sink after applying the gate and
// cross-workspace dedup ledger. A closed session or off gate delivers nothing;
// a sink failure releases the ledger claim so another attempt isn't blocked.
// Returns false only when the ledger suppressed a duplicate.
func (n *BGNotifier) deliverDedup(t BGToast, dedupCh, dedupTS string, useTeams bool) bool {
	if n.b.ctx.Err() != nil || !n.gate() {
		return true
	}
	var acct WorkspaceAccount
	claimed := false
	if n.ledger != nil {
		acct = WorkspaceAccountFor(n.b.core)
		var chTeams ChannelTeams
		if useTeams {
			chTeams = channelTeamsFor(n.b.core, dedupCh)
		}
		if !n.ledger.Admit(Candidate{Account: acct, Eligible: true}, nil, chTeams, dedupCh, dedupTS) {
			return false
		}
		claimed = true
	}
	n.routes.remember(t)
	if err := n.sink.Show(t); err != nil {
		if claimed {
			n.ledger.Release(acct, dedupCh, dedupTS)
		}
		log.Printf("notify: background toast not shown: %v", err)
	}
	return true
}

// soundFile is the sound a toast of this account plays: "" for mute_sounds,
// the pref's sound, or none (the same rule as show).
func (n *BGNotifier) soundFile(pref string) string {
	cr := n.b.core
	if cr.PrefBool("mute_sounds", false) {
		return ""
	}
	if f := messageSound(cr.GlobalNotifyString(pref)); f != "none" {
		return f
	}
	return ""
}
