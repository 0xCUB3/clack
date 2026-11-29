package core

import (
	"context"
	"errors"
	"sync"
)

// The App's one-time start. Boot runs the boot once, on the App's own
// background context, in its own goroutine. Callers only wait for it, each
// with its own context, so a UI that detaches or cancels its context never
// cancels or poisons the boot. ready and DataReady close exactly once, and
// Release (perapp.go) moves the App into a terminal released state under the
// same lock Boot takes, so no Boot can start after it.

// ErrServedOffline is what Boot returns on an App that ServeOffline served.
// There is no Slack to boot from, so Boot does nothing.
var ErrServedOffline = errors.New("core: app was served offline, so Boot does not run")

// ErrReleased is what Boot returns on a released App, and what a boot that
// Release interrupted returns. Release stops the boot's work, so nothing
// Boot starts would ever be stopped otherwise.
var ErrReleased = errors.New("core: app was released")

// errBootAborted is the result of a boot that panicked. Its waiters get it.
var errBootAborted = errors.New("core: boot ended without a result")

type bootState uint8

const (
	bootIdle     bootState = iota // Boot has not run
	bootRunning                   // the boot goroutine is working
	bootDone                      // the boot returned, with err
	bootServed                    // ServeOffline ran
	bootReleased                  // Release ran: terminal, from any state
)

// bootLife is an App's boot state. mu guards everything but readyOnce.
// done is closed, and err set, when the boot goroutine finishes.
type bootLife struct {
	mu        sync.Mutex
	state     bootState
	done      chan struct{}
	err       error
	readyOnce sync.Once
	releaseMu sync.Mutex // serialises Release's teardown (perapp.go)
	torn      bool       // the teardown ran (guarded by releaseMu)
}

// closeReady closes ready once, whichever of Boot, ServeOffline and Release
// gets there first.
func (a *App) closeReady() { a.life.readyOnce.Do(func() { close(a.ready) }) }

// Boot loads everything the sidebar needs in parallel, then starts the
// realtime connection and background prefetch. It logs timings only.
//
// Boot runs once per App. The first call starts the boot, which runs on the
// App's background context: the caller's ctx does not cancel it. Every call
// waits for the result, and a wait ends early when its own ctx is done, which
// returns ctx.Err() and leaves the boot running. Later calls return the
// first result at once. A failed boot is not retried. After ServeOffline,
// Boot returns ErrServedOffline. After Release, it returns ErrReleased, and
// a boot Release interrupts returns ErrReleased too. Released is checked
// first in every state.
func (a *App) Boot(ctx context.Context) error {
	l := &a.life
	l.mu.Lock()
	switch l.state {
	case bootReleased:
		l.mu.Unlock()
		return ErrReleased
	case bootServed:
		l.mu.Unlock()
		return ErrServedOffline
	case bootIdle:
		l.state, l.done = bootRunning, make(chan struct{})
		done := l.done
		l.mu.Unlock()
		go a.runBoot(done)
		return a.awaitBoot(ctx, done)
	case bootRunning:
		done := l.done
		l.mu.Unlock()
		return a.awaitBoot(ctx, done)
	default: // bootDone
		l.mu.Unlock()
		return a.bootResult()
	}
}

// awaitBoot waits for the boot's done, or for the caller's ctx. A result that
// is already in wins over a done ctx.
func (a *App) awaitBoot(ctx context.Context, done chan struct{}) error {
	select {
	case <-done:
		return a.bootResult()
	default:
	}
	select {
	case <-done:
		return a.bootResult()
	case <-ctx.Done():
		return ctx.Err()
	}
}

// bootResult is the boot's recorded result. It is set before done closes.
func (a *App) bootResult() error {
	a.life.mu.Lock()
	defer a.life.mu.Unlock()
	return a.life.err
}

// runBoot is the boot goroutine. It records the result, closes done, and
// makes every waiter's answer final. That holds when boot panics too; the
// panic then goes on up and ends the process, as it would have from Boot.
func (a *App) runBoot(done chan struct{}) {
	var err error
	ok := false
	defer func() {
		if !ok {
			err = errBootAborted
		}
		l := &a.life
		l.mu.Lock()
		if l.state == bootReleased {
			err = ErrReleased // Release interrupted the boot
		} else {
			l.state = bootDone
		}
		l.err = err
		close(done)
		l.mu.Unlock()
	}()
	err = a.boot(a.bg)
	ok = true
}

// serveOffline is ServeOffline: it does nothing unless the App is idle.
func (a *App) serveOffline() {
	l := &a.life
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state != bootIdle {
		return // Boot, Release, or an earlier ServeOffline already decided
	}
	l.state = bootServed
	a.markDataReady()
	a.closeReady()
}

// releaseBoot is Release's part that orders against Boot. Under the lock the
// App turns released, so no Boot starts after it, and its boot is cancelled
// through the App's background context. Anyone waiting for ready or
// DataReady is let go now: Snapshot answers from what the store holds rather
// than waiting for a boot that Release has stopped.
func (a *App) releaseBoot() {
	l := &a.life
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state = bootReleased
	a.released.Store(true)
	a.stopBG()
	a.markDataReady()
	a.closeReady()
}
