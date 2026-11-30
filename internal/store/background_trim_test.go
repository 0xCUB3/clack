package store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/some-du6e/clack/internal/slack"
)

func TestLoadCacheBaseOnlyAndRestNoClobber(t *testing.T) {
	dir := t.TempDir()

	// Seed a full layout-2 meta.json with users, prefs, emoji, and usergroups.
	s1 := New(dir)
	s1.PutUsers([]slack.User{{ID: "U1", Name: "alice"}})
	s1.PutName("C1", "general")
	s1.SetPrefs(Prefs{EmojiStyle: "apple", DisplayRealNames: true}, map[string]bool{"C2": true})
	s1.SetEmojiList(map[string]string{"party": "https://example.com/party.png", "shipit": "https://example.com/shipit.png"})
	s1.SetUsergroups([]slack.Usergroup{{ID: "S1", Handle: "eng", Name: "Engineering"}})
	if err := s1.SaveCache(); err != nil {
		t.Fatalf("SaveCache: %v", err)
	}

	// Background load: base only, skips emoji and usergroups.
	s2 := New(dir)
	if !s2.LoadCacheBaseOnly() {
		t.Fatal("LoadCacheBaseOnly returned false")
	}
	if _, ok := s2.RawUser("U1"); !ok {
		t.Fatal("expected cached user U1")
	}
	if s2.ChannelName("C1") != "general" {
		t.Fatalf("expected cached channel name general, got %q", s2.ChannelName("C1"))
	}
	if !s2.HasCachedPrefs() {
		t.Fatal("expected cached prefs")
	}
	if n := s2.CustomEmoji.Len(); n != 0 {
		t.Fatalf("expected 0 custom emoji after LoadCacheBaseOnly, got %d", n)
	}
	if len(s2.Groups) != 0 {
		t.Fatalf("expected 0 usergroups after LoadCacheBaseOnly, got %d", len(s2.Groups))
	}

	// Mutate store and call SaveCache: must NOT clobber emoji/usergroups on disk.
	s2.PutName("C3", "random")
	if err := s2.SaveCache(); err != nil {
		t.Fatalf("SaveCache while pending: %v", err)
	}

	// Promote: LoadCacheRest restores emoji and usergroups from disk and clears pending.
	if !s2.LoadCacheRest() {
		t.Fatal("LoadCacheRest returned false")
	}
	if n := s2.CustomEmoji.Len(); n != 2 {
		t.Fatalf("expected 2 custom emoji after LoadCacheRest, got %d", n)
	}
	if len(s2.Groups) != 1 || s2.Groups[0].Handle != "eng" {
		t.Fatalf("expected usergroup eng after LoadCacheRest, got %+v", s2.Groups)
	}

	// Now SaveCache writes the updated store including the restored emoji.
	if err := s2.SaveCache(); err != nil {
		t.Fatalf("SaveCache after LoadCacheRest: %v", err)
	}
	s3 := New(dir)
	s3.LoadCache()
	if s3.ChannelName("C3") != "random" {
		t.Fatalf("expected C3 persisted after SaveCache, got %q", s3.ChannelName("C3"))
	}
	if s3.CustomEmoji.Len() != 2 {
		t.Fatalf("expected 2 custom emoji persisted, got %d", s3.CustomEmoji.Len())
	}
}

func TestLoadCacheBaseOnlyLayout1(t *testing.T) {
	dir := t.TempDir()
	// Legacy layout-1 meta.json (no layout key, emoji appears before users).
	raw := `{"emoji":{"wave":"https://example.com/wave.png"},"usergroups":[{"id":"S1","handle":"ops"}],"users":[{"id":"U9","name":"zoe"}],"channel_names":{"C9":"alerts"}}`
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	s := New(dir)
	if !s.LoadCacheBaseOnly() {
		t.Fatal("LoadCacheBaseOnly failed on layout-1 meta.json")
	}
	if _, ok := s.RawUser("U9"); !ok {
		t.Fatal("expected user U9 from layout-1 base")
	}
	if s.ChannelName("C9") != "alerts" {
		t.Fatalf("expected channel name alerts, got %q", s.ChannelName("C9"))
	}
	if s.CustomEmoji.Len() != 0 {
		t.Fatalf("expected layout-1 emoji skipped in LoadCacheBaseOnly, got %d", s.CustomEmoji.Len())
	}
	// SaveCache must not overwrite disk while rest is skipped.
	s.PutName("C10", "new")
	if err := s.SaveCache(); err != nil {
		t.Fatal(err)
	}
	if !s.LoadCacheRest() {
		t.Fatal("LoadCacheRest failed on layout-1 meta.json")
	}
	if s.CustomEmoji.Len() != 1 {
		t.Fatalf("expected 1 emoji after LoadCacheRest, got %d", s.CustomEmoji.Len())
	}
	if len(s.Groups) != 1 || s.Groups[0].Handle != "ops" {
		t.Fatalf("expected usergroup ops after LoadCacheRest, got %+v", s.Groups)
	}
}

func TestTrimForBackgroundPreservesNotificationState(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	s.Lock()
	s.Self = slack.User{ID: "U1", Name: "me"}
	s.TeamID = "T1"
	s.TeamName = "Acme"
	s.Unlock()
	s.PutUsers([]slack.User{{ID: "U2", Name: "bob"}})
	s.PutConv(slack.Conversation{ID: "C1", Name: "general", IsMember: true})
	s.SetCounts(&slack.Counts{
		Channels: []slack.CountEntry{{ID: "C1", HasUnreads: true, MentionCount: 2, Latest: "100.0"}},
	})
	s.SetEmojiList(map[string]string{"cat": "https://example.com/cat.png"})
	s.SetUsergroups([]slack.Usergroup{{ID: "S1", Handle: "devs"}})
	s.SetMyUsergroups([]string{"S1"})
	s.SetLatest("C1", []slack.Message{{TS: "100.0", Text: "hello"}}, false)
	s.SetThread("C1", "100.0", []slack.Message{{TS: "100.0", Text: "root"}, {TS: "101.0", Text: "reply"}})
	if err := s.SaveCache(); err != nil {
		t.Fatal(err)
	}

	s.TrimForBackground()

	// Heavy foreground-only state dropped.
	if len(s.TimelineIDs()) != 0 {
		t.Fatalf("expected timelines cleared, got %v", s.TimelineIDs())
	}
	if s.CustomEmoji.Len() != 0 {
		t.Fatalf("expected custom emoji cleared, got %d", s.CustomEmoji.Len())
	}
	if len(s.Groups) != 0 {
		t.Fatalf("expected full usergroup records cleared, got %d", len(s.Groups))
	}

	// Notification/badge/switcher state preserved.
	if s.SelfID() != "U1" || s.TeamName != "Acme" {
		t.Fatalf("expected Self/Team preserved, got self=%q team=%q", s.SelfID(), s.TeamName)
	}
	if _, ok := s.Conv("C1"); !ok {
		t.Fatal("expected conversation C1 preserved")
	}
	if cnt, ok := s.Count("C1"); !ok || cnt.MentionCount != 2 {
		t.Fatalf("expected count preserved, got ok=%v cnt=%+v", ok, cnt)
	}
	if _, ok := s.RawUser("U2"); !ok {
		t.Fatal("expected user U2 preserved")
	}
	if s.Usergroups["S1"] != "devs" || !s.MyGroups["S1"] {
		t.Fatalf("expected Usergroups handle & MyGroups preserved, got %v %v", s.Usergroups, s.MyGroups)
	}

	// Disk meta.json must survive SaveCache while trimmed.
	if err := s.SaveCache(); err != nil {
		t.Fatal(err)
	}
	if !s.LoadCacheRest() {
		t.Fatal("LoadCacheRest after trim failed")
	}
	if s.CustomEmoji.Len() != 1 {
		t.Fatalf("expected custom emoji restored from meta.json, got %d", s.CustomEmoji.Len())
	}
}
