package lsp

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
)

// MaxInlineDiagnostics caps the number of new diagnostics emitted per post-edit check.
const MaxInlineDiagnostics = 20

var (
	// ErrSpecialFile indicates a target path is a FIFO, device, or socket rather than a regular file.
	ErrSpecialFile = errors.New("path is a special file (FIFO, device, or socket)")
	// ErrUnknownAction indicates an unsupported LSP action name was requested.
	ErrUnknownAction = errors.New("unknown lsp action")
	// ErrPoolClosed indicates an operation was attempted after Pool.Close.
	ErrPoolClosed = errors.New("lsp pool is closed")
)

// DiagnosticSeverity follows the LSP 3.17 severity numbering (1=error..4=hint).
type DiagnosticSeverity int

const (
	SeverityError       DiagnosticSeverity = 1
	SeverityWarning     DiagnosticSeverity = 2
	SeverityInformation DiagnosticSeverity = 3
	SeverityHint        DiagnosticSeverity = 4
)

// String returns the canonical lowercase label for a diagnostic severity.
func (s DiagnosticSeverity) String() string {
	switch s {
	case SeverityError:
		return "error"
	case SeverityWarning:
		return "warning"
	case SeverityInformation:
		return "info"
	case SeverityHint:
		return "hint"
	default:
		return "error"
	}
}

// Diagnostic represents a normalized 1-based source diagnostic from an LSP server or Go parser.
type Diagnostic struct {
	FilePath  string             `json:"filePath"`
	RelPath   string             `json:"relPath,omitempty"`
	Line      int                `json:"line"`
	Column    int                `json:"column"`
	EndLine   int                `json:"endLine,omitempty"`
	EndColumn int                `json:"endColumn,omitempty"`
	Severity  DiagnosticSeverity `json:"severity"`
	Source    string             `json:"source,omitempty"`
	Code      string             `json:"code,omitempty"`
	Message   string             `json:"message"`
}

// ServerStatus reports the runtime status of an active managed language server.
type ServerStatus struct {
	Name    string `json:"name"`
	Root    string `json:"root"`
	Command string `json:"command"`
	Running bool   `json:"running"`
	PID     int    `json:"pid,omitempty"`
}

// Request specifies an LSP action executed via Pool.Execute.
type Request struct {
	Action  string `json:"action"`
	Path    string `json:"path,omitempty"`
	Line    int    `json:"line,omitempty"`
	Symbol  string `json:"symbol,omitempty"`
	Query   string `json:"query,omitempty"`
	NewName string `json:"new_name,omitempty"`
	Apply   bool   `json:"apply,omitempty"`
	Limit   int    `json:"limit,omitempty"`
}

// FileLocation represents a 1-based source location resolved from an LSP response.
type FileLocation struct {
	FilePath  string `json:"filePath"`
	RelPath   string `json:"relPath,omitempty"`
	Line      int    `json:"line"`
	Column    int    `json:"column"`
	EndLine   int    `json:"endLine,omitempty"`
	EndColumn int    `json:"endColumn,omitempty"`
}

// SymbolInfo represents a document or workspace symbol returned by an LSP server.
type SymbolInfo struct {
	Name          string `json:"name"`
	Kind          string `json:"kind,omitempty"`
	ContainerName string `json:"containerName,omitempty"`
	FilePath      string `json:"filePath,omitempty"`
	RelPath       string `json:"relPath,omitempty"`
	Line          int    `json:"line,omitempty"`
	Column        int    `json:"column,omitempty"`
}

// CodeAction represents a single code action returned by textDocument/codeAction.
type CodeAction struct {
	Title       string         `json:"title"`
	Kind        string         `json:"kind,omitempty"`
	IsPreferred bool           `json:"isPreferred,omitempty"`
	Edit        *WorkspaceEdit `json:"edit,omitempty"`
}

// Response is the structured result returned by Pool.Execute.
type Response struct {
	Action      string         `json:"action"`
	Server      string         `json:"server,omitempty"`
	Text        string         `json:"text"`
	Diagnostics []Diagnostic   `json:"diagnostics,omitempty"`
	Locations   []FileLocation `json:"locations,omitempty"`
	Symbols     []SymbolInfo   `json:"symbols,omitempty"`
	CodeActions []CodeAction   `json:"codeActions,omitempty"`
	Hover       string         `json:"hover,omitempty"`
	Applied     []string       `json:"applied,omitempty"`
	Degraded    bool           `json:"degraded,omitempty"`
}

// Position is a 0-based line and 0-based UTF-16 character offset per LSP 3.17.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// Range spans from Start (inclusive) to End (exclusive) in LSP coordinates.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// TextEdit describes a replacement in a document using LSP UTF-16 coordinates.
type TextEdit struct {
	Range   Range  `json:"range"`
	NewText string `json:"newText"`
}

// WorkspaceEdit represents edits across one or more documents.
type WorkspaceEdit struct {
	Changes         map[string][]TextEdit `json:"changes,omitempty"`
	DocumentChanges []json.RawMessage     `json:"documentChanges,omitempty"`
}

type textDocumentEdit struct {
	TextDocument struct {
		URI string `json:"uri"`
	} `json:"textDocument"`
	Edits []TextEdit `json:"edits"`
}

type wireLocation struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

type wireLocationLink struct {
	TargetURI            string `json:"targetUri"`
	TargetRange          Range  `json:"targetRange"`
	TargetSelectionRange Range  `json:"targetSelectionRange"`
}

type wireDiagnostic struct {
	Range    Range              `json:"range"`
	Severity DiagnosticSeverity `json:"severity,omitempty"`
	Code     json.RawMessage    `json:"code,omitempty"`
	Source   string             `json:"source,omitempty"`
	Message  string             `json:"message"`
}

type publishDiagnosticsParams struct {
	URI         string           `json:"uri"`
	Version     *int             `json:"version,omitempty"`
	Diagnostics []wireDiagnostic `json:"diagnostics"`
}

type pullDiagnosticReport struct {
	Kind  string           `json:"kind"`
	Items []wireDiagnostic `json:"items,omitempty"`
}

type wireHover struct {
	Contents json.RawMessage `json:"contents"`
	Range    *Range          `json:"range,omitempty"`
}

type wireDocumentSymbol struct {
	Name           string               `json:"name"`
	Detail         string               `json:"detail,omitempty"`
	Kind           int                  `json:"kind"`
	Range          Range                `json:"range"`
	SelectionRange Range                `json:"selectionRange"`
	Children       []wireDocumentSymbol `json:"children,omitempty"`
}

type wireSymbolInformation struct {
	Name          string       `json:"name"`
	Kind          int          `json:"kind"`
	ContainerName string       `json:"containerName,omitempty"`
	Location      wireLocation `json:"location"`
}

type wireCodeAction struct {
	Title       string         `json:"title"`
	Kind        string         `json:"kind,omitempty"`
	IsPreferred bool           `json:"isPreferred,omitempty"`
	Edit        *WorkspaceEdit `json:"edit,omitempty"`
}

func decodeDiagnosticCode(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return strconv.FormatInt(n, 10)
	}
	return strings.Trim(trimmed, `"`)
}

func symbolKindName(kind int) string {
	switch kind {
	case 1:
		return "File"
	case 2:
		return "Module"
	case 3:
		return "Namespace"
	case 4:
		return "Package"
	case 5:
		return "Class"
	case 6:
		return "Method"
	case 7:
		return "Property"
	case 8:
		return "Field"
	case 9:
		return "Constructor"
	case 10:
		return "Enum"
	case 11:
		return "Interface"
	case 12:
		return "Function"
	case 13:
		return "Variable"
	case 14:
		return "Constant"
	case 15:
		return "String"
	case 16:
		return "Number"
	case 17:
		return "Boolean"
	case 18:
		return "Array"
	case 19:
		return "Object"
	case 20:
		return "Key"
	case 21:
		return "Null"
	case 22:
		return "EnumMember"
	case 23:
		return "Struct"
	case 24:
		return "Event"
	case 25:
		return "Operator"
	case 26:
		return "TypeParameter"
	default:
		return ""
	}
}
