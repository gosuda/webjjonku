package control

import (
	"testing"

	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/hub"
)

// A restart starts the program that has the place of this one now.
func TestAnUpdateMakesTheRunningHubOutdated(t *testing.T) {
	for _, c := range []struct {
		hub, program string
		update       api.Update
		want         bool
	}{
		{"0.8.2", "0.8.2", api.Update{}, false},
		{"0.8.2", "0.8.2", api.Update{Step: api.UpdateReady, Version: "v0.9.0"}, false},
		{"0.8.2", "0.8.2", api.Update{Step: api.UpdateInstalled, Version: "v0.9.0"}, true},
		{"0.9.0", "0.8.2", api.Update{Step: api.UpdateInstalled, Version: "v0.9.0"}, false},
		{"0.8.2", "0.9.0", api.Update{}, true},
		{"0.9.0", "0.8.2", api.Update{}, false}, // the CLI can be newer than the panel
		{"dev", "0.9.0", api.Update{}, false},
	} {
		s := New(Options{Version: c.program})
		s.update = c.update
		if got := s.outdated(&hub.Status{Version: c.hub}); got != c.want {
			t.Errorf("Hub %s, program %s, update %+v: %v", c.hub, c.program, c.update, got)
		}
	}
}
