package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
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
	return []ToolDef{viewImageDef(deps), packFramesDef(deps), clockDef(deps)}
}

type viewImageArgs = struct {
	Path   string `json:"path"`
	MaxDim int    `json:"max_dim"`
}

type packSourceArg = struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
}

type packArgs = struct {
	Sources   []packSourceArg `json:"sources"`
	FrameSize int             `json:"frame_size"`
	Mode      string          `json:"mode"`
}

func viewImageDef(deps *Deps) ToolDef {
	return ToolDef{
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
			return handleViewImage(ctx, deps, rawArgs)
		},
	}
}

func packFramesDef(deps *Deps) ToolDef {
	return ToolDef{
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
			return handlePack(ctx, deps, rawArgs)
		},
	}
}

func clockDef(deps *Deps) ToolDef {
	return ToolDef{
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
			return handleClock(ctx, deps, rawArgs)
		},
	}
}

func handleViewImage(ctx context.Context, deps *Deps, rawArgs json.RawMessage) ToolOutcome {
	args, err := DecodeArgs[viewImageArgs](rawArgs)
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	if strings.TrimSpace(args.Path) == "" {
		return ToolOutcome{IsError: true, Text: "path is required"}
	}
	if deps == nil || deps.Workspace == nil {
		return ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
	}
	maxDim, dimErr := resolveImageDim(args.MaxDim)
	if dimErr != "" {
		return ToolOutcome{IsError: true, Text: dimErr}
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
		Images: []*mcp.ImageContent{{MIMEType: resized.MIMEType, Data: resized.Data}},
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
}

func resolveImageDim(v int) (int, string) {
	dim := v
	if dim <= 0 {
		dim = snapcompact.DefaultMaxImageDim
	}
	if dim < snapcompact.MinImageDim || dim > snapcompact.MaxImageDim {
		return dim, fmt.Sprintf("max_dim %d out of allowed range [%d, %d]", dim, snapcompact.MinImageDim, snapcompact.MaxImageDim)
	}
	return dim, ""
}

func handlePack(ctx context.Context, deps *Deps, rawArgs json.RawMessage) ToolOutcome {
	args, err := DecodeArgs[packArgs](rawArgs)
	if err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	cfg, reqMode, fail := packValidate(deps, args)
	if fail.IsError {
		return fail
	}
	chatID := chatctx.FromContext(ctx)
	activeRoot := deps.Workspace.ActiveRootFor(chatID)
	combined, srcErr := combinePackSources(ctx, deps, activeRoot, args.Sources)
	if srcErr != nil {
		return ToolOutcome{IsError: true, Text: srcErr.Error()}
	}
	packOpts := snapcompact.OptionsFromConfig(cfg.SnapCompact)
	if args.FrameSize > 0 {
		packOpts.FrameSize = args.FrameSize
	}
	packRes, err := deps.SnapCompact.Pack(maskPackPayload(deps, cfg, combined), packOpts)
	if err != nil {
		return ToolOutcome{IsError: true, Text: fmt.Sprintf("pack_to_frames failed: %v", err)}
	}
	if packRes.Skipped {
		return packSkippedOutcome(args.Sources, packRes, reqMode)
	}
	snapDir, savedNames, fail := savePackFrames(deps, activeRoot, packRes)
	if fail.IsError {
		return fail
	}
	emit := reqMode == config.SnapModeMCPImage && cfg.SnapCompact.Enabled
	return packReport(packDone{
		sources: args.Sources,
		res:     packRes,
		mode:    reqMode,
		emit:    emit,
		snapDir: snapDir,
		saved:   savedNames,
	})
}

func packValidate(deps *Deps, args packArgs) (*config.Config, string, ToolOutcome) {
	if len(args.Sources) == 0 || len(args.Sources) > 32 {
		return nil, "", ToolOutcome{IsError: true, Text: "sources must contain between 1 and 32 entries"}
	}
	if deps == nil || deps.Workspace == nil {
		return nil, "", ToolOutcome{IsError: true, Text: "workspace manager not initialized"}
	}
	if deps.SnapCompact == nil {
		return nil, "", ToolOutcome{IsError: true, Text: "snapcompact engine not initialized"}
	}
	cfg := getConfig(deps)
	mode, ok := packMode(cfg, args.Mode)
	if !ok {
		return nil, "", ToolOutcome{IsError: true, Text: fmt.Sprintf("invalid mode %q: expected mcp_image or file_only", mode)}
	}
	return cfg, mode, ToolOutcome{}
}

func packMode(cfg *config.Config, requested string) (string, bool) {
	mode := cmp.Or(strings.TrimSpace(requested), strings.TrimSpace(cfg.SnapCompact.Mode), config.SnapModeMCPImage)
	if mode != config.SnapModeFileOnly && mode != config.SnapModeMCPImage {
		return mode, false
	}
	return mode, true
}

func combinePackSources(ctx context.Context, deps *Deps, activeRoot string, sources []packSourceArg) (string, error) {
	var combined strings.Builder
	for i, src := range sources {
		content, label, err := loadPackSource(ctx, deps, activeRoot, src.Kind, src.Target)
		if err != nil {
			return "", fmt.Errorf("source[%d] (%s:%s): %w", i, src.Kind, src.Target, err)
		}
		if i > 0 {
			combined.WriteString("\n\n")
		}
		combined.WriteString(fmt.Sprintf("=== %s ===\n", label))
		combined.WriteString(content)
	}
	return combined.String(), nil
}

func maskPackPayload(deps *Deps, cfg *config.Config, payload string) string {
	if !cfg.ShieldSecrets {
		return payload
	}
	if deps.Vault != nil {
		masked, _ := deps.Vault.MaskString(payload)
		return masked
	}
	masked, _ := secretshield.MaskString(payload)
	return masked
}

func packSkippedOutcome(sources []packSourceArg, res *snapcompact.PackResult, mode string) ToolOutcome {
	return ToolOutcome{
		Text: fmt.Sprintf("Skipped visual compaction (%s). Input tokens: %d, estimated frame tokens: %d, savings: %d%%. Keep text representation.",
			res.SkipReason, res.InputTokens, res.EstimatedFrameTokens, res.SavingsPct),
		LiveMeta: PackLiveMeta{
			Sources:    packSourceLabels(sources),
			Mode:       mode,
			Skipped:    true,
			SkipReason: res.SkipReason,
		},
	}
}

func packSourceLabels(sources []packSourceArg) []string {
	labels := make([]string, 0, len(sources))
	for _, s := range sources {
		labels = append(labels, s.Kind+":"+s.Target)
	}
	return labels
}

func savePackFrames(deps *Deps, activeRoot string, res *snapcompact.PackResult) (string, []string, ToolOutcome) {
	prefix, fail := packBatchPrefix(deps)
	if fail.IsError {
		return "", nil, fail
	}
	snapDir := resolveSnapDir(deps, activeRoot)
	savedNames, err := saveSnapFramesAtomic(snapDir, prefix, res.Frames)
	if err != nil {
		return "", nil, ToolOutcome{IsError: true, Text: fmt.Sprintf("save snap frames failed: %v", err)}
	}
	return snapDir, savedNames, ToolOutcome{}
}

func packBatchPrefix(deps *Deps) (string, ToolOutcome) {
	now := time.Now().UTC()
	if deps.Now != nil {
		now = deps.Now().UTC()
	}
	suffix, err := randomHex(4)
	if err != nil {
		return "", ToolOutcome{IsError: true, Text: fmt.Sprintf("generate frame batch id: %v", err)}
	}
	return fmt.Sprintf("pack-%s-%s", now.Format("20060102-150405"), suffix), ToolOutcome{}
}

type packDone struct {
	sources []packSourceArg
	res     *snapcompact.PackResult
	mode    string
	emit    bool
	snapDir string
	saved   []string
}

func packReport(d packDone) ToolOutcome {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Packed %d source(s) into %d PNG frame(s) (input_tokens=%d, frame_tokens=%d, savings=%d%%, mode=%s).\n",
		len(d.sources), len(d.res.Frames), d.res.InputTokens, d.res.EstimatedFrameTokens, d.res.SavingsPct, d.mode))
	if d.mode == config.SnapModeMCPImage && !d.emit {
		sb.WriteString("Note: mcp_image passthrough is disabled by server config (snapCompact.enabled=false); frames were saved to disk only.\n")
	}
	sb.WriteString("Saved frames:\n")
	savedPaths := make([]string, 0, len(d.saved))
	frameW, frameH := 0, 0
	for i, name := range d.saved {
		f := d.res.Frames[i]
		if i == 0 {
			frameW, frameH = f.Width, f.Height
		}
		fullPath := filepath.Join(d.snapDir, name)
		savedPaths = append(savedPaths, fullPath)
		sb.WriteString(fmt.Sprintf("- frame %d (%dx%d, %d bytes): %s\n", i+1, f.Width, f.Height, len(f.PNG), fullPath))
	}
	var images []*mcp.ImageContent
	if d.emit {
		images = packImages(d.res)
	}
	return ToolOutcome{
		Text:   sb.String(),
		Images: images,
		LiveMeta: PackLiveMeta{
			Sources:    packSourceLabels(d.sources),
			FrameCount: len(d.res.Frames),
			Width:      frameW,
			Height:     frameH,
			Mode:       d.mode,
			SavedPaths: savedPaths,
		},
	}
}

func packImages(res *snapcompact.PackResult) []*mcp.ImageContent {
	images := make([]*mcp.ImageContent, 0, len(res.Frames))
	for _, frame := range res.Frames {
		images = append(images, &mcp.ImageContent{MIMEType: "image/png", Data: frame.PNG})
	}
	return images
}

func handleClock(_ context.Context, deps *Deps, rawArgs json.RawMessage) ToolOutcome {
	if _, err := DecodeArgs[struct{}](rawArgs); err != nil {
		return ToolOutcome{IsError: true, Text: err.Error()}
	}
	now := time.Now()
	if deps != nil && deps.Now != nil {
		now = deps.Now()
	}
	_, offsetSec := now.Zone()
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("UTC: %s\n", now.UTC().Format(time.RFC3339Nano)))
	sb.WriteString(fmt.Sprintf("Local: %s\n", now.Local().Format(time.RFC3339Nano)))
	sb.WriteString(fmt.Sprintf("Timezone Offset Seconds: %d\n", offsetSec))
	sb.WriteString(fmt.Sprintf("Unix Epoch: %d\n", now.Unix()))
	return ToolOutcome{Text: sb.String()}
}

func loadPackSource(ctx context.Context, deps *Deps, activeRoot, kind, target string) (string, string, error) {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return "", "", errors.New("target must be non-empty")
	}
	chatID := chatctx.FromContext(ctx)
	switch kind {
	case "file":
		return loadFileSource(ctx, deps, chatID, trimmed)
	case "artifact":
		return loadArtifactSource(deps, target, trimmed)
	case "diff":
		return loadDiffSource(ctx, deps, chatID, activeRoot, trimmed)
	case "handoff":
		return loadHandoffSource(deps, chatID, activeRoot, trimmed)
	default:
		return "", "", fmt.Errorf("unsupported source kind %q", kind)
	}
}

func loadFileSource(ctx context.Context, deps *Deps, chatID, target string) (string, string, error) {
	resolved, data, err := readFileConfinedFor(deps.Workspace, chatID, target, 0)
	if err != nil {
		return "", "", err
	}
	if g := guardFor(deps, ctx); g != nil {
		g.RecordFileRead(resolved.RelPath)
	}
	return string(data), "file: " + filepath.ToSlash(resolved.RelPath), nil
}

func loadArtifactSource(deps *Deps, target, trimmed string) (string, string, error) {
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
}

func loadHandoffSource(deps *Deps, chatID, activeRoot, target string) (string, string, error) {
	relPath, err := resolveHandoffTarget(deps, chatID, activeRoot, target)
	if err != nil {
		return "", "", err
	}
	resolved, data, err := readFileConfinedFor(deps.Workspace, chatID, relPath, 0)
	if err != nil {
		return "", "", err
	}
	return string(data), "handoff: " + filepath.ToSlash(resolved.RelPath), nil
}

func loadDiffSource(ctx context.Context, deps *Deps, chatID, activeRoot, target string) (string, string, error) {
	if deps.Checkpoints == nil {
		return "", "", errors.New("checkpoint manager not initialized")
	}
	since, pathFilter, err := resolveDiffTarget(deps, chatID, target)
	if err != nil {
		return "", "", err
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
	label := "diff: " + since
	if pathFilter != "" {
		label += " (" + filepath.ToSlash(pathFilter) + ")"
	}
	return diffText(deps, &diffRes), label, nil
}

func resolveDiffTarget(deps *Deps, chatID, target string) (string, string, error) {
	switch target {
	case gitops.SinceLastDiff, gitops.SinceProjectOpen, gitops.SinceGitHead:
		return target, "", nil
	}
	resolved, err := deps.Workspace.ResolvePathFor(chatID, target)
	if err != nil {
		return "", "", err
	}
	return gitops.SinceGitHead, resolved.RelPath, nil
}

func diffText(deps *Deps, res *gitops.ShowDiffResult) string {
	if !res.Spilled || res.Artifact == nil || deps.Artifacts == nil {
		return res.Text
	}
	store := deps.Artifacts()
	if store == nil {
		return res.Text
	}
	rawDiff, err := store.Read(res.Artifact.ID)
	if err != nil || len(rawDiff) == 0 {
		return res.Text
	}
	return string(rawDiff)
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
		slices.Sort(names)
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
