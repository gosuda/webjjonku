package snapcompact

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"

	"gosuda.org/webjjonku/internal/budget"
	"gosuda.org/webjjonku/internal/config"
)

const (
	// CellWidth is the single-cell width in pixels for the 8on22-bw grid.
	CellWidth = 8
	// CellHeight is the cell height in pixels for the 8on22-bw grid.
	CellHeight = 22

	// DefaultFrameSize is the default frame edge length in pixels.
	DefaultFrameSize = 2048
	// MinFrameSize is the minimum allowed frame edge length in pixels.
	MinFrameSize = 512
	// MaxFrameSize is the maximum allowed frame edge length in pixels.
	MaxFrameSize = 2048
	// MinCanvasHeight is the minimum PNG canvas height in pixels.
	MinCanvasHeight = 64

	// DefaultMinTokens is the minimum estimated token count required to compact.
	DefaultMinTokens = 3000
	// DefaultMinSavingsPct is the minimum projected visual token savings percentage.
	DefaultMinSavingsPct = 10

	visionSmallEdge  = 384
	visionTileEdge   = 768
	visionTileTokens = 258
	colorSlotWhite   = uint8(0)
	colorSlotBlack   = uint8(1)
	colorSlotDimGray = uint8(2)
	maxPaletteSlots  = 3
)

var (
	paletteWhite   = color.RGBA{R: 255, G: 255, B: 255, A: 255}
	paletteBlack   = color.RGBA{R: 0, G: 0, B: 0, A: 255}
	paletteDimGray = color.RGBA{R: 128, G: 128, B: 128, A: 255}
)

var (
	// ErrInvalidFrameSize indicates a FrameSize outside [MinFrameSize, MaxFrameSize].
	ErrInvalidFrameSize = errors.New("frame size out of range")
	// ErrTooManyUnrenderable indicates >5% of graphic runes fell back to '?'.
	ErrTooManyUnrenderable = errors.New("too many unrenderable characters")
	// ErrEmptyInput indicates no renderable content was provided.
	ErrEmptyInput = errors.New("empty snapcompact input")
)

// Options controls frame geometry, compaction guardrails, and fallback font path.
type Options struct {
	FrameSize          int
	MinTokens          int
	ExplicitMinTokens  bool
	MinSavingsPct      int
	ExplicitMinSavings bool
	FontPath           string
	Force              bool
}

// OptionsFromConfig converts a config.SnapCompactConfig into snapcompact Options,
// preserving explicit zero thresholds for MinTokens and MinSavingsPct.
func OptionsFromConfig(sc config.SnapCompactConfig) Options {
	return Options{
		FrameSize:          sc.FrameSize,
		MinTokens:          sc.MinTokens,
		ExplicitMinTokens:  true,
		MinSavingsPct:      sc.MinSavingsPct,
		ExplicitMinSavings: true,
		FontPath:           sc.FontPath,
	}
}

// Frame holds one rendered indexed PNG frame and its layout metadata.
type Frame struct {
	Index    int
	Width    int
	Height   int
	Cols     int
	Rows     int
	BitDepth int
	Colors   int
	PNG      []byte
}

// PackResult describes the outcome of a Pack or PackSegments call.
type PackResult struct {
	Frames               []Frame
	Skipped              bool
	SkipReason           string
	InputTokens          int
	EstimatedFrameTokens int
	SavingsPct           int
	UnrenderableCount    int
	TotalGraphicCount    int
}

// Engine renders normalized text into compact 8on22-bw indexed PNG frames.
// It is safe for concurrent use by multiple goroutines.
type Engine struct {
	bdf      *BDFFont
	fallback *fallbackFont
	defaults Options
}

// NewEngine creates a reusable snapcompact Engine backed by the embedded 8x13 BDF
// font and a lazy concurrency-safe OpenType fallback font loader.
func NewEngine(opts Options) (*Engine, error) {
	resolved, err := resolveOptions(opts, Options{})
	if err != nil {
		return nil, err
	}
	bdf, err := DefaultFont()
	if err != nil {
		return nil, fmt.Errorf("load embedded 8x13 font: %w", err)
	}
	return &Engine{
		bdf:      bdf,
		fallback: newFallbackFont(resolved.FontPath),
		defaults: resolved,
	}, nil
}

// Pack is a convenience wrapper that creates an Engine with opts and packs text.
func Pack(text string, opts Options) (*PackResult, error) {
	eng, err := NewEngine(opts)
	if err != nil {
		return nil, err
	}
	return eng.Pack(text)
}

// PackSegments is a convenience wrapper that creates an Engine with opts and packs segments.
func PackSegments(segments []Segment, opts Options) (*PackResult, error) {
	eng, err := NewEngine(opts)
	if err != nil {
		return nil, err
	}
	return eng.PackSegments(segments)
}

// Pack normalizes and packs plain untrusted text into one or more indexed PNG frames.
func (e *Engine) Pack(text string, overrides ...Options) (*PackResult, error) {
	return e.PackSegments([]Segment{{Text: text}}, overrides...)
}

// PackSegments normalizes and packs trusted segments (supporting dim-gray spans)
// into one or more indexed PNG frames.
func (e *Engine) PackSegments(segments []Segment, overrides ...Options) (*PackResult, error) {
	opts := e.defaults
	if len(overrides) > 0 {
		var err error
		opts, err = resolveOptions(overrides[0], e.defaults)
		if err != nil {
			return nil, err
		}
	}

	rawTokens := estimateSegmentsTokens(segments)
	if rawTokens == 0 {
		return nil, ErrEmptyInput
	}

	if !opts.Force && rawTokens < opts.MinTokens {
		return &PackResult{
			Skipped:     true,
			SkipReason:  fmt.Sprintf("input tokens %d below minimum %d", rawTokens, opts.MinTokens),
			InputTokens: rawTokens,
		}, nil
	}

	fallback := e.fallback
	if opts.FontPath != "" && opts.FontPath != e.defaults.FontPath {
		fallback = newFallbackFont(opts.FontPath)
	}

	normalized, stats, err := normalizeSegments(segments, e.bdf, fallback)
	if err != nil {
		return nil, err
	}
	if normalized == "" {
		return nil, ErrEmptyInput
	}

	cols := opts.FrameSize / CellWidth
	maxRows := opts.FrameSize / CellHeight
	plans := paginateRunes(normalized, cols, maxRows)
	if len(plans) == 0 {
		return nil, ErrEmptyInput
	}

	frameTokens := 0
	for _, p := range plans {
		frameTokens += EstimateFrameTokens(opts.FrameSize, p.height)
	}
	savingsPct := 0
	if rawTokens > 0 {
		savingsPct = ((rawTokens - frameTokens) * 100) / rawTokens
	}

	if !opts.Force && savingsPct < opts.MinSavingsPct {
		return &PackResult{
			Skipped:              true,
			SkipReason:           fmt.Sprintf("estimated savings %d%% below minimum %d%%", savingsPct, opts.MinSavingsPct),
			InputTokens:          rawTokens,
			EstimatedFrameTokens: frameTokens,
			SavingsPct:           savingsPct,
			UnrenderableCount:    stats.FallbackQuestion,
			TotalGraphicCount:    stats.TotalGraphic,
		}, nil
	}

	frames := make([]Frame, 0, len(plans))
	for i, plan := range plans {
		frame, err := renderFrame(i, opts.FrameSize, cols, plan, e.bdf, fallback)
		if err != nil {
			return nil, err
		}
		frames = append(frames, frame)
	}

	return &PackResult{
		Frames:               frames,
		Skipped:              false,
		InputTokens:          rawTokens,
		EstimatedFrameTokens: frameTokens,
		SavingsPct:           savingsPct,
		UnrenderableCount:    stats.FallbackQuestion,
		TotalGraphicCount:    stats.TotalGraphic,
	}, nil
}

// EstimateFrameTokens computes a deterministic Gemini tiled vision token estimate
// for a frame of the given pixel dimensions.
func EstimateFrameTokens(width, height int) int {
	if width <= 0 || height <= 0 {
		return 0
	}
	if width <= visionSmallEdge && height <= visionSmallEdge {
		return visionTileTokens
	}
	tilesX := (width + visionTileEdge - 1) / visionTileEdge
	tilesY := (height + visionTileEdge - 1) / visionTileEdge
	return tilesX * tilesY * visionTileTokens
}

func resolveOptions(in, base Options) (Options, error) {
	out := base
	if out.FrameSize == 0 {
		out.FrameSize = DefaultFrameSize
	}
	if out.MinTokens == 0 && !out.ExplicitMinTokens {
		out.MinTokens = DefaultMinTokens
	}
	if out.MinSavingsPct == 0 && !out.ExplicitMinSavings {
		out.MinSavingsPct = DefaultMinSavingsPct
	}

	if in.FrameSize != 0 {
		out.FrameSize = in.FrameSize
	}
	if in.MinTokens != 0 || in.ExplicitMinTokens {
		out.MinTokens = in.MinTokens
		out.ExplicitMinTokens = true
	}
	if in.MinSavingsPct != 0 || in.ExplicitMinSavings {
		out.MinSavingsPct = in.MinSavingsPct
		out.ExplicitMinSavings = true
	}
	if strings.TrimSpace(in.FontPath) != "" {
		out.FontPath = strings.TrimSpace(in.FontPath)
	}
	if in.Force {
		out.Force = true
	}

	if out.FrameSize < MinFrameSize || out.FrameSize > MaxFrameSize {
		return Options{}, fmt.Errorf("%w: %d not in [%d, %d]", ErrInvalidFrameSize, out.FrameSize, MinFrameSize, MaxFrameSize)
	}
	if out.MinTokens < 0 {
		return Options{}, fmt.Errorf("minTokens %d must be non-negative", out.MinTokens)
	}
	if out.MinSavingsPct < 0 || out.MinSavingsPct > 100 {
		return Options{}, fmt.Errorf("minSavingsPct %d out of range [0, 100]", out.MinSavingsPct)
	}
	return out, nil
}

func estimateSegmentsTokens(segments []Segment) int {
	totalBytes := 0
	for _, seg := range segments {
		totalBytes += len(seg.Text)
	}
	if totalBytes == 0 {
		return 0
	}
	// Match budget.ApproxTokens ceiling division across combined segment bytes.
	if len(segments) == 1 {
		return budget.ApproxTokens(segments[0].Text)
	}
	return (totalBytes + budget.ApproxBytesPerToken - 1) / budget.ApproxBytesPerToken
}

type placedGlyph struct {
	r     rune
	cell  int
	units int
	dim   bool
}

type framePlan struct {
	glyphs    []placedGlyph
	usedCells int
	usedRows  int
	height    int
}

func paginateRunes(normalized string, cols, maxRows int) []framePlan {
	capacity := cols * maxRows
	if capacity <= 0 {
		return nil
	}

	var (
		plans []framePlan
		cur   []placedGlyph
		cell  int
		dim   bool
	)

	flush := func() {
		if cell == 0 && len(cur) == 0 {
			return
		}
		usedRows := (cell + cols - 1) / cols
		if usedRows < 1 {
			usedRows = 1
		}
		if usedRows > maxRows {
			usedRows = maxRows
		}
		height := usedRows * CellHeight
		if height < MinCanvasHeight {
			height = MinCanvasHeight
		}
		plans = append(plans, framePlan{
			glyphs:    cur,
			usedCells: cell,
			usedRows:  usedRows,
			height:    height,
		})
		cur = nil
		cell = 0
	}

	for _, r := range normalized {
		if r == DimOn {
			dim = true
			continue
		}
		if r == DimOff {
			dim = false
			continue
		}

		units := CellUnits(r)
		// Never split a 2-cell wide glyph across a row boundary.
		if units == 2 && cols >= 2 && (cell%cols) == cols-1 {
			cell++
		}
		if cell+units > capacity {
			flush()
		}
		cur = append(cur, placedGlyph{
			r:     r,
			cell:  cell,
			units: units,
			dim:   dim,
		})
		cell += units
	}
	flush()
	return plans
}

func renderFrame(index, width, cols int, plan framePlan, bdf *BDFFont, fallback *fallbackFont) (Frame, error) {
	height := plan.height
	buf := make([]uint8, width*height) // zero-initialized to colorSlotWhite

	for _, g := range plan.glyphs {
		col := g.cell % cols
		row := g.cell / cols
		cellX := col * CellWidth
		cellY := row * CellHeight

		// NewlineMarker fills its full 8x22 cell with pitch black regardless of dim state.
		if g.r == NewlineMarker {
			fillRect(buf, width, height, cellX, cellY, CellWidth, CellHeight, colorSlotBlack)
			continue
		}

		if g.r == ' ' {
			continue
		}

		ink := colorSlotBlack
		if g.dim {
			ink = colorSlotDimGray
		}

		if glyph, ok := bdf.Glyph(g.r); ok {
			drawBDFGlyph(buf, width, height, cellX, cellY, glyph, ink)
			continue
		}

		if fallback != nil {
			if mask, ok := fallback.Rasterize(g.r, g.units, CellWidth, CellHeight, bdf.Ascent); ok {
				drawAlphaMask(buf, width, height, cellX, cellY, mask, ink)
				continue
			}
		}

		// Final fallback if glyph unexpectedly unavailable at render time.
		if qGlyph, ok := bdf.Glyph('?'); ok {
			drawBDFGlyph(buf, width, height, cellX, cellY, qGlyph, ink)
		}
	}

	paletted, bitDepth, colorCount := compactPaletted(buf, width, height)

	var encoded bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&encoded, paletted); err != nil {
		return Frame{}, fmt.Errorf("encode frame %d png: %w", index, err)
	}

	return Frame{
		Index:    index,
		Width:    width,
		Height:   height,
		Cols:     cols,
		Rows:     plan.usedRows,
		BitDepth: bitDepth,
		Colors:   colorCount,
		PNG:      encoded.Bytes(),
	}, nil
}

func fillRect(buf []uint8, width, height, x0, y0, w, h int, slot uint8) {
	yEnd := min(y0+h, height)
	xEnd := min(x0+w, width)
	for y := max(y0, 0); y < yEnd; y++ {
		rowOff := y * width
		for x := max(x0, 0); x < xEnd; x++ {
			buf[rowOff+x] = slot
		}
	}
}

func drawBDFGlyph(buf []uint8, width, height, cellX, cellY int, g BDFGlyph, ink uint8) {
	for gy := 0; gy < g.Height; gy++ {
		py := cellY + gy
		if py < 0 || py >= height {
			continue
		}
		rowOff := py * width
		srcOff := gy * g.RowBytes
		for gx := 0; gx < g.Width; gx++ {
			px := cellX + gx
			if px < 0 || px >= width {
				continue
			}
			b := g.Bitmap[srcOff+gx/8]
			if (b & (0x80 >> uint(gx%8))) != 0 {
				buf[rowOff+px] = ink
			}
		}
	}
}

func drawAlphaMask(buf []uint8, width, height, cellX, cellY int, mask *image.Alpha, ink uint8) {
	bounds := mask.Bounds()
	mw := bounds.Dx()
	mh := bounds.Dy()
	for gy := 0; gy < mh; gy++ {
		py := cellY + gy
		if py < 0 || py >= height {
			continue
		}
		rowOff := py * width
		for gx := 0; gx < mw; gx++ {
			px := cellX + gx
			if px < 0 || px >= width {
				continue
			}
			cov := mask.AlphaAt(bounds.Min.X+gx, bounds.Min.Y+gy).A
			switch {
			case cov >= 170:
				buf[rowOff+px] = ink
			case ink == colorSlotBlack && cov >= 56:
				buf[rowOff+px] = colorSlotDimGray
			case cov >= 110:
				buf[rowOff+px] = ink
			}
		}
	}
}

// compactPaletted builds an *image.Paletted whose palette contains ONLY the colors
// actually used in buf, enabling Go's image/png encoder to emit 1-bit, 2-bit, or
// 4-bit indexed PNGs automatically.
func compactPaletted(buf []uint8, width, height int) (*image.Paletted, int, int) {
	var present [maxPaletteSlots]bool
	for _, slot := range buf {
		if int(slot) < maxPaletteSlots {
			present[slot] = true
		}
	}

	allColors := [maxPaletteSlots]color.Color{paletteWhite, paletteBlack, paletteDimGray}
	var remap [maxPaletteSlots]uint8
	palette := make(color.Palette, 0, maxPaletteSlots)
	for slot := uint8(0); slot < maxPaletteSlots; slot++ {
		if present[slot] {
			remap[slot] = uint8(len(palette))
			palette = append(palette, allColors[slot])
		}
	}
	if len(palette) == 0 {
		palette = color.Palette{paletteWhite}
	}

	img := image.NewPaletted(image.Rect(0, 0, width, height), palette)
	// Fast path when palette indices are already contiguous from 0.
	identity := true
	for slot := uint8(0); slot < maxPaletteSlots; slot++ {
		if present[slot] && remap[slot] != slot {
			identity = false
			break
		}
	}
	if identity {
		copy(img.Pix, buf)
	} else {
		for i, slot := range buf {
			img.Pix[i] = remap[slot]
		}
	}

	return img, paletteBitDepth(len(palette)), len(palette)
}

func paletteBitDepth(colors int) int {
	switch {
	case colors <= 2:
		return 1
	case colors <= 4:
		return 2
	case colors <= 16:
		return 4
	default:
		return 8
	}
}
