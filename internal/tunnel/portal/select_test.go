package portal

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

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
	chosen, err := selectRelay(t.Context(), relayPick{dir: dir, candidates: []string{
		noLocalTLS.URL,
		manualApproval.URL,
		slowAuto.URL,
		fastAuto.URL,
	}, client: client})
	if err != nil {
		t.Fatalf("selectRelay: %v", err)
	}
	if chosen != fastAuto.URL {
		t.Fatalf("chosen = %q, want fastAuto %q", chosen, fastAuto.URL)
	}

	// Sticky behavior: even if we pass only slowAuto in candidate list next time,
	// sticky fastAuto is probed first and reused.
	chosen2, err := selectRelay(t.Context(), relayPick{dir: dir, candidates: []string{slowAuto.URL}, client: client})
	if err != nil {
		t.Fatalf("selectRelay sticky: %v", err)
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

// The official program can already speak a newer protocol than this package knows.
func TestARelayWithAnUnknownProtocolIsTheLastChoice(t *testing.T) {
	unknown := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"data": map[string]any{
				"protocol_version":            "10",
				"supported_protocol_versions": []string{"11"},
				"approval_mode":               "auto",
				"namespaces":                  []string{"local-tls-v1"},
				"tenant_certificate_issuance": true,
			},
		})
	}))
	defer unknown.Close()

	known := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	defer known.Close()

	client := &http.Client{
		Transport: &multiTrustTransport{
			transports: map[string]http.RoundTripper{
				unknown.URL: unknown.Client().Transport,
				known.URL:   known.Client().Transport,
			},
		},
	}

	for want, candidates := range map[string][]string{unknown.URL: {unknown.URL}, known.URL: {unknown.URL, known.URL}} {
		chosen, err := selectRelay(t.Context(), relayPick{dir: t.TempDir(), candidates: candidates, client: client})
		if err != nil || chosen != want {
			t.Errorf("from %v: %q, %v, want %q", candidates, chosen, err, want)
		}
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
	chosen, err := selectRelay(t.Context(), relayPick{dir: dir, candidates: []string{relayA.URL, relayB.URL}, client: client})
	if err != nil || chosen != relayA.URL {
		t.Fatalf("initial select = (%q, %v), want %q", chosen, err, relayA.URL)
	}

	// Avoiding sticky relayA must fail over to relayB and persist relayB as sticky.
	chosen2, err := selectRelay(t.Context(), relayPick{
		dir:        dir,
		candidates: []string{relayA.URL, relayB.URL},
		avoid:      []string{relayA.URL},
		client:     client,
	})
	if err != nil || chosen2 != relayB.URL {
		t.Fatalf("avoid select = (%q, %v), want %q", chosen2, err, relayB.URL)
	}
	st := loadPortalState(filepath.Join(dir, portalStateFileName))
	if st.SelectedRelay != relayB.URL {
		t.Fatalf("persisted sticky relay = %q, want %q", st.SelectedRelay, relayB.URL)
	}
}

func TestSelectRelayStrictLocalTLSAndSummaryError(t *testing.T) {
	newRelay := func(issuance *bool, namespaces []string) *httptest.Server {
		return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data := map[string]any{
				"protocol_version":            "10",
				"supported_protocol_versions": []string{"10"},
				"approval_mode":               "auto",
			}
			if namespaces != nil {
				data["namespaces"] = namespaces
			}
			if issuance != nil {
				data["tenant_certificate_issuance"] = *issuance
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":   true,
				"data": data,
			})
		}))
	}

	fVal := false
	v28NoIssuanceA := newRelay(&fVal, []string{"local-tls-v1"})
	defer v28NoIssuanceA.Close()
	v28NoIssuanceB := newRelay(&fVal, []string{"local-tls-v1"})
	defer v28NoIssuanceB.Close()
	v27NoLocalTLS := newRelay(nil, nil)
	defer v27NoLocalTLS.Close()

	client := &http.Client{
		Transport: &multiTrustTransport{
			transports: map[string]http.RoundTripper{
				v28NoIssuanceA.URL: v28NoIssuanceA.Client().Transport,
				v28NoIssuanceB.URL: v28NoIssuanceB.Client().Transport,
				v27NoLocalTLS.URL:  v27NoLocalTLS.Client().Transport,
			},
		},
	}

	// 1. Automatic mode rejects relays with tenant_certificate_issuance=false (never falls back to keyless)
	//    and returns an actionable summary counting probed relays and local-tls-v1 support.
	_, err := selectRelay(t.Context(), relayPick{dir: t.TempDir(), candidates: []string{
		v28NoIssuanceA.URL,
		v28NoIssuanceB.URL,
		v27NoLocalTLS.URL,
	}, client: client})
	if err == nil {
		t.Fatal("expected automatic Local TLS selection to reject relays without tenant_certificate_issuance=true")
	}
	msg := err.Error()
	for _, want := range []string{
		"probing 3 relays",
		"2 advertise local-tls-v1",
		"0 enable tenant_certificate_issuance",
		"TENANT_CERTIFICATES=true",
		"portal.tls-cert",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("summary error missing %q: %s", want, msg)
		}
	}

	// 2. Manual Local TLS (--tls-cert/--tls-key) accepts local-tls-v1 relays even when
	//    tenant_certificate_issuance=false, and still rejects v2.7.x relays without local-tls-v1.
	if _, err := selectRelay(t.Context(), relayPick{dir: t.TempDir(), manualTLS: true, candidates: []string{v27NoLocalTLS.URL}, client: client}); err == nil {
		t.Fatal("expected manualTLS=true to reject relay without local-tls-v1 namespace")
	}
	chosen, err := selectRelay(t.Context(), relayPick{dir: t.TempDir(), manualTLS: true, candidates: []string{v27NoLocalTLS.URL, v28NoIssuanceA.URL}, client: client})
	if err != nil || chosen != v28NoIssuanceA.URL {
		t.Fatalf("manualTLS select = (%q, %v), want %q", chosen, err, v28NoIssuanceA.URL)
	}
}

func TestFetchDiscoveryFiltersExpiredAndNonPublic(t *testing.T) {
	now := time.Now().UTC()
	seed := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/discovery" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"ok": true,
			"data": map[string]any{
				"protocol_version": "9",
				"relays": []map[string]any{
					{"api_https_addr": "https://s-h.day", "expires_at": now.Add(5 * time.Minute)},
					{"api_https_addr": "https://gosunuts.xyz/extra", "expires_at": now.Add(5 * time.Minute)},
					{"api_https_addr": "https://expired.example", "expires_at": now.Add(-1 * time.Minute)},
					{"api_https_addr": "https://127.0.0.1:8443", "expires_at": now.Add(5 * time.Minute)},
					{"api_https_addr": "https://192.168.1.10", "expires_at": now.Add(5 * time.Minute)},
					{"api_https_addr": "https://localhost", "expires_at": now.Add(5 * time.Minute)},
					{"api_https_addr": "http://insecure.example", "expires_at": now.Add(5 * time.Minute)},
				},
			},
		})
	}))
	defer seed.Close()

	got := discoverCandidateRelays(t.Context(), seed.Client(), []string{seed.URL})
	want := []string{"https://s-h.day", "https://gosunuts.xyz"}
	if !slices.Equal(got, want) {
		t.Fatalf("discoverCandidateRelays = %v, want %v", got, want)
	}
}
