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
