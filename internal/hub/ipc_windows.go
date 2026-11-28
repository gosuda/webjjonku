//go:build windows

package hub

import (
	"fmt"
	"net"
	"os/exec"
	"syscall"
)

func listenIPC(_ string) (ln net.Listener, network, address string, cleanup func(), err error) {
	ln, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", "", nil, fmt.Errorf("listen ipc loopback: %w", err)
	}
	return ln, "tcp", ln.Addr().String(), func() {
		_ = ln.Close()
	}, nil
}

func configureDetachedProcess(cmd *exec.Cmd) {
	// CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: 0x00000200 | 0x00000008,
	}
}
