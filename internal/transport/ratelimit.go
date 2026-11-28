package transport

import (
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const (
	// DefaultMaxRateLimitKeys caps distinct keys tracked per endpoint rate limiter.
	DefaultMaxRateLimitKeys = 1024
	staleRateLimitEntryTTL  = 10 * time.Minute
)

// RateLimitRule configures a token-bucket rate and burst for one endpoint class.
type RateLimitRule struct {
	Rate  rate.Limit
	Burst int
}

// RateLimits configures per-endpoint token-bucket rate limiters.
type RateLimits struct {
	Register  RateLimitRule
	Token     RateLimitRule
	Authorize RateLimitRule
	MCP       RateLimitRule
	MaxKeys   int
}

// DefaultRateLimits returns production token-bucket rate limits for Listener 1.
func DefaultRateLimits() RateLimits {
	return RateLimits{
		Register:  RateLimitRule{Rate: rate.Limit(1), Burst: 20},
		Token:     RateLimitRule{Rate: rate.Limit(5), Burst: 30},
		Authorize: RateLimitRule{Rate: rate.Limit(2), Burst: 15},
		MCP:       RateLimitRule{Rate: rate.Limit(30), Burst: 60},
		MaxKeys:   DefaultMaxRateLimitKeys,
	}
}

type limiterEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

type keyedLimiter struct {
	mu      sync.Mutex // guards entries
	rule    RateLimitRule
	maxKeys int
	entries map[string]*limiterEntry
}

func newKeyedLimiter(rule RateLimitRule, maxKeys int) *keyedLimiter {
	if maxKeys <= 0 {
		maxKeys = DefaultMaxRateLimitKeys
	}
	return &keyedLimiter{
		rule:    rule,
		maxKeys: maxKeys,
		entries: make(map[string]*limiterEntry),
	}
}

func (k *keyedLimiter) Allow(key string, now time.Time) (bool, int) {
	if k == nil || k.rule.Rate <= 0 || k.rule.Burst <= 0 {
		return true, 0
	}
	if key == "" {
		key = "global"
	}

	k.mu.Lock()
	defer k.mu.Unlock()

	entry, ok := k.entries[key]
	if !ok {
		if len(k.entries) >= k.maxKeys {
			k.evictLocked(now)
		}
		entry = &limiterEntry{
			limiter:  rate.NewLimiter(k.rule.Rate, k.rule.Burst),
			lastSeen: now,
		}
		k.entries[key] = entry
	} else {
		entry.lastSeen = now
	}

	res := entry.limiter.ReserveN(now, 1)
	if !res.OK() {
		return false, 1
	}
	delay := res.DelayFrom(now)
	if delay > 0 {
		res.CancelAt(now)
		retryAfter := int(math.Ceil(delay.Seconds()))
		if retryAfter < 1 {
			retryAfter = 1
		}
		return false, retryAfter
	}
	return true, 0
}

func (k *keyedLimiter) evictLocked(now time.Time) {
	cutoff := now.Add(-staleRateLimitEntryTTL)
	for key, entry := range k.entries {
		if entry.lastSeen.Before(cutoff) {
			delete(k.entries, key)
		}
	}
	if len(k.entries) < k.maxKeys {
		return
	}
	var oldestKey string
	var oldestTime time.Time
	first := true
	for key, entry := range k.entries {
		if first || entry.lastSeen.Before(oldestTime) {
			oldestKey = key
			oldestTime = entry.lastSeen
			first = false
		}
	}
	if !first {
		delete(k.entries, oldestKey)
	}
}

func rateLimitKey(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if v := strings.TrimSpace(r.Header.Get("Cf-Connecting-Ip")); v != "" {
			return "cf:" + v
		}
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			first, _, _ := strings.Cut(xff, ",")
			if ip := strings.TrimSpace(first); ip != "" {
				return "xff:" + ip
			}
		}
		if v := strings.TrimSpace(r.Header.Get("X-Real-Ip")); v != "" {
			return "xri:" + v
		}
		if v := strings.TrimSpace(r.Header.Get("Tailscale-User-Login")); v != "" {
			return "ts:" + v
		}
	}
	if r.RemoteAddr != "" {
		if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
			return "ip:" + host
		}
		return "ip:" + r.RemoteAddr
	}
	return "global"
}
