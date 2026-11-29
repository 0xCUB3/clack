package ui

import (
	"testing"

	"gioui.org/io/key"

	"github.com/some-du6e/clack/internal/ui/shortcut"
)

// wsShortcutRig is an App with the workspace handlers wired: list is the
// saved set in the order the caller returns it, cur the open session's key,
// and got the ids requestSwitch asked switchTo for.
type wsShortcutRig struct {
	a   *App
	got []string
}

func newWsShortcutRig(list []Workspace, cur string) *wsShortcutRig {
	r := &wsShortcutRig{a: &App{}}
	r.a.SetWorkspaceHandlers(
		func() []Workspace { return list },
		nil,
		func(id string) { r.got = append(r.got, id) },
	)
	r.a.SetCurrentWorkspaceID(func() string { return cur })
	return r
}

// press runs the binding registered for name and mods, as process does
// after an exact modifier match.
func (r *wsShortcutRig) press(t *testing.T, name key.Name, mods key.Modifiers) {
	t.Helper()
	for _, b := range r.a.defaultShortcuts().list {
		if b.name == name && b.mods == mods {
			b.do(r.a)
			return
		}
	}
	t.Fatalf("no binding for %q with %v", name, mods)
}

// digit presses Mod+n.
func (r *wsShortcutRig) digit(t *testing.T, n int) {
	t.Helper()
	r.press(t, key.Name(itoa(n)), shortcut.Mod())
}

// tab presses Ctrl+Tab (back is false) or Ctrl+Shift+Tab (back is true).
func (r *wsShortcutRig) tab(t *testing.T, back bool) {
	t.Helper()
	mods := key.ModCtrl
	if back {
		mods |= key.ModShift
	}
	r.press(t, key.NameTab, mods)
}

// wsTestList returns n saved workspaces with IDs T1..Tn.
func wsTestList(n int) []Workspace {
	var out []Workspace
	for i := 1; i <= n; i++ {
		out = append(out, Workspace{ID: "T" + itoa(i), Name: "Workspace " + itoa(i)})
	}
	return out
}

func wantSwitches(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: switchTo asked for %v, want %v", what, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: switchTo asked for %v, want %v", what, got, want)
		}
	}
}

// The bindings exist with exactly the modifiers process matches on: Mod+1..9
// and Ctrl+Tab / Ctrl+Shift+Tab, each bound once, and Mod+0 still zooms.
func TestWorkspaceShortcutsBound(t *testing.T) {
	s := (&App{}).defaultShortcuts()
	count := func(name key.Name, mods key.Modifiers) int {
		n := 0
		for _, b := range s.list {
			if b.name == name && b.mods == mods {
				n++
			}
		}
		return n
	}
	for i := 1; i <= 9; i++ {
		if n := count(key.Name(itoa(i)), shortcut.Mod()); n != 1 {
			t.Errorf("Mod+%d bound %d times, want once", i, n)
		}
	}
	if n := count(key.NameTab, key.ModCtrl); n != 1 {
		t.Errorf("Ctrl+Tab bound %d times, want once", n)
	}
	if n := count(key.NameTab, key.ModCtrl|key.ModShift); n != 1 {
		t.Errorf("Ctrl+Shift+Tab bound %d times, want once", n)
	}
	if n := count("0", shortcut.Mod()); n != 1 {
		t.Errorf("Mod+0 bound %d times, want the zoom reset", n)
	}
	// nothing else claims Ctrl+Tab either way, or a plain Tab
	if n := count(key.NameTab, 0); n != 0 {
		t.Errorf("plain Tab is bound %d times", n)
	}
}

// Mod+1..9 take the first nine saved workspaces in list order.
func TestWorkspaceDigitsPickByPosition(t *testing.T) {
	list := wsTestList(10)
	list = append(list[2:], list[:2]...) // T3..T10, T1, T2: the caller's order
	r := newWsShortcutRig(list, "")
	for d := 1; d <= 9; d++ {
		r.digit(t, d)
	}
	var want []string
	for _, w := range list[:9] {
		want = append(want, w.ID)
	}
	wantSwitches(t, "Mod+1..9 with ten saved", r.got, want...)
}

// The open workspace is never asked for again, and an unknown position asks
// for nothing.
func TestWorkspaceDigitSameAndPastEnd(t *testing.T) {
	r := newWsShortcutRig(wsTestList(3), "T2")
	r.digit(t, 2) // already open
	r.digit(t, 4) // only three saved
	r.digit(t, 9)
	wantSwitches(t, "Mod+2 open, Mod+4 and Mod+9 past the end", r.got)

	r.digit(t, 3)
	wantSwitches(t, "Mod+3", r.got, "T3")
}

// No saved workspace (nil or empty list) or no switchTo: nothing happens and
// nothing panics.
func TestWorkspaceShortcutsWithoutSavedWorkspaces(t *testing.T) {
	for _, list := range [][]Workspace{nil, {}} {
		r := newWsShortcutRig(list, "")
		r.digit(t, 1)
		r.tab(t, false)
		r.tab(t, true)
		wantSwitches(t, "no saved workspace", r.got)
	}

	r := &wsShortcutRig{a: &App{}}
	r.a.SetWorkspaceHandlers(func() []Workspace { return wsTestList(2) }, nil, nil)
	r.digit(t, 1)
	r.tab(t, false)
	wantSwitches(t, "no switchTo handler", r.got)

	// no list handler at all
	bare := &wsShortcutRig{a: &App{}}
	bare.digit(t, 1)
	bare.tab(t, false)
	wantSwitches(t, "no list handler", bare.got)
}

// While a sign-in or a switch is in progress the shortcuts ask for nothing.
func TestWorkspaceShortcutsWhileBusy(t *testing.T) {
	for _, set := range []func(*loginScreen){
		func(l *loginScreen) { l.switching = true },
		func(l *loginScreen) { l.busy = true },
	} {
		r := newWsShortcutRig(wsTestList(3), "T1")
		r.a.login = newLoginScreen()
		set(r.a.login)
		r.digit(t, 2)
		r.tab(t, false)
		r.tab(t, true)
		wantSwitches(t, "while busy", r.got)
	}
}

// Ctrl+Tab goes to the next saved workspace and Ctrl+Shift+Tab to the
// previous one, wrapping at both ends.
func TestWorkspaceCycle(t *testing.T) {
	list := wsTestList(3)
	cases := []struct {
		name string
		cur  string
		back bool
		want string
	}{
		{"next", "T1", false, "T2"},
		{"next from middle", "T2", false, "T3"},
		{"next wraps", "T3", false, "T1"},
		{"previous", "T2", true, "T1"},
		{"previous wraps", "T1", true, "T3"},
	}
	for _, c := range cases {
		r := newWsShortcutRig(list, c.cur)
		r.tab(t, c.back)
		wantSwitches(t, c.name, r.got, c.want)
	}
}

// With no open workspace in the list, next starts at the first and previous
// at the last. The open one is only ever a no-op through requestSwitch.
func TestWorkspaceCycleFromUnsavedOrNoSession(t *testing.T) {
	list := wsTestList(3)
	for _, cur := range []string{"", "T9"} {
		r := newWsShortcutRig(list, cur)
		r.tab(t, false)
		wantSwitches(t, "next from "+cur, r.got, "T1")

		r = newWsShortcutRig(list, cur)
		r.tab(t, true)
		wantSwitches(t, "previous from "+cur, r.got, "T3")
	}
}

// One saved workspace, and it is the open one: Ctrl+Tab in either direction
// asks for nothing. With no session open, it asks for that one.
func TestWorkspaceCycleSingle(t *testing.T) {
	one := wsTestList(1)
	r := newWsShortcutRig(one, "T1")
	r.tab(t, false)
	r.tab(t, true)
	wantSwitches(t, "one workspace, open", r.got)

	r = newWsShortcutRig(one, "")
	r.tab(t, false)
	wantSwitches(t, "one workspace, none open", r.got, "T1")
}

// The cycle follows the list the caller returns, not the order the ids sort in.
func TestWorkspaceCycleFollowsListOrder(t *testing.T) {
	list := []Workspace{{ID: "T9", Name: "a"}, {ID: "T1", Name: "b"}, {ID: "T5", Name: "c"}}
	r := newWsShortcutRig(list, "T9")
	r.tab(t, false)
	wantSwitches(t, "next from T9", r.got, "T1")
}

// Mod+Shift+[ / Mod+Shift+] (and shifted "{" / "}" reported on macOS) cycle
// previous / next workspace, and Mod+Shift+S toggles the workspace switcher
// popover when workspace switching is wired.
func TestWorkspaceBracketAndSwitcherShortcuts(t *testing.T) {
	list := wsTestList(3)
	modShift := shortcut.Mod() | key.ModShift
	for _, c := range []struct {
		name key.Name
		want string
	}{
		{"[", "T1"},
		{"{", "T1"},
		{"]", "T3"},
		{"}", "T3"},
	} {
		r := newWsShortcutRig(list, "T2")
		r.press(t, c.name, modShift)
		wantSwitches(t, "Mod+Shift+"+string(c.name), r.got, c.want)
	}

	r := newWsShortcutRig(list, "T1")
	r.press(t, "S", modShift)
	if !r.a.workspaceSwitcherOpen() {
		t.Fatal("Mod+Shift+S did not open workspace switcher popover")
	}
	// Switching via Mod+2 closes the open switcher popover and asks for T2.
	r.digit(t, 2)
	if r.a.workspaceSwitcherOpen() {
		t.Error("switching via Mod+2 left the workspace switcher open")
	}
	wantSwitches(t, "Mod+2 while switcher open", r.got, "T2")
}
