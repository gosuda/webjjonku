package control_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/control"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
	"gosuda.org/webjjonku/internal/tunnel"
)

const (
	portalServer  = "https://portal.example.com"
	portalRefusal = "this name belongs to someone else"
	portalWarning = "the certificate log does not answer"

	// The test creates these files to let the server go on.
	portalAgain   = "portal-again"
	portalAllowed = "portal-allowed"
)

// portalHere stands in for Portal in every Hub of these tests, so that none connects to a
// real server. The server first refuses. At the second attempt it waits for its owner, and
// then gives the Hub an address on this computer. The certificate monitor warns twice.
type portalHere struct{ tunnel.Options }

func newPortalHere(o tunnel.Options) (tunnel.Provider, error) { return portalHere{o}, nil }

func (portalHere) Name() string          { return config.TunnelProviderPortal }
func (portalHere) DedicatedOrigin() bool { return true }

func (p portalHere) Run(ctx context.Context) error {
	tell := func(ev tunnel.Event) {
		ev.Time, ev.Provider, ev.RelayURL = time.Now(), p.Name(), portalServer
		p.OnEvent(ev)
	}
	wait := func(file string) bool {
		for ctx.Err() == nil {
			if _, err := os.Stat(filepath.Join(p.ConfigDir, file)); err == nil {
				return true
			}
			time.Sleep(20 * time.Millisecond)
		}
		return false
	}
	tell(tunnel.Event{State: tunnel.StateConnecting})
	tell(tunnel.Event{State: tunnel.StateDisconnected, Err: errors.New(portalRefusal)})
	if !wait(portalAgain) {
		return nil
	}
	tell(tunnel.Event{State: tunnel.StateConnecting})
	tell(tunnel.Event{State: tunnel.StatePendingApproval})
	tell(tunnel.Event{State: tunnel.StateWarning, Summary: portalWarning})
	if !wait(portalAllowed) {
		return nil
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { _ = ln.Close() })
	tell(tunnel.Event{State: tunnel.StateReady, PublicURL: "http://" + ln.Addr().String()})
	tell(tunnel.Event{State: tunnel.StateWarning, Summary: portalWarning})
	return p.ServeListener(ln)
}

type withKey string

func (k withKey) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(k))
	return http.DefaultTransport.RoundTrip(r)
}

// The whole way of the button "Turn on Portal", from the question to an app that writes a
// file through the outside address, and back.
func TestPortalFromTheQuestionToAnApp(t *testing.T) {
	t.Parallel()
	// The only test that may start Portal: its Hub is this test program, which ends in
	// TestMain unless Portal is the stand-in.
	s, dir := guardedService(t, func(*config.Config) error { return nil }, func(o *control.Options) {
		if o.BinaryPath != "" {
			t.Fatal("another program would connect to a real server")
		}
	})
	folder := realDir(t)
	save(t, s, map[string]any{"roots": []string{folder}})
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	local := state(t, s).MCPURL

	on := map[string]any{settings.TunnelProvider: "portal"}
	_, err := s.Save(t.Context(), profile, vals(t, on), nil)
	if e := wantCode(t, err, api.CodeConfirmationRequired); !slices.Equal(e.Risks, []settings.Risk{settings.RiskPortal}) {
		t.Fatalf("risks = %v", e.Risks)
	}
	if got := onDisk(t, dir).Tunnel.Provider; got != "" {
		t.Fatalf("saved without an answer: %q", got)
	}
	save(t, s, on, settings.RiskPortal)
	if err := s.RestartHub(t.Context(), profile, nil); err != nil {
		t.Fatal(err)
	}

	// The Hub writes the reason down just after it changes the state.
	refused := waitForState(t, s, func(st api.State) bool { return st.Tunnel.State == "disconnected" && st.Tunnel.Problem != "" })
	if refused.Tunnel.Connected || refused.Tunnel.Problem != portalRefusal || refused.MCPURL != local {
		t.Fatalf("after the server refused: %+v, address %s", refused.Tunnel, refused.MCPURL)
	}
	letGoOn := func(file string) {
		if err := os.WriteFile(filepath.Join(dir, file), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	letGoOn(portalAgain)
	waitForState(t, s, func(api.State) bool {
		list, err := s.Failures(t.Context(), profile, "relay")
		return err == nil && slices.ContainsFunc(list, func(f api.Failure) bool { return f.Message == portalWarning })
	})
	if st := state(t, s); st.Tunnel.State != "pending_approval" || st.Tunnel.Connected || st.Tunnel.Problem != "" || st.MCPURL != local {
		t.Fatalf("before the server lets this computer in: %+v, address %s", st.Tunnel, st.MCPURL)
	}
	letGoOn(portalAllowed)
	st := waitForState(t, s, func(st api.State) bool { return st.Tunnel.State == "warning" })
	if !st.Tunnel.Connected || st.Tunnel.Problem != portalWarning || st.Tunnel.Relay != portalServer || st.MCPURL == local || st.MCPURL != st.PublicURL+"/mcp" || st.SignIn.MagicLink {
		t.Fatalf("connected: %+v, address %s, sign-in %+v", st.Tunnel, st.MCPURL, st.SignIn)
	}

	// Nobody gets in without a key, and an app with the key works in the saved folder.
	res, err := http.Post(st.MCPURL, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without a key: %s", res.Status)
	}
	secrets, err := s.Secrets(t.Context(), profile)
	if err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: st.MCPURL, HTTPClient: &http.Client{Transport: withKey(secrets.BearerKey)},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if res, err := session.CallTool(t.Context(), &mcp.CallToolParams{
		Name: "write_file", Arguments: map[string]any{"path": "made.txt", "content": "x"},
	}); err != nil || res.IsError {
		t.Fatalf("%v %+v", err, res)
	}
	if _, err := os.Stat(filepath.Join(folder, "made.txt")); err != nil {
		t.Fatal(err)
	}

	save(t, s, map[string]any{settings.TunnelProvider: "off"})
	if err := s.RestartHub(t.Context(), profile, nil); err != nil {
		t.Fatal(err)
	}
	if off := state(t, s); off.Tunnel.Provider != "" || off.MCPURL != local || !off.SignIn.MagicLink {
		t.Fatalf("off: %+v, address %s", off.Tunnel, off.MCPURL)
	}
	if res, err := http.Get(st.MCPURL); err == nil {
		_ = res.Body.Close()
		t.Fatalf("the outside address still answers: %s", res.Status)
	}
}

func waitForState(t *testing.T, s *control.Service, ok func(api.State) bool) api.State {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if st := state(t, s); ok(st) {
			return st
		} else if time.Now().After(deadline) {
			t.Fatalf("it did not happen in time: %+v", st.Tunnel)
		}
	}
}
