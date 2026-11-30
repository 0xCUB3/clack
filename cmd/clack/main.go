// Command clack is a fast, native Slack client (Gio). It was called yoloslack
// until 2026-11-07; config migrates from ~/.config/yoloslack automatically.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"gioui.org/app"
	"gioui.org/io/event"

	"github.com/some-du6e/clack/assets/icon"
	"github.com/some-du6e/clack/internal/applog"
	"github.com/some-du6e/clack/internal/core"
	"github.com/some-du6e/clack/internal/desktop"
	"github.com/some-du6e/clack/internal/imgcache"
	_ "github.com/some-du6e/clack/internal/media/avf" // video on macOS: AVFoundation
	_ "github.com/some-du6e/clack/internal/media/mf"  // video on Windows: Media Foundation (cgo builds)
	"github.com/some-du6e/clack/internal/slack"
	"github.com/some-du6e/clack/internal/slick"
	"github.com/some-du6e/clack/internal/store"
	"github.com/some-du6e/clack/internal/ui"
	"github.com/some-du6e/clack/internal/workspaces"
)

// mainAt is when package main's variables were set: the loader, the Go
// runtime and every package's init had run by then.
var mainAt = time.Now()

// started is the startup timeline's zero: when the OS started the process
// (applog.ProcessStart), so every milestone counts what a launch waits
// for, the time before main included; mainAt where the OS doesn't say.
var started = processStarted()

func processStarted() time.Time {
	if t, ok := applog.ProcessStart(); ok && !t.After(mainAt) {
		// mainAt's monotonic reading, moved back by the wall-clock gap:
		// durations from it stay monotonic (a clock step in the first
		// minute moves neither the timeline nor its timeouts)
		return mainAt.Add(t.Sub(mainAt))
	}
	return mainAt
}

// version is set at release builds (-ldflags "-X main.version=v0.1.0").
var version = "dev"

func configDir() string {
	if d := os.Getenv("CLACK_HOME"); d != "" {
		return d
	}
	if d := os.Getenv("YOLOSLACK_HOME"); d != "" { // pre-rename name
		return d
	}
	d, _ := os.UserConfigDir()
	dir := filepath.Join(d, "clack")
	migrateConfig(filepath.Join(d, "yoloslack"), dir)
	return dir
}

// migrateConfig copies the pre-rename config (creds, UI prefs, sidebar and
// metadata caches) into the new directory once. It copies rather than moves
// so older builds and tools reading the old path keep working.
func migrateConfig(old, dir string) {
	if _, err := os.Stat(dir); err == nil {
		return
	}
	if _, err := os.Stat(old); err != nil {
		return
	}
	for _, rel := range []string{"creds.json", "ui.json"} { // caches moved to cacheRoot (v1, per account)
		b, err := os.ReadFile(filepath.Join(old, rel))
		if err != nil {
			continue
		}
		dst := filepath.Join(dir, rel)
		if rel == "creds.json" {
			_ = slack.WriteSecretFile(dst, b) // owner-only (an ACL on Windows)
			_ = slack.RestrictFile(filepath.Join(old, rel))
			continue
		}
		if os.MkdirAll(filepath.Dir(dst), 0o700) == nil {
			_ = os.WriteFile(dst, b, 0o600)
		}
	}
	log.Printf("config: migrated %s to %s", old, dir)
}

// cacheRoot is where the per-account caches live (store.AccountDir):
// CLACK_CACHE_DIR, else <CLACK_HOME>/cache when CLACK_HOME is set (tests
// and the perf harness keep everything in one directory), else the OS's
// user cache directory (~/Library/Caches/Clack, ~/.cache/clack,
// %LocalAppData%\Clack).
func cacheRoot(cfg string) string {
	if d := os.Getenv("CLACK_CACHE_DIR"); d != "" {
		return d
	}
	if os.Getenv("CLACK_HOME") != "" || os.Getenv("YOLOSLACK_HOME") != "" {
		return filepath.Join(cfg, "cache")
	}
	d, err := os.UserCacheDir()
	if err != nil || d == "" {
		return filepath.Join(cfg, "cache")
	}
	name := "Clack"
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		name = "clack"
	}
	return filepath.Join(d, name)
}

// migrateLegacyCache moves the caches older builds kept for whoever was
// signed in last (<config>/cache/{meta.json,img}) into acct, when they
// were that user's (sidebar.json names its self id), and deletes the rest
// of them. Off the UI goroutine.
func migrateLegacyCache(cfg, acct, userID string) {
	old := filepath.Join(cfg, "cache")
	side := filepath.Join(old, "sidebar.json")
	b, err := os.ReadFile(side)
	if err != nil {
		return // nothing from before (or already done)
	}
	var sc struct{ SelfID string }
	mine := json.Unmarshal(b, &sc) == nil && sc.SelfID != "" && sc.SelfID == userID
	if mine && os.MkdirAll(acct, 0o700) == nil {
		if _, err := os.Stat(filepath.Join(acct, "meta.json")); os.IsNotExist(err) {
			_ = os.Rename(filepath.Join(old, "meta.json"), filepath.Join(acct, "meta.json"))
		}
		if _, err := os.Stat(filepath.Join(acct, "img")); os.IsNotExist(err) {
			_ = os.Rename(filepath.Join(old, "img"), filepath.Join(acct, "img"))
		}
	}
	_ = os.Remove(side) // its absence means the migration ran
	log.Printf("cache: moved the old shared cache to the account's (kept: %t)", mine)
	go func() { // what wasn't this user's, or didn't move (a big image tree: not before the window)
		for _, n := range []string{"meta.json", "meta.json.tmp", "sidebar.json.tmp"} {
			_ = os.Remove(filepath.Join(old, n))
		}
		_ = os.RemoveAll(filepath.Join(old, "img"))
	}()
}

func main() {
	// A URL handler's launch ("Clack.exe" "%1" on Windows, clack.desktop's
	// clack %u) is the program and the link. Whatever follows the link
	// came out of it (a quote in a link splits the command line), so it is
	// dropped before any argument is read: no flags, no --update, no demo.
	os.Args = desktop.URLLaunchArgs(os.Args)
	// The update helper (a temp copy of Clack started by "Install and
	// restart"): it waits for Clack to exit, installs, relaunches.
	if len(os.Args) == 3 && os.Args[1] == "-apply-update" {
		if err := desktop.ApplyUpdate(os.Args[2]); err != nil {
			os.Exit(1)
		}
		return
	}
	// `clack intro-preview`: the introduction's renderer, a child of the
	// window (internal/ui/intro_preview_child.go). Before everything else:
	// no log file, config, credentials, single-instance check or window;
	// loopback-only network.
	if len(os.Args) > 1 && os.Args[1] == "intro-preview" {
		os.Exit(ui.RunIntroPreview(os.Args[2:], os.Stdout, os.Stderr))
	}
	// `clack --update`: download and install the newest release from the
	// terminal, for a Clack that won't open. Before everything else: no
	// window, config, credentials or Slack.
	if wantsUpdateCLI(os.Args[1:]) {
		attachConsole()
		os.Exit(updateCLI(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
	}
	// `clack demo`: the built-in fake workspace (demo.go). Also before
	// everything else: its own config dir, loopback-only network.
	if wantsDemo(os.Args[1:]) {
		attachConsole()
		os.Exit(demoMain(demoArgs(os.Args[1:]), os.Stdout, os.Stderr))
	}
	// The log goes to stderr (as before) and, redacted, to a rotating file
	// in the OS's log folder (applog.Dir: ~/Library/Logs/Clack on macOS),
	// so a Clack started from the Dock keeps its evidence. The file opens
	// on the log writer's goroutine; no line ever waits for the disk. No
	// token or cookie reaches either, whatever an error string quotes.
	logs := applog.Start(os.Stderr)
	// The startup timeline (applog/startup.go) counts from the process
	// start; its debug lines are on for the first minute.
	applog.StartTimeline(started)
	applog.MarkAt("main", mainAt, "")
	// Gio's own startup points: macOS's finished launching (the Dock's
	// bounce ends), the window on screen, the GPU's first frame
	app.SetStartupMark(func(name string, at time.Time) { go applog.MarkAt(name, at, "") }) // never the log on AppKit's main thread
	// Go panics nothing recovers and the runtime's fatal errors go to fd 2
	// only; the runtime also writes them to crash.log next to clack.log,
	// and the next start copies the trace, redacted, into clack.log. That
	// capture is always on: see captureCrashes.
	//
	// Slick main halves' Chromium switches for this start work Clack's own
	// knobs (internal/slick/switches.go): Snappy's "Ignore GPU blocklist"
	// lets an X11 window use Vulkan.
	sw := slick.StartupSwitches("")
	crashNote := captureCrashes(logs.CaptureCrashes, sw, fmt.Sprintf("clack %s %s/%s pid %d, started %s", version, runtime.GOOS, runtime.GOARCH, os.Getpid(), time.Now().Format(time.RFC3339)))
	if slices.Contains(sw, slick.SwitchIgnoreGPUBlocklist) {
		app.IgnoreGPUBlocklist()
	}
	// Every request to Slack names this build: "Clack/<version> (+…)".
	slack.SetVersion(version)
	// Finder on old macOS versions passes -psn_<n>; the flag package
	// would reject it.
	args := os.Args[:1]
	for _, a := range os.Args[1:] {
		if !strings.HasPrefix(a, "-psn_") {
			args = append(args, a)
		}
	}
	os.Args = args
	// The platform app id: X11 WM_CLASS and the Wayland app_id, matching
	// clack.desktop (its icon and slack:// handler).
	app.ID = "clack"

	startProfiler()
	if startTrim != nil {
		startTrim()
	}
	credsPath := flag.String("creds", filepath.Join(configDir(), "creds.json"), "credentials file")
	dark := flag.Bool("dark", false, "start in dark mode (overridden by the saved preference)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	regURL := flag.Bool("register-url-handler", false, "make Clack the slack:// link handler for this user and exit")
	unregURL := flag.Bool("unregister-url-handler", false, "remove Clack's slack:// handler registration (Windows) and exit")
	noRealtime := flag.Bool("no-realtime", os.Getenv("CLACK_NO_REALTIME") != "", "never open Slack's realtime connection (poll instead), whatever Preferences says; also CLACK_NO_REALTIME=1")
	// The Run key's launch on login (desktop.StartupFlag, Slack's
	// --startup): with the tray's Launch Control > Keep in Background the
	// window stays in the notification area.
	startup := flag.Bool(strings.TrimPrefix(desktop.StartupFlag, "--"), false, "started by Launch on login: stay in the notification area when the tray's Launch Control says Keep in Background (Windows)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: clack [flags] [slack://link]\n       clack login [slack://…/magic-login/… | workspace]   (sign in with a Slack link, or paste a token and d cookie)\n       clack demo [--speed N] [--reset]   (a built-in fake workspace, offline; clack demo --help)\n\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println("clack", version)
		logs.ExitQuiet("printed the version (-version)", time.Second)
		return
	}

	if *regURL || *unregURL {
		attachConsole()
		f := desktop.RegisterURLHandler
		if *unregURL {
			f = desktop.UnregisterURLHandler
		}
		what := "-register-url-handler"
		if *unregURL {
			what = "-unregister-url-handler"
		}
		r, err := f()
		if err != nil {
			if runtime.GOOS == "windows" {
				fmt.Fprintln(os.Stderr, "clack:", err) // the console attachConsole found
			}
			exitWith(logs, 1, fmt.Sprintf("%s failed: %v", what, err))
		}
		fmt.Println(urlHandlerMessage(*unregURL, r))
		logs.ExitQuiet(what+" done", time.Second)
		return
	}

	if flag.Arg(0) == "login" {
		if err := loginCLI(*credsPath, flag.Arg(1)); err != nil {
			exitWith(logs, 1, fmt.Sprintf("clack login failed: %v", err))
		}
		logs.ExitQuiet("clack login done", time.Second)
		return
	}

	log.Printf("clack %s starting (%s/%s, %s)", version, runtime.GOOS, runtime.GOARCH, runtime.Version())
	// the launch harness (.github/perf/launch.py) reads the process and its
	// start from this line
	log.Printf("startup: process %d started at unix ms %d, main after %v", os.Getpid(), started.UnixMilli(), mainAt.Sub(started).Round(100*time.Microsecond))
	if crashNote != "" {
		log.Print(crashNote)
	}
	cfg := configDir()
	// One Clack per user (and config dir): a second launch, or the OS
	// running `clack slack://…` for a link, hands it to the running one.
	link := desktop.URLArg(flag.Args())
	// Windows: every start registers this Clack.exe as a slack:// handler
	// (desktop.EnsureURLHandler), so Windows' "Select an app to open this
	// 'slack' link" box lists Clack and the browser's sign-in hand-off can
	// reach it. A launch that hands over to a running Clack registers too,
	// before it exits: a new copy opened while an older one runs is then
	// still the one links go to.
	var registered chan struct{}
	if desktop.URLHandlerAtStart() {
		registered = make(chan struct{})
		go func() {
			defer close(registered)
			ensureURLHandler()
		}()
	}
	if desktop.Forward(cfg, desktop.Request{URL: link}) {
		if registered != nil {
			select {
			case <-registered:
			case <-time.After(3 * time.Second):
			}
		}
		logs.ExitQuiet("handed this launch to the Clack already running", time.Second)
		return
	}
	applog.Mark("single-instance", "")
	// The image cache's disk tier is the signed-in account's (build sets it).
	images := imgcache.New(imgcache.PublicFetch, "", nil)
	images.SetLimit(32 << 20)
	croot := cacheRoot(cfg)
	go store.PurgeOldVersions(croot) // Slack's store_out_of_date: older layouts go
	// The saved workspaces and the live account (accounts.go). creds.json is
	// the active account, workspaces.json the saved set; accountHub moves
	// them together. A store we can't read is left alone: one account, and
	// nothing is overwritten.
	var saved accountStore
	if ws, err := workspaces.Open(filepath.Join(filepath.Dir(*credsPath), "workspaces.json")); err != nil {
		log.Printf("workspaces: %v (only the active account is kept)", err)
	} else {
		saved = ws
	}
	hub := newAccountHub(*credsPath, saved)
	// The background pool (accounts.go): saved accounts other than the live one
	// stay connected here, and only through the switch hook below.
	pool := newAccountPool(hub)
	bgw := &bgWire{hub: hub, pool: pool}
	// A sign-out a crash or error cut short is finished before creds.json is
	// read. If that fails, startup shows the sign-in screen, never the account.
	recErr := hub.recoverPending()
	if recErr != nil {
		log.Printf("sign out: %v", recErr)
	}
	// flushSession writes the live desktop session's last rotated cookies
	// before the process ends.
	flushSession := hub.flush
	opts := ui.Options{ConfigDir: cfg, Dark: *dark, Started: started, NoRealtime: *noRealtime, InvokedOnStartup: *startup,
		LogDir: logs.Dir(), LogTail: logs.Tail, Spellcheck: true,
		// SignOut runs on the UI goroutine before the session is torn down. An
		// error keeps the session open and the UI reports it. The active account
		// is forgotten; the saved others stay. A failure after the record exists
		// is finished by the next Sign out, or at the next start (recoverPending).
		SignOut: func() error {
			if err := hub.signOut(); err != nil {
				log.Printf("sign out: %v", err)
				return err
			}
			bgw.clearForeground()
			// the account's images go with its cache (the UI drops the
			// rest: core.App.DropCache)
			if d := images.Dir(); d != "" {
				images.SetDir("")
				go func() { _ = os.RemoveAll(d) }() // <account dir>/img, set by build
			}
			return nil
		},
		OnWindowEvent: func(e event.Event) {
			desktop.SetWindowIcon(e, icon.PNG32, icon.PNG64, icon.PNG128, icon.PNG512)
		},
		SetAppIcon:  func(png []byte) { desktop.SetAppIcon(png, icon.PNG32, icon.PNG64, icon.PNG128, icon.PNG512) },
		UserDefault: desktop.UserDefault,
	}
	if desktop.Released(version) || os.Getenv("CLACK_UPDATE_URL") != "" {
		u := newUpdates(filepath.Join(cfg, "cache", "updates"))
		opts.CheckUpdate, opts.DownloadUpdate, opts.InstallUpdate = u.check, u.download, u.install
		opts.InstallUpdateOnQuit = u.installOnQuit
	}
	if desktop.LaunchOnLoginSupported() {
		opts.LaunchOnLogin, opts.SetLaunchOnLogin = desktop.LaunchOnLogin, desktop.SetLaunchOnLogin
		go func() { // an older Clack's Run value, without --startup
			if err := desktop.RefreshLaunchOnLogin(); err != nil {
				log.Printf("desktop: launch on login: %v", err)
			}
		}()
	}
	if registered != nil {
		// again when Open Slack sign-in is clicked, in case the start's
		// failed or another app took the legacy key since
		opts.EnsureLinkHandler = func() { go ensureURLHandler() }
	}

	creds, err := slack.ReadCreds(*credsPath)
	// before any account's store opens: finish a sign-out this process's
	// predecessor didn't live through (never the signed-in account's
	// directory: store.SweepAccounts)
	keep := ""
	if err == nil {
		keep = store.AccountDir(croot, firstNonEmpty(creds.Team, creds.EnterpriseID), creds.UserID)
	}
	store.SweepAccounts(croot, keep)
	applog.Mark("creds", "")
	ui.SetVersion(version)
	a := ui.New(opts, images)
	applog.Mark("ui-new", "")
	// macOS: Cmd+Q in the stub menu (before Clack's menu bar installs,
	// after the first frame) quits as Clack's own Quit does, with the
	// menu's reason for the exit line
	app.SetQuitHandler(func() { a.QuitBecause("Quit in the menu") })
	// A slack:// link is a navigation, except a magic-login link, which
	// is Slack's browser handing "the Slack app" a sign-in: that signs in
	// (on the sign-in screen only; see ui.App.SignInWithLink).
	openLink := func(u string) {
		if slack.IsMagicLink(u) {
			a.SignInWithLink(u)
			return
		}
		a.OpenURL(u)
	}
	inst, lerr := desktop.Listen(cfg, func(r desktop.Request) {
		if r.URL != "" {
			// never the link itself: a sign-in link is a one-time secret
			log.Printf("desktop: another launch handed over a slack:// %s", linkKind(r.URL))
		}
		a.Raise()
		if r.URL != "" {
			openLink(r.URL)
		}
	})
	if lerr != nil {
		log.Printf("desktop: single instance: %v", lerr)
	}
	// The run record (applog/exitreason.go): this run's start, and the
	// line about how the last one ended. Not when another Clack holds the
	// socket: the record is that one's.
	if !errors.Is(lerr, desktop.ErrAnotherInstance) {
		if prev := logs.StartRun(desktop.InstanceKey(cfg), fmt.Sprintf("clack %s %s/%s pid %d, started %s", version, runtime.GOOS, runtime.GOARCH, os.Getpid(), started.Format(time.RFC3339))); prev != "" {
			log.Print(prev)
			// a run that ended without saying why: what Windows recorded
			// of it (a native crash, a fail-fast), 10 s in, off the
			// startup path (the Windows launch harness ends every warm
			// launch with taskkill /F: its starts mustn't run wevtutil)
			go func() {
				time.Sleep(10 * time.Second)
				if s := applog.CrashRecordFor(prev); s != "" {
					log.Print(s)
				}
			}()
		}
	}
	// Linux X11: a broken X connection ends the process in Xlib's IO error
	// handler (Gio patch 59); the reason goes first
	app.X11ConnectionLost = func() {
		logs.Exit("the X server's connection broke (the X session ended, or the server stopped or was killed)", time.Second)
	}
	cacheDir := filepath.Join(cfg, "cache")
	// build makes a session for creds: its client, core and cache store. It
	// doesn't make anything live or touch the UI: signIn and finish do that.
	// The DPoP key is set up by activate, after the live pointer swap.
	build := func(creds slack.Creds) session {
		c := slack.New(creds)
		if creds.Desktop() {
			c.PersistSession(hub.persist(c))
		}
		dir := store.AccountDir(croot, firstNonEmpty(creds.Team, creds.EnterpriseID), creds.UserID)
		st := store.New(dir)
		svc := core.New(c, st)
		return session{c: c, svc: svc, st: st, creds: creds, dir: dir}
	}
	// activate finishes a live session's DPoP setup. A legacy shared key moves
	// onto the account's own key (EnableDPoPIsolated), and the new reference is
	// saved by FlushSession through the live client's persist callback, which
	// only saves once the client is live. So this runs after the swap.
	activate := func(s session) {
		if err := s.c.EnableDPoPIsolated(filepath.Dir(*credsPath)); err != nil {
			log.Printf("slack: %v", err)
		}
		s.c.FlushSession()
	}
	// Background accounts (background_sessions.go over the pool). The orchestrator
	// is built now; it starts once the window's workspace has booted (startBackground),
	// and it is closed, bounded, at shutdown.
	updateClaims := func(c slack.Creds) {
		if bgw.bg != nil {
			bgw.bg.UpdateClaims(c)
		}
	}
	hub.onRotate = updateClaims
	pool.onRotate = updateClaims
	// Monitors and the background notification route (ui.BGOSSink over the
	// App's shared platform notifier). Nothing starts unless the platform has
	// a working OS notification route (bgNotifyRoutable).
	bgw.app = a
	bgRoutes := ui.NewBGRoutes(a.OpenBackgroundNotification)
	bgSink, bgSinkErr := a.NewBGOSSink(bgRoutes, bgw.accountDND)
	if bgSinkErr != nil {
		log.Printf("background: OS notification sink unavailable: %v", bgSinkErr)
	}
	bgw.mons = newBGMonitors(bgSink, bgRoutes, a.BackgroundNotifyGate(), a.NotificationLedger(), a.SetBackgroundUnread, a.ClearBackgroundUnread, func(key string) {
		a.PurgeNotificationAccount(pool.Core(key))
		a.ClearBackgroundUnread(key)
		if bgw.bg != nil {
			bgw.bg.DropClaims(key)
		}
		if err := pool.Drop(key); err != nil {
			log.Printf("background: %s signed out: %v", key, err)
		}
	})
	if bg, err := newBackgroundSessions(bgDeps{
		Pool:        pool,
		Saved:       hub.accounts,
		Blocked:     hub.blocks,
		Build:       build,
		Prepare:     func(s session) { prepareSession(cfg, s) },
		Activate:    activate,
		SetRealtime: setSessionRealtime,
		Boot: func(ctx context.Context, s session) error {
			err := bootSessionCore(ctx, s)
			if err == nil {
				if serr := bgw.mons.start(workspaces.Key(s.c.SessionCreds()), s); serr != nil {
					log.Printf("background: no monitor: %v", serr)
				}
			}
			return err
		},
		NoRealtime: *noRealtime,
	}); err != nil {
		log.Printf("background sessions: %v", err)
	} else {
		bgw.bg = bg
	}
	bgStop := make(chan struct{})
	stopBG := sync.OnceFunc(func() { close(bgStop) })
	var bgDisabledLog sync.Once
	startBackground := func(s session) {
		if ok, why := bgNotifyRoutable(a); !ok {
			bgDisabledLog.Do(func() {
				log.Printf("background: sessions stay off: %s", why)
			})
			return
		}
		if bgw.bg != nil && bgSink != nil {
			go startAfterBoot(s.svc.Ready(), bgStop, s.svc.BootErr, s.svc.Released, func() { bgw.bg.StartSaved() })
		}
	}
	// The UI asks before it tears the open session down (SetSwitchHandoff),
	// before opening a realtime websocket (SetRealtimeAllowed), and before
	// routing a click on an older foreground toast back to a parked account.
	a.SetSwitchHandoff(bgw.handoff)
	a.SetRealtimeAllowed(bgw.realtimeAllowed)
	a.SetBackgroundAccountCheck(pool.Has)
	// attach shows a live session on the UI goroutine: claims are updated
	// before Attach starts the backend so SetRealtime never overrides them.
	attach := func(s session) {
		images.SetDir(filepath.Join(s.dir, "img"))
		images.SetFetcher(imgcache.SessionFetch(s.c.CredentialsOK, func(ctx context.Context, raw string) ([]byte, error) {
			b, _, err := s.svc.Fetch(ctx, raw)
			return b, err
		}))
		bgw.noteForeground(s)
		a.Attach(s.svc, cacheDir)
		startBackground(s)
	}
	// finish readies a committed session off the UI goroutine, then attaches
	// it, unless a later sign-in, switch or sign-out has superseded it: then
	// it is dropped.
	finish := func(s session, gen uint64) {
		go func() {
			prepareSession(cfg, s)
			if hub.current(gen) {
				activate(s)
			}
			a.Post(func() {
				if !hub.current(gen) {
					hub.discard(s)
					return
				}
				attach(s)
			})
		}()
	}
	login := func(in slack.SignInInput) error {
		var (
			c   slack.Creds
			err error
		)
		if in.Link != "" {
			c, err = signInWithLink(in.Link, filepath.Dir(*credsPath))
		} else {
			c, err = slack.SignIn(context.Background(), in)
		}
		if err != nil {
			return err
		}
		if id, bad := bgw.pooledConflict(c); bad {
			return errors.New(id.reason())
		}
		s, gen, err := hub.signIn(build, c, true) // the sign-in goroutine, not the UI's
		if err != nil {
			return err
		}
		finish(s, gen)
		return nil
	}
	bgw.attach = attach
	// The saved creds are the live account unless a sign-out for them is
	// pending (blocks): then the sign-in screen shows, and nothing connects.
	if err == nil && !hub.blocks(creds) {
		s := build(creds)
		hub.adoptStartup(s.c, creds)
		prepareSession(cfg, s)
		activate(s)
		attach(s)
		a.SetLoginHandler(login) // for "Sign out" → sign back in
	} else {
		a.SetLogin(login)
	}
	applog.Mark("attached", "")
	if link != "" {
		log.Printf("desktop: started with a slack:// %s", linkKind(link))
		openLink(link)
	}
	// The UI's account switch (api.accounts, the workspace switcher).
	// switchTo picks the freshest creds for the account and restores the
	// previous one when the switch fails. The UI is told before anything
	// attaches: SwitchWorkspaceFailed, then the restored session or the
	// sign-in screen.
	a.SetSwitchAccount(func(c slack.Creds) {
		go func() {
			had := hub.liveKey() != ""
			s, gen, err := hub.switchTo(build, c)
			if err != nil {
				log.Printf("accounts: %v", err)
				// shown whatever the outcome; the text says what the user is left with
				a.SwitchWorkspaceFailed(switchOutcome(had, s.c != nil))
			}
			if s.c == nil {
				a.Post(func() { a.SetLogin(login) })
				return
			}
			finish(s, gen)
		}()
	})
	// The workspace switcher. The UI passes a workspaces key (SetCurrentWorkspaceID
	// returns hub.liveKey, the same keys). Resolution reads the store, so it runs
	// off the UI goroutine.
	wsMeta := newWorkspaceMeta(croot)
	a.SetCurrentWorkspaceID(hub.liveKey)
	a.SetWorkspaceHandlers(
		func() []ui.Workspace {
			var live *core.App
			if c := a.Core(); c != nil {
				live = c
			}
			liveKey := ui.WorkspaceKey(live)
			var out []ui.Workspace
			for _, acc := range hub.accounts() {
				var l *core.App
				if liveKey != "" && acc.ID == liveKey {
					l = live
				}
				name, domain, icon := wsMeta.resolve(acc, l, pool.Core(acc.ID))
				out = append(out, ui.Workspace{ID: acc.ID, Name: name, Domain: domain, Icon: icon})
			}
			return out
		},
		// add: the UI's card does the work (BeginAddWorkspace stops the
		// session and shows sign-in; signIn saves the old account when the new
		// sign-in succeeds). Nothing to prepare here.
		func() {},
		func(id string) {
			go func() {
				if err := hub.preflight(); err != nil {
					// before the UI tears the live session down
					a.SwitchWorkspaceFailed("Couldn't switch workspaces. Your current workspace is still open.")
					return
				}
				acc, ok := resolveAccount(hub.accounts(), id)
				if !ok {
					a.SwitchWorkspaceFailed("That workspace isn't saved on this computer anymore.")
					return
				}
				a.SwitchWorkspace(acc.Creds)
			}()
		},
	)
	if os.Getenv("CLACK_TIMING") != "" || os.Getenv("YOLOSLACK_TIMING") != "" {
		log.Printf("timing: main ready: %v", time.Since(started).Round(100*time.Microsecond))
	}
	// quit is a request from outside to end Clack (a signal, Windows ending
	// the session, macOS's terminate:): the exit line and the run record
	// first, then Clack quits as its own Quit does. The fallback is armed
	// before anything that can block: a window that never closes (its
	// thread stuck) still ends the process, 10 s on, and says so.
	var quitOnce sync.Once
	quit := func(why string) {
		quitOnce.Do(func() {
			time.AfterFunc(10*time.Second, func() {
				log.Printf("exit: the window didn't close within 10 s of %q, so Clack ended itself", why)
				logs.Flush(time.Second)
				os.Exit(1)
			})
			logs.Exit(why, time.Second)
			go func() {
				flushSession()
				a.QuitBecause(why)
			}()
		})
	}
	runDone := make(chan struct{}) // closed once Run's end is recorded
	var tray *desktop.Tray
	if runtime.GOOS == "windows" { // Slack's notification-area icon
		var terr error
		icons := desktop.TrayIcons{desktop.TrayRest: icon.TrayRest, desktop.TrayUnread: icon.TrayUnread, desktop.TrayHighlight: icon.TrayHighlight}
		// a click is FOREGROUND_APP; the menu, the icon's state and the
		// tooltip come from the UI (ui/tray.go)
		if tray, terr = desktop.StartTray(ui.TrayTooltip(0, false), icons, a.Raise); terr != nil {
			log.Printf("desktop: tray: %v", terr)
		} else {
			a.SetTray(tray) // closing the window leaves Clack here (runFromTray)
			// Windows ending the session (sign-out, shut down, restart, an
			// installer's Restart Manager) ends the process once the tray
			// window's WM_ENDSESSION returns: the exit line goes first, then
			// the quit it starts gets up to 3 s.
			tray.OnSessionEnd(func(why string) {
				quit(why)
				select {
				case <-runDone:
				case <-time.After(3 * time.Second):
				}
			})
		}
	}
	// Ctrl+C or a closed terminal, kill's SIGTERM, a Linux session's end;
	// on Windows a console's control events (Go's SIGTERM for close,
	// sign-out and shutdown). A second signal ends Clack at once.
	// A signal the launcher ignored stays ignored (nohup's SIGHUP, the
	// SIGINT of a job a script put in the background): Notify would
	// install a handler for it.
	sigs := make(chan os.Signal, 1)
	for _, s := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(s) {
			signal.Notify(sigs, s)
		}
	}
	go func() {
		s := <-sigs
		signal.Stop(sigs)
		quit("signal: " + s.String())
	}()
	go func() {
		err := a.Run()
		code, why := 0, a.ExitReason()
		if err != nil {
			log.Print(err)
			code = 1
			if !strings.Contains(why, err.Error()) { // the window's own error is in why already
				why = fmt.Sprintf("%s (%v)", why, err)
			}
		}
		// a downloaded update the user didn't restart into goes in now, as
		// Slack's does on quit (ui.Options.InstallUpdateOnQuit); not when
		// Windows ends the session, which may kill the installer or the
		// swap partway: the next quit installs it
		if strings.Contains(why, "(WM_ENDSESSION)") {
			log.Print("update: nothing installs as the Windows session ends")
		} else if tag, err := a.InstallUpdateOnQuit(); tag != "" {
			switch {
			case errors.Is(err, errNotOnQuit):
				log.Printf("update: %s isn't installing as Clack quits: %v", tag, err)
			case err != nil:
				log.Printf("update: install on quit %s: %v", tag, err)
			default:
				log.Printf("update: the update helper is installing %s as Clack quits", tag)
			}
		}
		// the reason and the run record before the instance socket goes: a
		// Clack started once it's gone makes the record its own
		logs.Exit(why, time.Second)
		bgw.mons.stopAll() // before the pool's clients are torn down
		if bgw.bg != nil {
			if err := closeBackground(bgw.bg, stopBG, bgShutdownTimeout); err != nil {
				log.Print(err)
			}
		}
		flushSession()
		tray.Close()
		inst.Close()
		close(runDone)
		exitWith(logs, code, why) // after what's still queued for the log file
	}()
	// app.Events replaces app.Main: macOS delivers slack:// links opened
	// while Clack runs (or that launched it) as URLEvents.
	//
	// The loop body runs synchronously inside the OS's open-URL callback,
	// on the main thread (macOS: application:openURLs:, gio_onOpenURI;
	// Windows: the window procedure). a.Raise is Window.Perform, which
	// queues work for the main thread and waits for it, so calling it here
	// deadlocked: Clack beachballed when a browser handed it a sign-in link
	// while it was running (2026-11-08). Do nothing here but hand off.
	applog.Mark("app-main", "")
	for e := range app.Events {
		switch e := e.(type) {
		case app.URLEvent:
			if e.URL != nil {
				link := e.URL.String()
				go func() {
					a.Raise()
					openLink(link)
				}()
			}
		case app.TerminateEvent:
			// macOS asked Clack to quit (Gio patch 58): AppKit waits while
			// Clack logs and records why and quits as its own Quit does;
			// the process ends when Clack exits
			go quit("macOS asked Clack to quit (the Dock's Quit, log out, restart or shut down, or a quit Apple Event)")
		}
	}
}

// exitWith ends the process with code after its exit line (applog's
// Exit: "exit: <why>", written to the log file before the process goes).
func exitWith(logs *applog.Logger, code int, why string) {
	logs.Exit(why, time.Second)
	os.Exit(code)
}

// signInWithLink is desktop-style sign-in: trade a slack:// magic-login
// link for Clack's own session. DPoP keys, when Slack asks for a binding,
// live next to creds.json (dir), owner-only.
func signInWithLink(link, dir string) (slack.Creds, error) {
	sets, err := slack.ParseMagicLink(link)
	if err != nil {
		return slack.Creds{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return slack.LoginMagic(ctx, sets, slack.MagicConfig{DPoPDir: dir})
}

func loginCLI(path, workspace string) error {
	in := bufio.NewReader(os.Stdin)
	ask := func(prompt string) string {
		fmt.Print(prompt)
		v, _ := in.ReadString('\n')
		return strings.TrimSpace(v)
	}
	// askSecret doesn't echo what's typed (tokens and cookies would otherwise
	// sit in the terminal's scrollback).
	askSecret := func(prompt string) string {
		if !setEcho(false) {
			return ask(prompt)
		}
		defer func() { setEcho(true); fmt.Println() }()
		return ask(prompt)
	}
	// `clack login slack://…/magic-login/…`, or the link pasted at the
	// first prompt: desktop-style sign-in, Clack's own session.
	link := workspace
	if link == "" {
		fmt.Println("Sign in with a Slack link: in your browser, open " + "https://slack.com/ssb/add?s=1&v=" + slack.SlackDesktopVersion)
		fmt.Println("and sign in. When Slack offers to open the Slack app, copy that slack:// link (right-click, Copy Link).")
		fmt.Println("(Or press Enter to paste a token and cookie from the browser instead.)")
		link = askSecret("Sign-in link (slack://…): ")
	}
	if slack.IsMagicLink(link) {
		creds, err := signInWithLink(link, filepath.Dir(path))
		if err != nil {
			return err
		}
		if err := saveSignIn(path, creds); err != nil {
			return err
		}
		fmt.Printf("Signed in as %s on %s with Clack's own session. Credentials saved to %s\n", creds.UserID, creds.TeamURL, path)
		return nil
	}
	if link != "" && strings.HasPrefix(strings.ToLower(link), "slack://") {
		return slack.ErrNotMagicLink
	}
	if workspace == "" {
		workspace = ask("Workspace (e.g. hackclub): ")
	}
	fmt.Println("These come from your own signed-in Slack session, the same values other third-party Slack clients use.")
	si := slack.SignInInput{Workspace: workspace}
	fmt.Println("(What you paste isn't shown.)")
	si.Cookie = askSecret("d cookie (xoxd-…): ")
	si.Token = askSecret("Token (xoxc-…, optional: leave it empty and Clack gets it from Slack's token page): ")
	if si.Token != "" {
		si.OrgToken = askSecret("Org token (xoxc-…, optional, Enterprise Grid only): ")
	}
	creds, err := slack.SignIn(context.Background(), si)
	if err != nil {
		return err
	}
	if err := saveSignIn(path, creds); err != nil {
		return err
	}
	fmt.Printf("Signed in as %s on %s. Credentials saved to %s\n", creds.UserID, creds.TeamURL, path)
	return nil
}

// setEcho turns terminal echo on or off with stty (Unix terminals only);
// false if it couldn't.
func setEcho(on bool) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	if fi, err := os.Stdin.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	arg := "-echo"
	if on {
		arg = "echo"
	}
	cmd := exec.Command("stty", arg)
	cmd.Stdin = os.Stdin
	cmd.WaitDelay = 2 * time.Second // never wait on a child's inherited pipes
	return cmd.Run() == nil
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// ensureURLHandler is the start's slack:// registration (Windows), in one
// log line.
func ensureURLHandler() {
	r, err := desktop.EnsureURLHandler()
	switch {
	case err != nil:
		log.Printf("desktop: slack:// handler: %v", err)
	case r.Default:
		log.Printf("desktop: slack:// handler: Clack is registered and is the default (changed: %t)", r.Changed)
	default:
		log.Printf("desktop: slack:// handler: Clack is registered; %s has the default, so Windows asks which app to use or uses the one picked with Always (changed: %t)", filepath.Base(r.Owner), r.Changed)
	}
}

// urlHandlerMessage is -register-url-handler's or
// -unregister-url-handler's one line.
func urlHandlerMessage(unregister bool, r desktop.URLHandlerResult) string {
	switch {
	case unregister && r.Owner != "":
		return "clack: removed Clack's slack:// registration; slack:// links still open with " + r.Owner
	case unregister:
		return "clack: removed Clack's slack:// registration"
	case runtime.GOOS == "windows" && !r.Default:
		return "clack: Clack is registered for slack:// links, but Windows opens them with the app picked with Always (" + r.Owner + "). To switch, choose Clack in Settings > Apps > Default apps (start ms-settings:defaultapps?registeredAppUser=Clack)."
	}
	return "clack: slack:// links open with Clack"
}

// linkKind names a slack:// link for the log without saying what is in
// it (a sign-in link is a one-time secret).
func linkKind(u string) string {
	if slack.IsMagicLink(u) {
		return "sign-in link"
	}
	return "link"
}

// captureCrashes turns on crash capture (capture is
// applog.Logger.CaptureCrashes) whatever a Slick plugin's switches say,
// and returns the line to log after "clack … starting" when they asked
// for no crash reporter ("" otherwise). Snappy's "Disable crash reporter"
// (default on) appends Chromium's disable-crashpad and
// disable-crash-reporter: in Electron they stop the crashpad handler and
// its minidump upload to Slack. Clack has no crashpad and uploads nothing;
// crash.log is a local file, imported redacted into clack.log at the next
// start, so there's nothing for the switches to turn off. Honouring them
// cost every run's crash evidence from 11-13 to 11-15.
func captureCrashes(capture func(header string), sw []string, header string) string {
	capture(header)
	if slices.Contains(sw, slick.SwitchDisableCrashpad) || slices.Contains(sw, slick.SwitchDisableCrashReporter) {
		return "slick: disable-crashpad/disable-crash-reporter kept for Chromium; Clack uploads no crash reports, so crash.log stays on"
	}
	return ""
}

// ---- background accounts: main's wiring (background_sessions.go over accounts.go's pool) ----

// bgShutdownTimeout bounds shutdown's wait for the background sessions. Their
// last cookies are saved inside it; past it, Clack exits without them.
const bgShutdownTimeout = 10 * time.Second

// bgCloser is what closeBackground ends (backgroundSessions).
type bgCloser interface{ Close() error }

// closeBackground ends the background sessions within d. stop first abandons a
// start still waiting for the window's boot. A Close that outlasts d is reported.
func closeBackground(b bgCloser, stop func(), d time.Duration) error {
	stop()
	done := make(chan error, 1)
	go func() { done <- b.Close() }()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case err := <-done:
		return err
	case <-t.C:
		return fmt.Errorf("the background sessions didn't stop within %v: their last cookies may not have been saved", d)
	}
}

// startAfterBoot runs start once the window's core has booted. ready closes on
// success, failure and release alike, so start runs only when the boot
// succeeded and the core wasn't released. stop abandons the wait. It reports
// whether start ran.
func startAfterBoot(ready <-chan struct{}, stop <-chan struct{}, bootErr func() error, released func() bool, start func()) bool {
	select {
	case <-ready:
	case <-stop:
		return false
	}
	if released() {
		return false
	}
	if err := bootErr(); err != nil {
		log.Printf("background: not started: the open workspace didn't boot: %v", err)
		return false
	}
	start()
	return true
}

// foregroundState is the session the window shows, as attach last set it.
type foregroundState struct {
	mu  sync.Mutex
	ok  bool
	key string
	s   session
}

// set records s as the window's session and returns the key it replaces ("" when none).
func (f *foregroundState) set(s session, key string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	prev := ""
	if f.ok {
		prev = f.key
	}
	f.ok, f.key, f.s = true, key, s
	return prev
}

func (f *foregroundState) get() (session, string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.s, f.key, f.ok
}

func (f *foregroundState) clear() (session, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prev, s := "", session{}
	if f.ok {
		prev, s = f.key, f.s
	}
	f.ok, f.key, f.s = false, "", session{}
	return s, prev
}

// bgWire is main's side of the background accounts. Its handoff runs on the UI
// goroutine (ui.SetSwitchHandoff); the rest is called from attach, which also
// runs there.
type bgWire struct {
	app    *ui.App
	hub    *accountHub
	pool   *accountPool
	bg     *backgroundSessions // nil if the orchestrator couldn't be built
	fg     foregroundState
	attach func(session) // main's attach: shows a session in the window
	mons   *bgMonitors   // one notification monitor per background account
}

// coreFor returns the live core for account key (pooled or foreground), or nil.
func (w *bgWire) coreFor(key string) *core.App {
	if w.pool != nil {
		if c := w.pool.Core(key); c != nil {
			return c
		}
	}
	if s, k, ok := w.fg.get(); ok && k == key {
		return s.svc
	}
	return nil
}

// accountDND checks Do Not Disturb for one background account off the UI
// goroutine, with a bounded timeout.
func (w *bgWire) accountDND(account string) bool {
	c := w.coreFor(account)
	if c == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return c.DNDActive(ctx)
}

// noteForeground follows the window's session. The claims of the account it
// leaves go unless the pool took it. The account it shows claims its identities;
// on a conflict realtime is kept off so a duplicate socket never opens.
func (w *bgWire) noteForeground(s session) {
	creds := s.c.SessionCreds()
	key := workspaces.Key(creds)
	prev := w.fg.set(s, key)
	if w.bg == nil {
		return
	}
	if prev != "" && prev != key && !w.pool.Has(prev) {
		w.bg.DropClaims(prev)
	}
	if id, ok := w.bg.NoteLive(creds); !ok {
		log.Printf("background: %s", id.reason())
		if s.svc != nil {
			s.svc.SetRealtime(false)
		}
	}
}

// clearForeground drops the window's live session tracking, purges its dedup
// entries and unread badge, and releases its identity claims if not pooled.
func (w *bgWire) clearForeground() {
	s, prev := w.fg.clear()
	if w.app != nil {
		w.app.PurgeNotificationAccount(s.svc)
		if prev != "" {
			w.app.ClearBackgroundUnread(prev)
		}
	}
	if w.bg != nil && prev != "" && !w.pool.Has(prev) {
		w.bg.DropClaims(prev)
	}
}

// realtimeAllowed reports whether c is allowed to open Slack's realtime
// websocket under -no-realtime and the active socket claims.
func (w *bgWire) realtimeAllowed(c *core.App) bool {
	if w.bg == nil || c == nil || c.C == nil {
		return true
	}
	if w.bg.deps.NoRealtime {
		return false
	}
	return w.bg.HasClaims(c.C.SessionCreds())
}

// pooledConflict says whether creds would connect a Grid org+user or a d cookie
// that a pooled account with another key holds. The window's own account is not
// a conflict: a switch or sign-in replaces it.
func (w *bgWire) pooledConflict(c slack.Creds) (identityConflict, bool) {
	if w.bg == nil {
		return identityConflict{}, false
	}
	key := workspaces.Key(c)
	type held struct{ id, owner string }
	var owned []held
	w.bg.claims.mu.Lock()
	for _, id := range socketIdentities(c) {
		if o, ok := w.bg.claims.held[id]; ok && o != key {
			owned = append(owned, held{id, o})
		}
	}
	w.bg.claims.mu.Unlock()
	for _, h := range owned {
		if w.pool.Has(h.owner) {
			kind, _, _ := strings.Cut(h.id, ":")
			return identityConflict{Kind: kind, Owner: h.owner}, true
		}
	}
	return identityConflict{}, false
}

// switchRefusedMsg is what a refused switch says. The open workspace stays open
// when there was one; otherwise the sign-in card stays.
func switchRefusedMsg(hadWindow bool) string {
	if hadWindow {
		return "Couldn't switch workspaces. Your current workspace is still open."
	}
	return "Couldn't switch workspaces. Sign in to continue."
}

// handoff is the UI's switch hook (ui.SetSwitchHandoff). It runs on the UI
// goroutine before the open session is torn down. A pooled target is promoted:
// the window's core (live) is parked in the pool, still running, and the
// target's session is returned for the window to attach. Any other target goes
// on as a plain switch, unless it shares a Grid org+user or d cookie with a
// pooled account, which refuses it. A failed promotion refuses the switch and
// the window keeps its session.
func (w *bgWire) handoff(target string, live *core.App) (ui.SwitchOutcome, error) {
	if !w.pool.Has(target) {
		if acc, ok := resolveAccount(w.hub.accounts(), target); ok {
			if id, bad := w.pooledConflict(acc.Creds); bad {
				return ui.SwitchOutcome{}, errors.New(id.reason())
			}
		}
		return ui.SwitchOutcome{}, nil
	}
	var cur session
	if live != nil {
		s, _, ok := w.fg.get()
		if !ok || s.svc != live {
			return ui.SwitchOutcome{}, errors.New(switchRefusedMsg(true))
		}
		cur = s
	}
	s, gen, err := w.pool.Promote(target, cur)
	if err != nil {
		log.Printf("background: switch to %s refused: %v", target, err)
		return ui.SwitchOutcome{}, errors.New(switchRefusedMsg(live != nil))
	}
	return ui.SwitchOutcome{Taken: true, Attach: func() {
		if !w.hub.current(gen) {
			w.hub.discard(s)
			return
		}
		w.moveMonitors(target, cur)
		w.attach(s)
	}}, nil
}

// ---- background notifications: monitors, the OS sink and the click route ----

// bgNotifyRoutable reports whether background sessions may start on this
// runtime: they require a real OS notification backend whose clicks can route
// back to the owning workspace (macOS inside Clack.app, Windows toast
// notifier, Linux D-Bus notifier). Bare macOS binaries (go run) and inert
// preview apps fail closed.
func bgNotifyRoutable(a *ui.App) (bool, string) {
	if a == nil {
		return false, "no UI app available for background notification routing"
	}
	return a.BackgroundNotificationsAvailable()
}

// bgMonitor is the part of *ui.BGMonitor the manager uses.
type bgMonitor interface{ Stop() }

type bgMonEntry struct {
	gen uint64
	mon bgMonitor
}

// bgMonitors runs one notification monitor per background account. Each
// account's monitor is the only one for its key; stopAll ends them all and
// refuses later starts.
type bgMonitors struct {
	mu          sync.Mutex
	stopped     bool
	nextGen     uint64
	live        map[string]bgMonEntry
	startFn     func(ui.BGMonitorConfig) (bgMonitor, error) // ui.StartBGMonitor in production
	sink        ui.BGSink
	routes      *ui.BGRoutes
	deviceGate  func() bool
	ledger      *ui.Ledger
	onUnread    func(string, core.UnreadSummary)
	clearUnread func(string)
	signedOut   func(key string)
}

func newBGMonitors(
	sink ui.BGSink,
	routes *ui.BGRoutes,
	deviceGate func() bool,
	ledger *ui.Ledger,
	onUnread func(string, core.UnreadSummary),
	clearUnread func(string),
	signedOut func(string),
) *bgMonitors {
	return &bgMonitors{
		live: map[string]bgMonEntry{}, sink: sink, routes: routes,
		deviceGate: deviceGate, ledger: ledger,
		onUnread: onUnread, clearUnread: clearUnread, signedOut: signedOut,
		startFn: func(cfg ui.BGMonitorConfig) (bgMonitor, error) {
			m, err := ui.StartBGMonitor(cfg)
			if err != nil {
				return nil, err
			}
			return m, nil
		},
	}
}

// removeIf removes key's monitor entry only when its generation still matches
// gen, so a late lifecycle callback from an older monitor never removes or
// drops a newer monitor for the same account.
func (m *bgMonitors) removeIf(key string, gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.live[key]
	if !ok || cur.gen != gen {
		return false
	}
	delete(m.live, key)
	return true
}

// start monitors the background session s under key. A key that already has a
// monitor, a stopped manager, or a session without a core starts nothing.
func (m *bgMonitors) start(key string, s session) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.stopped:
		return errors.New("background monitors are stopped")
	case s.svc == nil:
		return errors.New("no core to monitor")
	case m.live[key].mon != nil:
		return fmt.Errorf("%s already has a monitor", key)
	}
	m.nextGen++
	gen := m.nextGen
	acctGate := ui.NewBGGate(true)
	gate := acctGate.Allow
	if m.deviceGate != nil {
		dg := m.deviceGate
		gate = func() bool { return dg() && acctGate.Allow() }
	}
	mon, err := m.startFn(ui.BGMonitorConfig{
		Account:  key,
		Core:     s.svc,
		Sink:     m.sink,
		Routes:   m.routes,
		Gate:     gate,
		Ledger:   m.ledger,
		OnUnread: m.onUnread,
		OnLifecycle: func(ev ui.BGLifecycle) {
			switch ev.State {
			case ui.BGAccountSignedOut:
				if m.removeIf(key, gen) {
					if m.clearUnread != nil {
						m.clearUnread(key)
					}
					if m.signedOut != nil {
						m.signedOut(key)
					}
				}
			case ui.BGAccountEnded:
				if m.removeIf(key, gen) && m.clearUnread != nil {
					m.clearUnread(key)
				}
			}
		},
	})
	if err != nil {
		return err
	}
	m.live[key] = bgMonEntry{gen: gen, mon: mon}
	return nil
}

// stop ends key's monitor, if it has one, and clears its background unread badge.
func (m *bgMonitors) stop(key string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	entry := m.live[key]
	delete(m.live, key)
	clearUnread := m.clearUnread
	m.mu.Unlock()
	if entry.mon != nil {
		entry.mon.Stop()
	}
	if clearUnread != nil {
		clearUnread(key)
	}
}

// stopAll ends every monitor and refuses later starts. Shutdown calls it before
// the pool tears its clients down.
func (m *bgMonitors) stopAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.stopped = true
	all := m.live
	m.live = map[string]bgMonEntry{}
	clearUnread := m.clearUnread
	m.mu.Unlock()
	for k, entry := range all {
		if entry.mon != nil {
			entry.mon.Stop()
		}
		if clearUnread != nil {
			clearUnread(k)
		}
	}
}

// moveMonitors gives the window's monitor to the account it now shows: target's
// monitor stops, and the session the window let go (parked, still running) gets
// one. It runs on the UI goroutine, in the handoff's Attach.
func (w *bgWire) moveMonitors(target string, parked session) {
	if w.mons == nil {
		return
	}
	w.mons.stop(target)
	if parked.c != nil && parked.svc != nil {
		if err := w.mons.start(workspaces.Key(parked.c.SessionCreds()), parked); err != nil {
			log.Printf("background: no monitor for the window's previous session: %v", err)
		}
	}
}
