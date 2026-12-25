package artifact

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	// InlineMaxBytes is the inline byte threshold before proactive spill (16 KiB).
	InlineMaxBytes = 16 * 1024
	// InlineMaxLines is the inline line threshold before proactive spill.
	InlineMaxLines = 200
	// MaxLineBytes is the UTF-8 rune-safe per-line column cap.
	MaxLineBytes = 768
	// MaxDiskBytes is the maximum on-disk artifact size (16 MiB).
	MaxDiskBytes = 16 * 1024 * 1024
	// HeadDiskBytes is the verbatim head portion kept on disk when capping (3 MiB).
	HeadDiskBytes = 3 * 1024 * 1024
	// TailDiskBytes is the rolling tail portion kept on disk when capping (13 MiB).
	TailDiskBytes = 13 * 1024 * 1024
)

var (
	// ErrNotFound is returned when an artifact ID does not exist in the store.
	ErrNotFound = errors.New("artifact not found")
	// ErrInvalidSessionID is returned when a session ID fails path-safety validation.
	ErrInvalidSessionID = errors.New("invalid artifact session id")
	// ErrStoreUnavailable is returned when no artifact store or workspace root is configured.
	ErrStoreUnavailable = errors.New("artifact store unavailable")
)

// ArtifactRef identifies a spilled artifact persisted on disk.
type ArtifactRef struct {
	ID           int    `json:"id"`
	URI          string `json:"uri"`
	Path         string `json:"path"`
	SessionID    string `json:"sessionId"`
	TotalBytes   int64  `json:"totalBytes"`
	StoredBytes  int64  `json:"storedBytes"`
	DroppedBytes int64  `json:"droppedBytes"`
	Lines        int    `json:"lines"`
	Truncated    bool   `json:"truncated"`
}

// ArtifactMeta holds metadata for an artifact tracked by Store.List.
type ArtifactMeta = ArtifactRef

// ProcessedOutput is the result of applying Spill-Before-Minimize to command output.
type ProcessedOutput struct {
	Text       string       `json:"text"`
	Minimized  bool         `json:"minimized"`
	Spilled    bool         `json:"spilled"`
	Artifact   *ArtifactRef `json:"artifact,omitempty"`
	SpillError string       `json:"spillError,omitempty"`
}

// Store manages thread-safe atomic artifact spills under
// <workspaceRoot>/.webjjonku/artifacts/<sessionID>/<N>.log.
type Store struct {
	mu          sync.RWMutex // guards all fields
	root        string       // the folder with the new artifacts; each entry has a path of its own
	nextID      int
	scannedDirs map[string]bool
	entries     map[int]ArtifactMeta
}

// NewStore creates a Store rooted at workspaceRoot.
func NewStore(workspaceRoot string) *Store {
	s := &Store{
		nextID:      1,
		scannedDirs: make(map[string]bool),
		entries:     make(map[int]ArtifactMeta),
	}
	s.MoveTo(workspaceRoot)
	return s
}

// MoveTo makes the store write new artifacts under workspaceRoot. The earlier ones stay
// readable where they are.
func (s *Store) MoveTo(workspaceRoot string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.root = ""
	if strings.TrimSpace(workspaceRoot) != "" {
		s.root = workspaceRoot
		s.scanExistingRootLocked()
	}
}

// Root returns the folder that new artifacts go to, or an empty string.
func (s *Store) Root() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.root
}

func artifactsDir(root string) string { return filepath.Join(root, ".webjjonku", "artifacts") }

// Spill writes raw bytes atomically to <workspaceRoot>/.webjjonku/artifacts/<sessionID>/<N>.log,
// enforcing the 16 MiB disk cap (3 MiB head + 13 MiB rolling tail).
func (s *Store) Spill(sessionID string, raw []byte) (ArtifactRef, error) {
	totalBytes := int64(len(raw))
	if totalBytes <= MaxDiskBytes {
		return s.SpillParts(sessionID, raw, nil, totalBytes, 0)
	}
	head := raw[:HeadDiskBytes]
	tail := raw[len(raw)-TailDiskBytes:]
	dropped := totalBytes - int64(len(head)) - int64(len(tail))
	return s.SpillParts(sessionID, head, tail, totalBytes, dropped)
}

// SpillParts writes pre-capped head and tail buffers atomically to disk.
// When droppedBytes > 0, an explicit truncation marker is inserted between head
// and tail; when droppedBytes == 0, no truncation marker is inserted.
func (s *Store) SpillParts(sessionID string, head, tail []byte, totalBytes, droppedBytes int64) (ArtifactRef, error) {
	if s == nil {
		return ArtifactRef{}, ErrStoreUnavailable
	}
	root := s.Root()
	if root == "" {
		return ArtifactRef{}, ErrStoreUnavailable
	}
	if err := validateSessionID(sessionID); err != nil {
		return ArtifactRef{}, err
	}

	sessionDir := filepath.Join(artifactsDir(root), sessionID)
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		return ArtifactRef{}, fmt.Errorf("create artifact dir %q: %w", sessionDir, err)
	}

	var notice []byte
	if droppedBytes > 0 {
		notice = []byte(formatTruncationNotice(int64(len(head)), int64(len(tail)), totalBytes, droppedBytes))
	}

	s.mu.Lock()
	if !s.scannedDirs[sessionDir] {
		s.scanSessionDirLocked(sessionDir)
		s.scannedDirs[sessionDir] = true
	}
	s.mu.Unlock()

	claimedID, targetPath, err := s.claimNextArtifactSlot(sessionDir)
	if err != nil {
		return ArtifactRef{}, err
	}

	storedBytes, lines, err := stageAndCommitArtifact(targetPath, head, notice, tail)
	if err != nil {
		_ = os.Remove(targetPath)
		return ArtifactRef{}, err
	}

	ref := ArtifactRef{
		ID:           claimedID,
		URI:          fmt.Sprintf("artifact://%d", claimedID),
		Path:         targetPath,
		SessionID:    sessionID,
		TotalBytes:   totalBytes,
		StoredBytes:  storedBytes,
		DroppedBytes: droppedBytes,
		Lines:        lines,
		Truncated:    droppedBytes > 0,
	}

	s.mu.Lock()
	s.entries[claimedID] = ref
	if claimedID >= s.nextID {
		s.nextID = claimedID + 1
	}
	s.mu.Unlock()

	return ref, nil
}

// Read returns the full on-disk bytes for the artifact identified by id.
func (s *Store) Read(id int) ([]byte, error) {
	if s == nil {
		return nil, ErrStoreUnavailable
	}
	s.mu.RLock()
	meta, ok := s.entries[id]
	s.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: artifact://%d", ErrNotFound, id)
	}
	data, err := os.ReadFile(meta.Path)
	if err != nil {
		return nil, fmt.Errorf("read artifact://%d: %w", id, err)
	}
	return data, nil
}

// ReadRange returns 1-indexed inclusive lines [startLine..endLine] and the
// total line count of the artifact identified by id.
func (s *Store) ReadRange(id, startLine, endLine int) (string, int, error) {
	data, err := s.Read(id)
	if err != nil {
		return "", 0, err
	}
	lines := splitLinesPreserve(string(data))
	total := len(lines)
	if total == 0 {
		return "", 0, nil
	}
	if startLine < 1 {
		startLine = 1
	}
	if endLine <= 0 || endLine > total {
		endLine = total
	}
	if startLine > total || startLine > endLine {
		return "", total, nil
	}
	return strings.Join(lines[startLine-1:endLine], "\n"), total, nil
}

// List returns metadata for all tracked artifacts sorted by ID ascending.
func (s *Store) List() []ArtifactMeta {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	out := make([]ArtifactMeta, 0, len(s.entries))
	for _, meta := range s.entries {
		out = append(out, meta)
	}
	s.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

// ListForSession returns a deterministic ID-sorted snapshot of spilled artifacts
// belonging to sessionID. When sessionID is empty, all artifacts are returned.
func (s *Store) ListForSession(sessionID string) []ArtifactMeta {
	if s == nil {
		return nil
	}
	target := strings.TrimSpace(sessionID)
	if target == "" {
		return s.List()
	}
	s.mu.RLock()
	var out []ArtifactMeta
	for _, meta := range s.entries {
		if meta.SessionID == target {
			out = append(out, meta)
		}
	}
	s.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		return out[i].ID < out[j].ID
	})
	return out
}

// ProcessCommandOutput enforces the Spill-Before-Minimize safety invariant:
// lossy minimized output NEVER replaces raw output unless the raw output was
// first spilled to disk and assigned an artifact://N URI. If spilling fails,
// it falls back to raw head+tail truncation with an explicit spill-failure notice.
func ProcessCommandOutput(store *Store, sessionID, cmd string, exitCode int, raw []byte, rawOnly bool) ProcessedOutput {
	rawLines := countLinesBytes(raw)
	exceedsInline := len(raw) > InlineMaxBytes || rawLines > InlineMaxLines || hasOversizedLine(raw, MaxLineBytes)

	var minimized string
	var applied bool
	if !rawOnly {
		minimized, applied = Minimize(cmd, exitCode, raw)
	}

	if !exceedsInline && !applied {
		return ProcessedOutput{
			Text:      string(raw),
			Minimized: false,
			Spilled:   false,
		}
	}

	// Spill raw FIRST before ever returning lossy minimized output.
	ref, err := store.Spill(sessionID, raw)
	if err != nil {
		fallback := truncateRawHeadTail(string(raw), InlineMaxBytes, InlineMaxLines)
		notice := fmt.Sprintf("[artifact spill failed: %v; returning truncated raw output]", err)
		if fallback == "" {
			fallback = notice
		} else {
			fallback = strings.TrimRight(fallback, "\n") + "\n" + notice
		}
		return ProcessedOutput{
			Text:       fallback,
			Minimized:  false,
			Spilled:    false,
			SpillError: err.Error(),
		}
	}

	trailer := fmt.Sprintf("[raw: %s]", ref.URI)
	if !rawOnly && applied {
		body := strings.TrimRight(minimized, "\n")
		if len(body) > InlineMaxBytes-len(trailer)-2 {
			body = truncateRawHeadTail(body, InlineMaxBytes-len(trailer)-2, InlineMaxLines)
		}
		out := trailer
		if body != "" {
			out = body + "\n" + trailer
		}
		return ProcessedOutput{
			Text:      out,
			Minimized: true,
			Spilled:   true,
			Artifact:  &ref,
		}
	}

	inline := truncateRawHeadTail(string(raw), InlineMaxBytes-len(trailer)-2, InlineMaxLines)
	out := trailer
	if inline != "" {
		out = strings.TrimRight(inline, "\n") + "\n" + trailer
	}
	return ProcessedOutput{
		Text:      out,
		Minimized: false,
		Spilled:   true,
		Artifact:  &ref,
	}
}

func (s *Store) scanExistingRootLocked() {
	dir := artifactsDir(s.root)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		name := ent.Name()
		if validateSessionID(name) != nil {
			continue
		}
		sessionDir := filepath.Join(dir, name)
		s.scanSessionDirLocked(sessionDir)
		s.scannedDirs[sessionDir] = true
	}
}

func (s *Store) scanSessionDirLocked(sessionDir string) {
	entries, err := os.ReadDir(sessionDir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".log") {
			continue
		}
		numStr := strings.TrimSuffix(name, ".log")
		id, convErr := strconv.Atoi(numStr)
		if convErr != nil || id <= 0 {
			continue
		}
		if id >= s.nextID {
			s.nextID = id + 1
		}
	}
}

func validateSessionID(sessionID string) error {
	if sessionID == "" || len(sessionID) > 128 || sessionID == "." || sessionID == ".." {
		return fmt.Errorf("%w: %q", ErrInvalidSessionID, sessionID)
	}
	if strings.Contains(sessionID, "..") {
		return fmt.Errorf("%w: %q", ErrInvalidSessionID, sessionID)
	}
	for i := 0; i < len(sessionID); i++ {
		c := sessionID[i]
		if !isSessionIDChar(c) {
			return fmt.Errorf("%w: %q", ErrInvalidSessionID, sessionID)
		}
	}
	return nil
}

func isSessionIDChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
}

func (s *Store) allocNextID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nextID < 1 {
		s.nextID = 1
	}
	id := s.nextID
	s.nextID++
	return id
}

func (s *Store) claimNextArtifactSlot(sessionDir string) (int, string, error) {
	const maxAttempts = 10000
	for range maxAttempts {
		id := s.allocNextID()
		targetPath := filepath.Join(sessionDir, fmt.Sprintf("%d.log", id))
		f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return 0, "", fmt.Errorf("claim artifact %q: %w", targetPath, err)
		}
		if closeErr := f.Close(); closeErr != nil {
			_ = os.Remove(targetPath)
			return 0, "", fmt.Errorf("close claimed artifact %q: %w", targetPath, closeErr)
		}
		return id, targetPath, nil
	}
	return 0, "", fmt.Errorf("exhausted artifact ID slots in %q", sessionDir)
}

func stageAndCommitArtifact(targetPath string, head, notice, tail []byte) (int64, int, error) {
	var randBuf [8]byte
	if _, err := rand.Read(randBuf[:]); err != nil {
		return 0, 0, fmt.Errorf("generate artifact temp suffix: %w", err)
	}
	tmpPath := targetPath + ".tmp-" + hex.EncodeToString(randBuf[:])
	tmp, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, 0, fmt.Errorf("create artifact temp file: %w", err)
	}

	cleanupTmp := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	var written int64
	var newlineCount int
	var lastByte byte
	var hasBytes bool

	for _, chunk := range [][]byte{head, notice, tail} {
		if len(chunk) == 0 {
			continue
		}
		n, writeErr := tmp.Write(chunk)
		if writeErr != nil {
			cleanupTmp()
			return 0, 0, fmt.Errorf("write artifact temp file: %w", writeErr)
		}
		if n != len(chunk) {
			cleanupTmp()
			return 0, 0, fmt.Errorf("short write to artifact temp file: wrote %d of %d", n, len(chunk))
		}
		written += int64(n)
		newlineCount += bytes.Count(chunk, []byte{'\n'})
		lastByte = chunk[len(chunk)-1]
		hasBytes = true
	}

	if err := tmp.Sync(); err != nil {
		cleanupTmp()
		return 0, 0, fmt.Errorf("sync artifact temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return 0, 0, fmt.Errorf("close artifact temp file: %w", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return 0, 0, fmt.Errorf("rename artifact temp file: %w", err)
	}

	lines := newlineCount
	if hasBytes && lastByte != '\n' {
		lines++
	}
	return written, lines, nil
}

func formatTruncationNotice(headBytes, tailBytes, totalBytes, droppedBytes int64) string {
	return fmt.Sprintf(
		"\n[ARTIFACT TRUNCATED: kept first %d + last %d of %d; %d elided from the middle]\n",
		headBytes, tailBytes, totalBytes, droppedBytes,
	)
}

func countLinesBytes(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := bytes.Count(b, []byte{'\n'})
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

func hasOversizedLine(b []byte, maxLineBytes int) bool {
	if maxLineBytes <= 0 || len(b) <= maxLineBytes {
		return false
	}
	start := 0
	for start < len(b) {
		idx := bytes.IndexByte(b[start:], '\n')
		var lineLen int
		if idx < 0 {
			lineLen = len(b) - start
			return lineLen > maxLineBytes
		}
		lineLen = idx
		if lineLen > maxLineBytes {
			return true
		}
		start += idx + 1
	}
	return false
}

func splitLinesPreserve(s string) []string {
	if s == "" {
		return nil
	}
	trimmed := strings.TrimSuffix(s, "\n")
	if trimmed == "" {
		return []string{""}
	}
	return strings.Split(trimmed, "\n")
}

func truncateRawHeadTail(text string, maxBytes, maxLines int) string {
	if maxBytes <= 0 {
		maxBytes = InlineMaxBytes
	}
	if maxLines <= 0 {
		maxLines = InlineMaxLines
	}

	// Apply per-line UTF-8 rune-safe 768B column cap first.
	lines := splitLinesPreserve(text)
	for i, line := range lines {
		lines[i] = capLineUTF8(line, MaxLineBytes)
	}

	// Cap line count by keeping head + tail lines.
	if len(lines) > maxLines {
		headCount := maxLines / 2
		tailCount := max(maxLines-headCount-1, 1)
		omitted := len(lines) - headCount - tailCount
		if omitted > 0 {
			marker := fmt.Sprintf("[...%d lines elided...]", omitted)
			capped := make([]string, 0, headCount+1+tailCount)
			capped = append(capped, lines[:headCount]...)
			capped = append(capped, marker)
			capped = append(capped, lines[len(lines)-tailCount:]...)
			lines = capped
		}
	}

	joined := strings.Join(lines, "\n")
	if len(joined) <= maxBytes {
		return joined
	}

	// Cap byte budget via UTF-8 rune-safe head + tail middle elision.
	marker := "\n[...output truncated...]\n"
	if maxBytes <= len(marker)+16 {
		return floorUTF8(joined, maxBytes)
	}
	avail := maxBytes - len(marker)
	headBudget := avail / 2
	tailBudget := avail - headBudget
	head := floorUTF8(joined, headBudget)
	tail := ceilTailUTF8(joined, tailBudget)
	return head + marker + tail
}

func capLineUTF8(line string, maxBytes int) string {
	if maxBytes <= 0 || len(line) <= maxBytes {
		return line
	}
	const ellipsis = "\u2026" // 3 bytes in UTF-8
	if maxBytes <= len(ellipsis) {
		return floorUTF8(line, maxBytes)
	}
	return floorUTF8(line, maxBytes-len(ellipsis)) + ellipsis
}

func floorUTF8(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	i := limit
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

func ceilTailUTF8(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if len(s) <= limit {
		return s
	}
	start := len(s) - limit
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
