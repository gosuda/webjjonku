package hub

import (
	"context"
	"errors"
	"fmt"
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

	// Acquire singleton profile flock before touching sockets or servers.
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

	rt.SetOnServerRebuilt(transportSrv.SetMCPServer)
	rt.SetOnSSEEvent(func(eventType string, payload any) {
		if ev, ok := runtimeEventToHubEvent(eventType, payload); ok {
			h.broadcast(ev)
		}
	})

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
				case tunnel.StateConnecting, tunnel.StatePendingApproval, tunnel.StateDisconnected, tunnel.StateFailed:
					h.relayConnected.Store(false)
				}

				event, ok := tunnelEventToHubEvent(ev)
				if !ok {
					return
				}
				switch ev.State {
				case tunnel.StateWarning:
					rt.RecordFailure(failure.Input{
						Class:     failure.ClassRelay,
						Component: ev.Provider,
						Error:     ev.Summary,
						Detail:    event.Error,
					})
				case tunnel.StateDisconnected, tunnel.StateFailed:
					if ev.Err != nil && !errors.Is(ev.Err, context.Canceled) {
						rt.RecordFailure(failure.Input{
							Class:     failure.ClassRelay,
							Component: ev.Provider,
							Error:     event.Error,
							Detail:    ev.Summary,
						})
					}
				}
				h.broadcast(event)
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

func (h *Hub) applyConfigPatch(p *ConfigPatch) error {
	if p == nil {
		return errors.New("missing configPatch")
	}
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
