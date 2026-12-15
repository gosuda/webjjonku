package hashline

import (
	"context"
	"errors"
	"fmt"
	"os"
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

type stagedSection struct {
	displayPath       string
	canonical         string
	moveDest          string
	moveDisplay       string
	movedOver         *virtualFile
	created           bool
	removed           bool
	changed           bool
	beforeLines       []string
	beforeRaw         string
	afterLines        []string
	afterRaw          string
	oldTag            string
	newTag            string
	warnings          []string
	replacedSummaries []string
	droppedSummaries  []string
}

type virtualFile struct {
	raw     string
	removed bool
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

	// Unmask secret placeholders strictly inside PUT payload lines (never paths or headers).
	if opts.Unmask != nil {
		for si := range patch.Sections {
			for oi := range patch.Sections[si].Ops {
				op := &patch.Sections[si].Ops[oi]
				for li, line := range op.Lines {
					unmasked, uErr := opts.Unmask(line)
					if uErr != nil {
						return ApplyResult{}, fmt.Errorf("section %s line %d: %w", patch.Sections[si].Path, op.LineNo, uErr)
					}
					if strings.IndexByte(unmasked, 0) >= 0 {
						return ApplyResult{}, fmt.Errorf("section %s line %d: unmasked content contains NUL byte", patch.Sections[si].Path, op.LineNo)
					}
					op.Lines[li] = unmasked
				}
			}
		}
	}

	s.applyMu.Lock()
	defer s.applyMu.Unlock()

	if err := ctx.Err(); err != nil {
		return ApplyResult{}, err
	}

	chatID := normalizeEditChatID(opts.ChatID)

	// Start transactional clipboard batch from persisted named registers for this chat.
	workClip := s.startClipboardBatch(chatID)

	vfs := make(map[string]virtualFile)
	staged := make([]stagedSection, 0, len(patch.Sections))
	anyChanged := false
	allWarnings := slices.Clone(patch.Warnings)

	var unseenBlocks []string
	revealedMap := make(map[string][]int)
	anyWide := false

	for _, sec := range patch.Sections {
		if err := ctx.Err(); err != nil {
			return ApplyResult{}, err
		}

		canonical, err := fs.ResolveCanonical(sec.Path)
		if err != nil {
			return ApplyResult{}, fmt.Errorf("resolving %q: %w", sec.Path, err)
		}

		st := stagedSection{displayPath: sec.Path, canonical: canonical, created: sec.IsNew}
		canSnapshot, err := st.readSource(fs, vfs)
		if err != nil {
			return ApplyResult{}, err
		}
		if !st.created {
			if err := st.resolveFileOps(fs, sec.Ops); err != nil {
				return ApplyResult{}, err
			}
		}

		tf := parseTextFormat(st.beforeRaw)
		st.beforeLines = tf.lines
		var resolved []resolvedOp
		var rec *recoveryOutcome
		var unseen []int
		if st.created || st.oldTag == sec.Tag {
			resolved, err = resolveSectionOps(canonical, tf.lines, sec.Ops)
			if err != nil {
				return ApplyResult{}, fmt.Errorf("section %s: %w", sec.Path, err)
			}
			if canSnapshot {
				unseen = s.checkSeenLines(chatID, &st, tf.normalized, resolved)
			}
		} else {
			rec, err = s.attemptStaleRecovery(chatID, canonical, sec, tf, workClip)
			if err != nil {
				mismatch, displayed := buildMismatchError(&st, sec, err.Error())
				if canSnapshot && st.oldTag != "" {
					s.recordRevealedLines(chatID, &st, displayed)
				}
				return ApplyResult{}, mismatch
			}
			workClip = rec.clipAfter
		}

		if len(unseen) > 0 {
			block, revealed, wide := s.formatUnseenReveal(chatID, &st, unseen)
			unseenBlocks = append(unseenBlocks, block)
			anyWide = anyWide || wide
			if len(revealed) > 0 {
				revealedMap[canonical] = revealed
			}
		}
		if len(unseenBlocks) > 0 {
			continue
		}

		var afterCells []lineCell
		if rec != nil {
			resolved = rec.ops
			afterCells = rec.afterCells
			st.afterLines = rec.afterLines
			allWarnings = append(allWarnings, rec.warning)
		} else {
			afterCells, err = executeResolvedOpsWithEOL(tf.lines, tf.lineEOLs, tf.defaultEOL, resolved, workClip)
			if err != nil {
				return ApplyResult{}, fmt.Errorf("section %s: %w", sec.Path, err)
			}
			st.afterLines = cellsToLines(afterCells)
		}

		st.afterRaw = formatLineCells(afterCells, tf.hasBOM, tf.defaultEOL, effectiveTrailingNL(tf, st.afterLines))
		st.changed = st.created || st.afterRaw != st.beforeRaw || st.moveDest != "" || st.removed
		st.newTag = FileHash(st.afterRaw)
		if !st.created {
			st.replacedSummaries = buildReplacedBoundarySummaries(tf.lines, resolved)
			st.droppedSummaries = buildUnmatchedDeletedSummaries(tf.lines, resolved)
			st.warnings = checkBoundaryWarnings(canonical, tf.normalized, tf.lines, st.afterRaw, resolved)
			allWarnings = append(allWarnings, st.warnings...)
		}
		anyChanged = anyChanged || st.changed
		staged = append(staged, st)
		st.updateVFS(vfs)
	}

	if len(unseenBlocks) > 0 {
		return ApplyResult{}, &UnseenLinesError{
			Details:  strings.Join(unseenBlocks, "\n\n"),
			Revealed: revealedMap,
			Wide:     anyWide,
		}
	}

	if !anyChanged {
		noopKey := fmt.Sprintf("%016x", PayloadHash(strings.TrimSpace(input)))
		count := s.recordNoop(chatID, noopKey)

		res := ApplyResult{
			Output:      "No changes applied (file content already matches target).",
			Warnings:    allWarnings,
			NoopCount:   count,
			SectionTags: make(map[string]string),
		}
		for _, st := range staged {
			res.SectionTags[st.canonical] = st.newTag
		}
		if count >= NoopHardLimit {
			res.Stopped = true
			return res, fmt.Errorf("%w: identical no-op patch submitted %d times; re-read the file or change approach", ErrNoopStop, count)
		}
		return res, nil
	}

	if err := commitStaged(ctx, fs, staged); err != nil {
		return ApplyResult{}, err
	}

	res := s.recordCommittedSections(chatID, staged, allWarnings)
	s.commitClipboardAndResetNoop(chatID, workClip)
	return res, nil
}

func (st *stagedSection) annotatedPreview(preview string) string {
	var extra strings.Builder
	for _, group := range [][]string{st.replacedSummaries, st.droppedSummaries, st.warnings} {
		for _, item := range group {
			extra.WriteByte('\n')
			extra.WriteString(item)
		}
	}
	if extra.Len() == 0 {
		return preview
	}
	return insertAfterPreviewHeader(preview, st.moveDisplay != "", extra.String())
}

func (s *EditStore) recordCommittedSections(chatID string, staged []stagedSection, warnings []string) ApplyResult {
	res := ApplyResult{
		Moved:       make(map[string]string),
		Warnings:    warnings,
		SectionTags: make(map[string]string),
		Changes:     make([]FileChange, 0, len(staged)),
	}

	outParts := make([]string, 0, len(staged))
	for i := range staged {
		st := &staged[i]
		change := FileChange{
			DisplayPath:   st.displayPath,
			CanonicalPath: st.canonical,
			OldTag:        st.oldTag,
			BeforeLines:   slices.Clone(st.beforeLines),
			Removed:       st.removed,
		}
		if st.removed {
			res.Removed = append(res.Removed, st.canonical)
			res.Changes = append(res.Changes, change)
			outParts = append(outParts, fmt.Sprintf("Removed %s", st.displayPath))
			s.mu.Lock()
			s.removePathLocked(st.canonical)
			s.mu.Unlock()
			continue
		}

		preview := BuildCompactDiffPreview(st.displayPath, st.newTag, st.moveDisplay, st.beforeLines, st.afterLines)
		outParts = append(outParts, st.annotatedPreview(preview))

		change.MoveDest = st.moveDisplay
		change.MoveCanonical = st.moveDest
		change.Created = st.created
		change.NewTag = st.newTag
		change.AfterLines = slices.Clone(st.afterLines)
		res.Changes = append(res.Changes, change)

		targetCanonical := st.canonical
		if st.moveDest != "" {
			res.Moved[st.canonical] = st.moveDest
			targetCanonical = st.moveDest
			s.mu.Lock()
			s.removePathLocked(st.canonical)
			s.mu.Unlock()
		}
		res.Modified = append(res.Modified, targetCanonical)
		res.SectionTags[targetCanonical] = st.newTag

		if st.created {
			// Newly created files start with unrestricted provenance (like write_file)
			// so follow-up edits do not require an extra read_file round-trip.
			s.RecordSnapshotFor(chatID, targetCanonical, st.afterRaw, nil)
		} else {
			seenFromPreview := SeenLinesFromBody(preview)
			if seenFromPreview == nil {
				seenFromPreview = []int{}
			}
			s.RecordEditFor(chatID, targetCanonical, st.afterRaw, seenFromPreview)
		}
	}

	res.Output = strings.Join(outParts, "\n\n")
	return res
}

func commitStaged(ctx context.Context, fs FileIO, staged []stagedSection) (err error) {
	var applied []stagedSection
	defer func() {
		if err != nil && len(applied) != 0 {
			err = rollbackStaged(fs, applied, err)
		}
	}()

	for i := range staged {
		st := &staged[i]
		if err := ctx.Err(); err != nil {
			return err
		}
		if !st.changed {
			continue
		}
		if st.removed {
			if err := fs.RemoveFile(st.canonical); err != nil {
				return fmt.Errorf("removing %q: %w", st.displayPath, err)
			}
		} else if err := fs.WriteFileAtomic(st.canonical, []byte(st.afterRaw)); err != nil {
			return fmt.Errorf("writing %q: %w", st.displayPath, err)
		}
		applied = staged[:i+1]

		if st.moveDest == "" {
			continue
		}
		if err := st.commitMove(ctx, fs); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (st *stagedSection) commitMove(ctx context.Context, fs FileIO) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	before, err := readPatchFile(fs, st.moveDest)
	if err != nil {
		return fmt.Errorf("reading MV destination %q: %w", st.moveDisplay, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fs.RenameFile(st.canonical, st.moveDest); err != nil {
		return fmt.Errorf("moving %q to %q: %w", st.displayPath, st.moveDisplay, err)
	}
	st.movedOver = &before
	return nil
}

func readPatchFile(fs FileIO, path string) (virtualFile, error) {
	raw, err := fs.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return virtualFile{removed: true}, nil
	}
	if err != nil {
		return virtualFile{}, err
	}
	return virtualFile{raw: string(raw)}, nil
}

func restorePatchFile(fs FileIO, path string, before, after virtualFile) error {
	if before == after {
		return nil
	}
	current, err := readPatchFile(fs, path)
	if err != nil {
		return err
	}
	if current != after {
		return errors.New("path changed after patch operation; refusing to overwrite")
	}
	if before.removed {
		return fs.RemoveFile(path)
	}
	return fs.WriteFileAtomic(path, []byte(before.raw))
}

func rollbackStaged(fs FileIO, applied []stagedSection, cause error) error {
	blocked := make(map[string]bool)
	failures := []error{cause}
	restore := func(path string, before, after virtualFile) bool {
		if blocked[path] {
			return false
		}
		if err := restorePatchFile(fs, path, before, after); err != nil {
			blocked[path] = true
			failures = append(failures, fmt.Errorf("rollback %q: %w", path, err))
			return false
		}
		return true
	}

	for i := len(applied) - 1; i >= 0; i-- {
		st := &applied[i]
		if !st.changed {
			continue
		}
		before := virtualFile{raw: st.beforeRaw, removed: st.created}
		after := virtualFile{raw: st.afterRaw}
		switch {
		case st.movedOver != nil:
			if !restore(st.canonical, before, virtualFile{removed: true}) {
				blocked[st.moveDest] = true
				failures = append(failures, fmt.Errorf("rollback %q: leaving MV destination %q untouched for recovery", st.canonical, st.moveDest))
				continue
			}
			restore(st.moveDest, *st.movedOver, after)
		case st.removed:
			restore(st.canonical, before, virtualFile{removed: true})
		default:
			restore(st.canonical, before, after)
		}
	}
	if len(failures) == 1 {
		return cause
	}
	return errors.Join(failures...)
}

func (st *stagedSection) checkNewFile(fs FileIO, vfs map[string]virtualFile) error {
	if vf, exists := vfs[st.canonical]; exists {
		if vf.removed {
			return nil
		}
		return fmt.Errorf("%w: %q (use [%s#%s] to edit)", ErrFileExists, st.displayPath, st.displayPath, FileHash(vf.raw))
	}
	raw, err := fs.ReadFile(st.canonical)
	switch {
	case err == nil:
		return fmt.Errorf("%w: %q (read it first and edit with [%s#%s])", ErrFileExists, st.displayPath, st.displayPath, FileHash(string(raw)))
	case errors.Is(err, os.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("checking %q: %w", st.displayPath, err)
	}
}

func (st *stagedSection) readSource(fs FileIO, vfs map[string]virtualFile) (canSnapshot bool, err error) {
	if st.created {
		return false, st.checkNewFile(fs, vfs)
	}
	var raw []byte
	if vf, exists := vfs[st.canonical]; exists {
		if vf.removed {
			return false, fmt.Errorf("file %q was removed by an earlier section in this patch", st.displayPath)
		}
		st.beforeRaw = vf.raw
		raw = []byte(vf.raw)
	} else {
		raw, err = fs.ReadFile(st.canonical)
		if err != nil {
			return false, fmt.Errorf("reading %q: %w", st.displayPath, err)
		}
		st.beforeRaw = string(raw)
	}
	if strings.IndexByte(st.beforeRaw, 0) >= 0 {
		return false, fmt.Errorf("%w: %q", ErrBinaryFile, st.displayPath)
	}
	st.oldTag, canSnapshot = FileHashWithCutoff(raw)
	return canSnapshot, nil
}

func (st *stagedSection) resolveFileOps(fs FileIO, ops []Operation) error {
	for _, op := range ops {
		switch op.Kind {
		case OpRem:
			st.removed = true
		case OpMove:
			dest, err := fs.ResolveCanonical(op.MoveDest)
			if err != nil {
				return fmt.Errorf("resolving MV destination %q: %w", op.MoveDest, err)
			}
			if dest == st.canonical {
				return fmt.Errorf("cannot MV %q to the same canonical path", st.displayPath)
			}
			st.moveDest = dest
			st.moveDisplay = op.MoveDest
		}
	}
	return nil
}

func (st *stagedSection) updateVFS(vfs map[string]virtualFile) {
	if st.removed {
		vfs[st.canonical] = virtualFile{removed: true}
		return
	}
	target := st.canonical
	if st.moveDest != "" {
		vfs[st.canonical] = virtualFile{removed: true}
		target = st.moveDest
	}
	vfs[target] = virtualFile{raw: st.afterRaw}
}

func effectiveTrailingNL(tf textFormat, afterLines []string) bool {
	if len(afterLines) == 0 {
		return false
	}
	if len(tf.lines) == 0 {
		return true
	}
	return tf.trailingNL
}

func resolveSectionOps(canonical string, lines []string, ops []Operation) ([]resolvedOp, error) {
	resolved := make([]resolvedOp, len(ops))
	var spans []*resolvedOp
	for i := range ops {
		op := &ops[i]
		r := &resolved[i]
		*r = resolvedOp{op: *op, start: op.Start, end: op.End}
		var err error
		switch op.Kind {
		case OpPutBlock, OpCutBlock, OpPasteBlock, OpPutAfterBlock, OpPasteAfterBlock:
			r.end, err = ResolveBlock(canonical, lines, op.Start)
			r.hasRange = op.Kind != OpPutAfterBlock && op.Kind != OpPasteAfterBlock
		default:
			err = r.resolveLineTarget(len(lines))
		}
		if err != nil {
			return nil, err
		}
		if r.hasRange || op.Kind == OpPutBefore || op.Kind == OpPasteBefore {
			spans = append(spans, r)
		}
	}
	if err := checkResolvedSpans(spans); err != nil {
		return nil, err
	}
	return resolved, nil
}

func (r *resolvedOp) resolveLineTarget(lineCount int) error {
	op := &r.op
	switch op.Kind {
	case OpPutRange, OpCutRange, OpPasteRange:
		if op.Start < 1 || op.End > lineCount {
			return fmt.Errorf("line %d: range %d.=%d out of bounds (file has %d lines)", op.LineNo, op.Start, op.End, lineCount)
		}
		r.hasRange = true
	case OpPutBefore, OpPasteBefore:
		if op.Start > lineCount+1 {
			return fmt.Errorf("line %d: insert before line %d out of bounds (file has %d lines)", op.LineNo, op.Start, lineCount)
		}
	case OpPutAfter, OpPasteAfter:
		if op.Start < 1 || op.Start > lineCount {
			return fmt.Errorf("line %d: insert after line %d out of bounds (file has %d lines)", op.LineNo, op.Start, lineCount)
		}
	}
	return nil
}

func checkResolvedSpans(spans []*resolvedOp) error {
	slices.SortFunc(spans, func(a, b *resolvedOp) int {
		return a.start - b.start
	})
	var prev *resolvedOp
	for _, r := range spans {
		if !r.hasRange {
			if prev != nil && prev.start < r.start && r.start <= prev.end {
				return &ParseError{
					Line: r.op.LineNo,
					Code: "OVERLAPPING_RANGE",
					Message: fmt.Sprintf("PUT <%d overlaps range %d.=%d on line %d; use PUT <%d or PUT >%d instead",
						r.start, prev.start, prev.end, prev.op.LineNo, prev.start, prev.end),
				}
			}
			continue
		}
		if prev != nil && r.start <= prev.end {
			if r.op.LineNo < prev.op.LineNo {
				r, prev = prev, r
			}
			return fmt.Errorf("line %d: resolved range %d.=%d overlaps with %d.=%d", r.op.LineNo, r.start, r.end, prev.start, prev.end)
		}
		prev = r
	}
	return nil
}

// executeResolvedOpsWithEOL executes resolved operations while preserving each
// surviving line's original LF/CRLF terminator and choosing local EOL for edits.
func executeResolvedOpsWithEOL(lines, lineEOLs []string, defaultEOL string, ops []resolvedOp, clip *Clipboard) ([]lineCell, error) {
	if defaultEOL == "" {
		defaultEOL = "\n"
	}
	eolAt := func(ln int) string {
		if ln >= 1 && ln <= len(lineEOLs) && lineEOLs[ln-1] != "" {
			return lineEOLs[ln-1]
		}
		return defaultEOL
	}
	rangeEOL := func(start, end int) string {
		for ln := start; ln <= end; ln++ {
			if ln >= 1 && ln <= len(lineEOLs) && lineEOLs[ln-1] != "" {
				return lineEOLs[ln-1]
			}
		}
		return defaultEOL
	}
	makeCells := func(texts []string, eol string) []lineCell {
		out := make([]lineCell, len(texts))
		for i, t := range texts {
			out[i] = lineCell{text: t, eol: eol}
		}
		return out
	}

	type replacement struct {
		start int
		end   int
		cells []lineCell
	}
	var replacements []replacement
	insertsBefore := make(map[int][]lineCell) // 1-based line N (1 = BOF)
	insertsAfter := make(map[int][]lineCell)  // 1-based line N
	var insertsEOF []lineCell

	eofEOL := defaultEOL
	if len(lineEOLs) > 0 && lineEOLs[len(lineEOLs)-1] != "" {
		eofEOL = lineEOLs[len(lineEOLs)-1]
	}

	for _, r := range ops {
		switch r.op.Kind {
		case OpPutRange, OpPutBlock:
			replacements = append(replacements, replacement{
				start: r.start,
				end:   r.end,
				cells: makeCells(r.op.Lines, rangeEOL(r.start, r.end)),
			})
		case OpCutRange, OpCutBlock:
			captured := slices.Clone(lines[r.start-1 : r.end])
			clip.Cut(r.op.Register, captured)
			replacements = append(replacements, replacement{
				start: r.start,
				end:   r.end,
				cells: nil,
			})
		case OpPasteRange, OpPasteBlock:
			pasted, err := clip.Paste(r.op.Register)
			if err != nil {
				return nil, err
			}
			replacements = append(replacements, replacement{
				start: r.start,
				end:   r.end,
				cells: makeCells(pasted, rangeEOL(r.start, r.end)),
			})
		case OpPutBefore:
			insertsBefore[r.start] = append(insertsBefore[r.start], makeCells(r.op.Lines, eolAt(r.start))...)
		case OpPasteBefore:
			pasted, err := clip.Paste(r.op.Register)
			if err != nil {
				return nil, err
			}
			insertsBefore[r.start] = append(insertsBefore[r.start], makeCells(pasted, eolAt(r.start))...)
		case OpPutAfter:
			insertsAfter[r.start] = append(insertsAfter[r.start], makeCells(r.op.Lines, eolAt(r.start))...)
		case OpPasteAfter:
			pasted, err := clip.Paste(r.op.Register)
			if err != nil {
				return nil, err
			}
			insertsAfter[r.start] = append(insertsAfter[r.start], makeCells(pasted, eolAt(r.start))...)
		case OpPutAfterBlock:
			insertsAfter[r.end] = append(insertsAfter[r.end], makeCells(r.op.Lines, eolAt(r.end))...)
		case OpPasteAfterBlock:
			pasted, err := clip.Paste(r.op.Register)
			if err != nil {
				return nil, err
			}
			insertsAfter[r.end] = append(insertsAfter[r.end], makeCells(pasted, eolAt(r.end))...)
		case OpPutEOF:
			insertsEOF = append(insertsEOF, makeCells(r.op.Lines, eofEOL)...)
		case OpPasteEOF:
			pasted, err := clip.Paste(r.op.Register)
			if err != nil {
				return nil, err
			}
			insertsEOF = append(insertsEOF, makeCells(pasted, eofEOL)...)
		case OpRem, OpMove:
			// Handled at section level after edits.
		}
	}

	sort.Slice(replacements, func(i, j int) bool {
		return replacements[i].start < replacements[j].start
	})

	repByStart := make(map[int]replacement, len(replacements))
	for _, rep := range replacements {
		repByStart[rep.start] = rep
	}

	out := make([]lineCell, 0, len(lines)+len(insertsEOF))
	n := len(lines)

	// Handle BOF/EOF inserts even on empty or newly created files.
	if n == 0 {
		out = append(out, insertsBefore[1]...)
		out = append(out, insertsEOF...)
		return out, nil
	}

	for ln := 1; ln <= n; {
		if ins, ok := insertsBefore[ln]; ok {
			out = append(out, ins...)
		}
		if rep, ok := repByStart[ln]; ok {
			out = append(out, rep.cells...)
			// Emit any insertsAfter attached to the end of this replaced range.
			for k := rep.start; k <= rep.end; k++ {
				if ins, ok := insertsAfter[k]; ok {
					out = append(out, ins...)
				}
			}
			ln = rep.end + 1
			continue
		}
		origEOL := ""
		if ln <= len(lineEOLs) {
			origEOL = lineEOLs[ln-1]
		} else {
			origEOL = defaultEOL
		}
		out = append(out, lineCell{text: lines[ln-1], eol: origEOL})
		if ins, ok := insertsAfter[ln]; ok {
			out = append(out, ins...)
		}
		ln++
	}

	if ins, ok := insertsBefore[n+1]; ok {
		out = append(out, ins...)
	}
	out = append(out, insertsEOF...)
	return out, nil
}

func (s *EditStore) checkSeenLines(chatID string, st *stagedSection, normalized string, ops []resolvedOp) []int {
	var seenSet map[int]struct{}
	if snap, ok := s.ByHashFor(chatID, st.canonical, st.oldTag); ok {
		seenSet = snap.SeenLines
	} else if retired, ok := s.seenLinesForContentFor(chatID, st.canonical, PayloadHash(normalized)); ok {
		seenSet = retired
	} else if s.hasAnyVersion(st.canonical, st.oldTag) {
		seenSet = map[int]struct{}{0: {}}
	}
	if seenSet == nil {
		return nil
	}

	retained := s.retainedVersionsFor(chatID, st.canonical)

	unseenMap := make(map[int]struct{})
	for _, r := range ops {
		if !opUsesLineAnchor(r.op) {
			continue
		}
		switch r.op.Kind {
		case OpPutRange, OpPutBlock, OpCutRange, OpCutBlock, OpPasteRange, OpPasteBlock:
			var opUnseen []int
			for ln := r.start; ln <= r.end; ln++ {
				if _, ok := seenSet[ln]; !ok {
					opUnseen = append(opUnseen, ln)
				}
			}
			if len(opUnseen) == 0 {
				continue
			}
			if (r.op.Kind == OpPutRange || r.op.Kind == OpPutBlock) && rescueShiftedAnchors(st.beforeLines, r, opUnseen, retained) {
				continue
			}
			for _, ln := range opUnseen {
				unseenMap[ln] = struct{}{}
			}
		case OpPutAfterBlock, OpPasteAfterBlock:
			for _, ln := range []int{r.start, r.end} {
				if _, ok := seenSet[ln]; !ok {
					unseenMap[ln] = struct{}{}
				}
			}
		default:
			if _, ok := seenSet[r.start]; !ok {
				unseenMap[r.start] = struct{}{}
			}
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

// rescueShiftedAnchors returns true if every unseen line in the replacement op
// images a previously-seen line in a retained snapshot via Myers diff AND the
// replacement body carries unique, token-bounded current content (>= 8 trimmed
// chars, occurring once in currentLines) of both endpoints (first and last in order).
func rescueShiftedAnchors(currentLines []string, r resolvedOp, opUnseen []int, retained []Snapshot) bool {
	if len(r.op.Lines) == 0 || r.start < 1 || r.end > len(currentLines) {
		return false
	}

	// First check endpoint unique token-bounded content in replacement body.
	firstLine := currentLines[r.start-1]
	lastLine := currentLines[r.end-1]

	firstPos, okFirst := findUniqueEndpointInBody(firstLine, r.op.Lines, currentLines, 0)
	if !okFirst {
		return false
	}
	startSearch := firstPos
	if r.start == r.end {
		// Single-line replacement: first == last already matched at firstPos.
	} else {
		_, okLast := findUniqueEndpointInBody(lastLine, r.op.Lines, currentLines, startSearch)
		if !okLast {
			return false
		}
	}

	// Check whether every unseen anchor images a seen line in at least one retained snapshot.
	for _, prev := range retained {
		revMap := BuildReverseLineMap(prev.Lines, currentLines)
		allMappedAndSeen := true
		for _, ln := range opUnseen {
			prevLn, ok := revMap[ln]
			if !ok {
				allMappedAndSeen = false
				break
			}
			if prev.SeenLines != nil {
				if _, seen := prev.SeenLines[prevLn]; !seen {
					allMappedAndSeen = false
					break
				}
			}
		}
		if allMappedAndSeen {
			return true
		}
	}
	return false
}

// findUniqueEndpointInBody checks whether body[fromIdx:] contains unique,
// token-bounded content (>= 8 trimmed chars, occurring once across allLines)
// derived from targetLine.
func findUniqueEndpointInBody(targetLine string, body []string, allLines []string, fromIdx int) (int, bool) {
	trimmed := strings.TrimSpace(targetLine)
	if len(trimmed) < 8 {
		return -1, false
	}

	// Candidate 1: the whole trimmed endpoint line.
	if countTokenBoundedOccurrences(trimmed, allLines) == 1 {
		for i := fromIdx; i < len(body); i++ {
			if containsTokenBounded(body[i], trimmed) {
				return i, true
			}
		}
	}

	// Candidate 2: token-bounded contiguous sub-spans of trimmed (>= 8 chars) that occur once in allLines.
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
			for i := fromIdx; i < len(body); i++ {
				if containsTokenBounded(body[i], sub) {
					return i, true
				}
			}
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

const (
	maxReplacedSummaryLines = 12
	maxDroppedSummaryLines  = 6
	maxBoundarySnippetRunes = 60
)

func buildReplacedBoundarySummaries(beforeLines []string, ops []resolvedOp) []string {
	var out []string
	omitted := 0
	for _, r := range ops {
		if !r.hasRange || r.start < 1 || r.end > len(beforeLines) || r.end < r.start {
			continue
		}
		if len(out) >= maxReplacedSummaryLines {
			omitted++
			continue
		}
		first := compactBoundarySnippet(beforeLines[r.start-1])
		if r.start == r.end {
			out = append(out, fmt.Sprintf("- replaced %d: %q", r.start, first))
			continue
		}
		last := compactBoundarySnippet(beforeLines[r.end-1])
		out = append(out, fmt.Sprintf("- replaced %d..%d (%d: %q .. %d: %q)", r.start, r.end, r.start, first, r.end, last))
	}
	if omitted > 0 {
		out = append(out, fmt.Sprintf("- (... +%d more replaced ranges)", omitted))
	}
	return out
}

// buildUnmatchedDeletedSummaries surfaces non-trivial lines inside PUT replacements
// that disappeared completely (no close match in the replacement body), prioritizing
// inclusive boundary lines so silent semantic deletions (such as dropping a single
// statement inside an if-block without breaking syntax) are immediately visible.
func buildUnmatchedDeletedSummaries(beforeLines []string, ops []resolvedOp) []string {
	type droppedItem struct {
		line       int
		text       string
		isBoundary bool
	}
	var boundaryDrops []droppedItem
	var interiorDrops []droppedItem

	for _, r := range ops {
		if !r.hasRange || r.start < 1 || r.end > len(beforeLines) || r.end < r.start {
			continue
		}
		if r.op.Kind != OpPutRange && r.op.Kind != OpPutBlock {
			continue
		}
		if len(r.op.Lines) == 0 {
			continue // Explicit empty-body delete: already reported by replaced summary.
		}
		trimmedNew := make([]string, len(r.op.Lines))
		for i, nl := range r.op.Lines {
			trimmedNew[i] = strings.TrimSpace(nl)
		}
		for ln := r.start; ln <= r.end; ln++ {
			oldTrim := strings.TrimSpace(beforeLines[ln-1])
			if isTrivialDelimiterLine(oldTrim) {
				continue
			}
			if lineMatchedInReplacement(oldTrim, trimmedNew) {
				continue
			}
			item := droppedItem{
				line:       ln,
				text:       compactBoundarySnippet(oldTrim),
				isBoundary: ln == r.start || ln == r.end,
			}
			if item.isBoundary {
				boundaryDrops = append(boundaryDrops, item)
			} else {
				interiorDrops = append(interiorDrops, item)
			}
		}
	}

	all := append(boundaryDrops, interiorDrops...)
	if len(all) == 0 {
		return nil
	}
	limit := min(len(all), maxDroppedSummaryLines)
	out := make([]string, 0, limit+1)
	for _, d := range all[:limit] {
		if d.isBoundary {
			out = append(out, fmt.Sprintf("- dropped %d (boundary): %q", d.line, d.text))
		} else {
			out = append(out, fmt.Sprintf("- dropped %d: %q", d.line, d.text))
		}
	}
	if len(all) > limit {
		out = append(out, fmt.Sprintf("- (... +%d more dropped lines)", len(all)-limit))
	}
	return out
}

func isTrivialDelimiterLine(trimmed string) bool {
	switch trimmed {
	case "", "{", "}", "(", ")", "[", "]", "},", "),", "],", "};", ");", "];":
		return true
	}
	return false
}

func lineMatchedInReplacement(oldTrim string, newTrimmed []string) bool {
	for _, n := range newTrimmed {
		if n == "" {
			continue
		}
		if n == oldTrim {
			return true
		}
		if len(oldTrim) >= 8 && strings.Contains(n, oldTrim) {
			return true
		}
		if len(n) >= 8 && strings.Contains(oldTrim, n) {
			return true
		}
		if tokenJaccard(oldTrim, n) >= 0.50 {
			return true
		}
	}
	return false
}

func compactBoundarySnippet(line string) string {
	s := strings.TrimSpace(line)
	if utf8.RuneCountInString(s) <= maxBoundarySnippetRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxBoundarySnippetRunes-3 {
			return s[:i] + "..."
		}
		count++
	}
	return s
}

func checkBoundaryWarnings(canonical, beforeNorm string, beforeLines []string, afterRaw string, ops []resolvedOp) []string {
	afterNorm := parseTextFormat(afterRaw).normalized
	wasClean := ParsesCleanly(canonical, beforeNorm)
	isClean := ParsesCleanly(canonical, afterNorm)

	var warns []string
	var suspectBoundary string
	var blockHint string
	for _, r := range ops {
		if !r.hasRange || r.start < 1 || r.end > len(beforeLines) || r.end < r.start {
			continue
		}
		if r.op.Kind != OpPutRange && r.op.Kind != OpPutBlock {
			continue
		}
		if blockHint == "" && r.op.Kind == OpPutRange {
			if bs, be, _, ok := SuggestEnclosingBlock(canonical, beforeLines, r.start); ok {
				blockHint = fmt.Sprintf("; prefer PUT %d*: for block lines %d..%d", bs, bs, be)
			}
		}
		endLine := strings.TrimSpace(beforeLines[r.end-1])
		if !looksLikeStructuralBoundary(endLine) {
			continue
		}
		oldPar, oldBrace, oldBrack := delimiterBalanceLines(beforeLines[r.start-1 : r.end])
		newPar, newBrace, newBrack := delimiterBalanceLines(r.op.Lines)
		if oldPar != newPar || oldBrace != newBrace || oldBrack != newBrack {
			if suspectBoundary == "" {
				suspectBoundary = fmt.Sprintf("inclusive end line %d (%q)", r.end, compactBoundarySnippet(endLine))
			}
		}
	}

	if wasClean && !isClean {
		syntaxSuffix := ""
		if ok, detail := ParseSyntaxError(canonical, afterNorm); !ok && detail != "" {
			syntaxSuffix = " (" + detail + ")"
		}
		if suspectBoundary != "" {
			warns = append(warns, fmt.Sprintf("[BOUNDARY WARNING: edit broke syntax/delimiter balance%s; check %s%s]", syntaxSuffix, suspectBoundary, blockHint))
		} else {
			warns = append(warns, fmt.Sprintf("[BOUNDARY WARNING: edit broke syntax cleanliness%s; verify inclusive end lines%s]", syntaxSuffix, blockHint))
		}
	} else if !wasClean && suspectBoundary != "" {
		warns = append(warns, fmt.Sprintf("[BOUNDARY WARNING: delimiter balance changed around %s; verify inclusive end line%s]", suspectBoundary, blockHint))
	}
	return warns
}

func looksLikeStructuralBoundary(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	switch trimmed {
	case ")", "}", "]", "),", "},", "],", ");", "};", "];":
		return true
	}
	last := trimmed[len(trimmed)-1]
	return last == '{' || last == '}' || last == ')' || last == '(' || last == '[' || last == ']'
}

func delimiterBalanceLines(lines []string) (paren, brace, bracket int) {
	for _, line := range lines {
		inSingle := false
		inDouble := false
		inBacktick := false
		escaped := false
		for i := 0; i < len(line); i++ {
			c := line[i]
			if inDouble {
				if escaped {
					escaped = false
				} else if c == '\\' {
					escaped = true
				} else if c == '"' {
					inDouble = false
				}
				continue
			}
			if inSingle {
				if escaped {
					escaped = false
				} else if c == '\\' {
					escaped = true
				} else if c == '\'' {
					inSingle = false
				}
				continue
			}
			if inBacktick {
				if c == '`' {
					inBacktick = false
				}
				continue
			}
			if c == '/' && i+1 < len(line) && line[i+1] == '/' {
				break
			}
			switch c {
			case '"':
				inDouble = true
			case '\'':
				inSingle = true
			case '`':
				inBacktick = true
			case '(':
				paren++
			case ')':
				paren--
			case '{':
				brace++
			case '}':
				brace--
			case '[':
				bracket++
			case ']':
				bracket--
			}
		}
	}
	return paren, brace, bracket
}

func insertAfterPreviewHeader(preview string, hasMoveLine bool, extra string) string {
	if extra == "" {
		return preview
	}
	linesToSkip := 1
	if hasMoveLine {
		linesToSkip = 2
	}
	pos := 0
	for i := 0; i < linesToSkip; i++ {
		nl := strings.IndexByte(preview[pos:], '\n')
		if nl < 0 {
			return preview + extra
		}
		pos += nl + 1
	}
	// Insert right before the trailing newline of the header line(s).
	return preview[:pos-1] + extra + preview[pos-1:]
}

func buildMismatchError(st *stagedSection, sec Section, reason string) (*TagMismatchError, []int) {
	currentLines := st.beforeLines
	anchorSet := make(map[int]struct{})
	for _, op := range sec.Ops {
		if !opUsesLineAnchor(op) {
			continue
		}
		if len(currentLines) == 0 {
			continue
		}
		sLn := min(max(op.Start, 1), len(currentLines))
		eLn := min(max(op.End, 1), len(currentLines))
		if op.Kind == OpPutRange || op.Kind == OpCutRange || op.Kind == OpPasteRange {
			anchorSet[sLn] = struct{}{}
			anchorSet[eLn] = struct{}{}
		} else {
			anchorSet[sLn] = struct{}{}
		}
	}
	if len(anchorSet) == 0 && len(currentLines) > 0 {
		anchorSet[1] = struct{}{}
	}

	// Build +/- MismatchContextLines windows around each anchor.
	displaySet := make(map[int]struct{})
	for a := range anchorSet {
		lo := max(1, a-MismatchContextLines)
		hi := min(len(currentLines), a+MismatchContextLines)
		for ln := lo; ln <= hi; ln++ {
			displaySet[ln] = struct{}{}
		}
	}

	displayLines := make([]int, 0, len(displaySet))
	for ln := range displaySet {
		displayLines = append(displayLines, ln)
	}
	sort.Ints(displayLines)

	var b strings.Builder
	fmt.Fprintf(&b, "[%s#%s]", st.displayPath, st.oldTag)
	for i, ln := range displayLines {
		b.WriteByte('\n')
		if i > 0 && ln > displayLines[i-1]+1 {
			b.WriteString("...\n")
		}
		prefix := " "
		if _, isAnchor := anchorSet[ln]; isAnchor {
			prefix = "*"
		}
		fmt.Fprintf(&b, "%s%d:%s", prefix, ln, currentLines[ln-1])
	}

	return &TagMismatchError{
		Path:      st.displayPath,
		Expected:  sec.Tag,
		Actual:    st.oldTag,
		Reason:    reason,
		ReplyBody: b.String(),
	}, displayLines
}

// BuildCompactDiffPreview formats the compact post-edit reply:
// [PATH#NEWTAG], optional "Moved to <dest>", and changed regions showing
// NEWLINE:TEXT with +/-20 added-run context (collapsing runs > 41 lines with
// "..." in the middle) and omitting removed '-' lines.
func BuildCompactDiffPreview(displayPath, newTag, moveDest string, beforeLines, afterLines []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s#%s]", displayPath, newTag)
	if moveDest != "" {
		fmt.Fprintf(&b, "\nMoved to %s", moveDest)
	}

	ops := MyersDiff(beforeLines, afterLines)

	// Mark changed positions and a small +/-2 context around deletions/insertions,
	// while collapsing long pure-insert runs > 2*ResponseAddedRunContextLines + 1.
	type emitRow struct {
		lineNum  int // 0 means ellipsis "..."
		text     string
		ellipsis bool
	}

	// Identify which op indices are edits, and track runs of inserts.
	const hunkContext = 2
	nOps := len(ops)
	keepOp := make([]bool, nOps)

	for i, op := range ops {
		if op.Kind != DiffEqual {
			keepOp[i] = true
			// Include up to hunkContext preceding equal lines.
			ctx := 0
			for j := i - 1; j >= 0 && ctx < hunkContext; j-- {
				if ops[j].Kind == DiffEqual {
					keepOp[j] = true
					ctx++
				} else if ops[j].Kind == DiffInsert {
					break
				}
			}
			// Include up to hunkContext following equal lines.
			ctx = 0
			for j := i + 1; j < nOps && ctx < hunkContext; j++ {
				if ops[j].Kind == DiffEqual {
					keepOp[j] = true
					ctx++
				} else if ops[j].Kind == DiffInsert {
					break
				}
			}
		}
	}

	maxUncollapsedRun := 2*ResponseAddedRunContextLines + 1
	var rows []emitRow
	lastEmittedLine := 0

	emitLine := func(lineNum int, text string) {
		if lastEmittedLine > 0 && lineNum > lastEmittedLine+1 {
			if len(rows) == 0 || !rows[len(rows)-1].ellipsis {
				rows = append(rows, emitRow{ellipsis: true})
			}
		}
		rows = append(rows, emitRow{lineNum: lineNum, text: text})
		lastEmittedLine = lineNum
	}

	for i := 0; i < nOps; {
		op := ops[i]
		if op.Kind == DiffDelete {
			// Omit '-' removed lines in compact preview.
			i++
			continue
		}
		if op.Kind == DiffInsert {
			j := i
			for j < nOps && ops[j].Kind == DiffInsert {
				j++
			}
			runLen := j - i
			if runLen > maxUncollapsedRun {
				for k := i; k < i+ResponseAddedRunContextLines; k++ {
					emitLine(ops[k].NewLine, ops[k].Text)
				}
				rows = append(rows, emitRow{ellipsis: true})
				lastEmittedLine = ops[j-ResponseAddedRunContextLines].NewLine - 1
				for k := j - ResponseAddedRunContextLines; k < j; k++ {
					emitLine(ops[k].NewLine, ops[k].Text)
				}
			} else {
				for k := i; k < j; k++ {
					emitLine(ops[k].NewLine, ops[k].Text)
				}
			}
			i = j
			continue
		}
		// DiffEqual
		if keepOp[i] {
			emitLine(op.NewLine, op.Text)
		}
		i++
	}

	for _, r := range rows {
		b.WriteByte('\n')
		if r.ellipsis {
			b.WriteString("...")
		} else {
			fmt.Fprintf(&b, "%d:%s", r.lineNum, r.text)
		}
	}
	return b.String()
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
