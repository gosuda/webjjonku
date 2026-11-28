package portal

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gosuda.org/portalite"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/tunnel"
)

func TestGenerateRandomLabel(t *testing.T) {
	re := regexp.MustCompile(`^[a-z]+-[a-z]+$`)
	seen := map[string]bool{}
	for range 32 {
		lbl, err := GenerateRandomLabel(seen)
		if err != nil {
			t.Fatalf("GenerateRandomLabel: %v", err)
		}
		if !re.MatchString(lbl) {
			t.Fatalf("label %q does not match <adj>-<noun>", lbl)
		}
		if seen[lbl] {
			t.Fatalf("duplicate label %q returned despite avoid set", lbl)
		}
		seen[lbl] = true
	}
}

func TestLoadOrCreateIdentityPersistsAndPermissions(t *testing.T) {
	dir := t.TempDir()
	id1, err := loadOrCreateIdentity(dir, "")
	if err != nil {
		t.Fatalf("loadOrCreateIdentity create: %v", err)
	}
	if id1.Name() == "" || id1.Address() == "" {
		t.Fatalf("invalid identity: name=%q addr=%q", id1.Name(), id1.Address())
	}
	fi, err := os.Stat(filepath.Join(dir, "identity.json"))
	if err != nil {
		t.Fatalf("stat identity.json: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("identity.json perm = %04o, want 0600", fi.Mode().Perm())
	}

	// Second load must return exact same name and address.
	id2, err := loadOrCreateIdentity(dir, "")
	if err != nil {
		t.Fatalf("loadOrCreateIdentity reload: %v", err)
	}
	if id2.Name() != id1.Name() || id2.Address() != id1.Address() {
		t.Fatalf("reload mismatch: got (%q,%q), want (%q,%q)", id2.Name(), id2.Address(), id1.Name(), id1.Address())
	}

	// Explicit override changes name while keeping the same secp256k1 address.
	id3, err := loadOrCreateIdentity(dir, "custom-box")
	if err != nil {
		t.Fatalf("loadOrCreateIdentity override: %v", err)
	}
	if id3.Name() != "custom-box" || id3.Address() != id1.Address() {
		t.Fatalf("override mismatch: got (%q,%q), want (custom-box,%q)", id3.Name(), id3.Address(), id1.Address())
	}
}

func TestSelectRelayStickyAndScoring(t *testing.T) {
	newRelayServer := func(approval string, issuance bool, delay time.Duration, namespaces []string) *httptest.Server {
		return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if delay > 0 {
				time.Sleep(delay)
			}
			if r.URL.Path != "/sdk/domain" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"data": map[string]any{
					"protocol_version":            "10",
					"supported_protocol_versions": []string{"10"},
					"approval_mode":               approval,
					"namespaces":                  namespaces,
					"tenant_certificate_issuance": issuance,
				},
			})
		}))
	}

	noLocalTLS := newRelayServer("auto", true, 0, []string{})
	defer noLocalTLS.Close()
	manualApproval := newRelayServer("manual", true, 0, []string{"local-tls-v1"})
	defer manualApproval.Close()
	slowAuto := newRelayServer("auto", true, 80*time.Millisecond, []string{"local-tls-v1"})
	defer slowAuto.Close()
	fastAuto := newRelayServer("auto", true, 0, []string{"local-tls-v1"})
	defer fastAuto.Close()
	// Share a transport that trusts all test TLS servers without mutating fastAuto.Client().
	client := &http.Client{
		Transport: &multiTrustTransport{
			transports: map[string]http.RoundTripper{
				noLocalTLS.URL:     noLocalTLS.Client().Transport,
				manualApproval.URL: manualApproval.Client().Transport,
				slowAuto.URL:       slowAuto.Client().Transport,
				fastAuto.URL:       fastAuto.Client().Transport,
			},
		},
	}

	dir := t.TempDir()
	chosen, err := SelectRelay(context.Background(), dir, "", false, []string{
		noLocalTLS.URL,
		manualApproval.URL,
		slowAuto.URL,
		fastAuto.URL,
	}, client)
	if err != nil {
		t.Fatalf("SelectRelay: %v", err)
	}
	if chosen != fastAuto.URL {
		t.Fatalf("chosen = %q, want fastAuto %q", chosen, fastAuto.URL)
	}

	// Sticky behavior: even if we pass only slowAuto in candidate list next time,
	// sticky fastAuto is probed first and reused.
	chosen2, err := SelectRelay(context.Background(), dir, "", false, []string{slowAuto.URL}, client)
	if err != nil {
		t.Fatalf("SelectRelay sticky: %v", err)
	}
	if chosen2 != fastAuto.URL {
		t.Fatalf("sticky chosen = %q, want %q", chosen2, fastAuto.URL)
	}
}

type multiTrustTransport struct {
	transports map[string]http.RoundTripper
}

func (m *multiTrustTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	origin := req.URL.Scheme + "://" + req.URL.Host
	if rt, ok := m.transports[origin]; ok {
		return rt.RoundTrip(req)
	}
	return http.DefaultTransport.RoundTrip(req)
}

func TestSelectRelayEmptySupportedProtocolsRejected(t *testing.T) {
	emptySupported := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"data": map[string]any{
				"protocol_version":            "10",
				"supported_protocol_versions": []string{},
				"approval_mode":               "auto",
				"namespaces":                  []string{"local-tls-v1"},
				"tenant_certificate_issuance": true,
			},
		})
	}))
	defer emptySupported.Close()

	legacyOmitted := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"data": map[string]any{
				"protocol_version":            "10",
				"approval_mode":               "auto",
				"namespaces":                  []string{"local-tls-v1"},
				"tenant_certificate_issuance": true,
			},
		})
	}))
	defer legacyOmitted.Close()

	client := &http.Client{
		Transport: &multiTrustTransport{
			transports: map[string]http.RoundTripper{
				emptySupported.URL: emptySupported.Client().Transport,
				legacyOmitted.URL:  legacyOmitted.Client().Transport,
			},
		},
	}

	if _, err := SelectRelay(context.Background(), t.TempDir(), "", false, []string{emptySupported.URL}, client); err == nil {
		t.Fatal("expected relay with explicit empty supported_protocol_versions to be rejected")
	}
	chosen, err := SelectRelay(context.Background(), t.TempDir(), "", false, []string{emptySupported.URL, legacyOmitted.URL}, client)
	if err != nil {
		t.Fatalf("SelectRelay with omitted supported_protocol_versions fallback: %v", err)
	}
	if chosen != legacyOmitted.URL {
		t.Fatalf("chosen = %q, want %q", chosen, legacyOmitted.URL)
	}
}

func TestSelectRelayAvoidFailover(t *testing.T) {
	newRelay := func(delay time.Duration) *httptest.Server {
		return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if delay > 0 {
				time.Sleep(delay)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"data": map[string]any{
					"protocol_version":            "10",
					"supported_protocol_versions": []string{"10"},
					"approval_mode":               "auto",
					"namespaces":                  []string{"local-tls-v1"},
					"tenant_certificate_issuance": true,
				},
			})
		}))
	}
	relayA := newRelay(0)
	defer relayA.Close()
	relayB := newRelay(40 * time.Millisecond)
	defer relayB.Close()

	client := &http.Client{
		Transport: &multiTrustTransport{
			transports: map[string]http.RoundTripper{
				relayA.URL: relayA.Client().Transport,
				relayB.URL: relayB.Client().Transport,
			},
		},
	}
	dir := t.TempDir()
	chosen, err := SelectRelay(context.Background(), dir, "", false, []string{relayA.URL, relayB.URL}, client)
	if err != nil || chosen != relayA.URL {
		t.Fatalf("initial select = (%q, %v), want %q", chosen, err, relayA.URL)
	}

	// Avoiding sticky relayA must fail over to relayB and persist relayB as sticky.
	chosen2, err := selectRelayWithAvoid(context.Background(), dir, "", false, []string{relayA.URL, relayB.URL}, []string{relayA.URL}, client)
	if err != nil || chosen2 != relayB.URL {
		t.Fatalf("avoid select = (%q, %v), want %q", chosen2, err, relayB.URL)
	}
	st := loadPortalState(filepath.Join(dir, portalStateFileName))
	if st.SelectedRelay != relayB.URL {
		t.Fatalf("persisted sticky relay = %q, want %q", st.SelectedRelay, relayB.URL)
	}
}

type fakeExposure struct {
	updates chan portalite.RelayStatus
	closed  atomic.Bool
	closeCh chan struct{}
	once    sync.Once
}

func newFakeExposure() *fakeExposure {
	return &fakeExposure{
		updates: make(chan portalite.RelayStatus, 8),
		closeCh: make(chan struct{}),
	}
}

func (f *fakeExposure) Accept() (net.Conn, error) {
	<-f.closeCh
	return nil, portalite.ErrNoRelays
}

func (f *fakeExposure) Close() error {
	f.once.Do(func() {
		f.closed.Store(true)
		close(f.closeCh)
		close(f.updates)
	})
	return nil
}

func (f *fakeExposure) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}
}

func (f *fakeExposure) Updates() <-chan portalite.RelayStatus {
	return f.updates
}

func TestPortalRunReconnectsAndFailsOver(t *testing.T) {
	newRelay := func(delay time.Duration) *httptest.Server {
		return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if delay > 0 {
				time.Sleep(delay)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true,
				"data": map[string]any{
					"protocol_version":            "10",
					"supported_protocol_versions": []string{"10"},
					"approval_mode":               "auto",
					"namespaces":                  []string{"local-tls-v1"},
					"tenant_certificate_issuance": true,
				},
			})
		}))
	}
	relayA := newRelay(0)
	defer relayA.Close()
	relayB := newRelay(40 * time.Millisecond)
	defer relayB.Close()

	client := &http.Client{
		Transport: &multiTrustTransport{
			transports: map[string]http.RoundTripper{
				relayA.URL: relayA.Client().Transport,
				relayB.URL: relayB.Client().Transport,
			},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var triedRelays []string
	var events []tunnel.Event
	readyOnB := make(chan struct{})
	var attempt atomic.Int32

	disabled := false
	cfg := config.Default()
	cfg.Tunnel.Provider = config.TunnelProviderPortal
	cfg.Tunnel.Portal.Monitor.Enabled = &disabled

	rawProvider, err := New(tunnel.Options{
		ConfigDir: t.TempDir(),
		Profile:   "default",
		Config:    cfg,
		ServeListener: func(ln net.Listener) error {
			n := attempt.Load()
			if n == 1 {
				// Simulate relay A dropping after briefly becoming ready and reconnecting.
				time.Sleep(25 * time.Millisecond)
				return portalite.ErrNoRelays
			}
			// Stay alive on relay B until test cancels ctx.
			<-ctx.Done()
			return nil
		},
		OnEvent: func(ev tunnel.Event) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
			if ev.State == tunnel.StateReady && ev.RelayURL == relayB.URL {
				select {
				case <-readyOnB:
				default:
					close(readyOnB)
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p := rawProvider.(*provider)
	p.httpClient = client
	p.candidates = []string{relayA.URL, relayB.URL}
	p.initialBackoff = 15 * time.Millisecond
	p.maxBackoff = 50 * time.Millisecond
	p.healthyReset = 10 * time.Second
	p.exposeFn = func(_ context.Context, exposeCfg portalite.ExposeConfig) (portalExposure, error) {
		n := attempt.Add(1)
		target := exposeCfg.Relays[0]
		mu.Lock()
		triedRelays = append(triedRelays, target)
		mu.Unlock()

		exp := newFakeExposure()
		if n == 1 {
			exp.updates <- portalite.RelayStatus{
				RelayURL:  target,
				State:     portalite.RelayReady,
				PublicURL: "https://svc.a.example",
			}
			exp.updates <- portalite.RelayStatus{
				RelayURL: target,
				State:    portalite.RelayConnecting,
			}
		} else {
			exp.updates <- portalite.RelayStatus{
				RelayURL:  target,
				State:     portalite.RelayReady,
				PublicURL: "https://svc.b.example",
			}
		}
		return exp, nil
	}

	runDone := make(chan error, 1)
	go func() {
		runDone <- p.Run(ctx)
	}()

	select {
	case <-readyOnB:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for failover to relay B; tried=%v", triedRelays)
	}
	cancel()

	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run returned error after cancel: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not exit promptly after context cancel")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(triedRelays) < 2 || triedRelays[0] != relayA.URL || triedRelays[1] != relayB.URL {
		t.Fatalf("triedRelays = %v, want [%s, %s]", triedRelays, relayA.URL, relayB.URL)
	}
	var states []tunnel.State
	for _, ev := range events {
		states = append(states, ev.State)
	}
	if !slices.Contains(states, tunnel.StateConnecting) {
		t.Fatalf("expected StateConnecting in events: %v", states)
	}
	if !slices.Contains(states, tunnel.StateDisconnected) {
		t.Fatalf("expected StateDisconnected in events: %v", states)
	}
	if !slices.Contains(states, tunnel.StateReady) {
		t.Fatalf("expected StateReady in events: %v", states)
	}
}

func TestPortalRunCertmonErrorEmitsFailed(t *testing.T) {
	cfg := config.Default()
	cfg.Tunnel.Provider = config.TunnelProviderPortal
	cfg.Tunnel.Portal.Monitor.DNSResolver = "not-a-valid-ip-port"

	var sawFailed bool
	p, err := New(tunnel.Options{
		ConfigDir:     t.TempDir(),
		Profile:       "default",
		Config:        cfg,
		ServeListener: func(net.Listener) error { return nil },
		OnEvent: func(ev tunnel.Event) {
			if ev.State == tunnel.StateFailed && ev.Err != nil {
				sawFailed = true
			}
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := p.Run(context.Background()); err == nil {
		t.Fatal("expected certmon configuration error")
	}
	if !sawFailed {
		t.Fatal("expected StateFailed event on certmon configuration error")
	}
}

func TestLabelWordsAreClean(t *testing.T) {
	if slices.Contains(labelAdjectives[:], "blisk") {
		t.Fatal("typo adjective 'blisk' should not be present")
	}
	if !slices.Contains(labelAdjectives[:], "blue") {
		t.Fatal("expected replacement adjective 'blue' in labelAdjectives")
	}
}

func TestCertSpotterTokenEnvConstant(t *testing.T) {
	if CertSpotterTokenEnvVar != "WEBJJONKU_PORTAL_CERTSPOTTER_TOKEN" {
		t.Fatalf("unexpected CertSpotterTokenEnvVar = %q", CertSpotterTokenEnvVar)
	}
}
