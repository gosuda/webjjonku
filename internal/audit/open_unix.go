//go:build unix

package audit

import (
	"fmt"
	"os"
	"syscall"
)

func openAuditFile(filePath string) (*os.File, int64, error) {
	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, 0, fmt.Errorf("open audit file %q: %w", filePath, err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("stat audit file %q: %w", filePath, err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("audit file %q is not a regular file", filePath)
	}
	if info.Mode().Perm()&0o077 != 0 {
		_ = f.Close()
		return nil, 0, fmt.Errorf("audit file %q has insecure permissions %04o", filePath, info.Mode().Perm())
	}
	return f, info.Size(), nil
}
