package popups

import (
	"hash/fnv"
	"image"
	"image/color"
	"strconv"
	"strings"
	"unicode"

	"gioui.org/layout"

	"github.com/some-du6e/clack/internal/ui/theme"
)

// WorkspaceEntry describes one saved workspace in the Slack IA4 workspace
// switcher popover and team-menu submenu.
type WorkspaceEntry struct {
	ID, Name, Domain, Icon string
	Current                bool
	Mentions               int
	HasUnread              bool
	Shortcut               string
	Disabled               bool
	Do                     func()
}

// wsFallbackColors are Slack-toned workspace tile colors used when a workspace
// has no icon image loaded yet.
var wsFallbackColors = []color.NRGBA{
	rgb(0x611f69), // aubergine
	rgb(0x1264a3), // slack blue
	rgb(0x007a5a), // slack green
	rgb(0x83388a), // plum
	rgb(0x2e6f95), // ocean
	rgb(0xb84a27), // terracotta
}

// NewWorkspaceSwitcher opens Slack's IA4 workspace switcher popover beside the
// top-left rail workspace icon.
func NewWorkspaceSwitcher(h Host, anchor image.Rectangle, entries []WorkspaceEntry, add func()) *Menu {
	items := WorkspaceSwitcherItems(h, entries, add)
	return NewMenuOpts(h, items, MenuOpts{
		Anchor:      anchor,
		Popover:     "right-top",
		OffsetX:     8,
		OffsetY:     -6,
		AllowanceX:  8,
		AllowanceY:  8,
		TryOpposite: true,
		Width:       308,
	})
}

// WorkspaceSwitcherItems builds Slack's rich workspace switcher rows (36dp icon
// tile, display name, domain subtitle, unread badge/dot, shortcut hint) plus
// the "Add a workspace" action row when add is non-nil.
func WorkspaceSwitcherItems(h Host, entries []WorkspaceEntry, add func()) []MenuItem {
	items := make([]MenuItem, 0, len(entries)+2)
	for _, e := range entries {
		entry := e
		right := ""
		if !entry.Current {
			switch {
			case entry.Mentions > 99:
				right = "99+"
			case entry.Mentions > 0:
				right = strconv.Itoa(entry.Mentions)
			case entry.HasUnread:
				right = "•"
			}
		}
		items = append(items, MenuItem{
			Key:        "workspace-" + entry.ID,
			Label:      entry.Name,
			Subtitle:   entry.Domain,
			Hint:       entry.Shortcut,
			Right:      right,
			BadgeCount: entry.Mentions,
			Checked:    entry.Current,
			Disabled:   entry.Disabled,
			Do:         entry.Do,
			Widget: func(gtx layout.Context, hl bool) layout.Dimensions {
				return layoutWorkspaceRow(gtx, h, entry, hl)
			},
		})
	}
	if add != nil {
		if len(items) > 0 {
			items = append(items, Sep())
		}
		items = append(items, MenuItem{
			Key:   "add-workspace",
			Label: "Add a workspace",
			Icon:  "plus",
			Do:    add,
			Widget: func(gtx layout.Context, hl bool) layout.Dimensions {
				return layoutAddWorkspaceRow(gtx, h, hl)
			},
		})
	}
	return items
}

func layoutWorkspaceRow(gtx layout.Context, h Host, e WorkspaceEntry, hl bool) layout.Dimensions {
	th := h.Theme()
	cl := colorsOf(th)
	sz := image.Pt(gtx.Constraints.Max.X, dp(gtx, 56))
	rowBg := cl.Bg
	fg, fg2, hintCol := cl.Fg, cl.Fg2, cl.Muted
	if hl {
		rowBg = cl.Highlight
		fill(gtx, image.Rectangle{Max: sz}, rowBg)
		fg, fg2, hintCol = cl.HighText, cl.HighText, cl.HighText
	} else if e.Disabled {
		fg, fg2, hintCol = cl.DisText, cl.Muted, cl.Muted
	}

	// Left 36x36 rounded workspace icon; active workspace gets Slack's outer ring.
	iconX := dp(gtx, 16)
	iconSz := dp(gtx, 36)
	iconY := (sz.Y - iconSz) / 2
	if e.Current {
		ringOut := image.Rect(iconX-dp(gtx, 3), iconY-dp(gtx, 3), iconX+iconSz+dp(gtx, 3), iconY+iconSz+dp(gtx, 3))
		ringCol := cl.Fg
		if hl {
			ringCol = cl.HighText
		}
		stroke(gtx, ringOut, dp(gtx, 10), maxInt(dp(gtx, 2), 2), ringCol)
	}
	at(gtx, image.Pt(iconX, iconY), func(gtx layout.Context) layout.Dimensions {
		return workspaceTile(gtx, h, e.ID, e.Name, e.Icon, 36)
	})

	// Right cluster: shortcut hint, plus mention pill / unread dot / active check.
	rightX := sz.X - dp(gtx, 16)
	if e.Shortcut != "" {
		sw := textW(gtx, th, 12, theme.Regular, e.Shortcut)
		rightX -= sw
		at(gtx, image.Pt(rightX, 0), func(gtx layout.Context) layout.Dimensions {
			return vcenter(gtx, sz.Y, func(gtx layout.Context) layout.Dimensions {
				return text(gtx, th, 12, theme.Regular, hintCol, e.Shortcut)
			})
		})
		rightX -= dp(gtx, 8)
	}
	switch {
	case !e.Current && e.Mentions > 0:
		txt := strconv.Itoa(e.Mentions)
		if e.Mentions > 99 {
			txt = "99+"
		}
		bh := dp(gtx, 18)
		pad := dp(gtx, 6)
		tw := textW(gtx, th, 11, theme.Bold, txt)
		bw := maxInt(bh, tw+2*pad)
		rightX -= bw
		bg, bfg := cl.Badge, cl.BadgeText
		if hl {
			bg, bfg = cl.HighText, cl.Highlight
		}
		by := (sz.Y - bh) / 2
		rrect(gtx, image.Rect(rightX, by, rightX+bw, by+bh), bh/2, bg)
		at(gtx, image.Pt(rightX+(bw-tw)/2, by), func(gtx layout.Context) layout.Dimensions {
			return vcenter(gtx, bh, func(gtx layout.Context) layout.Dimensions {
				return text(gtx, th, 11, theme.Bold, bfg, txt)
			})
		})
		rightX -= dp(gtx, 8)
	case !e.Current && e.HasUnread:
		d := dp(gtx, 8)
		rightX -= d
		dotCol := cl.Fg
		if hl {
			dotCol = cl.HighText
		}
		dy := (sz.Y - d) / 2
		rrect(gtx, image.Rect(rightX, dy, rightX+d, dy+d), d/2, dotCol)
		rightX -= dp(gtx, 8)
	case e.Current:
		cs := dp(gtx, 15)
		rightX -= cs
		checkCol := cl.Link
		if hl {
			checkCol = cl.HighText
		}
		at(gtx, image.Pt(rightX, (sz.Y-cs)/2), func(gtx layout.Context) layout.Dimensions {
			return icon(gtx, "check", 15, checkCol)
		})
		rightX -= dp(gtx, 8)
	}

	// Middle text block: bold workspace display name + muted domain subtitle.
	textX := iconX + iconSz + dp(gtx, 12)
	textWMax := maxInt(1, rightX-textX)
	name := e.Name
	if name == "" {
		name = e.Domain
	}
	if e.Domain != "" {
		at(gtx, image.Pt(textX, dp(gtx, 8)), func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints = layout.Constraints{Max: image.Pt(textWMax, dp(gtx, 22))}
			return text(gtx, th, 15, theme.Bold, fg, name)
		})
		at(gtx, image.Pt(textX, dp(gtx, 29)), func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints = layout.Constraints{Max: image.Pt(textWMax, dp(gtx, 19))}
			return text(gtx, th, 13, theme.Regular, fg2, e.Domain)
		})
	} else {
		at(gtx, image.Pt(textX, 0), func(gtx layout.Context) layout.Dimensions {
			return vcenter(gtx, sz.Y, func(gtx layout.Context) layout.Dimensions {
				gtx.Constraints = layout.Constraints{Max: image.Pt(textWMax, dp(gtx, 22))}
				return text(gtx, th, 15, theme.Bold, fg, name)
			})
		})
	}
	return layout.Dimensions{Size: sz}
}

func layoutAddWorkspaceRow(gtx layout.Context, h Host, hl bool) layout.Dimensions {
	th := h.Theme()
	cl := colorsOf(th)
	sz := image.Pt(gtx.Constraints.Max.X, dp(gtx, 48))
	fg := cl.Fg
	tileBg := cl.Selected
	plusCol := cl.Fg
	if hl {
		fill(gtx, image.Rectangle{Max: sz}, cl.Highlight)
		fg = cl.HighText
		tileBg = theme.WithAlpha(cl.HighText, 0x33)
		plusCol = cl.HighText
	}
	iconX := dp(gtx, 16)
	iconSz := dp(gtx, 36)
	iconY := (sz.Y - iconSz) / 2
	rrect(gtx, image.Rect(iconX, iconY, iconX+iconSz, iconY+iconSz), dp(gtx, 8), tileBg)
	ps := dp(gtx, 18)
	at(gtx, image.Pt(iconX+(iconSz-ps)/2, iconY+(iconSz-ps)/2), func(gtx layout.Context) layout.Dimensions {
		return icon(gtx, "plus", 18, plusCol)
	})
	textX := iconX + iconSz + dp(gtx, 12)
	textWMax := maxInt(1, sz.X-textX-dp(gtx, 16))
	at(gtx, image.Pt(textX, 0), func(gtx layout.Context) layout.Dimensions {
		return vcenter(gtx, sz.Y, func(gtx layout.Context) layout.Dimensions {
			gtx.Constraints = layout.Constraints{Max: image.Pt(textWMax, dp(gtx, 22))}
			return text(gtx, th, 15, theme.Bold, fg, "Add a workspace")
		})
	})
	return layout.Dimensions{Size: sz}
}

// workspaceTile draws a rounded-square workspace icon image, falling back to a
// colored tile with bold initials while loading or when no icon URL is known.
func workspaceTile(gtx layout.Context, h Host, id, name, url string, size float32) layout.Dimensions {
	px := dp(gtx, size)
	sz := image.Pt(px, px)
	rad := dp(gtx, size*2/9)
	if url != "" && h.Images() != nil {
		if img, ok := h.Images().Get(url, px*2); ok {
			return theme.Image(gtx, img, sz, rad)
		}
	}
	bg := wsFallbackColor(id, name)
	rrect(gtx, image.Rectangle{Max: sz}, rad, bg)
	ini := workspaceInitials(name)
	if ini != "" {
		th := h.Theme()
		fs := size * 0.44
		tw := textW(gtx, th, fs, theme.Bold, ini)
		at(gtx, image.Pt((px-tw)/2, 0), func(gtx layout.Context) layout.Dimensions {
			return vcenter(gtx, px, func(gtx layout.Context) layout.Dimensions {
				return text(gtx, th, fs, theme.Bold, rgb(0xffffff), ini)
			})
		})
	}
	return layout.Dimensions{Size: sz}
}

func wsFallbackColor(id, name string) color.NRGBA {
	key := id
	if key == "" {
		key = name
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return wsFallbackColors[int(h.Sum32())%len(wsFallbackColors)]
}

func workspaceInitials(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r == ' ' || r == '-' || r == '|' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	var out []rune
	for _, w := range strings.FieldsFunc(b.String(), func(r rune) bool { return r == ' ' || r == '|' || r == '-' || r == '_' }) {
		if len(out) == 2 {
			break
		}
		out = append(out, []rune(w)[0])
	}
	if len(out) == 0 {
		rs := []rune(strings.TrimSpace(name))
		if len(rs) > 2 {
			rs = rs[:2]
		}
		return strings.ToUpper(string(rs))
	}
	return strings.ToUpper(string(out))
}
