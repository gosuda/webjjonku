package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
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
	return createDetachedAt(ctx, dir, destDir, "HEAD")
}

func createDetachedAt(ctx context.Context, dir, destDir, revision string) (string, error) {
	cleanDest := StripWindowsVerbatimPrefix(strings.TrimSpace(destDir))
	if cleanDest == "" {
		return "", fmt.Errorf("%w: worktree destination directory is empty", ErrInvalidPath)
	}
	if strings.ContainsRune(cleanDest, 0) {
		return "", fmt.Errorf("%w: NUL byte in worktree destination", ErrInvalidPath)
	}
	absDest, err := filepath.Abs(cleanDest)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidPath, err)
	}
	absDest = StripWindowsVerbatimPrefix(absDest)

	opts, err := worktreeGitOptions(ctx, dir)
	if err != nil {
		return "", err
	}
	if _, err := runGit(ctx, dir, opts, "worktree", "add", "--detach", absDest, revision); err != nil {
		return "", fmt.Errorf("git worktree add --detach: %w", err)
	}
	return absDest, nil
}

func worktreeGitOptions(ctx context.Context, dir string) (gitRunOpts, error) {
	filterNames, err := discoverConfiguredFilters(ctx, dir)
	if err != nil {
		return gitRunOpts{}, err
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
	return gitRunOpts{topArgs: topArgs}, nil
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
		dir, err := validateRepoDir(rootPath)
		if err != nil {
			return "", err
		}
		return createTemporaryWorktree(ctx, baseDir, dir, "HEAD")
	}
}

func createTemporaryWorktree(ctx context.Context, baseDir, dir, revision string) (string, error) {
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
	path, err := createDetachedAt(ctx, dir, filepath.Join(holder, "worktree"), revision)
	if err != nil {
		return "", errors.Join(err, discardInterruptedCheckout(ctx, dir, holder))
	}
	return path, nil
}

// discardInterruptedCheckout cleans up only a private, unpublished failed add.
func discardInterruptedCheckout(ctx context.Context, repo, holder string) error {
	path := filepath.Join(holder, "worktree")
	if _, err := os.Lstat(filepath.Join(path, ".git")); errors.Is(err, os.ErrNotExist) {
		return errors.Join(os.RemoveAll(path), os.Remove(holder))
	} else if err != nil {
		return err
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	opts, err := worktreeGitOptions(cleanup, repo)
	if err != nil {
		return err
	}
	if _, err := runGit(cleanup, repo, opts, "worktree", "remove", "--force", "--", path); err != nil {
		return fmt.Errorf("discard interrupted checkout %q: %w", path, err)
	}
	return os.Remove(holder)
}

// NewWorktreePreparer supplies an abort operation only for the checkout it just created.
func NewWorktreePreparer(baseDir string) func(context.Context, string) (string, func() error, error) {
	return func(ctx context.Context, rootPath string) (string, func() error, error) {
		dir, err := validateRepoDir(rootPath)
		if err != nil {
			return "", nil, err
		}
		head, err := runGit(ctx, dir, gitRunOpts{}, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return "", nil, fmt.Errorf("resolve worktree HEAD: %w", err)
		}
		revision := strings.TrimSpace(head.stdout)
		path, err := createTemporaryWorktree(ctx, baseDir, dir, revision)
		if err != nil {
			return "", nil, err
		}
		abort := func() error {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			return removePreparedWorktree(cleanup, dir, path, revision)
		}
		return path, abort, nil
	}
}

func removePreparedWorktree(ctx context.Context, dir, path, head string) error {
	opts, err := worktreeGitOptions(ctx, dir)
	if err != nil {
		return err
	}
	status, err := runGit(ctx, path, opts, "status", "--porcelain=v2", "--branch", "--ignored", "--untracked-files=normal")
	if err != nil {
		return fmt.Errorf("inspect worktree %q before removal: %w", path, err)
	}
	if status.stdout != "# branch.oid "+head+"\n# branch.head (detached)\n" {
		return fmt.Errorf("retaining modified worktree %q", path)
	}
	if _, err := runGit(ctx, dir, opts, "worktree", "remove", "--", path); err != nil {
		return fmt.Errorf("remove worktree %q: %w", path, err)
	}
	return os.Remove(filepath.Dir(path))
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
