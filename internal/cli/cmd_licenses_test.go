package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestLicenseCommandListFilterAndJSON(t *testing.T) {
	t.Parallel()

	runCLI := func(args ...string) (string, error) {
		cmd := NewRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(&buf)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return buf.String(), err
	}

	// 1. --list prints project, Go stdlib, and transitive third-party modules.
	out, err := runCLI("license", "--list")
	if err != nil {
		t.Fatalf("webjjonku license --list failed: %v\n%s", err, out)
	}
	for _, want := range []string{
		"gosuda.org/webjjonku",
		"std",
		"std/vendor/golang.org/x/crypto",
		"github.com/spf13/cobra",
		"github.com/inconshreveable/mousetrap",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("license --list missing %q:\n%s", want, out)
		}
	}

	// 2. Alias `licenses` with exact module filter prints full Go stdlib LICENSE text.
	stdOut, err := runCLI("licenses", "std")
	if err != nil {
		t.Fatalf("webjjonku licenses std failed: %v\n%s", err, stdOut)
	}
	if !strings.Contains(stdOut, "The Go Authors") || !strings.Contains(stdOut, "PATENTS") {
		t.Errorf("licenses std missing expected Go license/patents text:\n%s", stdOut)
	}

	// 3. --json --list returns valid structured JSON.
	jsonOut, err := runCLI("license", "--list", "--json")
	if err != nil {
		t.Fatalf("webjjonku license --list --json failed: %v\n%s", err, jsonOut)
	}
	var parsed struct {
		GoVersion string `json:"go_version"`
		Count     int    `json:"count"`
		Entries   []struct {
			Module string   `json:"module"`
			Files  []string `json:"files"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &parsed); err != nil {
		t.Fatalf("invalid JSON output: %v\n%s", err, jsonOut)
	}
	if parsed.GoVersion == "" || parsed.Count < 25 || len(parsed.Entries) != parsed.Count {
		t.Fatalf("unexpected JSON summary: go=%q count=%d entries=%d", parsed.GoVersion, parsed.Count, len(parsed.Entries))
	}

	// 4. Unknown module filter returns an error.
	if _, err := runCLI("license", "does-not-exist-module-999"); err == nil {
		t.Fatal("expected error for unknown module filter")
	}
}
