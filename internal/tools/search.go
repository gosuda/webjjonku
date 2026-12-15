package tools

import (
	"context"
	"encoding/json"
	"strings"

	"gosuda.org/webjjonku/internal/search"
)

func fsSearchEngine(deps *Deps) *search.Engine {
	if deps == nil || deps.Search == nil {
		return nil
	}
	return deps.Search()
}

func handleReadFile(ctx context.Context, deps *Deps, rawArgs json.RawMessage) ToolOutcome {
	args, err := DecodeArgs[struct {
		Path  string `json:"path"`
		Force bool   `json:"force"`
	}](rawArgs)
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	if strings.TrimSpace(args.Path) == "" {
		return ToolOutcome{IsError: true, Text: "path is required"}
	}
	engine := fsSearchEngine(deps)
	if engine == nil {
		return ToolOutcome{IsError: true, Text: "search engine not initialized"}
	}
	res, err := engine.ReadFile(ctx, search.ReadRequest{
		Path:  args.Path,
		Force: args.Force,
	})
	return searchOutcome(res.Output, res, err)
}

type batchItemArg = struct {
	Kind        string `json:"kind"`
	Path        string `json:"path"`
	Pattern     string `json:"pattern"`
	IncludeGlob string `json:"include_glob"`
	Limit       int    `json:"limit"`
	Force       bool   `json:"force"`
}

func batchItemFor(arg batchItemArg) search.BatchItem {
	item := search.BatchItem{Kind: arg.Kind}
	switch arg.Kind {
	case "read":
		item.Read = &search.ReadRequest{
			Path:  arg.Path,
			Force: arg.Force,
		}
	case "grep":
		item.Grep = &search.GrepRequest{
			Pattern:     arg.Pattern,
			Path:        arg.Path,
			IncludeGlob: arg.IncludeGlob,
			MaxResults:  arg.Limit,
		}
	case "glob":
		item.Glob = &search.GlobRequest{
			Pattern:    arg.Pattern,
			Path:       arg.Path,
			MaxResults: arg.Limit,
		}
	}
	return item
}

func handleBatchRead(ctx context.Context, deps *Deps, rawArgs json.RawMessage) ToolOutcome {
	args, err := DecodeArgs[struct {
		Requests []batchItemArg `json:"requests"`
	}](rawArgs)
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	engine := fsSearchEngine(deps)
	if engine == nil {
		return ToolOutcome{IsError: true, Text: "search engine not initialized"}
	}
	batchReq := search.BatchReadRequest{
		Requests: make([]search.BatchItem, 0, len(args.Requests)),
	}
	for _, r := range args.Requests {
		batchReq.Requests = append(batchReq.Requests, batchItemFor(r))
	}
	res, err := engine.BatchRead(ctx, batchReq)
	return searchOutcome(res.Output, res, err)
}

func handleListDir(ctx context.Context, deps *Deps, rawArgs json.RawMessage) ToolOutcome {
	args, err := DecodeArgs[struct {
		Path          string `json:"path"`
		IncludeHidden bool   `json:"include_hidden"`
		Limit         int    `json:"limit"`
	}](rawArgs)
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	engine := fsSearchEngine(deps)
	if engine == nil {
		return ToolOutcome{IsError: true, Text: "search engine not initialized"}
	}
	res, err := engine.ListDirectory(ctx, search.ListDirRequest{
		Path:       args.Path,
		Limit:      args.Limit,
		ShowHidden: args.IncludeHidden,
	})
	return searchOutcome(res.Output, res, err)
}

func handleTree(ctx context.Context, deps *Deps, rawArgs json.RawMessage) ToolOutcome {
	args, err := DecodeArgs[struct {
		Path     string `json:"path"`
		Depth    int    `json:"depth"`
		MaxNodes int    `json:"max_nodes"`
	}](rawArgs)
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	engine := fsSearchEngine(deps)
	if engine == nil {
		return ToolOutcome{IsError: true, Text: "search engine not initialized"}
	}
	res, err := engine.Tree(ctx, search.TreeRequest{
		Path:     args.Path,
		Depth:    args.Depth,
		MaxNodes: args.MaxNodes,
	})
	return searchOutcome(res.Output, res, err)
}

func handleGlob(ctx context.Context, deps *Deps, rawArgs json.RawMessage) ToolOutcome {
	args, err := DecodeArgs[struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Limit   int    `json:"limit"`
	}](rawArgs)
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	if strings.TrimSpace(args.Pattern) == "" {
		return ToolOutcome{IsError: true, Text: "pattern is required"}
	}
	engine := fsSearchEngine(deps)
	if engine == nil {
		return ToolOutcome{IsError: true, Text: "search engine not initialized"}
	}
	limit := args.Limit
	if limit <= 0 {
		limit = 300
	}
	res, err := engine.Glob(ctx, search.GlobRequest{
		Pattern:    args.Pattern,
		Path:       args.Path,
		MaxResults: min(limit, 500),
	})
	return searchOutcome(res.Output, res, err)
}

func handleGrep(ctx context.Context, deps *Deps, rawArgs json.RawMessage) ToolOutcome {
	args, err := DecodeArgs[search.GrepRequest](rawArgs)
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	if strings.TrimSpace(args.Pattern) == "" {
		return ToolOutcome{IsError: true, Text: "pattern is required"}
	}
	engine := fsSearchEngine(deps)
	if engine == nil {
		return ToolOutcome{IsError: true, Text: "search engine not initialized"}
	}
	res, err := engine.Grep(ctx, args)
	return searchOutcome(res.Output, res, err)
}

func readFileTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "read_file",
		Title:       "Read File",
		Description: "Reads file or artifact://N with inline selectors (:50, :50-120, :50+40, :-80, :A-B,C-D, :raw), [PATH#4HEX] tags, folding, and dedup cache.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":  map[string]any{"type": "string", "minLength": 1},
				"force": map[string]any{"type": "boolean"},
			},
			"required":             []string{"path"},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			return handleReadFile(ctx, deps, rawArgs)
		},
	}
}

func batchReadTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "batch_read",
		Title:       "Batch Read",
		Description: "Executes up to 16 read, grep, or glob sub-requests in parallel with deduplication and combined output.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requests": map[string]any{
					"type": "array",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"kind":         map[string]any{"type": "string", "enum": []string{"read", "grep", "glob"}},
							"path":         map[string]any{"type": "string"},
							"pattern":      map[string]any{"type": "string"},
							"include_glob": map[string]any{"type": "string"},
							"limit":        map[string]any{"type": "integer"},
							"force":        map[string]any{"type": "boolean"},
						},
						"required":             []string{"kind"},
						"additionalProperties": false,
					},
					"minItems": 1,
					"maxItems": 16,
				},
			},
			"required":             []string{"requests"},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			return handleBatchRead(ctx, deps, rawArgs)
		},
	}
}

func listDirTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "list_directory",
		Title:       "List Directory",
		Description: "Lists directory entries in tab-separated format respecting .gitignore.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":           map[string]any{"type": "string"},
				"include_hidden": map[string]any{"type": "boolean"},
				"limit":          map[string]any{"type": "integer", "minimum": 1, "maximum": 500},
			},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			return handleListDir(ctx, deps, rawArgs)
		},
	}
}

func treeTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "tree",
		Title:       "Tree",
		Description: "Renders an ASCII directory tree respecting .gitignore and a global node budget.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":      map[string]any{"type": "string"},
				"depth":     map[string]any{"type": "integer", "minimum": 1, "maximum": 8},
				"max_nodes": map[string]any{"type": "integer", "minimum": 1, "maximum": 1000},
			},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			return handleTree(ctx, deps, rawArgs)
		},
	}
}

func globTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "glob",
		Title:       "Glob",
		Description: "Finds files matching a glob pattern sorted by mtime descending with prefix-folded output.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string", "minLength": 1},
				"path":    map[string]any{"type": "string"},
				"limit":   map[string]any{"type": "integer", "minimum": 1, "maximum": 500},
			},
			"required":             []string{"pattern"},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			return handleGlob(ctx, deps, rawArgs)
		},
	}
}

func grepTool(deps *Deps) ToolDef {
	return ToolDef{
		Name:        "grep",
		Title:       "Grep",
		Description: "Searches text across workspace files or artifact://N with ripgrep/RE2, prefix-folded output, and EditStore seeding.",
		ReadOnly:    true,
		Idempotent:  true,
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":      map[string]any{"type": "string", "minLength": 1, "maxLength": 512},
				"path":         map[string]any{"type": "string"},
				"include_glob": map[string]any{"type": "string"},
				"context":      map[string]any{"type": "integer", "minimum": 0, "maximum": 10},
				"ignore_case":  map[string]any{"type": "boolean"},
				"files_only":   map[string]any{"type": "boolean"},
				"skip":         map[string]any{"type": "integer", "minimum": 0},
				"max_results":  map[string]any{"type": "integer", "minimum": 1, "maximum": 500},
			},
			"required":             []string{"pattern"},
			"additionalProperties": false,
		},
		Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
			return handleGrep(ctx, deps, rawArgs)
		},
	}
}

func searchOutcome(output string, meta any, err error) ToolOutcome {
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	return ToolOutcome{Text: output, LiveMeta: meta}
}
