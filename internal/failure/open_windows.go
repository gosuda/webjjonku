//go:build windows

package failure

import (
	"errors"
	"fmt"
	"os"
)

func openFailureFile(filePath string) (*os.File, int64, error) {
	if linfo, err := os.Lstat(filePath); err == nil {
		if linfo.Mode()&os.ModeSymlink != 0 {
			return nil, 0, fmt.Errorf("failure log %q is a symlink", filePath)
		}
		if !linfo.Mode().IsRegular() {
			return nil, 0, fmt.Errorf("failure log %q is not a regular file", filePath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, 0, fmt.Errorf("lstat failure log %q: %w", filePath, err)
	}

	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, 0, fmt.Errorf("open failure log %q: %w", filePath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("stat failure log %q: %w", filePath, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("failure log %q is not a regular file", filePath)
	}
	return f, info.Size(), nil
}
