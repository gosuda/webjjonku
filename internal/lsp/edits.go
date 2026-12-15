package lsp

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

func flattenWorkspaceEdit(edit *WorkspaceEdit) (map[string][]TextEdit, error) {
	if edit == nil {
		return nil, nil
	}
	byPath := make(map[string][]TextEdit)
	for uri, edits := range edit.Changes {
		p, err := URIToPath(uri)
		if err != nil {
			return nil, err
		}
		byPath[p] = append(byPath[p], edits...)
	}
	for _, raw := range edit.DocumentChanges {
		var tde textDocumentEdit
		if err := json.Unmarshal(raw, &tde); err != nil {
			continue
		}
		if tde.TextDocument.URI == "" || len(tde.Edits) == 0 {
			continue
		}
		p, err := URIToPath(tde.TextDocument.URI)
		if err != nil {
			return nil, err
		}
		byPath[p] = append(byPath[p], tde.Edits...)
	}
	return byPath, nil
}

type stagedEdit struct {
	target, rel, display string
	before, after        string
	perm                 os.FileMode
}

func (p *Pool) applyFileEdits(root string, c *client, byPath map[string][]TextEdit) ([]string, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("workspace root is required to apply LSP file edits")
	}
	canonRoot := filepath.Clean(root)
	if resolved, err := filepath.EvalSymlinks(canonRoot); err == nil {
		canonRoot = resolved
	}
	osRoot, err := os.OpenRoot(canonRoot)
	if err != nil {
		return nil, fmt.Errorf("open workspace root %q: %w", canonRoot, err)
	}
	defer func() { _ = osRoot.Close() }()

	staged, err := p.stageFileEdits(osRoot, byPath)
	if err != nil {
		return nil, err
	}
	for i, edit := range staged {
		if err := writeFileAtomicInRoot(osRoot, edit.rel, edit.before, edit.after, edit.perm); err != nil {
			return finishFileEdits(osRoot, c, staged[:i+1], fmt.Errorf("write %s: %w", edit.display, err))
		}
	}
	return finishFileEdits(osRoot, c, staged, nil)
}

func finishFileEdits(root *os.Root, c *client, attempted []stagedEdit, writeErr error) ([]string, error) {
	var applied []string
	if writeErr == nil {
		applied = make([]string, len(attempted))
		for i, edit := range attempted {
			applied[i] = edit.display
		}
	} else {
		failed := attempted[len(attempted)-1]
		applied, writeErr = restoreFileEdits(root, attempted[:len(attempted)-1], writeErr)
		if c != nil && (len(applied) != 0 || !failed.matchesOriginal(root)) {
			return applied, errors.Join(writeErr, c.Close())
		}
	}
	if c == nil {
		return applied, writeErr
	}
	for _, edit := range attempted {
		text := edit.after
		if writeErr != nil {
			text = edit.before
		}
		if _, _, err := c.syncDocument(edit.target, c.spec.LanguageID(edit.target), text, writeErr == nil); err != nil {
			return applied, errors.Join(writeErr, fmt.Errorf("synchronize %s: %w", edit.display, err), c.Close())
		}
	}
	return applied, writeErr
}

func (edit stagedEdit) matchesOriginal(root *os.Root) bool {
	raw, _, err := readEditTarget(root, edit.rel)
	return err == nil && string(raw) == edit.before
}

func (p *Pool) stageFileEdits(root *os.Root, byPath map[string][]TextEdit) ([]stagedEdit, error) {
	staged := make([]stagedEdit, 0, len(byPath))
	for target := range byPath {
		staged = append(staged, stagedEdit{target: target})
	}
	slices.SortFunc(staged, func(a, b stagedEdit) int { return strings.Compare(a.target, b.target) })
	for i := range staged {
		edit := &staged[i]
		rel, display, err := p.resolveEditTarget(root.Name(), edit.target)
		if err != nil {
			return nil, err
		}
		raw, perm, err := readEditTarget(root, rel)
		if err != nil {
			return nil, err
		}
		edit.rel, edit.display = rel, display
		edit.before, edit.perm = string(raw), perm
		edit.after, err = applyTextEdits(edit.before, byPath[edit.target])
		if err != nil {
			return nil, fmt.Errorf("apply edits to %s: %w", edit.target, err)
		}
	}
	return staged, nil
}

func (p *Pool) resolveEditTarget(root, target string) (string, string, error) {
	if !isPathWithinRoot(root, target) {
		return "", "", fmt.Errorf("workspace edit path %q escapes workspace root", target)
	}
	if err := CheckRegularFile(target); err != nil {
		return "", "", err
	}
	if p.writeValidator != nil {
		if err := p.writeValidator(target); err != nil {
			return "", "", fmt.Errorf("workspace edit path %q denied: %w", target, err)
		}
	}
	canonTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", "", err
	}
	rel, err := filepath.Rel(root, canonTarget)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", "", fmt.Errorf("workspace edit path %q escapes workspace root", target)
	}
	return rel, relativeDisplayPath(root, canonTarget), nil
}

func restoreFileEdits(root *os.Root, written []stagedEdit, writeErr error) ([]string, error) {
	var remaining []string
	for _, edit := range written {
		if err := writeFileAtomicInRoot(root, edit.rel, edit.after, edit.before, edit.perm); err != nil {
			remaining = append(remaining, edit.display)
			writeErr = errors.Join(writeErr, fmt.Errorf("restore %s: %w", edit.display, err))
		}
	}
	return remaining, writeErr
}

func readEditTarget(root *os.Root, rel string) ([]byte, os.FileMode, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("workspace edit path %q is not a regular file", rel)
	}
	raw, err := root.ReadFile(rel)
	return raw, info.Mode().Perm(), err
}

func writeFileAtomicInRoot(root *os.Root, rel, before, after string, perm os.FileMode) error {
	dir := filepath.Dir(rel)
	base := filepath.Base(rel)
	var tmpRel string
	var f *os.File
	var err error
	for attempt := range 32 {
		name := fmt.Sprintf(".webjjonku-lsp-%s-%d-%d.tmp", base, time.Now().UnixNano(), attempt)
		if dir != "." && dir != "" {
			tmpRel = filepath.Join(dir, name)
		} else {
			tmpRel = name
		}
		f, err = root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err == nil {
			break
		}
	}
	if f == nil {
		return fmt.Errorf("create temp file for %s: %w", rel, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpRel)
		}
	}()
	if _, err := f.WriteString(after); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	current, mode, err := readEditTarget(root, rel)
	if err != nil {
		return err
	}
	if mode != perm || string(current) != before {
		return errors.New("workspace edit target changed")
	}
	if err := root.Rename(tmpRel, rel); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func applyTextEdits(content string, edits []TextEdit) (string, error) {
	if len(edits) == 0 {
		return content, nil
	}
	lineStarts := computeLineStarts(content)

	type byteSpan struct {
		start   int
		end     int
		newText string
	}
	spans := make([]byteSpan, 0, len(edits))
	for _, e := range edits {
		sOff := positionToByteOffset(content, lineStarts, e.Range.Start)
		eOff := positionToByteOffset(content, lineStarts, e.Range.End)
		if eOff < sOff {
			return "", fmt.Errorf("invalid edit range: end offset %d < start offset %d", eOff, sOff)
		}
		spans = append(spans, byteSpan{
			start:   sOff,
			end:     eOff,
			newText: e.NewText,
		})
	}

	sort.SliceStable(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start > spans[j].start
		}
		return spans[i].end > spans[j].end
	})

	for i := 1; i < len(spans); i++ {
		if spans[i].end > spans[i-1].start {
			return "", errors.New("overlapping text edits in workspace edit")
		}
	}

	out := content
	for _, sp := range spans {
		out = out[:sp.start] + sp.newText + out[sp.end:]
	}
	return out, nil
}

func computeLineStarts(content string) []int {
	starts := []int{0}
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func positionToByteOffset(content string, lineStarts []int, pos Position) int {
	if pos.Line < 0 {
		return 0
	}
	if pos.Line >= len(lineStarts) {
		return len(content)
	}
	start := lineStarts[pos.Line]
	end := len(content)
	if pos.Line+1 < len(lineStarts) {
		end = lineStarts[pos.Line+1]
		if end > start && content[end-1] == '\n' {
			end--
		}
		if end > start && content[end-1] == '\r' {
			end--
		}
	}
	line := content[start:end]
	return start + utf16ColToByteOffset(line, pos.Character)
}
