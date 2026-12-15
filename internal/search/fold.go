package search

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// FoldMaxFileBytes is the maximum file size eligible for bare-read folding (2 MiB).
	FoldMaxFileBytes = 2 << 20
	// FoldMinTotalLines is the minimum line count to trigger bare-read folding.
	FoldMinTotalLines = 100
	// FoldMaxTotalLines is the maximum line count eligible for bare-read folding.
	FoldMaxTotalLines = 20_000
	// FoldMinBodyLines is the minimum interior lines required to fold a function/block body.
	FoldMinBodyLines = 4
	// FoldMinCommentLines is the minimum contiguous lines required to fold a comment block.
	FoldMinCommentLines = 6
	// FoldUnfoldUntil is the minimum rendered line threshold below which folded spans progressively unfold.
	FoldUnfoldUntil = 50
	// FoldUnfoldLimit is the maximum rendered line budget during progressive unfolding.
	FoldUnfoldLimit = 100
)

type foldSpan struct {
	startLine int  // 1-based inclusive start line (opener / header)
	endLine   int  // 1-based inclusive end line (closer / last elided line)
	bracePair bool // true => merge startLine and endLine as "start-end:head … tail"
}

func (f foldSpan) savedLines() int {
	if f.bracePair {
		// Collapsing [startLine..endLine] (length endLine-startLine+1) into 1 merged line
		// saves (endLine - startLine) lines.
		return f.endLine - f.startLine
	}
	// Non-brace fold keeps startLine and emits 1 ellipsis line for [startLine+1..endLine],
	// saving (endLine - startLine - 1) lines.
	return f.endLine - f.startLine - 1
}

func isProseExt(filename string) bool {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".md", ".mdx", ".txt":
		return true
	default:
		return false
	}
}

func isFoldEligible(filename string, byteSize, lineCount int) bool {
	if byteSize > FoldMaxFileBytes {
		return false
	}
	if lineCount < FoldMinTotalLines || lineCount > FoldMaxTotalLines {
		return false
	}
	return !isProseExt(filename)
}

type foldRenderLine struct {
	text      string
	seenLines []int // exact 1-based source line numbers completely represented on this row
}

// buildFoldedView produces a folded representation of a source file when
// bare-read folding applies. Returns (rows, true) when at least one span was
// folded, or (nil, false) if no folding applied.
func buildFoldedView(filename string, lines []string, byteSize int) ([]foldRenderLine, bool) {
	total := len(lines)
	if !isFoldEligible(filename, byteSize, total) {
		return nil, false
	}

	ext := strings.ToLower(filepath.Ext(filename))
	var spans []foldSpan
	switch ext {
	case ".go":
		spans = collectGoFoldSpans(filename, lines)
	case ".py", ".pyi":
		spans = collectPythonFoldSpans(lines)
	default:
		spans = collectBraceFoldSpans(lines)
	}

	spans, rendered := normalizeFoldSpans(spans, total)
	spans, rendered = unfoldFoldSpans(spans, rendered)
	if len(spans) == 0 {
		return nil, false
	}
	return foldedViewRows(lines, spans, total, rendered), true
}

func unfoldFoldSpans(spans []foldSpan, rendered int) ([]foldSpan, int) {
	if rendered >= FoldUnfoldUntil {
		return spans, rendered
	}
	kept := spans[:0]
	for i, sp := range spans {
		if rendered >= FoldUnfoldUntil {
			kept = append(kept, spans[i:]...)
			break
		}
		if next := rendered + sp.savedLines(); next <= FoldUnfoldLimit {
			rendered = next
			continue
		}
		kept = append(kept, sp)
	}
	return kept, rendered
}

func foldedViewRows(lines []string, spans []foldSpan, total, rendered int) []foldRenderLine {
	out := make([]foldRenderLine, 0, rendered)
	for ln := 1; ln <= total; {
		if len(spans) > 0 && ln == spans[0].startLine {
			sp := spans[0]
			spans = spans[1:]
			ln = sp.endLine + 1
			out = append(out, foldedSpanRows(lines, sp)...)
			continue
		}

		out = append(out, foldRenderLine{
			text:      fmt.Sprintf("%d:%s", ln, lines[ln-1]),
			seenLines: []int{ln},
		})
		ln++
	}
	return out
}

func foldedSpanRows(lines []string, sp foldSpan) []foldRenderLine {
	if sp.bracePair {
		head := strings.TrimRight(lines[sp.startLine-1], " \t")
		tail := strings.TrimSpace(lines[sp.endLine-1])
		row := fmt.Sprintf("%d-%d:%s \u2026 %s", sp.startLine, sp.endLine, head, tail)
		return []foldRenderLine{
			{
				text:      row,
				seenLines: []int{sp.startLine, sp.endLine},
			},
		}
	}
	return []foldRenderLine{
		{
			text:      fmt.Sprintf("%d:%s", sp.startLine, lines[sp.startLine-1]),
			seenLines: []int{sp.startLine},
		},
		{text: "\u2026"},
	}
}

func collectGoFoldSpans(filename string, lines []string) []foldSpan {
	src := strings.Join(lines, "\n")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		// Fall back to brace folding if Go file temporarily fails to parse.
		return collectBraceFoldSpans(lines)
	}

	var spans []foldSpan

	// Fold FuncDecl and FuncLit bodies.
	ast.Inspect(file, func(n ast.Node) bool {
		var body *ast.BlockStmt
		switch fn := n.(type) {
		case *ast.FuncDecl:
			body = fn.Body
		case *ast.FuncLit:
			body = fn.Body
		default:
			return true
		}
		if body == nil {
			return true
		}
		startLine := fset.Position(body.Lbrace).Line
		endLine := fset.Position(body.Rbrace).Line
		if endLine-startLine-1 >= FoldMinBodyLines && isBracePairLines(lines, startLine, endLine) {
			spans = append(spans, foldSpan{
				startLine: startLine,
				endLine:   endLine,
				bracePair: true,
			})
			// Outer function body covers nested function literals.
			return false
		}
		return true
	})

	// Fold long contiguous comment groups.
	for _, cg := range file.Comments {
		startLine := fset.Position(cg.Pos()).Line
		endLine := fset.Position(cg.End()).Line
		if endLine-startLine+1 >= FoldMinCommentLines {
			spans = append(spans, foldSpan{
				startLine: startLine,
				endLine:   endLine,
				bracePair: false,
			})
		}
	}

	return spans
}

func appendCommentFold(spans []foldSpan, start, end int) []foldSpan {
	if end-start < FoldMinCommentLines {
		return spans
	}
	return append(spans, foldSpan{startLine: start + 1, endLine: end})
}

func collectPythonFoldSpans(lines []string) []foldSpan {
	total := len(lines)
	var spans []foldSpan
	for i := 0; i < total; i++ {
		trimmed := strings.TrimLeft(lines[i], " \t")
		if strings.HasPrefix(trimmed, "#") {
			start := i
			i = pythonCommentRunEnd(lines, i)
			spans = appendCommentFold(spans, start, i+1)
			continue
		}
		if !strings.HasPrefix(trimmed, "def ") && !strings.HasPrefix(trimmed, "async def ") {
			continue
		}
		headerIndent := leadingIndentWidth(lines[i])

		// Advance past multi-line signature until ':' ending line.
		sigEnd := pythonSignatureEnd(lines, i)
		if sigEnd >= total {
			continue
		}

		// Find end of indented block.
		lastBody := pythonBodyEnd(lines, sigEnd, headerIndent)

		interior := lastBody - sigEnd
		if interior >= FoldMinBodyLines {
			spans = append(spans, foldSpan{
				startLine: sigEnd + 1,
				endLine:   lastBody + 1,
				bracePair: false,
			})
		}
	}

	return spans
}

func pythonCommentRunEnd(lines []string, i int) int {
	for i+1 < len(lines) && strings.HasPrefix(strings.TrimLeft(lines[i+1], " \t"), "#") {
		i++
	}
	return i
}

func pythonSignatureEnd(lines []string, i int) int {
	for i < len(lines) && !strings.HasSuffix(strings.TrimSpace(stripPythonComment(lines[i])), ":") {
		i++
	}
	return i
}

func pythonBodyEnd(lines []string, sigEnd, headerIndent int) int {
	lastBody := sigEnd
	for j := sigEnd + 1; j < len(lines); j++ {
		if strings.TrimSpace(lines[j]) == "" {
			continue
		}
		if leadingIndentWidth(lines[j]) <= headerIndent {
			break
		}
		lastBody = j
	}
	return lastBody
}

type braceEntry struct {
	line     int
	depth    int
	isFunc   bool
	isStruct bool
}

// Lexical brace scanner skipping strings and comments.
type braceScanner struct {
	spans   []foldSpan
	stack   []braceEntry
	inBlock bool
	quote   byte
	escaped bool
}

func collectBraceFoldSpans(lines []string) []foldSpan {
	scanner := &braceScanner{spans: braceCommentSpans(lines)}
	for i, raw := range lines {
		scanner.scanLine(raw, i+1, lines)
	}
	return scanner.spans
}

func braceCommentSpans(lines []string) []foldSpan {
	var spans []foldSpan
	for i := 0; i < len(lines); {
		end, complete := braceCommentEnd(lines, i)
		if complete {
			spans = appendCommentFold(spans, i, end)
		}
		i = end
	}
	return spans
}

func braceCommentEnd(lines []string, i int) (int, bool) {
	trimmed := strings.TrimSpace(lines[i])
	if strings.HasPrefix(trimmed, "//") {
		last := i
		for last+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[last+1]), "//") {
			last++
		}
		return last + 1, true
	}
	if strings.HasPrefix(trimmed, "/*") && !strings.Contains(trimmed[2:], "*/") {
		j := i + 1
		for j < len(lines) && !strings.Contains(lines[j], "*/") {
			j++
		}
		if j == len(lines) {
			return j, false
		}
		return j + 1, true
	}
	return i + 1, false
}

func (s *braceScanner) scanLine(raw string, lineNum int, lines []string) {
	s.escaped = false
	for j := 0; j < len(raw); j++ {
		extra, stop := s.scanChar(raw, j, lineNum, lines)
		if stop {
			break
		}
		j += extra
	}
	if s.quote != '`' {
		s.quote = 0
	}
}

func (s *braceScanner) scanChar(raw string, j, lineNum int, lines []string) (int, bool) {
	ch := raw[j]
	if s.inBlock {
		if ch == '*' && j+1 < len(raw) && raw[j+1] == '/' {
			s.inBlock = false
			return 1, false
		}
		return 0, false
	}
	if s.quote != 0 {
		s.scanQuoted(ch)
		return 0, false
	}
	if ch == '/' {
		return s.scanSlash(raw, j)
	}
	if ch == '"' || ch == '\'' || ch == '`' {
		s.quote = ch
		return 0, false
	}
	if ch == '{' {
		s.pushBrace(raw, lineNum)
	} else if ch == '}' {
		s.popBrace(lines, lineNum)
	}
	return 0, false
}

func (s *braceScanner) scanSlash(raw string, j int) (int, bool) {
	if j+1 >= len(raw) {
		return 0, false
	}
	if raw[j+1] == '/' {
		return 0, true
	}
	if raw[j+1] == '*' {
		s.inBlock = true
		return 1, false
	}
	return 0, false
}

func (s *braceScanner) scanQuoted(ch byte) {
	if s.escaped {
		s.escaped = false
		return
	}
	if ch == '\\' && s.quote != '`' {
		s.escaped = true
		return
	}
	if ch == s.quote {
		s.quote = 0
	}
}

func (s *braceScanner) pushBrace(raw string, lineNum int) {
	isClassOrContainer := looksLikeContainerHeader(raw)
	isFuncLike := !isClassOrContainer && looksLikeFunctionHeader(raw)
	s.stack = append(s.stack, braceEntry{
		line:     lineNum,
		depth:    len(s.stack),
		isFunc:   isFuncLike,
		isStruct: isClassOrContainer,
	})
}

func (s *braceScanner) popBrace(lines []string, lineNum int) {
	if len(s.stack) == 0 {
		return
	}
	top := s.stack[len(s.stack)-1]
	s.stack = s.stack[:len(s.stack)-1]
	if !top.isFunc && (top.depth != 0 || top.isStruct) {
		return
	}
	if lineNum-top.line-1 >= FoldMinBodyLines && isBracePairLines(lines, top.line, lineNum) {
		s.spans = append(s.spans, foldSpan{
			startLine: top.line,
			endLine:   lineNum,
			bracePair: true,
		})
	}
}

func looksLikeContainerHeader(line string) bool {
	trimmed := strings.TrimSpace(line)
	for _, kw := range []string{"class ", "interface ", "namespace ", "module ", "impl ", "trait ", "struct ", "enum "} {
		if strings.Contains(trimmed, kw) && !strings.Contains(trimmed, "(") {
			return true
		}
	}
	return false
}

func looksLikeFunctionHeader(line string) bool {
	trimmed := strings.TrimSpace(line)
	if strings.Contains(trimmed, "=>") {
		return true
	}
	if strings.Contains(trimmed, "function ") || strings.Contains(trimmed, "fn ") || strings.Contains(trimmed, "func ") {
		return true
	}
	// Method or C-style function declaration ending in ") {"
	if strings.Contains(trimmed, "(") && strings.Contains(trimmed, ")") {
		for _, ctrl := range []string{"if ", "if(", "for ", "for(", "while ", "while(", "switch ", "switch(", "catch ", "catch("} {
			if strings.HasPrefix(trimmed, ctrl) {
				return false
			}
		}
		return true
	}
	return false
}

func isBracePairLines(lines []string, startLine, endLine int) bool {
	if startLine < 1 || endLine > len(lines) || endLine <= startLine {
		return false
	}
	head := strings.TrimSpace(lines[startLine-1])
	tail := strings.TrimSpace(lines[endLine-1])
	if head == "" || tail == "" {
		return false
	}
	open := head[len(head)-1]
	var wantClose byte
	switch open {
	case '{':
		wantClose = '}'
	case '(':
		wantClose = ')'
	case '[':
		wantClose = ']'
	default:
		return false
	}
	if tail[0] != wantClose {
		return false
	}
	// Allow optional trailing punctuation such as ";", ",", ")", "]", "}".
	for i := 1; i < len(tail); i++ {
		switch tail[i] {
		case ';', ',', ')', ']', '}', ' ', '\t':
		default:
			return false
		}
	}
	return true
}

func normalizeFoldSpans(spans []foldSpan, total int) ([]foldSpan, int) {
	valid := spans[:0]
	for _, sp := range spans {
		if sp.startLine < 1 || sp.endLine > total || sp.endLine <= sp.startLine {
			continue
		}
		if sp.savedLines() <= 0 {
			continue
		}
		valid = append(valid, sp)
	}

	sort.Slice(valid, func(i, j int) bool {
		if valid[i].startLine != valid[j].startLine {
			return valid[i].startLine < valid[j].startLine
		}
		return valid[i].endLine > valid[j].endLine
	})

	out := valid[:0]
	rendered := total
	for _, sp := range valid {
		if len(out) > 0 && sp.startLine <= out[len(out)-1].endLine {
			continue
		}
		out = append(out, sp)
		rendered -= sp.savedLines()
	}
	return out, rendered
}

func leadingIndentWidth(line string) int {
	w := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ':
			w++
		case '\t':
			w += 4
		default:
			return w
		}
	}
	return w
}

func stripPythonComment(line string) string {
	var quote byte
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		if ch == '#' {
			return line[:i]
		}
	}
	return line
}
