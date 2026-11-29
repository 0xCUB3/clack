package ui

import (
	"image"
	"io"
	"strings"

	"gioui.org/io/clipboard"
	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/layout"
	"gioui.org/op/clip"

	"github.com/some-du6e/clack/internal/ui/composer"
	"github.com/some-du6e/clack/internal/ui/shortcut"
	"github.com/some-du6e/clack/internal/ui/slackc"
)

// keyBinding is one global key binding.
type keyBinding struct {
	name key.Name
	mods key.Modifiers
	desc string
	do   func(a *App)
}

// shortcuts is the global shortcut registry. Feature packages register more
// via (*App).RegisterShortcut.
type shortcuts struct {
	list []keyBinding
	tag  int
}

// RegisterShortcut adds a global binding (e.g. "Mod+Shift+K": ⇧⌘K on
// macOS, Ctrl+Shift+K elsewhere; see internal/ui/shortcut). Bindings are
// matched when no focused widget consumes the key. shortcut.Format(combo)
// is its hint.
func (a *App) RegisterShortcut(combo, desc string, do func()) {
	n, m := parseCombo(combo)
	a.keys.list = append(a.keys.list, keyBinding{name: n, mods: m, desc: desc, do: func(*App) { do() }})
}

// parseCombo binds a combo in internal/ui/shortcut's syntax: Mod is ⌘
// on macOS and Ctrl elsewhere, Ctrl the Control key, Alt Option.
func parseCombo(s string) (key.Name, key.Modifiers) { return shortcut.Parse(s) }

func (a *App) defaultShortcuts() *shortcuts {
	s := &shortcuts{}
	add := func(combo, desc string, do func(a *App)) {
		n, m := parseCombo(combo)
		s.list = append(s.list, keyBinding{name: n, mods: m, desc: desc, do: do})
	}
	add("Mod+K", "Jump to a conversation", func(a *App) { a.openSwitcher() })
	add("Mod+T", "Jump to a conversation", func(a *App) { a.openSwitcher() })
	add("Mod+G", "Search", func(a *App) { a.openSearch("") })
	add("Mod+F", "Search in conversation", func(a *App) { a.findInConversation() })
	add("Mod+J", "Jump to the first unread reply", func(a *App) { a.threadJumpUnread() })
	// Slack's "View all downloads" (the shortcuts list's Navigation):
	// openDownloadsModal, the desktop's Downloads
	add("Mod+Shift+J", "View all downloads", func(a *App) { a.openDownloadsModal() })
	add("Mod+Shift+A", "All unreads", func(a *App) { a.Navigate("unreads") })
	add("Mod+Shift+T", "Threads", func(a *App) { a.Navigate("threads") })
	add("Mod+Shift+K", "DMs", func(a *App) { a.Navigate("dms") })
	add("Mod+Shift+M", "Activity", func(a *App) { a.Navigate("activity") })
	// Slack IA4 binds Mod+Shift+S to Open workspace switcher when multiple
	// workspaces / switcher are available; fall back to Later otherwise.
	add("Mod+Shift+S", "Open workspace switcher", func(a *App) {
		if a.canOpenWorkspaceSwitcher() {
			a.toggleWorkspaceSwitcher(image.Rectangle{})
			return
		}
		a.Navigate("later")
	})
	add("Mod+Shift+E", "People & user groups", func(a *App) { a.Navigate(peopleRoute) })
	add("Mod+Shift+L", "Channel browser", func(a *App) { a.Navigate(channelsRoute) })
	add("Mod+Shift+D", "Toggle sidebar", func(a *App) {
		if !a.bbmOn() { // PG1Q: menuitem-toggle-sidebar ignored in the simplified layout
			a.toggleSidebar()
		}
	})
	// Slack's mod+shift+y (PG1Q): openCustomStatusDialog({fromKeyboardShortcut:
	// true}), the "Set a status" dialog. Slack has no dark mode shortcut.
	add("Mod+Shift+Y", "Set a status", func(a *App) { a.openStatusFromShortcut() })
	// Slack's mod+shift+h (menuitem-huddle-action): "Toggle huddles start / stop"
	add("Mod+Shift+H", "Toggle huddle", func(a *App) { a.toggleHuddle() })
	add("Mod+N", "Compose", func(a *App) { a.compose() })
	add("Mod+Shift+N", "New canvas", func(a *App) { a.CreateCanvas() }) // the Create menu's Canvas hint
	add("Mod+,", "Preferences", func(a *App) { a.openPrefs() })
	add("Mod+.", "Toggle the right pane", func(a *App) {
		if a.activityTab() && a.secondary.open() {
			// the Activity tab's mod+. (N8Zu): close the item beside the inbox
			a.CloseSecondary()
			return
		}
		a.toggleSecondary()
	})
	add("Mod+/", "Keyboard shortcuts", func(a *App) { a.toggleKeyboardShortcuts() }) // shortcuts_pane.go
	// Slack's zoom (View > Actual Size, Zoom In, Zoom Out): Cmd/Ctrl with
	// 0, = or + (shifted or not, by keyboard), -.
	mod := shortcut.Mod()
	add("Mod+0", "Actual size", func(a *App) { a.zoom(0) })
	for _, z := range []struct {
		name key.Name
		mods key.Modifiers
		d    int
	}{
		{"=", mod, 1}, {"+", mod, 1}, {"+", mod | key.ModShift, 1},
		{"-", mod, -1},
	} {
		d := z.d
		s.list = append(s.list, keyBinding{name: z.name, mods: z.mods, desc: "Zoom", do: func(a *App) { a.zoom(d) }})
	}
	// Slack's "A specific workspace" (Mod+1-9) takes the first nine saved
	// workspaces in the switcher's order. Next / Previous workspace are Ctrl+Tab
	// and Ctrl+Shift+Tab, spelled with key.ModCtrl as navBindings does (a
	// literal "Ctrl+" string would need shortcut.Format).
	for i := 1; i <= 9; i++ {
		n := i - 1
		add("Mod+"+itoa(i), "Switch to workspace "+itoa(i), func(a *App) { a.switchWorkspaceAt(n) })
	}
	s.list = append(s.list,
		keyBinding{name: key.NameTab, mods: key.ModCtrl, desc: "Next workspace", do: func(a *App) { a.cycleWorkspace(1) }},
		keyBinding{name: key.NameTab, mods: key.ModCtrl | key.ModShift, desc: "Previous workspace", do: func(a *App) { a.cycleWorkspace(-1) }},
		// Slack Desktop / macOS tab-switch convention: Mod+Shift+[ / Mod+Shift+]
		// (charactersIgnoringModifiers reports "{" / "}" when Shift is held on macOS).
		keyBinding{name: "[", mods: mod | key.ModShift, desc: "Previous workspace", do: func(a *App) { a.cycleWorkspace(-1) }},
		keyBinding{name: "{", mods: mod | key.ModShift, desc: "Previous workspace", do: func(a *App) { a.cycleWorkspace(-1) }},
		keyBinding{name: "]", mods: mod | key.ModShift, desc: "Next workspace", do: func(a *App) { a.cycleWorkspace(1) }},
		keyBinding{name: "}", mods: mod | key.ModShift, desc: "Next workspace", do: func(a *App) { a.cycleWorkspace(1) }},
	)
	for _, b := range navBindings(shortcut.GOOS) {
		desc, dir := "Back", b.dir
		if dir > 0 {
			desc = "Forward"
		}
		s.list = append(s.list, keyBinding{name: b.name, mods: b.mods, desc: desc, do: func(a *App) { a.navigate(dir) }})
	}
	// on the Activity tab they're the inbox's (activityStep)
	add("Alt+Up", "Previous conversation", func(a *App) {
		if !a.activityStep(-1, false) {
			a.stepConv(-1, false)
		}
	})
	add("Alt+Down", "Next conversation", func(a *App) {
		if !a.activityStep(1, false) {
			a.stepConv(1, false)
		}
	})
	add("Alt+Shift+Up", "Previous unread", func(a *App) {
		if !a.activityStep(-1, true) {
			a.stepConv(-1, true)
		}
	})
	add("Alt+Shift+Down", "Next unread", func(a *App) {
		if !a.activityStep(1, true) {
			a.stepConv(1, true)
		}
	})
	add("Esc", "Close / mark as read", func(a *App) {
		if a.dismissTop() {
			return
		}
		if a.splitEscape() { // the split view has the focus (split.go)
			return
		}
		if a.threadEsc() { // the thread pane's: mark it read, else close it (secondary.go)
			return
		}
		if a.activityTab() && a.secondary.open() && !a.secondary.keyFocus {
			// the Activity tab's esc (N8Zu ClientKeyboardShortcutsActivity):
			// the item beside the inbox closes
			a.CloseSecondary()
			return
		}
		// the Unreads page's Esc (UnreadsList onMarkReadKeyCommand, a
		// global key command there)
		if v, ok := a.views[a.router.Current()].(interface{ MarkActiveRead() bool }); ok && v.MarkActiveRead() {
			return
		}
		if ch := a.router.Current().Channel(); ch != "" {
			a.markRead(ch)
		}
	})
	add("Shift+Esc", "Mark all as read", func(a *App) { a.confirmMarkAllRead() })
	return s
}

// process registers the root key handler and dispatches matched shortcuts.
// It runs first in the frame, so the shortcuts win over widgets, as
// before. Keys for plugins' window/document listeners go through
// processGlobal at the end of the frame instead.
func (s *shortcuts) process(gtx layout.Context, a *App) {
	// The root tag covers the whole window so unfocused keys reach it.
	area := clip.Rect{Max: gtx.Constraints.Max}.Push(gtx.Ops)
	event.Op(gtx.Ops, &s.tag)
	area.Pop()
	filters := make([]event.Filter, 0, len(s.list))
	// a focused widget that handles plain Escape itself (shortcut.OwnEscape)
	// keeps it from "Close / mark as read"
	escOwned := false
	for _, t := range shortcut.TakeEscapeOwners() {
		if gtx.Focused(t) {
			escOwned = true
		}
	}
	// with the focus in a plugin's layer (a kit Popover, a plugin's
	// dialog) its focused element gets Escape first, as in the DOM (a
	// plugin's input sends it to JS, whose listeners can stop it): none of
	// the Escape bindings take it, and what nothing stopped goes on to the
	// layer at the end of the frame (slackc layers.go)
	pluginEsc := slackc.EscapeToFocus(gtx)
	// a modal dialog makes the page inert (its keys go to it), and so does
	// a replayed introduction (intro.go)
	if !slackc.ModalOpen() && a.intro == nil {
		var compEd *composer.Editor // the column's focused composer, on the Activity tab
		activity := a.activityTab()
		if activity {
			compEd = a.secComposerEd(gtx)
		}
		for _, sc := range s.list {
			if sc.name == key.NameEscape && (pluginEsc || escOwned && sc.mods == 0) {
				continue
			}
			if activity && sc.mods&key.ModAlt != 0 && (sc.name == key.NameUpArrow || sc.name == key.NameDownArrow) &&
				!composerEdgeOK(compEd, sc.name == key.NameUpArrow) {
				// the composer's own: text before / after the caret that way
				// (ddmY cannotMovePrevious / cannotMoveNext)
				continue
			}
			filters = append(filters, key.Filter{Name: sc.name, Required: sc.mods, Optional: 0})
		}
	}
	globalKeys := slackc.WantsGlobal("keydown") || slackc.WantsGlobal("keyup")
	a.secondary.keyFocus = a.threadPaneFocused(gtx) || a.threadListFocused(gtx) || a.secChannelFocused(gtx) // for the pane's Escape
	a.secondary.findFocus = a.threadFindFocused(gtx)
	a.noteFocusedContainer(gtx) // focus_container.go
	for {
		e, ok := gtx.Event(filters...)
		if !ok {
			break
		}
		ke, ok := e.(key.Event)
		if !ok {
			continue
		}
		if globalKeys {
			forwardKey(ke)
		}
		if ke.State != key.Press {
			continue
		}
		// a plugin's layer it goes on to (one opened over the shell's, or
		// from inside one) closes first; else the binding, as always
		if slackc.EscapeToLayer(gtx, ke, globalKeys) {
			a.Invalidate()
			continue
		}
		for _, sc := range s.list {
			if sc.name == ke.Name && sc.mods == ke.Modifiers {
				sc.do(a)
				a.Invalidate()
				break
			}
		}
	}
	if a.clipboard != "" {
		gtx.Execute(clipboard.WriteCmd{Type: "application/text", Data: io.NopCloser(strings.NewReader(a.clipboard))})
		a.clipboard = ""
	}
}

// escape runs the Escape binding for ke (Close / mark as read, Shift+Esc)
// as process does: slackc's ShellEscape, for an Escape the shell left to
// a plugin's layer that had closed by the end of the frame. Plain Escape
// stays the focused widget's if it owns it (a composer on a quote line,
// a list cell's editor), as in process; that includes the one the closed
// layer gave the focus back to.
func (s *shortcuts) escape(gtx layout.Context, a *App, ke key.Event) {
	if slackc.ModalOpen() || a.intro != nil {
		return
	}
	if ke.Modifiers == 0 {
		if f := slackc.FocusTarget(gtx); f != nil && shortcut.OwnsEscape(f) {
			return
		}
	}
	for _, sc := range s.list {
		if sc.name == ke.Name && sc.mods == ke.Modifiers {
			sc.do(a)
			a.Invalidate()
			return
		}
	}
}

// processGlobal hands plugins with window/document key listeners
// (StreamerMode, ChatTabs) the keys no widget claimed; free while none
// listens. It must run after everything else in the frame: Gio gives a
// key event to the first Event call whose filters match, and the empty
// Name matches every key, so asked any earlier it took the focused
// composer's Enter (no send, no send checks: HaikuWarning never asked)
// and every other key a widget handles.
func (s *shortcuts) processGlobal(gtx layout.Context) {
	if !slackc.WantsGlobal("keydown") && !slackc.WantsGlobal("keyup") {
		return
	}
	f := key.Filter{Optional: key.ModCtrl | key.ModShift | key.ModAlt | key.ModSuper | key.ModCommand}
	for {
		e, ok := gtx.Event(f)
		if !ok {
			break
		}
		if ke, ok := e.(key.Event); ok {
			forwardKey(ke)
		}
	}
}

func forwardKey(ke key.Event) {
	if ke.State == key.Press {
		slackc.GlobalKey("keydown", ke)
	} else {
		slackc.GlobalKey("keyup", ke)
	}
}

// copyText puts text on the system clipboard at the next frame.
func (a *App) copyText(s string) {
	a.clipboard = s
	a.Invalidate()
}

// stepConv moves to the previous/next sidebar conversation (Alt+↑/↓), or
// unread conversation when unreadOnly.
func (a *App) stepConv(dir int, unreadOnly bool) {
	if a.bbmNoListKeys() { // N8Zu: not while the list fills the simplified layout
		return
	}
	cur := a.router.Current().Channel()
	var ids []string
	for _, r := range a.sidebar.rows {
		if r.kind == sbConv {
			ids = append(ids, r.key)
		}
	}
	if len(ids) == 0 {
		return
	}
	idx := -1
	for i, id := range ids {
		if id == cur {
			idx = i
			break
		}
	}
	m := a.model()
	for step := 1; step <= len(ids); step++ {
		j := idx + dir*step
		if idx < 0 && dir < 0 {
			j = len(ids) - step
		}
		if j < 0 || j >= len(ids) {
			return
		}
		if c := m.conv(ids[j]); !unreadOnly || (c != nil && c.Unread) {
			a.Navigate("c/" + ids[j])
			return
		}
	}
}

// threadJumpUnread is Mod+J with the key focus in the thread pane (its
// reply input or find bar): ThreadsFlexpane's onKeyDown jumps to the
// thread's first unread reply (messages.ThreadView.JumpToUnread).
func (a *App) threadJumpUnread() {
	s := &a.secondary
	if s.kind != secThread || !s.open() || !(s.keyFocus || s.findFocus) {
		return
	}
	if c := a.convos[s.channel+"/"+s.ts]; c != nil {
		if j, ok := c.list.(interface{ JumpToUnread() bool }); ok {
			j.JumpToUnread()
		}
	}
}

// shortcutWorkspaces is the saved workspaces in the switcher's order, or nil
// while the caller lists none or a sign-in or switch is already in progress
// (a second switch would race the first).
func (a *App) shortcutWorkspaces() []Workspace {
	if a.ws.list == nil {
		return nil
	}
	if l := a.login; l != nil && (l.switching || l.busy) {
		return nil
	}
	return a.ws.list()
}

// switchWorkspaceAt asks for the i-th saved workspace (0-based) through
// requestSwitch, which ignores the open one. Nothing happens past the end.
func (a *App) switchWorkspaceAt(i int) {
	ws := a.shortcutWorkspaces()
	if i < 0 || i >= len(ws) {
		return
	}
	a.requestSwitch(ws[i].ID)
}

// cycleWorkspace asks for the saved workspace dir steps from the open one
// (+1 next, -1 previous), wrapping at the ends. With no open workspace in the
// list, next is the first and previous is the last. A single workspace is the
// open one, so requestSwitch does nothing.
func (a *App) cycleWorkspace(dir int) {
	ws := a.shortcutWorkspaces()
	n := len(ws)
	if n == 0 {
		return
	}
	cur := a.currentWorkspaceID()
	at := -1
	for i, w := range ws {
		if cur != "" && w.ID == cur {
			at = i
			break
		}
	}
	var next int
	switch {
	case at >= 0:
		next = (at + dir + n) % n
	case dir > 0:
		next = 0
	default:
		next = n - 1
	}
	a.requestSwitch(ws[next].ID)
}
