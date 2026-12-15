package secretshield_test

import (
	"errors"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/secretshield"
)

func TestVaultReversibleRoundTripStabilityAndIdempotency(t *testing.T) {
	t.Parallel()

	v := secretshield.NewVault()
	gh1 := "ghp_" + strings.Repeat("A1b2", 9)
	gh2 := "ghp_" + strings.Repeat("C3d4", 9)
	dbPass := "realProdPassword99"

	line1 := "GITHUB_TOKEN=" + gh1 + "\nBACKUP_TOKEN=" + gh2 + "\nDB_PASSWORD=" + dbPass + "\n"
	masked1, n1 := v.MaskString(line1)
	if n1 != 3 {
		t.Fatalf("MaskString count = %d, want 3 (masked=%q)", n1, masked1)
	}
	for _, raw := range []string{gh1, gh2, dbPass} {
		if strings.Contains(masked1, raw) {
			t.Fatalf("Vault.MaskString leaked raw secret %q in %q", raw, masked1)
		}
	}
	if !strings.Contains(masked1, "{{secret:builtin1:1}}") ||
		!strings.Contains(masked1, "{{secret:builtin1:2}}") ||
		!strings.Contains(masked1, "{{secret:builtin14:1}}") {
		t.Fatalf("unexpected placeholder allocation: %q", masked1)
	}

	// Idempotency: re-masking already masked text emits zero changes.
	maskedAgain, n2 := v.MaskString(masked1)
	if n2 != 0 || maskedAgain != masked1 {
		t.Fatalf("Vault.MaskString not idempotent: n=%d, got=%q", n2, maskedAgain)
	}

	// Stability + context-free re-masking: previously vaulted secret copied into plain text
	// still re-masks to its exact existing placeholder.
	copied, n3 := v.MaskString("plain_note = " + dbPass)
	if n3 != 1 || copied != "plain_note = {{secret:builtin14:1}}" {
		t.Fatalf("context-free re-masking failed: n=%d, got=%q", n3, copied)
	}

	// Strict unmask restores exact original bytes in a single pass.
	restored, err := v.UnmaskStrict(masked1)
	if err != nil {
		t.Fatalf("UnmaskStrict failed: %v", err)
	}
	if restored != line1 {
		t.Fatalf("UnmaskStrict mismatch:\ngot:  %q\nwant: %q", restored, line1)
	}
}

func TestVaultUnmaskStrictFailsClosedOnUnknownGrammarAndIgnoresOtherTemplates(t *testing.T) {
	t.Parallel()

	v := secretshield.NewVault()

	// Unknown placeholder matching masker grammar MUST fail closed.
	for _, bad := range []string{
		"KEY={{secret:builtin0:99}}",
		"KEY={{secret:AWS_API_KEY}}",
		"KEY={{secret:pattern0:1}}",
	} {
		if _, err := v.UnmaskStrict(bad); !errors.Is(err, secretshield.ErrUnknownPlaceholder) {
			t.Fatalf("expected ErrUnknownPlaceholder for %q, got %v", bad, err)
		}
	}

	// Ordinary templates that do NOT match masker grammar pass through unchanged.
	benign := "tpl={{secret:example}} other={{my_var}} literal={{secret}}"
	got, err := v.UnmaskStrict(benign)
	if err != nil || got != benign {
		t.Fatalf("benign templates altered or rejected: got=%q err=%v", got, err)
	}
}

func TestVaultKeepsPEMAndLiveDynamicAuthKeysNonReversible(t *testing.T) {
	t.Parallel()

	v := secretshield.NewVault()

	pemKey := "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA1234567890abcdef\n-----END RSA PRIVATE KEY-----"
	maskedPEM, n := v.MaskString(pemKey)
	if n != 1 || maskedPEM != "[REDACTED: private key]" {
		t.Fatalf("PEM should remain non-reversible [REDACTED: private key], got (%q, %d)", maskedPEM, n)
	}

	liveKey := "wjm_liveHubRuntimeSecretKey0123456789"
	secretshield.RegisterDynamicSecret(liveKey)
	defer secretshield.UnregisterDynamicSecret(liveKey)

	maskedLive, nLive := v.MaskString("url=https://host/m/" + liveKey + "/mcp")
	if nLive != 1 || strings.Contains(maskedLive, liveKey) || strings.Contains(maskedLive, "{{secret:") {
		t.Fatalf("live dynamic Hub key must stay non-reversible, got (%q, %d)", maskedLive, nLive)
	}
}

func TestVaultMaskJSONValueURLAndSecretKeys(t *testing.T) {
	t.Parallel()

	v := secretshield.NewVault()
	in := map[string]any{
		"db_secret": "https://alice:hunter2secret@example.com/db",
		"password":  "opaquePasswordValue123",
		"safe":      "hello",
	}
	masked, count := v.MaskJSONValue(in)
	if count != 2 {
		t.Fatalf("count = %d, want 2", count)
	}
	m := masked.(map[string]any)
	if m["db_secret"] != "https://{{secret:builtin11:1}}@example.com/db" {
		t.Fatalf("db_secret = %q", m["db_secret"])
	}
	if m["password"] != "{{secret:builtin14:1}}" {
		t.Fatalf("password = %q", m["password"])
	}
	if m["safe"] != "hello" {
		t.Fatalf("safe = %q", m["safe"])
	}
	// Idempotent second pass on JSON.
	masked2, count2 := v.MaskJSONValue(masked)
	if count2 != 0 {
		t.Fatalf("second MaskJSONValue count = %d, want 0 (%#v)", count2, masked2)
	}

	// Idempotent second pass on setting line containing credentialed URL.
	urlLine := `DATABASE_URL="https://alice:hunter2secret@example.com/db"`
	u1, un1 := v.MaskString(urlLine)
	if un1 != 1 || u1 != `DATABASE_URL="https://{{secret:builtin11:1}}@example.com/db"` {
		t.Fatalf("urlLine pass 1 = (%q, %d)", u1, un1)
	}
	if u2, un2 := v.MaskString(u1); un2 != 0 || u2 != u1 {
		t.Fatalf("urlLine pass 2 not idempotent: (%q, %d)", u2, un2)
	}
}

func TestSecretShieldSkipsCodeExprsAndTestMockSlugsButKeepsRealSecrets(t *testing.T) {
	t.Parallel()

	// Source code assignments and test mock fixtures MUST NOT be over-masked.
	cleanLines := []string{
		`	token = s.lease.token`,
		`	secret := cfg.Auth.Secret`,
		`	api_key = getAPIKey(ctx)`,
		`	password = &cfg.Password`,
		`	token: string`,
		`	"access_token": "cli-test-token",`,
		`	"api_key": "mock-access-token",`,
		`	"client_secret": "fake_secret_value_1",`,
	}
	for _, line := range cleanLines {
		masked, n := secretshield.MaskString(line)
		if n != 0 || masked != line {
			t.Fatalf("false positive on code/mock line %q: got (%q, %d)", line, masked, n)
		}
	}

	// Real secrets and high-confidence prefixes MUST STILL be strictly masked.
	ghTok := "ghp_" + strings.Repeat("1234abcd", 4) + "wxyz1234"
	stripeTok := "sk_" + "test_" + strings.Repeat("9aB2", 6)
	mustMask := []struct {
		line   string
		secret string
	}{
		{`DB_PASSWORD=realProdPassword99`, `realProdPassword99`},
		{`"CLIENT_SECRET": "opaque_secret_val_42",`, `opaque_secret_val_42`},
		{`token := "realHardcodedSecret99"`, `realHardcodedSecret99`},
		{`"access_token": "` + ghTok + `"`, ghTok},
		{`STRIPE_KEY="` + stripeTok + `"`, stripeTok},
		{`API_KEY="test_a1b2c3d4e5f6g7h8"`, `test_a1b2c3d4e5f6g7h8`},
	}
	v := secretshield.NewVault()
	for _, tc := range mustMask {
		masked, n := v.MaskString(tc.line)
		if n == 0 || strings.Contains(masked, tc.secret) {
			t.Fatalf("failed to mask real secret in %q: got (%q, %d)", tc.line, masked, n)
		}
	}
}

func TestSecretShieldCodeAssignmentsPathContextAndNoVaultPoisoning(t *testing.T) {
	t.Parallel()

	// 1. Bare Go/TS variable assignments (even without file headers) must NOT be masked.
	untypedCodeLines := []string{
		"\tcfg.Relay.Token = envTok",
		"\ttoken = initialToken",
		"\tapiKey = loaded_secret_key",
		"169:\t\tcfg.Relay.Token = envTok",
		"+169:\t\ttoken = initialToken",
	}
	v := secretshield.NewVault()
	requireUnmaskedCodeLines(t, v, untypedCodeLines)

	// 2. Quoted-string source code sections ([path.go#TAG], MaskStringForPath) skip unquoted RHS
	//    while still masking quoted literals and high-confidence tokens.
	requireGoSectionMasking(t, v)

	// 3. After switching to a .env section in the same output, unquoted secrets ARE masked.
	requireMixedSectionMasking(t, v)

	// 4. Low-entropy pure-alpha setting words masked in .env must NOT poison global Vault rescan
	//    for unrelated code identifiers in subsequent outputs.
	requireNoVaultPoisoning(t)
}

func requireUnmaskedCodeLines(t *testing.T, v *secretshield.Vault, lines []string) {
	t.Helper()

	for _, line := range lines {
		masked, n := v.MaskString(line)
		if n != 0 || masked != line {
			t.Fatalf("false positive on code assignment %q: got (%q, %d)", line, masked, n)
		}
	}
}

func requireGoSectionMasking(t *testing.T, v *secretshield.Vault) {
	t.Helper()

	goBlock := "[internal/cli/root.go#4A12]\n168:\tcfg.Relay.Token = envTok\n169:\ttoken = rawvar\n170:\tsecret = \"realHardcodedSecret99\"\n"
	maskedGo, nGo := v.MaskString(goBlock)
	if nGo != 1 || !strings.Contains(maskedGo, "cfg.Relay.Token = envTok") || !strings.Contains(maskedGo, "token = rawvar") || strings.Contains(maskedGo, "realHardcodedSecret99") {
		t.Fatalf("unexpected .go section masking (n=%d):\n%s", nGo, maskedGo)
	}
	if m, n := v.MaskStringForPath("internal/relay/client.go", "\ttoken = mytokenvar"); n != 0 || m != "\ttoken = mytokenvar" {
		t.Fatalf("MaskStringForPath(.go) false positive: (%q, %d)", m, n)
	}
}

func requireMixedSectionMasking(t *testing.T, v *secretshield.Vault) {
	t.Helper()

	mixed := "[app.go#1111]\n1:\ttoken = localToken\n[.env#2222]\n1:API_TOKEN=superSecretEnvVal99\n"
	maskedMixed, nMixed := v.MaskString(mixed)
	if nMixed != 1 || !strings.Contains(maskedMixed, "token = localToken") || strings.Contains(maskedMixed, "superSecretEnvVal99") {
		t.Fatalf("unexpected mixed .go/.env masking (n=%d):\n%s", nMixed, maskedMixed)
	}
}

func requireNoVaultPoisoning(t *testing.T) {
	t.Helper()

	v2 := secretshield.NewVault()
	envOut, envN := v2.MaskString("AUTH_TOKEN=initialToken\n")
	if envN != 1 || strings.Contains(envOut, "initialToken") {
		t.Fatalf(".env unquoted secret should be masked on its own line: (%q, %d)", envOut, envN)
	}
	codeAfter, codeN := v2.MaskString("func connect(initialToken string) error { return nil }")
	if codeN != 0 || !strings.Contains(codeAfter, "initialToken") {
		t.Fatalf("low-entropy identifier poisoned subsequent code output: (%q, %d)", codeAfter, codeN)
	}
}
