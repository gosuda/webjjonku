package skills

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

func writeSkillFile(t *testing.T, baseDir, relDir, content string) string {
	t.Helper()
	dir := filepath.Join(baseDir, relDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	p := filepath.Join(dir, SkillFilename)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return dir
}

func isolatedOpts(t *testing.T) DiscoverOptions {
	t.Helper()
	return DiscoverOptions{
		WorkspaceRoot: t.TempDir(),
		ConfigDir:     t.TempDir(),
		HomeDir:       t.TempDir(),
	}
}

// Property: Built-in catalog exposes all 6 starter skills sorted deterministically,
// readable without truncation, with zero em-dashes and zero reference mentions.
// Fault detected: Missing embedded skill, unsorted catalog, or compliance leak.
func TestBuiltinSkillsContract(t *testing.T) {
	t.Parallel()

	opts := isolatedOpts(t)
	cat, err := Discover(opts)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(cat.Warnings) != 0 {
		t.Fatalf("expected 0 warnings for clean builtin discovery, got %v", cat.Warnings)
	}

	wantNames := []string{
		"code-review",
		"codebase-explore",
		"hashline-edit-verify",
		"session-handoff",
		"systematic-debug",
		"tdd-verify",
	}
	gotNames := cat.Names()
	if !slices.Equal(gotNames, wantNames) {
		t.Fatalf("builtin names = %v, want %v", gotNames, wantNames)
	}

	for _, sk := range cat.Skills {
		if sk.Scope != ScopeBuiltin {
			t.Errorf("skill %q scope = %q, want %q", sk.Name, sk.Scope, ScopeBuiltin)
		}
		if !sk.AllowImplicitInvocation {
			t.Errorf("builtin skill %q should allow implicit invocation by default", sk.Name)
		}
		if strings.TrimSpace(sk.Description) == "" || strings.ContainsAny(sk.Description, "\r\n") {
			t.Errorf("builtin skill %q description must be non-empty single line: %q", sk.Name, sk.Description)
		}
		res, err := ReadFromCatalog(cat, sk.Name, "", 0, 0)
		if err != nil {
			t.Fatalf("ReadFromCatalog(%q): %v", sk.Name, err)
		}
		if res.Truncated {
			t.Errorf("builtin skill %q unexpectedly truncated", sk.Name)
		}
		if res.TotalLines == 0 || res.ReturnedLines != res.TotalLines {
			t.Errorf("builtin skill %q lines = %d/%d", sk.Name, res.ReturnedLines, res.TotalLines)
		}
		if strings.Contains(res.Content, "\u2014") {
			t.Errorf("builtin skill %q contains forbidden em-dash", sk.Name)
		}
	}
}

func populatePrecedenceSkills(t *testing.T, opts DiscoverOptions) {
	t.Helper()
	writeSkillFile(t, filepath.Join(opts.HomeDir, ".agents", "skills"), "s-home", "---\nname: Code-Review\ndescription: from user home\n---\nbody home\n")
	writeSkillFile(t, filepath.Join(opts.ConfigDir, "skills"), "s-cfg", "---\nname: code-review\ndescription: from user config\n---\nbody cfg\n")
	writeSkillFile(t, filepath.Join(opts.WorkspaceRoot, ".claude", "skills"), "s-claude", "---\nname: claude-only\ndescription: from repo claude\n---\nbody claude\n")
	writeSkillFile(t, filepath.Join(opts.WorkspaceRoot, ".webjjonku", "skills"), "s-wj", "---\nname: CODE-REVIEW\ndescription: from repo webjjonku\n---\nbody wj\n")
	writeSkillFile(t, filepath.Join(opts.WorkspaceRoot, ".agents", "skills"), "s-agents", "---\nname: code-Review\ndescription: from repo agents\n---\nbody agents\n")
	writeSkillFile(t, filepath.Join(opts.WorkspaceRoot, ".other", "skills"), "bad", "---\nname: should-never-load\ndescription: must not load\n---\nbody\n")
	writeSkillFile(t, filepath.Join(opts.HomeDir, ".other", "skills"), "bad2", "---\nname: should-never-load-home\ndescription: must not load\n---\nbody\n")
}

func assertDefaultPrecedence(t *testing.T, cat *Catalog) {
	t.Helper()
	sk, ok := cat.Lookup("code-review")
	if !ok {
		t.Fatal("code-review not found")
	}
	if sk.Scope != ScopeRepo || sk.Description != "from repo agents" {
		t.Errorf("code-review = (%s, %q), want (repo, from repo agents)", sk.Scope, sk.Description)
	}
	if _, ok := cat.Lookup("claude-only"); ok {
		t.Error("claude-only should not be discovered when IncludeClaudeSkills is false")
	}
	if _, ok := cat.Lookup("should-never-load"); ok {
		t.Error("unconfigured workspace skill directory must never be discovered")
	}
	if _, ok := cat.Lookup("should-never-load-home"); ok {
		t.Error("unconfigured home skill directory must never be discovered")
	}
	if len(cat.Warnings) != 4 {
		t.Errorf("warnings count = %d (%v), want 4", len(cat.Warnings), cat.Warnings)
	}
	for _, w := range cat.Warnings {
		if strings.Contains(w, "\u2014") {
			t.Errorf("warning contains em-dash: %q", w)
		}
	}
}

// Property: Discovery precedence strictly orders Repo (.agents -> .webjjonku -> opt-in .claude)
// > User (<configDir>/skills -> <homeDir>/.agents/skills) > Built-in, shadows duplicates
// case-insensitively with em-dash-free warnings, and ignores unconfigured skill directories.
// Fault detected: Precedence inversion, .claude opt-in leak, unconfigured dir scan, or case-sensitive duplicates.
func TestDiscoverPrecedenceAndShadowing(t *testing.T) {
	t.Parallel()

	opts := isolatedOpts(t)
	populatePrecedenceSkills(t, opts)

	// 1. Default IncludeClaudeSkills=false excludes .claude/skills.
	cat, err := Discover(opts)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	assertDefaultPrecedence(t, cat)

	// 2. IncludeClaudeSkills=true enables repo .claude/skills (below .webjjonku/skills).
	opts.IncludeClaudeSkills = true
	cat2, err := Discover(opts)
	if err != nil {
		t.Fatalf("Discover(IncludeClaudeSkills=true): %v", err)
	}
	claudeSkill, ok := cat2.Lookup("claude-only")
	if !ok || claudeSkill.Scope != ScopeRepo {
		t.Errorf("claude-only = (%+v, %v), want repo skill", claudeSkill, ok)
	}

	// 3. When WorkspaceRoot == HomeDir, identical .agents/skills path is not double-scanned.
	sameOpts := DiscoverOptions{
		WorkspaceRoot: opts.HomeDir,
		ConfigDir:     t.TempDir(),
		HomeDir:       opts.HomeDir,
	}
	sameCat, err := Discover(sameOpts)
	if err != nil {
		t.Fatalf("Discover(same workspace/home): %v", err)
	}
	// Only 1 shadowing warning (builtin code-review shadowed by repo Code-Review), not a self-shadow warning.
	if len(sameCat.Warnings) != 1 {
		t.Errorf("same workspace/home warnings = %v, want 1", sameCat.Warnings)
	}
}

// Property: Frontmatter parser handles BOM, CRLF, whitespace collapse, default dir name,
// 64-byte name boundary, required description, and explicit-only policy.
// Fault detected: BOM failure, off-by-one 64-byte cap, empty description accepted, or policy inversion.
func TestFrontmatterParsingAndValidation(t *testing.T) {
	t.Parallel()

	opts := isolatedOpts(t)
	skillsRoot := filepath.Join(opts.WorkspaceRoot, ".agents", "skills")

	name64 := strings.Repeat("a", MaxSkillNameBytes)
	name65 := strings.Repeat("b", MaxSkillNameBytes+1)

	// Valid: BOM + CRLF + collapsed whitespace + short-description + allow_implicit_invocation: false.
	writeSkillFile(t, skillsRoot, "bom-skill",
		"\xef\xbb\xbf---\r\n"+
			"name:   \r\n"+
			"description: >\r\n"+
			"  First line\r\n"+
			"  second   line\r\n"+
			"allow_implicit_invocation: false\r\n"+
			"metadata:\r\n"+
			"  short-description:  Short   summary  \r\n"+
			"---\r\n"+
			"# Body\r\n")

	// Valid: exact 64-byte name boundary.
	writeSkillFile(t, skillsRoot, "exact64",
		fmt.Sprintf("---\nname: %s\ndescription: exact boundary\n---\nbody\n", name64))

	// Invalid: 65-byte name exceeds MaxSkillNameBytes.
	writeSkillFile(t, skillsRoot, "over64",
		fmt.Sprintf("---\nname: %s\ndescription: too long\n---\nbody\n", name65))

	// Invalid: missing description.
	writeSkillFile(t, skillsRoot, "no-desc",
		"---\nname: no-desc\n---\nbody\n")

	// Invalid: malformed YAML.
	writeSkillFile(t, skillsRoot, "bad-yaml",
		"---\nname: [unclosed\ndescription: broken\n---\nbody\n")

	// Invalid: no frontmatter.
	writeSkillFile(t, skillsRoot, "no-fm", "# Just markdown\n")

	// Ignored silently: directory without SKILL.md.
	if err := os.MkdirAll(filepath.Join(skillsRoot, "not-a-skill"), 0o755); err != nil {
		t.Fatal(err)
	}

	cat, err := Discover(opts)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}

	bom, ok := cat.Lookup("bom-skill")
	if !ok {
		t.Fatal("bom-skill should default name to directory basename and succeed")
	}
	if bom.Description != "First line second line" {
		t.Errorf("collapsed description = %q, want %q", bom.Description, "First line second line")
	}
	if bom.ShortDescription != "Short summary" {
		t.Errorf("collapsed short-description = %q, want %q", bom.ShortDescription, "Short summary")
	}
	if bom.AllowImplicitInvocation {
		t.Error("bom-skill AllowImplicitInvocation = true, want false")
	}

	if _, ok := cat.Lookup(name64); !ok {
		t.Error("64-byte skill name must be accepted")
	}
	if _, ok := cat.Lookup(name65); ok {
		t.Error("65-byte skill name must be rejected")
	}
	if _, ok := cat.Lookup("no-desc"); ok {
		t.Error("skill without description must be rejected")
	}
	if len(cat.Warnings) != 4 {
		t.Errorf("expected 4 validation warnings (over64, no-desc, bad-yaml, no-fm), got %d: %v", len(cat.Warnings), cat.Warnings)
	}
}

func writeConfinedSkill(t *testing.T, opts DiscoverOptions, outsideFile string) bool {
	t.Helper()
	skillDir := writeSkillFile(t, filepath.Join(opts.WorkspaceRoot, ".agents", "skills"), "confined",
		"---\nname: confined\ndescription: confined skill\n---\nline1\nline2\n")
	refsDir := filepath.Join(skillDir, "refs")
	if err := os.MkdirAll(refsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(refsDir, "guide.md"), []byte("safe guide\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Create symlinks on platforms that support them without elevated privileges.
	symlinkSupported := true
	if err := os.Symlink(outsideFile, filepath.Join(skillDir, "escape.txt")); err != nil {
		if runtime.GOOS == "windows" {
			symlinkSupported = false
		} else {
			t.Fatalf("create escape symlink: %v", err)
		}
	}
	if symlinkSupported {
		if err := os.Symlink("refs/guide.md", filepath.Join(skillDir, "local-link.md")); err != nil {
			t.Fatalf("create local symlink: %v", err)
		}
	}
	// Also create a skill whose SKILL.md itself is an escaping symlink.
	if symlinkSupported {
		escSkillDir := filepath.Join(opts.WorkspaceRoot, ".agents", "skills", "esc-skill")
		if err := os.MkdirAll(escSkillDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(escSkillDir, SkillFilename)); err != nil {
			t.Fatalf("create escaping SKILL.md symlink: %v", err)
		}
	}
	return symlinkSupported
}

func confinedCatalog(t *testing.T) (*Catalog, bool) {
	t.Helper()
	opts := isolatedOpts(t)
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP_SECRET_DATA"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkSupported := writeConfinedSkill(t, opts, outsideFile)
	cat, err := Discover(opts)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if symlinkSupported {
		if _, ok := cat.Lookup("esc-skill"); ok {
			t.Fatal("skill with escaping SKILL.md symlink must not be discovered")
		}
	}
	return cat, symlinkSupported
}

func assertBadPaths(t *testing.T, cat *Catalog) {
	t.Helper()
	// Invalid resource attacks must all fail with ErrInvalidResource.
	badPaths := []string{
		"/etc/passwd",
		"C:secret.txt",
		"C:/Windows/win.ini",
		"../secret.txt",
		"refs/../../secret.txt",
		"refs\\guide.md",
		"SKILL.md\x00extra",
		".",
		"refs",
		"refs/",
	}
	for _, p := range badPaths {
		t.Run("reject_"+strings.ReplaceAll(p, "/", "_"), func(t *testing.T) {
			t.Parallel()
			_, err := ReadFromCatalog(cat, "confined", p, 0, 0)
			if !errors.Is(err, ErrInvalidResource) {
				t.Errorf("ReadFromCatalog(%q) err = %v, want ErrInvalidResource", p, err)
			}
		})
	}
}

func assertSymlinkReads(t *testing.T, cat *Catalog, symlinkSupported bool) {
	t.Helper()
	if symlinkSupported {
		res, err := ReadFromCatalog(cat, "confined", "escape.txt", 0, 0)
		if err == nil {
			t.Fatalf("escaping symlink succeeded with content %q; must be rejected", res.Content)
		}
		localRes, err := ReadFromCatalog(cat, "confined", "local-link.md", 0, 0)
		if err != nil {
			t.Fatalf("in-root symlink failed: %v", err)
		}
		if strings.TrimSpace(localRes.Content) != "safe guide" {
			t.Errorf("local symlink content = %q, want safe guide", localRes.Content)
		}
	}
}

func assertMissingResource(t *testing.T, cat *Catalog) {
	t.Helper()
	if _, err := ReadFromCatalog(cat, "confined", "refs/missing.md", 0, 0); !errors.Is(err, ErrResourceNotFound) {
		t.Errorf("missing resource err = %v, want ErrResourceNotFound", err)
	}
	// Missing skill returns ErrSkillNotFound and lists available names.
	_, err := ReadFromCatalog(cat, "nonexistent-skill", "", 0, 0)
	if !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("missing skill err = %v, want ErrSkillNotFound", err)
	}
	if !strings.Contains(err.Error(), "confined") {
		t.Errorf("missing skill error should list available skill names, got: %v", err)
	}
}

func assertBundledFiles(t *testing.T, cat *Catalog) {
	t.Helper()
	// Full SKILL.md read lists bundled files without SKILL.md and excludes escaping symlinks.
	full, err := ReadFromCatalog(cat, "confined", "", 0, 0)
	if err != nil {
		t.Fatalf("ReadFromCatalog full: %v", err)
	}
	if slices.Contains(full.BundledFiles, "escape.txt") {
		t.Errorf("escaping symlink leaked into BundledFiles: %v", full.BundledFiles)
	}
	if slices.Contains(full.BundledFiles, SkillFilename) {
		t.Errorf("SKILL.md must not appear in BundledFiles: %v", full.BundledFiles)
	}
	if !slices.Contains(full.BundledFiles, "refs/guide.md") {
		t.Errorf("refs/guide.md missing from BundledFiles: %v", full.BundledFiles)
	}
}

// Property: Resource reader enforces kernel confinement via os.OpenRoot, rejects path traversal,
// absolute paths, drive letters, NUL bytes, backslashes, directories, and escaping symlinks.
// Fault detected: Path traversal escape, symlink exfiltration, or directory read acceptance.
func TestResourceReaderConfinement(t *testing.T) {
	t.Parallel()

	cat, symlinkSupported := confinedCatalog(t)
	assertBadPaths(t, cat)
	assertSymlinkReads(t, cat, symlinkSupported)
	assertMissingResource(t, cat)
	assertBundledFiles(t, cat)
}

func manyFilesCatalog(t *testing.T) *Catalog {
	t.Helper()
	opts := isolatedOpts(t)
	skillDir := writeSkillFile(t, filepath.Join(opts.WorkspaceRoot, ".agents", "skills"), "many-files",
		"---\nname: many-files\ndescription: slicing test\n---\nalpha\nbeta\ngamma\ndelta\n")
	// Create 55 bundled files (exceeding MaxSkillPackageFiles = 50).
	assetsDir := filepath.Join(skillDir, "assets")
	if err := os.MkdirAll(assetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range MaxSkillPackageFiles + 5 {
		p := filepath.Join(assetsDir, fmt.Sprintf("f%03d.txt", i))
		if err := os.WriteFile(p, []byte("ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cat, err := Discover(opts)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	return cat
}

func assertCompleteRead(t *testing.T, cat *Catalog) *ReadResult {
	t.Helper()
	// Complete read: 8 lines total (4 frontmatter + 4 body), BundledFiles capped at 50 of 55.
	full, err := ReadFromCatalog(cat, "many-files", SkillFilename, 0, 0)
	if err != nil {
		t.Fatalf("full read: %v", err)
	}
	if full.TotalLines != 8 || full.ReturnedLines != 8 || full.Truncated {
		t.Fatalf("full read stats = (%d, %d, %v), want (8, 8, false)", full.TotalLines, full.ReturnedLines, full.Truncated)
	}
	if len(full.BundledFiles) != MaxSkillPackageFiles {
		t.Errorf("len(BundledFiles) = %d, want %d", len(full.BundledFiles), MaxSkillPackageFiles)
	}
	if !full.BundledFilesTruncated || full.TotalBundledFiles != MaxSkillPackageFiles+5 {
		t.Errorf("bundled truncation = (%v, %d), want (true, %d)", full.BundledFilesTruncated, full.TotalBundledFiles, MaxSkillPackageFiles+5)
	}
	if !slices.IsSorted(full.BundledFiles) {
		t.Errorf("BundledFiles not sorted lexicographically")
	}
	return full
}

func assertPartialRead(t *testing.T, cat *Catalog) {
	t.Helper()
	// Truncated read (limit=2): MUST NOT include BundledFiles.
	partial, err := ReadFromCatalog(cat, "many-files", SkillFilename, 0, 2)
	if err != nil {
		t.Fatalf("partial read: %v", err)
	}
	if !partial.Truncated || partial.ReturnedLines != 2 || partial.TotalLines != 8 {
		t.Errorf("partial stats = (%d, %d, %v), want (8, 2, true)", partial.TotalLines, partial.ReturnedLines, partial.Truncated)
	}
	if len(partial.BundledFiles) != 0 {
		t.Errorf("truncated read must not populate BundledFiles, got %d", len(partial.BundledFiles))
	}
}

func assertOffsetRead(t *testing.T, cat *Catalog) {
	t.Helper()
	// Non-zero offset read: MUST NOT include BundledFiles.
	offsetRead, err := ReadFromCatalog(cat, "many-files", SkillFilename, 4, 0)
	if err != nil {
		t.Fatalf("offset read: %v", err)
	}
	if offsetRead.Truncated || offsetRead.ReturnedLines != 4 {
		t.Errorf("offset stats = (%d, %v), want (4, false)", offsetRead.ReturnedLines, offsetRead.Truncated)
	}
	if offsetRead.Content != "alpha\nbeta\ngamma\ndelta" {
		t.Errorf("offset content = %q", offsetRead.Content)
	}
	if len(offsetRead.BundledFiles) != 0 {
		t.Errorf("non-zero offset read must not populate BundledFiles, got %d", len(offsetRead.BundledFiles))
	}
}

func assertPastEOF(t *testing.T, cat *Catalog) {
	t.Helper()
	// Offset beyond EOF returns 0 lines and Truncated=false.
	pastEOF, err := ReadFromCatalog(cat, "many-files", SkillFilename, 99, 10)
	if err != nil {
		t.Fatalf("pastEOF read: %v", err)
	}
	if pastEOF.ReturnedLines != 0 || pastEOF.Truncated || pastEOF.Content != "" {
		t.Errorf("pastEOF = (%d, %v, %q), want (0, false, \"\")", pastEOF.ReturnedLines, pastEOF.Truncated, pastEOF.Content)
	}
}

func assertFormattedMany(t *testing.T, cat *Catalog, full *ReadResult) {
	t.Helper()
	// Formatting outputs contain zero em-dashes and include bundled resource cap info.
	catText := FormatCatalog(cat)
	resText := FormatReadResult(full)
	if strings.Contains(catText, "\u2014") || strings.Contains(resText, "\u2014") {
		t.Error("formatted outputs must never contain em-dashes")
	}
	if !strings.Contains(resText, "assets/f000.txt") {
		t.Errorf("FormatReadResult should include bundled files, got:\n%s", resText)
	}
}

// Property: Line slicing returns exact line ranges, sets Truncated iff trailing lines remain,
// and caps BundledFiles at MaxSkillPackageFiles (50) only on complete un-truncated SKILL.md reads.
// Fault detected: Off-by-one slicing, bundled files emitted on partial read, or missing 50-file cap.
func TestLineSlicingAndBundledFileCap(t *testing.T) {
	t.Parallel()

	cat := manyFilesCatalog(t)
	full := assertCompleteRead(t, cat)
	assertPartialRead(t, cat)
	assertOffsetRead(t, cat)
	assertPastEOF(t, cat)
	assertFormattedMany(t, cat, full)
}

// Property: Registry supports concurrent List, Read, and SetOptions without data races.
// Fault detected: Unsynchronized option access under concurrent HTTP/stdio requests.
func TestRegistryConcurrentAccess(t *testing.T) {
	t.Parallel()

	opts := isolatedOpts(t)
	reg := NewRegistry(opts)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if id%3 == 0 {
				next := opts
				next.IncludeClaudeSkills = id%2 == 0
				reg.SetOptions(next)
			}
			cat, err := reg.List(opts.WorkspaceRoot)
			if err != nil {
				t.Errorf("List: %v", err)
				return
			}
			if len(cat.Skills) < 6 {
				t.Errorf("expected >=6 builtin skills, got %d", len(cat.Skills))
			}
			if _, err := reg.Read(opts.WorkspaceRoot, "tdd-verify", "", 0, 5); err != nil {
				t.Errorf("Read: %v", err)
			}
		}(i)
	}
	wg.Wait()
}

func setupInternalLink(t *testing.T) (*Catalog, string) {
	t.Helper()
	opts := isolatedOpts(t)
	sharedDir := writeSkillFile(t, opts.WorkspaceRoot, "shared_skill",
		"---\nname: internal-linked\ndescription: in-workspace linked skill\n---\nshared body\n")
	if err := os.WriteFile(filepath.Join(sharedDir, "note.txt"), []byte("INSIDE_OK"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Another file in WorkspaceRoot outside shared_skill to verify per-skill confinement.
	otherWSFile := filepath.Join(opts.WorkspaceRoot, "other_ws_secret.txt")
	if err := os.WriteFile(otherWSFile, []byte("OTHER_WS"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../other_ws_secret.txt", filepath.Join(sharedDir, "escape_skill.txt")); err != nil {
		t.Fatal(err)
	}
	repoSkillsDir := filepath.Join(opts.WorkspaceRoot, ".agents", "skills")
	if err := os.MkdirAll(repoSkillsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(repoSkillsDir, "internal")
	if err := os.Symlink("../../shared_skill", linkPath); err != nil {
		t.Fatal(err)
	}
	cat, err := Discover(opts)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	sk, ok := cat.Lookup("internal-linked")
	if !ok || sk.Scope != ScopeRepo {
		t.Fatalf("in-workspace relative symlink skill = (%+v, %v), want ScopeRepo", sk, ok)
	}
	if len(cat.Warnings) != 0 {
		t.Errorf("unexpected warnings for valid in-workspace symlink: %v", cat.Warnings)
	}
	return cat, linkPath
}

func assertInternalLink(t *testing.T, cat *Catalog) {
	t.Helper()
	res, err := ReadFromCatalog(cat, "internal-linked", "note.txt", 0, 0)
	if err != nil || strings.TrimSpace(res.Content) != "INSIDE_OK" {
		t.Fatalf("ReadFromCatalog(note.txt) = (%+v, %v), want INSIDE_OK", res, err)
	}
	if _, err := ReadFromCatalog(cat, "internal-linked", "escape_skill.txt", 0, 0); !errors.Is(err, ErrInvalidResource) {
		t.Errorf("resource symlink escaping skill dir should fail with ErrInvalidResource, got %v", err)
	}
}

func assertTOCTOUSwap(t *testing.T, cat *Catalog, linkPath string) {
	t.Helper()
	// Simulate TOCTOU symlink swap: replace .agents/skills/internal with an outside target after Discover.
	outsideTarget := writeSkillFile(t, t.TempDir(), "outside-swap",
		"---\nname: outside-swap\ndescription: swapped\n---\nswap\n")
	if err := os.WriteFile(filepath.Join(outsideTarget, "note.txt"), []byte("SWAPPED_OUTSIDE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(linkPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideTarget, linkPath); err != nil {
		t.Fatal(err)
	}
	if swappedRes, err := ReadFromCatalog(cat, "internal-linked", "note.txt", 0, 0); err == nil {
		t.Fatalf("TOCTOU symlink swap succeeded with content %q; must be rejected", swappedRes.Content)
	}
}

// Property: Repo-scoped skill discovery and reads remain strictly confined inside WorkspaceRoot
// (rejecting escaping symlinks at both the skills root and child skill dir with em-dash-free warnings,
// resisting TOCTOU symlink swaps between Discover and ReadFromCatalog, while allowing in-workspace
// relative symlinks), whereas User-scoped skill directories allow symlinks to external bundles
// while still confining reads inside the resolved skill directory.
// Fault detected: Confinement escape via repo symlinked skill dir or skills root, or broken in-workspace/user symlinks.
func TestRepoSymlinkConfinementAndUserSymlinkSupport(t *testing.T) {
	t.Parallel()

	probeDir := t.TempDir()
	if err := os.Symlink(probeDir, filepath.Join(t.TempDir(), "probe")); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks require elevated privileges on this Windows host")
		}
		t.Fatalf("symlink probe failed: %v", err)
	}

	t.Run("repo_escaping_child_symlink_rejected", func(t *testing.T) {
		t.Parallel()

		opts := isolatedOpts(t)
		outsideSkill := writeSkillFile(t, t.TempDir(), "outside-skill",
			"---\nname: outside-symlinked-skill\ndescription: outside repo\n---\nsecret body\n")
		if err := os.WriteFile(filepath.Join(outsideSkill, "secret.txt"), []byte("EXFILTRATED"), 0o600); err != nil {
			t.Fatal(err)
		}

		repoSkillsDir := filepath.Join(opts.WorkspaceRoot, ".agents", "skills")
		if err := os.MkdirAll(repoSkillsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSkill, filepath.Join(repoSkillsDir, "escape-skill")); err != nil {
			t.Fatal(err)
		}

		cat, err := Discover(opts)
		if err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if _, ok := cat.Lookup("outside-symlinked-skill"); ok {
			t.Fatal("escaping repo skill symlink must not be discovered")
		}
		if _, err := ReadFromCatalog(cat, "outside-symlinked-skill", "secret.txt", 0, 0); !errors.Is(err, ErrSkillNotFound) {
			t.Errorf("ReadFromCatalog(outside-symlinked-skill) err = %v, want ErrSkillNotFound", err)
		}
		if len(cat.Warnings) == 0 {
			t.Error("expected discovery warning for escaping repo skill symlink")
		}
		for _, w := range cat.Warnings {
			if strings.Contains(w, "\u2014") {
				t.Errorf("warning contains em-dash: %q", w)
			}
		}
	})

	t.Run("repo_escaping_skills_root_symlink_rejected", func(t *testing.T) {
		t.Parallel()

		opts := isolatedOpts(t)
		outsideSkillsRoot := t.TempDir()
		sneakyDir := writeSkillFile(t, outsideSkillsRoot, "sneaky",
			"---\nname: sneaky-root-escape\ndescription: via root symlink\n---\nbody\n")
		if err := os.WriteFile(filepath.Join(sneakyDir, "leak.txt"), []byte("LEAKED"), 0o600); err != nil {
			t.Fatal(err)
		}

		agentsDir := filepath.Join(opts.WorkspaceRoot, ".agents")
		if err := os.MkdirAll(agentsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSkillsRoot, filepath.Join(agentsDir, "skills")); err != nil {
			t.Fatal(err)
		}

		cat, err := Discover(opts)
		if err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if _, ok := cat.Lookup("sneaky-root-escape"); ok {
			t.Fatal("escaping .agents/skills root symlink must not be discovered")
		}
		if _, err := ReadFromCatalog(cat, "sneaky-root-escape", "leak.txt", 0, 0); !errors.Is(err, ErrSkillNotFound) {
			t.Errorf("ReadFromCatalog(sneaky-root-escape) err = %v, want ErrSkillNotFound", err)
		}
		if len(cat.Warnings) == 0 {
			t.Error("expected discovery warning for escaping .agents/skills root symlink")
		}
		for _, w := range cat.Warnings {
			if strings.Contains(w, "\u2014") {
				t.Errorf("warning contains em-dash: %q", w)
			}
		}
	})

	t.Run("repo_in_workspace_relative_symlink_and_toctou_swap", func(t *testing.T) {
		t.Parallel()

		cat, linkPath := setupInternalLink(t)
		assertInternalLink(t, cat)
		assertTOCTOUSwap(t, cat, linkPath)
	})

	t.Run("user_scoped_symlink_allowed_with_skill_confinement", func(t *testing.T) {
		t.Parallel()

		opts := isolatedOpts(t)
		outsideParent := t.TempDir()
		bundleSkill := writeSkillFile(t, outsideParent, "plugin-skill",
			"---\nname: user-linked-skill\ndescription: user plugin symlink\n---\nuser body\n")
		if err := os.WriteFile(filepath.Join(bundleSkill, "guide.md"), []byte("USER_OK"), 0o600); err != nil {
			t.Fatal(err)
		}
		outsideSecret := filepath.Join(outsideParent, "parent_secret.txt")
		if err := os.WriteFile(outsideSecret, []byte("PARENT_SECRET"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSecret, filepath.Join(bundleSkill, "escape.txt")); err != nil {
			t.Fatal(err)
		}

		userSkillsDir := filepath.Join(opts.HomeDir, ".agents", "skills")
		if err := os.MkdirAll(userSkillsDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(bundleSkill, filepath.Join(userSkillsDir, "plugin-skill")); err != nil {
			t.Fatal(err)
		}

		cat, err := Discover(opts)
		if err != nil {
			t.Fatalf("Discover: %v", err)
		}
		sk, ok := cat.Lookup("user-linked-skill")
		if !ok || sk.Scope != ScopeUser {
			t.Fatalf("user-linked-skill = (%+v, %v), want ScopeUser", sk, ok)
		}
		res, err := ReadFromCatalog(cat, "user-linked-skill", "guide.md", 0, 0)
		if err != nil || strings.TrimSpace(res.Content) != "USER_OK" {
			t.Fatalf("ReadFromCatalog(guide.md) = (%+v, %v), want USER_OK", res, err)
		}
		if _, err := ReadFromCatalog(cat, "user-linked-skill", "escape.txt", 0, 0); !errors.Is(err, ErrInvalidResource) {
			t.Errorf("escaping resource inside user symlinked skill should fail with ErrInvalidResource, got %v", err)
		}
	})
}

// Property: For all extreme signed integer bounds (including math.MaxInt, math.MinInt, and
// negative offsets), ReadFromCatalog never panics and preserves 0 <= ReturnedLines <= TotalLines.
// Fault detected: Signed integer overflow in offset+limit causing negative slice end panic.
func TestReadFromCatalogOverflowAndExtremeBounds(t *testing.T) {
	t.Parallel()

	opts := isolatedOpts(t)
	cat, err := Discover(opts)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	full, err := ReadFromCatalog(cat, "tdd-verify", "", 0, 0)
	if err != nil {
		t.Fatalf("full ReadFromCatalog: %v", err)
	}
	if full.TotalLines < 3 {
		t.Fatalf("expected tdd-verify to have >= 3 lines, got %d", full.TotalLines)
	}

	cases := []struct {
		name              string
		offset            int
		limit             int
		wantOffset        int
		wantReturnedLines int
		wantTruncated     bool
	}{
		{
			name:              "offset_1_limit_MaxInt",
			offset:            1,
			limit:             math.MaxInt,
			wantOffset:        1,
			wantReturnedLines: full.TotalLines - 1,
			wantTruncated:     false,
		},
		{
			name:              "offset_MaxInt_limit_MaxInt",
			offset:            math.MaxInt,
			limit:             math.MaxInt,
			wantOffset:        math.MaxInt,
			wantReturnedLines: 0,
			wantTruncated:     false,
		},
		{
			name:              "offset_neg5_limit_MinInt",
			offset:            -5,
			limit:             math.MinInt,
			wantOffset:        0,
			wantReturnedLines: full.TotalLines,
			wantTruncated:     false,
		},
		{
			name:              "offset_0_limit_MaxInt",
			offset:            0,
			limit:             math.MaxInt,
			wantOffset:        0,
			wantReturnedLines: full.TotalLines,
			wantTruncated:     false,
		},
		{
			name:              "offset_2_limit_MinInt",
			offset:            2,
			limit:             math.MinInt,
			wantOffset:        2,
			wantReturnedLines: full.TotalLines - 2,
			wantTruncated:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, err := ReadFromCatalog(cat, "tdd-verify", "", tc.offset, tc.limit)
			if err != nil {
				t.Fatalf("ReadFromCatalog(%d, %d): %v", tc.offset, tc.limit, err)
			}
			if res.Offset != tc.wantOffset {
				t.Errorf("Offset = %d, want %d", res.Offset, tc.wantOffset)
			}
			if res.ReturnedLines != tc.wantReturnedLines {
				t.Errorf("ReturnedLines = %d, want %d", res.ReturnedLines, tc.wantReturnedLines)
			}
			if res.Truncated != tc.wantTruncated {
				t.Errorf("Truncated = %v, want %v", res.Truncated, tc.wantTruncated)
			}
			if res.ReturnedLines < 0 || res.ReturnedLines > res.TotalLines {
				t.Errorf("ReturnedLines %d out of bounds [0, %d]", res.ReturnedLines, res.TotalLines)
			}
		})
	}
}

// Property: FormatCatalog emits Warnings even when len(cat.Skills) == 0,
// keeps plain "No skills discovered." when warnings are absent, and emits zero em-dashes.
// Fault detected: Early return dropping cat.Warnings when a catalog has 0 skills.
func TestFormatCatalogPreservesWarningsWhenEmpty(t *testing.T) {
	t.Parallel()

	if got := FormatCatalog(nil); got != "No skills discovered." {
		t.Errorf("FormatCatalog(nil) = %q, want %q", got, "No skills discovered.")
	}
	if got := FormatCatalog(&Catalog{}); got != "No skills discovered." {
		t.Errorf("FormatCatalog(empty) = %q, want %q", got, "No skills discovered.")
	}

	got := FormatCatalog(&Catalog{
		Warnings: []string{
			"skipping repo skills dir \".agents/skills\": not a directory",
			"skipping user skills dir \"skills\": not a directory",
		},
	})
	want := "No skills discovered.\n\nWarnings:\n- skipping repo skills dir \".agents/skills\": not a directory\n- skipping user skills dir \"skills\": not a directory"
	if got != want {
		t.Errorf("FormatCatalog(empty with warnings) =\n%q\nwant:\n%q", got, want)
	}
	if strings.Contains(got, "\u2014") {
		t.Errorf("FormatCatalog output contains forbidden em-dash: %q", got)
	}
}
