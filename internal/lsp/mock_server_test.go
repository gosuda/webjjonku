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

func runMockLSPServer() {
	reader := bufio.NewReaderSize(os.Stdin, 64*1024)
	var writeMu sync.Mutex
	send := func(msg any) {
		payload, err := json.Marshal(msg)
		if err != nil {
			return
		}
		writeMu.Lock()
		_ = writeFrame(os.Stdout, payload)
		writeMu.Unlock()
	}

	pullMode := os.Getenv("MOCK_LSP_PULL") == "1"
	debounceMode := os.Getenv("MOCK_LSP_DEBOUNCE") == "1"
	serverReqs := os.Getenv("MOCK_LSP_SERVER_REQUESTS") == "1"
	strictSync := os.Getenv("MOCK_LSP_STRICT_SYNC") == "1"
	exitAfterHover := os.Getenv("MOCK_LSP_EXIT_AFTER_HOVER") == "1"
	editTargetURI := os.Getenv("MOCK_LSP_EDIT_TARGET_URI")
	slowMs, _ := strconv.Atoi(os.Getenv("MOCK_LSP_SLOW_DIAG_MS"))

	type docSyncState struct {
		opened      bool
		lastVersion int
	}
	docs := make(map[string]string)
	syncStates := make(map[string]*docSyncState)
	var syncViolations []string
	var docsMu sync.Mutex
	nextServerReqID := int64(9000)

	recordSyncViolationLocked := func(msg string) {
		syncViolations = append(syncViolations, msg)
	}
	ensureSyncStateLocked := func(uri string) *docSyncState {
		st, ok := syncStates[uri]
		if !ok {
			st = &docSyncState{}
			syncStates[uri] = st
		}
		return st
	}

	sendServerReq := func(method string, params any) {
		nextServerReqID++
		send(map[string]any{
			"jsonrpc": "2.0",
			"id":      nextServerReqID,
			"method":  method,
			"params":  params,
		})
	}

	buildDiagsForDoc := func(text string) []wireDiagnostic {
		var diags []wireDiagnostic
		lines := splitLines(text)
		for idx, line := range lines {
			if pos := strings.Index(line, "// DIAG_ERR:"); pos >= 0 {
				msg := strings.TrimSpace(line[pos+len("// DIAG_ERR:"):])
				diags = append(diags, wireDiagnostic{
					Range: Range{
						Start: Position{Line: idx, Character: 0},
						End:   Position{Line: idx, Character: len(line)},
					},
					Severity: SeverityError,
					Code:     json.RawMessage(`"E100"`),
					Source:   "mocklsp",
					Message:  msg,
				})
			}
			if pos := strings.Index(line, "// DIAG_WARN:"); pos >= 0 {
				msg := strings.TrimSpace(line[pos+len("// DIAG_WARN:"):])
				diags = append(diags, wireDiagnostic{
					Range: Range{
						Start: Position{Line: idx, Character: 2},
						End:   Position{Line: idx, Character: len(line)},
					},
					Severity: SeverityWarning,
					Code:     json.RawMessage(`200`),
					Source:   "mocklsp",
					Message:  msg,
				})
			}
			if pos := strings.Index(line, "// DIAG_BULK:"); pos >= 0 {
				countStr := strings.TrimSpace(line[pos+len("// DIAG_BULK:"):])
				n, _ := strconv.Atoi(countStr)
				for i := 0; i < n; i++ {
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
		}
		return diags
	}

	publishDiags := func(uri, text string) {
		if pullMode {
			return
		}
		diags := buildDiagsForDoc(text)
		if slowMs > 0 {
			go func() {
				time.Sleep(time.Duration(slowMs) * time.Millisecond)
				send(map[string]any{
					"jsonrpc": "2.0",
					"method":  "textDocument/publishDiagnostics",
					"params": map[string]any{
						"uri":         uri,
						"diagnostics": diags,
					},
				})
			}()
			return
		}
		if debounceMode {
			go func() {
				time.Sleep(10 * time.Millisecond)
				send(map[string]any{
					"jsonrpc": "2.0",
					"method":  "textDocument/publishDiagnostics",
					"params": map[string]any{
						"uri": uri,
						"diagnostics": []wireDiagnostic{
							{
								Range:    Range{Start: Position{Line: 0, Character: 0}, End: Position{Line: 0, Character: 1}},
								Severity: SeverityWarning,
								Source:   "mocklsp",
								Message:  "transient wave 1",
							},
						},
					},
				})
				time.Sleep(50 * time.Millisecond)
				send(map[string]any{
					"jsonrpc": "2.0",
					"method":  "textDocument/publishDiagnostics",
					"params": map[string]any{
						"uri":         uri,
						"diagnostics": diags,
					},
				})
			}()
			return
		}
		send(map[string]any{
			"jsonrpc": "2.0",
			"method":  "textDocument/publishDiagnostics",
			"params": map[string]any{
				"uri":         uri,
				"diagnostics": diags,
			},
		})
	}

	for {
		body, err := readFrame(reader, maxFrameSize)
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

		switch msg.Method {
		case "initialize":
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
			if pullMode {
				caps["diagnosticProvider"] = map[string]any{
					"interFileDependencies": false,
					"workspaceDiagnostics":  false,
				}
			}
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"capabilities": caps,
				},
			})

		case "initialized":
			if serverReqs {
				sendServerReq("workspace/configuration", map[string]any{
					"items": []map[string]any{{"section": "mocklsp"}},
				})
				sendServerReq("client/registerCapability", map[string]any{
					"registrations": []map[string]any{{"id": "1", "method": "workspace/didChangeWatchedFiles"}},
				})
				sendServerReq("window/workDoneProgress/create", map[string]any{
					"token": "idx-1",
				})
			}

		case "shutdown":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  nil,
			})

		case "exit":
			return

		case "textDocument/didOpen":
			var p struct {
				TextDocument struct {
					URI     string `json:"uri"`
					Version int    `json:"version"`
					Text    string `json:"text"`
				} `json:"textDocument"`
			}
			if err := json.Unmarshal(msg.Params, &p); err == nil {
				docsMu.Lock()
				if strictSync {
					st := ensureSyncStateLocked(p.TextDocument.URI)
					if st.opened {
						recordSyncViolationLocked(fmt.Sprintf("duplicate didOpen for %s", p.TextDocument.URI))
					}
					if p.TextDocument.Version != 1 {
						recordSyncViolationLocked(fmt.Sprintf("didOpen version=%d want 1 for %s", p.TextDocument.Version, p.TextDocument.URI))
					}
					st.opened = true
					st.lastVersion = p.TextDocument.Version
				}
				docs[p.TextDocument.URI] = p.TextDocument.Text
				docsMu.Unlock()
			}

		case "textDocument/didChange":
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
				docsMu.Lock()
				if strictSync {
					st := ensureSyncStateLocked(p.TextDocument.URI)
					if !st.opened {
						recordSyncViolationLocked(fmt.Sprintf("didChange(v%d) before didOpen for %s", p.TextDocument.Version, p.TextDocument.URI))
					} else if p.TextDocument.Version <= st.lastVersion {
						recordSyncViolationLocked(fmt.Sprintf("non-monotonic didChange version %d <= %d for %s", p.TextDocument.Version, st.lastVersion, p.TextDocument.URI))
					}
					st.lastVersion = p.TextDocument.Version
				}
				docs[p.TextDocument.URI] = p.ContentChanges[len(p.ContentChanges)-1].Text
				docsMu.Unlock()
			}

		case "textDocument/didSave":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
				Text string `json:"text"`
			}
			if err := json.Unmarshal(msg.Params, &p); err == nil {
				text := p.Text
				docsMu.Lock()
				if strictSync {
					st := ensureSyncStateLocked(p.TextDocument.URI)
					if !st.opened {
						recordSyncViolationLocked(fmt.Sprintf("didSave before didOpen for %s", p.TextDocument.URI))
					}
				}
				if text == "" {
					text = docs[p.TextDocument.URI]
				} else {
					docs[p.TextDocument.URI] = text
				}
				docsMu.Unlock()
				publishDiags(p.TextDocument.URI, text)
			}

		case "textDocument/diagnostic":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			docsMu.Lock()
			text := docs[p.TextDocument.URI]
			docsMu.Unlock()
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"kind":  "full",
					"items": buildDiagsForDoc(text),
				},
			})

		case "textDocument/definition":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
				Position Position `json:"position"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			send(map[string]any{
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

		case "textDocument/typeDefinition":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": wireLocation{
					URI:   p.TextDocument.URI,
					Range: Range{Start: Position{Line: 2, Character: 5}, End: Position{Line: 2, Character: 12}},
				},
			})

		case "textDocument/implementation":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": []wireLocation{
					{
						URI:   p.TextDocument.URI,
						Range: Range{Start: Position{Line: 3, Character: 0}, End: Position{Line: 3, Character: 8}},
					},
				},
			})

		case "textDocument/references":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
				Position Position `json:"position"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			send(map[string]any{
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

		case "textDocument/hover":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
				Position Position `json:"position"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			if strictSync {
				docsMu.Lock()
				violations := append([]string(nil), syncViolations...)
				docsMu.Unlock()
				if len(violations) > 0 {
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      msg.ID,
						"error": &rpcError{
							Code:    -32000,
							Message: "sync violations: " + strings.Join(violations, "; "),
						},
					})
					break
				}
			}
			if exitAfterHover {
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
				for i := 0; i < 64; i++ {
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "textDocument/publishDiagnostics",
						"params": map[string]any{
							"uri":         p.TextDocument.URI,
							"diagnostics": batchDiags,
						},
					})
				}
			}
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"contents": map[string]any{
						"kind":  "markdown",
						"value": fmt.Sprintf("한글 hover 🚀 at line=%d col=%d", p.Position.Line, p.Position.Character),
					},
				},
			})
			if exitAfterHover {
				os.Exit(0)
			}

		case "textDocument/documentSymbol":
			send(map[string]any{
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

		case "workspace/symbol":
			var p struct {
				Query string `json:"query"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			docsMu.Lock()
			var firstURI string
			for u := range docs {
				firstURI = u
				break
			}
			docsMu.Unlock()
			if firstURI == "" {
				firstURI = "file:///workspace/main.go"
			}
			send(map[string]any{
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

		case "textDocument/rename":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
				Position Position `json:"position"`
				NewName  string   `json:"newName"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			docsMu.Lock()
			text := docs[p.TextDocument.URI]
			docsMu.Unlock()
			lines := splitLines(text)
			editLen := 0
			if p.Position.Line >= 0 && p.Position.Line < len(lines) {
				line := lines[p.Position.Line]
				startByte := utf16ColToByteOffset(line, p.Position.Character)
				rest := line[startByte:]
				for _, r := range rest {
					if !isIdentRune(r) {
						break
					}
					editLen += runeUTF16Len(r)
				}
			}
			te := TextEdit{
				Range: Range{
					Start: p.Position,
					End:   Position{Line: p.Position.Line, Character: p.Position.Character + editLen},
				},
				NewText: p.NewName,
			}
			targetURI := p.TextDocument.URI
			if editTargetURI != "" {
				targetURI = editTargetURI
			}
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
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  result,
			})

		case "textDocument/codeAction":
			var p struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
				Range Range `json:"range"`
			}
			_ = json.Unmarshal(msg.Params, &p)
			docsMu.Lock()
			text := docs[p.TextDocument.URI]
			docsMu.Unlock()
			lines := splitLines(text)
			lineLen := 0
			if p.Range.Start.Line >= 0 && p.Range.Start.Line < len(lines) {
				for _, r := range lines[p.Range.Start.Line] {
					lineLen += runeUTF16Len(r)
				}
			}
			caTargetURI := p.TextDocument.URI
			if editTargetURI != "" {
				caTargetURI = editTargetURI
			}
			send(map[string]any{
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
											End:   Position{Line: p.Range.Start.Line, Character: lineLen},
										},
										NewText: "// FIXED_BY_CODE_ACTION",
									},
								},
							},
						},
					},
				},
			})

		default:
			if len(msg.ID) > 0 {
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      msg.ID,
					"result":  nil,
				})
			}
		}
	}
}
