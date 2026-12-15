package secretshield

import (
	"strings"
)

// findTruncatedPEMEnd scans contiguous PEM header/base64 body lines after a
// -----BEGIN ... PRIVATE KEY----- header when no matching END marker is present
// (for example after partial read_file ranges or token-budget truncation).
// Returns the byte length into rest to redact, or 0 if no real key body follows.
func findTruncatedPEMEnd(rest string) int {
	pos := 0
	// Advance past optional line ending immediately after BEGIN header.
	if strings.HasPrefix(rest, "\r\n") {
		pos = 2
	} else if strings.HasPrefix(rest, "\n") {
		pos = 1
	} else {
		return 0
	}

	b64Chars := 0
	lastKeyEnd := 0
	for pos < len(rest) {
		nl := strings.IndexByte(rest[pos:], '\n')
		var line string
		var nextPos int
		if nl < 0 {
			line = rest[pos:]
			nextPos = len(rest)
		} else {
			line = rest[pos : pos+nl]
			nextPos = pos + nl + 1
		}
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
		if b64Chars == 0 && (strings.HasPrefix(trimmed, "Proc-Type:") || strings.HasPrefix(trimmed, "DEK-Info:")) {
			lastKeyEnd = pos + len(strings.TrimRight(line, "\r"))
			pos = nextPos
			continue
		}
		// Strip optional display prefixes like "12:" from read_file line-numbered output.
		candidate := trimmed
		if colon := strings.IndexByte(candidate, ':'); colon > 0 && colon <= 8 {
			allDigits := true
			for i := 0; i < colon; i++ {
				if candidate[i] < '0' || candidate[i] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				candidate = strings.TrimSpace(candidate[colon+1:])
			}
		}
		if isPEMBase64Line(candidate) {
			b64Chars += len(candidate)
			lastKeyEnd = pos + len(strings.TrimRight(line, "\r"))
			pos = nextPos
			continue
		}
		break
	}
	if b64Chars < 16 {
		return 0
	}
	return lastKeyEnd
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
