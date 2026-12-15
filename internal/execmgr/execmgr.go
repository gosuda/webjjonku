package execmgr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/budget"
	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/platform"
	"gosuda.org/webjjonku/internal/security"
)

const (
	// EOFDrainGrace is the post-exit grace period to flush remaining pipe bytes.
	EOFDrainGrace = 250 * time.Millisecond
	// InterruptEscalationGrace is the grace period between SIGINT and SIGKILL on lone "\u0003".
	InterruptEscalationGrace = 2 * time.Second
	// DefaultIdleTimeout is the default inactivity window before the idle reaper terminates a session.
	// Set to 30m so background jobs monitored by a 10-minute recursive watchdog are not prematurely reaped.
	DefaultIdleTimeout = 30 * time.Minute
	// DefaultReaperInterval is the default tick period of the background idle reaper.
	DefaultReaperInterval = 30 * time.Second
	// DefaultMaxSessions is the default maximum number of concurrent tracked sessions.
	DefaultMaxSessions = 16
	// DefaultMaxFailedHistory is the default ring capacity for recent failed commands.
	DefaultMaxFailedHistory = 20

	ctrlCString            = "\u0003"
	killReapWaitGrace      = 500 * time.Millisecond
	readChunkSize          = 32 * 1024
	maxSummaryBytes        = 200
	defaultArtifactPrefix  = "exec"
	maxArtifactPrefixBytes = 120
)

var (
	// ErrManagerClosed indicates the Manager has already been closed.
	ErrManagerClosed = errors.New("exec manager is closed")
	// ErrSessionNotFound indicates the requested session_id does not match a live session.
	ErrSessionNotFound = errors.New("exec session not found")
	// ErrSessionCapFull indicates all session slots are occupied by running processes.
	ErrSessionCapFull = errors.New("maximum concurrent exec sessions reached")
)

// ExecRequest configures a single exec_command invocation.
type ExecRequest struct {
	Cmd             string   `json:"cmd"`
	Workdir         string   `json:"workdir,omitempty"`
	YieldTimeMS     int      `json:"yield_time_ms,omitempty"`
	MaxOutputTokens int      `json:"max_output_tokens,omitempty"`
	Shell           string   `json:"shell,omitempty"`
	Raw             bool     `json:"raw,omitempty"`
	OwnerChatID     string   `json:"-"`
	Env             []string `json:"-"`
}

// WriteStdinRequest configures a write_stdin / poll / interrupt invocation.
type WriteStdinRequest struct {
	SessionID       int    `json:"session_id"`
	Chars           string `json:"chars,omitempty"`
	YieldTimeMS     int    `json:"yield_time_ms,omitempty"`
	MaxOutputTokens int    `json:"max_output_tokens,omitempty"`
	ForceKill       bool   `json:"force_kill,omitempty"`
	OwnerChatID     string `json:"-"`
}

// ExecResult is the structured outcome of ExecCommand or WriteStdin.
type ExecResult struct {
	Output      string `json:"output"`
	Exited      bool   `json:"exited"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	SessionID   int    `json:"session_id,omitempty"`
	Shell       string `json:"shell,omitempty"`
	DurationMS  int64  `json:"duration_ms"`
	Minimized   bool   `json:"minimized,omitempty"`
	Spilled     bool   `json:"spilled,omitempty"`
	ArtifactURI string `json:"artifact_uri,omitempty"`
	Truncated   bool   `json:"truncated,omitempty"`
}

// SessionInfo summarizes one tracked exec session.
type SessionInfo struct {
	SessionID    int       `json:"session_id"`
	OwnerChatID  string    `json:"owner_chat_id,omitempty"`
	Cmd          string    `json:"cmd"`
	Workdir      string    `json:"workdir"`
	Shell        string    `json:"shell"`
	PID          int       `json:"pid"`
	StartedAt    time.Time `json:"started_at"`
	LastActivity time.Time `json:"last_activity"`
	Exited       bool      `json:"exited"`
	ExitCode     *int      `json:"exit_code,omitempty"`
}

// FailedCommand records metadata about a recent non-zero exit command for session_handoff.
type FailedCommand struct {
	OwnerChatID string    `json:"owner_chat_id,omitempty"`
	Cmd         string    `json:"cmd"`
	Workdir     string    `json:"workdir,omitempty"`
	ExitCode    int       `json:"exit_code"`
	Summary     string    `json:"summary,omitempty"`
	ArtifactURI string    `json:"artifact_uri,omitempty"`
	FinishedAt  time.Time `json:"finished_at"`
}

// Option customizes a Manager constructed via New.
type Option func(*Manager)

// WithArtifactStore attaches an artifact.Store for spill-before-minimize processing.
func WithArtifactStore(store *artifact.Store) Option {
	return func(m *Manager) {
		m.store = store
	}
}

// WithArtifactSessionPrefix sets the sanitized session prefix used when spilling artifacts.
func WithArtifactSessionPrefix(prefix string) Option {
	return func(m *Manager) {
		m.artifactPrefix = sanitizeArtifactPrefix(prefix)
	}
}

// WithMaxSessions overrides the concurrent session admission cap.
func WithMaxSessions(maxSessions int) Option {
	return func(m *Manager) {
		if maxSessions > 0 {
			m.maxSessions = maxSessions
		}
	}
}

// WithIdleTimeout overrides the idle inactivity timeout before reaping.
func WithIdleTimeout(d time.Duration) Option {
	return func(m *Manager) {
		if d > 0 {
			m.idleTimeout = d
		}
	}
}

// WithReaperInterval overrides the background idle reaper polling interval.
func WithReaperInterval(d time.Duration) Option {
	return func(m *Manager) {
		if d > 0 {
			m.reaperInterval = d
		}
	}
}

// WithInterruptGrace overrides the SIGINT-to-SIGKILL escalation grace period.
func WithInterruptGrace(d time.Duration) Option {
	return func(m *Manager) {
		if d > 0 {
			m.interruptGrace = d
		}
	}
}

// WithMaxFailedHistory overrides how many recent failed commands are retained.
func WithMaxFailedHistory(maxHistory int) Option {
	return func(m *Manager) {
		if maxHistory > 0 {
			m.maxFailedHistory = maxHistory
		}
	}
}

// WithEnviron overrides the environment provider passed through security.ScrubEnv.
func WithEnviron(fn func() []string) Option {
	return func(m *Manager) {
		if fn != nil {
			m.environFn = fn
		}
	}
}

// WithDefaultWorkdir sets the default working directory when ExecRequest.Workdir is empty.
func WithDefaultWorkdir(dir string) Option {
	return func(m *Manager) {
		m.defaultWorkdir = dir
	}
}

// Manager coordinates pipe-backed shell sessions, process-group isolation, artifact
// spilling, output budgeting, admission caps, and idle reaping.
type Manager struct {
	store            *artifact.Store
	artifactPrefix   string
	maxSessions      int
	idleTimeout      time.Duration
	reaperInterval   time.Duration
	interruptGrace   time.Duration
	maxFailedHistory int
	environFn        func() []string
	defaultWorkdir   string

	mu         sync.Mutex // guards closed, nextID, starting, sessions, failed
	closed     bool
	nextID     int
	starting   int
	sessions   map[int]*session
	failed     []FailedCommand
	stopReaper chan struct{}
	reaperDone chan struct{}
}

type stdinWriter interface {
	io.WriteCloser
	SetWriteDeadline(time.Time) error
}

type session struct {
	id            int
	ownerChatID   string
	cmdStr        string
	workdir       string
	shellName     string
	rawOnly       bool
	startedAt     time.Time
	pg            *platform.ProcessGroup
	buf           *PendingBuffer
	stdinW        stdinWriter
	stopStdinCopy func()
	pipeR         *os.File
	sessCancel    context.CancelFunc
	exitedCh      chan struct{}
	eofCh         chan struct{}
	escCancel     chan struct{}
	escDone       chan struct{}

	mu              sync.Mutex
	lastActivity    time.Time
	inUse           int
	exited          bool
	exitCode        int
	exitedAt        time.Time
	stdinErr        error
	escStarted      bool
	interrupted     bool
	finalized       bool
	stdinCloseOnce  sync.Once
	pipeCloseOnce   sync.Once
	pgCloseOnce     sync.Once
	escCancelOnce   sync.Once
	stdinWriteGuard chan struct{}
}

// New constructs a Manager and starts its background idle reaper goroutine.
// Callers should invoke Close on shutdown to terminate live sessions and stop the reaper.
func New(opts ...Option) *Manager {
	m := &Manager{
		artifactPrefix:   defaultArtifactPrefix,
		maxSessions:      DefaultMaxSessions,
		idleTimeout:      DefaultIdleTimeout,
		reaperInterval:   DefaultReaperInterval,
		interruptGrace:   InterruptEscalationGrace,
		maxFailedHistory: DefaultMaxFailedHistory,
		environFn:        os.Environ,
		nextID:           1,
		sessions:         make(map[int]*session),
		stopReaper:       make(chan struct{}),
		reaperDone:       make(chan struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	go m.reaperLoop()
	return m
}

// ExecCommand validates and executes a shell command. If the process exits within the
// clamped yield window, its output is processed through artifact.ProcessCommandOutput
// (enforcing spill-before-minimize) and budget.TruncateTokens, and the session is closed.
// Otherwise it remains alive under the returned SessionID for WriteStdin interaction.
func (m *Manager) ExecCommand(ctx context.Context, req ExecRequest) (ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	startTime := time.Now()

	if err := security.CheckCommand(req.Cmd); err != nil {
		return ExecResult{}, err
	}

	spec, err := ResolveShell(req.Shell)
	if err != nil {
		return ExecResult{}, err
	}
	args, err := BuildShellArgs(spec.Name, req.Cmd)
	if err != nil {
		return ExecResult{}, err
	}

	workdir := strings.TrimSpace(req.Workdir)
	if workdir == "" {
		workdir = m.defaultWorkdir
	}
	if workdir != "" {
		info, statErr := os.Stat(workdir)
		if statErr != nil {
			return ExecResult{}, fmt.Errorf("invalid workdir %q: %w", workdir, statErr)
		}
		if !info.IsDir() {
			return ExecResult{}, fmt.Errorf("workdir %q is not a directory", workdir)
		}
	}

	if err := ctx.Err(); err != nil {
		return ExecResult{}, err
	}

	sessionID, evicted, err := m.reserveSlot()
	if err != nil {
		return ExecResult{}, err
	}
	cleanupSessions(evicted)

	sess, err := m.spawnSession(sessionID, req, spec, args, workdir)
	if err != nil {
		m.releaseReservation()
		return ExecResult{}, err
	}

	if !m.commitSession(sess) {
		sess.terminateAndClose()
		return ExecResult{}, ErrManagerClosed
	}

	yield := ClampYieldMS(req.YieldTimeMS, DefaultExecYieldMS)
	maxTokens := effectiveMaxTokens(req.MaxOutputTokens)

	exited, waitErr := waitForExitOrYield(ctx, sess.exitedCh, yield)
	if waitErr != nil {
		// Caller context canceled before a session_id was returned; terminate cleanly
		// so the child process does not become orphaned.
		m.removeSession(sess.id)
		sess.endUse()
		sess.terminateAndClose()
		return ExecResult{}, waitErr
	}

	if exited {
		return m.finalizeExitedSession(sess, maxTokens, startTime), nil
	}

	// Still running after yield: drain buffered output so far and keep session live.
	chunk, _ := sess.buf.Drain()
	sess.endUse()

	outText, truncated := budget.TruncateTokens(chunk, maxTokens)
	return ExecResult{
		Output:     outText,
		Exited:     false,
		SessionID:  sess.id,
		Shell:      sess.shellName,
		DurationMS: time.Since(startTime).Milliseconds(),
		Truncated:  truncated,
	}, nil
}

// WriteStdin interacts with a live exec session:
//   - Empty Chars (and ForceKill=false) polls for output (default 5000ms yield).
//   - Non-empty Chars != "\u0003" writes bytes to stdin (default 250ms yield).
//   - Lone "\u0003" sends PGID SIGINT (or Windows process-tree kill) and escalates to
//     SIGKILL after InterruptEscalationGrace (2s) if still alive.
//   - ForceKill=true immediately terminates the process group with SIGKILL / Job kill.
func (m *Manager) WriteStdin(ctx context.Context, req WriteStdinRequest) (ExecResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ExecResult{}, err
	}
	startTime := time.Now()

	sess, err := m.acquireSession(req.SessionID, normalizeOwnerChatID(req.OwnerChatID))
	if err != nil {
		return ExecResult{}, err
	}

	maxTokens := effectiveMaxTokens(req.MaxOutputTokens)

	// If session already exited before this WriteStdin call, drain and finalize cleanly.
	if sess.isExited() {
		if err := ctx.Err(); err != nil {
			sess.endUse()
			return ExecResult{}, err
		}
		return m.finalizeExitedSession(sess, maxTokens, startTime), nil
	}

	var yield time.Duration
	isCtrlC := req.Chars == ctrlCString

	switch {
	case req.ForceKill:
		sess.markInterrupted()
		_ = sess.pg.Kill()
		yield = ClampYieldMS(req.YieldTimeMS, DefaultWriteYieldMS)
		if req.YieldTimeMS <= 0 && yield < killReapWaitGrace {
			yield = killReapWaitGrace
		}
	case isCtrlC:
		sess.markInterrupted()
		_ = sess.pg.Interrupt()
		exited, waitErr := m.waitInterruptAndEscalate(ctx, sess, req.YieldTimeMS)
		if waitErr != nil {
			sess.endUse()
			return ExecResult{}, waitErr
		}
		if exited {
			return m.finalizeExitedSession(sess, maxTokens, startTime), nil
		}
		chunk, _ := sess.buf.Drain()
		sess.endUse()
		outText, truncated := budget.TruncateTokens(chunk, maxTokens)
		return ExecResult{
			Output:     outText,
			Exited:     false,
			SessionID:  sess.id,
			Shell:      sess.shellName,
			DurationMS: time.Since(startTime).Milliseconds(),
			Truncated:  truncated,
		}, nil
	case req.Chars == "":
		yield = ClampYieldMS(req.YieldTimeMS, DefaultPollYieldMS)
	default:
		if writeErr := sess.writeStdin(ctx, req.Chars); writeErr != nil {
			// If the process exited concurrently, finalize instead of surfacing EPIPE.
			exited, waitErr := waitForExitOrYield(ctx, sess.exitedCh, EOFDrainGrace)
			if waitErr != nil {
				sess.endUse()
				return ExecResult{}, waitErr
			}
			if exited {
				return m.finalizeExitedSession(sess, maxTokens, startTime), nil
			}
			sess.endUse()
			return ExecResult{}, fmt.Errorf("write stdin to session %d: %w", req.SessionID, writeErr)
		}
		yield = ClampYieldMS(req.YieldTimeMS, DefaultWriteYieldMS)
	}

	exited, waitErr := waitForExitOrYield(ctx, sess.exitedCh, yield)
	if waitErr != nil {
		sess.endUse()
		return ExecResult{}, waitErr
	}
	if exited {
		return m.finalizeExitedSession(sess, maxTokens, startTime), nil
	}

	chunk, _ := sess.buf.Drain()
	sess.endUse()

	outText, truncated := budget.TruncateTokens(chunk, maxTokens)
	return ExecResult{
		Output:     outText,
		Exited:     false,
		SessionID:  sess.id,
		Shell:      sess.shellName,
		DurationMS: time.Since(startTime).Milliseconds(),
		Truncated:  truncated,
	}, nil
}

func (m *Manager) waitInterruptAndEscalate(ctx context.Context, sess *session, requestedYieldMS int) (bool, error) {
	grace := m.interruptGrace
	if grace <= 0 {
		grace = InterruptEscalationGrace
	}

	// If caller supplied an explicit short yield (< grace), schedule a tracked
	// escalation goroutine so SIGKILL still fires after grace even after we return.
	if requestedYieldMS > 0 {
		yield := ClampYieldMS(requestedYieldMS, DefaultWriteYieldMS)
		if yield < grace {
			sess.startEscalationTimer(grace)
			exited, waitErr := waitForExitOrYield(ctx, sess.exitedCh, yield)
			if exited {
				_ = sess.pg.Kill()
			}
			return exited, waitErr
		}
	}

	// Wait up to interruptGrace for clean SIGINT exit.
	exited, waitErr := waitForExitOrYield(ctx, sess.exitedCh, grace)
	if waitErr != nil {
		sess.startEscalationTimer(grace)
		return false, waitErr
	}
	if exited {
		// Ensure surviving background grandchildren in the isolated process group
		// (which inherit SIG_IGN for SIGINT in non-interactive POSIX sh) are terminated.
		_ = sess.pg.Kill()
		return true, nil
	}

	// Process ignored SIGINT: escalate to SIGKILL / Job kill and wait briefly to reap.
	_ = sess.pg.Kill()
	reapWait := killReapWaitGrace
	if requestedYieldMS > 0 {
		yield := ClampYieldMS(requestedYieldMS, DefaultWriteYieldMS)
		if rem := yield - grace; rem > reapWait {
			reapWait = rem
		}
	}
	return waitForExitOrYield(ctx, sess.exitedCh, reapWait)
}

func (m *Manager) finalizeExitedSession(sess *session, maxTokens int, startTime time.Time) ExecResult {
	firstFinalizer := sess.claimFinalize()
	m.removeSession(sess.id)
	if !firstFinalizer {
		sess.endUse()
		code := sess.getExitCode()
		exitCodeCopy := code
		return ExecResult{
			Exited:     true,
			ExitCode:   &exitCodeCopy,
			Shell:      sess.shellName,
			DurationMS: time.Since(startTime).Milliseconds(),
		}
	}

	if sess.isInterrupted() {
		_ = sess.pg.Kill()
	}

	waitForEOFGrace(m.stopReaper, sess.eofCh, EOFDrainGrace)
	rawOut, _ := sess.buf.Drain()
	code := sess.getExitCode()

	sess.endUse()
	sess.closeResources()

	exitCodeCopy := code
	artifactSessionID := fmt.Sprintf("%s-%d", m.artifactPrefix, sess.id)
	if chatctx.IsExplicitID(sess.ownerChatID) {
		artifactSessionID = chatctx.StorageKey(sess.ownerChatID)
	}
	processed := artifact.ProcessCommandOutput(m.store, artifactSessionID, sess.cmdStr, code, []byte(rawOut), sess.rawOnly)

	outText, truncated := budget.TruncateTokens(processed.Text, maxTokens)
	artifactURI := ""
	if processed.Artifact != nil {
		artifactURI = processed.Artifact.URI
	}

	if code != 0 {
		m.recordFailure(FailedCommand{
			OwnerChatID: sess.ownerChatID,
			Cmd:         sess.cmdStr,
			Workdir:     sess.workdir,
			ExitCode:    code,
			Summary:     summarizeOutput(processed.Text),
			ArtifactURI: artifactURI,
			FinishedAt:  time.Now(),
		})
	}

	return ExecResult{
		Output:      outText,
		Exited:      true,
		ExitCode:    &exitCodeCopy,
		Shell:       sess.shellName,
		DurationMS:  time.Since(startTime).Milliseconds(),
		Minimized:   processed.Minimized,
		Spilled:     processed.Spilled,
		ArtifactURI: artifactURI,
		Truncated:   truncated,
	}
}

// ActiveCount returns the number of currently tracked exec sessions.
func (m *Manager) ActiveCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// ActiveCountFor returns the number of currently tracked exec sessions owned by ownerChatID.
func (m *Manager) ActiveCountFor(ownerChatID string) int {
	owner := normalizeOwnerChatID(ownerChatID)
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for _, sess := range m.sessions {
		if sess.ownerChatID == owner {
			count++
		}
	}
	return count
}

// ActiveSessions returns a sorted snapshot of all tracked exec sessions.
func (m *Manager) ActiveSessions() []SessionInfo {
	m.mu.Lock()
	list := make([]*session, 0, len(m.sessions))
	for _, sess := range m.sessions {
		list = append(list, sess)
	}
	m.mu.Unlock()

	infos := make([]SessionInfo, 0, len(list))
	for _, sess := range list {
		infos = append(infos, sess.info())
	}
	sort.Slice(infos, func(i, j int) bool {
		return infos[i].SessionID < infos[j].SessionID
	})
	return infos
}

// ActiveSessionsFor returns a sorted snapshot of tracked exec sessions owned by ownerChatID.
func (m *Manager) ActiveSessionsFor(ownerChatID string) []SessionInfo {
	owner := normalizeOwnerChatID(ownerChatID)
	m.mu.Lock()
	var list []*session
	for _, sess := range m.sessions {
		if sess.ownerChatID == owner {
			list = append(list, sess)
		}
	}
	m.mu.Unlock()

	infos := make([]SessionInfo, 0, len(list))
	for _, sess := range list {
		infos = append(infos, sess.info())
	}
	sort.Slice(infos, func(i, j int) bool {
		return infos[i].SessionID < infos[j].SessionID
	})
	return infos
}

// RecentFailedCommands returns up to limit most recent non-zero exit commands
// in chronological order (oldest to newest). When limit <= 0, all retained entries
// are returned.
func (m *Manager) RecentFailedCommands(limit int) []FailedCommand {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.failed) == 0 {
		return nil
	}
	n := len(m.failed)
	if limit > 0 && limit < n {
		out := make([]FailedCommand, limit)
		copy(out, m.failed[n-limit:])
		return out
	}
	out := make([]FailedCommand, n)
	copy(out, m.failed)
	return out
}

// RecentFailedCommandsFor returns up to limit most recent non-zero exit commands
// owned by ownerChatID in chronological order (oldest to newest).
func (m *Manager) RecentFailedCommandsFor(ownerChatID string, limit int) []FailedCommand {
	owner := normalizeOwnerChatID(ownerChatID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.failed) == 0 {
		return nil
	}
	var filtered []FailedCommand
	for _, fc := range m.failed {
		if normalizeOwnerChatID(fc.OwnerChatID) == owner {
			filtered = append(filtered, fc)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	if limit > 0 && limit < len(filtered) {
		return filtered[len(filtered)-limit:]
	}
	return filtered
}

// Close stops the background idle reaper, terminates all live sessions, and releases
// all process-group handles and file descriptors. Safe to call multiple times.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	active := make([]*session, 0, len(m.sessions))
	for id, sess := range m.sessions {
		active = append(active, sess)
		delete(m.sessions, id)
	}
	close(m.stopReaper)
	m.mu.Unlock()

	<-m.reaperDone
	cleanupSessions(active)
	return nil
}

func (m *Manager) reserveSlot() (int, []*session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closed {
		return 0, nil, ErrManagerClosed
	}

	var evicted []*session
	for len(m.sessions)+m.starting >= m.maxSessions {
		victim := m.findOldestFinishedLocked()
		if victim == nil {
			ids := m.sortedSessionIDsLocked()
			return 0, evicted, fmt.Errorf("%w (%d): active session_ids=%v; poll or terminate a session via write_stdin", ErrSessionCapFull, m.maxSessions, ids)
		}
		delete(m.sessions, victim.id)
		evicted = append(evicted, victim)
	}

	m.starting++
	id := m.nextID
	m.nextID++
	return id, evicted, nil
}

func (m *Manager) releaseReservation() {
	m.mu.Lock()
	if m.starting > 0 {
		m.starting--
	}
	m.mu.Unlock()
}

func (m *Manager) commitSession(sess *session) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.starting > 0 {
		m.starting--
	}
	if m.closed {
		return false
	}
	m.sessions[sess.id] = sess
	return true
}

func (m *Manager) removeSession(id int) {
	m.mu.Lock()
	delete(m.sessions, id)
	m.mu.Unlock()
}

func (m *Manager) acquireSession(id int, ownerChatID string) (*session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, ErrManagerClosed
	}
	sess, ok := m.sessions[id]
	if !ok || sess.ownerChatID != ownerChatID {
		ids := m.sortedSessionIDsForOwnerLocked(ownerChatID)
		if len(ids) == 0 {
			return nil, fmt.Errorf("%w: %d (no active sessions)", ErrSessionNotFound, id)
		}
		return nil, fmt.Errorf("%w: %d (active sessions: %v)", ErrSessionNotFound, id, ids)
	}
	sess.beginUse()
	return sess, nil
}

func (m *Manager) findOldestFinishedLocked() *session {
	var oldest *session
	var oldestAt time.Time
	for _, sess := range m.sessions {
		exited, exitedAt, inUse := sess.evictionState()
		if !exited || inUse > 0 {
			continue
		}
		if oldest == nil || exitedAt.Before(oldestAt) || (exitedAt.Equal(oldestAt) && sess.id < oldest.id) {
			oldest = sess
			oldestAt = exitedAt
		}
	}
	return oldest
}

func (m *Manager) sortedSessionIDsLocked() []int {
	ids := make([]int, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids
}

func (m *Manager) sortedSessionIDsForOwnerLocked(ownerChatID string) []int {
	ids := make([]int, 0, len(m.sessions))
	for id, sess := range m.sessions {
		if sess.ownerChatID == ownerChatID {
			ids = append(ids, id)
		}
	}
	sort.Ints(ids)
	return ids
}

func normalizeOwnerChatID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return chatctx.DefaultID
	}
	return trimmed
}

func (m *Manager) recordFailure(fc FailedCommand) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failed = append(m.failed, fc)
	if len(m.failed) > m.maxFailedHistory {
		excess := len(m.failed) - m.maxFailedHistory
		copy(m.failed, m.failed[excess:])
		m.failed = m.failed[:m.maxFailedHistory]
	}
}

func (m *Manager) spawnSession(id int, req ExecRequest, spec ShellSpec, args []string, workdir string) (*session, error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("create output pipe: %w", err)
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}

	sessCtx, sessCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(sessCtx, spec.Binary, args...)
	cmd.Dir = workdir
	baseEnv := req.Env
	if len(baseEnv) == 0 {
		baseEnv = m.environFn()
	}
	cmd.Env = replaceEnvVar(security.ScrubEnv(baseEnv), "PWD", workdir)
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = outW

	pg, err := platform.StartProcessGroup(cmd)
	if err != nil {
		sessCancel()
		_ = outR.Close()
		_ = outW.Close()
		_ = inR.Close()
		_ = inW.Close()
		return nil, fmt.Errorf("start shell %q: %w", spec.Name, err)
	}

	// Close child ends of pipes in parent immediately so EOF propagates when child exits.
	_ = outW.Close()
	_ = inR.Close()

	now := time.Now()
	sess := &session{
		id:           id,
		ownerChatID:  normalizeOwnerChatID(req.OwnerChatID),
		cmdStr:       req.Cmd,
		workdir:      workdir,
		shellName:    spec.Name,
		rawOnly:      req.Raw,
		startedAt:    now,
		lastActivity: now,
		inUse:        1,
		pg:           pg,
		buf:          NewDefaultPendingBuffer(),
		stdinW:       inW,
		pipeR:        outR,
		sessCancel:   sessCancel,
		exitedCh:     make(chan struct{}),
		eofCh:        make(chan struct{}),
		escCancel:    make(chan struct{}),
	}

	go sess.readOutputLoop()
	go sess.waitLoop(cmd)

	return sess, nil
}

func replaceEnvVar(env []string, key, value string) []string {
	if value == "" {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, key) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, key+"="+value)
}

func (m *Manager) reaperLoop() {
	defer close(m.reaperDone)
	ticker := time.NewTicker(m.reaperInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopReaper:
			return
		case now := <-ticker.C:
			expired := m.collectExpiredSessions(now)
			// Kill and close ProcessGroups strictly OUTSIDE Manager.mu.
			cleanupSessions(expired)
		}
	}
}

func (m *Manager) collectExpiredSessions(now time.Time) []*session {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	var expired []*session
	for id, sess := range m.sessions {
		if sess.isIdleExpired(now, m.idleTimeout) {
			delete(m.sessions, id)
			expired = append(expired, sess)
		}
	}
	return expired
}

func cleanupSessions(list []*session) {
	for _, sess := range list {
		if sess != nil {
			sess.terminateAndClose()
		}
	}
}

func (s *session) readOutputLoop() {
	defer func() {
		s.buf.CloseEOF()
		close(s.eofCh)
	}()

	chunk := make([]byte, readChunkSize)
	for {
		n, err := s.pipeR.Read(chunk)
		if n > 0 {
			_, _ = s.buf.Write(chunk[:n])
			s.touchActivity()
		}
		if err != nil {
			return
		}
	}
}

func (s *session) waitLoop(cmd *exec.Cmd) {
	err := cmd.Wait()
	code := exitCodeFromError(err)

	s.mu.Lock()
	s.exited = true
	s.exitCode = code
	s.exitedAt = time.Now()
	s.mu.Unlock()

	close(s.exitedCh)
}

func (s *session) touchActivity() {
	s.mu.Lock()
	s.lastActivity = time.Now()
	s.mu.Unlock()
}

func (s *session) beginUse() {
	s.mu.Lock()
	s.inUse++
	s.lastActivity = time.Now()
	s.mu.Unlock()
}

func (s *session) endUse() {
	s.mu.Lock()
	if s.inUse > 0 {
		s.inUse--
	}
	s.lastActivity = time.Now()
	s.mu.Unlock()
}

func (s *session) isExited() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exited
}

func (s *session) markInterrupted() {
	s.mu.Lock()
	s.interrupted = true
	s.mu.Unlock()
}

func (s *session) isInterrupted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.interrupted
}

func (s *session) claimFinalize() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finalized {
		return false
	}
	s.finalized = true
	return true
}

func (s *session) getExitCode() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitCode
}

func (s *session) evictionState() (exited bool, exitedAt time.Time, inUse int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exited, s.exitedAt, s.inUse
}

func (s *session) isIdleExpired(now time.Time, idleTimeout time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inUse > 0 {
		return false
	}
	return now.Sub(s.lastActivity) >= idleTimeout
}

func (s *session) info() SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := SessionInfo{
		SessionID:    s.id,
		OwnerChatID:  s.ownerChatID,
		Cmd:          s.cmdStr,
		Workdir:      s.workdir,
		Shell:        s.shellName,
		PID:          s.pg.PID(),
		StartedAt:    s.startedAt,
		LastActivity: s.lastActivity,
		Exited:       s.exited,
	}
	if s.exited {
		code := s.exitCode
		info.ExitCode = &code
	}
	return info
}

func (s *session) initStdinWriter() error {
	s.stdinWriteGuard = make(chan struct{}, 1)
	if err := s.stdinW.SetWriteDeadline(time.Time{}); !errors.Is(err, os.ErrNoDeadline) {
		return err
	}

	pipe := s.stdinW
	reader, writer := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = reader.Close() }()
		if _, err := io.Copy(pipe, reader); err != nil {
			s.mu.Lock()
			s.stdinErr = err
			s.mu.Unlock()
		}
	}()
	s.stdinW = writer
	s.stopStdinCopy = func() {
		_ = pipe.Close()
		<-done
	}
	return nil
}

func (s *session) writeStdin(ctx context.Context, data string) error {
	s.mu.Lock()
	if s.stdinWriteGuard == nil && s.stdinErr == nil {
		s.stdinErr = s.initStdinWriter()
	}
	guard, stdinErr := s.stdinWriteGuard, s.stdinErr
	s.mu.Unlock()
	if stdinErr != nil {
		return stdinErr
	}

	select {
	case guard <- struct{}{}:
		defer func() { <-guard }()
	case <-ctx.Done():
		return ctx.Err()
	case <-s.exitedCh:
		return io.ErrClosedPipe
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	if ctx.Done() == nil {
		_, err := io.WriteString(s.stdinW, data)
		return err
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = s.stdinW.SetWriteDeadline(time.Now())
		close(done)
	})
	_, err := io.WriteString(s.stdinW, data)
	if !stop() {
		<-done
		_ = s.stdinW.SetWriteDeadline(time.Time{})
		return ctx.Err()
	}
	return err
}

func (s *session) startEscalationTimer(grace time.Duration) {
	s.mu.Lock()
	if s.escStarted || s.exited {
		s.mu.Unlock()
		return
	}
	s.escStarted = true
	done := make(chan struct{})
	s.escDone = done
	s.mu.Unlock()

	go func() {
		defer close(done)
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-s.exitedCh:
			_ = s.pg.Kill()
		case <-s.escCancel:
		case <-timer.C:
			_ = s.pg.Kill()
		}
	}()
}

func (s *session) terminateAndClose() {
	if !s.isExited() {
		_ = s.pg.Kill()
		<-s.exitedCh
	}
	s.closeResources()
}

func (s *session) closeResources() {
	s.escCancelOnce.Do(func() {
		close(s.escCancel)
	})
	s.mu.Lock()
	escDone := s.escDone
	s.stdinErr = io.ErrClosedPipe
	s.mu.Unlock()

	if escDone != nil {
		<-escDone
	}

	s.stdinCloseOnce.Do(func() {
		_ = s.stdinW.Close()
		if s.stopStdinCopy != nil {
			s.stopStdinCopy()
		}
	})
	s.pipeCloseOnce.Do(func() {
		_ = s.pipeR.Close()
	})
	<-s.eofCh

	s.sessCancel()
	s.pgCloseOnce.Do(func() {
		_ = s.pg.Close()
	})
}

func waitForExitOrYield(ctx context.Context, exitedCh <-chan struct{}, yield time.Duration) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	select {
	case <-exitedCh:
		return true, nil
	default:
	}

	timer := time.NewTimer(yield)
	defer timer.Stop()

	select {
	case <-exitedCh:
		return true, nil
	case <-timer.C:
		select {
		case <-exitedCh:
			return true, nil
		default:
			return false, nil
		}
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func waitForEOFGrace(stopCh <-chan struct{}, eofCh <-chan struct{}, grace time.Duration) {
	select {
	case <-eofCh:
		return
	default:
	}

	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-eofCh:
	case <-timer.C:
	case <-stopCh:
	}
}

func effectiveMaxTokens(requested int) int {
	if requested <= 0 {
		return DefaultMaxOutputTokens
	}
	return requested
}

func exitCodeFromError(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return code
		}
		if ws, ok := exitErr.Sys().(interface{ Signal() syscall.Signal }); ok {
			if sig := ws.Signal(); sig > 0 {
				return 128 + int(sig)
			}
		}
		return -1
	}
	return -1
}

func sanitizeArtifactPrefix(prefix string) string {
	if strings.Contains(prefix, "..") {
		return defaultArtifactPrefix
	}
	var b strings.Builder
	for i := 0; i < len(prefix); i++ {
		c := prefix[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if isAlphaNum || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	cleaned := strings.Trim(b.String(), ".")
	if cleaned == "" || cleaned == "." || cleaned == ".." || strings.Contains(cleaned, "..") {
		return defaultArtifactPrefix
	}
	if len(cleaned) > maxArtifactPrefixBytes {
		return defaultArtifactPrefix
	}
	return cleaned
}

func summarizeOutput(text string) string {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if len(trimmed) <= maxSummaryBytes {
			return trimmed
		}
		cut := maxSummaryBytes
		for cut > 0 && !utf8.RuneStart(trimmed[cut]) {
			cut--
		}
		return trimmed[:cut] + "..."
	}
	return ""
}
