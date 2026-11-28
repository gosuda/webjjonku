//go:build darwin

package platform

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

// InhibitSleep spawns macOS caffeinate tied to the current process PID until stop() or ctx cancellation.
func InhibitSleep(ctx context.Context) (func(), error) {
	bin, err := exec.LookPath("caffeinate")
	if err != nil {
		return func() {}, fmt.Errorf("find caffeinate: %w", err)
	}
	subCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(subCtx, bin, "-i", "-w", strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		cancel()
		return func() {}, fmt.Errorf("start caffeinate: %w", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
	}()

	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			<-done
		})
	}
	return stop, nil
}
