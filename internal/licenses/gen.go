//go:build ignore

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

type licenseBundle struct {
	GoVersion string         `json:"go_version"`
	Entries   []licenseEntry `json:"entries"`
}

type licenseEntry struct {
	Module  string        `json:"module"`
	Version string        `json:"version,omitempty"`
	Kind    string        `json:"kind"`
	Files   []licenseFile `json:"files"`
}

type licenseFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

type targetPlatform struct {
	goos   string
	goarch string
}

var releaseTargets = []targetPlatform{
	{"linux", "amd64"},
	{"linux", "arm64"},
	{"darwin", "amd64"},
	{"darwin", "arm64"},
	{"windows", "amd64"},
	{"windows", "arm64"},
}

// The control panel is a module of its own. It has only a notice file, and it also runs in a browser.
func main() {
	module := flag.String("module", ".", "directory of the module, from the repository root")
	program := flag.String("package", "./cmd/webjjonku", "main package in the module")
	flag.Parse()
	if *module != "." {
		releaseTargets = append(releaseTargets, targetPlatform{"js", "wasm"})
	}
	if err := run(*module, *program); err != nil {
		fmt.Fprintf(os.Stderr, "gen-licenses: %v\n", err)
		os.Exit(1)
	}
}

func run(module, program string) error {
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}

	goVersion, err := goEnv(repoRoot, "GOVERSION")
	if err != nil {
		return err
	}
	goroot, err := goEnv(repoRoot, "GOROOT")
	if err != nil {
		return err
	}

	var entries []licenseEntry

	// 1. Project root license.
	projectLicense, err := readNormalizedFile(filepath.Join(repoRoot, "LICENSE"))
	if err != nil {
		return fmt.Errorf("read project LICENSE: %w", err)
	}
	entries = append(entries, licenseEntry{
		Module: "gosuda.org/webjjonku",
		Kind:   "project",
		Files:  []licenseFile{{Path: "LICENSE", Content: projectLicense}},
	})

	// 2. Go standard library LICENSE and PATENTS.
	stdFiles, err := collectGoStdlibFiles(goroot)
	if err != nil {
		return err
	}
	entries = append(entries, licenseEntry{
		Module:  "std",
		Version: goVersion,
		Kind:    "stdlib",
		Files:   stdFiles,
	})

	// 3. Go standard library vendored packages under GOROOT/src/vendor.
	vendorEntries, err := collectStdlibVendorEntries(goroot, goVersion)
	if err != nil {
		return err
	}
	entries = append(entries, vendorEntries...)

	// Ensure bundle.json exists so `go list -deps ./cmd/webjjonku` passes //go:embed validation on a fresh bootstrap.
	bundlePath := filepath.Join(repoRoot, "internal", "licenses", "bundle.json")
	moduleRoot := filepath.Join(repoRoot, filepath.FromSlash(module))
	if _, err := os.Stat(bundlePath); os.IsNotExist(err) {
		if err := os.WriteFile(bundlePath, []byte("{}\n"), 0o644); err != nil {
			return fmt.Errorf("bootstrap %s: %w", bundlePath, err)
		}
	}

	// 4. All transitive Go module dependencies across all release OS/Arch targets.
	modEntries, err := collectModuleEntries(moduleRoot, program)
	if err != nil {
		return err
	}
	entries = append(entries, modEntries...)

	// 5. The fonts in the control panel.
	fonts, err := readNormalizedFile(filepath.Join(moduleRoot, "internal", "plex", "LICENSE.txt"))
	switch {
	case err == nil:
		entries = append(entries, licenseEntry{
			Module: "IBM Plex Sans KR and IBM Plex Mono",
			Kind:   "fonts",
			Files:  []licenseFile{{Path: "LICENSE.txt", Content: fonts}},
		})
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("read the license of the fonts: %w", err)
	}

	bundle := licenseBundle{
		GoVersion: goVersion,
		Entries:   entries,
	}

	jsonBytes, err := json.MarshalIndent(bundle, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal bundle.json: %w", err)
	}
	jsonBytes = append(jsonBytes, '\n')

	if module == "." {
		if err := os.WriteFile(bundlePath, jsonBytes, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", bundlePath, err)
		}
	}

	noticePath := filepath.Join(moduleRoot, "THIRD_PARTY_LICENSES.txt")
	if err := os.WriteFile(noticePath, []byte(renderText(bundle)), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", noticePath, err)
	}

	totalFiles := 0
	for _, e := range entries {
		totalFiles += len(e.Files)
	}
	fmt.Printf("Generated %s (%d components, %d license files, %s)\n", noticePath, len(entries), totalFiles, goVersion)
	return nil
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found from %s", dir)
		}
		dir = parent
	}
}

func goEnv(repoRoot, key string) (string, error) {
	cmd := exec.Command("go", "env", key)
	cmd.Dir = repoRoot
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("go env %s: %w (%s)", key, err, strings.TrimSpace(string(out)))
	}
	val := strings.TrimSpace(string(out))
	if val == "" {
		return "", fmt.Errorf("go env %s returned empty", key)
	}
	return val, nil
}

func collectGoStdlibFiles(goroot string) ([]licenseFile, error) {
	var files []licenseFile

	licenseCandidates := []string{
		filepath.Join(goroot, "LICENSE"),
		filepath.Join(filepath.Dir(goroot), "LICENSE"), // Homebrew Go layout
	}
	foundLicense := false
	for _, p := range licenseCandidates {
		if content, err := readNormalizedFile(p); err == nil {
			files = append(files, licenseFile{Path: "LICENSE", Content: content})
			foundLicense = true
			break
		}
	}
	if !foundLicense {
		return nil, fmt.Errorf("Go stdlib LICENSE not found in %v", licenseCandidates)
	}

	patentsCandidates := []string{
		filepath.Join(goroot, "PATENTS"),
		filepath.Join(filepath.Dir(goroot), "PATENTS"),
	}
	for _, p := range patentsCandidates {
		if content, err := readNormalizedFile(p); err == nil {
			files = append(files, licenseFile{Path: "PATENTS", Content: content})
			break
		}
	}

	return files, nil
}

func collectStdlibVendorEntries(goroot, goVersion string) ([]licenseEntry, error) {
	vendorRoot := filepath.Join(goroot, "src", "vendor")
	if _, err := os.Stat(vendorRoot); err != nil {
		return nil, nil
	}

	byDir := make(map[string][]licenseFile)
	err := filepath.WalkDir(vendorRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !isLicenseFilename(d.Name()) {
			return nil
		}
		rel, err := filepath.Rel(vendorRoot, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		parent := filepath.ToSlash(filepath.Dir(rel))
		if parent == "." {
			parent = ""
		}
		modKey := "std/vendor"
		if parent != "" {
			modKey = "std/vendor/" + parent
		}
		content, err := readNormalizedFile(path)
		if err != nil {
			return err
		}
		byDir[modKey] = append(byDir[modKey], licenseFile{
			Path:    filepath.Base(relSlash),
			Content: content,
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk %s: %w", vendorRoot, err)
	}

	keys := make([]string, 0, len(byDir))
	for k := range byDir {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	entries := make([]licenseEntry, 0, len(keys))
	for _, k := range keys {
		files := byDir[k]
		sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
		entries = append(entries, licenseEntry{
			Module:  k,
			Version: goVersion,
			Kind:    "stdlib-vendor",
			Files:   files,
		})
	}
	return entries, nil
}

type modInfo struct {
	path    string
	version string
	dir     string
}

func collectModuleEntries(moduleRoot, program string) ([]licenseEntry, error) {
	seen := make(map[string]modInfo)

	for _, target := range releaseTargets {
		cmd := exec.Command(
			"go", "list", "-deps",
			"-f", "{{if .Module}}{{if not .Module.Main}}{{.Module.Path}}\t{{.Module.Version}}\t{{.Module.Dir}}{{end}}{{end}}",
			program,
		)
		cmd.Dir = moduleRoot
		cmd.Env = append(os.Environ(),
			"CGO_ENABLED=0",
			"GOOS="+target.goos,
			"GOARCH="+target.goarch,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("go list (%s/%s): %w (%s)", target.goos, target.goarch, err, strings.TrimSpace(string(out)))
		}
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			parts := strings.Split(line, "\t")
			if len(parts) != 3 {
				return nil, fmt.Errorf("unexpected go list line: %q", line)
			}
			m := modInfo{path: parts[0], version: parts[1], dir: parts[2]}
			if m.path == "gosuda.org/webjjonku" {
				continue // the project license is the first entry
			}
			if m.dir == "" {
				return nil, fmt.Errorf("module %s@%s has empty dir (run go mod download first)", m.path, m.version)
			}
			key := m.path + "@" + m.version
			seen[key] = m
		}
	}

	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	entries := make([]licenseEntry, 0, len(keys))
	for _, k := range keys {
		m := seen[k]
		files, err := collectDirLicenseFiles(m.dir)
		if err != nil {
			return nil, fmt.Errorf("collect licenses for %s@%s: %w", m.path, m.version, err)
		}
		if len(files) == 0 {
			return nil, fmt.Errorf("no license files found in module %s@%s (%s)", m.path, m.version, m.dir)
		}
		entries = append(entries, licenseEntry{
			Module:  m.path,
			Version: m.version,
			Kind:    "module",
			Files:   files,
		})
	}
	return entries, nil
}

func collectDirLicenseFiles(root string) ([]licenseFile, error) {
	var files []licenseFile
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !isLicenseFilename(d.Name()) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		content, err := readNormalizedFile(path)
		if err != nil {
			return err
		}
		files = append(files, licenseFile{
			Path:    filepath.ToSlash(rel),
			Content: content,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

func isLicenseFilename(name string) bool {
	upper := strings.ToUpper(name)
	for _, ext := range []string{".GO", ".SH", ".PY", ".C", ".H", ".S", ".JS", ".TS", ".JSON", ".YAML", ".YML"} {
		if strings.HasSuffix(upper, ext) {
			return false
		}
	}
	for _, prefix := range []string{"LICENSE", "LICENCE", "COPYING", "NOTICE", "PATENTS"} {
		if upper == prefix ||
			strings.HasPrefix(upper, prefix+".") ||
			strings.HasPrefix(upper, prefix+"-") ||
			strings.HasPrefix(upper, prefix+"_") {
			return true
		}
	}
	return false
}

func readNormalizedFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := string(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")))
	s = strings.TrimRight(s, " \t\n") + "\n"
	return s, nil
}

func renderText(b licenseBundle) string {
	var out strings.Builder
	fmt.Fprintf(&out, "WebJjonku License and Third-Party Notices\n")
	fmt.Fprintf(&out, "Built with %s | %d components\n\n", b.GoVersion, len(b.Entries))
	out.WriteString("Components:\n")
	for _, e := range b.Entries {
		if e.Version != "" {
			fmt.Fprintf(&out, "- %s (%s) [%s]\n", e.Module, e.Version, e.Kind)
		} else {
			fmt.Fprintf(&out, "- %s [%s]\n", e.Module, e.Kind)
		}
	}
	out.WriteString("\n")

	for _, e := range b.Entries {
		out.WriteString(strings.Repeat("=", 78) + "\n")
		if e.Version != "" {
			fmt.Fprintf(&out, "Component: %s (%s) [%s]\n", e.Module, e.Version, e.Kind)
		} else {
			fmt.Fprintf(&out, "Component: %s [%s]\n", e.Module, e.Kind)
		}
		out.WriteString(strings.Repeat("=", 78) + "\n\n")
		for idx, f := range e.Files {
			if idx > 0 {
				out.WriteString("\n")
			}
			fmt.Fprintf(&out, "--- File: %s ---\n\n", f.Path)
			out.WriteString(f.Content)
			if !strings.HasSuffix(f.Content, "\n") {
				out.WriteString("\n")
			}
		}
		out.WriteString("\n")
	}
	return out.String()
}
