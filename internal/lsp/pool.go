package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultDiagnosticTimeout = 2000 * time.Millisecond
	defaultDiagnosticSettle  = 250 * time.Millisecond
	defaultRequestTimeout    = 10 * time.Second
)

// Option configures a Pool created by NewPool.
type Option func(*Pool)

// WithServerSpecs replaces the default language server specifications.
func WithServerSpecs(specs ...ServerSpec) Option {
	return func(p *Pool) {
		p.specs = append([]ServerSpec(nil), specs...)
	}
}

// WithExtraServerSpecs prepends custom or override specs ahead of the defaults.
func WithExtraServerSpecs(specs ...ServerSpec) Option {
	return func(p *Pool) {
		combined := make([]ServerSpec, 0, len(specs)+len(p.specs))
		combined = append(combined, specs...)
		combined = append(combined, p.specs...)
		p.specs = combined
	}
}

// WithDiagnosticTimeout sets the maximum post-edit wait duration for LSP diagnostics.
func WithDiagnosticTimeout(d time.Duration) Option {
	return func(p *Pool) {
		if d > 0 {
			p.diagTimeout = d
		}
	}
}

// WithDiagnosticSettle sets the settle debounce duration after publishDiagnostics updates.
func WithDiagnosticSettle(d time.Duration) Option {
	return func(p *Pool) {
		if d > 0 {
			p.diagSettle = d
		}
	}
}

// WithRequestTimeout sets the per-RPC timeout for LSP requests and handshakes.
func WithRequestTimeout(d time.Duration) Option {
	return func(p *Pool) {
		if d > 0 {
			p.reqTimeout = d
		}
	}
}

// WithLookPath overrides exec.LookPath for binary discovery (useful in tests).
func WithLookPath(fn func(string) (string, error)) Option {
	return func(p *Pool) {
		if fn != nil {
			p.lookPath = fn
		}
	}
}

// WithEnvResolver configures a callback supplying per-workspace captured shell environments
// when spawning language server subprocesses.
func WithEnvResolver(fn func(root string) []string) Option {
	return func(p *Pool) {
		p.envResolver = fn
	}
}

// WithWriteValidator configures a callback invoked before applyFileEdits writes any file
// so workspace write policy (sensitive paths, --no-shell .git guards) is strictly enforced.
func WithWriteValidator(fn func(absPath string) error) Option {
	return func(p *Pool) {
		p.writeValidator = fn
	}
}

type serverKey struct {
	name string
	root string
}

func (k serverKey) preferredForWorkspace(other serverKey, root string) bool {
	if k.root == other.root {
		return k.name < other.name
	}
	if k.root == root || other.root == root {
		return k.root == root
	}
	return k.root < other.root
}

// Pool manages lazy language server instances, post-edit diagnostics, and LSP queries.
type Pool struct {
	mu       sync.RWMutex // guards clients, starting, closed
	clients  map[serverKey]*client
	starting map[serverKey]chan struct{}
	closed   bool

	specs          []ServerSpec
	ledger         *DiagnosticsLedger
	diagTimeout    time.Duration
	diagSettle     time.Duration
	reqTimeout     time.Duration
	lookPath       func(string) (string, error)
	envResolver    func(root string) []string
	writeValidator func(absPath string) error
}

// NewPool constructs a thread-safe LSP Pool with built-in language specs and options.
func NewPool(opts ...Option) *Pool {
	p := &Pool{
		clients:     make(map[serverKey]*client),
		starting:    make(map[serverKey]chan struct{}),
		specs:       DefaultServerSpecs(),
		ledger:      NewDiagnosticsLedger(),
		diagTimeout: defaultDiagnosticTimeout,
		diagSettle:  defaultDiagnosticSettle,
		reqTimeout:  defaultRequestTimeout,
		lookPath:    exec.LookPath,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// ResolveSymbolUTF16 resolves symbolSpec on lineText into a 0-based UTF-16 column offset.
func (p *Pool) ResolveSymbolUTF16(lineText, symbolSpec string) (int, error) {
	return ResolveSymbolUTF16(lineText, symbolSpec)
}

// Ledger returns the pool's DiagnosticsLedger.
func (p *Pool) Ledger() *DiagnosticsLedger {
	return p.ledger
}

// MatchSpec finds the first configured ServerSpec matching filePath and its language ID.
func (p *Pool) MatchSpec(filePath string) (ServerSpec, string, bool) {
	for _, spec := range p.specs {
		if spec.MatchesFile(filePath) {
			return spec, spec.LanguageID(filePath), true
		}
	}
	return ServerSpec{}, "", false
}

// ActiveServers returns a snapshot of all currently tracked language servers.
func (p *Pool) ActiveServers() []ServerStatus {
	p.mu.RLock()
	out := make([]ServerStatus, 0, len(p.clients))
	for _, c := range p.clients {
		out = append(out, c.status())
	}
	p.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Root < out[j].Root
	})
	return out
}

// Close terminates all active language servers and releases their process groups.
func (p *Pool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	clients := make([]*client, 0, len(p.clients))
	for _, c := range p.clients {
		clients = append(clients, c)
	}
	clear(p.clients)
	p.mu.Unlock()

	var errs []error
	for _, c := range clients {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ResolveProjectRoot walks upward from filepath.Dir(absPath) to workspaceRoot
// (never escaping above workspaceRoot) and returns the nearest directory
// containing a language project root marker (e.g. go.mod, package.json,
// Cargo.toml, pyproject.toml). Falls back to workspaceRoot when none match.
func ResolveProjectRoot(absPath, workspaceRoot string) string {
	ws := strings.TrimSpace(workspaceRoot)
	if ws != "" {
		ws = cleanAbsolute(ws)
	}
	target := strings.TrimSpace(absPath)
	if target == "" {
		return ws
	}
	target = cleanAbsolute(target)
	if ws != "" && isOutsideRoot(ws, target) {
		return ws
	}
	markers := projectMarkersForExt(strings.ToLower(filepath.Ext(target)))
	if len(markers) == 0 {
		return ws
	}
	if dir, found := findMarkerRoot(target, ws, markers); found {
		return dir
	}
	return ws
}

func cleanAbsolute(path string) string {
	if a, err := filepath.Abs(path); err == nil {
		return filepath.Clean(a)
	}
	return path
}

func isOutsideRoot(ws, target string) bool {
	rel, err := filepath.Rel(ws, target)
	return err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func findMarkerRoot(target, ws string, markers []string) (string, bool) {
	dir := filepath.Dir(target)
	for {
		for _, m := range markers {
			if _, err := os.Stat(filepath.Join(dir, m)); err == nil {
				return dir, true
			}
		}
		if ws != "" && dir == ws {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", false
}

func projectMarkersForExt(ext string) []string {
	switch ext {
	case ".go":
		return []string{"go.mod", "go.work"}
	case ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs":
		return []string{"tsconfig.json", "jsconfig.json", "package.json"}
	case ".rs":
		return []string{"Cargo.toml"}
	case ".py", ".pyi":
		return []string{"pyproject.toml", "pyrightconfig.json", "setup.py", "setup.cfg"}
	case ".c", ".cc", ".cpp", ".cxx", ".h", ".hpp":
		return []string{"compile_commands.json", "CMakeLists.txt"}
	default:
		return nil
	}
}

// PostEditDiagnostics computes immediate Go syntax diagnostics (for .go files) and
// waits for LSP diagnostics if a server is available, returning only fresh diagnostics
// filtered through DiagnosticsLedger and capped at MaxInlineDiagnostics (20).
// Missing or failed LSP binaries degrade silently without failing edits.
func (p *Pool) PostEditDiagnostics(ctx context.Context, root, absPath, content string) ([]Diagnostic, error) {
	cleanPath := absPath
	if abs, err := filepath.Abs(absPath); err == nil {
		cleanPath = filepath.Clean(abs)
	}
	snapshot := p.collectDiagnostics(ctx, root, cleanPath, content)
	return p.ledger.Filter(cleanPath, snapshot.relPath, snapshot.merged), nil
}

// Execute runs one of the 9 supported LSP actions:
// diagnostics, definition, type_definition, implementation, references,
// hover, symbols, rename, code_actions.
func (p *Pool) Execute(ctx context.Context, root string, req Request) (Response, error) {
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "diagnostics",
		"definition",
		"type_definition",
		"implementation",
		"references",
		"hover",
		"symbols",
		"rename",
		"code_actions":
	default:
		return Response{}, fmt.Errorf("%w: %q", ErrUnknownAction, req.Action)
	}

	p.mu.RLock()
	closed := p.closed
	p.mu.RUnlock()
	if closed {
		return Response{}, ErrPoolClosed
	}

	var absPath string
	var content string
	if strings.TrimSpace(req.Path) != "" {
		resolved, err := resolveTargetPath(root, req.Path)
		if err != nil {
			return Response{}, err
		}
		absPath = resolved
		fileContent, err := ReadFileSafe(absPath)
		if err != nil {
			return Response{}, err
		}
		content = fileContent
	}

	switch action {
	case "diagnostics":
		return p.execDiagnostics(ctx, root, absPath, content, req)
	case "symbols":
		return p.execSymbols(ctx, root, absPath, content, req)
	case "definition":
		return p.execLocations(ctx, root, absPath, content, req, locationCall{method: "textDocument/definition", action: action})
	case "type_definition":
		return p.execLocations(ctx, root, absPath, content, req, locationCall{method: "textDocument/typeDefinition", action: action})
	case "implementation":
		return p.execLocations(ctx, root, absPath, content, req, locationCall{method: "textDocument/implementation", action: action})
	case "references":
		return p.execLocations(ctx, root, absPath, content, req, locationCall{method: "textDocument/references", action: action})
	case "hover":
		return p.execHover(ctx, root, absPath, content, req)
	case "rename":
		return p.execRename(ctx, root, absPath, content, req)
	case "code_actions":
		return p.execCodeActions(ctx, root, absPath, content, req)
	default:
		return Response{}, fmt.Errorf("%w: %q", ErrUnknownAction, req.Action)
	}
}

type diagnosticSnapshot struct {
	relPath, serverName string
	merged              []Diagnostic
	degraded            bool
}

func (p *Pool) collectDiagnostics(ctx context.Context, root, absPath, content string) diagnosticSnapshot {
	relPath := relativeDisplayPath(root, absPath)
	var goDiags, lspDiags []Diagnostic
	if strings.EqualFold(filepath.Ext(absPath), ".go") {
		goDiags = ParseGoDiagnostics(absPath, relPath, content)
	}
	serverName := ""
	degraded := true
	if c, langID := p.getOrStartForFile(ctx, root, absPath); c != nil {
		serverName = c.spec.Name
		uri, beforeSeq, err := c.syncDocumentContext(ctx, documentSync{path: absPath, langID: langID, content: content, save: true})
		if err == nil {
			lspDiags = c.waitDiagnostics(ctx, absPath, uri, beforeSeq, p.diagTimeout, p.diagSettle)
			degraded = false
		}
	}
	return diagnosticSnapshot{
		relPath:    relPath,
		serverName: serverName,
		merged:     MergeDiagnostics(goDiags, lspDiags, relPath),
		degraded:   degraded && len(goDiags) == 0,
	}
}

func (p *Pool) execDiagnostics(ctx context.Context, root, absPath, content string, req Request) (Response, error) {
	if absPath == "" {
		return Response{}, errors.New("path is required for diagnostics")
	}
	snapshot := p.collectDiagnostics(ctx, root, absPath, content)
	merged := snapshot.merged
	if req.Limit > 0 && len(merged) > req.Limit {
		merged = merged[:req.Limit]
	}
	return Response{
		Action:      "diagnostics",
		Server:      snapshot.serverName,
		Text:        formatDiagnosticsText(merged, snapshot.relPath, snapshot.serverName, snapshot.degraded),
		Diagnostics: merged,
		Degraded:    snapshot.degraded,
	}, nil
}

func (p *Pool) syncForRequest(ctx context.Context, root, absPath, content string) (*client, string) {
	c, langID := p.getOrStartForFile(ctx, root, absPath)
	if c == nil {
		return nil, ""
	}
	uri, _, err := c.syncDocumentContext(ctx, documentSync{path: absPath, langID: langID, content: content})
	if err != nil {
		return nil, ""
	}
	return c, uri
}

func (p *Pool) query(ctx context.Context, c *client, method string, params any) (json.RawMessage, error) {
	callCtx, cancel := context.WithTimeout(ctx, p.reqTimeout)
	defer cancel()
	var raw json.RawMessage
	err := c.conn.Call(callCtx, method, params, &raw)
	return raw, err
}

type locationCall struct {
	method string
	action string
}

func (p *Pool) execLocations(ctx context.Context, root, absPath, content string, req Request, call locationCall) (Response, error) {
	pos, err := resolveRequestPosition(absPath, content, req, true)
	if err != nil {
		return Response{}, err
	}
	c, uri := p.syncForRequest(ctx, root, absPath, content)
	if c == nil {
		return degradedResponse(call.action, absPath, root), nil
	}

	params := map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	}
	if call.action == "references" {
		params["context"] = map[string]any{"includeDeclaration": true}
	}

	raw, err := p.query(ctx, c, call.method, params)
	if err != nil {
		return Response{}, fmt.Errorf("lsp %s: %w", call.action, err)
	}

	locs := decodeLocations(raw, root)
	if req.Limit > 0 && len(locs) > req.Limit {
		locs = locs[:req.Limit]
	}
	return Response{
		Action:    call.action,
		Server:    c.spec.Name,
		Text:      formatLocationsText(call.action, locs),
		Locations: locs,
	}, nil
}

func (p *Pool) execHover(ctx context.Context, root, absPath, content string, req Request) (Response, error) {
	pos, err := resolveRequestPosition(absPath, content, req, true)
	if err != nil {
		return Response{}, err
	}
	c, uri := p.syncForRequest(ctx, root, absPath, content)
	if c == nil {
		return degradedResponse("hover", absPath, root), nil
	}

	raw, err := p.query(ctx, c, "textDocument/hover", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	})
	if err != nil {
		return Response{}, fmt.Errorf("lsp hover: %w", err)
	}

	hoverText := decodeHover(raw)
	display := hoverText
	if display == "" {
		display = "No hover information available."
	}
	return Response{
		Action: "hover",
		Server: c.spec.Name,
		Text:   display,
		Hover:  hoverText,
	}, nil
}

func (p *Pool) execSymbols(ctx context.Context, root, absPath, content string, req Request) (Response, error) {
	var c *client
	var syms []SymbolInfo
	if absPath != "" {
		var uri string
		c, uri = p.syncForRequest(ctx, root, absPath, content)
		if c == nil {
			return degradedResponse("symbols", absPath, root), nil
		}
		raw, err := p.query(ctx, c, "textDocument/documentSymbol", map[string]any{
			"textDocument": map[string]any{"uri": uri},
		})
		if err != nil {
			return Response{}, fmt.Errorf("lsp document symbols: %w", err)
		}
		syms = decodeDocumentSymbols(raw, absPath, root)
	} else {
		query := strings.TrimSpace(req.Query)
		if query == "" {
			return Response{}, errors.New("path or query is required for symbols")
		}
		c = p.getOrStartForWorkspace(ctx, root)
		if c == nil {
			return Response{
				Action:   "symbols",
				Degraded: true,
				Text:     "No language server available for workspace symbol search.",
			}, nil
		}
		raw, err := p.query(ctx, c, "workspace/symbol", map[string]any{"query": query})
		if err != nil {
			return Response{}, fmt.Errorf("lsp workspace symbols: %w", err)
		}
		syms = decodeWorkspaceSymbols(raw, root)
	}
	if req.Limit > 0 && len(syms) > req.Limit {
		syms = syms[:req.Limit]
	}
	return Response{
		Action:  "symbols",
		Server:  c.spec.Name,
		Text:    formatSymbolsText(syms),
		Symbols: syms,
	}, nil
}

func (p *Pool) execRename(ctx context.Context, root, absPath, content string, req Request) (Response, error) {
	newName := strings.TrimSpace(req.NewName)
	if newName == "" {
		return Response{}, errors.New("new_name is required for rename")
	}
	pos, err := resolveRequestPosition(absPath, content, req, true)
	if err != nil {
		return Response{}, err
	}
	c, uri := p.syncForRequest(ctx, root, absPath, content)
	if c == nil {
		return degradedResponse("rename", absPath, root), nil
	}

	callCtx, cancel := context.WithTimeout(ctx, p.reqTimeout)
	defer cancel()
	var edit WorkspaceEdit
	if callErr := c.conn.Call(callCtx, "textDocument/rename", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
		"newName":      newName,
	}, &edit); callErr != nil {
		return Response{}, fmt.Errorf("lsp rename: %w", callErr)
	}

	fileEdits, err := flattenWorkspaceEdit(&edit)
	if err != nil {
		return Response{}, err
	}
	if len(fileEdits) == 0 {
		return Response{
			Action: "rename",
			Server: c.spec.Name,
			Text:   "No rename edits produced.",
		}, nil
	}

	var applied []string
	if req.Apply {
		applied, err = p.applyFileEdits(root, c, fileEdits)
		if err != nil {
			return Response{Applied: applied}, err
		}
	}

	return Response{
		Action:  "rename",
		Server:  c.spec.Name,
		Text:    formatWorkspaceEditText("rename", root, fileEdits, applied),
		Applied: applied,
	}, nil
}

func (p *Pool) execCodeActions(ctx context.Context, root, absPath, content string, req Request) (Response, error) {
	pos, err := resolveRequestPosition(absPath, content, req, false)
	if err != nil {
		return Response{}, err
	}
	c, uri := p.syncForRequest(ctx, root, absPath, content)
	if c == nil {
		return degradedResponse("code_actions", absPath, root), nil
	}

	cached := c.cachedDiagnostics(uri)
	wireDiags := make([]wireDiagnostic, 0)
	for _, d := range cached {
		if d.Line-1 == pos.Line {
			wireDiags = append(wireDiags, wireDiagnostic{
				Range: Range{
					Start: Position{Line: d.Line - 1, Character: max(0, d.Column-1)},
					End:   Position{Line: max(d.Line-1, d.EndLine-1), Character: max(0, d.EndColumn-1)},
				},
				Severity: d.Severity,
				Source:   d.Source,
				Message:  d.Message,
			})
		}
	}

	callCtx, cancel := context.WithTimeout(ctx, p.reqTimeout)
	defer cancel()
	var rawActions []wireCodeAction
	if callErr := c.conn.Call(callCtx, "textDocument/codeAction", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"range": Range{
			Start: pos,
			End:   pos,
		},
		"context": map[string]any{
			"diagnostics": wireDiags,
		},
	}, &rawActions); callErr != nil {
		return Response{}, fmt.Errorf("lsp code_actions: %w", callErr)
	}

	actions := make([]CodeAction, 0, len(rawActions))
	for _, item := range rawActions {
		actions = append(actions, CodeAction(item))
	}
	if req.Limit > 0 && len(actions) > req.Limit {
		actions = actions[:req.Limit]
	}

	var applied []string
	if req.Apply {
		selected := selectCodeActionToApply(actions, req.Query)
		if selected != nil && selected.Edit != nil {
			fileEdits, flatErr := flattenWorkspaceEdit(selected.Edit)
			if flatErr != nil {
				return Response{}, flatErr
			}
			applied, err = p.applyFileEdits(root, c, fileEdits)
			if err != nil {
				return Response{Applied: applied}, err
			}
		}
	}

	return Response{
		Action:      "code_actions",
		Server:      c.spec.Name,
		Text:        formatCodeActionsText(actions, applied),
		CodeActions: actions,
		Applied:     applied,
	}, nil
}

func (p *Pool) getOrStartForFile(ctx context.Context, workspaceRoot, absPath string) (*client, string) {
	spec, langID, ok := p.MatchSpec(absPath)
	if !ok {
		return nil, ""
	}
	projectRoot := FindProjectRoot(absPath, workspaceRoot, spec.RootMarkers)
	c := p.getOrStart(ctx, spec, projectRoot)
	return c, langID
}

func (p *Pool) getOrStartForWorkspace(ctx context.Context, workspaceRoot string) *client {
	cleanRoot := workspaceRoot
	if cleanRoot != "" {
		if abs, err := filepath.Abs(cleanRoot); err == nil {
			cleanRoot = filepath.Clean(abs)
		}
	}

	var best *client
	var bestKey serverKey
	p.mu.RLock()
	for key, c := range p.clients {
		if best != nil && !key.preferredForWorkspace(bestKey, cleanRoot) {
			continue
		}
		if c.isAlive() && (key.root == cleanRoot || isPathWithinRoot(cleanRoot, key.root)) {
			best, bestKey = c, key
		}
	}
	p.mu.RUnlock()

	if best != nil || cleanRoot == "" {
		return best
	}
	for _, spec := range p.specs {
		for _, marker := range spec.RootMarkers {
			if _, err := os.Stat(filepath.Join(cleanRoot, marker)); err == nil {
				if c := p.getOrStart(ctx, spec, cleanRoot); c != nil {
					return c
				}
			}
		}
	}
	return nil
}

type startClaim struct {
	done     chan struct{}
	existing *client
	wait     chan struct{}
	closed   bool
}

func (p *Pool) fastClient(key serverKey) (*client, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		return nil, true
	}
	if existing, ok := p.clients[key]; ok && existing.isAlive() {
		return existing, true
	}
	return nil, false
}

func (p *Pool) claimStart(key serverKey) startClaim {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return startClaim{closed: true}
	}
	if existing, ok := p.clients[key]; ok {
		if existing.isAlive() {
			return startClaim{existing: existing}
		}
		delete(p.clients, key)
	}
	if done, ok := p.starting[key]; ok {
		return startClaim{wait: done}
	}
	done := make(chan struct{})
	p.starting[key] = done
	return startClaim{done: done}
}

func (p *Pool) launchClient(ctx context.Context, spec ServerSpec, key serverKey) *client {
	bin, args, found := resolveSpecBinary(spec, p.lookPath)
	if !found {
		return nil
	}
	var baseEnv []string
	if p.envResolver != nil {
		baseEnv = p.envResolver(key.root)
	}
	c, err := startClient(ctx, startOptions{
		spec:       spec,
		rootDir:    key.root,
		binary:     bin,
		args:       args,
		reqTimeout: p.reqTimeout,
		baseEnv:    baseEnv,
	})
	if err != nil {
		return nil
	}
	return c
}

func (p *Pool) finishStart(key serverKey, done chan struct{}, started *client) *client {
	p.mu.Lock()
	delete(p.starting, key)
	close(done)
	if started == nil {
		p.mu.Unlock()
		return nil
	}
	if p.closed {
		p.mu.Unlock()
		_ = started.Close()
		return nil
	}
	p.clients[key] = started
	p.mu.Unlock()
	return started
}

func (p *Pool) getOrStart(ctx context.Context, spec ServerSpec, projectRoot string) *client {
	key := serverKey{name: spec.Name, root: filepath.Clean(projectRoot)}
	for {
		if c, done := p.fastClient(key); done {
			return c
		}
		claim := p.claimStart(key)
		if claim.closed {
			return nil
		}
		if claim.existing != nil {
			return claim.existing
		}
		if claim.wait != nil {
			select {
			case <-claim.wait:
				continue
			case <-ctx.Done():
				return nil
			}
		}
		return p.finishStart(key, claim.done, p.launchClient(ctx, spec, key))
	}
}

func resolveTargetPath(root, path string) (string, error) {
	cleaned := strings.TrimSpace(path)
	if cleaned == "" {
		return "", errors.New("path is empty")
	}
	var candidate string
	if filepath.IsAbs(cleaned) {
		candidate = filepath.Clean(cleaned)
	} else {
		if root == "" {
			abs, err := filepath.Abs(cleaned)
			if err != nil {
				return "", err
			}
			candidate = filepath.Clean(abs)
		} else {
			candidate = filepath.Clean(filepath.Join(root, cleaned))
		}
	}
	if root != "" && !isPathWithinRoot(root, candidate) {
		return "", fmt.Errorf("path %q escapes workspace root", path)
	}
	return candidate, nil
}

func resolveRequestPosition(absPath, content string, req Request, requireTarget bool) (Position, error) {
	if absPath == "" {
		return Position{}, fmt.Errorf("path is required for %s", req.Action)
	}
	if req.Line > 0 {
		lines := splitLines(content)
		if req.Line > len(lines) {
			return Position{}, fmt.Errorf("line %d out of range (file has %d lines)", req.Line, len(lines))
		}
		col, err := ResolveSymbolUTF16(lines[req.Line-1], req.Symbol)
		if err != nil {
			return Position{}, err
		}
		return Position{Line: req.Line - 1, Character: col}, nil
	}
	if req.Symbol != "" {
		line1, col, err := FindSymbolInFile(content, req.Symbol)
		if err != nil {
			return Position{}, err
		}
		return Position{Line: line1 - 1, Character: col}, nil
	}
	if requireTarget {
		return Position{}, fmt.Errorf("line or symbol is required for %s", req.Action)
	}
	return Position{Line: 0, Character: 0}, nil
}

func degradedResponse(action, absPath, root string) Response {
	rel := relativeDisplayPath(root, absPath)
	return Response{
		Action:   action,
		Degraded: true,
		Text:     fmt.Sprintf("No language server available for %s.", rel),
	}
}

func selectCodeActionToApply(actions []CodeAction, query string) *CodeAction {
	if len(actions) == 0 {
		return nil
	}
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle != "" {
		for i := range actions {
			if actions[i].Edit != nil && strings.Contains(strings.ToLower(actions[i].Title), needle) {
				return &actions[i]
			}
		}
	}
	for i := range actions {
		if actions[i].IsPreferred && actions[i].Edit != nil {
			return &actions[i]
		}
	}
	for i := range actions {
		if actions[i].Edit != nil {
			return &actions[i]
		}
	}
	return nil
}
