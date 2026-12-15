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

	resolved, err := e.workspace.ResolvePathFor(chatID, sel.Path)
	if err != nil {
		return ReadResult{}, err
	}

	recoveredFrom := ""
	if !resolved.Exists {
		if filepath.IsAbs(sel.Path) {
			return ReadResult{}, fmt.Errorf("file %q: %w", sel.Path, os.ErrNotExist)
		}
		matchRel, recErr := e.recoverUniqueSuffix(ctx, sel.Path)
		if recErr != nil {
			return ReadResult{}, recErr
		}
		reResolved, err := e.workspace.ResolvePathFor(chatID, matchRel)
		if err != nil {
			return ReadResult{}, err
		}
		if !reResolved.Exists {
			return ReadResult{}, fmt.Errorf("file %q: %w", sel.Path, os.ErrNotExist)
		}
		recoveredFrom = sel.Path
		resolved = reResolved
	}

	// Special File Guard BEFORE opening to prevent blocking on FIFOs, devices, or sockets.
	linfo, err := os.Lstat(resolved.AbsPath)
	if err != nil {
		return ReadResult{}, fmt.Errorf("lstat %q: %w", resolved.RelPath, err)
	}
	if isSpecialFile(linfo.Mode()) {
		return ReadResult{}, fmt.Errorf("%q: %w", resolved.RelPath, ErrSpecialFile)
	}
	info, err := os.Stat(resolved.AbsPath)
	if err != nil {
		return ReadResult{}, fmt.Errorf("stat %q: %w", resolved.RelPath, err)
	}
	if isSpecialFile(info.Mode()) {
		return ReadResult{}, fmt.Errorf("%q: %w", resolved.RelPath, ErrSpecialFile)
	}
	if info.IsDir() {
		return ReadResult{}, fmt.Errorf("%q: %w", resolved.RelPath, ErrIsDirectory)
	}

	// Open through cached *os.Root for kernel path confinement (never close root!).
	rootHandle, err := e.workspace.OpenRoot(resolved.Root)
	if err != nil {
		return ReadResult{}, fmt.Errorf("open workspace root: %w", err)
	}

	// Large files > MaxTaggedFileBytes (64 MiB) are streamed to avoid OOM and remain untagged.
	if info.Size() > hashline.MaxTaggedFileBytes {
		return e.readLargeUntaggedFile(ctx, rootHandle, resolved, info, sel, req.Force, req.DeferCommit, maxBytes, recoveredFrom)
	}

	data, err := readConfinedFileBytes(rootHandle, resolved.RelPath)
	if err != nil {
		return ReadResult{}, err
	}

	sum := sha256.Sum256(data)
	contentSHA := hex.EncodeToString(sum[:])
	cacheKey := loopguard.ReadCacheKey{
		CanonicalPath:      resolved.AbsPath,
		NormalizedSelector: sel.NormalizedSelector(),
		MtimeUnixNano:      info.ModTime().UnixNano(),
		SizeBytes:          info.Size(),
		ContentSHA256:      contentSHA,
	}

	if guard != nil && !req.Force {
		if cachedTag, hit := guard.CheckReadCache(cacheKey); hit {
			guard.RecordFileRead(resolved.RelPath)
			notice := loopguard.DuplicateReadNotice(resolved.RelPath, cachedTag)
			if recoveredFrom != "" {
				notice = fmt.Sprintf("[Recovered unique suffix match: %s]\n%s", resolved.RelPath, notice)
			}
			return ReadResult{
				Output:        notice,
				RelPath:       resolved.RelPath,
				CanonicalPath: resolved.AbsPath,
				Tag:           cachedTag,
				FromCache:     true,
				RecoveredFrom: recoveredFrom,
			}, nil
		}
	}

	tag, canSnapshot := hashline.FileHashWithCutoff(data)
	text := string(data)
	lines := splitNormalizedLines(text)
	totalLines := len(lines)

	header := formatFileHeader(resolved.RelPath, tag)
	prefix := header
	if recoveredFrom != "" {
		prefix = fmt.Sprintf("[Recovered unique suffix match: %s]\n%s", resolved.RelPath, header)
	}

	body, seenLines, folded, truncated := renderFileBody(resolved.AbsPath, lines, len(data), sel, maxBytes, len(prefix))

	var out strings.Builder
	out.WriteString(prefix)
	if body != "" {
		out.WriteByte('\n')
		out.WriteString(body)
	}

	commitFn := func(allowReadCache bool) {
		if e.edits != nil && canSnapshot {
			e.edits.RecordSnapshotFor(chatID, resolved.AbsPath, text, seenLines)
		}
		if guard != nil {
			if allowReadCache {
				guard.RecordReadCache(cacheKey, tag)
			}
			guard.RecordFileRead(resolved.RelPath)
		}
	}
	if !req.DeferCommit {
		commitFn(true)
	}

	return ReadResult{
		Output:        out.String(),
		RelPath:       resolved.RelPath,
		CanonicalPath: resolved.AbsPath,
		Tag:           tag,
		TotalLines:    totalLines,
		FromCache:     false,
		Folded:        folded,
		RecoveredFrom: recoveredFrom,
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
		return renderRanges(lines, []ResolvedRange{{Start: 1, End: len(lines)}}, sel.Raw, maxBytes, headerBytes)
	}
	return renderFileBody("", lines, 0, sel, maxBytes, headerBytes)
}

func (e *Engine) readLargeUntaggedFile(
	ctx context.Context,
	rootHandle *os.Root,
	resolved workspace.ResolvedPath,
	info fs.FileInfo,
	sel ParsedSelector,
	force bool,
	deferCommit bool,
	maxBytes int,
	recoveredFrom string,
) (ReadResult, error) {
	guard := e.guardForContext(ctx)
	cacheKey := loopguard.ReadCacheKey{
		CanonicalPath:      resolved.AbsPath,
		NormalizedSelector: sel.NormalizedSelector(),
		MtimeUnixNano:      info.ModTime().UnixNano(),
		SizeBytes:          info.Size(),
	}
	if guard != nil && !force {
		if cachedTag, hit := guard.CheckReadCache(cacheKey); hit {
			guard.RecordFileRead(resolved.RelPath)
			notice := loopguard.DuplicateReadNotice(resolved.RelPath, cachedTag)
			if recoveredFrom != "" {
				notice = fmt.Sprintf("[Recovered unique suffix match: %s]\n%s", resolved.RelPath, notice)
			}
			return ReadResult{
				Output:        notice,
				RelPath:       resolved.RelPath,
				CanonicalPath: resolved.AbsPath,
				FromCache:     true,
				RecoveredFrom: recoveredFrom,
			}, nil
		}
	}

	f, err := rootHandle.Open(filepath.FromSlash(resolved.RelPath))
	if err != nil {
		return ReadResult{}, fmt.Errorf("open %q: %w", resolved.RelPath, err)
	}
	defer f.Close()

	probe := make([]byte, binaryProbeBytes)
	n, probeErr := f.Read(probe)
	if probeErr != nil && !errors.Is(probeErr, io.EOF) {
		return ReadResult{}, fmt.Errorf("read %q: %w", resolved.RelPath, probeErr)
	}
	if isBinaryBytes(probe[:n]) {
		return ReadResult{}, fmt.Errorf("%q: %w", resolved.RelPath, ErrBinaryFile)
	}
	var offset int64
	const bom = "\xef\xbb\xbf"
	if bytes.HasPrefix(probe[:n], []byte(bom)) {
		offset = int64(len(bom))
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return ReadResult{}, fmt.Errorf("seek %q: %w", resolved.RelPath, err)
	}

	header := formatFileHeader(resolved.RelPath, "")
	prefix := header
	if recoveredFrom != "" {
		prefix = fmt.Sprintf("[Recovered unique suffix match: %s]\n%s", resolved.RelPath, header)
	}

	var out strings.Builder
	out.WriteString(prefix)
	lineNum := 0
	truncated := maxBytes > 0 && maxBytes <= len(prefix)+1
	if !truncated {
		total := math.MaxInt
		if slices.ContainsFunc(sel.Ranges, func(r LineRange) bool { return r.Tail > 0 }) {
			total, err = countStreamLines(ctx, f, offset, probe)
			if err != nil {
				return ReadResult{}, fmt.Errorf("count lines in %q: %w", resolved.RelPath, err)
			}
		}

		window := streamWindow{out: &out, maxBytes: maxBytes, headerBytes: out.Len()}
		lineNum, truncated, err = window.read(ctx, f, sel, total)
		if err != nil {
			return ReadResult{}, fmt.Errorf("read %q: %w", resolved.RelPath, err)
		}
		if total != math.MaxInt {
			lineNum = total
		}
	}

	if truncated {
		out.WriteString("\n" + readBudgetTruncatedMarker)
	}
	commitFn := func(allowReadCache bool) {
		if guard != nil {
			if allowReadCache {
				guard.RecordReadCache(cacheKey, "")
			}
			guard.RecordFileRead(resolved.RelPath)
		}
	}
	if !deferCommit {
		commitFn(true)
	}

	return ReadResult{
		Output:        out.String(),
		RelPath:       resolved.RelPath,
		CanonicalPath: resolved.AbsPath,
		TotalLines:    lineNum,
		RecoveredFrom: recoveredFrom,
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
		b, s, trunc, reached := renderSingleRangeWithCheck(lines, r.Start, r.End, required, false, maxBytes, headerBytes)
		if !reached && r.Start < required {
			b, s, trunc, _ = renderSingleRangeWithCheck(lines, required, r.End, required, false, maxBytes, headerBytes)
		}
		return b, s, false, trunc
	}
	return renderRanges(lines, ranges, sel.Raw, maxBytes, headerBytes)
}

const readBudgetTruncatedMarker = "[...output truncated by byte budget; use line range selector to inspect further...]"

func renderFoldedRows(rows []foldRenderLine, maxBytes, headerBytes int) (string, []int, bool) {
	hasBudget := maxBytes > 0
	budgetBytes := maxBytes - headerBytes - 1
	var b strings.Builder
	seen := make([]int, 0, len(rows))
	truncated := false

	if hasBudget && budgetBytes <= 0 {
		if len(rows) > 0 {
			return readBudgetTruncatedMarker, seen, true
		}
		return "", seen, false
	}

	for i, row := range rows {
		text := row.text
		lineTrunc := false
		if len(text) > budget.DefaultMaxLineBytes {
			text, lineTrunc = budget.TruncateLine(text, budget.DefaultMaxLineBytes)
		}
		addLen := len(text)
		if i > 0 {
			addLen++
		}
		if hasBudget && b.Len()+addLen > budgetBytes {
			if b.Len() == 0 {
				cut := floorUTF8Bytes(text, budgetBytes)
				b.WriteString(text[:cut])
			}
			truncated = true
			break
		}
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(text)
		if !lineTrunc && len(row.seenLines) > 0 {
			seen = append(seen, row.seenLines...)
		}
	}
	if truncated {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(readBudgetTruncatedMarker)
	}
	return b.String(), seen, truncated
}

func renderSingleRangeWithCheck(
	lines []string,
	start, end, requiredLine int,
	rawMode bool,
	maxBytes, headerBytes int,
) (body string, seen []int, truncated bool, reachedRequired bool) {
	hasBudget := maxBytes > 0
	budgetBytes := maxBytes - headerBytes - 1
	var b strings.Builder
	seen = make([]int, 0, end-start+1)

	if hasBudget && budgetBytes <= 0 {
		if start <= end {
			return readBudgetTruncatedMarker, seen, true, false
		}
		return "", seen, false, false
	}

	for ln := start; ln <= end; ln++ {
		lineText, lineTrunc := budget.TruncateLine(lines[ln-1], budget.DefaultMaxLineBytes)
		row := fmt.Sprintf("%d:%s", ln, lineText)
		addLen := len(row)
		if b.Len() > 0 {
			addLen++
		}
		if hasBudget && b.Len()+addLen > budgetBytes {
			if b.Len() == 0 {
				// Always emit at least the first line when retrying without leading context.
				if ln == requiredLine {
					cut := floorUTF8Bytes(row, budgetBytes)
					b.WriteString(row[:cut])
					reachedRequired = true
				}
			}
			truncated = true
			break
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(row)
		if ln >= requiredLine {
			reachedRequired = true
		}
		if !lineTrunc {
			seen = append(seen, ln)
		}
	}

	if truncated {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(readBudgetTruncatedMarker)
	}
	return b.String(), seen, truncated, reachedRequired
}

func renderRanges(
	lines []string,
	ranges []ResolvedRange,
	rawMode bool,
	maxBytes, headerBytes int,
) (body string, seen []int, folded bool, truncated bool) {
	hasBudget := maxBytes > 0
	budgetBytes := maxBytes - headerBytes - 1
	var b strings.Builder
	seen = make([]int, 0)

	if hasBudget && budgetBytes <= 0 {
		if len(ranges) > 0 {
			return readBudgetTruncatedMarker, seen, false, true
		}
		return "", seen, false, false
	}

	for rIdx, r := range ranges {
		if rIdx > 0 {
			sep := "..."
			addLen := len(sep) + 1
			if hasBudget && b.Len()+addLen > budgetBytes {
				truncated = true
				break
			}
			b.WriteByte('\n')
			b.WriteString(sep)
		}

		for ln := r.Start; ln <= r.End; ln++ {
			lineText, lineTrunc := budget.TruncateLine(lines[ln-1], budget.DefaultMaxLineBytes)
			row := fmt.Sprintf("%d:%s", ln, lineText)
			addLen := len(row)
			if b.Len() > 0 {
				addLen++
			}
			if hasBudget && b.Len()+addLen > budgetBytes {
				if b.Len() == 0 {
					cut := floorUTF8Bytes(row, budgetBytes)
					b.WriteString(row[:cut])
				}
				truncated = true
				break
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(row)
			if !lineTrunc {
				seen = append(seen, ln)
			}
		}
		if truncated {
			break
		}
	}

	if truncated {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(readBudgetTruncatedMarker)
	}
	return b.String(), seen, false, truncated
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

	matcher := newGitignoreMatcher(root, explicitDefaultsInPattern(want))
	var matches []string
	timedOut := false

	var walkDir func(dirAbs, dirRel string) error
	walkDir = func(dirAbs, dirRel string) error {
		if err := walkCtx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
				timedOut = true
				return nil
			}
			return err
		}

		entries, err := os.ReadDir(dirAbs)
		if err != nil {
			return nil
		}
		for _, entry := range entries {
			if err := walkCtx.Err(); err != nil {
				if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
					timedOut = true
					return nil
				}
				return err
			}
			name := entry.Name()
			if isSpecialFile(entry.Type()) {
				continue
			}
			var rel string
			if dirRel == "" {
				rel = name
			} else {
				rel = dirRel + "/" + name
			}
			isDir := entry.IsDir()
			if matcher.IsIgnored(rel, isDir) {
				continue
			}
			if isDir {
				if err := walkDir(filepath.Join(dirAbs, name), rel); err != nil {
					return err
				}
				continue
			}
			if rel == want || strings.HasSuffix(rel, "/"+want) {
				matches = append(matches, rel)
				if len(matches) > 6 {
					// Already ambiguous (>1); keep a small sample for the error message.
					return nil
				}
			}
		}
		return nil
	}

	if err := walkDir(root, ""); err != nil {
		return "", err
	}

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
