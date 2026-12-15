package tools

import (
	"context"
	"encoding/json"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/execmgr"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/lsp"
	"gosuda.org/webjjonku/internal/memory"
	"gosuda.org/webjjonku/internal/search"
	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/skills"
	"gosuda.org/webjjonku/internal/snapcompact"
	"gosuda.org/webjjonku/internal/workspace"
)

// Deps holds all injected dependencies for native tools.
type Deps struct {
	Config                func() *config.Config
	Workspace             *workspace.Manager
	Edits                 *hashline.EditStore
	Search                func() *search.Engine
	LSP                   *lsp.Pool
	Exec                  *execmgr.Manager
	Checkpoints           *gitops.CheckpointManager
	Memory                *memory.Store
	Skills                *skills.Registry
	Artifacts             func() *artifact.Store
	Guard                 *loopguard.Guard
	GuardFor              func(context.Context) *loopguard.Guard
	InvalidateReadCache   func(canonicalPath string)
	Vault                 *secretshield.Vault
	SnapCompact           *snapcompact.Engine
	SnapDir               func(activeRoot string) string
	OnWorkspaceSwitch     func(ctx context.Context, newRoot string)
	OnChatWorkspaceSwitch func(ctx context.Context, chatID, newRoot string)
	DeferLSPToMiddleware  bool
	Now                   func() time.Time
}

// ModifiedFile represents a file modified by a tool execution.
type ModifiedFile struct {
	AbsPath string `json:"absPath"`
	RelPath string `json:"relPath"`
	Content string `json:"content"`
}

// ToolOutcome represents the result of executing a native tool.
type ToolOutcome struct {
	Text            string              `json:"text"`
	Images          []*mcp.ImageContent `json:"images,omitempty"`
	IsError         bool                `json:"isError,omitempty"`
	InternalFailure bool                `json:"-"`
	Structured      any                 `json:"structured,omitempty"`
	LiveMeta        any                 `json:"-"`
	ModifiedFiles   []ModifiedFile      `json:"modifiedFiles,omitempty"`
	Diffs           []hashline.FileDiff `json:"diffs,omitempty"`
	Warnings        []string            `json:"warnings,omitempty"`
	SkipBudget      bool                `json:"skipBudget,omitempty"`
}

// ExecLiveMeta holds internal live-log metadata for exec_command / write_stdin.
type ExecLiveMeta struct {
	Workdir string
	Result  execmgr.ExecResult
}

// GitLiveMeta holds internal live-log metadata for git tools.
type GitLiveMeta struct {
	RepoRoot string
	Paths    []string
	Remote   string
	Branch   string
	Since    string
	Count    int
}

// LSPLiveMeta holds internal live-log metadata for lsp calls.
type LSPLiveMeta struct {
	RootPath string
	AbsPath  string
	Applied  []string
}

// ImageLiveMeta holds internal live-log metadata for view_image.
type ImageLiveMeta struct {
	AbsPath        string
	Width          int
	Height         int
	OriginalWidth  int
	OriginalHeight int
	Bytes          int
	MIMEType       string
}

// PackLiveMeta holds internal live-log metadata for pack_to_frames.
type PackLiveMeta struct {
	Sources    []string
	FrameCount int
	Width      int
	Height     int
	Mode       string
	Skipped    bool
	SkipReason string
	SavedPaths []string
}

// ToolDef defines a native tool.
type ToolDef struct {
	Name             string                                                         `json:"name"`
	Title            string                                                         `json:"title"`
	Description      string                                                         `json:"description"`
	InputSchema      map[string]any                                                 `json:"inputSchema"`
	ReadOnly         bool                                                           `json:"readOnly"`
	Idempotent       bool                                                           `json:"idempotent"`
	RequiresWrite    bool                                                           `json:"requiresWrite"`
	RequiresShell    bool                                                           `json:"requiresShell"`
	RequiresGitPush  bool                                                           `json:"requiresGitPush"`
	MutatesWorkspace bool                                                           `json:"mutatesWorkspace"`
	Handler          func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome `json:"-"`
}

func ptrBool(b bool) *bool {
	return &b
}

// BuildMCPTool converts a ToolDef into an mcp.Tool wire definition,
// injecting the optional chat_id parameter for multi-chat context isolation.
func BuildMCPTool(def ToolDef, forceReadOnly bool) *mcp.Tool {
	ro := def.ReadOnly || forceReadOnly
	return &mcp.Tool{
		Name:        def.Name,
		Description: def.Description,
		InputSchema: injectChatIDSchema(def.InputSchema),
		Annotations: &mcp.ToolAnnotations{
			Title:           def.Title,
			ReadOnlyHint:    ro,
			IdempotentHint:  def.Idempotent,
			DestructiveHint: ptrBool(false),
			OpenWorldHint:   ptrBool(false),
		},
	}
}

func injectChatIDSchema(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	cloned := make(map[string]any, len(src))
	for k, v := range src {
		cloned[k] = v
	}
	propsCopy := make(map[string]any)
	if existing, ok := src["properties"].(map[string]any); ok {
		for k, v := range existing {
			propsCopy[k] = v
		}
	}
	if _, exists := propsCopy[chatctx.ParamName]; !exists {
		propsCopy[chatctx.ParamName] = map[string]any{
			"type":        "string",
			"maxLength":   chatctx.MaxIDBytes,
			"description": "Stable chat ID for multi-chat isolation (omit on initial get_agent_brief to receive a short server-issued ID, then pass on all subsequent calls).",
		}
	}
	cloned["properties"] = propsCopy
	return cloned
}
