package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"gosuda.org/webjjonku/internal/platform"
	"gosuda.org/webjjonku/internal/security"
)

type openDoc struct {
	version int
	content string
	langID  string
}

type diagState struct {
	diags   []Diagnostic
	seq     uint64
	waiters map[chan struct{}]struct{}
}

type client struct {
	spec       ServerSpec
	rootDir    string
	binary     string
	cmd        *exec.Cmd
	pg         *platform.ProcessGroup
	conn       *rpcConn
	procCancel context.CancelFunc
	exitCh     chan struct{}
	reqTimeout time.Duration
	stopWG     sync.WaitGroup
	closing    atomic.Bool
	closeOnce  sync.Once
	closeErr   error

	syncing          chan struct{}
	mu               sync.Mutex
	docs             map[string]*openDoc
	diags            map[string]*diagState
	supportsPullDiag bool
}

type startOptions struct {
	spec       ServerSpec
	rootDir    string
	binary     string
	args       []string
	reqTimeout time.Duration
	baseEnv    []string
}

func startClient(ctx context.Context, opts startOptions) (*client, error) {
	c, err := opts.startProcess()
	if err != nil {
		return nil, err
	}
	initCtx, cancel := context.WithTimeout(ctx, opts.reqTimeout)
	defer cancel()
	if err := c.initialize(initCtx); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (opts startOptions) startProcess() (*client, error) {
	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, opts.binary, opts.args...)
	cmd.Dir = opts.rootDir
	baseEnv := opts.baseEnv
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}
	cmd.Env = append(security.ScrubEnv(baseEnv), opts.spec.Env...)
	cmd.Stderr = io.Discard

	stdin, err := cmd.StdinPipe()
	if err != nil {
		procCancel()
		return nil, fmt.Errorf("create stdin pipe: %w", err)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		procCancel()
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}
	cmd.Stdout = pw

	pg, err := platform.StartProcessGroup(cmd)
	if err != nil {
		_ = stdin.Close()
		_ = pr.Close()
		_ = pw.Close()
		procCancel()
		return nil, fmt.Errorf("start lsp process %s: %w", opts.spec.Name, err)
	}
	// Close the parent's write end immediately so pr sees EOF cleanly when the child exits,
	// and cmd.Wait() never closes pr out from under readLoop.
	_ = pw.Close()

	c := &client{
		spec:       opts.spec,
		rootDir:    opts.rootDir,
		binary:     opts.binary,
		cmd:        cmd,
		pg:         pg,
		procCancel: procCancel,
		reqTimeout: opts.reqTimeout,
		exitCh:     make(chan struct{}),
		docs:       make(map[string]*openDoc),
		diags:      make(map[string]*diagState),
	}

	go func() {
		_ = cmd.Wait()
		close(c.exitCh)
		procCancel()
	}()

	c.conn = newRPCConn(pr, stdin, c.handleNotification, c.handleServerRequest)
	c.stopWG.Go(c.stopProcess)
	return c, nil
}

func (c *client) initialize(ctx context.Context) error {
	params := c.initializeParams()

	var initRes struct {
		Capabilities struct {
			DiagnosticProvider json.RawMessage `json:"diagnosticProvider"`
		} `json:"capabilities"`
	}
	if err := c.conn.Call(ctx, "initialize", params, &initRes); err != nil {
		return fmt.Errorf("lsp initialize %s: %w", c.spec.Name, err)
	}

	trimmed := string(initRes.Capabilities.DiagnosticProvider)
	if trimmed != "" && trimmed != "null" && trimmed != "false" {
		c.mu.Lock()
		c.supportsPullDiag = true
		c.mu.Unlock()
	}

	if err := c.conn.notify(ctx, "initialized", map[string]any{}); err != nil {
		return fmt.Errorf("lsp initialized %s: %w", c.spec.Name, err)
	}
	return nil
}

func (c *client) initializeParams() map[string]any {
	rootURI := PathToURI(c.rootDir)
	params := map[string]any{
		"processId": os.Getpid(),
		"clientInfo": map[string]any{
			"name":    "webjjonku",
			"version": "1.0.0",
		},
		"rootUri": rootURI,
		"workspaceFolders": []map[string]any{
			{
				"uri":  rootURI,
				"name": filepath.Base(c.rootDir),
			},
		},
		"capabilities": c.clientCapabilities(),
	}
	if c.spec.InitOptions != nil {
		params["initializationOptions"] = c.spec.InitOptions
	}
	return params
}

func (c *client) clientCapabilities() map[string]any {
	return map[string]any{
		"textDocument": c.textDocumentCaps(),
		"workspace": map[string]any{
			"configuration":    true,
			"workspaceFolders": true,
			"workspaceEdit": map[string]any{
				"documentChanges": true,
			},
			"symbol": map[string]any{},
		},
	}
}

func (c *client) textDocumentCaps() map[string]any {
	return map[string]any{
		"synchronization": map[string]any{
			"didSave": true,
		},
		"publishDiagnostics": map[string]any{
			"relatedInformation": true,
			"versionSupport":     true,
		},
		"diagnostic": map[string]any{
			"dynamicRegistration": false,
		},
		"definition": map[string]any{
			"linkSupport": true,
		},
		"typeDefinition": map[string]any{
			"linkSupport": true,
		},
		"implementation": map[string]any{
			"linkSupport": true,
		},
		"references": map[string]any{},
		"hover": map[string]any{
			"contentFormat": []string{"markdown", "plaintext"},
		},
		"documentSymbol": map[string]any{
			"hierarchicalDocumentSymbolSupport": true,
		},
		"rename": map[string]any{
			"prepareSupport": false,
		},
		"codeAction": map[string]any{
			"codeActionLiteralSupport": map[string]any{
				"codeActionKind": map[string]any{
					"valueSet": []string{
						"quickfix",
						"refactor",
						"refactor.extract",
						"refactor.inline",
						"refactor.rewrite",
						"source",
						"source.organizeImports",
						"source.fixAll",
					},
				},
			},
		},
	}
}

func (c *client) handleNotification(method string, params json.RawMessage) {
	if method != "textDocument/publishDiagnostics" {
		return
	}
	var payload publishDiagnosticsParams
	if err := json.Unmarshal(params, &payload); err != nil {
		return
	}
	absPath, err := URIToPath(payload.URI)
	if err != nil {
		absPath = payload.URI
	}
	canonURI := canonicalDocURI(payload.URI)
	diags := convertWireDiagnostics(absPath, c.rootDir, payload.Diagnostics)

	c.mu.Lock()
	st := c.ensureDiagStateLocked(canonURI)
	st.diags = diags
	st.seq++
	for ch := range st.waiters {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	c.mu.Unlock()
}

func (c *client) handleServerRequest(method string, params json.RawMessage) (any, *rpcError) {
	switch method {
	case "workspace/configuration":
		return configurationResult(params), nil
	case "client/registerCapability",
		"client/unregisterCapability",
		"window/workDoneProgress/create",
		"window/showMessageRequest":
		return nil, nil
	case "workspace/applyEdit":
		return map[string]any{"applied": false}, nil
	default:
		return nil, nil
	}
}

func configurationResult(params json.RawMessage) []any {
	var req struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(params, &req); err != nil {
		return []any{}
	}
	return make([]any, len(req.Items))
}

func (c *client) ensureDiagStateLocked(uri string) *diagState {
	st, ok := c.diags[uri]
	if !ok {
		st = &diagState{
			waiters: make(map[chan struct{}]struct{}),
		}
		c.diags[uri] = st
	}
	return st
}

func (c *client) isAlive() bool {
	if c.closing.Load() {
		return false
	}
	select {
	case <-c.exitCh:
		return false
	case <-c.conn.done:
		return false
	default:
		return true
	}
}

func (c *client) status() ServerStatus {
	pid := 0
	if c.pg != nil {
		pid = c.pg.PID()
	}
	return ServerStatus{
		Name:    c.spec.Name,
		Root:    c.rootDir,
		Command: c.binary,
		Running: c.isAlive(),
		PID:     pid,
	}
}

type documentSync struct {
	path, langID, content string
	save                  bool
}

func (c *client) syncDocument(absPath, langID, content string, sendSave bool) (string, uint64, error) {
	return c.syncDocumentContext(context.Background(), documentSync{path: absPath, langID: langID, content: content, save: sendSave})
}

func (c *client) syncDocumentContext(ctx context.Context, change documentSync) (string, uint64, error) {
	timeout := c.reqTimeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c.mu.Lock()
	if c.syncing == nil {
		c.syncing = make(chan struct{}, 1)
	}
	c.mu.Unlock()
	select {
	case c.syncing <- struct{}{}:
		defer func() { <-c.syncing }()
	case <-ctx.Done():
		return "", 0, ctx.Err()
	case <-c.conn.done:
		return "", 0, errRPCClosed
	}
	if !c.isAlive() {
		return "", 0, errRPCClosed
	}
	uri := PathToURI(change.path)
	c.mu.Lock()
	beforeSeq := c.ensureDiagStateLocked(uri).seq
	c.mu.Unlock()

	if err := c.updateDocument(ctx, uri, change); err != nil {
		return uri, beforeSeq, err
	}
	if change.save {
		saveParams := map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"text":         change.content,
		}
		if err := c.conn.notify(ctx, "textDocument/didSave", saveParams); err != nil {
			return uri, beforeSeq, err
		}
	}
	return uri, beforeSeq, nil
}

func (c *client) updateDocument(ctx context.Context, uri string, change documentSync) error {
	doc := c.docs[uri]
	if doc == nil {
		openParams := map[string]any{
			"textDocument": map[string]any{
				"uri":        uri,
				"languageId": change.langID,
				"version":    1,
				"text":       change.content,
			},
		}
		if err := c.conn.notify(ctx, "textDocument/didOpen", openParams); err != nil {
			return err
		}
		c.docs[uri] = &openDoc{version: 1, content: change.content, langID: change.langID}
		return nil
	}
	if doc.content == change.content && !change.save {
		return nil
	}
	changeParams := map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": doc.version + 1},
		"contentChanges": []map[string]any{{"text": change.content}},
	}
	if err := c.conn.notify(ctx, "textDocument/didChange", changeParams); err != nil {
		return err
	}
	doc.version++
	doc.content = change.content
	return nil
}

func (c *client) waitDiagnostics(ctx context.Context, absPath, uri string, afterSeq uint64, timeout, settle time.Duration) []Diagnostic {
	timeout, settle = diagnosticTiming(timeout, settle)
	if diags, ok := c.tryPullDiagnostics(ctx, absPath, uri, timeout); ok {
		return diags
	}
	waiter := c.registerDiagWaiter(uri, afterSeq, timeout, settle)
	defer c.removeDiagWaiter(uri, waiter.ch)
	return c.awaitDiagnostics(ctx, uri, waiter)
}

func diagnosticTiming(timeout, settle time.Duration) (time.Duration, time.Duration) {
	if timeout <= 0 {
		timeout = defaultDiagnosticTimeout
	}
	if settle <= 0 {
		settle = defaultDiagnosticSettle
	}
	if settle > timeout {
		settle = timeout
	}
	return timeout, settle
}

func (c *client) tryPullDiagnostics(ctx context.Context, absPath, uri string, timeout time.Duration) ([]Diagnostic, bool) {
	c.mu.Lock()
	pull := c.supportsPullDiag
	c.mu.Unlock()
	if !pull {
		return nil, false
	}
	pullCtx, cancel := context.WithTimeout(ctx, timeout)
	var report pullDiagnosticReport
	err := c.conn.Call(pullCtx, "textDocument/diagnostic", map[string]any{
		"textDocument": map[string]any{"uri": uri},
	}, &report)
	cancel()
	if err != nil {
		return nil, false
	}
	if report.Kind == "full" {
		diags := convertWireDiagnostics(absPath, c.rootDir, report.Items)
		c.mu.Lock()
		st := c.ensureDiagStateLocked(uri)
		st.diags = diags
		st.seq++
		c.mu.Unlock()
		return cloneDiagnostics(diags), true
	}
	if report.Kind == "unchanged" {
		return c.cachedDiagnostics(uri), true
	}
	return nil, false
}

type diagWaiter struct {
	ch       chan struct{}
	updated  bool
	afterSeq uint64
	timeout  time.Duration
	settle   time.Duration
}

func (c *client) registerDiagWaiter(uri string, afterSeq uint64, timeout, settle time.Duration) diagWaiter {
	notifyCh := make(chan struct{}, 1)
	c.mu.Lock()
	st := c.ensureDiagStateLocked(uri)
	st.waiters[notifyCh] = struct{}{}
	updated := st.seq > afterSeq
	c.mu.Unlock()
	return diagWaiter{ch: notifyCh, updated: updated, afterSeq: afterSeq, timeout: timeout, settle: settle}
}

func (c *client) removeDiagWaiter(uri string, ch chan struct{}) {
	c.mu.Lock()
	if cur, ok := c.diags[uri]; ok {
		delete(cur.waiters, ch)
	}
	c.mu.Unlock()
}

func (c *client) awaitDiagnostics(ctx context.Context, uri string, waiter diagWaiter) []Diagnostic {
	deadlineTimer := time.NewTimer(waiter.timeout)
	defer deadlineTimer.Stop()

	settle := time.NewTimer(waiter.settle)
	defer settle.Stop()
	if !waiter.updated {
		settle.Stop()
	}

	for {
		select {
		case <-waiter.ch:
			c.mu.Lock()
			updated := c.ensureDiagStateLocked(uri).seq > waiter.afterSeq
			c.mu.Unlock()
			if updated {
				settle.Reset(waiter.settle)
			}
		case <-settle.C:
			return c.cachedDiagnostics(uri)
		case <-deadlineTimer.C:
			return c.cachedDiagnostics(uri)
		case <-ctx.Done():
			return c.cachedDiagnostics(uri)
		case <-c.exitCh:
			return c.cachedDiagnostics(uri)
		case <-c.conn.done:
			return c.cachedDiagnostics(uri)
		}
	}
}

func (c *client) cachedDiagnostics(uri string) []Diagnostic {
	c.mu.Lock()
	defer c.mu.Unlock()
	st, ok := c.diags[uri]
	if !ok {
		return nil
	}
	return cloneDiagnostics(st.diags)
}

func (c *client) Close() error {
	c.closeOnce.Do(c.closeClient)
	return c.closeErr
}

func (c *client) closeClient() {
	c.closing.Store(true)
	if c.conn == nil {
		return
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	_ = c.conn.Call(shutCtx, "shutdown", nil, nil)
	cancel()
	exitCtx, cancelExit := context.WithTimeout(context.Background(), 300*time.Millisecond)
	_ = c.conn.notify(exitCtx, "exit", nil)
	cancelExit()
	_ = c.conn.Close()
	c.stopWG.Wait()
}

func (c *client) stopProcess() {
	select {
	case <-c.exitCh:
	case <-c.conn.done:
		select {
		case <-c.exitCh:
		case <-time.After(150 * time.Millisecond):
			c.closeErr = c.pg.Kill()
		}
	}
	_ = c.pg.Close()
	c.procCancel()
	select {
	case <-c.exitCh:
	case <-time.After(500 * time.Millisecond):
	}
	select {
	case <-c.conn.readDone:
	case <-time.After(500 * time.Millisecond):
		_ = c.conn.Close()
	}
}

func canonicalDocURI(rawURI string) string {
	p, err := URIToPath(rawURI)
	if err != nil {
		return rawURI
	}
	return PathToURI(p)
}

func convertWireDiagnostics(absPath, rootDir string, items []wireDiagnostic) []Diagnostic {
	if len(items) == 0 {
		return nil
	}
	rel := relativeDisplayPath(rootDir, absPath)
	out := make([]Diagnostic, 0, len(items))
	for _, wd := range items {
		sev := wd.Severity
		if sev < SeverityError || sev > SeverityHint {
			sev = SeverityError
		}
		out = append(out, Diagnostic{
			FilePath:  absPath,
			RelPath:   rel,
			Line:      wd.Range.Start.Line + 1,
			Column:    wd.Range.Start.Character + 1,
			EndLine:   wd.Range.End.Line + 1,
			EndColumn: wd.Range.End.Character + 1,
			Severity:  sev,
			Source:    wd.Source,
			Code:      decodeDiagnosticCode(wd.Code),
			Message:   normalizeDiagMessage(wd.Message),
		})
	}
	SortDiagnostics(out)
	return out
}

func cloneDiagnostics(in []Diagnostic) []Diagnostic {
	if len(in) == 0 {
		return nil
	}
	out := make([]Diagnostic, len(in))
	copy(out, in)
	return out
}
