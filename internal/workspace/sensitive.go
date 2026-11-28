package workspace

import (
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

type sensitiveEnv struct {
	goos         string
	homeDir      string
	configDir    string
	localAppData string
	appData      string
	extraDenied  []string
}

func currentSensitiveEnv(configDir string) sensitiveEnv {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		homeDir = ""
	}
	env := sensitiveEnv{
		goos:         runtime.GOOS,
		homeDir:      homeDir,
		configDir:    configDir,
		localAppData: os.Getenv("LOCALAPPDATA"),
		appData:      os.Getenv("APPDATA"),
	}
	if homeDir != "" {
		if absHome, absErr := filepath.Abs(homeDir); absErr == nil {
			if resolved, _, resErr := resolvePathWithHops(absHome, MaxSymlinkHops); resErr == nil && resolved != homeDir {
				// Also deny sensitive subpaths under the canonicalized home directory.
				subEnv := env
				subEnv.homeDir = resolved
				subEnv.configDir = ""
				env.extraDenied = append(env.extraDenied, buildSensitivePaths(subEnv)...)
			}
		}
	}
	if configDir != "" {
		if absCfg, absErr := filepath.Abs(configDir); absErr == nil {
			env.configDir = absCfg
			if resolved, _, resErr := resolvePathWithHops(absCfg, MaxSymlinkHops); resErr == nil && resolved != absCfg {
				env.extraDenied = append(env.extraDenied, resolved)
			}
		}
	}
	return env
}

// IsSensitivePath reports whether targetPath matches or lies beneath an
// OS-specific sensitive credential, browser profile, or WebJjonku config path.
func IsSensitivePath(targetPath string) bool {
	return isSensitivePathForEnv(targetPath, currentSensitiveEnv(""))
}

func isSensitivePathForEnv(targetPath string, env sensitiveEnv) bool {
	if strings.TrimSpace(targetPath) == "" {
		return false
	}
	normTarget := normalizePathForOS(targetPath, env.goos)
	if normTarget == "" {
		return false
	}
	denied := buildSensitivePaths(env)
	denied = append(denied, env.extraDenied...)
	for _, entry := range denied {
		normDenied := normalizePathForOS(entry, env.goos)
		if normDenied == "" {
			continue
		}
		if normTarget == normDenied {
			return true
		}
		prefix := normDenied
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		if strings.HasPrefix(normTarget, prefix) {
			return true
		}
	}
	return false
}

func buildSensitivePaths(env sensitiveEnv) []string {
	var denied []string
	join := func(base string, elems ...string) string {
		parts := make([]string, 0, len(elems)+1)
		parts = append(parts, strings.TrimRight(strings.ReplaceAll(base, `\`, "/"), "/"))
		parts = append(parts, elems...)
		return strings.Join(parts, "/")
	}

	if env.homeDir != "" {
		denied = append(denied,
			join(env.homeDir, ".ssh"),
			join(env.homeDir, ".gnupg"),
			join(env.homeDir, ".aws"),
			join(env.homeDir, ".config", "gh"),
			join(env.homeDir, ".config", "gcloud"),
			join(env.homeDir, ".config", "webjjonku"),
			join(env.homeDir, ".kube"),
			join(env.homeDir, ".docker"),
			join(env.homeDir, ".npmrc"),
			join(env.homeDir, ".netrc"),
			join(env.homeDir, ".git-credentials"),
		)
	}
	if env.configDir != "" {
		denied = append(denied, env.configDir)
	}

	switch env.goos {
	case "darwin":
		if env.homeDir != "" {
			denied = append(denied,
				join(env.homeDir, "Library", "Keychains"),
				join(env.homeDir, "Library", "Application Support", "Google", "Chrome"),
			)
		}
		denied = append(denied,
			"/etc/shadow",
			"/etc/sudoers",
			"/private/etc/shadow",
			"/private/etc/sudoers",
		)
	case "linux":
		if env.homeDir != "" {
			denied = append(denied,
				join(env.homeDir, ".config", "google-chrome"),
				join(env.homeDir, ".config", "chromium"),
				join(env.homeDir, ".local", "share", "keyrings"),
			)
		}
		denied = append(denied,
			"/etc/shadow",
			"/etc/sudoers",
		)
	case "windows":
		if env.localAppData != "" {
			denied = append(denied,
				join(env.localAppData, "Google", "Chrome", "User Data"),
				join(env.localAppData, "Microsoft", "Edge", "User Data"),
				join(env.localAppData, "BraveSoftware", "Brave-Browser", "User Data"),
			)
		}
		if env.appData != "" {
			denied = append(denied, join(env.appData, "webjjonku"))
		}
		denied = append(denied, `C:\Windows\System32\config`)
	}
	return denied
}

func normalizePathForOS(p, goos string) string {
	if p == "" {
		return ""
	}
	if goos == "windows" {
		s := strings.ReplaceAll(p, `\`, "/")
		s = strings.TrimPrefix(s, "//?/")
		s = strings.TrimPrefix(s, "//./")
		if len(s) >= 2 && s[1] == ':' {
			drive := strings.ToLower(s[:2])
			rest := s[2:]
			if rest == "" {
				return drive + "/"
			}
			if !strings.HasPrefix(rest, "/") {
				rest = "/" + rest
			}
			return drive + strings.ToLower(path.Clean(rest))
		}
		return strings.ToLower(path.Clean(s))
	}
	cleaned := path.Clean(p)
	if goos == "darwin" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

func isCaseInsensitiveOS(goos string) bool {
	return goos == "darwin" || goos == "windows"
}
