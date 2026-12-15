package mcpserver

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/rs/zerolog"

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
	UpdatedAt  time.Time `json:"updatedAt"`
}

type chatSessionEntry struct {
	chatID   string
	guard    *loopguard.Guard
	lastSeen time.Time
	elem     *list.Element
}

// SessionStore coordinates bounded in-memory per-chat loop guards, recent multi-chat
// activity tracking, and disk-persisted activeRoot rehydration.
type SessionStore struct {
	configDir    string
	now          func() time.Time
	defaultGuard *loopguard.Guard
	logger       zerolog.Logger
	unlock       func(*flock.Flock) error

	mu       sync.Mutex // guards sessions, order
	sessions map[string]*chatSessionEntry
	order    *list.List // front = MRU, back = LRU; Value = *chatSessionEntry

	lockSeed maphash.Seed
	locks    [64]sync.Mutex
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
		logger:       zerolog.New(os.Stderr),
		unlock:       (*flock.Flock).Unlock,
		sessions:     make(map[string]*chatSessionEntry),
		order:        list.New(),
		lockSeed:     maphash.MakeSeed(),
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
	return s.touchLocked(chatID, s.now()).guard
}

func (s *SessionStore) TouchAndHydrate(chatID string, ws *workspace.Manager) {
	if s == nil || !chatctx.IsExplicitID(chatID) {
		return
	}
	s.mu.Lock()
	s.touchLocked(chatID, s.now())
	s.mu.Unlock()

	if ws == nil || s.configDir == "" || ws.RefreshCachedChatRoot(chatID) {
		return
	}
	_, filePath, lockPath := s.sessionPaths(chatID)
	pm := s.pathMutex(lockPath)
	pm.Lock()
	defer pm.Unlock()
	if ws.RefreshCachedChatRoot(chatID) {
		return
	}
	if root, ok := loadPersistedRoot(filePath); ok {
		ws.RestoreActiveRootFor(chatID, root)
	}
}

// SaveActiveRoot prepares the session record before publish validates and binds the selection.
func (s *SessionStore) SaveActiveRoot(ctx context.Context, chatID, activeRoot string, publish func(commit func() error) error) error {
	if s == nil || !chatctx.IsExplicitID(chatID) || s.configDir == "" {
		return publish(nil)
	}
	updated := s.now()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.touchLocked(chatID, updated)
	s.mu.Unlock()

	dir, filePath, lockPath := s.sessionPaths(chatID)
	fl, err := lockSession(ctx, dir, lockPath)
	if err != nil {
		return err
	}
	rec := persistedChatSession{ChatID: chatID, ActiveRoot: activeRoot, UpdatedAt: updated.UTC()}
	tmp, err := stageSessionFile(dir, rec)
	if err == nil {
		pm := s.pathMutex(lockPath)
		pm.Lock()
		err = publish(func() error { return os.Rename(tmp, filePath) })
		pm.Unlock()
		if err != nil {
			err = errors.Join(err, os.Remove(tmp))
		}
	}
	if unlockErr := s.unlock(fl); unlockErr != nil {
		s.logger.Warn().Err(unlockErr).Msg("release chat session lock")
	}
	if err != nil {
		return fmt.Errorf("save active workspace %q: %w", activeRoot, err)
	}
	s.pruneStaleDiskSessions(dir)
	return nil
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

func (s *SessionStore) touchLocked(chatID string, now time.Time) *chatSessionEntry {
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
	return &s.locks[maphash.String(s.lockSeed, lockPath)%uint64(len(s.locks))]
}

func (s *SessionStore) sessionPaths(chatID string) (dir, filePath, lockPath string) {
	dir = filepath.Join(filepath.Clean(s.configDir), sessionChatsDirName)
	stem := chatctx.StorageKey(chatID)
	return dir, filepath.Join(dir, stem+".json"), filepath.Join(dir, stem+".lock")
}

func loadPersistedRoot(filePath string) (string, bool) {
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return "", errors.Is(err, os.ErrNotExist)
	}
	var rec persistedChatSession
	if err := json.Unmarshal(raw, &rec); err != nil {
		return "", false
	}
	return rec.ActiveRoot, true
}

func lockSession(ctx context.Context, dir, lockPath string) (*flock.Flock, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create chat directory: %w", err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(dir, 0o700)
	}
	fl := flock.New(lockPath)
	if _, err := fl.TryLockContext(ctx, 10*time.Millisecond); err != nil {
		return nil, fmt.Errorf("acquire session lock %s: %w", lockPath, err)
	}
	if runtime.GOOS != "windows" {
		_ = os.Chmod(lockPath, 0o600)
	}
	return fl, nil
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
			if err := pruneExpiredSession(filepath.Join(dir, entry.Name()), cutoff); err != nil && !errors.Is(err, os.ErrNotExist) {
				s.logger.Warn().Err(err).Msg("prune expired chat session")
			}
		}
	}
}

func pruneExpiredSession(path string, cutoff time.Time) (err error) {
	fl := flock.New(strings.TrimSuffix(path, ".json") + ".lock")
	if ok, lockErr := fl.TryLock(); lockErr != nil || !ok {
		return lockErr
	}
	defer func() { err = errors.Join(err, fl.Unlock()) }()
	info, err := os.Stat(path)
	if err != nil || !info.ModTime().Before(cutoff) {
		return err
	}
	return os.Remove(path)
}

func stageSessionFile(dir string, rec persistedChatSession) (string, error) {
	encoded, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".chat-tmp-*")
	if err != nil {
		return "", err
	}
	if err = tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(append(encoded, '\n'))
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return "", errors.Join(err, os.Remove(tmp.Name()))
	}
	return tmp.Name(), nil
}
