package sharedfile

import (
	"errors"

	"golang.org/x/sys/windows"
)

// Busy reports whether Windows refused an operation because another process uses the file now, or
// because of missing rights.
func Busy(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION)
}
