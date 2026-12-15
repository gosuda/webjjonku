package lsp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("GO_WANT_MOCK_LSP") == "1" {
		runMockLSPServer()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type mockDocSyncState struct {
	opened      bool
	lastVersion int
}

type mockHandler func(msg rpcMessage) bool

type mockServer struct {
	pullMode        bool
	debounceMode    bool
	serverReqs      bool
	strictSync      bool
	exitAfterHover  bool
	editTargetURI   string
	slowMs          int
	docs            map[string]string
	syncStates      map[string]*mockDocSyncState
	syncViolations  []string
	docsMu          sync.Mutex
	writeMu         sync.Mutex
	nextServerReqID int64
	handlers        map[string]mockHandler
}

func newMockServer() *mockServer {
	slowMs, _ := strconv.Atoi(os.Getenv("MOCK_LSP_SLOW_DIAG_MS"))
	s := &mockServer{
		pullMode:        os.Getenv("MOCK_LSP_PULL") == "1",
		debounceMode:    os.Getenv("MOCK_LSP_DEBOUNCE") == "1",
		serverReqs:      os.Getenv("MOCK_LSP_SERVER_REQUESTS") == "1",
		strictSync:      os.Getenv("MOCK_LSP_STRICT_SYNC") == "1",
		exitAfterHover:  os.Getenv("MOCK_LSP_EXIT_AFTER_HOVER") == "1",
		editTargetURI:   os.Getenv("MOCK_LSP_EDIT_TARGET_URI"),
		slowMs:          slowMs,
		docs:            make(map[string]string),
		syncStates:      make(map[string]*mockDocSyncState),
		nextServerReqID: 9000,
	}
	s.handlers = map[string]mockHandler{
		"initialize":                  s.handleInitialize,
		"initialized":                 s.handleInitialized,
		"shutdown":                    s.handleShutdown,
		"exit":                        func(rpcMessage) bool { return false },
		"textDocument/didOpen":        s.handleDidOpen,
		"textDocument/didChange":      s.handleDidChange,
		"textDocument/didSave":        s.handleDidSave,
		"textDocument/diagnostic":     s.handleDiagnostic,
		"textDocument/definition":     s.handleDefinition,
		"textDocument/typeDefinition": s.handleTypeDefinition,
		"textDocument/implementation": s.handleImplementation,
		"textDocument/references":     s.handleReferences,
		"textDocument/hover":          s.handleHover,
		"textDocument/documentSymbol": s.handleDocumentSymbol,
		"workspace/symbol":            s.handleWorkspaceSymbol,
		"textDocument/rename":         s.handleRename,
		"textDocument/codeAction":     s.handleCodeAction,
	}
	return s
}

func runMockLSPServer() {
	s := newMockServer()
	reader := bufio.NewReaderSize(os.Stdin, 64*1024)
	for {
		body, err := readFrame(reader)
		if err != nil {
			return
		}
		var msg rpcMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			continue
		}
		// Ignore client responses to server-to-client requests.
		if msg.Method == "" {
			continue
		}
		if !s.dispatch(msg) {
			return
		}
	}
}

func (s *mockServer) dispatch(msg rpcMessage) bool {
	if handler, ok := s.handlers[msg.Method]; ok {
		return handler(msg)
	}
	if len(msg.ID) > 0 {
		s.send(map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"result":  nil,
		})
	}
	return true
}

func (s *mockServer) send(msg any) {
	payload, err := json.Marshal(msg)
	if err != nil {
		return
	}
	s.writeMu.Lock()
	_ = writeFrame(os.Stdout, payload)
	s.writeMu.Unlock()
}

func (s *mockServer) recordSyncViolationLocked(msg string) {
	s.syncViolations = append(s.syncViolations, msg)
}

func (s *mockServer) ensureSyncStateLocked(uri string) *mockDocSyncState {
	st, ok := s.syncStates[uri]
	if !ok {
		st = &mockDocSyncState{}
		s.syncStates[uri] = st
	}
	return st
}

func (s *mockServer) sendServerReq(method string, params any) {
	s.nextServerReqID++
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      s.nextServerReqID,
		"method":  method,
		"params":  params,
	})
}

func (s *mockServer) docText(uri string) string {
	s.docsMu.Lock()
	defer s.docsMu.Unlock()
	return s.docs[uri]
}

func (s *mockServer) firstDocURI() string {
	s.docsMu.Lock()
	defer s.docsMu.Unlock()
	for uri := range s.docs {
		return uri
	}
	return ""
}

func (s *mockServer) editTarget(uri string) string {
	if s.editTargetURI != "" {
		return s.editTargetURI
	}
	return uri
}

func mockDiagsForDoc(text string) []wireDiagnostic {
	var diags []wireDiagnostic
	for idx, line := range splitLines(text) {
		diags = append(diags, mockDiagsForLine(idx, line)...)
	}
	return diags
}

func mockDiagsForLine(idx int, line string) []wireDiagnostic {
	var diags []wireDiagnostic
	if _, after, ok := strings.Cut(line, "// DIAG_ERR:"); ok {
		diags = append(diags, wireDiagnostic{
			Range: Range{
				Start: Position{Line: idx, Character: 0},
				End:   Position{Line: idx, Character: len(line)},
			},
			Severity: SeverityError,
			Code:     json.RawMessage(`"E100"`),
			Source:   "mocklsp",
			Message:  strings.TrimSpace(after),
		})
	}
	if _, after, ok := strings.Cut(line, "// DIAG_WARN:"); ok {
		diags = append(diags, wireDiagnostic{
			Range: Range{
				Start: Position{Line: idx, Character: 2},
				End:   Position{Line: idx, Character: len(line)},
			},
			Severity: SeverityWarning,
			Code:     json.RawMessage(`200`),
			Source:   "mocklsp",
			Message:  strings.TrimSpace(after),
		})
	}
	if _, after, ok := strings.Cut(line, "// DIAG_BULK:"); ok {
		n, _ := strconv.Atoi(strings.TrimSpace(after))
		for i := range n {
			diags = append(diags, wireDiagnostic{
				Range: Range{
					Start: Position{Line: idx, Character: i},
					End:   Position{Line: idx, Character: i + 1},
				},
				Severity: SeverityError,
				Code:     json.RawMessage(fmt.Sprintf(`"B%02d"`, i+1)),
				Source:   "mocklsp",
				Message:  fmt.Sprintf("bulk diagnostic %02d", i+1),
			})
		}
	}
	return diags
}

func (s *mockServer) sendPublishDiags(uri string, diags []wireDiagnostic) {
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/publishDiagnostics",
		"params": map[string]any{
			"uri":         uri,
			"diagnostics": diags,
		},
	})
}

func (s *mockServer) publishDiags(uri, text string) {
	if s.pullMode {
		return
	}
	diags := mockDiagsForDoc(text)
	if s.slowMs > 0 {
		s.publishSlow(uri, diags)
		return
	}
	if s.debounceMode {
		s.publishDebounce(uri, diags)
		return
	}
	s.sendPublishDiags(uri, diags)
}

func (s *mockServer) publishSlow(uri string, diags []wireDiagnostic) {
	go func() {
		time.Sleep(time.Duration(s.slowMs) * time.Millisecond)
		s.sendPublishDiags(uri, diags)
	}()
}

func (s *mockServer) publishDebounce(uri string, diags []wireDiagnostic) {
	go func() {
		time.Sleep(10 * time.Millisecond)
		s.sendPublishDiags(uri, []wireDiagnostic{
			{
				Range:    Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 1}},
				Severity: SeverityWarning,
				Source:   "mocklsp",
				Message:  "transient wave 1",
			},
		})
		time.Sleep(50 * time.Millisecond)
		s.sendPublishDiags(uri, diags)
	}()
}

func (s *mockServer) handleInitialize(msg rpcMessage) bool {
	caps := map[string]any{
		"textDocumentSync":        1,
		"definitionProvider":      true,
		"typeDefinitionProvider":  true,
		"implementationProvider":  true,
		"referencesProvider":      true,
		"hoverProvider":           true,
		"documentSymbolProvider":  true,
		"workspaceSymbolProvider": true,
		"renameProvider":          true,
		"codeActionProvider":      true,
	}
	if s.pullMode {
		caps["diagnosticProvider"] = map[string]any{
			"interFileDependencies": false,
			"workspaceDiagnostics":  false,
		}
	}
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result": map[string]any{
			"capabilities": caps,
		},
	})
	return true
}

func (s *mockServer) handleInitialized(rpcMessage) bool {
	if s.serverReqs {
		s.sendServerReq("workspace/configuration", map[string]any{
			"items": []map[string]any{{"section": "mocklsp"}},
		})
		s.sendServerReq("client/registerCapability", map[string]any{
			"registrations": []map[string]any{{"id": "1", "method": "workspace/didChangeWatchedFiles"}},
		})
		s.sendServerReq("window/workDoneProgress/create", map[string]any{
			"token": "idx-1",
		})
	}
	return true
}

func (s *mockServer) handleShutdown(msg rpcMessage) bool {
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result":  nil,
	})
	return true
}

func (s *mockServer) handleDidOpen(msg rpcMessage) bool {
	var p struct {
		TextDocument struct {
			URI     string `json:"uri"`
			Version int    `json:"version"`
			Text    string `json:"text"`
		} `json:"textDocument"`
	}
	if err := json.Unmarshal(msg.Params, &p); err == nil {
		s.docsMu.Lock()
		if s.strictSync {
			st := s.ensureSyncStateLocked(p.TextDocument.URI)
			if st.opened {
				s.recordSyncViolationLocked(fmt.Sprintf("duplicate didOpen for %s", p.TextDocument.URI))
			}
			if p.TextDocument.Version != 1 {
				s.recordSyncViolationLocked(fmt.Sprintf("didOpen version=%d want 1 for %s", p.TextDocument.Version, p.TextDocument.URI))
			}
			st.opened = true
			st.lastVersion = p.TextDocument.Version
		}
		s.docs[p.TextDocument.URI] = p.TextDocument.Text
		s.docsMu.Unlock()
	}
	return true
}

func (s *mockServer) handleDidChange(msg rpcMessage) bool {
	var p struct {
		TextDocument struct {
			URI     string `json:"uri"`
			Version int    `json:"version"`
		} `json:"textDocument"`
		ContentChanges []struct {
			Text string `json:"text"`
		} `json:"contentChanges"`
	}
	if err := json.Unmarshal(msg.Params, &p); err == nil && len(p.ContentChanges) > 0 {
		s.docsMu.Lock()
		if s.strictSync {
			st := s.ensureSyncStateLocked(p.TextDocument.URI)
			if !st.opened {
				s.recordSyncViolationLocked(fmt.Sprintf("didChange(v%d) before didOpen for %s", p.TextDocument.Version, p.TextDocument.URI))
			} else if p.TextDocument.Version <= st.lastVersion {
				s.recordSyncViolationLocked(fmt.Sprintf("non-monotonic didChange version %d <= %d for %s", p.TextDocument.Version, st.lastVersion, p.TextDocument.URI))
			}
			st.lastVersion = p.TextDocument.Version
		}
		s.docs[p.TextDocument.URI] = p.ContentChanges[len(p.ContentChanges)-1].Text
		s.docsMu.Unlock()
	}
	return true
}

func (s *mockServer) handleDidSave(msg rpcMessage) bool {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(msg.Params, &p); err == nil {
		text := p.Text
		s.docsMu.Lock()
		if s.strictSync {
			st := s.ensureSyncStateLocked(p.TextDocument.URI)
			if !st.opened {
				s.recordSyncViolationLocked(fmt.Sprintf("didSave before didOpen for %s", p.TextDocument.URI))
			}
		}
		if text == "" {
			text = s.docs[p.TextDocument.URI]
		} else {
			s.docs[p.TextDocument.URI] = text
		}
		s.docsMu.Unlock()
		s.publishDiags(p.TextDocument.URI, text)
	}
	return true
}

func (s *mockServer) handleDiagnostic(msg rpcMessage) bool {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result": map[string]any{
			"kind":  "full",
			"items": mockDiagsForDoc(s.docText(p.TextDocument.URI)),
		},
	})
	return true
}

func (s *mockServer) handleDefinition(msg rpcMessage) bool {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Position Position `json:"position"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result": []wireLocationLink{
			{
				TargetURI:            p.TextDocument.URI,
				TargetRange:          Range{Start: Position{Line: 1, Character: 0}, End: Position{Line: 1, Character: 10}},
				TargetSelectionRange: Range{Start: Position{Line: 1, Character: 5}, End: Position{Line: 1, Character: 10}},
			},
		},
	})
	return true
}

func (s *mockServer) handleTypeDefinition(msg rpcMessage) bool {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result": wireLocation{
			URI:   p.TextDocument.URI,
			Range: Range{Start: Position{Line: 2, Character: 5}, End: Position{Line: 2, Character: 12}},
		},
	})
	return true
}

func (s *mockServer) handleImplementation(msg rpcMessage) bool {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result": []wireLocation{
			{
				URI:   p.TextDocument.URI,
				Range: Range{Start: Position{Line: 3, Character: 0}, End: Position{Line: 3, Character: 8}},
			},
		},
	})
	return true
}

func (s *mockServer) handleReferences(msg rpcMessage) bool {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Position Position `json:"position"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result": []wireLocation{
			{
				URI:   p.TextDocument.URI,
				Range: Range{Start: p.Position, End: Position{Line: p.Position.Line, Character: p.Position.Character + 3}},
			},
			{
				URI:   p.TextDocument.URI,
				Range: Range{Start: Position{Line: 4, Character: 1}, End: Position{Line: 4, Character: 4}},
			},
		},
	})
	return true
}

func (s *mockServer) reportSyncViolations(id json.RawMessage) bool {
	if !s.strictSync {
		return false
	}
	s.docsMu.Lock()
	violations := append([]string(nil), s.syncViolations...)
	s.docsMu.Unlock()
	if len(violations) == 0 {
		return false
	}
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": &rpcError{
			Code:    -32000,
			Message: "sync violations: " + strings.Join(violations, "; "),
		},
	})
	return true
}

func (s *mockServer) sendBurstDiags(uri string) {
	// Emit diagnostic-heavy notifications before the final hover response so
	// readLoop is busy parsing batch 1 while batch 2 + hover sit in the pipe
	// and the child exits immediately, exposing cmd.StdoutPipe() vs cmd.Wait().
	batchDiags := make([]wireDiagnostic, 20)
	for j := range batchDiags {
		batchDiags[j] = wireDiagnostic{
			Range:    Range{Start: Position{Line: j, Character: 0}, End: Position{Line: j, Character: 5}},
			Severity: SeverityWarning,
			Source:   "mocklsp",
			Message:  fmt.Sprintf("burst diagnostic %02d", j),
		}
	}
	for range 64 {
		s.sendPublishDiags(uri, batchDiags)
	}
}

func (s *mockServer) handleHover(msg rpcMessage) bool {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Position Position `json:"position"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	if s.reportSyncViolations(msg.ID) {
		return true
	}
	if s.exitAfterHover {
		s.sendBurstDiags(p.TextDocument.URI)
	}
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result": map[string]any{
			"contents": map[string]any{
				"kind":  "markdown",
				"value": fmt.Sprintf("한글 hover 🚀 at line=%d col=%d", p.Position.Line, p.Position.Character),
			},
		},
	})
	if s.exitAfterHover {
		os.Exit(0)
	}
	return true
}

func (s *mockServer) handleDocumentSymbol(msg rpcMessage) bool {
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result": []wireDocumentSymbol{
			{
				Name:           "Greeter",
				Kind:           23,
				Range:          Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 5, Character: 1}},
				SelectionRange: Range{Start: Position{Line: 0, Character: 5}, End: Position{Line: 0, Character: 12}},
				Children: []wireDocumentSymbol{
					{
						Name:           "Greet",
						Kind:           6,
						Range:          Range{Start: Position{Line: 2, Character: 0}, End: Position{Line: 4, Character: 1}},
						SelectionRange: Range{Start: Position{Line: 2, Character: 5}, End: Position{Line: 2, Character: 10}},
					},
				},
			},
		},
	})
	return true
}

func (s *mockServer) handleWorkspaceSymbol(msg rpcMessage) bool {
	var p struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	firstURI := s.firstDocURI()
	if firstURI == "" {
		firstURI = "file:///workspace/main.go"
	}
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result": []wireSymbolInformation{
			{
				Name:          "Workspace_" + p.Query,
				Kind:          12,
				ContainerName: "pkg",
				Location: wireLocation{
					URI:   firstURI,
					Range: Range{Start: Position{Line: 1, Character: 0}, End: Position{Line: 1, Character: 10}},
				},
			},
		},
	})
	return true
}

func renameSpanLen(lines []string, pos Position) int {
	if pos.Line < 0 || pos.Line >= len(lines) {
		return 0
	}
	line := lines[pos.Line]
	rest := line[utf16ColToByteOffset(line, pos.Character):]
	n := 0
	for _, r := range rest {
		if !isIdentRune(r) {
			break
		}
		n += runeUTF16Len(r)
	}
	return n
}

func (s *mockServer) handleRename(msg rpcMessage) bool {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Position Position `json:"position"`
		NewName  string   `json:"newName"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	lines := splitLines(s.docText(p.TextDocument.URI))
	te := TextEdit{
		Range: Range{
			Start: p.Position,
			End:   Position{Line: p.Position.Line, Character: p.Position.Character + renameSpanLen(lines, p.Position)},
		},
		NewText: p.NewName,
	}
	targetURI := s.editTarget(p.TextDocument.URI)
	var result any
	if strings.HasPrefix(p.NewName, "doc_") {
		result = map[string]any{
			"documentChanges": []map[string]any{
				{
					"textDocument": map[string]any{"uri": targetURI, "version": 1},
					"edits":        []TextEdit{te},
				},
			},
		}
	} else {
		result = map[string]any{
			"changes": map[string][]TextEdit{
				targetURI: {te},
			},
		}
	}
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result":  result,
	})
	return true
}

func utf16LineLen(lines []string, line int) int {
	if line < 0 || line >= len(lines) {
		return 0
	}
	n := 0
	for _, r := range lines[line] {
		n += runeUTF16Len(r)
	}
	return n
}

func (s *mockServer) handleCodeAction(msg rpcMessage) bool {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Range Range `json:"range"`
	}
	_ = json.Unmarshal(msg.Params, &p)
	lines := splitLines(s.docText(p.TextDocument.URI))
	caTargetURI := s.editTarget(p.TextDocument.URI)
	s.send(map[string]any{
		"jsonrpc": "2.0",
		"id":      msg.ID,
		"result": []map[string]any{
			{
				"title":       "Fix line comment",
				"kind":        "quickfix",
				"isPreferred": true,
				"edit": map[string]any{
					"changes": map[string][]TextEdit{
						caTargetURI: {
							{
								Range: Range{
									Start: Position{Line: p.Range.Start.Line, Character: 0},
									End:   Position{Line: p.Range.Start.Line, Character: utf16LineLen(lines, p.Range.Start.Line)},
								},
								NewText: "// FIXED_BY_CODE_ACTION",
							},
						},
					},
				},
			},
		},
	})
	return true
}
