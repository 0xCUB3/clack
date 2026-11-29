// Package ui is the root of yoloslack's native (Gio) client: the window and
// event loop, the Slack shell (top nav, tab rail, sidebar, primary panel,
// secondary pane), routing and history, keyboard shortcuts, notifications and
// the Host implementation every feature package talks to.
package ui

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"log"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"gioui.org/app"
	"gioui.org/gesture"
	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/layout"
	"gioui.org/op"
	"gioui.org/op/clip"
	"gioui.org/text"
	"gioui.org/unit"
	"gioui.org/widget"
	"gioui.org/x/explorer"

	"github.com/some-du6e/clack/internal/applog"
	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/i18n"
	"github.com/some-du6e/clack/internal/imgcache"
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/slick"
	"github.com/some-du6e/clack/internal/taut"
	"github.com/some-du6e/clack/internal/ui/composer"
	"github.com/some-du6e/clack/internal/ui/huddleui"
	"github.com/some-du6e/clack/internal/ui/inspect"
	"github.com/some-du6e/clack/internal/ui/messages"
	"github.com/some-du6e/clack/internal/ui/nativemenu"
	"github.com/some-du6e/clack/internal/ui/popups"
	"github.com/some-du6e/clack/internal/ui/slackc"
	"github.com/some-du6e/clack/internal/ui/theme"
	"github.com/some-du6e/clack/internal/ui/uiguard"
	"github.com/some-du6e/clack/internal/ui/videoplayer"
)

// AppName is the product name (Karim picked "Clack" on 2026-11-06). The
// binary, config dir (~/.config/clack) and CI artifacts are named clack; the
// Go module path keeps its old name.
const AppName = "Clack"

// Overlay is anything drawn above the shell. An alias of an unnamed
// interface (like popups.Overlay) so ShowOverlay's signature is identical
// across every package's Host interface.
type Overlay = interface {
	Layout(gtx layout.Context) layout.Dimensions
	Dismissed() bool
}

// View is a mounted feature widget.
type View interface {
	Layout(gtx layout.Context) layout.Dimensions
}

// Options configures the app.
type Options struct {
	ConfigDir string
	Dark      bool
	// Login, when set, shows the native sign-in screen first and is called
	// with what the user pasted; it returns nil once signed in.
	Login func(in slack.SignInInput) error
	// Started is the process start time, for the startup-latency log.
	Started time.Time
	// SignOut forgets the open workspace's stored credentials. It runs on the
	// UI goroutine, after Taut's saved copy is dropped and before the session
	// is torn down. A non-nil error keeps the session open and the UI says
	// Clack couldn't sign out; it is never shown as signed out. Nil: nothing
	// is stored.
	SignOut func() error
	// SwitchAccount signs in with other credentials (Taut's api.accounts):
	// save them and reconnect. Nil: plugins can't switch accounts.
	SwitchAccount func(c slack.Creds)
	// CheckUpdate asks whether a newer release exists (cmd/clack: GitHub
	// Releases). Called off the UI goroutine while Preferences > Advanced >
	// "Check for updates" is on; ok=true starts the update's download
	// (update_ui.go shows it). Nil: no update checks (dev builds).
	CheckUpdate func(ctx context.Context) (u UpdateInfo, ok bool, err error)
	// DownloadUpdate fetches and verifies release u in the background
	// (cmd/clack: the package for this install, checked against the
	// release's SHA256SUMS) while "Download updates automatically" is on.
	// nil error: Help gets its dot and the restart dialog. Nil: Preferences
	// only links the release page.
	// progress (safe from any goroutine, as often as the downloader
	// likes) feeds the Preferences row's bar; the UI redraws for it at
	// most 10 times a second.
	DownloadUpdate func(ctx context.Context, u UpdateInfo, progress func(UpdateProgress)) error
	// InstallUpdate installs the downloaded u, called only when the user
	// chooses to restart (the dialog's Restart Clack, the menus' Restart to
	// Apply Update, Preferences' Install and restart). nil error: Clack quits and the
	// update helper starts the new version; ErrUpdateManual: the system
	// installer opened instead.
	InstallUpdate func(u UpdateInfo) error
	// InstallUpdateOnQuit installs the downloaded u as Clack quits, with
	// no restart (App.InstallUpdateOnQuit, after Run): Slack desktop's
	// downloaded update applies on quit, so a Clack that's quit and
	// opened again runs it instead of downloading it once more.
	InstallUpdateOnQuit func(u UpdateInfo) error
	// LaunchOnLogin and SetLaunchOnLogin are Preferences > Advanced >
	// "Launch app on login" (Slack's DesktopPref launchOnStartup; cmd/clack:
	// desktop's autostart entry or Run key). nil: the row is greyed.
	LaunchOnLogin    func() bool
	SetLaunchOnLogin func(on bool) error
	// EnsureLinkHandler, when set, runs as Open Slack sign-in opens the
	// page, before the browser can hand a link back (cmd/clack, Windows:
	// registers Clack as a slack:// handler again, as every start does).
	// It must return at once.
	EnsureLinkHandler func()
	// OnWindowEvent sees every window event before the UI (cmd/clack:
	// window icons from the platform view events).
	OnWindowEvent func(e event.Event)
	// SetAppIcon is Clack's Dock or window icon from now on: png, a PNG,
	// nil for Clack's own (cmd/clack: desktop.SetAppIcon). Slick's main
	// halves set it (CustomAppIcon). nil: nothing changes it.
	SetAppIcon func(png []byte)
	// UserDefault reads the user's macOS defaults for Slick's main halves
	// (systemPreferences.getUserDefault; cmd/clack: desktop.UserDefault).
	UserDefault func(key, typ string) any
	// shaperHold (tests): the startup shaper reaches the UI goroutine only
	// once it's closed, so the fonts load late.
	shaperHold <-chan struct{}
	// NoRealtime keeps Slack's realtime websocket closed whatever the
	// saved preference says (cmd/clack -no-realtime, CLACK_NO_REALTIME=1).
	NoRealtime bool
	// LogDir is the folder of Clack's log file (cmd/clack: applog.Dir),
	// for Help > Troubleshooting > Show Logs in File Manager. "": no log file.
	LogDir string
	// LogTail returns up to n of the newest redacted log lines, for Copy
	// Diagnostics. Called off the UI goroutine. Nil: none.
	LogTail func(n int) []string
	// Demo, when set, is the "Demo workspace" banner's text (`clack
	// demo`): it stays above the workspace and the title says (Demo).
	Demo string
	// Spellcheck starts the spell service (cmd/clack): the system's
	// checker, or Hunspell dictionaries from Slack's dictionary CDN.
	// Off in tests and the demo, which never fetch anything.
	Spellcheck bool
	// InvokedOnStartup: Launch on Login started Clack (cmd/clack
	// --startup, Slack's environment.invokedOnStartup). With Launch
	// Control's Keep in Background the window starts hidden in the
	// notification area (tray.go).
	InvokedOnStartup bool
}

// SetLogin shows the sign-in screen, calling login on submit. On the
// first launch the introduction plays in front of it (intro.go).
func (a *App) SetLogin(login func(in slack.SignInInput) error) {
	a.opts.Login = login
	a.login = newLoginScreen()
	a.startFirstRunIntro()
}

// SetLoginHandler sets the sign-in function used after "Sign out" without
// showing the screen now.
func (a *App) SetLoginHandler(login func(in slack.SignInInput) error) {
	if a.opts.Login == nil {
		a.opts.Login = login
	}
}

// App is the whole UI. It implements every feature package's Host.
type App struct {
	opts   Options
	win    *app.Window
	th     *theme.Theme
	images *imgcache.Cache
	vids   *videoplayer.Controller // the inline video players, once a list asked (video.go)
	data   *backend                // nil until signed in
	bgs bgSessions // background workspaces and their opt-in callbacks (background_session.go)

	caption captionState // Windows: the window's HWND and DWM attributes (caption_windows.go)
	wco     wcoBar       // Windows: the caption buttons over the top nav (titlebar.go)
	macNav  bool         // macOS: no title bar, the top nav is the drag area (titlebar_darwin.go; tests)

	router          router
	clicks          clickables
	wd              *watchdog    // the frame watchdog (Run; nil in tests)
	hdrx            *headerExtra // the channel header's topic card and edit-name tooltip (channel_mpdm.go)
	joinBannerCh    string       // the channel whose join banner was last laid out (joinbanner.go)
	megaBooted      bool         // the megaphone boot load went out (joinbanner.go)
	grad            gradient
	sidebar         sidebarState
	secondary       secondaryState
	secTabs         secTabWidths // the other tabs' secondary widths (sidebar_width.go)
	searchQuery     string
	searchBox       searchBoxState     // the top bar's search box: press-open, clear (search_topbar.go)
	searchPill      image.Rectangle    // window coords, for anchoring the search popover
	navBtns         [3]image.Rectangle // the top nav's back, forward and history buttons (window coords, as last drawn)
	primaryOrigin   image.Point        // window position of the primary panel
	pvOrigin        originTracker      // ClientPrimaryView's origin under a patch
	vbOrigin        originTracker      // the primary view body's, inside a patched RenderedViewContents
	sbMenu          sbMenus            // sidebar row menus (slick_shell.go)
	hdrCtx          map[string]*int    // channel header title right-click tags (channel.go)
	secondaryOrigin image.Point        // window position of the secondary pane
	chBodyW         int                // >0: layoutChannel's messages+composer width (nested secondary pane)
	convos          map[string]*convo
	convoOrder      []string
	threadFocus     threadFocusState       // a thread's pending reply-box focus (thread_focus_input.go)
	drop            dropState              // an OS file drag over the window (drop_overlay.go)
	folderDrops     map[string]*folderDrop // the folder tabs' drop zones (drop_folder.go)
	chAgents        map[string]*agentApps  // channels' agents and apps (agent_count.go)
	agentCountRect  image.Rectangle        // the main header's AgentCountButton, window coords (tests)
	ptrTag          int
	frameOrg        image.Point                // FrameOrigin
	rzOverlayTag    int                        // .p-resizer-overlay (resizer.go)
	sbWide          sbWideState                // Activity's and the DMs list's column (sidebar_wide.go)
	sbXWide         sbWideState                // the activity_inbox Activity column (sidebar_wide.go)
	railRects       map[string]image.Rectangle // tests set it: layoutRail records each rail button's box
	ptrWin          image.Point
	autoscroll      gesture.Autoscroller // middle-click autoscroll (Gio patch 15)
	peek            railPeek             // the rail's More PeekTrigger (rail_peek.go)
	ptrOK           bool
	hover           profileHover // the profile hover card (hover_card.go)
	wheelTag        int          // the window-wide wheel observer's (wheel_latch.go)
	overlays        []Overlay
	overlayLayers   map[Overlay]*shellLayer // the overlays' layers in the window's stack (overlay_layers.go)
	slackc          slackcState
	toast           toastState
	toastClick      gesture.Click // a rich toast's links (toast_slack.go)
	keys            *shortcuts
	login           *loginScreen
	ws              workspaceState // the team menu's switcher (workspaces.go)
	intro           *intro         // the introduction: first launch, or replayed (intro.go)
	welcome         *intro         // the sign-in backdrop's state when no introduction runs
	motionOverride  int            // tests: 1 reduced motion, -1 full motion, 0 the OS and Slack's setting
	// inert: the introduction's preview renderer (intro_preview_child.go):
	// no Dock, taskbar or tray badge, no notification, sound or bounce
	inert bool
	// previews are the introduction's renderers still running (intro_preview.go): quit waits for them
	previews sync.WaitGroup
	// pinAcct keeps the account theme ui.json gave: the account's prefs
	// don't replace it (the preview renderer draws the window's theme over
	// the demo workspace's prefs)
	pinAcct bool

	views     map[Route]View // cached primary views (instant switch)
	viewOrder []Route

	mu      sync.Mutex
	pending []func()

	// hud, for the image cache's goroutines (imagesReady, huddle_wire.go)
	hudLive atomic.Pointer[huddleui.Controller]
	// tickler is the session's core for the presence tickles of any
	// goroutine (presence_activity.go): backend.start sets it, stop clears it
	tickler atomic.Pointer[core.App]
	// soundQuiet is message_sound_debounce's timers, by thread or
	// conversation (notify.go soundDebounced)
	soundMu    sync.Mutex
	soundQuiet map[string]*time.Timer
	// hudPings are animReady's calls into the huddle windows (tests: a
	// video's frames never make them draw, videoFrameReady)
	hudPings atomic.Int64
	// videoRepaints are the layouts the players asked for (their state
	// changing: a play, a pause, a loop's seek), video.go
	videoRepaints atomic.Int64
	// the mini player's window part (video_pip.go) and its next wake;
	// the players' controls' tooltips (video.go)
	pip     pipUI
	pipWake time.Time
	vidTips map[any]*popups.TipState

	// the startup timeline's first FrameEvent and first frame of the
	// client itself, not the boot placeholder (real-frame); firstFramed:
	// the first frame of any kind went to the GPU (firstFrameDone)
	frameEvented, realFramed, firstFramed bool
	// winEvented: the window delivered its first event (its driver is
	// up: perform may call Window.Perform from any goroutine)
	winEvented atomic.Bool
	// cacheRested: core heard the first real frame (FirstFrameDone)
	cacheRested bool

	title       string
	firstPaint  bool
	frameStats  frameStats
	frameSeq    atomic.Uint64 // frames laid out (FrameSeq)
	lastChannel string
	// navHasStart: the navigation under way gives the primary a startTs
	// (jumpViaRoutes' highlightRoot), so afterRoute doesn't enter the
	// conversation as one without (ChannelView.Entered)
	navHasStart bool
	dock        dockState // the macOS Dock badge last set (dock.go)
	// previewFrom is the channel-browser route previewFromCh was opened
	// from ("Back to All channels", joinpane.go)
	previewFrom   Route
	previewFromCh string
	pxPerDp       float32
	chTab         map[string]int
	clipboard     string
	prefs         prefs
	prefsDirty    bool
	prefsSave     prefsSaver // ui.json writer (prefs.go)
	slickMode     struct {   // slickSetDark's worker (taut_wire.go)
		mu   sync.Mutex
		s    *slick.Slick
		dark bool
		busy bool
	}
	notify           notifier
	focused          bool
	attLost          uint64 // AttentionLost (host.go)
	winSize          image.Point
	sbBase           color.NRGBA
	sbPal            theme.Palette
	styleVer         uint64                  // slackc.Styles.Version the palette was derived at
	acct             acctTheme               // the Slack account's theme (theme_account.go)
	scopeInv         bool                    // the chrome is in Slack's inverted theme scope (theme_scope.go)
	scopeInvSide     bool                    // and the sidebar
	tpeeks           tabPeeks                // the rail tabs' hover peeks (rail_tab_peek.go)
	agPeek           *agentsPeek             // Agents & tools' (rail_peek_agents.go)
	pgPeeks          map[string]*pageTabPeek // the DMs, Activity, Later and Files peeks (rail_peek_pages.go)
	scopeVars        map[string]string
	shaperCh         chan [2]*text.Shaper
	font             fontState             // Appearance > Font (prefs_font.go)
	explorer         *explorer.Explorer    // native file chooser (set in onWindow)
	dl               downloadPrefs         // Download location, for the savers' goroutines (downloads.go)
	dlToast          downloadToastState    // the download toast (downloads.go)
	tautGen          int                   // bumps when a (new) plugin runtime attaches
	tautTabs         []taut.PreferencesTab // plugins' Preferences tabs
	switchAt         time.Time             // navigation time, for the channel-switch latency log
	switchTo         Route
	winLive          atomic.Pointer[app.Window] // a.win once Run made it, for other goroutines
	tray             atomic.Pointer[trayRef]    // the notification-area icon (SetTray, runfromtray.go)
	trayLast         trayIconState              // the tray icon's state and tooltip as last set (tray.go)
	trayMenuLast     trayMenuKey                // what the tray menu was last made from
	launch           launchCache                // Launch app on login as last read or set
	jump             jumpKey                    // what the jump list was last made from
	resetPending     bool                       // a reset-window waits for the window
	quitting         atomic.Bool                // Quit: the next close isn't runFromTray's (Slack's app.isQuitting)
	exitWhy          atomic.Pointer[string]     // why Run is ending, for the exit line (ExitReason)
	winMode          app.WindowMode             // the last ConfigEvent's (runFromTray leaves full screen first)
	winPlace         bool                       // Gio places the window here (Windows, macOS): mainWindowSettings keeps its bounds (winbounds.go)
	winSaveDue       bool                       // mainWindowSettings changed since ui.json was last written
	winOpened        image.Rectangle            // where mainWindowPlace opened the window (logs, tests)
	hideHook         func() bool                // tests: replaces Window.Hide (runfromtray.go)
	inval            chan struct{}              // redraw requests for invalidator (cap 1: they coalesce)
	invalDone        chan struct{}              // closed by release: invalidator returns
	invalStop        sync.Once
	unhooks          unhooks                   // the process-wide listeners New and Run registered: release removes them
	update           updateState               // "Update available" banner
	updatesOff       atomic.Bool               // prefs.NoUpdateCheck, for updateLoop
	updNow           chan struct{}             // Check now → updateLoop (cap 1)
	updWake          chan struct{}             // focus came back: is a check due? (cap 1)
	updProgressEvery time.Duration             // tests: the progress throttle (default updateProgressEvery)
	hud              *huddleui.Controller      // the native huddle (huddle_wire.go)
	hudOrigin        map[string]*originTracker // headers' huddle buttons by channel (caret menus)
	ccStopping       map[string]bool           // code channels whose agent is being stopped (codechannel.go)
	ccPending        map[string]bool           // context bar actions in flight, "channel:key"
	starOrigin       map[string]*originTracker // headers' star buttons by channel (the Move to… menu)
	skipBody         int                       // tests: frames drawViewBody leaves the body out
	skipAt           time.Time                 // tests: the frame being skipped
	noKeepBody       bool                      // tests: no keepBody (KeepFocus alone)
	body             bodyDraw                  // the primary body's last live draw (keepBody)
	standIn          bool                      // keepBody's draw is running
	standIns         int                       // keepBody draws so far
	missedFrameLog   focusLog                  // the missed-frame log line (focus_log.go)
	shownConvos      shownConvos               // the conversations the last frame showed (composer_release.go)
	sw               startupWatch              // the startup timeline (startup.go)
	rv               revealState               // the cover until the window is ready (reveal.go)
	panelOrigin      image.Point               // the primary panel's window origin this frame

	// quiet frames (quiet.go): an Invalidate since the last frame (layout
	// to do), an animation repaint since then, what the last full frame
	// was drawn for, and how many frames were quiet
	layoutDue, animDue atomic.Bool
	quiet              quietState
	quietFrames        atomic.Uint64 // QuietFrames
	quietWhy           string        // why the last frame wasn't quiet ("" when it was; tests, the perf job)

	swipe         swiper          // trackpad history swipes (swipe.go, nav.go)
	swipeNow      swipeState      // this frame's swipe progress, for the arrow
	navTag        int             // the window-wide scroll handler (navGestures)
	ptrBtns       pointer.Buttons // mouse buttons held, for back/forward (navButtons)
	railOverflow  []string        // tabs under the rail's More (layoutRail)
	bbm           bbmState        // Simplified layout mode's panel (bbm.go)
	bbmListBase   color.NRGBA     // its list surface, opaque (bbm_views.go)
	teamIconShown string          // the last workspace icon URL that drew (kept while a new one loads)
	mbar          menuBar         // the macOS menu bar's state (macmenu.go)

	split       splitState    // Slack's split view (split.go)
	pane        string        // the view container being drawn or acted on: "" main, paneSplit
	navSrc      navSource     // the main window's container being laid out (secondary.go)
	openVia     string        // the navigation's source for clack.log ("": its caller; navlog.go)
	overlayPane []string      // the container each overlay was opened from (ShowOverlay)
	clickMods   key.Modifiers // the modifiers of this frame's click (splitClick)

	// secFocused: the side pane is the focused view container;
	// splitFocus, actPaneFocus: the split view's thread is, the thread the
	// Activity tab's own pane draws is (focus_container.go)
	secFocused, splitFocus, actPaneFocus bool

	insp    *inspect.Tool // the inspect tool, nil unless gated on (inspect_wire.go)
	inspKey key.Filter    // its shortcut
	konami  konami        // the code that turns it on and off
	// inspOn mirrors insp != nil for huddleui's windows, which run tools
	// of their own (InspectOn); liveHolds counts the frozen windows
	// holding the animated images (InspectHold)
	inspOn    atomic.Bool
	liveHolds struct {
		sync.Mutex
		n int
	}
	// a freeze ended: the next frame starts the pointer state over first
	// (inspectFirst); presses: key presses read for the Konami code before
	// the frame's layout
	inspReset   bool
	inspPresses []key.Event

	// typeSteal's handler for typed text nothing has the focus for
	// (type_steal.go; Gio patch 64), and the frame's text for it
	stealTag  int
	stealText messages.StealText
	// this frame's time and the last one's (canSteal: an input drawn)
	frameNow, prevNow time.Time
	// kbMode: the viewer moves around with the keyboard; kbRelated the
	// last key or press, kbFocus the focus it saw last (keyboard_mode.go)
	kbMode    bool
	kbRelated kbRelated
	kbFocus   event.Tag
	// noMoveFocus: an open that keeps the focus where it is
	// (PreventMoveFocus: Activity's option+up/down)
	noMoveFocus bool

	// chTabPicked: a tab of the channel was picked (its tab bar, a tab
	// link), so Slack's view for it is the tab's, Messages' too
	// (slackTabView); tabViewKey is the view last told to Slick, the
	// instance tabViewTo (a new one after the backend restarts is told
	// again)
	chTabPicked map[string]bool
	tabViewKey  string
	tabViewTo   *slick.Slick
}

// New creates the app. Call Run on the UI goroutine (main).
func New(opts Options, images *imgcache.Cache) *App {
	if opts.Started.IsZero() {
		opts.Started = time.Now()
	}
	a := &App{
		opts:      opts,
		th:        theme.Bare(opts.Dark),
		images:    images,
		clicks:    clickables{},
		views:     map[Route]View{},
		inval:     make(chan struct{}, 1),
		invalDone: make(chan struct{}),
		updNow:    make(chan struct{}, 1),
		updWake:   make(chan struct{}, 1),
	}
	go a.invalidator()
	theme.SetPrimary(a.th) // the text model follows this window's mode (theme/textgamma.go)
	a.sidebar.width = theme.SidebarW
	a.secondary.width = 0 // auto: Slack's default secondary width (secondaryWidth)
	a.keys = a.defaultShortcuts()
	a.loadPrefs()
	a.syncNotifyGate()
	a.initInspect()    // gated: CLACK_INSPECT=1, ui.json's inspect_tool or the Konami code (inspect_wire.go)
	a.startDownloads() // downloads.go
	a.loadSplitWidth()
	composer.UpArrowShortcut = func() int { return a.prefs.ComposerUpArrow }
	// the composer's floating formatting bar keeps inside the window
	composer.WindowSize = func() image.Point { return a.winSize }
	// and so does every tooltip (theme/tooltip_place.go)
	theme.WindowSize = func() image.Point { return a.winSize }
	theme.WindowPointer = func() (image.Point, bool) { return a.ptrWin, a.ptrOK }

	a.startSpell()                                // spellcheck_wire.go
	a.startLocale()                               // locale_wire.go
	messages.PersistActions = a.bbmPersistActions // Simplified layout mode (bbm.go)
	a.settleThemeSync()
	// The shaper (font parsing + system font index) is the slowest part of
	// startup; build it while the window and GPU context come up.
	a.shaperCh = make(chan [2]*text.Shaper, 1)
	stored := a.prefs.ClientTypeface
	go func() {
		t := time.Now()
		// one collection serves both modes; the UI font when its files
		// are on this computer, else Lato until it has loaded
		sh, o, pending := startupShaper(stored)
		applog.Mark("fonts", "in "+time.Since(t).Round(time.Millisecond).String())
		if h := a.opts.shaperHold; h != nil {
			<-h
		}
		a.shaperCh <- [2]*text.Shaper{sh, sh}
		a.timing("shapers ready", t)
		a.Invalidate() // the first frames painted the background only
		if pending {
			a.Post(func() { a.loadUIFont(o) })
		} else {
			a.Post(func() { a.font.applied = o.Value })
		}
	}()
	if opts.Login != nil {
		a.login = newLoginScreen()
		a.startFirstRunIntro()
	}
	return a
}

// Post runs f on the UI goroutine before the next frame (safe from any
// goroutine) and wakes the window.
func (a *App) Post(f func()) {
	a.mu.Lock()
	a.pending = append(a.pending, f)
	a.mu.Unlock()
	a.Invalidate()
}

// postLazy is Post without waking the window: f runs before the next
// frame, whenever something else draws one (any goroutine).
func (a *App) postLazy(f func()) {
	a.mu.Lock()
	a.pending = append(a.pending, f)
	a.mu.Unlock()
}

// FrameSeq counts the frames laid out so far (any goroutine): a view that
// notes it as it draws knows, from an event's goroutine, whether it is
// still on screen (views' shownTracker).
func (a *App) FrameSeq() uint64 { return a.frameSeq.Load() }

// Invalidate requests a redraw. It is safe from any goroutine, including the
// UI goroutine mid-layout and AppKit callbacks: it never calls into Gio itself.
//
// Gio's Window.Invalidate holds the window's invMu while it calls
// driver.Invalidate, and on macOS that wakes the loop with runOnMain, which runs
// inline when already on the main thread and re-locks invMu in nextEvent. So a
// Window.Invalidate from the main thread (layout, or the swipe hook in
// nav_darwin.go) deadlocks the app for good, before any frame finishes and so
// before the freeze watchdog can report it. That was the macOS launch
// beachball. Only invalidator, on its own goroutine, may call it.
func (a *App) Invalidate() {
	a.layoutDue.Store(true) // not a quiet frame (quiet.go)
	if h := invalidateHook; h != nil {
		h(a)
	}
	select {
	case a.inval <- struct{}{}:
	default: // one is already queued; it covers this one
	}
}

// invalidateHook, when set, sees every Invalidate (the idle-frame probe,
// idle_frames_test.go, names the code that keeps the window drawing). Set
// before the App starts; any goroutine calls it.
var invalidateHook func(*App)

// invalidator forwards Invalidate requests to the window from a goroutine that
// is never the main thread (see Invalidate).
func (a *App) invalidator() {
	for {
		select {
		case <-a.inval:
			if w := a.winLive.Load(); w != nil {
				w.Invalidate()
			}
		case <-a.invalDone: // release: the App is done
			return
		}
	}
}

// mainWindowOptions is the main window's: its size, Slack's minimum for
// the platform, and on Windows no OS title bar (titlebar.go).
func mainWindowOptions() []app.Option {
	return append([]app.Option{
		app.Title(AppName),
		app.Size(1440, 900),
		app.MinSize(mainMinW, mainMinH),
	}, mainWindowChrome()...)
}

// Run opens the window and blocks until it closes.
func (a *App) Run() error {
	applog.Mark("run", "")
	a.timing("run", a.opts.Started)
	setFrameMode()           // partial frames, unless CLACK_FULL_FRAMES (partial_frames.go)
	startCaretBlinkWatcher() // Linux: GTK's caret blink, as Chromium's (caretblink_linux.go)
	a.win = new(app.Window)
	nativemenu.SetRunner(a.win.Run) // TrackPopupMenuEx runs on the window's thread
	a.win.Option(mainWindowOptions()...)
	// Where it was: Slack's mainWindowSettings (winbounds.go). On macOS
	// the displays are AppKit's, read on its main thread, which answers
	// only once NSApplication runs (the launch it finishes is the Dock's
	// bounce): asked here, they come during that launch, while everything
	// below (the backend's disk reads and the plugin runtimes included)
	// starts, and the window takes them just before it opens.
	place := make(chan []app.Option, 1)
	go func() { place <- a.mainWindowPlace() }()
	a.wcoEnable()            // Windows: the top nav draws the caption buttons
	a.macNav = macTitlebarOn // macOS: the top nav is the drag area under the traffic lights
	a.winLive.Store(a.win)
	a.watchClipBusy() // Windows: a copy or paste another app's hold of the clipboard stopped (clipbusy.go)
	if startMacWindow != nil {
		startMacWindow(a) // macOS: the Dock icon and the app's activation show a hidden window (window_darwin.go)
	}
	a.startNotifier() // register Notification Center delegate and request permission before first alert
	a.rv.inRun = true // the real window: covered until revealed (reveal.go)
	applog.Mark("window", "")
	go a.updateLoop(a.updateSchedule(), realUpdateClock())
	libStop := make(chan struct{})
	defer close(libStop)
	go a.libraryLoop(libStop) // the plugin Library's index, hourly (library_prefs.go)
	a.watchOSTheme()
	if a.motionOverride == 0 {
		watchOSMotion() // wheel scrolling animates unless the OS asks for less motion (syncWheelAnimation)
	}
	if a.images != nil {
		a.images.SetInvalidate(a.imagesReady) // huddle_wire.go
		a.wireQuietFrames()                   // animations repaint as quiet frames (quiet.go)
		a.th.Images = a.images
	}
	if installHooks != nil {
		installHooks(a)
	}
	if onWindow != nil {
		onWindow(a)
	}
	if startNavGlue != nil {
		startNavGlue(a)
	}
	if a.data != nil {
		a.data.start(a)
	}
	var ops, coverOps op.Ops
	uiguard.MarkUI() // this goroutine handles every window event (uiguard)
	wd := newWatchdog(a.opts.ConfigDir, a.opts.Started)
	// the execution trace of the seconds before a slow frame (flightrec.go)
	wd.startRecorder(a.prefs.FlightRecorder)
	a.wd = wd // drainIdle's stage
	go wd.run()
	// the window's place (above): a.winPlace and a.winOpened are set once
	// this receives
	a.win.Option(<-place...)
	if a.startHidden() { // Keep in Background after a login launch (tray.go)
		log.Print("ui: launched on login: the window stays in the notification area (Keep in Background)")
		a.win.Option(app.StartHidden(true))
	}
	applog.Mark("event-loop", "")
	for {
		ev := a.win.Event()
		a.winEvented.Store(true) // perform's Window.Perform (desktop.go)
		// The OS waits while this goroutine handles ev (macOS: the AppKit
		// main thread, every event and frame), so the watchdog times it.
		wd.begin(&stageEvent)
		if a.opts.OnWindowEvent != nil {
			a.opts.OnWindowEvent(ev)
		}
		if onEvent != nil {
			onEvent(ev)
		}
		if macViewEvent != nil {
			macViewEvent(ev) // macOS: which NSView is the main window's (window_darwin.go)
		}
		a.syncCaption(ev)        // Windows: the native caption follows the window (caption_windows.go)
		a.syncTaskbar()          // Windows: the taskbar overlay on a new window (dock.go)
		a.syncTray()             // Windows: the tray menu, the jump list (tray.go)
		nativemenu.NoteEvent(ev) // the window's HWND / NSView for native context menus
		switch e := ev.(type) {
		case app.DestroyEvent:
			if e.Err != nil {
				a.noteExit(fmt.Sprintf("the window ended with an error: %v", e.Err))
			}
			wd.end()
			wd.stop()
			a.closeVideos()       // no sound after the window is gone (video.go)
			composer.CloseClips() // nor a microphone recording a clip
			a.shutdownIntro()     // the introduction's preview renderer and its folder (intro_preview.go)
			if a.hud != nil {
				a.hud.Close() // leave the huddle cleanly (Chime LEAVE)
			}
			if a.winSaveDue { // a move or resize savePrefsSoon hasn't written yet
				a.savePrefs()
			}
			// ui.json before the stop's wait: Windows ending the session
			// gives the quit 3 s (cmd/clack's OnSessionEnd)
			a.flushPrefs()
			if a.data != nil {
				select { // plugins' stop hooks, the metadata cache
				case <-a.data.stop():
				case <-time.After(5 * time.Second):
				}
			}
			a.flushPrefs() // what the stop changed; the window is gone: nothing waits on this
			return e.Err
		case *app.ClosingEvent:
			// the close button, Alt+F4: Slack's MAIN_WINDOW_CLOSE keeps the
			// app in the notification area (runfromtray.go)
			if a.closeToTray() {
				e.Abort()
			}
			a.layoutDue.Store(true) // UI work between frames: not a quiet frame next (quiet.go)
			a.drainIdle()           // Gio counts every event as the wake-up (below)
		case app.FileDropEvent: // files dragged from the OS (Gio patch 11, drop_overlay.go)
			a.fileDrop(e)
			a.layoutDue.Store(true)
			a.drainIdle()
		case app.ConfigEvent:
			applog.Mark("config", "")
			a.layoutDue.Store(true)
			a.winMode = e.Config.Mode
			a.noteWindowPlace(e.Config) // mainWindowSettings (winbounds.go)
			if e.Config.Focused && !a.focused {
				a.nudgeUpdates()       // back from sleep, often: is a check due?
				a.loginWindowFocused() // a sign-in link copied in the browser (login.go)
			}
			if e.Config.Focused != a.focused {
				a.Invalidate() // the indicators an inactive window held still move on (indicatorFrame)
			}
			a.setFocused(e.Config.Focused) // host.go
			a.drainIdle()
		default:
			// Gio's wake-up after an Invalidate, which also comes while
			// the window draws no frames (hidden to the notification
			// area, minimized): run what was posted, so messages,
			// notifications and their sounds keep coming (runfromtray.go).
			// Gio hands out an Invalidate's wake-up as whichever event
			// comes next ("every event counts as a wakeup"), so the
			// ConfigEvent, ClosingEvent and FileDropEvent cases drain
			// too: a hidden window's ConfigEvent took one, and the work
			// posted with it waited for the next event of any kind.
			a.drainIdle()
		case app.FrameEvent:
			t0 := time.Now()
			if !a.frameEvented {
				a.frameEvented = true
				applog.Mark("frame-event", "")
			}
			if a.th.Shaper == nil && !a.takeShaper() {
				// The shaper (fonts) is still loading: paint the window's
				// background and come back when it's ready, instead of
				// waiting here (that would hold the OS's main thread).
				wd.next(&stageShaper)
				gtx := app.NewContext(&ops, e)
				switch {
				case a.data != nil && a.login == nil && !a.rv.done:
					a.drawBootPlaceholder(gtx) // Slack's, from the first frame (reveal.go)
					a.layoutWCO(a.wcoContext(gtx), a.wcoPlaceholderLook())
				case a.login != nil:
					// the welcome backdrop's ink: the introduction and the
					// sign-in card start from it (intro.go)
					theme.Fill(gtx, image.Rectangle{Max: gtx.Constraints.Max}, introBase)
					a.layoutWCO(a.wcoContext(gtx), wcoBootLook(introBase))
				default:
					a.grad.layout(gtx, a.th.C.ChromeA, a.th.C.ChromeB)
					a.layoutWCO(a.wcoContext(gtx), wcoBootLook(color.NRGBA{}))
				}
				e.Frame(gtx.Ops)
				applog.Mark("first-frame", "background, fonts loading")
				a.firstFrameDone()
				break
			}
			// patch points (slackc) are shared with the huddle call window
			slackc.LockFrame()
			if a.tryQuietFrame(e.Now, e.Size, e.Metric, e.Insets, e.Asked, e.AskedAt, e.Source) {
				// only an animation asked for this frame: the last one's
				// ops again, the GPU drawing each animation's frame now
				// (quiet.go)
				slackc.UnlockFrame()
				wd.next(&stageSubmit)
				e.Frame(&ops)
				a.frameStats.addQuiet(time.Since(t0))
				break
			}
			wd.next(&stagePosted)
			a.drain()
			fc := a.frameContext(e)
			fc.Ops = &ops // the window's ops as the last frame left them: a frozen frame draws into them
			if fops := a.inspectFirst(fc); fops != nil {
				// a frozen inspect session: the frame on screen again,
				// under the tool's drawing, nothing laid out
				// (inspect_wire.go)
				slackc.UnlockFrame()
				wd.next(&stageSubmit)
				e.Frame(fops)
				a.inspectAfterFrame(fops, e.Size)
				a.frameStats.addQuiet(time.Since(t0))
				break
			}
			wd.next(&stageLayout)
			wd.notePage(a.router.Current().Page())
			gtx := a.newContext(&ops, e)
			before := a.router.Current()
			a.beginFullFrame()
			a.frame(gtx)
			if a.router.Current() != before {
				// A click navigated mid-frame (after the sidebar/panel split
				// was computed): lay out again so the new page never shows
				// one frame with the old layout. Layout is ~2 ms.
				ops.Reset()
				gtx = a.newContext(&ops, e)
				a.beginFullFrame()
				a.frame(gtx)
			}
			covered := a.revealFrame()
			a.noteFullFrame(e.Size, e.Metric, e.Insets, covered)
			slackc.UnlockFrame()
			tl := time.Now()
			wd.next(&stageSubmit)
			if covered {
				// Under Slack's boot placeholder the client is laid out (roots
				// mount, plugins render, images load) but only the placeholder
				// goes to the GPU: each step of the start-up cascade is a
				// layout, not a full frame (reveal.go).
				a.inspectNotShown()
				coverOps.Reset()
				cg := a.newContext(&coverOps, e)
				a.drawCover(cg)
				e.Frame(cg.Ops)
			} else {
				e.Frame(gtx.Ops)
				a.inspectAfterFrame(gtx.Ops, e.Size) // a pick's screenshot (inspect_wire.go)
				if !a.realFramed {
					// the client itself, not the boot placeholder: what a
					// launch is for (launch.py's budget)
					a.realFramed = true
					applog.Mark("real-frame", a.paletteNote())
				}
				if b := a.data; b != nil && !a.cacheRested {
					a.cacheRested = true
					b.core.FirstFrameDone() // meta.json's custom emoji and user groups now (core DeferCacheRest)
				}
				if b := a.data; b != nil && b.tautDeferJS {
					b.startDeferredTaut(a) // the launch's first real frame is up (backend.start)
				}
			}
			a.firstFrameDone()
			if !a.firstPaint {
				a.timing("first layout", t0)
				a.timing("first GPU submit", tl)
			}
			a.frameStats.add(time.Since(t0), tl.Sub(t0))
			if frameLog {
				log.Printf("frame: layout %.2fms total %.1fms", float64(tl.Sub(t0).Microseconds())/1000, float64(time.Since(t0).Microseconds())/1000)
			}
			if !a.switchAt.IsZero() {
				log.Printf("ui: switch to %s: %v to frame submitted (layout %v, gpu %v)", a.switchTo.Page(), time.Since(a.switchAt).Round(10*time.Microsecond), tl.Sub(t0).Round(10*time.Microsecond), time.Since(tl).Round(10*time.Microsecond))
				a.switchAt = time.Time{}
			}
			applog.Mark("first-frame", "")
			if !a.firstPaint {
				a.firstPaint = true
				log.Printf("ui: first frame painted %v after start (%d sidebar rows)", time.Since(a.opts.Started).Round(time.Millisecond), a.sidebar.rowCount)
			}
		}
		wd.end()
	}
}

// firstFrameDone runs once the window's first frame went to the GPU: what
// the launch leaves until then. The macOS menu bar's install runs on
// AppKit's main thread (9-13 ms warm, 35-80 ms with a cold file cache on
// CI), which would otherwise build it after NSApplication finished
// launching and before it made the window.
func (a *App) firstFrameDone() {
	if a.firstFramed {
		return
	}
	a.firstFramed = true
	a.startMenuBar()
}

// takeShaper installs the text shaper once New's goroutine built it, without
// waiting. UI goroutine.
func (a *App) takeShaper() bool {
	select {
	case sh := <-a.shaperCh:
		a.timing("first FrameEvent", a.opts.Started)
		a.th.SetShapers(sh[0], sh[1])
		return true
	default:
		return false
	}
}

// envFlag reads CLACK_<name> (or the pre-rename YOLOSLACK_<name>).
func envFlag(name string) bool {
	return os.Getenv("CLACK_"+name) != "" || os.Getenv("YOLOSLACK_"+name) != ""
}

// frameLog (CLACK_FRAMELOG=1) logs every frame's layout/total time.
var frameLog = envFlag("FRAMELOG")

// timing logs a startup/latency measurement when YOLOSLACK_TIMING is set
// (always for the first frame).
func (a *App) timing(what string, since time.Time) {
	if envFlag("TIMING") {
		log.Printf("timing: %s: %v", what, time.Since(since).Round(100*time.Microsecond))
	}
}

func (a *App) drain() {
	a.mu.Lock()
	p := a.pending
	a.pending = nil
	a.mu.Unlock()
	for _, f := range p {
		f()
	}
}

// frameContext is the context newContext makes for e, without ops: the
// frame's time, input and metric (zoomed), and its size inside the
// insets, as app.NewContext computes it. The inspect tool reads a frame's
// input with it before the window's ops are reset (inspectFirst).
func (a *App) frameContext(e app.FrameEvent) layout.Context {
	size := e.Size
	if e.Insets != (app.Insets{}) {
		size.X -= e.Metric.Dp(e.Insets.Left) + e.Metric.Dp(e.Insets.Right)
		size.Y -= e.Metric.Dp(e.Insets.Top) + e.Metric.Dp(e.Insets.Bottom)
	}
	gtx := layout.Context{Now: e.Now, Source: e.Source, Metric: e.Metric, Constraints: layout.Exact(size)}
	if f := a.zoomFactor(); f != 1 {
		gtx.Metric.PxPerDp *= f
		gtx.Metric.PxPerSp *= f
	}
	return gtx
}

// newContext is app.NewContext at View > Zoom's scale (Slack's zoom
// level), so everything lays out larger or smaller.
func (a *App) newContext(ops *op.Ops, e app.FrameEvent) layout.Context {
	gtx := app.NewContext(ops, e)
	// the caret is one device px wide whatever the zoom, as Blink's
	// BarCaretWidth (Gio patch 54)
	widget.SetDeviceScale(gtx.Source, e.Metric.PxPerDp)
	if f := a.zoomFactor(); f != 1 {
		gtx.Metric.PxPerDp *= f
		gtx.Metric.PxPerSp *= f
	}
	a.th.SetTextScale(gtx.Metric.PxPerSp) // the UI font's tracking (theme/tracking.go)
	return gtx
}

// frame lays out the whole window.
func (a *App) frame(gtx layout.Context) {
	sz := gtx.Constraints.Max
	a.pxPerDp = gtx.Metric.PxPerDp
	a.winSize = sz
	windowActive.Store(a.focused) // the indicators turn only in an active window (indicatorFrame)
	a.frameSeq.Add(1)
	a.prevNow, a.frameNow = a.frameNow, gtx.Now
	a.syncWheelAnimation()
	a.syncThemeTokens()
	a.focusFadeFrame(gtx) // focus mode's view transition (focus_fade.go)
	a.syncMenuBar()
	if c := a.Core(); c != nil {
		c.SetBBMMode(a.bbmOn()) // megaphone loads ask for the critical ones only (critical_only)
	}
	a.dropZonesReset() // the panes that take OS file drops register as they lay out

	if a.login != nil {
		a.wcoWelcomeDrag(gtx) // Windows: the caption, under the screen's widgets
		a.layoutWelcome(gtx)  // the introduction, then the sign-in card (intro.go)
		a.layoutWCO(gtx, wcoBootLook(introBase))
		return
	}
	defer a.startupFrame()
	if v := a.vids; v != nil { // which players this layout drew (video.go)
		v.BeginFrame()
		defer v.EndFrame()
	}
	// the inspect tool, before anything reads input: while a session runs
	// the window lays out hover-only and the tool reads the clicks and
	// keys (inspect_wire.go)
	a.keyboardModeFrame(gtx) // where the last frame left the focus, before this frame's keys (keyboard_mode.go)
	winGtx := gtx
	gtx = a.inspectBegin(gtx)

	// first: an ancestor of every other input area (popped at the end)
	navArea := a.navGestures(gtx)
	defer navArea.Pop()
	a.autoscroll.Begin(gtx.Source, gtx.Metric) // before any scroller, and before every key reader
	a.readRootPointer(gtx)
	a.introInput(gtx) // a replayed introduction's keys come before every shortcut
	a.hoverBegin(gtx) // before any widget reads keys (Escape)
	a.slackcFrame(gtx)
	a.keys.process(gtx, a)
	a.typeSteal(gtx) // after the shortcuts: a key they take is no typing
	a.updateTitle()

	// Slack's ancestor chain for plugin CSS (.p-client_container > .p-ia…);
	// overlays draw outside it, like Slack's modal portals.
	client := clsClient.Enter(gtx, 0, 0)
	ia := clsIA.Enter(gtx, 0, 0)

	// the shell: Simplified layout mode's one-container window (bbm.go)
	// or the rail, sidebar and panels
	if !a.bbmOn() && isBBMRoute(a.router.Current()) {
		// the BBM tab outside the mode (it ended, or agentic_ia has no
		// simplified layout): maybeNavigateAwayFromBBM
		a.Navigate(string(a.latestNonBBMRoute()))
	}
	var primary image.Rectangle
	if a.bbmOn() {
		primary = a.layoutBBM(gtx)
	} else {
		primary = a.layoutShell(gtx)
	}
	a.layoutHuddleDock(gtx) // Slack's huddle bottom bar, under the rail and workspace
	// the Huddles page's useMarkHuddlesNotifications (its unread invites
	// are marked seen 600 ms after it sees a new one; huddleui)
	a.huddles().HuddlesPage(a.router.Current().Page() == "huddles")

	ia.Leave()
	client.Leave()
	a.syncSplitWindow(gtx) // the split view's minimum window width (split.go)

	a.layoutSwipe(gtx, primary)
	a.layoutVideoPip(gtx)  // the mini player: over the content, under the overlays (video_pip.go)
	a.layoutHoverCard(gtx) // above the content, under the overlays
	a.layoutOverlays(gtx)
	a.layoutHoverCardOver(gtx) // over a dialog whose own list has triggers
	a.slackcOverlays(gtx)
	a.layoutToast(gtx)
	a.layoutWorkflowRunToast(gtx)
	a.layoutDownloadToast(gtx) // Slack's download toast (downloads.go)
	a.layoutIntroOverlay(gtx)  // Replay introduction, over everything
	// middle-click autoscroll's window-wide area: over everything but the
	// tracker
	a.autoscroll.End(gtx.Ops, gtx.Source, sz)
	a.rootPointer(gtx)
	a.wheelObserver(gtx)      // every wheel event, for the carousels' latch (wheel_latch.go)
	a.resizeOverlay(gtx)      // over everything while a column resizer drags (resizer.go)
	slackc.RouteEscape(gtx)   // an Escape no widget took goes to the overlay layers (slackc layers.go)
	a.keys.processGlobal(gtx) // last: only the keys no widget took
	a.threadFocusUnmount()    // the side pane's thread unmounted: its pending reply-box focus goes (thread_focus_input.go)
	a.releaseHidden(gtx)      // composers taken off the screen let go of the focus (composer_release.go)
	composer.KeepFocus(gtx)   // a focused editor this frame didn't draw stays focused
	a.logMissedFrames(gtx)    // after KeepFocus: what it held this frame
	a.clickMods = 0           // splitClick: only this frame's click
	// Windows' caption buttons, over the page as Electron's are (titlebar.go)
	if a.wcoOn() {
		a.layoutWCO(gtx, a.wcoClientLook())
	}
	a.inspectEnd(winGtx) // over everything, deferred ops included
}

// layoutShell draws the normal window: top nav, rail, banners, the
// sidebar and the primary panel. It returns the primary panel.
func (a *App) layoutShell(gtx layout.Context) image.Rectangle {
	sz := gtx.Constraints.Max
	navH := gtx.Dp(theme.TopNavH)
	railW := gtx.Dp(theme.RailW)
	inset := gtx.Dp(theme.PanelInset)
	// Slack's sidebar column: the window's share, or the dragged width
	// (sidebar_width.go); the resizers' drags first, so the columns follow
	// the pointer in this frame (resizer.go)
	a.sidebarResizeEvents(gtx, railW)
	a.splitResizeEvents(gtx, sz.X-inset)
	a.sidebar.width = a.sidebar.widthFor(float32(sz.X) / gtx.Metric.PxPerDp)
	a.syncSecondaryTab() // Activity and To-dos keep their own pane width
	sbW := gtx.Dp(unit.Dp(a.sidebar.width))
	if a.sidebar.hidden || pageOwnsWorkspace(a.router.Current()) {
		sbW = 0
	}
	demoH := a.demoBannerHeight(gtx)     // `clack demo` (demo_banner.go)
	dockH := a.huddles().DockHeight(gtx) // the huddle bar's row (huddle_wire.go)
	ws := image.Rect(railW, navH+demoH, sz.X-inset, sz.Y-inset-dockH)
	wsFull := ws
	// Slack's split view takes the workspace's right end (split.go)
	splitW, sbSplit := a.splitColumn(gtx, ws.Dx(), sbW)
	var splitCol image.Rectangle
	if splitW > 0 {
		splitCol = image.Rect(ws.Max.X-splitW, ws.Min.Y, ws.Max.X, ws.Max.Y)
		ws.Max.X -= splitW
		sbW = sbSplit
	}
	primary := image.Rect(ws.Min.X+sbW, ws.Min.Y, ws.Max.X, ws.Max.Y)
	a.primaryOrigin = primary.Min

	// Paint the gradient only where it shows (nav, rail, insets and the
	// panel's rounded corners): full-window fills are the main per-frame
	// cost on software GL.
	rad := gtx.Dp(theme.PanelRadius)
	grads := []image.Rectangle{
		image.Rect(0, 0, sz.X, ws.Min.Y+rad),
		image.Rect(0, navH, railW+rad, sz.Y),
		image.Rect(ws.Max.X-rad, navH, sz.X, sz.Y),
		image.Rect(railW, ws.Max.Y-rad, sz.X, sz.Y),
	}
	if splitW > 0 { // the gap and the split card's corners, not under the card
		grads[2] = image.Rect(ws.Max.X-rad, navH, splitCol.Min.X+gtx.Dp(splitGap)+rad, sz.Y)
		grads = append(grads, image.Rect(splitCol.Max.X-rad, navH, sz.X, sz.Y))
	}
	for _, r := range grads {
		a.grad.draw(gtx, sz, image.Point{}, clip.Rect(r).Op(), a.th.C.ChromeA, a.th.C.ChromeB)
	}

	// The top nav is laid out from the window alone (topNavLeftEnd): the
	// sidebar's hidden state, a dragged width and pages that hide the
	// sidebar (Files, DMs, Activity, To-dos) leave it where it is, as in
	// Slack.
	a.th.Chrome = true // light-on-aubergine text fade (theme.lightTextColor)
	a.layoutTopNav(gtx, sz.X)
	a.layoutRail(gtx, navH, sz.Y-navH-dockH)
	a.th.Chrome = false
	if demoH > 0 {
		a.layoutDemoBanner(gtx, image.Rect(wsFull.Min.X, navH, wsFull.Max.X, navH+demoH-gtx.Dp(bannerGap)))
	}

	// workspace: sidebar (translucent) + primary panel, one rounded unit
	// with Slack's soft shadow (-4px -4px 16px rgba(0,0,0,.09)).
	if !a.th.Dark { // dark mode uses Slack's 1px outline instead (below)
		theme.Shadow(gtx, ws.Add(image.Pt(-gtx.Dp(2), -gtx.Dp(2))), rad, gtx.Dp(8), a.th.C.PanelShadow)
	}
	theme.FrameCostProbe(gtx) // tests only: moves every later path in the atlas
	if sbW > 0 {
		sb := image.Rect(ws.Min.X, ws.Min.Y, primary.Min.X, ws.Max.Y)
		a.grad.draw(gtx, sz, image.Point{}, clip.RRect{Rect: sb, NW: rad, SW: rad}.Op(gtx.Ops), a.th.C.ChromeA, a.th.C.ChromeB, a.th.C.SidebarBg)
		a.sidebar.hover = a.ptrWin.In(sb)
		sv := clsSidebarView.Enter(gtx, 0, 0)
		a.th.Chrome = true
		a.sidebar.origin = sb.Min
		atExact(gtx, sb.Min, sb.Size(), a.layoutSidebar)
		a.th.Chrome = false
		sv.Leave()
	}
	nw, sw := 0, 0
	if sbW == 0 {
		nw, sw = rad, rad
	}
	func() {
		rr := clip.RRect{Rect: primary, NW: nw, SW: sw, NE: rad, SE: rad}
		defer rr.Push(gtx.Ops).Pop()
		theme.FillPanel(gtx, rr, a.th.C.Bg)
		atExact(gtx, primary.Min, primary.Size(), a.layoutPrimary)
	}()
	if sbW > 0 {
		a.layoutSidebarResize(gtx, primary.Min.X, ws.Min.Y, ws.Dy())
	}
	if b := a.th.C.WorkspaceBorder; b.A > 0 {
		// Slack dark mode outlines the workspace and the sidebar/panel seam.
		bc := theme.Over(b, a.chromeBase(ws.Min))
		theme.Border(gtx, ws, rad, gtx.Dp(1), bc)
		if sbW > 0 {
			theme.Fill(gtx, image.Rect(primary.Min.X, ws.Min.Y, primary.Min.X+gtx.Dp(1), ws.Max.Y), bc)
		}
	}
	if splitW > 0 {
		a.layoutSplit(gtx, splitCol)
	} else {
		a.split.col, a.split.card = image.Rectangle{}, image.Rectangle{}
	}
	return primary
}

// ---- primary panel ----

func (a *App) layoutPrimary(gtx layout.Context) layout.Dimensions {
	sz := gtx.Constraints.Max
	secW := 0
	if a.secondary.open() && !a.bbmOn() { // the mode shows one container (bbm.go)
		a.secondaryResizeEvents(gtx, sz.X) // its drags first: the pane follows in this frame (resizer.go)
		secW = a.secondaryWidth(gtx, sz.X) // secondary.go
		a.secondary.drawnW = secW
		if a.secondary.expanded && a.secondary.kind == secCode {
			secW = sz.X // the code channel pane's single-column mode
		}
	}
	mainW := sz.X - secW
	// With nested_secondary_view (kl02 W7), Slack nests a channel's
	// thread/profile pane inside the channel view, below its header and
	// tabs (p-ia4_client--nested-secondary-view): the header and tabs keep
	// the full width. Without it the pane is a full-height column.
	nested := secW > 0 && secW < sz.X && a.nestedSecondary() && a.router.Current().Page() == "c" && (a.secondary.kind == secThread || a.secondary.kind == secProfile || a.secondary.kind == secSearch || a.secondary.kind == secCode)
	primW, secTop := mainW, 0
	if nested {
		primW, secTop = sz.X, gtx.Dp(theme.HeaderH)+gtx.Dp(theme.TabsH)
	}
	// the panel's window origin: a.primaryOrigin becomes the body's when a
	// plugin draws above it, the secondary pane stays at the panel's
	panelOrigin := a.primaryOrigin
	atExact(gtx, image.Pt(0, 0), image.Pt(primW, sz.Y), func(gtx layout.Context) layout.Dimensions {
		defer clip.Rect{Max: gtx.Constraints.Max}.Push(gtx.Ops).Pop()
		if nested { // the channel's messages + composer stop at the nested pane
			a.chBodyW = mainW
			defer func() { a.chBodyW = 0 }()
		}
		a.panelOrigin = panelOrigin
		d := slackc.Component(gtx, "ClientPrimaryView", a, (*App).primaryViewProps, (*App).layoutPrimaryView)
		a.keepBody(gtx) // the body, if this frame's tree left it out (slick_shell.go)
		a.layoutShellPoints(gtx)
		return d
	})
	if secW > 0 && nested {
		x := mainW
		// Slack: box-shadow 0 4px 12px rgba(0,0,0,.1), no border.
		pane := image.Rect(x, secTop, sz.X, sz.Y)
		theme.Shadow(gtx, pane.Add(image.Pt(0, gtx.Dp(4))), 0, gtx.Dp(12), theme.WithAlpha(a.th.C.PanelShadow, 0x1a))
		theme.Fill(gtx, pane, a.th.C.Bg)
		a.secondaryOrigin = panelOrigin.Add(pane.Min)
		atExact(gtx, pane.Min, pane.Size(), func(gtx layout.Context) layout.Dimensions {
			defer clip.Rect{Max: gtx.Constraints.Max}.Push(gtx.Ops).Pop()
			sv := clsSecondary.Enter(gtx, 0, 0)
			defer sv.Leave()
			return a.layoutSecondary(gtx)
		})
		func() {
			defer op.Offset(image.Pt(0, secTop)).Push(gtx.Ops).Pop()
			a.layoutSecondaryResize(gtx, x, sz.Y-secTop)
		}()
	} else if secW > 0 {
		x := mainW
		// Slack 2026 floats the thread/details pane: a soft shadow on its
		// left edge over the conversation, plus a hairline border.
		pane := image.Rect(x, 0, sz.X, sz.Y)
		theme.Shadow(gtx, pane, 0, gtx.Dp(8), theme.WithAlpha(a.th.C.PanelShadow, 0x30))
		theme.Fill(gtx, pane, a.th.C.Bg)
		theme.Fill(gtx, image.Rect(x, 0, x+gtx.Dp(1), sz.Y), a.th.C.Border)
		a.secondaryOrigin = panelOrigin.Add(image.Pt(x+gtx.Dp(1), 0))
		atExact(gtx, image.Pt(x+gtx.Dp(1), 0), image.Pt(secW-gtx.Dp(1), sz.Y), func(gtx layout.Context) layout.Dimensions {
			defer clip.Rect{Max: gtx.Constraints.Max}.Push(gtx.Ops).Pop()
			sv := clsSecondary.Enter(gtx, 0, 0)
			defer sv.Leave()
			return a.layoutSecondary(gtx)
		})
		a.layoutSecondaryResize(gtx, x, sz.Y)
	}
	return layout.Dimensions{Size: sz}
}

// pageOwnsWorkspace: Slack hides the Home sidebar on these rail pages; the
// view draws its own column (Files, DMs list) or uses the full width.
func pageOwnsWorkspace(r Route) bool {
	switch r.Page() {
	case "files", "dms", "activity", "later":
		return true
	}
	return false
}

// view returns the cached view for route r, creating it with mk.
func (a *App) view(r Route, mk func() View) View {
	if v, ok := a.views[r]; ok {
		a.viewOrder = lruTouch(a.viewOrder, r) // view_lru.go
		return v
	}
	v := mk()
	a.views[r] = v
	a.viewOrder = append(a.viewOrder, r)
	if len(a.viewOrder) > maxViews { // keep the 24 most recently used views warm
		old := a.viewOrder[0]
		a.viewOrder = a.viewOrder[1:]
		if old != a.router.Current() {
			delete(a.views, old)
			noteEvicted("view", string(old))
		} else {
			a.viewOrder = append(a.viewOrder, old) // the page on screen stays (and stays in the order)
		}
	}
	return v
}

// ---- dark mode / title ----

// ToggleDark flips light/dark mode and persists the choice. Like picking
// Light or Dark in Appearance it ends "Sync with OS setting" (else the OS
// scheme would put the old mode back at the next start).
func (a *App) ToggleDark() { a.pickMode(!a.th.Dark) }

// setDark goes through Taut's setUserPrefByApi thunk (dark_mode) so
// plugins see the change; the native applies it locally only. Slack keeps
// light/dark per device in localStorage ("userTheme"), not in users.prefs,
// so there is no account pref to write (theme_account.go).
func (a *App) setDark(dark bool) {
	v := "light"
	if dark {
		v = "dark"
	}
	a.dispatch("setUserPrefByApi", map[string]any{"pref": "dark_mode", "value": v},
		func(ctx context.Context, args map[string]any) (any, error) {
			on := argStr(args, "value") == "dark"
			a.Post(func() {
				a.th.SetDark(on)
				a.slickSetDark(a.Slick(), on) // themes with a "mode" apply only in it
				a.savePrefs()
				a.Invalidate()
			})
			return nil, nil
		})
}

func (a *App) updateTitle() {
	t := a.windowTitle()
	if t != a.title {
		a.title = t
		if a.win != nil { // nil in headless benchmarks
			a.win.Option(app.Title(t))
		}
	}
}

// ---- overlays & toast ----

func (a *App) layoutOverlays(gtx layout.Context) {
	popups.ForgetDismissed() // closed popups (their stacking order still named them)
	live := a.overlays[:0]
	panes := a.overlayPane[:0]
	for i, o := range a.overlays {
		if !o.Dismissed() {
			p := ""
			if i < len(a.overlayPane) {
				p = a.overlayPane[i]
			}
			live = append(live, o)
			panes = append(panes, p)
		}
	}
	for i := len(live); i < len(a.overlays); i++ {
		a.overlays[i] = nil
	}
	a.overlays, a.overlayPane = live, panes
	src := a.navSrc
	a.navSrc = srcOverlay // a click in a modal or menu navigates from it
	defer func() { a.navSrc = src }()
	for i, o := range a.overlays {
		g := gtx
		g.Constraints = layout.Constraints{Max: gtx.Constraints.Max}
		// in the view container it was opened from: a split view menu's
		// Reply in thread or Edit acts there (split.go)
		p := ""
		if i < len(panes) {
			p = panes[i]
		}
		a.inPane(p, func() { a.drawOverlay(g, o) })
	}
	a.pruneOverlayLayers()
}

type toastState struct {
	text  string
	until time.Time
	undo  func()            // ToastUndo's action ("" button when nil)
	btn   *widget.Clickable // its "Undo"
	label string            // the button's label ("" is "Undo")
	icon  string            // ToastIcon: Slack's Toast with this icon (toast_slack.go)
	// ToastParts: Slack's Toast with rt() parts (bold and link runs), an
	// optional icon in iconCol (toast_slack.go)
	parts   []i18n.Part
	iconCol color.NRGBA
	rich    bool
	// linkHref is where the parts' <link> run goes (ToastLink)
	linkHref string
	// linkDo, when set, is what the <link> run does instead (ToastRetry)
	linkDo func()
	// rect is the toast as last drawn (window coords): its box in the
	// inspect tool's record
	rect image.Rectangle
	// gone runs once when the toast's time is up (Slack's Toast
	// onCloseComplete: the emoji pack InstallToast badges the composer)
	gone func()
}

// toastGone runs the current toast's gone, once (its time is up, or a
// toast replaces it: Slack's Toast closes either way and calls
// onCloseComplete).
func (a *App) toastGone() {
	if g := a.toast.gone; g != nil {
		a.toast.gone = nil
		g()
	}
}

// Toast shows a short message at the bottom of the window.
func (a *App) Toast(text string) {
	a.toastGone() // the toast it replaces has closed
	a.toast = toastState{text: text, until: time.Now().Add(3500 * time.Millisecond)}
	a.Invalidate()
}

// ToastUndo is Slack's toast with an "Undo" button (sections deleted,
// conversations muted or marked read); undo runs once, on click.
func (a *App) ToastUndo(text string, undo func()) {
	a.toastGone() // the toast it replaces has closed
	a.toast = toastState{text: text, until: time.Now().Add(6 * time.Second), undo: undo, btn: new(widget.Clickable)}
	a.Invalidate()
}

// ToastAction is a toast with an action button labelled label (Slack's
// "{title} restored." with View); do runs once, on click.
func (a *App) ToastAction(text, label string, do func()) {
	a.toastGone() // the toast it replaces has closed
	a.toast = toastState{text: text, until: time.Now().Add(6 * time.Second), undo: do, btn: new(widget.Clickable), label: label}
	a.Invalidate()
}

// undoToast clicks the toast's Undo (tests).
func (a *App) undoToast() {
	if u := a.toast.undo; u != nil {
		a.toastGone() // the toast it replaces has closed
		a.toast = toastState{}
		u()
	}
}

func (a *App) layoutToast(gtx layout.Context) {
	if a.toast.text == "" {
		return
	}
	now := time.Now()
	if now.After(a.toast.until) {
		a.toast.text = ""
		a.toastGone()
		return
	}
	gtx.Execute(op.InvalidateCmd{At: a.toast.until})
	if slackc.Inspecting() {
		// a layer of the inspect tool's record, boxed by the toast: a pick
		// on it is the toast's, not the message or the column under it
		lm := slackc.InspectOverlay("toast")
		defer func() { lm.EndCardOr(gtx, a.toast.rect) }()
	}
	a.toast.rect = image.Rectangle{}
	if a.toast.rich {
		a.layoutRichToast(gtx)
		return
	}
	if a.toast.icon != "" {
		a.layoutSlackToast(gtx)
		return
	}
	if a.toast.btn != nil && a.toast.btn.Clicked(gtx) {
		a.undoToast()
		return
	}
	sz := gtx.Constraints.Max
	c := &a.th.C
	tw := a.th.Measure(gtx, 15, theme.Bold, a.toast.text)
	uw := 0
	label := a.toast.label
	if label == "" {
		label = i18n.T("channel_sidebar", "Undo") // the sidebar's toasts' (ToastUndo's callers)
	}
	if a.toast.undo != nil {
		uw = a.th.Measure(gtx, 15, theme.Bold, label) + gtx.Dp(16)
	}
	if max := sz.X - gtx.Dp(80) - uw; tw > max {
		tw = max
	}
	w, h := tw+uw+gtx.Dp(32), gtx.Dp(44)
	r := image.Rect((sz.X-w)/2, sz.Y-h-gtx.Dp(28), (sz.X+w)/2, sz.Y-gtx.Dp(28))
	a.toast.rect = r
	theme.Shadow(gtx, r, gtx.Dp(8), gtx.Dp(6), theme.WithAlpha(c.PanelShadow, 0x40))
	theme.RRect(gtx, r, gtx.Dp(8), c.Tooltip)
	at(gtx, image.Pt(r.Min.X+gtx.Dp(16), r.Min.Y), image.Pt(tw, h), func(gtx layout.Context) layout.Dimensions {
		return vcenter(gtx, h, func(gtx layout.Context) layout.Dimensions {
			return a.th.Label(gtx, 15, theme.Bold, c.TooltipText, a.toast.text)
		})
	})
	if a.toast.undo != nil {
		at(gtx, image.Pt(r.Max.X-gtx.Dp(16)-uw+gtx.Dp(16), r.Min.Y), image.Pt(uw-gtx.Dp(16), h), func(gtx layout.Context) layout.Dimensions {
			return a.toast.btn.Layout(gtx, func(gtx layout.Context) layout.Dimensions {
				return vcenter(gtx, h, func(gtx layout.Context) layout.Dimensions {
					return a.th.Label(gtx, 15, theme.Bold, c.Link, label)
				})
			})
		})
	}
}

// ---- frame stats (for the speed report) ----

type frameStats struct {
	n      int
	total  time.Duration
	layout time.Duration
	max    time.Duration
	last   time.Time
	quiet  int           // of n: quiet frames (quiet.go)
	qtotal time.Duration // their time
}

// addQuiet counts a quiet frame (no layout) of d.
func (s *frameStats) addQuiet(d time.Duration) {
	s.quiet++
	s.qtotal += d
	s.add(d, 0)
}

func (s *frameStats) add(d, layout time.Duration) {
	s.n++
	s.total += d
	s.layout += layout
	if d > s.max {
		s.max = d
	}
	if envFlag("FRAMESTATS") && time.Since(s.last) > 5*time.Second && s.n > 0 {
		n := time.Duration(s.n)
		log.Printf("ui: %d frames, avg %v (layout %v), max %v; %d quiet (no layout, avg %v)", s.n, (s.total / n).Round(10*time.Microsecond), (s.layout / n).Round(10*time.Microsecond), s.max.Round(10*time.Microsecond),
			s.quiet, (s.qtotal / time.Duration(max(s.quiet, 1))).Round(10*time.Microsecond))
		s.last = time.Now()
		*s = frameStats{last: s.last}
	}
}

// fullscreen pointer passthrough helper: registers tag for pointer events
// over r (used by resize handles).
func pointerArea(gtx layout.Context, tag event.Tag, r image.Rectangle, cursor pointer.Cursor) {
	defer clip.Rect(r).Push(gtx.Ops).Pop()
	event.Op(gtx.Ops, tag)
	cursor.Add(gtx.Ops)
}
