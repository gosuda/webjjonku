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

type startCall struct {
	done chan struct{}
}

// Pool manages lazy language server instances, post-edit diagnostics, and LSP queries.
type Pool struct {
	mu       sync.RWMutex // guards clients, starting, closed
	clients  map[serverKey]*client
	starting map[serverKey]*startCall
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
		starting:    make(map[serverKey]*startCall),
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
		if a, err := filepath.Abs(ws); err == nil {
			ws = filepath.Clean(a)
		}
	}
	target := strings.TrimSpace(absPath)
	if target == "" {
		return ws
	}
	if a, err := filepath.Abs(target); err == nil {
		target = filepath.Clean(a)
	}
	if ws != "" {
		rel, err := filepath.Rel(ws, target)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return ws
		}
	}

	markers := projectMarkersForExt(strings.ToLower(filepath.Ext(target)))
	if len(markers) == 0 {
		return ws
	}

	dir := filepath.Dir(target)
	for {
		for _, m := range markers {
			if _, err := os.Stat(filepath.Join(dir, m)); err == nil {
				return dir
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
	return ws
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
	relPath := relativeDisplayPath(root, cleanPath)

	var goDiags []Diagnostic
	if strings.EqualFold(filepath.Ext(cleanPath), ".go") {
		goDiags = ParseGoDiagnostics(cleanPath, relPath, content)
	}

	var lspDiags []Diagnostic
	c, langID := p.getOrStartForFile(ctx, root, cleanPath)
	if c != nil {
		uri, beforeSeq, err := c.syncDocument(cleanPath, langID, content, true)
		if err == nil {
			lspDiags = c.waitDiagnostics(ctx, cleanPath, uri, beforeSeq, p.diagTimeout, p.diagSettle)
		}
	}

	merged := MergeDiagnostics(goDiags, lspDiags, relPath)
	fresh := p.ledger.Filter(cleanPath, relPath, merged)
	return fresh, nil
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
		return p.execLocations(ctx, root, absPath, content, req, "textDocument/definition", action)
	case "type_definition":
		return p.execLocations(ctx, root, absPath, content, req, "textDocument/typeDefinition", action)
	case "implementation":
		return p.execLocations(ctx, root, absPath, content, req, "textDocument/implementation", action)
	case "references":
		return p.execLocations(ctx, root, absPath, content, req, "textDocument/references", action)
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

func (p *Pool) execDiagnostics(ctx context.Context, root, absPath, content string, req Request) (Response, error) {
	if absPath == "" {
		return Response{}, errors.New("path is required for diagnostics")
	}
	relPath := relativeDisplayPath(root, absPath)

	var goDiags []Diagnostic
	if strings.EqualFold(filepath.Ext(absPath), ".go") {
		goDiags = ParseGoDiagnostics(absPath, relPath, content)
	}

	c, langID := p.getOrStartForFile(ctx, root, absPath)
	var lspDiags []Diagnostic
	serverName := ""
	degraded := false
	if c != nil {
		serverName = c.spec.Name
		uri, beforeSeq, err := c.syncDocument(absPath, langID, content, true)
		if err == nil {
			lspDiags = c.waitDiagnostics(ctx, absPath, uri, beforeSeq, p.diagTimeout, p.diagSettle)
		} else {
			degraded = true
		}
	} else {
		degraded = true
	}

	merged := MergeDiagnostics(goDiags, lspDiags, relPath)
	if req.Limit > 0 && len(merged) > req.Limit {
		merged = merged[:req.Limit]
	}

	text := formatDiagnosticsText(merged, relPath, serverName, degraded)
	return Response{
		Action:      "diagnostics",
		Server:      serverName,
		Text:        text,
		Diagnostics: merged,
		Degraded:    degraded && len(goDiags) == 0,
	}, nil
}

func (p *Pool) execLocations(ctx context.Context, root, absPath, content string, req Request, method, action string) (Response, error) {
	pos, err := resolveRequestPosition(absPath, content, req, true)
	if err != nil {
		return Response{}, err
	}
	c, langID := p.getOrStartForFile(ctx, root, absPath)
	if c == nil {
		return degradedResponse(action, absPath, root), nil
	}
	uri, _, err := c.syncDocument(absPath, langID, content, false)
	if err != nil {
		return degradedResponse(action, absPath, root), nil
	}

	params := map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	}
	if action == "references" {
		params["context"] = map[string]any{"includeDeclaration": true}
	}

	callCtx, cancel := context.WithTimeout(ctx, p.reqTimeout)
	defer cancel()
	var raw json.RawMessage
	if callErr := c.conn.Call(callCtx, method, params, &raw); callErr != nil {
		return Response{}, fmt.Errorf("lsp %s: %w", action, callErr)
	}

	locs := decodeLocations(raw, root)
	if req.Limit > 0 && len(locs) > req.Limit {
		locs = locs[:req.Limit]
	}
	return Response{
		Action:    action,
		Server:    c.spec.Name,
		Text:      formatLocationsText(action, locs),
		Locations: locs,
	}, nil
}

func (p *Pool) execHover(ctx context.Context, root, absPath, content string, req Request) (Response, error) {
	pos, err := resolveRequestPosition(absPath, content, req, true)
	if err != nil {
		return Response{}, err
	}
	c, langID := p.getOrStartForFile(ctx, root, absPath)
	if c == nil {
		return degradedResponse("hover", absPath, root), nil
	}
	uri, _, err := c.syncDocument(absPath, langID, content, false)
	if err != nil {
		return degradedResponse("hover", absPath, root), nil
	}

	callCtx, cancel := context.WithTimeout(ctx, p.reqTimeout)
	defer cancel()
	var raw json.RawMessage
	if callErr := c.conn.Call(callCtx, "textDocument/hover", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	}, &raw); callErr != nil {
		return Response{}, fmt.Errorf("lsp hover: %w", callErr)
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
	if absPath != "" {
		c, langID := p.getOrStartForFile(ctx, root, absPath)
		if c == nil {
			return degradedResponse("symbols", absPath, root), nil
		}
		uri, _, err := c.syncDocument(absPath, langID, content, false)
		if err != nil {
			return degradedResponse("symbols", absPath, root), nil
		}

		callCtx, cancel := context.WithTimeout(ctx, p.reqTimeout)
		defer cancel()
		var raw json.RawMessage
		if callErr := c.conn.Call(callCtx, "textDocument/documentSymbol", map[string]any{
			"textDocument": map[string]any{"uri": uri},
		}, &raw); callErr != nil {
			return Response{}, fmt.Errorf("lsp document symbols: %w", callErr)
		}

		syms := decodeDocumentSymbols(raw, absPath, root)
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

	query := strings.TrimSpace(req.Query)
	if query == "" {
		return Response{}, errors.New("path or query is required for symbols")
	}

	c := p.getOrStartForWorkspace(ctx, root)
	if c == nil {
		return Response{
			Action:   "symbols",
			Degraded: true,
			Text:     "No language server available for workspace symbol search.",
		}, nil
	}

	callCtx, cancel := context.WithTimeout(ctx, p.reqTimeout)
	defer cancel()
	var raw json.RawMessage
	if callErr := c.conn.Call(callCtx, "workspace/symbol", map[string]any{
		"query": query,
	}, &raw); callErr != nil {
		return Response{}, fmt.Errorf("lsp workspace symbols: %w", callErr)
	}

	syms := decodeWorkspaceSymbols(raw, root)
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
	c, langID := p.getOrStartForFile(ctx, root, absPath)
	if c == nil {
		return degradedResponse("rename", absPath, root), nil
	}
	uri, _, err := c.syncDocument(absPath, langID, content, false)
	if err != nil {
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
	c, langID := p.getOrStartForFile(ctx, root, absPath)
	if c == nil {
		return degradedResponse("code_actions", absPath, root), nil
	}
	uri, _, err := c.syncDocument(absPath, langID, content, false)
	if err != nil {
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

func (p *Pool) getOrStart(ctx context.Context, spec ServerSpec, projectRoot string) *client {
	key := serverKey{name: spec.Name, root: filepath.Clean(projectRoot)}

	for {
		p.mu.RLock()
		if p.closed {
			p.mu.RUnlock()
			return nil
		}
		if existing, ok := p.clients[key]; ok && existing.isAlive() {
			p.mu.RUnlock()
			return existing
		}
		p.mu.RUnlock()

		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil
		}
		if existing, ok := p.clients[key]; ok {
			if existing.isAlive() {
				p.mu.Unlock()
				return existing
			}
			delete(p.clients, key)
		}
		if inflight, ok := p.starting[key]; ok {
			p.mu.Unlock()
			select {
			case <-inflight.done:
				continue
			case <-ctx.Done():
				return nil
			}
		}
		call := &startCall{done: make(chan struct{})}
		p.starting[key] = call
		p.mu.Unlock()

		bin, args, found := resolveSpecBinary(spec, p.lookPath)
		var started *client
		if found {
			var baseEnv []string
			if p.envResolver != nil {
				baseEnv = p.envResolver(key.root)
			}
			c, err := startClient(ctx, spec, key.root, bin, args, p.reqTimeout, baseEnv)
			if err == nil {
				started = c
			}
		}

		p.mu.Lock()
		delete(p.starting, key)
		close(call.done)
		if started != nil {
			if p.closed {
				p.mu.Unlock()
				_ = started.Close()
				return nil
			}
			p.clients[key] = started
		}
		p.mu.Unlock()
		return started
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

func decodeLocations(raw json.RawMessage, root string) []FileLocation {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}

	var out []FileLocation
	appendLoc := func(uri string, r Range) {
		if uri == "" {
			return
		}
		p, err := URIToPath(uri)
		if err != nil {
			p = uri
		}
		out = append(out, FileLocation{
			FilePath:  p,
			RelPath:   relativeDisplayPath(root, p),
			Line:      r.Start.Line + 1,
			Column:    r.Start.Character + 1,
			EndLine:   r.End.Line + 1,
			EndColumn: r.End.Character + 1,
		})
	}

	if strings.HasPrefix(trimmed, "[") {
		var links []wireLocationLink
		if err := json.Unmarshal(raw, &links); err == nil {
			hasLink := false
			for _, link := range links {
				if link.TargetURI != "" {
					hasLink = true
					r := link.TargetSelectionRange
					if r.Start == (Position{}) && r.End == (Position{}) {
						r = link.TargetRange
					}
					appendLoc(link.TargetURI, r)
				}
			}
			if hasLink {
				return out
			}
		}
		var locs []wireLocation
		if err := json.Unmarshal(raw, &locs); err == nil {
			for _, loc := range locs {
				appendLoc(loc.URI, loc.Range)
			}
		}
		return out
	}

	var single wireLocation
	if err := json.Unmarshal(raw, &single); err == nil && single.URI != "" {
		appendLoc(single.URI, single.Range)
	}
	return out
}

func decodeHover(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var h wireHover
	if err := json.Unmarshal(raw, &h); err != nil {
		return ""
	}
	return extractHoverContents(h.Contents)
}

func extractHoverContents(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Kind     string `json:"kind"`
		Language string `json:"language"`
		Value    string `json:"value"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Value != "" {
		return strings.TrimSpace(obj.Value)
	}
	var arr []json.RawMessage
	if err := json.Unmarshal(raw, &arr); err == nil {
		parts := make([]string, 0, len(arr))
		for _, elem := range arr {
			if piece := extractHoverContents(elem); piece != "" {
				parts = append(parts, piece)
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

func decodeDocumentSymbols(raw json.RawMessage, absPath, root string) []SymbolInfo {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	rel := relativeDisplayPath(root, absPath)

	var symInfos []wireSymbolInformation
	if err := json.Unmarshal(raw, &symInfos); err == nil && len(symInfos) > 0 && symInfos[0].Location.URI != "" {
		out := make([]SymbolInfo, 0, len(symInfos))
		for _, si := range symInfos {
			p, pathErr := URIToPath(si.Location.URI)
			if pathErr != nil {
				p = absPath
			}
			out = append(out, SymbolInfo{
				Name:          si.Name,
				Kind:          symbolKindName(si.Kind),
				ContainerName: si.ContainerName,
				FilePath:      p,
				RelPath:       relativeDisplayPath(root, p),
				Line:          si.Location.Range.Start.Line + 1,
				Column:        si.Location.Range.Start.Character + 1,
			})
		}
		return out
	}

	var docSyms []wireDocumentSymbol
	if err := json.Unmarshal(raw, &docSyms); err != nil {
		return nil
	}
	var out []SymbolInfo
	var walk func(items []wireDocumentSymbol, container string)
	walk = func(items []wireDocumentSymbol, container string) {
		for _, item := range items {
			r := item.SelectionRange
			if r.Start == (Position{}) && r.End == (Position{}) {
				r = item.Range
			}
			out = append(out, SymbolInfo{
				Name:          item.Name,
				Kind:          symbolKindName(item.Kind),
				ContainerName: container,
				FilePath:      absPath,
				RelPath:       rel,
				Line:          r.Start.Line + 1,
				Column:        r.Start.Character + 1,
			})
			if len(item.Children) > 0 {
				walk(item.Children, item.Name)
			}
		}
	}
	walk(docSyms, "")
	return out
}

func decodeWorkspaceSymbols(raw json.RawMessage, root string) []SymbolInfo {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var symInfos []wireSymbolInformation
	if err := json.Unmarshal(raw, &symInfos); err != nil {
		return nil
	}
	out := make([]SymbolInfo, 0, len(symInfos))
	for _, si := range symInfos {
		p, err := URIToPath(si.Location.URI)
		if err != nil {
			p = si.Location.URI
		}
		out = append(out, SymbolInfo{
			Name:          si.Name,
			Kind:          symbolKindName(si.Kind),
			ContainerName: si.ContainerName,
			FilePath:      p,
			RelPath:       relativeDisplayPath(root, p),
			Line:          si.Location.Range.Start.Line + 1,
			Column:        si.Location.Range.Start.Character + 1,
		})
	}
	return out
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

func flattenWorkspaceEdit(edit *WorkspaceEdit) (map[string][]TextEdit, error) {
	if edit == nil {
		return nil, nil
	}
	byPath := make(map[string][]TextEdit)
	for uri, edits := range edit.Changes {
		p, err := URIToPath(uri)
		if err != nil {
			return nil, err
		}
		byPath[p] = append(byPath[p], edits...)
	}
	for _, raw := range edit.DocumentChanges {
		var tde textDocumentEdit
		if err := json.Unmarshal(raw, &tde); err != nil {
			continue
		}
		if tde.TextDocument.URI == "" || len(tde.Edits) == 0 {
			continue
		}
		p, err := URIToPath(tde.TextDocument.URI)
		if err != nil {
			return nil, err
		}
		byPath[p] = append(byPath[p], tde.Edits...)
	}
	return byPath, nil
}

type stagedEdit struct {
	rel, display  string
	before, after string
	perm          os.FileMode
}

func (p *Pool) applyFileEdits(root string, c *client, byPath map[string][]TextEdit) ([]string, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("workspace root is required to apply LSP file edits")
	}
	canonRoot := filepath.Clean(root)
	if resolved, err := filepath.EvalSymlinks(canonRoot); err == nil {
		canonRoot = resolved
	}
	osRoot, err := os.OpenRoot(canonRoot)
	if err != nil {
		return nil, fmt.Errorf("open workspace root %q: %w", canonRoot, err)
	}
	defer func() { _ = osRoot.Close() }()

	staged, paths, err := p.stageFileEdits(osRoot, byPath)
	if err != nil {
		return nil, err
	}
	for i, edit := range staged {
		if err := writeFileAtomicInRoot(osRoot, edit.rel, edit.before, edit.after, edit.perm); err != nil {
			return restoreFileEdits(osRoot, staged[:i], fmt.Errorf("write %s: %w", edit.display, err))
		}
	}
	for i, target := range paths {
		if c != nil {
			_, _, _ = c.syncDocument(target, c.spec.LanguageID(target), staged[i].after, true)
		}
		paths[i] = staged[i].display
	}
	return paths, nil
}

func (p *Pool) stageFileEdits(root *os.Root, byPath map[string][]TextEdit) ([]stagedEdit, []string, error) {
	paths := make([]string, 0, len(byPath))
	for target := range byPath {
		paths = append(paths, target)
	}
	sort.Strings(paths)

	staged := make([]stagedEdit, len(paths))
	for i, target := range paths {
		edit, err := p.prepareFileEdit(root, target, byPath[target])
		if err != nil {
			return nil, nil, err
		}
		staged[i] = edit
	}
	return staged, paths, nil
}

func (p *Pool) prepareFileEdit(root *os.Root, target string, edits []TextEdit) (stagedEdit, error) {
	rel, display, err := p.resolveEditTarget(root.Name(), target)
	if err != nil {
		return stagedEdit{}, err
	}
	raw, perm, err := readEditTarget(root, rel)
	if err != nil {
		return stagedEdit{}, err
	}
	before := string(raw)
	after, err := applyTextEdits(before, edits)
	if err != nil {
		return stagedEdit{}, fmt.Errorf("apply edits to %s: %w", target, err)
	}
	return stagedEdit{rel: rel, display: display, before: before, after: after, perm: perm}, nil
}

func (p *Pool) resolveEditTarget(root, target string) (string, string, error) {
	if !isPathWithinRoot(root, target) {
		return "", "", fmt.Errorf("workspace edit path %q escapes workspace root", target)
	}
	if err := CheckRegularFile(target); err != nil {
		return "", "", err
	}
	if p.writeValidator != nil {
		if err := p.writeValidator(target); err != nil {
			return "", "", fmt.Errorf("workspace edit path %q denied: %w", target, err)
		}
	}
	canonTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", "", err
	}
	rel, err := filepath.Rel(root, canonTarget)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return "", "", fmt.Errorf("workspace edit path %q escapes workspace root", target)
	}
	return rel, relativeDisplayPath(root, canonTarget), nil
}

func restoreFileEdits(root *os.Root, written []stagedEdit, writeErr error) ([]string, error) {
	var remaining []string
	for _, edit := range written {
		if err := writeFileAtomicInRoot(root, edit.rel, edit.after, edit.before, edit.perm); err != nil {
			remaining = append(remaining, edit.display)
			writeErr = errors.Join(writeErr, fmt.Errorf("restore %s: %w", edit.display, err))
		}
	}
	return remaining, writeErr
}

func readEditTarget(root *os.Root, rel string) ([]byte, os.FileMode, error) {
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("workspace edit path %q is not a regular file", rel)
	}
	raw, err := root.ReadFile(rel)
	return raw, info.Mode().Perm(), err
}

func writeFileAtomicInRoot(root *os.Root, rel, before, after string, perm os.FileMode) error {
	dir := filepath.Dir(rel)
	base := filepath.Base(rel)
	var tmpRel string
	var f *os.File
	var err error
	for attempt := 0; attempt < 32; attempt++ {
		name := fmt.Sprintf(".webjjonku-lsp-%s-%d-%d.tmp", base, time.Now().UnixNano(), attempt)
		if dir != "." && dir != "" {
			tmpRel = filepath.Join(dir, name)
		} else {
			tmpRel = name
		}
		f, err = root.OpenFile(tmpRel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
		if err == nil {
			break
		}
	}
	if f == nil {
		return fmt.Errorf("create temp file for %s: %w", rel, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpRel)
		}
	}()
	if _, err := f.WriteString(after); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	current, mode, err := readEditTarget(root, rel)
	if err != nil {
		return err
	}
	if mode != perm || string(current) != before {
		return errors.New("workspace edit target changed")
	}
	if err := root.Rename(tmpRel, rel); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func applyTextEdits(content string, edits []TextEdit) (string, error) {
	if len(edits) == 0 {
		return content, nil
	}
	lineStarts := computeLineStarts(content)

	type byteSpan struct {
		start   int
		end     int
		newText string
	}
	spans := make([]byteSpan, 0, len(edits))
	for _, e := range edits {
		sOff := positionToByteOffset(content, lineStarts, e.Range.Start)
		eOff := positionToByteOffset(content, lineStarts, e.Range.End)
		if eOff < sOff {
			return "", fmt.Errorf("invalid edit range: end offset %d < start offset %d", eOff, sOff)
		}
		spans = append(spans, byteSpan{
			start:   sOff,
			end:     eOff,
			newText: e.NewText,
		})
	}

	sort.SliceStable(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start > spans[j].start
		}
		return spans[i].end > spans[j].end
	})

	for i := 1; i < len(spans); i++ {
		if spans[i].end > spans[i-1].start {
			return "", errors.New("overlapping text edits in workspace edit")
		}
	}

	out := content
	for _, sp := range spans {
		out = out[:sp.start] + sp.newText + out[sp.end:]
	}
	return out, nil
}

func computeLineStarts(content string) []int {
	starts := []int{0}
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

func positionToByteOffset(content string, lineStarts []int, pos Position) int {
	if pos.Line < 0 {
		return 0
	}
	if pos.Line >= len(lineStarts) {
		return len(content)
	}
	start := lineStarts[pos.Line]
	end := len(content)
	if pos.Line+1 < len(lineStarts) {
		end = lineStarts[pos.Line+1]
		if end > start && content[end-1] == '\n' {
			end--
		}
		if end > start && content[end-1] == '\r' {
			end--
		}
	}
	line := content[start:end]
	return start + utf16ColToByteOffset(line, pos.Character)
}

func formatDiagnosticsText(diags []Diagnostic, relPath, serverName string, degraded bool) string {
	if len(diags) == 0 {
		if degraded {
			return fmt.Sprintf("No diagnostics for %s (no language server available).", relPath)
		}
		if serverName != "" {
			return fmt.Sprintf("No diagnostics for %s (%s).", relPath, serverName)
		}
		return fmt.Sprintf("No diagnostics for %s.", relPath)
	}
	lines := make([]string, 0, len(diags))
	for _, d := range diags {
		lines = append(lines, FormatDiagnostic(d, relPath))
	}
	return strings.Join(lines, "\n")
}

func formatLocationsText(action string, locs []FileLocation) string {
	if len(locs) == 0 {
		return fmt.Sprintf("No %s results found.", action)
	}
	lines := make([]string, 0, len(locs))
	for _, loc := range locs {
		path := loc.RelPath
		if path == "" {
			path = loc.FilePath
		}
		lines = append(lines, fmt.Sprintf("%s:%d:%d", path, loc.Line, loc.Column))
	}
	return strings.Join(lines, "\n")
}

func formatSymbolsText(syms []SymbolInfo) string {
	if len(syms) == 0 {
		return "No symbols found."
	}
	lines := make([]string, 0, len(syms))
	for _, s := range syms {
		var b strings.Builder
		if s.Kind != "" {
			fmt.Fprintf(&b, "[%s] ", s.Kind)
		}
		if s.ContainerName != "" {
			fmt.Fprintf(&b, "%s.", s.ContainerName)
		}
		b.WriteString(s.Name)
		path := s.RelPath
		if path == "" {
			path = s.FilePath
		}
		if path != "" && s.Line > 0 {
			fmt.Fprintf(&b, " (%s:%d:%d)", path, s.Line, max(1, s.Column))
		}
		lines = append(lines, b.String())
	}
	return strings.Join(lines, "\n")
}

func formatWorkspaceEditText(action, root string, byPath map[string][]TextEdit, applied []string) string {
	paths := make([]string, 0, len(byPath))
	for p := range byPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	var b strings.Builder
	if len(applied) > 0 {
		fmt.Fprintf(&b, "Applied %s edits to %d file(s):", action, len(applied))
	} else {
		fmt.Fprintf(&b, "Planned %s edits for %d file(s):", action, len(paths))
	}
	for _, p := range paths {
		fmt.Fprintf(&b, "\n- %s (%d edits)", relativeDisplayPath(root, p), len(byPath[p]))
	}
	return b.String()
}

func formatCodeActionsText(actions []CodeAction, applied []string) string {
	if len(actions) == 0 {
		return "No code actions available."
	}
	var b strings.Builder
	for i, a := range actions {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d. %s", i+1, a.Title)
		if a.Kind != "" {
			fmt.Fprintf(&b, " [%s]", a.Kind)
		}
	}
	if len(applied) > 0 {
		fmt.Fprintf(&b, "\nApplied edits to: %s", strings.Join(applied, ", "))
	}
	return b.String()
}
