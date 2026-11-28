package gitops

import (
	"context"
	"os"
	"testing"
)

func TestContextWithEnvAndEffectiveIdentity(t *testing.T) {
	t.Parallel()

	repo := initTestRepo(t)
	baseEnv := append([]string{}, os.Environ()...)
	baseEnv = append(baseEnv,
		"GIT_AUTHOR_NAME=Work Profile",
		"GIT_AUTHOR_EMAIL=dev@corp.example",
		"WEBJJONKU_KEY=wjm_should_be_scrubbed_1234567890",
	)
	ctx := ContextWithEnv(context.Background(), baseEnv)

	name, email := EffectiveIdentity(ctx, repo)
	if name != "Work Profile" || email != "dev@corp.example" {
		t.Fatalf("EffectiveIdentity = (%q, %q), want (Work Profile, dev@corp.example)", name, email)
	}

	built := buildGitEnv(ctx, nil)
	for _, kv := range built {
		if kv == "WEBJJONKU_KEY=wjm_should_be_scrubbed_1234567890" {
			t.Fatalf("WEBJJONKU_KEY was not scrubbed from context git env")
		}
	}
}
