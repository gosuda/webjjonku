package hashline

import (
	"encoding/binary"
	"fmt"
	"math/bits"
	"strings"
)

const (
	// DefaultMaxPaths is the default LRU cap on distinct tracked file paths.
	DefaultMaxPaths = 256
	// DefaultMaxVersionsPerPath is the default retained version cap per path.
	DefaultMaxVersionsPerPath = 4
	// DefaultMaxTotalBytes is the default total retained snapshot byte budget (64 MiB).
	DefaultMaxTotalBytes = 64 << 20

	// MaxSnapshotFileBytes is the cutoff above which only a tag is computed without retaining snapshot text (4 MiB).
	MaxSnapshotFileBytes = 4 << 20
	// MaxTaggedFileBytes is the cutoff above which no tag is computed (64 MiB).
	MaxTaggedFileBytes = 64 << 20

	// NoopHardLimit is the consecutive identical no-op count that triggers a hard STOP.
	NoopHardLimit = 3
	// MaxRetiredRanges is the maximum number of compressed seen-line intervals kept in the retired FIFO queue.
	MaxRetiredRanges = 64 * 1024
	// CarryMaxEdits is the Myers diff edit-distance cap used when carrying seen lines across versions.
	CarryMaxEdits = 1024

	// SeenLineRevealCap is the maximum number of unseen lines revealed inline on an unseen-anchor rejection.
	SeenLineRevealCap = 40
	// SeenLineRevealMaxColumns is the maximum rune width of any unseen line eligible for inline reveal.
	SeenLineRevealMaxColumns = 512

	// MaxExpandedRangeLines caps the line span of a single range operation.
	MaxExpandedRangeLines = 100_000
	// ResponseAddedRunContextLines is the head/tail context retained when collapsing long added runs in previews.
	ResponseAddedRunContextLines = 20
	// MismatchContextLines is the +/- line window shown around anchors in tag mismatch replies.
	MismatchContextLines = 2
)

const (
	xxh32Prime1 uint32 = 0x9E3779B1
	xxh32Prime2 uint32 = 0x85EBCA77
	xxh32Prime3 uint32 = 0xC2B2AE3D
	xxh32Prime4 uint32 = 0x27D4EB2F
	xxh32Prime5 uint32 = 0x165667B1

	xxh64Prime1 uint64 = 0x9E3779B185EBCA87
	xxh64Prime2 uint64 = 0xC2B2AE3D27D4EB4F
	xxh64Prime3 uint64 = 0x165667B19E3779F9
	xxh64Prime4 uint64 = 0x85EBCA77C2B2AE63
	xxh64Prime5 uint64 = 0x27D4EB2F165667C5
)

// xxh32 computes the standard 32-bit xxHash digest of data with the given seed.
func xxh32(data []byte, seed uint32) uint32 {
	n := len(data)
	var h32 uint32
	i := 0

	if n >= 16 {
		v1 := seed + xxh32Prime1 + xxh32Prime2
		v2 := seed + xxh32Prime2
		v3 := seed
		v4 := seed - xxh32Prime1

		limit := n - 16
		for i <= limit {
			v1 = xxh32Round(v1, binary.LittleEndian.Uint32(data[i:i+4]))
			v2 = xxh32Round(v2, binary.LittleEndian.Uint32(data[i+4:i+8]))
			v3 = xxh32Round(v3, binary.LittleEndian.Uint32(data[i+8:i+12]))
			v4 = xxh32Round(v4, binary.LittleEndian.Uint32(data[i+12:i+16]))
			i += 16
		}
		h32 = bits.RotateLeft32(v1, 1) + bits.RotateLeft32(v2, 7) +
			bits.RotateLeft32(v3, 12) + bits.RotateLeft32(v4, 18)
	} else {
		h32 = seed + xxh32Prime5
	}

	h32 += uint32(n)

	for i+4 <= n {
		h32 += binary.LittleEndian.Uint32(data[i:i+4]) * xxh32Prime3
		h32 = bits.RotateLeft32(h32, 17) * xxh32Prime4
		i += 4
	}
	for i < n {
		h32 += uint32(data[i]) * xxh32Prime5
		h32 = bits.RotateLeft32(h32, 11) * xxh32Prime1
		i++
	}

	h32 ^= h32 >> 15
	h32 *= xxh32Prime2
	h32 ^= h32 >> 13
	h32 *= xxh32Prime3
	h32 ^= h32 >> 16
	return h32
}

func xxh32Round(acc, input uint32) uint32 {
	acc += input * xxh32Prime2
	acc = bits.RotateLeft32(acc, 13)
	acc *= xxh32Prime1
	return acc
}

// xxh64 computes the standard 64-bit xxHash digest of data with the given seed.
func xxh64(data []byte, seed uint64) uint64 {
	n := len(data)
	var h64 uint64
	i := 0

	if n >= 32 {
		v1 := seed + xxh64Prime1 + xxh64Prime2
		v2 := seed + xxh64Prime2
		v3 := seed
		v4 := seed - xxh64Prime1

		limit := n - 32
		for i <= limit {
			v1 = xxh64Round(v1, binary.LittleEndian.Uint64(data[i:i+8]))
			v2 = xxh64Round(v2, binary.LittleEndian.Uint64(data[i+8:i+16]))
			v3 = xxh64Round(v3, binary.LittleEndian.Uint64(data[i+16:i+24]))
			v4 = xxh64Round(v4, binary.LittleEndian.Uint64(data[i+24:i+32]))
			i += 32
		}

		h64 = bits.RotateLeft64(v1, 1) + bits.RotateLeft64(v2, 7) +
			bits.RotateLeft64(v3, 12) + bits.RotateLeft64(v4, 18)
		h64 = xxh64MergeRound(h64, v1)
		h64 = xxh64MergeRound(h64, v2)
		h64 = xxh64MergeRound(h64, v3)
		h64 = xxh64MergeRound(h64, v4)
	} else {
		h64 = seed + xxh64Prime5
	}

	h64 += uint64(n)

	for i+8 <= n {
		k1 := xxh64Round(0, binary.LittleEndian.Uint64(data[i:i+8]))
		h64 ^= k1
		h64 = bits.RotateLeft64(h64, 27)*xxh64Prime1 + xxh64Prime4
		i += 8
	}
	if i+4 <= n {
		h64 ^= uint64(binary.LittleEndian.Uint32(data[i:i+4])) * xxh64Prime1
		h64 = bits.RotateLeft64(h64, 23)*xxh64Prime2 + xxh64Prime3
		i += 4
	}
	for i < n {
		h64 ^= uint64(data[i]) * xxh64Prime5
		h64 = bits.RotateLeft64(h64, 11) * xxh64Prime1
		i++
	}

	h64 ^= h64 >> 33
	h64 *= xxh64Prime2
	h64 ^= h64 >> 29
	h64 *= xxh64Prime3
	h64 ^= h64 >> 32
	return h64
}

func xxh64Round(acc, input uint64) uint64 {
	acc += input * xxh64Prime2
	acc = bits.RotateLeft64(acc, 31)
	acc *= xxh64Prime1
	return acc
}

func xxh64MergeRound(acc, val uint64) uint64 {
	val = xxh64Round(0, val)
	acc ^= val
	acc = acc*xxh64Prime1 + xxh64Prime4
	return acc
}

// FileHash computes the 4-character uppercase hex tag for text.
// It strips a leading UTF-8 BOM, normalizes CRLF to LF, trims trailing
// [' ', '\t', '\r'] from each LF-delimited line while preserving '\n',
// hashes with xxh32(seed=0), and formats the lower 16 bits as %04X.
func FileHash(text string) string {
	text = strings.TrimPrefix(text, "\xef\xbb\xbf")
	var buf []byte
	if len(text) > 0 {
		buf = make([]byte, 0, len(text))
	}

	start := 0
	for start < len(text) {
		nl := strings.IndexByte(text[start:], '\n')
		var line string
		hasNL := false
		if nl >= 0 {
			line = text[start : start+nl]
			hasNL = true
			start += nl + 1
		} else {
			line = text[start:]
			start = len(text)
		}
		end := len(line)
		for end > 0 {
			c := line[end-1]
			if c == ' ' || c == '\t' || c == '\r' {
				end--
			} else {
				break
			}
		}
		buf = append(buf, line[:end]...)
		if hasNL {
			buf = append(buf, '\n')
		}
	}

	digest := xxh32(buf, 0)
	return fmt.Sprintf("%04X", digest&0xFFFF)
}

// FileHashWithCutoff computes the tag for raw bytes while enforcing the 4 MiB
// snapshot cutoff and 64 MiB tagging cutoff.
func FileHashWithCutoff(data []byte) (tag string, canSnapshot bool) {
	if len(data) > MaxTaggedFileBytes {
		return "", false
	}
	tag = FileHash(string(data))
	if len(data) > MaxSnapshotFileBytes {
		return tag, false
	}
	return tag, true
}

// PayloadHash computes the 64-bit xxHash (seed=0) of text for no-op
// deduplication and retired provenance keying.
func PayloadHash(text string) uint64 {
	return xxh64([]byte(text), 0)
}

// lineCell pairs a logical line body (without terminator) with its original line ending.
type lineCell struct {
	text string
	eol  string // "\n", "\r\n", or "" (unterminated final line)
}

// textFormat captures original file encoding details so edits preserve BOM,
// per-line LF/CRLF endings, and trailing newline style when writing back to disk.
type textFormat struct {
	hasBOM     bool
	hasCRLF    bool
	defaultEOL string
	lineEOLs   []string
	trailingNL bool
	normalized string
	lines      []string
}

func parseTextFormat(raw string) textFormat {
	hasBOM := strings.HasPrefix(raw, "\xef\xbb\xbf")
	s := strings.TrimPrefix(raw, "\xef\xbb\xbf")
	if s == "" {
		return textFormat{
			hasBOM:     hasBOM,
			defaultEOL: "\n",
		}
	}

	var lines []string
	var lineEOLs []string
	var norm strings.Builder
	norm.Grow(len(s))

	lfCount := 0
	crlfCount := 0
	trailingNL := false
	start := 0

	for start < len(s) {
		nl := strings.IndexByte(s[start:], '\n')
		if nl < 0 {
			line := s[start:]
			lines = append(lines, line)
			lineEOLs = append(lineEOLs, "")
			norm.WriteString(line)
			trailingNL = false
			break
		}
		end := start + nl
		eol := "\n"
		if end > start && s[end-1] == '\r' {
			end--
			eol = "\r\n"
			crlfCount++
		} else {
			lfCount++
		}
		line := s[start:end]
		lines = append(lines, line)
		lineEOLs = append(lineEOLs, eol)
		norm.WriteString(line)
		norm.WriteByte('\n')
		start = start + nl + 1
		if start == len(s) {
			trailingNL = true
		}
	}

	defaultEOL := "\n"
	if crlfCount > lfCount {
		defaultEOL = "\r\n"
	}

	return textFormat{
		hasBOM:     hasBOM,
		hasCRLF:    crlfCount > 0,
		defaultEOL: defaultEOL,
		lineEOLs:   lineEOLs,
		trailingNL: trailingNL,
		normalized: norm.String(),
		lines:      lines,
	}
}

func splitNormalizedLines(s string) []string {
	if s == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(s, "\n")
	return strings.Split(trimmed, "\n")
}

func formatLines(lines []string, hasBOM, hasCRLF, trailingNL bool) string {
	var b strings.Builder
	if hasBOM {
		b.WriteString("\xef\xbb\xbf")
	}
	if len(lines) == 0 {
		return b.String()
	}
	sep := "\n"
	if hasCRLF {
		sep = "\r\n"
	}
	for i, line := range lines {
		if i > 0 {
			b.WriteString(sep)
		}
		b.WriteString(line)
	}
	if trailingNL {
		b.WriteString(sep)
	}
	return b.String()
}

func formatLineCells(cells []lineCell, hasBOM bool, defaultEOL string, trailingNL bool) string {
	var b strings.Builder
	if hasBOM {
		b.WriteString("\xef\xbb\xbf")
	}
	if len(cells) == 0 {
		return b.String()
	}
	if defaultEOL == "" {
		defaultEOL = "\n"
	}
	for i, cell := range cells {
		b.WriteString(cell.text)
		isLast := i == len(cells)-1
		if !isLast {
			eol := cell.eol
			if eol == "" {
				eol = defaultEOL
			}
			b.WriteString(eol)
			continue
		}
		if trailingNL {
			eol := cell.eol
			if eol == "" {
				eol = defaultEOL
			}
			b.WriteString(eol)
		}
	}
	return b.String()
}

func cellsToLines(cells []lineCell) []string {
	if len(cells) == 0 {
		return nil
	}
	out := make([]string, len(cells))
	for i, c := range cells {
		out[i] = c.text
	}
	return out
}
