package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/snapcompact"
	"gosuda.org/webjjonku/internal/workspace"
)

// DecodeArgs decodes raw JSON arguments into target struct T with strict unknown field checks.
func DecodeArgs[T any](raw json.RawMessage) (T, error) {
	var v T
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return v, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, fmt.Errorf("invalid arguments: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return v, fmt.Errorf("invalid arguments: unexpected trailing data")
	}
	return v, nil
}

func getConfig(deps *Deps) *config.Config {
	if deps != nil && deps.Config != nil {
		if cfg := deps.Config(); cfg != nil {
			return cfg
		}
	}
	return config.Default()
}

func guardFor(deps *Deps, ctx context.Context) *loopguard.Guard {
	if deps == nil {
		return nil
	}
	if deps.GuardFor != nil {
		if g := deps.GuardFor(ctx); g != nil {
			return g
		}
	}
	return deps.Guard
}

func invalidateReadCache(deps *Deps, ctx context.Context, canonicalPath string) {
	if deps == nil || canonicalPath == "" {
		return
	}
	if deps.InvalidateReadCache != nil {
		deps.InvalidateReadCache(canonicalPath)
		return
	}
	if g := guardFor(deps, ctx); g != nil {
		g.InvalidatePath(canonicalPath)
	}
}

func randomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// readFileConfined reads a regular file strictly inside the workspace manager's pooled *os.Root.
// If maxBytes > 0 and the file exceeds maxBytes, an error is returned without reading unbounded data.
func readFileConfined(m *workspace.Manager, target string, maxBytes int64) (workspace.ResolvedPath, []byte, error) {
	return readFileConfinedFor(m, chatctx.DefaultID, target, maxBytes)
}

func readFileConfinedFor(m *workspace.Manager, chatID, target string, maxBytes int64) (workspace.ResolvedPath, []byte, error) {
	if m == nil {
		return workspace.ResolvedPath{}, nil, errors.New("workspace manager not initialized")
	}
	resolved, err := m.ResolvePathFor(chatID, target)
	if err != nil {
		return workspace.ResolvedPath{}, nil, err
	}
	if resolved.RelPath == "" || resolved.RelPath == "." {
		return resolved, nil, fmt.Errorf("%q is a directory, not a regular file", target)
	}

	root, err := m.OpenRoot(resolved.Root)
	if err != nil {
		return resolved, nil, err
	}

	// Lstat before Open prevents blocking on FIFOs and rejects non-regular targets up front.
	linfo, err := root.Lstat(resolved.RelPath)
	if err != nil {
		return resolved, nil, err
	}
	if linfo.IsDir() {
		return resolved, nil, fmt.Errorf("%q is a directory, not a regular file", resolved.RelPath)
	}
	if !linfo.Mode().IsRegular() {
		return resolved, nil, fmt.Errorf("%q is not a regular file (special file or symlink rejected)", resolved.RelPath)
	}
	if maxBytes > 0 && linfo.Size() > maxBytes {
		return resolved, nil, fmt.Errorf("file %q exceeds maximum size limit of %d bytes", resolved.RelPath, maxBytes)
	}

	f, err := root.Open(resolved.RelPath)
	if err != nil {
		return resolved, nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return resolved, nil, err
	}
	if info.IsDir() {
		return resolved, nil, fmt.Errorf("%q is a directory, not a regular file", resolved.RelPath)
	}
	if !info.Mode().IsRegular() {
		return resolved, nil, fmt.Errorf("%q is not a regular file", resolved.RelPath)
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return resolved, nil, fmt.Errorf("file %q exceeds maximum size limit of %d bytes", resolved.RelPath, maxBytes)
	}

	var data []byte
	if maxBytes > 0 {
		data, err = io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return resolved, nil, err
		}
		if int64(len(data)) > maxBytes {
			return resolved, nil, fmt.Errorf("file %q exceeds maximum size limit of %d bytes", resolved.RelPath, maxBytes)
		}
	} else {
		data, err = io.ReadAll(f)
		if err != nil {
			return resolved, nil, err
		}
	}

	return resolved, data, nil
}

// writeFileAtomicInRoot atomically writes data to relPath inside root using a same-directory temp file,
// Sync, Close, and Rename. Existing regular files preserve permissions unless defaultPerm is forced.
func writeFileAtomicInRoot(root *os.Root, relPath string, data []byte, defaultPerm os.FileMode, preserveExistingPerm bool) error {
	if relPath == "" || relPath == "." {
		return errors.New("target path cannot be directory root")
	}

	dir := filepath.Dir(relPath)
	if dir != "." && dir != "" {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}

	perm := defaultPerm
	if perm == 0 {
		perm = 0o644
	}

	linfo, err := root.Lstat(relPath)
	if err == nil {
		if linfo.IsDir() {
			return fmt.Errorf("cannot overwrite directory %q", relPath)
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to overwrite symlink %q", relPath)
		}
		if !linfo.Mode().IsRegular() {
			return fmt.Errorf("cannot overwrite special file %q", relPath)
		}
		if preserveExistingPerm && linfo.Mode().Perm() != 0 {
			perm = linfo.Mode().Perm()
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	var (
		tmpFile *os.File
		tmpRel  string
	)
	for attempt := 0; attempt < 8; attempt++ {
		suffix, randErr := randomHex(8)
		if randErr != nil {
			return fmt.Errorf("generate temp filename: %w", randErr)
		}
		tmpName := ".webjjonku-tmp-" + suffix
		if dir != "." && dir != "" {
			tmpRel = filepath.Join(dir, tmpName)
		} else {
			tmpRel = tmpName
		}
		f, openErr := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if openErr == nil {
			tmpFile = f
			break
		}
		if !errors.Is(openErr, os.ErrExist) {
			return openErr
		}
	}
	if tmpFile == nil {
		return errors.New("failed to allocate unique temporary file")
	}

	cleanup := func() {
		_ = tmpFile.Close()
		_ = root.Remove(tmpRel)
	}

	if _, err := tmpFile.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		_ = root.Remove(tmpRel)
		return err
	}

	if err := root.Rename(tmpRel, relPath); err != nil {
		_ = root.Remove(tmpRel)
		return err
	}
	return nil
}

// saveSnapFramesAtomic writes PNG frames atomically (0600) into snapDir using a local *os.Root.
func saveSnapFramesAtomic(snapDir, prefix string, frames []snapcompact.Frame) ([]string, error) {
	if strings.TrimSpace(snapDir) == "" {
		return nil, errors.New("snap directory is empty")
	}
	if err := os.MkdirAll(snapDir, 0o700); err != nil {
		return nil, fmt.Errorf("create snap directory: %w", err)
	}
	root, err := os.OpenRoot(snapDir)
	if err != nil {
		return nil, fmt.Errorf("open snap directory root: %w", err)
	}
	defer root.Close()

	saved := make([]string, 0, len(frames))
	for i, frame := range frames {
		idx := i + 1
		name := fmt.Sprintf("%s-frame-%03d.png", prefix, idx)
		if err := writeFileAtomicInRoot(root, name, frame.PNG, 0o600, false); err != nil {
			return saved, fmt.Errorf("write snap frame %s: %w", name, err)
		}
		saved = append(saved, name)
	}
	return saved, nil
}

func resolveSnapDir(deps *Deps, activeRoot string) string {
	if deps != nil && deps.SnapDir != nil {
		if d := strings.TrimSpace(deps.SnapDir(activeRoot)); d != "" {
			return d
		}
	}
	if activeRoot != "" {
		return filepath.Join(activeRoot, ".webjjonku", "snap-frames")
	}
	return ""
}

func countTextLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}
