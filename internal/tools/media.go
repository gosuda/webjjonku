package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/gitops"
	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/snapcompact"
)

// RegisterMediaTools registers Category H tools (30-32):
// view_image, pack_to_frames, clock_curr_time.
func RegisterMediaTools(deps *Deps) []ToolDef {
	return []ToolDef{
		{
			Name:        "view_image",
			Title:       "View Image",
			Description: "Reads a workspace image (<= 5 MiB, PNG/JPEG/GIF/WebP) via *os.Root, resizes to max_dim (128..4096, default 1536), and returns metadata + ImageContent.",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":    map[string]any{"type": "string", "minLength": 1},
					"max_dim": map[string]any{"type": "integer", "minimum": 128, "maximum": 4096},
				},
				"required":             []string{"path"},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				args, err := DecodeArgs[struct {
					Path   string `json:"path"`
					MaxDim int    `json:"max_dim"`
				}](rawArgs)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if strings.TrimSpace(args.Path) == "" {
					return ToolOutcome{IsError: true, Text: "path is required"}
				}
				if deps == nil || deps.Workspace == nil {
					return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
				}

				maxDim := args.MaxDim
				if maxDim <= 0 {
					maxDim = snapcompact.DefaultMaxImageDim
				}
				if maxDim < snapcompact.MinImageDim || maxDim > snapcompact.MaxImageDim {
					return ToolOutcome{
						IsError: true,
						Text:    fmt.Sprintf("max_dim %d out of allowed range [%d, %d]", maxDim, snapcompact.MinImageDim, snapcompact.MaxImageDim),
					}
				}

				chatID := chatctx.FromContext(ctx)
				resolved, data, err := readFileConfinedFor(deps.Workspace, chatID, args.Path, snapcompact.MaxImageInputBytes)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}

				resized, err := snapcompact.ResizeImage(data, maxDim)
				if err != nil {
					return ToolOutcome{IsError: true, Text: fmt.Sprintf("image decode/resize failed: %v", err)}
				}

				if g := guardFor(deps, ctx); g != nil {
					g.RecordFileRead(resolved.RelPath)
				}

				imgContent := &mcp.ImageContent{
					MIMEType: resized.MIMEType,
					Data:     resized.Data,
				}

				summary := fmt.Sprintf("Image: `%s` | format=%s -> %s | original=%dx%d | output=%dx%d | resized=%v | bytes=%d",
					filepath.ToSlash(resolved.RelPath),
					resized.OriginalFormat,
					resized.MIMEType,
					resized.OriginalWidth,
					resized.OriginalHeight,
					resized.Width,
					resized.Height,
					resized.Resized,
					len(resized.Data),
				)

				return ToolOutcome{
					Text:   summary,
					Images: []*mcp.ImageContent{imgContent},
					LiveMeta: ImageLiveMeta{
						AbsPath:        resolved.AbsPath,
						Width:          resized.Width,
						Height:         resized.Height,
						OriginalWidth:  resized.OriginalWidth,
						OriginalHeight: resized.OriginalHeight,
						Bytes:          len(resized.Data),
						MIMEType:       resized.MIMEType,
					},
				}
			},
		},
		{
			Name:        "pack_to_frames",
			Title:       "Pack to Frames",
			Description: "Compacts file, artifact, diff, or handoff sources into 8on22-bw PNG frames (emits ImageContent by default in mcp_image mode, or saves locally in file_only mode).",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"sources": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"kind":   map[string]any{"type": "string", "enum": []string{"file", "artifact", "diff", "handoff"}},
								"target": map[string]any{"type": "string", "minLength": 1},
							},
							"required":             []string{"kind", "target"},
							"additionalProperties": false,
						},
						"minItems": 1,
						"maxItems": 32,
					},
					"frame_size": map[string]any{"type": "integer", "minimum": 512, "maximum": 2048},
					"mode":       map[string]any{"type": "string", "enum": []string{"mcp_image", "file_only"}},
				},
				"required":             []string{"sources"},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				args, err := DecodeArgs[struct {
					Sources []struct {
						Kind   string `json:"kind"`
						Target string `json:"target"`
					} `json:"sources"`
					FrameSize int    `json:"frame_size"`
					Mode      string `json:"mode"`
				}](rawArgs)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if len(args.Sources) == 0 || len(args.Sources) > 32 {
					return ToolOutcome{IsError: true, Text: "sources must contain between 1 and 32 entries"}
				}
				if deps == nil || deps.Workspace == nil {
					return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
				}
				if deps.SnapCompact == nil {
					return ToolOutcome{IsError: true, Text: "snapcompact engine not initialized"}
				}

				cfg := getConfig(deps)
				reqMode := strings.TrimSpace(args.Mode)
				if reqMode == "" {
					reqMode = strings.TrimSpace(cfg.SnapCompact.Mode)
					if reqMode == "" {
						reqMode = config.SnapModeMCPImage
					}
				}
				if reqMode != config.SnapModeFileOnly && reqMode != config.SnapModeMCPImage {
					return ToolOutcome{IsError: true, Text: fmt.Sprintf("invalid mode %q: expected mcp_image or file_only", reqMode)}
				}

				chatID := chatctx.FromContext(ctx)
				activeRoot := deps.Workspace.ActiveRootFor(chatID)
				var combinedText strings.Builder
				for i, src := range args.Sources {
					content, label, srcErr := loadPackSource(ctx, deps, activeRoot, src.Kind, src.Target)
					if srcErr != nil {
						return ToolOutcome{
							IsError: true,
							Text:    fmt.Sprintf("source[%d] (%s:%s): %v", i, src.Kind, src.Target, srcErr),
						}
					}
					if i > 0 {
						combinedText.WriteString("\n\n")
					}
					combinedText.WriteString(fmt.Sprintf("=== %s ===\n", label))
					combinedText.WriteString(content)
				}

				rawPayload := combinedText.String()
				if cfg.ShieldSecrets {
					if deps.Vault != nil {
						rawPayload, _ = deps.Vault.MaskString(rawPayload)
					} else {
						rawPayload, _ = secretshield.MaskString(rawPayload)
					}
				}

				packOpts := snapcompact.OptionsFromConfig(cfg.SnapCompact)
				if args.FrameSize > 0 {
					packOpts.FrameSize = args.FrameSize
				}

				packRes, err := deps.SnapCompact.Pack(rawPayload, packOpts)
				if err != nil {
					return ToolOutcome{IsError: true, Text: fmt.Sprintf("pack_to_frames failed: %v", err)}
				}

				if packRes.Skipped {
					srcLabels := make([]string, 0, len(args.Sources))
					for _, s := range args.Sources {
						srcLabels = append(srcLabels, s.Kind+":"+s.Target)
					}
					return ToolOutcome{
						Text: fmt.Sprintf("Skipped visual compaction (%s). Input tokens: %d, estimated frame tokens: %d, savings: %d%%. Keep text representation.",
							packRes.SkipReason, packRes.InputTokens, packRes.EstimatedFrameTokens, packRes.SavingsPct),
						LiveMeta: PackLiveMeta{
							Sources:    srcLabels,
							Mode:       reqMode,
							Skipped:    true,
							SkipReason: packRes.SkipReason,
						},
					}
				}

				now := time.Now().UTC()
				if deps.Now != nil {
					now = deps.Now().UTC()
				}
				suffix, randErr := randomHex(4)
				if randErr != nil {
					return ToolOutcome{IsError: true, Text: fmt.Sprintf("generate frame batch id: %v", randErr)}
				}
				prefix := fmt.Sprintf("pack-%s-%s", now.Format("20060102-150405"), suffix)
				snapDir := resolveSnapDir(deps, activeRoot)
				savedNames, saveErr := saveSnapFramesAtomic(snapDir, prefix, packRes.Frames)
				if saveErr != nil {
					return ToolOutcome{IsError: true, Text: fmt.Sprintf("save snap frames failed: %v", saveErr)}
				}

				emitImages := reqMode == config.SnapModeMCPImage && cfg.SnapCompact.Enabled
				var images []*mcp.ImageContent
				if emitImages {
					images = make([]*mcp.ImageContent, 0, len(packRes.Frames))
					for _, frame := range packRes.Frames {
						images = append(images, &mcp.ImageContent{
							MIMEType: "image/png",
							Data:     frame.PNG,
						})
					}
				}

				var sb strings.Builder
				sb.WriteString(fmt.Sprintf("Packed %d source(s) into %d PNG frame(s) (input_tokens=%d, frame_tokens=%d, savings=%d%%, mode=%s).\n",
					len(args.Sources), len(packRes.Frames), packRes.InputTokens, packRes.EstimatedFrameTokens, packRes.SavingsPct, reqMode))
				if reqMode == config.SnapModeMCPImage && !emitImages {
					sb.WriteString("Note: mcp_image passthrough is disabled by server config (snapCompact.enabled=false); frames were saved to disk only.\n")
				}
				sb.WriteString("Saved frames:\n")
				srcLabels := make([]string, 0, len(args.Sources))
				for _, s := range args.Sources {
					srcLabels = append(srcLabels, s.Kind+":"+s.Target)
				}
				savedPaths := make([]string, 0, len(savedNames))
				frameW, frameH := 0, 0
				for i, name := range savedNames {
					f := packRes.Frames[i]
					if i == 0 {
						frameW, frameH = f.Width, f.Height
					}
					fullPath := filepath.Join(snapDir, name)
					savedPaths = append(savedPaths, fullPath)
					sb.WriteString(fmt.Sprintf("- frame %d (%dx%d, %d bytes): %s\n", i+1, f.Width, f.Height, len(f.PNG), fullPath))
				}

				return ToolOutcome{
					Text:   sb.String(),
					Images: images,
					LiveMeta: PackLiveMeta{
						Sources:    srcLabels,
						FrameCount: len(packRes.Frames),
						Width:      frameW,
						Height:     frameH,
						Mode:       reqMode,
						SavedPaths: savedPaths,
					},
				}
			},
		},
		{
			Name:        "clock_curr_time",
			Title:       "Current Time",
			Description: "Returns current UTC ISO-8601 timestamp, local time, timezone offset, and Unix epoch seconds.",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				if _, err := DecodeArgs[struct{}](rawArgs); err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}

				now := time.Now()
				if deps != nil && deps.Now != nil {
					now = deps.Now()
				}

				utcStr := now.UTC().Format(time.RFC3339Nano)
				localStr := now.Local().Format(time.RFC3339Nano)
				_, offsetSec := now.Zone()
				epoch := now.Unix()

				var sb strings.Builder
				sb.WriteString(fmt.Sprintf("UTC: %s\n", utcStr))
				sb.WriteString(fmt.Sprintf("Local: %s\n", localStr))
				sb.WriteString(fmt.Sprintf("Timezone Offset Seconds: %d\n", offsetSec))
				sb.WriteString(fmt.Sprintf("Unix Epoch: %d\n", epoch))

				return ToolOutcome{Text: sb.String()}
			},
		},
	}
}

func loadPackSource(ctx context.Context, deps *Deps, activeRoot, kind, target string) (string, string, error) {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return "", "", errors.New("target must be non-empty")
	}

	chatID := chatctx.FromContext(ctx)
	switch kind {
	case "file":
		resolved, data, err := readFileConfinedFor(deps.Workspace, chatID, trimmed, 0)
		if err != nil {
			return "", "", err
		}
		if g := guardFor(deps, ctx); g != nil {
			g.RecordFileRead(resolved.RelPath)
		}
		return string(data), "file: " + filepath.ToSlash(resolved.RelPath), nil

	case "artifact":
		if deps.Artifacts == nil {
			return "", "", errors.New("artifact store not initialized")
		}
		store := deps.Artifacts()
		if store == nil {
			return "", "", errors.New("artifact store not initialized")
		}
		rawID := strings.TrimPrefix(trimmed, "artifact://")
		id, err := strconv.Atoi(rawID)
		if err != nil || id <= 0 {
			return "", "", fmt.Errorf("invalid artifact target %q: expected artifact://<N> or positive integer", target)
		}
		data, err := store.Read(id)
		if err != nil {
			return "", "", err
		}
		return string(data), fmt.Sprintf("artifact://%d", id), nil

	case "diff":
		if deps.Checkpoints == nil {
			return "", "", errors.New("checkpoint manager not initialized")
		}
		since := gitops.SinceGitHead
		var pathFilter string
		switch trimmed {
		case gitops.SinceLastDiff, gitops.SinceProjectOpen, gitops.SinceGitHead:
			since = trimmed
		default:
			resolved, err := deps.Workspace.ResolvePathFor(chatID, trimmed)
			if err != nil {
				return "", "", err
			}
			pathFilter = resolved.RelPath
		}
		advance := false
		includePatch := true
		diffSessionID := ""
		if chatctx.IsExplicitID(chatID) {
			diffSessionID = chatctx.StorageKey(chatID)
		}
		diffRes, err := deps.Checkpoints.ShowDiff(ctx, activeRoot, gitops.ShowDiffRequest{
			Since:        since,
			Advance:      &advance,
			IncludePatch: &includePatch,
			Path:         pathFilter,
			SessionID:    diffSessionID,
		})
		if err != nil {
			return "", "", err
		}
		text := diffRes.Text
		if diffRes.Spilled && diffRes.Artifact != nil && deps.Artifacts != nil {
			if store := deps.Artifacts(); store != nil {
				if rawDiff, readErr := store.Read(diffRes.Artifact.ID); readErr == nil && len(rawDiff) > 0 {
					text = string(rawDiff)
				}
			}
		}
		label := "diff: " + since
		if pathFilter != "" {
			label += " (" + filepath.ToSlash(pathFilter) + ")"
		}
		return text, label, nil

	case "handoff":
		relPath, err := resolveHandoffTarget(deps, chatID, activeRoot, trimmed)
		if err != nil {
			return "", "", err
		}
		resolved, data, err := readFileConfinedFor(deps.Workspace, chatID, relPath, 0)
		if err != nil {
			return "", "", err
		}
		return string(data), "handoff: " + filepath.ToSlash(resolved.RelPath), nil

	default:
		return "", "", fmt.Errorf("unsupported source kind %q", kind)
	}
}

func resolveHandoffTarget(deps *Deps, chatID, activeRoot, target string) (string, error) {
	if strings.EqualFold(target, "latest") {
		if activeRoot == "" {
			return "", errors.New("no active workspace root is set")
		}
		root, err := deps.Workspace.OpenRoot(activeRoot)
		if err != nil {
			return "", err
		}
		handoffDir := filepath.Join(".webjjonku", "handoffs")
		f, err := root.Open(handoffDir)
		if err != nil {
			return "", fmt.Errorf("no handoffs found under %s: %w", filepath.ToSlash(handoffDir), err)
		}
		defer f.Close()
		entries, err := f.ReadDir(-1)
		if err != nil {
			return "", err
		}
		var names []string
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
				names = append(names, e.Name())
			}
		}
		if len(names) == 0 {
			return "", errors.New("no handoff markdown files found in .webjjonku/handoffs")
		}
		sort.Strings(names)
		return filepath.Join(handoffDir, names[len(names)-1]), nil
	}

	if !strings.ContainsAny(target, `/\`) {
		candidate := filepath.Join(".webjjonku", "handoffs", target)
		if resolved, err := deps.Workspace.ResolvePathFor(chatID, candidate); err == nil && resolved.Exists {
			return candidate, nil
		}
	}
	return target, nil
}
