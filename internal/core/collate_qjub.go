package core

import (
	"slices"
	"sync"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
)

// qjub is QJub's sorter, Intl.Collator("en-US", {numeric: true}), built
// once. collate.New matches the locale against every table and sets up a
// new collator on each call (about 3 µs and 10 KB on a CI runner):
// sortName called it per group DM in every snapshot, which α.89's freeze
// report caught on a per-frame snapshot (BenchmarkSortName1700: 1.77 ms
// to 0.77 ms). A Collator keeps its iterators on itself, so it isn't safe
// for concurrent use: every use holds mu.
var qjub struct {
	mu     sync.Mutex
	col    *collate.Collator
	buf    collate.Buffer // reused across key generations (avoids 4+ KB alloc/call)
	keyBuf []byte         // reused flat key blob for section sorting
	built  int            // collators made, for the tests
}

// withQjub runs f with the shared collator, under its lock. f must not
// call withQjub again.
func withQjub(f func(col *collate.Collator)) {
	qjub.mu.Lock()
	defer qjub.mu.Unlock()
	if qjub.col == nil {
		qjub.col = collate.New(language.AmericanEnglish, collate.Numeric)
		qjub.built++
	}
	f(qjub.col)
}

// withQjubBuf runs f with the shared collator plus reusable collation buffer
// and flat key slice, under qjub.mu. f must not retain keyBuf beyond f.
func withQjubBuf(f func(col *collate.Collator, buf *collate.Buffer, keyBuf *[]byte)) {
	qjub.mu.Lock()
	defer qjub.mu.Unlock()
	if qjub.col == nil {
		qjub.col = collate.New(language.AmericanEnglish, collate.Numeric)
		qjub.built++
	}
	qjub.buf.Reset()
	qjub.keyBuf = qjub.keyBuf[:0]
	f(qjub.col, &qjub.buf, &qjub.keyBuf)
	// Cap retained scratch slice if an unusually large section ever grew it.
	if cap(qjub.keyBuf) > 256<<10 {
		qjub.keyBuf = nil
	}
}

// qjubSortStrings sorts names as QJub's sorter does.
func qjubSortStrings(names []string) {
	n := len(names)
	if n < 2 {
		return
	}
	withQjub(func(col *collate.Collator) {
		if n == 2 {
			if col.CompareString(names[0], names[1]) > 0 {
				names[0], names[1] = names[1], names[0]
			}
			return
		}
		// Small slices (e.g. MPIM member lists): CompareString avoids
		// col.SortStrings' per-call collate.Buffer + key slice allocations.
		if n <= 16 {
			slices.SortFunc(names, col.CompareString)
			return
		}
		col.SortStrings(names)
	})
}
