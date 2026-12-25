package app

import (
	"image/color"
	"slices"
	"sync"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/layout"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/icons"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"gosuda.org/webjjonku/gui/internal/catalog"
)

// The look is a night sky. The Hub is a star, and folders and apps go around it. It is the
// same on a light and on a dark desktop, as the picture of a sky is.

const (
	twoColumns = 600 // the narrowest section with its name beside its content
	pageWidth  = 960
	sideWidth  = 240
	nameWidth  = 172
	unit       = 11  // a row of the page list is four of them high
	lowUnit    = 8   // the same in a low window
	lowWindow  = 600 // the smallest height that shows the whole list with its usual rows
	reach      = 10  // how far the frame of a found entry goes over its edges
	itemPad    = 10  // the space beside the text of a row that is a link
	foldPad    = 14  // and of a closed section
)

var (
	ground  = rgb(0x070A10)
	side    = rgb(0x090D14)
	raised  = rgb(0x0D1420)
	glow    = rgb(0x0E1828)
	ink     = rgb(0xE9F0F8)
	soft    = rgb(0xA9B6C8)
	quiet   = rgb(0x93A1B5)
	faint   = rgb(0x8391A6)
	ice     = rgb(0xD6EBFF)
	onIce   = rgb(0x07121F)
	ion     = rgb(0x7CC4FF)
	sky     = rgb(0xA8D8FF)
	amber   = rgb(0xFFC27A)
	onAmber = rgb(0x1B1002)
	line    = rgb(0xA6C4E8) // always with an opacity
)

func rgb(v uint32) color.NRGBA {
	return color.NRGBA{R: uint8(v >> 16), G: uint8(v >> 8), B: uint8(v), A: 255}
}

func thin(c color.NRGBA, opacity float64) color.NRGBA {
	c.A = uint8(opacity*255 + .5)
	return c
}

// night is the theme of every page and dialog.
var night = sync.OnceValue(func() *theme.Theme {
	t := theme.Dark().Derive(func(t *theme.Tokens) {
		t.Bg, t.Fg = ground, ink
		t.Card, t.CardFg, t.Popover, t.PopoverFg = raised, ink, raised, ink
		t.Primary, t.PrimaryFg, t.PrimaryHover = ice, onIce, rgb(0xF2F9FF)
		t.Secondary, t.SecondaryFg = thin(line, .08), ink
		t.Muted, t.MutedFg = thin(line, .08), soft
		t.Accent, t.AccentFg = thin(ion, .12), ink
		t.Destructive, t.DestructiveFg = amber, onAmber
		t.Border, t.InputBorder, t.Input = thin(line, .13), thin(line, .30), thin(line, .05)
		t.Ring, t.Selection, t.Scrim = ion, thin(ion, .32), color.NRGBA{R: 3, G: 5, B: 9, A: 178}
		t.Sidebar, t.SidebarFg, t.SidebarBorder, t.SidebarRing = side, soft, thin(line, .10), ion
		t.SidebarAccent, t.SidebarAccentFg = thin(ion, .10), ink

		t.Text = ggui.TextStyle{Size: 14, LineHeight: 1.55}
		t.Title = ggui.TextStyle{Size: 34, LineHeight: 1.2, Weight: ggui.WeightLight, Tracking: -.02}
		t.Heading = ggui.TextStyle{Size: 19, LineHeight: 1.4, Weight: ggui.WeightRegular, Tracking: -.01}
		t.Label = ggui.TextStyle{Weight: ggui.WeightMedium}
		t.Caption = ggui.TextStyle{Size: 13, LineHeight: 1.5, Color: quiet}
		t.Mono.Size, t.Mono.LineHeight = 13, 1.5

		t.Radius, t.RadiusSm, t.RadiusLg, t.RadiusXl = layout.Px(10), layout.Px(8), layout.Px(18), layout.Px(14)
		t.ControlSize, t.IconSize = layout.Px(18), layout.Px(16)
		t.ButtonPad, t.FieldPad = ggui.Insets(12, 20), ggui.Insets(11, 14)

		t.PanelShadow = ggui.ShadowStyle{Offset: ggui.Pt(0, 12), Blur: 32, Color: color.NRGBA{A: 150}}
		t.OverlayShadow = ggui.ShadowStyle{Offset: ggui.Pt(0, 18), Blur: 48, Color: color.NRGBA{A: 170}}
		t.CardShadow, t.PanelContact, t.OverlayContact = ggui.ShadowStyle{}, ggui.ShadowStyle{}, ggui.ShadowStyle{}
	})
	t = ui.ButtonOutline.Patch(t, func(_ *theme.Theme, s *ui.ButtonStyle) {
		s.Fill, s.Hover, s.Border = thin(line, .05), thin(ion, .14), thin(line, .30)
	})
	t = ui.ButtonDestructive.Patch(t, func(_ *theme.Theme, s *ui.ButtonStyle) {
		s.Fill, s.Hover, s.Label = amber, rgb(0xFFD5A3), onAmber
	})
	t = ui.ButtonLink.Patch(t, func(_ *theme.Theme, s *ui.ButtonStyle) { s.Label, s.HoverLabel = sky, ice })
	return ui.ButtonSmall.Patch(t, func(_ *theme.Theme, s *ui.ButtonSize) {
		s.Pad, s.Height, s.TextSize, s.LineHeight = ggui.Insets(7, 14), 36, 13, 1.5
	})
})

// switchLook gives a switch a lit knob in a track with a rim.
func switchLook(child ggui.Widget) ggui.Widget {
	return theme.Override(func(t *theme.Tokens) {
		t.Primary, t.PrimaryFg = rgb(0x2C5B84), ice
	}, child)
}

// state is what a mark says. Its shape differs too, and a text always stands beside it.
type state int

const (
	off state = iota
	on
	trouble
)

func (s state) color() color.Color { return [...]color.Color{soft, sky, amber}[s] }

// dot is the mark of a state.
func dot(s state) ggui.Widget {
	return drawing(ggui.Sz(14, 14), func(c *ggui.Canvas, r ggui.Rect) {
		at := r.Center()
		switch s {
		case on:
			c.FillCircle(at, 3, ice)
			c.StrokeCircle(at, 6, 1, ion)
		case trouble:
			p := &ggui.Path{}
			p.MoveTo(at.X, at.Y-5.5)
			p.LineTo(at.X+6, at.Y+5)
			p.LineTo(at.X-6, at.Y+5)
			p.Close()
			c.FillPath(p, amber)
		default:
			c.StrokeCircle(at, 4.5, 1.2, quiet)
		}
	})
}

// byHeight shows one of two arrangements. It is what widget.Responsive is for the width.
func byHeight(limit float64, high, low ggui.Widget) ggui.Widget {
	shown := high
	return ggui.FromFuncs(func(c ggui.Constraints, env ggui.Env) ggui.Size {
		if shown = high; c.MaxH < limit {
			shown = low
		}
		return ggui.MeasureWidget(shown, c, env)
	}, func(c *ggui.Canvas, r ggui.Rect) { c.Paint(shown, r) })
}

// drawing is a picture of a fixed size. It has no meaning of its own for a screen reader.
func drawing(size ggui.Size, paint func(*ggui.Canvas, ggui.Rect)) ggui.Widget {
	return ggui.Leaf(func(l *ggui.Layout, c ggui.Constraints) ggui.Size {
		l.Present()
		return c.Constrain(size)
	}, func(p *ggui.Paint) { paint(p.Canvas(), p.Rect()) })
}

// icon reads a line icon, 24 units wide.
func icon(path string) *icons.SVG {
	svg, err := icons.Parse([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" ` +
		`stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="` + path + `"/></svg>`))
	if err != nil {
		panic(err)
	}
	return svg
}

var pageIcons = sync.OnceValue(func() map[catalog.Page]*icons.SVG {
	return map[catalog.Page]*icons.SVG{
		catalog.Home:        icon("M3 10.5 12 3l9 7.5V20a1 1 0 0 1-1 1h-5v-6H9v6H4a1 1 0 0 1-1-1z"),
		catalog.Folders:     icon("M3 6a1 1 0 0 1 1-1h5l2 3h9a1 1 0 0 1 1 1v9a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1z"),
		catalog.Connect:     icon("M9 7H7a5 5 0 0 0 0 10h2M15 7h2a5 5 0 0 1 0 10h-2M8 12h8"),
		catalog.Permissions: icon("M12 3 5 6v5c0 4.6 3 8.4 7 10 4-1.6 7-5.4 7-10V6zM9 12l2 2 4-4"),
		catalog.Remote:      icon("M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18M3 12h18M12 3c3 2.6 4 5.6 4 9s-1 6.4-4 9c-3-2.6-4-5.6-4-9s1-6.4 4-9"),
		catalog.Behavior:    icon("M4 7h9M17 7h3M4 17h3M11 17h9M15 5v4M9 15v4"),
		catalog.Health:      icon("M3 12h4l3-7 4 14 3-7h4"),
	}
})

var searchIcon = sync.OnceValue(func() *icons.SVG { return icon("M10.5 4.5a6 6 0 1 0 0 12 6 6 0 0 0 0-12M15 15l4.5 4.5") })

// pageItem is a row of the page list. The chosen one is lit.
func (a *app) pageItem(p catalog.Page, name string, listed ggui.Readable[string]) ui.SidebarEntry {
	chosen := func(pc *ggui.Paint) bool { return pc.Get(listed) == string(p) }
	leaf := func(size float64, paint func(*ggui.Paint)) ggui.Widget {
		return ggui.Leaf(func(l *ggui.Layout, c ggui.Constraints) ggui.Size {
			l.Present()
			return c.Constrain(ggui.Sz(size, size))
		}, paint)
	}
	return ui.SidebarItem(string(p), name).
		Leading(leaf(18, func(pc *ggui.Paint) {
			ink := quiet
			if chosen(pc) {
				ink = ion
			}
			pageIcons()[p].Draw(pc.Canvas(), pc.Rect(), ink, 0)
		})).
		Action(leaf(18, func(pc *ggui.Paint) {
			if chosen(pc) {
				shine(pc.Canvas(), pc.Rect().Center(), 9, .55)
				pc.Canvas().FillCircle(pc.Rect().Center(), 2.5, ice)
			}
		}))
}

// shine is the light around something that is lit.
func shine(c *ggui.Canvas, at ggui.Point, radius, strength float64) {
	c.FillGradientRect(ggui.Rct(ggui.Pt(at.X-radius, at.Y-radius), ggui.Sz(2*radius, 2*radius)), ggui.RadialGradient(
		ggui.GradientStop{Offset: 0, Color: thin(ion, strength)}, ggui.GradientStop{Offset: .4, Color: thin(ion, strength*.3)},
		ggui.GradientStop{Offset: 1, Color: thin(ion, 0)}))
}

// wordmark is the name of the program with its sign.
func wordmark() ggui.Widget {
	sign := drawing(ggui.Sz(28, 28), func(c *ggui.Canvas, r ggui.Rect) {
		at := r.Center()
		c.StrokePath(orbit{at, 12.4, 5.2, -24}.arc(0, 360), 1, ion)
		c.FillCircle(at, 3.6, ice)
		c.FillCircle(at.Add(ggui.Pt(10.6, -6)), 1.7, ion)
	})
	return widget.Row(sign, widget.Text("WebJjonku").Size(16).Weight(ggui.WeightMedium).Tracking(.02)).
		Gap(11).Align(widget.AlignCenter)
}

// margins keeps the content away from the edges of the window.
func margins(child ggui.Widget, top, bottom float64) ggui.Widget {
	box := func(side float64) ggui.Widget {
		return widget.Box(child).Pad(top, side, bottom, side).MaxWidth(pageWidth + 2*side)
	}
	return widget.Responsive(twoColumns, box(44), box(20))
}

// header is the band above a page: its name, what it is for, and a part of the orbits.
func (a *app) header(page catalog.Page, title, about string) ggui.Widget {
	return widget.Stack(margins(widget.Column(ui.Title(title), widget.Text(about).Size(15).Color(soft)).Gap(8), 40, 34)).
		Under(a.band(page))
}

// section is a named part of a page. In a wide window the name stands beside the content.
func section(title string, content ggui.Widget, below ...ggui.Widget) ggui.Widget {
	name := widget.Column(append([]ggui.Widget{ui.Heading(title)}, below...)...).Gap(6)
	return widget.Responsive(twoColumns,
		widget.Row(widget.Box(name).Width(nameWidth), widget.Expanded(content)).Gap(36).Align(widget.AlignStart),
		widget.Column(name, content).Gap(18).Stretch())
}

// sections puts a line between the parts of a page.
func sections(parts ...ggui.Widget) ggui.Widget { return ruled(34, parts...) }

// rows puts a line between things of one kind.
func rows(items ...ggui.Widget) ggui.Widget { return ruled(18, items...) }

func ruled(gap float64, items ...ggui.Widget) ggui.Widget {
	var out []ggui.Widget
	for i, item := range items {
		if i > 0 {
			out = append(out, ui.Divider())
		}
		out = append(out, item)
	}
	return widget.Column(out...).Gap(gap).Stretch()
}

// bleed lets a row go over the edges of its column, so that its text stands in line with the
// texts above it although the light under the pointer is wider.
func bleed(row ggui.Widget, by float64) ggui.Widget {
	return ggui.FromFuncs(func(c ggui.Constraints, env ggui.Env) ggui.Size {
		c.MinW, c.MaxW = c.MinW+2*by, c.MaxW+2*by
		size := ggui.MeasureWidget(row, c, env)
		return ggui.Sz(size.W-2*by, size.H)
	}, func(c *ggui.Canvas, r ggui.Rect) {
		c.Paint(row, ggui.Rct(ggui.Pt(r.Origin.X-by, r.Origin.Y), ggui.Sz(r.Size.W+2*by, r.Size.H)))
	})
}

// mark draws a frame around the entry that a search opened.
func (a *app) mark(child ggui.Widget, ids ...string) ggui.Widget {
	return widget.Stack(child).Over(ggui.Leaf(
		func(l *ggui.Layout, c ggui.Constraints) ggui.Size { l.Present(); return c.Max() },
		func(p *ggui.Paint) {
			if r := p.Rect(); slices.Contains(ids, p.Get(a.marked)) {
				p.Canvas().StrokeRoundRect(ggui.Rct(ggui.Pt(r.Origin.X-reach, r.Origin.Y-reach),
					ggui.Sz(r.Size.W+2*reach, r.Size.H+2*reach)), 12, 2, ion)
			}
		}))
}

// goLink is a button that leads to another place in the panel.
func goLink(label string, tap ggui.Action) *ui.ButtonWidget {
	return ui.Button(label, tap).Link().Pad(11, 0)
}

// warning is a message about something that a person has to repair.
func warning(title, text string, action ggui.Widget) ggui.Widget {
	alert := ui.Alert(title, text).Destructive()
	if action != nil {
		alert = alert.Action(action)
	}
	return message(amber, alert)
}

func message(tint color.NRGBA, alert ggui.Widget) ggui.Widget {
	return theme.Override(func(t *theme.Tokens) {
		t.Card, t.Border, t.Space = thin(tint, .08), thin(tint, .30), layout.Px(12)
	}, alert)
}
