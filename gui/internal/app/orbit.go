package app

import (
	"image/color"
	"math"
	"strconv"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"gosuda.org/webjjonku/gui/internal/catalog"
	api "gosuda.org/webjjonku/internal/controlapi"
)

// orbit is a tilted ellipse. Its angles are in degrees: 0 is at the right end, and the near
// half, which is below the star, goes from 0 to 180.
type orbit struct {
	center ggui.Point
	rx, ry float64
	tilt   float64
}

func (o orbit) at(angle float64) ggui.Point {
	sin, cos := math.Sincos(angle * math.Pi / 180)
	tiltSin, tiltCos := math.Sincos(o.tilt * math.Pi / 180)
	x, y := o.rx*cos, o.ry*sin
	return o.center.Add(ggui.Pt(x*tiltCos-y*tiltSin, x*tiltSin+y*tiltCos))
}

func (o orbit) arc(from, to float64) *ggui.Path {
	p := &ggui.Path{}
	start := o.at(from)
	p.MoveTo(start.X, start.Y)
	o.draw(p, from, to)
	return p
}

// draw adds an arc to a path in straight pieces of 5 degrees. The eye does not see them, and
// more pieces need much more memory.
func (o orbit) draw(p *ggui.Path, from, to float64) {
	pieces := math.Ceil(math.Abs(to-from) / 5)
	for i := 0.0; i <= pieces; i++ {
		at := o.at(from + (to-from)*i/max(pieces, 1))
		p.LineTo(at.X, at.Y)
	}
}

// light fills an arc from the left to the right with a gradient. ggui strokes a path only
// with one color, so this is the outline of the line.
func (o orbit) light(c *ggui.Canvas, from, to, width float64, stops ...ggui.GradientStop) {
	outer, inner := o, o
	outer.rx, outer.ry = o.rx+width/2, o.ry+width/2
	inner.rx, inner.ry = o.rx-width/2, o.ry-width/2
	p := outer.arc(from, to)
	inner.draw(p, to, from)
	p.Close()
	reach := o.rx + width
	c.FillGradientPath(p, ggui.Rct(ggui.Pt(o.center.X-reach, o.center.Y-reach), ggui.Sz(2*reach, 2*reach)),
		ggui.LinearGradient(0, stops...))
}

func stop(offset float64, c color.NRGBA, opacity float64) ggui.GradientStop {
	return ggui.GradientStop{Offset: offset, Color: thin(c, opacity)}
}

// scene is what the picture on the page Home shows.
type scene struct {
	running bool
	folders [3]body
	outside string // the way in from the internet
	online  bool   // apps can use it
}

// body is a folder on its orbit.
type body struct {
	name string
	open bool
}

func sceneOf(v view) scene {
	s := scene{running: v.Phase == api.PhaseRunning, outside: "Internet: not connected"}
	switch {
	case s.running && v.Tunnel.Connected:
		s.outside, s.online = "Internet", true
	case s.running && ownAddress(v) && !closedAddress(v): // nothing checks where it leads
		s.outside = "Your own web address"
	}
	for i, f := range v.Folders {
		open := s.running && f.MountID != ""
		if last := len(s.folders) - 1; i <= last {
			s.folders[i] = body{f.Alias, open}
		} else { // the last place is for all other folders, and shines if all of them are open
			s.folders[last] = body{"+" + strconv.Itoa(i+1-last), s.folders[last].open && open}
		}
	}
	return s
}

const (
	pictureWidth, pictureHeight = 500, 380 // the units of the picture
	sweepTime                   = 1100 * time.Millisecond
)

var sweepSlot, starSlot, planetSlot = ggui.NewSlot[*ggui.Motion]("sweep"), ggui.NewSlot[*ggui.Motion]("star"),
	ggui.NewSlot[*ggui.Motion]("planet")

var stars = [][3]float64{ // x, y, opacity
	{38, 62, .5}, {112, 28, .35}, {188, 58, .4}, {286, 24, .45}, {474, 196, .45}, {446, 318, .4}, {338, 346, .5},
	{168, 352, .35}, {24, 188, .4}, {470, 42, .4},
}

// picture shows the Hub as a star with the folders and the apps around it. The page says
// all of it in words too, so a screen reader does not find the picture.
func (a *app) picture() ggui.Widget {
	now := from(a, sceneOf)
	local := a.t("Apps on this computer")
	return ggui.Leaf(func(l *ggui.Layout, c ggui.Constraints) ggui.Size {
		l.Present()
		w := min(c.MaxW, 540)
		return c.Constrain(ggui.Sz(w, w*pictureHeight/pictureWidth))
	}, func(p *ggui.Paint) {
		s, c, r := p.Get(now), p.Canvas(), p.Rect()
		k := r.Size.W / pictureWidth
		place := func(x, y float64) ggui.Point { return ggui.Pt(r.Origin.X+x*k, r.Origin.Y+y*k) }
		lit := 0.0
		if s.running {
			lit = 1
		}
		anchor := ggui.Anchor{ID: a}
		sweep := c.EaseWith(anchor, sweepSlot, lit, p.Env().Motion(sweepTime), ggui.EaseInOutCubic)
		bright := c.Ease(anchor, starSlot, lit, p.Env().Motion(sweepTime/2))

		for _, star := range stars {
			c.FillCircle(place(star[0], star[1]), .8, thin(ice, star[2]))
		}
		near, far := orbit{place(250, 190), 128 * k, 52 * k, -16}, orbit{place(250, 190), 214 * k, 92 * k, -16}
		c.StrokePath(far.arc(180, 360), 1, thin(line, .17))
		c.StrokePath(near.arc(180, 360), 1, thin(line, .22))
		a.star(c, place(250, 190), k, bright)
		c.StrokePath(far.arc(0, 180), 1, thin(line, .28))
		c.StrokePath(near.arc(0, 180), 1, thin(line, .32))
		if s.running && sweep > 0 {
			end := 180 * (1 - sweep)
			far.light(c, 180, end, 1.5, stop(0, ion, 0), stop(.25, ion, .95), stop(.7, ion, .5), stop(1, ion, 0))
			near.light(c, 180, end, 1.8, stop(0, sky, 0), stop(.3, ice, 1), stop(.75, sky, 1), stop(1, sky, .1))
		}

		label := func(text string, at ggui.Point, align float64, weight ggui.FontWeight, ink color.Color) {
			style := p.Env().Text()
			style.Size, style.Weight, style.Color = 13.5, weight, ink
			text = fit(c, text, style, room(r, at.X, align))
			at.X -= align * c.TextStyleWidth(text, style)
			at.X = min(max(at.X, r.Origin.X), r.Origin.X+r.Size.W-c.TextStyleWidth(text, style))
			c.DrawTextStyle(text, style, at)
		}
		for i, f := range s.folders {
			if f.name == "" {
				continue
			}
			at := near.at([...]float64{205, 38, 112}[i])
			ink := planet(c, at, 6.5*k, f.open, ion)
			switch i {
			case 0:
				label(f.name, at.Add(ggui.Pt(-13, -16)), 1, ggui.WeightMedium, ink)
			case 1:
				label(f.name, at.Add(ggui.Pt(14, -4)), 0, ggui.WeightMedium, ink)
			default:
				label(f.name, at.Add(ggui.Pt(0, 11)), .5, ggui.WeightMedium, ink)
			}
		}
		at := far.at(150)
		label(local, at.Add(ggui.Pt(0, 12)), .5, ggui.WeightRegular, planet(c, at, 5*k, s.running, ice))
		at = far.at(322)
		var name color.Color = soft
		if s.online {
			name = planet(c, at, 5*k, true, ice)
		} else {
			dashed(c, at, 5*k, 8, soft)
		}
		label(a.t(s.outside), at.Add(ggui.Pt(0, -30)), .5, ggui.WeightRegular, name)
	})
}

// room is the width that a name at x can have. A name in the middle can move to the side.
func room(r ggui.Rect, x, align float64) float64 {
	room := r.Size.W
	switch align {
	case 0:
		room = r.Origin.X + r.Size.W - x
	case 1:
		room = x - r.Origin.X
	}
	return min(room, 150)
}

// fit cuts a text that is wider than its place.
func fit(c *ggui.Canvas, text string, style ggui.TextStyle, width float64) string {
	if c.TextStyleWidth(text, style) <= width {
		return text
	}
	runes := []rune(text)
	for len(runes) > 1 && c.TextStyleWidth(string(runes)+"…", style) > width {
		runes = runes[:len(runes)-1]
	}
	return string(runes) + "…"
}

// star is the Hub. While it does not run, only its outline is there.
func (a *app) star(c *ggui.Canvas, at ggui.Point, k, bright float64) {
	r := 27 * k
	if bright > 0 {
		shine(c, at, 112*k, .42*bright)
		box := ggui.Rct(ggui.Pt(at.X-r, at.Y-r), ggui.Sz(2*r, 2*r))
		c.FillGradientRoundRect(box, r, ggui.RadialGradient(stop(0, rgb(0xFFFFFF), bright), stop(.45, ice, bright),
			stop(1, rgb(0x5FA8E6), bright)).Center(.38, .34).Radius(.75))
	}
	if bright < 1 {
		dashed(c, at, r, 26, thin(quiet, 1-bright))
	}
	c.StrokeCircle(at, 38*k, 1, thin(line, .20))
}

// planet is a folder or an app, and returns the color of its name.
func planet(c *ggui.Canvas, at ggui.Point, r float64, open bool, fill color.NRGBA) color.Color {
	if !open {
		c.FillCircle(at, r, ground)
		c.StrokeCircle(at, r, 1.3, quiet)
		return soft
	}
	shine(c, at, 3*r, .35)
	c.FillCircle(at, r, fill)
	c.StrokeCircle(at, r, 1.3, ice)
	return ink
}

func dashed(c *ggui.Canvas, at ggui.Point, r float64, dashes int, ink color.Color) {
	c.FillCircle(at, r, ground)
	turn := 360 / float64(dashes)
	for i := range dashes {
		p := &ggui.Path{}
		start := float64(i) * turn * math.Pi / 180
		p.Arc(at.X, at.Y, r, start, start+turn*.45*math.Pi/180)
		c.StrokePath(p, 1.2, ink)
	}
}

// band is the ground of a page header. Its planet moves along the orbit from page to page.
func (a *app) band(page catalog.Page) ggui.Widget {
	angle := 168.0
	for _, p := range catalog.Pages() {
		if p.Page == page {
			break
		}
		angle -= 12
	}
	return ggui.Leaf(func(l *ggui.Layout, c ggui.Constraints) ggui.Size { l.Present(); return c.Max() },
		func(p *ggui.Paint) {
			r := p.Rect()
			c := p.Canvas().Clip(r)
			c.FillGradientRect(r, ggui.RadialGradient(ggui.Stops(glow, ground)...).Center(.84, .2).Radius(2))
			c.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, r.Origin.Y+r.Size.H-1), ggui.Sz(r.Size.W, 1)), thin(line, .10))
			angle := c.Ease(ggui.Anchor{ID: a}, planetSlot, angle, p.Env().Motion(700*time.Millisecond))
			if r.Size.W < pictureWidth*3/2 {
				return // the lines would cross the text
			}
			center := ggui.Pt(r.Origin.X+r.Size.W-90, r.Origin.Y+18)
			far, near := orbit{center, 276, 92, -16}, orbit{center, 172, 54, -16}
			c.StrokePath(near.arc(0, 360), 1, thin(line, .20))
			far.light(c, 200, 0, 1.3, stop(0, ion, 0), stop(.35, sky, .75), stop(1, ion, .15))
			for _, star := range [][3]float64{{324, 46, .4}, {232, 24, .4}, {32, 150, .45}} {
				c.FillCircle(ggui.Pt(r.Origin.X+r.Size.W-star[0], r.Origin.Y+star[1]), .8, thin(ice, star[2]))
			}
			at := far.at(angle)
			shine(c, at, 16, .35)
			c.FillCircle(at, 4.5, ice)
		})
}

// hero is the ground of the page Home.
func hero(child ggui.Widget) ggui.Widget {
	return widget.Stack(child).Under(drawing(ggui.Size{}, func(c *ggui.Canvas, r ggui.Rect) {
		c.FillGradientRect(r, ggui.RadialGradient(ggui.Stops(glow, ground)...).Center(.76, .46).Radius(1.3))
		c.FillRect(ggui.Rct(ggui.Pt(r.Origin.X, r.Origin.Y+r.Size.H-1), ggui.Sz(r.Size.W, 1)), thin(line, .10))
	}))
}
