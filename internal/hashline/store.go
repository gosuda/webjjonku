package hashline

import (
	"container/list"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
)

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
	// Unmask, when non-nil, restores secret placeholders in PUT payload lines
	// strictly at the edit boundary (never on paths or directive headers).
	Unmask func(string) (string, error)
}

// FileIO abstracts filesystem operations for EditStore.Apply so callers can
// plug in workspace-confined roots (*os.Root) or in-memory test fakes.
type FileIO interface {
	ResolveCanonical(path string) (string, error)
	ReadFile(canonical string) ([]byte, error)
	WriteFileAtomic(canonical string, data []byte) error
	RemoveFile(canonical string) error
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

// ReadFile reads the entire file at canonical.
func (o *OSFileIO) ReadFile(canonical string) ([]byte, error) {
	return os.ReadFile(canonical)
}

// WriteFileAtomic writes data to a temporary file in the same directory, syncs
// it, and atomically renames it over canonical.
func (o *OSFileIO) WriteFileAtomic(canonical string, data []byte) error {
	dir := filepath.Dir(canonical)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating directory %q: %w", dir, err)
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(canonical); err == nil {
		mode = info.Mode().Perm()
	}

	tmp, err := os.CreateTemp(dir, ".hashline-tmp-*")
	if err != nil {
		return fmt.Errorf("creating temp file in %q: %w", dir, err)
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
		return fmt.Errorf("writing temp file %q: %w", tmpName, err)
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file %q: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("syncing temp file %q: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp file %q: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, canonical); err != nil {
		return fmt.Errorf("renaming %q to %q: %w", tmpName, canonical, err)
	}
	cleanup = false
	return nil
}

// RemoveFile deletes canonical from disk.
func (o *OSFileIO) RemoveFile(canonical string) error {
	return os.Remove(canonical)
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
}

func (s *Snapshot) clone() Snapshot {
	cp := Snapshot{
		Path:       s.Path,
		Tag:        s.Tag,
		Text:       s.Text,
		Lines:      slices.Clone(s.Lines),
		PayloadSum: s.PayloadSum,
		ByteSize:   s.ByteSize,
	}
	if s.SeenLines != nil {
		cp.SeenLines = maps.Clone(s.SeenLines)
	}
	return cp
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
	path       string
	payloadSum uint64
}

type retiredEntry struct {
	key    retiredKey
	ranges []LineRange
}

// EditStore is a thread-safe singleton tracking file snapshots, seen-line
// provenance, retired provenance ranges, transactional clipboard registers,
// and consecutive no-op detection.
type EditStore struct {
	applyMu sync.Mutex   // serializes Apply transactions (lock order: applyMu -> mu)
	mu      sync.RWMutex // guards histories, lru, retainedBytes, retired*, clipboard, noop state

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
	}
}

// RecordSnapshot records a file snapshot and returns its 4-hex tag.
// Files > 64 MiB return "" without recording. Files > 4 MiB return their tag
// without retaining snapshot text or provenance.
// Passing seen == nil marks the snapshot unrestricted; passing a non-nil slice
// restricts provenance to those lines (inserting sentinel 0 if empty).
func (s *EditStore) RecordSnapshot(canonical, text string, seen []int) string {
	if len(text) > MaxTaggedFileBytes {
		return ""
	}
	tag := FileHash(text)
	if len(text) > MaxSnapshotFileBytes {
		return tag
	}

	tf := parseTextFormat(text)
	payloadSum := PayloadHash(tf.normalized)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.recordLocked(canonical, tag, tf.normalized, tf.lines, payloadSum, seen, false)
	return tag
}

// RecordEdit records a post-edit file snapshot, carrying unshifted unchanged
// previously-seen lines from the prior version via Myers diff (bounded by
// CarryMaxEdits) and unioning them with seen.
func (s *EditStore) RecordEdit(canonical, text string, seen []int) string {
	if len(text) > MaxTaggedFileBytes {
		return ""
	}
	tag := FileHash(text)
	if len(text) > MaxSnapshotFileBytes {
		return tag
	}

	tf := parseTextFormat(text)
	payloadSum := PayloadHash(tf.normalized)

	s.mu.Lock()
	defer s.mu.Unlock()

	s.recordLocked(canonical, tag, tf.normalized, tf.lines, payloadSum, seen, true)
	return tag
}

func (s *EditStore) recordLocked(canonical, tag, normalized string, lines []string, payloadSum uint64, seen []int, carryFromPrev bool) {
	hist := s.touchPathLocked(canonical)

	// Update existing matching version if present.
	for i, ver := range hist.versions {
		if ver.Tag == tag && ver.PayloadSum == payloadSum {
			if seen == nil {
				ver.SeenLines = nil
			} else if ver.SeenLines != nil {
				for _, ln := range seen {
					ver.SeenLines[ln] = struct{}{}
				}
				if len(ver.SeenLines) == 0 {
					ver.SeenLines[0] = struct{}{}
				}
			}
			// Move to most recent version slot.
			if i != len(hist.versions)-1 {
				hist.versions = append(hist.versions[:i], hist.versions[i+1:]...)
				hist.versions = append(hist.versions, ver)
			}
			return
		}
	}

	var prev *Snapshot
	if len(hist.versions) > 0 {
		prev = hist.versions[len(hist.versions)-1]
	}

	var seenSet map[int]struct{}
	if seen != nil {
		seenSet = make(map[int]struct{}, len(seen))
		if carryFromPrev && prev != nil {
			carried := CarriedSeenLines(prev.Lines, lines, prev.SeenLines)
			maps.Copy(seenSet, carried)
		}
		if retiredRanges, ok := s.popRetiredLocked(retiredKey{path: canonical, payloadSum: payloadSum}); ok {
			expandRetiredRangesInto(retiredRanges, seenSet)
		}
		for _, ln := range seen {
			seenSet[ln] = struct{}{}
		}
		if len(seenSet) == 0 {
			seenSet[0] = struct{}{}
		}
	} else {
		// Unrestricted snapshot supersedes any retired restricted entry for the same content.
		s.popRetiredLocked(retiredKey{path: canonical, payloadSum: payloadSum})
	}

	snap := &Snapshot{
		Path:       canonical,
		Tag:        tag,
		Text:       normalized,
		Lines:      lines,
		PayloadSum: payloadSum,
		SeenLines:  seenSet,
		ByteSize:   int64(len(normalized)),
	}
	hist.versions = append(hist.versions, snap)
	s.retainedBytes += snap.ByteSize

	s.evictLocked(hist)
}

// RecordSeenLines adds 1-based line numbers to the seen_lines set of the
// matching (canonical, tag) snapshot if it exists and is restricted.
func (s *EditStore) RecordSeenLines(canonical, tag string, lines []int) {
	upperTag := strings.ToUpper(tag)
	s.mu.Lock()
	defer s.mu.Unlock()

	hist, ok := s.histories[canonical]
	if !ok {
		return
	}
	s.lru.MoveToFront(hist.lruElem)
	for i := len(hist.versions) - 1; i >= 0; i-- {
		ver := hist.versions[i]
		if ver.Tag == upperTag {
			if lines == nil {
				ver.SeenLines = nil
				return
			}
			if ver.SeenLines == nil {
				return
			}
			for _, ln := range lines {
				ver.SeenLines[ln] = struct{}{}
			}
			if len(ver.SeenLines) == 0 {
				ver.SeenLines[0] = struct{}{}
			}
			return
		}
	}
}

// ByHash looks up a retained snapshot matching (canonical, tag).
func (s *EditStore) ByHash(canonical, tag string) (Snapshot, bool) {
	upperTag := strings.ToUpper(tag)
	s.mu.RLock()
	defer s.mu.RUnlock()

	hist, ok := s.histories[canonical]
	if !ok {
		return Snapshot{}, false
	}
	for i := len(hist.versions) - 1; i >= 0; i-- {
		if hist.versions[i].Tag == upperTag {
			return hist.versions[i].clone(), true
		}
	}
	return Snapshot{}, false
}

// seenLinesForContent looks up retired restricted seen_lines provenance for
// (canonical, payloadSum) after LRU eviction from active histories.
func (s *EditStore) seenLinesForContent(canonical string, payloadSum uint64) (map[int]struct{}, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	elem, ok := s.retiredIndex[retiredKey{path: canonical, payloadSum: payloadSum}]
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

func (s *EditStore) retainedVersions(canonical string) []Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	hist, ok := s.histories[canonical]
	if !ok || len(hist.versions) == 0 {
		return nil
	}
	out := make([]Snapshot, len(hist.versions))
	for i, ver := range hist.versions {
		out[i] = ver.clone()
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
	if snap == nil || snap.SeenLines == nil {
		return
	}
	ranges := compressSeenLines(snap.SeenLines)
	if len(ranges) == 0 {
		return
	}
	if len(ranges) > MaxRetiredRanges {
		ranges = ranges[:MaxRetiredRanges]
	}

	key := retiredKey{path: snap.Path, payloadSum: snap.PayloadSum}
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
