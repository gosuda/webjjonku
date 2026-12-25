package chatctx

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	// DefaultID is the fallback bucket used when no explicit chat_id is supplied.
	DefaultID = "default"
	// ParamName is the JSON argument key injected into MCP tool schemas.
	ParamName = "chat_id"
	// MaxIDBytes bounds client-supplied chat_id strings.
	MaxIDBytes = 128
	// SandboxIDFile is the recommended filename inside a host's per-chat isolated sandbox CWD.
	SandboxIDFile = "./.webjjonku_chat_id"
)

// ErrInvalidID indicates a client-supplied chat_id failed validation.
var ErrInvalidID = errors.New("invalid chat_id")

type (
	ctxKey    struct{}
	mintedKey struct{}
	goneKey   struct{}
)

// Normalize trims and validates raw chat_id. An empty input resolves to DefaultID.
func Normalize(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultID, nil
	}
	if len(trimmed) > MaxIDBytes {
		return "", fmt.Errorf("%w: exceeds %d bytes", ErrInvalidID, MaxIDBytes)
	}
	if trimmed == "." || trimmed == ".." || strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("%w: %q must not contain '..'", ErrInvalidID, trimmed)
	}
	if bad, found := badIDChar(trimmed); found {
		return "", fmt.Errorf("%w: %q contains unsupported character %q", ErrInvalidID, trimmed, bad)
	}
	return trimmed, nil
}

func badIDChar(s string) (byte, bool) {
	for i := range len(s) {
		if !isIDChar(s[i]) {
			return s[i], true
		}
	}
	return 0, false
}

func isIDChar(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == '_' || c == '-' || c == '.' || c == ':'
}

// NewID generates a short, URL-safe, cryptographically random chat ID (c_<12hex>, 48-bit entropy).
func NewID() string {
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		// crypto/rand failure is practically unreachable on supported OSes; fail deterministically.
		sum := sha256.Sum256([]byte("webjjonku-chat-fallback"))
		return "c_" + hex.EncodeToString(sum[:6])
	}
	return "c_" + hex.EncodeToString(buf[:])
}

// WithID returns a derived context carrying a normalized chat ID.
func WithID(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	norm, err := Normalize(id)
	if err != nil || norm == "" {
		norm = DefaultID
	}
	return context.WithValue(ctx, ctxKey{}, norm)
}

// FromContext returns the chat ID stored in ctx, or DefaultID if unset.
func FromContext(ctx context.Context) string {
	if ctx == nil {
		return DefaultID
	}
	if v, ok := ctx.Value(ctxKey{}).(string); ok && v != "" {
		return v
	}
	return DefaultID
}

// IsExplicit reports whether ctx carries a non-default chat ID.
func IsExplicit(ctx context.Context) bool {
	return IsExplicitID(FromContext(ctx))
}

// IsExplicitID reports whether id is a non-empty, non-default chat ID.
func IsExplicitID(id string) bool {
	trimmed := strings.TrimSpace(id)
	return trimmed != "" && trimmed != DefaultID
}

// WithMinted marks whether the current request minted a brand-new server-issued chat ID.
func WithMinted(ctx context.Context, minted bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, mintedKey{}, minted)
}

// IsMinted reports whether the current request freshly minted its chat ID.
func IsMinted(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(mintedKey{}).(bool)
	return v
}

// WithClientGone adds a channel that closes when the client no longer waits for the answer.
func WithClientGone(ctx context.Context, gone <-chan struct{}) context.Context {
	return context.WithValue(ctx, goneKey{}, gone)
}

// ClientGone returns the channel of WithClientGone, or nil, which never closes.
func ClientGone(ctx context.Context) <-chan struct{} {
	gone, _ := ctx.Value(goneKey{}).(<-chan struct{})
	return gone
}

// StorageKey returns a filesystem-safe, collision-resistant filename stem (<slug>-<sha256_12>)
// for persisting per-chat state on disk across all OS filesystems.
func StorageKey(id string) string {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		trimmed = DefaultID
	}
	sum := sha256.Sum256([]byte(trimmed))
	hash12 := hex.EncodeToString(sum[:])[:12]

	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(trimmed) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 24 {
			break
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		slug = "chat"
	}
	return slug + "-" + hash12
}
