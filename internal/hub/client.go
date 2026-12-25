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
	"slices"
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
	status, err := sendOnce(ctx, configDir, Request{Action: ActionStatus})
	if err == nil && status == nil {
		return nil, errors.New("empty status response from hub")
	}
	return status, err
}

// SendConfigPatch sends a live configuration update to the running Hub.
func SendConfigPatch(ctx context.Context, configDir string, patch ConfigPatch) (*Status, error) {
	return sendOnce(ctx, configDir, Request{
		Action:      ActionConfigPatch,
		ConfigPatch: &patch,
	})
}

// SendRotateKeys asks the running Hub to rotate persisted Magic/Bearer/Approve keys.
func SendRotateKeys(ctx context.Context, configDir string) (*Status, error) {
	return sendOnce(ctx, configDir, Request{Action: ActionRotateKeys})
}

// SendRevokeAll asks the running Hub to revoke all OAuth tokens.
func SendRevokeAll(ctx context.Context, configDir string) (*Status, error) {
	return sendOnce(ctx, configDir, Request{Action: ActionRevokeAll})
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
	if err := writeIPCMessage(conn, ipcReq); err != nil {
		_ = conn.Close()
		return nil, err
	}

	reader := bufio.NewReaderSize(conn, 64*1024)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	raw, err := readLineLimited(reader)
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
			line, readErr := readLineLimited(reader)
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

	// A Hub that needs longer goes on, so that the next `up` finds it.
	_, _, err = startHub(ctx, resolvedConfigDir, spawnOpts, true, func() (*Status, error) {
		if sess, err = Attach(ctx, resolvedConfigDir, attachReq); err != nil {
			return nil, err
		}
		return &sess.Status, nil
	})
	if err != nil {
		return nil, err
	}
	return sess, nil
}

// StartDetached starts a background Hub without attaching a directory, and waits until
// it answers. It returns the running Hub's status if another process started it first, and
// own is false then. The process that it starts survives only as the Hub that answers.
func StartDetached(ctx context.Context, resolvedConfigDir string, spawnOpts SpawnHubOptions) (st *Status, own bool, err error) {
	ask := func() (*Status, error) { return QueryStatus(ctx, resolvedConfigDir) }
	if st, err := ask(); err == nil {
		return st, false, nil
	}
	return startHub(ctx, resolvedConfigDir, spawnOpts, false, ask)
}

// startHub starts a Hub and asks until one answers, or until its own stops with a reason.
// With patient, its own Hub goes on after the timeout or the end of ctx.
func startHub(ctx context.Context, configDir string, opts SpawnHubOptions, patient bool, ask func() (*Status, error)) (st *Status, own bool, err error) {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, false, fmt.Errorf("create config directory: %w", err)
	}
	reason, err := os.CreateTemp(configDir, ".hub-start-*.txt")
	if err != nil {
		return nil, false, fmt.Errorf("create startup error file: %w", err)
	}
	defer func() { _ = os.Remove(reason.Name()) }()
	if err := reason.Close(); err != nil {
		return nil, false, err
	}

	opts.ExtraArgs = append(slices.Clone(opts.ExtraArgs), "--start-error-file", reason.Name())
	timeout := time.After(opts.startupTimeout())
	for {
		child, err := spawnChild(ctx, opts)
		if err != nil {
			return nil, false, err
		}
		giveUp := func(err error) (*Status, bool, error) {
			if !patient {
				child.kill()
			}
			return nil, false, err
		}
		lastErr := ErrHubOffline
		for stopped := false; !stopped; {
			select {
			case <-ctx.Done():
				return giveUp(ctx.Err())
			case <-timeout:
				return giveUp(fmt.Errorf("timed out waiting for profile hub to start: %w", lastErr))
			case <-child.exited:
				stopped = true
			case <-time.After(50 * time.Millisecond):
			}
			if st, lastErr = ask(); lastErr == nil {
				own := st.PID == child.pid
				if !own {
					// It would become a Hub that nobody asked for if the other one stops
					// before it looks at the lock.
					child.kill()
				}
				return st, own, nil
			}
		}
		text, _ := os.ReadFile(reason.Name())
		if len(text) == 0 {
			return nil, false, errors.New("the hub stopped during startup")
		}
		// lock.ReadLive holds the profile lock for a moment, so a status query from any
		// process can make a new Hub stop with this error. Start it again.
		if string(text) != lock.ErrAlreadyRunning.Error() {
			return nil, false, errors.New(string(text))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// child is a started Hub process. A caller can live for days, so it collects its children.
type child struct {
	pid    int
	kill   func() // returns when the process is gone
	exited <-chan struct{}
}

func spawnChild(ctx context.Context, opts SpawnHubOptions) (*child, error) {
	cmd, err := spawnHub(ctx, opts)
	if err != nil {
		return nil, err
	}
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		_ = cmd.Wait()
	}()
	return &child{
		pid:    cmd.Process.Pid,
		exited: exited,
		kill: func() {
			_ = cmd.Process.Kill()
			<-exited
		},
	}, nil
}

// maxStartError bounds the reason that a Hub reports for a failed start.
const maxStartError = 4 << 10

// ReportStartError writes the reason for a failed start where startHub reads it. The file is
// gone if nobody waits any longer.
func ReportStartError(path string, cause error) error {
	text := cause.Error()
	if len(text) > maxStartError {
		text = strings.ToValidUTF8(text[:maxStartError], "")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}

func (o SpawnHubOptions) startupTimeout() time.Duration {
	if o.StartupTimeout > 0 {
		return o.StartupTimeout
	}
	return 8 * time.Second
}

// spawnHub starts the hidden `_hub` command, detached from this terminal.
func spawnHub(ctx context.Context, opts SpawnHubOptions) (*exec.Cmd, error) {
	bin := strings.TrimSpace(opts.BinaryPath)
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve executable: %w", err)
		}
		bin = exe
	}

	args := []string{"_hub"}
	if strings.TrimSpace(opts.ConfigDir) != "" {
		args = append(args, "--config-dir", opts.ConfigDir)
	}
	if strings.TrimSpace(opts.Profile) != "" {
		args = append(args, "--profile", opts.Profile)
	}
	args = append(args, opts.ExtraArgs...)

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), bin, args...)
	if len(opts.ExtraEnv) > 0 {
		cmd.Env = append(os.Environ(), opts.ExtraEnv...)
	}
	configureDetachedProcess(cmd)
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("spawn background hub: %w", err)
	}
	return cmd, nil
}

const (
	replyTimeout    = 5 * time.Second
	settingsTimeout = 15 * time.Second // the Hub also opens and closes folders
)

func sendOnce(ctx context.Context, configDir string, req Request) (*Status, error) {
	info, conn, err := dialLiveHub(ctx, configDir)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	req.Token = info.IPCToken
	limit := replyTimeout
	if req.ConfigPatch != nil && len(req.ConfigPatch.Settings) > 0 {
		limit = settingsTimeout
	}
	deadline := time.Now().Add(limit)
	if earlier, ok := ctx.Deadline(); ok && earlier.Before(deadline) {
		deadline = earlier
	}
	_ = conn.SetDeadline(deadline)
	if err := writeIPCMessage(conn, req); err != nil {
		return nil, err
	}
	reader := bufio.NewReaderSize(conn, 64*1024)
	line, err := readLineLimited(reader)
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
	return resp.Status, nil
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
