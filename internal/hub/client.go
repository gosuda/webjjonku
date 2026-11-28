package hub

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"gosuda.org/webjjonku/internal/lock"
)

// ErrHubOffline indicates no live Hub is currently running for the profile.
var ErrHubOffline = errors.New("webjjonku hub is not running")

// AttachSession represents an active terminal attachment to a running profile Hub.
type AttachSession struct {
	MountID string
	Alias   string
	Root    string
	Status  Status
	Events  <-chan Event
	Done    <-chan error

	conn net.Conn
}

// Close detaches the directory from the Hub by closing the persistent IPC socket.
func (s *AttachSession) Close() error {
	if s == nil || s.conn == nil {
		return nil
	}
	return s.conn.Close()
}

// SpawnHubOptions configures auto-spawning a background `_hub` daemon when none is running.
type SpawnHubOptions struct {
	BinaryPath     string
	ConfigDir      string // custom base config-dir flag (optional)
	Profile        string
	ExtraArgs      []string
	ExtraEnv       []string
	StartupTimeout time.Duration
}

// QueryStatus fetches the live Hub status for configDir, or returns ErrHubOffline.
func QueryStatus(ctx context.Context, configDir string) (*Status, error) {
	msg, err := sendOnce(ctx, configDir, Request{Action: ActionStatus})
	if err != nil {
		return nil, err
	}
	if msg.Status == nil {
		return nil, errors.New("empty status response from hub")
	}
	return msg.Status, nil
}

// SendConfigPatch sends a live configuration update to the running Hub.
func SendConfigPatch(ctx context.Context, configDir string, patch ConfigPatch) (*Status, error) {
	msg, err := sendOnce(ctx, configDir, Request{
		Action:      ActionConfigPatch,
		ConfigPatch: &patch,
	})
	if err != nil {
		return nil, err
	}
	return msg.Status, nil
}

// SendRotateKeys asks the running Hub to rotate persisted Magic/Bearer/Approve keys.
func SendRotateKeys(ctx context.Context, configDir string) (*Status, error) {
	msg, err := sendOnce(ctx, configDir, Request{Action: ActionRotateKeys})
	if err != nil {
		return nil, err
	}
	return msg.Status, nil
}

// SendRevokeAll asks the running Hub to revoke all OAuth tokens.
func SendRevokeAll(ctx context.Context, configDir string) (*Status, error) {
	msg, err := sendOnce(ctx, configDir, Request{Action: ActionRevokeAll})
	if err != nil {
		return nil, err
	}
	return msg.Status, nil
}

// SendShutdown asks the running Hub to shut down gracefully.
func SendShutdown(ctx context.Context, configDir string) error {
	_, err := sendOnce(ctx, configDir, Request{Action: ActionShutdown})
	return err
}

// Attach connects to an already-running Hub and mounts req.Root for the lifetime of the connection.
func Attach(ctx context.Context, configDir string, req AttachRequest) (*AttachSession, error) {
	info, conn, err := dialLiveHub(ctx, configDir)
	if err != nil {
		return nil, err
	}

	ipcReq := Request{
		Token:  info.IPCToken,
		Action: ActionAttach,
		Attach: &req,
	}
	if err := writeJSONLine(conn, ipcReq); err != nil {
		_ = conn.Close()
		return nil, err
	}

	reader := bufio.NewReaderSize(conn, 64*1024)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	raw, err := readLineLimited(reader, maxIPCMessageBytes)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read attach response: %w", err)
	}

	var resp Message
	if err := json.Unmarshal(raw, &resp); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("decode attach response: %w", err)
	}
	if resp.Type == MsgTypeError {
		_ = conn.Close()
		return nil, errors.New(resp.Error)
	}
	if resp.Status == nil {
		_ = conn.Close()
		return nil, errors.New("hub attach response missing status")
	}

	events := make(chan Event, 128)
	done := make(chan error, 1)

	go func() {
		defer close(events)
		defer close(done)
		for {
			line, readErr := readLineLimited(reader, maxIPCMessageBytes)
			if readErr != nil {
				done <- readErr
				return
			}
			var m Message
			if uErr := json.Unmarshal(line, &m); uErr != nil {
				continue
			}
			if m.Type == MsgTypeEvent && m.Event != nil {
				select {
				case events <- *m.Event:
				default:
				}
			}
		}
	}()

	return &AttachSession{
		MountID: resp.MountID,
		Alias:   resp.Alias,
		Root:    resp.Root,
		Status:  *resp.Status,
		Events:  events,
		Done:    done,
		conn:    conn,
	}, nil
}

// EnsureHubAndAttach attaches to an existing Hub for resolvedConfigDir, or auto-spawns
// a detached background `_hub` process and waits until it accepts the attach.
func EnsureHubAndAttach(ctx context.Context, resolvedConfigDir string, attachReq AttachRequest, spawnOpts SpawnHubOptions) (*AttachSession, error) {
	sess, err := Attach(ctx, resolvedConfigDir, attachReq)
	if err == nil {
		return sess, nil
	}
	if !errors.Is(err, ErrHubOffline) {
		return nil, err
	}

	bin := strings.TrimSpace(spawnOpts.BinaryPath)
	if bin == "" {
		exe, exeErr := os.Executable()
		if exeErr != nil {
			return nil, fmt.Errorf("resolve executable: %w", exeErr)
		}
		bin = exe
	}

	args := []string{"_hub"}
	if strings.TrimSpace(spawnOpts.ConfigDir) != "" {
		args = append(args, "--config-dir", spawnOpts.ConfigDir)
	}
	if strings.TrimSpace(spawnOpts.Profile) != "" {
		args = append(args, "--profile", spawnOpts.Profile)
	}
	args = append(args, spawnOpts.ExtraArgs...)

	cmd := exec.Command(bin, args...)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if len(spawnOpts.ExtraEnv) > 0 {
		cmd.Env = append(os.Environ(), spawnOpts.ExtraEnv...)
	}
	configureDetachedProcess(cmd)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("spawn background hub: %w", err)
	}
	// Release child handle so it runs independently of this terminal.
	_ = cmd.Process.Release()

	timeout := spawnOpts.StartupTimeout
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		sess, err := Attach(ctx, resolvedConfigDir, attachReq)
		if err == nil {
			return sess, nil
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	return nil, fmt.Errorf("timed out waiting for profile hub to start: %w", lastErr)
}

func sendOnce(ctx context.Context, configDir string, req Request) (*Message, error) {
	info, conn, err := dialLiveHub(ctx, configDir)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	req.Token = info.IPCToken
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := writeJSONLine(conn, req); err != nil {
		return nil, err
	}
	reader := bufio.NewReaderSize(conn, 64*1024)
	line, err := readLineLimited(reader, maxIPCMessageBytes)
	if err != nil {
		return nil, err
	}
	var resp Message
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, fmt.Errorf("decode hub response: %w", err)
	}
	if resp.Type == MsgTypeError {
		return nil, errors.New(resp.Error)
	}
	return &resp, nil
}

func dialLiveHub(ctx context.Context, configDir string) (*lock.InstanceInfo, net.Conn, error) {
	info, live, err := lock.ReadLive(configDir)
	if err != nil || !live || info == nil || info.IPCNetwork == "" || info.IPCAddress == "" {
		return nil, nil, ErrHubOffline
	}
	var d net.Dialer
	dialCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, dialErr := d.DialContext(dialCtx, info.IPCNetwork, info.IPCAddress)
	if dialErr != nil {
		return nil, nil, ErrHubOffline
	}
	return info, conn, nil
}

func writeJSONLine(conn net.Conn, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = conn.Write(data)
	return err
}
