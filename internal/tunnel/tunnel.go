// Package tunnel defines the unified outbound tunnel Provider interface,
// provider registry, and CLI option parsers shared across relay, portal,
// and future tunnel backends (such as Tailscale).
package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"gosuda.org/webjjonku/internal/config"
)

// State represents the lifecycle state of a tunnel provider.
type State string

const (
	StateDownloading     State = "downloading"
	StateConnecting      State = "connecting"
	StatePendingApproval State = "pending_approval"
	StateReady           State = "ready"
	StateWarning         State = "warning"
	StateDisconnected    State = "disconnected"
	StateFailed          State = "failed"
)

// Event is emitted asynchronously by a tunnel Provider to inform the Hub and CLI.
type Event struct {
	Time      time.Time
	State     State
	Provider  string
	PublicURL string
	RelayURL  string
	Summary   string
	Err       error
}

// Options configures a tunnel Provider instance.
type Options struct {
	ConfigDir     string
	Profile       string
	Config        *config.Config
	ServeListener func(net.Listener) error
	Logger        *zerolog.Logger
	OnEvent       func(Event)
}

// Provider is an outbound tunnel backend that feeds incoming connections into
// the Hub's Streamable HTTP transport via Options.ServeListener.
type Provider interface {
	Name() string
	// DedicatedOrigin reports whether this provider gives each profile its own
	// HTTPS origin (e.g. portal, tailscale), so routes mount at root /mcp rather
	// than under a shared /<profile> sub-path.
	DedicatedOrigin() bool
	Run(ctx context.Context) error
}

// Factory constructs a Provider from Options.
type Factory func(opts Options) (Provider, error)

var (
	regMu     sync.RWMutex
	factories = map[string]Factory{}
)

// Register registers a named tunnel provider factory.
func Register(name string, factory Factory) {
	key := strings.ToLower(strings.TrimSpace(name))
	if key == "" || factory == nil {
		return
	}
	regMu.Lock()
	factories[key] = factory
	regMu.Unlock()
}

// New constructs a registered tunnel provider by name.
func New(name string, opts Options) (Provider, error) {
	key := strings.ToLower(strings.TrimSpace(name))
	regMu.RLock()
	factory, ok := factories[key]
	regMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown tunnel provider %q (available: %s)", name, strings.Join(Names(), ", "))
	}
	return factory(opts)
}

// Names returns all registered tunnel provider names sorted alphabetically.
func Names() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]string, 0, len(factories))
	for k := range factories {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ParseSpec parses a --tunnel flag value such as:
//   - "portal"
//   - "portal=https://s-h.day"
//   - "relay=https://relay.example.com/jjonku"
//   - "off" / "none"
func ParseSpec(raw string) (provider, target string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", errors.New("tunnel spec is empty")
	}
	name, rest, hasEq := strings.Cut(s, "=")
	name = strings.ToLower(strings.TrimSpace(name))
	rest = strings.TrimSpace(rest)
	switch name {
	case "off", "none":
		if hasEq && rest != "" {
			return "", "", fmt.Errorf("tunnel %q does not accept a target value", name)
		}
		return "off", "", nil
	case config.TunnelProviderPortal, config.TunnelProviderRelay:
		return name, rest, nil
	default:
		return "", "", fmt.Errorf("unsupported tunnel provider %q (supported: portal, relay, off)", name)
	}
}

// ApplySpec applies a parsed --tunnel spec onto cfg.
func ApplySpec(cfg *config.Config, raw string) error {
	if cfg == nil {
		return errors.New("config is nil")
	}
	provider, target, err := ParseSpec(raw)
	if err != nil {
		return err
	}
	switch provider {
	case "off":
		cfg.Tunnel.Provider = ""
		cfg.Relay.URL = ""
	case config.TunnelProviderPortal:
		cfg.Tunnel.Provider = config.TunnelProviderPortal
		cfg.Relay.URL = ""
		if target != "" {
			cfg.Tunnel.Portal.RelayURL = target
		}
	case config.TunnelProviderRelay:
		cfg.Tunnel.Provider = config.TunnelProviderRelay
		if target != "" {
			cfg.Relay.URL = target
		}
	}
	return nil
}

// ApplyOpt parses one --tunnel-opt key=value pair and applies it to cfg.
// All portal-specific options are prefixed with "portal.".
func ApplyOpt(cfg *config.Config, raw string) error {
	if cfg == nil {
		return errors.New("config is nil")
	}
	k, v, ok := strings.Cut(strings.TrimSpace(raw), "=")
	if !ok {
		return fmt.Errorf("invalid --tunnel-opt %q: expected key=value", raw)
	}
	key := strings.ToLower(strings.TrimSpace(k))
	val := strings.TrimSpace(v)
	switch key {
	case "portal.service":
		cfg.Tunnel.Portal.ServiceName = val
	case "portal.keyless":
		b, err := parseBool(val)
		if err != nil {
			return fmt.Errorf("invalid --tunnel-opt %s=%q: %w", key, val, err)
		}
		cfg.Tunnel.Portal.Keyless = b
	case "portal.tls-cert":
		cfg.Tunnel.Portal.TLSCertFile = val
	case "portal.tls-key":
		cfg.Tunnel.Portal.TLSKeyFile = val
	case "portal.monitor":
		b, err := parseBool(val)
		if err != nil {
			return fmt.Errorf("invalid --tunnel-opt %s=%q: %w", key, val, err)
		}
		cfg.Tunnel.Portal.Monitor.Enabled = &b
	case "portal.monitor-dns":
		cfg.Tunnel.Portal.Monitor.DNSResolver = val
	case "portal.monitor-baseline":
		cfg.Tunnel.Portal.Monitor.BaselineFile = val
	default:
		return fmt.Errorf("unknown --tunnel-opt %q (supported: portal.service, portal.keyless, portal.tls-cert, portal.tls-key, portal.monitor, portal.monitor-dns, portal.monitor-baseline)", key)
	}
	return nil
}

func parseBool(s string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "1", "yes":
		return true, nil
	case "false", "0", "no":
		return false, nil
	default:
		return false, fmt.Errorf("expected true/false, 1/0, or yes/no")
	}
}
