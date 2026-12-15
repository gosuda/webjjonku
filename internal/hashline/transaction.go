package hashline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
)

type stagedSection struct {
	displayPath       string
	canonical         string
	moveDest          string
	moveDisplay       string
	movedOver         *virtualFile
	perm              os.FileMode
	created           bool
	removed           bool
	changed           bool
	beforeLines       []string
	beforeRaw         string
	afterLines        []string
	afterRaw          string
	oldTag            string
	newTag            string
	warnings          []string
	replacedSummaries []string
	droppedSummaries  []string
}

type virtualFile struct {
	raw     string
	perm    os.FileMode
	removed bool
}

func (s *EditStore) recordCommittedSections(chatID string, staged []stagedSection, warnings []string) ApplyResult {
	res := ApplyResult{
		Moved:       make(map[string]string),
		Warnings:    warnings,
		SectionTags: make(map[string]string),
		Changes:     make([]FileChange, 0, len(staged)),
	}

	outParts := make([]string, 0, len(staged))
	for i := range staged {
		st := &staged[i]
		change := FileChange{
			DisplayPath:   st.displayPath,
			CanonicalPath: st.canonical,
			OldTag:        st.oldTag,
			BeforeLines:   slices.Clone(st.beforeLines),
			Removed:       st.removed,
		}
		if st.removed {
			res.Removed = append(res.Removed, st.canonical)
			res.Changes = append(res.Changes, change)
			outParts = append(outParts, fmt.Sprintf("Removed %s", st.displayPath))
			s.mu.Lock()
			s.removePathLocked(st.canonical)
			s.mu.Unlock()
			continue
		}

		preview := BuildCompactDiffPreview(st.displayPath, st.newTag, st.moveDisplay, st.beforeLines, st.afterLines)
		outParts = append(outParts, st.annotatedPreview(preview))

		change.MoveDest = st.moveDisplay
		change.MoveCanonical = st.moveDest
		change.Created = st.created
		change.NewTag = st.newTag
		change.AfterLines = slices.Clone(st.afterLines)
		res.Changes = append(res.Changes, change)

		targetCanonical := st.canonical
		if st.moveDest != "" {
			res.Moved[st.canonical] = st.moveDest
			targetCanonical = st.moveDest
			s.mu.Lock()
			s.removePathLocked(st.canonical)
			s.mu.Unlock()
		}
		res.Modified = append(res.Modified, targetCanonical)
		res.SectionTags[targetCanonical] = st.newTag

		if st.created {
			// Newly created files start with unrestricted provenance (like write_file)
			// so follow-up edits do not require an extra read_file round-trip.
			s.RecordSnapshotFor(chatID, targetCanonical, st.afterRaw, nil)
		} else {
			seenFromPreview := SeenLinesFromBody(preview)
			if seenFromPreview == nil {
				seenFromPreview = []int{}
			}
			s.RecordEditFor(chatID, targetCanonical, st.afterRaw, seenFromPreview)
		}
	}

	res.Output = strings.Join(outParts, "\n\n")
	return res
}

func commitStaged(ctx context.Context, fs FileIO, staged []stagedSection) (err error) {
	var applied []stagedSection
	defer func() {
		if err != nil && len(applied) != 0 {
			err = rollbackStaged(fs, applied, err)
		}
	}()

	for i := range staged {
		st := &staged[i]
		if err := ctx.Err(); err != nil {
			return err
		}
		if !st.changed {
			continue
		}
		if st.removed {
			st.perm, err = fs.RemoveFile(st.canonical)
			if err != nil {
				return fmt.Errorf("removing %q: %w", st.displayPath, err)
			}
		} else {
			st.perm, err = fs.WriteFileAtomic(st.canonical, []byte(st.afterRaw), nil)
			if err != nil {
				return fmt.Errorf("writing %q: %w", st.displayPath, err)
			}
		}
		applied = staged[:i+1]

		if st.moveDest == "" {
			continue
		}
		if err := st.commitMove(ctx, fs); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (st *stagedSection) commitMove(ctx context.Context, fs FileIO) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	before, err := readPatchFile(fs, st.moveDest)
	if err != nil {
		return fmt.Errorf("reading MV destination %q: %w", st.moveDisplay, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := fs.RenameFile(st.canonical, st.moveDest); err != nil {
		return fmt.Errorf("moving %q to %q: %w", st.displayPath, st.moveDisplay, err)
	}
	st.movedOver = &before
	return nil
}

func readPatchFile(fs FileIO, path string) (virtualFile, error) {
	raw, perm, err := fs.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return virtualFile{removed: true}, nil
	}
	if err != nil {
		return virtualFile{}, err
	}
	return virtualFile{raw: string(raw), perm: perm}, nil
}

func restorePatchFile(fs FileIO, path string, before, after virtualFile) error {
	if before == after {
		return nil
	}
	current, err := readPatchFile(fs, path)
	if err != nil {
		return err
	}
	if current != after {
		return errors.New("path changed after patch operation; refusing to overwrite")
	}
	if before.removed {
		_, err = fs.RemoveFile(path)
	} else {
		_, err = fs.WriteFileAtomic(path, []byte(before.raw), &before.perm)
	}
	return err
}

func rollbackStaged(fs FileIO, applied []stagedSection, cause error) error {
	blocked := make(map[string]bool)
	failures := []error{cause}
	restore := func(path string, before, after virtualFile) bool {
		if blocked[path] {
			return false
		}
		if err := restorePatchFile(fs, path, before, after); err != nil {
			blocked[path] = true
			failures = append(failures, fmt.Errorf("rollback %q: %w", path, err))
			return false
		}
		return true
	}

	for i := len(applied) - 1; i >= 0; i-- {
		st := &applied[i]
		if !st.changed {
			continue
		}
		before := virtualFile{raw: st.beforeRaw, perm: st.perm, removed: st.created}
		after := virtualFile{raw: st.afterRaw, perm: st.perm}
		switch {
		case st.movedOver != nil:
			if !restore(st.canonical, before, virtualFile{removed: true}) {
				blocked[st.moveDest] = true
				failures = append(failures, fmt.Errorf("rollback %q: leaving MV destination %q untouched for recovery", st.canonical, st.moveDest))
				continue
			}
			restore(st.moveDest, *st.movedOver, after)
		case st.removed:
			restore(st.canonical, before, virtualFile{removed: true})
		default:
			restore(st.canonical, before, after)
		}
	}
	if len(failures) == 1 {
		return cause
	}
	return errors.Join(failures...)
}

func (st *stagedSection) checkNewFile(fs FileIO, vfs map[string]virtualFile) error {
	if vf, exists := vfs[st.canonical]; exists {
		if vf.removed {
			return nil
		}
		return fmt.Errorf("%w: %q (use [%s#%s] to edit)", ErrFileExists, st.displayPath, st.displayPath, FileHash(vf.raw))
	}
	raw, _, err := fs.ReadFile(st.canonical)
	switch {
	case err == nil:
		return fmt.Errorf("%w: %q (read it first and edit with [%s#%s])", ErrFileExists, st.displayPath, st.displayPath, FileHash(string(raw)))
	case errors.Is(err, os.ErrNotExist):
		return nil
	default:
		return fmt.Errorf("checking %q: %w", st.displayPath, err)
	}
}

func (st *stagedSection) readSource(fs FileIO, vfs map[string]virtualFile) (canSnapshot bool, err error) {
	if st.created {
		return false, st.checkNewFile(fs, vfs)
	}
	var raw []byte
	if vf, exists := vfs[st.canonical]; exists {
		if vf.removed {
			return false, fmt.Errorf("file %q was removed by an earlier section in this patch", st.displayPath)
		}
		st.beforeRaw = vf.raw
		raw = []byte(vf.raw)
	} else {
		raw, _, err = fs.ReadFile(st.canonical)
		if err != nil {
			return false, fmt.Errorf("reading %q: %w", st.displayPath, err)
		}
		st.beforeRaw = string(raw)
	}
	if strings.IndexByte(st.beforeRaw, 0) >= 0 {
		return false, fmt.Errorf("%w: %q", ErrBinaryFile, st.displayPath)
	}
	st.oldTag, canSnapshot = FileHashWithCutoff(raw)
	return canSnapshot, nil
}

func (st *stagedSection) resolveFileOps(fs FileIO, ops []Operation) error {
	for _, op := range ops {
		switch op.Kind {
		case OpRem:
			st.removed = true
		case OpMove:
			dest, err := fs.ResolveCanonical(op.MoveDest)
			if err != nil {
				return fmt.Errorf("resolving MV destination %q: %w", op.MoveDest, err)
			}
			if dest == st.canonical {
				return fmt.Errorf("cannot MV %q to the same canonical path", st.displayPath)
			}
			st.moveDest = dest
			st.moveDisplay = op.MoveDest
		}
	}
	return nil
}

func (st *stagedSection) updateVFS(vfs map[string]virtualFile) {
	if st.removed {
		vfs[st.canonical] = virtualFile{removed: true}
		return
	}
	target := st.canonical
	if st.moveDest != "" {
		vfs[st.canonical] = virtualFile{removed: true}
		target = st.moveDest
	}
	vfs[target] = virtualFile{raw: st.afterRaw}
}

func effectiveTrailingNL(tf textFormat, afterLines []string) bool {
	if len(afterLines) == 0 {
		return false
	}
	if len(tf.lines) == 0 {
		return true
	}
	return tf.trailingNL
}
