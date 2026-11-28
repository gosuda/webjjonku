package execmgr

import (
	"fmt"
	"sync"
	"unicode/utf8"
)

const (
	// PendingHeadBytes is the frozen head capacity of PendingBuffer (512 KiB).
	PendingHeadBytes = 512 * 1024
	// PendingTailBytes is the rolling tail capacity of PendingBuffer (512 KiB).
	PendingTailBytes = 512 * 1024
	// PendingMaxBytes is the combined 1 MiB cap of PendingBuffer.
	PendingMaxBytes = PendingHeadBytes + PendingTailBytes
)

// PendingBuffer is a concurrency-safe 1 MiB (512 KiB frozen head + 512 KiB rolling tail)
// output buffer that preserves UTF-8 rune boundaries when eliding middle bytes.
type PendingBuffer struct {
	mu           sync.Mutex // guards head, tailBuf, tailStart, tailLen, elidedBytes, totalBytes, eof
	headMax      int
	tailMax      int
	head         []byte
	tailBuf      []byte
	tailStart    int
	tailLen      int
	elidedBytes  int64
	totalBytes   int64
	eof          bool
	dataCh       chan struct{}
	eofCh        chan struct{}
	eofCloseOnce sync.Once
}

// NewDefaultPendingBuffer creates a PendingBuffer with the default 512 KiB head
// and 512 KiB rolling tail limits (1 MiB total).
func NewDefaultPendingBuffer() *PendingBuffer {
	return NewPendingBuffer(PendingHeadBytes, PendingTailBytes)
}

// NewPendingBuffer creates a PendingBuffer with custom head and tail byte caps.
// Non-positive caps fall back to PendingHeadBytes / PendingTailBytes.
func NewPendingBuffer(headMax, tailMax int) *PendingBuffer {
	if headMax <= 0 {
		headMax = PendingHeadBytes
	}
	if tailMax <= 0 {
		tailMax = PendingTailBytes
	}
	return &PendingBuffer{
		headMax: headMax,
		tailMax: tailMax,
		dataCh:  make(chan struct{}, 1),
		eofCh:   make(chan struct{}),
	}
}

// Write appends p into the frozen head buffer first, then into the rolling tail ring
// buffer once head reaches headMax, tracking elided middle bytes.
func (b *PendingBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	written := len(p)
	b.totalBytes += int64(written)
	rem := p

	if len(b.head) < b.headMax {
		need := b.headMax - len(b.head)
		if len(rem) <= need {
			b.head = append(b.head, rem...)
			rem = nil
		} else {
			b.head = append(b.head, rem[:need]...)
			rem = rem[need:]
		}
	}

	if len(rem) > 0 {
		b.writeTailLocked(rem)
	}

	select {
	case b.dataCh <- struct{}{}:
	default:
	}

	return written, nil
}

func (b *PendingBuffer) writeTailLocked(p []byte) {
	if b.tailMax <= 0 {
		b.elidedBytes += int64(len(p))
		return
	}
	if b.tailBuf == nil {
		b.tailBuf = make([]byte, b.tailMax)
	}
	if len(p) >= b.tailMax {
		b.elidedBytes += int64(b.tailLen) + int64(len(p)-b.tailMax)
		copy(b.tailBuf, p[len(p)-b.tailMax:])
		b.tailStart = 0
		b.tailLen = b.tailMax
		return
	}

	avail := b.tailMax - b.tailLen
	if len(p) > avail {
		overwrite := len(p) - avail
		b.elidedBytes += int64(overwrite)
		b.tailStart = (b.tailStart + overwrite) % b.tailMax
		b.tailLen -= overwrite
	}

	writePos := (b.tailStart + b.tailLen) % b.tailMax
	first := copy(b.tailBuf[writePos:], p)
	if first < len(p) {
		copy(b.tailBuf[0:], p[first:])
	}
	b.tailLen += len(p)
}

// CloseEOF marks the input stream closed and broadcasts EOF to all waiters.
func (b *PendingBuffer) CloseEOF() {
	b.mu.Lock()
	b.eof = true
	b.mu.Unlock()
	b.eofCloseOnce.Do(func() {
		close(b.eofCh)
	})
}

// IsEOF reports whether CloseEOF has been called.
func (b *PendingBuffer) IsEOF() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.eof
}

// HasData reports whether any undrained bytes are currently buffered.
func (b *PendingBuffer) HasData() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.head) > 0 || b.tailLen > 0 || b.elidedBytes > 0
}

// ElidedBytes returns the number of currently undrained elided middle bytes.
func (b *PendingBuffer) ElidedBytes() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.elidedBytes
}

// TotalBytes returns the cumulative number of bytes written to the buffer.
func (b *PendingBuffer) TotalBytes() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.totalBytes
}

// Notify returns a channel signaled whenever new bytes are written.
func (b *PendingBuffer) Notify() <-chan struct{} {
	return b.dataCh
}

// EOF returns a channel that closes when CloseEOF is called.
func (b *PendingBuffer) EOF() <-chan struct{} {
	return b.eofCh
}

// Drain removes and returns all currently buffered output as a UTF-8 boundary-safe
// string along with the total elided middle byte count. When mid-stream (before EOF),
// any trailing incomplete UTF-8 rune sequence (up to 3 bytes) is retained for the
// next Drain so valid UTF-8 streams never split across drain calls.
func (b *PendingBuffer) Drain() (string, int64) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.head) == 0 && b.tailLen == 0 && b.elidedBytes == 0 {
		return "", 0
	}

	tailBytes := b.copyTailLocked()
	elided := b.elidedBytes
	isEOF := b.eof

	if elided == 0 {
		combined := make([]byte, 0, len(b.head)+len(tailBytes))
		combined = append(combined, b.head...)
		combined = append(combined, tailBytes...)

		b.resetLocked()

		if !isEOF {
			kept, rem := splitTrailingIncompleteUTF8(combined)
			if len(rem) > 0 {
				b.head = append(b.head, rem...)
				combined = kept
			}
		}
		return string(combined), 0
	}

	// Elision occurred: trim split UTF-8 rune at head end (floor) and tail start (ceil).
	headKept, headTrimmed := trimTrailingIncompleteUTF8(b.head)
	tailKept, tailTrimmed := trimLeadingContinuationUTF8(tailBytes)
	elided += int64(headTrimmed) + int64(tailTrimmed)

	var carry []byte
	if !isEOF {
		var rem []byte
		tailKept, rem = splitTrailingIncompleteUTF8(tailKept)
		if len(rem) > 0 {
			carry = append([]byte(nil), rem...)
		}
	}

	notice := fmt.Sprintf("\n[... %d bytes elided from middle of pending buffer ...]\n", elided)
	out := make([]byte, 0, len(headKept)+len(notice)+len(tailKept))
	out = append(out, headKept...)
	out = append(out, notice...)
	out = append(out, tailKept...)

	b.resetLocked()
	if len(carry) > 0 {
		b.head = append(b.head, carry...)
	}

	return string(out), elided
}

func (b *PendingBuffer) copyTailLocked() []byte {
	if b.tailLen == 0 {
		return nil
	}
	out := make([]byte, b.tailLen)
	first := copy(out, b.tailBuf[b.tailStart:min(b.tailStart+b.tailLen, b.tailMax)])
	if first < b.tailLen {
		copy(out[first:], b.tailBuf[:b.tailLen-first])
	}
	return out
}

func (b *PendingBuffer) resetLocked() {
	b.head = b.head[:0]
	b.tailStart = 0
	b.tailLen = 0
	b.elidedBytes = 0
}

func splitTrailingIncompleteUTF8(data []byte) (kept, rem []byte) {
	n := len(data)
	if n == 0 {
		return data, nil
	}
	start := n - 1
	for start > 0 && n-start < utf8.UTFMax && !utf8.RuneStart(data[start]) {
		start--
	}
	if utf8.RuneStart(data[start]) && !utf8.FullRune(data[start:]) {
		return data[:start], data[start:]
	}
	return data, nil
}

func trimTrailingIncompleteUTF8(data []byte) (kept []byte, trimmed int) {
	k, rem := splitTrailingIncompleteUTF8(data)
	return k, len(rem)
}

func trimLeadingContinuationUTF8(data []byte) (kept []byte, trimmed int) {
	i := 0
	for i < len(data) && i < utf8.UTFMax && !utf8.RuneStart(data[i]) {
		i++
	}
	return data[i:], i
}
