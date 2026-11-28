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

// RelayTLSMode indicates which tenant TLS termination mode matches the selected relay.
type RelayTLSMode string

const (
	// TLSModeAutomaticLocal uses local-tls-v1 automatic CSR issuance via POST /v1/tenant-certificate.
	TLSModeAutomaticLocal RelayTLSMode = "local-tls"
	// TLSModeManualLocal uses operator-supplied --tls-cert / --tls-key files over local-tls-v1.
	TLSModeManualLocal RelayTLSMode = "manual-local-tls"
	// TLSModeKeyless terminates TLS 1.3 locally via portalite/keyless (transcript-bound /v1/sign).
	TLSModeKeyless RelayTLSMode = "keyless-tls"
)

// SelectedRelay holds the resolved Portal relay URL and the compatible TLS mode.
type SelectedRelay struct {
	URL     string
	TLSMode RelayTLSMode
}

type portalState struct {
	SelectedRelay string    `json:"selectedRelay,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt,omitempty"`
}

type probeResult struct {
	RelayURL    string
	HostLen     int
	TLSMode     RelayTLSMode
	AutoApprove bool
	RTT         time.Duration
	Eligible    bool
	Err         error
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

// SelectRelay resolves the Portal relay URL using Sticky + Discovery + Capability-aware Parallel Probe:
//  1. If explicitRelay is non-empty, return it (probing /sdk/domain to select automatic Local TLS vs keyless).
//  2. If state.json has a previously selected sticky relay, probe it first and reuse it
//     if healthy & capable (preserving a stable hostname across restarts).
//  3. Otherwise gather candidates (DefaultRelays + /discovery when candidates is unset),
//     probe all in parallel, filter to Protocol 10 (+ local-tls-v1 when manualTLS is set),
//     and rank by:
//     Tier 1: automatic Local TLS (local-tls-v1 + tenant_certificate_issuance) > keyless TLS 1.3
//     Tier 2: approval_mode == "auto" > "manual"
//     Tier 3: lowest RTT (within 30ms tie window, shorter host length wins)
//  4. Persist the chosen relay to state.json atomically with 0600 permissions.
func SelectRelay(ctx context.Context, portalDir, explicitRelay string, manualTLS bool, candidates []string, httpClient *http.Client) (string, error) {
	sel, err := selectRelayWithAvoid(ctx, portalDir, explicitRelay, manualTLS, candidates, nil, httpClient)
	if err != nil {
		return "", err
	}
	return sel.URL, nil
}

func selectRelayWithAvoid(ctx context.Context, portalDir, explicitRelay string, manualTLS bool, candidates, avoid []string, httpClient *http.Client) (SelectedRelay, error) {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: perRelayProbeTimeout}
	}

	if raw := strings.TrimSpace(explicitRelay); raw != "" {
		norm, err := normalizeRelayURL(raw)
		if err != nil {
			return SelectedRelay{}, err
		}
		if manualTLS {
			return SelectedRelay{URL: norm, TLSMode: TLSModeManualLocal}, nil
		}
		res := probeRelay(ctx, httpClient, norm, false)
		if res.Eligible {
			return SelectedRelay{URL: norm, TLSMode: res.TLSMode}, nil
		}
		// If the explicit relay cannot be probed right now, default to keyless TLS
		// (supported by all Protocol 10 relays) and let portalite surface exact connect errors.
		return SelectedRelay{URL: norm, TLSMode: TLSModeKeyless}, nil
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
			return SelectedRelay{URL: res.RelayURL, TLSMode: res.TLSMode}, nil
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
		return SelectedRelay{}, errors.New("portal: no candidate relays available")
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

	eligible, lastErr := probeCandidatesParallel(ctx, httpClient, probeTargets, manualTLS)
	if len(eligible) == 0 && usedAvoidFilter {
		// Fall back to full candidate list if every non-avoided relay was ineligible.
		eligible, lastErr = probeCandidatesParallel(ctx, httpClient, normCandidates, manualTLS)
	}
	if len(eligible) == 0 {
		if lastErr != nil {
			return SelectedRelay{}, fmt.Errorf("portal: no eligible relay found (%w)", lastErr)
		}
		if manualTLS {
			return SelectedRelay{}, errors.New("portal: no eligible Local TLS relay found (requires protocol 10 and local-tls-v1)")
		}
		return SelectedRelay{}, errors.New("portal: no eligible Protocol 10 relay found")
	}

	sort.Slice(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		aLocal := a.TLSMode == TLSModeAutomaticLocal || a.TLSMode == TLSModeManualLocal
		bLocal := b.TLSMode == TLSModeAutomaticLocal || b.TLSMode == TLSModeManualLocal
		if aLocal != bLocal {
			return aLocal
		}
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

	chosen := SelectedRelay{
		URL:     eligible[0].RelayURL,
		TLSMode: eligible[0].TLSMode,
	}
	_ = savePortalState(statePath, portalState{
		SelectedRelay: chosen.URL,
		UpdatedAt:     time.Now().UTC(),
	})
	return chosen, nil
}

func probeCandidatesParallel(ctx context.Context, httpClient *http.Client, targets []string, manualTLS bool) ([]probeResult, error) {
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

	eligible := make([]probeResult, 0, len(results))
	var lastErr error
	for _, r := range results {
		if r.Eligible {
			eligible = append(eligible, r)
		} else if r.Err != nil {
			lastErr = r.Err
		}
	}
	return eligible, lastErr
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

	hasLocalTLS := slices.Contains(d.Namespaces, requiredLocalTLSNamespace)
	if manualTLS {
		if !hasLocalTLS {
			res.Err = fmt.Errorf("relay %s does not advertise %s", relayURL, requiredLocalTLSNamespace)
			return res
		}
		res.TLSMode = TLSModeManualLocal
	} else if hasLocalTLS && d.TenantCertificateIssuance != nil && *d.TenantCertificateIssuance {
		res.TLSMode = TLSModeAutomaticLocal
	} else {
		res.TLSMode = TLSModeKeyless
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
