//go:build !windows

package update

import "os"

// replace puts a new program in the place of an old one, which can still run.
func replace(file, fresh string) error { return os.Rename(fresh, file) }

// isOld is false, because an update leaves an old program only on Windows.
func isOld(string, string) bool { return false }
