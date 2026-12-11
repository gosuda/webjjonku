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

	// 1. Goal
	b.WriteString("## Goal\n")
	goal := strings.TrimSpace(req.Goal)
	if goal == "" {
		goal = "(Not specified)"
	}
	b.WriteString(goal)
	b.WriteString("\n\n")

	// 2. Constraints & Preferences
	b.WriteString("## Constraints & Preferences\n")
	constraints := strings.TrimSpace(req.Constraints)
	if constraints == "" {
		constraints = "(None specified)"
	}
	b.WriteString(constraints)
	b.WriteString("\n\n")

	// 3. Progress
	b.WriteString("## Progress\n")
	if exp := strings.TrimSpace(data.PlanExplanation); exp != "" {
		b.WriteString(exp)
		b.WriteString("\n\n")
	}
	var doneSteps, inProgressSteps, pendingSteps []string
	for _, step := range data.Plan {
		switch step.Status {
		case StatusCompleted:
			doneSteps = append(doneSteps, step.Step)
		case StatusInProgress:
			inProgressSteps = append(inProgressSteps, step.Step)
		case StatusPending:
			pendingSteps = append(pendingSteps, step.Step)
		}
	}

	b.WriteString("### Done\n")
	writeStepList(&b, "[x]", doneSteps)
	b.WriteString("\n### In Progress\n")
	writeStepList(&b, "[~]", inProgressSteps)
	b.WriteString("\n### Pending\n")
	writeStepList(&b, "[ ]", pendingSteps)
	b.WriteByte('\n')

	// 4. Key Decisions
	b.WriteString("## Key Decisions\n")
	decisions := strings.TrimSpace(req.KeyDecisions)
	if decisions == "" {
		decisions = "(None recorded)"
	}
	b.WriteString(decisions)
	b.WriteString("\n\n")

	// 5. Critical Context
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
	} else {
		b.WriteString(strings.Join(ctxParts, "\n\n"))
		b.WriteString("\n\n")
	}

	// 6. Next Steps
	b.WriteString("## Next Steps\n")
	nextSteps := strings.TrimSpace(req.NextSteps)
	if nextSteps != "" {
		b.WriteString(nextSteps)
		b.WriteByte('\n')
	} else if len(inProgressSteps) > 0 || len(pendingSteps) > 0 {
		for _, step := range inProgressSteps {
			fmt.Fprintf(&b, "- Continue: %s\n", step)
		}
		for _, step := range pendingSteps {
			fmt.Fprintf(&b, "- Next: %s\n", step)
		}
	} else {
		b.WriteString("(Not specified)\n")
	}

	return b.String()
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
