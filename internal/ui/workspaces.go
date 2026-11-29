package ui

import (
	"image"
	"time"

	"gioui.org/widget"
	"github.com/some-du6e/clack/internal/slack"

	"github.com/some-du6e/clack/internal/ui/popups"
	"github.com/some-du6e/clack/internal/ui/shortcut"
)

// Workspace is one workspace the user has signed in to on this device, as
// the switcher lists it. ID is the workspace's key (workspaces.Key: the
// same ID the caller's store uses). Name is its display title, Domain its
// Slack host (e.g. mercor.enterprise.slack.com), and Icon its image URL.
type Workspace struct {
	ID, Name, Domain, Icon string
}

// switchTimeout is how long a switch may stay "Opening…" before the card
// gives up and says so. Main signals success by Attach, failure by
// SwitchWorkspaceFailed; the timeout covers a caller that does neither.
const switchTimeout = 60 * time.Second

// workspaceState is the caller's side of the switcher (the setters below)
// plus the rail switcher popover state.
type workspaceState struct {
	list     func() []Workspace
	add      func()
	switchTo func(id string)
	current  func() string
	switcher *popups.Menu    // open rail workspace switcher popover, if any
	railRect image.Rectangle // last laid-out top-left rail workspace icon rect
}

// SetWorkspaceHandlers wires the workspace switcher to the caller (cmd/clack:
// the saved credentials). Each may be nil.
//
//   - list returns the workspaces saved on this device. It is read when the
//     sign-in card shows and when the team menu opens. Nothing is signed in
//     from it by itself: the user picks one.
//   - add is called when the sign-in card opens to add a workspace, before
//     it shows. The next successful sign-in is a new workspace: store it
//     beside the others, don't replace them.
//   - switchTo is called on the UI goroutine with the key of the workspace
//     the user picked (the card's choice, the team menu, or Back). It must
//     not block: load that workspace's credentials off the UI goroutine,
//     then call SwitchWorkspace. If that can't happen, call
//     SwitchWorkspaceFailed.
func (a *App) SetWorkspaceHandlers(list func() []Workspace, add func(), switchTo func(string)) {
	a.ws.list, a.ws.add, a.ws.switchTo = list, add, switchTo
}

// SetCurrentWorkspaceID sets how the UI learns the open session's key: the
// caller returns workspaces.Key of the active credentials, "" when no
// session is open. The UI doesn't derive it from Slack's snapshot (that
// can be empty or stale, and on Grid it doesn't match the stored key).
// Without this, no workspace is marked open and Back is not offered.
func (a *App) SetCurrentWorkspaceID(current func() string) { a.ws.current = current }

// BeginAddWorkspace shows the sign-in card to add another workspace. It ends
// the open session the way Sign out does (showLogin), so Back reconnects the
// workspace it came from through switchTo. The card's sign-in rules stay the
// same, and a sign-in link from outside Clack is not used while this card is
// up (see SignInWithLink). Safe from any goroutine.
func (a *App) BeginAddWorkspace() {
	a.Post(func() {
		if a.opts.Login == nil {
			a.Toast("Adding a workspace isn't available here.")
			return
		}
		if a.login != nil {
			return // already on the sign-in card
		}
		from, name := a.currentWorkspaceID(), a.teamName()
		if a.ws.add != nil {
			a.ws.add()
		}
		a.showLogin()
		if l := a.login; l != nil {
			l.adding = true
			if from != "" {
				l.backTo, l.backName = from, name
			}
		}
		a.Invalidate()
	})
}

// SwitchWorkspace signs in with c: the caller's step after switchTo has
// loaded that workspace's credentials. It shows the card as "Opening…" and
// runs switchAccount, which tears the open session down and calls the
// caller's SwitchAccount. Success is Attach, which clears the card. Empty
// credentials show the sign-in card. Safe from any goroutine.
func (a *App) SwitchWorkspace(c slack.Creds) {
	a.Post(func() {
		a.beginSwitch("")
		a.switchAccount(c)
	})
}

// SwitchWorkspaceFailed tells the UI a switch didn't finish (credentials that
// won't load or save, a build error, a Slack refusal). Safe from any
// goroutine. msg should say the outcome: "Couldn't open Acme. Still signed
// in to Hack Club." when the previous session was restored, or what the user
// can do next. It is always shown as a toast, so it survives the card going
// (a restored session's Attach clears the card). While the card shows
// "Opening…", msg also replaces that line until the user acts.
func (a *App) SwitchWorkspaceFailed(msg string) {
	a.Post(func() {
		a.bgs.pendingNav = nil
		if l := a.login; l != nil && l.switching {
			l.switching, l.switchName, l.switchAt = false, "", time.Time{}
			l.err = msg
		}
		a.Toast(msg)
	})
}

// beginSwitch marks the card as opening a workspace (name, may be ""). It
// creates the card when there is none.
func (a *App) beginSwitch(name string) {
	if a.login == nil {
		a.login = newLoginScreen()
	}
	l := a.login
	if name != "" {
		l.switchName = name // a bare SwitchWorkspace keeps the name Back or a choice gave
	}
	l.switching, l.switchAt, l.err = true, time.Time{}, ""
	l.wsLoaded = true // the choices stay as they were; the switch takes the card
	a.Invalidate()
}

// currentWorkspaceID is the open session's key (SetCurrentWorkspaceID), ""
// when none is open or the caller didn't say.
func (a *App) currentWorkspaceID() string {
	if a.ws.current == nil {
		return ""
	}
	return a.ws.current()
}

// requestSwitch asks the caller to switch to workspace key from the switcher
// or keyboard shortcut. Picking the workspace already open does nothing.
func (a *App) requestSwitch(key string) {
	a.closeWorkspaceSwitcher()
	if a.ws.switchTo == nil || key == "" || key == a.currentWorkspaceID() {
		return
	}
	a.ws.switchTo(key)
}

// chooseWorkspace is the sign-in card's choice of a saved workspace: the
// user's click, nothing automatic.
func (a *App) chooseWorkspace(w Workspace) {
	if a.ws.switchTo == nil {
		return
	}
	a.beginSwitch(w.Name)
	a.ws.switchTo(w.ID)
}

// canBackFromAdd reports whether the card can go back to the workspace it
// was opened from.
func (a *App) canBackFromAdd(l *loginScreen) bool {
	return l != nil && l.adding && !l.switching && l.backTo != "" && a.ws.switchTo != nil
}

// backFromAddWorkspace leaves the add-a-workspace card for the workspace it
// came from. The sign-in is abandoned and nothing is saved. The card shows
// "Opening…" until Attach, or until a failure says why it couldn't.
func (a *App) backFromAddWorkspace() {
	l := a.login
	if l == nil || l.busy || !a.canBackFromAdd(l) {
		return
	}
	to := l.backTo
	l.adding, l.backTo = false, ""
	a.beginSwitch(l.backName)
	l.backName = ""
	a.ws.switchTo(to)
}

// loadChoices reads the saved workspaces once for the card (the card is
// rebuilt on each sign-out or session end, so it reads them then).
func (a *App) loadChoices(l *loginScreen) {
	if l.wsLoaded {
		return
	}
	l.wsLoaded = true
	if !l.adding && a.ws.list != nil {
		l.choices = a.ws.list()
	}
	for range l.choices {
		l.choiceBtns = append(l.choiceBtns, new(widget.Clickable))
	}
}

// canOpenWorkspaceSwitcher reports whether clicking the rail workspace icon
// or pressing Mod+Shift+S should open Slack's workspace switcher popover.
func (a *App) canOpenWorkspaceSwitcher() bool {
	return a.ws.list != nil || a.opts.Login != nil
}

// workspaceSwitcherOpen reports whether the rail workspace switcher popover
// is currently visible.
func (a *App) workspaceSwitcherOpen() bool {
	if a.ws.switcher != nil && a.ws.switcher.Dismissed() {
		a.ws.switcher = nil
	}
	return a.ws.switcher != nil
}

func (a *App) closeWorkspaceSwitcher() {
	if a.ws.switcher != nil {
		a.ws.switcher.Dismiss()
		a.ws.switcher = nil
	}
}

// openWorkspaceSwitcher opens Slack's IA4 workspace switcher popover beside
// anchor (the top-left rail workspace icon).
func (a *App) openWorkspaceSwitcher(anchor image.Rectangle) {
	if !a.canOpenWorkspaceSwitcher() {
		return
	}
	if anchor.Empty() {
		anchor = a.ws.railRect
	}
	if anchor.Empty() {
		x, y, s := a.px(17), a.px(48), a.px(36)
		anchor = image.Rect(x, y, x+s, y+s)
	}
	var add func()
	if a.opts.Login != nil {
		add = a.BeginAddWorkspace
	}
	entries := a.workspaceEntriesFor(a.currentWorkspaceID())
	m := popups.NewWorkspaceSwitcher(a, anchor, entries, add)
	a.ws.switcher = m
	a.ShowOverlay(m)
}

// toggleWorkspaceSwitcher opens the rail workspace switcher popover, or closes
// it if it is already open.
func (a *App) toggleWorkspaceSwitcher(anchor image.Rectangle) {
	if a.workspaceSwitcherOpen() {
		a.closeWorkspaceSwitcher()
		a.Invalidate()
		return
	}
	a.openWorkspaceSwitcher(anchor)
}

// workspaceEntriesFor converts the saved workspace list into rich Slack IA4
// workspace switcher rows with live unread badges and Mod+1..9 hints.
func (a *App) workspaceEntriesFor(cur string) []popups.WorkspaceEntry {
	if a.ws.list == nil {
		return nil
	}
	list := a.ws.list()
	out := make([]popups.WorkspaceEntry, 0, len(list))
	for i, w := range list {
		entry := popups.WorkspaceEntry{
			ID:       w.ID,
			Name:     w.Name,
			Domain:   w.Domain,
			Icon:     w.Icon,
			Current:  w.ID == cur,
			Disabled: a.ws.switchTo == nil,
			Do:       func() { a.requestSwitch(w.ID) },
		}
		if i < 9 {
			entry.Shortcut = shortcut.Format("Mod+" + itoa(i+1))
		}
		if w.ID != cur {
			if s, ok := a.backgroundUnread(w.ID); ok {
				entry.Mentions = s.Desktop.Count
				entry.HasUnread = s.Desktop.HasUnreads || s.HomeUnread || s.DMUnread
			}
		}
		out = append(out, entry)
	}
	return out
}

// workspaceMenuRows are the team menu's switcher rows, above Invite people:
// a "Switch workspaces" submenu holding Slack's rich workspace switcher rows
// and "Add a workspace" (matching Slack IA4), or just "Add a workspace" when
// sign-in is wired without a saved list.
func (a *App) workspaceMenuRows() []popups.MenuItem {
	return a.workspaceRowsFor(a.currentWorkspaceID())
}

// workspaceRowsFor is workspaceMenuRows with the open workspace's key cur.
func (a *App) workspaceRowsFor(cur string) []popups.MenuItem {
	var add func()
	if a.opts.Login != nil {
		add = a.BeginAddWorkspace
	}
	if a.ws.list != nil {
		entries := a.workspaceEntriesFor(cur)
		sub := popups.WorkspaceSwitcherItems(a, entries, add)
		mentions, hasUnreads := a.backgroundUnreadTotals(cur)
		item := popups.MenuItem{
			Key:        "switch-workspaces",
			Label:      "Switch workspaces",
			BadgeCount: mentions,
			Sub:        sub,
		}
		if mentions == 0 && hasUnreads {
			item.Right = "•"
		}
		return []popups.MenuItem{item}
	}
	if add != nil {
		return popups.WorkspaceSwitcherItems(a, nil, add)
	}
	return nil
}
