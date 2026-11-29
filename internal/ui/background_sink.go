package ui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"

	"github.com/some-du6e/clack/internal/desktop"
	"github.com/some-du6e/clack/internal/logtag"
	"github.com/some-du6e/clack/internal/slick"
	"github.com/some-du6e/clack/internal/ui/huddleui"
)

// The OS side of background notifications (BGSink). A BGNotifier decides a
// toast on its own account's session and hands it here; this shows it through
// the process's platform notifier (the same notifier the open window uses:
// notify_mac.go, notify_windows.go, notify_linux.go) and routes its click
// back to the account it came from.
//
// What it keeps from the foreground's notification path:
//   - Slick: the account's own filters decide each toast (slickAllows' rule).
//     No filters for the account means nothing is shown.
//   - sound: played here, once, when the toast's sound (BGToast.SoundFile) is
//     allowed: the account's Do Not Disturb (core.DNDActive) holds it unless
//     ThroughDND (a VIP), the device's Do Not Disturb holds it always, and the
//     OS must allow sound (soundPlayback). The OS toast itself is always silent,
//     so the sound plays once and never twice.
//   - click: a toast's click routes through BGRoutes only, and only to the
//     account and team the toast was issued for. Other activations (reply,
//     button, close) route nowhere.
//
// Platforms:
//   - macOS: notifier is the App's macNotifier (the one handler for the center
//     is set once, by it). A background toast joins its keep map under its own
//     scoped id, so the window's clicks are untouched. Only the process's one
//     notifier may be passed; a second one would replace the center's handler.
//   - Windows: notifier is the toastNotifier (noteNotifier); its click arrives as
//     a "notification" activation.
//   - Linux: the D-Bus notifier has no whole-note entry point, so the toast goes
//     through NotifyActions with the freedesktop "default" action. The click
//     routes only where the notification server reports that action (most do).
//   - Anywhere else, or when the notifier can't be used: NewBGOSSink refuses, and
//     nothing is shown.

// bgOSDefaultAction is the freedesktop "default" action: a server reports it
// when the notification's body is clicked.
const bgOSDefaultAction = "default"

// errBGOSNoNotifier: this platform has no OS notifier to show a toast with.
var errBGOSNoNotifier = errors.New("background OS delivery: this platform has no OS notifier")

// BGSlickFilter is the account's Slick filter set (*slick.Slick).
type BGSlickFilter interface {
	AllowNotification(ctx context.Context, o slick.NotificationOptions) bool
}

// BGOSConfig is what NewBGOSSink needs. Notify, Routes, Slick and DNDActive are
// required. The rest default to the foreground's own choices.
type BGOSConfig struct {
	// Notify is the process's platform notifier: the App's (App.bgOSNotifier),
	// not a new one. Must not be the no-op notifier.
	Notify notifier
	// Routes is the activation registry the clicks go through (NewBGRoutes).
	Routes *BGRoutes
	// Slick returns an account's Slick filters, or nil when that account has
	// none (not started). A toast for an account with nil filters is not shown.
	Slick func(account string) BGSlickFilter
	// DNDActive reports whether the account's own Do Not Disturb is on
	// (core.DNDActive), for the account's sound.
	DNDActive func(account string) bool
	// DeviceDND reports the device's Do Not Disturb or Focus. nil: desktop.DoNotDisturb.
	DeviceDND func() bool
	// CanPlay reports whether the OS allows a toast's sound (soundPlayback).
	// nil: soundPlayback.
	CanPlay func() bool
	// Play plays a sound file. nil: huddleui.PlaySlackSound.
	Play func(file string)
}

// BGOSSink is the BGSink that delivers background toasts through the OS.
type BGOSSink struct {
	notify    notifier
	routes    *BGRoutes
	slick     func(string) BGSlickFilter
	dndActive func(string) bool
	deviceDND func() bool
	canPlay   func() bool
	play      func(string)
}

// NewBGOSSink returns the sink for c. It refuses (fail closed) without a
// required field, or when c.Notify is the no-op notifier.
func NewBGOSSink(c BGOSConfig) (*BGOSSink, error) {
	switch {
	case c.Notify == nil:
		return nil, errors.New("background OS delivery: no notifier")
	case isNopNotifier(c.Notify):
		return nil, errBGOSNoNotifier
	case c.Routes == nil:
		return nil, errors.New("background OS delivery: no activation routes")
	case c.Slick == nil:
		return nil, errors.New("background OS delivery: no Slick filters")
	case c.DNDActive == nil:
		return nil, errors.New("background OS delivery: no account Do Not Disturb")
	}
	s := &BGOSSink{notify: c.Notify, routes: c.Routes, slick: c.Slick, dndActive: c.DNDActive,
		deviceDND: c.DeviceDND, canPlay: c.CanPlay, play: c.Play}
	if s.deviceDND == nil {
		s.deviceDND = desktop.DoNotDisturb
	}
	if s.canPlay == nil {
		s.canPlay = soundPlayback
	}
	if s.play == nil {
		s.play = huddleui.PlaySlackSound
	}
	return s, nil
}

func isNopNotifier(n notifier) bool {
	_, ok := n.(nopNotifier)
	return ok
}

// Show decides and shows one background toast (BGSink). It refuses a toast
// without an account or id, or whose target names another account.
func (s *BGOSSink) Show(t BGToast) error {
	switch {
	case t.Account == "" || t.ID == "":
		return errors.New("background OS delivery: toast has no account or id")
	case t.Activation.Account != t.Account:
		return errors.New("background OS delivery: toast's target is another account's")
	}
	f := s.slick(t.Account)
	if f == nil {
		return errors.New("background OS delivery: no Slick filters for this account; toast not shown")
	}
	n := bgOSNote(t)
	if !bgOSAllowed(f, n) {
		return nil
	}
	n.Silent = true // the sound is played below, once, under the DND rules
	if err := s.deliver(t, n); err != nil {
		return err
	}
	s.playSound(t)
	return nil
}

// bgOSNote is the OS note for t. Its Silent is the sound decision Slick sees
// (Show sets it to true for the OS afterwards).
func bgOSNote(t BGToast) *desktopNote {
	return &desktopNote{
		ID:        bgOSID(t.Account, t.ID),
		GroupID:   t.GroupID,
		Title:     t.Title,
		Body:      t.Body,
		Subtitle:  t.Workspace,
		Workspace: t.Workspace,
		Team:      t.Team,
		Account:   t.Account,
		Channel:   t.Activation.Channel,
		Msg:       t.Activation.TS,
		ThreadTS:  t.Activation.ThreadTS,
		Silent:    t.SoundFile == "",
	}
}

// bgOSID is the OS identifier of t: a hash of its account and id, so two
// accounts' toasts with the same message id never share a key in the
// notifier's record. It stays under Windows' 64-character tag limit.
func bgOSID(account, id string) string {
	sum := sha256.Sum256([]byte(bgRouteKey(account, id)))
	return "bg-" + hex.EncodeToString(sum[:16])
}

// bgOSAllowed is slickAllows for an account's filters.
func bgOSAllowed(f BGSlickFilter, n *desktopNote) bool {
	if f.AllowNotification(context.Background(), slick.NotificationOptions{Title: n.Title, Subtitle: n.Subtitle, Body: n.Body, Silent: n.Silent}) {
		return true
	}
	log.Printf("notify: a Slick filter kept %s/%s from showing", logtag.ID(n.Channel), logtag.ID(n.Msg))
	return false
}

// deliver hands n to the platform notifier, with t's click routed to its account.
func (s *BGOSSink) deliver(t BGToast, n *desktopNote) error {
	if nn, ok := s.notify.(noteNotifier); ok {
		n.Activated = func(a toastActivation) {
			if a.Type == "notification" {
				s.click(t)
			}
		}
		return nn.NotifyNote(n)
	}
	return s.notify.NotifyActions(n.Title, n.Body, []string{bgOSDefaultAction, ""}, func(key string) {
		if key == bgOSDefaultAction {
			s.click(t)
		}
	})
}

// click routes t's click: BGRoutes checks that it issued t to this account
// and team, and that the id names the same message.
func (s *BGOSSink) click(t BGToast) {
	s.routes.Activate(BGClick{Account: t.Account, ID: t.ID, Team: t.Team})
}

// playSound plays t's sound when the account's DND, the device's DND and the
// OS allow it. The account's DND is skipped for a ThroughDND (VIP) toast.
func (s *BGOSSink) playSound(t BGToast) {
	switch {
	case t.SoundFile == "", s.play == nil, !s.canPlay():
		return
	case s.deviceDND():
		return
	case !t.ThroughDND && s.dndActive(t.Account):
		return
	}
	s.play(t.SoundFile)
}

// bgOSNotifier is the process's platform notifier for background toasts: the
// open window's own (a.notify), created once. A second platform notifier would
// set the macOS center's one handler again and take the window's clicks. Call
// on the UI goroutine, as notifyShow does.
func (a *App) bgOSNotifier() notifier {
	if a.notify == nil {
		a.notify = newNotifier()
	}
	return a.notify
}
