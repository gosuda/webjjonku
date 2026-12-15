package artifact

import (
	"bytes"
	"unicode/utf8"
)

const (
	tailTrimSlack   = 4 * 1024 * 1024 // 4 MiB lazy trim slack for rolling tail
	utf8Ellipsis    = "\u2026"        // 3-byte UTF-8 horizontal ellipsis
	utf8Replacement = "\uFFFD"        // 3-byte UTF-8 replacement character
)

// SinkResult summarizes the finalized inline and disk-capture state of an OutputSink.
type SinkResult struct {
	Inline          string
	InlineTruncated bool
	TotalBytes      int64
	TotalLines      int
	DroppedBytes    int64
	ExceedsInline   bool
}

// OutputSink is a streaming io.Writer that enforces inline byte, line, and
// 768-byte UTF-8 rune-safe column caps while retaining up to 16 MiB on-disk
// spill data (3 MiB head + 13 MiB rolling tail).
type OutputSink struct {
	inlineMaxBytes int
	inlineMaxLines int
	maxLineBytes   int
	headDiskBytes  int
	tailDiskBytes  int

	// Inline buffer state.
	inline           bytes.Buffer
	inlineLines      int
	lineBytes        int
	lineInlineStart  int
	skipToNewline    bool
	inlineTruncated  bool
	anyLineTruncated bool
	pendingUTF8      [utf8.UTFMax]byte
	pendingLen       int

	// Disk capture state (head verbatim + rolling tail).
	head         []byte
	tail         []byte
	totalBytes   int64
	droppedBytes int64
	totalLines   int
	lastByte     byte
	hasBytes     bool
	finished     bool
}

// NewOutputSink constructs an OutputSink with default WebJjonku MCP caps.
func NewOutputSink() *OutputSink {
	return &OutputSink{
		inlineMaxBytes: InlineMaxBytes,
		inlineMaxLines: InlineMaxLines,
		maxLineBytes:   MaxLineBytes,
		headDiskBytes:  HeadDiskBytes,
		tailDiskBytes:  TailDiskBytes,
	}
}

// Write ingests a chunk of command output into both the bounded inline buffer
// and the 16 MiB head+tail spill buffer.
func (s *OutputSink) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	s.captureDisk(p)
	s.captureInline(p)
	return len(p), nil
}

// Finish flushes any trailing incomplete UTF-8 bytes, performs the final rolling
// tail trim to TailDiskBytes, and returns the SinkResult summary.
func (s *OutputSink) Finish() SinkResult {
	if !s.finished {
		s.finished = true
		if s.pendingLen > 0 && !s.inlineTruncated && !s.skipToNewline {
			if s.inlineLines >= s.inlineMaxLines {
				s.inlineTruncated = true
			} else {
				s.appendInlineRune([]byte(utf8Replacement))
			}
		}
		s.pendingLen = 0
		s.trimTailFinal()
	}

	lines := s.totalLines
	if s.hasBytes && s.lastByte != '\n' {
		lines++
	}

	return SinkResult{
		Inline:          s.inline.String(),
		InlineTruncated: s.inlineTruncated || s.anyLineTruncated,
		TotalBytes:      s.totalBytes,
		TotalLines:      lines,
		DroppedBytes:    s.droppedBytes,
		ExceedsInline:   s.inlineTruncated || s.anyLineTruncated || s.totalBytes > int64(s.inlineMaxBytes) || lines > s.inlineMaxLines,
	}
}

// SpillTo persists the captured head+tail payload to store under sessionID.
func (s *OutputSink) SpillTo(store *Store, sessionID string) (ArtifactRef, error) {
	if !s.finished {
		s.Finish()
	}
	return store.SpillParts(sessionID, s.head, s.tail, s.totalBytes, s.droppedBytes)
}

func (s *OutputSink) captureDisk(p []byte) {
	s.totalBytes += int64(len(p))
	s.totalLines += bytes.Count(p, []byte{'\n'})
	s.lastByte = p[len(p)-1]
	s.hasBytes = true

	rem := p
	if len(s.head) < s.headDiskBytes {
		need := s.headDiskBytes - len(s.head)
		if len(rem) <= need {
			s.head = append(s.head, rem...)
			return
		}
		s.head = append(s.head, rem[:need]...)
		rem = rem[need:]
	}

	s.tail = append(s.tail, rem...)
	if len(s.tail) > s.tailDiskBytes+tailTrimSlack {
		excess := len(s.tail) - s.tailDiskBytes
		s.droppedBytes += int64(excess)
		copy(s.tail, s.tail[excess:])
		s.tail = s.tail[:s.tailDiskBytes]
	}
}

func (s *OutputSink) trimTailFinal() {
	if len(s.tail) > s.tailDiskBytes {
		excess := len(s.tail) - s.tailDiskBytes
		s.droppedBytes += int64(excess)
		copy(s.tail, s.tail[excess:])
		s.tail = s.tail[:s.tailDiskBytes]
	}
}

func (s *OutputSink) captureInline(p []byte) {
	if s.inlineTruncated {
		return
	}
	combined := s.combinedInput(p)
	for i := 0; i < len(combined); {
		if s.inlineTruncated {
			return
		}
		if s.inlineLines >= s.inlineMaxLines {
			s.inlineTruncated = true
			return
		}
		next, ok := s.captureInlineStep(combined, i)
		if !ok {
			return
		}
		i = next
	}
}

func (s *OutputSink) combinedInput(p []byte) []byte {
	if s.pendingLen == 0 {
		return p
	}
	combined := make([]byte, s.pendingLen+len(p))
	copy(combined, s.pendingUTF8[:s.pendingLen])
	copy(combined[s.pendingLen:], p)
	s.pendingLen = 0
	return combined
}

func (s *OutputSink) captureInlineStep(combined []byte, i int) (int, bool) {
	if s.skipToNewline {
		return s.skipInlineLine(combined, i)
	}
	if combined[i] == '\n' {
		s.lineBytes = 0
		s.appendInlineNewline()
		return i + 1, true
	}

	// Carry incomplete multi-byte UTF-8 rune across chunk boundaries.
	if !utf8.FullRune(combined[i:]) && len(combined)-i < utf8.UTFMax {
		s.pendingLen = copy(s.pendingUTF8[:], combined[i:])
		return i, false
	}

	outBytes, size := decodeInlineRune(combined[i:])
	if !s.appendInlineRune(outBytes) {
		return i, false
	}
	return i + size, true
}

func (s *OutputSink) skipInlineLine(combined []byte, i int) (int, bool) {
	nl := bytes.IndexByte(combined[i:], '\n')
	if nl < 0 {
		return i, false
	}
	s.skipToNewline = false
	s.lineBytes = 0
	s.appendInlineNewline()
	return i + nl + 1, true
}

func decodeInlineRune(b []byte) ([]byte, int) {
	r, size := utf8.DecodeRune(b)
	if size <= 0 {
		size = 1
	}
	outBytes := b[:size]
	if r == utf8.RuneError && size == 1 {
		outBytes = []byte(utf8Replacement)
	}
	return outBytes, size
}

func (s *OutputSink) appendInlineRune(outBytes []byte) bool {
	if s.inlineTruncated {
		return false
	}
	if s.maxLineBytes > 0 && s.lineBytes+len(outBytes) > s.maxLineBytes {
		s.triggerLineOverflow()
		return !s.inlineTruncated
	}
	if !s.appendInlineBytes(outBytes) {
		return false
	}
	s.lineBytes += len(outBytes)
	return true
}

func (s *OutputSink) triggerLineOverflow() {
	if s.inlineTruncated {
		return
	}
	s.skipToNewline = true
	s.anyLineTruncated = true

	if s.maxLineBytes < len(utf8Ellipsis) {
		// Cannot fit the 3-byte ellipsis within maxLineBytes; keep the valid
		// UTF-8 prefix already buffered (which is <= maxLineBytes).
		return
	}

	contentCap := s.maxLineBytes - len(utf8Ellipsis)
	curLine := s.inline.Bytes()[s.lineInlineStart:]
	cut := len(curLine)
	if cut > contentCap {
		cut = contentCap
		for cut > 0 && !utf8.RuneStart(curLine[cut]) {
			cut--
		}
	}

	// Ensure trimming plus appending utf8Ellipsis stays within inlineMaxBytes.
	// If the ellipsis would still exceed inlineMaxBytes, preserve the valid
	// UTF-8 prefix already buffered and stop inline capture.
	if s.lineInlineStart+cut+len(utf8Ellipsis) > s.inlineMaxBytes {
		s.inlineTruncated = true
		return
	}

	s.inline.Truncate(s.lineInlineStart + cut)
	s.inline.WriteString(utf8Ellipsis)
	s.lineBytes = cut + len(utf8Ellipsis)
}

func (s *OutputSink) appendInlineNewline() {
	if s.inlineTruncated {
		return
	}
	if s.inline.Len()+1 > s.inlineMaxBytes {
		s.inlineTruncated = true
		return
	}
	s.inline.WriteByte('\n')
	s.inlineLines++
	s.lineInlineStart = s.inline.Len()
}

func (s *OutputSink) appendInlineBytes(b []byte) bool {
	if s.inlineTruncated {
		return false
	}
	if s.inline.Len()+len(b) > s.inlineMaxBytes {
		s.inlineTruncated = true
		return false
	}
	s.inline.Write(b)
	return true
}
