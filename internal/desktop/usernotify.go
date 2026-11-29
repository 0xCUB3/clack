package desktop

import (
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// macOS notifications through UNUserNotificationCenter, the way Electron
// shows Slack desktop's (shell/browser/notifications/mac:
// cocoa_notification.mm, notification_center_delegate.mm and
// notification_presenter_mac.mm; Slack's side is ui/notify_mac.go):
//
//   - the title, subtitle and body as given; the group id is the thread
//     identifier Notification Center groups by;
//   - silent: no sound; otherwise the default sound, or the sound file
//     named;
//   - a reply box, buttons or a close button make a category keyed by its
//     action string ("CATEGORY_" and the string's NSString hash):
//     REPLY_ACTION, a text input titled "Reply" with the reply placeholder;
//     ACTION_<i> for each button ("Show" for one without text); CLOSE_ACTION
//     with the close button's text; and the custom dismiss action, so a
//     dismissal is reported too;
//   - the center's delegate shows banners while Clack is frontmost (list,
//     banner and sound) and reports a click (the default action), a reply,
//     a button and a close (the close button or a dismissal);
//   - authorization is asked for alerts, sounds and badges once, before
//     the first notification (NotificationPresenterMac's constructor).
//
// ci.yml's macos job (internal/desktop/usernotifyprobe) showed that an
// ad-hoc signed Clack.app gets all of this on macOS 26: macOS puts up its
// permission prompt, provisional authorization is granted at once,
// notifications are delivered, and a rebuilt binary (a new cdhash, as each
// update has) keeps the answer. A bundle whose signature doesn't cover it
// (the Go linker's signature alone, Info.plist not bound) gets
// UNErrorDomain 1 (UNErrorCodeNotificationsNotAllowed), and a binary
// outside an app bundle can't use the center at all.

// UserNotification is one notification: the Electron Notification options
// CocoaNotification::Show reads.
type UserNotification struct {
	ID               string   `json:"id"` // the request's identifier ("": a new UUID)
	Title            string   `json:"title"`
	Subtitle         string   `json:"subtitle"`
	Body             string   `json:"body"`
	GroupID          string   `json:"groupId"` // the thread identifier ("": none)
	Actions          []string `json:"actions"` // the buttons' texts, ACTION_0…
	HasReply         bool     `json:"hasReply"`
	ReplyPlaceholder string   `json:"replyPlaceholder"`
	CloseText        string   `json:"closeButtonText"` // CLOSE_ACTION's text ("": none)
	Silent           bool     `json:"silent"`
	Sound            string   `json:"sound"` // "" the default sound
}

// UserNotificationEvent is what the user did with a notification.
type UserNotificationEvent struct {
	ID    string // the notification's identifier
	Kind  string // click, reply, action or close
	Index int    // action: the button (ACTION_<i>); -1 otherwise
	Reply string // reply: the text typed
}

// UserNotificationAuth is the notification settings' authorizationStatus.
type UserNotificationAuth int

const (
	AuthNotDetermined UserNotificationAuth = iota
	AuthDenied
	AuthAuthorized
	AuthProvisional
)

func (s UserNotificationAuth) String() string {
	switch s {
	case AuthNotDetermined:
		return "not determined"
	case AuthDenied:
		return "denied"
	case AuthAuthorized:
		return "authorized"
	case AuthProvisional:
		return "provisional"
	}
	return fmt.Sprintf("status %d", int(s))
}

// UserNotificationError is an NSError from the center.
type UserNotificationError struct {
	Domain string
	Code   int
	Desc   string
}

func (e *UserNotificationError) Error() string {
	return fmt.Sprintf("%s %d: %s", e.Domain, e.Code, e.Desc)
}

// errNoUserNotifications: this build or process has no Notification Center.
var errNoUserNotifications = &UserNotificationError{Domain: "Clack", Code: -1, Desc: "UNUserNotificationCenter needs Clack.app on macOS"}

// The response's action identifiers for a click and a dismissal
// (UNNotificationDefaultActionIdentifier, UNNotificationDismissActionIdentifier).
const (
	unDefaultAction = "com.apple.UNNotificationDefaultActionIdentifier"
	unDismissAction = "com.apple.UNNotificationDismissActionIdentifier"
)

// userNotificationEvent is NotificationCenterDelegate's
// didReceiveNotificationResponse: the default action is a click, the
// dismiss action a close, and in one of the categories ShowUserNotification
// makes REPLY_ACTION is the reply (from a text input), ACTION_<i> button i
// and CLOSE_ACTION a close. Anything else reports nothing.
func userNotificationEvent(id, category, action, text string, textInput bool) (UserNotificationEvent, bool) {
	ev := UserNotificationEvent{ID: id, Index: -1}
	switch {
	case action == unDefaultAction:
		ev.Kind = "click"
	case action == unDismissAction:
		ev.Kind = "close"
	case !strings.HasPrefix(category, "CATEGORY_"):
		return ev, false
	case action == "REPLY_ACTION":
		if !textInput {
			return ev, false
		}
		ev.Kind, ev.Reply = "reply", text
	case strings.HasPrefix(action, "ACTION_"):
		ev.Kind, ev.Index = "action", nsIntegerValue(strings.TrimPrefix(action, "ACTION_"))
	case action == "CLOSE_ACTION":
		ev.Kind = "close"
	default:
		return ev, false
	}
	return ev, true
}

// nsIntegerValue is NSString's integerValue: leading whitespace, an
// optional sign, then decimal digits; 0 without any.
func nsIntegerValue(s string) int {
	s = strings.TrimLeft(s, " \t\n\r\v\f")
	neg := false
	if s != "" && (s[0] == '-' || s[0] == '+') {
		neg, s = s[0] == '-', s[1:]
	}
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' || n > (1<<31)/10 {
			break
		}
		n = n*10 + int(r-'0')
	}
	if neg {
		return -n
	}
	return n
}

// ---- responses: one delegate, routed to its owner ----
//
// Clack has one UNUserNotificationCenter delegate, so each response arrives
// once. It is routed, not broadcast:
//
//   - a notification shown through a subscription's Show belongs to that
//     subscription; its response goes to that subscription alone, and only
//     while it stays subscribed;
//   - any other notification (ShowUserNotification, the foreground path) goes
//     to the handler SetUserNotificationHandler set, as before.
//
// A broadcast would hand every account's handler every other account's
// notification IDs, and one click would act twice. A response is dropped
// (not passed on) when its ID was owned by a subscription that has since
// unsubscribed, answered or been evicted, so a late click never reaches the
// foreground handler under another owner's ID. That holds for the last
// maxUserNotifyRetired such IDs; an older one is unknown here and reaches the
// foreground handler, the limit bounded memory costs.
//
// Memory is bounded: maxUserNotifySubs subscriptions, maxUserNotifyPending
// owned notifications awaiting a response (the oldest is evicted past that),
// and maxUserNotifyRetired remembered IDs. Show refuses an ID another
// subscription still has pending.

const (
	maxUserNotifySubs    = 64
	maxUserNotifyPending = 1024
	maxUserNotifyRetired = 1024
)

var (
	errUserNotifySubsFull   = errors.New("too many user notification subscriptions")
	errUserNotifyNilHandler = errors.New("user notification handler is nil")
	errUserNotifyClosed     = errors.New("user notification subscription is closed")
	errUserNotifyIDInUse    = errors.New("user notification ID belongs to another subscription")
)

// userNotifyRoutes is the process's router; the public functions use it.
var userNotifyRoutes = newUserNotifyRouter(platformShowUserNotification)

// UserNotificationSubscription is one handler registered with
// SubscribeUserNotifications. Its responses are the notifications it shows.
type UserNotificationSubscription struct {
	r *userNotifyRouter
	s *userNotifySub
}

type userNotifySub struct {
	on     func(UserNotificationEvent) // nil once closed
	closed bool
}

type userNotifyRouter struct {
	show func(UserNotification, func(error)) // the OS; a fake in tests

	mu           sync.Mutex
	legacy       func(UserNotificationEvent)
	subs         map[*userNotifySub]struct{}
	owner        map[string]*userNotifySub // pending ID -> its subscription
	pending      []string                  // the pending IDs, oldest first
	retired      map[string]struct{}       // answered, unsubscribed or evicted IDs
	retiredOrder []string                  // oldest first
}

func newUserNotifyRouter(show func(UserNotification, func(error))) *userNotifyRouter {
	return &userNotifyRouter{
		show:    show,
		subs:    map[*userNotifySub]struct{}{},
		owner:   map[string]*userNotifySub{},
		retired: map[string]struct{}{},
	}
}

// SubscribeUserNotifications registers on for the responses to the
// notifications its Show shows. Several subscriptions may be live at once;
// each gets only its own. on runs on the center's queue and may call
// Unsubscribe or Show.
func SubscribeUserNotifications(on func(UserNotificationEvent)) (*UserNotificationSubscription, error) {
	u, err := userNotifyRoutes.subscribe(on)
	if err == nil && UserNotificationsAvailable() {
		platformSetUserNotifyDelegate()
	}
	return u, err
}

// Show is ShowUserNotification for this subscription. An empty ID gets a new
// UUID; the ID is reserved for this subscription until the center fails the
// request or the response arrives. done gets the center's answer (nil: added).
func (u *UserNotificationSubscription) Show(n UserNotification, done func(error)) {
	if u == nil || u.r == nil {
		finishUserNotify(done, errUserNotifyClosed)
		return
	}
	if n.ID == "" {
		id, err := newUserNotifyID()
		if err != nil {
			finishUserNotify(done, err)
			return
		}
		n.ID = id
	}
	r := u.r
	fresh, err := r.reserve(n.ID, u.s)
	if err != nil {
		finishUserNotify(done, err)
		return
	}
	r.show(n, func(err error) {
		if err != nil {
			r.release(n.ID, u.s, fresh)
		}
		finishUserNotify(done, err)
	})
}

// Unsubscribe stops this subscription's responses. Nothing starts for it
// after Unsubscribe returns (a call already running may finish). Its pending
// notifications are retired, so their responses are dropped. Idempotent.
func (u *UserNotificationSubscription) Unsubscribe() {
	if u == nil || u.r == nil {
		return
	}
	r := u.r
	r.mu.Lock()
	defer r.mu.Unlock()
	if u.s.closed {
		return
	}
	u.s.closed = true
	u.s.on = nil
	delete(r.subs, u.s)
	for _, id := range append([]string(nil), r.pending...) {
		if r.owner[id] == u.s {
			r.removePending(id)
			r.retire(id)
		}
	}
}

// SetUserNotificationHandler makes on the receiver of the responses to
// notifications that no subscription owns (the foreground path), and sets
// the center's delegate, which also shows banners while Clack is frontmost.
// on runs on the center's queue; nil clears it.
func SetUserNotificationHandler(on func(UserNotificationEvent)) {
	if !UserNotificationsAvailable() {
		return
	}
	userNotifyRoutes.setLegacy(on)
	platformSetUserNotifyDelegate()
}

// ShowUserNotification adds n for Notification Center to show now. done
// gets the center's answer (nil: added) on its queue. Its ID may not be one
// a subscription has pending.
func ShowUserNotification(n UserNotification, done func(error)) {
	userNotifyRoutes.showPlain(n, done)
}

// deliverUserNotificationEvent routes one response from the center.
func deliverUserNotificationEvent(ev UserNotificationEvent) {
	userNotifyRoutes.deliver(ev)
}

func (r *userNotifyRouter) subscribe(on func(UserNotificationEvent)) (*UserNotificationSubscription, error) {
	if on == nil {
		return nil, errUserNotifyNilHandler
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.subs) >= maxUserNotifySubs {
		return nil, errUserNotifySubsFull
	}
	s := &userNotifySub{on: on}
	r.subs[s] = struct{}{}
	return &UserNotificationSubscription{r: r, s: s}, nil
}

func (r *userNotifyRouter) setLegacy(on func(UserNotificationEvent)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.legacy = on
}

// reserve makes id pending for s. fresh is false when s already owned it (an
// update of its own notification).
func (r *userNotifyRouter) reserve(id string, s *userNotifySub) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.closed {
		return false, errUserNotifyClosed
	}
	if o, ok := r.owner[id]; ok {
		if o == s {
			return false, nil
		}
		return false, errUserNotifyIDInUse
	}
	r.unretire(id)
	if len(r.pending) >= maxUserNotifyPending {
		old := r.pending[0]
		r.removePending(old)
		r.retire(old)
	}
	r.owner[id] = s
	r.pending = append(r.pending, id)
	return true, nil
}

// release undoes a reservation the center failed to add.
func (r *userNotifyRouter) release(id string, s *userNotifySub, fresh bool) {
	if !fresh {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.owner[id] == s {
		r.removePending(id)
	}
}

// showPlain is ShowUserNotification: it may not reuse a pending
// subscription ID, and an ID that was retired is no longer dropped.
func (r *userNotifyRouter) showPlain(n UserNotification, done func(error)) {
	if n.ID != "" {
		r.mu.Lock()
		if _, ok := r.owner[n.ID]; ok {
			r.mu.Unlock()
			finishUserNotify(done, errUserNotifyIDInUse)
			return
		}
		r.unretire(n.ID)
		r.mu.Unlock()
	}
	r.show(n, done)
}

func (r *userNotifyRouter) deliver(ev UserNotificationEvent) {
	r.mu.Lock()
	if s, ok := r.owner[ev.ID]; ok {
		r.removePending(ev.ID)
		r.retire(ev.ID)
		on := s.on
		r.mu.Unlock()
		if on != nil {
			on(ev)
		}
		return
	}
	if _, ok := r.retired[ev.ID]; ok {
		r.mu.Unlock()
		return
	}
	legacy := r.legacy
	r.mu.Unlock()
	if legacy != nil {
		legacy(ev)
	}
}

// The helpers below need r.mu held.

func (r *userNotifyRouter) removePending(id string) {
	delete(r.owner, id)
	r.pending = removeString(r.pending, id)
}

func (r *userNotifyRouter) retire(id string) {
	if _, ok := r.retired[id]; ok {
		return
	}
	if len(r.retiredOrder) >= maxUserNotifyRetired {
		old := r.retiredOrder[0]
		r.retiredOrder = r.retiredOrder[1:]
		delete(r.retired, old)
	}
	r.retired[id] = struct{}{}
	r.retiredOrder = append(r.retiredOrder, id)
}

func (r *userNotifyRouter) unretire(id string) {
	if _, ok := r.retired[id]; !ok {
		return
	}
	delete(r.retired, id)
	r.retiredOrder = removeString(r.retiredOrder, id)
}

func removeString(s []string, v string) []string {
	for i, x := range s {
		if x == v {
			return append(s[:i], s[i+1:]...)
		}
	}
	return s
}

func finishUserNotify(done func(error), err error) {
	if done != nil {
		done(err)
	}
}

// newUserNotifyID is a random (version 4) UUID, the form the center's own
// identifiers take.
func newUserNotifyID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
