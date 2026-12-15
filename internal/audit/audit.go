package audit

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gosuda.org/webjjonku/internal/secretshield"
)

const (
	// DefaultMaxFileBytes is the default 10 MiB rotation ceiling for audit.jsonl.
	DefaultMaxFileBytes int64 = 10 * 1024 * 1024
	// DefaultMaxArchives is the default number of rotated archive files retained.
	DefaultMaxArchives = 5
	// DefaultRingSize is the default in-memory recent-event ring capacity.
	DefaultRingSize = 100
	// DefaultSubBuffer is the default per-subscriber SSE channel buffer length.
	DefaultSubBuffer = 64
	// DefaultFileName is the default audit log filename inside configDir.
	DefaultFileName = "audit.jsonl"
)

// Event represents a single structured audit record persisted to JSONL and
// streamed to Studio SSE subscribers.
type Event struct {
	Timestamp  time.Time      `json:"timestamp"`
	CallID     string         `json:"callId,omitempty"`
	ChatID     string         `json:"chatId,omitempty"`
	Category   string         `json:"category,omitempty"`
	Tool       string         `json:"tool,omitempty"`
	Action     string         `json:"action,omitempty"`
	Status     string         `json:"status,omitempty"`
	Workspace  string         `json:"workspace,omitempty"`
	Summary    string         `json:"summary,omitempty"`
	Error      string         `json:"error,omitempty"`
	DurationMs int64          `json:"durationMs,omitempty"`
	Metadata   map[string]any `json:"metadata,omitempty"`
}

type options struct {
	maxFileBytes int64
	maxArchives  int
	ringSize     int
	subBuffer    int
	fileName     string
}

// Option configures a Logger constructed by NewLogger.
type Option func(*options)

// WithMaxFileBytes overrides the rotation size threshold in bytes.
func WithMaxFileBytes(n int64) Option {
	return func(o *options) {
		if n > 0 {
			o.maxFileBytes = n
		}
	}
}

// WithMaxArchives overrides the maximum number of rotated archive files kept.
func WithMaxArchives(n int) Option {
	return func(o *options) {
		if n >= 0 {
			o.maxArchives = n
		}
	}
}

// WithRingSize overrides the in-memory recent-event ring buffer capacity.
func WithRingSize(n int) Option {
	return func(o *options) {
		if n > 0 {
			o.ringSize = n
		}
	}
}

// WithSubBuffer overrides the buffer size of each Subscribe channel.
func WithSubBuffer(n int) Option {
	return func(o *options) {
		if n > 0 {
			o.subBuffer = n
		}
	}
}

// WithFileName overrides the audit JSONL filename (must be a bare filename).
func WithFileName(name string) Option {
	return func(o *options) {
		if name != "" {
			o.fileName = name
		}
	}
}

// Logger writes secret-redacted JSONL audit events with rotation, retains a
// bounded recent ring buffer, and fans out events non-blockingly to subscribers.
type Logger struct {
	mu sync.Mutex // guards all mutable fields below

	filePath     string
	maxFileBytes int64
	maxArchives  int
	subBuffer    int

	file     *os.File
	fileSize int64
	closed   bool
	lastErr  error

	ring      []Event
	ringHead  int // next write index
	ringCount int // valid entries (0..len(ring))

	nextSubID uint64
	subs      map[uint64]chan Event
}

// NewLogger creates a rotated JSONL audit logger under configDir.
func NewLogger(configDir string, opts ...Option) (*Logger, error) {
	if strings.TrimSpace(configDir) == "" {
		return nil, errors.New("audit config directory is empty")
	}

	cfg := options{
		maxFileBytes: DefaultMaxFileBytes,
		maxArchives:  DefaultMaxArchives,
		ringSize:     DefaultRingSize,
		subBuffer:    DefaultSubBuffer,
		fileName:     DefaultFileName,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	if filepath.Base(cfg.fileName) != cfg.fileName || cfg.fileName == "." || cfg.fileName == ".." {
		return nil, fmt.Errorf("invalid audit filename %q", cfg.fileName)
	}

	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("create audit directory %q: %w", configDir, err)
	}

	filePath := filepath.Join(configDir, cfg.fileName)
	f, size, err := openAuditFile(filePath)
	if err != nil {
		return nil, err
	}

	return &Logger{
		filePath:     filePath,
		maxFileBytes: cfg.maxFileBytes,
		maxArchives:  cfg.maxArchives,
		subBuffer:    cfg.subBuffer,
		file:         f,
		fileSize:     size,
		ring:         make([]Event, cfg.ringSize),
		subs:         make(map[uint64]chan Event),
	}, nil
}

// Record redacts secrets from ev, persists it as a JSONL line (rotating when
// needed), stores it in the recent ring buffer, and broadcasts it non-blockingly
// to all subscribers. Disk I/O errors are recorded internally and never panic.
func (l *Logger) Record(ev Event) {
	ev = maskEvent(ev)

	line, marshalErr := encodeEvent(ev)

	l.mu.Lock()
	defer l.mu.Unlock()

	l.addRingLocked(ev)
	l.persistLocked(line, marshalErr)
	l.broadcastLocked(ev)
}

// Recent returns up to limit most recent events in chronological order
// (oldest to newest). When limit <= 0, all retained events are returned.
func (l *Logger) Recent(limit int) []Event {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.ringCount == 0 {
		return nil
	}
	n := l.ringCount
	if limit > 0 && limit < n {
		n = limit
	}

	out := make([]Event, n)
	ringCap := len(l.ring)
	oldestIdx := (l.ringHead - l.ringCount + ringCap) % ringCap
	startOffset := l.ringCount - n
	for i := 0; i < n; i++ {
		idx := (oldestIdx + startOffset + i) % ringCap
		out[i] = cloneEvent(l.ring[idx])
	}
	return out
}

// Subscribe registers a live event stream and returns the read-only channel
// along with an idempotent unsubscribe function.
func (l *Logger) Subscribe() (<-chan Event, func()) {
	l.mu.Lock()
	defer l.mu.Unlock()

	ch := make(chan Event, l.subBuffer)
	if l.closed {
		close(ch)
		return ch, func() {}
	}

	l.nextSubID++
	id := l.nextSubID
	l.subs[id] = ch

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			l.mu.Lock()
			defer l.mu.Unlock()
			if c, ok := l.subs[id]; ok {
				delete(l.subs, id)
				close(c)
			}
		})
	}
	return ch, unsub
}

// Close closes the underlying audit file and all active subscriber channels.
// Calling Close multiple times is safe and idempotent.
func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		return nil
	}
	l.closed = true

	for id, ch := range l.subs {
		delete(l.subs, id)
		close(ch)
	}

	if l.file != nil {
		err := l.file.Close()
		l.file = nil
		return err
	}
	return nil
}

// LastError returns the most recent disk persistence error encountered by Record.
func (l *Logger) LastError() error {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.lastErr
}

func maskEvent(ev Event) Event {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	ev.Summary, _ = secretshield.MaskString(ev.Summary)
	ev.Error, _ = secretshield.MaskString(ev.Error)
	if ev.Metadata != nil {
		masked, _ := secretshield.MaskJSONValue(ev.Metadata)
		if m, ok := masked.(map[string]any); ok {
			ev.Metadata = m
		}
	}
	return ev
}

func encodeEvent(ev Event) ([]byte, error) {
	line, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

func (l *Logger) addRingLocked(ev Event) {
	l.ring[l.ringHead] = ev
	l.ringHead = (l.ringHead + 1) % len(l.ring)
	if l.ringCount < len(l.ring) {
		l.ringCount++
	}
}

func (l *Logger) persistLocked(line []byte, marshalErr error) {
	if !l.closed && marshalErr == nil {
		l.writeLineLocked(line)
	} else if marshalErr != nil {
		l.lastErr = marshalErr
	}
}

func (l *Logger) broadcastLocked(ev Event) {
	for _, ch := range l.subs {
		offerEvent(ch, cloneEvent(ev))
	}
}

func offerEvent(ch chan Event, ev Event) {
	select {
	case ch <- ev:
	default:
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- ev:
		default:
		}
	}
}

func (l *Logger) writeLineLocked(line []byte) {
	if l.file == nil {
		f, size, err := openAuditFile(l.filePath)
		if err != nil {
			l.lastErr = err
			return
		}
		l.file = f
		l.fileSize = size
	}

	if l.maxFileBytes > 0 && l.fileSize > 0 && l.fileSize+int64(len(line)) > l.maxFileBytes {
		if err := l.rotateLocked(); err != nil {
			l.lastErr = err
			return
		}
	}

	n, err := l.file.Write(line)
	if err != nil {
		l.lastErr = err
		_ = l.file.Close()
		l.file = nil
		return
	}
	l.fileSize += int64(n)
	l.lastErr = nil
}

func (l *Logger) rotateLocked() error {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
	l.fileSize = 0

	if l.maxArchives <= 0 {
		if err := os.Remove(l.filePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove rotated audit file: %w", err)
		}
	} else {
		oldest := fmt.Sprintf("%s.%d", l.filePath, l.maxArchives)
		_ = os.Remove(oldest)

		for i := l.maxArchives - 1; i >= 1; i-- {
			src := fmt.Sprintf("%s.%d", l.filePath, i)
			dst := fmt.Sprintf("%s.%d", l.filePath, i+1)
			if err := os.Rename(src, dst); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("rotate audit archive %d: %w", i, err)
			}
		}

		firstArchive := fmt.Sprintf("%s.1", l.filePath)
		if err := os.Rename(l.filePath, firstArchive); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("rotate active audit file: %w", err)
		}
	}

	f, size, err := openAuditFile(l.filePath)
	if err != nil {
		return err
	}
	l.file = f
	l.fileSize = size
	return nil
}

func cloneEvent(ev Event) Event {
	if ev.Metadata != nil {
		cp := make(map[string]any, len(ev.Metadata))
		maps.Copy(cp, ev.Metadata)
		ev.Metadata = cp
	}
	return ev
}
