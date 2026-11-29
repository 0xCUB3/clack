package core

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/fakeslack"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
)

// bootWait bounds every wait in these tests, so a deadlock fails instead of
// hanging the run.
const bootWait = 20 * time.Second

// bootFS starts a fake Slack for one boot test.
func bootFS(t *testing.T) *fakeslack.Server {
	t.Helper()
	fs, err := fakeslack.Start(fakeslack.Small)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	return fs
}

// bootApp is an App on fs that has not booted.
func bootApp(t *testing.T, fs *fakeslack.Server) *App {
	t.Helper()
	a := New(slack.New(fs.Creds()), store.New(t.TempDir()))
	t.Cleanup(a.Shutdown)
	return a
}

// bootCalls counts fs's calls by method. With hold, users.conversations (the
// boot's first call) is held until release is called, so a boot sits in
// progress while the test does other things.
func bootCalls(t *testing.T, fs *fakeslack.Server, hold bool) (count func(method string) int, release func()) {
	t.Helper()
	var mu sync.Mutex
	n := map[string]int{}
	gate := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	if !hold {
		release()
	}
	fs.SetHook(func(m string, _ url.Values) (any, bool) {
		mu.Lock()
		n[m]++
		mu.Unlock()
		if m == "users.conversations" {
			<-gate
		}
		return nil, false
	})
	t.Cleanup(func() { release(); fs.SetHook(nil) })
	count = func(method string) int {
		mu.Lock()
		defer mu.Unlock()
		return n[method]
	}
	return count, release
}

// bootedEvents counts the "booted" events a delivers from now on.
func bootedEvents(t *testing.T, a *App) func() int {
	t.Helper()
	evs, stop := a.Subscribe()
	t.Cleanup(stop)
	var mu sync.Mutex
	n := 0
	go func() {
		for ev := range evs {
			if ev.Type == "booted" {
				mu.Lock()
				n++
				mu.Unlock()
			}
		}
	}()
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return n
	}
}

// readyClosed reports whether Ready is closed, without waiting.
func readyClosed(a *App) bool {
	select {
	case <-a.Ready():
		return true
	default:
		return false
	}
}

// bootFinished waits for the boot goroutine to finish, if one started. An
// App that never booted has none, and passes.
func bootFinished(t *testing.T, a *App) {
	t.Helper()
	a.life.mu.Lock()
	done := a.life.done
	a.life.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(bootWait):
		t.Fatal("the boot goroutine is still running: it leaked")
	}
}

// recvErr receives one boot result, failing the test if it never comes.
func recvErr(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(bootWait):
		t.Fatalf("%s did not return (deadlock)", what)
	}
	return nil
}

// snapshotWithin runs Snapshot and fails the test if it blocks.
func snapshotWithin(t *testing.T, a *App) Snapshot {
	t.Helper()
	out := make(chan Snapshot, 1)
	go func() { out <- a.Snapshot() }()
	select {
	case s := <-out:
		return s
	case <-time.After(bootWait):
		t.Fatal("Snapshot blocked on a boot that never finishes")
	}
	return Snapshot{}
}

func bgCtx() context.Context { return context.Background() }

func TestBootRepeatIsOneTime(t *testing.T) {
	fs := bootFS(t)
	count, _ := bootCalls(t, fs, false)
	a := bootApp(t, fs)
	booted := bootedEvents(t, a)
	if err := a.Boot(bgCtx()); err != nil {
		t.Fatal(err)
	}
	base := count("users.conversations")
	if base != 1 {
		t.Fatalf("first Boot made %d users.conversations calls, want 1", base)
	}
	for i := range 3 {
		if err := a.Boot(bgCtx()); err != nil {
			t.Fatalf("repeat Boot %d: %v", i, err)
		}
	}
	if got := count("users.conversations"); got != base {
		t.Errorf("repeat Boots made %d more users.conversations calls, want none", got-base)
	}
	if !readyClosed(a) {
		t.Error("Ready is open after Boot")
	}
	waitFor(t, "the booted event", bootWait, func() bool { return booted() == 1 })
	time.Sleep(50 * time.Millisecond) // a second boot's event would land here
	if got := booted(); got != 1 {
		t.Errorf("booted events = %d, want 1", got)
	}
}

func TestBootConcurrentCallersRunOnce(t *testing.T) {
	fs := bootFS(t)
	count, _ := bootCalls(t, fs, false)
	a := bootApp(t, fs)
	const callers = 16
	errs := make(chan error, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := a.Boot(bgCtx())
			if err == nil && !readyClosed(a) {
				err = errors.New("Boot returned before Ready closed")
			}
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent Boot: %v", err)
		}
	}
	if got := count("users.conversations"); got != 1 {
		t.Errorf("users.conversations calls = %d, want 1", got)
	}
}

func TestBootWaiterCancelLeavesBootRunning(t *testing.T) {
	fs := bootFS(t)
	count, release := bootCalls(t, fs, true)
	a := bootApp(t, fs)
	owner := make(chan error, 1)
	go func() { owner <- a.Boot(bgCtx()) }()
	waitFor(t, "the owner's first call", bootWait, func() bool { return count("users.conversations") == 1 })

	// A waiter whose context is done returns at once and boots nothing.
	cctx, cancel := context.WithCancel(bgCtx())
	cancel()
	if err := a.Boot(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter: err = %v, want context.Canceled", err)
	}
	if readyClosed(a) {
		t.Fatal("a cancelled waiter closed Ready while the boot was held")
	}
	release()
	if err := recvErr(t, owner, "the owner's Boot"); err != nil {
		t.Fatalf("owner's Boot after the cancelled waiter: %v", err)
	}
	if err := a.Boot(bgCtx()); err != nil {
		t.Errorf("Boot after the owner finished: %v", err)
	}
	if got := count("users.conversations"); got != 1 {
		t.Errorf("users.conversations calls = %d, want 1", got)
	}
}

func TestBootFailureIsKeptNotRetried(t *testing.T) {
	fs := bootFS(t)
	count, release := bootCalls(t, fs, true)
	// AfterHandle: the call goes through the hook (which holds it) before
	// the error is sent. A fault that answers first would skip the hook.
	fs.SetFault("users.conversations", fakeslack.Fault{Error: "internal_error", AfterHandle: true})
	t.Cleanup(func() { fs.SetFault("users.conversations", fakeslack.Fault{}) })
	a := bootApp(t, fs)

	owner := make(chan error, 1)
	go func() { owner <- a.Boot(bgCtx()) }()
	waitFor(t, "the owner's first call", bootWait, func() bool { return count("users.conversations") == 1 })

	const waiters = 8
	got := make(chan error, waiters)
	for range waiters {
		go func() { got <- a.Boot(bgCtx()) }()
	}
	release()
	first := recvErr(t, owner, "the owner's Boot")
	if first == nil {
		t.Fatal("Boot succeeded against a failing users.conversations")
	}
	for range waiters {
		if err := recvErr(t, got, "a waiter's Boot"); err == nil || err.Error() != first.Error() {
			t.Errorf("waiter err = %v, want the owner's %v", err, first)
		}
	}
	if !readyClosed(a) {
		t.Error("a failed Boot left Ready open")
	}

	// Slack recovers, but the failed boot is not retried.
	fs.SetFault("users.conversations", fakeslack.Fault{})
	base := count("users.conversations")
	for i := range 2 {
		if err := a.Boot(bgCtx()); err == nil || err.Error() != first.Error() {
			t.Errorf("repeat Boot %d: err = %v, want the first boot's %v", i, err, first)
		}
	}
	if n := count("users.conversations"); n != base {
		t.Errorf("repeat Boots after a failure made %d calls, want none", n-base)
	}
	if err := a.BootErr(); err == nil {
		t.Error("BootErr is nil after a failed Boot")
	}
}

// A first caller whose context ends does not poison the boot: the boot runs
// on the App's own context, so it finishes, and later callers get its result.
func TestCancelledFirstCallerDoesNotPoisonBoot(t *testing.T) {
	fs := bootFS(t)
	count, _ := bootCalls(t, fs, false)
	a := bootApp(t, fs)
	cctx, cancel := context.WithCancel(bgCtx())
	cancel()
	if err := a.Boot(cctx); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled first caller: err = %v, want nil or context.Canceled", err)
	}
	select {
	case <-a.Ready():
	case <-time.After(bootWait):
		t.Fatal("the boot did not finish after its first caller's context ended")
	}
	if err := a.Boot(bgCtx()); err != nil {
		t.Fatalf("Boot after the boot finished: %v, want nil", err)
	}
	if got := count("users.conversations"); got != 1 {
		t.Errorf("users.conversations calls = %d, want 1", got)
	}
	if s := a.Snapshot(); len(s.Convs) == 0 {
		t.Error("the boot finished with no conversations")
	}
}

// The first owner's context ends mid-boot (a UI detaching): the owner returns
// its own ctx error, the boot keeps going, and a new owner that attaches
// mid-boot gets the boot's real result.
func TestOwnerCancelMidBootHandsOff(t *testing.T) {
	fs := bootFS(t)
	count, release := bootCalls(t, fs, true)
	a := bootApp(t, fs)
	cctx, cancel := context.WithCancel(bgCtx())
	first := make(chan error, 1)
	go func() { first <- a.Boot(cctx) }()
	waitFor(t, "the boot's first call", bootWait, func() bool { return count("users.conversations") == 1 })

	second := make(chan error, 1)
	go func() { second <- a.Boot(bgCtx()) }()
	cancel()
	if err := recvErr(t, first, "the detached owner's Boot"); !errors.Is(err, context.Canceled) {
		t.Fatalf("detached owner: err = %v, want context.Canceled", err)
	}
	if readyClosed(a) {
		t.Fatal("the detached owner closed Ready while the boot was held")
	}
	release()
	if err := recvErr(t, second, "the attached owner's Boot"); err != nil {
		t.Fatalf("attached owner: %v, want the boot's nil", err)
	}
	if !readyClosed(a) {
		t.Error("Ready is open after the boot")
	}
	if got := count("users.conversations"); got != 1 {
		t.Errorf("users.conversations calls = %d, want 1", got)
	}
}

func TestServeOfflineIsOneTime(t *testing.T) {
	fs := bootFS(t)
	count, _ := bootCalls(t, fs, false)
	a := bootApp(t, fs)
	a.ServeOffline()
	a.ServeOffline() // a repeat does nothing and doesn't close ready again
	if err := a.Boot(bgCtx()); !errors.Is(err, ErrServedOffline) {
		t.Fatalf("Boot after ServeOffline: err = %v, want ErrServedOffline", err)
	}
	if !readyClosed(a) {
		t.Error("Ready is open after ServeOffline")
	}
	select {
	case <-a.DataReady():
	default:
		t.Error("DataReady is open after ServeOffline")
	}
	if n := count("users.conversations"); n != 0 {
		t.Errorf("ServeOffline App made %d users.conversations calls, want none", n)
	}
}

func TestServeOfflineAfterBootIsNoOp(t *testing.T) {
	fs := bootFS(t)
	a := bootApp(t, fs)
	if err := a.Boot(bgCtx()); err != nil {
		t.Fatal(err)
	}
	a.ServeOffline() // ready is closed already: must not panic
	if err := a.Boot(bgCtx()); err != nil {
		t.Errorf("Boot after Boot and ServeOffline: %v", err)
	}
	if !readyClosed(a) {
		t.Error("Ready is open after Boot")
	}
}

// Release after a finished boot: Boot must report ErrReleased, not the old
// nil, and start nothing.
func TestBootAfterReleaseAfterBootIsErrReleased(t *testing.T) {
	fs := bootFS(t)
	count, _ := bootCalls(t, fs, false)
	a := bootApp(t, fs)
	if err := a.Boot(bgCtx()); err != nil {
		t.Fatal(err)
	}
	base := count("users.conversations")
	a.Release()
	if err := a.Boot(bgCtx()); !errors.Is(err, ErrReleased) {
		t.Fatalf("Boot after Release: err = %v, want ErrReleased", err)
	}
	if n := count("users.conversations"); n != base {
		t.Errorf("Boot after Release made %d calls, want none", n-base)
	}
	if !readyClosed(a) {
		t.Error("Ready is open after Release")
	}
}

// Release before any boot: Boot is ErrReleased, nothing is called, and
// Snapshot and DataReady don't block on a boot that will never run.
func TestReleaseBeforeBootUnblocksSnapshot(t *testing.T) {
	fs := bootFS(t)
	count, _ := bootCalls(t, fs, false)
	a := bootApp(t, fs)
	a.Release()
	if err := a.Boot(bgCtx()); !errors.Is(err, ErrReleased) {
		t.Fatalf("Boot after Release: err = %v, want ErrReleased", err)
	}
	if n := count("users.conversations"); n != 0 {
		t.Errorf("Boot after Release made %d calls, want none", n)
	}
	if !readyClosed(a) {
		t.Error("Ready is open after Release before boot")
	}
	select {
	case <-a.DataReady():
	case <-time.After(bootWait):
		t.Error("DataReady is open after Release before boot")
	}
	snapshotWithin(t, a)
	bootFinished(t, a)
}

// Release in every state: Boot reports ErrReleased, ready closes, and
// Snapshot answers.
func TestReleaseFromEveryStateBlocksBoot(t *testing.T) {
	prep := map[string]func(t *testing.T, fs *fakeslack.Server, a *App){
		"idle":   func(*testing.T, *fakeslack.Server, *App) {},
		"served": func(_ *testing.T, _ *fakeslack.Server, a *App) { a.ServeOffline() },
		"done": func(t *testing.T, _ *fakeslack.Server, a *App) {
			if err := a.Boot(bgCtx()); err != nil {
				t.Fatal(err)
			}
		},
		"failed": func(t *testing.T, fs *fakeslack.Server, a *App) {
			fs.SetFault("users.conversations", fakeslack.Fault{Error: "internal_error"})
			if err := a.Boot(bgCtx()); err == nil {
				t.Fatal("the boot succeeded against a fault")
			}
			fs.SetFault("users.conversations", fakeslack.Fault{})
		},
	}
	for _, name := range []string{"idle", "served", "done", "failed"} {
		t.Run(name, func(t *testing.T) {
			fs := bootFS(t)
			a := bootApp(t, fs)
			prep[name](t, fs, a)
			a.Release()
			if err := a.Boot(bgCtx()); !errors.Is(err, ErrReleased) {
				t.Fatalf("Boot after Release from %s: err = %v, want ErrReleased", name, err)
			}
			if !readyClosed(a) {
				t.Error("Ready is open after Release")
			}
			snapshotWithin(t, a)
			bootFinished(t, a)
		})
	}
}

// Release while the boot is held mid-call: Release stops the boot's work, so
// the owner returns ErrReleased without the held call ever answering,
// Snapshot doesn't block, and the boot goroutine ends.
func TestReleaseMidBootStopsBoot(t *testing.T) {
	fs := bootFS(t)
	count, _ := bootCalls(t, fs, true) // held until the test's cleanup
	a := bootApp(t, fs)
	owner := make(chan error, 1)
	go func() { owner <- a.Boot(bgCtx()) }()
	waitFor(t, "the boot's first call", bootWait, func() bool { return count("users.conversations") == 1 })

	snap := make(chan Snapshot, 1)
	go func() { snap <- a.Snapshot() }() // waits for the boot until Release
	a.Release()
	select {
	case <-snap:
	case <-time.After(bootWait):
		t.Fatal("Snapshot blocked after Release interrupted the boot")
	}
	if err := recvErr(t, owner, "the interrupted owner's Boot"); !errors.Is(err, ErrReleased) {
		t.Fatalf("interrupted boot: err = %v, want ErrReleased", err)
	}
	bootFinished(t, a)
	if err := a.Boot(bgCtx()); !errors.Is(err, ErrReleased) {
		t.Errorf("Boot after the interrupted boot: %v, want ErrReleased", err)
	}
	if got := count("users.conversations"); got != 1 {
		t.Errorf("users.conversations calls = %d, want 1", got)
	}
}

// Boot, ServeOffline, Release, and Snapshot race. Whatever wins, nothing
// panics or deadlocks, ready closes once, the boot goroutine ends, and every
// Boot gets nil, ErrReleased, or ErrServedOffline.
func TestConcurrentBootReleaseServeOfflineSnapshot(t *testing.T) {
	fs := bootFS(t)
	for i := range 8 {
		a := bootApp(t, fs)
		const boots, snaps, releases = 4, 2, 3
		errs := make(chan error, boots)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range boots {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs <- a.Boot(bgCtx())
			}()
		}
		for range snaps {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				_ = a.Snapshot()
			}()
		}
		for range releases {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				a.Release()
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			a.ServeOffline()
		}()
		close(start)
		all := make(chan struct{})
		go func() { wg.Wait(); close(all) }()
		select {
		case <-all:
		case <-time.After(bootWait):
			t.Fatalf("iteration %d: deadlock", i)
		}
		close(errs)
		for err := range errs {
			if err != nil && !errors.Is(err, ErrReleased) && !errors.Is(err, ErrServedOffline) {
				t.Errorf("iteration %d: Boot err = %v, want nil, ErrReleased or ErrServedOffline", i, err)
			}
		}
		if !readyClosed(a) {
			t.Errorf("iteration %d: Ready is open", i)
		}
		select {
		case <-a.DataReady():
		case <-time.After(bootWait):
			t.Errorf("iteration %d: DataReady is open", i)
		}
		bootFinished(t, a)
	}
}

// Release is one teardown however many callers race to it.
func TestConcurrentReleaseIsOneTeardown(t *testing.T) {
	fs := bootFS(t)
	a := bootApp(t, fs)
	if err := a.Boot(bgCtx()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); a.Release() }()
	}
	wg.Wait()
	if !a.Released() {
		t.Error("Released is false after Release")
	}
	if err := a.Boot(bgCtx()); !errors.Is(err, ErrReleased) {
		t.Errorf("Boot after concurrent Release: %v, want ErrReleased", err)
	}
}

func TestBootRacesServeOffline(t *testing.T) {
	fs := bootFS(t)
	for i := range 10 {
		a := bootApp(t, fs)
		var wg sync.WaitGroup
		var bootErr error
		wg.Add(2)
		go func() { defer wg.Done(); bootErr = a.Boot(bgCtx()) }()
		go func() { defer wg.Done(); a.ServeOffline() }()
		wg.Wait()
		if bootErr != nil && !errors.Is(bootErr, ErrServedOffline) {
			t.Fatalf("iteration %d: Boot err = %v, want nil or ErrServedOffline", i, bootErr)
		}
		if !readyClosed(a) {
			t.Fatalf("iteration %d: Ready is open", i)
		}
	}
}
