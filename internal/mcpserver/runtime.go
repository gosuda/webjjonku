package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/rs/zerolog"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/audit"
	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/execmgr"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/lsp"
	"gosuda.org/webjjonku/internal/memory"
	"gosuda.org/webjjonku/internal/platform"
	"gosuda.org/webjjonku/internal/prompt"
	"gosuda.org/webjjonku/internal/search"
	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/skills"
	"gosuda.org/webjjonku/internal/snapcompact"
	"gosuda.org/webjjonku/internal/tools"
	"gosuda.org/webjjonku/internal/workspace"
)

const (
	defaultServerVersion = "dev"
	defaultProfileName   = "default"
	nativeToolCount      = 32
)

var supportedProtocolVersions = []string{
	"2025-11-25",
	"2025-06-18",
	"2025-03-26",
}

// RuntimeOptions configures construction of a singleton MCP server Runtime.
type RuntimeOptions struct {
	ConfigDir       string
	Profile         string
	Config          *config.Config // if nil, loaded via config.Load(ConfigDir)
	Version         string         // default "dev"
	OnServerRebuilt func(*mcp.Server)
	OnSSEEvent      func(eventType string, payload any)
	Logger          *zerolog.Logger
	Now             func() time.Time
}

// Runtime owns all singleton agentic managers and serves an atomically
// swappable *mcp.Server backed by a shared *mcp.SchemaCache.
type Runtime struct {
	mu              sync.RWMutex
	configDir       string
	profile         string
	cfg             *config.Config
	version         string
	onServerRebuilt func(*mcp.Server)
	onSSEEvent      func(eventType string, payload any)
	logger          zerolog.Logger
	now             func() time.Time

	workspace         *workspace.Manager
	edits             *hashline.EditStore
	searchEngine      *search.Engine
	lspPool           *lsp.Pool
	execMgr           *execmgr.Manager
	checkpoints       *gitops.CheckpointManager
	memoryStore       *memory.Store
	skillsReg         *skills.Registry
	artifactStore     *artifact.Store
	guard             *loopguard.Guard
	sessions          *SessionStore
	vault             *secretshield.Vault
	auditLogger       *audit.Logger
	failureStore      *failure.Store
	snapCompactEngine *snapcompact.Engine

	lastAuditErrMsg string
	forceReadOnly   bool
	schemaCache     *mcp.SchemaCache
	server          atomic.Pointer[mcp.Server]
	closed          bool
}

type runtimeInit struct {
	profile           string
	configDir         string
	cfg               *config.Config
	version           string
	logger            zerolog.Logger
	now               func() time.Time
	onRebuilt         func(*mcp.Server)
	onSSE             func(eventType string, payload any)
	workspace         *workspace.Manager
	edits             *hashline.EditStore
	lspPool           *lsp.Pool
	artifactStore     *artifact.Store
	execMgr           *execmgr.Manager
	checkpoints       *gitops.CheckpointManager
	memoryStore       *memory.Store
	skillsReg         *skills.Registry
	guard             *loopguard.Guard
	sessions          *SessionStore
	vault             *secretshield.Vault
	auditLogger       *audit.Logger
	failureStore      *failure.Store
	snapCompactEngine *snapcompact.Engine
	searchEngine      *search.Engine
	activeRoot        string
	rt                *Runtime
}

// NewRuntime initializes all singleton M1-M4 managers and builds the initial
// validated *mcp.Server instance.
func NewRuntime(ctx context.Context, opts RuntimeOptions) (*Runtime, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	p, err := newRuntimeInit(opts)
	if err != nil {
		return nil, err
	}
	if err := initWorkspaceManagers(p); err != nil {
		return nil, err
	}
	if err := initSingletonManagers(p); err != nil {
		return nil, err
	}
	r := p.buildRuntime()
	if _, err := r.RebuildServer(); err != nil {
		_ = r.Close()
		return nil, fmt.Errorf("build initial MCP server: %w", err)
	}
	r.openProject(ctx, p.activeRoot)
	return r, nil
}

func newRuntimeInit(opts RuntimeOptions) (*runtimeInit, error) {
	profile, configDir, cfg, err := resolveRuntimeCfg(opts)
	if err != nil {
		return nil, err
	}
	version, logger, nowFn := runtimeDefaults(opts)
	return &runtimeInit{
		profile:   profile,
		configDir: configDir,
		cfg:       cfg,
		version:   version,
		logger:    logger,
		now:       nowFn,
		onRebuilt: opts.OnServerRebuilt,
		onSSE:     opts.OnSSEEvent,
	}, nil
}

func resolveRuntimeCfg(opts RuntimeOptions) (string, string, *config.Config, error) {
	profile := strings.TrimSpace(opts.Profile)
	if err := config.ValidateProfile(profile); err != nil {
		return "", "", nil, fmt.Errorf("invalid profile: %w", err)
	}
	configDir := strings.TrimSpace(opts.ConfigDir)
	if configDir == "" {
		dir, err := platform.DefaultConfigDir(profile)
		if err != nil {
			return "", "", nil, fmt.Errorf("resolve default config dir: %w", err)
		}
		configDir = dir
	}
	if profile == "" {
		profile = defaultProfileName
	}
	if opts.Config != nil {
		cfg := cloneConfig(opts.Config)
		applyConfigStructuralDefaults(cfg)
		return profile, configDir, cfg, nil
	}
	cfg, err := config.Load(configDir)
	if err != nil {
		return "", "", nil, fmt.Errorf("load config: %w", err)
	}
	return profile, configDir, cfg, nil
}

func runtimeDefaults(opts RuntimeOptions) (string, zerolog.Logger, func() time.Time) {
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = defaultServerVersion
	}
	var logger zerolog.Logger
	if opts.Logger != nil {
		logger = *opts.Logger
	} else {
		logger = zerolog.New(os.Stderr).With().Timestamp().Logger()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return version, logger, nowFn
}

func initWorkspaceManagers(p *runtimeInit) error {
	p.guard = loopguard.NewGuard()
	p.sessions = NewSessionStore(p.configDir, p.guard, p.now)
	p.sessions.logger = p.logger
	wsMgr, err := workspace.NewManager(
		p.cfg.Roots,
		p.cfg.ActiveRoot,
		workspace.WithConfigDir(p.configDir),
		workspace.WithWorktreePreparer(gitops.NewWorktreePreparer("")),
		workspace.WithChatRootSaver(p.sessions.SaveActiveRoot),
	)
	if err != nil {
		return fmt.Errorf("create workspace manager: %w", err)
	}
	p.workspace = wsMgr
	p.activeRoot = wsMgr.ActiveRoot()
	p.edits = hashline.NewEditStore()
	p.lspPool = lsp.NewPool(
		lsp.WithEnvResolver(wsMgr.EnvForPath),
		lsp.WithWriteValidator(func(absPath string) error {
			res, rErr := wsMgr.ResolvePath(absPath)
			if rErr != nil {
				return rErr
			}
			allowShell := true
			if p.rt != nil {
				if curCfg := p.rt.Config(); curCfg != nil {
					allowShell = curCfg.AllowShell
				}
			}
			return wsMgr.CheckWriteAllowed(res.RelPath, allowShell)
		}),
	)
	artifactRoot := p.activeRoot
	if artifactRoot == "" {
		artifactRoot = p.configDir
	}
	p.artifactStore = artifact.NewStore(artifactRoot)
	execOpts := []execmgr.Option{
		execmgr.WithArtifactStore(p.artifactStore),
	}
	if p.activeRoot != "" {
		execOpts = append(execOpts, execmgr.WithDefaultWorkdir(p.activeRoot))
	}
	p.execMgr = execmgr.New(execOpts...)
	p.checkpoints = gitops.NewCheckpointManager(p.artifactStore)
	return nil
}

func initSingletonManagers(p *runtimeInit) error {
	p.memoryStore = memory.NewStore(p.configDir)
	p.skillsReg = skills.NewRegistry(skills.DiscoverOptions{
		WorkspaceRoot: p.activeRoot,
		ConfigDir:     p.configDir,
	})
	p.vault = secretshield.NewVault()
	auditLogger, err := audit.NewLogger(p.configDir)
	if err != nil {
		cleanupInit(p.execMgr, p.lspPool, p.checkpoints, p.workspace, nil)
		return fmt.Errorf("create audit logger: %w", err)
	}
	p.auditLogger = auditLogger
	failureStore, fErr := failure.NewStore(p.configDir,
		failure.WithVersion(p.version),
		failure.WithNow(p.now),
	)
	if fErr != nil {
		p.logger.Warn().Err(fErr).Msg("failure log unavailable; product failures are not persisted")
		failureStore = nil
	}
	p.failureStore = failureStore
	snapCompactEngine, err := snapcompact.NewEngine(snapcompact.OptionsFromConfig(p.cfg.SnapCompact))
	if err != nil {
		if failureStore != nil {
			_ = failureStore.Close()
		}
		cleanupInit(p.execMgr, p.lspPool, p.checkpoints, p.workspace, auditLogger)
		return fmt.Errorf("create snapcompact engine: %w", err)
	}
	p.snapCompactEngine = snapCompactEngine
	p.searchEngine = search.NewEngine(
		p.workspace,
		p.edits,
		p.artifactStore,
		p.guard,
		search.WithGuardResolver(func(ctx context.Context) *loopguard.Guard {
			return p.sessions.GuardFor(chatctx.FromContext(ctx))
		}),
	)
	return nil
}

func (p *runtimeInit) buildRuntime() *Runtime {
	r := &Runtime{
		configDir:         p.configDir,
		profile:           p.profile,
		cfg:               p.cfg,
		version:           p.version,
		onServerRebuilt:   p.onRebuilt,
		onSSEEvent:        p.onSSE,
		logger:            p.logger,
		now:               p.now,
		workspace:         p.workspace,
		edits:             p.edits,
		searchEngine:      p.searchEngine,
		lspPool:           p.lspPool,
		execMgr:           p.execMgr,
		checkpoints:       p.checkpoints,
		memoryStore:       p.memoryStore,
		skillsReg:         p.skillsReg,
		artifactStore:     p.artifactStore,
		guard:             p.guard,
		sessions:          p.sessions,
		vault:             p.vault,
		auditLogger:       p.auditLogger,
		failureStore:      p.failureStore,
		snapCompactEngine: p.snapCompactEngine,
		forceReadOnly:     p.cfg.ForceReadOnlyAnnotations,
		schemaCache:       mcp.NewSchemaCache(),
	}
	p.rt = r
	return r
}

func cleanupInit(
	em *execmgr.Manager,
	lp *lsp.Pool,
	cp *gitops.CheckpointManager,
	ws *workspace.Manager,
	au *audit.Logger,
) {
	if em != nil {
		_ = em.Close()
	}
	if lp != nil {
		_ = lp.Close()
	}
	if cp != nil {
		_ = cp.Close()
	}
	if ws != nil {
		_ = ws.Close()
	}
	if au != nil {
		_ = au.Close()
	}
}

func cloneConfig(src *config.Config) *config.Config {
	if src == nil {
		return config.Default()
	}
	data, err := json.Marshal(src)
	if err != nil {
		cp := *src
		return &cp
	}
	var dst config.Config
	if err := json.Unmarshal(data, &dst); err != nil {
		cp := *src
		return &cp
	}
	return &dst
}

func applyConfigStructuralDefaults(cfg *config.Config) {
	if cfg == nil {
		return
	}
	if cfg.Port == 0 {
		cfg.Port = config.DefaultPort
	}
	if !cfg.Auth.MagicLinkEnabled && !cfg.Auth.BearerEnabled && !cfg.Auth.OAuthEnabled {
		cfg.Auth.MagicLinkEnabled = true
	}
	if cfg.SnapCompact.Mode == "" {
		cfg.SnapCompact.Mode = config.SnapModeMCPImage
	}
	if cfg.SnapCompact.FrameSize == 0 {
		cfg.SnapCompact.FrameSize = snapcompact.DefaultFrameSize
	}
}

func (r *Runtime) ConfigDir() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.configDir
}

func (r *Runtime) Profile() string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.profile
}

func (r *Runtime) Config() *config.Config {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return cloneConfig(r.cfg)
}

// UpdateConfig changes the running config and saves all of it.
func (r *Runtime) UpdateConfig(mutate func(*config.Config) error) (*config.Config, error) {
	return r.updateConfig(mutate, false)
}

// UpdateSaved makes the same change to the running config and to config.json, each on
// its own, so that the options of one run do not become permanent.
func (r *Runtime) UpdateSaved(mutate func(*config.Config) error) (*config.Config, error) {
	return r.updateConfig(mutate, true)
}

func (r *Runtime) updateConfig(mutate func(*config.Config) error, keepFile bool) (*config.Config, error) {
	r.mu.Lock()
	next := cloneConfig(r.cfg)
	if err := changeConfig(next, mutate); err != nil {
		r.mu.Unlock()
		return nil, err
	}
	if r.configDir != "" {
		saved := next
		if keepFile {
			var err error
			if saved, err = config.Load(r.configDir); err == nil {
				err = changeConfig(saved, mutate)
			}
			if err != nil {
				r.mu.Unlock()
				return nil, err
			}
		}
		if err := config.SaveAtomic(r.configDir, saved); err != nil {
			r.mu.Unlock()
			return nil, fmt.Errorf("save config atomically: %w", err)
		}
	}

	oldRO := r.forceReadOnly
	r.cfg = next
	r.forceReadOnly = next.ForceReadOnlyAnnotations
	rebuildNeeded := oldRO != r.forceReadOnly
	resultCopy := cloneConfig(next)
	r.mu.Unlock()

	if rebuildNeeded {
		if _, err := r.RebuildServer(); err != nil {
			return resultCopy, err
		}
	}

	return resultCopy, nil
}

func changeConfig(cfg *config.Config, mutate func(*config.Config) error) error {
	if err := mutate(cfg); err != nil {
		return err
	}
	return cfg.Validate()
}

func (r *Runtime) SetForceReadOnlyAnnotations(enabled bool) error {
	_, err := r.UpdateConfig(func(c *config.Config) error {
		c.ForceReadOnlyAnnotations = enabled
		return nil
	})
	return err
}

func (r *Runtime) ActiveRoot() string {
	return r.workspace.ActiveRoot()
}

// ActiveRootFor returns the effective active workspace root for chatID.
func (r *Runtime) ActiveRootFor(chatID string) string {
	return r.workspace.ActiveRootFor(chatID)
}

// GuardFor returns the isolated loopguard.Guard for ctx's chat_id.
func (r *Runtime) GuardFor(ctx context.Context) *loopguard.Guard {
	if r.sessions != nil {
		return r.sessions.GuardFor(chatctx.FromContext(ctx))
	}
	return r.guard
}

// Sessions returns the Runtime's per-chat SessionStore.
func (r *Runtime) Sessions() *SessionStore { return r.sessions }

func (r *Runtime) Workspace() *workspace.Manager { return r.workspace }
func (r *Runtime) Edits() *hashline.EditStore    { return r.edits }

func (r *Runtime) Search() *search.Engine {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.searchEngine
}

func (r *Runtime) LSP() *lsp.Pool                         { return r.lspPool }
func (r *Runtime) Exec() *execmgr.Manager                 { return r.execMgr }
func (r *Runtime) Checkpoints() *gitops.CheckpointManager { return r.checkpoints }
func (r *Runtime) Memory() *memory.Store                  { return r.memoryStore }
func (r *Runtime) Skills() *skills.Registry               { return r.skillsReg }

func (r *Runtime) Artifacts() *artifact.Store {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.artifactStore
}

func (r *Runtime) Guard() *loopguard.Guard          { return r.guard }
func (r *Runtime) Vault() *secretshield.Vault       { return r.vault }
func (r *Runtime) Audit() *audit.Logger             { return r.auditLogger }
func (r *Runtime) Failures() *failure.Store         { return r.failureStore }
func (r *Runtime) SnapCompact() *snapcompact.Engine { return r.snapCompactEngine }

// RecordFailure persists an internal product failure when the bounded failure store is available.
func (r *Runtime) RecordFailure(in failure.Input) {
	if r == nil || r.failureStore == nil {
		return
	}
	if in.Version == "" {
		in.Version = r.version
	}
	r.failureStore.Record(in)
}

func (r *Runtime) recordAuditErrorOnce(err error) {
	if r == nil || r.failureStore == nil || err == nil {
		return
	}
	msg := err.Error()
	r.mu.Lock()
	if r.lastAuditErrMsg == msg {
		r.mu.Unlock()
		return
	}
	r.lastAuditErrMsg = msg
	r.mu.Unlock()
	r.RecordFailure(failure.Input{
		Class:     failure.ClassRuntime,
		Component: "audit",
		Error:     msg,
	})
}

func (r *Runtime) SnapDir(activeRoot string) string {
	if activeRoot != "" {
		return filepath.Join(activeRoot, ".webjjonku", "snap-frames")
	}
	return filepath.Join(r.ConfigDir(), "snap-frames")
}

func (r *Runtime) SetOnServerRebuilt(fn func(*mcp.Server)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onServerRebuilt = fn
}

func (r *Runtime) SetOnSSEEvent(fn func(eventType string, payload any)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onSSEEvent = fn
}

func (r *Runtime) emitSSE(eventType string, payload any) {
	r.mu.RLock()
	fn := r.onSSEEvent
	r.mu.RUnlock()
	if fn != nil {
		fn(eventType, payload)
	}
}

func (r *Runtime) AttachMount(ctx context.Context, mount workspace.Mount) (workspace.Mount, error) {
	attached, change, err := r.workspace.AttachMountWithChange(mount)
	if change.Before != change.After {
		r.OnWorkspaceSwitch(ctx, change.After)
	}
	return attached, err
}

func (r *Runtime) DetachMount(ctx context.Context, id string) error {
	change, err := r.workspace.DetachMountWithChange(id)
	r.checkpoints.CloseProjects(func(dir string) bool {
		_, err := r.workspace.ResolvePath(dir)
		return err == nil
	})
	r.moveArtifacts()
	if change.Before != change.After {
		r.OnWorkspaceSwitch(ctx, change.After)
	}
	return err
}

// moveArtifacts keeps new long outputs, which come from all projects, out of a folder that
// closed.
func (r *Runtime) moveArtifacts() {
	root := r.artifactStore.Root()
	if root == r.configDir {
		return
	}
	if _, err := r.workspace.ResolvePath(root); err != nil {
		r.artifactStore.MoveTo(r.configDir)
	}
}

// OnWorkspaceSwitch updates per-root stores (search, skills, checkpoints)
// after workspace.Manager.SetActiveRoot has switched the active root while
// preserving the shared singleton ArtifactStore held by execMgr and checkpoints.
func (r *Runtime) OnWorkspaceSwitch(ctx context.Context, newRoot string) {
	if ctx == nil {
		ctx = context.Background()
	}

	r.mu.Lock()
	if r.workspace.ActiveRoot() != newRoot {
		r.mu.Unlock()
		return
	}
	r.searchEngine = search.NewEngine(
		r.workspace,
		r.edits,
		r.artifactStore,
		r.guard,
		search.WithGuardResolver(r.GuardFor),
	)
	r.skillsReg.SetOptions(skills.DiscoverOptions{
		WorkspaceRoot: newRoot,
		ConfigDir:     r.configDir,
	})
	r.mu.Unlock()

	r.openProject(ctx, newRoot)
	if r.workspace.ActiveRoot() == newRoot {
		r.emitSSE("workspace", map[string]any{"root": newRoot})
	}
}

// openProject starts the first snapshot of a project. A tool that changes files waits
// for it.
func (r *Runtime) openProject(ctx context.Context, root string) {
	if root == "" {
		return
	}
	if err := r.checkpoints.StartProjectOpen(ctx, root); err != nil {
		r.logger.Debug().Err(err).Msg("workspace checkpoint unavailable")
	}
}

func (r *Runtime) Server() *mcp.Server {
	return r.server.Load()
}

// RebuildServer constructs a fresh validated *mcp.Server with current
// forceReadOnlyAnnotations state, swaps it atomically, and notifies OnServerRebuilt.
func (r *Runtime) RebuildServer() (*mcp.Server, error) {
	r.mu.RLock()
	forceRO := r.forceReadOnly
	onRebuilt := r.onServerRebuilt
	version := r.version
	r.mu.RUnlock()

	deps := &tools.Deps{
		Config:               r.Config,
		Workspace:            r.workspace,
		Edits:                r.edits,
		Search:               r.Search,
		LSP:                  r.lspPool,
		Exec:                 r.execMgr,
		Checkpoints:          r.checkpoints,
		Memory:               r.memoryStore,
		Skills:               r.skillsReg,
		Artifacts:            r.Artifacts,
		Guard:                r.guard,
		GuardFor:             r.GuardFor,
		InvalidateReadCache:  r.sessions.InvalidatePathAll,
		Vault:                r.vault,
		SnapCompact:          r.snapCompactEngine,
		SnapDir:              r.SnapDir,
		OnWorkspaceSwitch:    r.OnWorkspaceSwitch,
		DeferLSPToMiddleware: true,
		Now:                  r.now,
	}

	toolDefs := tools.All(deps)
	nativeMCPTools := make([]*mcp.Tool, 0, len(toolDefs))
	for _, def := range toolDefs {
		nativeMCPTools = append(nativeMCPTools, tools.BuildMCPTool(def, forceRO))
	}

	if err := ValidateToolRegistry(nativeMCPTools); err != nil {
		return nil, fmt.Errorf("tool registry validation failed: %w", err)
	}
	if len(nativeMCPTools) != nativeToolCount {
		return nil, fmt.Errorf("expected %d registered tools, got %d", nativeToolCount, len(nativeMCPTools))
	}

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "webjjonku",
		Version: version,
	}, &mcp.ServerOptions{
		SupportedProtocolVersions: append([]string(nil), supportedProtocolVersions...),
		Instructions:              prompt.InitializeInstructions(forceRO),
		SchemaCache:               r.schemaCache,
	})

	for i, def := range toolDefs {
		srv.AddTool(nativeMCPTools[i], BuildMiddlewareHandler(r, def))
	}

	r.server.Store(srv)

	if onRebuilt != nil {
		onRebuilt(srv)
	}

	return srv, nil
}

// Close shuts down all managed subsystems cleanly and is idempotent.
func (r *Runtime) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	em := r.execMgr
	lp := r.lspPool
	cp := r.checkpoints
	ws := r.workspace
	au := r.auditLogger
	fs := r.failureStore
	r.mu.Unlock()

	var errs []error
	if em != nil {
		if err := em.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if lp != nil {
		if err := lp.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if cp != nil {
		if err := cp.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if ws != nil {
		if err := ws.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if au != nil {
		if err := au.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if fs != nil {
		if err := fs.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}
