package lsp

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

func decodeLocations(raw json.RawMessage, root string) []FileLocation {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if !strings.HasPrefix(trimmed, "[") {
		var single wireLocation
		if err := json.Unmarshal(raw, &single); err != nil {
			return nil
		}
		return appendLocation(nil, root, single.URI, single.Range)
	}
	if links := decodeLocationLinks(raw, root); len(links) != 0 {
		return links
	}
	var locs []wireLocation
	if err := json.Unmarshal(raw, &locs); err != nil {
		return nil
	}
	var out []FileLocation
	for _, loc := range locs {
		out = appendLocation(out, root, loc.URI, loc.Range)
	}
	return out
}

func decodeLocationLinks(raw json.RawMessage, root string) []FileLocation {
	var links []wireLocationLink
	if err := json.Unmarshal(raw, &links); err != nil {
		return nil
	}
	var out []FileLocation
	for _, link := range links {
		r := link.TargetSelectionRange
		if r == (Range{}) {
			r = link.TargetRange
		}
		out = appendLocation(out, root, link.TargetURI, r)
	}
	return out
}

func appendLocation(out []FileLocation, root, uri string, r Range) []FileLocation {
	if uri == "" {
		return out
	}
	p, err := URIToPath(uri)
	if err != nil {
		p = uri
	}
	return append(out, FileLocation{
		FilePath:  p,
		RelPath:   relativeDisplayPath(root, p),
		Line:      r.Start.Line + 1,
		Column:    r.Start.Character + 1,
		EndLine:   r.End.Line + 1,
		EndColumn: r.End.Character + 1,
	})
}

func decodeHover(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var h wireHover
	if err := json.Unmarshal(raw, &h); err != nil {
		return ""
	}
	return extractHoverContents(h.Contents)
}

func extractHoverContents(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Kind     string `json:"kind"`
		Language string `json:"language"`
		Value    string `json:"value"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Value != "" {
		return strings.TrimSpace(obj.Value)
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err == nil {
		parts := make([]string, 0, len(arr))
		for _, elem := range arr {
			if piece := extractHoverContents(elem); piece != "" {
				parts = append(parts, piece)
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

func decodeDocumentSymbols(raw json.RawMessage, absPath, root string) []SymbolInfo {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	rel := relativeDisplayPath(root, absPath)

	var symInfos []wireSymbolInformation
	if err := json.Unmarshal(raw, &symInfos); err == nil && len(symInfos) > 0 && symInfos[0].Location.URI != "" {
		out := make([]SymbolInfo, 0, len(symInfos))
		for _, si := range symInfos {
			p, pathErr := URIToPath(si.Location.URI)
			if pathErr != nil {
				p = absPath
			}
			out = append(out, SymbolInfo{
				Name:          si.Name,
				Kind:          symbolKindName(si.Kind),
				ContainerName: si.ContainerName,
				FilePath:      p,
				RelPath:       relativeDisplayPath(root, p),
				Line:          si.Location.Range.Start.Line + 1,
				Column:        si.Location.Range.Start.Character + 1,
			})
		}
		return out
	}

	var docSyms []wireDocumentSymbol
	if err := json.Unmarshal(raw, &docSyms); err != nil {
		return nil
	}
	var out []SymbolInfo
	var walk func(items []wireDocumentSymbol, container string)
	walk = func(items []wireDocumentSymbol, container string) {
		for _, item := range items {
			r := item.SelectionRange
			if r.Start == (Position{}) && r.End == (Position{}) {
				r = item.Range
			}
			out = append(out, SymbolInfo{
				Name:          item.Name,
				Kind:          symbolKindName(item.Kind),
				ContainerName: container,
				FilePath:      absPath,
				RelPath:       rel,
				Line:          r.Start.Line + 1,
				Column:        r.Start.Character + 1,
			})
			if len(item.Children) > 0 {
				walk(item.Children, item.Name)
			}
		}
	}
	walk(docSyms, "")
	return out
}

func decodeWorkspaceSymbols(raw json.RawMessage, root string) []SymbolInfo {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var symInfos []wireSymbolInformation
	if err := json.Unmarshal(raw, &symInfos); err != nil {
		return nil
	}
	out := make([]SymbolInfo, 0, len(symInfos))
	for _, si := range symInfos {
		p, err := URIToPath(si.Location.URI)
		if err != nil {
			p = si.Location.URI
		}
		out = append(out, SymbolInfo{
			Name:          si.Name,
			Kind:          symbolKindName(si.Kind),
			ContainerName: si.ContainerName,
			FilePath:      p,
			RelPath:       relativeDisplayPath(root, p),
			Line:          si.Location.Range.Start.Line + 1,
			Column:        si.Location.Range.Start.Character + 1,
		})
	}
	return out
}

func formatDiagnosticsText(diags []Diagnostic, relPath, serverName string, degraded bool) string {
	if len(diags) == 0 {
		if degraded {
			return fmt.Sprintf("No diagnostics for %s (no language server available).", relPath)
		}
		if serverName != "" {
			return fmt.Sprintf("No diagnostics for %s (%s).", relPath, serverName)
		}
		return fmt.Sprintf("No diagnostics for %s.", relPath)
	}
	lines := make([]string, 0, len(diags))
	for _, d := range diags {
		lines = append(lines, FormatDiagnostic(d, relPath))
	}
	return strings.Join(lines, "\n")
}

func formatLocationsText(action string, locs []FileLocation) string {
	if len(locs) == 0 {
		return fmt.Sprintf("No %s results found.", action)
	}
	lines := make([]string, 0, len(locs))
	for _, loc := range locs {
		path := loc.RelPath
		if path == "" {
			path = loc.FilePath
		}
		lines = append(lines, fmt.Sprintf("%s:%d:%d", path, loc.Line, loc.Column))
	}
	return strings.Join(lines, "\n")
}

func formatSymbolsText(syms []SymbolInfo) string {
	if len(syms) == 0 {
		return "No symbols found."
	}
	lines := make([]string, 0, len(syms))
	for _, s := range syms {
		var b strings.Builder
		if s.Kind != "" {
			fmt.Fprintf(&b, "[%s] ", s.Kind)
		}
		if s.ContainerName != "" {
			fmt.Fprintf(&b, "%s.", s.ContainerName)
		}
		b.WriteString(s.Name)
		path := s.RelPath
		if path == "" {
			path = s.FilePath
		}
		if path != "" && s.Line > 0 {
			fmt.Fprintf(&b, " (%s:%d:%d)", path, s.Line, max(1, s.Column))
		}
		lines = append(lines, b.String())
	}
	return strings.Join(lines, "\n")
}

func formatWorkspaceEditText(action, root string, byPath map[string][]TextEdit, applied []string) string {
	paths := make([]string, 0, len(byPath))
	for p := range byPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var b strings.Builder
	if len(applied) > 0 {
		fmt.Fprintf(&b, "Applied %s edits to %d file(s):", action, len(applied))
	} else {
		fmt.Fprintf(&b, "Planned %s edits for %d file(s):", action, len(paths))
	}
	for _, p := range paths {
		fmt.Fprintf(&b, "\n- %s (%d edits)", relativeDisplayPath(root, p), len(byPath[p]))
	}
	return b.String()
}

func formatCodeActionsText(actions []CodeAction, applied []string) string {
	if len(actions) == 0 {
		return "No code actions available."
	}
	var b strings.Builder
	for i, a := range actions {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d. %s", i+1, a.Title)
		if a.Kind != "" {
			fmt.Fprintf(&b, " [%s]", a.Kind)
		}
	}
	if len(applied) > 0 {
		fmt.Fprintf(&b, "\nApplied edits to: %s", strings.Join(applied, ", "))
	}
	return b.String()
}
