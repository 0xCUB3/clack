package core

import (
	"context"
	"log"
	"strings"
	"sync"

	"github.com/some-du6e/clack/internal/slack"
)

// hydrateGridConvs fetches conversations on other sub-workspaces of an
// Enterprise Grid org that users.conversations (scoped to one workspace token)
// did not return. client.counts (org_wide_aware=true), users.channelSections.list
// and sidebar.dms all run on the enterprise host and already name every
// conversation across the org; missing IDs are hydrated in batches via Flannel's
// org-wide edge channels/info, with conversations.genericInfo and
// conversations.info / sidebar.dms fallbacks.
//
// When users.conversations already covered every ID (single-workspace Grid),
// nothing is requested.
func (a *App) hydrateGridConvs(ctx context.Context, have []slack.Conversation, counts *slack.Counts, sections []slack.Section, dms []slack.SidebarDM) []slack.Conversation {
	known := make(map[string]bool, len(have))
	for _, c := range have {
		if c.ID != "" {
			known[c.ID] = true
		}
	}
	fromCounts := map[string]bool{}
	fromSections := map[string]bool{}
	dmByID := make(map[string]slack.SidebarDM, len(dms))
	seen := map[string]bool{}
	var missing []string
	add := func(id string) {
		if id == "" || known[id] || seen[id] {
			return
		}
		seen[id] = true
		missing = append(missing, id)
	}
	if counts != nil {
		for _, e := range counts.Channels {
			fromCounts[e.ID] = true
			add(e.ID)
		}
		for _, e := range counts.MPIMs {
			fromCounts[e.ID] = true
			add(e.ID)
		}
		for _, e := range counts.IMs {
			fromCounts[e.ID] = true
			add(e.ID)
		}
	}
	for _, s := range sections {
		for _, id := range s.ChannelIDsPage.ChannelIDs {
			fromSections[id] = true
			add(id)
		}
	}
	for _, d := range dms {
		if d.ID != "" {
			dmByID[d.ID] = d
			add(d.ID)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	// Batch through edge channels/info (100 IDs per request, up to 4 in flight).
	var (
		mu       sync.Mutex
		resolved = make(map[string]slack.Conversation, len(missing))
		wg       sync.WaitGroup
		sem      = make(chan struct{}, 4)
	)
	for i := 0; i < len(missing); i += 100 {
		batch := missing[i:min(i+100, len(missing))]
		wg.Add(1)
		sem <- struct{}{}
		go func(ids []string) {
			defer wg.Done()
			defer func() { <-sem }()
			up := make(map[string]int, len(ids))
			for _, id := range ids {
				up[id] = 0
			}
			var r struct {
				Results []slack.Conversation `json:"results"`
			}
			if err := a.C.Edge(ctx, "channels/info", map[string]any{"check_membership": true, "updated_ids": up}, &r); err != nil {
				log.Printf("boot: grid edge channels/info (%d ids): %v", len(ids), err)
				return
			}
			mu.Lock()
			for _, c := range r.Results {
				if c.ID != "" {
					resolved[c.ID] = c
				}
			}
			mu.Unlock()
		}(batch)
	}
	wg.Wait()

	var unresolved []string
	for _, id := range missing {
		if _, ok := resolved[id]; !ok {
			unresolved = append(unresolved, id)
		}
	}
	if len(unresolved) > 0 {
		for _, c := range a.genericChannels(ctx, unresolved) {
			if c.ID != "" {
				resolved[c.ID] = c
			}
		}
	}

	// Remaining DMs (D…) that neither Flannel nor genericInfo returned:
	// try conversations.info on the enterprise host, else synthesize from sidebar.dms.
	var dmFallbacks []string
	for _, id := range unresolved {
		if _, ok := resolved[id]; ok {
			continue
		}
		if _, ok := dmByID[id]; ok || strings.HasPrefix(id, "D") {
			dmFallbacks = append(dmFallbacks, id)
		}
	}
	if len(dmFallbacks) > 0 {
		var dwg sync.WaitGroup
		dsem := make(chan struct{}, 4)
		for _, id := range dmFallbacks {
			dwg.Add(1)
			dsem <- struct{}{}
			go func(id string) {
				defer dwg.Done()
				defer func() { <-dsem }()
				if c, err := a.C.ConversationInfo(ctx, id); err == nil && c != nil && c.ID != "" {
					mu.Lock()
					resolved[c.ID] = *c
					mu.Unlock()
					return
				}
				if d, ok := dmByID[id]; ok && (d.User != "" || d.IsMPIM) {
					mu.Lock()
					resolved[id] = slack.Conversation{ID: d.ID, User: d.User, IsIM: d.IsIM, IsMPIM: d.IsMPIM, IsOpen: d.IsOpen}
					mu.Unlock()
				}
			}(id)
		}
		dwg.Wait()
	}

	extra := make([]slack.Conversation, 0, len(resolved))
	for _, id := range missing {
		ch, ok := resolved[id]
		if !ok || ch.ID == "" || known[ch.ID] {
			continue
		}
		if ch.IsArchived && !ch.IsIM && !ch.IsMPIM {
			continue
		}
		if fromCounts[ch.ID] {
			if !ch.IsIM && !ch.IsMPIM {
				ch.IsMember = true
			}
		} else if _, isDM := dmByID[ch.ID]; isDM {
			// sidebar.dms lists the viewer's own DMs
		} else if fromSections[ch.ID] && !ch.IsMember && !ch.IsIM && !ch.IsMPIM {
			// Section-only entry that check_membership says the viewer is not in.
			continue
		}
		known[ch.ID] = true
		extra = append(extra, ch)
	}
	if len(extra) > 0 {
		log.Printf("boot: hydrated %d org-wide Enterprise Grid conversations outside %s", len(extra), a.C.Creds.Team)
	}
	return extra
}
