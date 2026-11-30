// SPDX-License-Identifier: Unlicense OR MIT

//go:build darwin && !ios

package app

import (
	"errors"
	"image"
	"io"
	"log"
	"runtime"
	"runtime/cgo"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"gioui.org/internal/f32"
	"gioui.org/io/event"
	"gioui.org/io/key"
	"gioui.org/io/pointer"
	"gioui.org/io/system"
	"gioui.org/io/transfer"
	"gioui.org/op"
	"gioui.org/unit"

	_ "gioui.org/internal/cocoainit"
)

/*
#cgo CFLAGS: -Werror -Wno-deprecated-declarations -fobjc-arc -x objective-c
#cgo LDFLAGS: -framework AppKit -framework QuartzCore

#include <AppKit/AppKit.h>
#include <objc/message.h>

#define MOUSE_MOVE 1
#define MOUSE_UP 2
#define MOUSE_DOWN 3
#define MOUSE_SCROLL 4

__attribute__ ((visibility ("hidden"))) void gio_main(void);
__attribute__ ((visibility ("hidden"))) void gio_init(void);
__attribute__ ((visibility ("hidden"))) CFTypeRef gio_createView(int presentWithTrans);
__attribute__ ((visibility ("hidden"))) CFTypeRef gio_createWindow(CFTypeRef viewRef, CGFloat width, CGFloat height, int panel, int hiddenTitlebar);
__attribute__ ((visibility ("hidden"))) void gio_viewSetHandle(CFTypeRef viewRef, uintptr_t handle);
// Clack patch (CLACK_PATCHES.md §24)
__attribute__ ((visibility ("hidden"))) void gio_redrawTrafficLights(CFTypeRef windowRef);
__attribute__ ((visibility ("hidden"))) void gio_setTitlebar(CFTypeRef viewRef, int hidden, int lightSet, CGFloat x, CGFloat y);
__attribute__ ((visibility ("hidden"))) void gio_setOrderedOut(CFTypeRef viewRef, int out);
// Clack patch (CLACK_PATCHES.md §32)
__attribute__ ((visibility ("hidden"))) void gio_eachView(void);

// NSWorkspace's sleep and wake (gio_onPowerEvent; Clack patch,
// CLACK_PATCHES.md §32).
#define GIO_WILL_SLEEP 0
#define GIO_DID_WAKE 1
#define GIO_SCREENS_SLEEP 2
#define GIO_SCREENS_WAKE 3

static int isOcclusionVisible(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		return (window.occlusionState & NSWindowOcclusionStateVisible) != 0 ? 1 : 0;
	}
}

static void writeClipboard(CFTypeRef str) {
	@autoreleasepool {
		NSString *s = (__bridge NSString *)str;
		NSPasteboard *p = NSPasteboard.generalPasteboard;
		[p declareTypes:@[NSPasteboardTypeString] owner:nil];
		[p setString:s forType:NSPasteboardTypeString];
	}
}

static CFTypeRef readClipboard(void) {
	@autoreleasepool {
		NSPasteboard *p = NSPasteboard.generalPasteboard;
		NSString *content = [p stringForType:NSPasteboardTypeString];
		return (__bridge_retained CFTypeRef)content;
	}
}

static CGFloat viewHeight(CFTypeRef viewRef) {
	@autoreleasepool {
		NSView *view = (__bridge NSView *)viewRef;
		return [view bounds].size.height;
	}
}

static CGFloat viewWidth(CFTypeRef viewRef) {
	@autoreleasepool {
		NSView *view = (__bridge NSView *)viewRef;
		return [view bounds].size.width;
	}
}

static CGFloat getScreenBackingScale(void) {
	@autoreleasepool {
		return [NSScreen.mainScreen backingScaleFactor];
	}
}

static CGFloat getViewBackingScale(CFTypeRef viewRef) {
	@autoreleasepool {
		NSView *view = (__bridge NSView *)viewRef;
		return [view.window backingScaleFactor];
	}
}

static void setNeedsDisplay(CFTypeRef viewRef) {
	@autoreleasepool {
		NSView *view = (__bridge NSView *)viewRef;
		[view setNeedsDisplay:YES];
	}
}

static NSPoint cascadeTopLeftFromPoint(CFTypeRef windowRef, NSPoint topLeft) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		return [window cascadeTopLeftFromPoint:topLeft];
	}
}

static void makeKeyAndOrderFront(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		[window makeKeyAndOrderFront:nil];
	}
}

// orderFrontRegardless is Electron's showInactive (Clack patch,
// CLACK_PATCHES.md §8).
static void orderFrontRegardless(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		[window orderFrontRegardless];
	}
}

static void makeFirstResponder(CFTypeRef windowRef, CFTypeRef viewRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		NSView *view = (__bridge NSView *)viewRef;
		[window makeFirstResponder:view];
	}
}

static void toggleFullScreen(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		[window toggleFullScreen:nil];
	}
}

static NSWindowStyleMask getWindowStyleMask(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		return [window styleMask];
	}
}

static void setWindowStyleMask(CFTypeRef windowRef, NSWindowStyleMask mask) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		window.styleMask = mask;
	}
}

static void setWindowTitleVisibility(CFTypeRef windowRef, NSWindowTitleVisibility state) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		window.titleVisibility = state;
	}
}

static void setWindowTitlebarAppearsTransparent(CFTypeRef windowRef, int transparent) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		window.titlebarAppearsTransparent = (BOOL)transparent;
	}
}

static void setWindowStandardButtonHidden(CFTypeRef windowRef, NSWindowButton btn, int hide) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		[window standardWindowButton:btn].hidden = (BOOL)hide;
	}
}

static void performWindowDragWithEvent(CFTypeRef windowRef, CFTypeRef evt) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		[window performWindowDragWithEvent:(__bridge NSEvent*)evt];
	}
}

static void closeWindow(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow* window = (__bridge NSWindow *)windowRef;
		[window performClose:nil];
	}
}

static void setSize(CFTypeRef windowRef, CGFloat width, CGFloat height) {
	@autoreleasepool {
		NSWindow* window = (__bridge NSWindow *)windowRef;
		NSSize size = NSMakeSize(width, height);
		[window setContentSize:size];
	}
}

static void setMinSize(CFTypeRef windowRef, CGFloat width, CGFloat height) {
	@autoreleasepool {
		NSWindow* window = (__bridge NSWindow *)windowRef;
		window.contentMinSize = NSMakeSize(width, height);
	}
}

static void setMaxSize(CFTypeRef windowRef, CGFloat width, CGFloat height) {
	@autoreleasepool {
		NSWindow* window = (__bridge NSWindow *)windowRef;
		window.contentMaxSize = NSMakeSize(width, height);
		window.maxFullScreenContentSize = NSMakeSize(width, height);
	}
}

static void setScreenFrame(CFTypeRef windowRef, CGFloat x, CGFloat y, CGFloat w, CGFloat h) {
	@autoreleasepool {
		NSWindow* window = (__bridge NSWindow *)windowRef;
		NSRect r = NSMakeRect(x, y, w, h);
		[window setFrame:r display:YES];
	}
}

static void resetLayerFrame(CFTypeRef viewRef) {
	@autoreleasepool {
		NSView* view = (__bridge NSView *)viewRef;
		NSRect r = view.frame;
		view.layer.frame = r;
	}
}

static void hideWindow(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow* window = (__bridge NSWindow *)windowRef;
		[window miniaturize:window];
	}
}

static void unhideWindow(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow* window = (__bridge NSWindow *)windowRef;
		[window deminiaturize:window];
	}
}

static NSRect getScreenFrame(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow* window = (__bridge NSWindow *)windowRef;
		return [[window screen] frame];
	}
}

static void setTitle(CFTypeRef windowRef, CFTypeRef titleRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		window.title = (__bridge NSString *)titleRef;
	}
}

static void setWindowLevel(CFTypeRef windowRef, NSWindowLevel level) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		window.level = level;
	}
}

static int isWindowZoomed(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		return window.zoomed ? 1 : 0;
	}
}

static int isWindowMiniaturized(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		return window.miniaturized ? 1 : 0;
	}
}

static void zoomWindow(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		[window zoom:nil];
	}
}

static CFTypeRef layerForView(CFTypeRef viewRef) {
	@autoreleasepool {
		NSView *view = (__bridge NSView *)viewRef;
		return (__bridge CFTypeRef)view.layer;
	}
}

static CFTypeRef windowForView(CFTypeRef viewRef) {
	@autoreleasepool {
		NSView *view = (__bridge NSView *)viewRef;
		return (__bridge CFTypeRef)view.window;
	}
}

static void raiseWindow(CFTypeRef windowRef) {
	@autoreleasepool {
		NSRunningApplication *currentApp = [NSRunningApplication currentApplication];
		if (![currentApp isActive]) {
			[currentApp activateWithOptions:(NSApplicationActivateAllWindows | NSApplicationActivateIgnoringOtherApps)];
		}
		NSWindow* window = (__bridge NSWindow *)windowRef;
		[window makeKeyAndOrderFront:nil];
	}
}

static CFTypeRef createInputContext(CFTypeRef clientRef) {
	@autoreleasepool {
		id<NSTextInputClient> client = (__bridge id<NSTextInputClient>)clientRef;
		NSTextInputContext *ctx = [[NSTextInputContext alloc] initWithClient:client];
		return CFBridgingRetain(ctx);
	}
}

static void discardMarkedText(CFTypeRef viewRef) {
	@autoreleasepool {
		id<NSTextInputClient> view = (__bridge id<NSTextInputClient>)viewRef;
		NSTextInputContext *ctx = [NSTextInputContext currentInputContext];
		if (view == [ctx client]) {
			[ctx discardMarkedText];
		}
	}
}

static void invalidateCharacterCoordinates(CFTypeRef viewRef) {
	@autoreleasepool {
		id<NSTextInputClient> view = (__bridge id<NSTextInputClient>)viewRef;
		NSTextInputContext *ctx = [NSTextInputContext currentInputContext];
		if (view == [ctx client]) {
			[ctx invalidateCharacterCoordinates];
		}
	}
}

static void interpretKeyEvents(CFTypeRef viewRef, CFTypeRef eventRef) {
	@autoreleasepool {
		NSView *view = (__bridge NSView *)viewRef;
		NSEvent *event = (__bridge NSEvent *)eventRef;
		[view interpretKeyEvents:[NSArray arrayWithObject:event]];
	}
}

static int isMiniaturized(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		return window.miniaturized ? 1 : 0;
	}
}

// Clack patch (CLACK_PATCHES.md §24): Window.Hide, and a double-click on
// a drag area.

static void orderOut(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		[window orderOut:nil];
	}
}

// toggleFullScreenLater leaves (or enters) full screen once the run loop
// is back in its default mode: AppKit ignores a toggleFullScreen: from
// inside a close button's windowShouldClose: (and its click's tracking).
static void toggleFullScreenLater(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		[window performSelector:@selector(toggleFullScreen:) withObject:nil afterDelay:0];
	}
}

static int isWindowVisible(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		return window.visible ? 1 : 0;
	}
}

// doubleClickAction is System Settings' "Double-click a window's title
// bar to": the AppleActionOnDoubleClick user default (retained), or NULL.
static CFTypeRef doubleClickAction(void) {
	@autoreleasepool {
		NSString *s = [[NSUserDefaults standardUserDefaults] stringForKey:@"AppleActionOnDoubleClick"];
		return s != nil ? CFBridgingRetain(s) : NULL;
	}
}

// canZoomFill: the window has macOS 15's Fill (_zoomFill:).
static int canZoomFill(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		return [window respondsToSelector:NSSelectorFromString(@"_zoomFill:")] ? 1 : 0;
	}
}

static void zoomFill(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		SEL sel = NSSelectorFromString(@"_zoomFill:");
		if ([window respondsToSelector:sel]) {
			((void (*)(id, SEL, id))objc_msgSend)(window, sel, nil);
		}
	}
}

static void performZoom(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		[window performZoom:nil];
	}
}

static void performMiniaturize(CFTypeRef windowRef) {
	@autoreleasepool {
		NSWindow *window = (__bridge NSWindow *)windowRef;
		[window performMiniaturize:nil];
	}
}
*/
import "C"

func init() {
	// Darwin requires that UI operations happen on the main thread only.
	runtime.LockOSThread()
	// Register launch finished listener.
	C.gio_init()
}

// AppKitViewEvent notifies the client of changes to the window AppKit handles.
// The handles are retained until another AppKitViewEvent is sent.
type AppKitViewEvent struct {
	// View is a CFTypeRef for the NSView for the window.
	View uintptr
	// Layer is a CFTypeRef of the CALayer of View.
	Layer uintptr
}

type window struct {
	view        C.CFTypeRef
	w           *callbacks
	anim        bool
	displayLink *displayLink
	// redraw is a single entry channel for making sure only one
	// display link redraw request is in flight.
	redraw      chan struct{}
	cursor      pointer.Cursor
	pointerBtns pointer.Buttons
	loop        *eventLoop
	lastMods    C.NSUInteger

	scale  float32
	config Config

	keysDown map[key.Name]struct{}
	// cmdKeys is for storing the current key event while
	// waiting for a doCommandBySelector.
	cmdKeys cmdKeys

	// Clack patch (CLACK_PATCHES.md §24): titlebarHidden is a decorated
	// window with HiddenTitleBar applied; hidden is a window Hide ordered
	// out, which draws nothing until it is back on screen; hideAfterFullscreen
	// is a Hide waiting for the window to leave full screen.
	titlebarHidden      bool
	hidden              bool
	hideAfterFullscreen bool

	// occluded is a Clack patch (CLACK_PATCHES.md §32): AppKit's last
	// occlusion change left the window without NSWindowOcclusionStateVisible
	// (covered, on another Space, minimized, ordered out). It draws nothing
	// until AppKit says it's visible.
	occluded bool
}

// Clack patch (CLACK_PATCHES.md §32): screensAsleep is
// NSWorkspaceScreensDidSleepNotification with neither ScreensDidWake nor
// input since: no window draws. The times are wall clock (the monotonic one
// stands still while the computer sleeps). Main thread.
var (
	screensAsleep  bool
	screensSleptAt time.Time
	systemSleptAt  time.Time
)

type cmdKeys struct {
	eventStr  string
	eventMods key.Modifiers
	// pending (Clack patch 29): set before interpretKeyEvents:,
	// cleared by the doCommandBySelector: that delivers the press.
	pending bool
}

// launched is closed when applicationDidFinishLaunching is called.
var launched = make(chan struct{})

// nextTopLeft is the offset to use for the next window's call to
// cascadeTopLeftFromPoint.
var nextTopLeft C.NSPoint

func windowFor(h C.uintptr_t) *window {
	return cgo.Handle(h).Value().(*window)
}

func (w *window) contextView() C.CFTypeRef {
	return w.view
}

func (w *window) ReadClipboard() {
	cstr := C.readClipboard()
	if cstr != 0 {
		defer C.CFRelease(cstr)
	}
	content := nsstringToString(cstr)
	w.ProcessEvent(transfer.DataEvent{
		Type: "application/text",
		Open: func() io.ReadCloser {
			return io.NopCloser(strings.NewReader(content))
		},
	})
}

func (w *window) WriteClipboard(mime string, s []byte) {
	cstr := stringToNSString(string(s))
	defer C.CFRelease(cstr)
	C.writeClipboard(cstr)
}

func (w *window) updateWindowMode() {
	w.scale = float32(C.getViewBackingScale(w.view))
	wf, hf := float32(C.viewWidth(w.view)), float32(C.viewHeight(w.view))
	w.config.Size = image.Point{
		X: int(wf*w.scale + .5),
		Y: int(hf*w.scale + .5),
	}
	w.config.Mode = Windowed
	window := C.windowForView(w.view)
	// Clack patch (CLACK_PATCHES.md §25): where the window is.
	w.config.bounds, w.config.display = windowPlacement(window)
	if window == 0 {
		return
	}
	style := int(C.getWindowStyleMask(C.windowForView(w.view)))
	switch {
	case style&C.NSWindowStyleMaskFullScreen != 0:
		w.config.Mode = Fullscreen
	case C.isWindowZoomed(window) != 0:
		w.config.Mode = Maximized
	}
	// Clack patch (CLACK_PATCHES.md §24): a hidden title bar's content
	// covers the title bar too, and the window is still decorated (else
	// Gio would draw its own decorations in it).
	w.config.Decorated = style&C.NSWindowStyleMaskFullSizeContentView == 0 || w.titlebarHidden
}

func (w *window) Configure(options []Option) {
	screenScale := float32(C.getScreenBackingScale())
	cfg := configFor(screenScale)
	cnf := w.config
	cnf.apply(cfg, options)
	window := C.windowForView(w.view)
	// Clack patch (CLACK_PATCHES.md §24): HiddenTitleBar on a decorated
	// window keeps the buttons, TrafficLightPosition moves them.
	w.config.hiddenTitleBar = cnf.hiddenTitleBar
	w.config.trafficLight = cnf.trafficLight
	w.titlebarHidden = cnf.Decorated && cnf.hiddenTitleBar

	origMask := C.getWindowStyleMask(window)
	mask := origMask
	fullscreen := mask&C.NSWindowStyleMaskFullScreen != 0
	// Clack patch (CLACK_PATCHES.md §25): the size limits hold in every
	// mode (they were only set for Windowed, so a window opened maximized
	// had no minimum), and Bounds places the window before the mode
	// changes, so a maximize or full screen happens on the display it was
	// placed on. Electron's setBounds does nothing in full screen.
	w.config.MinSize = cnf.MinSize
	minPt := cnf.MinSize.Div(int(screenScale))
	C.setMinSize(window, C.CGFloat(minPt.X), C.CGFloat(minPt.Y))
	w.config.MaxSize = cnf.MaxSize
	if maxPt := cnf.MaxSize.Div(int(screenScale)); maxPt != (image.Point{}) {
		C.setMaxSize(window, C.CGFloat(maxPt.X), C.CGFloat(maxPt.Y))
	}
	if cnf.boundsSet && !fullscreen {
		setWindowBounds(window, cnf.bounds)
	}
	switch cnf.Mode {
	case Fullscreen:
		if C.isWindowMiniaturized(window) != 0 {
			C.unhideWindow(window)
		}
		if !fullscreen {
			if C.isWindowVisible(window) == 0 && !w.hidden {
				// Clack patch (CLACK_PATCHES.md §25): a window's first
				// options run before it is ordered front; it goes full
				// screen once it is on the screen.
				C.toggleFullScreenLater(window)
			} else {
				C.toggleFullScreen(window)
			}
		}
	case Minimized:
		C.hideWindow(window)
	case Maximized:
		if C.isWindowMiniaturized(window) != 0 {
			C.unhideWindow(window)
		}
		if fullscreen {
			C.toggleFullScreen(window)
		}
		w.setTitle(cnf.Title)
		if C.isWindowZoomed(window) == 0 {
			C.zoomWindow(window)
		}
	case Windowed:
		if C.isWindowMiniaturized(window) != 0 {
			C.unhideWindow(window)
		}
		if fullscreen {
			C.toggleFullScreen(window)
		}
		w.setTitle(cnf.Title)
		if !cnf.boundsSet {
			w.config.Size = cnf.Size
			cnf.Size = cnf.Size.Div(int(screenScale))
			C.setSize(window, C.CGFloat(cnf.Size.X), C.CGFloat(cnf.Size.Y))
			if C.isWindowZoomed(window) != 0 {
				C.zoomWindow(window)
			}
		} else {
			// Clack patch (CLACK_PATCHES.md §25): placed above; the size
			// until a draw reads it, for an option before that draw.
			w.config.Size = image.Point{
				X: int(float32(C.viewWidth(w.view))*screenScale + .5),
				Y: int(float32(C.viewHeight(w.view))*screenScale + .5),
			}
		}
	}
	style := C.NSWindowStyleMask(C.NSWindowStyleMaskTitled | C.NSWindowStyleMaskResizable | C.NSWindowStyleMaskMiniaturizable | C.NSWindowStyleMaskClosable)
	style = C.NSWindowStyleMaskFullSizeContentView
	mask &^= style
	barTrans := C.int(C.NO)
	titleVis := C.NSWindowTitleVisibility(C.NSWindowTitleVisible)
	buttonsHidden := C.int(C.NO)
	if !cnf.Decorated {
		mask |= style
		barTrans = C.YES
		titleVis = C.NSWindowTitleHidden
		buttonsHidden = C.YES
	} else if w.titlebarHidden {
		// Clack patch (CLACK_PATCHES.md §24): Electron's titleBarStyle
		// "hidden". In full screen the title bar AppKit reveals is an
		// ordinary one (NotifyWindowEnterFullScreen).
		mask |= style
		if !fullscreen {
			barTrans = C.YES
			titleVis = C.NSWindowTitleHidden
		}
	}
	if cnf.TopMost {
		C.setWindowLevel(window, C.NSFloatingWindowLevel)
	}
	C.setWindowTitlebarAppearsTransparent(window, barTrans)
	C.setWindowTitleVisibility(window, titleVis)
	if mask != origMask {
		C.setWindowStyleMask(window, mask)
	}
	C.setWindowStandardButtonHidden(window, C.NSWindowCloseButton, buttonsHidden)
	C.setWindowStandardButtonHidden(window, C.NSWindowMiniaturizeButton, buttonsHidden)
	C.setWindowStandardButtonHidden(window, C.NSWindowZoomButton, buttonsHidden)
	// Clack patch (CLACK_PATCHES.md §24): AppKit lays the title bar out
	// again after the title, the style and the buttons' visibility
	// change (Electron redraws after OnTitleChanged, and after visibility
	// changes on macOS 26), so the buttons go back where they belong.
	tl := cnf.trafficLight
	C.gio_setTitlebar(w.view, boolInt(w.titlebarHidden), boolInt(tl.set), C.CGFloat(tl.x), C.CGFloat(tl.y))
	C.gio_redrawTrafficLights(window)
	// When toggling the titlebar, the layer doesn't update its frame
	// until the next resize. Force it.
	C.resetLayerFrame(w.view)
	windowReapplyCursor(w.cursor)
}

// boolInt is b as a C int (Clack patch, CLACK_PATCHES.md §24).
func boolInt(b bool) C.int {
	if b {
		return 1
	}
	return 0
}

func (w *window) setTitle(title string) {
	w.config.Title = title
	titleC := stringToNSString(title)
	defer C.CFRelease(titleC)
	C.setTitle(C.windowForView(w.view), titleC)
}

func (w *window) Perform(acts system.Action) {
	window := C.windowForView(w.view)
	walkActions(acts, func(a system.Action) {
		switch a {
		case system.ActionCenter:
			r := C.getScreenFrame(window) // the screen size of the window
			screenScale := float32(C.getScreenBackingScale())
			sz := w.config.Size.Div(int(screenScale))
			x := (int(r.size.width) - sz.X) / 2
			y := (int(r.size.height) - sz.Y) / 2
			C.setScreenFrame(window, C.CGFloat(x), C.CGFloat(y), C.CGFloat(sz.X), C.CGFloat(sz.Y))
		case system.ActionRaise:
			C.raiseWindow(window)
			w.shown() // Clack patch (CLACK_PATCHES.md §24)
		}
	})
	if acts&system.ActionClose != 0 {
		C.closeWindow(window)
	}
}

// hide is a Clack patch (CLACK_PATCHES.md §24): Window.Hide on macOS,
// Electron's NativeWindowMac::Hide ([window orderOut:]). A full-screen
// window leaves full screen first and goes once it has (windowDidExitFullScreen:),
// as Slack's close handler awaits leave-full-screen before it hides; the
// mode is Windowed from now on, so an option given meanwhile doesn't put
// it back in full screen. Until it is on screen again (ActionRaise, or
// any other order-front) the window draws no frames: a frame would wait
// for a drawable nothing shows (§32).
func (w *window) hide() bool {
	window := C.windowForView(w.view)
	if window == 0 {
		return false
	}
	if C.getWindowStyleMask(window)&C.NSWindowStyleMaskFullScreen != 0 {
		w.hideAfterFullscreen = true
		w.config.Mode = Windowed
		C.toggleFullScreenLater(window)
		return true
	}
	w.orderOut(window)
	return true
}

func (w *window) orderOut(window C.CFTypeRef) {
	w.setHidden(true)
	w.displayLink.Stop()
	C.orderOut(window)
	w.w.ClackGPUIdle() // Clack patch (CLACK_PATCHES.md §46): no frames for now
}

func (w *window) setHidden(hidden bool) {
	w.hidden = hidden
	C.gio_setOrderedOut(w.view, boolInt(hidden))
}

// shown is a Clack patch (CLACK_PATCHES.md §24): a window Hide ordered out
// that is on screen again draws again.
func (w *window) shown() {
	if !w.hidden {
		return
	}
	window := C.windowForView(w.view)
	if window == 0 || C.isWindowVisible(window) == 0 {
		return
	}
	w.setHidden(false)
	C.setNeedsDisplay(w.view)
	w.SetAnimating(w.anim)
}

// gio_onExitedFullScreen: the window left full screen (exited), or failed
// to, which ends a Hide's wait (the window stays).
//
//export gio_onExitedFullScreen
func gio_onExitedFullScreen(h C.uintptr_t, exited C.int) {
	w := windowFor(h)
	if !w.hideAfterFullscreen {
		return
	}
	w.hideAfterFullscreen = false
	if window := C.windowForView(w.view); window != 0 && exited != 0 {
		w.orderOut(window)
	}
}

// gio_onOcclusionChanged: AppKit changed the window's occlusionState
// (visible: NSWindowOcclusionStateVisible, or a full-screen transition,
// which counts as visible).
//
//export gio_onOcclusionChanged
func gio_onOcclusionChanged(h C.uintptr_t, visible C.int) {
	w := windowFor(h)
	w.shown() // Clack patch (CLACK_PATCHES.md §24): back on screen after Hide
	// Clack patch (CLACK_PATCHES.md §32): an occluded window draws nothing;
	// it draws again the moment AppKit says it's visible, as Chromium shows
	// an occluded WebContents again at once (WebContentsViewCocoa).
	occluded := visible == 0
	if occluded == w.occluded {
		return
	}
	w.occluded = occluded
	if occluded {
		w.displayLink.Stop()
		w.w.ClackGPUIdle() // Clack patch (CLACK_PATCHES.md §46): no frames for now
		return
	}
	w.resume()
}

// drawPaused is a Clack patch (CLACK_PATCHES.md §32): the window draws
// nothing for now. The screens are asleep, or AppKit's last occlusion
// change said it's occluded and its occlusionState still does (so a
// visible window never waits on a notification). A frame would wait up to
// a second for a drawable nothing shows; Chromium counts these windows
// occluded too (WindowOcclusionCheckerMac). Main thread.
func (w *window) drawPaused() bool {
	if screensAsleep {
		return true
	}
	if !w.occluded {
		return false
	}
	window := C.windowForView(w.view)
	return window != 0 && C.isOcclusionVisible(window) == 0
}

// resume is a Clack patch (CLACK_PATCHES.md §32): a window that can draw
// again draws a frame, and its animation goes on. Main thread.
func (w *window) resume() {
	if w.view == 0 || w.drawPaused() {
		return
	}
	C.setNeedsDisplay(w.view)
	w.SetAnimating(w.anim)
}

// gio_onPowerEvent is a Clack patch (CLACK_PATCHES.md §32): NSWorkspace's
// sleep and wake notifications, each a line in the log. The screens'
// sleep stops every window's frames until their wake: the computer's own
// wake doesn't end it, its screens may still be off (Chromium's
// WindowOcclusionCheckerMac keeps its displays-asleep state until
// ScreensDidWake too).
//
//export gio_onPowerEvent
func gio_onPowerEvent(kind C.int) {
	now := time.Now().Round(0)
	switch kind {
	case C.GIO_WILL_SLEEP:
		systemSleptAt = now
		log.Print("gio: macOS is going to sleep (NSWorkspaceWillSleepNotification)")
	case C.GIO_DID_WAKE:
		log.Printf("gio: macOS woke from sleep%s (NSWorkspaceDidWakeNotification)", sinceWall(systemSleptAt, now))
		systemSleptAt = time.Time{}
	case C.GIO_SCREENS_SLEEP:
		setScreensAsleep(true, now, "")
	case C.GIO_SCREENS_WAKE:
		setScreensAsleep(false, now, "")
	}
}

// setScreensAsleep records the screens' sleep or wake (input: what showed
// they're on when no ScreensDidWake came) and pauses or resumes every
// window. Main thread.
func setScreensAsleep(asleep bool, now time.Time, input string) {
	if asleep == screensAsleep {
		return
	}
	screensAsleep = asleep
	switch {
	case asleep:
		screensSleptAt = now
		log.Print("gio: the screens went to sleep: windows draw no frames until they wake (NSWorkspaceScreensDidSleepNotification)")
	case input != "":
		log.Printf("gio: input while the screens were asleep (%s%s, no NSWorkspaceScreensDidWakeNotification): windows draw again", input, sinceWall(screensSleptAt, now))
	default:
		log.Printf("gio: the screens woke up%s: windows draw again (NSWorkspaceScreensDidWakeNotification)", sinceWall(screensSleptAt, now))
	}
	C.gio_eachView() // gio_onScreensChanged for each window
}

// screensOn: input reached a window while the screens were asleep, so
// they're on (Clack patch, CLACK_PATCHES.md §32): a ScreensDidWake that
// never came doesn't keep a window the user is using from drawing.
func screensOn(input string) {
	if screensAsleep {
		setScreensAsleep(false, time.Now().Round(0), input)
	}
}

//export gio_onScreensChanged
func gio_onScreensChanged(h C.uintptr_t) {
	w := windowFor(h)
	if screensAsleep {
		w.displayLink.Stop()
		return
	}
	w.resume()
}

// sinceWall is " after <now-t>", or "" without t.
func sinceWall(t, now time.Time) string {
	if t.IsZero() {
		return ""
	}
	return " after " + now.Sub(t).Round(time.Second).String()
}

// titlebarDoubleClick is a Clack patch (CLACK_PATCHES.md §24): what a
// double-click on a drag area does (titlebarDoubleClickAction).
func (w *window) titlebarDoubleClick() {
	window := C.windowForView(w.view)
	if window == 0 {
		return
	}
	pref := C.doubleClickAction()
	set := pref != 0
	var s string
	if set {
		s = nsstringToString(pref)
		C.CFRelease(pref)
	}
	switch titlebarDoubleClickAction(s, set, C.canZoomFill(window) != 0) {
	case titlebarDoubleClickFill:
		C.zoomFill(window)
	case titlebarDoubleClickZoom:
		C.performZoom(window)
	case titlebarDoubleClickMinimize:
		C.performMiniaturize(window)
	}
}

func (w *window) SetCursor(cursor pointer.Cursor) {
	w.cursor = windowSetCursor(w.cursor, cursor)
}

func (w *window) EditorStateChanged(old, new editorState) {
	if shouldCancelComposition(old, new) {
		C.discardMarkedText(w.view)
		w.w.SetComposingRegion(key.Range{Start: -1, End: -1})
	}
	if old.Selection.Caret != new.Selection.Caret || old.Selection.Transform != new.Selection.Transform {
		C.invalidateCharacterCoordinates(w.view)
	}
}

func (w *window) ShowTextInput(show bool) {}

func (w *window) SetInputHint(_ key.InputHint) {}

func (w *window) SetAnimating(anim bool) {
	w.anim = anim
	window := C.windowForView(w.view)
	// Clack patch (CLACK_PATCHES.md §24): not while Hide has it off screen;
	// §32: nor while it's occluded or the screens are asleep.
	if w.anim && window != 0 && C.isMiniaturized(window) == 0 && (!w.hidden || C.isWindowVisible(window) != 0) && !w.drawPaused() {
		w.displayLink.Start()
	} else {
		w.displayLink.Stop()
	}
}

func (w *window) runOnMain(f func()) {
	runOnMain(func() {
		// Make sure the view is still valid. The window might've been closed
		// during the switch to the main thread.
		if w.view != 0 {
			f()
		}
	})
}

//export gio_onKeys
func gio_onKeys(h C.uintptr_t, event C.CFTypeRef, cstr C.CFTypeRef, ti C.double, mods C.NSUInteger, keyDown C.bool) {
	w := windowFor(h)
	if w.keysDown == nil {
		w.keysDown = make(map[key.Name]struct{})
	}
	str := nsstringToString(cstr)
	kmods := convertMods(mods)
	cmd := kmods.Contain(key.ModCommand)
	ctrl := kmods.Contain(key.ModCtrl)
	ks := key.Release
	commanded := false
	if keyDown {
		screensOn("a key press") // Clack patch (CLACK_PATCHES.md §32)
		ks = key.Press
		w.cmdKeys.eventStr = str
		w.cmdKeys.eventMods = kmods
		w.cmdKeys.pending = true
		C.interpretKeyEvents(w.view, event)
		// Clack patch 29 (CLACK_PATCHES.md): AppKit's text system sends no
		// command for a ⌘ press with ⌥ held (⌥⌘B, ⌥⇧⌘D, ⌃⌥⇧⌘D: neither
		// doCommandBySelector: nor insertText:), nor for ⌃Tab / ⌃⇧Tab when
		// unbound, and Gio lost those. Such presses are delivered below instead.
		commanded = !w.cmdKeys.pending
		if (cmd || ctrl) && !commanded {
			w.cmdKeys = cmdKeys{}
		}
	}
	for _, k := range str {
		if n, ok := convertKey(k); ok {
			ke := key.Event{
				Name:      n,
				Modifiers: kmods,
				State:     ks,
			}
			if keyDown {
				w.keysDown[ke.Name] = struct{}{}
				// doCommandBySelector already processed command keys (when
				// commanded) and ⌘ keys; an unmodified command key that got
				// no selector went to an input method.
				if _, isCmd := convertCommandKey(k); isCmd && (commanded || (!cmd && !ctrl)) || cmd && commanded {
					return
				}
			} else {
				if _, pressed := w.keysDown[n]; !pressed {
					continue
				}
				delete(w.keysDown, n)
			}
			w.ProcessEvent(ke)
		}
	}
}

//export gio_onCommandBySelector
func gio_onCommandBySelector(h C.uintptr_t) C.bool {
	w := windowFor(h)
	ev := w.cmdKeys
	w.cmdKeys = cmdKeys{}
	handled := false
	for _, k := range ev.eventStr {
		n, ok := convertCommandKey(k)
		if !ok && ev.eventMods.Contain(key.ModCommand) {
			n, ok = convertKey(k)
		}
		if !ok {
			continue
		}
		ke := key.Event{
			Name:      n,
			Modifiers: ev.eventMods,
			State:     key.Press,
		}
		handled = w.processEvent(ke) || handled
	}
	return C.bool(handled)
}

//export gio_onFlagsChanged
func gio_onFlagsChanged(h C.uintptr_t, curMods C.NSUInteger) {
	w := windowFor(h)

	mods := []C.NSUInteger{C.NSControlKeyMask, C.NSAlternateKeyMask, C.NSShiftKeyMask, C.NSCommandKeyMask}
	keys := []key.Name{key.NameCtrl, key.NameAlt, key.NameShift, key.NameCommand}

	for i, mod := range mods {
		wasPressed := w.lastMods&mod != 0
		isPressed := curMods&mod != 0

		if wasPressed != isPressed {
			st := key.Release
			if isPressed {
				st = key.Press
			}
			w.ProcessEvent(key.Event{
				Name:  keys[i],
				State: st,
			})
		}
	}

	w.lastMods = curMods
}

//export gio_onText
func gio_onText(h C.uintptr_t, cstr C.CFTypeRef) {
	str := nsstringToString(cstr)
	w := windowFor(h)
	w.w.EditorInsert(str)
}

// Clack patch (CLACK_PATCHES.md §11): GioView's NSDraggingDestination
// methods (os_macos.m). paths is NUL-separated, or nil.
//
//export gio_onFileDrop
func gio_onFileDrop(h C.uintptr_t, kind C.int, x, y C.CGFloat, paths C.CFTypeRef, mods C.NSUInteger) {
	w := windowFor(h)
	e := FileDropEvent{
		Kind:      FileDropKind(kind),
		Position:  f32.Point{X: float32(x) * w.scale, Y: float32(y) * w.scale},
		Modifiers: convertMods(mods),
	}
	if s := nsstringToString(paths); s != "" {
		e.Paths = strings.Split(s, "\x00")
	}
	w.ProcessEvent(e)
}

//export gio_onMouse
func gio_onMouse(h C.uintptr_t, evt C.CFTypeRef, cdir C.int, cbtn C.NSInteger, x, y, dx, dy C.CGFloat, ti C.double, mods C.NSUInteger, clicks C.NSInteger) {
	w := windowFor(h)
	switch cdir {
	case C.MOUSE_DOWN:
		screensOn("a click") // Clack patch (CLACK_PATCHES.md §32)
	case C.MOUSE_SCROLL:
		screensOn("a scroll")
	}
	t := time.Duration(float64(ti)*float64(time.Second) + .5)
	xf, yf := float32(x)*w.scale, float32(y)*w.scale
	dxf, dyf := float32(dx)*w.scale, float32(dy)*w.scale
	pos := f32.Point{X: xf, Y: yf}
	var btn pointer.Buttons
	switch cbtn {
	case 0:
		btn = pointer.ButtonPrimary
	case 1:
		btn = pointer.ButtonSecondary
	case 2:
		btn = pointer.ButtonTertiary
	}
	var typ pointer.Kind
	switch cdir {
	case C.MOUSE_MOVE:
		typ = pointer.Move
	case C.MOUSE_UP:
		typ = pointer.Release
		w.pointerBtns &^= btn
		// Clack patch (CLACK_PATCHES.md §24): the release of a
		// double-click on a drag area of a window with a hidden title bar
		// does what the title bar's would, as Chromium's
		// NativeWidgetMacNSWindow sendEvent: does for custom draggable areas
		// (no native title bar gets the clicks: the view takes them all).
		if clicks == 2 && btn == pointer.ButtonPrimary && w.titlebarHidden && w.config.Mode != Fullscreen {
			if act, ok := w.w.ActionAt(pos); ok && act == system.ActionMove {
				w.titlebarDoubleClick()
				return
			}
		}
	case C.MOUSE_DOWN:
		typ = pointer.Press
		w.pointerBtns |= btn
		act, ok := w.w.ActionAt(pos)
		if ok && w.config.Mode != Fullscreen {
			switch act {
			case system.ActionMove:
				C.performWindowDragWithEvent(C.windowForView(w.view), evt)
				return
			}
		}
	case C.MOUSE_SCROLL:
		typ = pointer.Scroll
	default:
		panic("invalid direction")
	}
	w.ProcessEvent(pointer.Event{
		Kind:      typ,
		Source:    pointer.Mouse,
		Time:      t,
		Buttons:   w.pointerBtns,
		Position:  pos,
		Scroll:    f32.Point{X: dxf, Y: dyf},
		Modifiers: convertMods(mods),
		Clicks:    int(clicks), // Clack patch 48: AppKit's count, as Chromium's (CLACK_PATCHES.md §48)
	})
}

//export gio_onDraw
func gio_onDraw(h C.uintptr_t) {
	w := windowFor(h)
	w.draw()
}

// gio_onWindowMove is a Clack patch (CLACK_PATCHES.md §25): a move
// changes Config.Bounds (and maybe Config.Display), which only a draw
// read before; a move draws nothing.
//
//export gio_onWindowMove
func gio_onWindowMove(h C.uintptr_t) {
	w := windowFor(h)
	cnf := w.config
	w.updateWindowMode()
	if w.config != cnf {
		w.ProcessEvent(ConfigEvent{Config: w.config})
	}
}

//export gio_onFocus
func gio_onFocus(h C.uintptr_t, focus C.int) {
	w := windowFor(h)
	windowReapplyCursor(w.cursor)
	w.config.Focused = focus == 1
	w.ProcessEvent(ConfigEvent{Config: w.config})
}

//export gio_onCursorUpdate
func gio_onCursorUpdate(h C.uintptr_t) {
	w := windowFor(h)
	windowReapplyCursor(w.cursor)
}

//export gio_onChangeScreen
func gio_onChangeScreen(h C.uintptr_t, did uint64) {
	w := windowFor(h)
	w.displayLink.SetDisplayID(did)
	C.setNeedsDisplay(w.view)
}

//export gio_hasMarkedText
func gio_hasMarkedText(h C.uintptr_t) C.int {
	w := windowFor(h)
	state := w.w.EditorState()
	if state.compose.Start != -1 {
		return 1
	}
	return 0
}

//export gio_markedRange
func gio_markedRange(h C.uintptr_t) C.NSRange {
	w := windowFor(h)
	state := w.w.EditorState()
	rng := state.compose
	start, end := rng.Start, rng.End
	if start == -1 {
		return C.NSMakeRange(C.NSNotFound, 0)
	}
	u16start := state.UTF16Index(start)
	return C.NSMakeRange(
		C.NSUInteger(u16start),
		C.NSUInteger(state.UTF16Index(end)-u16start),
	)
}

//export gio_selectedRange
func gio_selectedRange(h C.uintptr_t) C.NSRange {
	w := windowFor(h)
	state := w.w.EditorState()
	rng := state.Selection
	start, end := rng.Start, rng.End
	if start > end {
		start, end = end, start
	}
	u16start := state.UTF16Index(start)
	return C.NSMakeRange(
		C.NSUInteger(u16start),
		C.NSUInteger(state.UTF16Index(end)-u16start),
	)
}

//export gio_unmarkText
func gio_unmarkText(h C.uintptr_t) {
	w := windowFor(h)
	w.w.SetComposingRegion(key.Range{Start: -1, End: -1})
}

//export gio_setMarkedText
func gio_setMarkedText(h C.uintptr_t, cstr C.CFTypeRef, selRange C.NSRange, replaceRange C.NSRange) {
	w := windowFor(h)
	str := nsstringToString(cstr)
	state := w.w.EditorState()
	rng := state.compose
	if rng.Start == -1 {
		rng = state.Selection.Range
	}
	if replaceRange.location != C.NSNotFound {
		// replaceRange is relative to marked (or selected) text.
		offset := state.UTF16Index(rng.Start)
		start := state.RunesIndex(int(replaceRange.location) + offset)
		end := state.RunesIndex(int(replaceRange.location+replaceRange.length) + offset)
		rng = key.Range{
			Start: start,
			End:   end,
		}
	}
	w.w.EditorReplace(rng, str)
	comp := key.Range{
		Start: rng.Start,
		End:   rng.Start + utf8.RuneCountInString(str),
	}
	w.w.SetComposingRegion(comp)

	sel := key.Range{Start: comp.End, End: comp.End}
	if selRange.location != C.NSNotFound {
		// selRange is relative to inserted text.
		offset := state.UTF16Index(rng.Start)
		start := state.RunesIndex(int(selRange.location) + offset)
		end := state.RunesIndex(int(selRange.location+selRange.length) + offset)
		sel = key.Range{
			Start: start,
			End:   end,
		}
	}
	w.w.SetEditorSelection(sel)
}

//export gio_substringForProposedRange
func gio_substringForProposedRange(h C.uintptr_t, crng C.NSRange, actual C.NSRangePointer) C.CFTypeRef {
	w := windowFor(h)
	state := w.w.EditorState()
	start, end := state.Snippet.Start, state.Snippet.End
	if start > end {
		start, end = end, start
	}
	rng := key.Range{
		Start: state.RunesIndex(int(crng.location)),
		End:   state.RunesIndex(int(crng.location + crng.length)),
	}
	if rng.Start < start || end < rng.End {
		w.w.SetEditorSnippet(rng)
	}
	u16start := state.UTF16Index(start)
	actual.location = C.NSUInteger(u16start)
	actual.length = C.NSUInteger(state.UTF16Index(end) - u16start)
	return stringToNSString(state.Snippet.Text)
}

//export gio_insertText
func gio_insertText(h C.uintptr_t, cstr C.CFTypeRef, crng C.NSRange) {
	w := windowFor(h)
	str := nsstringToString(cstr)
	// macOS IME in some cases calls insertText for command keys such as backspace
	// instead of doCommandBySelector.
	for _, r := range str {
		if _, ok := convertCommandKey(r); ok {
			w.w.SetComposingRegion(key.Range{Start: -1, End: -1})
			return
		}
	}
	state := w.w.EditorState()
	rng := state.compose
	if rng.Start == -1 {
		rng = state.Selection.Range
	}
	if crng.location != C.NSNotFound {
		rng = key.Range{
			Start: state.RunesIndex(int(crng.location)),
			End:   state.RunesIndex(int(crng.location + crng.length)),
		}
	}
	w.w.EditorReplace(rng, str)
	w.w.SetComposingRegion(key.Range{Start: -1, End: -1})
	start := rng.Start
	if rng.End < start {
		start = rng.End
	}
	pos := start + utf8.RuneCountInString(str)
	w.w.SetEditorSelection(key.Range{Start: pos, End: pos})
}

//export gio_characterIndexForPoint
func gio_characterIndexForPoint(h C.uintptr_t, p C.NSPoint) C.NSUInteger {
	return C.NSNotFound
}

//export gio_firstRectForCharacterRange
func gio_firstRectForCharacterRange(h C.uintptr_t, crng C.NSRange, actual C.NSRangePointer) C.NSRect {
	w := windowFor(h)
	state := w.w.EditorState()
	sel := state.Selection
	u16start := state.UTF16Index(sel.Start)
	actual.location = C.NSUInteger(u16start)
	actual.length = 0
	// Transform to NSView local coordinates (lower left origin, undo backing scale).
	scale := 1. / float32(C.getViewBackingScale(w.view))
	height := float32(C.viewHeight(w.view))
	local := f32.AffineId().Scale(f32.Pt(0, 0), f32.Pt(scale, -scale)).Offset(f32.Pt(0, height))
	t := local.Mul(sel.Transform)
	bounds := f32.Rectangle{
		Min: t.Transform(sel.Pos.Sub(f32.Pt(0, sel.Ascent))),
		Max: t.Transform(sel.Pos.Add(f32.Pt(0, sel.Descent))),
	}.Canon()
	sz := bounds.Size()
	return C.NSMakeRect(
		C.CGFloat(bounds.Min.X), C.CGFloat(bounds.Min.Y),
		C.CGFloat(sz.X), C.CGFloat(sz.Y),
	)
}

func (w *window) draw() {
	// Clack patch (CLACK_PATCHES.md §24): nothing while Hide has the
	// window off screen.
	if w.hidden {
		if window := C.windowForView(w.view); window != 0 && C.isWindowVisible(window) == 0 {
			return
		}
		w.setHidden(false)
	}
	cnf := w.config
	w.updateWindowMode()
	if w.config != cnf {
		w.ProcessEvent(ConfigEvent{Config: w.config})
	}
	select {
	case <-w.redraw:
	default:
	}
	// Clack patch (CLACK_PATCHES.md §32): no frame while the window is
	// occluded or the screens are asleep; resume draws one once it can.
	if w.drawPaused() {
		w.displayLink.Stop()
		return
	}
	if w.anim {
		w.SetAnimating(w.anim)
	}
	sz := w.config.Size
	if sz.X == 0 || sz.Y == 0 {
		return
	}
	cfg := configFor(w.scale)
	w.ProcessEvent(frameEvent{
		FrameEvent: FrameEvent{
			Now:    time.Now(),
			Size:   sz,
			Metric: cfg,
		},
		Sync: true,
	})
}

func (w *window) ProcessEvent(e event.Event) {
	w.processEvent(e)
}

func (w *window) processEvent(e event.Event) bool {
	handled := w.w.ProcessEvent(e)
	w.loop.FlushEvents()
	return handled
}

func (w *window) Event() event.Event {
	return w.loop.Event()
}

func (w *window) Invalidate() {
	w.loop.Invalidate()
}

func (w *window) Run(f func()) {
	w.loop.Run(f)
}

func (w *window) Frame(frame *op.Ops) {
	w.loop.Frame(frame)
}

func configFor(scale float32) unit.Metric {
	return unit.Metric{
		PxPerDp: scale,
		PxPerSp: scale,
	}
}

//export gio_onAttached
func gio_onAttached(h C.uintptr_t, attached C.int) {
	w := windowFor(h)
	if attached != 0 {
		layer := C.layerForView(w.view)
		w.ProcessEvent(AppKitViewEvent{View: uintptr(w.view), Layer: uintptr(layer)})
	} else {
		w.ProcessEvent(AppKitViewEvent{})
		w.SetAnimating(w.anim)
	}
}

//export gio_onDestroy
func gio_onDestroy(h C.uintptr_t) {
	w := windowFor(h)
	w.ProcessEvent(DestroyEvent{})
	w.displayLink.Close()
	w.displayLink = nil
	cgo.Handle(h).Delete()
	w.view = 0
}

//export gio_onCloseRequest
func gio_onCloseRequest(h C.uintptr_t) C.int {
	w := windowFor(h)
	e := &ClosingEvent{}
	w.ProcessEvent(e)
	if e.abort {
		return 0
	}
	return 1
}

// gio_onStartupPoint is gio_main's and the app delegate's startup points
// (Clack patch, CLACK_PATCHES.md §56): 0 NSApplication made, 1 its run
// loop about to start, 2 applicationWillFinishLaunching, where the screens
// are read for the launch's first displays.
//
//export gio_onStartupPoint
func gio_onStartupPoint(p C.int) {
	switch p {
	case 0:
		startupAppKitApp.mark()
	case 1:
		startupAppKitRun.mark()
	case 2:
		startupWillFinish.mark()
		snapshotLaunchScreens() // the launch's first displays (clack_bounds_macos.go)
	}
}

// gio_onQuit is the stub menu's Quit (Clack patch, CLACK_PATCHES.md §56):
// 1 when the app's SetQuitHandler took it (on its own goroutine: never
// the main thread's wait), 0 for terminate:.
//
//export gio_onQuit
func gio_onQuit() C.int {
	if f := quitHook.Load(); f != nil {
		go (*f)()
		return 1
	}
	return 0
}

//export gio_onFinishLaunching
func gio_onFinishLaunching() {
	startupLaunched.mark() // Clack patch (CLACK_PATCHES.md §56)
	close(launched)
}

//export gio_onOpenURI
func gio_onOpenURI(uri C.CFTypeRef) {
	evt, err := newURLEvent(nsstringToString(uri))
	if err != nil {
		return
	}

	processGlobalEvent(evt)
}

// Windows asked for before NSApplication finished launching open in its
// applicationDidFinishLaunching (Clack patch, CLACK_PATCHES.md §56), the
// moment the launch is done and the app active, instead of after the main
// thread's queue gets to them (AppKit serves it only once its post-launch
// work is done: 30-50 ms on CI).
var (
	launchMu      sync.Mutex
	launchWindows []func()
	launchOpened  bool // applicationDidFinishLaunching ran
)

// openAtLaunch queues f for applicationDidFinishLaunching; false once that
// ran (then f is the caller's to run).
func openAtLaunch(f func()) bool {
	launchMu.Lock()
	defer launchMu.Unlock()
	if launchOpened {
		return false
	}
	launchWindows = append(launchWindows, f)
	return true
}

// gio_onLaunchActivated runs at the end of the app delegate's
// applicationDidFinishLaunching (after the activation): the windows
// waiting for the launch. Main thread.
//
//export gio_onLaunchActivated
func gio_onLaunchActivated() {
	startupActivated.mark()
	launchMu.Lock()
	fs := launchWindows
	launchWindows, launchOpened = nil, true
	launchMu.Unlock()
	for _, f := range fs {
		f()
	}
	retireLaunchScreens() // the launch is over: later displays read afresh (clack_bounds_macos.go)
}

func newWindow(win *callbacks, options []Option) {
	res := make(chan struct{})
	open := func() {
		startupWindowCreate.mark() // Clack patch (CLACK_PATCHES.md §56)
		setCaretBlinkFromOS()      // Clack patch (CLACK_PATCHES.md §47)
		w := &window{
			redraw: make(chan struct{}, 1),
			w:      win,
		}
		w.loop = newEventLoop(w.w, w.wakeup)
		win.SetDriver(w)
		res <- struct{}{}
		var cnf Config
		cnf.apply(unit.Metric{}, options)
		if err := w.init(cnf.CustomRenderer); err != nil {
			w.ProcessEvent(DestroyEvent{Err: err})
			return
		}
		startupWindowView.mark() // Clack patch (CLACK_PATCHES.md §56)
		panel := C.int(0)
		if cnf.panel {
			panel = 1
		}
		// Clack patch (CLACK_PATCHES.md §24): a hidden title bar from the
		// start, so the content is the size asked for.
		hiddenTitlebar := boolInt(cnf.Decorated && cnf.hiddenTitleBar)
		window := C.gio_createWindow(w.view, C.CGFloat(cnf.Size.X), C.CGFloat(cnf.Size.Y), panel, hiddenTitlebar)
		startupWindowNS.mark() // Clack patch (CLACK_PATCHES.md §56)
		// Release our reference now that the NSWindow has it.
		C.CFRelease(w.view)
		w.Configure(options)
		if !cnf.boundsSet { // Clack patch (CLACK_PATCHES.md §25): Bounds placed it
			if nextTopLeft.x == 0 && nextTopLeft.y == 0 {
				// cascadeTopLeftFromPoint treats (0, 0) as a no-op,
				// and just returns the offset we need for the first window.
				nextTopLeft = C.cascadeTopLeftFromPoint(window, nextTopLeft)
			}
			nextTopLeft = C.cascadeTopLeftFromPoint(window, nextTopLeft)
		}
		C.makeFirstResponder(window, w.view)
		// makeKeyAndOrderFront assumes ownership of our window reference.
		if cnf.panel {
			// Clack patch (CLACK_PATCHES.md §8): a panel shows without
			// becoming key (Electron's showInactive).
			C.orderFrontRegardless(window)
		} else {
			C.makeKeyAndOrderFront(window)
		}
		startupWindowShown.mark() // Clack patch (CLACK_PATCHES.md §56)
	}
	if !openAtLaunch(open) { // Clack patch (CLACK_PATCHES.md §56)
		<-launched
		runOnMain(open)
	}
	<-res
}

func (w *window) init(customRenderer bool) error {
	presentWithTrans := 1
	if customRenderer {
		presentWithTrans = 0
	}
	view := C.gio_createView(C.int(presentWithTrans))
	if view == 0 {
		return errors.New("newOSWindow: failed to create view")
	}
	scale := float32(C.getViewBackingScale(view))
	w.scale = scale
	dl, err := newDisplayLink(func() {
		select {
		case w.redraw <- struct{}{}:
		default:
			return
		}
		w.runOnMain(func() {
			// Clack patch (CLACK_PATCHES.md §30): a tick that came while
			// a frame was being drawn runs here after it, and that frame
			// may have stopped the animation (nothing due now: the
			// display link only stops 500 ms later). Drawing again then
			// would be a frame nobody asked for, after every frame slower
			// than a vsync: let the tick go.
			if !w.anim {
				select {
				case <-w.redraw:
				default:
				}
				return
			}
			C.setNeedsDisplay(w.view)
		})
	})
	w.displayLink = dl
	if err != nil {
		C.CFRelease(view)
		return err
	}
	C.gio_viewSetHandle(view, C.uintptr_t(cgo.NewHandle(w)))
	w.view = view
	return nil
}

func osMain() {
	if !isMainThread() {
		panic("app.Main must run on the main goroutine")
	}
	C.gio_main()
}

func convertCommandKey(k rune) (key.Name, bool) {
	var n key.Name
	switch k {
	case '\x1b': // ASCII escape.
		n = key.NameEscape
	case C.NSLeftArrowFunctionKey:
		n = key.NameLeftArrow
	case C.NSRightArrowFunctionKey:
		n = key.NameRightArrow
	case C.NSUpArrowFunctionKey:
		n = key.NameUpArrow
	case C.NSDownArrowFunctionKey:
		n = key.NameDownArrow
	case '\r':
		n = key.NameReturn
	case '\x03':
		n = key.NameEnter
	case C.NSHomeFunctionKey:
		n = key.NameHome
	case C.NSEndFunctionKey:
		n = key.NameEnd
	case '\x7f', '\b':
		n = key.NameDeleteBackward
	case C.NSDeleteFunctionKey:
		n = key.NameDeleteForward
	case '\t', 0x19:
		n = key.NameTab
	case C.NSPageUpFunctionKey:
		n = key.NamePageUp
	case C.NSPageDownFunctionKey:
		n = key.NamePageDown
	default:
		return "", false
	}
	return n, true
}

func convertKey(k rune) (key.Name, bool) {
	if n, ok := convertCommandKey(k); ok {
		return n, true
	}
	var n key.Name
	switch k {
	case C.NSF1FunctionKey:
		n = key.NameF1
	case C.NSF2FunctionKey:
		n = key.NameF2
	case C.NSF3FunctionKey:
		n = key.NameF3
	case C.NSF4FunctionKey:
		n = key.NameF4
	case C.NSF5FunctionKey:
		n = key.NameF5
	case C.NSF6FunctionKey:
		n = key.NameF6
	case C.NSF7FunctionKey:
		n = key.NameF7
	case C.NSF8FunctionKey:
		n = key.NameF8
	case C.NSF9FunctionKey:
		n = key.NameF9
	case C.NSF10FunctionKey:
		n = key.NameF10
	case C.NSF11FunctionKey:
		n = key.NameF11
	case C.NSF12FunctionKey:
		n = key.NameF12
	case 0x20:
		n = key.NameSpace
	default:
		k = unicode.ToUpper(k)
		if !unicode.IsPrint(k) {
			return "", false
		}
		n = key.Name(k)
	}
	return n, true
}

func convertMods(mods C.NSUInteger) key.Modifiers {
	var kmods key.Modifiers
	if mods&C.NSAlternateKeyMask != 0 {
		kmods |= key.ModAlt
	}
	if mods&C.NSControlKeyMask != 0 {
		kmods |= key.ModCtrl
	}
	if mods&C.NSCommandKeyMask != 0 {
		kmods |= key.ModCommand
	}
	if mods&C.NSShiftKeyMask != 0 {
		kmods |= key.ModShift
	}
	return kmods
}

func (AppKitViewEvent) implementsViewEvent() {}
func (AppKitViewEvent) ImplementsEvent()     {}
func (a AppKitViewEvent) Valid() bool {
	return a != (AppKitViewEvent{})
}
