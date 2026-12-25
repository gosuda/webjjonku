//go:build !js

package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gosuda.org/webjjonku/gui/internal/webclient"
	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/control"
	api "gosuda.org/webjjonku/internal/controlapi"
)

// goBuild runs without cgo, as a release does.
func goBuild(t *testing.T, env []string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", append([]string{"build", "-trimpath"}, args...)...)
	cmd.Env = append(append(os.Environ(), "CGO_ENABLED=0"), env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build %q: %v\n%s", args, err, out)
	}
}

// program builds webjjonku-gui with its web page, and leaves the source directory alone.
func program(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	wasm, packed, exe := filepath.Join(dir, "main.wasm"), filepath.Join(dir, "main.wasm.gz"), filepath.Join(dir, "webjjonku-gui")
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	goBuild(t, []string{"GOOS=js", "GOARCH=wasm"}, "-o", wasm, ".")
	in, err := os.Open(wasm)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(packed)
	if err != nil {
		t.Fatal(err)
	}
	zip := gzip.NewWriter(out)
	_, copied := io.Copy(zip, in)
	if err := errors.Join(copied, zip.Close(), out.Close()); err != nil {
		t.Fatal(err)
	}
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatal(err)
	}
	assets, err := filepath.Abs("../../internal/webserver/assets")
	if err != nil {
		t.Fatal(err)
	}
	overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{
		filepath.Join(assets, "main.wasm.gz"): packed,
		filepath.Join(assets, "wasm_exec.js"): filepath.Join(strings.TrimSpace(string(goroot)), "lib", "wasm", "wasm_exec.js"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(file, overlay, 0o600); err != nil {
		t.Fatal(err)
	}
	goBuild(t, nil, "-overlay", file, "-o", exe, ".")
	return exe
}

func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// output collects what a program prints while it runs.
type output struct {
	mu   sync.Mutex
	text strings.Builder
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

func until(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(90 * time.Second); !done(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no %s", what)
		}
	}
}

func paths(st api.State) []string {
	var out []string
	for _, f := range st.Folders {
		if f.MountID != "" {
			out = append(out, f.Path)
		}
	}
	return out
}

// freePort is outside the range that systems give away while the Hub of the test restarts.
func freePort() int {
	for {
		port := 20000 + rand.IntN(12000)
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			_ = l.Close()
			return port
		}
	}
}

var linkForm = regexp.MustCompile(`(http://127\.0\.0\.1:\d+)/#t=(\w+)`)

func TestTheProgram(t *testing.T) {
	exe, dir := program(t), realDir(t)
	first, second := realDir(t), realDir(t)
	cfg := config.Default()
	cfg.Port, cfg.KeepAwake, cfg.Roots = freePort(), false, []string{first}
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	service := control.New(control.Options{BaseConfigDir: dir, BinaryPath: exe, StartGuard: func(cfg *config.Config) error {
		if provider := cfg.EffectiveTunnelProvider(); provider != "" {
			return fmt.Errorf("a test tried to open a %s connection", provider)
		}
		return nil
	}})
	t.Cleanup(func() {
		if err := errors.Join(service.StopHub(context.Background(), ""), service.Close()); err != nil {
			t.Error(err)
		}
	})
	state := func(a api.API) api.State {
		t.Helper()
		st, err := a.State(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		return st
	}

	// This program is also the Hub.
	if err := service.StartHub(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Attach(t.Context(), "", second, "two", nil); err != nil {
		t.Fatal(err)
	}
	if err := service.RestartHub(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	if got := paths(state(service)); !slices.Equal(got, []string{first, second}) {
		t.Errorf("folders after a restart = %q", got)
	}
	if err := service.StopHub(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(dir, auth.StateFileName)
	saved, err := os.ReadFile(keys)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keys, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := service.StartHub(t.Context(), ""); err == nil || !strings.Contains(err.Error(), auth.StateFileName) {
		t.Errorf("a Hub that cannot start says %v", err)
	}
	if err := os.WriteFile(keys, saved, 0o600); err != nil {
		t.Fatal(err)
	}

	// It starts the chosen Hub, and the saved folder is ready.
	if err := service.SetAutoStart(t.Context(), "", true); err != nil {
		t.Fatal(err)
	}
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	_, port, _ := net.SplitHostPort(busy.Addr().String())
	for range 10 { // a wrong order of the two starts shows only in some runs
		if out, err := exec.Command(exe, "--web", "--no-open", "--port", port, "--config-dir", dir, "--profile", "default").CombinedOutput(); err == nil || !strings.Contains(string(out), port) {
			t.Fatalf("with a busy port the program ends with %v:\n%s", err, out)
		}
		if st := state(service); st.Phase != api.PhaseOffline {
			t.Fatalf("a program that could not start left a Hub: %s", st.Phase)
		}
	}
	var printed output
	cmd := exec.Command(exe, "--web", "--no-open", "--config-dir", dir, "--profile", "default")
	cmd.Stdout, cmd.Stderr = &printed, &printed
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	stop := sync.OnceFunc(func() {
		if runtime.GOOS == "windows" {
			_ = cmd.Process.Kill() // Windows sends no Ctrl+C to a single process
			<-ended
			return
		}
		_ = cmd.Process.Signal(os.Interrupt)
		if err := <-ended; err != nil {
			t.Errorf("the program ends with %v", err)
		}
	})
	t.Cleanup(stop)
	until(t, "link", func() bool { return linkForm.MatchString(printed.String()) })
	link := linkForm.FindStringSubmatch(printed.String())
	res, err := http.Post(link[1]+"/api/session", "application/json", strings.NewReader(`{"token":"`+link[2]+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var signIn struct{ Session string }
	if err := json.NewDecoder(res.Body).Decode(&signIn); err != nil {
		t.Fatal(err)
	}
	browser := &webclient.Client{Origin: link[1], Session: signIn.Session}
	until(t, "saved folder in the running Hub", func() bool { return slices.Equal(paths(state(browser)), []string{first}) })

	// A folder stays open after the request that opened it.
	if _, err := browser.Attach(t.Context(), "", second, "", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if got := paths(state(browser)); !slices.Equal(got, []string{first, second}) {
		t.Errorf("folders = %q", got)
	}

	// Nothing prints a secret.
	secrets, err := browser.Secrets(t.Context(), "")
	if err != nil || secrets.BearerKey == "" || secrets.ApproveKey == "" || secrets.MagicURL == "" {
		t.Fatalf("secrets: %v, %v", secrets.Ready, err)
	}
	const pinned = "a-pinned-key-with-thirty-letters"
	raw, _ := json.Marshal(pinned)
	if _, err := browser.Save(t.Context(), "", map[string]json.RawMessage{"auth.staticKey": raw}, nil); err != nil {
		t.Fatal(err)
	}
	stop()
	text := printed.String()
	for name, secret := range map[string]string{
		"bearer key": secrets.BearerKey, "approval key": secrets.ApproveKey, "private link": secrets.MagicURL,
		"pinned key": pinned, "session": signIn.Session,
	} {
		if strings.Contains(text, secret) {
			t.Errorf("the output holds the %s", name)
		}
	}
	if runtime.GOOS != "windows" && (!strings.Contains(text, second) || !strings.Contains(text, "the Hub keeps running")) {
		t.Errorf("the end does not say what stays:\n%s", linkForm.ReplaceAllString(text, "LINK"))
	}
	until(t, "Hub without the folder of the program", func() bool { return slices.Equal(paths(state(service)), []string{first}) })
}
