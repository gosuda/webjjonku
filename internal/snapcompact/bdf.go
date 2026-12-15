package snapcompact

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
)

// Public Domain 8x13 bitmap font.
//
//go:embed fonts/8x13.bdf
var embeddedBDF []byte

// BDFGlyph holds a single decoded bitmap glyph from a BDF font file.
type BDFGlyph struct {
	Encoding rune
	Width    int
	Height   int
	XOff     int
	YOff     int
	RowBytes int
	Bitmap   []byte
}

// BDFFont holds font-level metrics and decoded glyphs parsed from a BDF asset.
type BDFFont struct {
	BBoxWidth     int
	BBoxHeight    int
	BBoxXOff      int
	BBoxYOff      int
	Ascent        int
	Descent       int
	DeclaredChars int
	Glyphs        map[rune]BDFGlyph
}

var defaultFontOnce = sync.OnceValues(func() (*BDFFont, error) {
	return ParseBDF(embeddedBDF)
})

// DefaultFont returns the lazily parsed embedded 8x13 bitmap font.
// The returned BDFFont is immutable and safe for concurrent reads.
func DefaultFont() (*BDFFont, error) {
	return defaultFontOnce()
}

// Glyph returns the glyph for rune r if present in the font.
func (f *BDFFont) Glyph(r rune) (BDFGlyph, bool) {
	if f == nil {
		return BDFGlyph{}, false
	}
	g, ok := f.Glyphs[r]
	return g, ok
}

// HasGlyph reports whether rune r exists in the bitmap font.
func (f *BDFFont) HasGlyph(r rune) bool {
	if f == nil {
		return false
	}
	_, ok := f.Glyphs[r]
	return ok
}

const (
	bdfFontPhase = iota
	bdfGlyphPhase
	bdfBitmapPhase
)

type bdfParser struct {
	font    *BDFFont
	cur     BDFGlyph
	phase   int
	encoded bool
	hasBBX  bool
	rowIdx  int
	lineNum int
}

// ParseBDF parses a Glyph Bitmap Distribution Format (BDF) byte stream into a BDFFont.
func ParseBDF(data []byte) (*BDFFont, error) {
	if len(data) == 0 {
		return nil, errors.New("bdf data is empty")
	}
	font := &BDFFont{
		Glyphs: make(map[rune]BDFGlyph),
	}
	p := &bdfParser{font: font}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	// Allow long comment/property lines safely.
	scanner.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	for scanner.Scan() {
		p.lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if err := p.handleLine(line); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan bdf: %w", err)
	}
	if err := p.finish(); err != nil {
		return nil, err
	}
	return font, nil
}

func (p *bdfParser) finish() error {
	if p.phase != bdfFontPhase {
		return errors.New("bdf ended inside unterminated STARTCHAR block")
	}
	if len(p.font.Glyphs) == 0 {
		return errors.New("bdf contains no encoded glyphs")
	}
	if p.font.Ascent == 0 && p.font.BBoxHeight > 0 {
		p.font.Ascent = p.font.BBoxHeight + p.font.BBoxYOff
	}
	if p.font.Descent == 0 && p.font.BBoxYOff < 0 {
		p.font.Descent = -p.font.BBoxYOff
	}
	return nil
}

func (p *bdfParser) handleLine(text string) error {
	if p.phase == bdfFontPhase {
		if strings.HasPrefix(text, "STARTCHAR") {
			p.startGlyph()
			return nil
		}
		return parseBDFHeaderLine(p.font, text, p.lineNum)
	}
	if text == "ENDCHAR" {
		return p.endGlyph()
	}
	if p.phase == bdfBitmapPhase {
		return p.bitmapRow(text)
	}
	return p.glyphLine(text)
}

func (p *bdfParser) startGlyph() {
	p.phase = bdfGlyphPhase
	p.encoded = false
	p.hasBBX = false
	p.cur = BDFGlyph{
		Width:  p.font.BBoxWidth,
		Height: p.font.BBoxHeight,
		XOff:   p.font.BBoxXOff,
		YOff:   p.font.BBoxYOff,
	}
}

func (p *bdfParser) endGlyph() error {
	if p.phase == bdfBitmapPhase && p.rowIdx != p.cur.Height {
		return fmt.Errorf("bdf line %d: glyph U+%04X bitmap truncated (got %d rows, want %d)", p.lineNum, p.cur.Encoding, p.rowIdx, p.cur.Height)
	}
	if p.phase == bdfBitmapPhase && p.encoded {
		p.font.Glyphs[p.cur.Encoding] = p.cur
	}
	p.phase = bdfFontPhase
	return nil
}

func (p *bdfParser) bitmapRow(text string) error {
	if p.rowIdx >= p.cur.Height {
		return fmt.Errorf("bdf line %d: glyph U+%04X has excess bitmap rows", p.lineNum, p.cur.Encoding)
	}
	row, err := decodeBDFHexRow(text, p.cur.RowBytes)
	if err != nil {
		return fmt.Errorf("bdf line %d: glyph U+%04X invalid bitmap row %q: %w", p.lineNum, p.cur.Encoding, text, err)
	}
	copy(p.cur.Bitmap[p.rowIdx*p.cur.RowBytes:(p.rowIdx+1)*p.cur.RowBytes], row)
	p.rowIdx++
	return nil
}

func (p *bdfParser) glyphLine(text string) error {
	switch {
	case strings.HasPrefix(text, "ENCODING "):
		return p.parseEncoding(text)
	case strings.HasPrefix(text, "BBX "):
		return p.parseBBX(text)
	case text == "BITMAP":
		return p.startBitmap()
	}
	return nil
}

func (p *bdfParser) parseEncoding(text string) error {
	fields := strings.Fields(text[len("ENCODING "):])
	if len(fields) == 0 {
		return fmt.Errorf("bdf line %d: missing ENCODING value", p.lineNum)
	}
	enc, err := strconv.Atoi(fields[0])
	if err != nil {
		return fmt.Errorf("bdf line %d: parse ENCODING: %w", p.lineNum, err)
	}
	p.cur.Encoding = rune(enc)
	p.encoded = p.cur.Encoding >= 0
	return nil
}

func (p *bdfParser) parseBBX(text string) error {
	vals, err := parseInts(text[len("BBX "):], 4)
	if err != nil {
		return fmt.Errorf("bdf line %d: parse BBX: %w", p.lineNum, err)
	}
	if vals[0] < 0 || vals[1] < 0 {
		return fmt.Errorf("bdf line %d: negative BBX dimensions %v", p.lineNum, vals)
	}
	p.cur.Width, p.cur.Height, p.cur.XOff, p.cur.YOff = vals[0], vals[1], vals[2], vals[3]
	p.hasBBX = true
	return nil
}

func (p *bdfParser) startBitmap() error {
	if !p.hasBBX && (p.cur.Width <= 0 || p.cur.Height <= 0) {
		return fmt.Errorf("bdf line %d: BITMAP without valid BBX", p.lineNum)
	}
	p.cur.RowBytes = (p.cur.Width + 7) / 8
	p.cur.Bitmap = make([]byte, p.cur.Height*p.cur.RowBytes)
	p.rowIdx = 0
	p.phase = bdfBitmapPhase
	return nil
}

func parseBDFHeaderLine(font *BDFFont, line string, lineNum int) error {
	switch {
	case strings.HasPrefix(line, "FONTBOUNDINGBOX "):
		vals, err := parseInts(line[len("FONTBOUNDINGBOX "):], 4)
		if err != nil {
			return fmt.Errorf("bdf line %d: parse FONTBOUNDINGBOX: %w", lineNum, err)
		}
		font.BBoxWidth, font.BBoxHeight, font.BBoxXOff, font.BBoxYOff = vals[0], vals[1], vals[2], vals[3]
	case strings.HasPrefix(line, "FONT_ASCENT "):
		v, err := strconv.Atoi(strings.TrimSpace(line[len("FONT_ASCENT "):]))
		if err != nil {
			return fmt.Errorf("bdf line %d: parse FONT_ASCENT: %w", lineNum, err)
		}
		font.Ascent = v
	case strings.HasPrefix(line, "FONT_DESCENT "):
		v, err := strconv.Atoi(strings.TrimSpace(line[len("FONT_DESCENT "):]))
		if err != nil {
			return fmt.Errorf("bdf line %d: parse FONT_DESCENT: %w", lineNum, err)
		}
		font.Descent = v
	case strings.HasPrefix(line, "CHARS "):
		v, err := strconv.Atoi(strings.TrimSpace(line[len("CHARS "):]))
		if err != nil || v < 0 {
			return fmt.Errorf("bdf line %d: invalid CHARS header %q", lineNum, line)
		}
		font.DeclaredChars = v
		if v > len(font.Glyphs) {
			font.Glyphs = make(map[rune]BDFGlyph, v)
		}
	}
	return nil
}

func parseInts(s string, want int) ([]int, error) {
	fields := strings.Fields(s)
	if len(fields) < want {
		return nil, fmt.Errorf("expected %d integers, got %d", want, len(fields))
	}
	out := make([]int, want)
	for i := range want {
		v, err := strconv.Atoi(fields[i])
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func decodeBDFHexRow(s string, rowBytes int) ([]byte, error) {
	if rowBytes == 0 {
		return nil, nil
	}
	if len(s)%2 != 0 {
		s += "0"
	}
	decoded, err := hex.DecodeString(s)
	if err != nil {
		return nil, err
	}
	if len(decoded) < rowBytes {
		padded := make([]byte, rowBytes)
		copy(padded, decoded)
		return padded, nil
	}
	return decoded[:rowBytes], nil
}
