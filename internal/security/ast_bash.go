package security

import (
	"fmt"
	"regexp"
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
