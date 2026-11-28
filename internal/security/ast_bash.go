package security

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"
)

var (
	// Parse-error-only rewrites for known mvdan.cc/sh/v3 GNU Bash parser quirks:
	// 1. `time [-p] -- <compound>` and `time [-p] ! <compound>`
	// 2. `function <name> <non-brace-compound>` without `()`
	timeDashDashRE    = regexp.MustCompile(`(^|[\s;|&(])time(\s+-p)?\s+--(\s+)`)
	timeBangRE        = regexp.MustCompile(`(^|[\s;|&(])time(\s+-p)?\s+!(\s+)`)
	bashFuncNoParenRE = regexp.MustCompile(`(^|[\s;|&(])function\s+([^\s;|&()<>'"\\]+)\s+((?:case|if|while|until|for|select)\s|\[\[|\(\(|\()`)
)

func (st *checkState) checkBashAST(cmd string, depth int) (file *syntax.File, src string, parseErr error, blockedErr error) {
	file, src, parseErr = parseBashAST(cmd)
	if file == nil {
		return nil, src, parseErr, nil
	}

	var isSubstStack []bool
	quoteStack := []bool{false}
	substDepth := 0

	syntax.Walk(file, func(node syntax.Node) bool {
		if blockedErr != nil {
			return false
		}
		if node == nil {
			if len(isSubstStack) > 0 {
				if isSubstStack[len(isSubstStack)-1] {
					substDepth--
				}
				isSubstStack = isSubstStack[:len(isSubstStack)-1]
			}
			if len(quoteStack) > 1 {
				quoteStack = quoteStack[:len(quoteStack)-1]
			}
			return true
		}

		inDbl := quoteStack[len(quoteStack)-1]
		nextInDbl := inDbl
		isSubst := false
		switch node.(type) {
		case *syntax.DblQuoted:
			nextInDbl = true
		case *syntax.CmdSubst, *syntax.ProcSubst:
			nextInDbl = false
			isSubst = true
			substDepth++
			if depth+substDepth > maxParseDepth {
				blockedErr = fmt.Errorf("%w: command nesting depth exceeded limit (%d)", ErrBlockedCommand, maxParseDepth)
				return false
			}
		}
		isSubstStack = append(isSubstStack, isSubst)
		quoteStack = append(quoteStack, nextInDbl)

		switch n := node.(type) {
		case *syntax.CmdSubst:
			if raw := sliceNodeRaw(src, n); raw != "" {
				var inner string
				if n.Backquotes && len(raw) >= 2 && raw[0] == '`' && raw[len(raw)-1] == '`' {
					inner = raw[1 : len(raw)-1]
					if inDbl && strings.Contains(inner, `\"`) {
						inner = unescapeDblQuoteLit(inner)
					}
				} else if len(raw) >= 3 && strings.HasPrefix(raw, "$(") && raw[len(raw)-1] == ')' {
					inner = raw[2 : len(raw)-1]
				}
				if inner != "" {
					if berr := st.checkOuterCmdNestedQuotes(inner, depth+substDepth, false, modeWin); berr != nil {
						blockedErr = berr
						return false
					}
				}
			}
		case *syntax.FuncDecl:
			if berr := checkFuncDeclForkBomb(n, src); berr != nil {
				blockedErr = berr
				return false
			}
		case *syntax.TimeClause:
			// mvdan.cc/sh/v3 timeClause consumes only `-p`; flags such as `time -po /tmp/t reboot`
			// appear as a CallExpr whose first arg starts with `-`.
			if n.Stmt != nil {
				if call, ok := n.Stmt.Cmd.(*syntax.CallExpr); ok && len(call.Args) > 0 {
					first := decodeWord(call.Args[0], src)
					if strings.HasPrefix(first.posix, "-") {
						args := make([]decodedArg, 0, len(call.Args)+1)
						args = append(args, decodedArg{posix: "time", win: "time", raw: "time"})
						for _, w := range call.Args {
							args = append(args, decodeWord(w, src))
						}
						rawLine := "time " + sliceCallRawFromFirstArg(src, call)
						if berr := st.checkCallArgs(args, depth+substDepth, rawLine, modeFull); berr != nil {
							blockedErr = berr
							return false
						}
					}
				}
			}
		case *syntax.CallExpr:
			if len(n.Args) == 0 {
				return true
			}
			args := make([]decodedArg, len(n.Args))
			hasUnquotedWinPath := false
			for i, w := range n.Args {
				args[i] = decodeWord(w, src)
				if !hasUnquotedWinPath && hasUnquotedWindowsPathBS(args[i].raw) {
					hasUnquotedWinPath = true
				}
			}
			if !hasUnquotedWinPath && isWinDestructiveCall(args) {
				for _, w := range n.Args[1:] {
					if wordHasUnquotedRootBS(w) {
						hasUnquotedWinPath = true
						break
					}
				}
			}
			rawCall := sliceCallRawFromFirstArg(src, n)
			if berr := st.checkCallArgs(args, depth+substDepth, rawCall, modeFull); berr != nil {
				blockedErr = berr
				return false
			}
			if hasUnquotedWinPath && rawCall != "" {
				if berr := st.checkWindowsSegment(rawCall, depth+substDepth, false, modeWin); berr != nil {
					blockedErr = berr
					return false
				}
			}
		}
		return true
	})

	return file, src, parseErr, blockedErr
}

func parseBashAST(cmd string) (*syntax.File, string, error) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(cmd), "")
	if err == nil {
		return file, cmd, nil
	}

	base := cmd
	if rewritten, ok := rewriteBashParserQuirks(cmd); ok {
		if f2, err2 := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(rewritten), ""); err2 == nil {
			return f2, rewritten, nil
		}
		base = rewritten
	}

	if rewritten, ok := rewriteNonArithNestedSubshells(base, false); ok {
		if f2, err2 := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(rewritten), ""); err2 == nil {
			return f2, rewritten, nil
		}
	}
	if base != cmd {
		if rewritten, ok := rewriteNonArithNestedSubshells(cmd, false); ok {
			if f2, err2 := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(rewritten), ""); err2 == nil {
				return f2, rewritten, nil
			}
		}
	}

	// LangPOSIX handles nested subshells `((echo 1); (...))` without committing to ArithmCmd.
	if f2, err2 := syntax.NewParser(syntax.Variant(syntax.LangPOSIX)).Parse(strings.NewReader(cmd), ""); err2 == nil {
		return f2, cmd, nil
	}
	// LangZsh handles Zsh-style forms such as `for x { ... }` and `echo a=(1)`.
	if f2, err2 := syntax.NewParser(syntax.Variant(syntax.LangZsh)).Parse(strings.NewReader(cmd), ""); err2 == nil {
		return f2, cmd, nil
	}

	// Parse-error fallback: rewrite non-for `((...))` (which GNU Bash evaluates at runtime
	// as non-fatal arithmetic errors) into `( (...))` so LangBash can parse the rest of the script.
	if rewritten, ok := rewriteNonArithNestedSubshells(base, true); ok {
		if f2, err2 := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(rewritten), ""); err2 == nil {
			return f2, rewritten, nil
		}
	}
	if base != cmd {
		if rewritten, ok := rewriteNonArithNestedSubshells(cmd, true); ok {
			if f2, err2 := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(rewritten), ""); err2 == nil {
				return f2, rewritten, nil
			}
		}
	}

	// Second fallback for malformed arithmetic commands containing non-command parens such as
	// `(( 1 + (2) 3 ))`: replace with `( true <preserved substitutions> )` so LangBash parses trailing code.
	if rewritten, ok := neutralizeNonForArithmCmds(base); ok {
		if f2, err2 := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(rewritten), ""); err2 == nil {
			return f2, rewritten, nil
		}
	}
	if base != cmd {
		if rewritten, ok := neutralizeNonForArithmCmds(cmd); ok {
			if f2, err2 := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(rewritten), ""); err2 == nil {
				return f2, rewritten, nil
			}
		}
	}

	// Recover partial AST for commands preceding a trailing syntax error (e.g. `reboot; (`).
	// Return the original parse error so the Windows/malformed fallback pass also runs.
	partial, _ := syntax.NewParser(
		syntax.Variant(syntax.LangBash),
		syntax.RecoverErrors(16),
	).Parse(strings.NewReader(cmd), "")
	return partial, cmd, err
}

func rewriteBashParserQuirks(cmd string) (string, bool) {
	out := cmd
	if strings.Contains(out, "time") {
		out = timeDashDashRE.ReplaceAllString(out, "${1}time${2}${3}")
		out = timeBangRE.ReplaceAllString(out, "${1}! time${2}${3}")
	}
	if strings.Contains(out, "function") {
		out = rewriteBashFuncNoParen(out)
	}
	return out, out != cmd
}

func rewriteBashFuncNoParen(cmd string) string {
	return bashFuncNoParenRE.ReplaceAllStringFunc(cmd, func(match string) string {
		parts := bashFuncNoParenRE.FindStringSubmatch(match)
		if len(parts) != 4 {
			return match
		}
		name := parts[2]
		if name == "{" || name == "}" || strings.HasSuffix(name, "()") {
			return match
		}
		return parts[1] + "function " + name + "() " + parts[3]
	})
}

// rewriteNonArithNestedSubshells rewrites non-arithmetic nested subshell openers `((`
// and backtracking `$((...); (...))` into `( (` / `$( (` in a single linear O(n) stack pass
// so mvdan.cc/sh/v3 LangBash parses nested subshells combined with Bash `[[ ... ]]` without
// committing to ArithmCmd or exhausting lookahead budgets. When forceAll is true (used only
// after normal parsing fails), all non-for command-position `((...))` without arithmetic-only
// inner parens are also rewritten into `( (...))`.
func rewriteNonArithNestedSubshells(cmd string, forceAll bool) (string, bool) {
	if !strings.Contains(cmd, "((") {
		return cmd, false
	}

	type rwFrameKind int
	const (
		rwTop rwFrameKind = iota
		rwDblQuote
		rwCmdSubst
		rwBacktick
		rwParen
		rwCase
		rwParamExp
	)
	type rwFrame struct {
		kind               rwFrameKind
		openIdx            int
		isInnerOf2         bool
		isArithCand        bool
		hasSemi            bool
		hasArithOnlySyntax bool
		caseInBody         bool
		caseInPat          bool
		caseSawPatToken    bool
		atCmdPos           bool
		afterFuncKw        bool
	}

	stack := []rwFrame{{kind: rwTop, atCmdPos: true}}
	var insertAfter []int

	top := func() *rwFrame {
		return &stack[len(stack)-1]
	}

	for i := 0; i < len(cmd); {
		cur := top()
		ch := cmd[i]

		switch cur.kind {
		case rwDblQuote:
			if ch == '\\' && i+1 < len(cmd) {
				i += 2
				continue
			}
			if ch == '"' {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			if ch == '`' {
				stack = append(stack, rwFrame{kind: rwBacktick, atCmdPos: true})
				i++
				continue
			}
			if ch == '$' && i+1 < len(cmd) {
				if cmd[i+1] == '(' {
					if i+2 < len(cmd) && cmd[i+2] == '(' {
						stack = append(stack,
							rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true},
							rwFrame{kind: rwParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
						)
						i += 3
						continue
					}
					stack = append(stack, rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true})
					i += 2
					continue
				}
				if cmd[i+1] == '{' {
					stack = append(stack, rwFrame{kind: rwParamExp})
					i += 2
					continue
				}
			}
			i++
			continue

		case rwParamExp:
			if ch == '\\' && i+1 < len(cmd) {
				i += 2
				continue
			}
			if ch == '\'' {
				i++
				for i < len(cmd) && cmd[i] != '\'' {
					i++
				}
				if i < len(cmd) {
					i++
				}
				continue
			}
			if ch == '$' && i+1 < len(cmd) && cmd[i+1] == '\'' {
				_, i = decodeAnsiCSpan(cmd, i+2)
				continue
			}
			if ch == '"' {
				stack = append(stack, rwFrame{kind: rwDblQuote})
				i++
				continue
			}
			if ch == '`' {
				stack = append(stack, rwFrame{kind: rwBacktick, atCmdPos: true})
				i++
				continue
			}
			if ch == '$' && i+1 < len(cmd) {
				if cmd[i+1] == '{' {
					stack = append(stack, rwFrame{kind: rwParamExp})
					i += 2
					continue
				}
				if cmd[i+1] == '(' {
					if i+2 < len(cmd) && cmd[i+2] == '(' {
						stack = append(stack,
							rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true},
							rwFrame{kind: rwParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
						)
						i += 3
						continue
					}
					stack = append(stack, rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true})
					i += 2
					continue
				}
			}
			if ch == '}' {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			i++
			continue
		}

		// Command context: rwTop, rwCmdSubst, rwBacktick, rwParen, rwCase.
		if ch == '\\' && i+1 < len(cmd) {
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			i += 2
			continue
		}
		if ch == '\'' {
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			i++
			for i < len(cmd) && cmd[i] != '\'' {
				i++
			}
			if i < len(cmd) {
				i++
			}
			continue
		}
		if ch == '$' && i+1 < len(cmd) && cmd[i+1] == '\'' {
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			_, i = decodeAnsiCSpan(cmd, i+2)
			continue
		}
		if ch == '"' {
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			stack = append(stack, rwFrame{kind: rwDblQuote})
			i++
			continue
		}
		if ch == '`' {
			if cur.kind == rwBacktick {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			stack = append(stack, rwFrame{kind: rwBacktick, atCmdPos: true})
			i++
			continue
		}
		if ch == '#' && (i == 0 || isWinCommentBoundary(cmd[i-1])) {
			for i < len(cmd) && cmd[i] != '\n' {
				i++
			}
			continue
		}
		if isWinSpace(ch) {
			if ch == '\n' || ch == '\r' {
				cur.atCmdPos = true
				cur.afterFuncKw = false
			}
			i++
			continue
		}
		if ch == '$' && i+1 < len(cmd) {
			if cmd[i+1] == '{' {
				if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				stack = append(stack, rwFrame{kind: rwParamExp})
				i += 2
				continue
			}
			if cmd[i+1] == '(' {
				if cur.kind == rwCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				if i+2 < len(cmd) && cmd[i+2] == '(' {
					stack = append(stack,
						rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true},
						rwFrame{kind: rwParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
					)
					i += 3
					continue
				}
				stack = append(stack, rwFrame{kind: rwCmdSubst, openIdx: i + 1, atCmdPos: true})
				i += 2
				continue
			}
		}

		if ch == ';' {
			if cur.kind == rwCase && cur.caseInBody && !cur.caseInPat && i+1 < len(cmd) && (cmd[i+1] == ';' || cmd[i+1] == '&') {
				if cmd[i+1] == ';' && i+2 < len(cmd) && cmd[i+2] == '&' {
					i += 3
				} else {
					i += 2
				}
				cur.caseInPat = true
				cur.caseSawPatToken = false
				cur.atCmdPos = true
				cur.afterFuncKw = false
				continue
			}
			if cur.kind == rwParen {
				cur.hasSemi = true
			}
			cur.atCmdPos = true
			cur.afterFuncKw = false
			i++
			continue
		}
		if ch == '&' || ch == '|' || ch == '{' {
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat && ch == '|' {
				// Pattern alternation `a|b)` inside a case clause.
				i++
				continue
			}
			cur.atCmdPos = true
			cur.afterFuncKw = false
			i++
			continue
		}
		if ch == '}' {
			cur.atCmdPos = true
			cur.afterFuncKw = false
			i++
			continue
		}
		if ch == '<' && i+1 < len(cmd) && cmd[i+1] == '<' {
			if cur.kind == rwParen && cur.isInnerOf2 && !cur.isArithCand {
				cur.hasArithOnlySyntax = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			i += 2
			continue
		}
		if ch == '(' {
			// Optional leading `(` in a Bash case pattern: `case x in (a|b) ...`.
			if cur.kind == rwCase && cur.caseInBody && cur.caseInPat && !cur.caseSawPatToken {
				i++
				continue
			}
			if cur.kind == rwParen && !cur.atCmdPos {
				cur.hasArithOnlySyntax = true
			}
			isInner := i > 0 && cmd[i-1] == '(' &&
				cur.kind == rwParen && cur.openIdx == i-1 &&
				canStartSubshellAt(cmd, i-1) && !isPrecededByForKeyword(cmd, i-1)
			stack = append(stack, rwFrame{
				kind:       rwParen,
				openIdx:    i,
				isInnerOf2: isInner,
				atCmdPos:   true,
			})
			i++
			continue
		}
		if ch == ')' {
			if cur.kind == rwCase {
				if cur.caseInBody && cur.caseInPat && cur.caseSawPatToken {
					cur.caseInPat = false
					cur.caseSawPatToken = false
					cur.atCmdPos = true
					i++
					continue
				}
				// Unclosed false-alarm case frame (e.g. `(( case == in ))`): pop and re-process ')'.
				stack = stack[:len(stack)-1]
				continue
			}
			if cur.kind == rwParen {
				popped := *cur
				stack = stack[:len(stack)-1]
				if popped.isInnerOf2 {
					needsRewrite := i+1 >= len(cmd) || cmd[i+1] != ')' || popped.hasSemi
					if !needsRewrite && forceAll && !popped.isArithCand && !popped.hasArithOnlySyntax {
						needsRewrite = true
					}
					if needsRewrite {
						insertAfter = append(insertAfter, popped.openIdx-1)
					}
				}
				// Empty `()` (such as `f()`) may be followed directly by a compound command.
				if popped.openIdx == i-1 {
					top().atCmdPos = true
				}
				i++
				continue
			}
			if cur.kind == rwCmdSubst {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			i++
			continue
		}

		// Read an unquoted word token for keyword tracking (case/in/esac/function/then/do/...).
		wordStart := i
		for i < len(cmd) && !isRewriteWordBreak(cmd[i]) {
			i++
		}
		if i == wordStart {
			i++
			continue
		}
		word := cmd[wordStart:i]

		if cur.kind == rwCase {
			if word == "]]" {
				stack = stack[:len(stack)-1]
				top().atCmdPos = true
				continue
			}
			if !cur.caseInBody {
				if word == "in" {
					cur.caseInBody = true
					cur.caseInPat = true
					cur.caseSawPatToken = false
				}
				continue
			}
			if cur.caseInPat {
				if word == "esac" && !cur.caseSawPatToken {
					stack = stack[:len(stack)-1]
					top().atCmdPos = true
					continue
				}
				cur.caseSawPatToken = true
				continue
			}
			if word == "esac" {
				stack = stack[:len(stack)-1]
				top().atCmdPos = true
				continue
			}
		}

		if cur.afterFuncKw {
			cur.afterFuncKw = false
			cur.atCmdPos = true
			continue
		}
		if cur.atCmdPos && word == "case" {
			cur.atCmdPos = false
			stack = append(stack, rwFrame{kind: rwCase, atCmdPos: false})
			continue
		}
		if cur.atCmdPos && word == "function" {
			cur.afterFuncKw = true
			cur.atCmdPos = false
			continue
		}
		switch word {
		case "if", "then", "elif", "else", "do", "while", "until", "!", "time", "coproc", "]]":
			cur.atCmdPos = true
		default:
			cur.atCmdPos = false
		}
	}

	if len(insertAfter) == 0 {
		return cmd, false
	}
	slices.Sort(insertAfter)
	var out strings.Builder
	out.Grow(len(cmd) + len(insertAfter))
	cursor := 0
	for _, pos := range insertAfter {
		if pos < cursor || pos >= len(cmd) {
			continue
		}
		out.WriteString(cmd[cursor : pos+1])
		out.WriteByte(' ')
		cursor = pos + 1
	}
	out.WriteString(cmd[cursor:])
	return out.String(), true
}

// neutralizeNonForArithmCmds replaces outermost non-for `(( ... ))` arithmetic commands
// and `$(( ... ))` arithmetic expansions (closing at `))` with no top-level `;`) with
// `( true <preserved substs> )` or `$( true <preserved substs> )` so LangBash can parse
// trailing commands even when an invalid arithmetic expression fails strict AST parsing.
func neutralizeNonForArithmCmds(cmd string) (string, bool) {
	if !strings.Contains(cmd, "((") {
		return cmd, false
	}

	type span struct {
		start       int
		end         int
		isExpansion bool
		inDblQuote  bool
	}
	var spans []span

	type nFrameKind int
	const (
		nTop nFrameKind = iota
		nDblQuote
		nCmdSubst
		nBacktick
		nParen
		nParamExp
		nCase
	)
	type nFrame struct {
		kind            nFrameKind
		openIdx         int
		isInnerOf2      bool
		isArithCand     bool
		hasSemi         bool
		inDblQuote      bool
		caseInBody      bool
		caseInPat       bool
		caseSawPatToken bool
		atCmdPos        bool
		afterFuncKw     bool
	}

	stack := []nFrame{{kind: nTop, atCmdPos: true}}
	top := func() *nFrame { return &stack[len(stack)-1] }

	for i := 0; i < len(cmd); {
		cur := top()
		ch := cmd[i]

		switch cur.kind {
		case nDblQuote:
			if ch == '\\' && i+1 < len(cmd) {
				i += 2
				continue
			}
			if ch == '"' {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			if ch == '`' {
				stack = append(stack, nFrame{kind: nBacktick, atCmdPos: true})
				i++
				continue
			}
			if ch == '$' && i+1 < len(cmd) {
				if cmd[i+1] == '(' {
					if i+2 < len(cmd) && cmd[i+2] == '(' {
						stack = append(stack,
							nFrame{kind: nCmdSubst, openIdx: i + 1, inDblQuote: true, atCmdPos: true},
							nFrame{kind: nParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
						)
						i += 3
						continue
					}
					stack = append(stack, nFrame{kind: nCmdSubst, openIdx: i + 1, atCmdPos: true})
					i += 2
					continue
				}
				if cmd[i+1] == '{' {
					stack = append(stack, nFrame{kind: nParamExp, inDblQuote: true})
					i += 2
					continue
				}
			}
			i++
			continue

		case nParamExp:
			if ch == '\\' && i+1 < len(cmd) {
				i += 2
				continue
			}
			if !cur.inDblQuote && ch == '\'' {
				i++
				for i < len(cmd) && cmd[i] != '\'' {
					i++
				}
				if i < len(cmd) {
					i++
				}
				continue
			}
			if !cur.inDblQuote && ch == '$' && i+1 < len(cmd) && cmd[i+1] == '\'' {
				_, i = decodeAnsiCSpan(cmd, i+2)
				continue
			}
			if ch == '"' {
				stack = append(stack, nFrame{kind: nDblQuote})
				i++
				continue
			}
			if ch == '`' {
				stack = append(stack, nFrame{kind: nBacktick, atCmdPos: true})
				i++
				continue
			}
			if ch == '$' && i+1 < len(cmd) {
				if cmd[i+1] == '{' {
					stack = append(stack, nFrame{kind: nParamExp, inDblQuote: cur.inDblQuote})
					i += 2
					continue
				}
				if cmd[i+1] == '(' {
					if i+2 < len(cmd) && cmd[i+2] == '(' {
						stack = append(stack,
							nFrame{kind: nCmdSubst, openIdx: i + 1, inDblQuote: cur.inDblQuote, atCmdPos: true},
							nFrame{kind: nParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
						)
						i += 3
						continue
					}
					stack = append(stack, nFrame{kind: nCmdSubst, openIdx: i + 1, atCmdPos: true})
					i += 2
					continue
				}
			}
			if ch == '}' {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			i++
			continue
		}

		// Command context: nTop, nCmdSubst, nBacktick, nParen, nCase.
		if ch == '\\' && i+1 < len(cmd) {
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			i += 2
			continue
		}
		if ch == '\'' {
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			i++
			for i < len(cmd) && cmd[i] != '\'' {
				i++
			}
			if i < len(cmd) {
				i++
			}
			continue
		}
		if ch == '$' && i+1 < len(cmd) && cmd[i+1] == '\'' {
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			_, i = decodeAnsiCSpan(cmd, i+2)
			continue
		}
		if ch == '"' {
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			stack = append(stack, nFrame{kind: nDblQuote})
			i++
			continue
		}
		if ch == '`' {
			if cur.kind == nBacktick {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			cur.afterFuncKw = false
			stack = append(stack, nFrame{kind: nBacktick, atCmdPos: true})
			i++
			continue
		}
		if ch == '#' && (i == 0 || isWinCommentBoundary(cmd[i-1])) {
			for i < len(cmd) && cmd[i] != '\n' {
				i++
			}
			continue
		}
		if isWinSpace(ch) {
			if ch == '\n' || ch == '\r' {
				cur.atCmdPos = true
				cur.afterFuncKw = false
			}
			i++
			continue
		}
		if ch == '$' && i+1 < len(cmd) {
			if cmd[i+1] == '{' {
				if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				stack = append(stack, nFrame{kind: nParamExp})
				i += 2
				continue
			}
			if cmd[i+1] == '(' {
				if cur.kind == nCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				cur.afterFuncKw = false
				if i+2 < len(cmd) && cmd[i+2] == '(' {
					stack = append(stack,
						nFrame{kind: nCmdSubst, openIdx: i + 1, atCmdPos: true},
						nFrame{kind: nParen, openIdx: i + 2, isInnerOf2: true, isArithCand: true, atCmdPos: true},
					)
					i += 3
					continue
				}
				stack = append(stack, nFrame{kind: nCmdSubst, openIdx: i + 1, atCmdPos: true})
				i += 2
				continue
			}
		}
		if ch == ';' {
			if cur.kind == nCase && cur.caseInBody && !cur.caseInPat && i+1 < len(cmd) && (cmd[i+1] == ';' || cmd[i+1] == '&') {
				if cmd[i+1] == ';' && i+2 < len(cmd) && cmd[i+2] == '&' {
					i += 3
				} else {
					i += 2
				}
				cur.caseInPat = true
				cur.caseSawPatToken = false
				cur.atCmdPos = true
				cur.afterFuncKw = false
				continue
			}
			if cur.kind == nParen {
				cur.hasSemi = true
			}
			cur.atCmdPos = true
			cur.afterFuncKw = false
			i++
			continue
		}
		if ch == '&' || ch == '|' || ch == '{' {
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat && ch == '|' {
				i++
				continue
			}
			cur.atCmdPos = true
			cur.afterFuncKw = false
			i++
			continue
		}
		if ch == '}' {
			cur.atCmdPos = true
			cur.afterFuncKw = false
			i++
			continue
		}
		if ch == '(' {
			if cur.kind == nCase && cur.caseInBody && cur.caseInPat && !cur.caseSawPatToken {
				i++
				continue
			}
			isInner := i > 0 && cmd[i-1] == '(' &&
				cur.kind == nParen && cur.openIdx == i-1 &&
				canStartSubshellAt(cmd, i-1) && !isPrecededByForKeyword(cmd, i-1)
			stack = append(stack, nFrame{kind: nParen, openIdx: i, isInnerOf2: isInner, atCmdPos: true})
			i++
			continue
		}
		if ch == ')' {
			if cur.kind == nCase {
				if cur.caseInBody && cur.caseInPat && cur.caseSawPatToken {
					cur.caseInPat = false
					cur.caseSawPatToken = false
					cur.atCmdPos = true
					i++
					continue
				}
				stack = stack[:len(stack)-1]
				continue
			}
			if cur.kind == nParen {
				popped := *cur
				stack = stack[:len(stack)-1]
				if popped.isInnerOf2 && !popped.hasSemi && i+1 < len(cmd) && cmd[i+1] == ')' {
					if !popped.isArithCand {
						// Pop the outer `(` of `((` as well.
						if top().kind == nParen && top().openIdx == popped.openIdx-1 {
							stack = stack[:len(stack)-1]
							spans = append(spans, span{start: popped.openIdx - 1, end: i + 2})
							top().atCmdPos = false
							i += 2
							continue
						}
					} else if top().kind == nCmdSubst && top().openIdx == popped.openIdx-1 &&
						popped.openIdx >= 2 && cmd[popped.openIdx-2] == '$' {
						inDbl := top().inDblQuote
						stack = stack[:len(stack)-1]
						spans = append(spans, span{
							start:       popped.openIdx - 2,
							end:         i + 2,
							isExpansion: true,
							inDblQuote:  inDbl,
						})
						top().atCmdPos = false
						i += 2
						continue
					}
				}
				if popped.openIdx == i-1 {
					top().atCmdPos = true
				}
				i++
				continue
			}
			if cur.kind == nCmdSubst {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			i++
			continue
		}

		wordStart := i
		for i < len(cmd) && !isRewriteWordBreak(cmd[i]) {
			i++
		}
		if i == wordStart {
			i++
			continue
		}
		word := cmd[wordStart:i]

		if cur.kind == nCase {
			if word == "]]" {
				stack = stack[:len(stack)-1]
				top().atCmdPos = true
				continue
			}
			if !cur.caseInBody {
				if word == "in" {
					cur.caseInBody = true
					cur.caseInPat = true
					cur.caseSawPatToken = false
				}
				continue
			}
			if cur.caseInPat {
				if word == "esac" && !cur.caseSawPatToken {
					stack = stack[:len(stack)-1]
					top().atCmdPos = true
					continue
				}
				cur.caseSawPatToken = true
				continue
			}
			if word == "esac" {
				stack = stack[:len(stack)-1]
				top().atCmdPos = true
				continue
			}
		}

		if cur.afterFuncKw {
			cur.afterFuncKw = false
			cur.atCmdPos = true
			continue
		}
		if cur.atCmdPos && word == "case" {
			cur.atCmdPos = false
			stack = append(stack, nFrame{kind: nCase, atCmdPos: false})
			continue
		}
		if cur.atCmdPos && word == "function" {
			cur.afterFuncKw = true
			cur.atCmdPos = false
			continue
		}
		switch word {
		case "if", "then", "elif", "else", "do", "while", "until", "!", "time", "coproc", "]]":
			cur.atCmdPos = true
		default:
			cur.atCmdPos = false
		}
	}

	if len(spans) == 0 {
		return cmd, false
	}
	slices.SortFunc(spans, func(a, b span) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return b.end - a.end
	})

	var out strings.Builder
	out.Grow(len(cmd))
	cursor := 0
	for _, sp := range spans {
		if sp.start < cursor {
			continue
		}
		out.WriteString(cmd[cursor:sp.start])
		bodyStart := sp.start + 2
		if sp.isExpansion {
			bodyStart = sp.start + 3
		}
		body := cmd[bodyStart : sp.end-2]
		substs := extractTopLevelSubstSnippets(body, sp.inDblQuote)
		if sp.isExpansion {
			out.WriteString("$( true")
		} else {
			out.WriteString("( true")
		}
		for _, sub := range substs {
			out.WriteByte(' ')
			out.WriteString(sub)
		}
		out.WriteString(" )")
		cursor = sp.end
	}
	out.WriteString(cmd[cursor:])
	res := out.String()
	return res, res != cmd
}

func extractTopLevelSubstSnippets(body string, initInDbl bool) []string {
	if !strings.Contains(body, "$(") && !strings.ContainsRune(body, '`') {
		return nil
	}
	type sKind int
	const (
		sTop sKind = iota
		sDblQuote
		sParamExp
		sCmdSubst
		sParen
		sCase
	)
	type sFrame struct {
		kind            sKind
		start           int
		inDbl           bool
		caseInBody      bool
		caseInPat       bool
		caseSawPatToken bool
		atCmdPos        bool
	}
	stack := []sFrame{{kind: sTop}}
	top := func() *sFrame { return &stack[len(stack)-1] }
	cmdSubstDepth := 0
	dblQuoteDepth := 0
	if initInDbl {
		dblQuoteDepth = 1
	}

	var out []string
	emitBacktick := func(raw string) {
		if cmdSubstDepth != 0 {
			return
		}
		if dblQuoteDepth > 0 {
			out = append(out, `"`+raw+`"`)
		} else {
			out = append(out, raw)
		}
	}

	for i := 0; i < len(body); {
		cur := top()
		ch := body[i]

		switch cur.kind {
		case sDblQuote:
			if ch == '\\' && i+1 < len(body) {
				i += 2
				continue
			}
			if ch == '"' {
				stack = stack[:len(stack)-1]
				dblQuoteDepth--
				i++
				continue
			}
			if ch == '$' && i+1 < len(body) {
				if body[i+1] == '{' {
					stack = append(stack, sFrame{kind: sParamExp, start: i, inDbl: true})
					i += 2
					continue
				}
				if body[i+1] == '(' {
					if i+2 < len(body) && body[i+2] == '(' {
						stack = append(stack, sFrame{kind: sParen, start: i + 1}, sFrame{kind: sParen, start: i + 2})
						i += 3
						continue
					}
					stack = append(stack, sFrame{kind: sCmdSubst, start: i, atCmdPos: true})
					cmdSubstDepth++
					i += 2
					continue
				}
			}
			if ch == '`' {
				end := scanBacktickSpan(body, i+1, false)
				if end > i+1 {
					emitBacktick(body[i:end])
					i = end
					continue
				}
				i++
				continue
			}
			i++
			continue

		case sParamExp:
			if ch == '\\' && i+1 < len(body) {
				i += 2
				continue
			}
			if !cur.inDbl && (ch == '\'' || (ch == '$' && i+1 < len(body) && body[i+1] == '\'')) {
				i = scanQuotedSpan(body, i, false)
				continue
			}
			if ch == '"' {
				stack = append(stack, sFrame{kind: sDblQuote, start: i})
				dblQuoteDepth++
				i++
				continue
			}
			if ch == '`' {
				end := scanBacktickSpan(body, i+1, false)
				if end > i+1 {
					emitBacktick(body[i:end])
					i = end
					continue
				}
				i++
				continue
			}
			if ch == '$' && i+1 < len(body) {
				if body[i+1] == '{' {
					stack = append(stack, sFrame{kind: sParamExp, start: i, inDbl: cur.inDbl})
					i += 2
					continue
				}
				if body[i+1] == '(' {
					if i+2 < len(body) && body[i+2] == '(' {
						stack = append(stack, sFrame{kind: sParen, start: i + 1}, sFrame{kind: sParen, start: i + 2})
						i += 3
						continue
					}
					stack = append(stack, sFrame{kind: sCmdSubst, start: i, atCmdPos: true})
					cmdSubstDepth++
					i += 2
					continue
				}
			}
			if ch == '}' {
				stack = stack[:len(stack)-1]
				i++
				continue
			}
			i++
			continue
		}

		// sTop, sCmdSubst, sParen, sCase.
		if ch == '\\' && i+1 < len(body) {
			if cur.kind == sCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			i += 2
			continue
		}
		if ch == '\'' || (ch == '$' && i+1 < len(body) && body[i+1] == '\'') {
			if cur.kind == sCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			i = scanQuotedSpan(body, i, false)
			continue
		}
		if ch == '"' {
			if cur.kind == sCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			stack = append(stack, sFrame{kind: sDblQuote, start: i})
			dblQuoteDepth++
			i++
			continue
		}
		if ch == '`' {
			if cur.kind == sCase && cur.caseInBody && cur.caseInPat {
				cur.caseSawPatToken = true
			}
			cur.atCmdPos = false
			end := scanBacktickSpan(body, i+1, false)
			if end > i+1 {
				emitBacktick(body[i:end])
				i = end
				continue
			}
			i++
			continue
		}
		if ch == '#' && cmdSubstDepth > 0 && (i == 0 || isWinCommentBoundary(body[i-1])) {
			for i < len(body) && body[i] != '\n' {
				i++
			}
			continue
		}
		if isWinSpace(ch) {
			if ch == '\n' || ch == '\r' {
				cur.atCmdPos = true
			}
			i++
			continue
		}
		if ch == '$' && i+1 < len(body) {
			if body[i+1] == '{' {
				if cur.kind == sCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				stack = append(stack, sFrame{kind: sParamExp, start: i})
				i += 2
				continue
			}
			if body[i+1] == '(' {
				if cur.kind == sCase && cur.caseInBody && cur.caseInPat {
					cur.caseSawPatToken = true
				}
				cur.atCmdPos = false
				if i+2 < len(body) && body[i+2] == '(' {
					stack = append(stack, sFrame{kind: sParen, start: i + 1}, sFrame{kind: sParen, start: i + 2})
					i += 3
					continue
				}
				stack = append(stack, sFrame{kind: sCmdSubst, start: i, atCmdPos: true})
				cmdSubstDepth++
				i += 2
				continue
			}
		}
		if ch == ';' {
			if cur.kind == sCase && cur.caseInBody && !cur.caseInPat && i+1 < len(body) && (body[i+1] == ';' || body[i+1] == '&') {
				if body[i+1] == ';' && i+2 < len(body) && body[i+2] == '&' {
					i += 3
				} else {
					i += 2
				}
				cur.caseInPat = true
				cur.caseSawPatToken = false
				cur.atCmdPos = true
				continue
			}
			cur.atCmdPos = true
			i++
			continue
		}
		if ch == '&' || ch == '|' || ch == '{' || ch == '}' {
			if cur.kind == sCase && cur.caseInBody && cur.caseInPat && ch == '|' {
				i++
				continue
			}
			cur.atCmdPos = true
			i++
			continue
		}
		if ch == '(' {
			if cur.kind == sCase && cur.caseInBody && cur.caseInPat && !cur.caseSawPatToken {
				i++
				continue
			}
			if cur.kind != sTop {
				stack = append(stack, sFrame{kind: sParen, start: i, atCmdPos: true})
			}
			i++
			continue
		}
		if ch == ')' {
			if cur.kind == sCase {
				if cur.caseInBody && cur.caseInPat && cur.caseSawPatToken {
					cur.caseInPat = false
					cur.caseSawPatToken = false
					cur.atCmdPos = true
					i++
					continue
				}
				stack = stack[:len(stack)-1]
				continue
			}
			if cur.kind == sParen {
				popped := *cur
				stack = stack[:len(stack)-1]
				if popped.start == i-1 {
					top().atCmdPos = true
				}
			} else if cur.kind == sCmdSubst {
				popped := *cur
				stack = stack[:len(stack)-1]
				cmdSubstDepth--
				if cmdSubstDepth == 0 {
					out = append(out, body[popped.start:i+1])
				}
			}
			i++
			continue
		}

		if cmdSubstDepth == 0 {
			i++
			continue
		}

		wordStart := i
		for i < len(body) && !isRewriteWordBreak(body[i]) {
			i++
		}
		if i == wordStart {
			i++
			continue
		}
		word := body[wordStart:i]

		if cur.kind == sCase {
			if word == "]]" {
				stack = stack[:len(stack)-1]
				top().atCmdPos = true
				continue
			}
			if !cur.caseInBody {
				if word == "in" {
					cur.caseInBody = true
					cur.caseInPat = true
					cur.caseSawPatToken = false
				}
				continue
			}
			if cur.caseInPat {
				if word == "esac" && !cur.caseSawPatToken {
					stack = stack[:len(stack)-1]
					top().atCmdPos = true
					continue
				}
				cur.caseSawPatToken = true
				continue
			}
			if word == "esac" {
				stack = stack[:len(stack)-1]
				top().atCmdPos = true
				continue
			}
		}

		if cur.atCmdPos && word == "case" {
			cur.atCmdPos = false
			stack = append(stack, sFrame{kind: sCase, atCmdPos: false})
			continue
		}
		switch word {
		case "if", "then", "elif", "else", "do", "while", "until", "!", "time", "coproc", "]]":
			cur.atCmdPos = true
		default:
			cur.atCmdPos = false
		}
	}
	return out
}

func isRewriteWordBreak(b byte) bool {
	return isWinSpace(b) || b == ';' || b == '&' || b == '|' || b == '(' || b == ')' ||
		b == '{' || b == '}' || b == '"' || b == '\'' || b == '\\' || b == '$' || b == '#' || b == '`'
}

func canStartSubshellAt(s string, pos int) bool {
	if pos == 0 {
		return true
	}
	prev := s[pos-1]
	return isWinSpace(prev) || prev == ';' || prev == '|' || prev == '&' || prev == '(' || prev == ')' || prev == '{' || prev == '!' || prev == '`'
}

func isPrecededByForKeyword(s string, pos int) bool {
	j := pos - 1
	for j >= 0 && isWinSpace(s[j]) {
		j--
	}
	if j < 2 || s[j-2:j+1] != "for" {
		return false
	}
	if j-3 < 0 {
		return true
	}
	prev := s[j-3]
	return isWinSpace(prev) || prev == ';' || prev == '|' || prev == '&' || prev == '(' || prev == '{' || prev == '!' || prev == '`'
}

func checkFuncDeclForkBomb(fd *syntax.FuncDecl, src string) error {
	if fd == nil || fd.Body == nil {
		return nil
	}
	names := make(map[string]bool, 2)
	if fd.Name != nil && fd.Name.Value != "" {
		names[fd.Name.Value] = true
	}
	for _, n := range fd.Names {
		if n != nil && n.Value != "" {
			names[n.Value] = true
		}
	}
	if len(names) == 0 {
		return nil
	}

	var bgStack []bool
	bgDepth := 0
	bgSelfCalls := 0
	totalSelfCalls := 0
	foundBomb := false

	syntax.Walk(fd.Body, func(node syntax.Node) bool {
		if foundBomb {
			return false
		}
		if node == nil {
			if len(bgStack) > 0 {
				if bgStack[len(bgStack)-1] {
					bgDepth--
				}
				bgStack = bgStack[:len(bgStack)-1]
			}
			return true
		}

		isBg := false
		if st, ok := node.(*syntax.Stmt); ok && st.Background {
			isBg = true
			bgDepth++
		}
		bgStack = append(bgStack, isBg)

		switch n := node.(type) {
		case *syntax.BinaryCmd:
			if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
				if countPipelineSelfCalls(n, names, src) >= 2 {
					foundBomb = true
					return false
				}
			}
		case *syntax.CallExpr:
			if isDirectSelfCall(n, names, src) {
				totalSelfCalls++
				if bgDepth > 0 {
					bgSelfCalls++
				}
				if bgSelfCalls >= 1 && totalSelfCalls >= 2 {
					foundBomb = true
					return false
				}
			}
		}
		return true
	})

	if foundBomb {
		return fmt.Errorf("%w: fork bomb pattern detected", ErrBlockedCommand)
	}
	return nil
}

func countPipelineSelfCalls(b *syntax.BinaryCmd, names map[string]bool, src string) int {
	count := 0
	syntax.Walk(b, func(node syntax.Node) bool {
		if count >= 2 {
			return false
		}
		if call, ok := node.(*syntax.CallExpr); ok && isDirectSelfCall(call, names, src) {
			count++
		}
		return true
	})
	return count
}

func isDirectSelfCall(call *syntax.CallExpr, names map[string]bool, src string) bool {
	if len(call.Args) == 0 {
		return false
	}
	cur := make([]decodedArg, len(call.Args))
	for i, w := range call.Args {
		cur[i] = decodeWord(w, src)
	}
	for len(cur) > 0 {
		if names[cur[0].posix] {
			return true
		}
		base := argExecutableBasename(cur[0])
		switch base {
		case "command":
			next, lookupOnly := skipCommandFlags(cur, 1)
			if lookupOnly {
				return false
			}
			cur = cur[next:]
		case "builtin", "nohup":
			next := 1
			if next < len(cur) && cur[next].posix == "--" {
				next++
			}
			cur = cur[next:]
		case "exec":
			next := skipWrapperFlags(cur, 1, execValueFlags, false)
			cur = cur[next:]
		case "time":
			next := skipWrapperFlags(cur, 1, timeValueFlags, false)
			cur = cur[next:]
		default:
			return false
		}
	}
	return false
}

func decodeWord(w *syntax.Word, src string) decodedArg {
	var posixBuf, winBuf strings.Builder
	for _, part := range w.Parts {
		appendWordPart(&posixBuf, &winBuf, part, src, false)
	}
	return decodedArg{
		posix:     posixBuf.String(),
		win:       winBuf.String(),
		raw:       sliceNodeRaw(src, w),
		rmTargets: expandRMWordCandidates(w, src, 0),
	}
}

const (
	maxRMWordCandidates = 8
	maxRMWordDepth      = 4
)

func paramExpHasRMModifier(p *syntax.ParamExp) bool {
	if p == nil || p.Param == nil {
		return false
	}
	if p.Length || p.Excl || p.Width || p.IsSet || p.Names != 0 {
		return false
	}
	return p.Exp != nil || p.Slice != nil || p.Repl != nil || p.Index != nil
}

func wordHasParamExpModifier(w *syntax.Word) bool {
	if w == nil {
		return false
	}
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.ParamExp:
			if paramExpHasRMModifier(p) {
				return true
			}
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				if pe, ok := inner.(*syntax.ParamExp); ok && paramExpHasRMModifier(pe) {
					return true
				}
			}
		}
	}
	return false
}

// expandRMWordCandidates expands parameter expansion modifiers (${VAR:-word},
// ${VAR-word}, ${VAR:=word}, ${VAR=word}, ${VAR:?err}, ${VAR?err}, ${VAR:+alt},
// ${VAR+alt}, ${VAR%pat}, ${VAR%%pat}, ${VAR#pat}, ${VAR##pat}, ${VAR:0},
// ${VAR/pat/rep}) into concrete target path candidates so rm -rf checks catch
// both the variable branch (e.g. $HOME) and any default/alternate path branch (e.g. /).
func expandRMWordCandidates(w *syntax.Word, src string, depth int) []string {
	if w == nil || depth > maxRMWordDepth || !wordHasParamExpModifier(w) {
		return nil
	}
	cands := []string{""}
	var appendPart func(part syntax.WordPart, inDblQuote bool)
	appendPart = func(part syntax.WordPart, inDblQuote bool) {
		switch p := part.(type) {
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				appendPart(inner, true)
			}
		case *syntax.ParamExp:
			if !paramExpHasRMModifier(p) {
				text := renderParamExp(p)
				for i := range cands {
					cands[i] += text
				}
				return
			}
			branches := paramExpTargetBranches(p, src, depth)
			if len(branches) == 0 {
				return
			}
			next := make([]string, 0, min(len(cands)*len(branches), maxRMWordCandidates))
			for _, base := range cands {
				for _, br := range branches {
					if len(next) >= maxRMWordCandidates {
						break
					}
					next = append(next, base+br)
				}
			}
			cands = next
		default:
			var pb, wb strings.Builder
			appendWordPart(&pb, &wb, part, src, inDblQuote)
			seg := pb.String()
			for i := range cands {
				cands[i] += seg
			}
		}
	}
	for _, part := range w.Parts {
		appendPart(part, false)
	}
	return cands
}

func paramIndexSelectsScalar(idx syntax.ArithmExpr, src string) bool {
	if idx == nil {
		return true
	}
	if w, ok := idx.(*syntax.Word); ok {
		var pb, wb strings.Builder
		for _, part := range w.Parts {
			appendWordPart(&pb, &wb, part, src, false)
		}
		raw := strings.TrimSpace(pb.String())
		if raw == "@" || raw == "*" {
			return true
		}
	}
	v, ok := evalConstArith(idx, src, 0)
	return !ok || v == 0
}

func paramExpTargetBranches(p *syntax.ParamExp, src string, depth int) []string {
	varRef := "$" + p.Param.Value
	indexMatches := true
	if p.Index != nil {
		indexMatches = paramIndexSelectsScalar(p.Index, src)
		if p.Slice == nil && p.Repl == nil && p.Exp == nil {
			if indexMatches {
				return []string{varRef}
			}
			return []string{renderParamExp(p)}
		}
	}
	if p.Slice != nil {
		if !indexMatches {
			return []string{renderParamExp(p)}
		}
		var lenVal int64
		var lenOK bool
		if p.Slice.Length != nil {
			lenVal, lenOK = evalConstArith(p.Slice.Length, src, 0)
			if lenOK && lenVal == 0 {
				return []string{renderParamExp(p)}
			}
		}
		offVal, offOK := evalConstArith(p.Slice.Offset, src, 0)
		if !offOK || offVal <= 0 {
			if p.Param.Value == "HOME" && p.Slice.Length != nil && (!offOK || offVal == 0) && (!lenOK || lenVal == 1) {
				return []string{varRef, "/"}
			}
			return []string{varRef}
		}
		return []string{renderParamExp(p)}
	}
	if p.Repl != nil {
		if !indexMatches {
			return []string{renderParamExp(p)}
		}
		// Non-matching pattern leaves the variable value intact.
		return []string{varRef}
	}
	if p.Exp == nil {
		return []string{renderParamExp(p)}
	}
	wordBranches := func(w *syntax.Word) []string {
		if w == nil {
			return []string{""}
		}
		if sub := expandRMWordCandidates(w, src, depth+1); len(sub) > 0 {
			return sub
		}
		var pb, wb strings.Builder
		for _, part := range w.Parts {
			appendWordPart(&pb, &wb, part, src, false)
		}
		return []string{pb.String()}
	}

	baseRef := varRef
	if !indexMatches {
		baseRef = renderParamExp(p)
	}
	switch p.Exp.Op {
	case syntax.DefaultUnset, syntax.DefaultUnsetOrNull, syntax.AssignUnset, syntax.AssignUnsetOrNull:
		out := []string{baseRef}
		for _, wb := range wordBranches(p.Exp.Word) {
			if wb != baseRef {
				out = append(out, wb)
			}
		}
		return out
	case syntax.ErrorUnset, syntax.ErrorUnsetOrNull:
		// If unset/null the shell aborts before invoking rm; only the set value executes.
		return []string{baseRef}
	case syntax.AlternateUnset, syntax.AlternateUnsetOrNull:
		out := wordBranches(p.Exp.Word)
		hasEmpty := false
		for _, wb := range out {
			if wb == "" {
				hasEmpty = true
				break
			}
		}
		if !hasEmpty {
			out = append(out, "")
		}
		return out
	case syntax.RemSmallSuffix, syntax.RemLargeSuffix, syntax.RemSmallPrefix, syntax.RemLargePrefix,
		syntax.LowerFirst, syntax.LowerAll, syntax.UpperFirst, syntax.UpperAll:
		// Non-matching trims or case modifications can leave $HOME unchanged (or equivalent on case-insensitive FS).
		return []string{baseRef}
	case syntax.OtherParamOps:
		if p.Exp.Word != nil {
			ops := wordBranches(p.Exp.Word)
			if len(ops) == 1 {
				switch ops[0] {
				case "u", "U", "L", "E", "P":
					return []string{baseRef}
				}
			}
		}
		return []string{renderParamExp(p)}
	default:
		return []string{renderParamExp(p)}
	}
}

func evalConstArith(expr syntax.ArithmExpr, src string, depth int) (int64, bool) {
	if depth > 16 {
		return 0, false
	}
	if expr == nil {
		return 0, true
	}
	switch e := expr.(type) {
	case *syntax.ParenArithm:
		return evalConstArith(e.X, src, depth+1)
	case *syntax.Word:
		return parseBashArithWord(e, src)
	case *syntax.UnaryArithm:
		if e.Post {
			return 0, false
		}
		v, ok := evalConstArith(e.X, src, depth+1)
		if !ok {
			return 0, false
		}
		switch e.Op {
		case syntax.Plus:
			return v, true
		case syntax.Minus:
			return -v, true
		case syntax.BitNegation:
			return ^v, true
		case syntax.Not:
			if v == 0 {
				return 1, true
			}
			return 0, true
		default:
			return 0, false
		}
	case *syntax.BinaryArithm:
		if e.Op == syntax.TernQuest {
			colon, ok := e.Y.(*syntax.BinaryArithm)
			if !ok || colon.Op != syntax.TernColon {
				return 0, false
			}
			cond, ok := evalConstArith(e.X, src, depth+1)
			if !ok {
				return 0, false
			}
			if cond != 0 {
				return evalConstArith(colon.X, src, depth+1)
			}
			return evalConstArith(colon.Y, src, depth+1)
		}
		lv, lok := evalConstArith(e.X, src, depth+1)
		rv, rok := evalConstArith(e.Y, src, depth+1)
		if !lok || !rok {
			return 0, false
		}
		switch e.Op {
		case syntax.Add:
			return lv + rv, true
		case syntax.Sub:
			return lv - rv, true
		case syntax.Mul:
			return lv * rv, true
		case syntax.Quo:
			if rv == 0 {
				return 0, false
			}
			return lv / rv, true
		case syntax.Rem:
			if rv == 0 {
				return 0, false
			}
			return lv % rv, true
		case syntax.Pow:
			if rv < 0 || rv > 30 {
				return 0, false
			}
			res := int64(1)
			for k := int64(0); k < rv; k++ {
				res *= lv
			}
			return res, true
		case syntax.And:
			return lv & rv, true
		case syntax.Or:
			return lv | rv, true
		case syntax.Xor:
			return lv ^ rv, true
		case syntax.Shl:
			if rv < 0 || rv >= 63 {
				return 0, false
			}
			return lv << uint(rv), true
		case syntax.Shr:
			if rv < 0 || rv >= 63 {
				return 0, false
			}
			return lv >> uint(rv), true
		case syntax.Eql:
			return boolToInt64(lv == rv), true
		case syntax.Neq:
			return boolToInt64(lv != rv), true
		case syntax.Lss:
			return boolToInt64(lv < rv), true
		case syntax.Leq:
			return boolToInt64(lv <= rv), true
		case syntax.Gtr:
			return boolToInt64(lv > rv), true
		case syntax.Geq:
			return boolToInt64(lv >= rv), true
		case syntax.AndArit:
			return boolToInt64(lv != 0 && rv != 0), true
		case syntax.OrArit:
			return boolToInt64(lv != 0 || rv != 0), true
		case syntax.Comma:
			return rv, true
		default:
			return 0, false
		}
	default:
		return 0, false
	}
}

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func parseBashArithWord(w *syntax.Word, src string) (int64, bool) {
	if w == nil || len(w.Parts) == 0 {
		return 0, true
	}
	var pb, wb strings.Builder
	for _, part := range w.Parts {
		switch part.(type) {
		case *syntax.Lit, *syntax.SglQuoted, *syntax.DblQuoted:
			appendWordPart(&pb, &wb, part, src, false)
		default:
			return 0, false
		}
	}
	raw := strings.TrimSpace(pb.String())
	if raw == "" {
		return 0, true
	}
	if hash := strings.IndexByte(raw, '#'); hash > 0 {
		base, err := strconv.Atoi(raw[:hash])
		if err != nil || base < 2 || base > 64 {
			return 0, false
		}
		return parseBashBaseInt(raw[hash+1:], base)
	}
	if strings.HasPrefix(raw, "0x") || strings.HasPrefix(raw, "0X") {
		v, err := strconv.ParseInt(raw[2:], 16, 64)
		return v, err == nil
	}
	if len(raw) > 1 && raw[0] == '0' {
		v, err := strconv.ParseInt(raw, 8, 64)
		return v, err == nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	return v, err == nil
}

// parseBashBaseInt parses a non-negative integer in Bash base#number notation (base 2..64).
// Digits follow GNU Bash rules: 0-9, a-z (10..35), A-Z (10..35 for base <= 36; 36..61 for base > 36),
// '@' (62), and '_' (63).
func parseBashBaseInt(digits string, base int) (int64, bool) {
	if digits == "" || base < 2 || base > 64 {
		return 0, false
	}
	b := int64(base)
	var val int64
	for i := 0; i < len(digits); i++ {
		c := digits[i]
		var d int64
		switch {
		case c >= '0' && c <= '9':
			d = int64(c - '0')
		case c >= 'a' && c <= 'z':
			d = int64(c-'a') + 10
		case c >= 'A' && c <= 'Z':
			if base <= 36 {
				d = int64(c-'A') + 10
			} else {
				d = int64(c-'A') + 36
			}
		case c == '@':
			d = 62
		case c == '_':
			d = 63
		default:
			return 0, false
		}
		if d >= b {
			return 0, false
		}
		if val > (math.MaxInt64-d)/b {
			return 0, false
		}
		val = val*b + d
	}
	return val, true
}

func appendWordPart(posixBuf, winBuf *strings.Builder, part syntax.WordPart, src string, inDblQuote bool) {
	switch p := part.(type) {
	case *syntax.Lit:
		if inDblQuote {
			posixBuf.WriteString(unescapeDblQuoteLit(p.Value))
			winBuf.WriteString(stripPosixLineCont(p.Value))
		} else {
			posixBuf.WriteString(unescapeUnquotedLit(p.Value))
			winBuf.WriteString(stripPosixLineCont(p.Value))
		}
	case *syntax.SglQuoted:
		val := p.Value
		if p.Dollar {
			val = decodeAnsiCValue(val)
		}
		posixBuf.WriteString(val)
		winBuf.WriteString(val)
	case *syntax.DblQuoted:
		for _, inner := range p.Parts {
			appendWordPart(posixBuf, winBuf, inner, src, true)
		}
	case *syntax.ParamExp:
		text := renderParamExp(p)
		posixBuf.WriteString(text)
		winBuf.WriteString(text)
	default:
		raw := sliceNodeRaw(src, part)
		posixBuf.WriteString(raw)
		winBuf.WriteString(raw)
	}
}

func renderParamExp(p *syntax.ParamExp) string {
	if p.Param == nil {
		return "${}"
	}
	simple := p.Exp == nil && p.Slice == nil && p.Repl == nil && p.Index == nil &&
		!p.Excl && !p.Length && !p.Width && !p.IsSet && p.Names == 0 && len(p.Modifiers) == 0
	if simple {
		if p.Short {
			return "$" + p.Param.Value
		}
		return "${" + p.Param.Value + "}"
	}
	return "${" + p.Param.Value + "...}"
}

func unescapeUnquotedLit(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			if s[i+1] == '\n' {
				i += 2
				continue
			}
			if s[i+1] == '\r' && i+2 < len(s) && s[i+2] == '\n' {
				i += 3
				continue
			}
			out.WriteByte(s[i+1])
			i += 2
			continue
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func unescapeDblQuoteLit(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			next := s[i+1]
			if next == '\n' {
				i += 2
				continue
			}
			if next == '\r' && i+2 < len(s) && s[i+2] == '\n' {
				i += 3
				continue
			}
			if next == '$' || next == '`' || next == '"' || next == '\\' {
				out.WriteByte(next)
				i += 2
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func stripPosixLineCont(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '\\' && i+1 < len(s) {
			if s[i+1] == '\n' {
				i += 2
				continue
			}
			if s[i+1] == '\r' && i+2 < len(s) && s[i+2] == '\n' {
				i += 3
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String()
}

func sliceNodeRaw(src string, node syntax.Node) string {
	if node == nil {
		return ""
	}
	pos, end := node.Pos(), node.End()
	if !pos.IsValid() || !end.IsValid() || pos.IsRecovered() || end.IsRecovered() {
		return ""
	}
	startOff, endOff := pos.Offset(), end.Offset()
	if startOff > endOff || endOff > uint(len(src)) {
		return ""
	}
	return src[startOff:endOff]
}

func sliceCallRawFromFirstArg(src string, call *syntax.CallExpr) string {
	if call == nil || len(call.Args) == 0 {
		return ""
	}
	pos, end := call.Args[0].Pos(), call.End()
	if !pos.IsValid() || !end.IsValid() || pos.IsRecovered() || end.IsRecovered() {
		return ""
	}
	startOff, endOff := pos.Offset(), end.Offset()
	if startOff > endOff || endOff > uint(len(src)) {
		return ""
	}
	return src[startOff:endOff]
}

// decodeAnsiCValue decodes the body of a Bash/Zsh ANSI-C single-quoted string ($'...'),
// supporting single-char escapes, \xHH, \uHHHH, \UHHHHHHHH, \nnn octal, and \cX control chars.
// Matching Bash C-string semantics, decoding terminates output at the first NUL byte.
func decodeAnsiCValue(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '\\' || i+1 >= len(s) {
			out.WriteByte(s[i])
			i++
			continue
		}
		var nul bool
		i, nul = decodeAnsiCEscape(&out, s, i, false)
		if nul {
			break
		}
	}
	return out.String()
}

// decodeAnsiCSpan decodes an ANSI-C single-quoted span starting right after "$'" and
// returns the decoded value plus the index immediately following the closing quote.
func decodeAnsiCSpan(s string, start int) (string, int) {
	var out strings.Builder
	truncated := false
	for i := start; i < len(s); {
		if s[i] == '\'' {
			return out.String(), i + 1
		}
		if s[i] != '\\' || i+1 >= len(s) {
			if !truncated {
				out.WriteByte(s[i])
			}
			i++
			continue
		}
		var nul bool
		i, nul = decodeAnsiCEscape(&out, s, i, truncated)
		if nul {
			truncated = true
		}
	}
	return out.String(), len(s)
}

func decodeAnsiCEscape(out *strings.Builder, s string, i int, truncated bool) (int, bool) {
	writeByte := func(b byte) bool {
		if b == 0 {
			return true
		}
		if !truncated {
			out.WriteByte(b)
		}
		return false
	}
	writeRune := func(r rune) bool {
		if r == 0 {
			return true
		}
		if !truncated {
			out.WriteRune(r)
		}
		return false
	}

	esc := s[i+1]
	switch esc {
	case 'a':
		return i + 2, writeByte('\a')
	case 'b':
		return i + 2, writeByte('\b')
	case 'e', 'E':
		return i + 2, writeByte(0x1b)
	case 'f':
		return i + 2, writeByte('\f')
	case 'n':
		return i + 2, writeByte('\n')
	case 'r':
		return i + 2, writeByte('\r')
	case 't':
		return i + 2, writeByte('\t')
	case 'v':
		return i + 2, writeByte('\v')
	case '\\', '\'', '"', '?':
		return i + 2, writeByte(esc)
	case 'c':
		if i+2 < len(s) {
			ctrl := s[i+2]
			if ctrl == '?' {
				return i + 3, writeByte(0x7f)
			}
			if ctrl == '\\' && i+3 < len(s) && s[i+3] == '\\' {
				return i + 4, writeByte(0x1c)
			}
			return i + 3, writeByte(ctrl & 0x1f)
		}
		if !truncated {
			out.WriteString(`\c`)
		}
		return i + 2, false
	case 'x':
		end := min(i+4, len(s))
		hexDigits := takeHex(s[i+2 : end])
		if len(hexDigits) > 0 {
			if v, err := strconv.ParseUint(hexDigits, 16, 8); err == nil {
				return i + 2 + len(hexDigits), writeByte(byte(v))
			}
		}
		if !truncated {
			out.WriteString(`\x`)
		}
		return i + 2, false
	case 'u':
		end := min(i+6, len(s))
		hexDigits := takeHex(s[i+2 : end])
		if len(hexDigits) > 0 {
			if v, err := strconv.ParseUint(hexDigits, 16, 32); err == nil && utf8.ValidRune(rune(v)) {
				return i + 2 + len(hexDigits), writeRune(rune(v))
			}
		}
		if !truncated {
			out.WriteString(`\u`)
		}
		return i + 2, false
	case 'U':
		end := min(i+10, len(s))
		hexDigits := takeHex(s[i+2 : end])
		if len(hexDigits) > 0 {
			if v, err := strconv.ParseUint(hexDigits, 16, 32); err == nil && utf8.ValidRune(rune(v)) {
				return i + 2 + len(hexDigits), writeRune(rune(v))
			}
		}
		if !truncated {
			out.WriteString(`\U`)
		}
		return i + 2, false
	default:
		if esc >= '0' && esc <= '7' {
			end := min(i+4, len(s))
			octDigits := takeOctal(s[i+1 : end])
			if v, err := strconv.ParseUint(octDigits, 8, 16); err == nil {
				return i + 1 + len(octDigits), writeByte(byte(v))
			}
		}
		if !truncated {
			out.WriteByte('\\')
			out.WriteByte(esc)
		}
		return i + 2, false
	}
}

func takeHex(s string) string {
	n := 0
	for n < len(s) && isHexDigit(s[n]) {
		n++
	}
	return s[:n]
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func takeOctal(s string) string {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '7' {
		n++
	}
	return s[:n]
}

type byteRange struct {
	start int
	end   int
}

func isQuotedHeredocDelim(w *syntax.Word) bool {
	if w == nil {
		return false
	}
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.SglQuoted, *syntax.DblQuoted:
			return true
		case *syntax.Lit:
			if strings.ContainsRune(p.Value, '\\') {
				return true
			}
		}
	}
	return false
}

// stripQuotedHeredocBodies removes literal bodies of quoted heredocs (<<'EOF', <<"EOF", <<\EOF)
// from src using the parsed Bash AST so downstream Windows ambiguity checks never inspect
// literal heredoc data lines.
func stripQuotedHeredocBodies(file *syntax.File, src string) string {
	if file == nil {
		return src
	}
	var ranges []byteRange
	syntax.Walk(file, func(node syntax.Node) bool {
		r, ok := node.(*syntax.Redirect)
		if !ok {
			return true
		}
		if (r.Op == syntax.Hdoc || r.Op == syntax.DashHdoc) && isQuotedHeredocDelim(r.Word) && r.Hdoc != nil {
			pos, end := r.Hdoc.Pos(), r.Hdoc.End()
			if pos.IsValid() && end.IsValid() && !pos.IsRecovered() && !end.IsRecovered() {
				sOff, eOff := int(pos.Offset()), int(end.Offset())
				if 0 <= sOff && sOff < eOff && eOff <= len(src) {
					ranges = append(ranges, byteRange{start: sOff, end: eOff})
				}
			}
		}
		return true
	})
	if len(ranges) == 0 {
		return src
	}
	slices.SortFunc(ranges, func(a, b byteRange) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return a.end - b.end
	})
	var out strings.Builder
	out.Grow(len(src))
	cursor := 0
	for _, rng := range ranges {
		if rng.start < cursor {
			if rng.end > cursor {
				cursor = rng.end
			}
			continue
		}
		out.WriteString(src[cursor:rng.start])
		if strings.ContainsRune(src[rng.start:rng.end], '\n') {
			out.WriteByte('\n')
		}
		cursor = rng.end
	}
	out.WriteString(src[cursor:])
	return out.String()
}

// needsWindowsPassForAST reports whether a validly parsed Bash AST contains genuine
// Windows-vs-Bash quoting/continuation ambiguities outside quoted heredoc bodies:
//  1. PowerShell backtick-newline continuations (`\n or `\r\n)
//  2. Double-quoted Windows drive/root paths ending in \"
//  3. Unquoted Windows drive/root paths ending in \ before space/tab
func needsWindowsPassForAST(file *syntax.File, src string, effectiveSrc string) bool {
	if strings.Contains(effectiveSrc, "`\n") || strings.Contains(effectiveSrc, "`\r\n") {
		return true
	}
	if file == nil {
		return false
	}

	needed := false
	// quoteStack holds the active inDblQuote state at each AST nesting level;
	// entering CmdSubst/ProcSubst resets quoting context to unquoted.
	quoteStack := []bool{false}

	syntax.Walk(file, func(node syntax.Node) bool {
		if needed {
			return false
		}
		if node == nil {
			if len(quoteStack) > 1 {
				quoteStack = quoteStack[:len(quoteStack)-1]
			}
			return true
		}

		// Skip descending into quoted heredoc bodies.
		if r, ok := node.(*syntax.Redirect); ok {
			if (r.Op == syntax.Hdoc || r.Op == syntax.DashHdoc) && isQuotedHeredocDelim(r.Word) {
				return false
			}
		}

		inDbl := quoteStack[len(quoteStack)-1]
		nextInDbl := inDbl
		switch n := node.(type) {
		case *syntax.DblQuoted:
			nextInDbl = true
			raw := sliceNodeRaw(src, n)
			if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
				if hasDblQuotedWindowsPathBS(raw[1 : len(raw)-1]) {
					needed = true
					return false
				}
			}
		case *syntax.CmdSubst, *syntax.ProcSubst:
			nextInDbl = false
		case *syntax.Lit:
			if !inDbl && hasUnquotedWindowsPathBS(n.Value) {
				needed = true
				return false
			}
		}
		quoteStack = append(quoteStack, nextInDbl)
		return true
	})

	return needed
}

func hasDblQuotedWindowsPathBS(body string) bool {
	for i := 0; i < len(body); {
		if body[i] == '\\' && i+1 < len(body) {
			if body[i+1] == '"' && isQuotedWindowsPath(body[:i]) {
				return true
			}
			i += 2
			continue
		}
		i++
	}
	return false
}

func hasUnquotedWindowsPathBS(val string) bool {
	for i := 0; i+1 < len(val); i++ {
		if val[i] == '\\' && (val[i+1] == ' ' || val[i+1] == '\t') {
			if isUnquotedWindowsPathBeforeSpace(val[:i]) {
				return true
			}
		}
	}
	return false
}

func isUnquotedWindowsPathBeforeSpace(prefix string) bool {
	if isQuotedWindowsPath(prefix) {
		return true
	}
	if strings.HasPrefix(prefix, "-") {
		if colon := strings.IndexByte(prefix, ':'); colon > 1 {
			val := prefix[colon+1:]
			if val == "" {
				flag := strings.ToLower(prefix[:colon])
				return flag == "-path" || flag == "-literalpath"
			}
			return isQuotedWindowsPath(val)
		}
	}
	return false
}

func isWinDestructiveCall(args []decodedArg) bool {
	for _, a := range args {
		switch argExecutableBasename(a) {
		case "rd", "rmdir", "remove-item", "ri", "del":
			return true
		}
	}
	return false
}

func wordHasUnquotedRootBS(w *syntax.Word) bool {
	if w == nil {
		return false
	}
	for _, part := range w.Parts {
		lit, ok := part.(*syntax.Lit)
		if !ok {
			continue
		}
		if len(lit.Value) >= 2 && lit.Value[0] == '\\' && (lit.Value[1] == ' ' || lit.Value[1] == '\t') {
			return true
		}
	}
	return false
}
