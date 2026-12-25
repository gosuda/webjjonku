package update

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gosuda.org/webjjonku/internal/sharedfile"
)

const oldEnding = ".old"

// replace puts a new program in the place of an old one. Windows does not replace the file of
// a program that runs, but it lets it have another name.
func replace(file, fresh string) error {
	old := fmt.Sprintf("%s.%d%s", file, time.Now().UnixNano(), oldEnding)
	if err := sharedfile.Replace(file, old); err != nil {
		if errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("%w: %w", ErrFolder, err)
		}
		return err
	}
	if err := sharedfile.Replace(fresh, file); err != nil {
		if back := sharedfile.Replace(old, file); back != nil {
			return fmt.Errorf("%w; the old program is now %s: %w", err, old, back)
		}
		return err
	}
	_ = os.Remove(old) // it works if the program does not run
	return nil
}

// isOld reports whether a file is a program that still ran during its update.
func isOld(program, name string) bool {
	number, ours := strings.CutPrefix(name, program+".")
	number, old := strings.CutSuffix(number, oldEnding)
	_, err := strconv.ParseInt(number, 10, 64)
	return ours && old && err == nil
}
