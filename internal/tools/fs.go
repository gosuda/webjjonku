package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/lsp"
	"gosuda.org/webjjonku/internal/search"
	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/workspace"
)

// confinedFileIO implements hashline.FileIO strictly through workspace.Manager and pooled *os.Root handles.
type confinedFileIO struct {
	manager     *workspace.Manager
	chatID      string
	allowShell  bool
	checkpoints *gitops.CheckpointManager
	ctx         context.Context
	recordedCP  map[string]bool
}

func newConfinedFileIO(m *workspace.Manager, allowShell bool) *confinedFileIO {
	return newConfinedFileIOFor(m, chatctx.DefaultID, allowShell)
}

func newConfinedFileIOFor(m *workspace.Manager, chatID string, allowShell bool) *confinedFileIO {
	return &confinedFileIO{manager: m, chatID: chatID, allowShell: allowShell}
}

func newConfinedFileIOWithCheckpoints(ctx context.Context, m *workspace.Manager, chatID string, allowShell bool, cp *gitops.CheckpointManager) *confinedFileIO {
	return &confinedFileIO{
		manager:     m,
		chatID:      chatID,
		allowShell:  allowShell,
		checkpoints: cp,
		ctx:         ctx,
		recordedCP:  make(map[string]bool),
	}
}

func (f *confinedFileIO) recordPreMutation(resolved workspace.ResolvedPath) {
	if f == nil || f.checkpoints == nil {
		return
	}
	cpRoot := resolved.Root
	if subRepo, ok := findEnclosingGitRepo(resolved.AbsPath, resolved.Root); ok {
		cpRoot = subRepo
	}
	if cpRoot == "" {
		return
	}
	if f.recordedCP != nil {
		if f.recordedCP[cpRoot] {
			return
		}
		f.recordedCP[cpRoot] = true
	}
	ctx := f.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	gitCtx := gitops.ContextWithEnv(ctx, f.manager.EnvForPath(cpRoot))
	_ = f.checkpoints.RecordPreMutation(gitCtx, cpRoot)
}

func (f *confinedFileIO) ResolveCanonical(path string) (string, error) {
	if f == nil || f.manager == nil {
		return "", errors.New("workspace manager not initialized")
	}
	resolved, err := f.manager.ResolvePathFor(f.chatID, path)
	if err != nil {
		return "", err
	}
	return resolved.AbsPath, nil
}

func (f *confinedFileIO) ReadFile(canonical string) ([]byte, error) {
	if f == nil || f.manager == nil {
		return nil, errors.New("workspace manager not initialized")
	}
	_, data, err := readFileConfinedFor(f.manager, f.chatID, canonical, 0)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (f *confinedFileIO) WriteFileAtomic(canonical string, data []byte) error {
	if f == nil || f.manager == nil {
		return errors.New("workspace manager not initialized")
	}
	resolved, err := f.manager.ResolvePathFor(f.chatID, canonical)
	if err != nil {
		return err
	}
	if err := f.manager.CheckWriteAllowed(resolved.RelPath, f.allowShell); err != nil {
		return err
	}
	f.recordPreMutation(resolved)
	root, err := f.manager.OpenRoot(resolved.Root)
	if err != nil {
		return err
	}
	return writeFileAtomicInRoot(root, resolved.RelPath, data, 0o644, true)
}

func (f *confinedFileIO) RemoveFile(canonical string) error {
	if f == nil || f.manager == nil {
		return errors.New("workspace manager not initialized")
	}
	resolved, err := f.manager.ResolvePathFor(f.chatID, canonical)
	if err != nil {
		return err
	}
	if resolved.RelPath == "" || resolved.RelPath == "." {
		return errors.New("cannot remove workspace root directory")
	}
	if err := f.manager.CheckWriteAllowed(resolved.RelPath, f.allowShell); err != nil {
		return err
	}
	f.recordPreMutation(resolved)
	root, err := f.manager.OpenRoot(resolved.Root)
	if err != nil {
		return err
	}
	linfo, err := root.Lstat(resolved.RelPath)
	if err != nil {
		return err
	}
	if linfo.IsDir() {
		return fmt.Errorf("cannot remove directory %q via file remove", resolved.RelPath)
	}
	if !linfo.Mode().IsRegular() && linfo.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("cannot remove special file %q", resolved.RelPath)
	}
	return root.Remove(resolved.RelPath)
}

func (f *confinedFileIO) RenameFile(oldCanonical, newCanonical string) error {
	if f == nil || f.manager == nil {
		return errors.New("workspace manager not initialized")
	}
	oldRes, err := f.manager.ResolvePathFor(f.chatID, oldCanonical)
	if err != nil {
		return err
	}
	newRes, err := f.manager.ResolvePathFor(f.chatID, newCanonical)
	if err != nil {
		return err
	}
	if oldRes.RelPath == "" || oldRes.RelPath == "." || newRes.RelPath == "" || newRes.RelPath == "." {
		return errors.New("cannot rename workspace root directory")
	}
	if err := f.manager.CheckWriteAllowed(oldRes.RelPath, f.allowShell); err != nil {
		return err
	}
	if err := f.manager.CheckWriteAllowed(newRes.RelPath, f.allowShell); err != nil {
		return err
	}
	if oldRes.Root != newRes.Root {
		return errors.New("cannot rename file across different workspace roots")
	}
	root, err := f.manager.OpenRoot(oldRes.Root)
	if err != nil {
		return err
	}

	srcInfo, err := root.Lstat(oldRes.RelPath)
	if err != nil {
		return err
	}
	if srcInfo.IsDir() || !srcInfo.Mode().IsRegular() {
		return fmt.Errorf("source %q is not a regular file", oldRes.RelPath)
	}

	if dstInfo, dstErr := root.Lstat(newRes.RelPath); dstErr == nil {
		if dstInfo.IsDir() {
			return fmt.Errorf("destination %q is a directory", newRes.RelPath)
		}
		if !dstInfo.Mode().IsRegular() {
			return fmt.Errorf("destination %q is not a regular file", newRes.RelPath)
		}
	} else if !errors.Is(dstErr, os.ErrNotExist) {
		return dstErr
	}

	dir := filepath.Dir(newRes.RelPath)
	if dir != "." && dir != "" {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return root.Rename(oldRes.RelPath, newRes.RelPath)
}

// RegisterFSTools registers Category B tools (6-13):
// read_file, batch_read, write_file, edit, list_directory, tree, glob, grep.
func RegisterFSTools(deps *Deps) []ToolDef {
	return []ToolDef{
		{
			Name:        "read_file",
			Title:       "Read File",
			Description: "Reads file or artifact://N with inline selectors (:50, :50-120, :50+40, :-80, :A-B,C-D, :raw), [PATH#4HEX] tags, folding, and dedup cache.",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":  map[string]any{"type": "string", "minLength": 1},
					"force": map[string]any{"type": "boolean"},
				},
				"required":             []string{"path"},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				args, err := DecodeArgs[struct {
					Path  string `json:"path"`
					Force bool   `json:"force"`
				}](rawArgs)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if strings.TrimSpace(args.Path) == "" {
					return ToolOutcome{IsError: true, Text: "path is required"}
				}
				if deps == nil || deps.Search == nil {
					return ToolOutcome{IsError: true, Text: "search engine not initialized"}
				}
				engine := deps.Search()
				if engine == nil {
					return ToolOutcome{IsError: true, Text: "search engine not initialized"}
				}

				res, err := engine.ReadFile(ctx, search.ReadRequest{
					Path:  args.Path,
					Force: args.Force,
				})
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				return ToolOutcome{Text: res.Output, LiveMeta: res}
			},
		},
		{
			Name:        "batch_read",
			Title:       "Batch Read",
			Description: "Executes up to 16 read, grep, or glob sub-requests in parallel with deduplication and combined output.",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"requests": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"kind":         map[string]any{"type": "string", "enum": []string{"read", "grep", "glob"}},
								"path":         map[string]any{"type": "string"},
								"pattern":      map[string]any{"type": "string"},
								"include_glob": map[string]any{"type": "string"},
								"limit":        map[string]any{"type": "integer"},
								"force":        map[string]any{"type": "boolean"},
							},
							"required":             []string{"kind"},
							"additionalProperties": false,
						},
						"minItems": 1,
						"maxItems": 16,
					},
				},
				"required":             []string{"requests"},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				args, err := DecodeArgs[struct {
					Requests []struct {
						Kind        string `json:"kind"`
						Path        string `json:"path"`
						Pattern     string `json:"pattern"`
						IncludeGlob string `json:"include_glob"`
						Limit       int    `json:"limit"`
						Force       bool   `json:"force"`
					} `json:"requests"`
				}](rawArgs)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if deps == nil || deps.Search == nil {
					return ToolOutcome{IsError: true, Text: "search engine not initialized"}
				}
				engine := deps.Search()
				if engine == nil {
					return ToolOutcome{IsError: true, Text: "search engine not initialized"}
				}

				batchReq := search.BatchReadRequest{
					Requests: make([]search.BatchItem, 0, len(args.Requests)),
				}
				for _, r := range args.Requests {
					item := search.BatchItem{Kind: r.Kind}
					switch r.Kind {
					case "read":
						item.Read = &search.ReadRequest{
							Path:  r.Path,
							Force: r.Force,
						}
					case "grep":
						item.Grep = &search.GrepRequest{
							Pattern:     r.Pattern,
							Path:        r.Path,
							IncludeGlob: r.IncludeGlob,
							MaxResults:  r.Limit,
						}
					case "glob":
						item.Glob = &search.GlobRequest{
							Pattern:    r.Pattern,
							Path:       r.Path,
							MaxResults: r.Limit,
						}
					}
					batchReq.Requests = append(batchReq.Requests, item)
				}

				res, err := engine.BatchRead(ctx, batchReq)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				return ToolOutcome{Text: res.Output, LiveMeta: res}
			},
		},
		{
			Name:             "write_file",
			Title:            "Write File",
			Description:      "Creates a new file or overwrites an existing file atomically via *os.Root. Optional expected_tag guards against stale overwrites.",
			ReadOnly:         false,
			Idempotent:       false,
			RequiresWrite:    true,
			MutatesWorkspace: true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":         map[string]any{"type": "string", "minLength": 1},
					"content":      map[string]any{"type": "string"},
					"expected_tag": map[string]any{"type": "string"},
				},
				"required":             []string{"path", "content"},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				args, err := DecodeArgs[struct {
					Path        string `json:"path"`
					Content     string `json:"content"`
					ExpectedTag string `json:"expected_tag"`
				}](rawArgs)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if strings.TrimSpace(args.Path) == "" {
					return ToolOutcome{IsError: true, Text: "path is required"}
				}
				if deps == nil || deps.Workspace == nil {
					return ToolOutcome{IsError: true, InternalFailure: true, Text: "workspace manager not initialized"}
				}

				cfg := getConfig(deps)
				if !cfg.AllowWrite {
					return ToolOutcome{IsError: true, Text: "write operations are disabled (allowWrite is false)"}
				}

				if strings.IndexByte(args.Content, 0) >= 0 {
					return ToolOutcome{IsError: true, Text: "content must not contain NUL bytes"}
				}

				writeContent := args.Content
				if deps.Vault != nil {
					unmasked, uErr := deps.Vault.UnmaskStrict(writeContent)
					if uErr != nil {
						return ToolOutcome{IsError: true, Text: uErr.Error()}
					}
					if strings.IndexByte(unmasked, 0) >= 0 {
						return ToolOutcome{IsError: true, Text: "unmasked content contains NUL byte"}
					}
					writeContent = unmasked
				}

				chatID := chatctx.FromContext(ctx)
				resolved, err := deps.Workspace.ResolvePathFor(chatID, args.Path)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if err := deps.Workspace.CheckWriteAllowed(resolved.RelPath, cfg.AllowShell); err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}

				fileIO := newConfinedFileIOFor(deps.Workspace, chatID, cfg.AllowShell)

				var beforeLines []string
				var beforeTag string
				existed := false
				if existing, readErr := fileIO.ReadFile(resolved.AbsPath); readErr == nil {
					existed = true
					if len(existing) <= hashline.MaxSnapshotFileBytes {
						beforeStr := string(existing)
						beforeTag = hashline.FileHash(beforeStr)
						beforeLines = hashline.SplitLines(beforeStr)
					} else {
						beforeTag = hashline.FileHash(string(existing))
					}
					if wantRaw := strings.TrimSpace(args.ExpectedTag); wantRaw != "" {
						wantTag := strings.TrimPrefix(wantRaw, "#")
						if !strings.EqualFold(wantTag, beforeTag) {
							return ToolOutcome{
								IsError: true,
								Text:    fmt.Sprintf("tag mismatch for %s: expected #%s, actual #%s; re-read before overwriting", filepath.ToSlash(resolved.RelPath), wantTag, beforeTag),
							}
						}
					}
				} else if wantRaw := strings.TrimSpace(args.ExpectedTag); wantRaw != "" {
					if errors.Is(readErr, os.ErrNotExist) {
						return ToolOutcome{
							IsError: true,
							Text:    fmt.Sprintf("expected_tag %q provided, but file %q does not exist", wantRaw, filepath.ToSlash(resolved.RelPath)),
						}
					}
					return ToolOutcome{IsError: true, Text: readErr.Error()}
				}

				if deps.Checkpoints != nil {
					cpRoot := resolved.Root
					if subRepo, ok := findEnclosingGitRepo(resolved.AbsPath, resolved.Root); ok {
						cpRoot = subRepo
					}
					_ = deps.Checkpoints.RecordPreMutation(ctx, cpRoot)
				}

				if err := fileIO.WriteFileAtomic(resolved.AbsPath, []byte(writeContent)); err != nil {
					return ToolOutcome{IsError: true, InternalFailure: isInternalFSError(ctx, err), Text: err.Error()}
				}

				newTag := hashline.FileHash(writeContent)
				if deps.Edits != nil {
					newTag = deps.Edits.RecordSnapshotFor(chatID, resolved.AbsPath, writeContent, nil)
				}
				invalidateReadCache(deps, ctx, resolved.AbsPath)
				if g := guardFor(deps, ctx); g != nil {
					g.RecordFileWrite(resolved.RelPath)
				}

				modifiedFiles := []ModifiedFile{{
					AbsPath: resolved.AbsPath,
					RelPath: resolved.RelPath,
					Content: writeContent,
				}}

				diffs := []hashline.FileDiff{
					hashline.BuildFileDiff(
						resolved.AbsPath,
						filepath.ToSlash(resolved.RelPath),
						beforeTag,
						newTag,
						beforeLines,
						hashline.SplitLines(writeContent),
						!existed,
						false,
						"",
						hashline.DefaultDiffMaxLines,
					),
				}

				outText := fmt.Sprintf("Wrote [%s#%s] (%d bytes, %d lines)",
					filepath.ToSlash(resolved.RelPath), newTag, len(writeContent), countTextLines(writeContent))

				if !deps.DeferLSPToMiddleware && deps.LSP != nil {
					outText = appendInlineLSPDiagnostics(ctx, deps.LSP, resolved.Root, modifiedFiles, outText)
				}

				return ToolOutcome{
					Text:          outText,
					ModifiedFiles: modifiedFiles,
					Diffs:         diffs,
				}
			},
		},
		{
			Name:  "edit",
			Title: "Edit File (Hashline v2)",
			Description: "Edits existing files and creates new files in one transaction via Hashline v2 patches. Start each section with `[PATH#4HEX]` (from latest read_file, grep, or edit) or `[PATH#NEW]` (new file creation using `PUT >$:` or `PUT >$ @name`; optional `*** Begin Patch`/`*** End Patch`). " +
				"Inline-body directives end with `:` and EVERY payload line MUST start with `+` (blank line is bare `+`; literal `-` line is `+- ...`; never send unified-diff `-` or context lines): " +
				"use `PUT <N:`, `PUT >N:`, `PUT >N*:`, `PUT >$:` for pure insertions (imports, struct fields, new branches/functions) so adjacent lines are never overwritten; " +
				"use `PUT N*:` to replace a complete syntactic block starting at line N (func, type, import (...), if/for/switch, struct, Go doc-comment + declaration, Python/YAML indent block, Markdown section); " +
				"use `PUT N:` / `PUT N.=M:` (inclusive of M; empty body deletes) only for narrow interior replacements. " +
				"Bodyless directives (no `:`): `CUT N.=M [@name]` / `CUT N* [@name]`, `PUT <N|>`/`PUT >N*`/`PUT >$` `[@name]`, `PUT N.=M @name` / `PUT N* @name`, `REM` (delete), `MV DEST` (rename). " +
				"Inspect returned `#NEWTAG`, `- replaced`/`- dropped` summaries, `[BOUNDARY WARNING]`, and `<lsp_diagnostics>` instead of re-reading. Example:\n[main.go#4A12]\nPUT >4:\n+\t\"strings\"\nPUT 10*:\n+func Hello(name string) {\n+\tfmt.Println(strings.TrimSpace(name))\n+}",
			ReadOnly:         false,
			Idempotent:       false,
			RequiresWrite:    true,
			MutatesWorkspace: true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"input": map[string]any{
						"type":        "string",
						"minLength":   1,
						"description": "Hashline v2 patch text containing one or more `[PATH#4HEX]` or `[PATH#NEW]` sections and directives (`PUT`, `CUT`, `REM`, `MV`). Prefix every replacement or inserted line with `+`.",
					},
				},
				"required":             []string{"input"},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				args, err := DecodeArgs[struct {
					Input string `json:"input"`
				}](rawArgs)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if strings.TrimSpace(args.Input) == "" {
					return ToolOutcome{IsError: true, Text: "input patch is required"}
				}
				if deps == nil || deps.Workspace == nil {
					return ToolOutcome{IsError: true, InternalFailure: true, Text: "workspace manager not initialized"}
				}
				if deps.Edits == nil {
					return ToolOutcome{IsError: true, InternalFailure: true, Text: "edit store not initialized"}
				}

				cfg := getConfig(deps)
				if !cfg.AllowWrite {
					return ToolOutcome{IsError: true, Text: "write operations are disabled (allowWrite is false)"}
				}

				chatID := chatctx.FromContext(ctx)
				activeRoot := deps.Workspace.ActiveRootFor(chatID)
				if deps.Checkpoints != nil && activeRoot != "" {
					_ = deps.Checkpoints.RecordPreMutation(ctx, activeRoot)
				}

				fileIO := newConfinedFileIOWithCheckpoints(ctx, deps.Workspace, chatID, cfg.AllowShell, deps.Checkpoints)
				applyOpts := hashline.ApplyOptions{
					ChatID: chatID,
				}
				if deps.Vault != nil {
					applyOpts.Unmask = deps.Vault.UnmaskStrict
				}
				res, err := deps.Edits.ApplyWithOptions(ctx, args.Input, fileIO, applyOpts)
				if err != nil {
					return ToolOutcome{IsError: true, InternalFailure: isInternalEditError(ctx, err), Text: err.Error()}
				}

				seenMod := make(map[string]bool)
				var modFiles []ModifiedFile
				g := guardFor(deps, ctx)

				recordModPath := func(p string) {
					resolved, rErr := deps.Workspace.ResolvePathFor(chatID, p)
					if rErr != nil {
						return
					}
					invalidateReadCache(deps, ctx, resolved.AbsPath)
					if g != nil {
						g.RecordFileWrite(resolved.RelPath)
					}
					if seenMod[resolved.AbsPath] {
						return
					}
					seenMod[resolved.AbsPath] = true
					content, readErr := fileIO.ReadFile(resolved.AbsPath)
					if readErr == nil {
						modFiles = append(modFiles, ModifiedFile{
							AbsPath: resolved.AbsPath,
							RelPath: resolved.RelPath,
							Content: string(content),
						})
					}
				}

				for _, p := range res.Modified {
					recordModPath(p)
				}

				for _, p := range res.Removed {
					if resolved, rErr := deps.Workspace.ResolvePathFor(chatID, p); rErr == nil {
						invalidateReadCache(deps, ctx, resolved.AbsPath)
						if g != nil {
							g.RecordFileWrite(resolved.RelPath)
						}
					} else {
						invalidateReadCache(deps, ctx, p)
					}
				}

				if len(res.Moved) > 0 {
					oldKeys := make([]string, 0, len(res.Moved))
					for k := range res.Moved {
						oldKeys = append(oldKeys, k)
					}
					sort.Strings(oldKeys)
					for _, oldP := range oldKeys {
						newP := res.Moved[oldP]
						if resolvedOld, rErr := deps.Workspace.ResolvePathFor(chatID, oldP); rErr == nil {
							invalidateReadCache(deps, ctx, resolvedOld.AbsPath)
							if g != nil {
								g.RecordFileWrite(resolvedOld.RelPath)
							}
						} else {
							invalidateReadCache(deps, ctx, oldP)
						}
						recordModPath(newP)
					}
				}

				diffs := make([]hashline.FileDiff, 0, len(res.Changes))
				for _, ch := range res.Changes {
					diffs = append(diffs, hashline.BuildFileDiff(
						ch.CanonicalPath,
						ch.DisplayPath,
						ch.OldTag,
						ch.NewTag,
						ch.BeforeLines,
						ch.AfterLines,
						ch.Created,
						ch.Removed,
						ch.MoveCanonical,
						hashline.DefaultDiffMaxLines,
					))
				}

				outText := res.Output
				if !deps.DeferLSPToMiddleware && deps.LSP != nil && len(modFiles) > 0 && activeRoot != "" {
					outText = appendInlineLSPDiagnostics(ctx, deps.LSP, activeRoot, modFiles, outText)
				}

				return ToolOutcome{
					Text:          outText,
					ModifiedFiles: modFiles,
					Diffs:         diffs,
					Warnings:      res.Warnings,
				}
			},
		},
		{
			Name:        "list_directory",
			Title:       "List Directory",
			Description: "Lists directory entries in tab-separated format respecting .gitignore.",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":           map[string]any{"type": "string"},
					"include_hidden": map[string]any{"type": "boolean"},
					"limit":          map[string]any{"type": "integer", "minimum": 1, "maximum": 500},
				},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				args, err := DecodeArgs[struct {
					Path          string `json:"path"`
					IncludeHidden bool   `json:"include_hidden"`
					Limit         int    `json:"limit"`
				}](rawArgs)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if deps == nil || deps.Search == nil {
					return ToolOutcome{IsError: true, Text: "search engine not initialized"}
				}
				engine := deps.Search()
				if engine == nil {
					return ToolOutcome{IsError: true, Text: "search engine not initialized"}
				}

				res, err := engine.ListDirectory(ctx, search.ListDirRequest{
					Path:       args.Path,
					Limit:      args.Limit,
					ShowHidden: args.IncludeHidden,
				})
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				return ToolOutcome{Text: res.Output, LiveMeta: res}
			},
		},
		{
			Name:        "tree",
			Title:       "Tree",
			Description: "Renders an ASCII directory tree respecting .gitignore and a global node budget.",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":      map[string]any{"type": "string"},
					"depth":     map[string]any{"type": "integer", "minimum": 1, "maximum": 8},
					"max_nodes": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000},
				},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				args, err := DecodeArgs[struct {
					Path     string `json:"path"`
					Depth    int    `json:"depth"`
					MaxNodes int    `json:"max_nodes"`
				}](rawArgs)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if deps == nil || deps.Search == nil {
					return ToolOutcome{IsError: true, Text: "search engine not initialized"}
				}
				engine := deps.Search()
				if engine == nil {
					return ToolOutcome{IsError: true, Text: "search engine not initialized"}
				}

				res, err := engine.Tree(ctx, search.TreeRequest{
					Path:     args.Path,
					Depth:    args.Depth,
					MaxNodes: args.MaxNodes,
				})
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				return ToolOutcome{Text: res.Output, LiveMeta: res}
			},
		},
		{
			Name:        "glob",
			Title:       "Glob",
			Description: "Finds files matching a glob pattern sorted by mtime descending with prefix-folded output.",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern": map[string]any{"type": "string", "minLength": 1},
					"path":    map[string]any{"type": "string"},
					"limit":   map[string]any{"type": "integer", "minimum": 1, "maximum": 500},
				},
				"required":             []string{"pattern"},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				args, err := DecodeArgs[struct {
					Pattern string `json:"pattern"`
					Path    string `json:"path"`
					Limit   int    `json:"limit"`
				}](rawArgs)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if strings.TrimSpace(args.Pattern) == "" {
					return ToolOutcome{IsError: true, Text: "pattern is required"}
				}
				if deps == nil || deps.Search == nil {
					return ToolOutcome{IsError: true, Text: "search engine not initialized"}
				}
				engine := deps.Search()
				if engine == nil {
					return ToolOutcome{IsError: true, Text: "search engine not initialized"}
				}

				limit := args.Limit
				if limit <= 0 {
					limit = 300
				}
				res, err := engine.Glob(ctx, search.GlobRequest{
					Pattern:    args.Pattern,
					Path:       args.Path,
					MaxResults: min(limit, 500),
				})
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				return ToolOutcome{Text: res.Output, LiveMeta: res}
			},
		},
		{
			Name:        "grep",
			Title:       "Grep",
			Description: "Searches text across workspace files or artifact://N with ripgrep/RE2, prefix-folded output, and EditStore seeding.",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"pattern":      map[string]any{"type": "string", "minLength": 1, "maxLength": 512},
					"path":         map[string]any{"type": "string"},
					"include_glob": map[string]any{"type": "string"},
					"context":      map[string]any{"type": "integer", "minimum": 0, "maximum": 10},
					"ignore_case":  map[string]any{"type": "boolean"},
					"files_only":   map[string]any{"type": "boolean"},
					"skip":         map[string]any{"type": "integer", "minimum": 0},
					"max_results":  map[string]any{"type": "integer", "minimum": 1, "maximum": 500},
				},
				"required":             []string{"pattern"},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				args, err := DecodeArgs[struct {
					Pattern     string `json:"pattern"`
					Path        string `json:"path"`
					IncludeGlob string `json:"include_glob"`
					Context     int    `json:"context"`
					IgnoreCase  bool   `json:"ignore_case"`
					FilesOnly   bool   `json:"files_only"`
					Skip        int    `json:"skip"`
					MaxResults  int    `json:"max_results"`
				}](rawArgs)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if strings.TrimSpace(args.Pattern) == "" {
					return ToolOutcome{IsError: true, Text: "pattern is required"}
				}
				if deps == nil || deps.Search == nil {
					return ToolOutcome{IsError: true, Text: "search engine not initialized"}
				}
				engine := deps.Search()
				if engine == nil {
					return ToolOutcome{IsError: true, Text: "search engine not initialized"}
				}

				res, err := engine.Grep(ctx, search.GrepRequest{
					Pattern:     args.Pattern,
					Path:        args.Path,
					IncludeGlob: args.IncludeGlob,
					Context:     args.Context,
					IgnoreCase:  args.IgnoreCase,
					FilesOnly:   args.FilesOnly,
					Skip:        args.Skip,
					MaxResults:  args.MaxResults,
				})
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				return ToolOutcome{Text: res.Output, LiveMeta: res}
			},
		},
	}
}

func isInternalFSError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, workspace.ErrEmptyPath) ||
		errors.Is(err, workspace.ErrInvalidPath) ||
		errors.Is(err, workspace.ErrOutsideWorkspace) ||
		errors.Is(err, workspace.ErrSensitivePath) ||
		errors.Is(err, workspace.ErrSymlinkLoop) ||
		errors.Is(err, workspace.ErrNoActiveRoot) ||
		errors.Is(err, workspace.ErrRootNotFound) ||
		errors.Is(err, workspace.ErrWriteDenied) {
		return false
	}
	msg := err.Error()
	if strings.Contains(msg, "cannot overwrite directory") ||
		strings.Contains(msg, "refusing to overwrite symlink") ||
		strings.Contains(msg, "cannot overwrite special file") ||
		strings.Contains(msg, "target path cannot be directory root") {
		return false
	}
	return true
}

func isInternalEditError(ctx context.Context, err error) bool {
	if !isInternalFSError(ctx, err) {
		return false
	}
	var parseErr *hashline.ParseError
	if errors.As(err, &parseErr) {
		return false
	}
	if errors.Is(err, hashline.ErrUnseenLines) ||
		errors.Is(err, hashline.ErrTagMismatch) ||
		errors.Is(err, hashline.ErrNoopStop) ||
		errors.Is(err, hashline.ErrBinaryFile) ||
		errors.Is(err, hashline.ErrFileExists) ||
		errors.Is(err, secretshield.ErrUnknownPlaceholder) {
		return false
	}
	// Only treat commit-stage filesystem write/remove/move errors as internal failures.
	msg := err.Error()
	return strings.HasPrefix(msg, "writing ") ||
		strings.HasPrefix(msg, "removing ") ||
		strings.HasPrefix(msg, "moving ")
}

func appendInlineLSPDiagnostics(ctx context.Context, pool *lsp.Pool, root string, files []ModifiedFile, baseText string) string {
	var diagBuilder strings.Builder
	for _, mf := range files {
		lspRoot := lsp.ResolveProjectRoot(mf.AbsPath, root)
		diags, err := pool.PostEditDiagnostics(ctx, lspRoot, mf.AbsPath, mf.Content)
		if err != nil || len(diags) == 0 {
			continue
		}
		for _, d := range diags {
			rel := mf.RelPath
			if rel == "" {
				rel = d.RelPath
			}
			diagBuilder.WriteString("\n" + lsp.FormatDiagnostic(d, rel))
		}
	}
	if diagBuilder.Len() == 0 {
		return baseText
	}
	return baseText + "\n\n<lsp_diagnostics>" + diagBuilder.String() + "\n</lsp_diagnostics>"
}
