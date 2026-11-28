package snapcompact

import (
	"image"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/font/sfnt"
	"golang.org/x/image/math/fixed"
)

const hangulProbeRune = '한'

type fallbackFont struct {
	mu             sync.Mutex // guards loaded, sfntFont, sourcePath, faces, and buf (font.Face is not concurrency-safe)
	configuredPath string
	goos           string
	loaded         bool
	sfntFont       *sfnt.Font
	sourcePath     string
	faces          map[int]font.Face
	buf            sfnt.Buffer
}

func newFallbackFont(configuredPath string) *fallbackFont {
	return &fallbackFont{
		configuredPath: strings.TrimSpace(configuredPath),
		goos:           runtime.GOOS,
		faces:          make(map[int]font.Face),
	}
}

func (ff *fallbackFont) ensureLoadedLocked() {
	if ff.loaded {
		return
	}
	ff.loaded = true

	candidates := candidateFontPaths(ff.goos, ff.configuredPath)
	for _, path := range candidates {
		f, err := loadOpenTypeFont(path)
		if err != nil || f == nil {
			continue
		}
		ff.sfntFont = f
		ff.sourcePath = path
		return
	}
}

// SourcePath returns the loaded OpenType fallback font file path, if any.
func (ff *fallbackFont) SourcePath() string {
	if ff == nil {
		return ""
	}
	ff.mu.Lock()
	defer ff.mu.Unlock()
	ff.ensureLoadedLocked()
	return ff.sourcePath
}

// HasGlyph reports whether the fallback OpenType font provides a glyph for r.
func (ff *fallbackFont) HasGlyph(r rune) bool {
	if ff == nil {
		return false
	}
	ff.mu.Lock()
	defer ff.mu.Unlock()
	ff.ensureLoadedLocked()
	if ff.sfntFont == nil {
		return false
	}
	idx, err := ff.sfntFont.GlyphIndex(&ff.buf, r)
	return err == nil && idx != 0
}

// Rasterize renders rune r into an Alpha mask sized (units*cellW, cellH) with
// pixel size min(units*cellW, cellH), horizontally centered, and baseline aligned
// to BDF ascent (clamped only if top/bottom would otherwise clip outside the cell).
func (ff *fallbackFont) Rasterize(r rune, units, cellW, cellH, ascent int) (*image.Alpha, bool) {
	if ff == nil {
		return nil, false
	}
	ff.mu.Lock()
	defer ff.mu.Unlock()
	ff.ensureLoadedLocked()
	if ff.sfntFont == nil {
		return nil, false
	}
	idx, err := ff.sfntFont.GlyphIndex(&ff.buf, r)
	if err != nil || idx == 0 {
		return nil, false
	}

	boxW := units * cellW
	px := boxW
	if cellH < px {
		px = cellH
	}
	if px <= 0 {
		return nil, false
	}

	face, err := ff.faceLocked(px)
	if err != nil {
		return nil, false
	}

	bounds, advance, ok := face.GlyphBounds(r)
	if !ok {
		return nil, false
	}

	gw := (bounds.Max.X - bounds.Min.X).Ceil()
	var dotX fixed.Int26_6
	if gw > 0 {
		dotX = fixed.I((boxW-gw)/2) - bounds.Min.X
	} else {
		dotX = (fixed.I(boxW) - advance) / 2
	}

	// Align baseline to BDF Ascent (11px), clamping only when tall glyphs would clip out of cell bounds.
	baselineY := ascent
	minY := bounds.Min.Y.Floor()
	maxY := bounds.Max.Y.Ceil()
	if baselineY+minY < 0 {
		baselineY = -minY
	}
	if baselineY+maxY > cellH {
		baselineY = cellH - maxY
		if baselineY+minY < 0 {
			baselineY = -minY
		}
	}

	mask := image.NewAlpha(image.Rect(0, 0, boxW, cellH))
	drawer := font.Drawer{
		Dst:  mask,
		Src:  image.Opaque,
		Face: face,
		Dot: fixed.Point26_6{
			X: dotX,
			Y: fixed.I(baselineY),
		},
	}
	drawer.DrawString(string(r))
	return mask, true
}

func (ff *fallbackFont) faceLocked(px int) (font.Face, error) {
	if face, ok := ff.faces[px]; ok {
		return face, nil
	}
	face, err := opentype.NewFace(ff.sfntFont, &opentype.FaceOptions{
		Size:    float64(px),
		DPI:     72,
		Hinting: font.HintingFull,
	})
	if err != nil {
		return nil, err
	}
	ff.faces[px] = face
	return face, nil
}

func candidateFontPaths(goos, configuredPath string) []string {
	var out []string
	if configuredPath != "" {
		out = append(out, configuredPath)
	}
	switch goos {
	case "darwin":
		out = append(out,
			"/System/Library/Fonts/AppleSDGothicNeo.ttc",
			"/System/Library/Fonts/Supplemental/AppleGothic.ttf",
			"/Library/Fonts/NanumGothic.ttf",
			"/System/Library/Fonts/STHeiti Medium.ttc",
		)
	case "windows":
		out = append(out,
			`C:\Windows\Fonts\malgun.ttf`,
			`C:\Windows\Fonts\gulim.ttc`,
			`C:\Windows\Fonts\msgothic.ttc`,
		)
	default:
		out = append(out,
			"/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc",
			"/usr/share/fonts/opentype/unifont/unifont.otf",
			"/usr/share/fonts/truetype/noto/NotoSansCJK-Regular.ttc",
			"/usr/share/fonts/truetype/nanum/NanumGothicCoding.ttf",
			"/usr/share/fonts/truetype/nanum/NanumGothic.ttf",
			"/usr/share/fonts/truetype/wqy/wqy-zenhei.ttc",
		)
	}
	return out
}

// loadOpenTypeFont loads a single TTF/OTF font or selects the preferred Hangul/CJK
// subfont from an OpenType Collection (.ttc/.otc).
func loadOpenTypeFont(path string) (*sfnt.Font, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".ttc" || ext == ".otc" {
		if f, err := parseCollectionBestHangul(data); err == nil {
			return f, nil
		}
		return opentype.Parse(data)
	}
	if f, err := opentype.Parse(data); err == nil {
		return f, nil
	}
	return parseCollectionBestHangul(data)
}

func parseCollectionBestHangul(data []byte) (*sfnt.Font, error) {
	col, err := opentype.ParseCollection(data)
	if err != nil {
		return nil, err
	}
	n := col.NumFonts()
	if n == 0 {
		return nil, os.ErrInvalid
	}

	var (
		buf       sfnt.Buffer
		bestFont  *sfnt.Font
		bestScore = -1
		firstFont *sfnt.Font
	)
	for i := 0; i < n; i++ {
		f, err := col.Font(i)
		if err != nil || f == nil {
			continue
		}
		if firstFont == nil {
			firstFont = f
		}
		idx, err := f.GlyphIndex(&buf, hangulProbeRune)
		if err != nil || idx == 0 {
			continue
		}
		name, _ := f.Name(&buf, sfnt.NameIDFamily)
		upper := strings.ToUpper(name)
		score := 0
		if strings.Contains(upper, "KR") {
			score += 2
		}
		if strings.Contains(upper, "MONO") {
			score += 1
		}
		if bestFont == nil || score > bestScore {
			bestFont = f
			bestScore = score
		}
	}
	if bestFont != nil {
		return bestFont, nil
	}
	return firstFont, nil
}
