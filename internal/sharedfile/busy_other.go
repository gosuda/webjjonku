//go:build !windows

package sharedfile

// Busy reports whether another process uses the file now. That is no problem on this system.
func Busy(error) bool { return false }
