package memory

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"gosuda.org/webjjonku/internal/artifact"
	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/loopguard"
)

const (
	handoffTimestampLayout = "20060102-150405"
	maxHandoffCollisions   = 1000
)

// FailedCommandRecord captures a recent failing shell command for session handoff context.
type FailedCommandRecord struct {
	Command     string `json:"command"`
	ExitCode    int    `json:"exitCode"`
	Summary     string `json:"summary,omitempty"`
	ArtifactURI string `json:"artifactUri,omitempty"`
}

// HandoffRequest supplies inputs for assembling a 6-section session handoff document.
type HandoffRequest struct {
	WorkspaceRoot  string
	ChatID         string
	Goal           string
	Constraints    string
	KeyDecisions   string
	NextSteps      string
	FileOps        []loopguard.FileOp
	GitDiffStat    string
	FailedCommands []FailedCommandRecord
	Artifacts      []artifact.ArtifactMeta
	Now            func() time.Time
}

// HandoffResult contains the saved handoff file paths, markdown document, and resume prompt.
type HandoffResult struct {
	FilePath     string
	RelPath      string
	Markdown     string
	ResumePrompt string
}

// BuildSessionHandoff assembles a 6-section handoff markdown document from saved
// workspace memory and request context, writes it atomically to
// <workspaceRoot>/.webjjonku/handoffs/<YYYYMMDD-HHMMSS>.md with 0600 permissions,
// and returns a paste-ready resume prompt for starting a fresh chat.
func (s *Store) BuildSessionHandoff(req HandoffRequest) (HandoffResult, error) {
	if s == nil || s.configDir == "" {
		return HandoffResult{}, ErrEmptyConfigDir
	}
	canonical := canonicalizeWorkspaceRoot(req.WorkspaceRoot)
	if canonical == "" {
		return HandoffResult{}, ErrEmptyWorkspace
	}

	data, err := s.LoadForChat(canonical, req.ChatID)
	if err != nil {
		return HandoffResult{}, fmt.Errorf("load memory for handoff: %w", err)
	}

	nowFn := req.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ts := nowFn()

	markdown := renderHandoffMarkdown(req, data, ts)

	handoffsDir := filepath.Join(canonical, ".webjjonku", "handoffs")
	if err := ensurePrivateDir(handoffsDir); err != nil {
		return HandoffResult{}, fmt.Errorf("create handoffs directory: %w", err)
	}

	fileName, absPath, err := s.writeUniqueHandoffFile(handoffsDir, ts.Format(handoffTimestampLayout), []byte(markdown))
	if err != nil {
		return HandoffResult{}, err
	}

	relPath := path.Join(".webjjonku", "handoffs", fileName)
	resumePrompt := buildResumePrompt(relPath, req.Goal, req.ChatID)

	return HandoffResult{
		FilePath:     absPath,
		RelPath:      relPath,
		Markdown:     markdown,
		ResumePrompt: resumePrompt,
	}, nil
}

func (s *Store) writeUniqueHandoffFile(handoffsDir, baseStamp string, content []byte) (string, string, error) {
	pm := s.pathMutex(filepath.Join(handoffsDir, ".handoffs.lock"))
	pm.Lock()
	defer pm.Unlock()

	for attempt := 1; attempt <= maxHandoffCollisions; attempt++ {
		fileName := baseStamp + ".md"
		if attempt > 1 {
			fileName = fmt.Sprintf("%s-%d.md", baseStamp, attempt)
		}
		target := filepath.Join(handoffsDir, fileName)

		// Reserve target exclusively so concurrent processes cannot collide.
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", "", fmt.Errorf("reserve handoff file %s: %w", target, err)
		}
		if closeErr := f.Close(); closeErr != nil {
			_ = os.Remove(target)
			return "", "", fmt.Errorf("close reserved handoff file %s: %w", target, closeErr)
		}

		if writeErr := writeFileAtomic(target, content); writeErr != nil {
			_ = os.Remove(target)
			return "", "", fmt.Errorf("write handoff file %s: %w", target, writeErr)
		}
		return fileName, target, nil
	}

	return "", "", fmt.Errorf("could not allocate unique handoff filename for timestamp %s", baseStamp)
}

func renderHandoffMarkdown(req HandoffRequest, data MemoryData, ts time.Time) string {
	var b strings.Builder

	fmt.Fprintf(&b, "# Session Handoff (%s)\n\n", ts.UTC().Format(time.RFC3339))

	writeHandoffText(&b, "## Goal\n", req.Goal, "(Not specified)")
	writeHandoffText(&b, "## Constraints & Preferences\n", req.Constraints, "(None specified)")

	inProgress, pending := writeHandoffProgress(&b, data)

	writeHandoffText(&b, "## Key Decisions\n", req.KeyDecisions, "(None recorded)")
	writeHandoffContext(&b, req, data)
	writeHandoffNextSteps(&b, req.NextSteps, inProgress, pending)

	return b.String()
}

func writeHandoffText(b *strings.Builder, title, value, fallback string) {
	b.WriteString(title)
	text := strings.TrimSpace(value)
	if text == "" {
		text = fallback
	}
	b.WriteString(text)
	b.WriteString("\n\n")
}

func writeHandoffProgress(b *strings.Builder, data MemoryData) (inProgress, pending []string) {
	b.WriteString("## Progress\n")
	if exp := strings.TrimSpace(data.PlanExplanation); exp != "" {
		b.WriteString(exp)
		b.WriteString("\n\n")
	}

	done, inProgress, pending := groupPlanSteps(data.Plan)

	b.WriteString("### Done\n")
	writeStepList(b, "[x]", done)
	b.WriteString("\n### In Progress\n")
	writeStepList(b, "[~]", inProgress)
	b.WriteString("\n### Pending\n")
	writeStepList(b, "[ ]", pending)
	b.WriteByte('\n')

	return inProgress, pending
}

func groupPlanSteps(plan []PlanStep) (done, inProgress, pending []string) {
	for _, step := range plan {
		switch step.Status {
		case StatusCompleted:
			done = append(done, step.Step)
		case StatusInProgress:
			inProgress = append(inProgress, step.Step)
		case StatusPending:
			pending = append(pending, step.Step)
		}
	}
	return done, inProgress, pending
}

func writeHandoffContext(b *strings.Builder, req HandoffRequest, data MemoryData) {
	b.WriteString("## Critical Context\n")

	var ctxParts []string
	if filesTree := loopguard.FormatFileOps(req.FileOps, loopguard.DefaultMaxFileOps); filesTree != "" {
		ctxParts = append(ctxParts, "### Touched Files\n"+filesTree)
	}
	if diffStat := strings.TrimSpace(req.GitDiffStat); diffStat != "" {
		ctxParts = append(ctxParts, "### Git Diff Stat\n```text\n"+diffStat+"\n```")
	}
	if len(data.Notes) > 0 {
		ctxParts = append(ctxParts, "### Saved Memory Notes\n"+renderSortedNotes(data.Notes))
	}
	if len(req.FailedCommands) > 0 {
		ctxParts = append(ctxParts, "### Recent Failed Commands\n"+renderFailedCommands(req.FailedCommands))
	}
	if len(req.Artifacts) > 0 {
		ctxParts = append(ctxParts, "### Artifacts\n"+renderArtifactIndex(req.Artifacts))
	}

	if len(ctxParts) == 0 {
		b.WriteString("(No additional critical context recorded)\n\n")
		return
	}
	b.WriteString(strings.Join(ctxParts, "\n\n"))
	b.WriteString("\n\n")
}

func writeHandoffNextSteps(b *strings.Builder, nextSteps string, inProgress, pending []string) {
	b.WriteString("## Next Steps\n")
	if trimmed := strings.TrimSpace(nextSteps); trimmed != "" {
		b.WriteString(trimmed)
		b.WriteByte('\n')
		return
	}
	if len(inProgress) == 0 && len(pending) == 0 {
		b.WriteString("(Not specified)\n")
		return
	}
	for _, step := range inProgress {
		fmt.Fprintf(b, "- Continue: %s\n", step)
	}
	for _, step := range pending {
		fmt.Fprintf(b, "- Next: %s\n", step)
	}
}

func writeStepList(b *strings.Builder, marker string, steps []string) {
	if len(steps) == 0 {
		b.WriteString("- (None)\n")
		return
	}
	for _, step := range steps {
		fmt.Fprintf(b, "- %s %s\n", marker, step)
	}
}

func renderFailedCommands(cmds []FailedCommandRecord) string {
	var b strings.Builder
	for i, rec := range cmds {
		if i > 0 {
			b.WriteByte('\n')
		}
		cmd := strings.TrimSpace(rec.Command)
		if cmd == "" {
			cmd = "(unknown command)"
		}
		fmt.Fprintf(&b, "- `%s` (exit %d)", cmd, rec.ExitCode)
		if summary := strings.TrimSpace(rec.Summary); summary != "" {
			fmt.Fprintf(&b, ": %s", summary)
		}
		if uri := strings.TrimSpace(rec.ArtifactURI); uri != "" {
			fmt.Fprintf(&b, " [%s]", uri)
		}
	}
	return b.String()
}

func renderArtifactIndex(artifacts []artifact.ArtifactMeta) string {
	var b strings.Builder
	for i, art := range artifacts {
		if i > 0 {
			b.WriteByte('\n')
		}
		uri := strings.TrimSpace(art.URI)
		if uri == "" {
			uri = fmt.Sprintf("artifact://%d", art.ID)
		}
		sizeBytes := art.TotalBytes
		if sizeBytes == 0 && art.StoredBytes > 0 {
			sizeBytes = art.StoredBytes
		}
		if art.Truncated {
			fmt.Fprintf(&b, "- %s (%d lines, %d bytes, truncated)", uri, art.Lines, sizeBytes)
		} else {
			fmt.Fprintf(&b, "- %s (%d lines, %d bytes)", uri, art.Lines, sizeBytes)
		}
	}
	return b.String()
}

func buildResumePrompt(relPath, goal, chatID string) string {
	var b strings.Builder
	b.WriteString("Resume work from the saved session handoff:\n")
	if chatctx.IsExplicitID(chatID) {
		fmt.Fprintf(&b, "1. Call `get_agent_brief(chat_id=%q)` and `recall(chat_id=%q)` to load workspace context and saved state (reuse `chat_id=%q` on all subsequent tool calls).\n", chatID, chatID, chatID)
	} else {
		b.WriteString("1. Call `get_agent_brief` and `recall` to load workspace context and saved state.\n")
	}
	fmt.Fprintf(&b, "2. Read `%s` using `read_file` for full progress, touched files, diff summary, and artifacts.\n", relPath)
	b.WriteString("3. Verify load-bearing claims in the handoff against the current codebase before making edits.\n")
	if trimmedGoal := strings.TrimSpace(goal); trimmedGoal != "" {
		fmt.Fprintf(&b, "Goal: %s", trimmedGoal)
	}
	return b.String()
}
