package hashline

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// UnseenLinesError reports that one or more sections referenced lines not yet
// recorded in EditStore, optionally carrying inline revealed lines (up to 40).
type UnseenLinesError struct {
	Details  string
	Revealed map[string][]int // canonical path -> revealed lines (only when not wide/truncated)
	Wide     bool
}

func (e *UnseenLinesError) Error() string {
	return e.Details
}

func (e *UnseenLinesError) Unwrap() error {
	return ErrUnseenLines
}

// TagMismatchError reports a file tag mismatch along with actual [PATH#TAG]
// and +/-2 context lines around referenced anchors.
type TagMismatchError struct {
	Path      string
	Expected  string
	Actual    string
	Reason    string
	ReplyBody string
}

func (e *TagMismatchError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("tag mismatch for %s (expected #%s, actual #%s; %s)\n%s", e.Path, e.Expected, e.Actual, e.Reason, e.ReplyBody)
	}
	return fmt.Sprintf("tag mismatch for %s (expected #%s, actual #%s)\n%s", e.Path, e.Expected, e.Actual, e.ReplyBody)
}

func (e *TagMismatchError) Unwrap() error {
	return ErrTagMismatch
}

// Apply parses input, validates and stages all sections against fs and the
// store's seen-line provenance (with shifted-anchor rescue, 40-line inline
// reveal, and Myers stale-tag recovery), writes atomically on success, and
// commits clipboard/snapshot state only after disk writes succeed.
func (s *EditStore) Apply(ctx context.Context, input string, fs FileIO) (ApplyResult, error) {
	return s.ApplyWithOptions(ctx, input, fs, ApplyOptions{})
}

// ApplyWithOptions behaves like Apply while applying optional edit-boundary hooks
// such as reversible secret unmasking on PUT payload lines only.
func (s *EditStore) ApplyWithOptions(ctx context.Context, input string, fs FileIO, opts ApplyOptions) (ApplyResult, error) {
	if err := ctx.Err(); err != nil {
		return ApplyResult{}, err
	}
	if fs == nil {
		return ApplyResult{}, fmt.Errorf("nil FileIO")
	}

	patch, err := ParsePatch(input)
	if err != nil {
		return ApplyResult{}, err
	}
	if patch.Aborted {
		return ApplyResult{Aborted: true}, nil
	}
	if len(patch.Sections) == 0 {
		return ApplyResult{Warnings: patch.Warnings}, nil
	}
	if err := unmaskPatch(patch, opts.Unmask); err != nil {
		return ApplyResult{}, err
	}

	chatID := normalizeEditChatID(opts.ChatID)
	var prepared []string
	apply := func() (res ApplyResult, unprepared []string, err error) {
		s.applyMu.Lock()
		defer s.applyMu.Unlock()
		b, res, err := s.stage(ctx, input, fs, patch, chatID)
		if b == nil {
			return res, nil, err
		}
		if opts.Prepare != nil {
			unprepared = slices.DeleteFunc(b.changes(), func(path string) bool { return slices.Contains(prepared, path) })
			if len(unprepared) > 0 {
				return ApplyResult{}, unprepared, nil
			}
		}
		if err := commitStaged(ctx, fs, b.staged); err != nil {
			return ApplyResult{}, nil, err
		}
		res = s.recordCommittedSections(chatID, b.staged, b.warnings)
		s.commitClipboardAndResetNoop(chatID, b.clip)
		return res, nil, nil
	}
	for {
		res, unprepared, err := apply()
		if len(unprepared) == 0 {
			return res, err
		}
		if err := opts.Prepare(unprepared); err != nil {
			return ApplyResult{}, err
		}
		prepared = append(prepared, unprepared...) // a file can change now, so look at them again
	}
}

// stage works out what a patch changes, and writes nothing. Without a change, the batch is
// nil, and the result or the error is the answer.
func (s *EditStore) stage(ctx context.Context, input string, fs FileIO, patch *Patch, chatID string) (*applyBatch, ApplyResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, ApplyResult{}, err
	}
	// Start transactional clipboard batch from persisted named registers for this chat.
	b := &applyBatch{
		store:    s,
		ctx:      ctx,
		input:    input,
		fs:       fs,
		patch:    patch,
		chatID:   chatID,
		clip:     s.startClipboardBatch(chatID),
		vfs:      make(map[string]virtualFile),
		staged:   make([]stagedSection, 0, len(patch.Sections)),
		warnings: slices.Clone(patch.Warnings),
		revealed: make(map[string][]int),
	}
	if err := b.stageAll(); err != nil {
		return nil, ApplyResult{}, err
	}
	if len(b.unseenBlocks) > 0 {
		return nil, ApplyResult{}, b.unseenError()
	}
	if !b.anyChanged {
		res, err := b.noopResult()
		return nil, res, err
	}
	return b, ApplyResult{}, nil
}

// changes returns the canonical paths of the files that change.
func (b *applyBatch) changes() (paths []string) {
	for _, st := range b.staged {
		if st.changed {
			paths = append(paths, st.canonical)
		}
		if st.moveDest != "" {
			paths = append(paths, st.moveDest)
		}
	}
	return paths
}

type applyBatch struct {
	store        *EditStore
	ctx          context.Context
	input        string
	fs           FileIO
	patch        *Patch
	chatID       string
	clip         *Clipboard
	vfs          map[string]virtualFile
	staged       []stagedSection
	warnings     []string
	anyChanged   bool
	unseenBlocks []string
	revealed     map[string][]int
	wide         bool
}

func unmaskPatch(patch *Patch, unmask func(string) (string, error)) error {
	if unmask == nil {
		return nil
	}
	// Unmask secret placeholders strictly inside PUT payload lines (never paths or headers).
	for si := range patch.Sections {
		for oi := range patch.Sections[si].Ops {
			op := &patch.Sections[si].Ops[oi]
			for li, line := range op.Lines {
				unmasked, uErr := unmask(line)
				if uErr != nil {
					return fmt.Errorf("section %s line %d: %w", patch.Sections[si].Path, op.LineNo, uErr)
				}
				if strings.IndexByte(unmasked, 0) >= 0 {
					return fmt.Errorf("section %s line %d: unmasked content contains NUL byte", patch.Sections[si].Path, op.LineNo)
				}
				op.Lines[li] = unmasked
			}
		}
	}
	return nil
}

func (b *applyBatch) stageAll() error {
	for _, sec := range b.patch.Sections {
		if err := b.ctx.Err(); err != nil {
			return err
		}
		if err := b.stageSection(sec); err != nil {
			return err
		}
	}
	return nil
}

func (b *applyBatch) stageSection(sec Section) error {
	canonical, err := b.fs.ResolveCanonical(sec.Path)
	if err != nil {
		return fmt.Errorf("resolving %q: %w", sec.Path, err)
	}
	st := stagedSection{displayPath: sec.Path, canonical: canonical, created: sec.IsNew}
	canSnapshot, err := st.readSource(b.fs, b.vfs)
	if err != nil {
		return err
	}
	if !st.created {
		if err := st.resolveFileOps(b.fs, sec.Ops); err != nil {
			return err
		}
	}
	tf := parseTextFormat(st.beforeRaw)
	st.beforeLines = tf.lines
	resolved, rec, unseen, err := b.resolveSection(canonical, sec, &st, tf, canSnapshot)
	if err != nil {
		return err
	}
	b.collectUnseen(canonical, &st, unseen)
	if len(b.unseenBlocks) > 0 {
		return nil
	}
	return b.finalizeSection(&st, tf, resolved, rec)
}

func (b *applyBatch) resolveSection(canonical string, sec Section, st *stagedSection, tf textFormat, canSnapshot bool) ([]resolvedOp, *recoveryOutcome, []int, error) {
	if st.created || st.oldTag == sec.Tag {
		resolved, err := resolveSectionOps(canonical, tf.lines, sec.Ops)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("section %s: %w", sec.Path, err)
		}
		var unseen []int
		if canSnapshot {
			unseen = b.store.checkSeenLines(b.chatID, st, tf.normalized, resolved)
		}
		return resolved, nil, unseen, nil
	}
	rec, err := b.store.attemptStaleRecovery(b.chatID, canonical, sec, tf, b.clip)
	if err != nil {
		return nil, nil, nil, b.staleMismatch(st, sec, canSnapshot, err)
	}
	b.clip = rec.clipAfter
	return rec.ops, rec, nil, nil
}

func (b *applyBatch) staleMismatch(st *stagedSection, sec Section, canSnapshot bool, cause error) error {
	mismatch, displayed := buildMismatchError(st, sec, cause.Error())
	if canSnapshot && st.oldTag != "" {
		b.store.recordRevealedLines(b.chatID, st, displayed)
	}
	return mismatch
}

func (b *applyBatch) collectUnseen(canonical string, st *stagedSection, unseen []int) {
	if len(unseen) == 0 {
		return
	}
	block, revealed, wide := b.store.formatUnseenReveal(b.chatID, st, unseen)
	b.unseenBlocks = append(b.unseenBlocks, block)
	b.wide = b.wide || wide
	if len(revealed) > 0 {
		b.revealed[canonical] = revealed
	}
}

func (b *applyBatch) finalizeSection(st *stagedSection, tf textFormat, resolved []resolvedOp, rec *recoveryOutcome) error {
	afterCells, err := b.executeSection(st, tf, resolved, rec)
	if err != nil {
		return err
	}
	st.afterRaw = formatLineCells(afterCells, tf.hasBOM, tf.defaultEOL, effectiveTrailingNL(tf, st.afterLines))
	st.changed = st.created || st.afterRaw != st.beforeRaw || st.moveDest != "" || st.removed
	st.newTag = FileHash(st.afterRaw)
	b.addBoundaryWarnings(st, tf, resolved)
	b.anyChanged = b.anyChanged || st.changed
	b.staged = append(b.staged, *st)
	st.updateVFS(b.vfs)
	return nil
}

func (b *applyBatch) executeSection(st *stagedSection, tf textFormat, resolved []resolvedOp, rec *recoveryOutcome) ([]lineCell, error) {
	if rec != nil {
		st.afterLines = rec.afterLines
		b.warnings = append(b.warnings, rec.warning)
		return rec.afterCells, nil
	}
	afterCells, err := executeResolvedOpsWithEOL(tf.lines, tf.lineEOLs, tf.defaultEOL, resolved, b.clip)
	if err != nil {
		return nil, fmt.Errorf("section %s: %w", st.displayPath, err)
	}
	st.afterLines = cellsToLines(afterCells)
	return afterCells, nil
}

func (b *applyBatch) addBoundaryWarnings(st *stagedSection, tf textFormat, resolved []resolvedOp) {
	if st.created {
		return
	}
	st.replacedSummaries = buildReplacedBoundarySummaries(tf.lines, resolved)
	st.droppedSummaries = buildUnmatchedDeletedSummaries(tf.lines, resolved)
	st.warnings = checkBoundaryWarnings(st.canonical, tf.normalized, tf.lines, st.afterRaw, resolved)
	b.warnings = append(b.warnings, st.warnings...)
}

func (b *applyBatch) unseenError() error {
	return &UnseenLinesError{
		Details:  strings.Join(b.unseenBlocks, "\n\n"),
		Revealed: b.revealed,
		Wide:     b.wide,
	}
}

func (b *applyBatch) noopResult() (ApplyResult, error) {
	noopKey := fmt.Sprintf("%016x", PayloadHash(strings.TrimSpace(b.input)))
	count := b.store.recordNoop(b.chatID, noopKey)
	res := ApplyResult{
		Output:      "No changes applied (file content already matches target).",
		Warnings:    b.warnings,
		NoopCount:   count,
		SectionTags: make(map[string]string),
	}
	for _, st := range b.staged {
		res.SectionTags[st.canonical] = st.newTag
	}
	if count >= NoopHardLimit {
		res.Stopped = true
		return res, fmt.Errorf("%w: identical no-op patch submitted %d times; re-read the file or change approach", ErrNoopStop, count)
	}
	return res, nil
}

func (s *EditStore) checkSeenLines(chatID string, st *stagedSection, normalized string, ops []resolvedOp) []int {
	seenSet := s.restrictedSeenLines(chatID, st, normalized)
	if seenSet == nil {
		return nil
	}

	retained := s.retainedVersionsFor(chatID, st.canonical)

	unseenMap := make(map[int]struct{})
	for _, r := range ops {
		if !opUsesLineAnchor(r.op) {
			continue
		}
		opUnseen := unseenAnchorLines(r, seenSet)
		if len(opUnseen) == 0 {
			continue
		}
		if (r.op.Kind == OpPutRange || r.op.Kind == OpPutBlock) && rescueShiftedAnchors(st.beforeLines, r, opUnseen, retained) {
			continue
		}
		for _, ln := range opUnseen {
			unseenMap[ln] = struct{}{}
		}
	}

	if len(unseenMap) == 0 {
		return nil
	}
	unseen := make([]int, 0, len(unseenMap))
	for ln := range unseenMap {
		unseen = append(unseen, ln)
	}
	slices.Sort(unseen)
	return unseen
}

func (s *EditStore) restrictedSeenLines(chatID string, st *stagedSection, normalized string) map[int]struct{} {
	if snap, ok := s.ByHashFor(chatID, st.canonical, st.oldTag); ok {
		return snap.SeenLines
	}
	if retired, ok := s.seenLinesForContentFor(chatID, st.canonical, PayloadHash(normalized)); ok {
		return retired
	}
	if s.hasAnyVersion(st.canonical, st.oldTag) {
		return map[int]struct{}{0: {}}
	}
	return nil
}

func unseenAnchorLines(r resolvedOp, seenSet map[int]struct{}) []int {
	var unseen []int
	if r.hasRange {
		for ln := r.start; ln <= r.end; ln++ {
			if _, ok := seenSet[ln]; !ok {
				unseen = append(unseen, ln)
			}
		}
		return unseen
	}
	if _, ok := seenSet[r.start]; !ok {
		unseen = append(unseen, r.start)
	}
	if (r.op.Kind == OpPutAfterBlock || r.op.Kind == OpPasteAfterBlock) && r.end != r.start {
		if _, ok := seenSet[r.end]; !ok {
			unseen = append(unseen, r.end)
		}
	}
	return unseen
}

// rescueShiftedAnchors returns true if every unseen line in the replacement op
// images a previously-seen line in a retained snapshot via Myers diff AND the
// replacement body carries unique, token-bounded current content (>= 8 trimmed
// chars, occurring once in currentLines) of both endpoints (first and last in order).
func rescueShiftedAnchors(currentLines []string, r resolvedOp, opUnseen []int, retained []Snapshot) bool {
	return endpointsInBody(currentLines, r) && unseenSeenInRetained(currentLines, opUnseen, retained)
}

func endpointsInBody(currentLines []string, r resolvedOp) bool {
	if len(r.op.Lines) == 0 || r.start < 1 || r.end > len(currentLines) {
		return false
	}
	firstPos, ok := findUniqueEndpointInBody(currentLines[r.start-1], r.op.Lines, currentLines, 0)
	if !ok {
		return false
	}
	_, ok = findUniqueEndpointInBody(currentLines[r.end-1], r.op.Lines, currentLines, firstPos)
	return ok
}

func unseenSeenInRetained(currentLines []string, opUnseen []int, retained []Snapshot) bool {
	for _, prev := range retained {
		if unseenSeenInSnapshot(prev, currentLines, opUnseen) {
			return true
		}
	}
	return false
}

func unseenSeenInSnapshot(prev Snapshot, currentLines []string, opUnseen []int) bool {
	revMap := BuildReverseLineMap(prev.Lines, currentLines)
	for _, ln := range opUnseen {
		prevLn, ok := revMap[ln]
		if !ok {
			return false
		}
		if prev.SeenLines != nil {
			if _, seen := prev.SeenLines[prevLn]; !seen {
				return false
			}
		}
	}
	return true
}

// findUniqueEndpointInBody checks whether body[fromIdx:] contains unique,
// token-bounded content (>= 8 trimmed chars, occurring once across allLines)
// derived from targetLine.
func findUniqueEndpointInBody(targetLine string, body []string, allLines []string, fromIdx int) (int, bool) {
	trimmed := strings.TrimSpace(targetLine)
	if len(trimmed) < 8 {
		return -1, false
	}
	if pos, ok := findWholeEndpoint(trimmed, body, allLines, fromIdx); ok {
		return pos, true
	}
	return findSubspanEndpoint(trimmed, body, allLines, fromIdx)
}

func findWholeEndpoint(trimmed string, body []string, allLines []string, fromIdx int) (int, bool) {
	if countTokenBoundedOccurrences(trimmed, allLines) != 1 {
		return -1, false
	}
	return findTokenInBody(body, trimmed, fromIdx)
}

func findSubspanEndpoint(trimmed string, body []string, allLines []string, fromIdx int) (int, bool) {
	spans := extractTokenSpans(trimmed)
	for length := len(spans); length >= 1; length-- {
		for start := 0; start+length <= len(spans); start++ {
			sub := strings.TrimSpace(trimmed[spans[start].start:spans[start+length-1].end])
			if len(sub) < 8 {
				continue
			}
			if countTokenBoundedOccurrences(sub, allLines) != 1 {
				continue
			}
			if pos, ok := findTokenInBody(body, sub, fromIdx); ok {
				return pos, true
			}
		}
	}
	return -1, false
}

func findTokenInBody(body []string, needle string, fromIdx int) (int, bool) {
	for i := fromIdx; i < len(body); i++ {
		if containsTokenBounded(body[i], needle) {
			return i, true
		}
	}
	return -1, false
}

type byteSpan struct{ start, end int }

func extractTokenSpans(s string) []byteSpan {
	var out []byteSpan
	i := 0
	for i < len(s) {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) {
			break
		}
		start := i
		if isIdentByte(s[i]) {
			for i < len(s) && isIdentByte(s[i]) {
				i++
			}
		} else {
			for i < len(s) && !isIdentByte(s[i]) && s[i] != ' ' && s[i] != '\t' {
				i++
			}
		}
		out = append(out, byteSpan{start: start, end: i})
	}
	return out
}

func isIdentByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

func containsTokenBounded(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	startNeedIdent := isIdentByte(needle[0])
	endNeedIdent := isIdentByte(needle[len(needle)-1])

	offset := 0
	for offset <= len(haystack)-len(needle) {
		idx := strings.Index(haystack[offset:], needle)
		if idx < 0 {
			return false
		}
		abs := offset + idx
		leftOK := !startNeedIdent || abs == 0 || !isIdentByte(haystack[abs-1])
		rightPos := abs + len(needle)
		rightOK := !endNeedIdent || rightPos == len(haystack) || !isIdentByte(haystack[rightPos])
		if leftOK && rightOK {
			return true
		}
		offset = abs + 1
	}
	return false
}

func countTokenBoundedOccurrences(needle string, lines []string) int {
	count := 0
	for _, line := range lines {
		if containsTokenBounded(line, needle) {
			count++
			if count > 1 {
				return count
			}
		}
	}
	return count
}

func (s *EditStore) recordRevealedLines(chatID string, st *stagedSection, shown []int) {
	if _, exists := s.ByHashFor(chatID, st.canonical, st.oldTag); exists {
		s.RecordSeenLinesFor(chatID, st.canonical, st.oldTag, shown)
	} else {
		s.RecordSnapshotFor(chatID, st.canonical, st.beforeRaw, shown)
	}
}

func (s *EditStore) formatUnseenReveal(chatID string, st *stagedSection, unseen []int) (block string, revealed []int, wide bool) {
	lines := st.beforeLines
	for _, ln := range unseen {
		if ln >= 1 && ln <= len(lines) {
			if cols := utf8.RuneCountInString(lines[ln-1]); cols > SeenLineRevealMaxColumns {
				msg := fmt.Sprintf("[%s#%s]\nUnseen anchor line %d is %d columns wide (exceeds %d-column inline reveal limit); inspect with read_file before editing.", st.displayPath, st.oldTag, ln, cols, SeenLineRevealMaxColumns)
				return msg, nil, true
			}
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "[%s#%s]\nUnseen anchor lines (must be observed before editing):\n", st.displayPath, st.oldTag)

	truncated := len(unseen) > SeenLineRevealCap
	limit := len(unseen)
	if truncated {
		limit = SeenLineRevealCap
	}

	shown := unseen[:limit]
	for i, ln := range shown {
		if i > 0 && ln > shown[i-1]+1 {
			b.WriteString("...\n")
		}
		if ln >= 1 && ln <= len(lines) {
			fmt.Fprintf(&b, "%d:%s\n", ln, lines[ln-1])
		}
	}

	if truncated {
		fmt.Fprintf(&b, "... (%d more unseen lines; use read_file to inspect)\n", len(unseen)-limit)
		return strings.TrimRight(b.String(), "\n"), nil, false
	}

	s.recordRevealedLines(chatID, st, shown)
	if shiftDelta, ok := s.detectUniformUnseenShift(chatID, st.canonical, lines, shown); ok && shiftDelta != 0 {
		fmt.Fprintf(&b, "Hint: lines shifted by %+d since a prior snapshot; retry directly using the line numbers above without calling read_file.\n", shiftDelta)
	}
	b.WriteString("These lines have been recorded as seen; retry the edit if they match your intent.")
	return b.String(), slices.Clone(shown), false
}

func (s *EditStore) detectUniformUnseenShift(chatID, canonical string, currentLines []string, shown []int) (int, bool) {
	if len(shown) == 0 {
		return 0, false
	}
	retained := s.retainedVersionsFor(chatID, canonical)
	for _, prev := range slices.Backward(retained) {

		if len(prev.Lines) == 0 || slices.Equal(prev.Lines, currentLines) {
			continue
		}
		revMap := BuildReverseLineMap(prev.Lines, currentLines)
		first := true
		var delta int
		matched := 0
		for _, ln := range shown {
			prevLn, ok := revMap[ln]
			if !ok {
				continue
			}
			d := ln - prevLn
			if first {
				delta = d
				first = false
			} else if d != delta {
				matched = 0
				break
			}
			matched++
		}
		if matched > 0 && delta != 0 {
			return delta, true
		}
	}
	return 0, false
}

// SeenLinesFromBody parses 1-based line numbers from rendered preview or read
// output lines prefixed with "N:" or "N-M:" (with optional leading space or "*").
// For folded ranges "N-M:", only the displayed boundary lines N and M are returned.
func SeenLinesFromBody(rendered string) []int {
	if rendered == "" {
		return nil
	}
	set := make(map[int]struct{})
	for line := range strings.SplitSeq(rendered, "\n") {
		s := strings.TrimLeft(line, " *")
		colon := strings.IndexByte(s, ':')
		if colon <= 0 {
			continue
		}
		prefix := s[:colon]
		if dash := strings.IndexByte(prefix, '-'); dash > 0 {
			a, okA := parseDigitsPositive(prefix[:dash])
			b, okB := parseDigitsPositive(prefix[dash+1:])
			if okA && okB && b >= a {
				set[a] = struct{}{}
				set[b] = struct{}{}
			}
			continue
		}
		if n, ok := parseDigitsPositive(prefix); ok {
			set[n] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]int, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

func parseDigitsPositive(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}
