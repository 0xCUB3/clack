package core

import (
	"bytes"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/collate"

	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/store"
)

// Slack's sidebar rules, ported from its web client (build a84662d2d135,
// 2026-11-08; public CDN chunks a.slack-edge.com/bv1-13-br/). Module ids
// are webpack ids in gantry-v2-async-client-boot-{shared,render} and
// modern.vendor:
//
//   - candidates (boot-render lJBI / application XkwK): member, unarchived
//     channels; DMs and group DMs only when open (is_open), unread, with a
//     draft (hasDraftByChannelId: drafts.go sidebarDrafts) or a huddle
//     on (huddleChannelIds: the huddle UI's, SetHuddleChannels); never
//     DMs with deleted users, the USEARCH / UCHANNELEXPERT system users,
//     or Slackbot's while its tab or link shows (slackbotDMHidden).
//   - each section's filter (boot-render 0Eub + boot-shared aQqV, ij26):
//     the channel_sections pref's "sidebar" value when the global
//     sidebar_behavior is "hide_read_channels_unless_starred" (Custom by
//     section), otherwise derived from sidebar_behavior.
//   - per-row hiding (boot-render lJBI): "active" hides channels Slack's
//     server marked dormant (properties.is_dormant, modern.vendor QzJY)
//     when the filter_dormant_channels experiment is on; "hid" hides read
//     rows; "mentions" keeps only rows with a badge; muted rows leave the
//     sidebar unless show_muted_items_outside_sidebar_menus; a draft or a
//     huddle keeps a row of an expanded section.
//   - sort (boot-shared O/sM, s0VO; boot-render lJBI): per-section "sort"
//     pref or the global channel_sort; DM sections default to recent
//     activity under the dm_recency_sort_rollout experiment. Rows go in
//     groups (mentions first with boost_mentions, Slackbot, self-DM, …),
//     muted rows after the rest.

// sidebarExp is the experiments the rules depend on.
type sidebarExp struct {
	filterDormant bool // filter_dormant_channels
	improveMute   bool // improve_mute_pref
	dmRecency     bool // dm_recency_sort_rollout: without_edu | with_edu
	dmHistory     bool // programmable_sidebar_dm_history
}

// defaultSidebarExp is what experiments.getByUser answered for the test
// account on 2026-11-08, used until (or unless) Clack's own call answers.
var defaultSidebarExp = sidebarExp{filterDormant: true, improveMute: true, dmRecency: true}

// defaultExperimentGroups mirrors defaultSidebarExp for the rail's
// experiments (rail.go).
var defaultExperimentGroups = map[string]string{
	"filter_dormant_channels": "on", "improve_mute_pref": "on", "dm_recency_sort_rollout": "without_edu",
	"unified_file_picker": "on", // the folders' add menu (views/folder_tab_more.go), the account's group of 2026-11-13
	// a chart's Copy as image (popups/chart_menu.go), as the account has it
	"data_visualization_copy_image": "on",
	"looping_video_option":          "on", // the inline video player's loop (videoplayer), as the account has it
	"clips_pip":                     "on", // the mini player (videoplayer/pip.go), as the account has it
	// /feedback's dialog and its note (composer/slash_local.go,
	// popups/user_feedback.go), as the account has them
	"slash_feedback_in_modal": "on", "slash_feedback_modal_warning": "on",
	// the picker's Halloween emoji pack call to action (emoji_pack_cta.go):
	// off, as the account has it
	"slack_seasonal_delight": "off",
	// the audio player's card gets the speed and transcript controls
	// (videoplayer/audio.go), as the account has it
	"transcribe_opt_in_ui_v2": "on",
	// search and the switcher, as experiments.getByUser had them on
	// 2026-11-10 (docs/EXPERIMENTS.md); the recents experiments only
	// matter once Slack's own answer is in
	"search_autocomplete_promote_exact_name_matches": "treatment_5",
	"activity_inbox": "on", "agent_tasks": "on", "agents_landing_page": "on", "later_todos": "on",
	// the Activity page's layout toggle sits in its header (5Ns/ XW; the
	// live audit, docs/VIEWS-AUDIT.md): its density is the global pref
	"activity_global_settings": "on",
	// the Agents & tools peek's session menu strings and Rename
	// (rail_peek_agents_menu.go), as the account has them (2026-11-13)
	"agent_ux_august2026_release_translations": "on", "agent_channel_thread_naming": "on",
	// the Activity experiments as experiments.getByUser had them on
	// 2026-11-10 (activity_agent.go, docs/ACTIVITY.md "Experiments")
	// (nested_secondary_view, which the detail panel's needs, is the
	// thread pane's below)
	"activity_entry_layout_revisions_2": "on", "activity_inbox_remove_persistent_detail_panel": "on",
	"activity_bot_item_type_reads": "on", "activity_automations_only": "on", "exclude_automations_filter": "on",
	"agent_status_in_activity": "on",
	// the section menus (ui/section_menu.go)
	"sidebar_section_search": "on", "mute_channel_edu": "on",
	// code channels (codechannel.go), as experiments.getByUser had them on 2026-11-08
	"session_channels": "on", "session_channel_views": "on", "code_channels_naming": "on",
	// agents and code channels (exp-agents-code, the account on 2026-11-10): the
	// member count, plan and task blocks, auto-closing stale code channels
	"agent_member_channel_count": "on", "plan_block_coding_enhancements": "on", "code_channels_auto_close": "on",
	"session_channels_slug_peek":         "on", // 2026-11-13: a channel-tab slug with a peek opens no channel card
	"agent_streaming_slimmer_task_cards": "on", "app_thread_nugget_fe": "on", "app_nugget_refinement": "on",
	// Navigation > "Show Agents in direct messages" shows in the live
	// dialog (TabRail: Mq && n7)
	"agents_in_dm_sidebar": "on", "agents_in_dm_sidebar_pref": "on",
	// Home > "Show suggestions for getting started in new channels" shows
	// in the live dialog, and EnableChannelJoinExperiencePref draws it only
	// under isAutoSortRolloutActive: suggested_sections_auto_sort_v2 is on
	"suggested_sections_auto_sort_v2": "on",
	// Accessibility > "Lists keyboard interactions" shows in the live
	// dialog (ListsTabbingPref returns null without it), and the Lists
	// grid's Tab navigation follows it (listview/keys.go)
	"lists_tabbing_navigation": "on",
	// channel details has "Agents & apps" and "Automations" tabs
	// (views/details.go setTabs) and keeps who may manage tabs in Settings
	// (move_channel_tabs_settings), as on the account
	"channel_details_agents_apps_tab": "on", "move_channel_tabs_settings": "on",
	// Appearance > "Always use dark color mode when in focus mode." shows in
	// the live dialog, which ThemeColorModeContainer draws only under
	// silent_sidebar (focus mode, ui/focus_mode.go); the Availability page
	// is availability_prefs_section's (AvailabilitySection)
	"silent_sidebar": "on", "availability_prefs_section": "on",
	// message rows (ui/messages; docs/EXPERIMENTS.md, the Messages package),
	// as experiments.getByUser had them on 2026-11-10
	"system_messages_redesign_m1": "on", "flat_message_heading_scale": "on", "portable_content_composer": "treatment",
	"message_actions_truncate": "on", "unread_thread_indication_in_replybar": "on", "agent_identity_overrides": "on",
	"forward_message_card": "on", "giphy_fixed_width": "on", "truncated_url_hover_card": "on",
	// the sidebar's text filter and its milestones, and temporary mutes
	// (experiments.getByUser on 2026-11-10: sidebar_filter.go, temp_mute.go);
	// the input is there from the first frame
	"sidebar_text_filter": "on", "sidebar_text_filter_m2": "on", "sidebar_text_filter_m3": "on", "temp_mute": "on",
	// the sidebar's organize mode bar gets Leave (ui/sidebar_organize.go)
	"bulk_leave_channels_from_sidebar": "on",
	"thread_root_selected_state":       "on", // the selected thread root (ui/messages/active_thread.go)
	// the thread pane (docs/THREADS-AUDIT.md, live 2026-11-10): nested below
	// the channel header at the 40% default width, the smaller header (15px
	// title, controls 4px apart), the reply bar's hover-only last reply; no
	// thread_header_mute_button (no bell in the header)
	"nested_secondary_view": "on", "secondary_view_default_width": "on", "smaller_secondary_headers": "on",
	// huddles (ui/huddleui/experiments.go), as experiments.getByUser had
	// them on 2026-11-10
	"huddle_join_from_preview": "on", "huddles_link_v2": "on", "huddles_preview_v2": "on", "huddles_alone_timeout": "on",
	"huddles_av_button_permission_handling": "on", "huddles_awareness_timestamp": "on", "huddles_discovery_calls": "treatment",
	"huddles_miles_davis": "on", "huddles_missed_notification": "on", "huddles_multi_device": "treatment",
	"huddles_mva_window": "on", "huddles_screenshare_popout": "on", "huddles_screenshare_share_audio": "on",
	"huddles_switch_microphone_helper": "on",
	// every other experiment Clack reads, as experiments.getByUser had it
	// on 2026-11-13 (testdata/account_experiments.json; TestDefaultExperimentsMatchAccount)
	"a11y_no_auto_highlight_search_multi_select": "on", "agent_badge": "on", "agentforce_deprecation": "on",
	"agent_channel_header": "on", "sc_remove_full_access_user": "on", // exp_wave10.go
	"agents_in_channels_improvements": "on", "ai_channel_exclusions": "on",
	"autocomplete_affinity_ml_model": "on", "autocomplete_demote_flannel_passthrough_rltv_exact_match": "on",
	"autocomplete_frequently_used_emojis_frecency": "on", "basic_select_placeholder_option": "on",
	"canvas_comment_only_mode": "on", "canvas_table_of_contents": "on",
	"channel_header_with_agents": "on", "channel_join_experience_with_agents": "on",
	"defer_notification_3p_streaming": "on", "desktop_search_recents_read": "on",
	"desktop_search_recents_write": "on", "draft_management_in_composer": "treatment",
	"emoji_exact_match_boost": "on", "emoji_skin_tone_picker_improvement": "on",
	"enable_new_channel_settings": "on", "enable_wfb_ai_answer_step": "on",
	"feat_flag_message_hide_replies": "on", "file_trash_updates": "on", "flag_custom_mpdm_names": "on",
	"flag_xorg_external_team_check": "on", "flag_xorg_refinement": "treatment",
	"focus_mode_custom_duration": "treatment", "force_native_notifications": "off", "frontline_users": "on",
	"ia4_slash_command_fe": "on", "invite_slash_command_in_threads": "on", "list_channel_tab_show_view_name_fe": "on",
	"lists_channel_tabs_default_view": "on", "lists_export_enrichment": "on",
	"lists_file_backed_templates": "on", "lists_grid_todos": "on",
	"miles_davis_themes": "on", "mpdm_default_exclude_history_clients_webapp": "on", "mpdm_naming": "on",
	"mpdm_notifications_advanced_option": "on", "omni_date_quick_filters": "on", "profile_photo_comp": "on",
	"schedule_send_forwards": "on", "sc_mpdm_naming": "on", "semantic_emoji_matching": "on",
	"session_channels_inline_diff": "on", "show_as_agent": "on", "slackbot_unread_v2": "on",
	"slackified_checkbox": "on", "slack_kit_v2_button": "on", "status_improvements": "on",
	"unarchive_channel_banner_polish": "on", "unified_files_3p_primary_custom_sections": "on",
	"updated_scheduled_sends_desktop": "on", "vip_section_pref": "on", "workflow_execution_window": "on",
	// an agent task's schedule line (agent_task_schedule.go)
	"wfb_schedule_on_last_day_of_month": "on", "wfb_scheduled_trigger_time_buckets": "on",
	"slackbot_mcp_tasks_card_auto_collapse_when_complete": "on", // a task card closes when done (ui/blockkit/agent.go)
}

func (a *App) sidebarExperiments() sidebarExp {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.exp == nil {
		return defaultSidebarExp
	}
	return *a.exp
}

// Section filters (the channel_sections "sidebar" pref values).
const (
	filterAll      = "all"
	filterActive   = "active"
	filterHideRead = "hid"
	filterMentions = "mentions"
)

func isWindowFilter(f string) bool { return f == "today" || f == "d7" || f == "d30" }

// windowDays is how many days before today a DM history window reaches.
var windowDays = map[string]int{"today": 0, "d7": 6, "d30": 29}

// sidebarBehavior normalises the sidebar_behavior pref (hHm/).
func sidebarBehavior(p store.Prefs) string {
	switch b := p.SidebarBehavior; b {
	case "", "hide_read_channels", "hide_read_channels_unless_starred", "show_mentions_only", "hide_inactive_channels":
		return b
	}
	return ""
}

// paidTeam: Hack Club is on Enterprise Grid.
const paidTeam = true

// defaultSectionFilter is aQqV.I: a section's filter from the global
// sidebar_behavior.
func defaultSectionFilter(typ, behavior string, e sidebarExp) string {
	c := filterAll
	if e.filterDormant {
		c = filterActive
	}
	dm := typ == "direct_messages"
	if e.dmHistory && paidTeam && dm && (behavior == "hide_inactive_channels" || behavior == "hide_read_channels_unless_starred") {
		return "d7"
	}
	switch behavior {
	case "hide_inactive_channels":
		return filterActive
	}
	if typ == "coding_channels" {
		return c
	}
	switch behavior {
	case "hide_read_channels":
		return filterHideRead
	case "":
		return filterAll
	case "show_mentions_only":
		if dm {
			return filterHideRead
		}
		return filterMentions
	case "hide_read_channels_unless_starred":
		switch typ {
		case "standard", "stars":
			return c
		case "channels", "direct_messages", "org_channels", "recent_apps", "shared_channels", "slack_connect":
			return filterHideRead
		}
		return c
	}
	return filterAll
}

// sectionFilter is the getChannelSectionPref(id, "sidebar") case of 0Eub.
func sectionFilter(typ, id string, p store.Prefs, e sidebarExp) string {
	behavior := sidebarBehavior(p)
	pref := p.SectionPrefs[id]["sidebar"]
	dmHist := e.dmHistory && typ == "direct_messages"
	l := pref // ij26.K
	switch {
	case isWindowFilter(l) && !dmHist:
		l = filterActive
	case dmHist && (l == filterActive || l == filterAll):
		l = "d30"
	}
	known := l == filterAll || l == filterHideRead || l == filterMentions || l == filterActive || isWindowFilter(l)
	if paidTeam && l != "" && known && behavior == "hide_read_channels_unless_starred" {
		if typ == "direct_messages" && l == filterMentions {
			return filterHideRead
		}
		return l
	}
	return defaultSectionFilter(typ, behavior, e)
}

// rowState is what the row filter and the sort need about a conversation.
type rowState struct {
	unread, badge, muted, dormant bool
	// draft and huddle are lJBI's hasDraftByChannelId and huddleChannelIds
	// for the row (sidebarKeep)
	draft, huddle bool
	latest        string
}

// keepRow is lJBI's per-row filter for a row in a section with filter f
// (not in edit mode). collapsed is the section's state R: a collapsed
// section keeps its unread rows only, muted ones included. In an expanded
// one a draft keeps the row whatever the filter (a dormant one too), and
// a huddle keeps it unless it's dormant under "active" or muted and
// hidden as such.
func keepRow(r rowState, f string, windowHidden, collapsed bool, p store.Prefs, e sidebarExp) bool {
	hideDormant := f == filterActive
	showRead := f == filterAll
	hideAllButMentions := f == filterMentions
	hideRead := f == filterHideRead || hideAllButMentions || windowHidden
	hideMuted := p.ShowMutedOutside // getSidebarShouldHideMutedItems
	if e.improveMute {
		hideMuted = !p.ShowMutedOutside
	}
	if e.improveMute && (r.draft || r.badge) && !collapsed {
		return true
	}
	if e.filterDormant && hideDormant && !r.draft && r.dormant {
		return false
	}
	if e.improveMute && hideMuted && r.muted && !collapsed {
		return false
	}
	if (showRead || r.huddle || r.draft) && !collapsed {
		return true
	}
	if !e.improveMute && r.badge {
		return true
	}
	if !hideMuted && r.muted && !e.improveMute {
		return false
	}
	if hideRead && hideAllButMentions && !r.badge {
		return false
	}
	if (hideRead || collapsed) && !r.unread {
		return false
	}
	return true
}

// windowCutoff is the unix time a DM history window starts (local midnight
// minus the window's days).
func windowCutoff(f string, now time.Time) int64 {
	d := windowDays[f]
	y, m, day := now.Date()
	return time.Date(y, m, day-d, 0, 0, 0, 0, now.Location()).Unix()
}

// sectionSort is getChannelSectionSortOrder (O/sM): "default"
// (alphabetical), "recent" or "priority".
func sectionSort(typ, id string, p store.Prefs, e sidebarExp) string {
	secPref := p.SectionPrefs[id]["sort"]
	dm := typ == "direct_messages"
	dmRecency := e.dmRecency || (e.dmHistory && p.ChannelSort == "default")
	if dmRecency && dm && secPref == "" || typ == "coding_channels" && secPref == "" {
		return "recent"
	}
	global := p.ChannelSort
	if paidTeam {
		switch secPref {
		case "priority", "default", "recent":
			return secPref
		}
	}
	switch global {
	case "priority":
		return "priority"
	case "recent":
		return "recent"
	case "recent_dms":
		if dm {
			return "recent"
		}
	}
	return "default"
}

// Sort groups (lJBI's eL), in display order.
const (
	grpSlackbotMention = iota
	grpYouMention
	grpMentions
	grpPrivateMentions
	grpImsMentions
	grpSlackbot
	grpYou
	grpInviter
	grpOnlineDms
	grpMpDms
	grpEverythingElse
	grpPrivate
	grpIms
	grpYouNewTeam
)

// sortRow is one row being sorted.
type sortRow struct {
	id, name, kind, user string
	priority             float64
	latestF              float64
	group                int
	keyStart, keyEnd     int32
	expanded, folded     bool
	rowState
}

// sortGroup places a row (lJBI's group function; inviter and online-first
// DMs do not apply: Clack has no inviter, and online-first sorting needs a
// team under 50 people).
func sortGroup(r sortRow, inDMSection bool, sortOrder, self string, p store.Prefs) int {
	// lJBI: l=s&&G&&!v; v needs blended priorities (programmable_sidebar, off)
	mention := p.BoostMentions && r.badge
	if r.kind == "private" && p.SeparatePrivate {
		if mention {
			return grpPrivateMentions
		}
		return grpPrivate
	}
	if r.kind == "im" && (r.user == "USLACKBOT") {
		if mention {
			return grpSlackbotMention
		}
		return grpSlackbot
	}
	if r.kind == "im" && r.user == self && self != "" {
		switch {
		case inDMSection: // shouldBumpInviter is set for DM sections
			return grpYouNewTeam
		case mention:
			return grpYouMention
		}
		return grpYou
	}
	if (r.kind == "im" || r.kind == "mpim") && (p.UndoIntermix || inDMSection) {
		if mention {
			return grpImsMentions
		}
		return grpIms
	}
	if mention {
		return grpMentions
	}
	return grpEverythingElse
}

// sortSectionRows orders a section like Slack: unmuted rows, then muted
// ones; within each, by group, then by the section's sort.
func sortSectionRows(rows []sortRow, inDMSection bool, sortOrder, self string, p store.Prefs) []string {
	sortSectionRowsInPlace(rows, inDMSection, sortOrder, self, p)
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.id
	}
	return out
}

// sortSectionRowsInPlace sorts rows in place without intermediate maps or
// per-comparison Unicode collation passes (precomputing each row's UCA key
// once into a single flat buffer).
func sortSectionRowsInPlace(rows []sortRow, inDMSection bool, sortOrder, self string, p store.Prefs) {
	if len(rows) <= 1 {
		return
	}
	recent := sortOrder == "recent"
	for i := range rows {
		rows[i].group = sortGroup(rows[i], inDMSection, sortOrder, self, p)
		if recent {
			rows[i].latestF = tsFloat(rows[i].latest)
		}
	}
	// Precompute collation keys once per row (O(N)) into qjub's reusable
	// buffer and sort inside the lock so neither collate.Buffer nor keyBlob
	// is allocated per section.
	withQjubBuf(func(col *collate.Collator, buf *collate.Buffer, keyBuf *[]byte) {
		keyBlob := *keyBuf
		for i := range rows {
			start := int32(len(keyBlob))
			k := col.KeyFromString(buf, rows[i].name)
			keyBlob = append(keyBlob, k...)
			rows[i].keyStart = start
			rows[i].keyEnd = int32(len(keyBlob))
			buf.Reset()
		}
		*keyBuf = keyBlob
		alpha := func(a, b sortRow) int {
			if a.name == b.name {
				return 0
			}
			return bytes.Compare(keyBlob[a.keyStart:a.keyEnd], keyBlob[b.keyStart:b.keyEnd])
		}
		cmp := alpha
		switch sortOrder {
		case "recent":
			cmp = func(a, b sortRow) int {
				if a.latestF == b.latestF {
					return alpha(a, b)
				}
				if a.latestF > b.latestF {
					return -1
				}
				return 1
			}
		case "priority":
			cmp = func(a, b sortRow) int {
				pa, pb := a.priority, b.priority
				if pa == 0 {
					pa = -1
				}
				if pb == 0 {
					pb = -1
				}
				if pa != pb {
					if pa > pb {
						return -1
					}
					return 1
				}
				return alpha(a, b)
			}
		}
		slices.SortStableFunc(rows, func(ri, rj sortRow) int {
			if ri.muted != rj.muted {
				if !ri.muted {
					return -1
				}
				return 1
			}
			if ri.group != rj.group {
				if ri.group < rj.group {
					return -1
				}
				return 1
			}
			return cmp(ri, rj)
		})
	})
}

func tsFloat(ts string) float64 {
	if ts == "" {
		return 0
	}
	f, _ := strconv.ParseFloat(ts, 64)
	return f
}

// systemDMUsers are users whose DMs never show in the sidebar.
var systemDMUsers = map[string]bool{"USEARCH": true, "UCHANNELEXPERT": true}

// slackbotID is Slackbot's user (s8g3 Q$; s0AY isChannelSlackbotIm).
const slackbotID = "USLACKBOT"

// sidebarKeep is what keeps a conversation lJBI would otherwise drop:
// hasDraftByChannelId (drafts.go sidebarDrafts) and huddleChannelIds (the
// huddle UI's, SetHuddleChannels). A closed DM or group DM with either is
// still a candidate, and either keeps a row an expanded section's filter
// would hide (keepRow).
type sidebarKeep struct {
	draft, huddle map[string]bool
}

// sidebarKeeps reads both sets once, for one build of the sections.
func (a *App) sidebarKeeps() sidebarKeep {
	return sidebarKeep{draft: a.sidebarDrafts(), huddle: a.huddleChannels()}
}

// SetHuddleChannels hands the sidebar rules Slack's huddleChannelIds
// (client-boot b0mi jg, through YovN): the conversations whose huddle has
// someone in it, yours included. The huddle UI keeps that state (the rooms
// sh_room_* and edge huddles/list fill, which the rows' huddle suffix
// draws), so core asks f each time it builds the sections, from any
// goroutine, and the UI asks for new sections when the set changes.
func (a *App) SetHuddleChannels(f func() map[string]bool) {
	a.mu.Lock()
	a.huddleChans = f
	a.mu.Unlock()
}

func (a *App) huddleChannels() map[string]bool {
	a.mu.Lock()
	f := a.huddleChans
	a.mu.Unlock()
	if f == nil {
		return nil
	}
	return f()
}

// slackbotDMHidden is OpEF AZ (shouldHideSlackbotDmFromSidebar). While
// Slackbot big mode is on (w7YO Yc, the rail's Slackbot tab) or the
// sidebar shows the Slackbot link (OpEF gW shouldShowSlackbotLink:
// slackbot_ia_prototype, Slack AI's Slackbot with its sidebar education,
// onboarding, sampling, joiner onboarding), Slackbot's own DM leaves the
// sidebar. lJBI drops it from the candidates and from every default
// section, so there is one way to Slackbot, not two. The tab and the link
// both open Slack AI's Slackbot view, which Clack doesn't have (rail.go
// keeps the Slackbot tab off for the same reason), so slackbotView is
// false and the DM stays in Apps.
func (a *App) slackbotDMHidden() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.slackbotView
}

// dmCandidate reports whether a DM or group DM is a sidebar candidate
// (lJBI): never an archived one, one with a deleted member or a system
// user, or Slackbot's while its tab or link shows; then an open one, or a
// closed one that is unread, has a draft or has a huddle on.
func (a *App) dmCandidate(id string, keep sidebarKeep) bool {
	c, ok := a.S.Conv(id)
	if !ok {
		return false
	}
	if c.IsArchived {
		return false
	}
	if c.IsIM {
		if systemDMUsers[c.User] || c.User == slackbotID && a.slackbotDMHidden() {
			return false
		}
		// lJBI's deletedMembers (gIKW G): a selector over every member,
		// which records no hit and asks for nothing
		if u, ok := a.S.RawUser(c.User); ok && u.Deleted {
			return false
		}
	}
	if a.dmOpen(id) || keep.draft[id] || keep.huddle[id] {
		return true
	}
	e, _ := a.S.Count(id)
	return e.HasUnreads // closed but unread: Slack still lists it
}

// applySectionRules filters and sorts every section in place.
func (a *App) applySectionRules(out []Section, names map[string]string, keep sidebarKeep, now time.Time) {
	e := a.sidebarExperiments()
	sel := a.selectedID()
	selExt, hasSelExt := a.selectedExt()
	a.S.RLock()
	p := a.S.Prefs
	muted := a.S.Muted
	self := a.S.Self.ID
	convsMap := a.S.Convs
	countsMap := a.S.Counts
	hideMuted := p.ShowMutedOutside // as in keepRow
	if e.improveMute {
		hideMuted = !p.ShowMutedOutside
	}
	for i := range out {
		sec := &out[i]
		f := sectionFilter(sec.Type, sec.ID, p, e)
		order := sectionSort(sec.Type, sec.ID, p, e)
		inDM := sec.Type == "direct_messages"
		var cutoff int64
		if inDM && isWindowFilter(f) {
			cutoff = windowCutoff(f, now)
		}
		all := make([]sortRow, 0, len(sec.Channels))
		for _, id := range sec.Channels {
			c, ok := convsMap[id]
			if !ok && hasSelExt && selExt.ID == id {
				c, ok = selExt, true
			}
			if !ok {
				continue
			}
			var cnt slack.CountEntry
			var hasCount bool
			if ce := countsMap[id]; ce != nil {
				cnt, hasCount = *ce, true
			}
			r := sortRow{id: id, name: names[id], user: c.User, priority: c.Priority, rowState: rowState{
				unread: cnt.HasUnreads || cnt.MentionCount > 0, badge: cnt.MentionCount > 0,
				muted: muted[id], dormant: c.Dormant(), latest: cnt.Latest,
				draft: keep.draft[id], huddle: keep.huddle[id],
			}}
			switch {
			case c.IsIM:
				r.kind = "im"
			case c.IsMPIM:
				r.kind = "mpim"
			case c.IsPrivate || c.IsGroup:
				r.kind = "private"
			default:
				r.kind = "channel"
			}
			windowHidden := cutoff > 0 && (c.IsIM || c.IsMPIM) && hasCount && (cnt.Latest == "" || tsFloat(cnt.Latest) < float64(cutoff))
			r.expanded = keepRow(r.rowState, f, windowHidden, false, p, e)
			r.folded = keepRow(r.rowState, f, windowHidden, true, p, e)
			if id == sel { // lJBI: the open conversation's row always shows, collapsed or not
				r.expanded, r.folded = true, true
			}
			all = append(all, r)
		}
		sortSectionRowsInPlace(all, inDM, order, self, p)
		sec.Filter, sec.Sort = f, order
		sec.All = make([]string, 0, len(all))
		sec.Channels = make([]string, 0, len(all))
		sec.CollapsedChannels = nil
		sec.HiddenRead, sec.HiddenMuted, sec.HiddenDormant, sec.HiddenUnread = nil, nil, nil, nil
		for _, r := range all {
			sec.All = append(sec.All, r.id)
			if r.expanded {
				sec.Channels = append(sec.Channels, r.id)
			} else {
				switch {
				case r.muted && hideMuted:
					sec.HiddenMuted = append(sec.HiddenMuted, r.id)
				case r.dormant && e.filterDormant && f == filterActive:
					sec.HiddenDormant = append(sec.HiddenDormant, r.id)
				case r.unread:
					sec.HiddenUnread = append(sec.HiddenUnread, r.id)
				default:
					sec.HiddenRead = append(sec.HiddenRead, r.id)
				}
			}
			if r.folded {
				sec.CollapsedChannels = append(sec.CollapsedChannels, r.id)
			}
		}
	}
	a.S.RUnlock()
}

// sectionCollapsed is 0Eub's "c" pref: the saved collapsed state ("1"),
// "0" by default.
func (a *App) sectionCollapsed(s slack.Section) bool {
	a.S.RLock()
	c := a.S.Prefs.SectionPrefs[s.ID]["c"]
	a.S.RUnlock()
	return c == "1" || c == "true"
}

// sectionRank is lJBI's R: which section wins when a conversation is in
// several (higher wins; any other type ends the search).
var sectionRank = map[string]int{"stars": 3, "standard": 2, "user_group": 1}

// assignSections picks each conversation's section like lJBI: starred ones
// go to Starred; temporary memberships (temp) to Temporary channels, or the
// default bucket without one; a single listing wins; several pick the
// highest rank among the leading starred/custom/user-group sections; ""
// leaves it to the default buckets.
func assignSections(ordered []slack.Section, starred []string, temp map[string]bool) map[string]string {
	starsID, tempID := "", ""
	in := map[string][]slack.Section{}
	isStar := starredSet(ordered, starred)
	for _, s := range ordered {
		if s.Type == "temporary_channels" && tempID == "" {
			tempID = s.ID
		}
		if s.Type == "stars" {
			if starsID == "" {
				starsID = s.ID
			}
			continue
		}
		for _, id := range s.ChannelIDsPage.ChannelIDs {
			in[id] = append(in[id], s)
		}
	}
	out := map[string]string{}
	if starsID != "" {
		for id := range isStar {
			out[id] = starsID
		}
	}
	for id := range temp {
		if _, ok := out[id]; ok {
			continue // starred first
		}
		out[id] = tempID // "" (no such section): the default Channels bucket
	}
	for id, list := range in {
		if _, ok := out[id]; ok {
			continue
		}
		if len(list) == 1 {
			out[id] = list[0].ID
			continue
		}
		best := -1
		for i := range list {
			r, ok := sectionRank[list[i].Type]
			if !ok {
				break
			}
			if best < 0 || sectionRank[list[best].Type] < r {
				best = i
			}
		}
		if best >= 0 {
			out[id] = list[best].ID
		}
	}
	return out
}

// starredSet is every starred conversation (lJBI's starredChannels, vTeF
// Sd): stars.list's, and those a Starred section lists.
func starredSet(ordered []slack.Section, starred []string) map[string]bool {
	out := map[string]bool{}
	for _, id := range starred {
		out[id] = true
	}
	for _, s := range ordered {
		if s.Type == "stars" {
			for _, id := range s.ChannelIDsPage.ChannelIDs {
				out[id] = true
			}
		}
	}
	return out
}

// anySectionConv reports whether a section holds a conversation f accepts:
// lJBI's hasSharedChannels and userHasStarredChannel, which look at every
// candidate before the row filter (every candidate has a section).
func anySectionConv(out []Section, f func(id string) bool) bool {
	for _, s := range out {
		for _, id := range s.Channels {
			if f(id) {
				return true
			}
		}
	}
	return false
}

// standardSections counts the custom sections (lJBI's
// standardChannelSectionsCount, m1KW's filter on the ordered list).
func standardSections(ordered []slack.Section) int {
	n := 0
	for _, s := range ordered {
		if s.Type == "standard" {
			n++
		}
	}
	return n
}

// clientLocalSection is oT95 lJ isChannelSectionClientLocal for the
// sections Clack makes itself: Code channels when the account has none
// and VIP unreads.
func clientLocalSection(id string) bool {
	return id == LocalCodingChannelsID || id == PrioritySectionID
}

// emptyStarredShown is lJBI's visibleChannelSections test for Starred
// while no candidate is starred (userHasStarredChannel false; Clack's
// Starred section has no sidebar entities): hidden in simplified
// onboarding (m01E l: Clack never is, rail.go) and for frontline members
// (u+N9 W), else shown, empty, unless the section is client-made (Clack
// makes none: Starred comes from users.channelSections.list), the viewer
// has VIPs (U8c3 MY) or there are three custom sections or more.
func (a *App) emptyStarredShown(ordered []slack.Section) bool {
	if a.viewerFrontline() {
		return false
	}
	return len(a.VIPs()) == 0 && standardSections(ordered) < 3
}

// starredBanner is showEmptyStarredSectionBanner (boot-shared m1KW l):
// Starred's "Drag and drop important stuff here" row (the UI draws it
// under an open, empty Starred heading outside organize mode and the text
// filter, as use_home_channel_sidebar_visible_rows does) and the
// condition for its "New" badge (MGQu). It needs no VIPs (f/hH Gn &&
// U8c3 RZ), fewer than three custom sections, Starred as the first
// section Slack's server sent, and no starred conversation that would
// show: an unarchived one the viewer is in, open if it is a DM or group
// DM, whose DM member isn't deleted. Slack's other two inputs are always
// false here: the Activity's own star (vTeF wN, STARRED_ACTIVITY_KEY;
// Clack's stars are conversations) and the Starred section's sidebar
// entities (TuXh Tv).
func (a *App) starredBanner(ordered []slack.Section, isStar map[string]bool) bool {
	if paidTeam && len(a.VIPs()) > 0 {
		return false
	}
	if standardSections(ordered) >= 3 {
		return false
	}
	first := ""
	for _, s := range ordered {
		if !clientLocalSection(s.ID) {
			first = s.Type
			break
		}
	}
	if first != "stars" {
		return false
	}
	for id := range isStar {
		// 6Z4k LO + aK5v jq: only conversations Slack holds; the store's
		// are the viewer's (JUrK bl), DMs and group DMs included
		c, ok := a.S.Conv(id)
		if !ok || c.IsArchived {
			continue
		}
		if (c.IsIM || c.IsMPIM) && !a.dmOpen(id) { // Opi6 nT: a closed one doesn't count
			continue
		}
		if c.IsIM {
			if u, ok := a.S.User(c.User); ok && u.Deleted { // R+RT o
				continue
			}
		}
		return false
	}
	return true
}

// sortName is the name Slack sorts a row by (lJBI channelNamesMap): the
// channel or person name; for a group DM the other members' names, sorted
// and joined with ",".
func (a *App) sortName(c Conv) string {
	if c.Kind != "mpim" {
		return c.Name
	}
	var names []string
	if len(c.Members) > 0 {
		names = make([]string, 0, len(c.Members))
		a.S.RLock()
		self := a.S.Self.ID
		users := a.S.Users
		for _, m := range c.Members {
			if m != self {
				// raw: the snapshot reads the listed group DMs' members
				// through getMemberById (sidebarUsers), and no others
				names = append(names, store.DisplayName(users[m]))
			}
		}
		a.S.RUnlock()
	} else { // mpdm-alice--bob--me-1: handles, minus our own
		self := a.S.SelfID()
		selfName := ""
		if u, ok := a.S.User(self); ok {
			selfName = u.Name
		}
		h := strings.TrimPrefix(c.Name, "mpdm-")
		if i := strings.LastIndex(h, "-"); i > 0 {
			h = h[:i]
		}
		for _, n := range strings.Split(h, "--") {
			if n != "" && n != selfName {
				names = append(names, n)
			}
		}
	}
	qjubSortStrings(names)
	return strings.Join(names, ",")
}
