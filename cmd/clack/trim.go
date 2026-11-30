package main

import (
	"os"
	"runtime/debug"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"time"

	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/ui/inputidle"
)

func init() { startTrim = trimMemory }

// memoryLimit is the Go runtime's soft memory limit (debug.SetMemoryLimit),
// a backstop and not how Clack stays small: the caches are bounded on
// their own (the memory workflow, perf.yml's scale jobs, measures them).
// With GOGC at 100 the heap may grow to twice what's live before the
// collector runs; near the limit it runs sooner instead. It sits above
// the heaviest session the scale jobs drive (two 3,000-message channels
// loaded at once: about 500 MB live), so it never makes the collector run
// nonstop while scrolling; if what's live ever exceeds it, the runtime's
// GC CPU limit (half the CPU) lets the heap grow rather than thrash.
// The plugin engine's wasm memory isn't in it: it lives outside the Go
// heap, under its own cap (internal/jsrt/wasmmem.go; it used to be a Go
// slice, and a few hundred MB of it brought a long session to this limit).
// GOMEMLIMIT, when set, wins.
const memoryLimit = 512 << 20

// defaultGCPercent trims idle and working Go heap overhead compared to the
// default GOGC=100 while staying light on CPU. GOGC, when set, wins.
const defaultGCPercent = 60

var trimStarted atomic.Bool

// requestMemoryTrim schedules a coalesced quiet-time heap trim after a large
// cache drop (such as demoting a workspace to background mode). It is a no-op
// until trimMemory has started (matching core.AfterEvict / AfterMembersEvict).
func requestMemoryTrim() {
	if !trimStarted.Load() {
		return
	}
	time.AfterFunc(2*time.Second, freeOS.request)
}

// evictCollect: a cache pass that let this many messages go is collected
// at once (core.AfterEvict); about 30 MB of documents, rows and plugin
// state at Hack Club scale.
const evictCollect = 1000

// membersCollect: a members pass that let this many members go is
// collected at once (core.AfterMembersEvict); a member is about 2 KB.
const membersCollect = 1000

// freeOSGap is the least time between two forced collections. A request
// inside it runs once when it ends (requests coalesce), so a cache pass, a
// members pass and the trim loop landing together cost one collection.
const freeOSGap = 10 * time.Second

// trimMemory hands freed heap back to the OS. The Go runtime keeps freed
// pages up to its heap goal (2x the live heap), so after boot (megabytes of
// JSON) or a burst of scrolling the process would sit at its peak while
// idle. Every 5 s for the first minute, then every 30 s, when more than 16
// MB is free but unreturned, or the heap holds much more than the last
// collection left live and none ran for a minute, run one FreeOSMemory (a
// GC plus scavenge, ~10-30 ms of background CPU), at most once per
// freeOSGap and only in a pause in the person's input (waitQuiet).
//
// The figures come from runtime/metrics, not runtime.ReadMemStats:
// ReadMemStats stops the world, and a stop-the-world waits for every
// goroutine to reach a safe point, the plugin JS thread included, which
// Go can't stop while it runs wasm (internal/jsrt/diag.go). Reading
// metrics stops nothing.
func trimMemory() {
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(memoryLimit)
	}
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(defaultGCPercent)
	}
	if os.Getenv("CLACK_NOTRIM") != "" {
		return
	}
	trimStarted.Store(true)
	// a message cache pass that let many messages go: collect once the
	// lists have dropped their rows too (a frame or two), so the memory
	// goes back now; the loop below would wait for a minute without a
	// collection (a pass let go of 150 MB seconds before the scale run's
	// idle snapshot)
	core.AfterEvict = func(n int) {
		if n >= evictCollect {
			time.AfterFunc(2*time.Second, freeOS.request)
		}
	}
	// a members pass (Slack's members cache: down to 500 once 700 are
	// held) that let thousands go after an hour of scrolling: the same
	core.AfterMembersEvict = func(n int) {
		if n >= membersCollect {
			time.AfterFunc(2*time.Second, freeOS.request)
		}
	}
	go func() {
		s := trimSamples()
		start := time.Now()
		var cycles uint64
		lastGC := start // when the cycle count was last seen to move
		for {
			// every 5 s for the first minute (boot, prefetch and image
			// loads land then), every 30 s after
			d := 30 * time.Second
			if time.Since(start) < time.Minute {
				d = 5 * time.Second
			}
			time.Sleep(d)
			metrics.Read(s)
			if !allUint64(s) {
				continue // a runtime without these metrics: never guess
			}
			heap, goal, free, n := s[0].Value.Uint64(), s[1].Value.Uint64(), s[2].Value.Uint64(), s[3].Value.Uint64()
			if n != cycles {
				cycles, lastGC = n, time.Now()
			}
			// what's live is roughly 5/8 of the goal at GOGC=60 (or half at
			// GOGC=100): far more than that allocated, with no collection
			// in a minute, is mostly garbage nothing will collect soon while
			// the window idles (a message cache pass let go of 200 MB)
			garbage := heap > goal*5/8+32<<20 && time.Since(lastGC) > time.Minute
			if free > 8<<20 || garbage {
				freeOS.request()
			}
		}
	}()
}

// trimSamples are the figures the trim loop reads, in this order.
func trimSamples() []metrics.Sample {
	return []metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"}, // MemStats.HeapAlloc
		{Name: "/gc/heap/goal:bytes"},                // MemStats.NextGC
		{Name: "/memory/classes/heap/free:bytes"},    // MemStats.HeapIdle - HeapReleased
		{Name: "/gc/cycles/total:gc-cycles"},         // MemStats.NumGC
	}
}

func allUint64(s []metrics.Sample) bool {
	for _, x := range s {
		if x.Value.Kind() != metrics.KindUint64 {
			return false
		}
	}
	return true
}

// freeOS runs debug.FreeOSMemory at most once per freeOSGap, each time
// in a pause in the person's input (waitQuiet).
var freeOS = &freeOSLimiter{gap: freeOSGap, run: debug.FreeOSMemory, quiet: waitQuiet}

type freeOSLimiter struct {
	gap   time.Duration
	run   func()
	quiet func() bool // waits for a good moment; false: none came, skip (nil: now)

	mu      sync.Mutex
	last    time.Time // when the last collection started
	pending bool      // one is scheduled for the end of the gap
	running bool      // one is waiting for quiet or collecting
	again   bool      // a request came while one was running
}

// request collects now, or once at the end of the gap since the last one.
// A request while a collection waits for quiet or runs is one more after
// it, at the gap's end: none is dropped, none runs alongside another. Any
// goroutine; the collection runs on the caller's goroutine or a timer's.
func (l *freeOSLimiter) request() {
	l.mu.Lock()
	if l.running {
		l.again = true
		l.mu.Unlock()
		return
	}
	if l.pending {
		l.mu.Unlock()
		return
	}
	if wait := l.gap - time.Since(l.last); !l.last.IsZero() && wait > 0 {
		l.pending = true
		l.mu.Unlock()
		time.AfterFunc(wait, func() {
			l.mu.Lock()
			l.pending = false
			if l.running {
				l.again = true
				l.mu.Unlock()
				return
			}
			l.running = true
			l.mu.Unlock()
			l.collect()
		})
		return
	}
	l.running = true
	l.mu.Unlock()
	l.collect()
}

// collect waits for quiet, then runs one collection, or none when no
// quiet came: the next request tries again (running is set).
func (l *freeOSLimiter) collect() {
	if l.quiet == nil || l.quiet() {
		l.mu.Lock()
		l.last = time.Now()
		l.mu.Unlock()
		l.run()
	}
	l.mu.Lock()
	l.running = false
	again := l.again
	l.again = false
	l.mu.Unlock()
	if again {
		l.request() // the gap from this one applies
	}
}

// The trim's patience with someone at work: a collection waits until
// there has been no input for quietFor, quietMax at most, and is skipped
// then if input came within quietBusy (someone is scrolling: the next
// request tries again).
var (
	quietFor  = 2 * time.Second
	quietMax  = time.Minute
	quietBusy = 500 * time.Millisecond
)

// waitQuiet reports whether to collect now, once there has been no input
// for quietFor: no pointer, scroll, key or text event queued to any
// window's Gio router, whichever widget took it (inputidle; Gio patch 33). A forced collection
// while someone scrolls or types stops the UI goroutine with every other
// one for its stop-the-world phases and then scavenges all free memory
// under the heap lock new allocations need; two of Karim's freeze reports
// of 2026-11-15 (4.2 s and 10.1 s) caught one in progress. Frames don't
// count as activity: a focused composer's caret redraws the window twice
// a second, so a gate on frames never saw quiet and always ran out its
// minute, collecting whatever the person was doing then.
func waitQuiet() bool {
	dl := time.Now().Add(quietMax)
	step := max(quietFor/8, time.Millisecond)
	for inputidle.Since() < quietFor {
		if time.Now().After(dl) {
			return inputidle.Since() >= quietBusy
		}
		time.Sleep(step)
	}
	return true
}
