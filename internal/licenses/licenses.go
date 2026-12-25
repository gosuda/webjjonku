//go:generate go run gen.go
//go:generate go run gen.go -module gui -package ./cmd/webjjonku-gui

// Package licenses embeds the project license, Go standard library license
// notices, and all transitive Go module licenses compiled into release binaries.
package licenses

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

//go:embed bundle.json
var rawBundleJSON []byte

// Bundle holds all embedded license entries for the binary.
type Bundle struct {
	GoVersion string  `json:"go_version"`
	Entries   []Entry `json:"entries"`
}

// Entry represents one licensed component (project, Go stdlib, stdlib vendor, or Go module).
type Entry struct {
	Module  string `json:"module"`
	Version string `json:"version,omitempty"`
	Kind    string `json:"kind"`
	Files   []File `json:"files"`
}

// File holds a single embedded license, notice, or patents file.
type File struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// Summary describes an embedded component without full license file bodies.
type Summary struct {
	Module  string   `json:"module"`
	Version string   `json:"version,omitempty"`
	Kind    string   `json:"kind"`
	Files   []string `json:"files"`
}

var (
	loadOnce     sync.Once
	cachedBundle Bundle
	cachedErr    error
)

// Load returns the parsed embedded license bundle.
func Load() (Bundle, error) {
	loadOnce.Do(func() {
		if err := json.Unmarshal(rawBundleJSON, &cachedBundle); err != nil {
			cachedErr = fmt.Errorf("parse embedded license bundle: %w", err)
		}
	})
	if cachedErr != nil {
		return Bundle{}, cachedErr
	}
	// Return a defensive copy of top-level slices.
	out := Bundle{
		GoVersion: cachedBundle.GoVersion,
		Entries:   make([]Entry, len(cachedBundle.Entries)),
	}
	for i, e := range cachedBundle.Entries {
		files := make([]File, len(e.Files))
		copy(files, e.Files)
		out.Entries[i] = Entry{
			Module:  e.Module,
			Version: e.Version,
			Kind:    e.Kind,
			Files:   files,
		}
	}
	return out, nil
}

// Filter returns entries matching query (case-insensitive substring match against
// Module or Kind). An empty query returns all entries.
func (b Bundle) Filter(query string) []Entry {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return b.Entries
	}
	var exact []Entry
	var partial []Entry
	for _, e := range b.Entries {
		modLower := strings.ToLower(e.Module)
		kindLower := strings.ToLower(e.Kind)
		if modLower == q {
			exact = append(exact, e)
			continue
		}
		if strings.Contains(modLower, q) || kindLower == q {
			partial = append(partial, e)
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return partial
}

// Summaries returns lightweight metadata for each entry.
func Summaries(entries []Entry) []Summary {
	out := make([]Summary, len(entries))
	for i, e := range entries {
		paths := make([]string, len(e.Files))
		for j, f := range e.Files {
			paths[j] = f.Path
		}
		out[i] = Summary{
			Module:  e.Module,
			Version: e.Version,
			Kind:    e.Kind,
			Files:   paths,
		}
	}
	return out
}

// RenderText formats the given entries as a plain-text license notice bundle.
func RenderText(goVersion string, entries []Entry) string {
	var out strings.Builder
	fmt.Fprintf(&out, "WebJjonku License and Third-Party Notices\n")
	fmt.Fprintf(&out, "Built with %s | %d components\n\n", goVersion, len(entries))
	out.WriteString("Components:\n")
	for _, e := range entries {
		if e.Version != "" {
			fmt.Fprintf(&out, "- %s (%s) [%s]\n", e.Module, e.Version, e.Kind)
		} else {
			fmt.Fprintf(&out, "- %s [%s]\n", e.Module, e.Kind)
		}
	}
	out.WriteString("\n")

	for _, e := range entries {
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
