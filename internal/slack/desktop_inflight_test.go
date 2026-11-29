package slack

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// heldServer answers "held.method" only once release is closed, with a
// rotated d. arrived is closed once that request is in flight at the server.
type heldServer struct {
	srv     *httptest.Server
	arrived chan struct{}
	release chan struct{}
	once    sync.Once
	relOnce sync.Once
}

func newHeldServer(t *testing.T) *heldServer {
	h := &heldServer{arrived: make(chan struct{}), release: make(chan struct{})}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "held.method") {
			w.Write([]byte(`{"ok":true}`))
			return
		}
		h.once.Do(func() { close(h.arrived) })
		<-h.release
		http.SetCookie(w, &http.Cookie{Name: "d", Value: "xoxd-rotated", Domain: ".slack.com", Path: "/", Secure: true, HttpOnly: true})
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(func() {
		h.free()
		h.srv.Close()
	})
	return h
}

func (h *heldServer) free() { h.relOnce.Do(func() { close(h.release) }) }

// savedD records every d the persister was handed.
type savedD struct {
	mu sync.Mutex
	ds []string
}

func (s *savedD) save(c Creds) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ds = append(s.ds, c.Cookie)
	return nil
}

func (s *savedD) saw(d string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.ds {
		if v == d {
			return true
		}
	}
	return false
}

// waitUntil polls cond for up to 5 seconds.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// drainWaiting reports whether CloseSession is waiting on an open round trip.
func drainWaiting(c *Client) bool {
	c.sess.mu.Lock()
	defer c.sess.mu.Unlock()
	return c.sess.idle != nil
}

// Regression: an answer still in flight when the session closes must have
// its rotated d saved. Before CloseSession, FlushSession then
// PersistSession(nil) detached the saver while the answer was out, and the
// rotation was lost.
func TestDesktopCloseSessionSavesAnswerInFlight(t *testing.T) {
	oldSoon, oldLazy := credsFlushSoon, credsFlushLazy
	credsFlushSoon, credsFlushLazy = time.Hour, time.Hour // only explicit flushes write
	defer func() { credsFlushSoon, credsFlushLazy = oldSoon, oldLazy }()

	h := newHeldServer(t)
	c := New(desktopCreds(h.srv.URL))
	var saved savedD
	c.PersistSession(saved.save)

	done := make(chan error, 1)
	go func() { done <- c.Call(context.Background(), "held.method", nil, nil) }()
	<-h.arrived

	closed := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		closed <- c.CloseSession(ctx)
	}()
	waitUntil(t, "CloseSession to wait on the open answer", func() bool { return drainWaiting(c) })
	h.free()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if !saved.saw("xoxd-rotated") {
		t.Fatalf("rotated d not saved before detach; saved d values: %q", saved.ds)
	}
	if c.sess.persist != nil {
		t.Error("CloseSession left the persister attached")
	}
}

// CloseSession never waits past its context: an answer that never comes
// still gets the flush and the detach, and the call returns the context's
// error.
func TestDesktopCloseSessionBoundedWait(t *testing.T) {
	oldSoon, oldLazy := credsFlushSoon, credsFlushLazy
	credsFlushSoon, credsFlushLazy = time.Hour, time.Hour
	defer func() { credsFlushSoon, credsFlushLazy = oldSoon, oldLazy }()

	h := newHeldServer(t)
	c := New(desktopCreds(h.srv.URL))
	var saved savedD
	c.PersistSession(saved.save)
	done := make(chan error, 1)
	go func() { done <- c.Call(context.Background(), "held.method", nil, nil) }()
	<-h.arrived

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := c.CloseSession(ctx); err != context.DeadlineExceeded {
		t.Fatalf("CloseSession = %v, want deadline exceeded", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("CloseSession blocked %v past its deadline", d)
	}
	if c.sess.persist != nil {
		t.Error("persister still attached after a timed-out CloseSession")
	}
	h.free()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if saved.saw("xoxd-rotated") {
		t.Error("a late answer was saved after the detach")
	}
}

// A pasted session has no jar: CloseSession is a no-op.
func TestPastedCloseSessionNoop(t *testing.T) {
	s := newSessionServer(t)
	c := New(Creds{Token: "xoxc-1", Cookie: "xoxd-paste%2F1", CookieDS: "1700000000", TeamURL: s.srv.URL + "/"})
	saved := false
	c.PersistSession(func(Creds) error { saved = true; return nil })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.CloseSession(ctx); err != nil {
		t.Fatal(err)
	}
	if saved {
		t.Error("pasted session saved something")
	}
}

// DrainSession waits for the answer in flight but doesn't detach, so a
// session that is still live keeps saving.
func TestDesktopDrainSessionKeepsPersister(t *testing.T) {
	oldSoon, oldLazy := credsFlushSoon, credsFlushLazy
	credsFlushSoon, credsFlushLazy = time.Hour, time.Hour
	defer func() { credsFlushSoon, credsFlushLazy = oldSoon, oldLazy }()

	h := newHeldServer(t)
	c := New(desktopCreds(h.srv.URL))
	var saved savedD
	c.PersistSession(saved.save)
	done := make(chan error, 1)
	go func() { done <- c.Call(context.Background(), "held.method", nil, nil) }()
	<-h.arrived

	drained := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		drained <- c.DrainSession(ctx)
	}()
	waitUntil(t, "DrainSession to wait on the open answer", func() bool { return drainWaiting(c) })
	h.free()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-drained; err != nil {
		t.Fatalf("DrainSession: %v", err)
	}
	if c.sess.persist == nil {
		t.Fatal("DrainSession detached the persister")
	}
	c.FlushSession()
	if !saved.saw("xoxd-rotated") {
		t.Fatalf("rotated d not saved by flush after drain; saved %q", saved.ds)
	}
}
