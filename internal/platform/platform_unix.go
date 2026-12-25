//go:build unix

package platform

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
)

// NullDevice returns the OS null device path.
func NullDevice() string {
	return "/dev/null"
}

// ProcessGroup manages a child process and all of its descendants in an isolated Unix PGID.
type ProcessGroup struct {
	pgid int
}

// ConfigureProcessGroup places cmd in its own Unix process group so signals reach all descendants.
func ConfigureProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
}

// HideConsole does nothing, because only Windows opens a console window by itself.
func HideConsole(*exec.Cmd) {}

// CancelChildren stops the child processes of cmd too when the context of cmd ends. Only
// Windows needs it: there, git.exe is often only a starter of the real git.exe.
func CancelChildren(*exec.Cmd) {}

// StartProcessGroup configures and starts cmd in an isolated Unix process group.
func StartProcessGroup(cmd *exec.Cmd) (*ProcessGroup, error) {
	if cmd == nil {
		return nil, errors.New("cmd is nil")
	}
	ConfigureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if cmd.Process == nil {
		return nil, errors.New("started command has nil process")
	}
	return &ProcessGroup{pgid: cmd.Process.Pid}, nil
}

// PID returns the leader PID / PGID of the process group.
func (pg *ProcessGroup) PID() int {
	if pg == nil {
		return 0
	}
	return pg.pgid
}

// Interrupt sends SIGINT to the entire Unix process group.
func (pg *ProcessGroup) Interrupt() error {
	if pg == nil || pg.pgid <= 0 {
		return nil
	}
	err := syscall.Kill(-pg.pgid, syscall.SIGINT)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("interrupt process group %d: %w", pg.pgid, err)
	}
	return nil
}

// Kill sends SIGKILL to the entire Unix process group.
func (pg *ProcessGroup) Kill() error {
	if pg == nil || pg.pgid <= 0 {
		return nil
	}
	err := syscall.Kill(-pg.pgid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("kill process group %d: %w", pg.pgid, err)
	}
	return nil
}

// Close releases any OS resources associated with the process group handle.
func (pg *ProcessGroup) Close() error {
	return nil
}
