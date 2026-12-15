package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"gosuda.org/portalite"
)

const (
	portalStateFileName       = "state.json"
	perRelayProbeTimeout      = 3 * time.Second
	discoveryProbeTimeout     = 2 * time.Second
	overallProbeTimeout       = 5 * time.Second
	rttTieWindow              = 30 * time.Millisecond
	maxDomainResponseBytes    = 256 << 10
	maxDiscoveryResponseBytes = 512 << 10
	maxDiscoveredRelays       = 32
	requiredPortalProtocol    = "10"
	requiredLocalTLSNamespace = "local-tls-v1"
	discoveryProtocolVersion  = "9"
)

type portalState struct {
	SelectedRelay string    `json:"selectedRelay,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

type probeResult struct {
	RelayURL         string
	HostLen          int
	AutoApprove      bool
	RTT              time.Duration
	Eligible         bool
	HasLocalTLS      bool
	IssuanceEnabled  bool
	IssuanceDisabled bool
	Err              error
}

type domainProbePayload struct {
	OK   bool            `json:"ok"`
	Data domainProbeData `json:"data"`
}

type domainProbeData struct {
	ApprovalMode              string   `json:"approval_mode,omitempty"`
	SupportedProtocolVersions []string `json:"supported_protocol_versions,omitempty"`
	Namespaces                []string `json:"namespaces,omitempty"`
	TenantCertificateIssuance *bool    `json:"tenant_certificate_issuance,omitempty"`
	ProtocolVersion           string   `json:"protocol_version"`
}

type discoveryProbePayload struct {
	OK   bool `json:"ok"`
	Data struct {
		ProtocolVersion string `json:"protocol_version"`
		Relays          []struct {
			APIHTTPSAddr string    `json:"api_https_addr"`
			ExpiresAt    time.Time `json:"expires_at"`
		} `json:"relays"`
	} `json:"data"`
}

type relayPick struct {
	dir        string
	explicit   string
	manualTLS  bool
	candidates []string
	avoid      []string
	client     *http.Client
}

// SelectRelay resolves a Local TLS-capable Portal relay URL using Sticky +
// Discovery + Capability-aware Parallel Probe:
//  1. If explicitRelay is non-empty, return it directly.
//  2. If state.json has a previously selected sticky relay, probe it first and reuse it
//     if healthy & capable (preserving a stable 4th-level canonical hostname across restarts).
//  3. Otherwise gather candidates (DefaultRelays + /discovery when candidates is unset),
//     probe all in parallel, filter strictly to Protocol 10 + local-tls-v1
//     (+ tenant_certificate_issuance when automatic TLS is needed), and rank by:
//     Tier 1: approval_mode == "auto" > "manual"
//     Tier 2: lowest RTT (within 30ms tie window, shorter host length wins)
//  4. Persist the chosen relay to state.json atomically with 0600 permissions.
func SelectRelay(ctx context.Context, portalDir, explicitRelay string, manualTLS bool, candidates []string, httpClient *http.Client) (string, error) {
	return selectRelayWithAvoid(ctx, relayPick{
		dir:        portalDir,
		explicit:   explicitRelay,
		manualTLS:  manualTLS,
		candidates: candidates,
		client:     httpClient,
	})
}

func selectRelayWithAvoid(ctx context.Context, q relayPick) (string, error) {
	if raw := strings.TrimSpace(q.explicit); raw != "" {
		return normalizeRelayURL(raw)
	}
	client := q.client
	if client == nil {
		client = &http.Client{Timeout: perRelayProbeTimeout}
	}
	avoidSet := relayAvoidSet(q.avoid)
	statePath := filepath.Join(q.dir, portalStateFileName)
	if chosen, ok := stickyRelay(ctx, client, statePath, avoidSet, q.manualTLS); ok {
		return chosen, nil
	}
	normCandidates := relayCandidateList(ctx, client, q)
	if len(normCandidates) == 0 {
		return "", errors.New("portal: no candidate relays available")
	}
	probeTargets, usedAvoid := withoutAvoided(normCandidates, avoidSet)
	results := probeCandidatesParallel(ctx, client, probeTargets, q.manualTLS)
	eligible := filterEligibleResults(results)
	if len(eligible) == 0 && usedAvoid {
		results = probeCandidatesParallel(ctx, client, normCandidates, q.manualTLS)
		eligible = filterEligibleResults(results)
	}
	if len(eligible) == 0 {
		return "", summarizeSelectionFailure(results, q.manualTLS)
	}
	chosen := bestRelay(eligible)
	_ = savePortalState(statePath, portalState{
		SelectedRelay: chosen,
		UpdatedAt:     time.Now().UTC(),
	})
	return chosen, nil
}

func relayAvoidSet(avoid []string) map[string]bool {
	set := make(map[string]bool, len(avoid))
	for _, a := range avoid {
		if norm, err := normalizeRelayURL(a); err == nil {
			set[norm] = true
		}
	}
	return set
}

func stickyRelay(ctx context.Context, client *http.Client, statePath string, avoidSet map[string]bool, manualTLS bool) (string, bool) {
	st := loadPortalState(statePath)
	if st.SelectedRelay == "" || avoidSet[st.SelectedRelay] {
		return "", false
	}
	res := probeRelay(ctx, client, st.SelectedRelay, manualTLS)
	if res.Eligible {
		return res.RelayURL, true
	}
	return "", false
}

func relayCandidateList(ctx context.Context, client *http.Client, q relayPick) []string {
	useDiscovery := len(q.candidates) == 0
	seeds := q.candidates
	if useDiscovery {
		seeds = portalite.DefaultRelays()
	}
	normCandidates := dedupeNormalizedRelays(seeds)
	if !useDiscovery || len(normCandidates) == 0 {
		return normCandidates
	}
	discovered := discoverCandidateRelays(ctx, client, normCandidates)
	if len(discovered) == 0 {
		return normCandidates
	}
	merged := make([]string, 0, len(normCandidates)+len(discovered))
	merged = append(merged, normCandidates...)
	merged = append(merged, discovered...)
	return dedupeNormalizedRelays(merged)
}

func withoutAvoided(targets []string, avoidSet map[string]bool) ([]string, bool) {
	if len(avoidSet) == 0 {
		return targets, false
	}
	filtered := make([]string, 0, len(targets))
	for _, c := range targets {
		if !avoidSet[c] {
			filtered = append(filtered, c)
		}
	}
	if len(filtered) == 0 {
		return targets, false
	}
	return filtered, true
}

func bestRelay(eligible []probeResult) string {
	slices.SortFunc(eligible, compareRelays)
	return eligible[0].RelayURL
}

func compareRelays(a, b probeResult) int {
	if a.AutoApprove != b.AutoApprove {
		if a.AutoApprove {
			return -1
		}
		return 1
	}
	diff := a.RTT - b.RTT
	if diff < 0 {
		diff = -diff
	}
	if diff <= rttTieWindow && a.HostLen != b.HostLen {
		if a.HostLen < b.HostLen {
			return -1
		}
		return 1
	}
	if a.RTT != b.RTT {
		if a.RTT < b.RTT {
			return -1
		}
		return 1
	}
	switch {
	case a.RelayURL < b.RelayURL:
		return -1
	case a.RelayURL > b.RelayURL:
		return 1
	default:
		return 0
	}
}

func probeCandidatesParallel(ctx context.Context, httpClient *http.Client, targets []string, manualTLS bool) []probeResult {
	probeCtx, cancel := context.WithTimeout(ctx, overallProbeTimeout)
	defer cancel()

	results := make([]probeResult, len(targets))
	var wg sync.WaitGroup
	for i, relayURL := range targets {
		wg.Go(func() {
			results[i] = probeRelay(probeCtx, httpClient, relayURL, manualTLS)
		})
	}
	wg.Wait()
	return results
}

func filterEligibleResults(results []probeResult) []probeResult {
	eligible := make([]probeResult, 0, len(results))
	for _, r := range results {
		if r.Eligible {
			eligible = append(eligible, r)
		}
	}
	return eligible
}

func summarizeSelectionFailure(results []probeResult, manualTLS bool) error {
	probed := len(results)
	localTLSCount := 0
	issuanceCount := 0
	var lastErr error
	for _, r := range results {
		if r.HasLocalTLS {
			localTLSCount++
		}
		if r.IssuanceEnabled {
			issuanceCount++
		}
		if r.Err != nil {
			lastErr = r.Err
		}
	}
	if !manualTLS && localTLSCount > 0 && issuanceCount == 0 {
		return fmt.Errorf(
			"portal: no eligible Local TLS relay found after probing %d relays (%d advertise %s, 0 enable tenant_certificate_issuance); pass --tunnel portal=<url> for a relay with TENANT_CERTIFICATES=true or provide --tunnel-opt portal.tls-cert=... --tunnel-opt portal.tls-key=...",
			probed, localTLSCount, requiredLocalTLSNamespace,
		)
	}
	if lastErr != nil {
		return fmt.Errorf("portal: no eligible Local TLS relay found after probing %d relays (%w)", probed, lastErr)
	}
	if manualTLS {
		return fmt.Errorf("portal: no eligible Local TLS relay found after probing %d relays (requires protocol %s and %s)", probed, requiredPortalProtocol, requiredLocalTLSNamespace)
	}
	return fmt.Errorf("portal: no eligible Local TLS relay found after probing %d relays (requires protocol %s, %s, and tenant_certificate_issuance)", probed, requiredPortalProtocol, requiredLocalTLSNamespace)
}

func dedupeNormalizedRelays(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, c := range raw {
		norm, err := normalizeRelayURL(c)
		if err != nil || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	return out
}

// discoverCandidateRelays queries /discovery on the bootstrap seeds in parallel
// and returns public HTTPS candidate relay URLs whose descriptors are unexpired.
// Every returned URL is independently verified via /sdk/domain before selection.
func discoverCandidateRelays(ctx context.Context, client *http.Client, seeds []string) []string {
	discCtx, cancel := context.WithTimeout(ctx, discoveryProbeTimeout)
	defer cancel()

	now := time.Now().UTC()
	var mu sync.Mutex
	seen := make(map[string]bool)
	discovered := make([]string, 0, maxDiscoveredRelays)

	var wg sync.WaitGroup
	for _, seed := range seeds {
		wg.Go(func() {
			urls := fetchDiscoveryFromSeed(discCtx, client, seed, now)
			if len(urls) == 0 {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			for _, u := range urls {
				if seen[u] || len(discovered) >= maxDiscoveredRelays {
					continue
				}
				seen[u] = true
				discovered = append(discovered, u)
			}
		})
	}
	wg.Wait()
	return discovered
}

func fetchDiscoveryFromSeed(ctx context.Context, client *http.Client, seedURL string, now time.Time) []string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(seedURL, "/")+"/discovery", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryResponseBytes+1))
	if err != nil || len(body) > maxDiscoveryResponseBytes {
		return nil
	}
	var payload discoveryProbePayload
	if err := json.Unmarshal(body, &payload); err != nil || !payload.OK {
		return nil
	}
	if strings.TrimSpace(payload.Data.ProtocolVersion) != discoveryProtocolVersion {
		return nil
	}

	out := make([]string, 0, len(payload.Data.Relays))
	for _, r := range payload.Data.Relays {
		if !r.ExpiresAt.IsZero() && !r.ExpiresAt.After(now) {
			continue
		}
		norm, err := normalizeRelayURL(r.APIHTTPSAddr)
		if err != nil || isNonPublicRelayURL(norm) {
			continue
		}
		out = append(out, norm)
	}
	return out
}

func isNonPublicRelayURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return true
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return isNonPublicIP(addr)
	}
	if ip := net.ParseIP(host); ip != nil {
		if addr, ok := netip.AddrFromSlice(ip); ok {
			return isNonPublicIP(addr.Unmap())
		}
	}
	return false
}

func isNonPublicIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	return !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified()
}

func fetchDomainPayload(ctx context.Context, client *http.Client, relayURL string) (domainProbePayload, time.Duration, error) {
	reqCtx, cancel := context.WithTimeout(ctx, perRelayProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(relayURL, "/")+"/sdk/domain", nil)
	if err != nil {
		return domainProbePayload{}, 0, err
	}
	req.Header.Set("Accept", "application/json")
	start := time.Now()
	resp, err := client.Do(req)
	rtt := time.Since(start)
	if err != nil {
		return domainProbePayload{}, rtt, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return domainProbePayload{}, rtt, fmt.Errorf("relay %s /sdk/domain returned HTTP %d", relayURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDomainResponseBytes+1))
	if err != nil {
		return domainProbePayload{}, rtt, err
	}
	if len(body) > maxDomainResponseBytes {
		return domainProbePayload{}, rtt, fmt.Errorf("relay %s /sdk/domain response too large", relayURL)
	}
	var payload domainProbePayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return domainProbePayload{}, rtt, err
	}
	if !payload.OK {
		return domainProbePayload{}, rtt, fmt.Errorf("relay %s /sdk/domain returned ok=false", relayURL)
	}
	return payload, rtt, nil
}

func supportsProtocol10(d domainProbeData) bool {
	if d.SupportedProtocolVersions != nil {
		return slices.Contains(d.SupportedProtocolVersions, requiredPortalProtocol)
	}
	return strings.TrimSpace(d.ProtocolVersion) == requiredPortalProtocol
}

func applyDomainCaps(res *probeResult, d domainProbeData, manualTLS bool) error {
	if !supportsProtocol10(d) {
		return fmt.Errorf("relay %s does not support protocol %s", res.RelayURL, requiredPortalProtocol)
	}
	res.HasLocalTLS = slices.Contains(d.Namespaces, requiredLocalTLSNamespace)
	if d.TenantCertificateIssuance != nil {
		res.IssuanceEnabled = *d.TenantCertificateIssuance
		res.IssuanceDisabled = !*d.TenantCertificateIssuance
	}
	if !res.HasLocalTLS {
		return fmt.Errorf("relay %s does not advertise %s", res.RelayURL, requiredLocalTLSNamespace)
	}
	if !manualTLS && !res.IssuanceEnabled {
		return fmt.Errorf("relay %s does not enable automatic tenant certificate issuance", res.RelayURL)
	}
	res.AutoApprove = strings.EqualFold(strings.TrimSpace(d.ApprovalMode), "auto") || strings.TrimSpace(d.ApprovalMode) == ""
	res.Eligible = true
	return nil
}

func probeRelay(ctx context.Context, client *http.Client, relayURL string, manualTLS bool) probeResult {
	res := probeResult{RelayURL: relayURL}
	u, err := url.Parse(relayURL)
	if err != nil {
		res.Err = err
		return res
	}
	res.HostLen = len(u.Hostname())
	payload, rtt, err := fetchDomainPayload(ctx, client, relayURL)
	res.RTT = rtt
	if err != nil {
		res.Err = err
		return res
	}
	if err := applyDomainCaps(&res, payload.Data, manualTLS); err != nil {
		res.Err = err
	}
	return res
}

func normalizeRelayURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("invalid portal relay URL %q: %w", raw, err)
	}
	if u.Scheme != "https" || u.Host == "" {
		return "", fmt.Errorf("portal relay URL %q must use https scheme with host", raw)
	}
	u.Path = ""
	u.RawQuery = ""
	u.Fragment = ""
	return strings.TrimRight(u.String(), "/"), nil
}

func loadPortalState(path string) portalState {
	data, err := os.ReadFile(path)
	if err != nil {
		return portalState{}
	}
	var st portalState
	if err := json.Unmarshal(data, &st); err != nil {
		return portalState{}
	}
	return st
}

func savePortalState(path string, st portalState) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".portal-state-*.tmp")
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
