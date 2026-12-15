package search

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/hashline"
)

func (e *Engine) formatGrepFilesOnly(files []*grepFileHits, skip, maxResults, maxBytes int, usedRG bool) GrepResult {
	if skip >= len(files) {
		return GrepResult{Output: "", UsedRipgrep: usedRG}
	}
	sliced := files[skip:]
	truncated := false
	if len(sliced) > maxResults {
		sliced = sliced[:maxResults]
		truncated = true
	}

	paths := make([]string, 0, len(sliced))
	summaries := make([]GrepFileSummary, 0, len(sliced))
	for _, fh := range sliced {
		paths = append(paths, fh.displayPath)
		hits := 0
		for _, gl := range fh.lines {
			if gl.isMatch {
				hits++
			}
		}
		if hits == 0 {
			hits = 1
		}
		summaries = append(summaries, GrepFileSummary{
			DisplayPath: fh.displayPath,
			AbsPath:     fh.absPath,
			IsArtifact:  fh.isArtifact,
			MatchCount:  hits,
		})
	}
	out := FormatGroupedPaths(paths)
	if maxBytes > 0 && len(out) > maxBytes {
		cut := floorUTF8Bytes(out, maxBytes)
		out = out[:cut] + "\n[...output truncated by byte budget...]"
		truncated = true
	} else if truncated {
		out += fmt.Sprintf("\n[...%d more matching files omitted...]", len(files)-skip-len(sliced))
	}

	return GrepResult{
		Output:      out,
		MatchCount:  len(sliced),
		FileCount:   len(sliced),
		Files:       summaries,
		Truncated:   truncated,
		UsedRipgrep: usedRG,
	}
}

type renderRecord struct {
	hits        *grepFileHits
	tag         string
	canSnapshot bool
	fullText    string
	fullLines   []int
}

func (e *Engine) readFileForGrepSeed(fh *grepFileHits) renderRecord {
	rec := renderRecord{hits: fh}
	if fh.isArtifact || fh.absPath == "" || fh.rootAbs == "" {
		return rec
	}
	relClean := cleanRelSlash(fh.displayPath)
	if relClean == "" {
		return rec
	}
	// Guard against FIFOs, devices, and sockets before opening.
	linfo, err := os.Lstat(fh.absPath)
	if err != nil || isSpecialFile(linfo.Mode()) || linfo.IsDir() {
		return rec
	}
	root, cleanup, err := e.openRootHandle(fh.rootAbs)
	if err != nil {
		return rec
	}
	defer cleanup()

	relOS := filepath.FromSlash(relClean)
	rlinfo, err := root.Lstat(relOS)
	if err != nil || isSpecialFile(rlinfo.Mode()) || rlinfo.IsDir() {
		return rec
	}
	sinfo, err := root.Stat(relOS)
	if err != nil || isSpecialFile(sinfo.Mode()) || !sinfo.Mode().IsRegular() || sinfo.Size() > hashline.MaxTaggedFileBytes {
		return rec
	}

	f, err := root.Open(relOS)
	if err != nil {
		return rec
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil || isSpecialFile(finfo.Mode()) || !finfo.Mode().IsRegular() || finfo.Size() > hashline.MaxTaggedFileBytes {
		return rec
	}

	data, err := io.ReadAll(io.LimitReader(f, hashline.MaxTaggedFileBytes+1))
	if err != nil || int64(len(data)) > hashline.MaxTaggedFileBytes {
		return rec
	}
	rec.tag, rec.canSnapshot = hashline.FileHashWithCutoff(data)
	if rec.canSnapshot && e.edits != nil {
		rec.fullText = string(data)
	}
	return rec
}

func (e *Engine) formatAndSeedGrepFor(ctx context.Context, files []*grepFileHits, maxBytes int, result GrepResult) GrepResult {
	entries := make([]PathEntry[*grepFileHits], 0, len(files))
	for _, fh := range files {
		entries = append(entries, PathEntry[*grepFileHits]{Path: fh.displayPath, Value: fh})
	}
	tree := BuildPathTree(entries)
	records := make([]renderRecord, 0, len(files))
	var b strings.Builder
	byteTruncated := false
	appendLine := func(s string) bool {
		addLen := len(s)
		if b.Len() > 0 {
			addLen++
		}
		if maxBytes > 0 && b.Len()+addLen > maxBytes {
			byteTruncated = true
			return false
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(s)
		return true
	}

	WalkPathTree(tree,
		func(headerDepth int, chainName string) {
			if byteTruncated {
				return
			}
			if b.Len() > 0 && !appendLine("") {
				return
			}
			appendLine(fmt.Sprintf("%s %s/", strings.Repeat("#", headerDepth), chainName))
		},
		func(enclosingDepth int, file PathTreeFile[*grepFileHits]) {
			if byteTruncated {
				return
			}
			if enclosingDepth == 0 && b.Len() > 0 && !appendLine("") {
				return
			}
			rec := e.readFileForGrepSeed(file.Value)
			fileHeader := fmt.Sprintf("%s %s", strings.Repeat("#", enclosingDepth+1), file.Name)
			if rec.tag != "" {
				fileHeader += "#" + rec.tag
			}
			if !appendLine(fileHeader) {
				return
			}

			prevLine := 0
			for _, gl := range rec.hits.lines {
				if prevLine > 0 && gl.lineNum > prevLine+1 && !appendLine("...") {
					break
				}
				displayText, colTrunc := truncateMatchCentered(gl.text, gl.matchByteCol, GrepMaxLineBytes)
				if !appendLine(fmt.Sprintf("%d:%s", gl.lineNum, displayText)) {
					break
				}
				if !colTrunc && rec.canSnapshot && e.edits != nil {
					rec.fullLines = append(rec.fullLines, gl.lineNum)
				}
				prevLine = gl.lineNum
			}
			records = append(records, rec)
		},
	)

	if byteTruncated {
		result.Truncated = true
		b.WriteString("\n[...output truncated by byte budget...]")
	} else if result.Truncated {
		b.WriteString("\n[...additional matches omitted; refine pattern or increase max_results...]")
	}

	// Seed EditStore strictly AFTER byte truncation so only surviving non-truncated
	// lines are marked seen; header-only files receive sentinel [0] so the tag is
	// registered without marking unseen lines editable.
	chatID := chatctx.FromContext(ctx)
	result.Files = make([]GrepFileSummary, len(records))
	for i := range records {
		rec := &records[i]
		fh := rec.hits
		if e.edits != nil && rec.canSnapshot {
			seen := rec.fullLines
			if len(seen) == 0 {
				seen = []int{0}
			}
			e.edits.RecordSnapshotFor(chatID, fh.absPath, rec.fullText, seen)
			e.edits.RecordSeenLinesFor(chatID, fh.absPath, rec.tag, seen)
		}
		result.Files[i] = fh.matchSummary()
	}

	result.Output = b.String()
	result.FileCount = len(records)
	return result
}

func (fh *grepFileHits) matchSummary() GrepFileSummary {
	summary := GrepFileSummary{
		DisplayPath: fh.displayPath,
		AbsPath:     fh.absPath,
		IsArtifact:  fh.isArtifact,
	}
	for _, gl := range fh.lines {
		if !gl.isMatch {
			continue
		}
		displayText, _ := truncateMatchCentered(gl.text, gl.matchByteCol, GrepMaxLineBytes)
		summary.Matches = append(summary.Matches, GrepMatchPreview{
			Line: gl.lineNum,
			Text: displayText,
		})
	}
	summary.MatchCount = len(summary.Matches)
	if summary.MatchCount == 0 {
		summary.MatchCount = len(fh.lines)
	}
	return summary
}

// truncateMatchCentered truncates a grep line to at most maxBytes strictly on
// UTF-8 rune boundaries, centering the kept window around matchByteIdx and
// appending " [col C]" (1-based rune column) when truncated.
func truncateMatchCentered(line string, matchByteIdx int, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(line) <= maxBytes {
		return line, false
	}
	if matchByteIdx < 0 {
		matchByteIdx = 0
	}
	if matchByteIdx > len(line) {
		matchByteIdx = len(line)
	}
	matchByteIdx = floorUTF8Bytes(line, matchByteIdx)

	runeCol := utf8.RuneCountInString(line[:matchByteIdx]) + 1
	colSuffix := fmt.Sprintf(" [col %d]", runeCol)

	const ellipsis = "..."
	if maxBytes <= len(colSuffix)+2*len(ellipsis) {
		cut := floorUTF8Bytes(line, maxBytes)
		return line[:cut], true
	}

	// Reserve worst-case space for leading "...", trailing "...", and " [col C]".
	avail := max(maxBytes-len(colSuffix)-2*len(ellipsis), 8)

	half := avail / 2
	start := max(matchByteIdx-half, 0)
	end := start + avail
	if end > len(line) {
		end = len(line)
		start = max(end-avail, 0)
	}

	// Snap window boundaries onto valid UTF-8 rune boundaries without exceeding avail.
	if start > 0 {
		start = ceilUTF8Bytes(line, start)
	}
	if end < len(line) {
		end = floorUTF8Bytes(line, end)
	}
	if end < start {
		end = start
	}

	var out strings.Builder
	if start > 0 {
		out.WriteString(ellipsis)
	}
	out.WriteString(line[start:end])
	if end < len(line) {
		out.WriteString(ellipsis)
	}
	out.WriteString(colSuffix)
	return out.String(), true
}
