package lock

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"gosuda.org/webjjonku/internal/sharedfile"
)

const (
	FlockFileName = "instance.flock"
	LockFileName  = "instance.lock"
)

// ErrAlreadyRunning indicates another live WebJjonku hub holds the profile lock.
var ErrAlreadyRunning = errors.New("webjjonku hub is already running")

// InstanceInfo describes a running WebJjonku profile hub for CLI-hub IPC discovery.
type InstanceInfo struct {
	PID           int    `json:"pid"`
	InstanceID    string `json:"instanceId"`
	Profile       string `json:"profile,omitempty"`
	Port          int    `json:"port"`
	BasePath      string `json:"basePath,omitempty"`
	LocalBaseURL  string `json:"localBaseUrl"`
	PublicBaseURL string `json:"publicBaseUrl,omitempty"`
	RelayURL      string `json:"relayUrl,omitempty"`
	IPCNetwork    string `json:"ipcNetwork,omitempty"`
	IPCAddress    string `json:"ipcAddress,omitempty"`
	IPCToken      string `json:"ipcToken"`
	StartedAt     string `json:"startedAt"`
}

// Handle owns an exclusive profile flock and its accompanying instance.lock metadata.
type Handle struct {
	mu        sync.Mutex // guards released, info, and lockfile writes
	configDir string
	lockPath  string
	fl        *flock.Flock
	info      InstanceInfo
	released  bool
}

// Acquire takes a non-blocking exclusive flock on <configDir>/instance.flock and
// writes <configDir>/instance.lock atomically with 0600 permissions.
func Acquire(configDir string, info InstanceInfo) (*Handle, error) {
	if strings.TrimSpace(configDir) == "" {
		return nil, errors.New("config directory is empty")
	}
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, fmt.Errorf("create lock directory: %w", err)
	}
	_ = os.Chmod(configDir, 0o700)

	flockPath := filepath.Join(configDir, FlockFileName)
	fl := flock.New(flockPath)
	locked, err := fl.TryLock()
	if err != nil {
		return nil, fmt.Errorf("acquire flock %s: %w", flockPath, err)
	}
	if !locked {
		return nil, ErrAlreadyRunning
	}
	_ = os.Chmod(flockPath, 0o600)

	populated, err := populateDefaults(info)
	if err != nil {
		_ = fl.Unlock()
		return nil, err
	}

	lockPath := filepath.Join(configDir, LockFileName)
	if err := writeLockAtomic(configDir, lockPath, populated); err != nil {
		_ = fl.Unlock()
		return nil, err
	}

	return &Handle{
		configDir: configDir,
		lockPath:  lockPath,
		fl:        fl,
		info:      populated,
	}, nil
}

// Info returns a snapshot of the current InstanceInfo.
func (h *Handle) Info() InstanceInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.info
}

// Update refreshes instance.lock atomically while preserving identity fields
// (PID, InstanceID, Profile, IPCToken, StartedAt) and listener fields if omitted.
func (h *Handle) Update(info InstanceInfo) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return errors.New("lock handle already released")
	}
	info = preserveIdentity(h.info, info)
	info = preserveListener(h.info, info)
	if err := writeLockAtomic(h.configDir, h.lockPath, info); err != nil {
		return err
	}
	h.info = info
	return nil
}

func preserveIdentity(current, info InstanceInfo) InstanceInfo {
	if info.PID == 0 {
		info.PID = current.PID
	}
	if info.InstanceID == "" {
		info.InstanceID = current.InstanceID
	}
	if info.Profile == "" {
		info.Profile = current.Profile
	}
	if info.IPCToken == "" {
		info.IPCToken = current.IPCToken
	}
	if info.StartedAt == "" {
		info.StartedAt = current.StartedAt
	}
	return info
}

func preserveListener(current, info InstanceInfo) InstanceInfo {
	if info.Port == 0 {
		info.Port = current.Port
	}
	if info.BasePath == "" {
		info.BasePath = current.BasePath
	}
	if info.LocalBaseURL == "" {
		info.LocalBaseURL = preservedLocalURL(current, info)
	}
	if info.IPCNetwork == "" {
		info.IPCNetwork = current.IPCNetwork
	}
	if info.IPCAddress == "" {
		info.IPCAddress = current.IPCAddress
	}
	return info
}

func preservedLocalURL(current, info InstanceInfo) string {
	if info.Port == current.Port && current.LocalBaseURL != "" {
		return current.LocalBaseURL
	}
	if info.Port > 0 {
		return fmt.Sprintf("http://127.0.0.1:%d", info.Port)
	}
	return ""
}

// Release removes instance.lock and unlocks instance.flock. Safe to call multiple times.
func (h *Handle) Release() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.released {
		return nil
	}
	h.released = true

	removeErr := sharedfile.Remove(h.lockPath)
	if errors.Is(removeErr, os.ErrNotExist) {
		removeErr = nil
	}
	unlockErr := h.fl.Unlock()
	return errors.Join(removeErr, unlockErr)
}

// ReadLive probes <configDir>/instance.flock non-blockingly and returns the
// running instance metadata only when a live process actively holds the flock.
func ReadLive(configDir string) (*InstanceInfo, bool, error) {
	if strings.TrimSpace(configDir) == "" {
		return nil, false, errors.New("config directory is empty")
	}
	flockPath := filepath.Join(configDir, FlockFileName)
	if _, err := os.Stat(flockPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("stat flock %s: %w", flockPath, err)
	}

	fl := flock.New(flockPath)
	locked, err := fl.TryLock()
	if err != nil {
		return nil, false, fmt.Errorf("probe flock %s: %w", flockPath, err)
	}
	if locked {
		_ = fl.Unlock()
		return nil, false, nil
	}

	lockPath := filepath.Join(configDir, LockFileName)
	data, err := sharedfile.Read(lockPath)
	if err != nil {
		return nil, true, fmt.Errorf("read live lockfile %s: %w", lockPath, err)
	}
	var info InstanceInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, true, fmt.Errorf("parse live lockfile %s: %w", lockPath, err)
	}
	return &info, true, nil
}

func populateDefaults(info InstanceInfo) (InstanceInfo, error) {
	if info.PID == 0 {
		info.PID = os.Getpid()
	}
	if info.InstanceID == "" {
		id, err := randomHex(16)
		if err != nil {
			return InstanceInfo{}, fmt.Errorf("generate instanceId: %w", err)
		}
		info.InstanceID = id
	}
	if info.IPCToken == "" {
		tok, err := randomHex(32)
		if err != nil {
			return InstanceInfo{}, fmt.Errorf("generate ipcToken: %w", err)
		}
		info.IPCToken = tok
	}
	if info.StartedAt == "" {
		info.StartedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if info.LocalBaseURL == "" && info.Port > 0 {
		info.LocalBaseURL = fmt.Sprintf("http://127.0.0.1:%d", info.Port)
	}
	return info, nil
}

func randomHex(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func writeLockAtomic(configDir, target string, info InstanceInfo) error {
	encoded, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return fmt.Errorf("encode instance.lock: %w", err)
	}
	encoded = append(encoded, '\n')

	tmp, err := os.CreateTemp(configDir, ".instance-lock-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp lockfile: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp lockfile: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp lockfile: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp lockfile: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp lockfile: %w", err)
	}
	if err := sharedfile.Replace(tmpPath, target); err != nil {
		return fmt.Errorf("rename lockfile: %w", err)
	}
	cleanup = false
	return nil
}
