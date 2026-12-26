package app

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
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
		"an own domain": func(c *config.Config, _ *api.State) { ownPortal(c); c.PublicURL = "https://my.example.com" },
		"an own domain after a restart": func(c *config.Config, st *api.State) {
			ownPortal(c)
			c.PublicURL, st.Phase, st.Tunnel = "https://my.example.com", api.PhaseRunning, api.Tunnel{State: "none"}
			st.LocalURL, st.PublicURL = "http://127.0.0.1:3847", "http://127.0.0.1:3847"
		},
		"an option of one run": func(c *config.Config, st *api.State) {
			c.Tunnel.Portal.ServiceName, st.Phase, st.StartOverrides = "shop", api.PhaseRunning, []string{"tunnel.portal.serviceName"}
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

// Portal does not replace an own domain as the address, so the panel does not offer it.
func TestAnOwnDomainGetsNoButtonForPortal(t *testing.T) {
	w := openWindow(t, newService(func(c *config.Config, _ *api.State) { ownPortal(c); c.PublicURL = "https://my.example.com" }), Options{})
	if _, button := w.FindSemantics(ggui.RoleButton, "Turn on Portal"); button {
		t.Error("Home offers Portal")
	}
}

// The page says that Portal is off, so it also has the button.
func TestHomeOffersPortalAfterARunWithoutIt(t *testing.T) {
	w := openWindow(t, newService(func(c *config.Config, st *api.State) {
		ownPortal(c)
		st.Phase, st.StartOverrides = api.PhaseRunning, []string{"tunnel.provider"}
	}), Options{})
	if _, button := w.FindSemantics(ggui.RoleButton, "Turn on Portal"); !button || w.shows(portalOptionsWait) {
		t.Errorf("button %v, a restart that uses the options is denied %v", button, w.shows(portalOptionsWait))
	}
}

func TestEveryPortalOptionWaits(t *testing.T) {
	off := false
	for id, change := range map[string]func(*config.PortalTunnelConfig){
		"relayUrl":             func(c *config.PortalTunnelConfig) { c.RelayURL = "https://portal.example.com" },
		"serviceName":          func(c *config.PortalTunnelConfig) { c.ServiceName = "shop" },
		"tlsCertFile":          func(c *config.PortalTunnelConfig) { c.TLSCertFile, c.TLSKeyFile = "cert.pem", "key.pem" },
		"monitor.enabled":      func(c *config.PortalTunnelConfig) { c.Monitor.Enabled = &off },
		"monitor.dnsResolver":  func(c *config.PortalTunnelConfig) { c.Monitor.DNSResolver = "1.1.1.1:53" },
		"monitor.baselineFile": func(c *config.PortalTunnelConfig) { c.Monitor.BaselineFile = "baseline.json" },
	} {
		s := newService(func(c *config.Config, _ *api.State) { change(&c.Tunnel.Portal) })
		if !portalWaits(view{State: s.state}) {
			t.Errorf("%s does not count", id)
		}
	}
}

func TestAnotherChoiceHidesThatPortalIsOff(t *testing.T) {
	w := openWindow(t, newService(func(c *config.Config, _ *api.State) { ownPortal(c) }), Options{})
	w.Tap("Remote access")
	w.wait(portalOptionsWait)
	for _, choice := range []string{"The internet, through a Portal server", "The internet, through my relay server", "Only programs on this computer"} {
		w.Click(w.find(ggui.RoleRadio, choice).Rect.Center())
		w.until(func() bool { return w.shows(portalOptionsWait) == strings.HasPrefix(choice, "Only") }, "the notice is wrong for %q", choice)
	}
}

// A restart changes nothing for options that nothing uses.
func TestWaitingPortalOptionsAskForNoRestart(t *testing.T) {
	const banner, note = "Some changes wait for a restart", "This change waits for a restart of the Hub."
	s := newService(func(c *config.Config, st *api.State) {
		ownPortal(c)
		st.Phase, st.RestartPending = api.PhaseRunning, []string{"tunnel.portal.relayUrl"}
	})
	s.late = true // so that a save says what waits for a restart
	w := openWindow(t, s, Options{})
	w.Tap("Remote access")
	w.wait("Outside connection")
	w.Tap("Options for Portal")
	w.Settle(time.Second)
	if w.shows(banner) || w.shows(note) {
		t.Errorf("a restart is asked for: above the page %v, below the option %v", w.shows(banner), w.shows(note))
	}
	w.write("Name in the Portal address", "store")
	w.press("Save")
	w.wait("Saved")
	if w.shows("Restart the Hub to use the change.") {
		t.Error("the message after the save asks for a restart")
	}

	s.mu.Lock()
	s.state.RestartPending = []string{"port", "tunnel.portal.relayUrl"}
	s.mu.Unlock()
	w.wait(banner)
	w.want(s, `save default {"tunnel.portal.serviceName":"store"} []`)
}

func TestPortalOptionsAskForARestartThatUsesThem(t *testing.T) {
	for name, change := range map[string]func(*config.Config, *api.State){
		"Portal is on": func(c *config.Config, _ *api.State) { c.Tunnel.Provider = "portal" },
		// As after `up --tunnel off`: the next start uses the saved connection again.
		"Portal is off for one run": func(_ *config.Config, st *api.State) { st.StartOverrides = []string{"tunnel.provider"} },
	} {
		t.Run(name, func(t *testing.T) {
			s := newService(func(c *config.Config, st *api.State) {
				ownPortal(c)
				st.Phase, st.RestartPending = api.PhaseRunning, []string{"tunnel.portal.relayUrl"}
				change(c, st)
			})
			s.late = true
			w := openWindow(t, s, Options{})
			w.wait("Some changes wait for a restart")
			w.Tap("Remote access")
			w.wait("Outside connection")
			w.Tap("Options for Portal")
			w.Settle(time.Second)
			w.write("Name in the Portal address", "store")
			w.press("Save")
			w.wait("Restart the Hub to use the change.")
			if w.shows(portalOptionsWait) {
				t.Error("the page says that the options have no effect")
			}
		})
	}
}

// The message must also be true for a person who removes the last option.
func TestARemovedPortalOptionIsNotCalledSaved(t *testing.T) {
	s := newService(func(c *config.Config, st *api.State) {
		c.Tunnel.Portal.ServiceName, st.Phase = "shop", api.PhaseRunning
	})
	s.late = true
	w := openWindow(t, s, Options{})
	w.Tap("Remote access")
	w.wait("Outside connection")
	w.Tap("Options for Portal")
	w.Settle(time.Second)
	w.Click(w.find(ggui.RoleTextField, "Name in the Portal address").Rect.Center())
	w.Key("cmd+a")
	w.Key("backspace")
	w.Settle(time.Second)
	w.press("Save")
	w.wait("Saved")
	if w.shows(portalOptionsWait) {
		t.Errorf("the panel says that options are saved, but the name is %s", s.value("tunnel.portal.serviceName"))
	}
	w.wait("This change has no effect while Portal is off.")
}

func TestTurnOnPortalWaitsForTheTypedOptions(t *testing.T) {
	s := newService(func(c *config.Config, st *api.State) { ownPortal(c); st.Phase = api.PhaseRunning })
	w := openWindow(t, s, Options{})
	w.Tap("Remote access")
	w.wait("Outside connection")
	w.write("Port number", "4001")
	if on, _ := w.FindSemantics(ggui.RoleButton, "Turn on Portal"); on.Disabled || !w.shows(portalOptionsWait) {
		t.Error("the button waits for a setting that Portal does not use")
	}
	w.press("Discard")
	w.Tap("Options for Portal")
	w.Settle(time.Second)
	w.write("Portal server address", "https://new.example.com")
	if on, _ := w.FindSemantics(ggui.RoleButton, "Turn on Portal"); !on.Disabled || w.shows(portalOptionsWait) {
		t.Errorf("before the save: the button is ready %v, the options are called saved %v", !on.Disabled, w.shows(portalOptionsWait))
	}
	w.press("Discard")
	w.wait(portalOptionsWait)
	if on, _ := w.FindSemantics(ggui.RoleButton, "Turn on Portal"); on.Disabled {
		t.Error("the button stays off")
	}
}

func TestTurnOnPortalWaitsForAnotherStep(t *testing.T) {
	s := newService(func(c *config.Config, st *api.State) { ownPortal(c); st.Phase = api.PhaseRunning })
	s.hold = make(chan struct{})
	w := openWindow(t, s, Options{})
	w.press("Turn on Portal")
	w.wait("Turn on Portal?")
	w.press("Turn on Portal")
	w.until(func() bool { on, _ := w.FindSemantics(ggui.RoleButton, "Turn on Portal"); return on.Disabled }, "the button on Home stays ready")
	w.Tap("Remote access")
	w.wait("Outside connection")
	if on, _ := w.FindSemantics(ggui.RoleButton, "Turn on Portal"); !on.Disabled {
		t.Error("the button on Remote access stays ready")
	}
	close(s.hold)
	w.wait("Portal is on")
}

// The panel then knows only the connection of the other profile.
func TestALateSaveOfAPortalOptionAsksForARestart(t *testing.T) {
	s := newService(func(c *config.Config, st *api.State) { ownPortal(c); st.Phase = api.PhaseRunning })
	s.state.Profiles = append(s.state.Profiles, api.Profile{Name: "work"})
	s.late, s.hold = true, make(chan struct{})
	w := openWindow(t, s, Options{})
	w.Tap("Remote access")
	w.wait("Outside connection")
	w.Tap("Options for Portal")
	w.Settle(time.Second)
	w.write("Name in the Portal address", "store")
	w.press("Save")
	w.choose("work")
	close(s.hold)
	w.wait("Saved")
	if !w.shows("Restart the Hub to use the change.") {
		t.Error("the message uses the connection of the profile on the page")
	}
}

// Portal would else start with another server than the page shows, and that one can be public.
func TestTheChoiceOfPortalSavesTheTypedOptions(t *testing.T) {
	const relay, portal = "The internet, through my relay server", "The internet, through a Portal server"
	const server, name, dropped = "https://portal.example.com", "Name in the Portal address", "what you typed for the relay server is not saved"
	for title, c := range map[string]struct {
		do    func(window)
		saved string // the values of the one call, or "" for none
		after func(*testing.T, window)
	}{
		"Portal": {func(w window) {
			w.write("Portal server address", server)
			w.write(name, "shop")
			w.pick(portal)
		}, `{"tunnel.portal.relayUrl":"https://portal.example.com","tunnel.portal.serviceName":"shop","tunnel.provider":"portal"}`,
			func(t *testing.T, w window) {
				if _, open := w.FindSemantics(ggui.RoleButton, "Save"); open || w.shows(dropped) {
					t.Errorf("an edit is still open %v, the panel speaks of the relay server %v", open, w.shows(dropped))
				}
			}},
		"Portal after a relay server": {func(w window) {
			w.write("Portal server address", server)
			w.pick(relay)
			w.write("Relay server address", "https://relay.example.com")
			w.write("Relay server password", "relay-shared-secret-token-12345")
			w.Tap("Options for Portal") // the port is then in the visible part of the page
			w.Settle(time.Second)
			w.write("Port number", "4001")
			w.pick(portal)
		}, `{"tunnel.portal.relayUrl":"https://portal.example.com","tunnel.provider":"portal"}`,
			func(t *testing.T, w window) {
				w.wait(dropped)
				if got := w.field("Port number"); got != "4001" { // it keeps its own button
					t.Errorf("the typed port is lost: %q", got)
				}
			}},
		"a relay server": {func(w window) {
			w.write("Portal server address", server)
			w.pick(relay)
		}, `{"tunnel.provider":"relay"}`, func(t *testing.T, w window) {
			if got := w.field("Portal server address"); got != server {
				t.Errorf("the typed server is lost: %q", got)
			}
		}},
		"a bad server in the closed part": {func(w window) {
			w.write("Portal server address", "http://portal.example.com")
			w.Tap("Options for Portal")
			w.Settle(time.Second)
			w.pick(portal)
		}, "", func(t *testing.T, w window) {
			w.until(func() bool { return w.field("Portal server address") == "http://portal.example.com" }, "the bad server is not on the page")
			if w.shows("Saved") {
				t.Error("something is saved")
			}
		}},
	} {
		t.Run(title, func(t *testing.T) {
			w, s := openPortalOptions(t, func(*config.Config) {})
			c.do(w)
			w.saveChoice()
			if c.saved != "" {
				w.want(s, "save default "+c.saved+" []")
				w.wait("Saved")
			} else if calls := s.asked(); len(calls) > 0 {
				t.Errorf("asked for %q", calls)
			}
			c.after(t, w)
		})
	}
}

// saveChoice presses the Save button of the choice, which is the first one on the page.
func (w window) saveChoice() {
	w.t.Helper()
	button := w.find(ggui.RoleButton, "Save")
	for _, n := range w.Semantics().All() {
		if n.Role == ggui.RoleButton && n.Name == "Save" {
			button = n
			break
		}
	}
	w.Click(button.Rect.Center())
	w.Settle(time.Second)
}

func TestTheChoiceOfNoConnectionLeavesThePortalOptions(t *testing.T) {
	w, s := openPortalOptions(t, func(c *config.Config) { c.Tunnel.Provider = "portal" })
	w.write("Name in the Portal address", "shop")
	w.pick("Only programs on this computer")
	w.saveChoice()
	w.want(s, `save default {"tunnel.provider":"off"} []`)
	w.wait("Saved")
	if got := w.field("Name in the Portal address"); got != "shop" {
		t.Errorf("the typed name is lost: %q", got)
	}
}

// The question comes from the Hub, so the panel sends the same values again with the answer.
func TestTheAnswerAboutPortalSavesTheTypedOptions(t *testing.T) {
	w, s := openPortalOptions(t, func(*config.Config) {})
	s.fail["save"] = &api.Error{Code: api.CodeConfirmationRequired, Risks: []settings.Risk{settings.RiskPortal}}
	w.write("Portal server address", "https://portal.example.com")
	w.pick("The internet, through a Portal server")
	w.saveChoice()
	w.wait("Open a connection through Portal?")
	s.mu.Lock()
	clear(s.fail)
	s.mu.Unlock()
	w.press("Yes, change it")
	const save = `save default {"tunnel.portal.relayUrl":"https://portal.example.com","tunnel.provider":"portal"} `
	w.want(s, save+"[]", save+"[portal]")
	w.wait("Saved")
	if _, open := w.FindSemantics(ggui.RoleButton, "Save"); open {
		t.Error("an edit is still open")
	}
}

// The choice is back at its saved value then, and only the text for the relay server is an edit.
// An address alone would turn on the relay server, and the choice alone removes a saved address.
func TestTheSavedChoiceDropsTheTypedRelayServer(t *testing.T) {
	const address, password = "Relay server address", "Relay server password"
	for saved, c := range map[string]struct {
		choice, field, text string
		calls               []string
	}{
		"portal": {"The internet, through a Portal server", address, "https://relay.example.com", []string{`save default {"tunnel.portal.serviceName":"shop"} []`}},
		"off":    {"Only programs on this computer", password, "relay-shared-secret-token-12345", nil},
	} {
		t.Run(saved, func(t *testing.T) {
			w, s := openPortalOptions(t, func(cfg *config.Config) {
				if cfg.Tunnel.Provider = saved; saved == "off" {
					cfg.Relay.URL = "https://old.example.com"
				}
			})
			w.write("Name in the Portal address", "shop")
			w.pick("The internet, through my relay server")
			w.write(c.field, c.text)
			w.pick(c.choice)
			w.saveChoice()
			w.wait("Another connection is chosen, so what you typed for the relay server is not saved.")
			w.want(s, c.calls...)
			if w.shows(address) {
				t.Error("the field of the relay server is still there")
			}
		})
	}
}

func TestTheSavedChoiceIsNoEditWithoutTheRelayServer(t *testing.T) {
	const address, password = "Relay server address", "Relay server password"
	for name, c := range map[string]struct {
		saved string
		erase []string
		open  bool // the page still has a Save button
		calls []string
	}{
		"the saved choice":     {"off", []string{address, password}, false, nil},
		"with a password left": {"off", []string{address}, true, nil},
		"another choice":       {"portal", []string{address, password}, true, []string{`save default {"tunnel.provider":"off"} []`}},
	} {
		t.Run(name, func(t *testing.T) {
			w, s := openPortalOptions(t, func(cfg *config.Config) { cfg.Tunnel.Provider = c.saved })
			w.pick("The internet, through my relay server")
			w.write(address, "https://relay.example.com")
			w.write(password, "relay-shared-secret-token-12345")
			w.pick("Only programs on this computer")
			for _, field := range c.erase {
				w.Click(w.find(ggui.RoleTextField, field).Rect.Center())
				w.Key("cmd+a")
				w.Key("backspace")
				w.Settle(time.Second)
			}
			if _, open := w.FindSemantics(ggui.RoleButton, "Save"); open != c.open {
				t.Fatalf("the panel offers to save: %v", open)
			}
			if c.open {
				w.saveChoice()
			}
			w.want(s, c.calls...)
			if _, open := w.FindSemantics(ggui.RoleButton, "Save"); open {
				t.Error("an edit is still open")
			}
		})
	}
}

// search opens a setting from the results of the search.
func (w window) search(name string) {
	w.t.Helper()
	w.write("Search settings", name)
	w.Key("enter")
	w.Settle(time.Second)
}

func (w window) chosen(name string) bool {
	return w.find(ggui.RoleRadio, name).Checked == ggui.TriOn
}

// The text for the relay server is still an edit then, but the choice is not.
func TestTheButtonsForPortalChangeTheShownChoice(t *testing.T) {
	const off, portal = "Only programs on this computer", "The internet, through a Portal server"
	for name, c := range map[string]struct {
		saved, before, page, button, done, after string
		calls                                    []string
	}{
		"on": {"off", off, "Remote access", "Turn on Portal", "Portal is on", portal,
			[]string{`save default {"tunnel.provider":"portal"} [portal]`, "restart default [portal]"}},
		"off": {"portal", portal, "Home", "Turn off Portal", "Portal is off", off,
			[]string{`save default {"tunnel.provider":"off"} []`, "restart default []"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newService(func(cfg *config.Config, st *api.State) {
				ownPortal(cfg)
				cfg.Tunnel.Provider, st.Phase = c.saved, api.PhaseRunning
			})
			w := openWindow(t, s, Options{})
			w.Tap("Remote access")
			w.wait("Outside connection")
			w.pick("The internet, through my relay server")
			w.write("Relay server address", "https://relay.example.com")
			w.pick(c.before)
			w.Tap(c.page)
			w.press(c.button)
			w.press(c.button)
			w.wait(c.done)
			w.Tap("Remote access")
			w.wait("Outside connection")
			if !w.chosen(c.after) {
				t.Errorf("the page does not show %q", c.after)
			}
			w.saveChoice()
			w.want(s, c.calls...)
		})
	}
}

// The search shows the fields for the relay server beside another choice.
func TestATextForTheRelayServerChoosesIt(t *testing.T) {
	for field, c := range map[string]struct{ text, id string }{
		"Relay server address":  {"https://relay.example.com", "relay.url"},
		"Relay server password": {"relay-shared-secret-token-12345", "relay.token"},
	} {
		for _, saved := range []string{"off", "portal"} {
			t.Run(saved+" "+c.id, func(t *testing.T) {
				s := newService(func(cfg *config.Config, st *api.State) { cfg.Tunnel.Provider, st.Phase = saved, api.PhaseRunning })
				w := openWindow(t, s, Options{})
				w.search(field)
				w.write(field, c.text)
				if !w.chosen("The internet, through my relay server") {
					t.Error("the page shows another choice")
				}
				w.saveChoice()
				w.want(s, fmt.Sprintf(`save default {%q:%q,"tunnel.provider":"relay"} []`, c.id, c.text))
			})
		}
	}
}

func TestTheSavedRelayServerKeepsTheTypedAddress(t *testing.T) {
	w, s := openPortalOptions(t, ownRelay)
	w.write("Relay server address", "https://relay.example.com")
	w.pick("The internet, through a Portal server")
	w.pick("The internet, through my relay server")
	w.saveChoice()
	w.want(s, `save default {"relay.url":"https://relay.example.com"} []`)
}

func ownRelay(c *config.Config) {
	c.Tunnel.Provider, c.Relay.URL, c.Relay.Token = "relay", "https://old.example.com", "relay-shared-secret-token-12345"
}

func TestADiscardedChoiceOfPortalTakesNoOptionWithIt(t *testing.T) {
	w, s := openPortalOptions(t, ownRelay)
	w.write("Name in the Portal address", "shop")
	w.pick("The internet, through a Portal server")
	discard, _ := w.FindSemantics(ggui.RoleButton, "Discard")
	w.Click(discard.Rect.Center())
	w.Settle(time.Second)
	w.write("Relay server address", "https://relay.example.com")
	w.saveChoice()
	w.want(s, `save default {"relay.url":"https://relay.example.com"} []`)
}

// The button is at the top of the page, and the refused option can be far below it.
func TestARefusedOptionForPortalComesIntoView(t *testing.T) {
	const name, advice = "DNS server for the certificate watch", "Enter an address and a port"
	for _, height := range []float64{600, 720, 860} {
		for _, closed := range []bool{true, false} {
			t.Run(fmt.Sprintf("height %v closed %v", height, closed), func(t *testing.T) {
				w, s := openPortalOptions(t, func(*config.Config) {})
				w.Resize(ggui.Sz(1180, 2600))
				w.Settle(time.Second)
				w.write(name, "1.1.1.1")
				if closed {
					w.Tap("Options for Portal")
					w.Settle(time.Second)
				}
				w.pick("The internet, through a Portal server")
				w.Resize(ggui.Sz(1180, height))
				w.Settle(time.Second)
				w.saveChoice()
				w.Settle(3 * time.Second)
				w.want(s)
				seen := map[string]bool{}
				for _, n := range w.Semantics().All() {
					if n.Rect.Size.H > 0 { // the part of it in the window
						seen[string(n.Role)+" "+n.Name] = true
					}
				}
				if !seen[string(ggui.RoleTextField)+" "+name] {
					t.Error("the field is out of view")
				}
				if !slices.ContainsFunc(slices.Collect(maps.Keys(seen)), func(s string) bool { return strings.Contains(s, advice) }) {
					t.Error("the advice is out of view")
				}
			})
		}
	}
}

// The saved value changes when the save ends, so a choice before that is an edit also if it is
// the old saved one.
func TestAChoiceDuringASaveStays(t *testing.T) {
	const off, relay, portal = "Only programs on this computer", "The internet, through my relay server", "The internet, through a Portal server"
	const address, server, other = "Relay server address", "https://relay.example.com", "https://other.example.com"
	const saveRelay, savePortal, saveOff = `save default {"relay.url":"https://relay.example.com","tunnel.provider":"relay"} []`, `save default {"tunnel.provider":"portal"} []`, `save default {"tunnel.provider":"off"} []`
	noRelay := func(*config.Config) {}
	for name, c := range map[string]struct {
		saved          func(*config.Config)
		first, during  func(window)
		choice, relays string // what the page shows after the save
		calls          []string
	}{
		"the saved choice": {noRelay, func(w window) { w.pick(portal) }, func(w window) { w.pick(off) }, off, "", []string{savePortal, saveOff}},
		"the saved choice, and a second save": {noRelay, func(w window) { w.pick(relay); w.write(address, server) }, func(w window) {
			w.pick(off)
			w.saveChoice()
			w.wait("Another step still runs")
		}, off, "", []string{saveRelay, saveOff}},
		"the relay server again": {noRelay, func(w window) { w.pick(relay); w.write(address, server); w.pick(portal) },
			func(w window) { w.pick(relay) }, relay, server, []string{savePortal, saveRelay}},
		"a first text for the relay server": {noRelay, func(w window) { w.pick(portal) },
			func(w window) { w.search(address); w.write(address, server) }, relay, server, []string{savePortal, saveRelay}},
		"the choice before the text again": {noRelay, func(w window) { w.pick(portal); w.search(address); w.write(address, server) },
			func(w window) { w.pick(portal) }, portal, server, []string{saveRelay, savePortal}},
		"another relay server": {noRelay, func(w window) { w.pick(relay); w.write(address, other); w.pick(portal) },
			func(w window) { w.write(address, server) }, portal, server, []string{savePortal}},
		"another address of the saved relay server": {ownRelay, func(w window) { w.write(address, other); w.pick(portal) },
			func(w window) { w.write(address, server) }, portal, server, []string{savePortal}},
	} {
		t.Run(name, func(t *testing.T) {
			w, s := openPortalOptions(t, c.saved)
			s.hold = make(chan struct{})
			c.first(w)
			w.saveChoice()
			c.during(w)
			close(s.hold)
			w.wait("Saved")
			if !w.chosen(c.choice) || w.field(address) != c.relays {
				t.Errorf("the page shows %q %v, and the relay server %q", c.choice, w.chosen(c.choice), w.field(address))
			}
			w.saveChoice()
			w.want(s, c.calls...)
		})
	}
}

func TestTheSavedChoiceIsNoEditAfterAFailedSave(t *testing.T) {
	w, s := openPortalOptions(t, func(*config.Config) {})
	s.hold, s.fail["save"] = make(chan struct{}), &api.Error{Code: api.CodeInternal, Message: "no disk"}
	w.pick("The internet, through a Portal server")
	w.saveChoice()
	w.pick("Only programs on this computer")
	close(s.hold)
	w.wait("no disk")
	if _, open := w.FindSemantics(ggui.RoleButton, "Save"); open {
		t.Error("an edit is still open")
	}
}

// lostState gives no state for a time.
type lostState struct {
	*service
	lost atomic.Bool
}

func (s *lostState) State(ctx context.Context, profile string) (api.State, error) {
	if s.lost.Load() {
		return api.State{}, &api.Error{Code: api.CodeInternal, Message: "no answer"}
	}
	return s.service.State(ctx, profile)
}

func TestTheRelayServerIsDroppedWithoutANewState(t *testing.T) {
	s := &lostState{service: newService(func(c *config.Config, st *api.State) { ownRelay(c); st.Phase = api.PhaseRunning })}
	s.hold = make(chan struct{})
	w := openWindow(t, s, Options{})
	w.Tap("Remote access")
	w.wait("Outside connection")
	w.write("Relay server address", "https://relay.example.com")
	w.pick("The internet, through a Portal server")
	w.saveChoice()
	s.lost.Store(true)
	close(s.hold)
	w.wait("what you typed for the relay server is not saved")
	s.lost.Store(false)
	w.until(func() bool { return w.chosen("The internet, through a Portal server") }, "the page does not show Portal")
	if _, open := w.FindSemantics(ggui.RoleButton, "Save"); open {
		t.Error("an edit is still open")
	}
}

// backspace removes the last letters of a field one after the other.
func (w window) backspace(name string, letters int) {
	w.t.Helper()
	w.Click(w.find(ggui.RoleTextField, name).Rect.Center())
	w.Key("end")
	for range letters {
		w.Key("backspace")
	}
	w.Settle(time.Second)
}

// The start of a text for the relay server picks it, as a click does. The keys after that do not.
func TestOnlyTheStartOfATextPicksTheRelayServer(t *testing.T) {
	const off, relay, portal = "Only programs on this computer", "The internet, through my relay server", "The internet, through a Portal server"
	const address, password, server, secret = "Relay server address", "Relay server password", "https://relay.example.com", "relay-shared-secret-token-12345"
	for name, c := range map[string]struct {
		saved string
		do    func(window)
		want  string
		calls []string // of a save after that
	}{
		"a text that ends": {"off", func(w window) {
			w.pick(relay)
			w.write(address, server)
			w.pick(portal)
			w.backspace(address, len(server))
		}, portal, []string{`save default {"tunnel.provider":"portal"} []`}},
		"a text that ends, beside the saved choice": {"off", func(w window) {
			w.pick(relay)
			w.write(password, secret)
			w.pick(off)
			w.backspace(password, len(secret))
		}, off, nil},
		"a letter less": {"portal", func(w window) {
			w.pick(relay)
			w.write(address, server)
			w.pick(off)
			w.backspace(address, 1)
		}, off, []string{`save default {"tunnel.provider":"off"} []`}},
		"a new text": {"portal", func(w window) {
			w.pick(relay)
			w.write(address, "h")
			w.pick(off)
			w.backspace(address, 1)
			w.search(address)
			w.write(address, server)
		}, relay, []string{`save default {"relay.url":"https://relay.example.com","tunnel.provider":"relay"} []`}},
		"a new text after a discarded one": {"portal", func(w window) {
			w.search(address)
			w.write(address, "https://old.example.com")
			w.press("Discard")
			w.search(address)
			w.write(address, server)
		}, relay, []string{`save default {"relay.url":"https://relay.example.com","tunnel.provider":"relay"} []`}},
		"a new text after a space": {"portal", func(w window) { w.search(address); w.write(address, " "); w.write(address, server) }, relay,
			[]string{`save default {"relay.url":"https://relay.example.com","tunnel.provider":"relay"} []`}},
		"only a space": {"portal", func(w window) { w.search(address); w.write(address, " ") }, portal, []string{`save default {"relay.url":""} []`}},
	} {
		t.Run(name, func(t *testing.T) {
			w, s := openPortalOptions(t, func(cfg *config.Config) { cfg.Tunnel.Provider = c.saved })
			c.do(w)
			if !w.chosen(c.want) {
				t.Errorf("the page does not show %q", c.want)
			}
			if _, open := w.FindSemantics(ggui.RoleButton, "Save"); open != (c.calls != nil) {
				t.Fatalf("the panel offers to save: %v", open)
			}
			if c.calls != nil {
				w.saveChoice()
			}
			w.want(s, c.calls...)
		})
	}
}

// The page has no Save button for the connection then, only the one of the option.
func TestEnterInAnEmptyFieldSavesNoOption(t *testing.T) {
	w, s := openPortalOptions(t, func(c *config.Config) { c.Tunnel.Provider = "portal" })
	w.write("Name in the Portal address", "shop")
	w.search("Relay server address")
	w.Click(w.find(ggui.RoleTextField, "Relay server address").Rect.Center())
	w.Key("enter")
	w.Settle(time.Second)
	w.want(s)
	if got := w.field("Name in the Portal address"); got != "shop" {
		t.Errorf("the typed name is lost: %q", got)
	}
}

// Only a file from an edit by hand has an address without a connection.
func TestAnErasedRelayAddressTurnsNothingOn(t *testing.T) {
	const address = "Relay server address"
	s := newService(func(c *config.Config, st *api.State) {
		c.Tunnel.Provider, c.Relay.URL, st.Phase = "off", "https://old.example.com", api.PhaseRunning
	})
	w := openWindow(t, s, Options{})
	w.search(address)
	w.Click(w.find(ggui.RoleTextField, address).Rect.Center())
	w.Key("cmd+a")
	w.Key("backspace")
	w.Settle(time.Second)
	if !w.chosen("Only programs on this computer") {
		t.Error("the page shows another choice")
	}
	w.saveChoice()
	w.want(s, `save default {"relay.url":""} []`)
	w.wait("Saved")
	if w.shows("what you typed for the relay server is not saved") {
		t.Error("the panel says that the erased address is not saved")
	}
}

// The panel scrolls to a refused option until its part is open.
func TestARefusedOptionForPortalDoesNotScrollTheNextPage(t *testing.T) {
	w, _ := openPortalOptions(t, func(*config.Config) {})
	w.write("Name in the Portal address", "Bad Name")
	w.Tap("Options for Portal")
	w.Settle(time.Second)
	w.pick("The internet, through a Portal server")
	w.Resize(ggui.Sz(1180, 600))
	w.Settle(time.Second)
	w.Click(w.find(ggui.RoleButton, "Save").Rect.Center())
	w.Advance(50 * time.Millisecond)
	w.Tap("Behavior")
	w.Settle(time.Second)
	if top, _ := w.FindText("Choose what the Hub does while it runs."); top.Rect.Size.H <= 0 {
		t.Errorf("the top of the page is out of view: %v", top.Full)
	}
}

// Typing scrolls to the Save button once. The part of the other page never ends its move then.
func TestTheNextPageScrollsAfterAPartThatStillOpened(t *testing.T) {
	w := openWindow(t, newService(func(*config.Config, *api.State) {}), Options{})
	w.Tap("Remote access")
	w.wait("Outside connection")
	w.Tap("Options for Portal")
	w.Advance(50 * time.Millisecond)
	w.Tap("Behavior")
	w.Settle(time.Second)
	w.Resize(ggui.Sz(1180, 600))
	w.Settle(time.Second)
	const name, top = "Shortest text for an image", "Choose what the Hub does while it runs."
	turn := func(by float64, role ggui.Role, seen string) bool {
		for range 30 {
			w.Scroll(ggui.Pt(700, 300), ggui.Pt(0, by))
			w.Settle(time.Second)
			for _, n := range w.Semantics().All() {
				if n.Role == role && n.Name == seen && n.Rect.Size.H > 0 {
					return true
				}
			}
		}
		return false
	}
	if !turn(-3, ggui.RoleTextField, name) {
		t.Fatal("the field does not come into view")
	}
	w.write(name, "3001")
	w.find(ggui.RoleButton, "Save")
	if !turn(3, ggui.RoleText, top) {
		t.Error("the page does not go back to its top")
	}
}

func openPortalOptions(t *testing.T, change func(*config.Config)) (window, *service) {
	t.Helper()
	s := newService(func(c *config.Config, st *api.State) { change(c); st.Phase = api.PhaseRunning })
	w := openWindow(t, s, Options{})
	w.Tap("Remote access")
	w.wait("Outside connection")
	w.Tap("Options for Portal")
	w.Settle(time.Second)
	return w, s
}

func TestTheSaveOfOneOptionLeavesTheOtherEditsOpen(t *testing.T) {
	w, s := openPortalOptions(t, func(*config.Config) {})
	w.write("Portal server address", "https://portal.example.com")
	w.write("Name in the Portal address", "shop")
	w.pick("The internet, through a Portal server")
	w.press("Save") // the last one, which is of the name
	w.want(s, `save default {"tunnel.portal.serviceName":"shop"} []`)
	w.wait("Saved")
	if got := w.field("Portal server address"); got != "https://portal.example.com" {
		t.Errorf("the typed server is lost: %q", got)
	}
}

// Home does not show the typed option, so it says where the option is.
func TestTurnOnPortalOnHomeWaitsForTheTypedOptions(t *testing.T) {
	for name, change := range map[string]func(*config.Config){"saved options": ownPortal, "no saved options": func(*config.Config) {}} {
		t.Run(name, func(t *testing.T) {
			w := openWindow(t, newService(func(c *config.Config, st *api.State) { change(c); st.Phase = api.PhaseRunning }), Options{})
			w.Tap("Remote access")
			w.wait("Outside connection")
			w.Tap("Options for Portal")
			w.Settle(time.Second)
			w.write("Portal server address", "https://new.example.com")
			w.Tap("Home")
			w.wait("Use it from anywhere")
			if on, _ := w.FindSemantics(ggui.RoleButton, "Turn on Portal"); !on.Disabled || w.shows(portalOptionsWait) {
				t.Fatalf("the button is ready %v, the options are called saved %v", !on.Disabled, w.shows(portalOptionsWait))
			}
			w.wait("An option for Portal on the page Remote access is not saved yet. Save or discard it there first.")
			w.Tap("Remote access")
			w.wait("Outside connection")
			w.press("Discard")
			w.Tap("Home")
			w.wait("Use it from anywhere")
			if on, _ := w.FindSemantics(ggui.RoleButton, "Turn on Portal"); on.Disabled {
				t.Error("the button stays off")
			}
		})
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
		"the same in capital letters":     {func(c *config.Config) { ownPortal(c); c.PublicURL = "https://Shop.PORTAL.example.com/work" }, closed, off},
		"the usual port":                  {func(c *config.Config) { ownPortal(c); c.PublicURL = "https://shop.portal.example.com:443" }, closed, off},
		"the port of the server": {func(c *config.Config) {
			ownPortal(c)
			c.Tunnel.Portal.RelayURL, c.PublicURL = "https://Portal.example.com:8443", "https://shop.portal.example.com:8443"
		}, closed, off},
		"the usual port, and another one for the server": {func(c *config.Config) { ownPortal(c); c.Tunnel.Portal.RelayURL += ":8443" }, closed, off},
		"the name on another server": {func(c *config.Config) {
			ownPortal(c)
			c.Tunnel.Portal.Keyless, c.PublicURL = false, "https://shop.example"
		}, ifLeads, checks},
		"an address with an identity": {func(c *config.Config) {
			ownPortal(c)
			c.Tunnel.Portal.Keyless, c.PublicURL = false, "https://shop.0a.portal.example.com"
		}, closed, off},
		"an address with an identity, for an own certificate": {func(c *config.Config) {
			ownPortal(c)
			c.Tunnel.Portal.TLSCertFile, c.Tunnel.Portal.TLSKeyFile, c.PublicURL = "cert.pem", "key.pem", "https://shop.0a.portal.example.com"
		}, closed, off},
		"an address with an identity, but Keyless": {func(c *config.Config) { ownPortal(c); c.PublicURL = "https://shop.0a.portal.example.com" }, ifLeads, checks},
		"an address without an identity":           {func(c *config.Config) { ownPortal(c); c.Tunnel.Portal.Keyless = false }, ifLeads, checks},
		"an address without an identity, for an own certificate": {func(c *config.Config) {
			ownPortal(c)
			c.Tunnel.Portal.TLSCertFile, c.Tunnel.Portal.TLSKeyFile = "cert.pem", "key.pem"
		}, ifLeads, checks},
		"an address with too many parts": {func(c *config.Config) {
			ownPortal(c)
			c.Tunnel.Portal.Keyless, c.PublicURL = false, "https://shop.my.0a.portal.example.com"
		}, ifLeads, checks},
		"options without a name": {func(c *config.Config) { ownPortal(c); c.Tunnel.Portal.ServiceName = "" }, ifLeads, checks},
		"an own domain beside the server": {func(c *config.Config) {
			c.Tunnel.Portal.RelayURL, c.PublicURL = "https://example.com", "https://mcp.example.com"
		}, ifLeads, checks},
		"another name on the server": {func(c *config.Config) { ownPortal(c); c.PublicURL = "https://mcp.portal.example.com" }, ifLeads, checks},
		"another port of the server": {func(c *config.Config) { ownPortal(c); c.PublicURL = "https://shop.portal.example.com:8443" }, ifLeads, checks},
		"the Portal server itself": {func(c *config.Config) {
			ownPortal(c)
			c.Tunnel.Portal.ServiceName, c.PublicURL = "portal", "https://portal.example.com/shop"
		}, ifLeads, checks},
		"a domain of the person":      {func(c *config.Config) { c.PublicURL = "https://my.example.com" }, ifLeads, checks},
		"a domain beside the options": {func(c *config.Config) { ownPortal(c); c.PublicURL = "https://notportal.example.com" }, ifLeads, checks},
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
