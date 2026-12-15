package loopguard

import (
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
)

const (
	// LoopRingSize is the fixed capacity of the recent tool-call ring buffer.
	LoopRingSize = 32
	// DefaultMaxFileOps is the default display cap for FormatFileOps.
	DefaultMaxFileOps = 20
	// MaxReadCacheEntries bounds per-guard duplicate-read fingerprints so large multi-chat hubs stay memory-bounded.
	MaxReadCacheEntries = 512
)

var volatileArgKeys = map[string]struct{}{
	"intent":  {},
	"reason":  {},
	"call_id": {},
}

var mutatingTools = map[string]struct{}{
	"edit":         {},
	"write_file":   {},
	"exec_command": {},
	"git_commit":   {},
	"write_stdin":  {},
	"git_push":     {},
	"lsp":          {},
}

// ReadCacheKey uniquely identifies a file read snapshot and selector.
type ReadCacheKey struct {
	CanonicalPath      string
	NormalizedSelector string
	MtimeUnixNano      int64
	SizeBytes          int64
	ContentSHA256      string
}

// FileOp describes how a workspace-relative path has been accessed in the session.
type FileOp struct {
	Path string
	Mode string // "Read", "Write", or "RW"
}

type loopEntry struct {
	tool       string
	argsJSON   string
	resultHash [sha256.Size]byte
}

type readCacheEntry struct {
	key  ReadCacheKey
	tag  string
	elem *list.Element
}

// Guard provides thread-safe repetition detection, duplicate-read caching,
// plan-update reminders, and session file-operation tracking.
type Guard struct {
	mu sync.Mutex // guards all fields below

	ring      [LoopRingSize]loopEntry
	ringHead  int // next write slot
	ringCount int // valid entries in ring (0..LoopRingSize)

	readCache      map[ReadCacheKey]*readCacheEntry
	readCacheOrder *list.List // front = MRU, back = LRU; Value = *readCacheEntry

	mutations int

	readSet  map[string]struct{}
	writeSet map[string]struct{}
}

// NewGuard constructs an initialized Guard.
func NewGuard() *Guard {
	return &Guard{
		readCache:      make(map[ReadCacheKey]*readCacheEntry),
		readCacheOrder: list.New(),
		readSet:        make(map[string]struct{}),
		writeSet:       make(map[string]struct{}),
	}
}

// CheckLoop records a completed tool invocation in the 32-entry epoch ring buffer
// and returns a warning banner plus the repeat count when identical canonicalized
// calls produce identical outputs two or more times within the current epoch.
func (g *Guard) CheckLoop(tool string, args any, resultText string) (warning string, repeatCount int) {
	return g.RecordCall(tool, args, resultText, false, false)
}

// RecordCall records a completed tool invocation in the bounded epoch ring buffer.
// Only a non-repeating successful state mutation (isMutating && succeeded) resets
// prior epoch history; intermediate read-only calls and failed mutations never reset
// the repeat detector, catching oscillation loops such as read_file -> failed edit ->
// read_file -> identical failed edit immediately.
func (g *Guard) RecordCall(tool string, args any, resultText string, isMutating bool, succeeded bool) (warning string, repeatCount int) {
	entry := loopEntry{
		tool:       tool,
		argsJSON:   canonicalizeArgs(args),
		resultHash: sha256.Sum256([]byte(resultText)),
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	prevMatches := 0
	for i := 0; i < g.ringCount; i++ {
		idx := (g.ringHead - 1 - i + LoopRingSize) % LoopRingSize
		if g.ring[idx] == entry {
			prevMatches++
		}
	}

	if isMutating && succeeded && prevMatches == 0 {
		// Real workspace progress starts a fresh loop-detection epoch.
		g.ringHead = 0
		g.ringCount = 0
	}

	g.ring[g.ringHead] = entry
	g.ringHead = (g.ringHead + 1) % LoopRingSize
	if g.ringCount < LoopRingSize {
		g.ringCount++
	}

	repeatCount = 0
	for i := 0; i < g.ringCount; i++ {
		idx := (g.ringHead - 1 - i + LoopRingSize) % LoopRingSize
		if g.ring[idx] == entry {
			repeatCount++
		}
	}

	if repeatCount >= 2 {
		warning = fmt.Sprintf(
			"[LOOP WARNING: identical call repeated %dx with unchanged output; stop repeating and change approach]",
			repeatCount,
		)
	}
	return warning, repeatCount
}

// CheckReadCache looks up an unchanged file-read fingerprint in the cache.
func (g *Guard) CheckReadCache(key ReadCacheKey) (tag string, hit bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	entry, ok := g.readCache[key]
	if !ok {
		return "", false
	}
	if entry.elem != nil && g.readCacheOrder != nil {
		g.readCacheOrder.MoveToFront(entry.elem)
	}
	return entry.tag, true
}

// RecordReadCache stores the snapshot tag associated with a read fingerprint.
// Older fingerprints for the same path and selector are pruned, and the total
// map size is bounded by MaxReadCacheEntries via LRU eviction.
func (g *Guard) RecordReadCache(key ReadCacheKey, tag string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.readCacheOrder == nil {
		g.readCacheOrder = list.New()
	}
	for existing, entry := range g.readCache {
		if existing != key &&
			existing.CanonicalPath == key.CanonicalPath &&
			existing.NormalizedSelector == key.NormalizedSelector {
			if entry.elem != nil {
				g.readCacheOrder.Remove(entry.elem)
			}
			delete(g.readCache, existing)
		}
	}
	if entry, ok := g.readCache[key]; ok {
		entry.tag = tag
		if entry.elem != nil {
			g.readCacheOrder.MoveToFront(entry.elem)
		}
		return
	}
	entry := &readCacheEntry{key: key, tag: tag}
	entry.elem = g.readCacheOrder.PushFront(entry)
	g.readCache[key] = entry

	for len(g.readCache) > MaxReadCacheEntries {
		back := g.readCacheOrder.Back()
		if back == nil {
			break
		}
		old := back.Value.(*readCacheEntry)
		g.readCacheOrder.Remove(back)
		delete(g.readCache, old.key)
	}
}

// InvalidatePath removes all cached read fingerprints for canonicalPath.
func (g *Guard) InvalidatePath(canonicalPath string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	for k, entry := range g.readCache {
		if k.CanonicalPath == canonicalPath {
			if entry.elem != nil && g.readCacheOrder != nil {
				g.readCacheOrder.Remove(entry.elem)
			}
			delete(g.readCache, k)
		}
	}
}

// DuplicateReadNotice formats the concise stub returned on a read cache hit.
func DuplicateReadNotice(filePath, tag string) string {
	if tag == "" {
		return fmt.Sprintf("[Unchanged since earlier read [%s]; pass force=true to re-emit]", filePath)
	}
	return fmt.Sprintf("[Unchanged since earlier read [%s#%s]; pass force=true to re-emit]", filePath, tag)
}

// RecordMutation increments the mutating-call counter for tracked mutating tools
// and returns a plan reminder at thresholds 12, 24, 48, and 96 when an incomplete
// plan exists.
func (g *Guard) RecordMutation(tool string, hasIncompletePlan bool) (reminder string) {
	if _, ok := mutatingTools[tool]; !ok {
		return ""
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	g.mutations++
	if !hasIncompletePlan {
		return ""
	}
	switch g.mutations {
	case 12, 24, 48, 96:
		return fmt.Sprintf("[Plan reminder: %d mutating calls since last update_plan]", g.mutations)
	default:
		return ""
	}
}

// ResetPlanCounter resets the mutating-call counter to zero.
func (g *Guard) ResetPlanCounter() {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.mutations = 0
}

// MutationCount returns the current mutating-call count since the last reset.
func (g *Guard) MutationCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()

	return g.mutations
}

// RecordFileRead records that relPath was read during the session.
func (g *Guard) RecordFileRead(relPath string) {
	norm := normalizeRelPath(relPath)
	if norm == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	g.readSet[norm] = struct{}{}
}

// RecordFileWrite records that relPath was written or edited during the session.
func (g *Guard) RecordFileWrite(relPath string) {
	norm := normalizeRelPath(relPath)
	if norm == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()

	g.writeSet[norm] = struct{}{}
}

// FileOpsSummary returns a deterministically sorted summary of all tracked files.
func (g *Guard) FileOpsSummary() []FileOp {
	g.mu.Lock()
	defer g.mu.Unlock()

	seen := make(map[string]struct{}, len(g.readSet)+len(g.writeSet))
	paths := make([]string, 0, len(g.readSet)+len(g.writeSet))
	for p := range g.readSet {
		seen[p] = struct{}{}
		paths = append(paths, p)
	}
	for p := range g.writeSet {
		if _, ok := seen[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)

	ops := make([]FileOp, 0, len(paths))
	for _, p := range paths {
		_, wasRead := g.readSet[p]
		_, wasWrite := g.writeSet[p]
		mode := "Read"
		switch {
		case wasRead && wasWrite:
			mode = "RW"
		case wasWrite:
			mode = "Write"
		}
		ops = append(ops, FileOp{Path: p, Mode: mode})
	}
	return ops
}

// ResetFileOps clears all recorded file operations.
func (g *Guard) ResetFileOps() {
	g.mu.Lock()
	defer g.mu.Unlock()

	clear(g.readSet)
	clear(g.writeSet)
}

// FormatFileOps renders file operations as a prefix-folded directory tree
// wrapped in <files>...</files>, capped at maxFiles (defaulting to 20).
func FormatFileOps(ops []FileOp, maxFiles int) string {
	if len(ops) == 0 {
		return ""
	}
	if maxFiles <= 0 {
		maxFiles = DefaultMaxFileOps
	}

	sorted := make([]FileOp, 0, len(ops))
	for _, op := range ops {
		norm := normalizeRelPath(op.Path)
		if norm == "" {
			continue
		}
		sorted = append(sorted, FileOp{Path: norm, Mode: op.Mode})
	}
	if len(sorted) == 0 {
		return ""
	}
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Path != sorted[j].Path {
			return sorted[i].Path < sorted[j].Path
		}
		return sorted[i].Mode < sorted[j].Mode
	})

	elided := 0
	if len(sorted) > maxFiles {
		elided = len(sorted) - maxFiles
		sorted = sorted[:maxFiles]
	}

	root := newPathNode("")
	for _, op := range sorted {
		insertPathOp(root, op)
	}

	var lines []string
	walkPathNode(root, 0, &lines)
	if elided > 0 {
		lines = append(lines, fmt.Sprintf("[...%d files elided...]", elided))
	}

	var b strings.Builder
	b.WriteString("<files>\n")
	b.WriteString(strings.Join(lines, "\n"))
	b.WriteString("\n</files>")
	return b.String()
}

type pathNode struct {
	name         string
	files        []FileOp
	subdirs      []*pathNode
	subdirByName map[string]*pathNode
}

func newPathNode(name string) *pathNode {
	return &pathNode{
		name:         name,
		subdirByName: make(map[string]*pathNode),
	}
}

func insertPathOp(root *pathNode, op FileOp) {
	if strings.Contains(op.Path, "://") {
		root.files = append(root.files, op)
		return
	}
	parts := strings.Split(op.Path, "/")
	cur := root
	for i := 0; i < len(parts)-1; i++ {
		seg := parts[i]
		child, ok := cur.subdirByName[seg]
		if !ok {
			child = newPathNode(seg)
			cur.subdirByName[seg] = child
			cur.subdirs = append(cur.subdirs, child)
		}
		cur = child
	}
	cur.files = append(cur.files, FileOp{
		Path: parts[len(parts)-1],
		Mode: op.Mode,
	})
}

func walkPathNode(node *pathNode, depth int, out *[]string) {
	for _, f := range node.files {
		*out = append(*out, fmt.Sprintf("%s (%s)", f.Path, f.Mode))
	}
	for _, sub := range node.subdirs {
		// Collapse single-child directory chains with no direct files.
		var chain strings.Builder
		chain.WriteString(sub.name)
		cur := sub
		for len(cur.files) == 0 && len(cur.subdirs) == 1 {
			cur = cur.subdirs[0]
			chain.WriteByte('/')
			chain.WriteString(cur.name)
		}
		headerDepth := depth + 1
		*out = append(*out, fmt.Sprintf("%s %s/", strings.Repeat("#", headerDepth), chain.String()))
		walkPathNode(cur, headerDepth, out)
	}
}

func normalizeRelPath(p string) string {
	s := strings.TrimSpace(p)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		return s
	}
	s = strings.ReplaceAll(s, "\\", "/")
	cleaned := path.Clean(s)
	cleaned = strings.TrimPrefix(cleaned, "./")
	if cleaned == "." {
		return ""
	}
	return cleaned
}

func canonicalizeArgs(args any) string {
	if args == nil {
		return "null"
	}

	var raw []byte
	switch v := args.(type) {
	case json.RawMessage:
		raw = v
	case []byte:
		raw = v
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprintf("%q", fmt.Sprint(v))
		}
		raw = b
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return fmt.Sprintf("%q", string(raw))
	}

	var buf bytes.Buffer
	writeCanonicalJSON(&buf, decoded)
	return buf.String()
}

func writeCanonicalJSON(buf *bytes.Buffer, v any) {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		buf.WriteString(val.String())
	case string:
		writeJSONString(buf, val)
	case []any:
		writeCanonicalArray(buf, val)
	case map[string]any:
		writeCanonicalObject(buf, val)
	default:
		b, err := json.Marshal(val)
		if err != nil {
			writeJSONString(buf, fmt.Sprint(val))
			return
		}
		buf.Write(b)
	}
}

func writeCanonicalArray(buf *bytes.Buffer, val []any) {
	buf.WriteByte('[')
	for i, elem := range val {
		if i > 0 {
			buf.WriteByte(',')
		}
		writeCanonicalJSON(buf, elem)
	}
	buf.WriteByte(']')
}

func writeCanonicalObject(buf *bytes.Buffer, val map[string]any) {
	buf.WriteByte('{')
	keys := sortedArgKeys(val)
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		writeJSONString(buf, k)
		buf.WriteByte(':')
		writeCanonicalJSON(buf, val[k])
	}
	buf.WriteByte('}')
}

func sortedArgKeys(val map[string]any) []string {
	keys := make([]string, 0, len(val))
	for k := range val {
		if _, volatile := volatileArgKeys[k]; volatile {
			continue
		}
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func writeJSONString(buf *bytes.Buffer, s string) {
	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		buf.WriteString(`""`)
		return
	}
	// json.Encoder.Encode appends a trailing newline; strip it.
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		buf.Truncate(len(b) - 1)
	}
}
