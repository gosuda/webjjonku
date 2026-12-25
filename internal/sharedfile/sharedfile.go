// Package sharedfile reads, replaces, and removes files that several processes use at once.
//
// Windows refuses to replace or remove a file that another process has open, and refuses
// to open a file at the moment of its replacement. Both last for microseconds, so the
// functions here try again for a short time.
package sharedfile

import (
	"errors"
	"os"
	"path/filepath"
	"time"
)

const (
	retryFor   = time.Second
	retryDelay = 2 * time.Millisecond
)

// Replace renames tmp to target.
func Replace(tmp, target string) error {
	return retry(func() error { return os.Rename(tmp, target) })
}

// Write replaces the content of path at once, readable only by this user.
func Write(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*") // mode 0600
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Close()); err == nil {
		err = Replace(tmp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
	}
	return err
}

// Remove deletes path.
func Remove(path string) error {
	return retry(func() error { return os.Remove(path) })
}

// Read returns the content of path.
func Read(path string) (data []byte, err error) {
	err = retry(func() error {
		data, err = os.ReadFile(path)
		return err
	})
	return data, err
}

func retry(op func() error) error {
	for deadline := time.Now().Add(retryFor); ; time.Sleep(retryDelay) {
		if err := op(); err == nil || !Busy(err) || time.Now().After(deadline) {
			return err
		}
	}
}
