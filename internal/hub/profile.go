package hub

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/platform"
)

const (
	// ProfileFileName is an optional file walked upward from cwd to auto-select a profile.
	ProfileFileName = ".webjjonku-profile"
	// ProfileEnvVar overrides profile auto-detection when --profile is not provided.
	ProfileEnvVar = "WEBJJONKU_PROFILE"
	// DefaultProfile is the fallback profile name.
	DefaultProfile = "default"
)

// ResolveProfile determines the active profile name and where it came from.
// Priority: explicit flag > WEBJJONKU_PROFILE env > upward .webjjonku-profile file > "default".
func ResolveProfile(cwd, flagProfile string) (profile, source string, err error) {
	if p := strings.TrimSpace(flagProfile); p != "" {
		if err := config.ValidateProfile(p); err != nil {
			return "", "", err
		}
		return p, "flag", nil
	}
	if p := strings.TrimSpace(os.Getenv(ProfileEnvVar)); p != "" {
		if err := config.ValidateProfile(p); err != nil {
			return "", "", fmt.Errorf("%s: %w", ProfileEnvVar, err)
		}
		return p, "env:" + ProfileEnvVar, nil
	}
	if cwd != "" {
		if p, path, found, err := findProfileFile(cwd); err != nil {
			return "", "", err
		} else if found {
			return p, path, nil
		}
	}
	return DefaultProfile, "default", nil
}

// ResolveConfigDir resolves the profile-isolated configuration directory.
func ResolveConfigDir(customConfigDir, profile string) (string, error) {
	if err := config.ValidateProfile(profile); err != nil {
		return "", err
	}
	if strings.TrimSpace(customConfigDir) != "" {
		return config.ProfileDir(customConfigDir, profile)
	}
	return platform.DefaultConfigDir(profile)
}

func findProfileFile(startDir string) (profile, filePath string, found bool, err error) {
	dir, err := filepath.Abs(startDir)
	if err != nil {
		return "", "", false, nil
	}
	for depth := 0; depth < 64; depth++ {
		candidate := filepath.Join(dir, ProfileFileName)
		info, statErr := os.Stat(candidate)
		if statErr == nil && !info.IsDir() {
			p, readErr := readProfileFile(candidate)
			if readErr != nil {
				return "", "", false, fmt.Errorf("read %s: %w", candidate, readErr)
			}
			if p != "" {
				if err := config.ValidateProfile(p); err != nil {
					return "", "", false, fmt.Errorf("invalid profile in %s: %w", candidate, err)
				}
				return p, candidate, true, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", "", false, nil
}

func readProfileFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		return line, nil
	}
	return "", sc.Err()
}
