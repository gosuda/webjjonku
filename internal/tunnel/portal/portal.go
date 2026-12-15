// Package portal registers the Portal Local TLS-only tunnel provider backed by
// gosuda.org/portalite and gosuda.org/portalite/certmon.
//
// It intentionally does NOT import gosuda.org/portalite/keyless or
// gosuda.org/portalite/udp so keyless_tls and quic-go are excluded from builds.
package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gosuda.org/portalite"
	"gosuda.org/portalite/certmon"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/secretshield"
	"gosuda.org/webjjonku/internal/tunnel"
)

const (
	// CertSpotterTokenEnvVar supplies an optional Bearer token for CertSpotter CT polling.
	// Uses the WEBJJONKU_ prefix so security.ScrubEnv strips it from tool subprocesses.
	CertSpotterTokenEnvVar = "WEBJJONKU_PORTAL_CERTSPOTTER_TOKEN"

	portalInitialBackoff = 2 * time.Second
	portalMaxBackoff     = 30 * time.Second
	portalHealthyReset   = 30 * time.Second
)

func init() {
	tunnel.Register(config.TunnelProviderPortal, New)
}

type portalExposure interface {
	net.Listener
	Updates() <-chan portalite.RelayStatus
	Close() error
}

type provider struct {
	opts           tunnel.Options
	portalDir      string
	portalCfg      config.PortalTunnelConfig
	httpClient     *http.Client
	candidates     []string
	exposeFn       func(context.Context, portalite.ExposeConfig) (portalExposure, error)
	initialBackoff time.Duration
	maxBackoff     time.Duration
	healthyReset   time.Duration
}

// New constructs a Portal Local TLS-only tunnel.Provider.
func New(opts tunnel.Options) (tunnel.Provider, error) {
	if opts.Config == nil {
		return nil, errors.New("portal tunnel: config is nil")
	}
	if strings.TrimSpace(opts.ConfigDir) == "" {
		return nil, errors.New("portal tunnel: configDir is required")
	}
	if opts.ServeListener == nil {
		return nil, errors.New("portal tunnel: ServeListener is required")
	}
	portalDir := filepath.Join(opts.ConfigDir, "tunnels", "portal")
	return &provider{
		opts:      opts,
		portalDir: portalDir,
		portalCfg: opts.Config.Tunnel.Portal,
	}, nil
}

func (p *provider) Name() string          { return config.TunnelProviderPortal }
func (p *provider) DedicatedOrigin() bool { return true }

func (p *provider) emit(ev tunnel.Event) {
	if p.opts.OnEvent == nil {
		return
	}
	if ev.Time.IsZero() {
		ev.Time = time.Now().UTC()
	}
	ev.Provider = config.TunnelProviderPortal
	p.opts.OnEvent(ev)
}

type runState struct {
	identity     portalite.Identity
	observer     portalite.CertObserverFactory
	manualTLS    bool
	initBackoff  time.Duration
	maxBackoff   time.Duration
	healthyReset time.Duration
	backoff      time.Duration
	avoid        []string
	active       atomic.Value
}

func (s *runState) currentRelay() string {
	if v, ok := s.active.Load().(string); ok {
		return v
	}
	return ""
}

func durationOr(d, fallback time.Duration) time.Duration {
	if d <= 0 {
		return fallback
	}
	return d
}

func certWarningText(w certmon.Warning) string {
	summary := fmt.Sprintf("certmon [%s] %s: %s", w.Kind, w.Hostname, w.Message)
	if w.SPKISHA256 != "" {
		summary += " (spki=" + w.SPKISHA256[:min(16, len(w.SPKISHA256))] + "...)"
	}
	return summary
}

func (p *provider) certObserver(token string, relay func() string) (portalite.CertObserverFactory, error) {
	if !p.portalCfg.Monitor.IsEnabled() {
		return nil, nil
	}
	return certmon.NewFactory(certmon.Config{
		StateDir:         filepath.Join(p.portalDir, "monitor"),
		BaselineFile:     strings.TrimSpace(p.portalCfg.Monitor.BaselineFile),
		DNSResolver:      strings.TrimSpace(p.portalCfg.Monitor.DNSResolver),
		CertSpotterToken: token,
		OnWarning: func(w certmon.Warning) {
			p.emit(tunnel.Event{
				Time:     w.ObservedAt,
				State:    tunnel.StateWarning,
				RelayURL: relay(),
				Summary:  certWarningText(w),
				Err:      w.Err,
			})
		},
	})
}

func (p *provider) newRunState(identity portalite.Identity, token string) (*runState, error) {
	st := &runState{
		identity:     identity,
		manualTLS:    strings.TrimSpace(p.portalCfg.TLSCertFile) != "",
		initBackoff:  durationOr(p.initialBackoff, portalInitialBackoff),
		maxBackoff:   durationOr(p.maxBackoff, portalMaxBackoff),
		healthyReset: durationOr(p.healthyReset, portalHealthyReset),
	}
	st.backoff = st.initBackoff
	observer, err := p.certObserver(token, st.currentRelay)
	if err != nil {
		cfgErr := fmt.Errorf("configure portal certmon: %w", err)
		p.emit(tunnel.Event{
			State:   tunnel.StateFailed,
			Summary: "portal certmon configuration failed",
			Err:     cfgErr,
		})
		return nil, cfgErr
	}
	st.observer = observer
	return st, nil
}

func (p *provider) Run(ctx context.Context) error {
	if err := os.MkdirAll(p.portalDir, 0o700); err != nil {
		return fmt.Errorf("create portal state dir: %w", err)
	}
	_ = os.Chmod(p.portalDir, 0o700)
	identity, err := loadOrCreateIdentity(p.portalDir, p.portalCfg.ServiceName)
	if err != nil {
		p.emit(tunnel.Event{
			State:   tunnel.StateFailed,
			Summary: "portal identity load failed",
			Err:     err,
		})
		return err
	}
	certToken := strings.TrimSpace(os.Getenv(CertSpotterTokenEnvVar))
	if certToken != "" {
		secretshield.RegisterDynamicSecret(certToken)
		defer secretshield.UnregisterDynamicSecret(certToken)
	}
	st, err := p.newRunState(identity, certToken)
	if err != nil {
		return err
	}
	return p.runLoop(ctx, st)
}

func (p *provider) runLoop(ctx context.Context, st *runState) error {
	for ctx.Err() == nil {
		startedAt := time.Now()
		relayURL, selErr := selectRelayWithAvoid(ctx, relayPick{
			dir:        p.portalDir,
			explicit:   p.portalCfg.RelayURL,
			manualTLS:  st.manualTLS,
			candidates: p.candidates,
			avoid:      st.avoid,
			client:     p.httpClient,
		})
		if selErr != nil {
			if p.pauseAfterSelectErr(ctx, st, selErr) {
				return nil
			}
			continue
		}
		st.active.Store(relayURL)
		if p.pauseAfterRun(ctx, st, relayURL, startedAt) {
			return nil
		}
	}
	return nil
}

func (p *provider) pauseAfterSelectErr(ctx context.Context, st *runState, selErr error) bool {
	if ctx.Err() != nil {
		return true
	}
	if len(st.avoid) > 0 {
		st.avoid = nil
	}
	p.emit(tunnel.Event{
		State:   tunnel.StateDisconnected,
		Summary: "portal relay selection failed; retrying...",
		Err:     selErr,
	})
	if !sleepWithContext(ctx, st.backoff) {
		return true
	}
	st.backoff = min(st.backoff*2, st.maxBackoff)
	return false
}

func (st *runState) noteAttempt(relayURL string, becameReady bool, startedAt time.Time, auto bool) {
	if becameReady && time.Since(startedAt) >= st.healthyReset {
		st.backoff = st.initBackoff
		st.avoid = nil
		return
	}
	if !auto {
		return
	}
	if slices.Contains(st.avoid, relayURL) {
		st.avoid = []string{relayURL}
		return
	}
	st.avoid = append(st.avoid, relayURL)
}

func (p *provider) pauseAfterRun(ctx context.Context, st *runState, relayURL string, startedAt time.Time) bool {
	runErr, becameReady := p.runOnce(ctx, relayURL, st.identity, st.observer, st.manualTLS)
	if ctx.Err() != nil {
		return true
	}
	auto := strings.TrimSpace(p.portalCfg.RelayURL) == ""
	st.noteAttempt(relayURL, becameReady, startedAt, auto)
	p.emit(tunnel.Event{
		State:    tunnel.StateDisconnected,
		RelayURL: relayURL,
		Summary:  fmt.Sprintf("portal disconnected from %s; reconnecting...", relayURL),
		Err:      runErr,
	})
	if !sleepWithContext(ctx, st.backoff) {
		return true
	}
	st.backoff = min(st.backoff*2, st.maxBackoff)
	return false
}

func (p *provider) exposeConfig(relayURL string, identity portalite.Identity, observer portalite.CertObserverFactory, manualTLS bool) portalite.ExposeConfig {
	cfg := portalite.ExposeConfig{
		Relays:           []string{relayURL},
		Identity:         identity,
		TLSRequireLocal:  true,
		DisableDiscovery: true,
		CertObserver:     observer,
		// Keyless and Datagram intentionally nil: Local TLS only, zero keyless_tls/quic-go.
	}
	if manualTLS {
		cfg.TLSCertFile = strings.TrimSpace(p.portalCfg.TLSCertFile)
		cfg.TLSKeyFile = strings.TrimSpace(p.portalCfg.TLSKeyFile)
	} else {
		cfg.AutomaticTLS = true
		cfg.TLSStateDir = filepath.Join(p.portalDir, "tls")
	}
	return cfg
}

func (p *provider) handleRelayStatus(status portalite.RelayStatus, becameReady *atomic.Bool) {
	switch status.State {
	case portalite.RelayReady:
		becameReady.Store(true)
		if status.PublicURL != "" {
			publicURL := strings.TrimRight(status.PublicURL, "/")
			p.emit(tunnel.Event{
				State:     tunnel.StateReady,
				PublicURL: publicURL,
				RelayURL:  status.RelayURL,
				Summary:   "portal Local TLS ready (" + publicURL + "/mcp)",
			})
		}
	case portalite.RelayConnecting:
		p.connectingStatus(status)
	case portalite.RelayFailed:
		p.emit(tunnel.Event{
			State:    tunnel.StateFailed,
			RelayURL: status.RelayURL,
			Summary:  "portal relay failed (" + status.RelayURL + ")",
			Err:      status.Err,
		})
	}
}

func (p *provider) connectingStatus(status portalite.RelayStatus) {
	if status.Approval == portalite.RelayApprovalPending {
		p.emit(tunnel.Event{
			State:    tunnel.StatePendingApproval,
			RelayURL: status.RelayURL,
			Summary:  "portal waiting for relay approval / Local TLS certificate (" + status.RelayURL + ")",
		})
		return
	}
	if status.CertificateErr != nil {
		p.emit(tunnel.Event{
			State:    tunnel.StateWarning,
			RelayURL: status.RelayURL,
			Summary:  "portal Local TLS certificate pending: " + status.CertificateErr.Error(),
			Err:      status.CertificateErr,
		})
		return
	}
	p.emit(tunnel.Event{
		State:    tunnel.StateConnecting,
		RelayURL: status.RelayURL,
		Summary:  "portal connecting to " + status.RelayURL,
	})
}

func (p *provider) runOnce(ctx context.Context, relayURL string, identity portalite.Identity, observer portalite.CertObserverFactory, manualTLS bool) (error, bool) {
	p.emit(tunnel.Event{
		State:    tunnel.StateConnecting,
		RelayURL: relayURL,
		Summary:  fmt.Sprintf("portal connecting to %s (label=%s, Local TLS)", relayURL, identity.Name()),
	})
	exposeCfg := p.exposeConfig(relayURL, identity, observer, manualTLS)
	expose := p.exposeFn
	if expose == nil {
		expose = func(c context.Context, cfg portalite.ExposeConfig) (portalExposure, error) {
			return portalite.Expose(c, cfg)
		}
	}
	exposure, err := expose(ctx, exposeCfg)
	if err != nil {
		return err, false
	}
	defer func() { _ = exposure.Close() }()
	var becameReady atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() {
		for status := range exposure.Updates() {
			p.handleRelayStatus(status, &becameReady)
		}
	})
	serveErr := p.opts.ServeListener(exposure)
	_ = exposure.Close()
	wg.Wait()
	return serveErr, becameReady.Load()
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// loadOrCreateIdentity persists a profile-isolated secp256k1 identity with 0600
// permissions. If requestedName is empty, generates a privacy-safe random
// <adjective>-<noun> label once and persists it inside identity.json.
// When requestedName differs from an existing identity.json label, the override
// is applied in-memory for the current run without mutating identity.json on disk.
func loadOrCreateIdentity(portalDir, requestedName string) (portalite.Identity, error) {
	idPath := filepath.Join(portalDir, "identity.json")
	if data, err := os.ReadFile(idPath); err == nil {
		id, parseErr := portalite.ParseIdentity(data)
		if parseErr != nil {
			return portalite.Identity{}, fmt.Errorf("parse %s: %w", idPath, parseErr)
		}
		if requestedName != "" && id.Name() != requestedName {
			var raw struct {
				PrivateKey string `json:"private_key"`
			}
			if err := json.Unmarshal(data, &raw); err != nil {
				return portalite.Identity{}, fmt.Errorf("read private key from %s: %w", idPath, err)
			}
			id, parseErr = portalite.IdentityFromPrivateKey(requestedName, raw.PrivateKey)
			if parseErr != nil {
				return portalite.Identity{}, fmt.Errorf("apply portal service name %q: %w", requestedName, parseErr)
			}
		}
		return id, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return portalite.Identity{}, fmt.Errorf("read %s: %w", idPath, err)
	}

	name := strings.TrimSpace(requestedName)
	if name == "" {
		var genErr error
		name, genErr = GenerateRandomLabel(nil)
		if genErr != nil {
			return portalite.Identity{}, genErr
		}
	}
	id, err := portalite.GenerateIdentity(name)
	if err != nil {
		return portalite.Identity{}, fmt.Errorf("generate portal identity: %w", err)
	}
	encoded, err := id.MarshalJSON()
	if err != nil {
		return portalite.Identity{}, fmt.Errorf("marshal portal identity: %w", err)
	}
	if err := writeSecretFileAtomic(idPath, encoded); err != nil {
		return portalite.Identity{}, fmt.Errorf("save portal identity: %w", err)
	}
	return id, nil
}

func writeSecretFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".portal-id-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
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
	return os.Rename(tmpName, path)
}
