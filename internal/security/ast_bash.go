package security

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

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
	w := &bashASTWalkState{st: st, src: src, depth: depth, quoteStack: []bool{false}}
	syntax.Walk(file, w.walkNode)
	return file, src, parseErr, w.blockedErr
}

type bashASTWalkState struct {
	st           *checkState
	src          string
	depth        int
	blockedErr   error
	isSubstStack []bool
	quoteStack   []bool
	substDepth   int
}

func (w *bashASTWalkState) walkNode(node syntax.Node) bool {
	if w.blockedErr != nil {
		return false
	}
	if node == nil {
		w.leaveNode()
		return true
	}
	inDbl, proceed := w.enterNode(node)
	if !proceed {
		return false
	}
	if berr := w.dispatchNode(node, inDbl); berr != nil {
		w.blockedErr = berr
		return false
	}
	return true
}

func (w *bashASTWalkState) leaveNode() {
	if len(w.isSubstStack) > 0 {
		if w.isSubstStack[len(w.isSubstStack)-1] {
			w.substDepth--
		}
		w.isSubstStack = w.isSubstStack[:len(w.isSubstStack)-1]
	}
	if len(w.quoteStack) > 1 {
		w.quoteStack = w.quoteStack[:len(w.quoteStack)-1]
	}
}

func (w *bashASTWalkState) enterNode(node syntax.Node) (bool, bool) {
	inDbl := w.quoteStack[len(w.quoteStack)-1]
	nextInDbl := inDbl
	isSubst := false
	switch node.(type) {
	case *syntax.DblQuoted:
		nextInDbl = true
	case *syntax.CmdSubst, *syntax.ProcSubst:
		nextInDbl = false
		isSubst = true
		w.substDepth++
		if w.depth+w.substDepth > maxParseDepth {
			w.blockedErr = fmt.Errorf("%w: command nesting depth exceeded limit (%d)", ErrBlockedCommand, maxParseDepth)
			return inDbl, false
		}
	}
	w.isSubstStack = append(w.isSubstStack, isSubst)
	w.quoteStack = append(w.quoteStack, nextInDbl)
	return inDbl, true
}

func (w *bashASTWalkState) dispatchNode(node syntax.Node, inDbl bool) error {
	switch n := node.(type) {
	case *syntax.CmdSubst:
		return w.checkCmdSubst(n, inDbl)
	case *syntax.FuncDecl:
		return checkFuncDeclForkBomb(n, w.src)
	case *syntax.TimeClause:
		return w.checkTimeClause(n)
	case *syntax.CallExpr:
		return w.checkCallExpr(n)
	}
	return nil
}

func (w *bashASTWalkState) checkCmdSubst(n *syntax.CmdSubst, inDbl bool) error {
	raw := sliceNodeRaw(w.src, n)
	if raw == "" {
		return nil
	}
	inner := cmdSubstInner(raw, n.Backquotes, inDbl)
	if inner == "" {
		return nil
	}
	return w.st.checkOuterCmdNestedQuotes(inner, w.depth+w.substDepth, false, modeWin)
}

func cmdSubstInner(raw string, backquotes, inDbl bool) string {
	if backquotes && len(raw) >= 2 && raw[0] == '`' && raw[len(raw)-1] == '`' {
		inner := raw[1 : len(raw)-1]
		if inDbl && strings.Contains(inner, `\"`) {
			inner = unescapeDblQuoteLit(inner)
		}
		return inner
	}
	if len(raw) >= 3 && strings.HasPrefix(raw, "$(") && raw[len(raw)-1] == ')' {
		return raw[2 : len(raw)-1]
	}
	return ""
}

func (w *bashASTWalkState) checkTimeClause(n *syntax.TimeClause) error {
	// mvdan.cc/sh/v3 timeClause consumes only `-p`; flags such as `time -po /tmp/t reboot`
	// appear as a CallExpr whose first arg starts with `-`.
	if n.Stmt == nil {
		return nil
	}
	call, ok := n.Stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return nil
	}
	args := decodeCallArgs(call, w.src)
	if !strings.HasPrefix(args[0].posix, "-") {
		return nil
	}
	fullArgs := make([]decodedArg, 0, len(args)+1)
	fullArgs = append(fullArgs, decodedArg{posix: "time", win: "time", raw: "time"})
	fullArgs = append(fullArgs, args...)
	rawLine := "time " + sliceCallRawFromFirstArg(w.src, call)
	return w.st.checkCallArgs(fullArgs, w.depth+w.substDepth, rawLine, modeFull)
}

func (w *bashASTWalkState) checkCallExpr(n *syntax.CallExpr) error {
	if len(n.Args) == 0 {
		return nil
	}
	args := decodeCallArgs(n, w.src)
	hasUnquotedWinPath := slices.ContainsFunc(args, func(arg decodedArg) bool {
		return hasUnquotedWindowsPathBS(arg.raw)
	})
	if !hasUnquotedWinPath && isWinDestructiveCall(args) {
		hasUnquotedWinPath = slices.ContainsFunc(n.Args[1:], wordHasUnquotedRootBS)
	}
	rawCall := sliceCallRawFromFirstArg(w.src, n)
	if berr := w.st.checkCallArgs(args, w.depth+w.substDepth, rawCall, modeFull); berr != nil {
		return berr
	}
	if hasUnquotedWinPath && rawCall != "" {
		return w.st.checkWindowsSegment(rawCall, w.depth+w.substDepth, false, modeWin)
	}
	return nil
}

func decodeCallArgs(call *syntax.CallExpr, src string) []decodedArg {
	args := make([]decodedArg, len(call.Args))
	for i, word := range call.Args {
		args[i] = decodeWord(word, src)
	}
	return args
}

func parseBashAST(cmd string) (*syntax.File, string, error) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(cmd), "")
	if err == nil {
		return file, cmd, nil
	}

	base := cmd
	if rewritten, ok := rewriteBashParserQuirks(cmd); ok {
		if f2, ok2 := tryParseVariant(rewritten, syntax.LangBash); ok2 {
			return f2, rewritten, nil
		}
		base = rewritten
	}

	if f, src, ok := tryRewriteBothParse(cmd, base, func(s string) (string, bool) {
		return rewriteNonArithNestedSubshells(s, false)
	}); ok {
		return f, src, nil
	}

	// LangPOSIX handles nested subshells `((echo 1); (...))` without committing to ArithmCmd.
	if f, ok := tryParseVariant(cmd, syntax.LangPOSIX); ok {
		return f, cmd, nil
	}
	// LangZsh handles Zsh-style forms such as `for x { ... }` and `echo a=(1)`.
	if f, ok := tryParseVariant(cmd, syntax.LangZsh); ok {
		return f, cmd, nil
	}

	// Parse-error fallback: rewrite non-for `((...))` (which GNU Bash evaluates at runtime
	// as non-fatal arithmetic errors) into `( (...))` so LangBash can parse the rest of the script.
	if f, src, ok := tryRewriteBothParse(cmd, base, func(s string) (string, bool) {
		return rewriteNonArithNestedSubshells(s, true)
	}); ok {
		return f, src, nil
	}

	// Second fallback for malformed arithmetic commands containing non-command parens such as
	// `(( 1 + (2) 3 ))`: replace with `( true <preserved substitutions> )` so LangBash parses trailing code.
	if f, src, ok := tryRewriteBothParse(cmd, base, neutralizeNonForArithmCmds); ok {
		return f, src, nil
	}

	// Recover partial AST for commands preceding a trailing syntax error (e.g. `reboot; (`).
	// Return the original parse error so the Windows/malformed fallback pass also runs.
	partial, _ := syntax.NewParser(
		syntax.Variant(syntax.LangBash),
		syntax.RecoverErrors(16),
	).Parse(strings.NewReader(cmd), "")
	return partial, cmd, err
}

func tryParseVariant(src string, lang syntax.LangVariant) (*syntax.File, bool) {
	file, err := syntax.NewParser(syntax.Variant(lang)).Parse(strings.NewReader(src), "")
	if err != nil {
		return nil, false
	}
	return file, true
}

func tryRewriteParse(src string, rewrite func(string) (string, bool)) (*syntax.File, string, bool) {
	rewritten, ok := rewrite(src)
	if !ok {
		return nil, "", false
	}
	file, parsed := tryParseVariant(rewritten, syntax.LangBash)
	if !parsed {
		return nil, "", false
	}
	return file, rewritten, true
}

func tryRewriteBothParse(cmd, base string, rewrite func(string) (string, bool)) (*syntax.File, string, bool) {
	if file, src, ok := tryRewriteParse(base, rewrite); ok {
		return file, src, true
	}
	if base != cmd {
		return tryRewriteParse(cmd, rewrite)
	}
	return nil, "", false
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
