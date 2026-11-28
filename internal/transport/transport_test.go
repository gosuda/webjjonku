package transport_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/time/rate"

	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/transport"
)

func newTestMCPServer() *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "test-mcp", Version: "0.2.0"}, nil)
	srv.AddTool(&mcp.Tool{
		Name:        "ping",
		Description: "Returns pong",
		InputSchema: map[string]any{"type": "object", "additionalProperties": false},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "pong"}},
		}, nil
	})
	return srv
}

func TestMagicLinkBearerSubPathAndMethodIsolation(t *testing.T) {
	t.Parallel()

	authEng, err := auth.NewEngine(auth.Options{
		ConfigDir:     t.TempDir(),
		Profile:       "work",
		PublicBaseURL: "https://my.domain/jjonku/work",
		AuthConfig:    config.Default().Auth,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = authEng.Close() }()

	srv, err := transport.NewServer(transport.Config{
		BasePath:         "/jjonku/work",
		PublicBaseURL:    "https://my.domain/jjonku/work",
		Auth:             authEng,
		InitialMCPServer: newTestMCPServer(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	initPayload := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`

	// 1. Wrong base path returns 404.
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 outside basePath, got %d", resp.StatusCode)
	}

	// 2. Correct base path healthz returns 200.
	resp, err = http.Get(ts.URL + "/jjonku/work/healthz")
	if err != nil {
		t.Fatalf("GET basePath/healthz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on basePath/healthz, got %d", resp.StatusCode)
	}

	// 3. Magic Link GET returns 404 with Referrer-Policy: no-referrer.
	magicURL := ts.URL + "/jjonku/work/m/" + authEng.MagicKey() + "/mcp"
	resp, err = http.Get(magicURL)
	if err != nil {
		t.Fatalf("GET magicURL: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on GET magic link, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("expected Referrer-Policy: no-referrer, got %q", resp.Header.Get("Referrer-Policy"))
	}

	// 4. Magic Link POST with wrong key returns 404.
	resp, err = http.Post(ts.URL+"/jjonku/work/m/wrongkey/mcp", "application/json", strings.NewReader(initPayload))
	if err != nil {
		t.Fatalf("POST wrong magic key: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on wrong magic key, got %d", resp.StatusCode)
	}

	// 5. Magic Link POST with valid key succeeds without Authorization header.
	req, _ := http.NewRequest(http.MethodPost, magicURL, strings.NewReader(initPayload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST valid magic link: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"serverInfo"`) {
		t.Fatalf("expected 200 initialize response via Magic Link, got %d: %s", resp.StatusCode, string(body))
	}

	// 6. Standard /mcp without auth returns 401 with sub-path resource_metadata.
	resp, err = http.Post(ts.URL+"/jjonku/work/mcp", "application/json", strings.NewReader(initPayload))
	if err != nil {
		t.Fatalf("POST /mcp unauth: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 unauth, got %d", resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("WWW-Authenticate"), "https://my.domain/jjonku/work/.well-known/oauth-protected-resource/mcp") {
		t.Fatalf("unexpected WWW-Authenticate: %q", resp.Header.Get("WWW-Authenticate"))
	}

	// 7. Standard /mcp with static Bearer key succeeds.
	reqB, _ := http.NewRequest(http.MethodPost, ts.URL+"/jjonku/work/mcp", strings.NewReader(initPayload))
	reqB.Header.Set("Content-Type", "application/json")
	reqB.Header.Set("Authorization", "Bearer "+authEng.BearerKey())
	resp, err = http.DefaultClient.Do(reqB)
	if err != nil {
		t.Fatalf("POST /mcp Bearer: %v", err)
	}
	bodyB, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(bodyB), `"serverInfo"`) {
		t.Fatalf("expected 200 initialize response via Bearer, got %d: %s", resp.StatusCode, string(bodyB))
	}

	// 8. Standard /mcp GET with valid Bearer returns 405 JSON-RPC -32000.
	reqGet, _ := http.NewRequest(http.MethodGet, ts.URL+"/jjonku/work/mcp", nil)
	reqGet.Header.Set("Authorization", "Bearer "+authEng.BearerKey())
	resp, err = http.DefaultClient.Do(reqGet)
	if err != nil {
		t.Fatalf("GET /mcp Bearer: %v", err)
	}
	bodyGet, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || !strings.Contains(string(bodyGet), "-32000") {
		t.Fatalf("expected 405 JSON-RPC -32000 on GET /mcp, got %d: %s", resp.StatusCode, string(bodyGet))
	}

	// 9. Root RFC 9728 discovery forwarding works for sub-path.
	resp, err = http.Get(ts.URL + "/.well-known/oauth-protected-resource/jjonku/work/mcp")
	if err != nil {
		t.Fatalf("GET root well-known: %v", err)
	}
	var meta map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&meta)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || meta["resource"] != "https://my.domain/jjonku/work/mcp" {
		t.Fatalf("unexpected root well-known response: %d %+v", resp.StatusCode, meta)
	}
}

func TestRateLimitIgnoresSpoofedProxyHeadersUnlessTrustProxy(t *testing.T) {
	t.Parallel()

	authEng, err := auth.NewEngine(auth.Options{
		ConfigDir:  t.TempDir(),
		AuthConfig: config.Default().Auth,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = authEng.Close() }()

	limits := &transport.RateLimits{
		Register:  transport.RateLimitRule{Rate: rate.Every(time.Hour), Burst: 2},
		Token:     transport.RateLimitRule{Rate: rate.Every(time.Hour), Burst: 2},
		Authorize: transport.RateLimitRule{Rate: rate.Every(time.Hour), Burst: 2},
		MCP:       transport.RateLimitRule{Rate: rate.Every(time.Hour), Burst: 2},
		MaxKeys:   16,
	}

	// TrustProxy=false: spoofing X-Forwarded-For / Cf-Connecting-Ip must NOT bypass rate limit.
	srvUntrusted, err := transport.NewServer(transport.Config{
		Auth:       authEng,
		TrustProxy: false,
		RateLimits: limits,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
		req.RemoteAddr = "198.51.100.10:40000"
		req.Header.Set("Cf-Connecting-Ip", "203.0.113."+string(rune('1'+i)))
		req.Header.Set("X-Forwarded-For", "203.0.113."+string(rune('5'+i)))
		srvUntrusted.Handler().ServeHTTP(rec, req)
		if i == 2 && rec.Code != http.StatusTooManyRequests {
			t.Fatalf("spoofed proxy headers bypassed rate limit when trustProxy=false: got %d", rec.Code)
		}
	}
}
