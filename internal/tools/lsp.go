package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/lsp"
)

type lspArgs = struct {
	Action  string `json:"action"`
	Path    string `json:"path"`
	Line    int    `json:"line"`
	Symbol  string `json:"symbol"`
	NewName string `json:"new_name"`
	Query   string `json:"query"`
	Apply   bool   `json:"apply"`
}

// RegisterLSPTool registers Category C tool (14): lsp.
func RegisterLSPTool(deps *Deps) []ToolDef {
	return []ToolDef{lspToolDef(deps)}
}

func lspToolDef(deps *Deps) ToolDef {
	return ToolDef{
		Name:             "lsp",
		Title:            "LSP Operations",
		Description:      "Semantic code intelligence via LSP pool (diagnostics, definition, type_definition, implementation, references, hover, symbols, rename, code_actions). Resolves 1-based line + symbol#N to UTF-16 column.",
		ReadOnly:         false,
		Idempotent:       false,
		RequiresWrite:    false,
		MutatesWorkspace: false,
		InputSchema:      lspSchema(),
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			return runLSP(deps, ctx, rawArgs)
		},
	}
}

func lspSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action":   map[string]any{"type": "string", "enum": []string{"diagnostics", "definition", "type_definition", "implementation", "references", "hover", "symbols", "rename", "code_actions"}},
			"path":     map[string]any{"type": "string"},
			"line":     map[string]any{"type": "integer", "minimum": 1},
			"symbol":   map[string]any{"type": "string"},
			"new_name": map[string]any{"type": "string"},
			"query":    map[string]any{"type": "string"},
			"apply":    map[string]any{"type": "boolean"},
		},
		"required":             []string{"action"},
		"additionalProperties": false,
	}
}

func runLSP(deps *Deps, ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
	args, err := DecodeArgs[lspArgs](rawArgs)
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	if deps == nil || deps.Workspace == nil {
		return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
	}
	if deps.LSP == nil {
		return ToolOutcome{IsError: true, Text: "LSP pool not initialized"}
	}
	chatID := chatctx.FromContext(ctx)
	absPath, rootPath, err := resolveLSPPath(deps, chatID, args.Path)
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	cfg := getConfig(deps)
	if out, blocked := guardLSPApply(ctx, deps, cfg.AllowWrite, args, rootPath); blocked {
		return out
	}
	req := lsp.Request{
		Action:  args.Action,
		Path:    absPath,
		Line:    args.Line,
		Symbol:  args.Symbol,
		NewName: args.NewName,
		Query:   args.Query,
		Apply:   args.Apply,
	}
	resp, err := deps.LSP.Execute(ctx, rootPath, req)
	out := ToolOutcome{Text: resp.Text}
	if err != nil {
		out.IsError = true
		out.Text = fmt.Sprintf("LSP execution failed: %v", err)
		if len(resp.Applied) == 0 {
			return out
		}
	}
	meta := LSPLiveMeta{RootPath: rootPath, AbsPath: absPath, Applied: resp.Applied}
	out.LiveMeta = meta
	if len(meta.Applied) > 0 {
		recordLSPWrites(ctx, deps, meta, &out)
	}
	return out
}

func resolveLSPPath(deps *Deps, chatID, path string) (string, string, error) {
	if path == "" {
		return "", deps.Workspace.ActiveRootFor(chatID), nil
	}
	resolved, err := deps.Workspace.ResolvePathFor(chatID, path)
	if err != nil {
		return "", "", err
	}
	return resolved.AbsPath, lsp.ResolveProjectRoot(resolved.AbsPath, resolved.Root), nil
}

func guardLSPApply(ctx context.Context, deps *Deps, allowWrite bool, args lspArgs, rootPath string) (ToolOutcome, bool) {
	if !args.Apply || (args.Action != "rename" && args.Action != "code_actions") {
		return ToolOutcome{}, false
	}
	if !allowWrite {
		return ToolOutcome{IsError: true, Text: "write operations are disabled (allowWrite is false)"}, true
	}
	if rootPath != "" {
		// rootPath can be a module in the project, and the project has the snapshot.
		resolved, err := deps.Workspace.ResolvePathFor(chatctx.FromContext(ctx), rootPath)
		if err == nil {
			err = recordWriteCheckpoint(ctx, deps, resolved)
		}
		if err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}, true
		}
	}
	return ToolOutcome{}, false
}

func recordLSPWrites(ctx context.Context, deps *Deps, meta LSPLiveMeta, out *ToolOutcome) {
	chatID := chatctx.FromContext(ctx)
	g := guardFor(deps, ctx)
	for _, rel := range meta.Applied {
		path := rel
		if !filepath.IsAbs(path) {
			path = filepath.Join(meta.RootPath, rel)
		}
		resolved, content, err := readFileConfinedFor(deps.Workspace, chatID, path, 0)
		if resolved.AbsPath != "" {
			path, rel = resolved.AbsPath, resolved.RelPath
		}
		invalidateReadCache(deps, ctx, path)
		if g != nil {
			g.RecordFileWrite(rel)
		}
		if err != nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("read applied LSP edit %s: %v", rel, err))
			continue
		}
		out.recordLSPFile(deps.Edits, chatID, ModifiedFile{AbsPath: path, RelPath: rel, Content: string(content)})
	}
}

func (out *ToolOutcome) recordLSPFile(edits *hashline.EditStore, chatID string, file ModifiedFile) {
	var before hashline.Snapshot
	var newTag string
	if edits == nil {
		newTag = hashline.FileHash(file.Content)
	} else {
		before, _ = edits.Latest(file.AbsPath)
		var seen []int
		if out.IsError {
			seen = []int{}
		}
		newTag = edits.RecordSnapshotFor(chatID, file.AbsPath, file.Content, seen)
	}
	out.ModifiedFiles = append(out.ModifiedFiles, file)
	out.Diffs = append(out.Diffs, hashline.BuildFileDiff(hashline.FileChange{
		CanonicalPath: file.AbsPath,
		DisplayPath:   filepath.ToSlash(file.RelPath),
		OldTag:        before.Tag,
		NewTag:        newTag,
		BeforeLines:   before.Lines,
		AfterLines:    hashline.SplitLines(file.Content),
		Created:       !out.IsError && before.Tag == "" && len(before.Lines) == 0,
	}, hashline.DefaultDiffMaxLines))
}
