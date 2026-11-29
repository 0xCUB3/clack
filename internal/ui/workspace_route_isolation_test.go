package ui

import (
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/fakeslack"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
)

// A channel of the account being left. The new account's workspace has no
// such channel, so any request for it from the new session is the bug.
const wsOldChannel = "C0OLDACCT1"

// seenChannel records which requests named wsOldChannel.
type seenChannel struct {
	mu    sync.Mutex
	hits  []string
	calls []string
}

func (s *seenChannel) hook(method string, f url.Values) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, method)
	for _, k := range []string{"channel", "channel_id"} {
		if f.Get(k) == wsOldChannel {
			s.hits = append(s.hits, method)
		}
	}
	return nil, false // fall through to the fake's own answer
}

func (s *seenChannel) snapshot() (hits, calls []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.hits...), append([]string(nil), s.calls...)
}

// Switching accounts must not carry the old account's open route or
// secondary pane into the new account's session: the new backend's start
// reads the router's channel and would request it from the new workspace.
func TestAccountSwitchDropsOldWorkspaceRoute(t *testing.T) {
	fsOld, cacheOld, a := fakeWorkspaceApp(t)
	fsNew, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fsNew.Close() })
	cacheNew := t.TempDir()

	// The old account is open on a channel, with a thread beside it.
	a.Attach(core.New(slack.New(fsOld.Creds()), store.New(cacheOld)), cacheOld)
	a.router.Push(Route("c/" + wsOldChannel))
	a.secondary = secondaryState{kind: secThread, channel: wsOldChannel, ts: "1762900000.000100"}

	var seen seenChannel
	fsNew.SetHook(seen.hook)

	// The caller's switch: the new account's session starts the way
	// login.go and Attach start a window's backend.
	a.opts.SwitchAccount = func(c slack.Creds) {
		a.Post(func() {
			nc := core.New(slack.New(c), store.New(cacheNew))
			t.Cleanup(func() { _ = nc.Close() })
			a.Attach(nc, cacheNew)
			if a.data != nil {
				a.data.start(a)
			}
		})
	}
	newCreds := fsNew.Creds()
	newCreds.Team, newCreds.UserID = fakeslack.OtherTeamID, "U0OTHER0001" // another workspace, not the fake's own
	a.switchAccount(newCreds)

	// Let the new session's start run its first requests.
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, calls := seen.snapshot()
		if len(calls) > 0 || time.Now().After(deadline) {
			break
		}
		a.drain()
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	a.drain()

	hits, calls := seen.snapshot()
	if len(calls) == 0 {
		t.Fatal("the new account's session made no requests; the check proves nothing")
	}
	if len(hits) > 0 {
		t.Errorf("the new account requested the old account's channel %s: %v", wsOldChannel, hits)
	}
	if ch := a.router.Current().Channel(); ch == wsOldChannel {
		t.Errorf("route after switch is %q; the new account still shows the old channel", a.router.Current())
	}
	if a.secondary.kind != secNone {
		t.Errorf("secondary pane kind %v survived the switch; want none", a.secondary.kind)
	}
}

// The history menu's recents are the old account's places too: after a
// switch to another workspace they're gone, and so is the Clear history mark
// that filters the account's server visits (historyRecents), which belongs
// to the old account.
func TestAccountSwitchClearsHistoryRecents(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	a.Attach(core.New(slack.New(fs.Creds()), store.New(cache)), cache)
	a.router.Push(Route("c/" + wsOldChannel))
	a.router.Push(Route("activity"))
	a.router.cleared = time.Unix(1762900000, 0)
	if n := len(a.router.Recents()); n == 0 {
		t.Fatal("no recents before the switch; the check proves nothing")
	}
	a.opts.SwitchAccount = func(slack.Creds) {}
	other := fs.Creds()
	other.Team, other.UserID = fakeslack.OtherTeamID, "U0OTHER0001"
	a.switchAccount(other)
	for _, v := range a.router.Recents() {
		if v.Route == Route("c/"+wsOldChannel) {
			t.Errorf("recents kept the old account's channel after the switch: %+v", a.router.Recents())
			break
		}
	}
	if n := len(a.router.Recents()); n != 0 {
		t.Errorf("recents after the switch: %d entries, want none", n)
	}
	if c := a.router.Cleared(); !c.IsZero() {
		t.Errorf("Clear history mark %v survived the switch; the new account's visits would be hidden", c)
	}
}

// Reconnecting to the workspace already open (same team and user) is not an
// account boundary: the route and the secondary pane stay.
func TestSameWorkspaceReconnectKeepsRoute(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	a.Attach(core.New(slack.New(fs.Creds()), store.New(cache)), cache)
	a.router.Push(Route("c/" + wsOldChannel))
	a.secondary = secondaryState{kind: secThread, channel: wsOldChannel, ts: "1762900000.000100"}
	a.opts.SwitchAccount = func(c slack.Creds) {
		a.Post(func() {
			a.Attach(core.New(slack.New(c), store.New(cache)), cache)
		})
	}
	a.switchAccount(fs.Creds())
	wsWait(t, a, "the reconnected session", func() bool { return a.data != nil })
	if got := a.router.Current(); got != Route("c/"+wsOldChannel) {
		t.Errorf("route after same-workspace reconnect = %q, want it kept", got)
	}
	if a.secondary.kind != secThread || a.secondary.channel != wsOldChannel {
		t.Errorf("secondary after same-workspace reconnect = %+v, want the thread kept", a.secondary.kind)
	}
}

// The same workspace keeps its recents and its Clear history mark too.
func TestSameWorkspaceReconnectKeepsHistoryRecents(t *testing.T) {
	fs, cache, a := fakeWorkspaceApp(t)
	a.Attach(core.New(slack.New(fs.Creds()), store.New(cache)), cache)
	a.router.Push(Route("c/" + wsOldChannel))
	mark := time.Unix(1762900000, 0)
	a.router.cleared = mark
	a.opts.SwitchAccount = func(slack.Creds) {}
	a.switchAccount(fs.Creds())
	if n := len(a.router.Recents()); n == 0 {
		t.Error("same-workspace reconnect dropped the recents")
	}
	if c := a.router.Cleared(); !c.Equal(mark) {
		t.Errorf("Clear history mark = %v after same-workspace reconnect, want %v", c, mark)
	}
}

// Reconnecting to the workspace already open (same team and user) is not an
