package lsp

import (
	"context"
	"encoding/json"
	"errors"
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
	closing    atomic.Bool
	closeOnce  sync.Once
	closeErr   error

	syncMu           sync.Mutex // serializes syncDocument didOpen/didChange/didSave wire order
	mu               sync.Mutex // guards docs, diags, supportsPullDiag
	docs             map[string]*openDoc
	diags            map[string]*diagState
	supportsPullDiag bool
}

func startClient(
	ctx context.Context,
	spec ServerSpec,
	rootDir string,
	binary string,
	args []string,
	reqTimeout time.Duration,
	baseEnv []string,
) (*client, error) {
	procCtx, procCancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, binary, args...)
	cmd.Dir = rootDir
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}
	cmd.Env = append(security.ScrubEnv(baseEnv), spec.Env...)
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
		return nil, fmt.Errorf("start lsp process %s: %w", spec.Name, err)
	}
	// Close the parent's write end immediately so pr sees EOF cleanly when the child exits,
	// and cmd.Wait() never closes pr out from under readLoop.
	_ = pw.Close()

	c := &client{
		spec:       spec,
		rootDir:    rootDir,
		binary:     binary,
		cmd:        cmd,
		pg:         pg,
		procCancel: procCancel,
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

	initCtx, cancel := context.WithTimeout(ctx, reqTimeout)
	defer cancel()
	if err := c.initialize(initCtx); err != nil {
		_ = c.Close()
		return nil, err
	}
	return c, nil
}

func (c *client) initialize(ctx context.Context) error {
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
		"capabilities": map[string]any{
			"textDocument": map[string]any{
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
			},
			"workspace": map[string]any{
				"configuration":    true,
				"workspaceFolders": true,
				"workspaceEdit": map[string]any{
					"documentChanges": true,
				},
				"symbol": map[string]any{},
			},
		},
	}
	if c.spec.InitOptions != nil {
		params["initializationOptions"] = c.spec.InitOptions
	}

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

	if err := c.conn.Notify("initialized", map[string]any{}); err != nil {
		return fmt.Errorf("lsp initialized %s: %w", c.spec.Name, err)
	}
	return nil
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
		var req struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(params, &req); err != nil || len(req.Items) == 0 {
			return []any{}, nil
		}
		out := make([]any, len(req.Items))
		return out, nil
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

// syncDocument opens or updates absPath in the LSP server and optionally sends didSave.
// It returns the canonical document URI and the diagnostic sequence counter captured before sending.
func (c *client) syncDocument(absPath, langID, content string, sendSave bool) (string, uint64, error) {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	if !c.isAlive() {
		return "", 0, errors.New("lsp client is closed")
	}
	uri := PathToURI(absPath)

	c.mu.Lock()
	beforeSeq := c.ensureDiagStateLocked(uri).seq
	doc, exists := c.docs[uri]
	if !exists {
		doc = &openDoc{
			version: 1,
			content: content,
			langID:  langID,
		}
		c.docs[uri] = doc
		c.mu.Unlock()

		openParams := map[string]any{
			"textDocument": map[string]any{
				"uri":        uri,
				"languageId": langID,
				"version":    1,
				"text":       content,
			},
		}
		if err := c.conn.Notify("textDocument/didOpen", openParams); err != nil {
			c.mu.Lock()
			delete(c.docs, uri)
			c.mu.Unlock()
			return uri, beforeSeq, err
		}
	} else {
		changed := doc.content != content
		if changed || sendSave {
			doc.version++
			doc.content = content
			ver := doc.version
			c.mu.Unlock()

			changeParams := map[string]any{
				"textDocument": map[string]any{
					"uri":     uri,
					"version": ver,
				},
				"contentChanges": []map[string]any{
					{"text": content},
				},
			}
			if err := c.conn.Notify("textDocument/didChange", changeParams); err != nil {
				return uri, beforeSeq, err
			}
		} else {
			c.mu.Unlock()
		}
	}

	if sendSave {
		saveParams := map[string]any{
			"textDocument": map[string]any{
				"uri": uri,
			},
			"text": content,
		}
		if err := c.conn.Notify("textDocument/didSave", saveParams); err != nil {
			return uri, beforeSeq, err
		}
	}
	return uri, beforeSeq, nil
}

func (c *client) waitDiagnostics(ctx context.Context, absPath, uri string, afterSeq uint64, timeout, settle time.Duration) []Diagnostic {
	if timeout <= 0 {
		timeout = defaultDiagnosticTimeout
	}
	if settle <= 0 {
		settle = defaultDiagnosticSettle
	}
	if settle > timeout {
		settle = timeout
	}

	c.mu.Lock()
	pull := c.supportsPullDiag
	c.mu.Unlock()

	if pull {
		pullCtx, cancel := context.WithTimeout(ctx, timeout)
		var report pullDiagnosticReport
		err := c.conn.Call(pullCtx, "textDocument/diagnostic", map[string]any{
			"textDocument": map[string]any{"uri": uri},
		}, &report)
		cancel()
		if err == nil {
			if report.Kind == "full" {
				diags := convertWireDiagnostics(absPath, c.rootDir, report.Items)
				c.mu.Lock()
				st := c.ensureDiagStateLocked(uri)
				st.diags = diags
				st.seq++
				c.mu.Unlock()
				return cloneDiagnostics(diags)
			}
			if report.Kind == "unchanged" {
				return c.cachedDiagnostics(uri)
			}
		}
	}

	notifyCh := make(chan struct{}, 1)
	c.mu.Lock()
	st := c.ensureDiagStateLocked(uri)
	st.waiters[notifyCh] = struct{}{}
	updated := st.seq > afterSeq
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		if cur, ok := c.diags[uri]; ok {
			delete(cur.waiters, notifyCh)
		}
		c.mu.Unlock()
	}()

	deadlineTimer := time.NewTimer(timeout)
	defer deadlineTimer.Stop()

	var settleTimer *time.Timer
	var settleC <-chan time.Time
	resetSettle := func() {
		if settleTimer == nil {
			settleTimer = time.NewTimer(settle)
			settleC = settleTimer.C
			return
		}
		if !settleTimer.Stop() {
			select {
			case <-settleTimer.C:
			default:
			}
		}
		settleTimer.Reset(settle)
		settleC = settleTimer.C
	}
	defer func() {
		if settleTimer != nil {
			settleTimer.Stop()
		}
	}()

	if updated {
		resetSettle()
	}

	for {
		select {
		case <-notifyCh:
			c.mu.Lock()
			hasNew := c.ensureDiagStateLocked(uri).seq > afterSeq
			c.mu.Unlock()
			if hasNew {
				resetSettle()
			}
		case <-settleC:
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
	c.closeOnce.Do(func() {
		c.closing.Store(true)

		if c.conn != nil {
			shutCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			_ = c.conn.Call(shutCtx, "shutdown", nil, nil)
			cancel()
			_ = c.conn.Notify("exit", nil)
			_ = c.conn.Close()
		}

		if c.pg != nil {
			select {
			case <-c.exitCh:
			case <-time.After(150 * time.Millisecond):
				c.closeErr = c.pg.Kill()
			}
			_ = c.pg.Close()
		}

		if c.procCancel != nil {
			c.procCancel()
		}

		select {
		case <-c.exitCh:
		case <-time.After(500 * time.Millisecond):
		}
		if c.conn != nil {
			select {
			case <-c.conn.done:
			case <-time.After(500 * time.Millisecond):
				_ = c.conn.closeReader()
				select {
				case <-c.conn.done:
				case <-time.After(200 * time.Millisecond):
				}
			}
			_ = c.conn.closeReader()
			c.conn.handlerWG.Wait()
		}
	})
	return c.closeErr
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
