package tools

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gosuda.org/webjjonku/internal/snapcompact"
	"gosuda.org/webjjonku/internal/workspace"
)

func randomHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func checkRegularBounded(info os.FileInfo, relPath string, maxBytes int64, detail string) error {
	if info.IsDir() {
		return fmt.Errorf("%q is a directory, not a regular file", relPath)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%q is not a regular file%s", relPath, detail)
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return fmt.Errorf("file %q exceeds maximum size limit of %d bytes", relPath, maxBytes)
	}
	return nil
}

func readFileBounded(f *os.File, relPath string, maxBytes int64) ([]byte, error) {
	var reader io.Reader = f
	if maxBytes > 0 {
		reader = io.LimitReader(f, maxBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if maxBytes > 0 && int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("file %q exceeds maximum size limit of %d bytes", relPath, maxBytes)
	}
	return data, nil
}

func readFileConfinedFor(m *workspace.Manager, chatID, target string, maxBytes int64) (workspace.ResolvedPath, []byte, error) {
	resolved, data, _, err := readFileConfinedWithMode(m, chatID, target, maxBytes)
	return resolved, data, err
}

func readFileConfinedWithMode(m *workspace.Manager, chatID, target string, maxBytes int64) (workspace.ResolvedPath, []byte, os.FileMode, error) {
	if m == nil {
		return workspace.ResolvedPath{}, nil, 0, errors.New("workspace manager not initialized")
	}
	resolved, err := m.ResolvePathFor(chatID, target)
	if err != nil {
		return workspace.ResolvedPath{}, nil, 0, err
	}
	if resolved.RelPath == "" || resolved.RelPath == "." {
		return resolved, nil, 0, fmt.Errorf("%q is a directory, not a regular file", target)
	}

	root, err := m.OpenRoot(resolved.Root)
	if err != nil {
		return resolved, nil, 0, err
	}

	// Lstat before Open prevents blocking on FIFOs and rejects non-regular targets up front.
	linfo, err := root.Lstat(resolved.RelPath)
	if err != nil {
		return resolved, nil, 0, err
	}
	if err := checkRegularBounded(linfo, resolved.RelPath, maxBytes, " (special file or symlink rejected)"); err != nil {
		return resolved, nil, 0, err
	}

	f, err := root.Open(resolved.RelPath)
	if err != nil {
		return resolved, nil, 0, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return resolved, nil, 0, err
	}
	if err := checkRegularBounded(info, resolved.RelPath, maxBytes, ""); err != nil {
		return resolved, nil, 0, err
	}

	data, err := readFileBounded(f, resolved.RelPath, maxBytes)
	return resolved, data, info.Mode().Perm(), err
}

func openUniqueTempFile(root *os.Root, dir string, perm os.FileMode) (*os.File, string, error) {
	for range 8 {
		suffix, err := randomHex(8)
		if err != nil {
			return nil, "", fmt.Errorf("generate temp filename: %w", err)
		}
		tmpRel := filepath.Join(dir, ".webjjonku-tmp-"+suffix)
		tmpFile, err := root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		return tmpFile, tmpRel, nil
	}
	return nil, "", errors.New("failed to allocate unique temporary file")
}

func targetPerm(root *os.Root, relPath string, perm *os.FileMode) (*os.FileMode, error) {
	info, err := root.Lstat(relPath)
	if errors.Is(err, os.ErrNotExist) {
		return perm, nil
	}
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("cannot overwrite directory %q", relPath)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to overwrite symlink %q", relPath)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("cannot overwrite special file %q", relPath)
	}
	if perm == nil {
		perm = new(info.Mode().Perm())
	}
	return perm, nil
}

func writeTempFile(f *os.File, data []byte, perm *os.FileMode) (os.FileMode, error) {
	if _, err := f.Write(data); err != nil {
		return 0, err
	}
	if perm != nil {
		if err := f.Chmod(perm.Perm()); err != nil {
			return 0, err
		}
	}
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return info.Mode().Perm(), f.Sync()
}

func writeFileAtomicInRoot(root *os.Root, relPath string, data []byte, perm *os.FileMode) (os.FileMode, error) {
	if relPath == "" || relPath == "." {
		return 0, errors.New("target path cannot be directory root")
	}

	dir := filepath.Dir(relPath)
	if dir != "." && dir != "" {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return 0, err
		}
	}

	perm, err := targetPerm(root, relPath, perm)
	if err != nil {
		return 0, err
	}
	createPerm := os.FileMode(0o600)
	if perm == nil {
		createPerm = 0o644
	}
	tmpFile, tmpRel, err := openUniqueTempFile(root, dir, createPerm)
	if err != nil {
		return 0, err
	}
	mode, err := writeTempFile(tmpFile, data, perm)
	if closeErr := tmpFile.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = root.Rename(tmpRel, relPath)
	}
	if err != nil {
		_ = root.Remove(tmpRel)
	}
	return mode, err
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
		if _, err := writeFileAtomicInRoot(root, name, frame.PNG, new(os.FileMode(0o600))); err != nil {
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
