package transport_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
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

type magicSetup struct {
	baseURL  string
	magicURL string
	payload  string
	auth     *auth.Engine
}

func newMagicSetup(t *testing.T) magicSetup {
	t.Helper()

	authEng, err := auth.NewEngine(auth.Options{
		ConfigDir:     t.TempDir(),
		Profile:       "work",
		PublicBaseURL: "https://my.domain/jjonku/work",
		AuthConfig:    config.Default().Auth,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = authEng.Close() })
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
	t.Cleanup(ts.Close)
	return magicSetup{
		baseURL:  ts.URL,
		magicURL: ts.URL + "/jjonku/work/m/" + authEng.MagicKey() + "/mcp",
		payload:  `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
		auth:     authEng,
	}
}

func checkHealthPaths(t *testing.T, s magicSetup) {
	t.Helper()

	// 1. Wrong base path returns 404.
	resp, err := http.Get(s.baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 outside basePath, got %d", resp.StatusCode)
	}

	// 2. Correct base path healthz returns 200.
	resp, err = http.Get(s.baseURL + "/jjonku/work/healthz")
	if err != nil {
		t.Fatalf("GET basePath/healthz: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on basePath/healthz, got %d", resp.StatusCode)
	}
}

func checkMagicLinkPaths(t *testing.T, s magicSetup) {
	t.Helper()

	// 3. Magic Link GET returns 404 with Referrer-Policy: no-referrer.
	resp, err := http.Get(s.magicURL)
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
	resp, err = http.Post(s.baseURL+"/jjonku/work/m/wrongkey/mcp", "application/json", strings.NewReader(s.payload))
	if err != nil {
		t.Fatalf("POST wrong magic key: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on wrong magic key, got %d", resp.StatusCode)
	}

	// 5. Magic Link POST with valid key succeeds without Authorization header.
	req, _ := http.NewRequest(http.MethodPost, s.magicURL, strings.NewReader(s.payload))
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
}

func checkBearerPaths(t *testing.T, s magicSetup) {
	t.Helper()

	// 6. Standard /mcp without auth returns 401 with sub-path resource_metadata.
	resp, err := http.Post(s.baseURL+"/jjonku/work/mcp", "application/json", strings.NewReader(s.payload))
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
	reqB, _ := http.NewRequest(http.MethodPost, s.baseURL+"/jjonku/work/mcp", strings.NewReader(s.payload))
	reqB.Header.Set("Content-Type", "application/json")
	reqB.Header.Set("Authorization", "Bearer "+s.auth.BearerKey())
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
	reqGet, _ := http.NewRequest(http.MethodGet, s.baseURL+"/jjonku/work/mcp", nil)
	reqGet.Header.Set("Authorization", "Bearer "+s.auth.BearerKey())
	resp, err = http.DefaultClient.Do(reqGet)
	if err != nil {
		t.Fatalf("GET /mcp Bearer: %v", err)
	}
	bodyGet, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed || !strings.Contains(string(bodyGet), "-32000") {
		t.Fatalf("expected 405 JSON-RPC -32000 on GET /mcp, got %d: %s", resp.StatusCode, string(bodyGet))
	}
}

func checkRootWellKnown(t *testing.T, s magicSetup) {
	t.Helper()

	// 9. Root RFC 9728 discovery forwarding works for sub-path.
	resp, err := http.Get(s.baseURL + "/.well-known/oauth-protected-resource/jjonku/work/mcp")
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

func TestMagicLinkBearerSubPathAndMethodIsolation(t *testing.T) {
	t.Parallel()

	s := newMagicSetup(t)
	checkHealthPaths(t, s)
	checkMagicLinkPaths(t, s)
	checkBearerPaths(t, s)
	checkRootWellKnown(t, s)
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
	for i := range 3 {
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

type peekEvents struct {
	mu     sync.Mutex
	events []transport.HTTPLogEvent
}

func (p *peekEvents) add(ev transport.HTTPLogEvent) {
	p.mu.Lock()
	p.events = append(p.events, ev)
	p.mu.Unlock()
}

func (p *peekEvents) snapshot() []transport.HTTPLogEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.events)
}

type peekSetup struct {
	baseURL  string
	auth     *auth.Engine
	initBody string
	events   *peekEvents
}

func newPeekSetup(t *testing.T) peekSetup {
	t.Helper()

	authEng, err := auth.NewEngine(auth.Options{
		ConfigDir:     t.TempDir(),
		Profile:       "default",
		PublicBaseURL: "https://relay.example.com",
		AuthConfig:    config.Default().Auth,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	t.Cleanup(func() { _ = authEng.Close() })
	events := &peekEvents{}
	srv, err := transport.NewServer(transport.Config{
		Auth:             authEng,
		InitialMCPServer: newTestMCPServer(),
		OnHTTPRequest:    events.add,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return peekSetup{
		baseURL:  ts.URL,
		auth:     authEng,
		initBody: `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
		events:   events,
	}
}

func peekInitialize(t *testing.T, s peekSetup) {
	t.Helper()

	// 1. Valid Magic Link initialize POST: path must be redacted and RPCMethod peeked cleanly.
	req, _ := http.NewRequest(http.MethodPost, s.baseURL+"/m/"+s.auth.MagicKey()+"/mcp", strings.NewReader(s.initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST magic initialize: %v", err)
	}
	rawResp, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(rawResp), `"serverInfo"`) {
		t.Fatalf("initialize failed after peek: %d %s", resp.StatusCode, string(rawResp))
	}
}

func peekUnauthAndCall(t *testing.T, s peekSetup) {
	t.Helper()

	// 2. Unauthenticated /mcp returns 401 and captures error summary.
	resp401, err := http.Post(s.baseURL+"/mcp", "application/json", strings.NewReader(s.initBody))
	if err != nil {
		t.Fatalf("POST /mcp unauth: %v", err)
	}
	_ = resp401.Body.Close()

	// 3. Magic Link tools/call POST extracts chat_id from params.arguments into HTTPLogEvent.
	callBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"clock_curr_time","arguments":{"chat_id":"c_peek123456"}}}`
	reqCall, _ := http.NewRequest(http.MethodPost, s.baseURL+"/m/"+s.auth.MagicKey()+"/mcp", strings.NewReader(callBody))
	reqCall.Header.Set("Content-Type", "application/json")
	reqCall.Header.Set("Accept", "application/json")
	respCall, err := http.DefaultClient.Do(reqCall)
	if err != nil {
		t.Fatalf("POST magic tools/call: %v", err)
	}
	_ = respCall.Body.Close()
}

func peekBadAndLarge(t *testing.T, s peekSetup) {
	t.Helper()

	// 4. Invalid/log-injection chat_id in pre-auth HTTP body must be dropped, while >4KiB valid tools/call extracts chat_id.
	badChatBody := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"clock_curr_time","arguments":{"chat_id":"c_bad\nerr=injected"}}}`
	reqBad, _ := http.NewRequest(http.MethodPost, s.baseURL+"/mcp", strings.NewReader(badChatBody))
	reqBad.Header.Set("Content-Type", "application/json")
	respBad, err := http.DefaultClient.Do(reqBad)
	if err != nil {
		t.Fatalf("POST /mcp bad chat_id: %v", err)
	}
	_ = respBad.Body.Close()

	bigPad := strings.Repeat("x", 5000)
	bigCallBody := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"write_file","arguments":{"chat_id":"c_large987654","content":"` + bigPad + `"}}}`
	reqBig, _ := http.NewRequest(http.MethodPost, s.baseURL+"/mcp", strings.NewReader(bigCallBody))
	reqBig.Header.Set("Content-Type", "application/json")
	respBig, err := http.DefaultClient.Do(reqBig)
	if err != nil {
		t.Fatalf("POST /mcp large body: %v", err)
	}
	_ = respBig.Body.Close()
}

func checkPeekInitialEvents(t *testing.T, s peekSetup, events []transport.HTTPLogEvent) {
	t.Helper()

	if len(events) != 5 {
		t.Fatalf("expected 5 HTTP log events, got %d: %+v", len(events), events)
	}
	if strings.Contains(events[0].Path, s.auth.MagicKey()) || events[0].Path != "/m/[REDACTED]/mcp" {
		t.Fatalf("magic key leaked or wrong sanitized path: %q", events[0].Path)
	}
	if events[0].RPCMethod != "initialize" || events[0].Status != http.StatusOK {
		t.Fatalf("unexpected event[0]: %+v", events[0])
	}
	if events[1].Status != http.StatusUnauthorized || events[1].Error == "" {
		t.Fatalf("expected 401 with error summary in event[1]: %+v", events[1])
	}
}

func checkPeekCallEvents(t *testing.T, events []transport.HTTPLogEvent) {
	t.Helper()

	if events[2].RPCMethod != "tools/call" || events[2].ChatID != "c_peek123456" {
		t.Fatalf("expected RPCMethod=tools/call and ChatID=c_peek123456 in event[2]: %+v", events[2])
	}
	if events[3].RPCMethod != "tools/call" || events[3].ChatID != "" {
		t.Fatalf("expected invalid/injected chat_id to be dropped in event[3]: %+v", events[3])
	}
	if events[4].RPCMethod != "tools/call" || events[4].ChatID != "c_large987654" {
		t.Fatalf("expected large >4KiB tools/call to extract ChatID=c_large987654 in event[4]: %+v", events[4])
	}
}

func TestOnHTTPRequestRedactsMagicKeyAndPeeksRPCMethod(t *testing.T) {
	t.Parallel()

	s := newPeekSetup(t)
	peekInitialize(t, s)
	peekUnauthAndCall(t, s)
	peekBadAndLarge(t, s)
	events := s.events.snapshot()
	checkPeekInitialEvents(t, s, events)
	checkPeekCallEvents(t, events)
}

func TestServeListenerGracefulShutdownDrainsInFlightRequest(t *testing.T) {
	t.Parallel()

	authEng, err := auth.NewEngine(auth.Options{
		ConfigDir:     t.TempDir(),
		Profile:       "default",
		PublicBaseURL: "https://portal.example.com",
		AuthConfig:    config.Default().Auth,
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer func() { _ = authEng.Close() }()

	entered := make(chan struct{})
	release := make(chan struct{})
	slowMCP := mcp.NewServer(&mcp.Implementation{Name: "slow-mcp", Version: "0.2.0"}, nil)
	slowMCP.AddTool(&mcp.Tool{
		Name:        "slow_ping",
		Description: "Blocks until released",
		InputSchema: map[string]any{"type": "object", "additionalProperties": false},
	}, func(_ context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		close(entered)
		<-release
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "drained-ok"}},
		}, nil
	})

	srv, err := transport.NewServer(transport.Config{
		Auth:             authEng,
		InitialMCPServer: slowMCP,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.ServeListener(ln)
	}()

	payload := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow_ping","arguments":{}}}`
	respCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/mcp", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+authEng.BearerKey())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, reqErr := http.DefaultClient.Do(req)
		if reqErr != nil {
			errCh <- reqErr
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			errCh <- io.ErrUnexpectedEOF
			return
		}
		respCh <- string(body)
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for slow_ping handler to start")
	}

	// Trigger graceful shutdown while the request is in flight.
	shutDone := make(chan error, 1)
	go func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		shutDone <- srv.Shutdown(shutCtx)
	}()

	// ServeListener must NOT return before the in-flight handler finishes.
	select {
	case err := <-serveDone:
		t.Fatalf("ServeListener returned prematurely before draining active request: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	close(release)

	select {
	case reqErr := <-errCh:
		t.Fatalf("in-flight HTTP request failed during shutdown: %v", reqErr)
	case body := <-respCh:
		if !strings.Contains(body, "drained-ok") {
			t.Fatalf("unexpected drained response body: %s", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight HTTP response")
	}

	if err := <-shutDone; err != nil {
		t.Fatalf("Shutdown returned error: %v", err)
	}
	if err := <-serveDone; err != nil {
		t.Fatalf("ServeListener returned error: %v", err)
	}
}
