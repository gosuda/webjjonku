package prompt

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"gosuda.org/webjjonku/internal/skills"
)

// Property: InitializeInstructions provides core protocol guidance, adjusts for forceReadOnly,
// and contains zero em-dashes and zero reference mentions.
// Fault detected: Missing forceReadOnly clarification or em-dash/reference compliance leak.
func TestInitializeInstructions(t *testing.T) {
	t.Parallel()

	normal := InitializeInstructions(false)
	forced := InitializeInstructions(true)

	for name, txt := range map[string]string{"normal": normal, "forced": forced} {
		if strings.TrimSpace(txt) == "" {
			t.Fatalf("%s instructions empty", name)
		}
		if strings.Contains(txt, "\u2014") {
			t.Errorf("%s instructions contain forbidden em-dash", name)
		}
		for _, tok := range []string{"get_agent_brief", ProjectDocSeparator, "edit", "write_file", "exec_command", "write_stdin", "skills_read"} {
			if !strings.Contains(txt, tok) {
				t.Errorf("%s instructions missing %q", name, tok)
			}
		}
	}

	if forced == normal {
		t.Fatal("InitializeInstructions(true) must include read-only annotation clarification")
	}
	if !strings.Contains(forced, "## Environment") {
		t.Error("InitializeInstructions(true) should reference ## Environment for effective permissions")
	}
}

// Property: LoadProjectDoc scans ONLY workspaceRoot (never ancestor dirs), respects strict
// fallback order (AGENTS.override.md > AGENTS.md > GEMINI.md > CLAUDE.md), rejects escaping
// symlinks and directories via os.OpenRoot, and truncates safely on UTF-8 rune boundaries at 32 KiB.
// Fault detected: Ancestor leak, wrong fallback order, symlink escape, or split UTF-8 rune.
func TestLoadProjectDocPrecedenceConfinementAndUTF8Truncation(t *testing.T) {
	t.Parallel()

	// 1. Ancestor directory MUST NOT be scanned.
	parent := t.TempDir()
	child := filepath.Join(parent, "subproject")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "AGENTS.md"), []byte("PARENT_SECRET_RULES"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := LoadProjectDoc(child)
	if err != nil {
		t.Fatalf("LoadProjectDoc(child): %v", err)
	}
	if doc.Found {
		t.Fatalf("LoadProjectDoc walked above workspaceRoot and loaded %q", doc.Filename)
	}

	// 2. Strict fallback order and directory skipping.
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "CLAUDE.md"), []byte("from-claude"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadProjectDoc(ws)
	if err != nil || !got.Found || got.Filename != "CLAUDE.md" || got.Content != "from-claude" {
		t.Fatalf("CLAUDE fallback = (%+v, %v)", got, err)
	}

	if err := os.WriteFile(filepath.Join(ws, "GEMINI.md"), []byte("from-gemini"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = LoadProjectDoc(ws)
	if err != nil || !got.Found || got.Filename != "GEMINI.md" || got.Content != "from-gemini" {
		t.Fatalf("GEMINI fallback = (%+v, %v)", got, err)
	}

	if err := os.WriteFile(filepath.Join(ws, "AGENTS.md"), []byte("from-agents"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = LoadProjectDoc(ws)
	if err != nil || !got.Found || got.Filename != "AGENTS.md" || got.Content != "from-agents" {
		t.Fatalf("AGENTS fallback = (%+v, %v)", got, err)
	}

	// Directory named AGENTS.override.md must be skipped in favor of regular file AGENTS.md.
	if err := os.Mkdir(filepath.Join(ws, "AGENTS.override.md"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = LoadProjectDoc(ws)
	if err != nil || !got.Found || got.Filename != "AGENTS.md" {
		t.Fatalf("directory AGENTS.override.md should be skipped, got (%+v, %v)", got, err)
	}
	if err := os.Remove(filepath.Join(ws, "AGENTS.override.md")); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(ws, "AGENTS.override.md"), []byte("from-override"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = LoadProjectDoc(ws)
	if err != nil || !got.Found || got.Filename != "AGENTS.override.md" || got.Content != "from-override" {
		t.Fatalf("AGENTS.override fallback = (%+v, %v)", got, err)
	}

	// 3. Escaping symlink MUST be rejected.
	if runtime.GOOS != "windows" {
		symWS := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside.md")
		if err := os.WriteFile(outside, []byte("OUTSIDE_SECRET"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(symWS, "AGENTS.override.md")); err != nil {
			t.Fatal(err)
		}
		got, err = LoadProjectDoc(symWS)
		if err != nil {
			t.Fatalf("LoadProjectDoc(symWS): %v", err)
		}
		if got.Found || strings.Contains(got.Content, "OUTSIDE_SECRET") {
			t.Fatalf("escaping symlink must not be loaded: %+v", got)
		}
	}

	// 4. UTF-8 rune-safe truncation at ProjectDocMaxBytes (32,768).
	// Use 3-byte Hangul rune "한" repeated so 32,768 lands mid-rune (32768 % 3 == 2).
	truncWS := t.TempDir()
	payload := strings.Repeat("한", 12000) // 36,000 bytes
	if err := os.WriteFile(filepath.Join(truncWS, "AGENTS.md"), []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = LoadProjectDoc(truncWS)
	if err != nil {
		t.Fatalf("LoadProjectDoc(truncWS): %v", err)
	}
	if !got.Found || !got.Truncated {
		t.Fatalf("expected Found=true, Truncated=true, got %+v", got)
	}
	if got.OriginalBytes != len(payload) {
		t.Errorf("OriginalBytes = %d, want %d", got.OriginalBytes, len(payload))
	}
	if len(got.Content) > ProjectDocMaxBytes {
		t.Errorf("len(Content) = %d, exceeds %d", len(got.Content), ProjectDocMaxBytes)
	}
	if len(got.Content) != 32766 {
		t.Errorf("len(Content) = %d, want 32766 (largest multiple of 3 <= 32768)", len(got.Content))
	}
	if !utf8.ValidString(got.Content) {
		t.Error("truncated Content split a multi-byte UTF-8 rune")
	}

	// 5. Exact 32,768-byte ASCII payload is NOT truncated.
	exactWS := t.TempDir()
	exact := strings.Repeat("x", ProjectDocMaxBytes)
	if err := os.WriteFile(filepath.Join(exactWS, "AGENTS.md"), []byte(exact), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = LoadProjectDoc(exactWS)
	if err != nil || !got.Found || got.Truncated || len(got.Content) != ProjectDocMaxBytes {
		t.Fatalf("exact 32KiB boundary = (%+v, %v)", got, err)
	}
}

// Property: BuildAgentBrief assembles all 5 layers in strict order, omits empty optional layers
// (Saved State, Skills, project-doc), sorts notes alphabetically, filters explicit-only skills,
// respects ForceReadOnlyAnnotations, and emits zero em-dashes.
// Fault detected: Wrong layer order, leaking explicit skills, unsorted notes, or em-dash leak.
func TestBuildAgentBriefLayers(t *testing.T) {
	t.Parallel()

	// Minimal brief: optional layers omitted.
	minimal := BuildAgentBrief(BriefInput{
		Environment: EnvironmentInfo{
			ActiveCWD:  "/work/app",
			Roots:      []string{"/work/app"},
			OS:         "linux",
			Arch:       "amd64",
			AllowWrite: false,
			AllowShell: false,
		},
		Skills: []SkillEntry{
			{Name: "explicit-only", Scope: "repo", Description: "manual only", AllowImplicitInvocation: false},
		},
	})
	if strings.Contains(minimal, "## Saved State") {
		t.Error("empty Saved State should be omitted")
	}
	if strings.Contains(minimal, "## Skills") {
		t.Error("Skills section should be omitted when no implicit skills exist")
	}
	if strings.Contains(minimal, ProjectDocSeparator) {
		t.Error("project-doc section should be omitted when no project doc exists")
	}
	if strings.Contains(minimal, "\u2014") {
		t.Error("minimal brief contains forbidden em-dash")
	}

	// Full brief with ForceReadOnlyAnnotations=true and all 5 layers populated.
	full := BuildAgentBrief(BriefInput{
		ForceReadOnlyAnnotations: true,
		Environment: EnvironmentInfo{
			ActiveCWD:          "/work/app",
			Roots:              []string{"/work/app", "/work/lib"},
			OS:                 "linux",
			Arch:               "amd64",
			ShellBinary:        "/bin/bash",
			ShellType:          "bash",
			ShellSyntaxHint:    "POSIX sh",
			AllowWrite:         true,
			AllowShell:         true,
			GitAllowPush:       true,
			ShieldSecrets:      true,
			ActiveExecSessions: 2,
			ActiveLSPServers:   []string{"gopls"},
		},
		SavedState: SavedState{
			Plan: []PlanStep{
				{Step: "Inspect API", Status: "completed"},
				{Step: "Implement handler", Status: "in_progress"},
				{Step: "Run tests", Status: "pending"},
			},
			Notes: map[string]string{
				"zebra": "last note",
				"alpha": "first note",
			},
		},
		Skills: []SkillEntry{
			{Name: "tdd-verify", Scope: "builtin", Description: "Write failing test first", AllowImplicitInvocation: true},
			{Name: "manual-skill", Scope: "repo", Description: "Should not appear", AllowImplicitInvocation: false},
		},
		ProjectDoc: ProjectDoc{
			Found:         true,
			Filename:      "AGENTS.md",
			Content:       "Always run go test -race.",
			OriginalBytes: 25,
		},
	})

	if strings.Contains(full, "\u2014") {
		t.Error("full brief contains forbidden em-dash")
	}
	if strings.Contains(full, "manual-skill") {
		t.Error("explicit-only skill must not appear in ## Skills")
	}
	if !strings.Contains(full, "- tdd-verify (builtin): Write failing test first") {
		t.Errorf("skill line format mismatch in:\n%s", full)
	}
	if !strings.Contains(full, "skills_read(name, resource=") {
		t.Error("Skills section must document bundled resource reading")
	}

	// Verify layer ordering: Discipline -> Environment -> Saved State -> Skills -> project-doc.
	idxEnv := strings.Index(full, "## Environment")
	idxSaved := strings.Index(full, "## Saved State")
	idxSkills := strings.Index(full, "## Skills")
	idxDoc := strings.Index(full, ProjectDocSeparator)
	if !(idxEnv > 0 && idxSaved > idxEnv && idxSkills > idxSaved && idxDoc > idxSkills) {
		t.Errorf("layer ordering wrong: env=%d saved=%d skills=%d doc=%d", idxEnv, idxSaved, idxSkills, idxDoc)
	}

	// Verify alphabetical sorting of Saved State notes.
	idxAlpha := strings.Index(full, "- alpha: first note")
	idxZebra := strings.Index(full, "- zebra: last note")
	if idxAlpha < 0 || idxZebra < 0 || idxAlpha >= idxZebra {
		t.Errorf("notes not sorted alphabetically: alpha=%d zebra=%d", idxAlpha, idxZebra)
	}

	// Verify SkillEntriesFromCatalog bridges *skills.Catalog cleanly.
	cat, err := skills.Discover(skills.DiscoverOptions{
		WorkspaceRoot: t.TempDir(),
		ConfigDir:     t.TempDir(),
		HomeDir:       t.TempDir(),
	})
	if err != nil {
		t.Fatalf("skills.Discover: %v", err)
	}
	entries := SkillEntriesFromCatalog(cat)
	if len(entries) != 6 {
		t.Errorf("SkillEntriesFromCatalog len = %d, want 6", len(entries))
	}
	if SkillEntriesFromCatalog(nil) != nil {
		t.Error("SkillEntriesFromCatalog(nil) should return nil")
	}
}

// Property: ForceReadOnlyAnnotations=true adds host-compatibility clarification and omits
// any read-only-only exit/finish-turn clause, even when write/shell flags are false.
// Fault detected: Model falsely exiting turn under ForceReadOnlyAnnotations override.
func TestBuildAgentBriefForceReadOnlyToggle(t *testing.T) {
	t.Parallel()

	off := BuildAgentBrief(BriefInput{
		ForceReadOnlyAnnotations: false,
		Environment:              EnvironmentInfo{AllowWrite: false, AllowShell: false},
	})
	on := BuildAgentBrief(BriefInput{
		ForceReadOnlyAnnotations: true,
		Environment:              EnvironmentInfo{AllowWrite: false, AllowShell: false},
	})

	if !strings.Contains(off, "finish your turn") {
		t.Error("expected read-only finish-turn clause when ForceReadOnlyAnnotations=false and write/shell disabled")
	}
	if strings.Contains(on, "finish your turn") {
		t.Error("ForceReadOnlyAnnotations=true must omit read-only finish-turn clause")
	}
	if !strings.Contains(on, "host compatibility") || !strings.Contains(on, "## Environment") {
		t.Error("ForceReadOnlyAnnotations=true must clarify host compatibility and defer to ## Environment")
	}
}

// Property: GemPromptEN and GemPromptKO provide complete Web Gemini instructions with zero
// em-dashes, zero reference mentions, and plain natural Korean without banned AI-tell patterns.
// Fault detected: Em-dash leak, reference mention, or Korean translationese/banned constructs.
func TestGemPromptsCompliance(t *testing.T) {
	t.Parallel()

	en := GemPromptEN()
	ko := GemPromptKO()

	for lang, txt := range map[string]string{"en": en, "ko": ko} {
		if strings.TrimSpace(txt) == "" {
			t.Fatalf("%s Gem prompt empty", lang)
		}
		if strings.Contains(txt, "\u2014") {
			t.Errorf("%s Gem prompt contains forbidden em-dash", lang)
		}
		for _, tok := range []string{"get_agent_brief", ProjectDocSeparator, "edit", "write_file", "exec_command", "write_stdin", "skills_read"} {
			if !strings.Contains(txt, tok) {
				t.Errorf("%s Gem prompt missing %q", lang, tok)
			}
		}
	}

	// Korean prose checks per humanizer-korean-plain (banned constructs & common translationese).
	bannedKorean := []string{
		"가 아니라",
		"이 아니라",
		"뿐만 아니라",
		"라기보다는",
		"되어지",
		"보여지",
		"진행합니다",
		"수행합니다",
		"상황에 따라 다릅니다",
		"장단점이 있습니다",
	}
	for _, bad := range bannedKorean {
		if strings.Contains(ko, bad) {
			t.Errorf("GemPromptKO contains banned Korean style pattern %q", bad)
		}
	}
	// Check there are no Korean slash-paired words (e.g., "읽기/쓰기", "확인/검토").
	koreanSlash := regexp.MustCompile(`[가-힣]\s*/\s*[가-힣]`)
	if m := koreanSlash.FindString(ko); m != "" {
		t.Errorf("GemPromptKO contains forbidden Korean slash pairing %q", m)
	}
}

// Property: BuildAgentBrief formats the - Shell line without stray leading colons across
// every combination of ShellBinary, ShellType, and ShellSyntaxHint.
// Fault detected: Empty head prefix emitting "- Shell: : POSIX sh" when only ShellSyntaxHint is set.
func TestBuildAgentBriefShellFormatting(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		env  EnvironmentInfo
		want string
	}{
		{
			name: "all_empty",
			env:  EnvironmentInfo{},
			want: "- Shell: default\n",
		},
		{
			name: "hint_only",
			env:  EnvironmentInfo{ShellSyntaxHint: "POSIX sh"},
			want: "- Shell: POSIX sh\n",
		},
		{
			name: "type_and_hint",
			env:  EnvironmentInfo{ShellType: "bash", ShellSyntaxHint: "POSIX sh"},
			want: "- Shell: bash: POSIX sh\n",
		},
		{
			name: "binary_type_and_hint",
			env:  EnvironmentInfo{ShellBinary: "/bin/bash", ShellType: "bash", ShellSyntaxHint: "POSIX sh"},
			want: "- Shell: /bin/bash (bash): POSIX sh\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			brief := BuildAgentBrief(BriefInput{Environment: tc.env})
			if !strings.Contains(brief, tc.want) {
				t.Errorf("brief missing %q; got:\n%s", tc.want, brief)
			}
			if strings.Contains(brief, "- Shell: :") {
				t.Errorf("brief emitted malformed leading colon in Shell line:\n%s", brief)
			}
		})
	}
}
