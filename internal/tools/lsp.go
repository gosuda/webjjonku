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

// RegisterLSPTool registers Category C tool (14): lsp.
func RegisterLSPTool(deps *Deps) []ToolDef {
	return []ToolDef{
		{
			Name:             "lsp",
			Title:            "LSP Operations",
			Description:      "Semantic code intelligence via LSP pool (diagnostics, definition, type_definition, implementation, references, hover, symbols, rename, code_actions). Resolves 1-based line + symbol#N to UTF-16 column.",
			ReadOnly:         false,
			Idempotent:       false,
			RequiresWrite:    false,
			MutatesWorkspace: false,
			InputSchema: map[string]any{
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
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				args, err := DecodeArgs[struct {
					Action  string `json:"action"`
					Path    string `json:"path"`
					Line    int    `json:"line"`
					Symbol  string `json:"symbol"`
					NewName string `json:"new_name"`
					Query   string `json:"query"`
					Apply   bool   `json:"apply"`
				}](rawArgs)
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
				var absPath string
				var rootPath string
				if args.Path != "" {
					resolved, err := deps.Workspace.ResolvePathFor(chatID, args.Path)
					if err != nil {
						return ToolOutcome{IsError: true, Text: err.Error()}
					}
					absPath = resolved.AbsPath
					rootPath = lsp.ResolveProjectRoot(resolved.AbsPath, resolved.Root)
				} else {
					rootPath = deps.Workspace.ActiveRootFor(chatID)
				}

				cfg := getConfig(deps)
				if args.Apply && (args.Action == "rename" || args.Action == "code_actions") {
					if !cfg.AllowWrite {
						return ToolOutcome{IsError: true, Text: "write operations are disabled (allowWrite is false)"}
					}
					if deps.Checkpoints != nil && rootPath != "" {
						_ = deps.Checkpoints.RecordPreMutation(ctx, rootPath)
					}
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
				if err != nil {
					return ToolOutcome{IsError: true, Text: fmt.Sprintf("LSP execution failed: %v", err)}
				}

				var modFiles []ModifiedFile
				var diffs []hashline.FileDiff
				if len(resp.Applied) > 0 {
					fileIO := newConfinedFileIOFor(deps.Workspace, chatID, cfg.AllowShell)
					g := guardFor(deps, ctx)
					for _, rel := range resp.Applied {
						candidate := rel
						if !filepath.IsAbs(candidate) && rootPath != "" {
							candidate = filepath.Join(rootPath, rel)
						}
						resolved, rErr := deps.Workspace.ResolvePathFor(chatID, candidate)
						if rErr != nil {
							if g != nil {
								g.RecordFileWrite(rel)
							}
							continue
						}
						invalidateReadCache(deps, ctx, resolved.AbsPath)
						if g != nil {
							g.RecordFileWrite(resolved.RelPath)
						}
						var beforeLines []string
						var beforeTag string
						if deps.Edits != nil {
							if snap, ok := deps.Edits.Latest(resolved.AbsPath); ok {
								beforeLines = snap.Lines
								beforeTag = snap.Tag
							}
						}
						if data, readErr := fileIO.ReadFile(resolved.AbsPath); readErr == nil {
							content := string(data)
							newTag := hashline.FileHash(content)
							if deps.Edits != nil {
								newTag = deps.Edits.RecordSnapshotFor(chatID, resolved.AbsPath, content, nil)
							}
							modFiles = append(modFiles, ModifiedFile{
								AbsPath: resolved.AbsPath,
								RelPath: resolved.RelPath,
								Content: content,
							})
							diffs = append(diffs, hashline.BuildFileDiff(
								resolved.AbsPath,
								filepath.ToSlash(resolved.RelPath),
								beforeTag,
								newTag,
								beforeLines,
								hashline.SplitLines(content),
								beforeTag == "" && len(beforeLines) == 0,
								false,
								"",
								hashline.DefaultDiffMaxLines,
							))
						}
					}
				}

				return ToolOutcome{
					Text:          resp.Text,
					LiveMeta:      LSPLiveMeta{RootPath: rootPath, AbsPath: absPath, Applied: resp.Applied},
					ModifiedFiles: modFiles,
					Diffs:         diffs,
				}
			},
		},
	}
}
