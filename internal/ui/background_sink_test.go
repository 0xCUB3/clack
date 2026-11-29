package ui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/some-du6e/clack/internal/slick"
)

// bgosNoteFake is a platform notifier with a whole-note entry (macOS, Windows).
// It keeps every note and can be told to fail.
type bgosNoteFake struct {
	mu    sync.Mutex
	notes []*desktopNote
	err   error
}

func (f *bgosNoteFake) Notify(string, string) error { return nil }
func (f *bgosNoteFake) NotifyActions(string, string, []string, func(string)) error {
	return errors.New("NotifyActions: the note path was expected")
}
func (f *bgosNoteFake) NotifyNote(n *desktopNote) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notes = append(f.notes, n)
	return f.err
}
func (f *bgosNoteFake) all() []*desktopNote {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*desktopNote(nil), f.notes...)
}

// bgosPlainFake is a platform notifier without a whole-note entry (Linux's
// D-Bus notifier): actions only. It keeps each call and the handler it got.
type bgosPlainFake struct {
	mu    sync.Mutex
	calls []bgosActionCall
	on    []func(string)
	err   error
}

type bgosActionCall struct {
	title, body string
	actions     []string
}

func (f *bgosPlainFake) Notify(string, string) error { return nil }
func (f *bgosPlainFake) NotifyActions(title, body string, actions []string, on func(string)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, bgosActionCall{title, body, append([]string(nil), actions...)})
	f.on = append(f.on, on)
	return f.err
}

// bgosFilter is one account's Slick filters: it allows or denies every toast
// and keeps what it was asked.
type bgosFilter struct {
	mu    sync.Mutex
	allow bool
	seen  []slick.NotificationOptions
}

func (f *bgosFilter) AllowNotification(_ context.Context, o slick.NotificationOptions) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, o)
	return f.allow
}

const bgosTeam = "T0FAKE"

// bgosToast is a message toast as BGNotifier makes it: its id names the
// message (the routes check it), its target is the account's own.
func bgosToast(account, ch, ts string) BGToast {
	return BGToast{
		Account:    account,
		ID:         buildNotificationID(bgosTeam, noteTypeMessage, messageNotificationPayload(ch, ts, "")...),
		GroupID:    buildNotificationID(bgosTeam, noteTypeMessage, ch),
		Title:      "New message in #general",
		Body:       "hello",
		Team:       bgosTeam,
		Workspace:  "Fake Club",
		Activation: BGActivation{Account: account, Team: bgosTeam, Channel: ch, TS: ts},
	}
}

// bgosRig is a sink wired to fakes, with the routes' opened targets and the
// sounds played recorded.
type bgosRig struct {
	sink      *BGOSSink
	routes    *BGRoutes
	mu        sync.Mutex
	opened    []BGActivation
	played    []string
	dnd       map[string]bool // the account's Do Not Disturb
	deviceDND bool
	canPlay   bool
}

func newBGOSRig(t *testing.T, n notifier, f BGSlickFilter) *bgosRig {
	t.Helper()
	r := &bgosRig{dnd: map[string]bool{}, canPlay: true}
	r.routes = NewBGRoutes(func(a BGActivation) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.opened = append(r.opened, a)
	})
	sink, err := NewBGOSSink(BGOSConfig{
		Notify: n,
		Routes: r.routes,
		Slick: func(string) BGSlickFilter {
			if f == nil {
				return nil
			}
			return f
		},
		DNDActive: func(account string) bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.dnd[account]
		},
		DeviceDND: func() bool { return r.deviceDND },
		CanPlay:   func() bool { return r.canPlay },
		Play: func(file string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.played = append(r.played, file)
		},
	})
	if err != nil {
		t.Fatalf("NewBGOSSink: %v", err)
	}
	r.sink = sink
	return r
}

// show does what BGNotifier.show does before the sink: the routes remember the
// toast, then the sink shows it.
func (r *bgosRig) show(t *testing.T, toast BGToast) error {
	t.Helper()
	r.routes.remember(toast)
	return r.sink.Show(toast)
}

func (r *bgosRig) openedTargets() []BGActivation {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]BGActivation(nil), r.opened...)
}

func (r *bgosRig) playedFiles() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.played...)
}

// TestBGOSSinkShowsThroughTheSharedNotifier: the toast reaches the platform
// notifier's note path with the account's own text, workspace and scoped id,
// and the OS copy is silent (the sink plays the sound itself).
func TestBGOSSinkShowsThroughTheSharedNotifier(t *testing.T) {
	fake := &bgosNoteFake{}
	r := newBGOSRig(t, fake, &bgosFilter{allow: true})
	toast := bgosToast("acc-a", "C1", "1.1")
	toast.SoundFile = "knock_brush.mp3"
	if err := r.show(t, toast); err != nil {
		t.Fatalf("Show: %v", err)
	}
	notes := fake.all()
	if len(notes) != 1 {
		t.Fatalf("notes shown = %d, want 1", len(notes))
	}
	n := notes[0]
	if n.ID == toast.ID || !strings.HasPrefix(n.ID, "bg-") || len(n.ID) >= 64 {
		t.Fatalf("OS id = %q: want a scoped id, not the toast's own (%q)", n.ID, toast.ID)
	}
	if n.Title != toast.Title || n.Body != toast.Body || n.Subtitle != "Fake Club" || n.GroupID != toast.GroupID {
		t.Fatalf("note text = %+v, want the toast's title, body, workspace and group", n)
	}
	if n.Account != "acc-a" || n.Team != bgosTeam || n.Channel != "C1" || n.Msg != "1.1" {
		t.Fatalf("note target = account %q team %q channel %q msg %q", n.Account, n.Team, n.Channel, n.Msg)
	}
	if !n.Silent {
		t.Fatal("the OS note is not silent; the sink's own sound would double")
	}
	if n.Activated == nil {
		t.Fatal("the note has no click handler")
	}
}

// TestBGOSSinkClickRoutesToItsOwnAccount: a click on the toast routes to the
// account and team the toast was issued for, and no other.
func TestBGOSSinkClickRoutesToItsOwnAccount(t *testing.T) {
	fake := &bgosNoteFake{}
	r := newBGOSRig(t, fake, &bgosFilter{allow: true})
	toast := bgosToast("acc-a", "C1", "1.1")
	if err := r.show(t, toast); err != nil {
		t.Fatalf("Show: %v", err)
	}
	fake.all()[0].Activated(toastActivation{Type: "notification"})
	got := r.openedTargets()
	want := BGActivation{Account: "acc-a", Team: bgosTeam, Channel: "C1", TS: "1.1"}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("opened = %+v, want exactly %+v", got, want)
	}
}

// TestBGOSSinkNonClickActivationsRouteNothing: a reply, a button press or a
// close on the toast is not a click on the conversation.
func TestBGOSSinkNonClickActivationsRouteNothing(t *testing.T) {
	for _, typ := range []string{"reply", "action", "close", ""} {
		fake := &bgosNoteFake{}
		r := newBGOSRig(t, fake, &bgosFilter{allow: true})
		if err := r.show(t, bgosToast("acc-a", "C1", "1.1")); err != nil {
			t.Fatalf("Show: %v", err)
		}
		fake.all()[0].Activated(toastActivation{Type: typ, Reply: "x"})
		if got := r.openedTargets(); len(got) != 0 {
			t.Fatalf("activation %q opened %+v, want nothing", typ, got)
		}
	}
}

// TestBGOSSinkClickFailsClosedWithoutRoute: a click on a toast the routes never
// recorded (evicted, or never remembered) routes nowhere.
func TestBGOSSinkClickFailsClosedWithoutRoute(t *testing.T) {
	fake := &bgosNoteFake{}
	r := newBGOSRig(t, fake, &bgosFilter{allow: true})
	toast := bgosToast("acc-a", "C1", "1.1")
	if err := r.sink.Show(toast); err != nil { // no remember: the routes know nothing
		t.Fatalf("Show: %v", err)
	}
	fake.all()[0].Activated(toastActivation{Type: "notification"})
	if got := r.openedTargets(); len(got) != 0 {
		t.Fatalf("opened %+v for a toast the routes never issued", got)
	}
}

// TestBGOSSinkSameMessageTwoAccountsStayApart: the same message id under two
// accounts gets two OS ids, and each account's click routes to that account.
func TestBGOSSinkSameMessageTwoAccountsStayApart(t *testing.T) {
	fake := &bgosNoteFake{}
	r := newBGOSRig(t, fake, &bgosFilter{allow: true})
	a := bgosToast("acc-a", "C1", "1.1")
	b := bgosToast("acc-b", "C1", "1.1")
	if a.ID != b.ID {
		t.Fatal("test setup: the two toasts should share a toast id")
	}
	if err := r.show(t, a); err != nil {
		t.Fatalf("Show a: %v", err)
	}
	if err := r.show(t, b); err != nil {
		t.Fatalf("Show b: %v", err)
	}
	notes := fake.all()
	if len(notes) != 2 || notes[0].ID == notes[1].ID {
		t.Fatalf("notes = %d with ids %v: want two distinct OS ids", len(notes), notesIDs(notes))
	}
	notes[1].Activated(toastActivation{Type: "notification"})
	notes[0].Activated(toastActivation{Type: "notification"})
	got := r.openedTargets()
	if len(got) != 2 || got[0].Account != "acc-b" || got[1].Account != "acc-a" {
		t.Fatalf("opened = %+v, want acc-b then acc-a, each its own", got)
	}
}

func notesIDs(ns []*desktopNote) []string {
	ids := make([]string, 0, len(ns))
	for _, n := range ns {
		ids = append(ids, n.ID)
	}
	return ids
}

// TestBGOSSinkRefusesAnotherAccountsTarget: a toast whose target names another
// account is refused before anything is shown.
func TestBGOSSinkRefusesAnotherAccountsTarget(t *testing.T) {
	fake := &bgosNoteFake{}
	r := newBGOSRig(t, fake, &bgosFilter{allow: true})
	toast := bgosToast("acc-a", "C1", "1.1")
	toast.Activation.Account = "acc-b"
	if err := r.show(t, toast); err == nil {
		t.Fatal("Show accepted a toast aimed at another account")
	}
	if n := len(fake.all()); n != 0 {
		t.Fatalf("%d notes shown for a refused toast", n)
	}
}

// TestBGOSSinkRefusesIncompleteToasts: no account or no id is refused.
func TestBGOSSinkRefusesIncompleteToasts(t *testing.T) {
	fake := &bgosNoteFake{}
	r := newBGOSRig(t, fake, &bgosFilter{allow: true})
	noAccount := bgosToast("", "C1", "1.1")
	noID := bgosToast("acc-a", "C1", "1.1")
	noID.ID = ""
	for _, toast := range []BGToast{noAccount, noID} {
		if err := r.sink.Show(toast); err == nil {
			t.Fatalf("Show accepted %+v", toast)
		}
	}
	if n := len(fake.all()); n != 0 {
		t.Fatalf("%d notes shown for incomplete toasts", n)
	}
}

// TestBGOSSinkLinuxUsesTheDefaultAction: a notifier without a note entry gets
// the toast as actions, and only its "default" action (the body click) routes.
func TestBGOSSinkLinuxUsesTheDefaultAction(t *testing.T) {
	fake := &bgosPlainFake{}
	r := newBGOSRig(t, fake, &bgosFilter{allow: true})
	toast := bgosToast("acc-a", "C1", "1.1")
	if err := r.show(t, toast); err != nil {
		t.Fatalf("Show: %v", err)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("NotifyActions calls = %d, want 1", len(fake.calls))
	}
	c := fake.calls[0]
	if c.title != toast.Title || c.body != toast.Body {
		t.Fatalf("title/body = %q/%q", c.title, c.body)
	}
	if len(c.actions) != 2 || c.actions[0] != bgOSDefaultAction || c.actions[1] != "" {
		t.Fatalf("actions = %q, want the default action with no label", c.actions)
	}
	fake.on[0]("other")
	if got := r.openedTargets(); len(got) != 0 {
		t.Fatalf("a non-default action opened %+v", got)
	}
	fake.on[0](bgOSDefaultAction)
	if got := r.openedTargets(); len(got) != 1 || got[0].Account != "acc-a" {
		t.Fatalf("default action opened %+v, want acc-a", got)
	}
}

// TestBGOSSinkNotifierErrorIsReturnedAndSilent: a notifier error comes back to
// the caller, and no sound plays for a toast that didn't show.
func TestBGOSSinkNotifierErrorIsReturnedAndSilent(t *testing.T) {
	fake := &bgosNoteFake{err: errors.New("toast refused")}
	r := newBGOSRig(t, fake, &bgosFilter{allow: true})
	toast := bgosToast("acc-a", "C1", "1.1")
	toast.SoundFile = "knock_brush.mp3"
	if err := r.show(t, toast); err == nil {
		t.Fatal("Show hid the notifier's error")
	}
	if got := r.playedFiles(); len(got) != 0 {
		t.Fatalf("sound played for a toast that didn't show: %q", got)
	}
}

// TestBGOSSinkSlickFilters: the account's Slick filters decide each toast. A
// denied toast is not shown and makes no sound; the filters see the toast's
// text and its sound decision.
func TestBGOSSinkSlickFilters(t *testing.T) {
	fake := &bgosNoteFake{}
	f := &bgosFilter{allow: false}
	r := newBGOSRig(t, fake, f)
	toast := bgosToast("acc-a", "C1", "1.1")
	toast.SoundFile = "knock_brush.mp3"
	if err := r.show(t, toast); err != nil {
		t.Fatalf("Show: %v", err)
	}
	if n := len(fake.all()); n != 0 {
		t.Fatalf("%d notes shown past a denying Slick filter", n)
	}
	if got := r.playedFiles(); len(got) != 0 {
		t.Fatalf("sound played past a denying Slick filter: %q", got)
	}
	if len(f.seen) != 1 || f.seen[0].Title != toast.Title || f.seen[0].Body != toast.Body || f.seen[0].Silent {
		t.Fatalf("filter saw %+v, want the toast's title and body and a sound (not silent)", f.seen)
	}
}

// TestBGOSSinkNoSlickFailsClosed: an account with no Slick filters (not started)
// shows nothing, rather than skipping its filters.
func TestBGOSSinkNoSlickFailsClosed(t *testing.T) {
	fake := &bgosNoteFake{}
	r := newBGOSRig(t, fake, nil)
	toast := bgosToast("acc-a", "C1", "1.1")
	toast.SoundFile = "knock_brush.mp3"
	if err := r.show(t, toast); err == nil {
		t.Fatal("Show accepted a toast with no Slick filters")
	}
	if n := len(fake.all()); n != 0 {
		t.Fatalf("%d notes shown with no Slick filters", n)
	}
	if got := r.playedFiles(); len(got) != 0 {
		t.Fatalf("sound played with no Slick filters: %q", got)
	}
}

// TestBGOSSinkSound: a toast's sound plays once when the account's DND, the
// device's DND and the OS allow it. A VIP's (ThroughDND) toast plays through
// the account's DND, but not the device's. The toast is shown either way.
func TestBGOSSinkSound(t *testing.T) {
	cases := []struct {
		name      string
		file      string
		vip       bool
		accountDN bool
		deviceDN  bool
		cannot    bool
		wantPlay  bool
	}{
		{name: "plays", file: "knock_brush.mp3", wantPlay: true},
		{name: "no sound file", file: "", wantPlay: false},
		{name: "account DND holds it", file: "knock_brush.mp3", accountDN: true, wantPlay: false},
		{name: "VIP plays through account DND", file: "knock_brush.mp3", accountDN: true, vip: true, wantPlay: true},
		{name: "device DND holds it", file: "knock_brush.mp3", deviceDN: true, wantPlay: false},
		{name: "device DND holds a VIP too", file: "knock_brush.mp3", deviceDN: true, vip: true, wantPlay: false},
		{name: "OS sound off", file: "knock_brush.mp3", cannot: true, wantPlay: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := &bgosNoteFake{}
			r := newBGOSRig(t, fake, &bgosFilter{allow: true})
			r.dnd["acc-a"] = c.accountDN
			r.deviceDND = c.deviceDN
			r.canPlay = !c.cannot
			toast := bgosToast("acc-a", "C1", "1.1")
			toast.SoundFile = c.file
			toast.ThroughDND = c.vip
			if err := r.show(t, toast); err != nil {
				t.Fatalf("Show: %v", err)
			}
			if n := len(fake.all()); n != 1 {
				t.Fatalf("notes shown = %d, want 1", n)
			}
			got := r.playedFiles()
			if c.wantPlay && (len(got) != 1 || got[0] != c.file) {
				t.Fatalf("played %q, want [%q]", got, c.file)
			}
			if !c.wantPlay && len(got) != 0 {
				t.Fatalf("played %q, want nothing", got)
			}
		})
	}
}

// TestBGOSSinkSoundIsPerAccount: one account's DND doesn't hold another's sound.
func TestBGOSSinkSoundIsPerAccount(t *testing.T) {
	fake := &bgosNoteFake{}
	r := newBGOSRig(t, fake, &bgosFilter{allow: true})
	r.dnd["acc-a"] = true
	toast := bgosToast("acc-b", "C1", "1.1")
	toast.SoundFile = "knock_brush.mp3"
	if err := r.show(t, toast); err != nil {
		t.Fatalf("Show: %v", err)
	}
	if got := r.playedFiles(); len(got) != 1 {
		t.Fatalf("acc-b's sound played %d times, want 1 (acc-a's DND is not acc-b's)", len(got))
	}
}

// TestBGOSSinkConfigFailsClosed: every required piece missing, or the no-op
// notifier, is refused at construction.
func TestBGOSSinkConfigFailsClosed(t *testing.T) {
	good := BGOSConfig{
		Notify:    &bgosNoteFake{},
		Routes:    NewBGRoutes(nil),
		Slick:     func(string) BGSlickFilter { return &bgosFilter{allow: true} },
		DNDActive: func(string) bool { return false },
	}
	cases := map[string]func(c *BGOSConfig){
		"no notifier":  func(c *BGOSConfig) { c.Notify = nil },
		"no-op notify": func(c *BGOSConfig) { c.Notify = nopNotifier{} },
		"no routes":    func(c *BGOSConfig) { c.Routes = nil },
		"no slick":     func(c *BGOSConfig) { c.Slick = nil },
		"no DND":       func(c *BGOSConfig) { c.DNDActive = nil },
	}
	for name, mutate := range cases {
		c := good
		mutate(&c)
		if _, err := NewBGOSSink(c); err == nil {
			t.Errorf("%s: NewBGOSSink accepted an unsafe config", name)
		}
	}
	if _, err := NewBGOSSink(good); err != nil {
		t.Fatalf("NewBGOSSink(good): %v", err)
	}
}

// TestBGOSSinkNotifierFailureSurfaces: a notifier error from the plain (action)
// path is returned too.
func TestBGOSSinkPlainNotifierErrorSurfaces(t *testing.T) {
	fake := &bgosPlainFake{err: errors.New("no bus")}
	r := newBGOSRig(t, fake, &bgosFilter{allow: true})
	if err := r.show(t, bgosToast("acc-a", "C1", "1.1")); err == nil {
		t.Fatal("Show hid the action notifier's error")
	}
}

// TestBGOSIDIsStableAndScoped: the OS id is stable for an account and toast,
// differs between accounts, and fits Windows' tag limit.
func TestBGOSIDIsStableAndScoped(t *testing.T) {
	if bgOSID("acc-a", "x") != bgOSID("acc-a", "x") {
		t.Fatal("bgOSID is not stable")
	}
	if bgOSID("acc-a", "x") == bgOSID("acc-b", "x") {
		t.Fatal("bgOSID is the same for two accounts")
	}
	if n := len(bgOSID("acc-a", strings.Repeat("y", 500))); n >= 64 {
		t.Fatalf("bgOSID is %d characters, Windows' tag limit is 64", n)
	}
}
