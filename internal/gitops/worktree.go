package gitops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const filterConfigRegex = `^filter\..*\.(clean|smudge|process|required)$`

// CreateDetachedWorktree creates a detached Git worktree at destDir for repoDir
// while neutralizing all configured Git attribute filters and hooks.
// Repository setup scripts are never executed.
func CreateDetachedWorktree(ctx context.Context, repoDir, destDir string) (string, error) {
	dir, err := validateRepoDir(repoDir)
	if err != nil {
		return "", err
	}
	cleanDest := StripWindowsVerbatimPrefix(strings.TrimSpace(destDir))
	if cleanDest == "" {
		return "", fmt.Errorf("%w: worktree destination directory is empty", ErrInvalidPath)
	}
	if strings.ContainsRune(cleanDest, 0) {
		return "", fmt.Errorf("%w: NUL byte in worktree destination", ErrInvalidPath)
	}
	absDest, err := filepath.Abs(cleanDest)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidPath, err)
	}
	absDest = StripWindowsVerbatimPrefix(absDest)

	filterNames, err := discoverConfiguredFilters(ctx, dir)
	if err != nil {
		return "", err
	}

	topArgs := make([]string, 0, 4+len(filterNames)*8)
	topArgs = append(topArgs,
		"-c", "attr.tree=",
		"-c", "core.attributesFile=",
	)
	for _, name := range filterNames {
		topArgs = append(topArgs,
			"-c", "filter."+name+".clean=",
			"-c", "filter."+name+".smudge=",
			"-c", "filter."+name+".process=",
			"-c", "filter."+name+".required=false",
		)
	}

	if _, err := runGit(ctx, dir, gitRunOpts{topArgs: topArgs},
		"worktree", "add", "--detach", absDest, "HEAD"); err != nil {
		return "", fmt.Errorf("git worktree add --detach: %w", err)
	}
	return absDest, nil
}

// DetachedWorktreeCreator implements workspace.WorktreeCreator using a unique
// temporary directory under os.TempDir().
func DetachedWorktreeCreator(ctx context.Context, rootPath string) (string, error) {
	return NewWorktreeCreator("")(ctx, rootPath)
}

// NewWorktreeCreator returns a callback compatible with workspace.WorktreeCreator
// that places detached worktrees under baseDir (or os.TempDir() when baseDir is empty).
func NewWorktreeCreator(baseDir string) func(ctx context.Context, rootPath string) (string, error) {
	return func(ctx context.Context, rootPath string) (string, error) {
		parentBase := StripWindowsVerbatimPrefix(strings.TrimSpace(baseDir))
		if parentBase != "" {
			if err := os.MkdirAll(parentBase, 0o700); err != nil {
				return "", fmt.Errorf("create worktree base dir %q: %w", parentBase, err)
			}
		}
		holder, err := os.MkdirTemp(parentBase, "webjjonku-wt-*")
		if err != nil {
			return "", fmt.Errorf("create temp worktree holder: %w", err)
		}
		dest := filepath.Join(holder, "worktree")
		wtPath, err := CreateDetachedWorktree(ctx, rootPath, dest)
		if err != nil {
			_ = os.RemoveAll(holder)
			return "", err
		}
		return wtPath, nil
	}
}

func discoverConfiguredFilters(ctx context.Context, absRepoDir string) ([]string, error) {
	res, err := runGit(ctx, absRepoDir, gitRunOpts{},
		"config", "--name-only", "--get-regexp", filterConfigRegex)
	if err != nil {
		// Exit code 1 means no matching filter keys are configured.
		if res.exitCode == 1 {
			return nil, nil
		}
		return nil, fmt.Errorf("discover git filters: %w", err)
	}
	return parseFilterNames(res.stdout), nil
}

func parseFilterNames(configOutput string) []string {
	seen := make(map[string]struct{})
	for line := range strings.SplitSeq(configOutput, "\n") {
		key := strings.TrimSpace(line)
		if !strings.HasPrefix(key, "filter.") {
			continue
		}
		rest := key[len("filter."):]
		lastDot := strings.LastIndexByte(rest, '.')
		if lastDot <= 0 {
			continue
		}
		suffix := rest[lastDot+1:]
		switch suffix {
		case "clean", "smudge", "process", "required":
		default:
			continue
		}
		name := rest[:lastDot]
		if name != "" {
			seen[name] = struct{}{}
		}
	}

	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
