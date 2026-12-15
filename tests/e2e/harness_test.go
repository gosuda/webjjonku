//go:build e2e

package e2e_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	defaultMCPProtoVer = "2025-11-25"
	readyTimeout       = 12 * time.Second
	cliTimeout         = 20 * time.Second
)

var (
	webjjonkuBin string
	emDashStr    = "\u2014"
	readyClient  = &http.Client{Timeout: readyTimeout}
	mcpClient    = &http.Client{Timeout: cliTimeout}
)

// TestMain builds cmd/webjjonku once with CGO_ENABLED=0 unless WEBJJONKU_BIN is provided.
func TestMain(m *testing.M) {
	if envBin := strings.TrimSpace(os.Getenv("WEBJJONKU_BIN")); envBin != "" {
		webjjonkuBin = envBin
		os.Exit(m.Run())
	}

	tmpDir, err := os.MkdirTemp("", "webjjonku-e2e-bin-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create temp dir: %v\n", err)
		os.Exit(2)
	}
	binName := "webjjonku"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(tmpDir, binName)
	cmd := exec.Command("go", "build", "-o", binPath, "../../cmd/webjjonku")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, buildErr := cmd.CombinedOutput(); buildErr != nil {
		_ = os.RemoveAll(tmpDir)
		fmt.Fprintf(os.Stderr, "build cmd/webjjonku: %v\n%s\n", buildErr, string(out))
		os.Exit(2)
	}

	webjjonkuBin = binPath
	code := m.Run()
	_ = os.RemoveAll(tmpDir)
	os.Exit(code)
}

type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func allocPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocPort: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func evalTempDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(d); err == nil {
		return resolved
	}
	return d
}

func runCLI(t *testing.T, workdir string, extraEnv []string, args ...string) (string, string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, webjjonkuBin, args...)
	if workdir != "" {
		cmd.Dir = workdir
	}
	cmd.Env = append(cleanBaseEnv(), extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func cleanBaseEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(k) {
		case "WEBJJONKU_PROFILE", "WEBJJONKU_KEY", "WEBJJONKU_RELAY_TOKEN", "WEBJJONKU_RELAY_BASE_PATH":
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	return out
}

type bgProcess struct {
	cmd    *exec.Cmd
	stdout *syncBuf
	stderr *syncBuf
	done   chan struct{}
}

func startBG(t *testing.T, workdir string, extraEnv []string, args ...string) *bgProcess {
	t.Helper()
	cmd := exec.Command(webjjonkuBin, args...)
	if workdir != "" {
		cmd.Dir = workdir
	}
	cmd.Env = append(cleanBaseEnv(), extraEnv...)
	stdout := &syncBuf{}
	stderr := &syncBuf{}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %v: %v", args, err)
	}
	p := &bgProcess{
		cmd:    cmd,
		stdout: stdout,
		stderr: stderr,
		done:   make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		p.stop()
	})
	return p
}

func (p *bgProcess) stop() {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	select {
	case <-p.done:
		return
	default:
	}
	_ = p.cmd.Process.Signal(os.Interrupt)
	select {
	case <-p.done:
		return
	case <-time.After(3 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

type statusEnvelope struct {
	Running bool `json:"running"`
	Status  struct {
		Profile        string `json:"profile"`
		PID            int    `json:"pid"`
		Port           int    `json:"port"`
		BasePath       string `json:"basePath"`
		LocalBaseURL   string `json:"localBaseUrl"`
		PublicBaseURL  string `json:"publicBaseUrl"`
		RelayConnected bool   `json:"relayConnected"`
		MagicURL       string `json:"magicUrl"`
		MCPURL         string `json:"mcpUrl"`
		BearerKey      string `json:"bearerKey"`
		ApproveKey     string `json:"approveKey"`
		Mounts         []struct {
			ID       string `json:"id"`
			Alias    string `json:"alias"`
			Root     string `json:"root"`
			GitName  string `json:"gitName"`
			GitEmail string `json:"gitEmail"`
		} `json:"mounts"`
	} `json:"status"`
}

func waitHubRunning(t *testing.T, cfgBase, profile string) statusEnvelope {
	t.Helper()
	deadline := time.Now().Add(readyTimeout)
	for time.Now().Before(deadline) {
		args := []string{"--config-dir", cfgBase}
		if profile != "" {
			args = append(args, "--profile", profile)
		}
		args = append(args, "status", "--json")
		out, _, err := runCLI(t, "", nil, args...)
		if err == nil {
			var env statusEnvelope
			if json.Unmarshal([]byte(out), &env) == nil && env.Running {
				return env
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for profile %q hub to start", profile)
	return statusEnvelope{}
}

func waitHTTP200(t *testing.T, rawURL string) {
	t.Helper()
	deadline := time.Now().Add(readyTimeout)
	for time.Now().Before(deadline) {
		resp, err := readyClient.Get(rawURL)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for HTTP 200 at %s", rawURL)
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type toolCallResult struct {
	IsError bool `json:"isError"`
	Content []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		MIMEType string `json:"mimeType"`
		Data     string `json:"data"`
	} `json:"content"`
}

func (r toolCallResult) Text() string {
	var parts []string
	for _, c := range r.Content {
		if c.Type == "text" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func (r toolCallResult) ImageCount() int {
	n := 0
	for _, c := range r.Content {
		if c.Type == "image" {
			n++
		}
	}
	return n
}

func postMCP(t *testing.T, endpoint, bearer, method string, params any) (int, rpcResponse, string) {
	t.Helper()
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
	}
	if params != nil {
		payload["params"] = params
	}
	rawReq, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal rpc: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(rawReq))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := mcpClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", endpoint, err)
	}
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s response: %v", method, err)
	}
	var rpc rpcResponse
	_ = json.Unmarshal(bodyBytes, &rpc)
	return resp.StatusCode, rpc, string(bodyBytes)
}

func callTool(t *testing.T, endpoint, bearer, name string, args map[string]any) toolCallResult {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	status, rpc, raw := postMCP(t, endpoint, bearer, "tools/call", map[string]any{
		"name":      name,
		"arguments": args,
	})
	if status != http.StatusOK {
		t.Fatalf("tools/call %s HTTP %d: %s", name, status, raw)
	}
	if rpc.Error != nil {
		t.Fatalf("tools/call %s RPC error %d: %s", name, rpc.Error.Code, rpc.Error.Message)
	}
	var out toolCallResult
	if err := json.Unmarshal(rpc.Result, &out); err != nil {
		t.Fatalf("decode toolCallResult for %s: %v\nraw=%s", name, err, raw)
	}
	return out
}

func initGitRepo(t *testing.T, dir, name, email string) {
	t.Helper()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = cleanBaseEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit("init")
	runGit("config", "user.name", name)
	runGit("config", "user.email", email)
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# test repo\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit("add", "README.md")
	runGit("commit", "-m", "initial commit")
}

func pkcePair(t *testing.T) (verifier, challenge string) {
	t.Helper()
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("rand: %v", err)
	}
	verifier = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge
}
