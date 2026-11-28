//go:build linux

package platform

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

func defaultBaseConfigDir() (string, error) {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "webjjonku"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".config", "webjjonku"), nil
}

// InhibitSleep runs systemd-inhibit holding an idle block via cat until stop() or ctx cancellation.
func InhibitSleep(ctx context.Context) (func(), error) {
	bin, err := exec.LookPath("systemd-inhibit")
	if err != nil {
		return func() {}, fmt.Errorf("find systemd-inhibit: %w", err)
	}
	subCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(
		subCtx,
		bin,
		"--what=idle",
		"--who=WebJjonku",
		"--why=Serving MCP requests",
		"--mode=block",
		"cat",
	)
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return func() {}, fmt.Errorf("open systemd-inhibit stdin: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		cancel()
		return func() {}, fmt.Errorf("start systemd-inhibit: %w", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
	}()

	var once sync.Once
	stop := func() {
		once.Do(func() {
			_ = stdinPipe.Close()
			cancel()
			<-done
		})
	}
	return stop, nil
}
