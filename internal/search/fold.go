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
	unfolded  bool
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

	spans = normalizeFoldSpans(spans, total)
	if len(spans) == 0 {
		return nil, false
	}

	// Compute rendered line count when all spans are folded.
	rendered := total
	for _, sp := range spans {
		rendered -= sp.savedLines()
	}

	// Progressively unfold from top down if rendered lines < FoldUnfoldUntil,
	// without exceeding FoldUnfoldLimit.
	if rendered < FoldUnfoldUntil {
		for i := range spans {
			if rendered >= FoldUnfoldUntil {
				break
			}
			gain := spans[i].savedLines()
			if rendered+gain <= FoldUnfoldLimit {
				spans[i].unfolded = true
				rendered += gain
			}
		}
	}

	active := make([]foldSpan, 0, len(spans))
	for _, sp := range spans {
		if !sp.unfolded {
			active = append(active, sp)
		}
	}
	if len(active) == 0 {
		return nil, false
	}

	out := make([]foldRenderLine, 0, rendered)
	spanIdx := 0
	for ln := 1; ln <= total; {
		if spanIdx < len(active) && ln == active[spanIdx].startLine {
			sp := active[spanIdx]
			spanIdx++
			if sp.bracePair {
				head := strings.TrimRight(lines[sp.startLine-1], " \t")
				tail := strings.TrimSpace(lines[sp.endLine-1])
				row := fmt.Sprintf("%d-%d:%s \u2026 %s", sp.startLine, sp.endLine, head, tail)
				out = append(out, foldRenderLine{
					text:      row,
					seenLines: []int{sp.startLine, sp.endLine},
				})
				ln = sp.endLine + 1
				continue
			}

			// Non-brace fold: emit startLine then ellipsis for [startLine+1..endLine].
			out = append(out, foldRenderLine{
				text:      fmt.Sprintf("%d:%s", sp.startLine, lines[sp.startLine-1]),
				seenLines: []int{sp.startLine},
			})
			out = append(out, foldRenderLine{
				text:      "\u2026",
				seenLines: nil,
			})
			ln = sp.endLine + 1
			continue
		}

		out = append(out, foldRenderLine{
			text:      fmt.Sprintf("%d:%s", ln, lines[ln-1]),
			seenLines: []int{ln},
		})
		ln++
	}

	return out, true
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

func collectPythonFoldSpans(lines []string) []foldSpan {
	total := len(lines)
	var spans []foldSpan

	// Collect long # comment runs.
	for i := 0; i < total; {
		if strings.HasPrefix(strings.TrimLeft(lines[i], " \t"), "#") {
			j := i + 1
			for j < total && strings.HasPrefix(strings.TrimLeft(lines[j], " \t"), "#") {
				j++
			}
			if j-i >= FoldMinCommentLines {
				spans = append(spans, foldSpan{
					startLine: i + 1,
					endLine:   j,
					bracePair: false,
				})
			}
			i = j
			continue
		}
		i++
	}

	// Collect def / async def blocks by indentation.
	for i := 0; i < total; i++ {
		trimmed := strings.TrimLeft(lines[i], " \t")
		if !strings.HasPrefix(trimmed, "def ") && !strings.HasPrefix(trimmed, "async def ") {
			continue
		}
		headerIndent := leadingIndentWidth(lines[i])

		// Advance past multi-line signature until ':' ending line.
		sigEnd := i
		for sigEnd < total && !strings.HasSuffix(strings.TrimSpace(stripPythonComment(lines[sigEnd])), ":") {
			sigEnd++
		}
		if sigEnd >= total {
			continue
		}

		// Find end of indented block.
		lastBody := sigEnd
		for j := sigEnd + 1; j < total; j++ {
			t := strings.TrimSpace(lines[j])
			if t == "" {
				continue
			}
			if leadingIndentWidth(lines[j]) <= headerIndent {
				break
			}
			lastBody = j
		}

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

func collectBraceFoldSpans(lines []string) []foldSpan {
	total := len(lines)
	var spans []foldSpan

	// Collect long // comment runs and /* ... */ block comments.
	inBlockComment := false
	blockCommentStart := 0
	for i := 0; i < total; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if inBlockComment {
			if strings.Contains(trimmed, "*/") {
				endLine := i + 1
				if endLine-blockCommentStart+1 >= FoldMinCommentLines {
					spans = append(spans, foldSpan{
						startLine: blockCommentStart,
						endLine:   endLine,
						bracePair: false,
					})
				}
				inBlockComment = false
			}
			continue
		}
		if strings.HasPrefix(trimmed, "/*") && !strings.Contains(trimmed[2:], "*/") {
			inBlockComment = true
			blockCommentStart = i + 1
			continue
		}
		if strings.HasPrefix(trimmed, "//") {
			j := i + 1
			for j < total && strings.HasPrefix(strings.TrimSpace(lines[j]), "//") {
				j++
			}
			if j-i >= FoldMinCommentLines {
				spans = append(spans, foldSpan{
					startLine: i + 1,
					endLine:   j,
					bracePair: false,
				})
			}
			i = j - 1
		}
	}

	// Lexical brace scanner skipping strings and comments.
	type braceEntry struct {
		line     int
		depth    int
		isFunc   bool
		isStruct bool
	}
	var stack []braceEntry
	inBlock := false
	var stringQuote byte

	for i, raw := range lines {
		lineNum := i + 1
		escaped := false
		for j := 0; j < len(raw); j++ {
			ch := raw[j]
			if inBlock {
				if ch == '*' && j+1 < len(raw) && raw[j+1] == '/' {
					inBlock = false
					j++
				}
				continue
			}
			if stringQuote != 0 {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' && stringQuote != '`' {
					escaped = true
					continue
				}
				if ch == stringQuote {
					stringQuote = 0
				}
				continue
			}

			if ch == '/' && j+1 < len(raw) {
				if raw[j+1] == '/' {
					break
				}
				if raw[j+1] == '*' {
					inBlock = true
					j++
					continue
				}
			}
			if ch == '"' || ch == '\'' || ch == '`' {
				stringQuote = ch
				continue
			}
			if ch == '{' {
				isClassOrContainer := looksLikeContainerHeader(raw)
				isFuncLike := !isClassOrContainer && looksLikeFunctionHeader(raw)
				stack = append(stack, braceEntry{
					line:     lineNum,
					depth:    len(stack),
					isFunc:   isFuncLike,
					isStruct: isClassOrContainer,
				})
			} else if ch == '}' && len(stack) > 0 {
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if top.isFunc || (top.depth == 0 && !top.isStruct) {
					if lineNum-top.line-1 >= FoldMinBodyLines && isBracePairLines(lines, top.line, lineNum) {
						spans = append(spans, foldSpan{
							startLine: top.line,
							endLine:   lineNum,
							bracePair: true,
						})
					}
				}
			}
		}
		if stringQuote != '`' {
			stringQuote = 0
		}
	}

	return spans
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

func normalizeFoldSpans(spans []foldSpan, total int) []foldSpan {
	valid := make([]foldSpan, 0, len(spans))
	for _, sp := range spans {
		if sp.startLine < 1 || sp.endLine > total || sp.endLine <= sp.startLine {
			continue
		}
		if sp.savedLines() <= 0 {
			continue
		}
		valid = append(valid, sp)
	}
	if len(valid) == 0 {
		return nil
	}

	sort.Slice(valid, func(i, j int) bool {
		if valid[i].startLine != valid[j].startLine {
			return valid[i].startLine < valid[j].startLine
		}
		return valid[i].endLine > valid[j].endLine
	})

	// Drop overlapping/nested spans; outer spans take precedence.
	out := make([]foldSpan, 0, len(valid))
	for _, sp := range valid {
		if len(out) == 0 {
			out = append(out, sp)
			continue
		}
		last := out[len(out)-1]
		if sp.startLine <= last.endLine {
			continue
		}
		out = append(out, sp)
	}
	return out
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
