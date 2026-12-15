package security

import (
	"math"
	"strconv"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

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
		return evalUnaryConstArith(e, src, depth)
	case *syntax.BinaryArithm:
		return evalBinaryConstArith(e, src, depth)
	default:
		return 0, false
	}
}

func evalUnaryConstArith(e *syntax.UnaryArithm, src string, depth int) (int64, bool) {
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
}

func evalBinaryConstArith(e *syntax.BinaryArithm, src string, depth int) (int64, bool) {
	if e.Op == syntax.TernQuest {
		return evalTernaryConstArith(e, src, depth)
	}
	lv, lok := evalConstArith(e.X, src, depth+1)
	rv, rok := evalConstArith(e.Y, src, depth+1)
	if !lok || !rok {
		return 0, false
	}
	if v, ok, handled := applyArithmeticOp(e.Op, lv, rv); handled {
		return v, ok
	}
	if v, ok, handled := applyBitwiseOp(e.Op, lv, rv); handled {
		return v, ok
	}
	v, ok, handled := applyCompareOp(e.Op, lv, rv)
	if handled {
		return v, ok
	}
	return 0, false
}

func evalTernaryConstArith(e *syntax.BinaryArithm, src string, depth int) (int64, bool) {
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

func applyArithmeticOp(op syntax.BinAritOperator, lv, rv int64) (int64, bool, bool) {
	switch op {
	case syntax.Add:
		return lv + rv, true, true
	case syntax.Sub:
		return lv - rv, true, true
	case syntax.Mul:
		return lv * rv, true, true
	case syntax.Quo:
		if rv == 0 {
			return 0, false, true
		}
		return lv / rv, true, true
	case syntax.Rem:
		if rv == 0 {
			return 0, false, true
		}
		return lv % rv, true, true
	case syntax.Pow:
		if rv < 0 || rv > 30 {
			return 0, false, true
		}
		res := int64(1)
		for range rv {
			res *= lv
		}
		return res, true, true
	default:
		return 0, false, false
	}
}

func applyBitwiseOp(op syntax.BinAritOperator, lv, rv int64) (int64, bool, bool) {
	switch op {
	case syntax.And:
		return lv & rv, true, true
	case syntax.Or:
		return lv | rv, true, true
	case syntax.Xor:
		return lv ^ rv, true, true
	case syntax.Shl:
		if rv < 0 || rv >= 63 {
			return 0, false, true
		}
		return lv << uint(rv), true, true
	case syntax.Shr:
		if rv < 0 || rv >= 63 {
			return 0, false, true
		}
		return lv >> uint(rv), true, true
	default:
		return 0, false, false
	}
}

func applyCompareOp(op syntax.BinAritOperator, lv, rv int64) (int64, bool, bool) {
	switch op {
	case syntax.Eql:
		return boolToInt64(lv == rv), true, true
	case syntax.Neq:
		return boolToInt64(lv != rv), true, true
	case syntax.Lss:
		return boolToInt64(lv < rv), true, true
	case syntax.Leq:
		return boolToInt64(lv <= rv), true, true
	case syntax.Gtr:
		return boolToInt64(lv > rv), true, true
	case syntax.Geq:
		return boolToInt64(lv >= rv), true, true
	case syntax.AndArit:
		return boolToInt64(lv != 0 && rv != 0), true, true
	case syntax.OrArit:
		return boolToInt64(lv != 0 || rv != 0), true, true
	case syntax.Comma:
		return rv, true, true
	default:
		return 0, false, false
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
		d, ok := bashBaseDigitValue(c, base)
		if !ok {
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

func bashBaseDigitValue(c byte, base int) (int64, bool) {
	switch {
	case c >= '0' && c <= '9':
		return int64(c - '0'), true
	case c >= 'a' && c <= 'z':
		return int64(c-'a') + 10, true
	case c >= 'A' && c <= 'Z':
		if base <= 36 {
			return int64(c-'A') + 10, true
		}
		return int64(c-'A') + 36, true
	case c == '@':
		return 62, true
	case c == '_':
		return 63, true
	default:
		return 0, false
	}
}
