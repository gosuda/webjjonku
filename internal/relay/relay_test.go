package relay_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
		for _, p := range srv.ConnectedProfiles() {
			if p == profile {
				return
			}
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

func TestRelayMultiProfileIsolationOffline503AndLogMasking(t *testing.T) {
	t.Parallel()

	var logBuf syncBuffer
	zl := zerolog.New(&logBuf).Level(zerolog.DebugLevel)
	logger := &zl

	relaySrv, err := relay.NewServer(relay.ServerConfig{
		BasePath:          "/jjonku",
		Token:             "relay-shared-secret-token-12345",
		Logger:            logger,
		KeepAliveInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("relay.NewServer: %v", err)
	}
	defer func() { _ = relaySrv.Close() }()

	httpSrv := httptest.NewServer(relaySrv.Handler())
	defer httpSrv.Close()

	relayURL := httpSrv.URL + "/jjonku"

	// 1. Offline profile returns 503 hub_offline.
	status, body := postMCPInitialize(t, relayURL+"/work/mcp", "dummy")
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "hub_offline") {
		t.Fatalf("offline profile got status=%d body=%s, want 503 hub_offline", status, body)
	}

	// 2. Connect two isolated profiles ("work" and "personal") simultaneously.
	workTransport, workAuth := buildProfileTransport(t, "/jjonku", "work", httpSrv.URL)
	personalTransport, personalAuth := buildProfileTransport(t, "/jjonku", "personal", httpSrv.URL)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	workClient, err := relay.NewClient(relay.ClientConfig{
		RelayURL:          relayURL,
		Token:             "relay-shared-secret-token-12345",
		Profile:           "work",
		ServeListener:     workTransport.ServeListener,
		Logger:            logger,
		KeepAliveInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient(work): %v", err)
	}
	personalClient, err := relay.NewClient(relay.ClientConfig{
		RelayURL:          relayURL,
		Token:             "relay-shared-secret-token-12345",
		Profile:           "personal",
		ServeListener:     personalTransport.ServeListener,
		Logger:            logger,
		KeepAliveInterval: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewClient(personal): %v", err)
	}

	go func() { _ = workClient.Run(ctx) }()
	go func() { _ = personalClient.Run(ctx) }()

	waitConnected(t, relaySrv, "work")
	waitConnected(t, relaySrv, "personal")

	// 3. Magic Link routes cleanly to each isolated profile, and cross-profile keys fail with 401.
	stWork, bodyWork := postMCPInitialize(t, workAuth.MagicURL(), "")
	if stWork != http.StatusOK || !strings.Contains(bodyWork, "webjjonku-work") {
		t.Fatalf("work Magic Link failed: status=%d body=%s", stWork, bodyWork)
	}
	stPersonal, bodyPersonal := postMCPInitialize(t, personalAuth.MagicURL(), "")
	if stPersonal != http.StatusOK || !strings.Contains(bodyPersonal, "webjjonku-personal") {
		t.Fatalf("personal Magic Link failed: status=%d body=%s", stPersonal, bodyPersonal)
	}

	// Cross-profile key on /work endpoint must be rejected (404 hides key validity).
	crossURL := relayURL + "/work/m/" + personalAuth.MagicKey() + "/mcp"
	stCross, _ := postMCPInitialize(t, crossURL, "")
	if stCross != http.StatusNotFound {
		t.Fatalf("cross-profile key status = %d, want 404", stCross)
	}

	// 4. Bearer auth over relay works too.
	stBearer, bodyBearer := postMCPInitialize(t, workAuth.MCPURL(), workAuth.BearerKey())
	if stBearer != http.StatusOK || !strings.Contains(bodyBearer, "webjjonku-work") {
		t.Fatalf("work Bearer over relay failed: status=%d body=%s", stBearer, bodyBearer)
	}

	// 5. Health endpoint reports connected profiles.
	hResp, err := http.Get(relayURL + "/healthz")
	if err != nil {
		t.Fatalf("GET healthz: %v", err)
	}
	defer hResp.Body.Close()
	var health struct {
		Status            string   `json:"status"`
		ConnectedProfiles []string `json:"connectedProfiles"`
	}
	if err := json.NewDecoder(hResp.Body).Decode(&health); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if health.Status != "ok" || len(health.ConnectedProfiles) != 2 {
		t.Fatalf("unexpected healthz payload: %+v", health)
	}

	// 6. SanitizePath redacts Magic Link secrets and logs never leak keys.
	gotSanitized := relay.SanitizePath("/jjonku/work/m/" + workAuth.MagicKey() + "/mcp")
	if strings.Contains(gotSanitized, workAuth.MagicKey()) || gotSanitized != "/jjonku/work/m/[REDACTED]/mcp" {
		t.Fatalf("SanitizePath = %q, want /jjonku/work/m/[REDACTED]/mcp", gotSanitized)
	}
	if strings.Contains(logBuf.String(), workAuth.MagicKey()) || strings.Contains(logBuf.String(), personalAuth.MagicKey()) {
		t.Fatalf("relay logs leaked magic key:\n%s", logBuf.String())
	}

	// 7. DerivePublicBaseURL matches expected sub-path + profile URL.
	if got := relay.DerivePublicBaseURL("wss://relay.example.com/jjonku", "work"); got != "https://relay.example.com/jjonku/work" {
		t.Fatalf("DerivePublicBaseURL = %q, want https://relay.example.com/jjonku/work", got)
	}
}
