package ui

import (
	"errors"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/workspaces"
)

// handoffRecorder is a SwitchHandoff fake. It records each call and returns
// the configured outcome. attached counts the Attach closures the UI ran.
type handoffRecorder struct {
	targets  []string
	lives    []*core.App
	outcome  SwitchOutcome
	err      error
	attached int
	// attach is what the Taken outcome shows (the promoted target).
	attach func()
}

func (r *handoffRecorder) install(a *App) {
	a.SetSwitchHandoff(func(target string, live *core.App) (SwitchOutcome, error) {
		r.targets = append(r.targets, target)
		r.lives = append(r.lives, live)
		if r.err != nil {
			return SwitchOutcome{}, r.err
		}
		out := r.outcome
		if out.Taken && out.Attach == nil {
			out.Attach = func() {
				r.attached++
				if r.attach != nil {
					r.attach()
				}
			}
		}
		return out, nil
	})
}

// switchCounter stands in for main's SwitchAccount.
type switchCounter struct{ got []slack.Creds }

func (s *switchCounter) install(a *App) {
	a.opts.SwitchAccount = func(c slack.Creds) { s.got = append(s.got, c) }
}

// handoffTarget is a workspace other than the fakes' default one (its key
// differs, so it is never the open workspace).
func handoffTarget(t *testing.T) slack.Creds {
	t.Helper()
	return slack.Creds{Token: "xoxc-test", Cookie: "xoxd-fake", Team: "T222", UserID: "U222"}
}

// A taken handoff: the caller's core is not stopped or released, the window
// lets go of it, the target's Attach shows it, and SwitchAccount never runs.
func TestSwitchHandoffTakenKeepsLiveCoreRunning(t *testing.T) {
	a, old, _ := themeOldSession(t)
	live := a.Core()
	t.Cleanup(func() { _ = live.Close() })
	cache := t.TempDir()
	target := handoffTarget(t)

	var h handoffRecorder
	var sw switchCounter
	h.install(a)
	sw.install(a)
	var shown *core.App
	h.outcome = SwitchOutcome{Taken: true}
	h.attach = func() {
		shown = core.New(slack.New(target), store.New(cache))
		a.Attach(shown, cache)
	}
	t.Cleanup(func() {
		if shown != nil {
			_ = shown.Close()
		}
	})

	a.switchAccount(target)

	if want := []string{workspaces.Key(target)}; len(h.targets) != 1 || h.targets[0] != want[0] {
		t.Fatalf("handoff targets %v, want %v", h.targets, want)
	}
	if h.lives[0] != live {
		t.Errorf("handoff got live core %p, want the open one %p", h.lives[0], live)
	}
	if h.attached != 1 {
		t.Errorf("Attach ran %d times, want 1", h.attached)
	}
	if len(sw.got) != 0 {
		t.Errorf("SwitchAccount ran after a taken handoff: %+v", sw.got)
	}
	if live.Released() {
		t.Error("the taken core was released by the window")
	}
	if n := len(live.Snapshot().Convs); n == 0 {
		t.Error("the taken core no longer answers: it was stopped")
	}
	if a.Core() != shown {
		t.Error("the window doesn't show the promoted target")
	}
	ran := false
	old.post(a, func() { ran = true })
	a.drain()
	if ran {
		t.Error("a callback of the released session ran on the window")
	}
}

// A refused handoff changes nothing: the open session stays, its core keeps
// running, SwitchAccount doesn't run, and the toast shows a safe user-facing
// message rather than raw Go error text.
func TestSwitchHandoffRefusalKeepsSession(t *testing.T) {
	a, old, _ := themeOldSession(t)
	live := a.Core()
	t.Cleanup(func() { _ = live.Close() })
	var h handoffRecorder
	var sw switchCounter
	h.install(a)
	sw.install(a)
	h.err = errors.New("open /secret/creds.json: permission denied")

	a.switchAccount(handoffTarget(t))

	if a.data != old || a.Core() != live {
		t.Error("a refused switch changed the open session")
	}
	if live.Released() {
		t.Error("a refused switch released the core")
	}
	if len(sw.got) != 0 {
		t.Errorf("SwitchAccount ran after a refused handoff: %+v", sw.got)
	}
	if a.toast.text != switchRefusedOpenMsg {
		t.Errorf("toast %q, want safe refusal %q", a.toast.text, switchRefusedOpenMsg)
	}
}

// Not taken (the target isn't pooled): the old switch runs, the open session
// is stopped, and SwitchAccount runs.
func TestSwitchHandoffNotTakenRunsTeardown(t *testing.T) {
	a, _, _ := themeOldSession(t)
	live := a.Core()
	var h handoffRecorder
	var sw switchCounter
	h.install(a)
	sw.install(a)

	target := handoffTarget(t)
	a.switchAccount(target)
	waitFor(t, a, "the open core to close", live.Released)

	if len(h.targets) != 1 {
		t.Fatalf("handoff ran %d times, want 1", len(h.targets))
	}
	if a.data != nil {
		t.Error("the old session is still open after a switch that wasn't taken")
	}
	if len(sw.got) != 1 || sw.got[0].Team != target.Team {
		t.Errorf("SwitchAccount got %+v, want the target", sw.got)
	}
}

// Switching to the open workspace is a reconnect: no handoff, and the route
// is kept (endSession with keepRoute).
func TestSwitchHandoffSkippedForOpenWorkspace(t *testing.T) {
	a, _, _ := themeOldSession(t)
	live := a.Core()
	var h handoffRecorder
	var sw switchCounter
	h.install(a)
	sw.install(a)

	a.switchAccount(live.C.Creds)
	waitFor(t, a, "the open core to close", live.Released)

	if len(h.targets) != 0 {
		t.Errorf("handoff ran for the open workspace: %v", h.targets)
	}
	if len(sw.got) != 1 {
		t.Errorf("SwitchAccount ran %d times, want 1", len(sw.got))
	}
}

// No open core (the sign-in card): the hook still runs, with live nil, and a
// taken outcome shows the target and clears the card.
func TestSwitchHandoffOnSignInCardWithoutCore(t *testing.T) {
	_, cache, a := fakeWorkspaceApp(t)
	a.login = nil
	a.beginSwitch("")
	var h handoffRecorder
	var sw switchCounter
	h.install(a)
	sw.install(a)
	h.outcome = SwitchOutcome{Taken: true}
	target := handoffTarget(t)
	h.attach = func() {
		c := core.New(slack.New(target), store.New(cache))
		t.Cleanup(func() { _ = c.Close() })
		a.Attach(c, cache)
	}

	a.switchAccount(target)

	if len(h.lives) != 1 || h.lives[0] != nil {
		t.Fatalf("handoff live core %v, want nil on the sign-in card", h.lives)
	}
	if h.attached != 1 || a.data == nil || a.login != nil {
		t.Errorf("taken switch: attached %d, session %v, card %v; want 1, open, cleared", h.attached, a.data != nil, a.login != nil)
	}
	if len(sw.got) != 0 {
		t.Errorf("SwitchAccount ran after a taken handoff: %+v", sw.got)
	}
}

// A refused switch from the sign-in card keeps the card and shows the error on
// it, since no session is open to fall back to.
func TestSwitchHandoffRefusalOnSignInCard(t *testing.T) {
	_, _, a := fakeWorkspaceApp(t)
	a.login = nil
	a.beginSwitch("")
	var h handoffRecorder
	h.install(a)
	var sw switchCounter
	sw.install(a)
	h.err = errors.New("internal store error: /secret/workspaces.json")

	a.switchAccount(handoffTarget(t))
	waitFor(t, a, "the card error", func() bool { return a.login != nil && a.login.err == switchRefusedSignInMsg })

	if a.login == nil || a.login.err != switchRefusedSignInMsg || a.login.switching {
		t.Errorf("card after refusal: want the safe error %q and no opening state (got %q, card up: %v)", switchRefusedSignInMsg, a.login.err, a.login != nil)
	}
}

// A switch while the open workspace is still starting is refused before the
// hook runs, and the session stays.
func TestSwitchHandoffRefusesWhileStarting(t *testing.T) {
	a, old, _ := themeOldSession(t)
	live := a.Core()
	t.Cleanup(func() { _ = live.Close() })
	booted := old.booted
	old.booted = time.Time{}
	t.Cleanup(func() { old.booted = booted })
	var h handoffRecorder
	var sw switchCounter
	h.install(a)
	sw.install(a)

	a.switchAccount(handoffTarget(t))

	if len(h.targets) != 0 {
		t.Errorf("handoff ran while the workspace was starting")
	}
	if a.data != old || len(sw.got) != 0 {
		t.Error("a switch during startup changed the session")
	}
	if a.toast.text != switchBootingMsg {
		t.Errorf("toast %q, want the startup refusal %q", a.toast.text, switchBootingMsg)
	}
}

// Without a hook the switch is the same as before the hook existed.
func TestSwitchWithoutHandoffTearsDown(t *testing.T) {
	a, _, _ := themeOldSession(t)
	live := a.Core()
	var sw switchCounter
	sw.install(a)

	a.switchAccount(handoffTarget(t))
	waitFor(t, a, "the open core to close", live.Released)

	if a.data != nil || len(sw.got) != 1 {
		t.Errorf("no hook: session %v, SwitchAccount %d calls; want closed and 1", a.data != nil, len(sw.got))
	}
}
