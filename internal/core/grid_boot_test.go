package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
)

// Multi-workspace Enterprise Grid boot: users.conversations on one workspace
// token returns only that sub-workspace's channels, while client.counts,
// users.channelSections.list and sidebar.dms span the whole org. Boot must
// hydrate the missing sub-workspace channels via edge channels/info (and
// conversations.genericInfo fallback), display the org name/icon rather than
// one sub-workspace, and read history in other sub-workspaces via the org host.
func TestGridBootHydratesAllSubWorkspaceChannelsAndOrgHeader(t *testing.T) {
	var (
		mu          sync.Mutex
		histHosts   []string
		edgeBatches int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/")
		if strings.HasPrefix(path, "edge/") {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			switch {
			case strings.HasSuffix(path, "/users/info"):
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"results": []map[string]any{
						{
							"id": "U1", "name": "alex",
							"enterprise_user": map[string]any{
								"id": "U1", "enterprise_id": "E1", "enterprise_name": "Full Org",
								"teams": []string{"T1", "T2", "T3"},
							},
						},
						{"id": "U2", "name": "peer"},
					},
				})
			case strings.HasSuffix(path, "/channels/info"):
				mu.Lock()
				edgeBatches++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"results": []map[string]any{
						{"id": "C_SUB2", "name": "sub2-chan", "is_channel": true, "is_member": true, "context_team_id": "T2"},
						{"id": "C_ARCH", "name": "archived-sub2", "is_channel": true, "is_archived": true, "is_member": true, "context_team_id": "T2"},
						{"id": "C_LEFT", "name": "left-chan", "is_channel": true, "is_member": false, "context_team_id": "T2"},
						{"id": "D_SUB2", "is_im": true, "user": "U2"},
					},
					"failed_ids": []string{"C_SUB3"},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			}
			return
		}

		host, _, _ := strings.Cut(path, "/")
		method := path[strings.LastIndex(path, "/")+1:]
		_ = r.ParseForm()
		switch method {
		case "users.conversations":
			// Sub-workspace T1 only returns its own channel.
			if host != "team" {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "enterprise_is_restricted"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"channels": []map[string]any{
					{"id": "C_SUB1", "name": "sub1-only", "is_channel": true, "context_team_id": "T1"},
				},
			})
		case "client.counts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"channels": []map[string]any{
					{"id": "C_SUB1", "latest": "1.0", "last_read": "1.0"},
					{"id": "C_SUB2", "latest": "2.0", "last_read": "1.0", "has_unreads": true},
					{"id": "C_SUB3", "latest": "3.0", "last_read": "3.0"},
					{"id": "C_ARCH", "latest": "1.0", "last_read": "1.0"},
				},
				"ims": []map[string]any{
					{"id": "D_SUB2", "latest": "4.0", "last_read": "4.0"},
				},
			})
		case "users.channelSections.list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"channel_sections": []map[string]any{
					{
						"channel_section_id": "L_CUSTOM", "name": "Classes", "type": "standard",
						"channel_ids_page": map[string]any{"channel_ids": []string{"C_SUB2", "C_SUB3", "C_LEFT"}},
					},
					{"channel_section_id": "L_CH", "name": "Channels", "type": "channels"},
					{"channel_section_id": "L_DM", "name": "Direct messages", "type": "direct_messages"},
				},
			})
		case "sidebar.dms":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":  true,
				"ims": []map[string]any{{"id": "D_SUB2", "user": "U2", "is_open": true}},
			})
		case "conversations.genericInfo":
			if host != "ent" {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "channel_not_found"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"channels": []map[string]any{
					{"id": "C_SUB3", "name": "sub3-priv", "is_channel": true, "is_private": true, "is_member": true, "context_team_id": "T3"},
				},
			})
		case "conversations.history":
			mu.Lock()
			histHosts = append(histHosts, host+":"+r.PostForm.Get("token"))
			mu.Unlock()
			if host != "ent" && r.PostForm.Get("channel") == "C_SUB2" {
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "channel_not_found"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":       true,
				"messages": []map[string]any{{"ts": "2.0", "user": "U2", "text": "hello from sub2"}},
			})
		case "team.info":
			if r.PostForm.Get("team") == "E1" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": true,
					"team": map[string]any{
						"id": "E1", "name": "Full Org", "domain": "fullorg",
						"icon": map[string]any{"image_88": "https://img.example/org-88.png"},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"team": map[string]any{
					"id": "T1", "name": "Sub-Workspace 1", "domain": "sub1", "enterprise_id": "E1",
					"icon": map[string]any{"image_88": "https://img.example/sub1-88.png"},
				},
			})
		case "team.prefs.get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":    true,
				"prefs": map[string]any{"use_workspace_icon_for_single_workspace_users": true},
			})
		case "users.prefs.get":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "prefs": map[string]any{}})
		case "experiments.getByUser":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "assignments": map[string]any{}})
		case "stars.list":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "items": []any{}})
		case "saved.list":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "saved_items": []any{}})
		case "emoji.list":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "emoji": map[string]any{}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	defer srv.Close()

	c := slack.New(slack.Creds{
		Token: "xoxc-t1", EnterpriseToken: "xoxc-e1", Cookie: "xoxd-1",
		Team: "T1", EnterpriseID: "E1", UserID: "U1",
		TeamURL: srv.URL + "/team/", EnterpriseURL: srv.URL + "/ent/",
	})
	c.EdgeURL = srv.URL + "/edge/"
	a := New(c, store.New(""))
	defer a.Shutdown()

	ctx := context.Background()
	if err := a.Boot(ctx); err != nil {
		t.Fatalf("Boot: %v", err)
	}
	snap := a.Snapshot()
	if snap.Team.Name != "Full Org" {
		t.Errorf("Team.Name = %q, want Full Org", snap.Team.Name)
	}
	if snap.Team.Icon != "https://img.example/org-88.png" {
		t.Errorf("Team.Icon = %q, want org icon", snap.Team.Icon)
	}

	gotIDs := make([]string, 0, len(snap.Convs))
	for _, cv := range snap.Convs {
		gotIDs = append(gotIDs, cv.ID)
	}
	for _, want := range []string{"C_SUB1", "C_SUB2", "C_SUB3", "D_SUB2"} {
		if !slices.Contains(gotIDs, want) {
			t.Errorf("missing org-wide conversation %s; got %v", want, gotIDs)
		}
	}
	for _, unwanted := range []string{"C_ARCH", "C_LEFT"} {
		if slices.Contains(gotIDs, unwanted) {
			t.Errorf("unwanted conversation %s appeared in snapshot; got %v", unwanted, gotIDs)
		}
	}

	var classes []string
	for _, sec := range snap.Sections {
		if sec.ID == "L_CUSTOM" {
			classes = sec.Channels
		}
	}
	if !slices.Contains(classes, "C_SUB2") || !slices.Contains(classes, "C_SUB3") {
		t.Errorf("Classes section = %v, want C_SUB2 and C_SUB3", classes)
	}

	// Opening a channel from sub-workspace T2 must route through the org host.
	page, err := a.History(ctx, "C_SUB2", "")
	if err != nil {
		t.Fatalf("History(C_SUB2): %v", err)
	}
	if len(page.Messages) != 1 || page.Messages[0].Text != "hello from sub2" {
		t.Errorf("History(C_SUB2) = %+v", page.Messages)
	}
	mu.Lock()
	defer mu.Unlock()
	if edgeBatches == 0 {
		t.Error("expected edge channels/info hydration call")
	}
	if len(histHosts) == 0 || histHosts[0] != "ent:xoxc-e1" {
		t.Errorf("conversations.history went to %v, want ent:xoxc-e1", histHosts)
	}
}

func TestGridSingleWorkspaceAndTeamRenameDisplay(t *testing.T) {
	a, f := testApp(t)
	a.C.Creds.EnterpriseID, a.C.Creds.Team = "E1", "T1"
	a.S.Lock()
	a.S.TeamID, a.S.TeamName = "T1", "Solo Workspace"
	a.S.Unlock()
	a.setTeamName("T1", "Solo Workspace")
	a.S.PutUsers([]slack.User{{ID: "USELF", Name: "me", EnterpriseUser: &slack.EnterpriseUser{
		ID: "USELF", EnterpriseID: "E1", EnterpriseName: "Parent Org", Teams: []string{"T1"},
	}}})
	f.reply["team.prefs.get"] = `{"ok":true,"prefs":{"use_workspace_icon_for_single_workspace_users":true}}`
	f.reply["team.info"] = `{"ok":true,"team":{"id":"T1","name":"Solo Workspace","icon":{"image_88":"https://img.example/ws.png"}}}`
	close(a.ready)

	a.refreshTeamIcon(context.Background())
	if got := a.Snapshot().Team.Name; got != "Solo Workspace" {
		t.Fatalf("single-workspace Grid Team.Name = %q, want Solo Workspace", got)
	}

	// Multi-workspace user switches display to the org name; a sub-workspace
	// team_rename must not clobber the org name, while an org rename updates it.
	a.S.PutUsers([]slack.User{{ID: "USELF", Name: "me", EnterpriseUser: &slack.EnterpriseUser{
		ID: "USELF", EnterpriseID: "E1", EnterpriseName: "Parent Org", Teams: []string{"T1", "T2"},
	}}})
	f.reply["team.info"] = `{"ok":true,"team":{"id":"E1","name":"Parent Org","icon":{"image_88":"https://img.example/org.png"}}}`
	a.refreshTeamIcon(context.Background())
	if got := a.Snapshot().Team.Name; got != "Parent Org" {
		t.Fatalf("multi-workspace Grid Team.Name = %q, want Parent Org", got)
	}
	a.handle(rtm("team_rename", map[string]any{"team_id": "T1", "name": "Renamed Sub-Workspace"}))
	if got := a.Snapshot().Team.Name; got != "Parent Org" {
		t.Errorf("sub-workspace rename clobbered org name: %q", got)
	}
	a.handle(rtm("team_rename", map[string]any{"team_id": "E1", "name": "Renamed Org"}))
	if got := a.Snapshot().Team.Name; got != "Renamed Org" {
		t.Errorf("org rename did not update Team.Name: %q", got)
	}
}
