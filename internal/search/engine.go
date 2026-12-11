package search

import (
	"context"
	"errors"
	"strings"
	"time"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/workspace"
)

const (
	// DefaultReadMaxBytes is the default output byte window for ReadFile (64 KiB).
	DefaultReadMaxBytes = 64 * 1024
	// DefaultBatchMaxBytes is the default combined output byte budget for BatchRead (32 KiB).
	DefaultBatchMaxBytes = 32 * 1024
	// DefaultGrepMaxBytes is the default output byte window for Grep (32 KiB).
	DefaultGrepMaxBytes = 32 * 1024
	// DefaultGrepMaxResults is the default match cap for Grep.
	DefaultGrepMaxResults = 200
	// MaxGrepResults is the upper bound for Grep MaxResults.
	MaxGrepResults = 500
	// MaxGrepPatternBytes is the maximum byte length for a Grep pattern.
	MaxGrepPatternBytes = 512
	// MaxGrepContext is the maximum context lines around each Grep match.
	MaxGrepContext = 10
	// GrepMaxLineBytes is the UTF-8 byte cap for match-centered line truncation in Grep.
	GrepMaxLineBytes = 512

	// DefaultGlobMaxResults is the default match cap for Glob.
	DefaultGlobMaxResults = 200
	// DefaultGlobTimeout is the default partial timeout for Glob walks.
	DefaultGlobTimeout = 5 * time.Second
	// DefaultSuffixRecoveryTimeout is the default timeout for unique suffix recovery walks.
	DefaultSuffixRecoveryTimeout = 5 * time.Second

	// DefaultListLimit is the default entry cap for ListDirectory.
	DefaultListLimit = 200
	// MaxListLimit is the upper bound for ListDirectory Limit.
	MaxListLimit = 1000

	// DefaultTreeDepth is the default recursion depth for Tree.
	DefaultTreeDepth = 3
	// MaxTreeDepth is the upper bound for Tree Depth.
	MaxTreeDepth = 8
	// DefaultTreeMaxNodes is the default total node budget for Tree.
	DefaultTreeMaxNodes = 500
	// MaxTreeNodes is the upper bound for Tree MaxNodes.
	MaxTreeNodes = 1000

	// MaxBatchRequests is the maximum sub-requests allowed in a single BatchRead call.
	MaxBatchRequests = 16

	rangeLeadingContextLines  = 1
	rangeTrailingContextLines = 3
)

var (
	// ErrSpecialFile is returned when a target is a named pipe, device, or socket.
	ErrSpecialFile = errors.New("special file (pipe, device, or socket) cannot be read")
	// ErrIsDirectory is returned when ReadFile targets a directory.
	ErrIsDirectory = errors.New("path is a directory; use list_directory or tree")
	// ErrNotDirectory is returned when ListDirectory or Tree targets a non-directory.
	ErrNotDirectory = errors.New("path is not a directory")
	// ErrBinaryFile is returned when ReadFile detects NUL bytes in a file.
	ErrBinaryFile = errors.New("binary file detected (contains NUL bytes)")
	// ErrNoWorkspace is returned when a workspace operation runs without a workspace manager.
	ErrNoWorkspace = errors.New("workspace manager is not configured")
	// ErrEmptyBatch is returned when BatchRead receives zero sub-requests.
	ErrEmptyBatch = errors.New("batch_read requires at least one request")
	// ErrBatchTooLarge is returned when BatchRead exceeds MaxBatchRequests.
	ErrBatchTooLarge = errors.New("batch_read exceeds maximum of 16 requests")
)

// Option configures an Engine instance.
type Option func(*Engine)

// WithForceGoGrep forces Grep to use the Pure Go RE2 engine instead of rg.
func WithForceGoGrep(force bool) Option {
	return func(e *Engine) {
		e.forceGoGrep = force
	}
}

// WithGlobTimeout overrides the default 5s partial timeout for Glob.
func WithGlobTimeout(d time.Duration) Option {
	return func(e *Engine) {
		if d > 0 {
			e.globTimeout = d
		}
	}
}

// WithSuffixRecoveryTimeout overrides the default 5s timeout for unique suffix recovery.
func WithSuffixRecoveryTimeout(d time.Duration) Option {
	return func(e *Engine) {
		if d > 0 {
			e.suffixTimeout = d
		}
	}
}

// WithDefaultReadBytes overrides the default ReadFile output byte budget.
func WithDefaultReadBytes(n int) Option {
	return func(e *Engine) {
		if n > 0 {
			e.defaultReadBytes = n
		}
	}
}

// WithDefaultBatchBytes overrides the default BatchRead combined output byte budget.
func WithDefaultBatchBytes(n int) Option {
	return func(e *Engine) {
		if n > 0 {
			e.defaultBatchBytes = n
		}
	}
}

// WithDefaultGrepBytes overrides the default Grep output byte budget.
func WithDefaultGrepBytes(n int) Option {
	return func(e *Engine) {
		if n > 0 {
			e.defaultGrepBytes = n
		}
	}
}

// WithGuardResolver supplies a per-context loopguard resolver so concurrent chats
// maintain isolated duplicate-read caches and file-op trackers.
func WithGuardResolver(fn func(context.Context) *loopguard.Guard) Option {
	return func(e *Engine) {
		e.guardFor = fn
	}
}

// Engine coordinates smart file reading, prefix-folded search, globbing,
// directory listing, ASCII tree rendering, and concurrent batch reads.
type Engine struct {
	workspace *workspace.Manager
	edits     *hashline.EditStore
	artifacts *artifact.Store
	guard     *loopguard.Guard
	guardFor  func(context.Context) *loopguard.Guard

	forceGoGrep       bool
	globTimeout       time.Duration
	suffixTimeout     time.Duration
	defaultReadBytes  int
	defaultBatchBytes int
	defaultGrepBytes  int
}

// NewEngine creates a search Engine bound to the shared workspace, edit store,
// artifact store, and loop guard singletons. Any optional collaborator (edits,
// artifacts, guard) may be nil when unused.
func NewEngine(
	ws *workspace.Manager,
	edits *hashline.EditStore,
	artifacts *artifact.Store,
	guard *loopguard.Guard,
	opts ...Option,
) *Engine {
	e := &Engine{
		workspace:         ws,
		edits:             edits,
		artifacts:         artifacts,
		guard:             guard,
		globTimeout:       DefaultGlobTimeout,
		suffixTimeout:     DefaultSuffixRecoveryTimeout,
		defaultReadBytes:  DefaultReadMaxBytes,
		defaultBatchBytes: DefaultBatchMaxBytes,
		defaultGrepBytes:  DefaultGrepMaxBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

func (e *Engine) guardForContext(ctx context.Context) *loopguard.Guard {
	if e == nil {
		return nil
	}
	if e.guardFor != nil {
		if g := e.guardFor(ctx); g != nil {
			return g
		}
	}
	return e.guard
}

// splitNormalizedLines strips a leading UTF-8 BOM, normalizes CRLF to LF, and
// splits text into logical lines without trailing line terminators.
func splitNormalizedLines(text string) []string {
	text = strings.TrimPrefix(text, "\xef\xbb\xbf")
	if text == "" {
		return nil
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if strings.HasSuffix(text, "\n") {
		text = text[:len(text)-1]
	}
	if text == "" {
		return []string{""}
	}
	return strings.Split(text, "\n")
}
