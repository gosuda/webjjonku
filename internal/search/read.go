package search

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/budget"
	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/workspace"
)

// ReadRequest specifies parameters for Engine.ReadFile.
type ReadRequest struct {
	Path        string `json:"path"`
	Force       bool   `json:"force,omitempty"`
	MaxBytes    int    `json:"max_bytes,omitempty"`
	DeferCommit bool   `json:"-"`
}

// ReadResult holds the formatted output and metadata from Engine.ReadFile.
type ReadResult struct {
	Output        string
	RelPath       string
	CanonicalPath string
	Tag           string
	TotalLines    int
	FromCache     bool
	Folded        bool
	RecoveredFrom string
	Truncated     bool
	Commit        func(allowReadCache bool)
}

func withRecoveryNotice(relPath, recoveredFrom, text string) string {
	if recoveredFrom == "" {
		return text
	}
	return fmt.Sprintf("[Recovered unique suffix match: %s]\n%s", relPath, text)
}

func (r *fileRead) cacheKey(contentSHA string) loopguard.ReadCacheKey {
	return loopguard.ReadCacheKey{
		CanonicalPath:      r.resolved.AbsPath,
		NormalizedSelector: r.sel.NormalizedSelector(),
		MtimeUnixNano:      r.info.ModTime().UnixNano(),
		SizeBytes:          r.info.Size(),
		ContentSHA256:      contentSHA,
	}
}

func cachedReadResult(guard *loopguard.Guard, key loopguard.ReadCacheKey, resolved workspace.ResolvedPath, recoveredFrom string, force bool) (ReadResult, bool) {
	if guard == nil || force {
		return ReadResult{}, false
	}
	cachedTag, hit := guard.CheckReadCache(key)
	if !hit {
		return ReadResult{}, false
	}
	guard.RecordFileRead(resolved.RelPath)
	notice := loopguard.DuplicateReadNotice(resolved.RelPath, cachedTag)
	notice = withRecoveryNotice(resolved.RelPath, recoveredFrom, notice)
	return ReadResult{
		Output:        notice,
		RelPath:       resolved.RelPath,
		CanonicalPath: resolved.AbsPath,
		Tag:           cachedTag,
		FromCache:     true,
		RecoveredFrom: recoveredFrom,
	}, true
}

func (e *Engine) resolveReadTarget(ctx context.Context, chatID string, sel ParsedSelector) (workspace.ResolvedPath, string, error) {
	resolved, err := e.workspace.ResolvePathFor(chatID, sel.Path)
	if err != nil {
		return workspace.ResolvedPath{}, "", err
	}
	if resolved.Exists {
		return resolved, "", nil
	}
	if filepath.IsAbs(sel.Path) {
		return workspace.ResolvedPath{}, "", fmt.Errorf("file %q: %w", sel.Path, os.ErrNotExist)
	}
	matchRel, recErr := e.recoverUniqueSuffix(ctx, sel.Path)
	if recErr != nil {
		return workspace.ResolvedPath{}, "", recErr
	}
	reResolved, err := e.workspace.ResolvePathFor(chatID, matchRel)
	if err != nil {
		return workspace.ResolvedPath{}, "", err
	}
	if !reResolved.Exists {
		return workspace.ResolvedPath{}, "", fmt.Errorf("file %q: %w", sel.Path, os.ErrNotExist)
	}
	return reResolved, sel.Path, nil
}

func statReadTarget(resolved workspace.ResolvedPath) (fs.FileInfo, error) {
	linfo, err := os.Lstat(resolved.AbsPath)
	if err != nil {
		return nil, fmt.Errorf("lstat %q: %w", resolved.RelPath, err)
	}
	if isSpecialFile(linfo.Mode()) {
		return nil, fmt.Errorf("%q: %w", resolved.RelPath, ErrSpecialFile)
	}
	info, err := os.Stat(resolved.AbsPath)
	if err != nil {
		return nil, fmt.Errorf("stat %q: %w", resolved.RelPath, err)
	}
	if isSpecialFile(info.Mode()) {
		return nil, fmt.Errorf("%q: %w", resolved.RelPath, ErrSpecialFile)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%q: %w", resolved.RelPath, ErrIsDirectory)
	}
	return info, nil
}

type commitRead struct {
	edits       *hashline.EditStore
	guard       *loopguard.Guard
	chatID      string
	resolved    workspace.ResolvedPath
	cacheKey    loopguard.ReadCacheKey
	tag, text   string
	seen        []int
	canSnapshot bool
	deferCommit bool
}

func (c commitRead) commitFn() func(allowReadCache bool) {
	fn := func(allowReadCache bool) {
		if c.edits != nil && c.canSnapshot {
			c.edits.RecordSnapshotFor(c.chatID, c.resolved.AbsPath, c.text, c.seen)
		}
		if c.guard != nil {
			if allowReadCache {
				c.guard.RecordReadCache(c.cacheKey, c.tag)
			}
			c.guard.RecordFileRead(c.resolved.RelPath)
		}
	}
	if !c.deferCommit {
		fn(true)
	}
	return fn
}

// ReadFile performs a smart workspace or artifact read supporting inline
// selectors, +1/-3 non-raw single-range padding, 100+ line function body
// folding, unique suffix recovery on ENOENT, special-file and binary guards,
// duplicate-read fingerprint caching, and EditStore provenance recording.
func (e *Engine) ReadFile(ctx context.Context, req ReadRequest) (ReadResult, error) {
	if err := ctx.Err(); err != nil {
		return ReadResult{}, err
	}

	sel, err := ParseSelector(req.Path)
	if err != nil {
		return ReadResult{}, err
	}

	maxBytes := req.MaxBytes
	if maxBytes <= 0 {
		maxBytes = e.defaultReadBytes
	}

	if sel.IsArtifact {
		return e.readArtifact(ctx, sel, maxBytes)
	}

	if e.workspace == nil {
		return ReadResult{}, ErrNoWorkspace
	}

	chatID := chatctx.FromContext(ctx)
	guard := e.guardForContext(ctx)

	resolved, recoveredFrom, err := e.resolveReadTarget(ctx, chatID, sel)
	if err != nil {
		return ReadResult{}, err
	}

	// Special File Guard BEFORE opening to prevent blocking on FIFOs, devices, or sockets.
	info, err := statReadTarget(resolved)
	if err != nil {
		return ReadResult{}, err
	}

	// Open through cached *os.Root for kernel path confinement (never close root!).
	rootHandle, err := e.workspace.OpenRoot(resolved.Root)
	if err != nil {
		return ReadResult{}, fmt.Errorf("open workspace root: %w", err)
	}

	read := fileRead{
		ctx:           ctx,
		rootHandle:    rootHandle,
		resolved:      resolved,
		info:          info,
		sel:           sel,
		force:         req.Force,
		deferCommit:   req.DeferCommit,
		maxBytes:      maxBytes,
		recoveredFrom: recoveredFrom,
		chatID:        chatID,
		guard:         guard,
	}

	// Large files > MaxTaggedFileBytes (64 MiB) are streamed to avoid OOM and remain untagged.
	if info.Size() > hashline.MaxTaggedFileBytes {
		return e.readLargeUntaggedFile(read)
	}

	return e.readTaggedFile(read)
}

func (e *Engine) readTaggedFile(r fileRead) (ReadResult, error) {
	data, err := readConfinedFileBytes(r.rootHandle, r.resolved.RelPath)
	if err != nil {
		return ReadResult{}, err
	}

	sum := sha256.Sum256(data)
	contentSHA := hex.EncodeToString(sum[:])
	cacheKey := r.cacheKey(contentSHA)

	if res, hit := cachedReadResult(r.guard, cacheKey, r.resolved, r.recoveredFrom, r.force); hit {
		return res, nil
	}

	tag, canSnapshot := hashline.FileHashWithCutoff(data)
	text := string(data)
	lines := splitNormalizedLines(text)
	totalLines := len(lines)

	prefix := withRecoveryNotice(r.resolved.RelPath, r.recoveredFrom, formatFileHeader(r.resolved.RelPath, tag))

	body, seenLines, folded, truncated := renderFileBody(r.resolved.AbsPath, lines, len(data), r.sel, r.maxBytes, len(prefix))

	var out strings.Builder
	out.WriteString(prefix)
	if body != "" {
		out.WriteByte('\n')
		out.WriteString(body)
	}

	commitFn := commitRead{
		edits:       e.edits,
		guard:       r.guard,
		chatID:      r.chatID,
		resolved:    r.resolved,
		cacheKey:    cacheKey,
		tag:         tag,
		text:        text,
		seen:        seenLines,
		canSnapshot: canSnapshot,
		deferCommit: r.deferCommit,
	}.commitFn()

	return ReadResult{
		Output:        out.String(),
		RelPath:       r.resolved.RelPath,
		CanonicalPath: r.resolved.AbsPath,
		Tag:           tag,
		TotalLines:    totalLines,
		FromCache:     false,
		Folded:        folded,
		RecoveredFrom: r.recoveredFrom,
		Truncated:     truncated,
		Commit:        commitFn,
	}, nil
}

func (e *Engine) readArtifact(ctx context.Context, sel ParsedSelector, maxBytes int) (ReadResult, error) {
	if err := ctx.Err(); err != nil {
		return ReadResult{}, err
	}
	if e.artifacts == nil {
		return ReadResult{}, artifact.ErrStoreUnavailable
	}
	data, err := e.artifacts.Read(sel.ArtifactID)
	if err != nil {
		return ReadResult{}, err
	}
	if isBinaryBytes(data) {
		return ReadResult{}, fmt.Errorf("%s: %w", sel.Path, ErrBinaryFile)
	}

	lines := splitNormalizedLines(string(data))
	header := fmt.Sprintf("[%s]", sel.Path)
	// Artifacts do not trigger source-code folding; treat bare reads as plain line reads.
	body, _, _, truncated := renderArtifactBody(lines, sel, maxBytes, len(header))

	var out strings.Builder
	out.WriteString(header)
	if body != "" {
		out.WriteByte('\n')
		out.WriteString(body)
	}

	return ReadResult{
		Output:        out.String(),
		RelPath:       sel.Path,
		CanonicalPath: sel.Path,
		TotalLines:    len(lines),
		Truncated:     truncated,
	}, nil
}

func renderArtifactBody(lines []string, sel ParsedSelector, maxBytes, headerBytes int) (body string, seen []int, folded bool, truncated bool) {
	if !sel.HasSelector() || (sel.Raw && len(sel.Ranges) == 0) {
		return renderRanges(lines, []ResolvedRange{{Start: 1, End: len(lines)}}, maxBytes, headerBytes)
	}
	return renderFileBody("", lines, 0, sel, maxBytes, headerBytes)
}

type fileRead struct {
	ctx           context.Context
	rootHandle    *os.Root
	resolved      workspace.ResolvedPath
	info          fs.FileInfo
	sel           ParsedSelector
	force         bool
	deferCommit   bool
	maxBytes      int
	recoveredFrom string
	chatID        string
	guard         *loopguard.Guard
}

func openLargeProbe(rootHandle *os.Root, relPath string) (*os.File, int64, []byte, error) {
	f, err := rootHandle.Open(filepath.FromSlash(relPath))
	if err != nil {
		return nil, 0, nil, fmt.Errorf("open %q: %w", relPath, err)
	}
	probe := make([]byte, binaryProbeBytes)
	n, probeErr := f.Read(probe)
	if probeErr != nil && !errors.Is(probeErr, io.EOF) {
		f.Close()
		return nil, 0, nil, fmt.Errorf("read %q: %w", relPath, probeErr)
	}
	sample := probe[:n]
	if isBinaryBytes(sample) {
		f.Close()
		return nil, 0, nil, fmt.Errorf("%q: %w", relPath, ErrBinaryFile)
	}
	var offset int64
	const bom = "\xef\xbb\xbf"
	if bytes.HasPrefix(sample, []byte(bom)) {
		offset = int64(len(bom))
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		f.Close()
		return nil, 0, nil, fmt.Errorf("seek %q: %w", relPath, err)
	}
	return f, offset, probe, nil
}

func (r fileRead) stream(f *os.File, offset int64, probe []byte, prefix string) (string, int, bool, error) {
	var out strings.Builder
	out.WriteString(prefix)
	lineNum := 0
	truncated := r.maxBytes > 0 && r.maxBytes <= len(prefix)+1
	if !truncated {
		total := math.MaxInt
		if slices.ContainsFunc(r.sel.Ranges, func(lr LineRange) bool { return lr.Tail > 0 }) {
			var err error
			total, err = countStreamLines(r.ctx, f, offset, probe)
			if err != nil {
				return "", 0, false, fmt.Errorf("count lines in %q: %w", r.resolved.RelPath, err)
			}
		}
		window := streamWindow{out: &out, maxBytes: r.maxBytes, headerBytes: out.Len()}
		var err error
		lineNum, truncated, err = window.read(r.ctx, f, r.sel, total)
		if err != nil {
			return "", 0, false, fmt.Errorf("read %q: %w", r.resolved.RelPath, err)
		}
		if total != math.MaxInt {
			lineNum = total
		}
	}
	if truncated {
		out.WriteString("\n" + readBudgetTruncatedMarker)
	}
	return out.String(), lineNum, truncated, nil
}

func (e *Engine) readLargeUntaggedFile(req fileRead) (ReadResult, error) {
	resolved := req.resolved
	guard := e.guardForContext(req.ctx)
	cacheKey := req.cacheKey("")
	if res, hit := cachedReadResult(guard, cacheKey, resolved, req.recoveredFrom, req.force); hit {
		res.Tag = ""
		return res, nil
	}

	f, offset, probe, err := openLargeProbe(req.rootHandle, resolved.RelPath)
	if err != nil {
		return ReadResult{}, err
	}
	defer f.Close()

	prefix := withRecoveryNotice(resolved.RelPath, req.recoveredFrom, formatFileHeader(resolved.RelPath, ""))
	output, lineNum, truncated, err := req.stream(f, offset, probe, prefix)
	if err != nil {
		return ReadResult{}, err
	}
	commitFn := commitRead{guard: guard, resolved: resolved, cacheKey: cacheKey, deferCommit: req.deferCommit}.commitFn()

	return ReadResult{
		Output:        output,
		RelPath:       resolved.RelPath,
		CanonicalPath: resolved.AbsPath,
		TotalLines:    lineNum,
		RecoveredFrom: req.recoveredFrom,
		Truncated:     truncated,
		Commit:        commitFn,
	}, nil
}

func countStreamLines(ctx context.Context, f *os.File, offset int64, buf []byte) (int, error) {
	lines := 0
	terminated := true
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		n, err := f.ReadAt(buf, offset)
		if n > 0 {
			lines += bytes.Count(buf[:n], []byte{'\n'})
			terminated = bytes.HasSuffix(buf[:n], []byte{'\n'})
			offset += int64(n)
		}
		if errors.Is(err, io.EOF) {
			if !terminated {
				lines++
			}
			return lines, nil
		}
		if err != nil {
			return 0, err
		}
	}
}

type streamWindow struct {
	out                   *strings.Builder
	maxBytes, headerBytes int
	leading               string
}

func (w *streamWindow) read(ctx context.Context, f *os.File, sel ParsedSelector, total int) (int, bool, error) {
	ranges, required := sel.readRanges(total)
	reader := bufio.NewReaderSize(f, 64*1024)
	lineNum := 0
	continuation := false
	for len(ranges) > 0 {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		line, more, err := reader.ReadLine()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return 0, false, err
		}
		skip := continuation
		continuation = more
		if skip {
			continue
		}
		lineNum++
		if lineNum > ranges[0].End {
			ranges = ranges[1:]
			continue
		}
		if lineNum >= ranges[0].Start && !w.writeLine(lineNum, line, ranges[0].Start, required) {
			return lineNum, true, nil
		}
	}
	if lineNum > 0 && w.out.Len() == w.headerBytes {
		fmt.Fprintf(w.out, "\n"+pastEndFormat, lineNum)
	}
	return lineNum, false, nil
}

func (w *streamWindow) writeLine(number int, line []byte, start, required int) bool {
	line = line[:min(len(line), budget.DefaultMaxLineBytes+1)]
	text, _ := budget.TruncateLine(string(line), budget.DefaultMaxLineBytes)
	row := fmt.Sprintf("%d:%s", number, text)
	if number < required {
		w.leading = row
		return true
	}
	if number == required && w.leading != "" && (w.maxBytes <= 0 || w.out.Len()+len(w.leading)+len(row)+2 <= w.maxBytes) {
		w.writeRow(w.leading)
	}
	if number == start && number != required && !w.writeRow("...") {
		return false
	}
	return w.writeRow(row)
}

func (w *streamWindow) writeRow(row string) bool {
	fits := w.maxBytes <= 0 || w.out.Len()+len(row)+1 <= w.maxBytes
	if !fits {
		if w.out.Len() != w.headerBytes {
			return false
		}
		row = row[:floorUTF8Bytes(row, w.maxBytes-w.headerBytes-1)]
	}
	w.out.WriteByte('\n')
	w.out.WriteString(row)
	return fits
}

const pastEndFormat = "[Requested line range is past end of file (%d lines)]"

func (s ParsedSelector) readRanges(total int) ([]ResolvedRange, int) {
	if len(s.Ranges) == 0 {
		return []ResolvedRange{{Start: 1, End: total}}, 1
	}
	ranges := s.ResolveRanges(total)
	if len(ranges) == 0 {
		return nil, 0
	}
	first := &ranges[0]
	required := first.Start
	if !s.Raw && s.IsSingleRange() {
		first.Start = max(1, first.Start-rangeLeadingContextLines)
		first.End += min(rangeTrailingContextLines, total-first.End)
	}
	return ranges, required
}

func readConfinedFileBytes(rootHandle *os.Root, relSlash string) ([]byte, error) {
	f, err := rootHandle.Open(filepath.FromSlash(relSlash))
	if err != nil {
		return nil, fmt.Errorf("open %q: %w", relSlash, err)
	}
	defer f.Close()

	// Probe initial 8 KiB for NUL bytes before reading the rest of the file.
	probe := make([]byte, binaryProbeBytes)
	n, err := io.ReadFull(f, probe)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read %q: %w", relSlash, err)
	}
	probe = probe[:n]
	if isBinaryBytes(probe) {
		return nil, fmt.Errorf("%q: %w", relSlash, ErrBinaryFile)
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return probe, nil
	}

	rest, err := io.ReadAll(f)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", relSlash, err)
	}
	data := make([]byte, len(probe)+len(rest))
	copy(data, probe)
	copy(data[len(probe):], rest)
	return data, nil
}

func formatFileHeader(relPath, tag string) string {
	if tag == "" {
		return fmt.Sprintf("[%s]", relPath)
	}
	return fmt.Sprintf("[%s#%s]", relPath, tag)
}

func renderFileBody(
	filename string,
	lines []string,
	byteSize int,
	sel ParsedSelector,
	maxBytes int,
	headerBytes int,
) (body string, seen []int, folded bool, truncated bool) {
	total := len(lines)
	seen = make([]int, 0)
	if total == 0 {
		return "", seen, false, false
	}

	// Bare read: attempt 100+ line folding when eligible.
	if !sel.HasSelector() {
		if rows, ok := buildFoldedView(filename, lines, byteSize); ok {
			b, s, trunc := renderFoldedRows(rows, maxBytes, headerBytes)
			return b, s, true, trunc
		}
	}

	ranges, required := sel.readRanges(total)
	if len(ranges) == 0 {
		return fmt.Sprintf(pastEndFormat, total), seen, false, false
	}
	if !sel.Raw && sel.IsSingleRange() {
		r := ranges[0]
		b, s, trunc, reached := renderSingleRangeWithCheck(lines, r.Start, r.End, required, maxBytes, headerBytes)
		if !reached && r.Start < required {
			b, s, trunc, _ = renderSingleRangeWithCheck(lines, required, r.End, required, maxBytes, headerBytes)
		}
		return b, s, false, trunc
	}
	return renderRanges(lines, ranges, maxBytes, headerBytes)
}

const readBudgetTruncatedMarker = "[...output truncated by byte budget; use line range selector to inspect further...]"

func readBudget(maxBytes, headerBytes int) (int, bool) {
	if maxBytes <= 0 {
		return 0, false
	}
	return maxBytes - headerBytes - 1, true
}

type lineWriter struct {
	b           strings.Builder
	seen        []int
	budgetBytes int
	hasBudget   bool
	truncated   bool
	cut         bool
}

func (w *lineWriter) addRow(row string, seenLines []int, cutFirst bool) bool {
	addLen := len(row)
	if w.b.Len() > 0 {
		addLen++
	}
	if w.hasBudget && w.b.Len()+addLen > w.budgetBytes {
		if w.b.Len() == 0 && cutFirst {
			cut := floorUTF8Bytes(row, w.budgetBytes)
			w.b.WriteString(row[:cut])
			w.cut = true
		}
		w.truncated = true
		return false
	}
	if w.b.Len() > 0 {
		w.b.WriteByte('\n')
	}
	w.b.WriteString(row)
	w.seen = append(w.seen, seenLines...)
	return true
}

func (w *lineWriter) addSeparator(sep string) bool {
	if w.hasBudget && w.b.Len()+len(sep)+1 > w.budgetBytes {
		w.truncated = true
		return false
	}
	w.b.WriteByte('\n')
	w.b.WriteString(sep)
	return true
}

func (w *lineWriter) finish() (string, []int, bool) {
	if w.truncated {
		if w.b.Len() > 0 {
			w.b.WriteByte('\n')
		}
		w.b.WriteString(readBudgetTruncatedMarker)
	}
	return w.b.String(), w.seen, w.truncated
}

func (w *lineWriter) writeRange(lines []string, r ResolvedRange) {
	for ln := r.Start; ln <= r.End; ln++ {
		lineText, lineTrunc := budget.TruncateLine(lines[ln-1], budget.DefaultMaxLineBytes)
		row := fmt.Sprintf("%d:%s", ln, lineText)
		var seenLines []int
		if !lineTrunc {
			seenLines = []int{ln}
		}
		if !w.addRow(row, seenLines, true) {
			return
		}
	}
}

func foldRowText(text string) (string, bool) {
	if len(text) <= budget.DefaultMaxLineBytes {
		return text, false
	}
	return budget.TruncateLine(text, budget.DefaultMaxLineBytes)
}

func renderFoldedRows(rows []foldRenderLine, maxBytes, headerBytes int) (string, []int, bool) {
	budgetBytes, hasBudget := readBudget(maxBytes, headerBytes)
	w := lineWriter{
		budgetBytes: budgetBytes,
		hasBudget:   hasBudget,
		seen:        make([]int, 0, len(rows)),
	}
	if hasBudget && budgetBytes <= 0 {
		if len(rows) > 0 {
			return readBudgetTruncatedMarker, w.seen, true
		}
		return "", w.seen, false
	}
	for _, row := range rows {
		text, lineTrunc := foldRowText(row.text)
		var seenLines []int
		if !lineTrunc {
			seenLines = row.seenLines
		}
		if !w.addRow(text, seenLines, true) {
			break
		}
	}
	return w.finish()
}

func renderSingleRangeWithCheck(
	lines []string,
	start, end, requiredLine, maxBytes, headerBytes int,
) (body string, seen []int, truncated bool, reachedRequired bool) {
	budgetBytes, hasBudget := readBudget(maxBytes, headerBytes)
	w := lineWriter{
		budgetBytes: budgetBytes,
		hasBudget:   hasBudget,
		seen:        make([]int, 0, end-start+1),
	}
	if hasBudget && budgetBytes <= 0 {
		if start <= end {
			return readBudgetTruncatedMarker, w.seen, true, false
		}
		return "", w.seen, false, false
	}

	for ln := start; ln <= end; ln++ {
		lineText, lineTrunc := budget.TruncateLine(lines[ln-1], budget.DefaultMaxLineBytes)
		row := fmt.Sprintf("%d:%s", ln, lineText)
		var seenLines []int
		if !lineTrunc {
			seenLines = []int{ln}
		}
		// Always emit at least the first line when retrying without leading context.
		if !w.addRow(row, seenLines, ln == requiredLine) {
			if w.cut {
				reachedRequired = true
			}
			break
		}
		if ln >= requiredLine {
			reachedRequired = true
		}
	}
	body, seenOut, trunc := w.finish()
	return body, seenOut, trunc, reachedRequired
}

func renderRanges(
	lines []string,
	ranges []ResolvedRange,
	maxBytes, headerBytes int,
) (body string, seen []int, folded bool, truncated bool) {
	budgetBytes, hasBudget := readBudget(maxBytes, headerBytes)
	w := lineWriter{
		budgetBytes: budgetBytes,
		hasBudget:   hasBudget,
		seen:        make([]int, 0),
	}
	if hasBudget && budgetBytes <= 0 {
		if len(ranges) > 0 {
			return readBudgetTruncatedMarker, w.seen, false, true
		}
		return "", w.seen, false, false
	}

	for rIdx, r := range ranges {
		if rIdx > 0 && !w.addSeparator("...") {
			break
		}
		w.writeRange(lines, r)
		if w.truncated {
			break
		}
	}
	body, seenOut, trunc := w.finish()
	return body, seenOut, false, trunc
}

type suffixWalk struct {
	want     string
	matcher  *gitignoreMatcher
	matches  []string
	timedOut bool
	err      error
}

func (w *suffixWalk) expired(ctx, walkCtx context.Context) bool {
	err := walkCtx.Err()
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		w.timedOut = true
	} else {
		w.err = err
	}
	return true
}

func (w *suffixWalk) walk(ctx, walkCtx context.Context, dirAbs, dirRel string) error {
	if w.expired(ctx, walkCtx) {
		return w.err
	}
	for _, entry := range listReadableDirEntries(dirAbs) {
		if w.expired(ctx, walkCtx) {
			return w.err
		}
		stop, err := w.visit(ctx, walkCtx, dirAbs, dirRel, entry)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
	return nil
}

func (w *suffixWalk) visit(ctx, walkCtx context.Context, dirAbs, dirRel string, entry fs.DirEntry) (bool, error) {
	name := entry.Name()
	if isSpecialFile(entry.Type()) {
		return false, nil
	}
	var rel string
	if dirRel == "" {
		rel = name
	} else {
		rel = dirRel + "/" + name
	}
	isDir := entry.IsDir()
	if w.matcher.IsIgnored(rel, isDir) {
		return false, nil
	}
	if isDir {
		if err := w.walk(ctx, walkCtx, filepath.Join(dirAbs, name), rel); err != nil {
			return false, err
		}
		return false, nil
	}
	if rel == w.want || strings.HasSuffix(rel, "/"+w.want) {
		w.matches = append(w.matches, rel)
		if len(w.matches) > 6 {
			// Already ambiguous (>1); keep a small sample for the error message.
			return true, nil
		}
	}
	return false, nil
}

func suffixResult(requested string, matches []string, timedOut bool) (string, error) {
	if len(matches) == 1 && !timedOut {
		return matches[0], nil
	}
	if len(matches) > 1 {
		sort.Strings(matches)
		sample := matches
		if len(sample) > 5 {
			sample = sample[:5]
		}
		return "", fmt.Errorf("file %q not found (%w); ambiguous suffix matched multiple files: %s",
			requested, os.ErrNotExist, strings.Join(sample, ", "))
	}
	if timedOut {
		return "", fmt.Errorf("file %q not found (%w); suffix recovery timed out", requested, os.ErrNotExist)
	}
	return "", fmt.Errorf("file %q: %w", requested, os.ErrNotExist)
}

func (e *Engine) recoverUniqueSuffix(ctx context.Context, requested string) (string, error) {
	root := e.workspace.ActiveRootFor(chatctx.FromContext(ctx))
	if root == "" {
		return "", fmt.Errorf("file %q: %w", requested, os.ErrNotExist)
	}

	want := cleanRelSlash(requested)
	if want == "" {
		return "", fmt.Errorf("file %q: %w", requested, os.ErrNotExist)
	}

	walkCtx, cancel := context.WithTimeout(ctx, e.suffixTimeout)
	defer cancel()

	w := suffixWalk{want: want, matcher: newGitignoreMatcher(root, explicitDefaultsInPattern(want))}
	if err := w.walk(ctx, walkCtx, root, ""); err != nil {
		return "", err
	}
	return suffixResult(requested, w.matches, w.timedOut)
}

func floorUTF8Bytes(s string, maxBytes int) int {
	if maxBytes <= 0 {
		return 0
	}
	if maxBytes >= len(s) {
		return len(s)
	}
	i := maxBytes
	for i > 0 && (s[i]&0xC0) == 0x80 {
		i--
	}
	return i
}

func ceilUTF8Bytes(s string, minByte int) int {
	if minByte <= 0 {
		return 0
	}
	if minByte >= len(s) {
		return len(s)
	}
	i := minByte
	for i < len(s) && (s[i]&0xC0) == 0x80 {
		i++
	}
	return i
}
