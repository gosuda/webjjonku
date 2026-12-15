package secretshield

import (
	"strings"
)

// findTruncatedPEMEnd scans contiguous PEM header/base64 body lines after a
// -----BEGIN ... PRIVATE KEY----- header when no matching END marker is present
// (for example after partial read_file ranges or token-budget truncation).
// Returns the byte length into rest to redact, or 0 if no real key body follows.
func findTruncatedPEMEnd(rest string) int {
	pos, ok := pemBodyStart(rest)
	if !ok {
		return 0
	}

	b64Chars := 0
	lastKeyEnd := 0
	for pos < len(rest) {
		line, nextPos := nextPEMLine(rest, pos)
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			if b64Chars > 0 {
				break
			}
			pos = nextPos
			continue
		}
		if strings.HasPrefix(trimmed, "-----BEGIN ") || strings.HasPrefix(trimmed, "-----END ") {
			break
		}
		// Allow PEM armor headers like "Proc-Type: 4,ENCRYPTED" or "DEK-Info: ..."
		if b64Chars == 0 && isPEMArmorHeader(trimmed) {
			lastKeyEnd = pos + len(strings.TrimRight(line, "\r"))
			pos = nextPos
			continue
		}
		// Strip optional display prefixes like "12:" from read_file line-numbered output.
		candidate := stripNumericPrefix(trimmed)
		if !isPEMBase64Line(candidate) {
			break
		}
		b64Chars += len(candidate)
		lastKeyEnd = pos + len(strings.TrimRight(line, "\r"))
		pos = nextPos
	}
	if b64Chars < 16 {
		return 0
	}
	return lastKeyEnd
}

func pemBodyStart(rest string) (int, bool) {
	if strings.HasPrefix(rest, "\r\n") {
		return 2, true
	}
	if strings.HasPrefix(rest, "\n") {
		return 1, true
	}
	return 0, false
}

func nextPEMLine(rest string, pos int) (string, int) {
	nl := strings.IndexByte(rest[pos:], '\n')
	if nl < 0 {
		return rest[pos:], len(rest)
	}
	return rest[pos : pos+nl], pos + nl + 1
}

func isPEMArmorHeader(trimmed string) bool {
	return strings.HasPrefix(trimmed, "Proc-Type:") || strings.HasPrefix(trimmed, "DEK-Info:")
}

func stripNumericPrefix(trimmed string) string {
	if colon := strings.IndexByte(trimmed, ':'); colon > 0 && colon <= 8 {
		allDigits := true
		for i := range colon {
			if trimmed[i] < '0' || trimmed[i] > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			return strings.TrimSpace(trimmed[colon+1:])
		}
	}
	return trimmed
}

func isPEMBase64Line(s string) bool {
	if len(s) < 4 {
		return false
	}
	trimmed := strings.TrimRight(s, "=")
	if len(s)-len(trimmed) > 2 || len(trimmed) == 0 {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '/' {
			continue
		}
		return false
	}
	return true
}
