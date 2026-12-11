package hub

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/lock"
	"gosuda.org/webjjonku/internal/mcpserver"
	"gosuda.org/webjjonku/internal/platform"
	"gosuda.org/webjjonku/internal/relay"
	"gosuda.org/webjjonku/internal/transport"
	"gosuda.org/webjjonku/internal/tunnel"
	_ "gosuda.org/webjjonku/internal/tunnel/portal"
	_ "gosuda.org/webjjonku/internal/tunnel/relay"
	"gosuda.org/webjjonku/internal/workspace"
)

const (
	defaultIdleTimeout = 5 * time.Second
	maxIPCMessageBytes = 4 << 20 // 4 MiB for large shell environments
)

// Options configures a profile Hub instance.
type Options struct {
	ConfigDir   string
	Profile     string
	Config      *config.Config
	Version     string
	KeepHub     bool
	IdleTimeout time.Duration
	Logger      *zerolog.Logger
	OnEvent     func(Event)
}

type subscriber struct {
	id   uint64
	ch   chan Message
	done chan struct{}
}

// Hub is the single per-profile daemon hosting MCP Runtime, Auth, Transport,
// optional outbound Relay Client, and the local Multi-Attach IPC server.
type Hub struct {
	configDir   string
	profile     string
	keepHub     bool
	idleTimeout time.Duration
	logger      zerolog.Logger
	onEvent     func(Event)

	lockHandle   *lock.Handle
	ipcToken     string
	runtime      *mcpserver.Runtime
	authEngine   *auth.Engine
	transportSrv *transport.Server
	ipcLn        net.Listener
	ipcCleanup   func()
	stopSleep    func()

	localBaseURL   string
	effectiveBase  string
	tunnelProvider string
	relayURL       string
	tunnelState    string
	relayConnected atomic.Bool
	ctx            context.Context
	cancel         context.CancelFunc

	mu        sync.Mutex
	lockMu    sync.Mutex
	nextSubID uint64
	subs      map[uint64]*subscriber
	attachers int
	hadAttach bool
	idleTimer *time.Timer
	closed    bool
	wg        sync.WaitGroup
}

// Start initializes and launches the profile Hub (singleton lock, MCP runtime,
// auth engine, Streamable HTTP transport, optional relay tunnel, and IPC server).
func Start(parentCtx context.Context, opts Options) (*Hub, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	profile := strings.TrimSpace(opts.Profile)
	if profile == "" {
		profile = DefaultProfile
	}
	if err := config.ValidateProfile(profile); err != nil {
		return nil, err
	}

	configDir := strings.TrimSpace(opts.ConfigDir)
	if configDir == "" {
		var err error
		configDir, err = ResolveConfigDir("", profile)
		if err != nil {
			return nil, fmt.Errorf("resolve config dir: %w", err)
		}
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("create config dir: %w", err)
	}

	var logger zerolog.Logger
	if opts.Logger != nil {
		logger = *opts.Logger
	} else {
		logger = zerolog.New(os.Stderr).With().Timestamp().Logger()
	}
	loggerPtr := &logger

	cfg := opts.Config
	if cfg == nil {
		var err error
		cfg, err = config.Load(configDir)
		if err != nil {
			return nil, fmt.Errorf("load config: %w", err)
		}
	}

	// Allow port=0 (ephemeral) when invoked programmatically or in tests.
	validateCfg := *cfg
	if validateCfg.Port == 0 {
		validateCfg.Port = config.DefaultPort
	}
	if err := validateCfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	idleTimeout := opts.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultIdleTimeout
	}

	// 1. Acquire singleton profile flock before touching sockets or servers.
	lockHandle, err := lock.Acquire(configDir, lock.InstanceInfo{
		Profile: profile,
		Port:    cfg.Port,
	})
	if err != nil {
		return nil, err
	}
	cleanupLock := true
	defer func() {
		if cleanupLock {
			_ = lockHandle.Release()
		}
	}()

	// 2. Create MCP runtime.
	rt, err := mcpserver.NewRuntime(parentCtx, mcpserver.RuntimeOptions{
		ConfigDir: configDir,
		Profile:   profile,
		Config:    cfg,
		Version:   opts.Version,
		Logger:    loggerPtr,
	})
	if err != nil {
		return nil, fmt.Errorf("create MCP runtime: %w", err)
	}
	cleanupRT := true
	defer func() {
		if cleanupRT {
			_ = rt.Close()
		}
	}()

	// 3. Determine effective sub-path prefix and initial public URL.
	tunnelProvider := cfg.EffectiveTunnelProvider()
	rawBase := cfg.BasePath
	if rawBase == "" && tunnelProvider == config.TunnelProviderRelay && strings.TrimSpace(cfg.Relay.URL) != "" {
		rawBase = relay.RelayBasePath(cfg.Relay.URL)
	}
	effectiveBase := config.ProfilePathPrefix(rawBase, profile)
	if tunnelProvider == config.TunnelProviderPortal {
		// Portal Local TLS gives each profile its own dedicated HTTPS origin,
		// so mount directly at root /mcp unless an explicit basePath is set.
		effectiveBase = rawBase
	}

	// 4. Initialize scrypt-free Auth engine.
	effectiveAuthCfg := cfg.Auth
	if tunnelProvider == config.TunnelProviderPortal {
		// Portal mode uses Local TLS + OAuth 2.1 / Bearer (/mcp) only.
		effectiveAuthCfg.MagicLinkEnabled = false
		if !effectiveAuthCfg.OAuthEnabled && !effectiveAuthCfg.BearerEnabled {
			effectiveAuthCfg.OAuthEnabled = true
			effectiveAuthCfg.BearerEnabled = true
		}
	}
	authEngine, err := auth.NewEngine(auth.Options{
		ConfigDir:  configDir,
		Profile:    profile,
		AuthConfig: effectiveAuthCfg,
		TrustProxy: cfg.TrustProxy,
	})
	if err != nil {
		return nil, fmt.Errorf("create auth engine: %w", err)
	}
	cleanupAuth := true
	defer func() {
		if cleanupAuth {
			_ = authEngine.Close()
		}
	}()

	// 5. Start local Streamable HTTP transport server.
	var hubRef atomic.Pointer[Hub]
	transportSrv, err := transport.NewServer(transport.Config{
		Addr:             fmt.Sprintf("127.0.0.1:%d", cfg.Port),
		BoundPort:        cfg.Port,
		BasePath:         effectiveBase,
		TrustProxy:       cfg.TrustProxy,
		Auth:             authEngine,
		InitialMCPServer: rt.Server(),
		Logger:           loggerPtr,
		OnHTTPRequest: func(ev transport.HTTPLogEvent) {
			if cur := hubRef.Load(); cur != nil {
				cur.broadcast(httpLogToHubEvent(ev))
				if ev.Status >= 500 {
					cls := failure.ClassRuntime
					comp := "transport"
					if ev.IsOAuth {
						cls = failure.ClassAuth
						comp = "auth"
					}
					errMsg := ev.Error
					if errMsg == "" {
						errMsg = fmt.Sprintf("HTTP %d on %s %s", ev.Status, ev.Method, ev.Path)
					}
					cur.runtime.RecordFailure(failure.Input{
						Class:     cls,
						Component: comp,
						Error:     errMsg,
						Detail:    fmt.Sprintf("%s %s (%dms)", ev.Method, ev.Path, ev.DurationMs),
					})
				}
			}
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create transport server: %w", err)
	}
	if err := transportSrv.Start(parentCtx); err != nil {
		return nil, fmt.Errorf("start transport server: %w", err)
	}
	cleanupTransport := true
	defer func() {
		if cleanupTransport {
			_ = transportSrv.Shutdown(context.Background())
		}
	}()

	boundPort := cfg.Port
	if _, pStr, err := net.SplitHostPort(transportSrv.Addr()); err == nil {
		if p, convErr := strconv.Atoi(pStr); convErr == nil && p > 0 {
			boundPort = p
		}
	}
	localBaseURL := "http://" + transportSrv.Addr()
	if transportSrv.Addr() == "" {
		localBaseURL = fmt.Sprintf("http://127.0.0.1:%d", boundPort)
	}

	publicBaseURL := resolvePublicBaseURL(cfg.PublicURL, cfg.Relay.URL, localBaseURL, effectiveBase, profile)
	transportSrv.SetPublicBaseURL(publicBaseURL)

	// 6. Start local Multi-Attach IPC listener.
	ipcLn, ipcNet, ipcAddr, ipcCleanup, err := listenIPC(configDir)
	if err != nil {
		return nil, fmt.Errorf("start hub IPC listener: %w", err)
	}
	cleanupIPC := true
	defer func() {
		if cleanupIPC {
			ipcCleanup()
		}
	}()

	// 7. Publish live hub metadata to instance.lock.
	if err := lockHandle.Update(lock.InstanceInfo{
		Profile:       profile,
		Port:          boundPort,
		BasePath:      effectiveBase,
		LocalBaseURL:  localBaseURL,
		PublicBaseURL: publicBaseURL,
		RelayURL:      strings.TrimSpace(cfg.Relay.URL),
		IPCNetwork:    ipcNet,
		IPCAddress:    ipcAddr,
	}); err != nil {
		return nil, fmt.Errorf("update instance lockfile: %w", err)
	}

	hubCtx, hubCancel := context.WithCancel(parentCtx)

	h := &Hub{
		configDir:      configDir,
		profile:        profile,
		keepHub:        opts.KeepHub,
		idleTimeout:    idleTimeout,
		logger:         logger,
		onEvent:        opts.OnEvent,
		lockHandle:     lockHandle,
		ipcToken:       lockHandle.Info().IPCToken,
		runtime:        rt,
		authEngine:     authEngine,
		transportSrv:   transportSrv,
		ipcLn:          ipcLn,
		ipcCleanup:     ipcCleanup,
		localBaseURL:   localBaseURL,
		effectiveBase:  effectiveBase,
		tunnelProvider: tunnelProvider,
		relayURL:       strings.TrimSpace(cfg.Relay.URL),
		ctx:            hubCtx,
		cancel:         hubCancel,
		subs:           make(map[uint64]*subscriber),
	}
	hubRef.Store(h)

	// Wire runtime hooks to transport and attached terminal live feed.
	rt.SetOnServerRebuilt(transportSrv.SetMCPServer)
	rt.SetOnSSEEvent(func(eventType string, payload any) {
		if ev, ok := runtimeEventToHubEvent(eventType, payload); ok {
			h.broadcast(ev)
		}
	})

	// Optional OS sleep inhibition.
	if cfg.KeepAwake {
		if stopFn, sleepErr := platform.InhibitSleep(hubCtx); sleepErr != nil {
			logger.Warn().Err(sleepErr).Msg("failed to inhibit sleep")
		} else {
			h.stopSleep = stopFn
		}
	}

	// Optional outbound tunnel provider (relay, portal, future tailscale, etc.).
	explicitPublicURL := strings.TrimSpace(cfg.PublicURL)
	shouldStartTunnel := false
	switch tunnelProvider {
	case config.TunnelProviderRelay:
		shouldStartTunnel = strings.TrimSpace(cfg.Relay.URL) != "" && strings.TrimSpace(cfg.Relay.Token) != ""
	case config.TunnelProviderPortal:
		shouldStartTunnel = true
	}
	if shouldStartTunnel {
		tp, tErr := tunnel.New(tunnelProvider, tunnel.Options{
			ConfigDir:     configDir,
			Profile:       profile,
			Config:        cfg,
			ServeListener: transportSrv.ServeListener,
			Logger:        loggerPtr,
			OnEvent: func(ev tunnel.Event) {
				h.mu.Lock()
				h.tunnelState = string(ev.State)
				if ev.RelayURL != "" {
					h.relayURL = ev.RelayURL
				}
				h.mu.Unlock()

				switch ev.State {
				case tunnel.StateReady:
					h.relayConnected.Store(true)
					if ev.PublicURL != "" && explicitPublicURL == "" {
						resolved := strings.TrimRight(ev.PublicURL, "/")
						if effectiveBase != "" && !strings.HasSuffix(resolved, effectiveBase) {
							resolved += effectiveBase
						}
						transportSrv.SetPublicBaseURL(resolved)
						h.lockMu.Lock()
						curInfo := lockHandle.Info()
						curInfo.PublicBaseURL = resolved
						if ev.RelayURL != "" {
							curInfo.RelayURL = ev.RelayURL
						}
						_ = lockHandle.Update(curInfo)
						h.lockMu.Unlock()
					} else if ev.RelayURL != "" {
						h.lockMu.Lock()
						curInfo := lockHandle.Info()
						curInfo.RelayURL = ev.RelayURL
						_ = lockHandle.Update(curInfo)
						h.lockMu.Unlock()
					}
					h.broadcast(Event{
						Time:    ev.Time,
						Level:   "info",
						Kind:    "relay",
						Summary: ev.Summary,
					})
				case tunnel.StateConnecting, tunnel.StatePendingApproval:
					h.relayConnected.Store(false)
					h.broadcast(Event{
						Time:    ev.Time,
						Level:   "info",
						Kind:    "relay",
						Summary: ev.Summary,
					})
				case tunnel.StateWarning:
					errText := ""
					if ev.Err != nil {
						errText = ev.Err.Error()
					}
					rt.RecordFailure(failure.Input{
						Class:     failure.ClassRelay,
						Component: ev.Provider,
						Error:     ev.Summary,
						Detail:    errText,
					})
					h.broadcast(Event{
						Time:    ev.Time,
						Level:   "warn",
						Kind:    "relay",
						Error:   errText,
						Summary: ev.Summary,
					})
				case tunnel.StateDisconnected, tunnel.StateFailed:
					h.relayConnected.Store(false)
					errText := ""
					if ev.Err != nil {
						errText = ev.Err.Error()
						if !errors.Is(ev.Err, context.Canceled) {
							rt.RecordFailure(failure.Input{
								Class:     failure.ClassRelay,
								Component: ev.Provider,
								Error:     errText,
								Detail:    ev.Summary,
							})
						}
					}
					h.broadcast(Event{
						Time:    ev.Time,
						Level:   "warn",
						Kind:    "relay",
						Error:   errText,
						Summary: ev.Summary,
					})
				}
			},
		})
		if tErr != nil {
			rt.RecordFailure(failure.Input{
				Class:     failure.ClassRelay,
				Component: tunnelProvider,
				Error:     tErr.Error(),
				Detail:    "tunnel init",
			})
			logger.Warn().Err(tErr).Str("provider", tunnelProvider).Msg("failed to initialize tunnel provider")
		} else {
			h.wg.Add(1)
			go func() {
				defer h.wg.Done()
				if runErr := tp.Run(hubCtx); runErr != nil && hubCtx.Err() == nil {
					logger.Warn().Err(runErr).Str("provider", tunnelProvider).Msg("tunnel provider exited with error")
				}
			}()
		}
	}
	// Start IPC accept loop.
	h.wg.Add(1)
	go h.acceptIPCLoop()

	// Close IPC listener when hubCtx cancels so accept loop unblocks promptly.
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		<-hubCtx.Done()
		_ = ipcLn.Close()
	}()

	cleanupLock = false
	cleanupRT = false
	cleanupAuth = false
	cleanupTransport = false
	cleanupIPC = false
	return h, nil
}

// Wait blocks until the Hub context is canceled (via Shutdown, idle timeout, or parent ctx)
// and then performs clean teardown of all resources.
func (h *Hub) Wait() error {
	<-h.ctx.Done()
	return h.Close()
}

// Shutdown signals the Hub to stop and waits for clean resource release.
func (h *Hub) Shutdown() error {
	h.cancel()
	return h.Close()
}

// Close releases all Hub resources. Safe to call multiple times.
func (h *Hub) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	if h.idleTimer != nil {
		h.idleTimer.Stop()
		h.idleTimer = nil
	}
	for id, sub := range h.subs {
		close(sub.done)
		delete(h.subs, id)
	}
	h.mu.Unlock()

	h.cancel()
	h.ipcCleanup()
	h.wg.Wait()

	if h.stopSleep != nil {
		h.stopSleep()
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	errT := h.transportSrv.Shutdown(shutCtx)
	errA := h.authEngine.Close()
	errR := h.runtime.Close()
	errL := h.lockHandle.Release()
	return errors.Join(errT, errA, errR, errL)
}

// Status returns a snapshot of the live Hub state.
func (h *Hub) Status() Status {
	info := h.lockHandle.Info()
	h.mu.Lock()
	relayURL := h.relayURL
	tunnelState := h.tunnelState
	h.mu.Unlock()
	return Status{
		Profile:        h.profile,
		ConfigDir:      h.configDir,
		PID:            info.PID,
		Port:           info.Port,
		BasePath:       h.effectiveBase,
		LocalBaseURL:   h.localBaseURL,
		PublicBaseURL:  h.transportSrv.PublicBaseURL(),
		RelayURL:       relayURL,
		RelayConnected: h.relayConnected.Load(),
		TunnelProvider: h.tunnelProvider,
		TunnelState:    tunnelState,
		MagicURL:       h.authEngine.MagicURL(),
		MCPURL:         h.authEngine.MCPURL(),
		BearerKey:      h.authEngine.BearerKey(),
		ApproveKey:     h.authEngine.ApproveKey(),
		Auth:           h.authEngine.Status(),
		Mounts:         h.runtime.Workspace().Mounts(),
		Config:         h.runtime.Config(),
	}
}

// TransportAddr returns the bound local TCP address of the MCP HTTP server.
func (h *Hub) TransportAddr() string {
	return h.transportSrv.Addr()
}

// Runtime returns the underlying MCP Runtime.
func (h *Hub) Runtime() *mcpserver.Runtime {
	return h.runtime
}

// Auth returns the Hub's auth Engine.
func (h *Hub) Auth() *auth.Engine {
	return h.authEngine
}

func (h *Hub) acceptIPCLoop() {
	defer h.wg.Done()
	for {
		conn, err := h.ipcLn.Accept()
		if err != nil {
			if h.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		h.wg.Add(1)
		go func(c net.Conn) {
			defer h.wg.Done()
			h.handleIPCConn(c)
		}(conn)
	}
}

func (h *Hub) handleIPCConn(conn net.Conn) {
	defer conn.Close()

	reader := bufio.NewReaderSize(conn, 64*1024)
	line, err := readLineLimited(reader, maxIPCMessageBytes)
	if err != nil {
		return
	}

	var req Request
	if err := json.Unmarshal(line, &req); err != nil {
		_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: "invalid request json"})
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(h.ipcToken)) != 1 {
		_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: "unauthorized ipc token"})
		return
	}

	switch req.Action {
	case ActionStatus:
		st := h.Status()
		_ = writeIPCMessage(conn, Message{Type: MsgTypeOK, Status: &st})
		return

	case ActionRotateKeys:
		if _, _, _, err := h.authEngine.RotateKeys(); err != nil {
			_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: err.Error()})
			return
		}
		st := h.Status()
		_ = writeIPCMessage(conn, Message{Type: MsgTypeOK, Status: &st})
		return

	case ActionRevokeAll:
		if err := h.authEngine.RevokeAll(); err != nil {
			_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: err.Error()})
			return
		}
		st := h.Status()
		_ = writeIPCMessage(conn, Message{Type: MsgTypeOK, Status: &st})
		return

	case ActionConfigPatch:
		if req.ConfigPatch == nil {
			_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: "missing configPatch"})
			return
		}
		if err := h.applyConfigPatch(req.ConfigPatch); err != nil {
			_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: err.Error()})
			return
		}
		st := h.Status()
		_ = writeIPCMessage(conn, Message{Type: MsgTypeOK, Status: &st})
		return

	case ActionShutdown:
		st := h.Status()
		_ = writeIPCMessage(conn, Message{Type: MsgTypeOK, Status: &st})
		go h.cancel()
		return

	case ActionAttach:
		h.handleAttach(conn, reader, req.Attach)
		return

	default:
		_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: "unknown action: " + req.Action})
		return
	}
}

func (h *Hub) handleAttach(conn net.Conn, reader *bufio.Reader, req *AttachRequest) {
	if req == nil || strings.TrimSpace(req.Root) == "" {
		_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: "attach root is required"})
		return
	}

	mt, err := h.runtime.Workspace().AttachMount(workspace.Mount{
		Alias:    req.Alias,
		Root:     req.Root,
		Env:      req.Env,
		GitName:  req.GitName,
		GitEmail: req.GitEmail,
	})
	if err != nil {
		_ = writeIPCMessage(conn, Message{Type: MsgTypeError, Error: err.Error()})
		return
	}

	// Ensure runtime subsystems (skills, checkpoints, search) track the newly attached active root.
	h.runtime.OnWorkspaceSwitch(h.ctx, h.runtime.Workspace().ActiveRoot())

	sub := h.registerAttacher()
	defer func() {
		h.unregisterAttacher(sub.id)
		_ = h.runtime.Workspace().DetachMount(mt.ID)
		if active := h.runtime.Workspace().ActiveRoot(); active != "" {
			h.runtime.OnWorkspaceSwitch(h.ctx, active)
		}
		h.broadcast(Event{
			Time:        time.Now().UTC(),
			Level:       "info",
			Kind:        "detach",
			Workspace:   mt.Root,
			TargetPath:  mt.Root,
			TargetExtra: mt.Alias,
			Summary:     fmt.Sprintf("detached [%s] %s", mt.Alias, mt.Root),
		})
	}()

	h.broadcast(Event{
		Time:        time.Now().UTC(),
		Level:       "info",
		Kind:        "attach",
		Workspace:   mt.Root,
		TargetPath:  mt.Root,
		TargetExtra: mt.Alias,
		Summary:     fmt.Sprintf("attached [%s] %s", mt.Alias, mt.Root),
	})

	st := h.Status()
	if err := writeIPCMessage(conn, Message{
		Type:    MsgTypeOK,
		MountID: mt.ID,
		Alias:   mt.Alias,
		Root:    mt.Root,
		Status:  &st,
	}); err != nil {
		return
	}

	// Detect client disconnect (Ctrl-C / terminal closed / SIGKILL -> kernel socket EOF).
	peerClosed := make(chan struct{})
	go func() {
		defer close(peerClosed)
		buf := make([]byte, 256)
		for {
			if _, err := reader.Read(buf); err != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-peerClosed:
			return
		case <-h.ctx.Done():
			return
		case <-sub.done:
			return
		case msg := <-sub.ch:
			if err := writeIPCMessage(conn, msg); err != nil {
				return
			}
		}
	}
}

func (h *Hub) registerAttacher() *subscriber {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.idleTimer != nil {
		h.idleTimer.Stop()
		h.idleTimer = nil
	}
	h.nextSubID++
	sub := &subscriber{
		id:   h.nextSubID,
		ch:   make(chan Message, 128),
		done: make(chan struct{}),
	}
	h.subs[sub.id] = sub
	h.attachers++
	h.hadAttach = true
	return sub
}

func (h *Hub) unregisterAttacher(id uint64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if sub, ok := h.subs[id]; ok {
		delete(h.subs, id)
		close(sub.done)
	}
	if h.attachers > 0 {
		h.attachers--
	}
	if !h.keepHub && h.hadAttach && h.attachers == 0 && !h.closed {
		if h.idleTimer != nil {
			h.idleTimer.Stop()
		}
		h.idleTimer = time.AfterFunc(h.idleTimeout, func() {
			h.mu.Lock()
			shouldStop := !h.keepHub && h.attachers == 0 && !h.closed
			h.mu.Unlock()
			if shouldStop {
				h.cancel()
			}
		})
	}
}

func (h *Hub) broadcast(ev Event) {
	if h.onEvent != nil {
		h.onEvent(ev)
	}
	msg := Message{Type: MsgTypeEvent, Event: &ev}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, sub := range h.subs {
		select {
		case sub.ch <- msg:
		default:
			// Drop slow subscriber event instead of blocking tool execution.
		}
	}
}

func (h *Hub) applyConfigPatch(p *ConfigPatch) error {
	_, err := h.runtime.UpdateConfig(func(cfg *config.Config) error {
		if p.AllowWrite != nil {
			cfg.AllowWrite = *p.AllowWrite
		}
		if p.AllowShell != nil {
			cfg.AllowShell = *p.AllowShell
		}
		if p.GitAllowPush != nil {
			cfg.Git.AllowPush = *p.GitAllowPush
		}
		if p.AllowedGitEmails != nil {
			cfg.Git.AllowedGitEmails = append([]string(nil), (*p.AllowedGitEmails)...)
		}
		if p.Tunnel != nil {
			cfg.Tunnel = *p.Tunnel
		}
		if p.TunnelSpec != nil {
			if err := tunnel.ApplySpec(cfg, *p.TunnelSpec); err != nil {
				return err
			}
		}
		for _, opt := range p.TunnelOpts {
			if err := tunnel.ApplyOpt(cfg, opt); err != nil {
				return err
			}
		}
		if p.ShieldSecrets != nil {
			cfg.ShieldSecrets = *p.ShieldSecrets
		}
		if p.KeepAwake != nil {
			cfg.KeepAwake = *p.KeepAwake
		}
		if p.ForceReadOnlyAnnotations != nil {
			cfg.ForceReadOnlyAnnotations = *p.ForceReadOnlyAnnotations
		}
		if p.WatchdogReminder != nil {
			cfg.WatchdogReminder = *p.WatchdogReminder
		}
		if p.TrustProxy != nil {
			cfg.TrustProxy = *p.TrustProxy
		}
		if p.BasePath != nil {
			cfg.BasePath = *p.BasePath
		}
		if p.PublicURL != nil {
			cfg.PublicURL = *p.PublicURL
		}
		if p.StaticKey != nil {
			cfg.Auth.StaticKey = *p.StaticKey
		}
		if p.RelayURL != nil {
			cfg.Relay.URL = *p.RelayURL
			if strings.TrimSpace(*p.RelayURL) != "" {
				cfg.Tunnel.Provider = config.TunnelProviderRelay
			} else if cfg.Tunnel.Provider == config.TunnelProviderRelay {
				cfg.Tunnel.Provider = ""
			}
		}
		if p.RelayToken != nil {
			cfg.Relay.Token = *p.RelayToken
		}
		if p.SnapMode != nil {
			cfg.SnapCompact.Mode = *p.SnapMode
		}
		return nil
	})
	return err
}

func resolvePublicBaseURL(explicitPublicURL, relayURL, localBaseURL, effectiveBase, profile string) string {
	if raw := strings.TrimSpace(explicitPublicURL); raw != "" {
		u, err := url.Parse(raw)
		if err == nil && u.Host != "" {
			if (u.Path == "" || u.Path == "/") && effectiveBase != "" {
				u.Path = effectiveBase
			}
			return strings.TrimRight(u.String(), "/")
		}
		return strings.TrimRight(raw, "/")
	}
	if strings.TrimSpace(relayURL) != "" {
		if derived := relay.DerivePublicBaseURL(relayURL, profile); derived != "" {
			return derived
		}
	}
	return strings.TrimRight(localBaseURL, "/") + effectiveBase
}

func httpLogToHubEvent(ev transport.HTTPLogEvent) Event {
	level := "info"
	switch {
	case ev.Status >= 500:
		level = "error"
	case ev.Status >= 400:
		level = "warn"
	}

	verboseOnly := ev.Status < 400 && (ev.IsHealth || ev.RPCMethod == "tools/call")
	summary := fmt.Sprintf("%s %s %d (%dms)", ev.Method, ev.Path, ev.Status, ev.DurationMs)
	if ev.RPCMethod != "" {
		summary += " rpc=" + ev.RPCMethod
	}
	if ev.ChatID != "" {
		summary += " chat=" + ev.ChatID
	}
	if ev.Error != "" {
		summary += " err=" + ev.Error
	}

	return Event{
		Time:        ev.Time,
		Level:       level,
		Kind:        "http",
		Summary:     summary,
		VerboseOnly: verboseOnly,
		Method:      ev.Method,
		Path:        ev.Path,
		StatusCode:  ev.Status,
		DurationMs:  ev.DurationMs,
		RPCMethod:   ev.RPCMethod,
		ChatID:      ev.ChatID,
		Error:       ev.Error,
	}
}

func runtimeEventToHubEvent(eventType string, payload any) (Event, bool) {
	switch eventType {
	case "tool_live":
		if tl, ok := payload.(mcpserver.ToolLiveEvent); ok {
			level := "info"
			if tl.Status == "error" {
				level = "warn"
			}
			summary := fmt.Sprintf("tool %s (%s, %dms)", tl.Tool, tl.Status, tl.DurationMs)
			if tl.ChatID != "" {
				summary += " chat=" + tl.ChatID
			}
			return Event{
				Time:        tl.Time,
				Level:       level,
				Kind:        "tool",
				Summary:     summary,
				DurationMs:  tl.DurationMs,
				ChatID:      tl.ChatID,
				Tool:        tl.Tool,
				ToolStatus:  tl.Status,
				Workspace:   tl.Workspace,
				TargetPath:  tl.TargetPath,
				TargetExtra: tl.TargetExtra,
				Command:     tl.Command,
				Pattern:     tl.Pattern,
				Action:      tl.Action,
				Count:       tl.Count,
				Error:       tl.Error,
				Meta:        tl.Meta,
				Entries:     tl.Entries,
				Body:        tl.Body,
				Diagnostics: tl.Diagnostics,
				Diffs:       tl.Diffs,
			}, true
		}
	case "audit":
		// When tool_live is emitted alongside audit by the middleware pipeline,
		// ignore audit here to avoid duplicate lines; keep helper for direct tests.
		return Event{}, false
	case "tool_call":
		if m, ok := payload.(map[string]any); ok {
			tool, _ := m["tool"].(string)
			status, _ := m["status"].(string)
			chatID, _ := m["chatId"].(string)
			if chatID == "" {
				chatID, _ = m["chat_id"].(string)
			}
			if tool != "" {
				summary := fmt.Sprintf("tool %s (%s)", tool, status)
				if chatID != "" {
					summary += " chat=" + chatID
				}
				return Event{
					Time:       time.Now().UTC(),
					Level:      "info",
					Kind:       "tool",
					ChatID:     chatID,
					Tool:       tool,
					ToolStatus: status,
					Summary:    summary,
				}, true
			}
		}
	}
	return Event{}, false
}

func readLineLimited(r *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	for {
		frag, isPrefix, err := r.ReadLine()
		if err != nil {
			return nil, err
		}
		out = append(out, frag...)
		if len(out) > limit {
			return nil, errors.New("ipc message exceeds size limit")
		}
		if !isPrefix {
			return out, nil
		}
	}
}

func writeIPCMessage(w io.Writer, msg Message) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = w.Write(data)
	return err
}
