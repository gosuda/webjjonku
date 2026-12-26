package hub_test

import (
	"context"
	"runtime"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/tunnel"
	"gosuda.org/webjjonku/internal/tunnel/portal"
)

// unsteady is the profile whose connection comes and goes all the time.
const unsteady = "unsteady"

func init() {
	tunnel.Register(config.TunnelProviderPortal, func(o tunnel.Options) (tunnel.Provider, error) {
		if o.Profile == unsteady {
			return unsteadyTunnel{o}, nil
		}
		return portal.New(o)
	})
}

type unsteadyTunnel struct{ tunnel.Options }

func (unsteadyTunnel) Name() string          { return config.TunnelProviderPortal }
func (unsteadyTunnel) DedicatedOrigin() bool { return true }

func (p unsteadyTunnel) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		for _, state := range []tunnel.State{
			tunnel.StateDownloading, tunnel.StateConnecting, tunnel.StatePendingApproval, tunnel.StateWarning, tunnel.StateReady, tunnel.StateWarning,
		} {
			p.OnEvent(tunnel.Event{Time: time.Now(), Provider: p.Name(), State: state})
			runtime.Gosched() // with one processor, no request would see most of the states
		}
	}
	return nil
}

// No status may say that the connection works and also that it does not exist yet. A
// warning changes nothing about whether it works.
func TestStatusNeverMixesTwoStatesOfTheConnection(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Port, cfg.KeepAwake, cfg.Tunnel.Provider = 0, false, config.TunnelProviderPortal
	h, err := hub.Start(t.Context(), hub.Options{ConfigDir: t.TempDir(), Profile: unsteady, Config: cfg, KeepHub: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	missing := map[string]bool{"downloading": true, "connecting": true, "pending_approval": true, "ready": true, "warning": true}
	// On a slow computer, one state can stay for many requests, so their number is not enough.
	for i, end := 0, time.Now().Add(20*time.Second); i < 5000 || len(missing) > 0; i++ {
		if i >= 5000 && time.Now().After(end) {
			t.Fatalf("%d requests did not see %v", i, missing)
		}
		st := h.Status()
		delete(missing, st.TunnelState)
		works := st.TunnelState == string(tunnel.StateReady) || st.TunnelState == string(tunnel.StateWarning)
		if st.RelayConnected != works {
			t.Fatalf("connected = %v in the state %q", st.RelayConnected, st.TunnelState)
		}
	}
}
