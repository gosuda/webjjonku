package hub

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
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
	"gosuda.org/webjjonku/internal/settings"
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
	version     string
	configDir   string
	profile     string
	keepHub     bool
	portSaved   bool     // a person chose the port for the next start
	kept        []string // folders that were saved during this run
	idleTimeout time.Duration
	logger      zerolog.Logger
	onEvent     func(Event)

	lockHandle   *lock.Handle
	ipcToken     string
	runtime      *mcpserver.Runtime
	bootCfg      *config.Config
	runRoots     []string          // folders of the start command that were not saved then
	targets      map[string]string // the folder that each saved entry led to when this run read it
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
	relayConnected bool
	ctx            context.Context
	cancel         context.CancelFunc

	mu     sync.Mutex
	lockMu sync.Mutex
	// settingsMu lets one change of settings open and close folders at a time.
	settingsMu sync.Mutex
	nextSubID  uint64
	subs       map[uint64]*subscriber
	attachers  int
	hadAttach  bool
	idleTimer  *time.Timer
	closed     bool
	wg         sync.WaitGroup
}

type boot struct {
	parentCtx         context.Context
	opts              Options
	profile           string
	configDir         string
	logger            zerolog.Logger
	loggerPtr         *zerolog.Logger
	cfg               *config.Config
	idleTimeout       time.Duration
	lockHandle        *lock.Handle
	rt                *mcpserver.Runtime
	authEngine        *auth.Engine
	transportSrv      *transport.Server
	ipcLn             net.Listener
	ipcCleanup        func()
	tunnelProvider    string
	effectiveBase     string
	activeRelayURL    string
	explicitPublicURL string
	boundPort         int
	localBaseURL      string
	publicBaseURL     string
	hubCtx            context.Context
	hubRef            atomic.Pointer[Hub]
	h                 *Hub
	cleanupLock       bool
	cleanupRT         bool
	cleanupAuth       bool
	cleanupTransport  bool
	cleanupIPC        bool
	done              bool
}

// Start initializes and launches the profile Hub (singleton lock, MCP runtime,
// auth engine, Streamable HTTP transport, optional relay tunnel, and IPC server).
func Start(parentCtx context.Context, opts Options) (*Hub, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	b := &boot{parentCtx: parentCtx, opts: opts}
	defer b.cleanup()
	if err := b.prepare(); err != nil {
		return nil, err
	}
	if err := b.startRuntime(); err != nil {
		return nil, err
	}
	if err := b.startTransport(); err != nil {
		return nil, err
	}
	if err := b.startIPC(); err != nil {
		return nil, err
	}
	b.buildHub()
	b.startTunnel()
	b.startLoops()
	b.done = true
	return b.h, nil
}

func (b *boot) cleanup() {
	if b.done {
		return
	}
	if b.cleanupIPC {
		b.ipcCleanup()
	}
	if b.cleanupTransport {
		_ = b.transportSrv.Shutdown(context.WithoutCancel(b.parentCtx))
	}
	if b.cleanupAuth {
		_ = b.authEngine.Close()
	}
	if b.cleanupRT {
		_ = b.rt.Close()
	}
	if b.cleanupLock {
		_ = b.lockHandle.Release()
	}
}

func (b *boot) prepare() error {
	b.profile = strings.TrimSpace(b.opts.Profile)
	if b.profile == "" {
		b.profile = DefaultProfile
	}
	if err := config.ValidateProfile(b.profile); err != nil {
		return err
	}
	b.configDir = strings.TrimSpace(b.opts.ConfigDir)
	if b.configDir == "" {
		configDir, err := ResolveConfigDir("", b.profile)
		if err != nil {
			return fmt.Errorf("resolve config dir: %w", err)
		}
		b.configDir = configDir
	}
	if err := os.MkdirAll(b.configDir, 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	if b.opts.Logger != nil {
		b.logger = *b.opts.Logger
	} else {
		b.logger = zerolog.New(os.Stderr).With().Timestamp().Logger()
	}
	b.loggerPtr = &b.logger
	b.cfg = b.opts.Config
	if b.cfg == nil {
		cfg, err := config.Load(b.configDir)
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		b.cfg = cfg
	}
	validateCfg := *b.cfg
	if validateCfg.Port == 0 {
		validateCfg.Port = config.DefaultPort
	}
	if err := validateCfg.Validate(); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	validateCfg.Port = b.cfg.Port
	b.cfg = &validateCfg
	b.idleTimeout = b.opts.IdleTimeout
	if b.idleTimeout <= 0 {
		b.idleTimeout = defaultIdleTimeout
	}
	return nil
}

func (b *boot) startRuntime() error {
	lockHandle, err := lock.Acquire(b.configDir, lock.InstanceInfo{
		Profile: b.profile,
		Port:    b.cfg.Port,
	})
	if err != nil {
		return err
	}
	b.lockHandle = lockHandle
	b.cleanupLock = true
	rt, err := mcpserver.NewRuntime(b.parentCtx, mcpserver.RuntimeOptions{
		ConfigDir: b.configDir,
		Profile:   b.profile,
		Config:    b.cfg,
		Version:   b.opts.Version,
		Logger:    b.loggerPtr,
	})
	if err != nil {
		return fmt.Errorf("create MCP runtime: %w", err)
	}
	b.rt = rt
	b.cleanupRT = true
	return nil
}

func profileRoute(cfg *config.Config, profile, provider string) (prefix, relayURL string) {
	prefix = cfg.BasePath
	if provider == config.TunnelProviderPortal {
		return prefix, ""
	}
	if provider == config.TunnelProviderRelay {
		relayURL = strings.TrimSpace(cfg.Relay.URL)
		if prefix == "" && relayURL != "" {
			prefix = relay.RelayBasePath(relayURL)
		}
	}
	return config.ProfilePathPrefix(prefix, profile), relayURL
}

// EffectiveAuth returns the sign-in methods in effect with a tunnel provider. Portal
// uses Local TLS with OAuth 2.1 or Bearer (/mcp) only.
func EffectiveAuth(authCfg config.AuthConfig, provider string) config.AuthConfig {
	if provider == config.TunnelProviderPortal {
		authCfg.MagicLinkEnabled = false
		if !authCfg.OAuthEnabled && !authCfg.BearerEnabled {
			authCfg.OAuthEnabled = true
			authCfg.BearerEnabled = true
		}
	}
	return authCfg
}

func (b *boot) startTransport() error {
	b.tunnelProvider = b.cfg.EffectiveTunnelProvider()
	b.effectiveBase, b.activeRelayURL = profileRoute(b.cfg, b.profile, b.tunnelProvider)
	authEngine, err := auth.NewEngine(auth.Options{
		ConfigDir:  b.configDir,
		Profile:    b.profile,
		AuthConfig: EffectiveAuth(b.cfg.Auth, b.tunnelProvider),
		TrustProxy: b.cfg.TrustProxy,
	})
	if err != nil {
		return fmt.Errorf("create auth engine: %w", err)
	}
	b.authEngine = authEngine
	b.cleanupAuth = true
	transportSrv, err := transport.NewServer(transport.Config{
		Addr:             fmt.Sprintf("127.0.0.1:%d", b.cfg.Port),
		BoundPort:        b.cfg.Port,
		BasePath:         b.effectiveBase,
		TrustProxy:       b.cfg.TrustProxy,
		Auth:             authEngine,
		InitialMCPServer: b.rt.Server(),
		Logger:           b.loggerPtr,
		OnHTTPRequest:    b.onHTTP,
	})
	if err != nil {
		return fmt.Errorf("create transport server: %w", err)
	}
	b.transportSrv = transportSrv
	if err := transportSrv.Start(b.parentCtx); err != nil {
		return fmt.Errorf("start transport server: %w", err)
	}
	b.cleanupTransport = true
	b.boundPort = b.cfg.Port
	if _, pStr, err := net.SplitHostPort(transportSrv.Addr()); err == nil {
		if p, convErr := strconv.Atoi(pStr); convErr == nil && p > 0 {
			b.boundPort = p
		}
	}
	b.localBaseURL = "http://" + transportSrv.Addr()
	if transportSrv.Addr() == "" {
		b.localBaseURL = fmt.Sprintf("http://127.0.0.1:%d", b.boundPort)
	}
	b.publicBaseURL = resolvePublicBaseURL(b.cfg.PublicURL, b.activeRelayURL, b.localBaseURL, b.effectiveBase, b.profile)
	transportSrv.SetPublicBaseURL(b.publicBaseURL)
	return nil
}

func (b *boot) onHTTP(ev transport.HTTPLogEvent) {
	cur := b.hubRef.Load()
	if cur == nil {
		return
	}
	cur.broadcast(httpLogToHubEvent(ev))
	if ev.Status >= 500 {
		recordHTTPFailure(cur, ev)
	}
}

func recordHTTPFailure(cur *Hub, ev transport.HTTPLogEvent) {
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

func (b *boot) startIPC() error {
	ipcLn, ipcNet, ipcAddr, ipcCleanup, err := listenIPC(b.configDir)
	if err != nil {
		return fmt.Errorf("start hub IPC listener: %w", err)
	}
	b.ipcLn = ipcLn
	b.ipcCleanup = ipcCleanup
	b.cleanupIPC = true
	if err := b.lockHandle.Update(lock.InstanceInfo{
		Profile:       b.profile,
		Port:          b.boundPort,
		BasePath:      b.effectiveBase,
		LocalBaseURL:  b.localBaseURL,
		PublicBaseURL: b.publicBaseURL,
		RelayURL:      b.activeRelayURL,
		IPCNetwork:    ipcNet,
		IPCAddress:    ipcAddr,
	}); err != nil {
		return fmt.Errorf("update instance lockfile: %w", err)
	}
	return nil
}

func (b *boot) buildHub() {
	hubCtx, hubCancel := context.WithCancel(b.parentCtx)
	b.hubCtx = hubCtx
	runRoots, targets := b.folders()
	h := &Hub{
		version:        b.opts.Version,
		configDir:      b.configDir,
		profile:        b.profile,
		keepHub:        b.opts.KeepHub,
		idleTimeout:    b.idleTimeout,
		logger:         b.logger,
		onEvent:        b.opts.OnEvent,
		lockHandle:     b.lockHandle,
		ipcToken:       b.lockHandle.Info().IPCToken,
		runtime:        b.rt,
		bootCfg:        b.rt.Config(),
		runRoots:       runRoots,
		targets:        targets,
		authEngine:     b.authEngine,
		transportSrv:   b.transportSrv,
		ipcLn:          b.ipcLn,
		ipcCleanup:     b.ipcCleanup,
		localBaseURL:   b.localBaseURL,
		effectiveBase:  b.effectiveBase,
		tunnelProvider: b.tunnelProvider,
		relayURL:       b.activeRelayURL,
		ctx:            hubCtx,
		cancel:         hubCancel,
		subs:           make(map[uint64]*subscriber),
	}
	b.h = h
	b.hubRef.Store(h)
	b.rt.SetOnServerRebuilt(b.transportSrv.SetMCPServer)
	b.rt.SetOnSSEEvent(func(eventType string, payload any) {
		if ev, ok := runtimeEventToHubEvent(eventType, payload); ok {
			h.broadcast(ev)
		}
	})
	if b.cfg.KeepAwake {
		if stopFn, sleepErr := platform.InhibitSleep(hubCtx); sleepErr != nil {
			b.logger.Warn().Err(sleepErr).Msg("failed to inhibit sleep")
		} else {
			h.stopSleep = stopFn
		}
	}
}

// folders returns the folders of the start command that are not saved, and the folder of
// each saved entry. It takes the first ones from the workspace, because the start command
// can also name one with a path such as ".".
func (b *boot) folders() (run []string, targets map[string]string) {
	targets = map[string]string{}
	for _, m := range b.rt.Workspace().Mounts() {
		run = append(run, m.Target)
	}
	saved, err := config.Load(b.configDir)
	if err != nil {
		return run, targets
	}
	for _, entry := range saved.Roots {
		targets[entry] = settings.Target(entry)
		run = without(run, []string{targets[entry]})
	}
	return run, targets
}

func (b *boot) shouldTunnel() bool {
	switch b.tunnelProvider {
	case config.TunnelProviderRelay:
		return b.activeRelayURL != "" && strings.TrimSpace(b.cfg.Relay.Token) != ""
	case config.TunnelProviderPortal:
		return true
	}
	return false
}

func (b *boot) startTunnel() {
	b.explicitPublicURL = strings.TrimSpace(b.cfg.PublicURL)
	if !b.shouldTunnel() {
		return
	}
	tp, tErr := tunnel.New(b.tunnelProvider, tunnel.Options{
		ConfigDir:     b.configDir,
		Profile:       b.profile,
		Config:        b.cfg,
		ServeListener: b.transportSrv.ServeListener,
		Logger:        b.loggerPtr,
		OnEvent:       b.onTunnel,
	})
	if tErr != nil {
		b.onTunnel(tunnel.Event{
			Time: time.Now().UTC(), State: tunnel.StateFailed, Provider: b.tunnelProvider,
			Summary: "tunnel init", Err: tErr,
		})
		b.logger.Warn().Err(tErr).Str("provider", b.tunnelProvider).Msg("failed to initialize tunnel provider")
		return
	}
	b.h.wg.Go(func() {
		if runErr := tp.Run(b.hubCtx); runErr != nil && b.hubCtx.Err() == nil {
			if !b.tunnelFailed() {
				b.onTunnel(tunnel.Event{
					Time: time.Now().UTC(), State: tunnel.StateFailed, Provider: b.tunnelProvider,
					Summary: "tunnel run", Err: runErr,
				})
			}
			b.logger.Warn().Err(runErr).Str("provider", b.tunnelProvider).Msg("tunnel provider exited with error")
		}
	})
}

// tunnelFailed reports whether the provider already said that the connection failed.
func (b *boot) tunnelFailed() bool {
	b.h.mu.Lock()
	defer b.h.mu.Unlock()
	return b.h.tunnelState == string(tunnel.StateFailed)
}

func (b *boot) onTunnel(ev tunnel.Event) {
	if ev.State == tunnel.StateReady {
		b.applyTunnelReady(ev) // first, so that a connected Hub has its address
	}
	b.noteTunnel(ev)
	event, ok := tunnelEventToHubEvent(ev)
	if !ok {
		return
	}
	b.recordTunnelFailure(ev, event)
	b.h.broadcast(event)
}

// noteTunnel stores the state for Status.
func (b *boot) noteTunnel(ev tunnel.Event) {
	b.h.mu.Lock()
	defer b.h.mu.Unlock()
	// The certificate monitor can warn during the wait for the server, which goes on.
	if ev.State != tunnel.StateWarning || b.h.tunnelState != string(tunnel.StatePendingApproval) {
		b.h.tunnelState = string(ev.State)
	}
	if ev.RelayURL != "" {
		b.h.relayURL = ev.RelayURL
	}
	if ev.State != tunnel.StateWarning { // a warning changes nothing about whether it works
		b.h.relayConnected = ev.State == tunnel.StateReady
	}
}

func (b *boot) applyTunnelReady(ev tunnel.Event) {
	if ev.PublicURL != "" && b.explicitPublicURL == "" {
		resolved := strings.TrimRight(ev.PublicURL, "/")
		if b.effectiveBase != "" && !strings.HasSuffix(resolved, b.effectiveBase) {
			resolved += b.effectiveBase
		}
		b.transportSrv.SetPublicBaseURL(resolved)
		b.patchLockPublic(resolved, ev.RelayURL)
		return
	}
	if ev.RelayURL != "" {
		b.patchLockRelay(ev.RelayURL)
	}
}

func (b *boot) patchLockPublic(publicURL, relayURL string) {
	b.h.lockMu.Lock()
	defer b.h.lockMu.Unlock()
	curInfo := b.lockHandle.Info()
	curInfo.PublicBaseURL = publicURL
	if relayURL != "" {
		curInfo.RelayURL = relayURL
	}
	_ = b.lockHandle.Update(curInfo)
}

func (b *boot) patchLockRelay(relayURL string) {
	b.h.lockMu.Lock()
	defer b.h.lockMu.Unlock()
	curInfo := b.lockHandle.Info()
	curInfo.RelayURL = relayURL
	_ = b.lockHandle.Update(curInfo)
}

func (b *boot) recordTunnelFailure(ev tunnel.Event, event Event) {
	switch ev.State {
	case tunnel.StateWarning:
		b.rt.RecordFailure(failure.Input{
			Class:     failure.ClassRelay,
			Component: ev.Provider,
			Error:     ev.Summary,
			Detail:    event.Error,
		})
	case tunnel.StateDisconnected, tunnel.StateFailed:
		if ev.Err != nil && !errors.Is(ev.Err, context.Canceled) {
			b.rt.RecordFailure(failure.Input{
				Class:     failure.ClassRelay,
				Component: ev.Provider,
				Error:     event.Error,
				Detail:    ev.Summary,
			})
		}
	}
}

func (b *boot) startLoops() {
	b.h.wg.Add(1)
	go b.h.acceptIPCLoop()
	b.h.wg.Go(func() {
		<-b.hubCtx.Done()
		_ = b.ipcLn.Close()
	})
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
	connected := h.relayConnected
	keepsRunning := h.keepHub
	portSaved := h.portSaved
	kept := slices.Clone(h.kept)
	h.mu.Unlock()
	cfg := h.runtime.Config()
	boot := *h.bootCfg
	if portSaved || cfg.Port == info.Port {
		boot.Port = info.Port // the Hub listens there, also after a start with --port 0
	}
	return Status{
		Version:        h.version,
		Profile:        h.profile,
		ConfigDir:      h.configDir,
		PID:            info.PID,
		Port:           info.Port,
		BasePath:       h.effectiveBase,
		LocalBaseURL:   h.localBaseURL,
		PublicBaseURL:  h.transportSrv.PublicBaseURL(),
		RelayURL:       relayURL,
		RelayConnected: connected,
		TunnelProvider: h.tunnelProvider,
		TunnelState:    tunnelState,
		MagicURL:       h.authEngine.MagicURL(),
		MCPURL:         h.authEngine.MCPURL(),
		BearerKey:      h.authEngine.BearerKey(),
		ApproveKey:     h.authEngine.ApproveKey(),
		Auth:           h.authEngine.Status(),
		Mounts:         h.runtime.Workspace().Mounts(),
		Config:         cfg,

		AcceptsSettings: true,
		KeepsRunning:    keepsRunning,
		KeptFolders:     kept,
		MainFolder:      h.runtime.ActiveRoot(),
		RestartPending:  settings.Pending(&boot, cfg),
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
	change := func(cfg *config.Config) error {
		if err := patchWriteTunnel(cfg, p); err != nil {
			return err
		}
		patchShieldConfig(cfg, p)
		patchRelaySnap(cfg, p)
		if len(p.Settings) == 0 {
			return nil // UpdateConfig checks the fields of a command
		}
		return settings.Apply(cfg, p.Settings)
	}
	if len(p.Settings) > 0 {
		if err := h.applySettings(change); err != nil {
			return err
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		_, port := p.Settings["port"]
		h.portSaved = h.portSaved || port
		return nil
	}
	_, err := h.runtime.UpdateConfig(change)
	return err
}

func patchWriteTunnel(cfg *config.Config, p *ConfigPatch) error {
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
	return nil
}

func patchShieldConfig(cfg *config.Config, p *ConfigPatch) {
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
}

func patchRelaySnap(cfg *config.Config, p *ConfigPatch) {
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
}

func OfflineBaseURL(cfg *config.Config, profile, provider string) string {
	prefix, relayURL := profileRoute(cfg, profile, provider)
	local := fmt.Sprintf("http://127.0.0.1:%d", cfg.Port)
	return resolvePublicBaseURL(cfg.PublicURL, relayURL, local, prefix, profile)
}

func resolvePublicBaseURL(explicitPublicURL, relayURL, localBaseURL, effectiveBase, profile string) string {
	if raw := strings.TrimSpace(explicitPublicURL); raw != "" {
		u, err := url.Parse(raw)
		if err == nil && u.Host != "" {
			if strings.Trim(u.Path, "/") == "" && effectiveBase != "" {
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
