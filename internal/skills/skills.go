package skills

import (
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"gosuda.org/webjjonku/internal/platform"
)

const (
	// SkillFilename is the required entrypoint filename inside every skill directory.
	SkillFilename = "SKILL.md"
	// MaxSkillNameBytes is the maximum allowed byte length for a skill name.
	MaxSkillNameBytes = 64
	// MaxSkillPackageFiles is the maximum number of bundled resource paths returned per skill.
	MaxSkillPackageFiles = 50

	maxResourceReadBytes = 4 << 20 // 4 MiB ceiling for reading a skill resource
)

// Scope indicates where a skill was discovered.
type Scope string

const (
	ScopeRepo    Scope = "repo"
	ScopeUser    Scope = "user"
	ScopeBuiltin Scope = "builtin"
)

var (
	// ErrSkillNotFound is returned when a requested skill name is not in the catalog.
	ErrSkillNotFound = errors.New("skill not found")
	// ErrInvalidResource is returned when a requested resource path is invalid or escapes confinement.
	ErrInvalidResource = errors.New("invalid skill resource path")
	// ErrResourceNotFound is returned when a valid resource path does not exist in the skill package.
	ErrResourceNotFound = errors.New("skill resource not found")
)

//go:embed builtin/*
var builtinFS embed.FS

// DiscoverOptions controls where skill directories are searched.
type DiscoverOptions struct {
	WorkspaceRoot       string
	ConfigDir           string
	HomeDir             string
	IncludeClaudeSkills bool
}

// Skill describes one discovered skill entry.
type Skill struct {
	Name                    string
	Description             string
	ShortDescription        string
	Scope                   Scope
	AllowImplicitInvocation bool
	Dir                     string
	SourcePath              string
	BuiltinDir              string

	workspaceRoot string
	repoRelDir    string
}

// Catalog holds the sorted set of discovered skills and any discovery warnings.
type Catalog struct {
	Skills   []Skill
	Warnings []string
}

// Lookup finds a skill by exact name first, then by case-insensitive match.
func (c *Catalog) Lookup(name string) (Skill, bool) {
	if c == nil {
		return Skill{}, false
	}
	target := strings.TrimSpace(name)
	if target == "" {
		return Skill{}, false
	}
	for _, sk := range c.Skills {
		if sk.Name == target {
			return sk, true
		}
	}
	lower := strings.ToLower(target)
	for _, sk := range c.Skills {
		if strings.ToLower(sk.Name) == lower {
			return sk, true
		}
	}
	return Skill{}, false
}

// Names returns the sorted list of skill names in the catalog.
func (c *Catalog) Names() []string {
	if c == nil || len(c.Skills) == 0 {
		return nil
	}
	out := make([]string, len(c.Skills))
	for i, sk := range c.Skills {
		out[i] = sk.Name
	}
	return out
}

// ReadResult holds the sliced content and optional bundled file listing for a skill read.
type ReadResult struct {
	Skill                 Skill
	Resource              string
	Content               string
	Offset                int
	TotalLines            int
	ReturnedLines         int
	Truncated             bool
	BundledFiles          []string
	BundledFilesTruncated bool
	TotalBundledFiles     int
}

// Registry provides thread-safe skill discovery and reading across stateless requests.
type Registry struct {
	mu   sync.RWMutex // guards opts
	opts DiscoverOptions
}

// NewRegistry constructs a Registry with base discovery options.
func NewRegistry(opts DiscoverOptions) *Registry {
	return &Registry{opts: opts}
}

// SetOptions updates the registry's base discovery options.
func (r *Registry) SetOptions(opts DiscoverOptions) {
	r.mu.Lock()
	r.opts = opts
	r.mu.Unlock()
}

func (r *Registry) optionsFor(workspaceRoot string) DiscoverOptions {
	r.mu.RLock()
	opts := r.opts
	r.mu.RUnlock()
	if strings.TrimSpace(workspaceRoot) != "" {
		opts.WorkspaceRoot = workspaceRoot
	}
	return opts
}

// List discovers all skills for workspaceRoot (or the registry's default WorkspaceRoot).
func (r *Registry) List(workspaceRoot string) (*Catalog, error) {
	return Discover(r.optionsFor(workspaceRoot))
}

// Read discovers the catalog for workspaceRoot and reads the requested skill resource.
func (r *Registry) Read(workspaceRoot, name, resource string, offset, limit int) (*ReadResult, error) {
	cat, err := r.List(workspaceRoot)
	if err != nil {
		return nil, err
	}
	return ReadFromCatalog(cat, name, resource, offset, limit)
}

type frontmatter struct {
	Name                    string `yaml:"name"`
	Description             string `yaml:"description"`
	AllowImplicitInvocation *bool  `yaml:"allow_implicit_invocation"`
	Metadata                struct {
		ShortDescription string `yaml:"short-description"`
	} `yaml:"metadata"`
}

type discoveryState struct {
	skills       []Skill
	warnings     []string
	seenNames    map[string]Skill
	scannedRoots map[string]struct{}
}

// Discover scans Repo, User, and Built-in skill directories in strict precedence order.
func Discover(opts DiscoverOptions) (*Catalog, error) {
	st := &discoveryState{
		seenNames:    make(map[string]Skill),
		scannedRoots: make(map[string]struct{}),
	}

	wsRoot := strings.TrimSpace(opts.WorkspaceRoot)
	if wsRoot != "" {
		st.scanRepoRoots(wsRoot, opts.IncludeClaudeSkills)
	}

	cfgDir := strings.TrimSpace(opts.ConfigDir)
	if cfgDir == "" {
		if resolved, err := platform.DefaultConfigDir(""); err == nil {
			cfgDir = resolved
		} else {
			st.warnings = append(st.warnings, fmt.Sprintf("unable to resolve user config dir for skills: %v", err))
		}
	}
	if cfgDir != "" {
		st.scanDiskRoot(filepath.Join(cfgDir, "skills"), ScopeUser)
	}

	homeDir := strings.TrimSpace(opts.HomeDir)
	if homeDir == "" {
		if resolved, err := os.UserHomeDir(); err == nil {
			homeDir = resolved
		} else {
			st.warnings = append(st.warnings, fmt.Sprintf("unable to resolve home dir for skills: %v", err))
		}
	}
	if homeDir != "" {
		st.scanDiskRoot(filepath.Join(homeDir, ".agents", "skills"), ScopeUser)
	}

	st.scanBuiltinRoot()

	slices.SortFunc(st.skills, func(a, b Skill) int {
		la, lb := strings.ToLower(a.Name), strings.ToLower(b.Name)
		if la != lb {
			return strings.Compare(la, lb)
		}
		return strings.Compare(a.Name, b.Name)
	})

	return &Catalog{
		Skills:   st.skills,
		Warnings: st.warnings,
	}, nil
}

func (st *discoveryState) scanRepoRoots(wsRoot string, includeClaude bool) {
	cleanWS := filepath.Clean(wsRoot)
	wsHandle, err := openDirRoot(cleanWS)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			st.warnings = append(st.warnings, fmt.Sprintf("skipping %s skills in workspace %q: %v", ScopeRepo, cleanWS, err))
		}
		return
	}
	defer func() { _ = wsHandle.Close() }()

	relDirs := []string{".agents/skills", ".webjjonku/skills"}
	if includeClaude {
		relDirs = append(relDirs, ".claude/skills")
	}
	for _, relSkillsDir := range relDirs {
		st.scanConfinedRepoSkillsDir(wsHandle, cleanWS, relSkillsDir)
	}
}

func (st *discoveryState) scanConfinedRepoSkillsDir(wsHandle *os.Root, wsRoot, relSkillsDir string) {
	fullSkillsDir := filepath.Join(wsRoot, filepath.FromSlash(relSkillsDir))
	skillsDirRoot, ok := st.openRepoSkillsDir(wsHandle, fullSkillsDir, relSkillsDir)
	if !ok {
		return
	}
	defer func() { _ = skillsDirRoot.Close() }()

	if st.markScanned(fullSkillsDir) {
		return
	}

	entries, err := fs.ReadDir(skillsDirRoot.FS(), ".")
	if err != nil {
		st.warnings = append(st.warnings, fmt.Sprintf("skipping %s skills dir %q: %v", ScopeRepo, fullSkillsDir, err))
		return
	}

	for _, entry := range entries {
		st.scanRepoSkill(wsHandle, wsRoot, fullSkillsDir, relSkillsDir, entry)
	}
}

func (st *discoveryState) openRepoSkillsDir(wsHandle *os.Root, fullSkillsDir, relSkillsDir string) (*os.Root, bool) {
	fi, statErr := wsHandle.Stat(relSkillsDir)
	if statErr != nil {
		st.warnRepoSkillsDir(fullSkillsDir, statErr)
		return nil, false
	}
	if !fi.IsDir() {
		st.warnings = append(st.warnings, fmt.Sprintf("skipping %s skills dir %q: not a directory", ScopeRepo, fullSkillsDir))
		return nil, false
	}
	skillsDirRoot, err := wsHandle.OpenRoot(relSkillsDir)
	if err != nil {
		st.warnRepoSkillsDir(fullSkillsDir, err)
		return nil, false
	}
	return skillsDirRoot, true
}

func (st *discoveryState) warnRepoSkillsDir(fullSkillsDir string, err error) {
	if errors.Is(err, fs.ErrNotExist) {
		if _, lstatErr := os.Lstat(fullSkillsDir); lstatErr != nil {
			return
		}
	}
	st.warnings = append(st.warnings, fmt.Sprintf("skipping %s skills dir %q: %v", ScopeRepo, fullSkillsDir, err))
}

func (st *discoveryState) markScanned(dir string) bool {
	canonDir := filepath.Clean(dir)
	if resolved, evalErr := filepath.EvalSymlinks(canonDir); evalErr == nil {
		canonDir = resolved
	}
	if _, already := st.scannedRoots[canonDir]; already {
		return true
	}
	st.scannedRoots[canonDir] = struct{}{}
	return false
}

func (st *discoveryState) scanRepoSkill(wsHandle *os.Root, wsRoot, fullSkillsDir, relSkillsDir string, entry fs.DirEntry) {
	entryName := entry.Name()
	isSymlink := entry.Type()&fs.ModeSymlink != 0
	if !entry.IsDir() && !isSymlink {
		return
	}
	subDir := filepath.Join(fullSkillsDir, entryName)
	repoRelDir := path.Join(relSkillsDir, entryName)
	childInfo, childStatErr := wsHandle.Stat(repoRelDir)
	if childStatErr != nil {
		if isSymlink {
			st.warnings = append(st.warnings, fmt.Sprintf("skipping %s skill in %q: %v", ScopeRepo, subDir, childStatErr))
		}
		return
	}
	if !childInfo.IsDir() {
		return
	}
	skillRoot, openErr := wsHandle.OpenRoot(repoRelDir)
	if openErr != nil {
		st.warnings = append(st.warnings, fmt.Sprintf("skipping %s skill in %q: %v", ScopeRepo, subDir, openErr))
		return
	}
	data, found, readErr := readConfinedRootFile(skillRoot, SkillFilename)
	_ = skillRoot.Close()
	if readErr != nil {
		st.warnings = append(st.warnings, fmt.Sprintf("skipping %s skill in %q: %v", ScopeRepo, subDir, readErr))
		return
	}
	if !found {
		return
	}
	st.addParsedSkill(skillParseInput{
		raw: data, dirBase: entryName, scope: ScopeRepo, dir: subDir,
		sourcePath: filepath.Join(subDir, SkillFilename), workspaceRoot: wsRoot, repoRelDir: repoRelDir,
	})
}

func (st *discoveryState) scanDiskRoot(dir string, scope Scope) {
	cleanDir := filepath.Clean(dir)
	if st.markScanned(cleanDir) {
		return
	}

	fi, err := os.Stat(cleanDir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			st.warnings = append(st.warnings, fmt.Sprintf("skipping %s skills dir %q: %v", scope, cleanDir, err))
		}
		return
	}
	if !fi.IsDir() {
		st.warnings = append(st.warnings, fmt.Sprintf("skipping %s skills dir %q: not a directory", scope, cleanDir))
		return
	}

	entries, err := os.ReadDir(cleanDir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			st.warnings = append(st.warnings, fmt.Sprintf("skipping %s skills dir %q: %v", scope, cleanDir, err))
		}
		return
	}

	for _, entry := range entries {
		subDir := filepath.Join(cleanDir, entry.Name())
		info, err := os.Stat(subDir)
		if err != nil || !info.IsDir() {
			continue
		}

		data, found, err := readConfinedDiskFile(subDir, SkillFilename)
		if err != nil {
			st.warnings = append(st.warnings, fmt.Sprintf("skipping %s skill in %q: %v", scope, subDir, err))
			continue
		}
		if !found {
			continue
		}

		st.addParsedSkill(skillParseInput{
			raw:           data,
			dirBase:       entry.Name(),
			scope:         scope,
			dir:           subDir,
			sourcePath:    filepath.Join(subDir, SkillFilename),
			builtinDir:    "",
			workspaceRoot: "",
			repoRelDir:    "",
		})
	}
}

func (st *discoveryState) scanBuiltinRoot() {
	entries, err := fs.ReadDir(builtinFS, "builtin")
	if err != nil {
		st.warnings = append(st.warnings, fmt.Sprintf("unable to read builtin skills: %v", err))
		return
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		builtinDir := path.Join("builtin", entry.Name())
		srcPath := path.Join(builtinDir, SkillFilename)
		data, err := fs.ReadFile(builtinFS, srcPath)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				st.warnings = append(st.warnings, fmt.Sprintf("skipping builtin skill %q: %v", entry.Name(), err))
			}
			continue
		}
		st.addParsedSkill(skillParseInput{
			raw:           data,
			dirBase:       entry.Name(),
			scope:         ScopeBuiltin,
			dir:           builtinDir,
			sourcePath:    srcPath,
			builtinDir:    builtinDir,
			workspaceRoot: "",
			repoRelDir:    "",
		})
	}
}

type skillParseInput struct {
	raw           []byte
	dirBase       string
	scope         Scope
	dir           string
	sourcePath    string
	builtinDir    string
	workspaceRoot string
	repoRelDir    string
}

func (st *discoveryState) addParsedSkill(in skillParseInput) {
	sk, err := parseSkillFrontmatter(in.raw, in.dirBase, in.scope, in.dir, in.sourcePath, in.builtinDir)
	if err != nil {
		st.warnings = append(st.warnings, fmt.Sprintf("skipping %s skill %q: %v", in.scope, in.sourcePath, err))
		return
	}
	sk.workspaceRoot = in.workspaceRoot
	sk.repoRelDir = in.repoRelDir

	key := strings.ToLower(sk.Name)
	if prev, exists := st.seenNames[key]; exists {
		st.warnings = append(st.warnings, fmt.Sprintf("skill %q (%s) shadowed by %q (%s)", sk.Name, in.scope, prev.Name, prev.Scope))
		return
	}
	st.seenNames[key] = sk
	st.skills = append(st.skills, sk)
}

func parseSkillFrontmatter(raw []byte, dirBase string, scope Scope, dir, sourcePath, builtinDir string) (Skill, error) {
	text := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	yamlBlock, ok := extractFrontmatterBlock(text)
	if !ok {
		return Skill{}, errors.New("missing YAML frontmatter delimited by ---")
	}

	var fm frontmatter
	if err := yaml.Unmarshal([]byte(yamlBlock), &fm); err != nil {
		return Skill{}, fmt.Errorf("invalid YAML frontmatter: %w", err)
	}

	name := collapseWhitespace(fm.Name)
	if name == "" {
		name = collapseWhitespace(dirBase)
	}
	if name == "" {
		return Skill{}, errors.New("skill name is empty")
	}
	if len(name) > MaxSkillNameBytes {
		return Skill{}, fmt.Errorf("skill name %q exceeds %d bytes", name, MaxSkillNameBytes)
	}

	desc := collapseWhitespace(fm.Description)
	if desc == "" {
		return Skill{}, fmt.Errorf("skill %q is missing required description", name)
	}

	shortDesc := collapseWhitespace(fm.Metadata.ShortDescription)
	allowImplicit := true
	if fm.AllowImplicitInvocation != nil {
		allowImplicit = *fm.AllowImplicitInvocation
	}

	return Skill{
		Name:                    name,
		Description:             desc,
		ShortDescription:        shortDesc,
		Scope:                   scope,
		AllowImplicitInvocation: allowImplicit,
		Dir:                     dir,
		SourcePath:              sourcePath,
		BuiltinDir:              builtinDir,
	}, nil
}

func extractFrontmatterBlock(text string) (string, bool) {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) < 3 || strings.TrimRight(lines[0], " \t") != "---" {
		return "", false
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t") == "---" {
			return strings.Join(lines[1:i], "\n"), true
		}
	}
	return "", false
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// ReadFromCatalog reads a skill resource from cat with kernel confinement and line slicing.
func ReadFromCatalog(cat *Catalog, name, resource string, offset, limit int) (*ReadResult, error) {
	sk, ok := cat.Lookup(name)
	if !ok {
		names := cat.Names()
		if len(names) == 0 {
			return nil, fmt.Errorf("%w: %q (no skills available)", ErrSkillNotFound, name)
		}
		return nil, fmt.Errorf("%w: %q (available: %s)", ErrSkillNotFound, name, strings.Join(names, ", "))
	}

	relResource, err := validateResourcePath(resource)
	if err != nil {
		return nil, err
	}

	if offset < 0 {
		offset = 0
	}

	raw, err := readSkillResource(sk, relResource)
	if err != nil {
		return nil, err
	}

	lines := splitLines(string(raw))
	totalLines := len(lines)

	var (
		content       string
		returnedLines int
		truncated     bool
	)
	if offset < totalLines {
		end := totalLines
		if limit > 0 && limit < end-offset {
			end = offset + limit
		}
		slice := lines[offset:end]
		content = strings.Join(slice, "\n")
		returnedLines = len(slice)
		truncated = end < totalLines
	}

	res := &ReadResult{
		Skill:         sk,
		Resource:      relResource,
		Content:       content,
		Offset:        offset,
		TotalLines:    totalLines,
		ReturnedLines: returnedLines,
		Truncated:     truncated,
	}

	if relResource == SkillFilename && offset == 0 && !truncated {
		bundled, bTrunc, bTotal, err := listBundledFiles(sk)
		if err != nil {
			return nil, err
		}
		res.BundledFiles = bundled
		res.BundledFilesTruncated = bTrunc
		res.TotalBundledFiles = bTotal
	}

	return res, nil
}

func validateResourcePath(resource string) (string, error) {
	if strings.TrimSpace(resource) == "" {
		return SkillFilename, nil
	}
	if strings.ContainsRune(resource, 0) {
		return "", fmt.Errorf("%w: NUL byte not allowed", ErrInvalidResource)
	}
	if strings.ContainsRune(resource, '\\') {
		return "", fmt.Errorf("%w: backslash not allowed in %q", ErrInvalidResource, resource)
	}
	if len(resource) >= 2 && isASCIIAlpha(resource[0]) && resource[1] == ':' {
		return "", fmt.Errorf("%w: drive letter not allowed in %q", ErrInvalidResource, resource)
	}
	if strings.HasPrefix(resource, "/") || filepath.IsAbs(resource) {
		return "", fmt.Errorf("%w: absolute path not allowed in %q", ErrInvalidResource, resource)
	}
	for seg := range strings.SplitSeq(resource, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return "", fmt.Errorf("%w: disallowed path segment in %q", ErrInvalidResource, resource)
		}
	}
	if !fs.ValidPath(resource) || resource == "." {
		return "", fmt.Errorf("%w: %q", ErrInvalidResource, resource)
	}
	return resource, nil
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func readSkillResource(sk Skill, relResource string) ([]byte, error) {
	if sk.Scope == ScopeBuiltin {
		embedPath := path.Join(sk.BuiltinDir, relResource)
		info, err := fs.Stat(builtinFS, embedPath)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("%w: %s/%s", ErrResourceNotFound, sk.Name, relResource)
			}
			return nil, fmt.Errorf("%w: %w", ErrInvalidResource, err)
		}
		if info.IsDir() || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: %q is not a regular file", ErrInvalidResource, relResource)
		}
		return fs.ReadFile(builtinFS, embedPath)
	}

	root, cleanup, err := openSkillRoot(sk)
	if err != nil {
		return nil, err
	}
	defer cleanup()

	data, found, err := readConfinedRootFile(root, relResource)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: %s/%s", ErrResourceNotFound, sk.Name, relResource)
	}
	return data, nil
}

func openDirRoot(dir string) (*os.Root, error) {
	fi, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	return os.OpenRoot(dir)
}

func openSubDirRoot(parent *os.Root, rel string) (*os.Root, error) {
	fi, err := parent.Stat(rel)
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", rel)
	}
	return parent.OpenRoot(rel)
}

func openSkillRoot(sk Skill) (*os.Root, func(), error) {
	if sk.Scope == ScopeRepo && sk.workspaceRoot != "" && sk.repoRelDir != "" {
		wsRoot, err := openDirRoot(sk.workspaceRoot)
		if err != nil {
			return nil, nil, fmt.Errorf("open workspace root %q: %w", sk.workspaceRoot, err)
		}
		skillRoot, err := openSubDirRoot(wsRoot, sk.repoRelDir)
		if err != nil {
			_ = wsRoot.Close()
			return nil, nil, fmt.Errorf("%w: open repo skill root %q: %w", ErrInvalidResource, sk.repoRelDir, err)
		}
		cleanup := func() {
			_ = skillRoot.Close()
			_ = wsRoot.Close()
		}
		return skillRoot, cleanup, nil
	}

	root, err := openDirRoot(sk.Dir)
	if err != nil {
		return nil, nil, fmt.Errorf("open skill root %q: %w", sk.Dir, err)
	}
	cleanup := func() {
		_ = root.Close()
	}
	return root, cleanup, nil
}

func readConfinedDiskFile(dir, relPath string) ([]byte, bool, error) {
	root, err := openDirRoot(dir)
	if err != nil {
		return nil, false, fmt.Errorf("open skill root %q: %w", dir, err)
	}
	defer func() { _ = root.Close() }()

	return readConfinedRootFile(root, relPath)
}

func readConfinedRootFile(root *os.Root, relPath string) ([]byte, bool, error) {
	// Stat before Open to reject FIFOs, devices, sockets, and directories without blocking on open(2).
	preInfo, err := root.Stat(relPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: %w", ErrInvalidResource, err)
	}
	if preInfo.IsDir() || !preInfo.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: %q is not a regular file", ErrInvalidResource, relPath)
	}

	f, err := root.Open(relPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: %w", ErrInvalidResource, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("stat %q: %w", relPath, err)
	}
	if info.IsDir() || !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%w: %q is not a regular file", ErrInvalidResource, relPath)
	}

	data, err := io.ReadAll(io.LimitReader(f, maxResourceReadBytes+1))
	if err != nil {
		return nil, false, fmt.Errorf("read %q: %w", relPath, err)
	}
	if len(data) > maxResourceReadBytes {
		return nil, false, fmt.Errorf("%w: %q exceeds %d bytes", ErrInvalidResource, relPath, maxResourceReadBytes)
	}
	return data, true, nil
}

func listBundledFiles(sk Skill) ([]string, bool, int, error) {
	var files []string

	if sk.Scope == ScopeBuiltin {
		subFS, err := fs.Sub(builtinFS, sk.BuiltinDir)
		if err != nil {
			return nil, false, 0, fmt.Errorf("open builtin subtree %q: %w", sk.BuiltinDir, err)
		}
		err = fs.WalkDir(subFS, ".", func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if p == "." || p == SkillFilename || d.IsDir() {
				return nil
			}
			if d.Type().IsRegular() {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			return nil, false, 0, err
		}
	} else {
		root, cleanup, err := openSkillRoot(sk)
		if err != nil {
			return nil, false, 0, err
		}
		defer cleanup()

		err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if p == "." || p == SkillFilename {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if d.Type().IsRegular() {
				files = append(files, p)
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				// Confined stat via os.Root rejects any symlink escaping sk.Dir.
				if fi, statErr := root.Stat(p); statErr == nil && fi.Mode().IsRegular() {
					files = append(files, p)
				}
			}
			return nil
		})
		if err != nil {
			return nil, false, 0, err
		}
	}

	slices.Sort(files)
	total := len(files)
	if total > MaxSkillPackageFiles {
		return files[:MaxSkillPackageFiles], true, total, nil
	}
	return files, false, total, nil
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

// FormatCatalog formats a Catalog as clean, em-dash-free text for tool output.
func FormatCatalog(cat *Catalog) string {
	if cat == nil {
		return "No skills discovered."
	}

	var b strings.Builder
	if len(cat.Skills) == 0 {
		b.WriteString("No skills discovered.\n")
	} else {
		fmt.Fprintf(&b, "Skills (%d):\n", len(cat.Skills))
		for _, sk := range cat.Skills {
			policy := "implicit"
			if !sk.AllowImplicitInvocation {
				policy = "explicit-only"
			}
			desc := sk.Description
			if sk.ShortDescription != "" {
				desc = sk.ShortDescription
			}
			fmt.Fprintf(&b, "- %s (%s, %s): %s\n", sk.Name, sk.Scope, policy, desc)
		}
	}
	if len(cat.Warnings) > 0 {
		b.WriteString("\nWarnings:\n")
		for _, w := range cat.Warnings {
			fmt.Fprintf(&b, "- %s\n", w)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatReadResult formats a ReadResult as clean, em-dash-free text for tool output.
func FormatReadResult(res *ReadResult) string {
	if res == nil {
		return ""
	}

	var b strings.Builder
	startLine := res.Offset + 1
	endLine := res.Offset + res.ReturnedLines
	if res.ReturnedLines == 0 {
		fmt.Fprintf(&b, "# Skill: %s (%s) [%s] (0 of %d lines)\n", res.Skill.Name, res.Skill.Scope, res.Resource, res.TotalLines)
	} else {
		fmt.Fprintf(&b, "# Skill: %s (%s) [%s] (lines %d-%d of %d)\n", res.Skill.Name, res.Skill.Scope, res.Resource, startLine, endLine, res.TotalLines)
	}
	if res.Content != "" {
		b.WriteString("\n")
		b.WriteString(res.Content)
		b.WriteString("\n")
	}
	if res.Truncated {
		fmt.Fprintf(&b, "\n[truncated: pass offset=%d to continue]\n", res.Offset+res.ReturnedLines)
	}
	if len(res.BundledFiles) > 0 {
		b.WriteString("\n## Bundled Resources\n")
		for _, f := range res.BundledFiles {
			fmt.Fprintf(&b, "- %s\n", f)
		}
		if res.BundledFilesTruncated {
			fmt.Fprintf(&b, "(showing %d of %d bundled files)\n", len(res.BundledFiles), res.TotalBundledFiles)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
