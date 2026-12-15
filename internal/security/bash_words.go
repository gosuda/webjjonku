package security

import (
	"fmt"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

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
