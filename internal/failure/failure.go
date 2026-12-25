package failure

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/sharedfile"
)

// Class identifies the closed set of internal product failure categories.
// Ordinary tool errors (missing files, invalid arguments, tag mismatches,
// policy refusals, nonzero command exits, cancellations) are NOT failures.
type Class string

const (
	ClassPanic        Class = "panic"
	ClassToolInternal Class = "tool_internal"
	ClassRelay        Class = "relay"
	ClassAuth         Class = "auth"
	ClassRuntime      Class = "runtime"
)

const (
	SchemaVersion       = 1
	DefaultFileName     = "failures.jsonl"
	DefaultMaxFileBytes = int64(2 * 1024 * 1024) // 2 MiB
	DefaultMaxArchives  = 3
	DefaultRingSize     = 100
	DefaultListLimit    = 50
	MaxListLimit        = 100

	MaxErrorBytes      = 4096
	MaxArgsBytes       = 2048
	MaxDetailBytes     = 2048
	MaxRawInputBytes   = 1 << 20 // 1 MiB ceiling before bounding
	MaxStackFrames     = 16
	MaxFrameFieldBytes = 256
)

var (
	// ErrNotFound is returned when a requested failure ID does not exist.
	ErrNotFound = errors.New("failure: record not found")
	// ErrInvalidID is returned when an ID is not 32 lowercase hex digits.
	ErrInvalidID = errors.New("failure: id must be 32 lowercase hex digits")
)

// ValidClass reports whether c is one of the defined product failure classes.
func ValidClass(c Class) bool {
	switch c {
	case ClassPanic, ClassToolInternal, ClassRelay, ClassAuth, ClassRuntime:
		return true
	default:
		return false
	}
}

// Frame is one normalized, path-sanitized Go call-stack frame.
type Frame struct {
	Function string `json:"function"`
	File     string `json:"file"`
	Line     int    `json:"line"`
}

// Record is one secret-masked, bounded internal product failure record.
type Record struct {
	SchemaVersion int       `json:"schemaVersion"`
	ID            string    `json:"id"`
	Time          time.Time `json:"time"`
	Version       string    `json:"version"`
	OS            string    `json:"os"`
	Arch          string    `json:"arch"`
	Class         Class     `json:"class"`
	Component     string    `json:"component,omitempty"`
	Tool          string    `json:"tool,omitempty"`
	CallID        string    `json:"callId,omitempty"`
	ChatID        string    `json:"chatId,omitempty"`
	Error         string    `json:"error"`
	Args          string    `json:"args,omitempty"`
	Detail        string    `json:"detail,omitempty"`
	Stack         []Frame   `json:"stack,omitempty"`
	Fingerprint   string    `json:"fingerprint"`
}

// Input supplies fields for Store.Record.
type Input struct {
	Time      time.Time
	Version   string
	Class     Class
	Component string
	Tool      string
	CallID    string
	ChatID    string
	Error     string
	Args      any
	Detail    string
	Stack     []Frame
}

type options struct {
	maxFileBytes int64
	maxArchives  int
	ringSize     int
	fileName     string
	version      string
	now          func() time.Time
}

// Option configures a failure Store.
type Option func(*options)

// WithMaxFileBytes overrides the rotation size ceiling in bytes.
func WithMaxFileBytes(n int64) Option {
	return func(o *options) {
		if n > 0 {
			o.maxFileBytes = n
		}
	}
}

// WithMaxArchives overrides the number of rotated archive files kept.
func WithMaxArchives(n int) Option {
	return func(o *options) {
		if n >= 0 {
			o.maxArchives = n
		}
	}
}

// WithRingSize overrides the in-memory recent-failure ring capacity.
func WithRingSize(n int) Option {
	return func(o *options) {
		if n > 0 {
			o.ringSize = n
		}
	}
}

// WithVersion sets the default application version stamped onto records.
func WithVersion(v string) Option {
	return func(o *options) {
		if strings.TrimSpace(v) != "" {
			o.version = strings.TrimSpace(v)
		}
	}
}

// WithNow overrides the clock function used for failure timestamps.
func WithNow(fn func() time.Time) Option {
	return func(o *options) {
		if fn != nil {
			o.now = fn
		}
	}
}

// Store persists bounded, secret-masked product failures to a rotated JSONL
// file separate from audit.jsonl and retains a recent in-memory ring buffer.
type Store struct {
	mu sync.Mutex

	filePath     string
	maxFileBytes int64
	maxArchives  int
	version      string
	now          func() time.Time

	file     *os.File
	fileSize int64
	closed   bool
	lastErr  error

	ring      []Record
	ringHead  int
	ringCount int
}

// NewStore opens or creates the bounded failure log under configDir.
func NewStore(configDir string, opts ...Option) (*Store, error) {
	if strings.TrimSpace(configDir) == "" {
		return nil, errors.New("failure config directory is empty")
	}

	cfg := options{
		maxFileBytes: DefaultMaxFileBytes,
		maxArchives:  DefaultMaxArchives,
		ringSize:     DefaultRingSize,
		fileName:     DefaultFileName,
		version:      "unknown",
		now:          time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	if filepath.Base(cfg.fileName) != cfg.fileName || cfg.fileName == "." || cfg.fileName == ".." {
		return nil, fmt.Errorf("invalid failure filename %q", cfg.fileName)
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("create failure directory %q: %w", configDir, err)
	}

	filePath := filepath.Join(configDir, cfg.fileName)
	f, size, err := openFailureFile(filePath)
	if err != nil {
		return nil, err
	}

	return &Store{
		filePath:     filePath,
		maxFileBytes: cfg.maxFileBytes,
		maxArchives:  cfg.maxArchives,
		version:      cfg.version,
		now:          cfg.now,
		file:         f,
		fileSize:     size,
		ring:         make([]Record, cfg.ringSize),
	}, nil
}

// Record sanitizes, masks, bounds, fingerprints, and persists one product failure.
// Disk errors are captured in LastError and never panic.
func (s *Store) Record(in Input) Record {
	rec := s.buildRecord(in)
	line, marshalErr := json.Marshal(rec)
	if marshalErr == nil {
		line = append(line, '\n')
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.ring[s.ringHead] = cloneRecord(rec)
	s.ringHead = (s.ringHead + 1) % len(s.ring)
	if s.ringCount < len(s.ring) {
		s.ringCount++
	}

	if !s.closed && marshalErr == nil {
		s.writeLineLocked(line)
	} else if marshalErr != nil {
		s.lastErr = marshalErr
	}
	return rec
}

// Recent returns up to limit in-memory failure records ordered newest first.
func (s *Store) Recent(limit int) []Record {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.ringCount == 0 {
		return nil
	}
	n := s.ringCount
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]Record, 0, n)
	ringCap := len(s.ring)
	for i := 0; i < n; i++ {
		idx := (s.ringHead - 1 - i + ringCap) % ringCap
		out = append(out, cloneRecord(s.ring[idx]))
	}
	return out
}

// LastError returns the most recent disk persistence error encountered by Record.
func (s *Store) LastError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastErr
}

// Close closes the underlying failure log file cleanly and is idempotent.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true
	if s.file != nil {
		err := s.file.Close()
		s.file = nil
		return err
	}
	return nil
}

// CaptureStack captures up to MaxStackFrames normalized Go stack frames,
// skipping runtime and internal/failure frames and stripping local home paths.
func CaptureStack(skip int) []Frame {
	if skip < 0 {
		skip = 0
	}
	pcs := make([]uintptr, 64)
	n := runtime.Callers(skip+2, pcs)
	if n == 0 {
		return nil
	}

	iter := runtime.CallersFrames(pcs[:n])
	frames := make([]Frame, 0, MaxStackFrames)
	for len(frames) < MaxStackFrames {
		f, more := iter.Next()
		if f.Function != "" && !isSkippedFrame(f.Function) {
			frames = append(frames, Frame{
				Function: boundUTF8(normalizeFunctionName(f.Function), MaxFrameFieldBytes),
				File:     boundUTF8(normalizeFrameFile(f.File), MaxFrameFieldBytes),
				Line:     f.Line,
			})
		}
		if !more {
			break
		}
	}
	return frames
}

// LoadRecords reads persisted failure records from configDir (active log plus rotated
// archives), optionally filtered by class, ordered newest first (tie-breaking by ID desc).
func LoadRecords(configDir string, limit int, classFilter Class) ([]Record, error) {
	if strings.TrimSpace(configDir) == "" {
		return nil, errors.New("failure config directory is empty")
	}
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}

	paths := []string{filepath.Join(configDir, DefaultFileName)}
	for i := 1; i <= DefaultMaxArchives; i++ {
		paths = append(paths, fmt.Sprintf("%s.%d", filepath.Join(configDir, DefaultFileName), i))
	}

	var all []Record
	for _, p := range paths {
		recs, err := readJSONLRecords(p, classFilter)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		all = append(all, recs...)
	}

	sort.Slice(all, func(i, j int) bool {
		if !all[i].Time.Equal(all[j].Time) {
			return all[i].Time.After(all[j].Time)
		}
		return all[i].ID > all[j].ID
	})

	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// LoadByID loads one persisted failure record by its 32-hex ID.
func LoadByID(configDir, id string) (Record, error) {
	if !isValidID(id) {
		return Record{}, ErrInvalidID
	}
	paths := []string{filepath.Join(configDir, DefaultFileName)}
	for i := 1; i <= DefaultMaxArchives; i++ {
		paths = append(paths, fmt.Sprintf("%s.%d", filepath.Join(configDir, DefaultFileName), i))
	}
	for _, p := range paths {
		recs, err := readJSONLRecords(p, "")
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return Record{}, err
		}
		for _, rec := range recs {
			if rec.ID == id {
				return rec, nil
			}
		}
	}
	return Record{}, ErrNotFound
}

func readJSONLRecords(filePath string, classFilter Class) ([]Record, error) {
	data, err := sharedfile.Read(filePath)
	if err != nil {
		return nil, err
	}

	var out []Record
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64*1024), 512*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var rec Record
		if err := json.Unmarshal(line, &rec); err != nil {
			continue
		}
		if classFilter != "" && rec.Class != classFilter {
			continue
		}
		out = append(out, rec)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) buildRecord(in Input) Record {
	ts := in.Time
	if ts.IsZero() {
		ts = s.now()
	}
	ts = ts.UTC()

	ver := strings.TrimSpace(in.Version)
	if ver == "" {
		ver = s.version
	}
	if ver == "" {
		ver = "unknown"
	}

	cls := in.Class
	if !ValidClass(cls) {
		cls = ClassRuntime
	}

	errText := maskAndBoundText(in.Error, MaxErrorBytes)
	detailText := maskAndBoundText(in.Detail, MaxDetailBytes)
	argsText := maskAndBoundArgs(in.Args, MaxArgsBytes)

	frames := normalizeFrames(in.Stack)

	rec := Record{
		SchemaVersion: SchemaVersion,
		ID:            generateID(),
		Time:          ts,
		Version:       ver,
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		Class:         cls,
		Component:     strings.TrimSpace(in.Component),
		Tool:          strings.TrimSpace(in.Tool),
		CallID:        strings.TrimSpace(in.CallID),
		ChatID:        strings.TrimSpace(in.ChatID),
		Error:         errText,
		Args:          argsText,
		Detail:        detailText,
		Stack:         frames,
	}
	rec.Fingerprint = computeFingerprint(rec)
	return rec
}

func computeFingerprint(rec Record) string {
	h := sha256.New()
	writePart := func(first bool, part string) {
		if !first {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte(part))
	}
	writePart(true, "failure-v1")
	writePart(false, string(rec.Class))
	writePart(false, rec.Component)
	writePart(false, rec.Tool)
	if len(rec.Stack) == 0 {
		writePart(false, "no-stack")
	} else {
		for _, f := range rec.Stack {
			writePart(false, f.Function+"@"+f.File)
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func maskAndBoundText(raw string, maxBytes int) string {
	if raw == "" {
		return ""
	}
	if len(raw) > MaxRawInputBytes {
		raw = boundUTF8(raw, MaxRawInputBytes)
	}
	masked, _ := secretshield.MaskString(raw)
	return boundUTF8(masked, maxBytes)
}

func maskAndBoundArgs(args any, maxBytes int) string {
	if args == nil {
		return ""
	}
	var raw []byte
	switch v := args.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return ""
		}
		raw = []byte(v)
	case json.RawMessage:
		raw = v
	case []byte:
		raw = v
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return maskAndBoundText(fmt.Sprint(v), maxBytes)
		}
		raw = b
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return ""
	}
	if len(raw) > MaxRawInputBytes {
		return "[truncated]"
	}

	var decoded any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err == nil {
		masked, _ := secretshield.MaskJSONValue(decoded)
		if encoded, mErr := json.Marshal(masked); mErr == nil {
			// Also run one-way string pass over encoded JSON so secret keys/tokens never slip through.
			s, _ := secretshield.MaskString(string(encoded))
			return boundUTF8(s, maxBytes)
		}
	}
	return maskAndBoundText(string(raw), maxBytes)
}

func boundUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const suffix = "[truncated]"
	if maxBytes <= len(suffix) {
		return suffix[:maxBytes]
	}
	cut := maxBytes - len(suffix)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}

func normalizeFrames(in []Frame) []Frame {
	if len(in) == 0 {
		return nil
	}
	n := min(len(in), MaxStackFrames)
	out := make([]Frame, 0, n)
	for i := range n {
		f := in[i]
		out = append(out, Frame{
			Function: boundUTF8(normalizeFunctionName(f.Function), MaxFrameFieldBytes),
			File:     boundUTF8(normalizeFrameFile(f.File), MaxFrameFieldBytes),
			Line:     f.Line,
		})
	}
	return out
}

func isSkippedFrame(fn string) bool {
	return strings.HasPrefix(fn, "runtime.") ||
		strings.HasPrefix(fn, "testing.") ||
		strings.HasPrefix(fn, "gosuda.org/webjjonku/internal/failure.")
}

func normalizeFunctionName(fn string) string {
	fn = strings.TrimSpace(fn)
	if idx := strings.Index(fn, "[...]"); idx >= 0 {
		fn = strings.ReplaceAll(fn, "[...]", "")
	}
	return fn
}

var standardLibrarySource = sync.OnceValue(func() string {
	pc := reflect.ValueOf(runtime.Version).Pointer()
	file, _ := runtime.FuncForPC(pc).FileLine(pc)
	root, _, ok := strings.CutLast(filepath.ToSlash(file), "/runtime/")
	if !ok {
		return ""
	}
	return root + "/"
})

func normalizeFrameFile(file string) string {
	if file == "" {
		return ""
	}
	slashed := filepath.ToSlash(file)
	for _, marker := range []string{"/webjjonku/internal/", "/webjjonku/cmd/", "/webjjonku/tests/"} {
		if idx := strings.Index(slashed, marker); idx >= 0 {
			return slashed[idx+len("/webjjonku/"):]
		}
	}
	if prefix := standardLibrarySource(); prefix != "" {
		if rel, ok := strings.CutPrefix(slashed, prefix); ok {
			return "std/" + rel
		}
	}
	return "[external]/" + filepath.Base(slashed)
}

func generateID() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		h := sha256.Sum256([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
		return hex.EncodeToString(h[:16])
	}
	return hex.EncodeToString(buf[:])
}

func isValidID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func cloneRecord(rec Record) Record {
	if len(rec.Stack) > 0 {
		cp := make([]Frame, len(rec.Stack))
		copy(cp, rec.Stack)
		rec.Stack = cp
	}
	return rec
}

func (s *Store) writeLineLocked(line []byte) {
	if s.file == nil {
		f, size, err := openFailureFile(s.filePath)
		if err != nil {
			s.lastErr = err
			return
		}
		s.file = f
		s.fileSize = size
	}

	if s.maxFileBytes > 0 && s.fileSize > 0 && s.fileSize+int64(len(line)) > s.maxFileBytes {
		if err := s.rotateLocked(); err != nil {
			s.lastErr = err
			return
		}
	}

	n, err := s.file.Write(line)
	if err != nil {
		s.lastErr = err
		_ = s.file.Close()
		s.file = nil
		return
	}
	s.fileSize += int64(n)
	s.lastErr = nil
}

func (s *Store) rotateLocked() error {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	s.fileSize = 0

	if s.maxArchives <= 0 {
		if err := sharedfile.Remove(s.filePath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove rotated failure log: %w", err)
		}
	} else {
		oldest := fmt.Sprintf("%s.%d", s.filePath, s.maxArchives)
		_ = sharedfile.Remove(oldest)

		for i := s.maxArchives - 1; i >= 1; i-- {
			src := fmt.Sprintf("%s.%d", s.filePath, i)
			dst := fmt.Sprintf("%s.%d", s.filePath, i+1)
			if err := sharedfile.Replace(src, dst); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("rotate failure archive %d: %w", i, err)
			}
		}

		firstArchive := fmt.Sprintf("%s.1", s.filePath)
		if err := sharedfile.Replace(s.filePath, firstArchive); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("rotate active failure log: %w", err)
		}
	}

	f, size, err := openFailureFile(s.filePath)
	if err != nil {
		return err
	}
	s.file = f
	s.fileSize = size
	return nil
}
