package hub

import (
	"context"
	"os"
	"sort"
	"strings"

	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/security"
)

var notableCredentialEnvKeys = []string{
	"GH_CONFIG_DIR",
	"GH_TOKEN",
	"GITHUB_TOKEN",
	"GIT_CONFIG_GLOBAL",
	"GIT_AUTHOR_EMAIL",
	"GIT_SSH_COMMAND",
	"AWS_PROFILE",
	"AWS_CONFIG_FILE",
	"KUBECONFIG",
	"GOOGLE_APPLICATION_CREDENTIALS",
	"DIRENV_DIR",
	"MISE_SHELL",
	"VIRTUAL_ENV",
}

// NewAttachRequest describes dir and the environment that its commands run with.
func NewAttachRequest(ctx context.Context, dir, alias string, env []string) AttachRequest {
	scrubbedEnv := security.ScrubEnv(env)
	gitName, gitEmail := gitops.EffectiveIdentity(gitops.ContextWithEnv(ctx, scrubbedEnv), dir)
	return AttachRequest{
		Alias:    strings.TrimSpace(alias),
		Root:     dir,
		Env:      scrubbedEnv,
		GitName:  gitName,
		GitEmail: gitEmail,
		PID:      os.Getpid(),
	}
}

// NotableEnvKeys returns the names of credential variables that are set in env.
func NotableEnvKeys(env []string) []string {
	present := make(map[string]struct{}, len(env))
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.TrimSpace(v) != "" {
			present[k] = struct{}{}
		}
	}
	var found []string
	for _, k := range notableCredentialEnvKeys {
		if _, ok := present[k]; ok {
			found = append(found, k)
		}
	}
	sort.Strings(found)
	return found
}
