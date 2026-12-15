package relay_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"

	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/relay"
	"gosuda.org/webjjonku/internal/transport"
)

func buildProfileTransport(t *testing.T, basePath, profile, relayBaseURL string) (*transport.Server, *auth.Engine) {
	t.Helper()
	dir := t.TempDir()
	prefix := config.ProfilePathPrefix(basePath, profile)
	pubURL := strings.TrimRight(relayBaseURL, "/") + prefix

	authEng, err := auth.NewEngine(auth.Options{
		ConfigDir:     dir,
		Profile:       profile,
		PublicBaseURL: pubURL,
		AuthConfig: config.AuthConfig{
			MagicLinkEnabled: true,
			BearerEnabled:    true,
			OAuthEnabled:     true,
		},
	})
	if err != nil {
		t.Fatalf("auth.NewEngine(%s): %v", profile, err)
	}
	t.Cleanup(func() { _ = authEng.Close() })

	mcpSrv := mcp.NewServer(&mcp.Implementation{Name: "webjjonku-" + profile, Version: "0.2.0"}, nil)
	srv, err := transport.NewServer(transport.Config{
		BasePath:         prefix,
		PublicBaseURL:    pubURL,
		Auth:             authEng,
		InitialMCPServer: mcpSrv,
	})
	if err != nil {
		t.Fatalf("transport.NewServer(%s): %v", profile, err)
	}
	return srv, authEng
}

func waitConnected(t *testing.T, srv *relay.Server, profile string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if slices.Contains(srv.ConnectedProfiles(), profile) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for profile %q to connect; connected=%v", profile, srv.ConnectedProfiles())
}

func postMCPInitialize(t *testing.T, endpoint, bearer string) (int, string) {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"relay-test","version":"1.0"}}}`
	req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", endpoint, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type relayFixture struct {
	srv          *relay.Server
	httpBase     string
	url          string
	logger       *zerolog.Logger
	logBuf       *syncBuffer
	workAuth     *auth.Engine
	personalAuth *auth.Engine
}

func newRelayFixture(t *testing.T, logger *zerolog.Logger, logBuf *syncBuffer) *relayFixture {
	t.Helper()
	relaySrv, err := relay.NewServer(relay.ServerConfig{
		BasePath:          "/jjonku",
		Token:             "relay-shared-secret-token-12345",
		Logger:            logger,
		KeepAliveInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("relay.NewServer: %v", err)
	}
	t.Cleanup(func() { _ = relaySrv.Close() })

	httpSrv := httptest.NewServer(relaySrv.Handler())
	t.Cleanup(func() { httpSrv.Close() })

	return &relayFixture{srv: relaySrv, httpBase: httpSrv.URL, url: httpSrv.URL + "/jjonku", logger: logger, logBuf: logBuf}
}

func (f *relayFixture) startProfiles(t *testing.T) {
	t.Helper()
	workTransport, workAuth := buildProfileTransport(t, "/jjonku", "work", f.httpBase)
	personalTransport, personalAuth := buildProfileTransport(t, "/jjonku", "personal", f.httpBase)
	f.workAuth = workAuth
	f.personalAuth = personalAuth

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	workClient, err := relay.NewClient(relay.ClientConfig{
		RelayURL:          f.url,
		Token:             "relay-shared-secret-token-12345",
		Profile:           "work",
		ServeListener:     workTransport.ServeListener,
		Logger:            f.logger,
		KeepAliveInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient(work): %v", err)
	}
	personalClient, err := relay.NewClient(relay.ClientConfig{
		RelayURL:          f.url,
		Token:             "relay-shared-secret-token-12345",
		Profile:           "personal",
		ServeListener:     personalTransport.ServeListener,
		Logger:            f.logger,
		KeepAliveInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient(personal): %v", err)
	}

	go func() { _ = workClient.Run(ctx) }()
	go func() { _ = personalClient.Run(ctx) }()

	waitConnected(t, f.srv, "work")
	waitConnected(t, f.srv, "personal")
}

func (f *relayFixture) checkOffline(t *testing.T) {
	t.Helper()
	status, body := postMCPInitialize(t, f.url+"/work/mcp", "dummy")
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "hub_offline") {
		t.Fatalf("offline profile got status=%d body=%s, want 503 hub_offline", status, body)
	}
}

func (f *relayFixture) checkMagic(t *testing.T, eng *auth.Engine, label, want string) {
	t.Helper()
	status, body := postMCPInitialize(t, eng.MagicURL(), "")
	if status != http.StatusOK || !strings.Contains(body, want) {
		t.Fatalf("%s Magic Link failed: status=%d body=%s", label, status, body)
	}
}

func (f *relayFixture) checkCrossProfile(t *testing.T) {
	t.Helper()
	// Cross-profile key on /work endpoint must be rejected (404 hides key validity).
	crossURL := f.url + "/work/m/" + f.personalAuth.MagicKey() + "/mcp"
	status, _ := postMCPInitialize(t, crossURL, "")
	if status != http.StatusNotFound {
		t.Fatalf("cross-profile key status = %d, want 404", status)
	}
}

func (f *relayFixture) checkBearer(t *testing.T) {
	t.Helper()
	status, body := postMCPInitialize(t, f.workAuth.MCPURL(), f.workAuth.BearerKey())
	if status != http.StatusOK || !strings.Contains(body, "webjjonku-work") {
		t.Fatalf("work Bearer over relay failed: status=%d body=%s", status, body)
	}
}

func (f *relayFixture) checkHealth(t *testing.T) {
	t.Helper()
	resp, err := http.Get(f.url + "/healthz")
	if err != nil {
		t.Fatalf("GET healthz: %v", err)
	}
	defer resp.Body.Close()
	var health struct {
		Status            string   `json:"status"`
		ConnectedProfiles []string `json:"connectedProfiles"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if health.Status != "ok" || len(health.ConnectedProfiles) != 2 {
		t.Fatalf("unexpected healthz payload: %+v", health)
	}
}

func (f *relayFixture) checkSanitizeAndLogs(t *testing.T) {
	t.Helper()
	gotSanitized := relay.SanitizePath("/jjonku/work/m/" + f.workAuth.MagicKey() + "/mcp")
	if strings.Contains(gotSanitized, f.workAuth.MagicKey()) || gotSanitized != "/jjonku/work/m/[REDACTED]/mcp" {
		t.Fatalf("SanitizePath = %q, want /jjonku/work/m/[REDACTED]/mcp", gotSanitized)
	}
	if strings.Contains(f.logBuf.String(), f.workAuth.MagicKey()) || strings.Contains(f.logBuf.String(), f.personalAuth.MagicKey()) {
		t.Fatalf("relay logs leaked magic key:\n%s", f.logBuf.String())
	}
}

func checkDeriveBaseURL(t *testing.T) {
	t.Helper()
	if got := relay.DerivePublicBaseURL("wss://relay.example.com/jjonku", "work"); got != "https://relay.example.com/jjonku/work" {
		t.Fatalf("DerivePublicBaseURL = %q, want https://relay.example.com/jjonku/work", got)
	}
}

func TestRelayMultiProfileIsolationOffline503AndLogMasking(t *testing.T) {
	t.Parallel()

	var logBuf syncBuffer
	zl := zerolog.New(&logBuf).Level(zerolog.DebugLevel)
	logger := &zl

	f := newRelayFixture(t, logger, &logBuf)

	f.checkOffline(t)
	f.startProfiles(t)
	f.checkMagic(t, f.workAuth, "work", "webjjonku-work")
	f.checkMagic(t, f.personalAuth, "personal", "webjjonku-personal")
	f.checkCrossProfile(t)
	f.checkBearer(t)
	f.checkHealth(t)
	f.checkSanitizeAndLogs(t)
	checkDeriveBaseURL(t)
}
