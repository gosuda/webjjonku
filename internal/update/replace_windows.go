package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const oldEnding = ".old"

// replace puts a new program in the place of an old one. Windows does not replace the file of
// a program that runs, but it lets it have another name.
func replace(file, fresh string) error {
	old := fmt.Sprintf("%s.%d%s", file, time.Now().UnixNano(), oldEnding)
	if err := os.Rename(file, old); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("%w: %w", ErrFolder, err)
		}
		return err
	}
	if err := os.Rename(fresh, file); err != nil {
		return errors.Join(err, os.Rename(old, file))
	}
	_ = os.Remove(old) // it works if the program does not run
	return nil
}

// removeOld removes the old programs that still ran during an earlier update of a file.
func removeOld(file string) {
	entries, _ := os.ReadDir(filepath.Dir(file))
	for _, e := range entries {
		number, ours := strings.CutPrefix(e.Name(), filepath.Base(file)+".")
		number, old := strings.CutSuffix(number, oldEnding)
		if _, err := strconv.ParseInt(number, 10, 64); ours && old && err == nil {
			_ = os.Remove(filepath.Join(filepath.Dir(file), e.Name()))
		}
	}
}
