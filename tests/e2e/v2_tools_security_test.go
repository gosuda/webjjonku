//go:build e2e

package e2e_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestE2E_CoreAgenticLoopSnapCompactAndSecurityBoundaries(t *testing.T) {
	cfgBase := evalTempDir(t)
	repoDir := evalTempDir(t)
	initGitRepo(t, repoDir, "Test Dev", "dev@example.com")

	if err := os.WriteFile(filepath.Join(repoDir, "go.mod"), []byte("module example.com/demo\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "calc.go"), []byte("package demo\n\nfunc Add(a, b int) int {\n\treturn a - b\n}\n"), 0o644); err != nil {
		t.Fatalf("write calc.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "calc_test.go"), []byte("package demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatalf(\"got %d, want 5\", Add(2, 3))\n\t}\n}\n"), 0o644); err != nil {
		t.Fatalf("write calc_test.go: %v", err)
	}

	// Secret-bearing file to verify SecretShield redaction on read_file.
	fakePEM := "-----BEGIN OPENSSH PRIVATE KEY-----\n" + strings.Repeat("b3BlbnNzaC1rZXktdjEA", 3) + "\n" + strings.Repeat("QUFBQUFBQUFBQUFBQUFB", 3) + "==\n"
	if err := os.WriteFile(filepath.Join(repoDir, "leak.txt"), []byte("key=wjm_AbCdEfGhIjKlMnOpQrStUvWxYz123456\n"+fakePEM+"safe_tail: yes\n"), 0o644); err != nil {
		t.Fatalf("write leak.txt: %v", err)
	}

	port := allocPort(t)
	startBG(t, repoDir, nil,
		"--config-dir", cfgBase,
		"serve",
		"--port", strconv.Itoa(port),
		"--root", repoDir,
	)
	st := waitHubRunning(t, cfgBase, "")
	endpoint := st.Status.MagicURL

	// 1. Verify exact 32-tool wire contract + zero em-dashes in tool schemas.
	status, rpc, rawList := postMCP(t, endpoint, "", "tools/list", nil)
	if status != 200 || rpc.Error != nil {
		t.Fatalf("tools/list failed: HTTP %d err=%v", status, rpc.Error)
	}
	if strings.Contains(rawList, emDashStr) {
		t.Fatalf("em-dash detected in tools/list wire output")
	}
	var listResp struct {
		Tools []struct {
			Name        string `json:"name"`
			Annotations struct {
				DestructiveHint *bool `json:"destructiveHint"`
				OpenWorldHint   *bool `json:"openWorldHint"`
			} `json:"annotations"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(rpc.Result, &listResp); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	if len(listResp.Tools) != 32 {
		t.Fatalf("registered tools = %d, want 32", len(listResp.Tools))
	}
	for _, tool := range listResp.Tools {
		if tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
			t.Errorf("tool %s missing destructiveHint=false", tool.Name)
		}
		if tool.Annotations.OpenWorldHint == nil || *tool.Annotations.OpenWorldHint {
			t.Errorf("tool %s missing openWorldHint=false", tool.Name)
		}
	}

	// 2. Read file -> get Hashline v2 tag -> edit calc.go -> run go test -> verify pass!
	readCalc := callTool(t, endpoint, "", "read_file", map[string]any{"path": "calc.go"})
	if readCalc.IsError {
		t.Fatalf("read_file(calc.go): %s", readCalc.Text())
	}
	tagRe := regexp.MustCompile(`\[calc\.go#([0-9A-Fa-f]{4})\]`)
	m := tagRe.FindStringSubmatch(readCalc.Text())
	if len(m) < 2 {
		t.Fatalf("hashline tag not found in read_file output:\n%s", readCalc.Text())
	}
	tag := m[1]

	patch := "*** Begin Patch\n[calc.go#" + tag + "]\nPUT 4.=4:\n+\treturn a + b\n*** End Patch"
	editRes := callTool(t, endpoint, "", "edit", map[string]any{"input": patch})
	if editRes.IsError {
		t.Fatalf("hashline edit failed: %s", editRes.Text())
	}

	testRes := callTool(t, endpoint, "", "exec_command", map[string]any{"cmd": "go test ./..."})
	if testRes.IsError || !strings.Contains(testRes.Text(), "PASS") && !strings.Contains(testRes.Text(), "ok") {
		t.Fatalf("go test after edit failed: isErr=%v text=%s", testRes.IsError, testRes.Text())
	}

	// 3. SnapCompact visual pack (mcp_image default mode returns ImageContent PNG!).
	var bigBuf strings.Builder
	for i := 0; i < 450; i++ {
		bigBuf.WriteString("func generatedHelperFunctionAlphaBetaGamma() { /* padding for visual pack */ }\n")
	}
	if err := os.WriteFile(filepath.Join(repoDir, "big.go"), []byte(bigBuf.String()), 0o644); err != nil {
		t.Fatalf("write big.go: %v", err)
	}
	packRes := callTool(t, endpoint, "", "pack_to_frames", map[string]any{
		"sources":    []map[string]any{{"kind": "file", "target": "big.go"}},
		"frame_size": 1024,
	})
	if packRes.IsError || packRes.ImageCount() == 0 {
		t.Fatalf("pack_to_frames default mcp_image failed: isErr=%v images=%d text=%s", packRes.IsError, packRes.ImageCount(), packRes.Text())
	}

	// 4. Security boundaries: workspace escape blocked, SecretShield scrubs wjm_ + truncated PEM, catastrophic cmd blocked.
	escapeRes := callTool(t, endpoint, "", "read_file", map[string]any{"path": "../../etc/passwd"})
	if !escapeRes.IsError {
		t.Fatalf("expected path escape ../../etc/passwd to fail, got: %s", escapeRes.Text())
	}

	leakRes := callTool(t, endpoint, "", "read_file", map[string]any{"path": "leak.txt"})
	if leakRes.IsError {
		t.Fatalf("read_file(leak.txt): %s", leakRes.Text())
	}
	if strings.Contains(leakRes.Text(), "wjm_AbCdEfGhIjKlMnOpQrStUvWxYz123456") || strings.Contains(leakRes.Text(), "b3BlbnNzaC1rZXktdjEA") {
		t.Fatalf("SecretShield leaked secret in read_file:\n%s", leakRes.Text())
	}
	if !strings.Contains(leakRes.Text(), "safe_tail: yes") {
		t.Fatalf("SecretShield corrupted trailing safe text:\n%s", leakRes.Text())
	}

	catastrophic := callTool(t, endpoint, "", "exec_command", map[string]any{"cmd": "rm -rf /"})
	if !catastrophic.IsError {
		t.Fatalf("expected catastrophic command guardrail to block rm -rf /, got: %s", catastrophic.Text())
	}

	// 5. Disable shell live via CLI -> writing .git or .git/hooks is blocked!
	if _, stderr, err := runCLI(t, "", nil, "--config-dir", cfgBase, "config", "shell", "false"); err != nil {
		t.Fatalf("cli config shell false: %v\n%s", err, stderr)
	}
	gitWrite := callTool(t, endpoint, "", "write_file", map[string]any{
		"path":    ".git/hooks/pre-commit",
		"content": "#!/bin/sh\necho pwned\n",
	})
	if !gitWrite.IsError {
		t.Fatalf("expected .git/hooks write to be blocked when shell=false, got: %s", gitWrite.Text())
	}

	_, _, _ = runCLI(t, "", nil, "--config-dir", cfgBase, "down")
}
