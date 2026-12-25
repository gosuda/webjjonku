package gitops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"gosuda.org/webjjonku/internal/platform"
	"gosuda.org/webjjonku/internal/security"
)

const (
	defaultLogCount = 10
	maxLogCount     = 50

	// EmptyTreeOID is Git's well-known SHA-1 empty tree object ID.
	EmptyTreeOID = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

var (
	// ErrEmptyRepoDir indicates an empty repository directory path was provided.
	ErrEmptyRepoDir = errors.New("repository directory is empty")
	// ErrInvalidPath indicates a path is malformed or escapes the repository directory.
	ErrInvalidPath = errors.New("invalid repository path")
	// ErrEmptyCommitMessage indicates a commit message is empty or invalid.
	ErrEmptyCommitMessage = errors.New("commit message is empty")
	// ErrInvalidRemote indicates a Git remote name failed validation or does not exist.
	ErrInvalidRemote = errors.New("invalid git remote")
	// ErrInvalidBranch indicates a Git branch name failed safety validation or does not exist.
	ErrInvalidBranch = errors.New("invalid git branch")
	// ErrDetachedHead indicates HEAD is detached and no explicit branch was provided.
	ErrDetachedHead = errors.New("repository is in detached HEAD state")
	// ErrInvalidSince indicates an unsupported ShowDiff since mode was requested.
	ErrInvalidSince = errors.New("invalid show_diff since mode")
	// ErrManagerClosed indicates the CheckpointManager has already been closed.
	ErrManagerClosed = errors.New("checkpoint manager is closed")
	// ErrSnapshotPending indicates that Git still reads the files of a repository.
	ErrSnapshotPending = errors.New("a Git snapshot of this project is not ready yet; try again in a minute")
	// ErrWaited indicates that a change waited for a snapshot, see Wait.
	ErrWaited = errors.New("files, permissions, and folders can be different now; look at them again")
	// errProjectClosed ends the first snapshot of a folder that closed.
	errProjectClosed = errors.New("the folder is closed")
)

// CommitRequest configures a git commit operation.
type CommitRequest struct {
	Message  string
	Paths    []string
	StageAll bool
}

// SafeGitArgs returns the mandatory Git global arguments that disable fsmonitor,
// repository hooks, external diff helpers, and interactive pagers.
func SafeGitArgs() []string {
	return []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=" + platform.NullDevice(),
		"-c", "diff.external=",
		"-c", "core.pager=cat",
	}
}

// StripWindowsVerbatimPrefix removes Windows verbatim path prefixes before
// passing paths to Git: `\\?\UNC\server\share` becomes `\\server\share` and
// `\\?\C:\path` becomes `C:\path`.
func StripWindowsVerbatimPrefix(p string) string {
	const verbatimPrefix = `\\?\`
	if !strings.HasPrefix(p, verbatimPrefix) {
		return p
	}
	rest := p[len(verbatimPrefix):]
	if len(rest) >= 4 && strings.EqualFold(rest[:4], `UNC\`) {
		return `\\` + rest[4:]
	}
	return rest
}

// Status runs `git status --porcelain=v1 -b` safely inside repoDir, optionally
// scoped to pathFilter placed strictly after `--`.
func Status(ctx context.Context, repoDir, pathFilter string) (string, error) {
	dir, err := validateRepoDir(repoDir)
	if err != nil {
		return "", err
	}

	var topArgs []string
	args := []string{"status", "--porcelain=v1", "-b"}
	if pathFilter != "" {
		rel, err := validateRepoPath(dir, pathFilter)
		if err != nil {
			return "", err
		}
		topArgs = append(topArgs, "--literal-pathspecs")
		args = append(args, "--", rel)
	}

	res, err := runGit(ctx, dir, gitRunOpts{topArgs: topArgs}, args...)
	if err != nil {
		return "", fmt.Errorf("git status: %w", err)
	}
	return strings.TrimRight(res.stdout, "\r\n"), nil
}

// Log runs `git log` safely inside repoDir with count clamped to [1, 50]
// (default 10 when count <= 0).
func Log(ctx context.Context, repoDir string, count int, oneline bool, pathFilter string) (string, error) {
	dir, err := validateRepoDir(repoDir)
	if err != nil {
		return "", err
	}

	if count <= 0 {
		count = defaultLogCount
	} else if count > maxLogCount {
		count = maxLogCount
	}

	var topArgs []string
	args := []string{"log", fmt.Sprintf("--max-count=%d", count)}
	if oneline {
		args = append(args, "--oneline")
	}
	if pathFilter != "" {
		rel, err := validateRepoPath(dir, pathFilter)
		if err != nil {
			return "", err
		}
		topArgs = append(topArgs, "--literal-pathspecs")
		args = append(args, "--", rel)
	}

	res, err := runGit(ctx, dir, gitRunOpts{topArgs: topArgs}, args...)
	if err != nil {
		return "", fmt.Errorf("git log: %w", err)
	}
	return strings.TrimRight(res.stdout, "\r\n"), nil
}

// Commit validates commit message and paths, optionally stages changes, and
// commits safely inside repoDir without executing repository hooks.
func Commit(ctx context.Context, repoDir string, req CommitRequest) (string, error) {
	dir, err := validateRepoDir(repoDir)
	if err != nil {
		return "", err
	}
	if strings.ContainsRune(req.Message, 0) || strings.TrimSpace(req.Message) == "" {
		return "", ErrEmptyCommitMessage
	}

	validPaths := make([]string, 0, len(req.Paths))
	for _, rawPath := range req.Paths {
		if strings.TrimSpace(rawPath) == "" {
			return "", fmt.Errorf("%w: empty path entry", ErrInvalidPath)
		}
		rel, err := validateRepoPath(dir, rawPath)
		if err != nil {
			return "", err
		}
		validPaths = append(validPaths, rel)
	}

	if req.StageAll {
		if _, err := runGit(ctx, dir, gitRunOpts{}, "add", "-A"); err != nil {
			return "", fmt.Errorf("git add -A: %w", err)
		}
	} else if len(validPaths) > 0 {
		addArgs := make([]string, 0, len(validPaths)+2)
		addArgs = append(addArgs, "add", "--")
		addArgs = append(addArgs, validPaths...)
		if _, err := runGit(ctx, dir, gitRunOpts{topArgs: []string{"--literal-pathspecs"}}, addArgs...); err != nil {
			return "", fmt.Errorf("git add: %w", err)
		}
	}

	res, err := runGit(ctx, dir, gitRunOpts{console: signsWithSSH(ctx, dir)}, "commit", "--message="+req.Message)
	if err != nil {
		return "", fmt.Errorf("git commit: %w", err)
	}
	return combineGitOutput(res.stdout, res.stderr), nil
}

// Push validates the target remote and local branch strictly before pushing
// `refs/heads/<branch>:refs/heads/<branch>` without force flags or hooks.
func Push(ctx context.Context, repoDir, remote, branch string) (string, error) {
	dir, err := validateRepoDir(repoDir)
	if err != nil {
		return "", err
	}

	if remote == "" {
		remote = "origin"
	}
	if err := validateRemoteName(remote); err != nil {
		return "", err
	}

	remotesRes, err := runGit(ctx, dir, gitRunOpts{}, "remote")
	if err != nil {
		return "", fmt.Errorf("list git remotes: %w", err)
	}
	if !containsExactLine(remotesRes.stdout, remote) {
		return "", fmt.Errorf("%w: remote %q is not configured", ErrInvalidRemote, remote)
	}

	if branch == "" {
		symRes, err := runGit(ctx, dir, gitRunOpts{}, "symbolic-ref", "--short", "HEAD")
		if err != nil {
			return "", fmt.Errorf("%w: %w", ErrDetachedHead, err)
		}
		branch = strings.TrimRight(symRes.stdout, "\r\n")
	}
	if err := validateBranchSyntax(branch); err != nil {
		return "", err
	}

	if _, err := runGit(ctx, dir, gitRunOpts{}, "check-ref-format", "--branch", branch); err != nil {
		return "", fmt.Errorf("%w: %q failed git check-ref-format", ErrInvalidBranch, branch)
	}
	ref := "refs/heads/" + branch
	if _, err := runGit(ctx, dir, gitRunOpts{}, "show-ref", "--verify", "--quiet", ref); err != nil {
		return "", fmt.Errorf("%w: local branch %q does not exist", ErrInvalidBranch, branch)
	}

	refspec := ref + ":" + ref
	addresses, _ := runGit(ctx, dir, gitRunOpts{}, "remote", "get-url", "--push", "--all", remote)
	console := slices.ContainsFunc(strings.Split(addresses.stdout, "\n"), usesSSH)
	res, err := runGit(ctx, dir, gitRunOpts{console: console}, "push", remote, refspec)
	if err != nil {
		return "", fmt.Errorf("git push: %w", err)
	}
	return combineGitOutput(res.stdout, res.stderr), nil
}

// signsWithSSH reports whether ssh-keygen signs the commits of a repository. It asks for the
// passphrase of a key in a console window. The program of gpg has a dialog of its own.
func signsWithSSH(ctx context.Context, dir string) bool {
	signs, _ := runGit(ctx, dir, gitRunOpts{}, "config", "--type=bool", "--get", "commit.gpgSign")
	if strings.TrimSpace(signs.stdout) != "true" {
		return false
	}
	format, _ := runGit(ctx, dir, gitRunOpts{}, "config", "--get", "gpg.format")
	return strings.TrimSpace(format.stdout) == "ssh"
}

// usesSSH reports whether Git starts ssh for the address of a remote. Like ssh-keygen, it
// asks in a console window. The short form is host:path, but a host of one letter is a drive.
func usesSSH(address string) bool {
	if scheme, _, ok := strings.Cut(address, "://"); ok {
		return scheme == "ssh" || scheme == "git+ssh" || scheme == "ssh+git"
	}
	host, _, ok := strings.Cut(address, ":")
	drive := len(host) == 1 && host != "[" // that begins an IPv6 address
	return ok && host != "" && !drive && !strings.ContainsAny(host, `/\`)
}

// DiffStat runs a safe `git diff --stat HEAD` (falling back to the empty tree
// on unborn HEAD) for concise handoff and status summaries.
func DiffStat(ctx context.Context, repoDir string) (string, error) {
	dir, err := validateRepoDir(repoDir)
	if err != nil {
		return "", err
	}

	baseRef := "HEAD"
	if _, err := resolveHeadOID(ctx, dir); err != nil {
		baseRef = resolveEmptyTreeOID(ctx, dir)
	}

	res, err := runGit(ctx, dir, gitRunOpts{},
		"diff", "--no-ext-diff", "--no-textconv", "--stat", baseRef)
	if err != nil {
		return "", fmt.Errorf("git diff --stat: %w", err)
	}
	return strings.TrimRight(res.stdout, "\r\n"), nil
}

type gitRunOpts struct {
	topArgs  []string
	extraEnv []string
	stdin    io.Reader
	console  bool // the command may ask a question in a console window
}

// outputDelay limits the wait for a program that holds the output of Git open after Git
// ended, such as a filter or the shared connection of ssh.
const outputDelay = 2 * time.Second

type gitRunResult struct {
	stdout   string
	stderr   string
	exitCode int
}

func runGit(ctx context.Context, dir string, opts gitRunOpts, args ...string) (gitRunResult, error) {
	safe := SafeGitArgs()
	fullArgs := make([]string, 0, len(safe)+len(opts.topArgs)+len(args))
	fullArgs = append(fullArgs, safe...)
	fullArgs = append(fullArgs, opts.topArgs...)
	fullArgs = append(fullArgs, args...)

	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = StripWindowsVerbatimPrefix(dir)
	cmd.Env = buildGitEnv(ctx, opts.extraEnv)
	if opts.stdin != nil {
		cmd.Stdin = opts.stdin
	}
	if !opts.console {
		platform.HideConsole(cmd)
	}
	platform.CancelChildren(cmd)
	cmd.WaitDelay = outputDelay

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // Git succeeded, and only a program that it started still runs.
	}
	res := gitRunResult{
		stdout: stdout.String(),
		stderr: stderr.String(),
	}
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			res.exitCode = exitErr.ExitCode()
		} else {
			res.exitCode = -1
		}
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		detail := strings.TrimSpace(res.stderr)
		if detail == "" {
			detail = strings.TrimSpace(res.stdout)
		}
		if detail != "" {
			return res, fmt.Errorf("%w: %s", err, detail)
		}
		return res, err
	}
	return res, nil
}

type gitEnvCtxKey struct{}

// ContextWithEnv binds a per-directory captured shell environment to ctx so all
// git invocations under ctx inherit that directory's credentials and git config.
func ContextWithEnv(ctx context.Context, env []string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if len(env) == 0 {
		return ctx
	}
	cp := make([]string, len(env))
	copy(cp, env)
	return context.WithValue(ctx, gitEnvCtxKey{}, cp)
}

func envFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	if v, ok := ctx.Value(gitEnvCtxKey{}).([]string); ok && len(v) > 0 {
		return v
	}
	return nil
}

// EffectiveIdentity returns the effective git author name and email for repoDir
// under ctx's environment (honoring .git/config, GIT_CONFIG_GLOBAL, GIT_AUTHOR_EMAIL, etc.).
func EffectiveIdentity(ctx context.Context, repoDir string) (name, email string) {
	dir, err := validateRepoDir(repoDir)
	if err != nil {
		return "", ""
	}
	// Check env overrides first (matching git's precedence for commits).
	baseEnv := envFromContext(ctx)
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}
	name, email = envAuthor(baseEnv)
	if name == "" {
		name = gitConfigValue(ctx, dir, "user.name")
	}
	if email == "" {
		email = gitConfigValue(ctx, dir, "user.email")
	}
	return name, email
}

func envAuthor(env []string) (name, email string) {
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch k {
		case "GIT_AUTHOR_NAME":
			if name == "" {
				name = strings.TrimSpace(v)
			}
		case "GIT_AUTHOR_EMAIL":
			if email == "" {
				email = strings.TrimSpace(v)
			}
		}
	}
	return name, email
}

func gitConfigValue(ctx context.Context, dir, key string) string {
	res, err := runGit(ctx, dir, gitRunOpts{}, "config", "--get", key)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(res.stdout)
}

func buildGitEnv(ctx context.Context, extra []string) []string {
	base := envFromContext(ctx)
	if len(base) == 0 {
		base = os.Environ()
	}
	overrides := make([]string, 0, len(extra)+1)
	overrides = append(overrides, "GIT_TERMINAL_PROMPT=0")
	overrides = append(overrides, extra...)
	return mergeEnv(security.ScrubEnv(base), overrides)
}

func mergeEnv(base, overrides []string) []string {
	overrideKeys := make(map[string]struct{}, len(overrides))
	for _, kv := range overrides {
		if key, _, ok := strings.Cut(kv, "="); ok {
			overrideKeys[strings.ToUpper(key)] = struct{}{}
		}
	}

	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		if _, replaced := overrideKeys[strings.ToUpper(key)]; replaced {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, overrides...)
	return out
}

func validateRepoDir(repoDir string) (string, error) {
	cleaned := StripWindowsVerbatimPrefix(repoDir)
	if strings.TrimSpace(cleaned) == "" {
		return "", ErrEmptyRepoDir
	}
	if strings.ContainsRune(cleaned, 0) {
		return "", fmt.Errorf("%w: NUL byte in repository directory", ErrInvalidPath)
	}
	abs, err := filepath.Abs(cleaned)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidPath, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("stat repository directory %q: %w", abs, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: %q is not a directory", ErrInvalidPath, abs)
	}
	return StripWindowsVerbatimPrefix(abs), nil
}

func validateRepoPath(absRepoDir, rawPath string) (string, error) {
	if strings.ContainsRune(rawPath, 0) {
		return "", fmt.Errorf("%w: NUL byte in path", ErrInvalidPath)
	}
	p := StripWindowsVerbatimPrefix(rawPath)
	if p == "" {
		return "", fmt.Errorf("%w: empty path", ErrInvalidPath)
	}

	var candidate string
	if filepath.IsAbs(p) {
		candidate = filepath.Clean(p)
	} else {
		candidate = filepath.Join(absRepoDir, p)
	}

	canonRepo := canonicalRepo(absRepoDir)
	rel, ok := withinRepo(absRepoDir, candidate)
	if !ok {
		var resolved bool
		rel, candidate, resolved = resolveWithinRepo(canonRepo, candidate)
		if !resolved {
			return "", fmt.Errorf("%w: %q escapes repository root", ErrInvalidPath, rawPath)
		}
	}

	if rel == "." {
		return ".", nil
	}

	if err := checkParentWithinRepo(canonRepo, candidate, rawPath); err != nil {
		return "", err
	}

	return filepath.ToSlash(rel), nil
}

func canonicalRepo(absRepoDir string) string {
	if resolved, err := filepath.EvalSymlinks(absRepoDir); err == nil {
		return StripWindowsVerbatimPrefix(resolved)
	}
	return absRepoDir
}

func withinRepo(root, candidate string) (string, bool) {
	rel, err := filepath.Rel(root, candidate)
	if err != nil || isEscapingRel(rel) {
		return "", false
	}
	return rel, true
}

func resolveWithinRepo(canonRepo, candidate string) (string, string, bool) {
	if rel, ok := withinRepo(canonRepo, candidate); ok {
		return rel, filepath.Join(canonRepo, rel), true
	}
	if resolved, ok := resolvePathWithExistingAncestor(candidate); ok {
		if rel, ok := withinRepo(canonRepo, resolved); ok {
			return rel, resolved, true
		}
	}
	return "", "", false
}

func checkParentWithinRepo(canonRepo, candidate, rawPath string) error {
	parent := filepath.Dir(candidate)
	for {
		if resolvedParent, err := filepath.EvalSymlinks(parent); err == nil {
			resolvedParent = StripWindowsVerbatimPrefix(resolvedParent)
			if _, ok := withinRepo(canonRepo, resolvedParent); !ok {
				return fmt.Errorf("%w: %q traverses symlink outside repository root", ErrInvalidPath, rawPath)
			}
			return nil
		}
		if filepath.Dir(parent) == parent {
			return nil
		}
		parent = filepath.Dir(parent)
	}
}

func isEscapingRel(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolvePathWithExistingAncestor(target string) (string, bool) {
	cleaned := StripWindowsVerbatimPrefix(filepath.Clean(target))
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return StripWindowsVerbatimPrefix(resolved), true
	}
	cur := cleaned
	var suffix []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(suffix)+1)
			parts = append(parts, StripWindowsVerbatimPrefix(resolved))
			for _, s := range slices.Backward(suffix) {
				parts = append(parts, s)
			}
			return filepath.Join(parts...), true
		}
	}
}

func validateRemoteName(remote string) error {
	if remote == "" {
		return fmt.Errorf("%w: remote is empty", ErrInvalidRemote)
	}
	if strings.HasPrefix(remote, "-") {
		return fmt.Errorf("%w: remote %q must not start with '-'", ErrInvalidRemote, remote)
	}
	for _, r := range remote {
		if r == 0 || unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%w: remote %q contains invalid characters", ErrInvalidRemote, remote)
		}
	}
	return nil
}

func validateBranchSyntax(branch string) error {
	if branch == "" {
		return fmt.Errorf("%w: branch is empty", ErrInvalidBranch)
	}
	if strings.HasPrefix(branch, "-") || strings.HasPrefix(branch, "+") {
		return fmt.Errorf("%w: branch %q must not start with '-' or '+'", ErrInvalidBranch, branch)
	}
	if strings.ContainsRune(branch, ':') {
		return fmt.Errorf("%w: branch %q must not contain ':'", ErrInvalidBranch, branch)
	}
	for _, r := range branch {
		if r == 0 || unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%w: branch %q contains invalid characters", ErrInvalidBranch, branch)
		}
	}
	return nil
}

func containsExactLine(text, target string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		if strings.TrimRight(line, "\r") == target {
			return true
		}
	}
	return false
}

func combineGitOutput(stdout, stderr string) string {
	out := strings.TrimRight(stdout, "\r\n")
	errOut := strings.TrimRight(stderr, "\r\n")
	switch {
	case out != "" && errOut != "":
		return out + "\n" + errOut
	case out != "":
		return out
	default:
		return errOut
	}
}

func resolveHeadOID(ctx context.Context, absRepoDir string) (string, error) {
	res, err := runGit(ctx, absRepoDir, gitRunOpts{}, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(res.stdout)
	if oid == "" {
		return "", errors.New("HEAD resolved to empty OID")
	}
	return oid, nil
}

func resolveEmptyTreeOID(ctx context.Context, absRepoDir string) string {
	res, err := runGit(ctx, absRepoDir, gitRunOpts{stdin: bytes.NewReader(nil)}, "hash-object", "-t", "tree", "--stdin")
	if err == nil {
		if oid := strings.TrimSpace(res.stdout); oid != "" {
			return oid
		}
	}
	return EmptyTreeOID
}
