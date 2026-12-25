package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDoctorNamesThePortalVersion(t *testing.T) {
	home := t.TempDir()
	for _, name := range []string{"LocalAppData", "XDG_CACHE_HOME", "HOME"} { // of Windows, Linux, and macOS
		t.Setenv(name, home)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	doctor := func(args ...string) string {
		out, _, err := execCLI(t, append([]string{"--config-dir", filepath.Join(home, "config")}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := doctor("doctor"); strings.Contains(out, "Portal program") {
		t.Errorf("a profile without Portal does not need it:\n%s", out)
	}
	doctor("config", "tunnel", "portal")
	if out := doctor("doctor"); !strings.Contains(out, "Portal program: not downloaded yet\n") {
		t.Errorf("before the download:\n%s", out)
	}

	program := filepath.Join(cache, "webjjonku", "portal", runtime.GOOS+"-"+runtime.GOARCH, "v2.10.0", "portal-"+runtime.GOOS+"-"+runtime.GOARCH)
	if runtime.GOOS == "windows" {
		program += ".exe"
	}
	// Nobody can know the checksum of a version that comes later.
	sum := sha256.Sum256([]byte("ten"))
	if err := errors.Join(os.MkdirAll(filepath.Dir(program), 0o700), os.WriteFile(program, []byte("ten"), 0o700),
		os.WriteFile(program+".sha256", []byte(hex.EncodeToString(sum[:])), 0o600)); err != nil {
		t.Fatal(err)
	}
	if out := doctor("doctor"); !strings.Contains(out, "Portal program: v2.10.0\n") {
		t.Errorf("after the download:\n%s", out)
	}
	if out := doctor("doctor", "--json"); !strings.Contains(out, `"portal_version": "v2.10.0"`) {
		t.Errorf("as JSON:\n%s", out)
	}
}
