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

type grepRendering struct {
	output  string
	meta    GrepResult
	edits   *hashline.EditStore
	records []renderRecord
}

type renderRecord struct {
	file        GrepFileSummary
	headerEnd   int
	rows        []renderRow
	tag         string
	canSnapshot bool
	fullText    string
}

type renderRow struct {
	number  int
	start   int
	end     int
	match   bool
	clipped bool
}

func (fh *grepFileHits) fileSummary() GrepFileSummary {
	return GrepFileSummary{
		DisplayPath: fh.displayPath,
		AbsPath:     fh.absPath,
		IsArtifact:  fh.isArtifact,
	}
}

func grepTree(files []*grepFileHits) *PathTreeNode[*grepFileHits] {
	entries := make([]PathEntry[*grepFileHits], 0, len(files))
	for _, fh := range files {
		entries = append(entries, PathEntry[*grepFileHits]{Path: fh.displayPath, Value: fh})
	}
	return BuildPathTree(entries)
}

func (page grepPage) renderFilesOnly() grepRendering {
	r := grepFileRenderer{records: make([]renderRecord, 0, len(page.files))}
	WalkPathTree(grepTree(page.files), r.appendDir, r.appendFilename)
	out := r.b.String()
	if page.maxBytes > 0 && len(out) > page.maxBytes {
		cut := floorUTF8Bytes(out, page.maxBytes)
		out = out[:cut] + grepByteNotice
		page.meta.Truncated = true
		for len(r.records) > 0 && r.records[len(r.records)-1].headerEnd > cut {
			r.records = r.records[:len(r.records)-1]
		}
	} else if page.omittedFiles > 0 {
		out += fmt.Sprintf("\n[...%d more matching files omitted...]", page.omittedFiles)
	}
	return grepRendering{output: out, meta: page.meta, records: r.records}
}

func lstatEligible(info os.FileInfo, err error) bool {
	return err == nil && !isSpecialFile(info.Mode()) && !info.IsDir()
}

func regularFileEligible(info os.FileInfo, err error) bool {
	return err == nil && !isSpecialFile(info.Mode()) && info.Mode().IsRegular() && info.Size() <= hashline.MaxTaggedFileBytes
}

func readRootFile(root *os.Root, relOS string) ([]byte, bool) {
	f, err := root.Open(relOS)
	if err != nil {
		return nil, false
	}
	defer f.Close()

	finfo, err := f.Stat()
	if !regularFileEligible(finfo, err) {
		return nil, false
	}

	data, err := io.ReadAll(io.LimitReader(f, hashline.MaxTaggedFileBytes+1))
	if err != nil || int64(len(data)) > hashline.MaxTaggedFileBytes {
		return nil, false
	}
	return data, true
}

func (e *Engine) readFileForGrepSeed(fh *grepFileHits) renderRecord {
	rec := renderRecord{file: fh.fileSummary()}
	if fh.isArtifact || fh.absPath == "" || fh.rootAbs == "" {
		return rec
	}
	relOS, err := filepath.Rel(fh.rootAbs, fh.absPath)
	if err != nil {
		return rec
	}
	linfo, err := os.Lstat(fh.absPath)
	if !lstatEligible(linfo, err) {
		return rec
	}
	root, cleanup, err := e.openRootHandle(fh.rootAbs)
	if err != nil {
		return rec
	}
	defer cleanup()

	rlinfo, err := root.Lstat(relOS)
	if !lstatEligible(rlinfo, err) {
		return rec
	}
	sinfo, err := root.Stat(relOS)
	if !regularFileEligible(sinfo, err) {
		return rec
	}

	data, ok := readRootFile(root, relOS)
	if !ok {
		return rec
	}
	rec.tag, rec.canSnapshot = hashline.FileHashWithCutoff(data)
	if rec.canSnapshot && e.edits != nil {
		rec.fullText = string(data)
	}
	return rec
}

type grepFileRenderer struct {
	e         *Engine
	maxBytes  int
	b         strings.Builder
	truncated bool
	records   []renderRecord
}

func (r *grepFileRenderer) appendLine(s string) bool {
	addLen := len(s)
	if r.b.Len() > 0 {
		addLen++
	}
	if r.maxBytes > 0 && r.b.Len()+addLen > r.maxBytes {
		r.truncated = true
		return false
	}
	if r.b.Len() > 0 {
		r.b.WriteByte('\n')
	}
	r.b.WriteString(s)
	return true
}

func (r *grepFileRenderer) appendFileBody(rec *renderRecord, lines []grepLine) {
	prevLine := 0
	for _, gl := range lines {
		if prevLine > 0 && gl.lineNum > prevLine+1 && !r.appendLine("...") {
			return
		}
		text, clipped := truncateMatchCentered(gl.text, gl.matchByteCol, GrepMaxLineBytes)
		if !r.appendLine(fmt.Sprintf("%d:%s", gl.lineNum, text)) {
			return
		}
		rec.rows = append(rec.rows, renderRow{
			number:  gl.lineNum,
			start:   r.b.Len() - len(text),
			end:     r.b.Len(),
			match:   gl.isMatch,
			clipped: clipped,
		})
		prevLine = gl.lineNum
	}
}

func (r *grepFileRenderer) appendDir(headerDepth int, chainName string) {
	r.appendLine(fmt.Sprintf("%s %s/", strings.Repeat("#", headerDepth), chainName))
}

func (r *grepFileRenderer) appendFilename(_ int, file PathTreeFile[*grepFileHits]) {
	r.appendLine(file.Name)
	summary := file.Value.fileSummary()
	summary.MatchCount = 1
	r.records = append(r.records, renderRecord{file: summary, headerEnd: r.b.Len()})
}

func (r *grepFileRenderer) onDir(headerDepth int, chainName string) {
	if r.truncated || (r.b.Len() > 0 && !r.appendLine("")) {
		return
	}
	r.appendDir(headerDepth, chainName)
}

func (r *grepFileRenderer) onFile(enclosingDepth int, file PathTreeFile[*grepFileHits]) {
	if r.truncated || (enclosingDepth == 0 && r.b.Len() > 0 && !r.appendLine("")) {
		return
	}
	rec := r.e.readFileForGrepSeed(file.Value)
	fileHeader := fmt.Sprintf("%s %s", strings.Repeat("#", enclosingDepth+1), file.Name)
	if rec.tag != "" {
		fileHeader += "#" + rec.tag
	}
	if !r.appendLine(fileHeader) {
		return
	}
	rec.headerEnd = r.b.Len()
	r.appendFileBody(&rec, file.Value.lines)
	r.records = append(r.records, rec)
}

const grepByteNotice = "\n[...output truncated by byte budget...]"

func (e *Engine) renderGrep(files []*grepFileHits, maxBytes int, result GrepResult) grepRendering {
	r := grepFileRenderer{
		e:        e,
		maxBytes: maxBytes,
		records:  make([]renderRecord, 0, len(files)),
	}
	WalkPathTree(grepTree(files), r.onDir, r.onFile)
	if r.truncated {
		result.Truncated = true
		r.b.WriteString(grepByteNotice)
	} else if result.Truncated {
		r.b.WriteString("\n[...additional matches omitted; refine pattern or increase max_results...]")
	}
	return grepRendering{output: r.b.String(), meta: result, edits: e.edits, records: r.records}
}

func (e *Engine) formatAndSeedGrepFor(ctx context.Context, files []*grepFileHits, maxBytes int, result GrepResult) GrepResult {
	rendered := e.renderGrep(files, maxBytes, result)
	return rendered.deliver(ctx, len(rendered.output))
}

func (r *grepRendering) deliver(ctx context.Context, cut int) GrepResult {
	result := r.meta
	result.Output = r.output[:cut]
	result.Truncated = result.Truncated || cut < len(r.output)
	result.Files = make([]GrepFileSummary, 0, len(r.records))
	result.MatchCount = 0
	chatID := chatctx.FromContext(ctx)
	for i := range r.records {
		rec := &r.records[i]
		if rec.headerEnd > cut {
			break
		}
		file := r.deliverFile(chatID, rec, cut)
		result.Files = append(result.Files, file)
		result.MatchCount += file.MatchCount
	}
	result.FileCount = len(result.Files)
	return result
}

func (r *grepRendering) deliverFile(chatID string, rec *renderRecord, cut int) GrepFileSummary {
	file := rec.file
	seed := rec.canSnapshot && r.edits != nil
	seen := []int{}
	for _, row := range rec.rows {
		if row.end > cut {
			break
		}
		if row.match {
			file.Matches = append(file.Matches, GrepMatchPreview{Line: row.number, Text: r.output[row.start:row.end]})
			file.MatchCount++
		}
		if seed && !row.clipped {
			seen = append(seen, row.number)
		}
	}
	if seed {
		r.edits.RecordSnapshotFor(chatID, file.AbsPath, rec.fullText, seen)
	}
	return file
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
