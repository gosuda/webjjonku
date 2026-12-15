package snapcompact

import (
	"bytes"
	"testing"
)

func TestDefaultFontEmbedded8x13(t *testing.T) {
	t.Parallel()

	f, err := DefaultFont()
	if err != nil {
		t.Fatalf("DefaultFont() error: %v", err)
	}

	checkFontMetrics(t, f)
	checkZeroGlyph(t, f)

	// Verify indentation markers exist in 8x13.bdf.
	for _, r := range []rune{indentTabGlyph, indentSpaceGlyph, '?'} {
		if !f.HasGlyph(r) {
			t.Errorf("embedded 8x13.bdf missing expected glyph U+%04X", r)
		}
	}
}

func checkFontMetrics(t *testing.T, f *BDFFont) {
	t.Helper()

	if f.DeclaredChars != 3703 {
		t.Fatalf("DeclaredChars = %d, want 3703", f.DeclaredChars)
	}
	if len(f.Glyphs) != 3703 {
		t.Fatalf("len(Glyphs) = %d, want 3703", len(f.Glyphs))
	}
	if f.BBoxWidth != 8 || f.BBoxHeight != 13 || f.BBoxXOff != 0 || f.BBoxYOff != -2 {
		t.Fatalf("FONTBOUNDINGBOX = (%d,%d,%d,%d), want (8,13,0,-2)", f.BBoxWidth, f.BBoxHeight, f.BBoxXOff, f.BBoxYOff)
	}
	if f.Ascent != 11 || f.Descent != 2 {
		t.Fatalf("Ascent/Descent = (%d,%d), want (11,2)", f.Ascent, f.Descent)
	}
}

func checkZeroGlyph(t *testing.T, f *BDFFont) {
	t.Helper()

	// Verify slashed zero '0' (U+0030) has exact bitmap rows and is distinct from 'O' (U+004F).
	zero, ok := f.Glyph('0')
	if !ok {
		t.Fatal("missing glyph '0' (U+0030)")
	}
	wantZero := []byte{0x00, 0x00, 0x18, 0x24, 0x42, 0x4A, 0x52, 0x62, 0x42, 0x24, 0x18, 0x00, 0x00}
	if !bytes.Equal(zero.Bitmap, wantZero) {
		t.Fatalf("glyph '0' bitmap = % X, want % X", zero.Bitmap, wantZero)
	}

	capO, ok := f.Glyph('O')
	if !ok {
		t.Fatal("missing glyph 'O' (U+004F)")
	}
	if bytes.Equal(zero.Bitmap, capO.Bitmap) {
		t.Fatal("glyph '0' bitmap must be distinct from glyph 'O'")
	}
}

func TestParseBDFErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		data string
	}{
		{name: "empty", data: ""},
		{name: "no_glyphs", data: "STARTFONT 2.1\nFONTBOUNDINGBOX 8 13 0 -2\nCHARS 0\nENDFONT\n"},
		{name: "truncated_bitmap", data: "FONTBOUNDINGBOX 8 2 0 0\nCHARS 1\nSTARTCHAR a\nENCODING 97\nBBX 8 2 0 0\nBITMAP\nFF\nENDCHAR\n"},
		{name: "invalid_hex", data: "FONTBOUNDINGBOX 8 1 0 0\nCHARS 1\nSTARTCHAR a\nENCODING 97\nBBX 8 1 0 0\nBITMAP\nZZ\nENDCHAR\n"},
		{name: "unterminated_char", data: "FONTBOUNDINGBOX 8 1 0 0\nCHARS 1\nSTARTCHAR a\nENCODING 97\nBBX 8 1 0 0\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseBDF([]byte(tc.data)); err == nil {
				t.Fatalf("ParseBDF(%s) unexpectedly succeeded", tc.name)
			}
		})
	}
}
