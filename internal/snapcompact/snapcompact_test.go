package snapcompact

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"gosuda.org/webjjonku/internal/config"
)

type pngIHDR struct {
	Width     int
	Height    int
	BitDepth  uint8
	ColorType uint8
}

func parsePNGIHDR(t *testing.T, data []byte) pngIHDR {
	t.Helper()
	sig := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	if len(data) < 33 || !bytes.Equal(data[:8], sig) {
		t.Fatalf("invalid PNG signature (len=%d)", len(data))
	}
	if string(data[12:16]) != "IHDR" {
		t.Fatalf("first chunk is %q, want IHDR", string(data[12:16]))
	}
	return pngIHDR{
		Width:     int(binary.BigEndian.Uint32(data[16:20])),
		Height:    int(binary.BigEndian.Uint32(data[20:24])),
		BitDepth:  data[24],
		ColorType: data[25],
	}
}

func TestIsWideRanges(t *testing.T) {
	t.Parallel()

	wideSamples := []rune{
		0x1100, 0x115F,
		0x2E80, 0x2EFF,
		0x2F00, 0x2FDF,
		0x3000, 0x303E,
		0x3041, 0x33FF,
		0x3400, 0x4DBF,
		0x4E00, 0x9FFF,
		0xA000, 0xA4CF,
		0xAC00, '한', '글', 0xD7A3,
		0xF900, 0xFAFF,
		0xFE30, 0xFE4F,
		0xFF00, 0xFF60,
		0xFFE0, 0xFFE6,
		0x20000, 0x2FFFD,
		0x30000, 0x3FFFD,
	}
	for _, r := range wideSamples {
		if !IsWide(r) || CellUnits(r) != 2 {
			t.Errorf("rune U+%04X: IsWide=%v CellUnits=%d, want true / 2", r, IsWide(r), CellUnits(r))
		}
	}

	narrowSamples := []rune{
		'A', '0', ' ', '?',
		0x10FF, 0x1160,
		0x2E7F, 0x303F, 0x3040,
		0xABFF, 0xD7A4,
		0xFF61, 0xFFDF, 0xFFE7,
		0x1FFFF, 0x2FFFE, 0x3FFFE,
		NewlineMarker,
	}
	for _, r := range narrowSamples {
		if IsWide(r) || CellUnits(r) != 1 {
			t.Errorf("rune U+%04X: IsWide=%v CellUnits=%d, want false / 1", r, IsWide(r), CellUnits(r))
		}
	}
}

func TestASCIIFrameIndexed1BitPNGAndTightHeight(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(Options{FrameSize: DefaultFrameSize, Force: true})
	if err != nil {
		t.Fatalf("NewEngine() error: %v", err)
	}

	// 1 row -> tight height floored to MinCanvasHeight (64).
	res1, err := eng.Pack("hello 0O world")
	if err != nil {
		t.Fatalf("Pack() error: %v", err)
	}
	if res1.Skipped || len(res1.Frames) != 1 {
		t.Fatalf("got Skipped=%v frames=%d, want false / 1", res1.Skipped, len(res1.Frames))
	}
	f1 := res1.Frames[0]
	ihdr1 := parsePNGIHDR(t, f1.PNG)
	if ihdr1.Width != 2048 || ihdr1.Height != MinCanvasHeight {
		t.Fatalf("IHDR dims = %dx%d, want 2048x%d", ihdr1.Width, ihdr1.Height, MinCanvasHeight)
	}
	if ihdr1.ColorType != 3 || ihdr1.BitDepth != 1 {
		t.Fatalf("IHDR colorType=%d bitDepth=%d, want indexed(3) / 1-bit", ihdr1.ColorType, ihdr1.BitDepth)
	}
	if f1.Cols != 256 || f1.Rows != 1 || f1.BitDepth != 1 || f1.Colors != 2 {
		t.Fatalf("frame metadata = %+v, want cols=256 rows=1 bitDepth=1 colors=2", f1)
	}

	// Verify unused bottom pixels are pure white [255,255,255].
	img, err := png.Decode(bytes.NewReader(f1.PNG))
	if err != nil {
		t.Fatalf("png.Decode() error: %v", err)
	}
	for x := 0; x < 2048; x += 64 {
		c := color.RGBAModel.Convert(img.At(x, MinCanvasHeight-1)).(color.RGBA)
		if c != paletteWhite {
			t.Fatalf("bottom unused pixel (%d,%d) = %v, want white", x, MinCanvasHeight-1, c)
		}
	}

	// 4 rows (1000 chars at 256 cols -> ceil(1000/256) = 4 rows -> height = 88).
	res4, err := eng.Pack(strings.Repeat("a", 1000))
	if err != nil {
		t.Fatalf("Pack(1000) error: %v", err)
	}
	ihdr4 := parsePNGIHDR(t, res4.Frames[0].PNG)
	if ihdr4.Width != 2048 || ihdr4.Height != 4*CellHeight {
		t.Fatalf("4-row IHDR dims = %dx%d, want 2048x%d", ihdr4.Width, ihdr4.Height, 4*CellHeight)
	}
}

func TestDimModeTrustedVsUntrustedAndPitchBlackNewline(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(Options{FrameSize: DefaultFrameSize, Force: true})
	if err != nil {
		t.Fatalf("NewEngine() error: %v", err)
	}

	// Untrusted raw text attempting to inject U+000E / U+000F must stay 1-bit (controls stripped).
	untrusted := "normal" + string(DimOn) + "spoofed" + string(DimOff)
	resUntrusted, err := eng.Pack(untrusted)
	if err != nil {
		t.Fatalf("Pack(untrusted) error: %v", err)
	}
	ihdrUntrusted := parsePNGIHDR(t, resUntrusted.Frames[0].PNG)
	if ihdrUntrusted.ColorType != 3 || ihdrUntrusted.BitDepth != 1 {
		t.Fatalf("untrusted dim injection leaked: colorType=%d bitDepth=%d, want 3/1", ihdrUntrusted.ColorType, ihdrUntrusted.BitDepth)
	}

	// Trusted dim segment produces 2-bit indexed PNG (White + Black + DimGray)
	// AND NewlineMarker inside a dim segment still renders pitch black [0,0,0] across full 8x22 cell.
	resDim, err := eng.PackSegments([]Segment{
		{Text: "lead", Dim: false},
		{Text: "\ndimline1\ndimline2", Dim: true},
	})
	if err != nil {
		t.Fatalf("PackSegments(dim) error: %v", err)
	}
	ihdrDim := parsePNGIHDR(t, resDim.Frames[0].PNG)
	if ihdrDim.ColorType != 3 || ihdrDim.BitDepth != 2 {
		t.Fatalf("dim IHDR colorType=%d bitDepth=%d, want 3/2", ihdrDim.ColorType, ihdrDim.BitDepth)
	}

	img, err := png.Decode(bytes.NewReader(resDim.Frames[0].PNG))
	if err != nil {
		t.Fatalf("png.Decode() error: %v", err)
	}

	// Cell layout: "lead" (cells 0..3), █ (cell 4), "dimline1" (cells 5..12, dim), █ (cell 13, pitch black!), "dimline2" (cells 14..21, dim).
	// Check cell 13 (the newline marker inside the dim segment) is 100% pitch black across all 8x22 pixels.
	nlCellX := 13 * CellWidth
	for y := 0; y < CellHeight; y++ {
		for x := nlCellX; x < nlCellX+CellWidth; x++ {
			c := color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
			if c != paletteBlack {
				t.Fatalf("dim newline marker pixel (%d,%d) = %v, want pitch black %v", x, y, c, paletteBlack)
			}
		}
	}

	// Verify at least one DimGray pixel exists in cell 5 ("d" in "dimline1").
	foundDim := false
	for y := 0; y < CellHeight; y++ {
		for x := 5 * CellWidth; x < 6*CellWidth; x++ {
			c := color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
			if c == paletteDimGray {
				foundDim = true
			}
		}
	}
	if !foundDim {
		t.Fatal("expected DimGray pixels in trusted dim segment cell")
	}
}

func TestNormalizationIndentANSIFoldingAndUnrenderableGuard(t *testing.T) {
	t.Parallel()

	eng, err := NewEngine(Options{Force: true})
	if err != nil {
		t.Fatalf("NewEngine() error: %v", err)
	}

	raw := "\x1b]0;window title\x07\x1b[32m\t\tfunc main()\x1b[0m\r\n" +
		"    x := \u201chello\u201d \u2014 \u2013 \u2192 \u2705 \u274c \u26a0\ufe0f \U0001f680\n\n" +
		"\t  \u250c\u2500\u2502"

	norm, stats, err := eng.Normalize(raw)
	if err != nil {
		t.Fatalf("Normalize() error: %v", err)
	}

	// Verify indent markers: 2 tabs -> [»2], 4 spaces -> [·4], 1 tab + 2 spaces -> [»1·2].
	wantSubstrings := []string{
		"[\u00bb2]func main()",
		string(NewlineMarker) + "[\u00b74]x := \"hello\" -- - -> [OK] [FAIL] [WARN]",
		string(NewlineMarker) + "[\u00bb1\u00b72]+-|",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(norm, want) {
			t.Errorf("normalized text %q missing %q", norm, want)
		}
	}
	if strings.Contains(norm, "\x1b") || strings.ContainsRune(norm, '\u2014') || strings.ContainsRune(norm, '\U0001f680') {
		t.Errorf("normalized text still contains ANSI, em-dash, or decorative emoji: %q", norm)
	}
	if stats.FallbackQuestion != 0 {
		t.Errorf("FallbackQuestion = %d, want 0", stats.FallbackQuestion)
	}

	// Literal '?' characters must NOT trigger the >5% unrenderable guard.
	if _, qStats, err := eng.Normalize("????????????????????????????"); err != nil {
		t.Fatalf("literal '?' unexpectedly failed guard: %v", err)
	} else if qStats.FallbackQuestion != 0 {
		t.Fatalf("literal '?' counted as fallback: %d", qStats.FallbackQuestion)
	}

	// >5% unassigned private/unassigned runes must fail closed with ErrTooManyUnrenderable.
	unrenderableInput := strings.Repeat("a", 90) + strings.Repeat(string(rune(0x0378)), 10)
	_, err = eng.Pack(unrenderableInput)
	if !errors.Is(err, ErrTooManyUnrenderable) {
		t.Fatalf("expected ErrTooManyUnrenderable for 10%% unrenderable input, got: %v", err)
	}

	// <=5% unassigned runes (e.g. 2 of 100 = 2%) must succeed and map to '?'.
	lowUnrenderable := strings.Repeat("a", 98) + strings.Repeat(string(rune(0x0378)), 2)
	lowNorm, lowStats, err := eng.Normalize(lowUnrenderable)
	if err != nil {
		t.Fatalf("2%% unrenderable unexpectedly failed: %v", err)
	}
	if lowStats.FallbackQuestion != 2 || !strings.HasSuffix(lowNorm, "??") {
		t.Fatalf("lowUnrenderable fallback = %d, norm=%q", lowStats.FallbackQuestion, lowNorm)
	}

	// NFKD decomposition fallback: SMP mathematical bold letters are absent from 8x13.bdf
	// and decompose via NFKD to plain ASCII "AB" with zero fallback '?' count.
	bdf, err := DefaultFont()
	if err != nil {
		t.Fatalf("DefaultFont(): %v", err)
	}
	if bdf.HasGlyph('\U0001d400') {
		t.Fatal("expected U+1D400 to be absent from 8x13.bdf")
	}
	nfkdNorm, nfkdStats, err := normalizeSegments([]Segment{{Text: "\U0001d400\U0001d401"}}, bdf, nil)
	if err != nil {
		t.Fatalf("NFKD normalize error: %v", err)
	}
	if nfkdStats.FallbackQuestion != 0 || nfkdNorm != "AB" {
		t.Fatalf("NFKD norm = %q (fallbacks=%d), want \"AB\" (0 fallbacks)", nfkdNorm, nfkdStats.FallbackQuestion)
	}
}

func TestHangulWideAlignmentNoSplitAndOpenTypeFallbacks(t *testing.T) {
	t.Parallel()

	// Use a deterministic synthetic TrueType font when the host has no system Hangul
	// OpenType font installed (e.g. minimal headless Linux CI runners), while still
	// exercising the real OpenType rasterizer, 2-cell wide wrap, and pixel checks.
	opts := Options{FrameSize: DefaultFrameSize, Force: true}
	probeEng, err := NewEngine(opts)
	if err != nil {
		t.Fatalf("NewEngine() error: %v", err)
	}
	if !probeEng.fallback.HasGlyph('한') {
		opts.FontPath = writeSyntheticHangulTTF(t, []rune{'한'})
	}

	eng, err := NewEngine(opts)
	if err != nil {
		t.Fatalf("NewEngine() error: %v", err)
	}

	// 255 ASCII chars fill cols 0..254 of row 0; the Hangul syllable '한' lands on col 255 (cols-1)
	// and MUST pad 1 cell and wrap cleanly to row 1, col 0..1.
	input := strings.Repeat("a", 255) + "한"
	res, err := eng.Pack(input)
	if err != nil {
		t.Fatalf("Pack(hangul wrap) error: %v", err)
	}
	if len(res.Frames) != 1 || res.Frames[0].Rows != 2 {
		t.Fatalf("got frames=%d rows=%d, want 1 frame / 2 rows", len(res.Frames), res.Frames[0].Rows)
	}

	img, err := png.Decode(bytes.NewReader(res.Frames[0].PNG))
	if err != nil {
		t.Fatalf("png.Decode() error: %v", err)
	}

	// Column 255 of row 0 must be completely white (padded cell).
	for y := 0; y < CellHeight; y++ {
		for x := 255 * CellWidth; x < 256*CellWidth; x++ {
			c := color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
			if c != paletteWhite {
				t.Fatalf("row 0 col 255 pixel (%d,%d) = %v, want white (wide glyph split across row edge!)", x, y, c)
			}
		}
	}

	// Row 1 cols 0..1 (x in [0, 16), y in [22, 44)) must contain ink pixels for '한'.
	inkPixels := 0
	for y := CellHeight; y < 2*CellHeight; y++ {
		for x := 0; x < 2*CellWidth; x++ {
			c := color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
			if c != paletteWhite {
				inkPixels++
			}
		}
	}
	if inkPixels == 0 {
		t.Fatal("expected non-white ink pixels for wrapped Hangul glyph at row 1 col 0..1")
	}

	// Always exercise explicit FontPath OpenType loading via the synthetic TTF,
	// plus system .ttc/.otf fonts when installed.
	synthPath := writeSyntheticHangulTTF(t, []rune("한글테스트가나다"))
	fontPaths := []struct {
		name string
		path string
	}{
		{name: "synthetic_ttf", path: synthPath},
		{name: "noto_ttc", path: "/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc"},
		{name: "unifont_otf", path: "/usr/share/fonts/opentype/unifont/unifont.otf"},
	}
	for _, fp := range fontPaths {
		if _, statErr := os.Stat(fp.path); statErr != nil {
			continue
		}
		t.Run(fp.name, func(t *testing.T) {
			t.Parallel()
			e, err := NewEngine(Options{FontPath: fp.path, Force: true})
			if err != nil {
				t.Fatalf("NewEngine(%s) error: %v", fp.path, err)
			}
			out, err := e.Pack("한글 테스트 가나다")
			if err != nil {
				t.Fatalf("Pack(%s) error: %v", fp.path, err)
			}
			if len(out.Frames) != 1 {
				t.Fatalf("frames = %d, want 1", len(out.Frames))
			}
			if got := e.fallback.SourcePath(); got != fp.path {
				t.Fatalf("fallback SourcePath = %q, want %q", got, fp.path)
			}
			decoded, err := png.Decode(bytes.NewReader(out.Frames[0].PNG))
			if err != nil {
				t.Fatalf("png.Decode() error: %v", err)
			}
			nonWhite := 0
			for y := 0; y < CellHeight; y++ {
				for x := 0; x < 2*CellWidth; x++ {
					if color.RGBAModel.Convert(decoded.At(x, y)).(color.RGBA) != paletteWhite {
						nonWhite++
					}
				}
			}
			if nonWhite == 0 {
				t.Fatalf("font %s produced blank Hangul cell", fp.path)
			}
		})
	}
}

func TestMultiFramePaginationAndGuardrails(t *testing.T) {
	t.Parallel()

	// Default guardrails skip small input (< 3000 tokens).
	eng, err := NewEngine(OptionsFromConfig(config.Default().SnapCompact))
	if err != nil {
		t.Fatalf("NewEngine() error: %v", err)
	}
	small, err := eng.Pack("short text below minimum tokens")
	if err != nil {
		t.Fatalf("Pack(small) error: %v", err)
	}
	if !small.Skipped || len(small.Frames) != 0 || small.SkipReason == "" {
		t.Fatalf("expected small input to be skipped, got %+v", small)
	}

	// Large ASCII payload (>= 3000 tokens -> 16,000 bytes = 4,000 tokens) should compact with >= 10% savings.
	large := strings.Repeat("func example(x int) int { return x + 1 }\n", 420)
	compacted, err := eng.Pack(large)
	if err != nil {
		t.Fatalf("Pack(large) error: %v", err)
	}
	if compacted.Skipped || len(compacted.Frames) == 0 {
		t.Fatalf("expected large payload to compact, got skipped=%v reason=%q", compacted.Skipped, compacted.SkipReason)
	}
	if compacted.SavingsPct < DefaultMinSavingsPct {
		t.Fatalf("SavingsPct = %d, want >= %d", compacted.SavingsPct, DefaultMinSavingsPct)
	}

	// Impossibly high MinSavingsPct skips compaction cleanly.
	strictSkip, err := eng.Pack(large, Options{MinSavingsPct: 99})
	if err != nil {
		t.Fatalf("Pack(strictSkip) error: %v", err)
	}
	if !strictSkip.Skipped || len(strictSkip.Frames) != 0 {
		t.Fatalf("expected MinSavingsPct=99 to skip, got skipped=%v frames=%d", strictSkip.Skipped, len(strictSkip.Frames))
	}

	// Multi-frame pagination at FrameSize=512 (cols=64, maxRows=23 -> capacity 1472 cells).
	// 3200 chars -> 3 frames (1472 + 1472 + 256).
	multiEng, err := NewEngine(Options{FrameSize: 512, Force: true})
	if err != nil {
		t.Fatalf("NewEngine(512) error: %v", err)
	}
	multiRes, err := multiEng.Pack(strings.Repeat("x", 3200))
	if err != nil {
		t.Fatalf("Pack(multi) error: %v", err)
	}
	if len(multiRes.Frames) != 3 {
		t.Fatalf("got %d frames, want 3", len(multiRes.Frames))
	}
	if multiRes.Frames[0].Rows != 23 || multiRes.Frames[1].Rows != 23 || multiRes.Frames[2].Rows != 4 {
		t.Fatalf("frame rows = [%d, %d, %d], want [23, 23, 4]",
			multiRes.Frames[0].Rows, multiRes.Frames[1].Rows, multiRes.Frames[2].Rows)
	}
	// Last frame has tight height 4*22 = 88.
	if multiRes.Frames[2].Height != 4*CellHeight {
		t.Fatalf("last frame height = %d, want %d", multiRes.Frames[2].Height, 4*CellHeight)
	}

	// Invalid frame sizes rejected.
	for _, bad := range []int{256, 511, 2049, -100} {
		if _, err := NewEngine(Options{FrameSize: bad}); !errors.Is(err, ErrInvalidFrameSize) {
			t.Errorf("FrameSize=%d: got err=%v, want ErrInvalidFrameSize", bad, err)
		}
	}
}

func TestEngineConcurrentPackRaceSafe(t *testing.T) {
	t.Parallel()

	opts := Options{FrameSize: 512, Force: true}
	probeEng, err := NewEngine(opts)
	if err != nil {
		t.Fatalf("NewEngine() error: %v", err)
	}
	if !probeEng.fallback.HasGlyph('한') {
		opts.FontPath = writeSyntheticHangulTTF(t, []rune("한글테스트가나다라마바사한국어데이터"))
	}

	eng, err := NewEngine(opts)
	if err != nil {
		t.Fatalf("NewEngine() error: %v", err)
	}

	const workers = 16
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			res, err := eng.PackSegments([]Segment{
				{Text: "Worker ASCII 0123456789 한글 테스트 가나다라마바사\n", Dim: false},
				{Text: "dim output line 한국어 데이터\n", Dim: true},
			})
			if err != nil {
				errs <- err
				return
			}
			if len(res.Frames) == 0 || len(res.Frames[0].PNG) == 0 {
				errs <- errors.New("empty frame produced under concurrency")
			}
		}(i)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent PackSegments failed: %v", err)
	}
}

// writeSyntheticHangulTTF writes a minimal valid TrueType font containing a square
// visible glyph mapped to every BMP rune in runes so OpenType fallback tests run
// deterministically even on headless CI runners without installed CJK system fonts.
func writeSyntheticHangulTTF(t *testing.T, runes []rune) string {
	t.Helper()

	seen := make(map[uint16]struct{}, len(runes))
	codes := make([]uint16, 0, len(runes))
	for _, r := range runes {
		if r <= 0 || r >= 0xFFFF {
			continue
		}
		c := uint16(r)
		if _, ok := seen[c]; !ok {
			seen[c] = struct{}{}
			codes = append(codes, c)
		}
	}
	sort.Slice(codes, func(i, j int) bool { return codes[i] < codes[j] })

	// glyf: glyph 0 (.notdef) empty; glyph 1 = 1 clockwise square contour (100,100)-(900,900).
	var glyfBuf bytes.Buffer
	_ = binary.Write(&glyfBuf, binary.BigEndian, int16(1))   // numberOfContours
	_ = binary.Write(&glyfBuf, binary.BigEndian, int16(100)) // xMin
	_ = binary.Write(&glyfBuf, binary.BigEndian, int16(100)) // yMin
	_ = binary.Write(&glyfBuf, binary.BigEndian, int16(900)) // xMax
	_ = binary.Write(&glyfBuf, binary.BigEndian, int16(900)) // yMax
	_ = binary.Write(&glyfBuf, binary.BigEndian, uint16(3))  // endPtsOfContours[0]
	_ = binary.Write(&glyfBuf, binary.BigEndian, uint16(0))  // instructionLength
	glyfBuf.Write([]byte{0x01, 0x01, 0x01, 0x01})            // 4 on-curve points, int16 deltas
	for _, dx := range []int16{100, 0, 800, 0} {
		_ = binary.Write(&glyfBuf, binary.BigEndian, dx)
	}
	for _, dy := range []int16{100, 800, 0, -800} {
		_ = binary.Write(&glyfBuf, binary.BigEndian, dy)
	}
	for glyfBuf.Len()%4 != 0 {
		glyfBuf.WriteByte(0)
	}
	glyf := glyfBuf.Bytes()

	// loca (indexToLocFormat = 1, 3 uint32 offsets for 2 glyphs).
	loca := make([]byte, 12)
	binary.BigEndian.PutUint32(loca[0:4], 0)
	binary.BigEndian.PutUint32(loca[4:8], 0)
	binary.BigEndian.PutUint32(loca[8:12], uint32(len(glyf)))

	// cmap (format 4, Unicode BMP platformID=3 encodingID=1).
	segCount := len(codes) + 1
	segCountX2 := uint16(segCount * 2)
	pow2 := 1
	entrySel := 0
	for pow2*2 <= segCount {
		pow2 *= 2
		entrySel++
	}
	searchRange := uint16(pow2 * 2)
	rangeShift := segCountX2 - searchRange
	subtableLen := uint16(16 + segCount*8)

	var cmapBuf bytes.Buffer
	_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(0)) // version
	_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(1)) // numTables
	_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(3)) // platformID = Windows
	_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(1)) // encodingID = Unicode BMP
	_ = binary.Write(&cmapBuf, binary.BigEndian, uint32(12))
	_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(4)) // format 4
	_ = binary.Write(&cmapBuf, binary.BigEndian, subtableLen)
	_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(0)) // language
	_ = binary.Write(&cmapBuf, binary.BigEndian, segCountX2)
	_ = binary.Write(&cmapBuf, binary.BigEndian, searchRange)
	_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(entrySel))
	_ = binary.Write(&cmapBuf, binary.BigEndian, rangeShift)
	for _, c := range codes {
		_ = binary.Write(&cmapBuf, binary.BigEndian, c) // endCode
	}
	_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(0xFFFF))
	_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(0)) // reservedPad
	for _, c := range codes {
		_ = binary.Write(&cmapBuf, binary.BigEndian, c) // startCode
	}
	_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(0xFFFF))
	for _, c := range codes {
		_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(1-int(c))) // idDelta -> glyph 1
	}
	_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(1))
	for i := 0; i < segCount; i++ {
		_ = binary.Write(&cmapBuf, binary.BigEndian, uint16(0)) // idRangeOffset
	}
	cmap := cmapBuf.Bytes()

	// head (54 bytes).
	head := make([]byte, 54)
	binary.BigEndian.PutUint32(head[0:4], 0x00010000)
	binary.BigEndian.PutUint32(head[4:8], 0x00010000)
	binary.BigEndian.PutUint32(head[12:16], 0x5F0F3CF5)
	binary.BigEndian.PutUint16(head[18:20], 1000) // unitsPerEm
	binary.BigEndian.PutUint16(head[36:38], 100)  // xMin
	binary.BigEndian.PutUint16(head[38:40], 100)  // yMin
	binary.BigEndian.PutUint16(head[40:42], 900)  // xMax
	binary.BigEndian.PutUint16(head[42:44], 900)  // yMax
	binary.BigEndian.PutUint16(head[46:48], 8)    // lowestRecPPEM
	binary.BigEndian.PutUint16(head[48:50], 2)    // fontDirectionHint
	binary.BigEndian.PutUint16(head[50:52], 1)    // indexToLocFormat (long)

	// hhea (36 bytes).
	hhea := make([]byte, 36)
	binary.BigEndian.PutUint32(hhea[0:4], 0x00010000)
	binary.BigEndian.PutUint16(hhea[4:6], uint16(880))
	hheaDesc := int16(-120)
	binary.BigEndian.PutUint16(hhea[6:8], uint16(hheaDesc))
	binary.BigEndian.PutUint16(hhea[10:12], 1000) // advanceWidthMax
	binary.BigEndian.PutUint16(hhea[34:36], 2)    // numberOfHMetrics

	// hmtx (8 bytes for 2 glyphs).
	hmtx := make([]byte, 8)
	binary.BigEndian.PutUint16(hmtx[0:2], 1000)
	binary.BigEndian.PutUint16(hmtx[2:4], 0)
	binary.BigEndian.PutUint16(hmtx[4:6], 1000)
	binary.BigEndian.PutUint16(hmtx[6:8], 100)

	// maxp (32 bytes, TrueType v1.0).
	maxp := make([]byte, 32)
	binary.BigEndian.PutUint32(maxp[0:4], 0x00010000)
	binary.BigEndian.PutUint16(maxp[4:6], 2) // numGlyphs
	binary.BigEndian.PutUint16(maxp[6:8], 4) // maxPoints
	binary.BigEndian.PutUint16(maxp[8:10], 1)

	// OS/2 (96 bytes, version 4).
	os2 := make([]byte, 96)
	binary.BigEndian.PutUint16(os2[0:2], 4)
	binary.BigEndian.PutUint16(os2[2:4], 1000)
	binary.BigEndian.PutUint16(os2[4:6], 400)
	binary.BigEndian.PutUint16(os2[6:8], 5)
	binary.BigEndian.PutUint16(os2[68:70], uint16(880))
	binary.BigEndian.PutUint16(os2[70:72], uint16(hheaDesc))
	binary.BigEndian.PutUint16(os2[74:76], 880)
	binary.BigEndian.PutUint16(os2[76:78], 120)
	binary.BigEndian.PutUint16(os2[86:88], 500)
	binary.BigEndian.PutUint16(os2[88:90], 700)

	// name (6 bytes, empty) and post (32 bytes, format 3.0).
	nameTbl := make([]byte, 6)
	binary.BigEndian.PutUint16(nameTbl[4:6], 6)
	post := make([]byte, 32)
	binary.BigEndian.PutUint32(post[0:4], 0x00030000)

	type sfntTable struct {
		tag  string
		data []byte
	}
	tables := []sfntTable{
		{"OS/2", os2},
		{"cmap", cmap},
		{"glyf", glyf},
		{"head", head},
		{"hhea", hhea},
		{"hmtx", hmtx},
		{"loca", loca},
		{"maxp", maxp},
		{"name", nameTbl},
		{"post", post},
	}

	checksum := func(b []byte) uint32 {
		var sum uint32
		for i := 0; i < len(b); i += 4 {
			var word uint32
			for j := 0; j < 4 && i+j < len(b); j++ {
				word |= uint32(b[i+j]) << (24 - 8*j)
			}
			sum += word
		}
		return sum
	}

	numTables := len(tables)
	tPow2 := 1
	tEntrySel := 0
	for tPow2*2 <= numTables {
		tPow2 *= 2
		tEntrySel++
	}
	headerSize := 12 + numTables*16
	var out bytes.Buffer
	_ = binary.Write(&out, binary.BigEndian, uint32(0x00010000))
	_ = binary.Write(&out, binary.BigEndian, uint16(numTables))
	_ = binary.Write(&out, binary.BigEndian, uint16(tPow2*16))
	_ = binary.Write(&out, binary.BigEndian, uint16(tEntrySel))
	_ = binary.Write(&out, binary.BigEndian, uint16(numTables*16-tPow2*16))

	offset := headerSize
	headOffset := 0
	for _, tbl := range tables {
		if tbl.tag == "head" {
			headOffset = offset
		}
		out.WriteString(tbl.tag)
		_ = binary.Write(&out, binary.BigEndian, checksum(tbl.data))
		_ = binary.Write(&out, binary.BigEndian, uint32(offset))
		_ = binary.Write(&out, binary.BigEndian, uint32(len(tbl.data)))
		offset += (len(tbl.data) + 3) &^ 3
	}
	for _, tbl := range tables {
		out.Write(tbl.data)
		for out.Len()%4 != 0 {
			out.WriteByte(0)
		}
	}

	fontBytes := out.Bytes()
	adj := uint32(0xB1B0AFBA) - checksum(fontBytes)
	binary.BigEndian.PutUint32(fontBytes[headOffset+8:headOffset+12], adj)

	fontPath := filepath.Join(t.TempDir(), "synthetic-hangul.ttf")
	if err := os.WriteFile(fontPath, fontBytes, 0o600); err != nil {
		t.Fatalf("write synthetic ttf: %v", err)
	}
	return fontPath
}
