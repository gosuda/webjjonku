package memory

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"gosuda.org/webjjonku/internal/chatctx"
)

const (
	// MaxNotesBytes is the maximum total UTF-8 byte length across all note keys and values (16 KiB).
	MaxNotesBytes = 16 * 1024

	// StatusPending marks a plan step that has not started yet.
	StatusPending = "pending"
	// StatusInProgress marks the single currently active plan step.
	StatusInProgress = "in_progress"
	// StatusCompleted marks a finished plan step.
	StatusCompleted = "completed"

	maxSlugLen       = 32
	fallbackSlug     = "project"
	memoryFileName   = "memory.json"
	memoryLockName   = "memory.lock"
	projectsDirName  = "projects"
	chatsDirName     = "chats"
	chatPlanTTL      = 30 * 24 * time.Hour
	maxChatPlanFiles = 4096
	handoverClaimMsg = "Note: Verify load-bearing claims from saved memory against current code before acting."
)

var (
	// ErrEmptyConfigDir indicates Store was constructed without a config directory.
	ErrEmptyConfigDir = errors.New("memory config directory is empty")
	// ErrEmptyWorkspace indicates a workspace root argument was empty.
	ErrEmptyWorkspace = errors.New("workspace root is empty")
	// ErrInvalidNote indicates a note key or value was empty after trimming.
	ErrInvalidNote = errors.New("invalid memory note")
	// ErrNoteExists indicates Remember was called for a key that already exists.
	ErrNoteExists = errors.New("memory note already exists")
	// ErrNoteNotFound indicates UpdateNote or ForgetNote targeted a missing key.
	ErrNoteNotFound = errors.New("memory note not found")
	// ErrNotesBudgetExceeded indicates adding or updating a note would exceed MaxNotesBytes.
	ErrNotesBudgetExceeded = errors.New("memory notes budget exceeded")
	// ErrInvalidPlanStep indicates a plan step has empty text or an unsupported status.
	ErrInvalidPlanStep = errors.New("invalid plan step")
	// ErrMultipleInProgress indicates UpdatePlan received more than one in_progress step.
	ErrMultipleInProgress = errors.New("plan may contain at most one in_progress step")
)

// PlanStep represents a single tracked task item inside a workspace plan.
type PlanStep struct {
	Step   string `json:"step"`
	Status string `json:"status"`
}

// ChatPlanData holds a persisted per-chat plan checklist isolated from other chats
// sharing the same workspace.
type ChatPlanData struct {
	ChatID          string     `json:"chatId"`
	WorkspaceRoot   string     `json:"workspaceRoot"`
	Plan            []PlanStep `json:"plan"`
	PlanExplanation string     `json:"planExplanation,omitempty"`
	UpdatedAt       time.Time  `json:"updatedAt,omitempty"`
}

// MemoryData holds the persisted plan and working memory notes for a workspace.
type MemoryData struct {
	WorkspaceRoot   string            `json:"workspaceRoot"`
	Plan            []PlanStep        `json:"plan"`
	PlanExplanation string            `json:"planExplanation,omitempty"`
	Notes           map[string]string `json:"notes"`
	UpdatedAt       time.Time         `json:"updatedAt,omitempty"`
}

// Store persists workspace plans and working memory notes under configDir
// outside the project tree, serialized with per-path mutexes and file locks.
type Store struct {
	configDir string
	now       func() time.Time

	mu    sync.Mutex             // guards locks
	locks map[string]*sync.Mutex // keyed by lock file path
}

// NewStore creates a Store backed by configDir.
func NewStore(configDir string) *Store {
	return &Store{
		configDir: strings.TrimSpace(configDir),
		now:       time.Now,
		locks:     make(map[string]*sync.Mutex),
	}
}

// MemoryPath returns the project-external path <configDir>/projects/<slug>-<sha256_12>/memory.json
// for workspaceRoot, or an empty string if the store or workspaceRoot is empty.
func (s *Store) MemoryPath(workspaceRoot string) string {
	if s == nil || s.configDir == "" {
		return ""
	}
	canonical := canonicalizeWorkspaceRoot(workspaceRoot)
	if canonical == "" {
		return ""
	}
	return filepath.Join(s.projectDir(canonical), memoryFileName)
}

// NotesBytes returns the total UTF-8 byte length across all note keys and values.
func NotesBytes(notes map[string]string) int {
	total := 0
	for k, v := range notes {
		total += len(k) + len(v)
	}
	return total
}

// Load reads persisted memory for workspaceRoot. When no memory file exists yet,
// Load returns an empty MemoryData with an initialized Notes map.
func (s *Store) Load(workspaceRoot string) (MemoryData, error) {
	var result MemoryData
	err := s.withLock(workspaceRoot, false, func(memPath, canonical string) error {
		data, loadErr := readMemoryFile(memPath, canonical)
		if loadErr != nil {
			return loadErr
		}
		result = data
		return nil
	})
	if err != nil {
		return MemoryData{}, err
	}
	return result, nil
}

// LoadForChat loads workspace-shared notes combined with chatID's isolated plan.
// When chatID is empty or DefaultID, it delegates directly to Load.
func (s *Store) LoadForChat(workspaceRoot, chatID string) (MemoryData, error) {
	if !chatctx.IsExplicitID(chatID) {
		return s.Load(workspaceRoot)
	}
	base, err := s.Load(workspaceRoot)
	if err != nil {
		return MemoryData{}, err
	}
	// Replace shared default plan with this chat's isolated plan while keeping workspace-shared Notes.
	base.Plan = []PlanStep{}
	base.PlanExplanation = ""
	err = s.withChatPlanLock(workspaceRoot, chatID, false, func(planPath, canonical string) error {
		cp, readErr := readChatPlanFile(planPath, chatID, canonical)
		if readErr != nil {
			return readErr
		}
		base.Plan = cp.Plan
		base.PlanExplanation = cp.PlanExplanation
		return nil
	})
	if err != nil {
		return MemoryData{}, err
	}
	return base, nil
}

// Recall loads and renders the current plan checklist and alphabetically sorted
// notes for workspaceRoot.
func (s *Store) Recall(workspaceRoot string) (string, MemoryData, error) {
	return s.RecallForChat(workspaceRoot, chatctx.DefaultID)
}

// RecallForChat loads and renders chatID's isolated plan together with workspace-shared notes.
func (s *Store) RecallForChat(workspaceRoot, chatID string) (string, MemoryData, error) {
	data, err := s.LoadForChat(workspaceRoot, chatID)
	if err != nil {
		return "", MemoryData{}, err
	}
	rendered := RenderSavedState(data)
	if rendered == "" {
		rendered = "No saved plan or memory notes."
	}
	return rendered, data, nil
}

// Remember creates a new memory note under lock. It rejects empty keys/values,
// duplicate keys, and writes that would exceed MaxNotesBytes.
func (s *Store) Remember(workspaceRoot, key, value string) error {
	trimmedKey := strings.TrimSpace(key)
	trimmedVal := strings.TrimSpace(value)
	if trimmedKey == "" || trimmedVal == "" {
		return fmt.Errorf("%w: key and value must be non-empty", ErrInvalidNote)
	}

	return s.withLock(workspaceRoot, true, func(memPath, canonical string) error {
		data, err := readMemoryFile(memPath, canonical)
		if err != nil {
			return err
		}
		if _, exists := data.Notes[trimmedKey]; exists {
			return fmt.Errorf("%w: %q (use update_memory_note to replace)", ErrNoteExists, trimmedKey)
		}
		currentBytes := NotesBytes(data.Notes)
		addedBytes := len(trimmedKey) + len(trimmedVal)
		nextBytes := currentBytes + addedBytes
		if nextBytes > MaxNotesBytes {
			return fmt.Errorf(
				"%w: %d/%d bytes currently used, adding %q (%d bytes) would reach %d bytes; shorten value or forget unused notes",
				ErrNotesBudgetExceeded,
				currentBytes,
				MaxNotesBytes,
				trimmedKey,
				addedBytes,
				nextBytes,
			)
		}
		data.Notes[trimmedKey] = trimmedVal
		data.UpdatedAt = s.now().UTC()
		return writeMemoryFile(memPath, data)
	})
}

// UpdateNote replaces an existing memory note under lock. It rejects empty
// keys/values, missing keys, and updates that would exceed MaxNotesBytes.
func (s *Store) UpdateNote(workspaceRoot, key, value string) error {
	trimmedKey := strings.TrimSpace(key)
	trimmedVal := strings.TrimSpace(value)
	if trimmedKey == "" || trimmedVal == "" {
		return fmt.Errorf("%w: key and value must be non-empty", ErrInvalidNote)
	}

	return s.withLock(workspaceRoot, true, func(memPath, canonical string) error {
		data, err := readMemoryFile(memPath, canonical)
		if err != nil {
			return err
		}
		oldVal, exists := data.Notes[trimmedKey]
		if !exists {
			return fmt.Errorf("%w: %q (use remember to create)", ErrNoteNotFound, trimmedKey)
		}
		currentBytes := NotesBytes(data.Notes)
		nextBytes := currentBytes - len(oldVal) + len(trimmedVal)
		if nextBytes > MaxNotesBytes {
			return fmt.Errorf(
				"%w: %d/%d bytes currently used, updating %q would reach %d bytes; shorten value or forget unused notes",
				ErrNotesBudgetExceeded,
				currentBytes,
				MaxNotesBytes,
				trimmedKey,
				nextBytes,
			)
		}
		data.Notes[trimmedKey] = trimmedVal
		data.UpdatedAt = s.now().UTC()
		return writeMemoryFile(memPath, data)
	})
}

// ForgetNote deletes an existing memory note under lock. It rejects empty or missing keys.
func (s *Store) ForgetNote(workspaceRoot, key string) error {
	trimmedKey := strings.TrimSpace(key)
	if trimmedKey == "" {
		return fmt.Errorf("%w: key must be non-empty", ErrInvalidNote)
	}

	return s.withLock(workspaceRoot, true, func(memPath, canonical string) error {
		data, err := readMemoryFile(memPath, canonical)
		if err != nil {
			return err
		}
		if _, exists := data.Notes[trimmedKey]; !exists {
			return fmt.Errorf("%w: %q", ErrNoteNotFound, trimmedKey)
		}
		delete(data.Notes, trimmedKey)
		data.UpdatedAt = s.now().UTC()
		return writeMemoryFile(memPath, data)
	})
}

// UpdatePlan validates and persists the workspace plan under lock, preserving
// existing notes, and returns the rendered checklist.
func (s *Store) UpdatePlan(workspaceRoot, explanation string, steps []PlanStep) (string, error) {
	normalized, err := validatePlanSteps(steps)
	if err != nil {
		return "", err
	}
	trimmedExplanation := strings.TrimSpace(explanation)

	var rendered string
	err = s.withLock(workspaceRoot, true, func(memPath, canonical string) error {
		data, readErr := readMemoryFile(memPath, canonical)
		if readErr != nil {
			return readErr
		}
		data.Plan = normalized
		data.PlanExplanation = trimmedExplanation
		data.UpdatedAt = s.now().UTC()
		if writeErr := writeMemoryFile(memPath, data); writeErr != nil {
			return writeErr
		}
		rendered = RenderPlan(data.Plan, data.PlanExplanation)
		return nil
	})
	if err != nil {
		return "", err
	}
	return rendered, nil
}

// UpdatePlanForChat validates and persists chatID's isolated plan checklist under lock
// while leaving workspace-shared Notes and other chats untouched.
func (s *Store) UpdatePlanForChat(workspaceRoot, chatID, explanation string, steps []PlanStep) (string, error) {
	if !chatctx.IsExplicitID(chatID) {
		return s.UpdatePlan(workspaceRoot, explanation, steps)
	}
	normalized, err := validatePlanSteps(steps)
	if err != nil {
		return "", err
	}
	trimmedExplanation := strings.TrimSpace(explanation)

	var rendered string
	err = s.withChatPlanLock(workspaceRoot, chatID, true, func(planPath, canonical string) error {
		cp := ChatPlanData{
			ChatID:          chatID,
			WorkspaceRoot:   canonical,
			Plan:            normalized,
			PlanExplanation: trimmedExplanation,
			UpdatedAt:       s.now().UTC(),
		}
		if writeErr := writeChatPlanFile(planPath, cp); writeErr != nil {
			return writeErr
		}
		rendered = RenderPlan(cp.Plan, cp.PlanExplanation)
		s.pruneOldChatPlanFiles(filepath.Dir(planPath))
		return nil
	})
	if err != nil {
		return "", err
	}
	return rendered, nil
}

// HasIncompletePlan reports whether workspaceRoot has any saved plan step in
// pending or in_progress status.
func (s *Store) HasIncompletePlan(workspaceRoot string) bool {
	return s.HasIncompletePlanForChat(workspaceRoot, chatctx.DefaultID)
}

// HasIncompletePlanForChat reports whether chatID's plan in workspaceRoot has any
// pending or in_progress step.
func (s *Store) HasIncompletePlanForChat(workspaceRoot, chatID string) bool {
	data, err := s.LoadForChat(workspaceRoot, chatID)
	if err != nil {
		return false
	}
	for _, step := range data.Plan {
		if step.Status == StatusPending || step.Status == StatusInProgress {
			return true
		}
	}
	return false
}

// RenderPlan formats plan steps as a [ ]/[~]/[x] checklist with a completion summary.
func RenderPlan(steps []PlanStep, explanation string) string {
	var b strings.Builder
	trimmedExp := strings.TrimSpace(explanation)
	if trimmedExp != "" {
		b.WriteString(trimmedExp)
		b.WriteByte('\n')
	}

	done := 0
	for _, step := range steps {
		marker := "[ ]"
		switch step.Status {
		case StatusInProgress:
			marker = "[~]"
		case StatusCompleted:
			marker = "[x]"
			done++
		}
		fmt.Fprintf(&b, "%s %s\n", marker, step.Step)
	}
	fmt.Fprintf(&b, "%d/%d steps completed", done, len(steps))
	return b.String()
}

// RenderSavedState renders persisted plan and alphabetically sorted notes for
// recall and agent brief injection. Returns an empty string when neither plan
// nor notes exist.
func RenderSavedState(data MemoryData) string {
	hasPlan := len(data.Plan) > 0
	hasNotes := len(data.Notes) > 0
	if !hasPlan && !hasNotes {
		return ""
	}

	var sections []string
	if hasPlan {
		sections = append(sections, "### Plan\n"+RenderPlan(data.Plan, data.PlanExplanation))
	}
	if hasNotes {
		sections = append(sections, "### Notes\n"+renderSortedNotes(data.Notes))
	}
	sections = append(sections, handoverClaimMsg)
	return strings.Join(sections, "\n\n")
}

func renderSortedNotes(notes map[string]string) string {
	keys := make([]string, 0, len(notes))
	for k := range notes {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "- %s: %s", k, notes[k])
	}
	return b.String()
}

func validatePlanSteps(steps []PlanStep) ([]PlanStep, error) {
	normalized := make([]PlanStep, 0, len(steps))
	inProgressCount := 0
	for i, step := range steps {
		text := strings.TrimSpace(step.Step)
		if text == "" {
			return nil, fmt.Errorf("%w: step %d has empty description", ErrInvalidPlanStep, i+1)
		}
		status := strings.TrimSpace(step.Status)
		switch status {
		case StatusPending, StatusCompleted:
		case StatusInProgress:
			inProgressCount++
		default:
			return nil, fmt.Errorf(
				"%w: step %d has invalid status %q (expected pending, in_progress, or completed)",
				ErrInvalidPlanStep,
				i+1,
				step.Status,
			)
		}
		normalized = append(normalized, PlanStep{
			Step:   text,
			Status: status,
		})
	}
	if inProgressCount > 1 {
		return nil, fmt.Errorf("%w: got %d in_progress steps", ErrMultipleInProgress, inProgressCount)
	}
	return normalized, nil
}

func (s *Store) projectDir(canonicalRoot string) string {
	slug := sanitizeSlug(filepath.Base(canonicalRoot))
	sum := sha256.Sum256([]byte(canonicalRoot))
	hash12 := hex.EncodeToString(sum[:])[:12]
	return filepath.Join(filepath.Clean(s.configDir), projectsDirName, slug+"-"+hash12)
}

func (s *Store) pathMutex(lockPath string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.locks[lockPath]
	if !ok {
		m = &sync.Mutex{}
		s.locks[lockPath] = m
	}
	return m
}

func (s *Store) withLock(workspaceRoot string, createDir bool, fn func(memPath, canonical string) error) error {
	if s == nil || s.configDir == "" {
		return ErrEmptyConfigDir
	}
	canonical := canonicalizeWorkspaceRoot(workspaceRoot)
	if canonical == "" {
		return ErrEmptyWorkspace
	}

	projDir := s.projectDir(canonical)
	memPath := filepath.Join(projDir, memoryFileName)
	lockPath := filepath.Join(projDir, memoryLockName)

	pm := s.pathMutex(lockPath)
	pm.Lock()
	defer pm.Unlock()

	if createDir {
		if err := ensurePrivateDir(projDir); err != nil {
			return fmt.Errorf("create memory directory: %w", err)
		}
	} else {
		if _, err := os.Stat(projDir); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fn(memPath, canonical)
			}
			return fmt.Errorf("stat memory directory: %w", err)
		}
	}

	fl := flock.New(lockPath)
	if err := fl.Lock(); err != nil {
		return fmt.Errorf("acquire memory lock %s: %v", lockPath, err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(lockPath, 0o600)
	}

	fnErr := fn(memPath, canonical)
	unlockErr := fl.Unlock()
	if unlockErr != nil {
		unlockErr = fmt.Errorf("release memory lock %s: %v", lockPath, unlockErr)
	}
	return errors.Join(fnErr, unlockErr)
}

func (s *Store) withChatPlanLock(workspaceRoot, chatID string, createDir bool, fn func(planPath, canonical string) error) error {
	if s == nil || s.configDir == "" {
		return ErrEmptyConfigDir
	}
	canonical := canonicalizeWorkspaceRoot(workspaceRoot)
	if canonical == "" {
		return ErrEmptyWorkspace
	}

	chatsDir := filepath.Join(s.projectDir(canonical), chatsDirName)
	stem := chatctx.StorageKey(chatID)
	planPath := filepath.Join(chatsDir, stem+".json")
	lockPath := filepath.Join(chatsDir, stem+".lock")

	pm := s.pathMutex(lockPath)
	pm.Lock()
	defer pm.Unlock()

	if createDir {
		if err := ensurePrivateDir(chatsDir); err != nil {
			return fmt.Errorf("create chat plan directory: %w", err)
		}
	} else {
		if _, err := os.Stat(planPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return fn(planPath, canonical)
			}
			return fmt.Errorf("stat chat plan file: %w", err)
		}
	}

	fl := flock.New(lockPath)
	if err := fl.Lock(); err != nil {
		return fmt.Errorf("acquire chat plan lock %s: %v", lockPath, err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(lockPath, 0o600)
	}

	fnErr := fn(planPath, canonical)
	unlockErr := fl.Unlock()
	if unlockErr != nil {
		unlockErr = fmt.Errorf("release chat plan lock %s: %v", lockPath, unlockErr)
	}
	return errors.Join(fnErr, unlockErr)
}

func readChatPlanFile(planPath, chatID, canonicalRoot string) (ChatPlanData, error) {
	empty := ChatPlanData{
		ChatID:        chatID,
		WorkspaceRoot: canonicalRoot,
		Plan:          []PlanStep{},
	}
	raw, err := os.ReadFile(planPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return empty, nil
		}
		return ChatPlanData{}, fmt.Errorf("read chat plan file %s: %w", planPath, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return empty, nil
	}
	var data ChatPlanData
	if err := json.Unmarshal(raw, &data); err != nil {
		return ChatPlanData{}, fmt.Errorf("parse chat plan file %s: %w", planPath, err)
	}
	if data.Plan == nil {
		data.Plan = []PlanStep{}
	}
	return data, nil
}

func writeChatPlanFile(planPath string, data ChatPlanData) error {
	if data.Plan == nil {
		data.Plan = []PlanStep{}
	}
	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return fmt.Errorf("encode chat plan file: %w", err)
	}
	encoded = append(encoded, '\n')
	return writeFileAtomic(planPath, encoded)
}

func (s *Store) pruneOldChatPlanFiles(chatsDir string) {
	entries, err := os.ReadDir(chatsDir)
	if err != nil || len(entries) <= maxChatPlanFiles {
		return
	}
	cutoff := s.now().UTC().Add(-chatPlanTTL)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			base := strings.TrimSuffix(entry.Name(), ".json")
			_ = os.Remove(filepath.Join(chatsDir, entry.Name()))
			_ = os.Remove(filepath.Join(chatsDir, base+".lock"))
		}
	}
}

func readMemoryFile(memPath, canonicalRoot string) (MemoryData, error) {
	empty := MemoryData{
		WorkspaceRoot: canonicalRoot,
		Plan:          []PlanStep{},
		Notes:         make(map[string]string),
	}

	raw, err := os.ReadFile(memPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return empty, nil
		}
		return MemoryData{}, fmt.Errorf("read memory file %s: %w", memPath, err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return empty, nil
	}

	var data MemoryData
	if err := json.Unmarshal(raw, &data); err != nil {
		return MemoryData{}, fmt.Errorf("parse memory file %s: %w", memPath, err)
	}
	if data.WorkspaceRoot == "" {
		data.WorkspaceRoot = canonicalRoot
	}
	if data.Plan == nil {
		data.Plan = []PlanStep{}
	}
	if data.Notes == nil {
		data.Notes = make(map[string]string)
	}
	return data, nil
}

func writeMemoryFile(memPath string, data MemoryData) error {
	if data.Plan == nil {
		data.Plan = []PlanStep{}
	}
	if data.Notes == nil {
		data.Notes = make(map[string]string)
	}
	encoded, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return fmt.Errorf("encode memory file: %w", err)
	}
	encoded = append(encoded, '\n')
	return writeFileAtomic(memPath, encoded)
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

func writeFileAtomic(target string, data []byte) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, writeErr := tmp.Write(data); writeErr != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", writeErr)
	}
	if syncErr := tmp.Sync(); syncErr != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", syncErr)
	}
	if closeErr := tmp.Close(); closeErr != nil {
		return fmt.Errorf("close temp file: %w", closeErr)
	}
	if chmodErr := os.Chmod(tmpPath, 0o600); chmodErr != nil {
		return fmt.Errorf("chmod temp file: %w", chmodErr)
	}
	if renameErr := os.Rename(tmpPath, target); renameErr != nil {
		return fmt.Errorf("rename temp file to %s: %w", target, renameErr)
	}
	cleanup = false

	if runtime.GOOS != "windows" {
		if d, openErr := os.Open(dir); openErr == nil {
			_ = d.Sync()
			_ = d.Close()
		}
	}
	return nil
}

func canonicalizeWorkspaceRoot(workspaceRoot string) string {
	trimmed := strings.TrimSpace(workspaceRoot)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	return filepath.Clean(abs)
}

func sanitizeSlug(base string) string {
	lower := strings.ToLower(strings.TrimSpace(base))
	var b strings.Builder
	lastDash := false
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > maxSlugLen {
		slug = strings.TrimRight(slug[:maxSlugLen], "-")
	}
	if slug == "" {
		return fallbackSlug
	}
	return slug
}
