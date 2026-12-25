//go:build !windows

package sharedfile

func busy(error) bool { return false }
