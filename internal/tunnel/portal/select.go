package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	overallProbeTimeout       = 5 * time.Second
	rttTieWindow              = 30 * time.Millisecond
	maxDomainResponseBytes    = 256 << 10
	requiredPortalProtocol    = "10"
	requiredLocalTLSNamespace = "local-tls-v1"
)

type portalState struct {
	SelectedRelay string    `json:"selectedRelay,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt,omitempty"`
}

type probeResult struct {
	RelayURL    string
	HostLen     int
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

// SelectRelay resolves the Portal relay URL using Sticky + Capability-aware Parallel Probe:
//  1. If explicitRelay is non-empty, return it directly.
//  2. If state.json has a previously selected sticky relay, probe it first and reuse it
//     if healthy & capable (preserving a stable canonical hostname across restarts).
//  3. Otherwise probe all candidates in parallel, filter to Protocol 10 + local-tls-v1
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

	if len(candidates) == 0 {
		candidates = portalite.DefaultRelays()
	}
	normCandidates := make([]string, 0, len(candidates))
	seen := map[string]bool{}
	for _, c := range candidates {
		norm, err := normalizeRelayURL(c)
		if err != nil || seen[norm] {
			continue
		}
		seen[norm] = true
		normCandidates = append(normCandidates, norm)
	}
	if len(normCandidates) == 0 {
		return "", errors.New("portal: no candidate relays available")
	}

	probeTargets := normCandidates
	if len(avoidSet) > 0 {
		filtered := make([]string, 0, len(normCandidates))
		for _, c := range normCandidates {
			if !avoidSet[c] {
				filtered = append(filtered, c)
			}
		}
		if len(filtered) > 0 {
			probeTargets = filtered
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, overallProbeTimeout)
	defer cancel()

	results := make([]probeResult, len(probeTargets))
	var wg sync.WaitGroup
	for i, relayURL := range probeTargets {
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
	if len(eligible) == 0 {
		if lastErr != nil {
			return "", fmt.Errorf("portal: no eligible Local TLS relay found (%w)", lastErr)
		}
		return "", errors.New("portal: no eligible Local TLS relay found (requires protocol 10, local-tls-v1, and tenant certificate issuance)")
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
	if !slices.Contains(d.Namespaces, requiredLocalTLSNamespace) {
		res.Err = fmt.Errorf("relay %s does not advertise %s", relayURL, requiredLocalTLSNamespace)
		return res
	}
	if !manualTLS && (d.TenantCertificateIssuance == nil || !*d.TenantCertificateIssuance) {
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
