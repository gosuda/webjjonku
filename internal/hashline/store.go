package hashline

import (
	"container/list"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"gosuda.org/webjjonku/internal/chatctx"
)

// MaxChatStates bounds per-chat clipboard and no-op tracking entries in EditStore.
const MaxChatStates = 1024

var (
	// ErrNoopStop is returned when an identical no-op patch is repeated NoopHardLimit times.
	ErrNoopStop = errors.New("STOP: identical no-op edit repeated 3 consecutive times")
	// ErrUnseenLines is wrapped when a patch references lines not yet observed in EditStore.
	ErrUnseenLines = errors.New("unseen anchor lines")
	// ErrTagMismatch is wrapped when a file's tag does not match and recovery cannot apply safely.
	ErrTagMismatch = errors.New("file tag mismatch")
	// ErrBinaryFile is wrapped when an edit targets a file containing NUL bytes.
	ErrBinaryFile = errors.New("binary file containing NUL bytes")
	// ErrFileExists is wrapped when a [PATH#NEW] section targets a file that already exists.
	ErrFileExists = errors.New("file already exists")
)

// ApplyOptions configures optional hooks for EditStore.ApplyWithOptions.
type ApplyOptions struct {
	// ChatID isolates clipboard registers, seen-line provenance, and consecutive
	// no-op detection per chat session. Empty defaults to chatctx.DefaultID.
	ChatID string
	// Unmask, when non-nil, restores secret placeholders in PUT payload lines
	// strictly at the edit boundary (never on paths or directive headers).
	Unmask func(string) (string, error)
	// Prepare, when non-nil, runs before the first write, and an error ends the edit. It gets
	// the canonical paths of the files that change. An edit that does not work or changes
	// nothing does not call it. If another file has to change afterwards, it runs again for
	// that one. Other edits do not wait for it, so it can take long.
	Prepare func(paths []string) error
}

// FileIO abstracts filesystem operations for EditStore.Apply so callers can
// plug in workspace-confined roots (*os.Root) or in-memory test fakes.
type FileIO interface {
	ResolveCanonical(path string) (string, error)
	// ReadFile returns bytes and permissions from the same open file.
	ReadFile(canonical string) ([]byte, os.FileMode, error)
	// WriteFileAtomic returns the installed permissions. A nil perm preserves
	// existing permissions or uses the creation default; otherwise it is exact.
	WriteFileAtomic(canonical string, data []byte, perm *os.FileMode) (os.FileMode, error)
	// RemoveFile returns the permissions of the removed file.
	RemoveFile(canonical string) (os.FileMode, error)
	RenameFile(oldCanonical, newCanonical string) error
}

// OSFileIO is a standard-library FileIO implementation rooted at BaseDir.
type OSFileIO struct {
	BaseDir string
}

var _ FileIO = (*OSFileIO)(nil)

// ResolveCanonical resolves path relative to BaseDir (if relative) and returns
// a cleaned absolute canonical path.
func (o *OSFileIO) ResolveCanonical(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("empty file path")
	}
	p := path
	if !filepath.IsAbs(p) && o.BaseDir != "" {
		p = filepath.Join(o.BaseDir, p)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolving path %q: %w", path, err)
	}
	return filepath.Clean(abs), nil
}

// ReadFile reads the contents and permissions of canonical.
func (o *OSFileIO) ReadFile(canonical string) ([]byte, os.FileMode, error) {
	f, err := os.Open(canonical)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	data, err := io.ReadAll(f)
	return data, info.Mode().Perm(), err
}

// WriteFileAtomic installs the contents and permissions together by rename.
func (o *OSFileIO) WriteFileAtomic(canonical string, data []byte, perm *os.FileMode) (os.FileMode, error) {
	mode := os.FileMode(0o644)
	if perm != nil {
		mode = perm.Perm()
	} else if info, err := os.Stat(canonical); err == nil {
		mode = info.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}
	return writeAtomic(canonical, data, mode)
}

func writeAtomic(canonical string, data []byte, mode os.FileMode) (os.FileMode, error) {
	dir := filepath.Dir(canonical)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, fmt.Errorf("creating directory %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".hashline-tmp-*")
	if err != nil {
		return 0, fmt.Errorf("creating temp file in %q: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("writing temp file %q: %w", tmpName, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("chmod temp file %q: %w", tmpName, err)
	}
	info, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("stat temp file %q: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, fmt.Errorf("syncing temp file %q: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return 0, fmt.Errorf("closing temp file %q: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, canonical); err != nil {
		return 0, fmt.Errorf("renaming %q to %q: %w", tmpName, canonical, err)
	}
	cleanup = false
	return info.Mode().Perm(), nil
}

// RemoveFile deletes canonical and returns its prior permissions.
func (o *OSFileIO) RemoveFile(canonical string) (os.FileMode, error) {
	info, err := os.Stat(canonical)
	if err != nil {
		return 0, err
	}
	return info.Mode().Perm(), os.Remove(canonical)
}

// RenameFile renames oldCanonical to newCanonical, creating parent directories if needed.
func (o *OSFileIO) RenameFile(oldCanonical, newCanonical string) error {
	if err := os.MkdirAll(filepath.Dir(newCanonical), 0o755); err != nil {
		return fmt.Errorf("creating destination directory for %q: %w", newCanonical, err)
	}
	return os.Rename(oldCanonical, newCanonical)
}

// LineRange is an inclusive 1-based line interval used for retired provenance compression.
type LineRange struct {
	Start int
	End   int
}

type chatSeenState struct {
	unrestricted bool
	lines        map[int]struct{}
}

func (c *chatSeenState) cloneLines() map[int]struct{} {
	if c == nil || c.unrestricted {
		return nil
	}
	if c.lines == nil {
		return map[int]struct{}{0: {}}
	}
	return maps.Clone(c.lines)
}

// Snapshot is an immutable point-in-time record of a tracked file version.
// SeenLines == nil means unrestricted provenance (every line is considered seen).
// SeenLines != nil means restricted provenance (only listed 1-based lines are seen;
// sentinel 0 keeps a zero-line snapshot restricted).
type Snapshot struct {
	Path       string
	Tag        string
	Text       string
	Lines      []string
	PayloadSum uint64
	SeenLines  map[int]struct{}
	ByteSize   int64

	hasDefaultSeen bool
	seenByChat     map[string]*chatSeenState
}

func (s *Snapshot) clone() Snapshot {
	return s.cloneFor(chatctx.DefaultID)
}

func (s *Snapshot) cloneFor(chatID string) Snapshot {
	cp := Snapshot{
		Path:       s.Path,
		Tag:        s.Tag,
		Text:       s.Text,
		Lines:      slices.Clone(s.Lines),
		PayloadSum: s.PayloadSum,
		ByteSize:   s.ByteSize,
	}
	if !chatctx.IsExplicitID(chatID) {
		if s.SeenLines != nil {
			cp.SeenLines = maps.Clone(s.SeenLines)
		}
		return cp
	}
	if st, ok := s.seenByChat[chatID]; ok {
		cp.SeenLines = st.cloneLines()
	} else {
		cp.SeenLines = map[int]struct{}{0: {}}
	}
	return cp
}

func (s *Snapshot) hasSeenEntryFor(chatID string) bool {
	if !chatctx.IsExplicitID(chatID) {
		return s.hasDefaultSeen
	}
	_, ok := s.seenByChat[chatID]
	return ok
}

func (s *Snapshot) seenMapFor(chatID string) map[int]struct{} {
	if !chatctx.IsExplicitID(chatID) {
		return s.SeenLines
	}
	if st, ok := s.seenByChat[chatID]; ok {
		if st.unrestricted {
			return nil
		}
		return st.lines
	}
	return map[int]struct{}{0: {}}
}

// ApplyResult summarizes the outcome of EditStore.Apply.
type ApplyResult struct {
	Output      string
	Modified    []string
	Removed     []string
	Moved       map[string]string
	Warnings    []string
	Stopped     bool
	NoopCount   int
	Aborted     bool
	SectionTags map[string]string
	Changes     []FileChange
}

type pathHistory struct {
	canonical string
	versions  []*Snapshot
	lruElem   *list.Element
}

type retiredKey struct {
	chatID     string
	path       string
	payloadSum uint64
}

type retiredEntry struct {
	key    retiredKey
	ranges []LineRange
}

type editChatState struct {
	chatID           string
	clipboard        *Clipboard
	lastNoopKey      string
	consecutiveNoops int
	elem             *list.Element
}

// EditStore is a thread-safe singleton tracking file snapshots, per-chat seen-line
// provenance, retired provenance ranges, transactional clipboard registers,
// and consecutive no-op detection.
type EditStore struct {
	applyMu sync.Mutex   // serializes Apply transactions (lock order: applyMu -> mu)
	mu      sync.RWMutex // guards histories, lru, retainedBytes, retired*, clipboard, noop state, chatStates

	maxPaths           int
	maxVersionsPerPath int
	maxTotalBytes      int64

	histories     map[string]*pathHistory
	lru           *list.List // front = MRU, back = LRU; Value = *pathHistory
	retainedBytes int64

	retiredQueue       *list.List // FIFO queue of *retiredEntry; front = oldest
	retiredIndex       map[retiredKey]*list.Element
	totalRetiredRanges int

	clipboard *Clipboard

	lastNoopKey      string
	consecutiveNoops int

	chatStates map[string]*editChatState
	chatOrder  *list.List // front = MRU, back = LRU; Value = *editChatState
}

// NewEditStore constructs an EditStore with the standard default limits
// (256 paths, 4 versions/path, 64 MiB retained snapshot budget).
func NewEditStore() *EditStore {
	return NewEditStoreWithLimits(DefaultMaxPaths, DefaultMaxVersionsPerPath, DefaultMaxTotalBytes)
}

// NewEditStoreWithLimits constructs an EditStore with custom LRU limits.
func NewEditStoreWithLimits(maxPaths, maxVersionsPerPath int, maxTotalBytes int64) *EditStore {
	if maxPaths < 1 {
		maxPaths = 1
	}
	if maxVersionsPerPath < 1 {
		maxVersionsPerPath = 1
	}
	if maxTotalBytes < 1 {
		maxTotalBytes = 1
	}
	return &EditStore{
		maxPaths:           maxPaths,
		maxVersionsPerPath: maxVersionsPerPath,
		maxTotalBytes:      maxTotalBytes,
		histories:          make(map[string]*pathHistory),
		lru:                list.New(),
		retiredQueue:       list.New(),
		retiredIndex:       make(map[retiredKey]*list.Element),
		clipboard:          NewClipboard(),
		chatStates:         make(map[string]*editChatState),
		chatOrder:          list.New(),
	}
}

func normalizeEditChatID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return chatctx.DefaultID
	}
	return trimmed
}

func (s *EditStore) touchChatStateLocked(chatID string) *editChatState {
	if s.chatStates == nil {
		s.chatStates = make(map[string]*editChatState)
	}
	if s.chatOrder == nil {
		s.chatOrder = list.New()
	}
	if st, ok := s.chatStates[chatID]; ok {
		s.chatOrder.MoveToFront(st.elem)
		return st
	}
	st := &editChatState{
		chatID:    chatID,
		clipboard: NewClipboard(),
	}
	st.elem = s.chatOrder.PushFront(st)
	s.chatStates[chatID] = st
	for len(s.chatStates) > MaxChatStates {
		back := s.chatOrder.Back()
		if back == nil {
			break
		}
		old := back.Value.(*editChatState)
		s.chatOrder.Remove(back)
		delete(s.chatStates, old.chatID)
	}
	return st
}

func (s *EditStore) startClipboardBatch(chatID string) *Clipboard {
	chatID = normalizeEditChatID(chatID)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !chatctx.IsExplicitID(chatID) {
		return s.clipboard.StartBatch()
	}
	if st, ok := s.chatStates[chatID]; ok && st.clipboard != nil {
		return st.clipboard.StartBatch()
	}
	return NewClipboard()
}

func (s *EditStore) commitClipboardAndResetNoop(chatID string, workClip *Clipboard) {
	chatID = normalizeEditChatID(chatID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !chatctx.IsExplicitID(chatID) {
		s.clipboard.CommitFrom(workClip)
		s.lastNoopKey = ""
		s.consecutiveNoops = 0
		return
	}
	st := s.touchChatStateLocked(chatID)
	st.clipboard.CommitFrom(workClip)
	st.lastNoopKey = ""
	st.consecutiveNoops = 0
}

func (s *EditStore) recordNoop(chatID, noopKey string) int {
	chatID = normalizeEditChatID(chatID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !chatctx.IsExplicitID(chatID) {
		if s.lastNoopKey == noopKey {
			s.consecutiveNoops++
		} else {
			s.lastNoopKey = noopKey
			s.consecutiveNoops = 1
		}
		return s.consecutiveNoops
	}
	st := s.touchChatStateLocked(chatID)
	if st.lastNoopKey == noopKey {
		st.consecutiveNoops++
	} else {
		st.lastNoopKey = noopKey
		st.consecutiveNoops = 1
	}
	return st.consecutiveNoops
}

// RecordSnapshot records a file snapshot and returns its 4-hex tag.
// Files > 64 MiB return "" without recording. Files > 4 MiB return their tag
// without retaining snapshot text or provenance.
// Passing seen == nil marks the snapshot unrestricted; passing a non-nil slice
// restricts provenance to those lines (inserting sentinel 0 if empty).
func (s *EditStore) RecordSnapshot(canonical, text string, seen []int) string {
	return s.RecordSnapshotFor(chatctx.DefaultID, canonical, text, seen)
}

// RecordSnapshotFor records a file snapshot and updates seen-line provenance strictly for chatID.
func (s *EditStore) RecordSnapshotFor(chatID, canonical, text string, seen []int) string {
	return s.recordVersion(chatID, canonical, text, seen, snapshotRead)
}

// RecordEdit records a post-edit file snapshot, carrying unshifted unchanged
// previously-seen lines from the prior version via Myers diff (bounded by
// CarryMaxEdits) and unioning them with seen.
func (s *EditStore) RecordEdit(canonical, text string, seen []int) string {
	return s.RecordEditFor(chatctx.DefaultID, canonical, text, seen)
}

// RecordEditFor records a post-edit file snapshot and carries seen-line provenance strictly for chatID.
func (s *EditStore) RecordEditFor(chatID, canonical, text string, seen []int) string {
	return s.recordVersion(chatID, canonical, text, seen, snapshotEdit)
}

type snapshotOrigin uint8

const (
	snapshotRead snapshotOrigin = iota
	snapshotEdit
)

func (s *EditStore) recordVersion(chatID, canonical, text string, seen []int, origin snapshotOrigin) string {
	if len(text) > MaxTaggedFileBytes {
		return ""
	}
	tag := FileHash(text)
	if len(text) > MaxSnapshotFileBytes {
		return tag
	}
	tf := parseTextFormat(text)
	normalized, lines := tf.normalized, tf.lines
	payloadSum := PayloadHash(normalized)
	chatID = normalizeEditChatID(chatID)
	s.mu.Lock()
	defer s.mu.Unlock()
	hist := s.touchPathLocked(canonical)
	for i, ver := range hist.versions {
		if ver.Tag == tag && ver.PayloadSum == payloadSum {
			s.mergeSeenIntoVersionLocked(ver, chatID, seen)
			if i != len(hist.versions)-1 {
				hist.versions = append(hist.versions[:i], hist.versions[i+1:]...)
				hist.versions = append(hist.versions, ver)
			}
			return tag
		}
	}

	var prev *Snapshot
	if len(hist.versions) > 0 {
		prev = hist.versions[len(hist.versions)-1]
	}

	var seenSet map[int]struct{}
	if seen != nil {
		seenSet = make(map[int]struct{}, len(seen))
		if origin == snapshotEdit && prev != nil && prev.hasSeenEntryFor(chatID) {
			carried := CarriedSeenLines(prev.Lines, lines, prev.seenMapFor(chatID))
			maps.Copy(seenSet, carried)
		}
		if retiredRanges, ok := s.popRetiredLocked(retiredKey{chatID: chatID, path: canonical, payloadSum: payloadSum}); ok {
			expandRetiredRangesInto(retiredRanges, seenSet)
		}
		seenSet = mergeSeenLines(seenSet, seen)
	} else {
		// Unrestricted snapshot supersedes any retired restricted entry for the same content.
		s.popRetiredLocked(retiredKey{chatID: chatID, path: canonical, payloadSum: payloadSum})
	}

	snap := &Snapshot{
		Path:       canonical,
		Tag:        tag,
		Text:       normalized,
		Lines:      lines,
		PayloadSum: payloadSum,
		ByteSize:   int64(len(normalized)),
	}
	if chatctx.IsExplicitID(chatID) {
		snap.seenByChat = map[string]*chatSeenState{
			chatID: {
				unrestricted: seen == nil,
				lines:        seenSet,
			},
		}
		// Keep default chat provenance restricted until default actually observes this version.
		snap.SeenLines = map[int]struct{}{0: {}}
	} else {
		snap.hasDefaultSeen = true
		snap.SeenLines = seenSet
	}

	hist.versions = append(hist.versions, snap)
	s.retainedBytes += snap.ByteSize

	s.evictLocked(hist)
	return tag
}

func (s *EditStore) mergeSeenIntoVersionLocked(ver *Snapshot, chatID string, seen []int) {
	if !chatctx.IsExplicitID(chatID) {
		if !ver.hasDefaultSeen {
			ver.hasDefaultSeen = true
			ver.SeenLines = nil
		} else if ver.SeenLines == nil {
			return
		}
		ver.SeenLines = mergeSeenLines(ver.SeenLines, seen)
		return
	}

	if ver.seenByChat == nil {
		ver.seenByChat = make(map[string]*chatSeenState)
	}
	st, exists := ver.seenByChat[chatID]
	if !exists {
		st = &chatSeenState{}
		ver.seenByChat[chatID] = st
	} else if st.unrestricted {
		return
	}
	st.lines = mergeSeenLines(st.lines, seen)
	st.unrestricted = st.lines == nil
}

func mergeSeenLines(lines map[int]struct{}, seen []int) map[int]struct{} {
	if seen == nil {
		return nil
	}
	if lines == nil {
		lines = make(map[int]struct{}, len(seen))
	}
	for _, ln := range seen {
		lines[ln] = struct{}{}
	}
	if len(lines) == 0 {
		lines[0] = struct{}{}
	}
	return lines
}

// RecordSeenLines adds 1-based line numbers to the seen_lines set of the
// matching (canonical, tag) snapshot if it exists and is restricted.
func (s *EditStore) RecordSeenLines(canonical, tag string, lines []int) {
	s.RecordSeenLinesFor(chatctx.DefaultID, canonical, tag, lines)
}

// RecordSeenLinesFor adds 1-based line numbers to chatID's seen_lines set on the
// matching (canonical, tag) snapshot.
func (s *EditStore) RecordSeenLinesFor(chatID, canonical, tag string, lines []int) {
	chatID = normalizeEditChatID(chatID)
	upperTag := strings.ToUpper(tag)
	s.mu.Lock()
	defer s.mu.Unlock()

	hist, ok := s.histories[canonical]
	if !ok {
		return
	}
	s.lru.MoveToFront(hist.lruElem)
	for _, ver := range slices.Backward(hist.versions) {
		if ver.Tag == upperTag {
			s.mergeSeenIntoVersionLocked(ver, chatID, lines)
			return
		}
	}
}

// ByHash looks up a retained snapshot matching (canonical, tag).
func (s *EditStore) ByHash(canonical, tag string) (Snapshot, bool) {
	return s.ByHashFor(chatctx.DefaultID, canonical, tag)
}

// ByHashFor looks up a retained snapshot matching (canonical, tag) observed by chatID.
func (s *EditStore) ByHashFor(chatID, canonical, tag string) (Snapshot, bool) {
	chatID = normalizeEditChatID(chatID)
	upperTag := strings.ToUpper(tag)
	s.mu.RLock()
	defer s.mu.RUnlock()

	hist, ok := s.histories[canonical]
	if !ok {
		return Snapshot{}, false
	}
	for _, ver := range slices.Backward(hist.versions) {
		if ver.Tag == upperTag {
			if !ver.hasSeenEntryFor(chatID) {
				return Snapshot{}, false
			}
			return ver.cloneFor(chatID), true
		}
	}
	return Snapshot{}, false
}

// hasAnyVersion reports whether any chat has retained a snapshot for (canonical, tag).
func (s *EditStore) hasAnyVersion(canonical, tag string) bool {
	upperTag := strings.ToUpper(tag)
	s.mu.RLock()
	defer s.mu.RUnlock()
	hist, ok := s.histories[canonical]
	if !ok {
		return false
	}
	for _, v := range slices.Backward(hist.versions) {
		if v.Tag == upperTag {
			return true
		}
	}
	return false
}

// seenLinesForContentFor looks up retired restricted seen_lines provenance for
// (chatID, canonical, payloadSum) after LRU eviction from active histories.
func (s *EditStore) seenLinesForContentFor(chatID, canonical string, payloadSum uint64) (map[int]struct{}, bool) {
	chatID = normalizeEditChatID(chatID)
	s.mu.RLock()
	defer s.mu.RUnlock()

	elem, ok := s.retiredIndex[retiredKey{chatID: chatID, path: canonical, payloadSum: payloadSum}]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*retiredEntry)
	seen := make(map[int]struct{})
	expandRetiredRangesInto(entry.ranges, seen)
	if len(seen) == 0 {
		seen[0] = struct{}{}
	}
	return seen, true
}

// Latest returns the most recently recorded snapshot for canonical, if any.
func (s *EditStore) Latest(canonical string) (Snapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	hist, ok := s.histories[canonical]
	if !ok || len(hist.versions) == 0 {
		return Snapshot{}, false
	}
	return hist.versions[len(hist.versions)-1].clone(), true
}

func (s *EditStore) retainedVersionsFor(chatID, canonical string) []Snapshot {
	chatID = normalizeEditChatID(chatID)
	s.mu.RLock()
	defer s.mu.RUnlock()

	hist, ok := s.histories[canonical]
	if !ok || len(hist.versions) == 0 {
		return nil
	}
	out := make([]Snapshot, 0, len(hist.versions))
	for _, ver := range hist.versions {
		if !ver.hasSeenEntryFor(chatID) {
			continue
		}
		out = append(out, ver.cloneFor(chatID))
	}
	return out
}

func (s *EditStore) removePathLocked(canonical string) {
	hist, ok := s.histories[canonical]
	if !ok {
		return
	}
	for _, ver := range hist.versions {
		s.retainedBytes -= ver.ByteSize
	}
	s.lru.Remove(hist.lruElem)
	delete(s.histories, canonical)
}

func (s *EditStore) touchPathLocked(canonical string) *pathHistory {
	if hist, ok := s.histories[canonical]; ok {
		s.lru.MoveToFront(hist.lruElem)
		return hist
	}
	hist := &pathHistory{canonical: canonical}
	hist.lruElem = s.lru.PushFront(hist)
	s.histories[canonical] = hist
	return hist
}

func (s *EditStore) evictLocked(touched *pathHistory) {
	for len(touched.versions) > s.maxVersionsPerPath {
		evicted := touched.versions[0]
		touched.versions = touched.versions[1:]
		s.retainedBytes -= evicted.ByteSize
		s.retireSnapshotLocked(evicted)
	}

	for len(s.histories) > s.maxPaths {
		back := s.lru.Back()
		if back == nil {
			break
		}
		hist := back.Value.(*pathHistory)
		for _, ver := range hist.versions {
			s.retainedBytes -= ver.ByteSize
			s.retireSnapshotLocked(ver)
		}
		s.lru.Remove(back)
		delete(s.histories, hist.canonical)
	}

	for s.retainedBytes > s.maxTotalBytes && s.lru.Len() > 0 {
		back := s.lru.Back()
		hist := back.Value.(*pathHistory)
		if len(hist.versions) == 0 {
			s.lru.Remove(back)
			delete(s.histories, hist.canonical)
			continue
		}
		evicted := hist.versions[0]
		hist.versions = hist.versions[1:]
		s.retainedBytes -= evicted.ByteSize
		s.retireSnapshotLocked(evicted)
		if len(hist.versions) == 0 {
			s.lru.Remove(back)
			delete(s.histories, hist.canonical)
		}
	}
}

func (s *EditStore) retireSnapshotLocked(snap *Snapshot) {
	if snap == nil {
		return
	}
	if snap.hasDefaultSeen && snap.SeenLines != nil {
		s.retireSeenMapLocked(chatctx.DefaultID, snap.Path, snap.PayloadSum, snap.SeenLines)
	}
	for chatID, st := range snap.seenByChat {
		if st != nil && !st.unrestricted && st.lines != nil {
			s.retireSeenMapLocked(chatID, snap.Path, snap.PayloadSum, st.lines)
		}
	}
}

func (s *EditStore) retireSeenMapLocked(chatID, path string, payloadSum uint64, seen map[int]struct{}) {
	ranges := compressSeenLines(seen)
	if len(ranges) == 0 {
		return
	}
	if len(ranges) > MaxRetiredRanges {
		ranges = ranges[:MaxRetiredRanges]
	}

	key := retiredKey{chatID: chatID, path: path, payloadSum: payloadSum}
	if existingElem, ok := s.retiredIndex[key]; ok {
		existing := existingElem.Value.(*retiredEntry)
		mergedSet := make(map[int]struct{})
		expandRetiredRangesInto(existing.ranges, mergedSet)
		expandRetiredRangesInto(ranges, mergedSet)
		merged := compressSeenLines(mergedSet)
		if len(merged) > MaxRetiredRanges {
			merged = merged[:MaxRetiredRanges]
		}
		s.totalRetiredRanges -= len(existing.ranges)
		existing.ranges = merged
		s.totalRetiredRanges += len(merged)
		s.retiredQueue.MoveToBack(existingElem)
	} else {
		entry := &retiredEntry{key: key, ranges: ranges}
		elem := s.retiredQueue.PushBack(entry)
		s.retiredIndex[key] = elem
		s.totalRetiredRanges += len(ranges)
	}

	for s.totalRetiredRanges > MaxRetiredRanges && s.retiredQueue.Len() > 0 {
		front := s.retiredQueue.Front()
		old := front.Value.(*retiredEntry)
		s.retiredQueue.Remove(front)
		delete(s.retiredIndex, old.key)
		s.totalRetiredRanges -= len(old.ranges)
	}
}

func (s *EditStore) popRetiredLocked(key retiredKey) ([]LineRange, bool) {
	elem, ok := s.retiredIndex[key]
	if !ok {
		return nil, false
	}
	entry := elem.Value.(*retiredEntry)
	s.retiredQueue.Remove(elem)
	delete(s.retiredIndex, key)
	s.totalRetiredRanges -= len(entry.ranges)
	return entry.ranges, true
}

func compressSeenLines(seen map[int]struct{}) []LineRange {
	if len(seen) == 0 {
		return nil
	}
	nums := make([]int, 0, len(seen))
	hasPositive := false
	for k := range seen {
		if k > 0 {
			nums = append(nums, k)
			hasPositive = true
		}
	}
	if !hasPositive {
		return []LineRange{{Start: 0, End: 0}}
	}
	sort.Ints(nums)
	ranges := make([]LineRange, 0, 8)
	cur := LineRange{Start: nums[0], End: nums[0]}
	for _, n := range nums[1:] {
		if n == cur.End+1 {
			cur.End = n
		} else if n > cur.End {
			ranges = append(ranges, cur)
			cur = LineRange{Start: n, End: n}
		}
	}
	ranges = append(ranges, cur)
	return ranges
}

func expandRetiredRangesInto(ranges []LineRange, dst map[int]struct{}) {
	for _, r := range ranges {
		if r.Start == 0 && r.End == 0 {
			dst[0] = struct{}{}
			continue
		}
		for ln := r.Start; ln <= r.End; ln++ {
			dst[ln] = struct{}{}
		}
	}
}
