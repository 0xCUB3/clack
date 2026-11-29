package ui

import (
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/fakeslack"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/ui/huddleui"
	"github.com/some-du6e/clack/internal/workspaces"
)

// A toast belongs to the account it was made for (desktopNote.Account: the
// enterprise, team and user IDs). Its click, reply and buttons reach the
// open core only when that account is the open one. Each test opens an
// account, makes a toast, switches to another account, and checks that
// nothing reaches either fake server. Accounts are fake sessions: the fake
// server answers the same way for each, and only the Creds differ.

const (
	wsRouteTeam  = "T0ROUTE001"
	wsRouteGrid  = "E0ROUTE001"
	wsRouteTS    = "1762900000.000100"
	wsRouteReply = "on my way"
)

// wsRouteIdent is the account identity a session's Creds carry. Enterprise
// is "" outside Enterprise Grid.
type wsRouteIdent struct{ Enterprise, Team, User string }

var (
	wsRouteUser1 = wsRouteIdent{Team: wsRouteTeam, User: "U0ROUTE001"} // a plain workspace account
	wsRouteUser2 = wsRouteIdent{Team: wsRouteTeam, User: "U0ROUTE002"} // another user, same team
	wsRouteGridU = wsRouteIdent{Enterprise: wsRouteGrid, Team: wsRouteTeam, User: "U0ROUTE001"}
)

// wsRouteAcct is one fake account session and what its fake server received.
type wsRouteAcct struct {
	fs    *fakeslack.Server
	id    wsRouteIdent
	core  *core.App
	cache string

	mu    sync.Mutex
	posts []wsRoutePost // every chat.postMessage the fake got
}

type wsRoutePost struct{ channel, text string }

func (w *wsRouteAcct) hook(method string, f url.Values) (any, bool) {
	if method == "chat.postMessage" {
		w.mu.Lock()
		w.posts = append(w.posts, wsRoutePost{channel: f.Get("channel"), text: f.Get("text")})
		w.mu.Unlock()
	}
	return nil, false // the fake answers as it normally does
}

// postsTo counts the replies this fake got into channel ch.
func (w *wsRouteAcct) postsTo(ch string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, p := range w.posts {
		if p.channel == ch && p.text == wsRouteReply {
			n++
		}
	}
	return n
}

// newWsRouteAcct starts a fake server for the account id and a session on it.
func newWsRouteAcct(t *testing.T, id wsRouteIdent) *wsRouteAcct {
	t.Helper()
	fs, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	w := &wsRouteAcct{fs: fs, id: id}
	w.core = w.newCore(t)
	fs.SetHook(w.hook)
	return w
}

// newCore is a new session on this account, with its own cache, as signing
// in makes one. Its Creds name the account; the fake answers every session.
func (w *wsRouteAcct) newCore(t *testing.T) *core.App {
	t.Helper()
	w.cache = t.TempDir()
	creds := w.fs.Creds()
	creds.Team, creds.UserID, creds.EnterpriseID = w.id.Team, w.id.User, w.id.Enterprise
	if w.id.Enterprise == "" {
		creds.EnterpriseID, creds.EnterpriseToken, creds.EnterpriseURL = "", "", ""
	}
	c := core.New(slack.New(creds), store.New(w.cache))
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// wsRouteOpen makes acct the open account, as a switch does: Attach replaces
// the session's core, and the window and its route carry on.
func wsRouteOpen(t *testing.T, a *App, acct *wsRouteAcct) {
	t.Helper()
	a.Attach(acct.core, acct.cache)
	if a.data != nil {
		a.data.start(a) // the backend's context, as a switch's start makes it
	}
	wsRouteSettle(a, 300*time.Millisecond) // the session's start lands its default route
}

// wsRouteSettle runs the UI's posted work for d, so the reply goroutine and
// the activations' posts land before the checks.
func wsRouteSettle(a *App, d time.Duration) {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		a.drain()
		time.Sleep(10 * time.Millisecond)
	}
}

// wsRouteNewApp is a window-less App with no account attached.
func wsRouteNewApp(t *testing.T) *App {
	t.Helper()
	_, _, a := fakeWorkspaceApp(t)
	return a
}

// wsRouteFire activates a toast the way the shell does, on the UI goroutine.
// It replies to chA and presses button 0 of n.
func wsRouteFire(a *App, n *desktopNote, chA string) {
	a.toastActivated(n, toastActivation{Type: "reply", Channel: chA, MessageID: wsRouteTS, NotificationID: n.ID, Reply: wsRouteReply, Index: -1})
	a.toastActivated(n, toastActivation{Type: "action", Index: 0})
	a.toastActivated(n, toastActivation{Type: "notification", Channel: chA, MessageID: wsRouteTS, NotificationID: n.ID, Index: -1})
}

// wsRouteCrossAccount checks that a toast made for from, activated while to
// is open, reaches nothing: no reply on either fake, no route change, no
// button press. mk opens from and makes its toast.
func wsRouteCrossAccount(t *testing.T, a *App, from, to *wsRouteAcct, mk func() *desktopNote) {
	t.Helper()
	chA := from.fs.ChannelIDs()[0]
	clicked := 0
	n := mk()
	n.Buttons = []noteButton{{Content: "Mark read", Do: func() { clicked++ }}}
	wsRouteOpen(t, a, to)
	before := a.router.Current()

	wsRouteFire(a, n, chA)
	wsRouteSettle(a, 500*time.Millisecond)

	if got := to.postsTo(chA); got != 0 {
		t.Errorf("a reply to the toast of %s posted %d time(s) into the open %s; want none", from.id, got, to.id)
	}
	if got := from.postsTo(chA); got != 0 {
		t.Errorf("a reply to the toast of %s posted %d time(s) while %s was open; want none", from.id, got, to.id)
	}
	if r := a.router.Current(); r != before {
		t.Errorf("the toast of %s moved %s's route to %q; want it kept at %q", from.id, to.id, r, before)
	}
	if clicked != 0 {
		t.Errorf("the toast of %s ran its button %d time(s) while %s was open; want none", from.id, clicked, to.id)
	}
}

// wsRouteSameAccount checks that a toast made for acct activates while acct
// is open (the caller opened it), and that its reply lands in acct's
// workspace.
func wsRouteSameAccount(t *testing.T, a *App, acct *wsRouteAcct, n *desktopNote) {
	t.Helper()
	chA := acct.fs.ChannelIDs()[0]
	clicked := 0
	n.Buttons = []noteButton{{Content: "Mark read", Do: func() { clicked++ }}}
	wsRouteFire(a, n, chA)
	wsRouteSettle(a, 500*time.Millisecond)

	if got := acct.postsTo(chA); got != 1 {
		t.Errorf("the reply to %s's toast posted %d time(s) into %s, want 1", acct.id, got, acct.id)
	}
	if clicked != 1 {
		t.Errorf("%s's toast button ran %d time(s), want 1", acct.id, clicked)
	}
	if r, want := a.router.Current(), Route("c/"+chA+"/m/"+wsRouteTS); r != want {
		t.Errorf("the click on %s's toast opened %q, want %q", acct.id, r, want)
	}
}

// Two users of one team: a toast for the first user must not reach the
// second user's session. The team is the same, so a team-only check passes
// this case wrongly.
func TestToastForOtherUserInSameTeamIsNotActivated(t *testing.T) {
	a := wsRouteNewApp(t)
	u1 := newWsRouteAcct(t, wsRouteUser1)
	u2 := newWsRouteAcct(t, wsRouteUser2)
	wsRouteCrossAccount(t, a, u1, u2, func() *desktopNote {
		wsRouteOpen(t, a, u1)
		return a.messageNote(u1.fs.ChannelIDs()[0], wsRouteTS, "")
	})
}

// The same user, signed in again on a new session, activates its toast.
func TestToastForSameUserActivatesAfterReturning(t *testing.T) {
	a := wsRouteNewApp(t)
	u1 := newWsRouteAcct(t, wsRouteUser1)
	u2 := newWsRouteAcct(t, wsRouteUser2)
	wsRouteOpen(t, a, u1)
	n := a.messageNote(u1.fs.ChannelIDs()[0], wsRouteTS, "")
	wsRouteOpen(t, a, u2)

	u1.core = u1.newCore(t) // signing back in makes a new session
	wsRouteOpen(t, a, u1)
	wsRouteSameAccount(t, a, u1, n)
}

// Enterprise Grid: a Grid session and a plain session with the same team and
// user are different accounts (workspaces.Key keeps the enterprise).
func TestToastFromGridAccountIsNotActivatedOnPlainAccount(t *testing.T) {
	a := wsRouteNewApp(t)
	grid := newWsRouteAcct(t, wsRouteGridU)
	plain := newWsRouteAcct(t, wsRouteUser1)
	wsRouteCrossAccount(t, a, grid, plain, func() *desktopNote {
		wsRouteOpen(t, a, grid)
		return a.messageNote(grid.fs.ChannelIDs()[0], wsRouteTS, "")
	})
}

func TestToastFromPlainAccountIsNotActivatedOnGridAccount(t *testing.T) {
	a := wsRouteNewApp(t)
	grid := newWsRouteAcct(t, wsRouteGridU)
	plain := newWsRouteAcct(t, wsRouteUser1)
	wsRouteCrossAccount(t, a, plain, grid, func() *desktopNote {
		wsRouteOpen(t, a, plain)
		return a.messageNote(plain.fs.ChannelIDs()[0], wsRouteTS, "")
	})
}

// The same Grid account, signed in again: its toast activates.
func TestToastForSameGridAccountActivates(t *testing.T) {
	a := wsRouteNewApp(t)
	grid := newWsRouteAcct(t, wsRouteGridU)
	plain := newWsRouteAcct(t, wsRouteUser1)
	wsRouteOpen(t, a, grid)
	n := a.messageNote(grid.fs.ChannelIDs()[0], wsRouteTS, "")
	wsRouteOpen(t, a, plain)

	grid.core = grid.newCore(t)
	wsRouteOpen(t, a, grid)
	wsRouteSameAccount(t, a, grid, n)
}

// Same account, open at the time of the toast: activation works (the normal
// case, which the cross-account checks must not break).
func TestToastFromOpenAccountActivates(t *testing.T) {
	a := wsRouteNewApp(t)
	u1 := newWsRouteAcct(t, wsRouteUser1)
	wsRouteOpen(t, a, u1)
	n := a.messageNote(u1.fs.ChannelIDs()[0], wsRouteTS, "")
	wsRouteSameAccount(t, a, u1, n)
}

// Plain notifications (App.Notify and the plain note) follow the account too:
// a plain note made on one account, pressed while another is open, does
// nothing; a plain note made with no account open is never taken.
func TestPlainNotificationFollowsItsAccount(t *testing.T) {
	a := wsRouteNewApp(t)
	u1 := newWsRouteAcct(t, wsRouteUser1)
	u2 := newWsRouteAcct(t, wsRouteUser2)
	wsRouteOpen(t, a, u1)
	n := a.plainNote()
	if n.Account != wsRouteUser1.Team+"/"+wsRouteUser1.User {
		t.Fatalf("plain note's account %q, want %q", n.Account, wsRouteUser1.Team+"/"+wsRouteUser1.User)
	}
	clicked := 0
	n.Buttons = []noteButton{{Content: "OK", Do: func() { clicked++ }}}
	wsRouteOpen(t, a, u2)
	a.toastActivated(n, toastActivation{Type: "action", Index: 0})
	wsRouteSettle(a, 100*time.Millisecond)
	if clicked != 0 {
		t.Errorf("a plain note of user1 pressed under user2 ran its button %d time(s), want none", clicked)
	}

	// no account open at all: the note is taken for no account
	none := wsRouteNewApp(t)
	orphan := none.plainNote()
	if orphan.Account != "" {
		t.Errorf("a plain note with no account open has account %q, want \"\"", orphan.Account)
	}
	clicked = 0
	orphan.Buttons = []noteButton{{Content: "OK", Do: func() { clicked++ }}}
	none.toastActivated(orphan, toastActivation{Type: "action", Index: 0})
	if clicked != 0 {
		t.Errorf("a plain note with no account open ran its button %d time(s), want none", clicked)
	}

	// back on its own account, the plain note works
	ran := 0
	n.Buttons = []noteButton{{Content: "OK", Do: func() { ran++ }}}
	u1.core = u1.newCore(t)
	wsRouteOpen(t, a, u1)
	a.toastActivated(n, toastActivation{Type: "action", Index: 0})
	wsRouteSettle(a, 100*time.Millisecond)
	if ran != 1 {
		t.Errorf("the plain note of user1 under user1 ran its button %d time(s), want 1", ran)
	}
}

// Every toast records the account it was made for, and it's the workspaces
// key: enterprise, team and user, with no token or cookie.
func TestToastsCarryTheAccountKey(t *testing.T) {
	a := wsRouteNewApp(t)
	grid := newWsRouteAcct(t, wsRouteGridU)
	wsRouteOpen(t, a, grid)
	const gridKey = wsRouteGrid + "/" + wsRouteTeam + "/U0ROUTE001"
	if got := workspaces.Key(grid.core.C.Creds); got != gridKey {
		t.Fatalf("workspaces.Key of the Grid session = %q, want %q", got, gridKey)
	}
	ch := grid.fs.ChannelIDs()[0]
	notes := map[string]*desktopNote{
		"message": a.messageNote(ch, wsRouteTS, ""),
		"plain":   a.plainNote(),
		"huddle":  a.huddleNote(huddleui.Notification{Channel: ch, Title: "Huddle"}),
		"saved":   a.savedNote(&core.SavedItem{ItemType: "message", Channel: ch, TS: wsRouteTS}),
	}
	for kind, n := range notes {
		if n.Account != gridKey {
			t.Errorf("%s note's account %q, want %q", kind, n.Account, gridKey)
		}
		if strings.Contains(n.Account, fakeslack.TeamToken) || strings.Contains(n.Account, fakeslack.OrgToken) || strings.Contains(n.Account, "xoxd") {
			t.Errorf("%s note's account %q holds a secret", kind, n.Account)
		}
	}

	// a session with no user can't name its account: its toasts are taken
	// for no account
	noUser := newWsRouteAcct(t, wsRouteIdent{Team: wsRouteTeam})
	wsRouteOpen(t, a, noUser)
	if got := a.messageNote(ch, wsRouteTS, "").Account; got != "" {
		t.Errorf("a session with no user gave its toast account %q, want \"\"", got)
	}
}
