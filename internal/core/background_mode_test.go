package core

import (
	"context"
	"testing"
	"time"

	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
)

func TestBackgroundModeLeanBootPromoteAndDemote(t *testing.T) {
	fs := bootFS(t)
	count, _ := bootCalls(t, fs, false)
	cacheDir := t.TempDir()

	// Pre-populate meta.json with custom emoji so we prove background boot
	// neither decodes it from disk nor calls emoji.list over the network.
	seed := store.New(cacheDir)
	seed.PutUsers([]slack.User{{ID: fs.Creds().UserID, Name: "self"}})
	seed.SetEmojiList(map[string]string{"parrot": "https://example.com/parrot.gif"})
	if err := seed.SaveCache(); err != nil {
		t.Fatalf("seed SaveCache: %v", err)
	}

	a := New(slack.New(fs.Creds()), store.New(cacheDir))
	t.Cleanup(a.Shutdown)
	a.SetBackgroundMode(true)
	if !a.IsBackgroundMode() {
		t.Fatal("expected IsBackgroundMode true")
	}

	ctx, cancel := context.WithTimeout(context.Background(), bootWait)
	defer cancel()
	if err := a.Boot(ctx); err != nil {
		t.Fatalf("background Boot: %v", err)
	}

	// Core conversation & count state loaded, but custom emoji and message
	// prefetching were skipped.
	a.S.RLock()
	convCount := len(a.S.Convs)
	var firstConvID string
	for id := range a.S.Convs {
		firstConvID = id
		break
	}
	a.S.RUnlock()
	if convCount == 0 {
		t.Fatal("expected conversations loaded in background mode")
	}
	if n := a.S.CustomEmoji.Len(); n != 0 {
		t.Fatalf("expected 0 custom emoji in background mode, got %d", n)
	}
	if got := count("emoji.list"); got != 0 {
		t.Fatalf("expected 0 emoji.list calls in background mode, got %d", got)
	}
	if len(a.S.TimelineIDs()) != 0 {
		t.Fatalf("expected no prefetched timelines in background mode, got %v", a.S.TimelineIDs())
	}

	// Promote to foreground: custom emoji restores from meta.json asynchronously.
	a.SetBackgroundMode(false)
	deadline := time.Now().Add(5 * time.Second)
	for a.S.CustomEmoji.Len() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if a.S.CustomEmoji.Len() == 0 {
		t.Fatal("expected custom emoji hydrated after promoting to foreground")
	}

	// Put a timeline and cached file, then demote back to background.
	a.S.SetLatest(firstConvID, []slack.Message{{TS: "100.0", Text: "msg"}}, false)
	a.files.put("https://files.slack.com/f1", fileEntry{data: []byte("bytes"), mime: "text/plain"})
	a.SetBackgroundMode(true)

	if len(a.S.TimelineIDs()) != 0 {
		t.Fatalf("expected timelines trimmed on demote, got %v", a.S.TimelineIDs())
	}
	if a.S.CustomEmoji.Len() != 0 {
		t.Fatalf("expected custom emoji trimmed on demote, got %d", a.S.CustomEmoji.Len())
	}
	if _, ok := a.files.get("https://files.slack.com/f1"); ok {
		t.Fatal("expected fileCache cleared on demote")
	}
	a.S.RLock()
	afterConvs := len(a.S.Convs)
	a.S.RUnlock()
	if afterConvs == 0 {
		t.Fatal("expected conversations preserved after demote")
	}
}

func BenchmarkLoadCacheBaseOnly(b *testing.B) {
	fs := perfServer(b)
	dir := b.TempDir()
	a := bootOnce(b, fs, dir)
	time.Sleep(time.Second)
	_ = a.Close()
	shutdown(a)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		store.New(dir).LoadCacheBaseOnly()
	}
}
