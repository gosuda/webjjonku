package hashline

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// ConstructFrame represents a single enclosing syntactic construct for
// stale-tag mislanding Guard #3.
type ConstructFrame struct {
	Kind   string
	Opener string
}

// ResolveBlock resolves a syntactic block starting at 1-based startLine in
// filename/lines and returns its inclusive 1-based endLine.
// If the block cannot be resolved unambiguously, it fails closed with an error
// suggesting a concrete PUT N.=M: range.
func ResolveBlock(filename string, lines []string, startLine int) (int, error) {
	if startLine < 1 || startLine > len(lines) {
		return 0, fmt.Errorf("block anchor line %d out of range (file has %d lines); use concrete PUT N.=M: range", startLine, len(lines))
	}

	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".go":
		return resolveGoBlock(filename, lines, startLine)
	case ".md", ".mdx":
		return resolveMarkdownBlock(lines, startLine)
	case ".py", ".pyi", ".yaml", ".yml", ".nim":
		return resolveIndentBlock(lines, startLine, ext)
	default:
		return resolveBraceBlock(lines, startLine, ext == ".rs")
	}
}

func resolveGoBlock(filename string, lines []string, startLine int) (int, error) {
	src := strings.Join(lines, "\n")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return 0, fmt.Errorf("cannot resolve Go block at line %d because file has syntax errors (%v); use concrete PUT N.=M: range", startLine, err)
	}

	bestEnd := 0
	bestSpan := -1
	found := false

	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if _, isFile := n.(*ast.File); isFile {
			return true
		}
		if !isGoBlockNode(n) {
			return true
		}
		sLine := fset.Position(n.Pos()).Line
		eLine := fset.Position(n.End()).Line
		docStart := goNodeDocStartLine(fset, n)
		matchedStart := 0
		if sLine == startLine && eLine >= sLine {
			matchedStart = sLine
		} else if docStart > 0 && docStart == startLine && eLine >= docStart {
			matchedStart = docStart
		}
		if matchedStart > 0 {
			span := eLine - matchedStart
			// Prefer the widest syntactic construct starting on startLine
			// (e.g. FuncDecl over its inner BlockStmt).
			if !found || span > bestSpan {
				found = true
				bestSpan = span
				bestEnd = eLine
			}
		}
		return true
	})

	if !found || bestEnd < startLine || bestEnd > len(lines) {
		return 0, fmt.Errorf("no syntactic Go block starts at line %d; use concrete PUT N.=M: range", startLine)
	}
	return bestEnd, nil
}

func goNodeDocStartLine(fset *token.FileSet, n ast.Node) int {
	switch d := n.(type) {
	case *ast.FuncDecl:
		if d.Doc != nil {
			return fset.Position(d.Doc.Pos()).Line
		}
	case *ast.GenDecl:
		if d.Doc != nil {
			return fset.Position(d.Doc.Pos()).Line
		}
	case *ast.TypeSpec:
		if d.Doc != nil {
			return fset.Position(d.Doc.Pos()).Line
		}
	}
	return 0
}

// SuggestEnclosingBlock returns the narrowest multi-line syntactic block enclosing
// targetLine (for .go files via go/parser) so boundary error messages can suggest PUT K*:.
func SuggestEnclosingBlock(filename string, lines []string, targetLine int) (startLine, endLine int, opener string, ok bool) {
	if targetLine < 1 || targetLine > len(lines) {
		return 0, 0, "", false
	}
	if strings.ToLower(filepath.Ext(filename)) != ".go" {
		return 0, 0, "", false
	}
	src := strings.Join(lines, "\n")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return 0, 0, "", false
	}
	bestSpan := len(lines) + 1
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if _, isFile := n.(*ast.File); isFile {
			return true
		}
		if !isGoBlockNode(n) {
			return true
		}
		// Skip single KeyValueExpr suggestions in favor of its enclosing composite/func/if block.
		if _, isKV := n.(*ast.KeyValueExpr); isKV {
			return true
		}
		sLine := fset.Position(n.Pos()).Line
		eLine := fset.Position(n.End()).Line
		if sLine < 1 || eLine > len(lines) || eLine <= sLine {
			return true
		}
		if targetLine >= sLine && targetLine <= eLine {
			span := eLine - sLine
			if span < bestSpan {
				bestSpan = span
				startLine = sLine
				endLine = eLine
				opener = strings.TrimSpace(lines[sLine-1])
				ok = true
			}
		}
		return true
	})
	return startLine, endLine, opener, ok
}

func isGoBlockNode(n ast.Node) bool {
	switch n.(type) {
	case *ast.FuncDecl, *ast.GenDecl, *ast.TypeSpec, *ast.StructType,
		*ast.InterfaceType, *ast.BlockStmt, *ast.IfStmt, *ast.ForStmt,
		*ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt,
		*ast.SelectStmt, *ast.CaseClause, *ast.CommClause,
		*ast.CompositeLit, *ast.KeyValueExpr, *ast.FuncLit:
		return true
	default:
		return false
	}
}

func resolveMarkdownBlock(lines []string, startLine int) (int, error) {
	level := markdownHeadingLevel(lines[startLine-1])
	if level == 0 {
		return 0, fmt.Errorf("line %d is not a Markdown heading; use concrete PUT N.=M: range", startLine)
	}
	end := len(lines)
	for i := startLine; i < len(lines); i++ {
		nextLevel := markdownHeadingLevel(lines[i])
		if nextLevel > 0 && nextLevel <= level {
			end = i
			for end > startLine && strings.TrimSpace(lines[end-1]) == "" {
				end--
			}
			return end, nil
		}
	}
	return end, nil
}

func markdownHeadingLevel(line string) int {
	trimmed := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(trimmed, "#") {
		return 0
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == '#' {
		n++
	}
	if n < 1 || n > 6 {
		return 0
	}
	if n < len(trimmed) && trimmed[n] != ' ' && trimmed[n] != '\t' {
		return 0
	}
	return n
}

func resolveIndentBlock(lines []string, startLine int, ext string) (int, error) {
	opener := lines[startLine-1]
	trimmed := stripHashComment(opener)
	if trimmed == "" {
		return 0, fmt.Errorf("line %d is blank and cannot start an indented block; use concrete PUT N.=M: range", startLine)
	}

	isYAML := ext == ".yaml" || ext == ".yml"
	if !isYAML && !strings.HasSuffix(trimmed, ":") {
		return 0, fmt.Errorf("line %d does not open an indented block (expected trailing ':'); use concrete PUT N.=M: range", startLine)
	}
	if isYAML && !strings.HasSuffix(trimmed, ":") && !strings.HasPrefix(trimmed, "-") {
		return 0, fmt.Errorf("line %d does not open a YAML block; use concrete PUT N.=M: range", startLine)
	}

	baseIndent := leadingIndentWidth(opener)
	lastBodyLine := startLine
	foundChild := false

	for i := startLine; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		ind := leadingIndentWidth(lines[i])
		if ind <= baseIndent {
			break
		}
		foundChild = true
		lastBodyLine = i + 1
	}

	if !foundChild {
		return 0, fmt.Errorf("no indented block body found after line %d; use concrete PUT N.=M: range", startLine)
	}
	return lastBodyLine, nil
}

func resolveBraceBlock(lines []string, startLine int, rustMode bool) (int, error) {
	depth := 0
	opened := false
	inBlockComment := false

	for i := startLine - 1; i < len(lines); i++ {
		line := lines[i]
		if !opened && i == startLine {
			// Allow Allman-style brace on the immediately following line only.
			if strings.TrimSpace(line) != "{" && !strings.HasPrefix(strings.TrimSpace(line), "{") {
				return 0, fmt.Errorf("no brace block opens at line %d; use concrete PUT N.=M: range", startLine)
			}
		} else if !opened && i > startLine {
			return 0, fmt.Errorf("no brace block opens at line %d; use concrete PUT N.=M: range", startLine)
		}

		var d int
		var sawOpen bool
		d, sawOpen, inBlockComment = scanLineBraces(line, inBlockComment, rustMode)
		if sawOpen {
			opened = true
		}
		depth += d
		if opened && depth == 0 {
			return i + 1, nil
		}
		if depth < 0 {
			return 0, fmt.Errorf("unbalanced braces starting at line %d; use concrete PUT N.=M: range", startLine)
		}
	}

	return 0, fmt.Errorf("unclosed brace block starting at line %d; use concrete PUT N.=M: range", startLine)
}

func scanLineBraces(line string, inBlockComment bool, rustMode bool) (delta int, sawOpen bool, stillInBlock bool) {
	inSingle := false
	inDouble := false
	inBacktick := false
	escaped := false

	for i := 0; i < len(line); i++ {
		c := line[i]
		if inBlockComment {
			if c == '*' && i+1 < len(line) && line[i+1] == '/' {
				inBlockComment = false
				i++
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
		if inBacktick {
			if c == '`' {
				inBacktick = false
			}
			continue
		}

		if c == '/' && i+1 < len(line) {
			if line[i+1] == '/' {
				break
			}
			if line[i+1] == '*' {
				inBlockComment = true
				i++
				continue
			}
		}
		switch c {
		case '\'':
			if rustMode {
				if end, ok := rustCharLiteralEnd(line, i); ok {
					i = end
				}
				continue
			}
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			inBacktick = true
		case '{':
			delta++
			sawOpen = true
		case '}':
			delta--
		}
	}
	return delta, sawOpen, inBlockComment
}

// EnclosingConstructs returns the outermost-to-innermost chain of enclosing
// syntactic constructs containing 1-based lineNum in filename/lines.
func EnclosingConstructs(filename string, lines []string, lineNum int) []ConstructFrame {
	if lineNum < 1 || lineNum > len(lines) {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".go":
		if frames, ok := enclosingGoConstructs(filename, lines, lineNum); ok {
			return frames
		}
		return enclosingBraceConstructs(lines, lineNum, false)
	case ".md", ".mdx":
		return enclosingMarkdownConstructs(lines, lineNum)
	case ".py", ".pyi", ".yaml", ".yml", ".nim":
		return enclosingIndentConstructs(lines, lineNum)
	default:
		return enclosingBraceConstructs(lines, lineNum, ext == ".rs")
	}
}

func enclosingGoConstructs(filename string, lines []string, lineNum int) ([]ConstructFrame, bool) {
	src := strings.Join(lines, "\n")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, false
	}

	var frames []ConstructFrame
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if _, isFile := n.(*ast.File); isFile {
			return true
		}
		sLine := fset.Position(n.Pos()).Line
		eLine := fset.Position(n.End()).Line
		if lineNum < sLine || lineNum > eLine {
			return false
		}
		kind := goConstructKind(n)
		if kind != "" && sLine >= 1 && sLine <= len(lines) {
			opener := strings.TrimSpace(lines[sLine-1])
			// Avoid duplicating a frame when e.g. BlockStmt shares the exact same opener line as its parent.
			if len(frames) == 0 || frames[len(frames)-1].Opener != opener || frames[len(frames)-1].Kind != kind {
				frames = append(frames, ConstructFrame{Kind: kind, Opener: opener})
			}
		}
		return true
	})
	return frames, true
}

func goConstructKind(n ast.Node) string {
	switch n.(type) {
	case *ast.FuncDecl:
		return "func"
	case *ast.GenDecl:
		return "decl"
	case *ast.TypeSpec:
		return "type"
	case *ast.IfStmt:
		return "if"
	case *ast.ForStmt:
		return "for"
	case *ast.RangeStmt:
		return "range"
	case *ast.SwitchStmt:
		return "switch"
	case *ast.TypeSwitchStmt:
		return "typeswitch"
	case *ast.SelectStmt:
		return "select"
	case *ast.CaseClause:
		return "case"
	case *ast.CommClause:
		return "comm"
	case *ast.FuncLit:
		return "funclit"
	default:
		return ""
	}
}

func enclosingBraceConstructs(lines []string, lineNum int, rustMode bool) []ConstructFrame {
	var stack []ConstructFrame
	inBlockComment := false

	for i := 0; i < len(lines) && i < lineNum; i++ {
		line := lines[i]
		trimmed := strings.TrimSpace(line)
		var opens, closes int
		opens, closes, inBlockComment = countLineBraces(line, inBlockComment, rustMode)

		// Leading closes belong to blocks ending on this line before any new opener.
		if i+1 == lineNum {
			// If this line itself opens a block and we're targeting it, include or keep outer context consistently.
			leadingCloses := countLeadingCloseBraces(trimmed)
			if leadingCloses > 0 {
				// Return the stack including the block being closed on this line.
				return append([]ConstructFrame(nil), stack...)
			}
			for range opens {
				stack = append(stack, ConstructFrame{Kind: "brace", Opener: trimmed})
			}
			// Pop closes that also closed on this same line.
			for range closes {
				if len(stack) > 0 {
					stack = stack[:len(stack)-1]
				}
			}
			return append([]ConstructFrame(nil), stack...)
		}

		// Handle closing braces before opening braces on lines like "} else {".
		leading := countLeadingCloseBraces(trimmed)
		for range leading {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
		remCloses := closes - leading
		for range opens {
			stack = append(stack, ConstructFrame{Kind: "brace", Opener: trimmed})
		}
		for range remCloses {
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		}
	}
	return stack
}

func countLeadingCloseBraces(trimmed string) int {
	n := 0
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == '}' {
			n++
		} else {
			break
		}
	}
	return n
}

func countLineBraces(line string, inBlockComment bool, rustMode bool) (opens, closes int, stillInBlock bool) {
	inSingle := false
	inDouble := false
	inBacktick := false
	escaped := false

	for i := 0; i < len(line); i++ {
		c := line[i]
		if inBlockComment {
			if c == '*' && i+1 < len(line) && line[i+1] == '/' {
				inBlockComment = false
				i++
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
		if inBacktick {
			if c == '`' {
				inBacktick = false
			}
			continue
		}
		if c == '/' && i+1 < len(line) {
			if line[i+1] == '/' {
				break
			}
			if line[i+1] == '*' {
				inBlockComment = true
				i++
				continue
			}
		}
		switch c {
		case '\'':
			if rustMode {
				if end, ok := rustCharLiteralEnd(line, i); ok {
					i = end
				}
				continue
			}
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			inBacktick = true
		case '{':
			opens++
		case '}':
			closes++
		}
	}
	return opens, closes, inBlockComment
}

func enclosingIndentConstructs(lines []string, lineNum int) []ConstructFrame {
	type indentFrame struct {
		indent int
		frame  ConstructFrame
	}
	var stack []indentFrame

	for i := 0; i < lineNum && i < len(lines); i++ {
		line := lines[i]
		trimmed := stripHashComment(line)
		if trimmed == "" {
			continue
		}
		ind := leadingIndentWidth(line)
		for len(stack) > 0 && ind <= stack[len(stack)-1].indent {
			stack = stack[:len(stack)-1]
		}
		if strings.HasSuffix(trimmed, ":") {
			stack = append(stack, indentFrame{
				indent: ind,
				frame:  ConstructFrame{Kind: "indent", Opener: trimmed},
			})
		}
	}

	out := make([]ConstructFrame, len(stack))
	for i, f := range stack {
		out[i] = f.frame
	}
	return out
}

func enclosingMarkdownConstructs(lines []string, lineNum int) []ConstructFrame {
	type headingFrame struct {
		level int
		frame ConstructFrame
	}
	var stack []headingFrame

	for i := 0; i < lineNum && i < len(lines); i++ {
		lvl := markdownHeadingLevel(lines[i])
		if lvl == 0 {
			continue
		}
		for len(stack) > 0 && stack[len(stack)-1].level >= lvl {
			stack = stack[:len(stack)-1]
		}
		stack = append(stack, headingFrame{
			level: lvl,
			frame: ConstructFrame{Kind: fmt.Sprintf("h%d", lvl), Opener: strings.TrimSpace(lines[i])},
		})
	}

	out := make([]ConstructFrame, len(stack))
	for i, f := range stack {
		out[i] = f.frame
	}
	return out
}

// ParsesCleanly reports whether text parses without syntax errors.
// For .go files it uses go/parser. For other files it checks balanced
// delimiters ((), [], {}) while respecting comments and string literals.
func ParsesCleanly(filename string, text string) bool {
	ext := strings.ToLower(filepath.Ext(filename))
	if ext == ".go" {
		fset := token.NewFileSet()
		_, err := parser.ParseFile(fset, filename, text, 0)
		return err == nil
	}
	if ext == ".md" || ext == ".mdx" || ext == ".txt" {
		return true
	}
	isHashCommentLang := ext == ".py" || ext == ".pyi" || ext == ".yaml" || ext == ".yml" || ext == ".sh" || ext == ".rb" || ext == ".toml"
	return checkBalancedDelimiters(text, isHashCommentLang, ext == ".rs")
}

// ParseSyntaxError checks syntax validity for well-defined code/data
// extensions to attach concrete parser diagnostics to post-edit boundary
// warnings. Extensions with non-standard delimiter syntax (such as shell
// scripts, templates, Markdown, or HTML) return (true, "").
func ParseSyntaxError(filename, text string) (bool, string) {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".go":
		fset := token.NewFileSet()
		_, err := parser.ParseFile(fset, filepath.Base(filename), text, 0)
		if err != nil {
			return false, err.Error()
		}
		return true, ""
	case ".json", ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs",
		".java", ".kt", ".kts", ".c", ".cc", ".cpp", ".cxx", ".h", ".hpp",
		".cs", ".rs", ".swift", ".py", ".pyi":
		isHash := ext == ".py" || ext == ".pyi"
		return checkBalancedDelimitersDetail(text, isHash, ext == ".rs")
	default:
		return true, ""
	}
}

func checkBalancedDelimiters(text string, hashComments bool, rustMode bool) bool {
	ok, _ := checkBalancedDelimitersDetail(text, hashComments, rustMode)
	return ok
}

func checkBalancedDelimitersDetail(text string, hashComments bool, rustMode bool) (bool, string) {
	type openDelim struct {
		ch   byte
		line int
	}
	var stack []openDelim
	inSingle := false
	inDouble := false
	inBacktick := false
	inLineComment := false
	inBlockComment := false
	escaped := false
	line := 1

	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '\n' {
			if inLineComment {
				inLineComment = false
			}
			if inSingle {
				return false, fmt.Sprintf("line %d: unclosed single-quoted string", line)
			}
			if inDouble {
				return false, fmt.Sprintf("line %d: unclosed double-quoted string", line)
			}
			line++
			continue
		}
		if inLineComment {
			continue
		}
		if inBlockComment {
			if c == '*' && i+1 < len(text) && text[i+1] == '/' {
				inBlockComment = false
				i++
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
		if inBacktick {
			if c == '`' {
				inBacktick = false
			}
			continue
		}

		if hashComments && c == '#' {
			inLineComment = true
			continue
		}
		if !hashComments && c == '/' && i+1 < len(text) {
			if text[i+1] == '/' {
				inLineComment = true
				i++
				continue
			}
			if text[i+1] == '*' {
				inBlockComment = true
				i++
				continue
			}
		}

		switch c {
		case '\'':
			if rustMode {
				if end, ok := rustCharLiteralEnd(text, i); ok {
					i = end
				}
				continue
			}
			inSingle = true
		case '"':
			inDouble = true
		case '`':
			inBacktick = true
		case '(', '[', '{':
			stack = append(stack, openDelim{ch: c, line: line})
		case ')', ']', '}':
			if len(stack) == 0 {
				return false, fmt.Sprintf("line %d: unexpected closing %q", line, string(c))
			}
			top := stack[len(stack)-1]
			if (c == ')' && top.ch != '(') || (c == ']' && top.ch != '[') || (c == '}' && top.ch != '{') {
				return false, fmt.Sprintf("line %d: mismatched closing %q for %q opened at line %d", line, string(c), string(top.ch), top.line)
			}
			stack = stack[:len(stack)-1]
		}
	}

	if inSingle {
		return false, fmt.Sprintf("line %d: unclosed single-quoted string", line)
	}
	if inDouble {
		return false, fmt.Sprintf("line %d: unclosed double-quoted string", line)
	}
	if inBacktick {
		return false, "unclosed backtick literal"
	}
	if inBlockComment {
		return false, "unclosed block comment"
	}
	if len(stack) > 0 {
		top := stack[len(stack)-1]
		return false, fmt.Sprintf("line %d: unclosed %q", top.line, string(top.ch))
	}
	return true, ""
}

// rustCharLiteralEnd checks whether s[start] (which must be '\”) starts a
// genuine Rust char literal ('x', '\n', '\”, '\\', '\xHH', '\u{...}').
// If so, it returns the byte index of the closing '\” and true.
// Lifetimes ('a, 'static, '_) and loop labels ('outer:) return (0, false).
func rustCharLiteralEnd(s string, start int) (int, bool) {
	if start >= len(s) || s[start] != '\'' || start+1 >= len(s) {
		return 0, false
	}
	if s[start+1] == '\\' {
		if start+2 >= len(s) {
			return 0, false
		}
		switch s[start+2] {
		case 'n', 'r', 't', '\\', '0', '\'', '"':
			if start+3 < len(s) && s[start+3] == '\'' {
				return start + 3, true
			}
			return 0, false
		case 'x':
			if start+5 < len(s) && isHexDigit(s[start+3]) && isHexDigit(s[start+4]) && s[start+5] == '\'' {
				return start + 5, true
			}
			return 0, false
		case 'u':
			if start+3 >= len(s) || s[start+3] != '{' {
				return 0, false
			}
			j := start + 4
			digits := 0
			for j < len(s) && s[j] != '}' {
				if isHexDigit(s[j]) {
					digits++
					if digits > 6 {
						return 0, false
					}
				} else if s[j] == '_' {
					if digits == 0 {
						return 0, false
					}
				} else {
					return 0, false
				}
				j++
			}
			if digits == 0 || j+1 >= len(s) || s[j] != '}' || s[j+1] != '\'' {
				return 0, false
			}
			return j + 1, true
		default:
			return 0, false
		}
	}

	r, size := utf8.DecodeRuneInString(s[start+1:])
	if size == 0 || (r == utf8.RuneError && size == 1) {
		return 0, false
	}
	if r == '\'' || r == '\\' || r == '\n' || r == '\r' {
		return 0, false
	}
	end := start + 1 + size
	if end < len(s) && s[end] == '\'' {
		return end, true
	}
	return 0, false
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

func stripHashComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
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
		if c == '\'' {
			inSingle = true
		} else if c == '"' {
			inDouble = true
		} else if c == '#' {
			return strings.TrimSpace(line[:i])
		}
	}
	return strings.TrimSpace(line)
}
