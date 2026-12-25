package update

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A virus scanner reads a new program for a moment, and Windows does not rename it then.
func TestReplaceWaitsForAScanner(t *testing.T) {
	for _, scanned := range []string{"webjjonku.exe", "fresh"} {
		dir := t.TempDir()
		for _, name := range []string{"webjjonku.exe", "fresh"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		file := filepath.Join(dir, "webjjonku.exe")
		scanner, err := os.Open(filepath.Join(dir, scanned))
		if err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(200*time.Millisecond, func() { _ = scanner.Close() })
		err = replace(file, filepath.Join(dir, "fresh"))
		if got, _ := os.ReadFile(file); err != nil || string(got) != "fresh" {
			t.Errorf("%s: the program is %q, error %v", scanned, got, err)
		}
	}
}
