//go:build !windows

package update

import "os"

// replace puts a new program in the place of an old one, which can still run.
func replace(file, fresh string) error { return os.Rename(fresh, file) }

// removeOld does nothing, because an update leaves something only on Windows.
func removeOld(string) {}
