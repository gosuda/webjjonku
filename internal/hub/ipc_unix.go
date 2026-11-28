//go:build unix

package hub

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const maxUnixSockPathLen = 96

func listenIPC(configDir string) (ln net.Listener, network, address string, cleanup func(), err error) {
	sockPath := filepath.Join(configDir, "hub.sock")
	if len(sockPath) <= maxUnixSockPathLen {
		_ = os.Remove(sockPath)
		ln, err = net.Listen("unix", sockPath)
		if err == nil {
			_ = os.Chmod(sockPath, 0o600)
			return ln, "unix", sockPath, func() {
				_ = ln.Close()
				_ = os.Remove(sockPath)
			}, nil
		}
	}

	// Fallback to authenticated loopback TCP when Unix socket path exceeds sun_path limits.
	ln, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", "", nil, fmt.Errorf("listen ipc loopback: %w", err)
	}
	return ln, "tcp", ln.Addr().String(), func() {
		_ = ln.Close()
	}, nil
}

func configureDetachedProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
}
