package secretshield_test

import (
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/secretshield"
)

func TestTruncatedPEMAndDynamicSecretMasking(t *testing.T) {
	// Truncated PEM private key (header + valid base64 body without END footer).
	pemBody := "-----BEGIN OPENSSH PRIVATE KEY-----\n" + strings.Repeat("b3BlbnNzaC1rZXktdjEA", 3) + "\n" + strings.Repeat("QUFBQUFBQUFBQUFBQUFB", 3) + "=="
	masked, count := secretshield.MaskString("leaked:\n" + pemBody + "\nnext=ok")
	if count < 1 {
		t.Fatalf("expected truncated PEM redaction, got count=%d out=%q", count, masked)
	}
	if strings.Contains(masked, "b3BlbnNzaC1rZXktdjEA") {
		t.Fatalf("truncated PEM body leaked: %q", masked)
	}
	if !strings.Contains(masked, "next=ok") {
		t.Fatalf("trailing safe text lost: %q", masked)
	}

	// New WebJjonku key prefixes (wjm_, wjb_, wjk_) must all be redacted.
	for _, prefix := range []string{"wjm_", "wjb_", "wjk_"} {
		tok := prefix + strings.Repeat("AbCd1234", 4)
		out, n := secretshield.MaskString("url=https://example.com/m/" + tok + "/mcp")
		if n < 1 || strings.Contains(out, tok) {
			t.Fatalf("prefix %s not masked: n=%d out=%q", prefix, n, out)
		}
	}

	// Dynamic user static key registration and cleanup.
	customKey := "my-custom-static-secret-key-2026-xyz"
	secretshield.RegisterDynamicSecret(customKey)
	defer secretshield.UnregisterDynamicSecret(customKey)

	out, n := secretshield.MaskString("header: " + customKey + " end")
	if n < 1 || strings.Contains(out, customKey) {
		t.Fatalf("dynamic secret not masked: n=%d out=%q", n, out)
	}

	secretshield.UnregisterDynamicSecret(customKey)
	outAfter, nAfter := secretshield.MaskString("plain: " + customKey)
	if nAfter != 0 || !strings.Contains(outAfter, customKey) {
		t.Fatalf("dynamic secret remained active after unregister: n=%d out=%q", nAfter, outAfter)
	}
}
