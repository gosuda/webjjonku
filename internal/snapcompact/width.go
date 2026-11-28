package snapcompact

// IsWide reports whether rune r occupies 2 cells in the fixed-width snapcompact grid
// (Hangul, CJK ideographs, Hiragana/Katakana, and fullwidth forms).
func IsWide(r rune) bool {
	return (r >= 0x1100 && r <= 0x115F) ||
		(r >= 0x2E80 && r <= 0x2EFF) ||
		(r >= 0x2F00 && r <= 0x2FDF) ||
		(r >= 0x3000 && r <= 0x303E) ||
		(r >= 0x3041 && r <= 0x33FF) ||
		(r >= 0x3400 && r <= 0x4DBF) ||
		(r >= 0x4E00 && r <= 0x9FFF) ||
		(r >= 0xA000 && r <= 0xA4CF) ||
		(r >= 0xAC00 && r <= 0xD7A3) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFE30 && r <= 0xFE4F) ||
		(r >= 0xFF00 && r <= 0xFF60) ||
		(r >= 0xFFE0 && r <= 0xFFE6) ||
		(r >= 0x20000 && r <= 0x2FFFD) ||
		(r >= 0x30000 && r <= 0x3FFFD)
}

// CellUnits returns the horizontal grid cell count (1 or 2) occupied by rune r.
func CellUnits(r rune) int {
	if IsWide(r) {
		return 2
	}
	return 1
}
