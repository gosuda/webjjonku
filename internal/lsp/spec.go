package lsp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ServerSpec describes how to detect, root, and launch a language server.
type ServerSpec struct {
	Name            string
	Command         string
	Args            []string
	FallbackCommand string
	FallbackArgs    []string
	Extensions      []string
	RootMarkers     []string
	LanguageIDs     map[string]string
	DefaultLangID   string
	Env             []string
	InitOptions     any
}

// DefaultServerSpecs returns the built-in language server configurations.
func DefaultServerSpecs() []ServerSpec {
	return []ServerSpec{
		{
			Name:          "gopls",
			Command:       "gopls",
			Args:          []string{"serve"},
			Extensions:    []string{".go", ".mod", ".sum"},
			RootMarkers:   []string{"go.mod", "go.work", "go.sum"},
			DefaultLangID: "go",
			LanguageIDs: map[string]string{
				".go":  "go",
				".mod": "go",
				".sum": "go",
			},
		},
		{
			Name:          "typescript-language-server",
			Command:       "typescript-language-server",
			Args:          []string{"--stdio"},
			Extensions:    []string{".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs"},
			RootMarkers:   []string{"tsconfig.json", "package.json", "jsconfig.json"},
			DefaultLangID: "typescript",
			LanguageIDs: map[string]string{
				".ts":  "typescript",
				".tsx": "typescriptreact",
				".js":  "javascript",
				".jsx": "javascriptreact",
				".mjs": "javascript",
				".cjs": "javascript",
			},
		},
		{
			Name:          "rust-analyzer",
			Command:       "rust-analyzer",
			Extensions:    []string{".rs"},
			RootMarkers:   []string{"Cargo.toml", "rust-analyzer.toml"},
			DefaultLangID: "rust",
			LanguageIDs: map[string]string{
				".rs": "rust",
			},
		},
		{
			Name:            "pyright-langserver",
			Command:         "pyright-langserver",
			Args:            []string{"--stdio"},
			FallbackCommand: "basedpyright-langserver",
			FallbackArgs:    []string{"--stdio"},
			Extensions:      []string{".py", ".pyi"},
			RootMarkers:     []string{"pyproject.toml", "pyrightconfig.json", "setup.py", "setup.cfg", "requirements.txt", "Pipfile"},
			DefaultLangID:   "python",
			LanguageIDs: map[string]string{
				".py":  "python",
				".pyi": "python",
			},
		},
		{
			Name:          "clangd",
			Command:       "clangd",
			Args:          []string{"--background-index"},
			Extensions:    []string{".c", ".cpp", ".cc", ".cxx", ".h", ".hpp", ".hxx", ".hh"},
			RootMarkers:   []string{"compile_commands.json", "CMakeLists.txt", ".clangd", "Makefile"},
			DefaultLangID: "cpp",
			LanguageIDs: map[string]string{
				".c":   "c",
				".h":   "c",
				".cpp": "cpp",
				".cc":  "cpp",
				".cxx": "cpp",
				".hpp": "cpp",
				".hxx": "cpp",
				".hh":  "cpp",
			},
		},
	}
}

// LanguageID returns the LSP languageId for filePath under this spec.
func (s ServerSpec) LanguageID(filePath string) string {
	ext := strings.ToLower(filepath.Ext(filePath))
	if s.LanguageIDs != nil {
		if id, ok := s.LanguageIDs[ext]; ok && id != "" {
			return id
		}
	}
	if s.DefaultLangID != "" {
		return s.DefaultLangID
	}
	return strings.TrimPrefix(ext, ".")
}

// MatchesFile reports whether this server spec handles filePath by extension.
func (s ServerSpec) MatchesFile(filePath string) bool {
	ext := strings.ToLower(filepath.Ext(filePath))
	if ext == "" {
		return false
	}
	for _, candidate := range s.Extensions {
		if strings.EqualFold(candidate, ext) {
			return true
		}
	}
	return false
}

// FindProjectRoot walks upward from filePath's directory up to workspaceRoot
// looking for any marker in markers. If no marker is found, it defaults to
// workspaceRoot (or filePath's directory when workspaceRoot is empty).
func FindProjectRoot(filePath, workspaceRoot string, markers []string) string {
	cleanRoot := ""
	if workspaceRoot != "" {
		cleanRoot = absOrClean(workspaceRoot)
	}

	startDir := cleanRoot
	if filePath != "" {
		startDir = filepath.Dir(absOrClean(filePath))
	}
	if startDir != "" && len(markers) != 0 {
		if dir, ok := findMarkerUpward(startDir, cleanRoot, markers); ok {
			return dir
		}
	}

	if cleanRoot != "" {
		return cleanRoot
	}
	return startDir
}

func absOrClean(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(path)
}

func findMarkerUpward(startDir, cleanRoot string, markers []string) (string, bool) {
	limitToWorkspace := cleanRoot != "" && isPathWithinRoot(cleanRoot, startDir)
	dir := startDir
	for {
		if hasMarker(dir, markers) {
			return dir, true
		}
		if limitToWorkspace && dir == cleanRoot {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", false
}

func hasMarker(dir string, markers []string) bool {
	for _, marker := range markers {
		if marker == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return true
		}
	}
	return false
}

func resolveSpecBinary(spec ServerSpec, lookPath func(string) (string, error)) (string, []string, bool) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if spec.Command != "" {
		if bin, ok := lookupBinary(spec.Command, lookPath); ok {
			return bin, append([]string(nil), spec.Args...), true
		}
	}
	if spec.FallbackCommand != "" {
		if bin, ok := lookupBinary(spec.FallbackCommand, lookPath); ok {
			args := spec.FallbackArgs
			if len(args) == 0 {
				args = spec.Args
			}
			return bin, append([]string(nil), args...), true
		}
	}
	return "", nil, false
}

func lookupBinary(cmd string, lookPath func(string) (string, error)) (string, bool) {
	if filepath.IsAbs(cmd) || strings.ContainsRune(cmd, filepath.Separator) {
		info, err := os.Stat(cmd)
		if err == nil && !info.IsDir() {
			return cmd, true
		}
		return "", false
	}
	resolved, err := lookPath(cmd)
	if err != nil || resolved == "" {
		return "", false
	}
	return resolved, true
}
