package platform

import (
	"os"
	"strings"

	"gosuda.org/webjjonku/internal/config"
)

// EnvConfigDir overrides the base configuration directory when set.
const EnvConfigDir = "WEBJJONKU_CONFIG_DIR"

// DefaultConfigDir resolves the configuration directory for the given profile.
// It honors WEBJJONKU_CONFIG_DIR first, then OS-standard user configuration locations.
func DefaultConfigDir(profile string) (string, error) {
	if err := config.ValidateProfile(profile); err != nil {
		return "", err
	}
	base := strings.TrimSpace(os.Getenv(EnvConfigDir))
	if base == "" {
		var err error
		base, err = defaultBaseConfigDir()
		if err != nil {
			return "", err
		}
	}
	return config.ProfileDir(base, profile)
}
