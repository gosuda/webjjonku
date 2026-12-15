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

// NewRuntime initializes all singleton M1-M4 managers and builds the initial
// validated *mcp.Server instance.
func NewRuntime(ctx context.Context, opts RuntimeOptions) (*Runtime, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	profile := strings.TrimSpace(opts.Profile)
	if err := config.ValidateProfile(profile); err != nil {
		return nil, fmt.Errorf("invalid profile: %w", err)
	}

	configDir := strings.TrimSpace(opts.ConfigDir)
	if configDir == "" {
		dir, err := platform.DefaultConfigDir(profile)
		if err != nil {
			return nil, fmt.Errorf("resolve default config dir: %w", err)
		}
		configDir = dir
	}
	if profile == "" {
		profile = defaultProfileName
	}

	var cfg *config.Config
	if opts.Config != nil {
		cfg = cloneConfig(opts.Config)
		applyConfigStructuralDefaults(cfg)
	} else {
		loaded, err := config.Load(configDir)
		if err != nil {
			return nil, fmt.Errorf("load config: %w", err)
		}
		cfg = loaded
	}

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

	wsMgr, err := workspace.NewManager(
		cfg.Roots,
		cfg.ActiveRoot,
		workspace.WithConfigDir(configDir),
		workspace.WithWorktreeCreator(gitops.DetachedWorktreeCreator),
	)
	if err != nil {
		return nil, fmt.Errorf("create workspace manager: %w", err)
	}

	activeRoot := wsMgr.ActiveRoot()
	edits := hashline.NewEditStore()
	var rtRef *Runtime
	lspPool := lsp.NewPool(
		lsp.WithEnvResolver(wsMgr.EnvForPath),
		lsp.WithWriteValidator(func(absPath string) error {
			res, rErr := wsMgr.ResolvePath(absPath)
			if rErr != nil {
				return rErr
			}
			allowShell := true
			if rtRef != nil {
				if curCfg := rtRef.Config(); curCfg != nil {
					allowShell = curCfg.AllowShell
				}
			}
			return wsMgr.CheckWriteAllowed(res.RelPath, allowShell)
		}),
	)

	artifactRoot := activeRoot
	if artifactRoot == "" {
		artifactRoot = configDir
	}
	artifactStore := artifact.NewStore(artifactRoot)

	execOpts := []execmgr.Option{
		execmgr.WithArtifactStore(artifactStore),
	}
	if activeRoot != "" {
		execOpts = append(execOpts, execmgr.WithDefaultWorkdir(activeRoot))
	}
	execMgr := execmgr.New(execOpts...)

	checkpoints := gitops.NewCheckpointManager(artifactStore)
	if activeRoot != "" {
		_ = checkpoints.EnsureProjectOpen(ctx, activeRoot)
	}

	memoryStore := memory.NewStore(configDir)
	skillsReg := skills.NewRegistry(skills.DiscoverOptions{
		WorkspaceRoot: activeRoot,
		ConfigDir:     configDir,
	})
	guard := loopguard.NewGuard()
	sessions := NewSessionStore(configDir, guard, nowFn)
	vault := secretshield.NewVault()

	auditLogger, err := audit.NewLogger(configDir)
	if err != nil {
		cleanupInit(execMgr, lspPool, checkpoints, wsMgr, nil)
		return nil, fmt.Errorf("create audit logger: %w", err)
	}

	failureStore, fErr := failure.NewStore(configDir,
		failure.WithVersion(version),
		failure.WithNow(nowFn),
	)
	if fErr != nil {
		logger.Warn().Err(fErr).Msg("failure log unavailable; product failures are not persisted")
		failureStore = nil
	}

	snapCompactEngine, err := snapcompact.NewEngine(snapcompact.OptionsFromConfig(cfg.SnapCompact))
	if err != nil {
		if failureStore != nil {
			_ = failureStore.Close()
		}
		cleanupInit(execMgr, lspPool, checkpoints, wsMgr, auditLogger)
		return nil, fmt.Errorf("create snapcompact engine: %w", err)
	}

	searchEngine := search.NewEngine(
		wsMgr,
		edits,
		artifactStore,
		guard,
		search.WithGuardResolver(func(ctx context.Context) *loopguard.Guard {
			return sessions.GuardFor(chatctx.FromContext(ctx))
		}),
	)

	r := &Runtime{
		configDir:         configDir,
		profile:           profile,
		cfg:               cfg,
		version:           version,
		onServerRebuilt:   opts.OnServerRebuilt,
		onSSEEvent:        opts.OnSSEEvent,
		logger:            logger,
		now:               nowFn,
		workspace:         wsMgr,
		edits:             edits,
		searchEngine:      searchEngine,
		lspPool:           lspPool,
		execMgr:           execMgr,
		checkpoints:       checkpoints,
		memoryStore:       memoryStore,
		skillsReg:         skillsReg,
		artifactStore:     artifactStore,
		guard:             guard,
		sessions:          sessions,
		vault:             vault,
		auditLogger:       auditLogger,
		failureStore:      failureStore,
		snapCompactEngine: snapCompactEngine,
		forceReadOnly:     cfg.ForceReadOnlyAnnotations,
		schemaCache:       mcp.NewSchemaCache(),
	}
	rtRef = r

	if _, err := r.RebuildServer(); err != nil {
		_ = r.Close()
		return nil, fmt.Errorf("build initial MCP server: %w", err)
	}

	return r, nil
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

func (r *Runtime) UpdateConfig(mutate func(*config.Config) error) (*config.Config, error) {
	r.mu.Lock()
	next := cloneConfig(r.cfg)
	if err := mutate(next); err != nil {
		r.mu.Unlock()
		return nil, err
	}
	if err := next.Validate(); err != nil {
		r.mu.Unlock()
		return nil, err
	}
	if r.configDir != "" {
		if err := config.SaveAtomic(r.configDir, next); err != nil {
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
	r.mu.Lock()
	before := r.workspace.ActiveRoot()
	attached, err := r.workspace.AttachMount(mount)
	after := r.workspace.ActiveRoot()
	r.mu.Unlock()
	if after != before {
		r.OnWorkspaceSwitch(ctx, after)
	}
	return attached, err
}

func (r *Runtime) DetachMount(ctx context.Context, id string) error {
	r.mu.Lock()
	before := r.workspace.ActiveRoot()
	err := r.workspace.DetachMount(id)
	after := r.workspace.ActiveRoot()
	r.mu.Unlock()
	if after != before {
		r.OnWorkspaceSwitch(ctx, after)
	}
	return err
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

	if newRoot != "" {
		if err := r.checkpoints.EnsureProjectOpen(ctx, newRoot); err != nil && ctx.Err() == nil {
			r.logger.Debug().Err(err).Msg("workspace checkpoint unavailable")
		}
	}
	if r.workspace.ActiveRoot() == newRoot {
		r.emitSSE("workspace", map[string]any{"root": newRoot})
	}
}

// OnChatWorkspaceSwitch persists an explicit chat's active root and ensures its
// git checkpoint baseline exists without mutating global default workspace state.
func (r *Runtime) OnChatWorkspaceSwitch(ctx context.Context, chatID, newRoot string) {
	if ctx == nil {
		ctx = context.Background()
	}
	if r.sessions != nil {
		r.sessions.SaveActiveRoot(chatID, newRoot)
	}
	if r.checkpoints != nil && newRoot != "" {
		_ = r.checkpoints.EnsureProjectOpen(ctx, newRoot)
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
		Config:                r.Config,
		Workspace:             r.workspace,
		Edits:                 r.edits,
		Search:                r.Search,
		LSP:                   r.lspPool,
		Exec:                  r.execMgr,
		Checkpoints:           r.checkpoints,
		Memory:                r.memoryStore,
		Skills:                r.skillsReg,
		Artifacts:             r.Artifacts,
		Guard:                 r.guard,
		GuardFor:              r.GuardFor,
		InvalidateReadCache:   r.sessions.InvalidatePathAll,
		Vault:                 r.vault,
		SnapCompact:           r.snapCompactEngine,
		SnapDir:               r.SnapDir,
		OnWorkspaceSwitch:     r.OnWorkspaceSwitch,
		OnChatWorkspaceSwitch: r.OnChatWorkspaceSwitch,
		DeferLSPToMiddleware:  true,
		Now:                   r.now,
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
