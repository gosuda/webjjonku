package app

import (
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
)

// ownPortal is what a person has who filled in the options for Portal and did not turn it
// on. The address is the one that this server gives.
func ownPortal(c *config.Config) {
	c.Tunnel.Portal.RelayURL, c.Tunnel.Portal.Keyless = "https://portal.example.com", true
	c.Tunnel.Portal.ServiceName, c.PublicURL = "shop", "https://shop.portal.example.com"
}

func TestSavedPortalOptionsSayThatPortalIsOff(t *testing.T) {
	s := newService(func(c *config.Config, st *api.State) { ownPortal(c); st.Phase = api.PhaseRunning })
	w := openWindow(t, s, Options{})
	if _, button := w.FindSemantics(ggui.RoleButton, "Turn on Portal"); !button || !w.shows(portalOptionsWait) {
		t.Errorf("Home: button %v, text %v", button, w.shows(portalOptionsWait))
	}
	w.Tap("Remote access")
	w.wait("Outside connection")
	if _, button := w.FindSemantics(ggui.RoleButton, "Turn on Portal"); !button || !w.shows(portalOptionsWait) {
		t.Fatalf("Remote access: button %v, text %v", button, w.shows(portalOptionsWait))
	}
	w.press("Turn on Portal")
	w.wait("Turn on Portal?")
	w.press("Turn on Portal")
	w.want(s, `save default {"tunnel.provider":"portal"} [portal]`, "restart default [portal]")
	w.wait("Portal is on")
	if w.shows(portalOptionsWait) {
		t.Error("the page still says that Portal is off")
	}
}

func TestOnlyWaitingPortalOptionsAreNamed(t *testing.T) {
	for name, change := range map[string]func(*config.Config, *api.State){
		"no options": func(*config.Config, *api.State) {},
		"Portal":     func(c *config.Config, _ *api.State) { ownPortal(c); c.Tunnel.Provider = "portal" },
		"a relay":    func(c *config.Config, _ *api.State) { ownPortal(c); c.Tunnel.Provider = "relay" },
		"Portal until a restart": func(c *config.Config, st *api.State) {
			ownPortal(c)
			st.Phase, st.Tunnel = api.PhaseRunning, api.Tunnel{Provider: "portal", State: "ready", Connected: true}
		},
		"Portal after a restart": func(c *config.Config, st *api.State) {
			ownPortal(c)
			c.Tunnel.Provider, st.Phase, st.Tunnel = "portal", api.PhaseRunning, api.Tunnel{State: "none"}
		},
	} {
		w := openWindow(t, newService(change), Options{})
		home := w.shows(portalOptionsWait)
		w.Tap("Remote access")
		w.wait("Outside connection")
		if home || w.shows(portalOptionsWait) {
			t.Errorf("%s: Home %v, Remote access %v", name, home, w.shows(portalOptionsWait))
		}
	}
}

// The same choice is for the public servers and for a server of the person.
func TestTheChoiceOfPortalNamesNoKindOfServer(t *testing.T) {
	w := openWindow(t, newService(func(*config.Config, *api.State) {}), Options{})
	w.Tap("Remote access")
	w.wait("Outside connection")
	var names []string
	for _, n := range w.Semantics().All() {
		if n.Role == ggui.RoleRadio && strings.Contains(n.Name, "Portal") {
			names = append(names, n.Name)
		}
	}
	if len(names) != 1 || strings.Contains(names[0], "public") {
		t.Errorf("the choice is %q", names)
	}
}

func TestAnAddressWithoutAConnectionPromisesNothing(t *testing.T) {
	const (
		can     = "Apps can also use your own web address"
		ifLeads = "Apps can also use your own web address, if it leads to this computer. The Hub does not check this."
		checks  = "The Hub does not check whether this address leads to this computer."
		closed  = "The Hub does not connect your address to the internet now."
		off     = "The Hub does not connect this address to the internet now, because Portal is off."
	)
	for name, c := range map[string]struct {
		change       func(*config.Config)
		home, always string
	}{
		"an address of the Portal server": {ownPortal, closed, off},
		"the Portal server itself":        {func(c *config.Config) { ownPortal(c); c.PublicURL = "https://PORTAL.example.com/shop" }, closed, off},
		"a domain of the person":          {func(c *config.Config) { c.PublicURL = "https://my.example.com" }, ifLeads, checks},
		"a domain beside the options":     {func(c *config.Config) { ownPortal(c); c.PublicURL = "https://notportal.example.com" }, ifLeads, checks},
	} {
		t.Run(name, func(t *testing.T) {
			w := openWindow(t, newService(func(cfg *config.Config, st *api.State) { c.change(cfg); st.Phase = api.PhaseRunning }), Options{})
			for _, text := range []string{can, ifLeads, checks, closed, off} {
				if want := text == c.home || text == c.always || text == can && c.home == ifLeads; w.shows(text) != want {
					t.Errorf("Home shows %q: %v", text, !want)
				}
			}
			w.Tap("Connect an app")
			w.wait("Ways to connect")
			if !w.shows(c.always) {
				t.Errorf("Connect an app does not show %q", c.always)
			}
		})
	}
}
