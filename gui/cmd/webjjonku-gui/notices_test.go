package main

import (
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Every package holds the notices of all systems and of the web page. A new dependency of
// one of them must not be left out.
func TestTheNoticesNameEveryModule(t *testing.T) {
	t.Parallel()
	var linked []string
	for _, target := range []string{"windows/amd64", "windows/arm64", "darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64", "js/wasm"} {
		system, processor, _ := strings.Cut(target, "/")
		cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-f", "{{with .Module}}{{if not .Main}}{{.Path}} ({{.Version}}){{end}}{{end}}", ".")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+system, "GOARCH="+processor)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		for module := range strings.Lines(string(out)) {
			if module = strings.TrimSpace(module); module != "" && !strings.HasPrefix(module, "gosuda.org/webjjonku ") {
				linked = append(linked, module)
			}
		}
	}
	slices.Sort(linked)

	notices, err := os.ReadFile("../../THIRD_PARTY_LICENSES.txt")
	if err != nil {
		t.Fatal(err)
	}
	var named []string
	for _, m := range regexp.MustCompile(`(?m)^- (.+) \[module\]\r?$`).FindAllSubmatch(notices, -1) {
		named = append(named, string(m[1]))
	}
	slices.Sort(named)
	if want := slices.Compact(linked); !slices.Equal(named, want) {
		t.Fatalf("the notices name\n%q, want\n%q\nrun go generate ./internal/licenses in the repository", named, want)
	}
}
