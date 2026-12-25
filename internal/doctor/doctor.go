// Package doctor checks a profile and the programs that it depends on.
package doctor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/tunnel/portal"
)

var languageServers = []string{"gopls", "typescript-language-server", "rust-analyzer", "pyright-langserver", "clangd"}

// Report is the result of one check. An Err field is nil when that check passed.
type Report struct {
	Profile, Source, ConfigDir string
	GitErr, RipgrepErr         error
	LanguageServers            map[string]bool // found, by program name
	ConfigErr                  error
	AllowedGitEmails           []string
	Provider                   string // configured tunnel provider, or empty
	IdentityMode               string // permissions of the Portal identity file
	PortalVersion              string // of the official Portal program on this computer, newest first, or empty
	Live                       *hub.Status
	HubErr                     error
	FailureCount               int
	FailureErr                 error
}

// Collect runs every check. It changes nothing.
func Collect(ctx context.Context, profile, source, configDir string) Report {
	r := Report{
		Profile: profile, Source: source, ConfigDir: configDir,
		LanguageServers: make(map[string]bool, len(languageServers)),
	}
	_, r.RipgrepErr = exec.LookPath("rg")
	_, r.GitErr = exec.LookPath("git")
	for _, name := range languageServers {
		_, err := exec.LookPath(name)
		r.LanguageServers[name] = err == nil
	}

	cfg, err := config.Load(configDir)
	r.ConfigErr = err
	if err == nil {
		r.AllowedGitEmails = cfg.Git.AllowedGitEmails
		r.Provider = cfg.EffectiveTunnelProvider()
	}
	if r.Provider == config.TunnelProviderPortal {
		r.PortalVersion = strings.Join(portal.InstalledVersions(configDir), ", ")
		r.IdentityMode = "not_initialized"
		if fi, err := os.Stat(filepath.Join(configDir, "tunnels", "portal", "identity.json")); err == nil {
			r.IdentityMode = fmt.Sprintf("%04o", fi.Mode().Perm())
		}
	}

	r.Live, r.HubErr = hub.QueryStatus(ctx, configDir)
	recs, err := failure.LoadRecords(configDir, failure.MaxListLimit, "")
	r.FailureCount, r.FailureErr = len(recs), err
	return r
}

// Healthy reports whether the local requirements, the config file and Git, are met.
func (r *Report) Healthy() bool { return r.ConfigErr == nil && r.GitErr == nil }
