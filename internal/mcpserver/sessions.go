package mcpserver

import (
	"container/list"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/workspace"
)

const (
	// MaxInMemorySessions is the hot in-memory LRU cap for per-chat session buckets.
	// Durable fields (activeRoot, per-chat Plan) persist on disk and rehydrate transparently
	// if an older chat returns after eviction or Hub restart.
	MaxInMemorySessions = 1024
	// SessionDiskTTL controls automatic pruning of stale on-disk chat session records.
	SessionDiskTTL = 30 * 24 * time.Hour
	// MaxDiskSessions triggers stale TTL cleanup when the chats directory grows large.
	MaxDiskSessions = 4096
	// MultiChatActiveWindow defines how recently two explicit chats must have been seen
	// to emit a soft warning when another tool call omits chat_id.
	MultiChatActiveWindow = 10 * time.Minute

	sessionChatsDirName = "chats"
)

// persistedChatSession stores lightweight durable per-chat state across Hub restarts.
type persistedChatSession struct {
	ChatID     string    `json:"chatId"`
	ActiveRoot string    `json:"activeRoot,omitempty"`
	UpdatedAt  time.Time `json:"updatedAt,omitempty"`
}

type chatSessionEntry struct {
	chatID   string
	guard    *loopguard.Guard
	lastSeen time.Time
	hydrated bool
	elem     *list.Element
}

// SessionStore coordinates bounded in-memory per-chat loop guards, recent multi-chat
// activity tracking, and disk-persisted activeRoot rehydration.
type SessionStore struct {
	configDir    string
	now          func() time.Time
	defaultGuard *loopguard.Guard

	mu       sync.Mutex // guards sessions, order
	sessions map[string]*chatSessionEntry
	order    *list.List // front = MRU, back = LRU; Value = *chatSessionEntry

	lockMu sync.Mutex // guards fileLocks
	locks  map[string]*sync.Mutex
}

// NewSessionStore creates a SessionStore rooted at configDir using defaultGuard for DefaultID.
func NewSessionStore(configDir string, defaultGuard *loopguard.Guard, nowFn func() time.Time) *SessionStore {
	if defaultGuard == nil {
		defaultGuard = loopguard.NewGuard()
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &SessionStore{
		configDir:    strings.TrimSpace(configDir),
		now:          nowFn,
		defaultGuard: defaultGuard,
		sessions:     make(map[string]*chatSessionEntry),
		order:        list.New(),
		locks:        make(map[string]*sync.Mutex),
	}
}

// GuardFor returns the isolated loopguard.Guard for chatID (or defaultGuard for DefaultID).
func (s *SessionStore) GuardFor(chatID string) *loopguard.Guard {
	if s == nil {
		return nil
	}
	if !chatctx.IsExplicitID(chatID) {
		return s.defaultGuard
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.touchLocked(chatID).guard
}

// TouchAndHydrate records activity for chatID and, on first sight in this Hub process,
// rehydrates any persisted activeRoot from disk into ws.
func (s *SessionStore) TouchAndHydrate(chatID string, ws *workspace.Manager) {
	if s == nil || !chatctx.IsExplicitID(chatID) {
		return
	}
	s.mu.Lock()
	entry := s.touchLocked(chatID)
	needHydrate := !entry.hydrated
	entry.hydrated = true
	s.mu.Unlock()

	if !needHydrate || ws == nil || s.configDir == "" {
		return
	}
	if rec, ok := s.loadPersisted(chatID); ok && rec.ActiveRoot != "" {
		ws.RestoreActiveRootFor(chatID, rec.ActiveRoot)
	}
}

// SaveActiveRoot persists chatID's active workspace root atomically on disk so it
// survives in-memory LRU eviction and Hub restarts.
func (s *SessionStore) SaveActiveRoot(chatID, activeRoot string) {
	if s == nil || !chatctx.IsExplicitID(chatID) || s.configDir == "" {
		return
	}
	s.mu.Lock()
	entry := s.touchLocked(chatID)
	entry.hydrated = true
	s.mu.Unlock()

	rec := persistedChatSession{
		ChatID:     chatID,
		ActiveRoot: strings.TrimSpace(activeRoot),
		UpdatedAt:  s.now().UTC(),
	}
	_ = s.savePersisted(chatID, rec)
}

// RecentActiveExplicitCount returns how many distinct explicit chats were active
// within MultiChatActiveWindow.
func (s *SessionStore) RecentActiveExplicitCount() int {
	if s == nil {
		return 0
	}
	cutoff := s.now().Add(-MultiChatActiveWindow)
	s.mu.Lock()
	defer s.mu.Unlock()

	count := 0
	for elem := s.order.Front(); elem != nil; elem = elem.Next() {
		entry := elem.Value.(*chatSessionEntry)
		if entry.lastSeen.Before(cutoff) {
			break
		}
		count++
	}
	return count
}

// InvalidatePathAll removes cached duplicate-read fingerprints for canonicalPath across
// all tracked guards (default and explicit chats).
func (s *SessionStore) InvalidatePathAll(canonicalPath string) {
	if s == nil || canonicalPath == "" {
		return
	}
	if s.defaultGuard != nil {
		s.defaultGuard.InvalidatePath(canonicalPath)
	}
	s.mu.Lock()
	guards := make([]*loopguard.Guard, 0, len(s.sessions))
	for _, entry := range s.sessions {
		if entry.guard != nil {
			guards = append(guards, entry.guard)
		}
	}
	s.mu.Unlock()

	for _, g := range guards {
		g.InvalidatePath(canonicalPath)
	}
}

func (s *SessionStore) touchLocked(chatID string) *chatSessionEntry {
	now := s.now()
	if entry, ok := s.sessions[chatID]; ok {
		entry.lastSeen = now
		s.order.MoveToFront(entry.elem)
		return entry
	}
	entry := &chatSessionEntry{
		chatID:   chatID,
		guard:    loopguard.NewGuard(),
		lastSeen: now,
	}
	entry.elem = s.order.PushFront(entry)
	s.sessions[chatID] = entry

	for len(s.sessions) > MaxInMemorySessions {
		back := s.order.Back()
		if back == nil {
			break
		}
		old := back.Value.(*chatSessionEntry)
		s.order.Remove(back)
		delete(s.sessions, old.chatID)
	}
	return entry
}

func (s *SessionStore) pathMutex(lockPath string) *sync.Mutex {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()
	m, ok := s.locks[lockPath]
	if !ok {
		m = &sync.Mutex{}
		s.locks[lockPath] = m
	}
	return m
}

func (s *SessionStore) sessionPaths(chatID string) (dir, filePath, lockPath string) {
	dir = filepath.Join(filepath.Clean(s.configDir), sessionChatsDirName)
	stem := chatctx.StorageKey(chatID)
	return dir, filepath.Join(dir, stem+".json"), filepath.Join(dir, stem+".lock")
}

func (s *SessionStore) loadPersisted(chatID string) (persistedChatSession, bool) {
	_, filePath, lockPath := s.sessionPaths(chatID)
	pm := s.pathMutex(lockPath)
	pm.Lock()
	defer pm.Unlock()

	raw, err := os.ReadFile(filePath)
	if err != nil {
		return persistedChatSession{}, false
	}
	var rec persistedChatSession
	if err := json.Unmarshal(raw, &rec); err != nil {
		return persistedChatSession{}, false
	}
	return rec, true
}

func (s *SessionStore) savePersisted(chatID string, rec persistedChatSession) error {
	dir, filePath, lockPath := s.sessionPaths(chatID)
	pm := s.pathMutex(lockPath)
	pm.Lock()
	defer pm.Unlock()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(dir, 0o700)
	}

	fl := flock.New(lockPath)
	if err := fl.Lock(); err != nil {
		return fmt.Errorf("acquire session lock %s: %w", lockPath, err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(lockPath, 0o600)
	}

	encoded, err := json.MarshalIndent(rec, "", "  ")
	if err == nil {
		encoded = append(encoded, '\n')
		err = writeSessionFileAtomic(filePath, encoded)
	}
	if err == nil {
		s.pruneStaleDiskSessions(dir)
	}
	unlockErr := fl.Unlock()
	return errors.Join(err, unlockErr)
}

func (s *SessionStore) pruneStaleDiskSessions(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= MaxDiskSessions {
		return
	}
	cutoff := s.now().UTC().Add(-SessionDiskTTL)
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
			_ = os.Remove(filepath.Join(dir, entry.Name()))
			_ = os.Remove(filepath.Join(dir, base+".lock"))
		}
	}
}

func writeSessionFileAtomic(target string, data []byte) error {
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".chat-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}
