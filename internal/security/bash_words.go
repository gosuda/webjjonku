package security

import (
	"fmt"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

func checkFuncDeclForkBomb(fd *syntax.FuncDecl, src string) error {
	if fd == nil || fd.Body == nil {
		return nil
	}
	names := forkBombNames(fd)
	if len(names) == 0 {
		return nil
	}
	state := &checkForkBombState{names: names, src: src}
	syntax.Walk(fd.Body, state.visit)
	if state.foundBomb {
		return fmt.Errorf("%w: fork bomb pattern detected", ErrBlockedCommand)
	}
	return nil
}

func forkBombNames(fd *syntax.FuncDecl) map[string]bool {
	names := make(map[string]bool, 2)
	if fd.Name != nil && fd.Name.Value != "" {
		names[fd.Name.Value] = true
	}
	for _, n := range fd.Names {
		if n != nil && n.Value != "" {
			names[n.Value] = true
		}
	}
	return names
}

type checkForkBombState struct {
	names          map[string]bool
	src            string
	bgStack        []bool
	bgDepth        int
	bgSelfCalls    int
	totalSelfCalls int
	foundBomb      bool
}

func (s *checkForkBombState) visit(node syntax.Node) bool {
	if s.foundBomb {
		return false
	}
	if node == nil {
		s.popBackground()
		return true
	}
	isBg := false
	if st, ok := node.(*syntax.Stmt); ok && st.Background {
		isBg = true
		s.bgDepth++
	}
	s.bgStack = append(s.bgStack, isBg)
	switch n := node.(type) {
	case *syntax.BinaryCmd:
		if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
			if countPipelineSelfCalls(n, s.names, s.src) >= 2 {
				s.foundBomb = true
			}
		}
	case *syntax.CallExpr:
		s.noteSelfCall(n)
	}
	return !s.foundBomb
}

func (s *checkForkBombState) popBackground() {
	if len(s.bgStack) == 0 {
		return
	}
	if s.bgStack[len(s.bgStack)-1] {
		s.bgDepth--
	}
	s.bgStack = s.bgStack[:len(s.bgStack)-1]
}

func (s *checkForkBombState) noteSelfCall(call *syntax.CallExpr) {
	if !isDirectSelfCall(call, s.names, s.src) {
		return
	}
	s.totalSelfCalls++
	if s.bgDepth > 0 {
		s.bgSelfCalls++
	}
	if s.bgSelfCalls >= 1 && s.totalSelfCalls >= 2 {
		s.foundBomb = true
	}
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
		next, ok := unwrapSelfCall(cur)
		if !ok {
			return false
		}
		cur = next
	}
	return false
}

func unwrapSelfCall(cur []decodedArg) ([]decodedArg, bool) {
	switch argExecutableBasename(cur[0]) {
	case "command":
		next, lookupOnly := skipCommandFlags(cur, 1)
		if lookupOnly {
			return nil, false
		}
		return cur[next:], true
	case "builtin", "nohup":
		next := 1
		if next < len(cur) && cur[next].posix == "--" {
			next++
		}
		return cur[next:], true
	case "exec":
		next := skipWrapperFlags(cur, execValueFlags, false)
		return cur[next:], true
	case "time":
		next := skipWrapperFlags(cur, timeValueFlags, false)
		return cur[next:], true
	default:
		return nil, false
	}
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

type expandRMWordState struct {
	src   string
	depth int
	cands []string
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
	state := &expandRMWordState{src: src, depth: depth, cands: []string{""}}
	for _, part := range w.Parts {
		state.appendPart(part, false)
	}
	return state.cands
}

func (s *expandRMWordState) appendPart(part syntax.WordPart, inDblQuote bool) {
	switch p := part.(type) {
	case *syntax.DblQuoted:
		for _, inner := range p.Parts {
			s.appendPart(inner, true)
		}
	case *syntax.ParamExp:
		s.appendParamExp(p)
	default:
		var pb, wb strings.Builder
		appendWordPart(&pb, &wb, part, s.src, inDblQuote)
		s.appendSegment(pb.String())
	}
}

func (s *expandRMWordState) appendParamExp(p *syntax.ParamExp) {
	if !paramExpHasRMModifier(p) {
		s.appendSegment(renderParamExp(p))
		return
	}
	branches := paramExpTargetBranches(p, s.src, s.depth)
	if len(branches) == 0 {
		return
	}
	s.appendBranches(branches)
}

func (s *expandRMWordState) appendSegment(seg string) {
	for i := range s.cands {
		s.cands[i] += seg
	}
}

func (s *expandRMWordState) appendBranches(branches []string) {
	next := make([]string, 0, min(len(s.cands)*len(branches), maxRMWordCandidates))
	for _, base := range s.cands {
		for _, br := range branches {
			if len(next) >= maxRMWordCandidates {
				break
			}
			next = append(next, base+br)
		}
	}
	s.cands = next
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
		return paramExpSliceBranches(p, src, varRef, indexMatches)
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
	baseRef := varRef
	if !indexMatches {
		baseRef = renderParamExp(p)
	}
	return paramExpExpBranches(p, src, depth, baseRef)
}

func paramExpSliceBranches(p *syntax.ParamExp, src string, varRef string, indexMatches bool) []string {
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
		if homeSliceMatches(p, paramSliceBounds{lenVal: lenVal, lenOK: lenOK, offVal: offVal, offOK: offOK}) {
			return []string{varRef, "/"}
		}
		return []string{varRef}
	}
	return []string{renderParamExp(p)}
}

type paramSliceBounds struct {
	lenVal int64
	lenOK  bool
	offVal int64
	offOK  bool
}

func homeSliceMatches(p *syntax.ParamExp, b paramSliceBounds) bool {
	return p.Param.Value == "HOME" && p.Slice.Length != nil && (!b.offOK || b.offVal == 0) && (!b.lenOK || b.lenVal == 1)
}

func paramExpExpBranches(p *syntax.ParamExp, src string, depth int, baseRef string) []string {
	switch p.Exp.Op {
	case syntax.DefaultUnset, syntax.DefaultUnsetOrNull, syntax.AssignUnset, syntax.AssignUnsetOrNull:
		return defaultTargetBranches(p, src, depth, baseRef)
	case syntax.ErrorUnset, syntax.ErrorUnsetOrNull:
		// If unset/null the shell aborts before invoking rm; only the set value executes.
		return []string{baseRef}
	case syntax.AlternateUnset, syntax.AlternateUnsetOrNull:
		return alternateTargetBranches(p, src, depth)
	case syntax.RemSmallSuffix, syntax.RemLargeSuffix, syntax.RemSmallPrefix, syntax.RemLargePrefix,
		syntax.LowerFirst, syntax.LowerAll, syntax.UpperFirst, syntax.UpperAll:
		// Non-matching trims or case modifications can leave $HOME unchanged (or equivalent on case-insensitive FS).
		return []string{baseRef}
	case syntax.OtherParamOps:
		return otherOpTargetBranches(p, src, depth, baseRef)
	default:
		return []string{renderParamExp(p)}
	}
}

func defaultTargetBranches(p *syntax.ParamExp, src string, depth int, baseRef string) []string {
	out := []string{baseRef}
	for _, wb := range expWordBranches(p.Exp.Word, src, depth) {
		if wb != baseRef {
			out = append(out, wb)
		}
	}
	return out
}

func alternateTargetBranches(p *syntax.ParamExp, src string, depth int) []string {
	out := expWordBranches(p.Exp.Word, src, depth)
	if !slices.Contains(out, "") {
		out = append(out, "")
	}
	return out
}

func otherOpTargetBranches(p *syntax.ParamExp, src string, depth int, baseRef string) []string {
	if p.Exp.Word != nil && isOtherOpWord(expWordBranches(p.Exp.Word, src, depth)) {
		return []string{baseRef}
	}
	return []string{renderParamExp(p)}
}

func isOtherOpWord(ops []string) bool {
	if len(ops) != 1 {
		return false
	}
	switch ops[0] {
	case "u", "U", "L", "E", "P":
		return true
	}
	return false
}

func expWordBranches(w *syntax.Word, src string, depth int) []string {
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
