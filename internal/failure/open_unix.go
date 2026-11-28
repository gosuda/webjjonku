//go:build unix

package failure

import (
	"fmt"
	"os"
	"syscall"
)

func openFailureFile(filePath string) (*os.File, int64, error) {
	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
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
	if info.Mode().Perm()&0o077 != 0 {
		_ = f.Close()
		return nil, 0, fmt.Errorf("failure log %q has insecure permissions %04o", filePath, info.Mode().Perm())
	}
	return f, info.Size(), nil
}
