package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/lsp"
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

func (f *confinedFileIO) recordPreMutation(resolved workspace.ResolvedPath) error {
	if f == nil || f.checkpoints == nil {
		return nil
	}
	cpRoot := resolved.Root
	if subRepo, ok := findEnclosingGitRepo(resolved.AbsPath, resolved.Root); ok {
		cpRoot = subRepo
	}
	if cpRoot == "" || f.recordedCP[cpRoot] {
		return nil
	}
	ctx := f.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	gitCtx := gitops.ContextWithEnv(ctx, f.manager.EnvForPath(cpRoot))
	if err := f.checkpoints.RecordPreMutation(gitCtx, cpRoot); err != nil {
		return err
	}
	if f.recordedCP != nil {
		f.recordedCP[cpRoot] = true
	}
	return nil
}

// prepare gets the snapshots for all files of an edit. A call that waited for one starts
// again, so it must not have written anything before.
func (f *confinedFileIO) prepare(paths []string) error {
	files := make([]workspace.ResolvedPath, len(paths))
	for i, path := range paths {
		var err error
		if files[i], err = f.manager.ResolvePathFor(f.chatID, path); err != nil {
			return err
		}
		if err := f.manager.CheckWriteAllowed(files[i].RelPath, f.allowShell); err != nil {
			return err
		}
	}
	for _, file := range files {
		if err := f.recordPreMutation(file); err != nil {
			return err
		}
	}
	return nil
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

func (f *confinedFileIO) ReadFile(canonical string) ([]byte, os.FileMode, error) {
	if f == nil {
		return nil, 0, errors.New("workspace manager not initialized")
	}
	_, data, perm, err := readFileConfinedWithMode(f.manager, f.chatID, canonical, 0)
	return data, perm, err
}

func (f *confinedFileIO) WriteFileAtomic(canonical string, data []byte, perm *os.FileMode) (os.FileMode, error) {
	if f == nil || f.manager == nil {
		return 0, errors.New("workspace manager not initialized")
	}
	resolved, err := f.manager.ResolvePathFor(f.chatID, canonical)
	if err != nil {
		return 0, err
	}
	if err := f.manager.CheckWriteAllowed(resolved.RelPath, f.allowShell); err != nil {
		return 0, err
	}
	if err := f.recordPreMutation(resolved); err != nil {
		return 0, err
	}
	root, err := f.manager.OpenRoot(resolved.Root)
	if err != nil {
		return 0, err
	}
	return writeFileAtomicInRoot(root, resolved.RelPath, data, perm)
}

func (f *confinedFileIO) RemoveFile(canonical string) (os.FileMode, error) {
	if f == nil || f.manager == nil {
		return 0, errors.New("workspace manager not initialized")
	}
	resolved, err := f.manager.ResolvePathFor(f.chatID, canonical)
	if err != nil {
		return 0, err
	}
	if resolved.RelPath == "" || resolved.RelPath == "." {
		return 0, errors.New("cannot remove workspace root directory")
	}
	if err := f.manager.CheckWriteAllowed(resolved.RelPath, f.allowShell); err != nil {
		return 0, err
	}
	if err := f.recordPreMutation(resolved); err != nil {
		return 0, err
	}
	root, err := f.manager.OpenRoot(resolved.Root)
	if err != nil {
		return 0, err
	}
	linfo, err := root.Lstat(resolved.RelPath)
	if err != nil {
		return 0, err
	}
	if linfo.IsDir() {
		return 0, fmt.Errorf("cannot remove directory %q via file remove", resolved.RelPath)
	}
	if !linfo.Mode().IsRegular() && linfo.Mode()&os.ModeSymlink == 0 {
		return 0, fmt.Errorf("cannot remove special file %q", resolved.RelPath)
	}
	return linfo.Mode().Perm(), root.Remove(resolved.RelPath)
}

func (f *confinedFileIO) RenameFile(oldCanonical, newCanonical string) error {
	oldRes, newRes, err := f.resolveRename(oldCanonical, newCanonical)
	if err != nil {
		return err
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
	if err := checkRenameTarget(root, newRes.RelPath); err != nil {
		return err
	}
	if err := ensureRenameParent(root, newRes.RelPath); err != nil {
		return err
	}
	return root.Rename(oldRes.RelPath, newRes.RelPath)
}

func (f *confinedFileIO) resolveRename(oldCanonical, newCanonical string) (workspace.ResolvedPath, workspace.ResolvedPath, error) {
	var empty workspace.ResolvedPath
	if f == nil || f.manager == nil {
		return empty, empty, errors.New("workspace manager not initialized")
	}
	oldRes, err := f.manager.ResolvePathFor(f.chatID, oldCanonical)
	if err != nil {
		return empty, empty, err
	}
	newRes, err := f.manager.ResolvePathFor(f.chatID, newCanonical)
	if err != nil {
		return empty, empty, err
	}
	if oldRes.RelPath == "" || oldRes.RelPath == "." ||
		newRes.RelPath == "" || newRes.RelPath == "." {
		return empty, empty, errors.New("cannot rename workspace root directory")
	}
	if err := f.manager.CheckWriteAllowed(oldRes.RelPath, f.allowShell); err != nil {
		return empty, empty, err
	}
	if err := f.manager.CheckWriteAllowed(newRes.RelPath, f.allowShell); err != nil {
		return empty, empty, err
	}
	if oldRes.Root != newRes.Root {
		return empty, empty, errors.New("cannot rename file across different workspace roots")
	}
	return oldRes, newRes, nil
}

func checkRenameTarget(root *os.Root, rel string) error {
	dstInfo, dstErr := root.Lstat(rel)
	if dstErr == nil {
		if dstInfo.IsDir() {
			return fmt.Errorf("destination %q is a directory", rel)
		}
		if !dstInfo.Mode().IsRegular() {
			return fmt.Errorf("destination %q is not a regular file", rel)
		}
		return nil
	}
	if errors.Is(dstErr, os.ErrNotExist) {
		return nil
	}
	return dstErr
}

func ensureRenameParent(root *os.Root, rel string) error {
	dir := filepath.Dir(rel)
	if dir == "." || dir == "" {
		return nil
	}
	return root.MkdirAll(dir, 0o755)
}

type writeBefore struct {
	tag     string
	lines   []string
	created bool
}

func prepareWriteContent(vault *secretshield.Vault, content string) (string, error) {
	if strings.IndexByte(content, 0) >= 0 {
		return "", errors.New("content must not contain NUL bytes")
	}
	if vault == nil {
		return content, nil
	}
	unmasked, err := vault.UnmaskStrict(content)
	if err != nil {
		return "", err
	}
	if strings.IndexByte(unmasked, 0) >= 0 {
		return "", errors.New("unmasked content contains NUL byte")
	}
	return unmasked, nil
}

func writeBeforeState(fileIO *confinedFileIO, resolved workspace.ResolvedPath, expectedTag string) (writeBefore, *ToolOutcome) {
	existing, _, readErr := fileIO.ReadFile(resolved.AbsPath)
	if readErr == nil {
		beforeStr := string(existing)
		before := writeBefore{tag: hashline.FileHash(beforeStr)}
		if len(existing) <= hashline.MaxSnapshotFileBytes {
			before.lines = hashline.SplitLines(beforeStr)
		}
		if wantRaw := strings.TrimSpace(expectedTag); wantRaw != "" {
			wantTag := strings.TrimPrefix(wantRaw, "#")
			if !strings.EqualFold(wantTag, before.tag) {
				fail := ToolOutcome{
					IsError: true,
					Text: fmt.Sprintf(
						"tag mismatch for %s: expected #%s, actual #%s; re-read before overwriting",
						filepath.ToSlash(resolved.RelPath),
						wantTag,
						before.tag,
					),
				}
				return before, &fail
			}
		}
		return before, nil
	}
	if wantRaw := strings.TrimSpace(expectedTag); wantRaw != "" {
		if errors.Is(readErr, os.ErrNotExist) {
			fail := ToolOutcome{
				IsError: true,
				Text: fmt.Sprintf(
					"expected_tag %q provided, but file %q does not exist",
					wantRaw,
					filepath.ToSlash(resolved.RelPath),
				),
			}
			return writeBefore{created: true}, &fail
		}
		fail := ToolOutcome{IsError: true, Text: readErr.Error()}
		return writeBefore{created: true}, &fail
	}
	return writeBefore{created: true}, nil
}

func recordWriteCheckpoint(ctx context.Context, deps *Deps, resolved workspace.ResolvedPath) error {
	if deps == nil || deps.Checkpoints == nil {
		return nil
	}
	cpRoot := resolved.Root
	if subRepo, ok := findEnclosingGitRepo(resolved.AbsPath, resolved.Root); ok {
		cpRoot = subRepo
	}
	return deps.Checkpoints.RecordPreMutation(ctx, cpRoot)
}

func writeFileOutcome(ctx context.Context, deps *Deps, chatID string, resolved workspace.ResolvedPath, content string, before writeBefore) ToolOutcome {
	var newTag string
	if deps.Edits != nil {
		newTag = deps.Edits.RecordSnapshotFor(chatID, resolved.AbsPath, content, nil)
	} else {
		newTag = hashline.FileHash(content)
	}
	invalidateReadCache(deps, ctx, resolved.AbsPath)
	if g := guardFor(deps, ctx); g != nil {
		g.RecordFileWrite(resolved.RelPath)
	}
	modifiedFiles := []ModifiedFile{{
		AbsPath: resolved.AbsPath,
		RelPath: resolved.RelPath,
		Content: content,
	}}
	diffs := []hashline.FileDiff{
		hashline.BuildFileDiff(
			hashline.FileChange{
				CanonicalPath: resolved.AbsPath,
				DisplayPath:   filepath.ToSlash(resolved.RelPath),
				OldTag:        before.tag,
				NewTag:        newTag,
				BeforeLines:   before.lines,
				AfterLines:    hashline.SplitLines(content),
				Created:       before.created,
			},
			hashline.DefaultDiffMaxLines,
		),
	}
	outText := fmt.Sprintf("Wrote [%s#%s] (%d bytes, %d lines)",
		filepath.ToSlash(resolved.RelPath), newTag, len(content), countTextLines(content))
	if !deps.DeferLSPToMiddleware && deps.LSP != nil {
		outText = appendInlineLSPDiagnostics(ctx, deps.LSP, resolved.Root, modifiedFiles, outText)
	}
	return ToolOutcome{
		Text:          outText,
		ModifiedFiles: modifiedFiles,
		Diffs:         diffs,
	}
}

func handleWriteFile(ctx context.Context, deps *Deps, rawArgs json.RawMessage) ToolOutcome {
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
	writeContent, wErr := prepareWriteContent(deps.Vault, args.Content)
	if wErr != nil {
		return ToolOutcome{IsError: true, Text: wErr.Error()}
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
	before, fail := writeBeforeState(fileIO, resolved, args.ExpectedTag)
	if fail != nil {
		return *fail
	}
	if err := recordWriteCheckpoint(ctx, deps, resolved); err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	if _, err := fileIO.WriteFileAtomic(resolved.AbsPath, []byte(writeContent), nil); err != nil {
		return ToolOutcome{IsError: true, InternalFailure: isInternalFSError(ctx, err), Text: err.Error()}
	}
	return writeFileOutcome(ctx, deps, chatID, resolved, writeContent, before)
}

type editRecorder struct {
	deps   *Deps
	ctx    context.Context
	chatID string
	fileIO *confinedFileIO
	guard  *loopguard.Guard
	seen   map[string]bool
	files  []ModifiedFile
}

func (r *editRecorder) recordModified(p string) {
	resolved, rErr := r.deps.Workspace.ResolvePathFor(r.chatID, p)
	if rErr != nil {
		return
	}
	invalidateReadCache(r.deps, r.ctx, resolved.AbsPath)
	if r.guard != nil {
		r.guard.RecordFileWrite(resolved.RelPath)
	}
	if r.seen[resolved.AbsPath] {
		return
	}
	r.seen[resolved.AbsPath] = true
	content, _, readErr := r.fileIO.ReadFile(resolved.AbsPath)
	if readErr == nil {
		r.files = append(r.files, ModifiedFile{
			AbsPath: resolved.AbsPath,
			RelPath: resolved.RelPath,
			Content: string(content),
		})
	}
}

func (r *editRecorder) recordRemoved(p string) {
	if resolved, rErr := r.deps.Workspace.ResolvePathFor(r.chatID, p); rErr == nil {
		invalidateReadCache(r.deps, r.ctx, resolved.AbsPath)
		if r.guard != nil {
			r.guard.RecordFileWrite(resolved.RelPath)
		}
	} else {
		invalidateReadCache(r.deps, r.ctx, p)
	}
}

func (r *editRecorder) recordMoved(moved map[string]string) {
	if len(moved) == 0 {
		return
	}
	oldKeys := make([]string, 0, len(moved))
	for k := range moved {
		oldKeys = append(oldKeys, k)
	}
	slices.Sort(oldKeys)
	for _, oldP := range oldKeys {
		r.recordRemoved(oldP)
		r.recordModified(moved[oldP])
	}
}

func (r *editRecorder) withDiagnostics(activeRoot, baseText string) string {
	if r.deps.DeferLSPToMiddleware || r.deps.LSP == nil || len(r.files) == 0 || activeRoot == "" {
		return baseText
	}
	return appendInlineLSPDiagnostics(r.ctx, r.deps.LSP, activeRoot, r.files, baseText)
}

func editApplyOptions(deps *Deps, chatID string) hashline.ApplyOptions {
	opts := hashline.ApplyOptions{ChatID: chatID}
	if deps.Vault != nil {
		opts.Unmask = deps.Vault.UnmaskStrict
	}
	return opts
}

func handleEdit(ctx context.Context, deps *Deps, rawArgs json.RawMessage) ToolOutcome {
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
		if err := deps.Checkpoints.RecordPreMutation(ctx, activeRoot); err != nil {
			return ToolOutcome{IsError: true, Text: err.Error()}
		}
	}
	fileIO := newConfinedFileIOWithCheckpoints(ctx, deps.Workspace, chatID, cfg.AllowShell, deps.Checkpoints)
	opts := editApplyOptions(deps, chatID)
	opts.Prepare = fileIO.prepare
	res, err := deps.Edits.ApplyWithOptions(ctx, args.Input, fileIO, opts)
	if err != nil {
		return ToolOutcome{IsError: true, InternalFailure: isInternalEditError(ctx, err), Text: err.Error()}
	}
	rec := &editRecorder{
		deps:   deps,
		ctx:    ctx,
		chatID: chatID,
		fileIO: fileIO,
		guard:  guardFor(deps, ctx),
		seen:   make(map[string]bool),
	}
	for _, p := range res.Modified {
		rec.recordModified(p)
	}
	for _, p := range res.Removed {
		rec.recordRemoved(p)
	}
	rec.recordMoved(res.Moved)
	outText := rec.withDiagnostics(activeRoot, res.Output)
	diffs := make([]hashline.FileDiff, 0, len(res.Changes))
	for _, ch := range res.Changes {
		diffs = append(diffs, hashline.BuildFileDiff(ch, hashline.DefaultDiffMaxLines))
	}
	return ToolOutcome{
		Text:          outText,
		ModifiedFiles: rec.files,
		Diffs:         diffs,
		Warnings:      res.Warnings,
	}
}

// RegisterFSTools registers Category B tools (6-13):
// read_file, batch_read, write_file, edit, list_directory, tree, glob, grep.
func RegisterFSTools(deps *Deps) []ToolDef {
	return []ToolDef{
		readFileTool(deps),
		batchReadTool(deps),
		writeFileTool(deps),
		editTool(deps),
		listDirTool(deps),
		treeTool(deps),
		globTool(deps),
		grepTool(deps),
	}
}

func writeFileTool(deps *Deps) ToolDef {
	return ToolDef{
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
			return handleWriteFile(ctx, deps, rawArgs)
		},
	}
}

func editTool(deps *Deps) ToolDef {
	return ToolDef{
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
			return handleEdit(ctx, deps, rawArgs)
		},
	}
}

var fsClientErrors = []error{
	os.ErrNotExist,
	workspace.ErrEmptyPath,
	workspace.ErrInvalidPath,
	workspace.ErrOutsideWorkspace,
	workspace.ErrSensitivePath,
	workspace.ErrSymlinkLoop,
	workspace.ErrNoActiveRoot,
	workspace.ErrRootNotFound,
	workspace.ErrWriteDenied,
	gitops.ErrSnapshotPending,
	gitops.ErrWaited,
	gitops.ErrManagerClosed,
}

func isInternalFSError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if isClientFSError(err) {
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

func isClientFSError(err error) bool {
	for _, target := range fsClientErrors {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func isInternalEditError(ctx context.Context, err error) bool {
	if !isInternalFSError(ctx, err) {
		return false
	}
	if _, ok := errors.AsType[*hashline.ParseError](err); ok {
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
