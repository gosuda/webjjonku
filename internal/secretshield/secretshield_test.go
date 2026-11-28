package secretshield_test

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"gosuda.org/webjjonku/internal/secretshield"
)

func TestMaskStringAllPatterns(t *testing.T) {
	t.Parallel()

	// Construct realistic synthetic secrets dynamically so tests verify real patterns cleanly.
	pemKey := "-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEA1234567890abcdef\n-----END RSA PRIVATE KEY-----"
	anthropicKey := "sk-ant-" + strings.Repeat("aB3d", 10)
	openaiKey := "sk-proj-" + strings.Repeat("xY9z", 10)
	githubPat := "ghp_" + strings.Repeat("A1b2", 9)
	githubFinePat := "github_pat_" + strings.Repeat("cD3e_", 8)
	awsKey := "AKIAIOSFODNN7EXAMPLE"
	stripeKey := "sk_live_" + strings.Repeat("9aB2", 6)
	slackTok := "xoxb-123456789012-123456789012-AbCdEfGhIjKlMnOpQrStUvWx"
	googleKey39 := "AIza" + strings.Repeat("A", 35)
	jwtTok := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c"
	wjAccess := "wja_" + strings.Repeat("k9M2", 8)
	wjRefresh := "wjr_" + strings.Repeat("p4Q7", 8)
	wjStatic := "wjsec_" + strings.Repeat("z8R1", 8)

	cases := []struct {
		name        string
		input       string
		wantSubstr  string
		mustNotHave string
		wantCount   int
	}{
		{
			name:        "PEM private key",
			input:       "before\n" + pemKey + "\nafter",
			wantSubstr:  "[REDACTED: private key]",
			mustNotHave: "MIIEpAIBAAKCAQEA",
			wantCount:   1,
		},
		{
			name:        "Anthropic key labeled separately from OpenAI",
			input:       "key=" + anthropicKey,
			wantSubstr:  "[REDACTED: Anthropic key]",
			mustNotHave: "sk-ant-",
			wantCount:   1,
		},
		{
			name:        "OpenAI key",
			input:       "key=" + openaiKey,
			wantSubstr:  "[REDACTED: OpenAI key]",
			mustNotHave: "sk-proj-",
			wantCount:   1,
		},
		{
			name:        "GitHub classic token",
			input:       "tok=" + githubPat,
			wantSubstr:  "[REDACTED: GitHub token]",
			mustNotHave: "ghp_",
			wantCount:   1,
		},
		{
			name:        "GitHub fine-grained PAT",
			input:       "tok=" + githubFinePat,
			wantSubstr:  "[REDACTED: GitHub token]",
			mustNotHave: "github_pat_",
			wantCount:   1,
		},
		{
			name:        "AWS access key",
			input:       "aws=" + awsKey,
			wantSubstr:  "[REDACTED: AWS access key]",
			mustNotHave: "AKIAIOSFODNN7EXAMPLE",
			wantCount:   1,
		},
		{
			name:        "Stripe live key",
			input:       "stripe=" + stripeKey,
			wantSubstr:  "[REDACTED: Stripe key]",
			mustNotHave: "sk_live_",
			wantCount:   1,
		},
		{
			name:        "Slack bot token",
			input:       "slack=" + slackTok,
			wantSubstr:  "[REDACTED: Slack token]",
			mustNotHave: "xoxb-",
			wantCount:   1,
		},
		{
			name:        "Google API key exact 39 chars",
			input:       "gkey=" + googleKey39,
			wantSubstr:  "[REDACTED: Google API key]",
			mustNotHave: googleKey39,
			wantCount:   1,
		},
		{
			name:        "JWT",
			input:       "jwt=" + jwtTok,
			wantSubstr:  "[REDACTED: JWT]",
			mustNotHave: "SflKxwRJSMeKKF2QT4",
			wantCount:   1,
		},
		{
			name:        "WebJjonku access token",
			input:       "tok=" + wjAccess,
			wantSubstr:  "[REDACTED: WebJjonku token]",
			mustNotHave: "wja_",
			wantCount:   1,
		},
		{
			name:        "WebJjonku refresh token",
			input:       "tok=" + wjRefresh,
			wantSubstr:  "[REDACTED: WebJjonku token]",
			mustNotHave: "wjr_",
			wantCount:   1,
		},
		{
			name:        "WebJjonku static secret",
			input:       "tok=" + wjStatic,
			wantSubstr:  "[REDACTED: WebJjonku token]",
			mustNotHave: "wjsec_",
			wantCount:   1,
		},
		{
			name:        "Authorization Basic header",
			input:       "Authorization: Basic dXNlcjpzZWNyZXQ=",
			wantSubstr:  "Authorization: Basic [REDACTED: auth token]",
			mustNotHave: "dXNlcjpzZWNyZXQ=",
			wantCount:   1,
		},
		{
			name:        "Standalone Bearer token",
			input:       "Bearer mySuperSecretTokenValue12345",
			wantSubstr:  "Bearer [REDACTED: Bearer token]",
			mustNotHave: "mySuperSecretTokenValue12345",
			wantCount:   1,
		},
		{
			name:        "Credentialed URL",
			input:       "https://alice:hunter2secret@db.example.com/app",
			wantSubstr:  "https://[REDACTED: URL credential]@db.example.com/app",
			mustNotHave: "hunter2secret",
			wantCount:   1,
		},
		{
			name:        "Secret env setting unquoted",
			input:       "export DB_PASSWORD=realProdPassword99 # comment",
			wantSubstr:  "export DB_PASSWORD=[REDACTED: secret setting] # comment",
			mustNotHave: "realProdPassword99",
			wantCount:   1,
		},
		{
			name:        "Secret JSON/config setting quoted",
			input:       `  "CLIENT_SECRET": "opaque_secret_val_42",`,
			wantSubstr:  `"CLIENT_SECRET": "[REDACTED: secret setting]",`,
			mustNotHave: "opaque_secret_val_42",
			wantCount:   1,
		},
		{
			name:        "Query string signature",
			input:       "https://s3.example.com/obj?X-Amz-Signature=abcdef1234567890&foo=bar",
			wantSubstr:  "X-Amz-Signature=[REDACTED: query secret]&foo=bar",
			mustNotHave: "abcdef1234567890",
			wantCount:   1,
		},
		{
			name:        "CLI secret flag",
			input:       `curl --api-key=superSecretFlag987 --password "mySecretPass!" https://api.example.com`,
			wantSubstr:  `--api-key=[REDACTED: CLI secret] --password "[REDACTED: CLI secret]"`,
			mustNotHave: "superSecretFlag987",
			wantCount:   2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			masked, count := secretshield.MaskString(tc.input)
			if count != tc.wantCount {
				t.Fatalf("count=%d, want %d; masked=%q", count, tc.wantCount, masked)
			}
			if !strings.Contains(masked, tc.wantSubstr) {
				t.Fatalf("masked %q does not contain %q", masked, tc.wantSubstr)
			}
			if strings.Contains(masked, tc.mustNotHave) {
				t.Fatalf("masked %q still leaked %q", masked, tc.mustNotHave)
			}
			// Idempotency property: masking an already-masked string must be a no-op.
			masked2, count2 := secretshield.MaskString(masked)
			if count2 != 0 || masked2 != masked {
				t.Fatalf("MaskString not idempotent: count2=%d masked2=%q", count2, masked2)
			}
		})
	}
}

func TestGoogleAPIKeyExactLengthBoundary(t *testing.T) {
	t.Parallel()

	// Property: Google API key matches ONLY exact 39 chars (AIza + 35 chars).
	// Fault detected: Missing lookahead replacement matching 40-char strings or missing 39-char strings.
	key38 := "AIza" + strings.Repeat("B", 34)
	key39 := "AIza" + strings.Repeat("B", 35)
	key40 := "AIza" + strings.Repeat("B", 36)

	if _, n := secretshield.MaskString("val " + key38); n != 0 {
		t.Fatalf("38-char AIza string should not match, got count=%d", n)
	}
	if masked, n := secretshield.MaskString("val " + key39); n != 1 || !strings.Contains(masked, "[REDACTED: Google API key]") {
		t.Fatalf("39-char AIza key should match once, got count=%d masked=%q", n, masked)
	}
	if _, n := secretshield.MaskString("val " + key40); n != 0 {
		t.Fatalf("40-char AIza string should not match, got count=%d", n)
	}
}

func TestSettingExemptionsAndPlaceholders(t *testing.T) {
	t.Parallel()

	// Property: Test-log PASS: lines, mismatched quotes, non-secret metadata keys,
	// and placeholder values MUST NOT trigger false-positive redaction.
	safeLines := []string{
		"--- PASS: TestSomething (0.01s)",
		"PASS: all 42 integration tests succeeded",
		`API_KEY="your_api_key_here"`,
		`DB_PASSWORD=<replace-with-password>`,
		`SECRET_TOKEN=${MY_SECRET}`,
		`AUTH_TOKEN=changeme`,
		`WEBHOOK_SECRET=********`,
		`TOKEN_TTL=3600`,
		`PUBLIC_KEY=ssh-ed25519AAAAC3NzaC1lZDI1NTE5`,
		`"API_KEY'=not_matching_quotes_value`,
	}

	for _, line := range safeLines {
		masked, count := secretshield.MaskString(line)
		if count != 0 || masked != line {
			t.Errorf("false positive redaction on %q: count=%d masked=%q", line, count, masked)
		}
	}
}

func TestMaskJSONValueAndMaskError(t *testing.T) {
	t.Parallel()

	wjTok := "wja_" + strings.Repeat("x1Y2", 8)
	input := map[string]any{
		"nested": map[string]any{
			"client_secret": "opaque_secret_value_999",
			"safe_count":    42,
			"list":          []any{"ok", "tok=" + wjTok},
		},
		"tags": []string{"plain", "AKIAIOSFODNN7EXAMPLE"},
	}

	out, count := secretshield.MaskJSONValue(input)
	if count != 3 {
		t.Fatalf("expected 3 redactions across JSON tree, got %d (%#v)", count, out)
	}
	m := out.(map[string]any)
	nested := m["nested"].(map[string]any)
	if nested["client_secret"] != "[REDACTED: secret setting]" {
		t.Fatalf("client_secret not redacted: %v", nested["client_secret"])
	}
	if nested["safe_count"] != 42 {
		t.Fatalf("non-string value altered: %v", nested["safe_count"])
	}

	// MaskError preserves identity on clean errors and scrubs secret errors.
	cleanErr := errors.New("plain error")
	if got := secretshield.MaskError(cleanErr); got != cleanErr {
		t.Fatalf("clean error should keep identity")
	}
	if secretshield.MaskError(nil) != nil {
		t.Fatalf("nil error should remain nil")
	}
	dirtyErr := errors.New("upstream failed with " + wjTok)
	sanitized := secretshield.MaskError(dirtyErr)
	if strings.Contains(sanitized.Error(), wjTok) || !strings.Contains(sanitized.Error(), "[REDACTED: WebJjonku token]") {
		t.Fatalf("MaskError failed to scrub secret: %v", sanitized)
	}
}

func TestMaskIdempotencyAndMarkerProtection(t *testing.T) {
	t.Parallel()

	// Property: For all composite secret inputs (higher-priority secret inside lower-priority
	// setting/CLI/URL/query/header/JSON containers), Pass 2 of MaskString and MaskJSONValue
	// MUST return count == 0 and byte-identical output without corrupting [REDACTED: ...] markers.
	// Seam: MaskString, MaskJSONValue.
	// Fault detected: isPlaceholder only checking prefix instead of contains, or adjacent-marker re-match.

	cases := []struct {
		name        string
		input       string
		mustNotHave string
		mustHave    string
	}{
		{
			name:        "setting_with_bearer",
			input:       `API_KEY="Bearer supersecrettoken1234567890"`,
			mustNotHave: "supersecrettoken1234567890",
			mustHave:    `API_KEY="Bearer [REDACTED: Bearer token]"`,
		},
		{
			name:        "setting_with_cred_url",
			input:       `API_KEY="https://admin:realpass123@example.com/db"`,
			mustNotHave: "realpass123",
			mustHave:    `API_KEY="https://[REDACTED: URL credential]@example.com/db"`,
		},
		{
			name:        "cli_flag_with_bearer",
			input:       `--api-key="Bearer supersecrettoken1234567890"`,
			mustNotHave: "supersecrettoken1234567890",
			mustHave:    `--api-key="Bearer [REDACTED: Bearer token]"`,
		},
		{
			name:        "query_param_with_prefixed_webjjonku_token",
			input:       `https://example.com?token=my-wja_AbCdEfGhIjKlMnOpQrSt&x=1`,
			mustNotHave: "my-",
			mustHave:    `https://example.com?token=[REDACTED: query secret]&x=1`,
		},
		{
			name:        "auth_header_with_prefixed_webjjonku_token",
			input:       `Authorization: Bearer my-123456-wja_AbCdEfGhIjKlMnOpQrSt`,
			mustNotHave: "my-123456",
			mustHave:    `Authorization: Bearer [REDACTED: auth token]`,
		},
		{
			name:        "standalone_bearer_with_prefixed_webjjonku_token",
			input:       `Bearer prefix1234567890-wja_AbCdEfGhIjKlMnOpQrSt`,
			mustNotHave: "prefix1234567890",
			mustHave:    `Bearer [REDACTED: Bearer token]`,
		},
		{
			name:        "cred_url_with_prefixed_webjjonku_token",
			input:       `https://admin:pass-wja_AbCdEfGhIjKlMnOpQrSt@example.com/db`,
			mustNotHave: "admin:pass",
			mustHave:    `https://[REDACTED: URL credential]@example.com/db`,
		},
		{
			name:        "aiza_prefix_adjacent_to_anthropic_key",
			input:       "AIza" + strings.Repeat("A", 34) + "-sk-ant-" + strings.Repeat("b", 32),
			mustNotHave: "sk-ant-",
			mustHave:    "[REDACTED: Anthropic key]",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pass1, count1 := secretshield.MaskString(tc.input)
			if count1 < 1 {
				t.Fatalf("pass1 count = %d, want >= 1; out=%q", count1, pass1)
			}
			if strings.Contains(pass1, tc.mustNotHave) {
				t.Fatalf("pass1 leaked secret %q in %q", tc.mustNotHave, pass1)
			}
			if !strings.Contains(pass1, tc.mustHave) {
				t.Fatalf("pass1 %q missing expected %q", pass1, tc.mustHave)
			}

			pass2, count2 := secretshield.MaskString(pass1)
			if count2 != 0 || pass2 != pass1 {
				t.Fatalf("MaskString not idempotent:\n  pass1: %q (count=%d)\n  pass2: %q (count=%d)", pass1, count1, pass2, count2)
			}
		})
	}

	t.Run("json_map_any_with_bearer", func(t *testing.T) {
		t.Parallel()
		in := map[string]any{"api_key": "Bearer supersecrettoken1234567890"}
		pass1, count1 := secretshield.MaskJSONValue(in)
		if count1 != 1 {
			t.Fatalf("pass1 count = %d, want 1; out=%#v", count1, pass1)
		}
		m1 := pass1.(map[string]any)
		if m1["api_key"] != "Bearer [REDACTED: Bearer token]" {
			t.Fatalf("pass1 api_key = %q, want %q", m1["api_key"], "Bearer [REDACTED: Bearer token]")
		}
		pass2, count2 := secretshield.MaskJSONValue(pass1)
		m2 := pass2.(map[string]any)
		if count2 != 0 || m2["api_key"] != m1["api_key"] {
			t.Fatalf("MaskJSONValue(map[string]any) not idempotent: pass2=%#v count2=%d", pass2, count2)
		}
	})

	t.Run("json_map_string_with_bearer", func(t *testing.T) {
		t.Parallel()
		in := map[string]string{"api_key": "Bearer supersecrettoken1234567890"}
		pass1, count1 := secretshield.MaskJSONValue(in)
		if count1 != 1 {
			t.Fatalf("pass1 count = %d, want 1; out=%#v", count1, pass1)
		}
		m1 := pass1.(map[string]string)
		pass2, count2 := secretshield.MaskJSONValue(pass1)
		m2 := pass2.(map[string]string)
		if count2 != 0 || m2["api_key"] != m1["api_key"] {
			t.Fatalf("MaskJSONValue(map[string]string) not idempotent: pass2=%#v count2=%d", pass2, count2)
		}
	})
}

func TestCompoundSecretContainersZeroLeakAndIdempotent(t *testing.T) {
	t.Parallel()

	// Property: When a higher-priority token (AWS key, WebJjonku token, etc.) overlaps
	// only a sub-span of a secret container (credentialed URL, setting, CLI flag, query
	// param, auth header, or JSON secret key), ZERO plaintext secret bytes outside the
	// inner token may leak, and Pass 2 MUST remain strictly idempotent (count == 0).
	// Seam: MaskString, MaskJSONValue.
	// Fault detected: container span dropped on partial inner overlap leaving password/suffix exposed.

	strCases := []struct {
		name        string
		input       string
		wantExact   string
		mustNotHave []string
	}{
		{
			name:        "cred_url_aws_key_user_and_secret_password",
			input:       "https://AKIAIOSFODNN7EXAMPLE:wJalrXUtnFEMI_K7MDENG_bPxRfiCYEXAMPLEKEY@s3.example.com/bucket",
			wantExact:   "https://[REDACTED: URL credential]@s3.example.com/bucket",
			mustNotHave: []string{"AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI_K7MDENG_bPxRfiCYEXAMPLEKEY"},
		},
		{
			name:        "cred_url_webjjonku_user_and_password",
			input:       "https://wja_AbCdEfGhIjKlMnOpQrSt:SuperSecretPass999@api.example.com/v1",
			wantExact:   "https://[REDACTED: URL credential]@api.example.com/v1",
			mustNotHave: []string{"wja_AbCdEfGhIjKlMnOpQrSt", "SuperSecretPass999"},
		},
		{
			name:        "setting_aws_key_with_password_suffix",
			input:       `API_KEY="AKIAIOSFODNN7EXAMPLE:SuperSecretPassword999"`,
			wantExact:   `API_KEY="[REDACTED: secret setting]"`,
			mustNotHave: []string{"AKIAIOSFODNN7EXAMPLE", "SuperSecretPassword999"},
		},
		{
			name:        "unquoted_setting_aws_key_with_password_suffix",
			input:       `API_KEY=AKIAIOSFODNN7EXAMPLE:SuperSecretPassword999`,
			wantExact:   `API_KEY=[REDACTED: secret setting]`,
			mustNotHave: []string{"AKIAIOSFODNN7EXAMPLE", "SuperSecretPassword999"},
		},
		{
			name:        "cli_password_flag_aws_key_with_suffix",
			input:       `--password="AKIAIOSFODNN7EXAMPLE:SuperSecretPassword999"`,
			wantExact:   `--password="[REDACTED: CLI secret]"`,
			mustNotHave: []string{"AKIAIOSFODNN7EXAMPLE", "SuperSecretPassword999"},
		},
		{
			name:        "query_param_aws_key_with_suffix",
			input:       "https://example.com?api_key=AKIAIOSFODNN7EXAMPLE:SuperSecretPassword999&foo=bar",
			wantExact:   "https://example.com?api_key=[REDACTED: query secret]&foo=bar",
			mustNotHave: []string{"AKIAIOSFODNN7EXAMPLE", "SuperSecretPassword999"},
		},
		{
			name:        "auth_header_webjjonku_with_slash_suffix",
			input:       "Authorization: Bearer wja_AbCdEfGhIjKlMnOpQrSt/SuperSecretSuffix999",
			wantExact:   "Authorization: Bearer [REDACTED: auth token]",
			mustNotHave: []string{"wja_AbCdEfGhIjKlMnOpQrSt", "SuperSecretSuffix999"},
		},
		{
			name:        "setting_bearer_aws_key_with_password_suffix",
			input:       `API_KEY="Bearer AKIAIOSFODNN7EXAMPLE:SuperSecretPassword999"`,
			wantExact:   `API_KEY="[REDACTED: secret setting]"`,
			mustNotHave: []string{"AKIAIOSFODNN7EXAMPLE", "SuperSecretPassword999"},
		},
		{
			name:        "setting_with_cred_url_having_aws_key_user",
			input:       `API_KEY="https://AKIAIOSFODNN7EXAMPLE:SuperSecretPassword999@s3.example.com/bucket"`,
			wantExact:   `API_KEY="https://[REDACTED: URL credential]@s3.example.com/bucket"`,
			mustNotHave: []string{"AKIAIOSFODNN7EXAMPLE", "SuperSecretPassword999"},
		},
		{
			name:        "exact_inner_token_in_setting_keeps_specific_label",
			input:       `API_KEY="AKIAIOSFODNN7EXAMPLE"`,
			wantExact:   `API_KEY="[REDACTED: AWS access key]"`,
			mustNotHave: []string{"AKIAIOSFODNN7EXAMPLE"},
		},
		{
			name:        "exact_inner_token_in_auth_header_keeps_specific_label",
			input:       `Authorization: Bearer wja_AbCdEfGhIjKlMnOpQrSt`,
			wantExact:   `Authorization: Bearer [REDACTED: WebJjonku token]`,
			mustNotHave: []string{"wja_AbCdEfGhIjKlMnOpQrSt"},
		},
	}

	for _, tc := range strCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pass1, count1 := secretshield.MaskString(tc.input)
			if count1 != 1 {
				t.Fatalf("pass1 count = %d, want 1; out=%q", count1, pass1)
			}
			if pass1 != tc.wantExact {
				t.Fatalf("pass1 = %q, want %q", pass1, tc.wantExact)
			}
			for _, secret := range tc.mustNotHave {
				if strings.Contains(pass1, secret) {
					t.Fatalf("pass1 leaked %q in %q", secret, pass1)
				}
			}
			pass2, count2 := secretshield.MaskString(pass1)
			if count2 != 0 || pass2 != pass1 {
				t.Fatalf("not idempotent: pass1=%q pass2=%q count2=%d", pass1, pass2, count2)
			}
		})
	}

	t.Run("json_map_any_password_with_aws_key_and_suffix", func(t *testing.T) {
		t.Parallel()
		in := map[string]any{
			"password":    "AKIAIOSFODNN7EXAMPLE:SuperSecretPassword999",
			"auth_token":  "Bearer supersecrettoken1234567890",
			"db_secret":   "https://admin:realpass123@example.com/db",
			"aws_api_key": "AKIAIOSFODNN7EXAMPLE",
		}
		pass1, count1 := secretshield.MaskJSONValue(in)
		if count1 != 4 {
			t.Fatalf("pass1 count = %d, want 4; out=%#v", count1, pass1)
		}
		m1 := pass1.(map[string]any)
		if m1["password"] != "[REDACTED: secret setting]" {
			t.Fatalf("password = %q, want %q", m1["password"], "[REDACTED: secret setting]")
		}
		if m1["auth_token"] != "Bearer [REDACTED: Bearer token]" {
			t.Fatalf("auth_token = %q, want %q", m1["auth_token"], "Bearer [REDACTED: Bearer token]")
		}
		if m1["db_secret"] != "https://[REDACTED: URL credential]@example.com/db" {
			t.Fatalf("db_secret = %q, want %q", m1["db_secret"], "https://[REDACTED: URL credential]@example.com/db")
		}
		if m1["aws_api_key"] != "[REDACTED: AWS access key]" {
			t.Fatalf("aws_api_key = %q, want %q", m1["aws_api_key"], "[REDACTED: AWS access key]")
		}

		pass2, count2 := secretshield.MaskJSONValue(pass1)
		if count2 != 0 {
			t.Fatalf("MaskJSONValue not idempotent: count2=%d pass2=%#v", count2, pass2)
		}
		m2 := pass2.(map[string]any)
		for k, v := range m1 {
			if m2[k] != v {
				t.Fatalf("key %q changed on pass2: %q -> %q", k, v, m2[k])
			}
		}
	})

	t.Run("json_map_string_password_with_aws_key_and_suffix", func(t *testing.T) {
		t.Parallel()
		in := map[string]string{
			"password": "AKIAIOSFODNN7EXAMPLE:SuperSecretPassword999",
		}
		pass1, count1 := secretshield.MaskJSONValue(in)
		if count1 != 1 {
			t.Fatalf("pass1 count = %d, want 1; out=%#v", count1, pass1)
		}
		m1 := pass1.(map[string]string)
		if m1["password"] != "[REDACTED: secret setting]" {
			t.Fatalf("password = %q, want %q", m1["password"], "[REDACTED: secret setting]")
		}
		pass2, count2 := secretshield.MaskJSONValue(pass1)
		m2 := pass2.(map[string]string)
		if count2 != 0 || m2["password"] != m1["password"] {
			t.Fatalf("MaskJSONValue(map[string]string) not idempotent: count2=%d pass2=%#v", count2, pass2)
		}
	})
}

func TestBase64URLTrailingHyphenTokensFullyMasked(t *testing.T) {
	t.Parallel()

	// Property: Base64url tokens (wja_/wjr_/wjsec_, JWT, Slack) ending in '-' MUST be
	// 100% masked with count == 1 and zero trailing '-' leaked.
	// Seam: MaskString.
	// Fault detected: trailing \b failing after non-word character '-'.

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "wja_16char_ending_hyphen",
			input: "Authorization failed for wja_1234567890abcde- in session",
			want:  "Authorization failed for [REDACTED: WebJjonku token] in session",
		},
		{
			name:  "wja_17char_ending_hyphen",
			input: "token: wja_1234567890abcdef- end",
			want:  "token: [REDACTED: WebJjonku token] end",
		},
		{
			name:  "wjr_ending_hyphen_eof",
			input: "refresh=wjr_1234567890abcde-",
			want:  "refresh=[REDACTED: WebJjonku token]",
		},
		{
			name:  "wjsec_ending_hyphen",
			input: "secret wjsec_1234567890abcde- ok",
			want:  "secret [REDACTED: WebJjonku token] ok",
		},
		{
			name:  "jwt_ending_hyphen",
			input: "failed jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdefg- here",
			want:  "failed jwt [REDACTED: JWT] here",
		},
		{
			name:  "slack_ending_hyphen",
			input: "slack xoxb-123456789- here",
			want:  "slack [REDACTED: Slack token] here",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, count := secretshield.MaskString(tc.input)
			if count != 1 || got != tc.want {
				t.Fatalf("MaskString(%q) = (%q, %d), want (%q, 1)", tc.input, got, count, tc.want)
			}
			got2, count2 := secretshield.MaskString(got)
			if count2 != 0 || got2 != got {
				t.Fatalf("not idempotent: (%q, %d)", got2, count2)
			}
		})
	}
}

func TestUnclosedPEMDoesNotOverConsumeUnrelatedText(t *testing.T) {
	t.Parallel()

	// Property: An unclosed or mismatched PEM BEGIN marker MUST NOT consume intervening
	// BEGIN/END markers or unrelated text up to a later valid PEM block of the same type;
	// only well-formed PEM blocks without intervening markers are redacted.
	// Seam: MaskString.
	// Fault detected: naive strings.Index matching across intervening BEGIN/END boundaries.

	t.Run("mismatched_end_before_later_valid_block", func(t *testing.T) {
		t.Parallel()
		input := "-----BEGIN RSA PRIVATE KEY-----\nunclosed\n-----END EC PRIVATE KEY-----\nIMPORTANT_UNRELATED_TEXT\n-----BEGIN RSA PRIVATE KEY-----\nREALKEYBODY\n-----END RSA PRIVATE KEY-----"
		masked, count := secretshield.MaskString(input)
		if count != 1 {
			t.Fatalf("count = %d, want 1; masked=%q", count, masked)
		}
		if !strings.Contains(masked, "IMPORTANT_UNRELATED_TEXT") {
			t.Fatalf("unrelated text was destroyed: %q", masked)
		}
		if strings.Contains(masked, "REALKEYBODY") {
			t.Fatalf("valid PEM key body leaked: %q", masked)
		}
		if !strings.Contains(masked, "[REDACTED: private key]") {
			t.Fatalf("valid PEM block not redacted: %q", masked)
		}
		masked2, count2 := secretshield.MaskString(masked)
		if count2 != 0 || masked2 != masked {
			t.Fatalf("not idempotent: (%q, %d)", masked2, count2)
		}
	})

	t.Run("unclosed_begin_before_later_valid_block", func(t *testing.T) {
		t.Parallel()
		input := "-----BEGIN PRIVATE KEY-----\nheader only\nKEEP_ME_SAFE\n-----BEGIN PRIVATE KEY-----\nSECRET_BYTES\n-----END PRIVATE KEY-----"
		masked, count := secretshield.MaskString(input)
		if count != 1 {
			t.Fatalf("count = %d, want 1; masked=%q", count, masked)
		}
		if !strings.Contains(masked, "KEEP_ME_SAFE") {
			t.Fatalf("unrelated text was destroyed: %q", masked)
		}
		if strings.Contains(masked, "SECRET_BYTES") {
			t.Fatalf("valid PEM body leaked: %q", masked)
		}
	})

	t.Run("two_consecutive_valid_pem_blocks", func(t *testing.T) {
		t.Parallel()
		input := "-----BEGIN RSA PRIVATE KEY-----\nKEY_ONE\n-----END RSA PRIVATE KEY-----\nBETWEEN_KEYS\n-----BEGIN RSA PRIVATE KEY-----\nKEY_TWO\n-----END RSA PRIVATE KEY-----"
		masked, count := secretshield.MaskString(input)
		if count != 2 {
			t.Fatalf("count = %d, want 2; masked=%q", count, masked)
		}
		if !strings.Contains(masked, "BETWEEN_KEYS") {
			t.Fatalf("text between PEM blocks lost: %q", masked)
		}
		if strings.Contains(masked, "KEY_ONE") || strings.Contains(masked, "KEY_TWO") {
			t.Fatalf("PEM key leaked: %q", masked)
		}
	})
}

func TestMaskStringLineNumberedAndDiffPrefixedSettings(t *testing.T) {
	t.Parallel()

	input := strings.Join([]string{
		`19:API_SECRET_KEY="top_secret_env_value_123456789"`,
		`20:  export DB_PASSWORD=my_db_secret_pass_999`,
		`+API_SECRET_KEY="diff_added_secret_value_abc"`,
		`-MY_APP_SECRET=diff_removed_secret_xyz`,
		`21:+AUTH_TOKEN='numbered_diff_secret_777'`,
		`22:PASS: TestSecretShieldExemption API_SECRET_KEY=keep_pass_output`,
		`23:--- PASS: TestSecretShieldSuite (0.01s)`,
		`+PASS: TestAddedPassLine API_SECRET_KEY=keep_diff_pass`,
		`--- a/config.env`,
		`+++ b/config.env`,
	}, "\n")

	masked, count := secretshield.MaskString(input)
	if count != 5 {
		t.Fatalf("expected 5 redacted spans, got %d:\n%s", count, masked)
	}

	for _, leaked := range []string{
		"top_secret_env_value_123456789",
		"my_db_secret_pass_999",
		"diff_added_secret_value_abc",
		"diff_removed_secret_xyz",
		"numbered_diff_secret_777",
	} {
		if strings.Contains(masked, leaked) {
			t.Errorf("secret %q leaked in masked output:\n%s", leaked, masked)
		}
	}

	for _, keep := range []string{
		`19:API_SECRET_KEY="[REDACTED: secret setting]"`,
		`20:  export DB_PASSWORD=[REDACTED: secret setting]`,
		`+API_SECRET_KEY="[REDACTED: secret setting]"`,
		`-MY_APP_SECRET=[REDACTED: secret setting]`,
		`21:+AUTH_TOKEN='[REDACTED: secret setting]'`,
		`22:PASS: TestSecretShieldExemption API_SECRET_KEY=keep_pass_output`,
		`23:--- PASS: TestSecretShieldSuite (0.01s)`,
		`+PASS: TestAddedPassLine API_SECRET_KEY=keep_diff_pass`,
		`--- a/config.env`,
		`+++ b/config.env`,
	} {
		if !strings.Contains(masked, keep) {
			t.Errorf("expected line %q in masked output:\n%s", keep, masked)
		}
	}

	// Idempotency check.
	masked2, count2 := secretshield.MaskString(masked)
	if count2 != 0 || masked2 != masked {
		t.Fatalf("MaskString not idempotent: count2=%d", count2)
	}
}

func FuzzMaskString(f *testing.F) {
	seeds := []string{
		"",
		"normal text",
		"-----BEGIN PRIVATE KEY-----\nabc\n-----END PRIVATE KEY-----",
		"-----BEGIN RSA PRIVATE KEY-----\nunclosed\n-----END EC PRIVATE KEY-----\nKEEP\n-----BEGIN RSA PRIVATE KEY-----\nBODY\n-----END RSA PRIVATE KEY-----",
		"sk-ant-" + strings.Repeat("a", 40),
		"sk-proj-" + strings.Repeat("b", 40),
		"AIza" + strings.Repeat("c", 35),
		"AIza" + strings.Repeat("A", 34) + "-sk-ant-" + strings.Repeat("b", 32),
		"wja_" + strings.Repeat("d", 24),
		"wja_1234567890abcde-",
		"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.abcdefg-",
		"Authorization: Bearer abcdefghijklmnop",
		"https://u:p@example.com?api_key=12345678",
		`API_KEY="Bearer supersecrettoken1234567890"`,
		`API_KEY="https://admin:realpass123@example.com/db"`,
		`--api-key="Bearer supersecrettoken1234567890"`,
		`https://example.com?token=my-wja_AbCdEfGhIjKlMnOpQrSt&x=1`,
		`https://AKIAIOSFODNN7EXAMPLE:wJalrXUtnFEMI_K7MDENG_bPxRfiCYEXAMPLEKEY@s3.example.com/bucket`,
		`API_KEY="AKIAIOSFODNN7EXAMPLE:SuperSecretPassword999"`,
		`Authorization: Bearer wja_AbCdEfGhIjKlMnOpQrSt/SuperSecretSuffix999`,
		"PASSWORD=supersecret\n--- PASS: TestFoo",
		"한글 비밀번호 PASSWORD=secretvalue12345",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		masked, count := secretshield.MaskString(s)
		if count < 0 {
			t.Fatalf("negative count %d", count)
		}
		if utf8.ValidString(s) && !utf8.ValidString(masked) {
			t.Fatalf("MaskString produced invalid UTF-8 from valid input")
		}
		// Idempotency invariant.
		masked2, count2 := secretshield.MaskString(masked)
		if count2 != 0 || masked2 != masked {
			t.Fatalf("MaskString not idempotent on %q -> %q -> %q (count2=%d)", s, masked, masked2, count2)
		}
	})
}
