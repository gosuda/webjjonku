package execmgr

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// MinYieldMS is the minimum allowed single-call yield duration in milliseconds.
	MinYieldMS = 250
	// MaxYieldMS is the strict upper yield ceiling in milliseconds (prevents 504 timeouts).
	MaxYieldMS = 30000
	// DefaultExecYieldMS is the default yield duration for exec_command (30s).
	DefaultExecYieldMS = 30000
	// DefaultWriteYieldMS is the default yield duration for write_stdin with non-empty chars.
	DefaultWriteYieldMS = 250
	// DefaultPollYieldMS is the default yield duration for write_stdin polling (empty chars).
	DefaultPollYieldMS = 5000
	// DefaultMaxOutputTokens is the default output token cap for exec results.
	DefaultMaxOutputTokens = 8000
)

// ShellKind categorizes the command invocation syntax for an allowlisted shell.
const (
	ShellKindPOSIX      = "posix"
	ShellKindPowerShell = "powershell"
	ShellKindCmd        = "cmd"
)

// ErrUnsupportedShell indicates that a requested shell is not in the basename allowlist
// or failed path-safety validation.
var ErrUnsupportedShell = errors.New("unsupported shell")

// ShellSpec describes a validated and resolved shell executable.
type ShellSpec struct {
	Name       string `json:"name"`
	Binary     string `json:"binary"`
	Kind       string `json:"kind"`
	SyntaxHint string `json:"syntax_hint"`
}

var allowedShells = map[string]string{
	"zsh":        ShellKindPOSIX,
	"bash":       ShellKindPOSIX,
	"sh":         ShellKindPOSIX,
	"pwsh":       ShellKindPowerShell,
	"powershell": ShellKindPowerShell,
	"cmd":        ShellKindCmd,
}

// ClampYieldMS applies defaultMS when requestedMS <= 0 and strictly clamps the
// resulting duration into [MinYieldMS, MaxYieldMS] milliseconds.
func ClampYieldMS(requestedMS, defaultMS int) time.Duration {
	ms := requestedMS
	if ms <= 0 {
		ms = defaultMS
	}
	if ms < MinYieldMS {
		ms = MinYieldMS
	}
	if ms > MaxYieldMS {
		ms = MaxYieldMS
	}
	return time.Duration(ms) * time.Millisecond
}

// NormalizeShellName extracts the shell basename (rejecting empty values, control
// characters, trailing separators, and path traversal segments), lowercases it,
// strips any trailing ".exe", and validates membership in the shell allowlist.
func NormalizeShellName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: empty shell name", ErrUnsupportedShell)
	}
	if strings.ContainsAny(trimmed, "\x00\r\n") {
		return "", fmt.Errorf("%w: shell name contains control characters", ErrUnsupportedShell)
	}
	lastChar := trimmed[len(trimmed)-1]
	if lastChar == '/' || lastChar == '\\' {
		return "", fmt.Errorf("%w: %q has trailing path separator", ErrUnsupportedShell, raw)
	}

	// Reject any path traversal segment before extracting basename.
	unified := strings.ReplaceAll(trimmed, `\`, "/")
	for _, seg := range strings.Split(unified, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: %q contains path traversal", ErrUnsupportedShell, raw)
		}
	}

	base := trimmed
	if sep := strings.LastIndexAny(trimmed, `/\`); sep >= 0 {
		base = trimmed[sep+1:]
	}
	norm := strings.ToLower(base)
	norm = strings.TrimSuffix(norm, ".exe")
	if _, ok := allowedShells[norm]; !ok {
		return "", fmt.Errorf("%w: %q (allowed: zsh, bash, sh, pwsh, powershell, cmd)", ErrUnsupportedShell, raw)
	}
	return norm, nil
}

// BuildShellArgs constructs the argument vector for executing cmd under shellName.
// PowerShell invocations wrap cmd so $LASTEXITCODE and $? are preserved accurately.
func BuildShellArgs(shellName, cmd string) ([]string, error) {
	norm, err := NormalizeShellName(shellName)
	if err != nil {
		return nil, err
	}
	switch allowedShells[norm] {
	case ShellKindPOSIX:
		return []string{"-c", cmd}, nil
	case ShellKindCmd:
		return []string{"/c", cmd}, nil
	case ShellKindPowerShell:
		return []string{"-NoProfile", "-Command", wrapPowerShellCommand(cmd)}, nil
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedShell, shellName)
	}
}

func wrapPowerShellCommand(cmd string) string {
	return "& {\n" + cmd + "\n}; if ($LASTEXITCODE) { exit $LASTEXITCODE }; if (-not $?) { exit 1 }"
}

func shellSyntaxHint(kind string) string {
	switch kind {
	case ShellKindPOSIX:
		return "POSIX shell (-c)"
	case ShellKindPowerShell:
		return "PowerShell (-NoProfile -Command)"
	case ShellKindCmd:
		return "Windows cmd.exe (/c)"
	default:
		return ""
	}
}

// ResolveShell validates requested against the basename allowlist and resolves the
// executable via exec.LookPath plus safe OS fallbacks. It never executes an arbitrary
// caller-supplied directory path directly. When requested is empty, DefaultShell is used.
func ResolveShell(requested string) (ShellSpec, error) {
	if strings.TrimSpace(requested) == "" {
		return DefaultShell()
	}
	name, err := NormalizeShellName(requested)
	if err != nil {
		return ShellSpec{}, err
	}
	bin, ok := lookupAllowedShell(name)
	if !ok {
		return ShellSpec{}, fmt.Errorf("%w: %q not found on PATH", ErrUnsupportedShell, name)
	}
	kind := allowedShells[name]
	return ShellSpec{
		Name:       name,
		Binary:     bin,
		Kind:       kind,
		SyntaxHint: shellSyntaxHint(kind),
	}, nil
}

// DefaultShell selects and resolves the safest available default shell for the current OS.
func DefaultShell() (ShellSpec, error) {
	candidates := defaultShellCandidates()
	for _, name := range candidates {
		if bin, ok := lookupAllowedShell(name); ok {
			kind := allowedShells[name]
			return ShellSpec{
				Name:       name,
				Binary:     bin,
				Kind:       kind,
				SyntaxHint: shellSyntaxHint(kind),
			}, nil
		}
	}
	return ShellSpec{}, fmt.Errorf("%w: no supported shell available on PATH", ErrUnsupportedShell)
}

func defaultShellCandidates() []string {
	if runtime.GOOS == "windows" {
		candidates := make([]string, 0, 4)
		if comspec := strings.TrimSpace(os.Getenv("COMSPEC")); comspec != "" {
			if norm, err := NormalizeShellName(comspec); err == nil {
				candidates = append(candidates, norm)
			}
		}
		return appendUnique(candidates, "pwsh", "powershell", "cmd")
	}

	candidates := make([]string, 0, 4)
	if envShell := strings.TrimSpace(os.Getenv("SHELL")); envShell != "" {
		if norm, err := NormalizeShellName(envShell); err == nil && allowedShells[norm] == ShellKindPOSIX {
			candidates = append(candidates, norm)
		}
	}
	return appendUnique(candidates, "bash", "sh", "zsh")
}

func appendUnique(dst []string, items ...string) []string {
	for _, item := range items {
		seen := false
		for _, existing := range dst {
			if existing == item {
				seen = true
				break
			}
		}
		if !seen {
			dst = append(dst, item)
		}
	}
	return dst
}

func lookupAllowedShell(name string) (string, bool) {
	if p, err := exec.LookPath(name); err == nil {
		return p, true
	}
	if runtime.GOOS == "windows" {
		if p, err := exec.LookPath(name + ".exe"); err == nil {
			return p, true
		}
		if name == "cmd" {
			if sysRoot := strings.TrimSpace(os.Getenv("SystemRoot")); sysRoot != "" {
				candidate := filepath.Join(sysRoot, "System32", "cmd.exe")
				if isExecutableFile(candidate) {
					return candidate, true
				}
			}
			return "cmd.exe", true
		}
		return "", false
	}

	// Safe Unix absolute fallbacks for standard POSIX shells when PATH is minimal.
	switch name {
	case "sh":
		if isExecutableFile("/bin/sh") {
			return "/bin/sh", true
		}
	case "bash":
		for _, cand := range []string{"/bin/bash", "/usr/bin/bash"} {
			if isExecutableFile(cand) {
				return cand, true
			}
		}
	case "zsh":
		for _, cand := range []string{"/bin/zsh", "/usr/bin/zsh"} {
			if isExecutableFile(cand) {
				return cand, true
			}
		}
	}
	return "", false
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}
