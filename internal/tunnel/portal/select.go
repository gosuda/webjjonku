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
	"sort"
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
	UpdatedAt     time.Time `json:"updatedAt,omitempty"`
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
	OK   bool `json:"ok"`
	Data struct {
		ApprovalMode              string   `json:"approval_mode,omitempty"`
		SupportedProtocolVersions []string `json:"supported_protocol_versions,omitempty"`
		Namespaces                []string `json:"namespaces,omitempty"`
		TenantCertificateIssuance *bool    `json:"tenant_certificate_issuance,omitempty"`
		ProtocolVersion           string   `json:"protocol_version"`
	} `json:"data"`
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
	return selectRelayWithAvoid(ctx, portalDir, explicitRelay, manualTLS, candidates, nil, httpClient)
}

func selectRelayWithAvoid(ctx context.Context, portalDir, explicitRelay string, manualTLS bool, candidates, avoid []string, httpClient *http.Client) (string, error) {
	if raw := strings.TrimSpace(explicitRelay); raw != "" {
		norm, err := normalizeRelayURL(raw)
		if err != nil {
			return "", err
		}
		return norm, nil
	}

	if httpClient == nil {
		httpClient = &http.Client{Timeout: perRelayProbeTimeout}
	}

	avoidSet := make(map[string]bool, len(avoid))
	for _, a := range avoid {
		if norm, err := normalizeRelayURL(a); err == nil {
			avoidSet[norm] = true
		}
	}

	statePath := filepath.Join(portalDir, portalStateFileName)
	st := loadPortalState(statePath)
	if st.SelectedRelay != "" && !avoidSet[st.SelectedRelay] {
		res := probeRelay(ctx, httpClient, st.SelectedRelay, manualTLS)
		if res.Eligible {
			return res.RelayURL, nil
		}
	}

	useDiscovery := len(candidates) == 0
	seeds := candidates
	if useDiscovery {
		seeds = portalite.DefaultRelays()
	}

	normCandidates := dedupeNormalizedRelays(seeds)
	if useDiscovery && len(normCandidates) > 0 {
		discovered := discoverCandidateRelays(ctx, httpClient, normCandidates)
		if len(discovered) > 0 {
			merged := make([]string, 0, len(normCandidates)+len(discovered))
			merged = append(merged, normCandidates...)
			merged = append(merged, discovered...)
			normCandidates = dedupeNormalizedRelays(merged)
		}
	}
	if len(normCandidates) == 0 {
		return "", errors.New("portal: no candidate relays available")
	}

	probeTargets := normCandidates
	usedAvoidFilter := false
	if len(avoidSet) > 0 {
		filtered := make([]string, 0, len(normCandidates))
		for _, c := range normCandidates {
			if !avoidSet[c] {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) > 0 {
			probeTargets = filtered
			usedAvoidFilter = true
		}
	}

	results := probeCandidatesParallel(ctx, httpClient, probeTargets, manualTLS)
	eligible := filterEligibleResults(results)
	if len(eligible) == 0 && usedAvoidFilter {
		results = probeCandidatesParallel(ctx, httpClient, normCandidates, manualTLS)
		eligible = filterEligibleResults(results)
	}
	if len(eligible) == 0 {
		return "", summarizeSelectionFailure(results, manualTLS)
	}

	sort.Slice(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if a.AutoApprove != b.AutoApprove {
			return a.AutoApprove
		}
		diff := a.RTT - b.RTT
		if diff < 0 {
			diff = -diff
		}
		if diff <= rttTieWindow && a.HostLen != b.HostLen {
			return a.HostLen < b.HostLen
		}
		if a.RTT != b.RTT {
			return a.RTT < b.RTT
		}
		return a.RelayURL < b.RelayURL
	})

	chosen := eligible[0].RelayURL
	_ = savePortalState(statePath, portalState{
		SelectedRelay: chosen,
		UpdatedAt:     time.Now().UTC(),
	})
	return chosen, nil
}

func probeCandidatesParallel(ctx context.Context, httpClient *http.Client, targets []string, manualTLS bool) []probeResult {
	probeCtx, cancel := context.WithTimeout(ctx, overallProbeTimeout)
	defer cancel()

	results := make([]probeResult, len(targets))
	var wg sync.WaitGroup
	for i, relayURL := range targets {
		wg.Add(1)
		go func(idx int, target string) {
			defer wg.Done()
			results[idx] = probeRelay(probeCtx, httpClient, target, manualTLS)
		}(i, relayURL)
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
		wg.Add(1)
		go func(seedURL string) {
			defer wg.Done()
			urls := fetchDiscoveryFromSeed(discCtx, client, seedURL, now)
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
		}(seed)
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

func probeRelay(ctx context.Context, client *http.Client, relayURL string, manualTLS bool) probeResult {
	res := probeResult{RelayURL: relayURL}
	u, err := url.Parse(relayURL)
	if err != nil {
		res.Err = err
		return res
	}
	res.HostLen = len(u.Hostname())

	reqCtx, cancel := context.WithTimeout(ctx, perRelayProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(relayURL, "/")+"/sdk/domain", nil)
	if err != nil {
		res.Err = err
		return res
	}
	req.Header.Set("Accept", "application/json")

	start := time.Now()
	resp, err := client.Do(req)
	res.RTT = time.Since(start)
	if err != nil {
		res.Err = err
		return res
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		res.Err = fmt.Errorf("relay %s /sdk/domain returned HTTP %d", relayURL, resp.StatusCode)
		return res
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDomainResponseBytes+1))
	if err != nil {
		res.Err = err
		return res
	}
	if len(body) > maxDomainResponseBytes {
		res.Err = fmt.Errorf("relay %s /sdk/domain response too large", relayURL)
		return res
	}
	var payload domainProbePayload
	if err := json.Unmarshal(body, &payload); err != nil {
		res.Err = err
		return res
	}
	if !payload.OK {
		res.Err = fmt.Errorf("relay %s /sdk/domain returned ok=false", relayURL)
		return res
	}

	d := payload.Data
	supportsProto10 := false
	if d.SupportedProtocolVersions != nil {
		supportsProto10 = slices.Contains(d.SupportedProtocolVersions, requiredPortalProtocol)
	} else {
		supportsProto10 = strings.TrimSpace(d.ProtocolVersion) == requiredPortalProtocol
	}
	if !supportsProto10 {
		res.Err = fmt.Errorf("relay %s does not support protocol %s", relayURL, requiredPortalProtocol)
		return res
	}

	res.HasLocalTLS = slices.Contains(d.Namespaces, requiredLocalTLSNamespace)
	if d.TenantCertificateIssuance != nil {
		res.IssuanceEnabled = *d.TenantCertificateIssuance
		res.IssuanceDisabled = !*d.TenantCertificateIssuance
	}

	if !res.HasLocalTLS {
		res.Err = fmt.Errorf("relay %s does not advertise %s", relayURL, requiredLocalTLSNamespace)
		return res
	}
	if !manualTLS && !res.IssuanceEnabled {
		res.Err = fmt.Errorf("relay %s does not enable automatic tenant certificate issuance", relayURL)
		return res
	}

	res.AutoApprove = strings.EqualFold(strings.TrimSpace(d.ApprovalMode), "auto") || strings.TrimSpace(d.ApprovalMode) == ""
	res.Eligible = true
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
