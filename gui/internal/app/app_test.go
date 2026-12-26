package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/inspect"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/widget"

	"gosuda.org/webjjonku/gui/internal/plex"
	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
)

// service is a made-up control service that writes down what the panel asks for. A call
// that a test does not expect stops the test, because the embedded API is nil.
type service struct {
	api.API
	mu    sync.Mutex
	state api.State
	calls []string
	fail  map[string]*api.Error // by the first word of the call
	hold  chan struct{}         // if set, a save or a start ends only after it is closed
	late  bool                  // another program starts the Hub just before each save
}

func newService(change func(*config.Config, *api.State)) *service {
	cfg, st := config.Default(), api.State{Profile: "default", Phase: api.PhaseOffline}
	change(cfg, &st)
	s := &service{state: st, fail: map[string]*api.Error{}}
	s.set(cfg)
	if st.Tunnel == (api.Tunnel{}) {
		s.connect()
	}
	return s
}

// connect makes the saved connection the one in effect, as a start of the Hub does.
func (s *service) connect() {
	var provider, own string
	_ = json.Unmarshal(s.state.Values[settings.TunnelProvider], &provider)
	_ = json.Unmarshal(s.state.Values["publicUrl"], &own)
	s.state.Tunnel = api.Tunnel{Provider: strings.TrimPrefix(provider, "off")}
	s.state.LocalURL = "http://127.0.0.1:3847"
	s.state.PublicURL = cmp.Or(own, s.state.LocalURL)
}

func (s *service) set(cfg *config.Config) {
	s.state.Values = map[string]json.RawMessage{}
	for _, setting := range settings.All() {
		v, _ := settings.Value(cfg, setting.ID)
		if setting.Secret {
			v, _ = json.Marshal(api.SecretValue{Set: string(v) != `""`})
		}
		s.state.Values[setting.ID] = v
	}
	s.state.Profiles = []api.Profile{{Name: "default", Running: s.state.Phase == api.PhaseRunning, Folders: s.state.Folders}}
}

func (s *service) call(format string, args ...any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	line := fmt.Sprintf(format, args...)
	s.calls = append(s.calls, line)
	if err := s.fail[strings.Fields(line)[0]]; err != nil {
		return err
	}
	return nil
}

// value is the saved JSON value of a setting.
func (s *service) value(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.state.Values[id])
}

func (s *service) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

func (s *service) State(context.Context, string) (api.State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, nil
}

func (s *service) wait() {
	if s.hold != nil {
		<-s.hold
	}
}

func (s *service) Save(_ context.Context, profile string, values map[string]json.RawMessage, confirmed []settings.Risk) (api.SaveResult, error) {
	line, _ := json.Marshal(values)
	err := s.call("save %s %s %v", profile, line, confirmed)
	if s.wait(); err != nil {
		return api.SaveResult{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := map[string]json.RawMessage{}
	for id, v := range s.state.Values {
		next[id] = v
	}
	var changed []string
	for id, v := range values {
		next[id] = v
		changed = append(changed, id)
	}
	s.state.Values = next
	switch {
	case s.late:
		s.state.Phase = api.PhaseRunning
		return api.SaveResult{Changed: changed, Pending: changed, UndoID: "7"}, nil
	case s.state.Phase == api.PhaseOffline:
		s.connect()
	}
	return api.SaveResult{Changed: changed, UndoID: "7"}, nil
}

func (s *service) Undo(_ context.Context, profile, id string) (api.SaveResult, error) {
	return api.SaveResult{}, s.call("undo %s %s", profile, id)
}

func (s *service) Attach(_ context.Context, profile, path, alias string, confirmed []settings.Risk) (api.Folder, error) {
	return api.Folder{}, s.call("attach %s %s as %q %v", profile, path, alias, confirmed)
}

func (s *service) Detach(_ context.Context, profile, id string) error {
	return s.call("detach %s %s", profile, id)
}

func (s *service) RestartHub(_ context.Context, profile string, confirmed []settings.Risk) error {
	err := s.call("restart %s %v", profile, confirmed)
	if err == nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.connect()
	}
	return err
}

func (s *service) StopHub(_ context.Context, profile string) error { return s.call("stop %s", profile) }

func (s *service) StartHub(_ context.Context, profile string) error {
	err := s.call("start %s", profile)
	if s.wait(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Phase = api.PhaseRunning
	s.state.Profiles = slices.Clone(s.state.Profiles)
	for i := range s.state.Profiles {
		s.state.Profiles[i].Running = s.state.Profiles[i].Name == profile
	}
	return nil
}

type window struct {
	*ggui.Probe
	t *testing.T
}

func openWindow(t *testing.T, s api.API, opts Options) window {
	t.Helper()
	if opts.Lang == "" {
		opts.Lang = "en"
	}
	w := window{ggui.ProbeBuilder(ggui.WithHost(func(h ggui.Host) ggui.Widget { return Build(h, s, opts) }), ggui.Sz(1000, 1400)), t}
	t.Cleanup(w.Close)
	w.wait("1. The Hub")
	return w
}

func (w window) shows(text string) bool {
	for _, n := range w.Semantics().All() {
		if strings.Contains(n.Name, text) || strings.Contains(n.Value, text) {
			return true
		}
	}
	return false
}

func (w window) wait(text string) {
	w.t.Helper()
	w.until(func() bool { return w.shows(text) }, "the window does not show %q", text)
}

func (w window) until(cond func() bool, format string, args ...any) {
	w.t.Helper()
	if !w.WaitFor(cond, time.Minute) {
		var all []string
		for _, n := range w.Semantics().All() {
			all = append(all, string(n.Role)+" "+n.Name)
		}
		w.t.Fatalf(format+"\n%s", append(args, strings.Join(all, "\n"))...)
	}
	w.Settle(time.Second)
}

// press clicks the last button with this name, which is the one in front. The button can
// wait for an answer.
func (w window) press(name string) {
	w.t.Helper()
	button := func() (at ggui.Point, found bool) {
		for _, n := range w.Semantics().All() {
			if n.Role == ggui.RoleButton && n.Name == name && !n.Disabled {
				at, found = n.Rect.Center(), true
			}
		}
		return at, found
	}
	w.Settle(time.Second)
	w.until(func() bool { _, found := button(); return found }, "no button %q", name)
	at, _ := button()
	w.Click(at)
	w.Settle(time.Second)
}

func (w window) find(role ggui.Role, name string) ggui.SemNode {
	w.t.Helper()
	w.until(func() bool { _, found := w.FindSemantics(role, name); return found }, "no %s %q", role, name)
	n, _ := w.FindSemantics(role, name)
	return n
}

// choose shows another profile.
func (w window) choose(name string) {
	w.t.Helper()
	profile := w.find(ggui.RoleSelect, "Profile")
	w.Click(profile.Rect.Center())
	w.Settle(time.Second)
	option := w.find(ggui.RoleOption, name)
	w.Click(option.Rect.Center())
	w.until(func() bool {
		profile, _ := w.FindSemantics(ggui.RoleSelect, "Profile")
		return profile.Value == name
	}, "the profile %s does not open", name)
}

// pick selects an option of a choice, flip changes a switch, and write replaces the text of a
// field.
func (w window) pick(name string) {
	w.t.Helper()
	radio := w.find(ggui.RoleRadio, name)
	w.Click(radio.Rect.Center())
	w.Settle(time.Second)
}

func (w window) flip(name string) {
	w.t.Helper()
	toggle := w.find(ggui.RoleSwitch, name)
	w.Click(toggle.Rect.Center())
	w.Settle(time.Second)
}

func (w window) write(name, text string) {
	w.t.Helper()
	field := w.find(ggui.RoleTextField, name)
	w.Click(field.Rect.Center())
	w.Key("cmd+a")
	w.Text(text)
	w.Settle(time.Second)
}

func (w window) field(name string) string {
	field, _ := w.FindSemantics(ggui.RoleTextField, name)
	return field.Value
}

func (w window) want(s *service, calls ...string) {
	w.t.Helper()
	if !w.WaitFor(func() bool { return len(s.asked()) >= len(calls) }, time.Minute) || !slices.Equal(s.asked(), calls) {
		w.t.Fatalf("asked for %q, want %q", s.asked(), calls)
	}
}

func TestPortalTurnsOnInOneStep(t *testing.T) {
	s := newService(func(_ *config.Config, st *api.State) { st.SignIn.MagicLink = true })
	w := openWindow(t, s, Options{})
	w.press("Turn on Portal")
	w.wait("Turn on Portal?")
	w.wait("The private link does not work with Portal.")
	w.press("Cancel")
	w.want(s)

	w.press("Turn on Portal")
	w.wait("Turn on Portal?")
	w.press("Turn on Portal")
	w.want(s, `save default {"tunnel.provider":"portal"} [portal]`, "restart default [portal]")
	w.wait("Turn off Portal")
}

func TestPortalQuestionNamesWhatARestartChanges(t *testing.T) {
	s := newService(func(_ *config.Config, st *api.State) {
		st.Phase = api.PhaseRunning
		st.StartOverrides = []string{"allowWrite"}
		st.RestartRisks = []settings.Risk{settings.RiskWrite}
		st.Folders = []api.Folder{
			{MountID: "1", Alias: "shop", Path: "/shop", Source: api.SourceSaved, Saved: "/shop"},
			{MountID: "2", Alias: "blog", Path: "/blog", Source: api.SourceOther},
		}
	})
	w := openWindow(t, s, Options{})
	w.press("Turn on Portal")
	w.wait("These folders close for a moment and then return: shop")
	w.wait("Open them again in their own terminal or window: blog")
	w.wait("These settings return to their saved values: Change files")
	w.press("Turn on Portal")
	w.want(s, `save default {"tunnel.provider":"portal"} [write portal]`, "restart default [write portal]")
}

// A person who took such a folder off the list must learn that apps can still use it.
func TestAFolderOfATerminalSaysHowLongAppsCanUseIt(t *testing.T) {
	s := newService(func(_ *config.Config, st *api.State) {
		st.Phase = api.PhaseRunning
		st.Folders = []api.Folder{{MountID: "2", Alias: "blog", Path: "/blog", Source: api.SourceOther}}
	})
	w := openWindow(t, s, Options{})
	w.Tap("Folders")
	w.wait("Apps can use it until it closes there.")
}

func TestThePageSaysWhatTheOutsideConnectionDoes(t *testing.T) {
	const notYet = "The address for the internet appears here when Portal is connected."
	for name, c := range map[string]struct {
		tunnel api.Tunnel
		text   string
	}{
		"downloading":          {api.Tunnel{State: "downloading"}, "The Hub downloads the official Portal program. This can take a few minutes."},
		"waiting":              {api.Tunnel{State: "pending_approval"}, "The outside connection waits until the Portal server allows this computer."},
		"connected":            {api.Tunnel{State: "ready", Connected: true}, "Apps on the internet can connect too."},
		"connected, a warning": {api.Tunnel{State: "warning", Connected: true, Problem: "no log answers"}, "Apps on the internet can connect too, but a check of the connection gave a warning."},
		"a warning":            {api.Tunnel{State: "warning", Problem: "no certificate"}, "The outside connection has a problem."},
		"lost":                 {api.Tunnel{State: "disconnected", Problem: "lease denied"}, "The outside connection is lost."},
	} {
		t.Run(name, func(t *testing.T) {
			s := newService(func(cfg *config.Config, st *api.State) {
				cfg.Tunnel.Provider, st.Phase, st.Tunnel = "portal", api.PhaseRunning, c.tunnel
				st.Tunnel.Provider = "portal"
			})
			w := openWindow(t, s, Options{})
			w.wait(c.text)
			if c.tunnel.Problem != "" {
				w.wait("Details: " + c.tunnel.Problem)
			}
			if w.shows(notYet) == c.tunnel.Connected {
				t.Fatalf("the note about the address shows: %v", !c.tunnel.Connected)
			}
		})
	}
}

func TestPortalTurnsOff(t *testing.T) {
	for phase, calls := range map[api.Phase][]string{
		api.PhaseOffline: {`save default {"tunnel.provider":"off"} []`},
		api.PhaseRunning: {`save default {"tunnel.provider":"off"} []`, "restart default []"},
	} {
		s := newService(func(cfg *config.Config, st *api.State) { cfg.Tunnel.Provider, st.Phase = "portal", phase })
		w := openWindow(t, s, Options{})
		w.press("Turn off Portal")
		w.wait("Turn off Portal?")
		w.press("Turn off Portal")
		w.want(s, calls...)
		w.wait("Turn on Portal")
	}
}

// The Hub of another program can come up after the person saw a stopped one.
func TestPortalAlsoTurnsOffInAHubThatJustStarted(t *testing.T) {
	s := newService(func(cfg *config.Config, _ *api.State) { cfg.Tunnel.Provider = "portal" })
	s.late = true
	w := openWindow(t, s, Options{})
	w.press("Turn off Portal")
	w.press("Turn off Portal")
	w.want(s, `save default {"tunnel.provider":"off"} []`, "restart default []")
}

// A saved change of the connection waits for a restart. Until then, the page must not say
// that a person is alone while apps on the internet can still connect.
func TestThePageSaysHowAppsConnectNow(t *testing.T) {
	const (
		here    = "Only programs on this computer can use this address."
		note    = "The private link does not work while Portal connects this computer to the internet."
		own     = "Apps can also use your own web address, if it leads to this computer."
		nobody  = "Only programs on this computer can connect."
		reaches = "Apps on the internet can connect too."
	)
	portal := api.Tunnel{Provider: "portal", State: "ready", Connected: true}
	for name, c := range map[string]struct {
		saved, ownSaved string
		tunnel          api.Tunnel
		ownNow          string
		shows           []string
		button          string
	}{
		"Portal is off after a restart":        {"off", "", portal, "", []string{reaches, note}, "Turn off Portal"},
		"Portal is on after a restart":         {"portal", "", api.Tunnel{}, "", []string{nobody, here}, "Turn on Portal"},
		"an own address after a restart":       {"off", "https://my.example.com", api.Tunnel{}, "", []string{nobody, here}, ""},
		"an own address until a restart":       {"off", "", api.Tunnel{}, "https://my.example.com/mcp/x", []string{own}, "Turn on Portal"},
		"Portal beside an own address for now": {"off", "https://my.example.com", portal, "https://my.example.com", []string{reaches, note}, "Turn off Portal"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newService(func(cfg *config.Config, st *api.State) {
				cfg.Tunnel.Provider, cfg.PublicURL, st.Phase = c.saved, c.ownSaved, api.PhaseRunning
			})
			s.state.Tunnel, s.state.PublicURL = c.tunnel, cmp.Or(c.ownNow, s.state.LocalURL+"/p/default")
			w := openWindow(t, s, Options{})
			check := func(texts ...string) {
				t.Helper()
				for _, text := range texts {
					if w.shows(text) != slices.Contains(c.shows, text) {
						t.Errorf("shows %q: %v", text, w.shows(text))
					}
				}
			}
			check(here, own, nobody, reaches)
			for _, button := range []string{"Turn on Portal", "Turn off Portal"} {
				if _, found := w.FindSemantics(ggui.RoleButton, button); found != (button == c.button) {
					t.Errorf("button %q: %v", button, found)
				}
			}
			w.Tap("Connect an app")
			w.wait("Ways to connect")
			check(note, here)
		})
	}
}

// With a stopped Hub, the page can show only the address of this computer.
func TestAStoppedHubWithPortalHasNoAddressForTheInternet(t *testing.T) {
	w := openWindow(t, newService(func(cfg *config.Config, _ *api.State) { cfg.Tunnel.Provider = "portal" }), Options{})
	if !w.shows("This address works only on this computer.") || w.shows("from the internet yet") {
		t.Fatal("the page does not say that another address comes")
	}
}

// The address of a relay is known before the connection.
func TestTheAddressOfARelayStays(t *testing.T) {
	s := newService(func(cfg *config.Config, _ *api.State) {
		cfg.Tunnel.Provider, cfg.Relay.URL, cfg.Relay.Token = "relay", "https://relay.example.com", "token"
	})
	s.state.PublicURL = "https://relay.example.com/default"
	w := openWindow(t, s, Options{})
	w.wait("This address does not work from the internet yet")
}

// New keys do not end what the approval page gave. A person with a leaked key must know that.
func TestNewKeysDoNotSignOut(t *testing.T) {
	w := openWindow(t, newService(func(*config.Config, *api.State) {}), Options{})
	w.Tap("Connect an app")
	w.wait("Make new keys")
	if w.shows("signed in now") {
		t.Error("the page counts the apps, and this Hub did not")
	}
	w.press("Make new keys")
	w.wait("Apps that signed in with the approval page stay signed in.")
	if w.shows("You must give every app") {
		t.Error("the question asks for more than is necessary")
	}
}

func TestAnUnreadableProfileMakesNoPromises(t *testing.T) {
	s := newService(func(*config.Config, *api.State) {})
	s.state.Profiles = append(s.state.Profiles, api.Profile{Name: "work", Write: true, Unreadable: true})
	s.state.Profiles[0].Write, s.state.Profiles[0].Folders = true, []api.Folder{{Alias: "shop", Path: "/shop", Saved: "/shop"}}
	w := openWindow(t, s, Options{})
	w.wait("The settings file of this profile cannot be read.")
	if w.shows("Apps can only read here.") || w.shows("No folder yet.") {
		t.Fatal("the page describes a profile that it cannot read")
	}
}

// takenClipboard is a clipboard that another program holds.
type takenClipboard struct{ platform.MemoryClipboard }

func (*takenClipboard) Write(string) {}

func TestATakenClipboardIsNotCalledCopied(t *testing.T) {
	w := openWindow(t, newService(func(_ *config.Config, st *api.State) { st.MCPURL = "http://127.0.0.1:3847/mcp" }), Options{})
	w.SetClipboard(&takenClipboard{})
	w.press("Copy the address")
	w.wait("Not copied")
}

func TestARelayThatIsNotCompleteDoesNotOpen(t *testing.T) {
	w := openWindow(t, newService(func(cfg *config.Config, st *api.State) {
		cfg.Tunnel.Provider, cfg.Relay.URL, st.Phase = "relay", "https://relay.example.com", api.PhaseRunning
	}), Options{})
	w.wait("The relay server will not connect")
	if w.shows("The Hub opens the outside connection.") {
		t.Fatal("the page says at the same time that the connection opens")
	}
}

func TestAnAdviceGoesAfterThePersonFollowedIt(t *testing.T) {
	const advice = "Keep at least one way to connect turned on."
	w := openWindow(t, newService(func(cfg *config.Config, _ *api.State) {
		_ = settings.Apply(cfg, map[string]json.RawMessage{"auth.bearerEnabled": json.RawMessage("false"), "auth.oauthEnabled": json.RawMessage("false")})
	}), Options{})
	w.Tap("Connect an app")
	w.flip("Private link")
	w.wait(advice)
	w.flip("Access key")
	w.wait("Saved")
	if w.shows(advice) {
		t.Fatal("the advice is still there")
	}
}

func TestEachProfileKeepsWhatThePersonTyped(t *testing.T) {
	s := newService(func(*config.Config, *api.State) {})
	s.state.Profiles = append(s.state.Profiles, api.Profile{Name: "work"})
	s.hold = make(chan struct{})
	w := openWindow(t, s, Options{})
	w.Tap("Folders")
	w.flip("Open at every start")
	w.write("Name for the apps (optional)", "shop")
	w.Tap("Remote access")
	w.write("Port number", "4001")
	w.write("Your own web address", "https://my.example.com")
	w.press("Save") // the last one, which is of the address
	w.choose("work")
	w.until(func() bool { return w.field("Port number") == "3847" }, "the other profile does not show its own port")
	close(s.hold)
	w.want(s, `save default {"publicUrl":"https://my.example.com"} []`)
	w.wait("Saved")
	w.Tap("Folders")
	if w.shows("Name for the apps (optional)") {
		t.Fatal("the choice for a folder of the first profile is still there")
	}
	w.flip("Open at every start")
	if got := w.field("Name for the apps (optional)"); got != "" {
		t.Fatalf("the folder of the other profile gets the name %q", got)
	}
	w.choose("default")
	w.Tap("Remote access")
	w.until(func() bool { return w.field("Port number") == "4001" }, "the port that the person typed is gone")
	buttons := 0
	for _, n := range w.Semantics().All() {
		if n.Role == ggui.RoleButton && n.Name == "Save" {
			buttons++
		}
	}
	if buttons != 1 {
		t.Fatalf("%d fields wait for a save, want only the port", buttons)
	}
}

func TestASavedFolderCanAlwaysLeaveTheList(t *testing.T) {
	for _, source := range []api.Source{api.SourceSaved, api.SourceOther, api.SourceMine} {
		s := newService(func(cfg *config.Config, st *api.State) {
			cfg.Roots, st.Phase = []string{"/shop"}, api.PhaseRunning
			st.Folders = []api.Folder{{MountID: "5", Alias: "shop", Path: "/shop", Saved: "/shop", Source: source}}
		})
		w := openWindow(t, s, Options{})
		w.Tap("Folders")
		w.press("Take off the list: shop")
		w.want(s, `save default {"roots":[]} []`)
	}
}

// A small Linux desktop can have no program that shows a folder dialog.
func TestADesktopWithoutAFolderDialogListsTheFolders(t *testing.T) {
	s := slowDirs{service: newService(func(*config.Config, *api.State) {})}
	w := openWindow(t, s, Options{})
	w.SetDialogs(&platform.StubFilePicker{Err: platform.ErrUnsupported})
	w.Tap("Folders")
	w.press("Add a folder")
	w.wait("Folder path")
}

func TestPortalOffDoesNotDenyTheOwnAddress(t *testing.T) {
	s := newService(func(cfg *config.Config, _ *api.State) {
		cfg.Tunnel.Provider, cfg.PublicURL = "portal", "https://my.example.com"
	})
	w := openWindow(t, s, Options{})
	w.press("Turn off Portal")
	w.press("Turn off Portal")
	w.wait("Portal is off")
	w.wait("Apps can no longer connect through Portal.")
}

// changingKeys gives other keys after each change.
type changingKeys struct{ *service }

func (s changingKeys) Secrets(context.Context, string) (api.Secrets, error) {
	return api.Secrets{BearerKey: fmt.Sprintf("key %d", len(s.asked()))}, nil
}

func TestAShownKeyIsNeverAnOldOne(t *testing.T) {
	s := changingKeys{newService(func(_ *config.Config, st *api.State) { st.SignIn.Bearer = true })}
	w := openWindow(t, s, Options{})
	w.Tap("Connect an app")
	w.press("Show: Access key value")
	w.wait("key 0")
	w.write("Your own fixed key", "0123456789abcdef0123456789abcdef")
	w.press("Save")
	w.wait("Saved")
	if w.shows("key 0") {
		t.Fatal("the page still shows the key from before the change")
	}
	w.press("Show: Access key value")
	w.wait("key 1")
}

// Some browsers let a page copy only after the person allowed it.
func TestARefusedCopyIsNotCalledCopied(t *testing.T) {
	var refuse error
	var copied string
	w := openWindow(t, newService(func(_ *config.Config, st *api.State) { st.MCPURL = "http://127.0.0.1:3847/mcp" }), Options{
		Web:  true,
		Copy: func(text string) error { copied = text; return refuse },
	})
	w.press("Copy the address")
	w.wait("Copied")
	if copied != "http://127.0.0.1:3847/mcp" {
		t.Fatalf("copied %q", copied)
	}
	w.Advance(20 * time.Second)
	refuse = errors.New("NotAllowedError")
	w.press("Copy the address")
	w.wait("Allow this page to use the clipboard")
	if w.shows("Copied") {
		t.Fatal("the page says that it copied the address")
	}
}

func TestPortalStaysChosenIfTheHubDoesNotStart(t *testing.T) {
	s := newService(func(*config.Config, *api.State) {})
	s.fail["restart"] = &api.Error{Code: api.CodeHubStartFailed, Message: "the disk is full"}
	w := openWindow(t, s, Options{})
	w.press("Turn on Portal")
	w.press("Turn on Portal")
	w.wait("the disk is full")
	w.wait("Turn off Portal")
}

func TestClosingTheWindowAsksForEveryProfile(t *testing.T) {
	owned := []api.Owned{{Profile: "default", Folders: []string{`C:\work\shop`}}, {Profile: "work", Folders: []string{"/home/blog"}, Hub: true}}
	closed := 0
	opened := func() (*service, window) {
		s := newService(func(*config.Config, *api.State) {})
		closed = 0
		return s, openWindow(t, s, Options{Owned: func() []api.Owned { return owned }, Quit: func() { closed++ }})
	}

	s, w := opened()
	if w.RequestClose() {
		t.Fatal("the window closed without a question")
	}
	w.wait("Profile default: these folders close: shop")
	w.wait("Profile work: these folders close: blog")
	w.press("Cancel")
	if closed != 0 {
		t.Fatal("Cancel closed the window")
	}
	w.RequestClose()
	w.press("Stop the Hub and close")
	w.want(s, "stop work") // the Hub of the other profile is not from this program
	w.until(func() bool { return closed == 1 }, "the window did not close")

	s, w = opened()
	w.RequestClose()
	w.press("Close, keep the Hub running")
	w.want(s)
	w.until(func() bool { return closed == 1 }, "the window did not close")

	s, w = opened()
	s.fail["stop"] = &api.Error{Code: api.CodeInternal, Message: "the hub did not stop in time"}
	w.RequestClose()
	w.press("Stop the Hub and close")
	w.wait("the hub did not stop in time")
	if closed != 0 {
		t.Fatal("the window closed after a failed stop")
	}

	owned = owned[:1]
	_, w = opened()
	w.RequestClose()
	w.wait("Close this window?")
	if w.shows("Stop the Hub and close") || w.shows("Close, keep the Hub running") {
		t.Fatal("decides about a Hub that this program did not start")
	}
	w.wait("Profile default: its Hub keeps running")
	for text, o := range map[string]api.Owned{
		"Profile default: its Hub stops too, unless a terminal uses it":                                                       {Ends: true},
		"Profile default: this program cannot tell whether its Hub stops too. The Hub is an older version or does not answer": {Unsure: true},
	} {
		w.press("Cancel")
		owned[0].Ends, owned[0].Unsure = o.Ends, o.Unsure
		w.RequestClose()
		w.wait(text)
		if w.shows("its Hub keeps running") {
			t.Fatalf("says that the Hub of %+v stays", owned[0])
		}
	}
	owned = nil
	if _, w = opened(); !w.RequestClose() {
		t.Fatal("asked although nothing ends")
	}
}

func TestARelayThatCannotConnectSaysWhatIsMissing(t *testing.T) {
	const warning = "The relay server will not connect"
	for _, c := range []struct{ url, token, missing string }{
		{"https://relay.example.com", "", "Still missing: Relay server password"},
		{"", "secret-token", "Still missing: Relay server address"},
		{"https://relay.example.com", "secret-token", ""},
	} {
		s := newService(func(cfg *config.Config, _ *api.State) {
			cfg.Tunnel.Provider, cfg.Relay.URL, cfg.Relay.Token = "relay", c.url, c.token
		})
		w := openWindow(t, s, Options{})
		if c.missing != "" {
			w.wait(warning)
			w.wait(c.missing)
		} else if w.shows(warning) {
			t.Errorf("%+v: warns although nothing is missing", c)
		}
	}
}

// slowDirs answers for the home folder only when the test says so.
type slowDirs struct {
	*service
	home chan struct{}
}

func (s slowDirs) ListDirs(_ context.Context, path string) (api.DirList, error) {
	if path == "/home/me" {
		<-s.home
	}
	if path == "/gone" {
		return api.DirList{}, &api.Error{Code: api.CodeFolderMissing}
	}
	return api.DirList{Path: path, Parent: "/", Dirs: []api.DirEntry{{Name: "in " + path, Path: path + "/sub"}}}, nil
}

func TestALateFolderListDoesNotReplaceTheChosenOne(t *testing.T) {
	s := slowDirs{newService(func(_ *config.Config, st *api.State) { st.HomeDir = "/home/me" }), make(chan struct{})}
	w := openWindow(t, s, Options{Web: true})
	w.Tap("Folders")
	w.press("Add a folder")
	w.Settle(time.Second)
	field := w.find(ggui.RoleTextField, "Folder path")
	w.Click(field.Rect.Center())
	w.Text("/work/shop")
	w.Key("enter")
	w.wait("in /work/shop")
	close(s.home)
	time.Sleep(100 * time.Millisecond) // the late answer arrives
	w.Settle(time.Second)
	if field, _ = w.FindSemantics(ggui.RoleTextField, "Folder path"); field.Value != "/work/shop" || w.shows("in /home/me") {
		t.Fatalf("the window shows %q", field.Value)
	}
	w.press("Choose this folder")
	w.want(s.service, `save default {"roots":["/work/shop"]} []`, "start default")
}

// A link stands below the name of its section, and the content of the section beside it.
func TestALinkEndsBeforeTheNextColumn(t *testing.T) {
	for _, lang := range []string{"en", "ko"} {
		s := newService(func(_ *config.Config, st *api.State) { st.Language = lang })
		w := window{ggui.ProbeBuilder(ggui.WithHost(func(h ggui.Host) ggui.Widget {
			sans, _ := plex.Fonts(plex.Read)
			ggui.SetDefaultFont(sans)
			return Build(h, s, Options{Lang: lang})
		}), ggui.Sz(1180, 1800)), t}
		t.Cleanup(w.Close)
		w.wait("1. ")
		var links []string
		for _, n := range w.Semantics().All() {
			if n.Role == ggui.RoleButton && n.Full.Origin.X == sideWidth+44 && n.Full.Origin.Y > 420 {
				links = append(links, n.Name)
			}
		}
		if len(links) != 4 {
			t.Errorf("the links are %q", links)
		}
		w.Resize(ggui.Sz(500, 1800)) // one column, in which a link is as wide as its text
		w.Settle(time.Second)
		for _, name := range links {
			if n, _ := w.FindSemantics(ggui.RoleButton, name); n.Full.Size.W > nameWidth || n.Full.Size.W == 0 {
				t.Errorf("%q is %.0f wide, and its column %d", name, n.Full.Size.W, nameWidth)
			}
		}
	}
}

// The service knows if a folder holds the private files, and asks for each way to open it.
func TestTheWholePersonalFolderNeedsAnAnswer(t *testing.T) {
	for name, calls := range map[string][3]string{
		"at every start": {"save", `save default {"roots":["/home"]} []`, `save default {"roots":["/home"]} [home]`},
		"for now":        {"attach", `attach default /home as "" []`, `attach default /home as "" [home]`},
	} {
		t.Run(name, func(t *testing.T) {
			s := newService(func(_ *config.Config, st *api.State) { st.Phase = api.PhaseRunning })
			s.fail[calls[0]] = &api.Error{Code: api.CodeConfirmationRequired, Risks: []settings.Risk{settings.RiskHome}}
			w := openWindow(t, s, Options{})
			w.SetDialogs(&platform.StubFilePicker{Paths: []string{"/home"}})
			w.Tap("Folders")
			if name == "for now" {
				w.flip("Open at every start")
			}
			w.press("Add a folder")
			w.wait("Share your whole personal folder?")
			w.want(s, calls[1])
			delete(s.fail, calls[0])
			w.press("Share everything")
			w.want(s, calls[1], calls[2])
		})
	}
}

// The end of a path says which project it is, so a card shows all of it.
func TestALongPathIsNotCut(t *testing.T) {
	const windows = `C:\Users\somebody\source\repositories\customers\a-customer-with-a-long-name\web\applications\shop-api`
	for _, path := range []string{windows, strings.ReplaceAll(windows, `\`, "/")} {
		w := openWindow(t, newService(func(_ *config.Config, st *api.State) {
			st.Folders = []api.Folder{{Alias: "shop-api", Path: path, Saved: path, Source: api.SourceSaved}}
		}), Options{})
		var last *inspect.Frame
		w.OnInspect(func(f *inspect.Frame) { last = f })
		for _, page := range []string{"Home", "Folders"} {
			for _, width := range []float64{1080, 380} {
				w.Resize(ggui.Sz(1080, 1400))
				w.Tap(page)
				w.Resize(ggui.Sz(width, 1400))
				w.Settle(time.Second)
				w.Frame()
				found := false
				for _, n := range last.Nodes {
					if text, ok := n.Instance.(*widget.TextWidget); ok && strings.HasSuffix(text.String(), "shop-api") && text.String() != "shop-api" {
						found = true
						if text.Truncated() {
							t.Errorf("%s, %v wide: %s is cut", page, width, path)
						}
					}
				}
				if !found {
					t.Errorf("%s, %v wide: no path", page, width)
				}
			}
		}
	}
}

func TestATypedFolderIsTheChosenOne(t *testing.T) {
	s := slowDirs{newService(func(_ *config.Config, st *api.State) { st.HomeDir = "/home/me" }), make(chan struct{})}
	close(s.home)
	w := openWindow(t, s, Options{Web: true})
	w.Tap("Folders")
	w.press("Add a folder")
	w.wait("in /home/me")
	w.Text("/gone") // replaces the home folder, as a paste does
	w.press("Choose this folder")
	w.wait("This folder does not exist, or you may not read it. Check the path.")
	if calls := s.asked(); len(calls) != 0 {
		t.Fatalf("a folder that does not exist leads to %q", calls)
	}
	field := w.find(ggui.RoleTextField, "Folder path")
	if field.Value != "/gone" {
		t.Fatalf("the field holds %q", field.Value)
	}
	w.Click(field.Rect.Center())
	w.Key("cmd+a")
	w.Text("/work/shop")
	w.press("Choose this folder")
	w.want(s.service, `save default {"roots":["/work/shop"]} []`, "start default")
}

func TestANewFolderAlsoStartsAStoppedHub(t *testing.T) {
	s := newService(func(*config.Config, *api.State) {})
	s.fail["start"] = &api.Error{Code: api.CodePortInUse, Message: "port 3847 is in use"}
	w := openWindow(t, s, Options{})
	picker := &platform.StubFilePicker{Paths: []string{"/work/shop"}}
	w.SetDialogs(picker)
	w.Tap("Folders")
	w.press("Add a folder")
	w.wait("port 3847 is in use") // the reason, and the folder is still in the list
	w.wait("Saved")
	w.want(s, `save default {"roots":["/work/shop"]} []`, "start default")

	delete(s.fail, "start")
	picker.Paths = []string{"/work/blog"}
	w.press("Add a folder")
	w.wait("The Hub is running")
	picker.Paths = []string{"/work/wiki"}
	w.press("Add a folder")
	w.want(s, `save default {"roots":["/work/shop"]} []`, "start default",
		`save default {"roots":["/work/shop","/work/blog"]} []`, "start default",
		`save default {"roots":["/work/shop","/work/blog","/work/wiki"]} []`) // it runs already
}

// slowCheck finds a problem on this computer after a while.
type slowCheck struct {
	*service
	answer chan api.Doctor
}

func (s slowCheck) Doctor(context.Context, string) (api.Doctor, error) { return <-s.answer, nil }

func TestTheCheckNamesThePortalProgram(t *testing.T) {
	for _, c := range []struct {
		check api.Check
		want  []string
	}{
		{api.Check{Name: "portal_program", OK: true, Optional: true, Detail: "v2.9.0"}, []string{"Portal program", "OK", "v2.9.0"}},
		{api.Check{Name: "portal_program", Optional: true}, []string{"Portal program", "Not downloaded yet", "The Hub downloads it when it opens the outside connection."}},
	} {
		s := slowCheck{newService(func(*config.Config, *api.State) {}), make(chan api.Doctor, 1)}
		s.answer <- api.Doctor{Healthy: true, Checks: []api.Check{c.check}}
		w := openWindow(t, s, Options{})
		w.Tap("Health")
		w.press("Check now")
		for _, text := range c.want {
			w.wait(text)
		}
	}
}

func TestARunningCheckIsNotTakenForItsEarlierResult(t *testing.T) {
	s := slowCheck{newService(func(*config.Config, *api.State) {}), make(chan api.Doctor)}
	w := openWindow(t, s, Options{})
	w.Tap("Health")
	const healthy, broken = "Everything that WebJjonku needs is here", "Something needs your attention"
	for _, res := range []api.Doctor{
		{Healthy: true, Checks: []api.Check{{Name: "git", OK: true}}}, {Checks: []api.Check{{Name: "git"}}},
	} {
		w.press("Check now")
		w.wait("One moment")
		if w.shows(healthy) || w.shows(broken) {
			t.Fatal("the window shows a result while the check runs")
		}
		s.answer <- res
		w.wait(map[bool]string{true: healthy, false: broken}[res.Healthy])
	}
}

// slowProfile answers late for the profile "default".
type slowProfile struct {
	*service
	late chan struct{}
}

func (s slowProfile) wait(profile string) {
	if profile == "default" {
		<-s.late
	}
}

func (s slowProfile) Doctor(_ context.Context, profile string) (api.Doctor, error) {
	s.wait(profile)
	return api.Doctor{Healthy: true, Checks: []api.Check{{Name: "config", OK: true, Detail: "check of " + profile}}}, nil
}

func (s slowProfile) Failures(_ context.Context, profile, _ string) ([]api.Failure, error) {
	s.wait(profile)
	return []api.Failure{{Message: "problem of " + profile}}, nil
}

func (s slowProfile) Secrets(_ context.Context, profile string) (api.Secrets, error) {
	s.wait(profile)
	return api.Secrets{BearerKey: "key of " + profile}, nil
}

func TestALateAnswerDoesNotAppearInAnotherProfile(t *testing.T) {
	for _, tc := range []struct{ page, button, answer string }{
		{"Health", "Check now", "check of "}, {"Health", "Show recorded problems", "problem of "},
		{"Connect an app", "Show: Access key value", "key of "},
	} {
		t.Run(tc.button, func(t *testing.T) {
			s := slowProfile{newService(func(_ *config.Config, st *api.State) { st.SignIn.Bearer = true }), make(chan struct{})}
			s.state.Profiles = append(s.state.Profiles, api.Profile{Name: "work"})
			w := openWindow(t, s, Options{})
			w.Tap(tc.page)
			w.press(tc.button)
			w.choose("work")
			w.until(func() bool { return w.shows(tc.button) }, "the page of the other profile does not open")
			close(s.late)
			time.Sleep(100 * time.Millisecond) // the late answer arrives
			w.Settle(time.Second)
			if w.shows(tc.answer + "default") {
				t.Fatal("the answer for the other profile is on the page")
			}
			w.press(tc.button)
			w.wait(tc.answer + "work")
		})
	}
}

// A message stays for some seconds, and an answer can come late. The person can look at
// another profile then.
func TestAMessageActsOnItsOwnProfile(t *testing.T) {
	for name, tc := range map[string]struct {
		begin func(*service, window) // in the profile "default"
		press string                 // in the profile "work"
		calls []string
	}{
		"undo": {func(_ *service, w window) {
			w.Tap("Permissions")
			w.flip("Change files")
			w.wait("Undo")
		}, "Undo", []string{`save default {"allowWrite":false} []`, "undo default 7"}},
		"another port": {func(s *service, w window) {
			s.fail["start"] = &api.Error{Code: api.CodePortInUse, Suggestion: "4000"}
			w.press("Start the Hub")
			w.wait("Use port 4000")
		}, "Use port 4000", []string{"start default", `save default {"port":4000} []`}},
		"open again": {func(_ *service, w window) {
			w.Tap("Folders")
			w.press("Close: shop-2")
			w.wait("Open again")
		}, "Open again", []string{"detach default 5", `attach default /shop as "shop-2" []`}},
		"a late question": {func(s *service, w window) {
			s.fail["save"] = &api.Error{Code: api.CodeConfirmationRequired, Risks: []settings.Risk{settings.RiskWrite}}
			s.hold = make(chan struct{})
			w.Tap("Permissions")
			w.flip("Change files")
			w.want(s, `save default {"allowWrite":false} []`)
		}, "Yes, change it", []string{`save default {"allowWrite":false} []`, `save default {"allowWrite":false} [write]`}},
		"a late start": {func(s *service, w window) {
			s.hold = make(chan struct{})
			w.SetDialogs(&platform.StubFilePicker{Paths: []string{"/blog"}})
			w.Tap("Folders")
			w.press("Add a folder")
			w.want(s, `save default {"roots":["/blog"]} []`)
		}, "", []string{`save default {"roots":["/blog"]} []`, "start default"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newService(func(_ *config.Config, st *api.State) {
				st.Folders = []api.Folder{{MountID: "5", Alias: "shop-2", Path: "/shop", Source: api.SourceMine}}
			})
			s.state.Profiles = append(s.state.Profiles, api.Profile{Name: "work"})
			w := openWindow(t, s, Options{})
			tc.begin(s, w)
			w.choose("work")
			if s.hold != nil {
				close(s.hold)
			}
			if tc.press != "" {
				w.wait(tc.press)
				if name == "a late question" {
					w.wait("Profile default")
				}
				clear(s.fail)
				w.press(tc.press)
			}
			w.want(s, tc.calls...)
		})
	}
}

func TestTwoQuickEditsOfAListBothCount(t *testing.T) {
	const id = "git.allowedGitEmails"
	s := newService(func(cfg *config.Config, _ *api.State) {
		cfg.Git.AllowedGitEmails = []string{"a@example.com", "b@example.com", "c@example.com"}
	})
	s.hold = make(chan struct{})
	w := openWindow(t, s, Options{})
	w.Tap("Permissions")
	w.press("Remove: a@example.com")
	w.press("Remove: b@example.com")
	w.write("Emails that may commit", "d@example.com")
	w.press("Add: Emails that may commit")
	w.press("Add: Emails that may commit") // a double click
	close(s.hold)
	w.until(func() bool {
		return len(s.asked()) == 4 && !w.shows("Remove: b@example.com") && w.shows("Remove: d@example.com")
	}, "the list is not up to date")
	if list := s.value(id); list != `["c@example.com","d@example.com"]` {
		t.Fatalf("the list is %s after %q", list, s.asked())
	}
}

func TestATextThatIsNotSavedStays(t *testing.T) {
	s := newService(func(cfg *config.Config, _ *api.State) { cfg.Git.AllowedGitEmails = []string{"old@example.com"} })
	w := openWindow(t, s, Options{})
	w.Tap("Permissions")
	w.write("Emails that may commit", "me@example.com")
	w.press("Remove: old@example.com")
	w.wait("Saved")
	if got := w.field("Emails that may commit"); got != "me@example.com" {
		t.Errorf("the field of the list holds %q after another email left it", got)
	}

	s.hold = make(chan struct{})
	w.Tap("Remote access")
	w.write("Port number", "4001")
	w.press("Save")
	w.write("Port number", "4002") // before the first save ends
	close(s.hold)
	w.until(func() bool { return s.value("port") == "4001" }, "the port is not saved")
	w.Settle(time.Second)
	if got := w.field("Port number"); got != "4002" {
		t.Errorf("the field holds %q, and the person typed 4002", got)
	}
}

func TestARefusedFolderSaysWhy(t *testing.T) {
	s := newService(func(*config.Config, *api.State) {})
	s.fail["save"] = &api.Error{Code: api.CodeFolderMissing, Field: settings.Roots, Message: "/root/shop: permission denied"}
	w := openWindow(t, s, Options{})
	w.SetDialogs(&platform.StubFilePicker{Paths: []string{"/root/shop"}})
	w.Tap("Folders")
	w.press("Add a folder")
	w.wait("/root/shop: permission denied")
}

func TestANameIsForTheNewFolderOnly(t *testing.T) {
	s := newService(func(_ *config.Config, st *api.State) {
		st.Phase = api.PhaseRunning
		st.Folders = []api.Folder{{Alias: "shop", Path: "/shop", Saved: "/shop", Source: api.SourceSaved}}
	})
	w := openWindow(t, s, Options{})
	w.SetDialogs(&platform.StubFilePicker{Paths: []string{"/blog"}})
	w.Tap("Folders")
	w.flip("Open at every start")
	w.write("Name for the apps (optional)", "my-blog")
	w.press("Open now: shop")
	w.want(s, `attach default /shop as "" []`)
	w.press("Add a folder")
	w.want(s, `attach default /shop as "" []`, `attach default /blog as "my-blog" []`)
}

func TestPortalAlsoTurnsOffBesideAnOwnAddress(t *testing.T) {
	for provider, shown := range map[string]string{"portal": "Turn off Portal", "off": ""} {
		w := openWindow(t, newService(func(cfg *config.Config, _ *api.State) {
			cfg.Tunnel.Provider, cfg.PublicURL = provider, "https://my.example.com"
		}), Options{})
		if w.shows("Turn off Portal") != (shown != "") || w.shows("Turn on Portal") {
			t.Errorf("%s: a wrong button for Portal", provider)
		}
	}
}

// slowKind answers for all kinds of problems only when the test says so.
type slowKind struct {
	*service
	all chan struct{}
}

func (s slowKind) Failures(_ context.Context, _, class string) ([]api.Failure, error) {
	if class == "" {
		<-s.all
	}
	return []api.Failure{{Message: "problem of kind " + class}}, nil
}

func TestALateListOfProblemsDoesNotReplaceTheChosenKind(t *testing.T) {
	s := slowKind{newService(func(*config.Config, *api.State) {}), make(chan struct{})}
	w := openWindow(t, s, Options{})
	w.Tap("Health")
	w.press("Show recorded problems")
	kind := w.find(ggui.RoleSelect, "Kind of problem")
	w.Click(kind.Rect.Center())
	w.Settle(time.Second)
	option := w.find(ggui.RoleOption, "Sign-in")
	w.Click(option.Rect.Center())
	w.wait("problem of kind auth")
	close(s.all)
	time.Sleep(100 * time.Millisecond) // the late answer arrives
	w.Settle(time.Second)
	if !w.shows("problem of kind auth") {
		t.Fatal("the list of all kinds replaced the chosen one")
	}
}

func TestASecondCloseDoesNotAskAgain(t *testing.T) {
	w := openWindow(t, newService(func(*config.Config, *api.State) {}), Options{
		Owned: func() []api.Owned { return []api.Owned{{Profile: "default", Hub: true}} }, Quit: func() {},
	})
	w.RequestClose()
	w.RequestClose()
	w.press("Cancel")
	if w.shows("Close this window?") {
		t.Fatal("one more question is behind the first one")
	}
	if w.RequestClose() {
		t.Fatal("the window closed without a question")
	}
	w.wait("Close this window?")
}

func TestAnotherConnectionSaysWhatItDrops(t *testing.T) {
	const address, note = "https://relay.example.com", "what you typed for the relay server is not saved"
	s := newService(func(*config.Config, *api.State) {})
	s.fail["save"] = &api.Error{Code: api.CodeConfirmationRequired, Risks: []settings.Risk{settings.RiskPortal}}
	w := openWindow(t, s, Options{})
	w.Tap("Remote access")
	w.pick("The internet, through my relay server")
	w.write("Relay server address", address)
	w.pick("The internet, through a Portal server")
	w.press("Save")
	w.press("Cancel")
	if got := w.field("Relay server address"); got != address {
		t.Errorf("the address is %q after the person canceled", got)
	}
	clear(s.fail)
	w.press("Save")
	w.wait(note)
	if w.shows("Relay server address") {
		t.Error("the field of the relay server is still there")
	}
}

func TestButtonsOfAFolderWaitForTheHub(t *testing.T) {
	s := newService(func(_ *config.Config, st *api.State) {
		st.Phase = api.PhaseRunning
		st.Folders = []api.Folder{{Alias: "shop", Path: "/shop", Source: api.SourceMine}, {Alias: "blog", Path: "/blog", Saved: "/blog", Source: api.SourceSaved}}
	})
	s.state.Phase = api.PhaseOffline
	s.hold = make(chan struct{})
	w := openWindow(t, s, Options{})
	w.press("Start the Hub")
	s.mu.Lock()
	s.state.Phase = api.PhaseRunning // Open now is there only then
	s.mu.Unlock()
	w.Tap("Folders")
	for _, name := range []string{"Open now: blog", "Take off the list: blog", "Open at every start: shop", "Close: shop"} {
		w.wait(name)
		if button, _ := w.FindSemantics(ggui.RoleButton, name); !button.Disabled {
			t.Errorf("%s does nothing now, and the page does not show it", name)
		}
	}
	close(s.hold)
	w.press("Open now: blog")
	w.want(s, "start default", `attach default /blog as "" []`)
}

func TestAHubThatDoesNotAnswerIsNamed(t *testing.T) {
	w := openWindow(t, newService(func(_ *config.Config, st *api.State) { st.NoAnswer, st.PID = "i/o timeout", 4711 }), Options{})
	w.wait("The Hub does not answer")
	w.wait("Details: i/o timeout")
	w.Tap("Health")
	w.wait("Process number of the Hub")
	w.find(ggui.RoleText, "4711")
}

// unreadable is a service that can read only the profile default.
type unreadable struct{ *service }

func (s unreadable) State(ctx context.Context, profile string) (api.State, error) {
	if profile != "default" {
		return api.State{}, errors.New("the server ended")
	}
	return s.service.State(ctx, profile)
}

func TestAProfileThatCannotOpenSaysWhy(t *testing.T) {
	s := newService(func(*config.Config, *api.State) {})
	s.state.Profiles = append(s.state.Profiles, api.Profile{Name: "work"})
	w := openWindow(t, unreadable{s}, Options{})
	w.choose("work")
	w.wait("One moment")
	w.wait("No connection to the control program")
	w.wait("the server ended")
}

func TestASearchDoesNotHideTheMessages(t *testing.T) {
	w := openWindow(t, newService(func(_ *config.Config, st *api.State) { st.NoAnswer = "i/o timeout" }), Options{})
	for query, answer := range map[string]string{"portal": "Search results", "qqq": "Nothing found"} {
		w.write("Search settings", query)
		w.wait(answer)
		if !w.shows("The Hub does not answer") {
			t.Errorf("%q hides that the Hub does not answer", answer)
		}
	}
}

// The page list still marks the page from before the search. It must lead back there too.
func TestThePageListLeavesTheSearch(t *testing.T) {
	w := openWindow(t, newService(func(*config.Config, *api.State) {}), Options{})
	leaves := func(page string, tap func()) {
		t.Helper()
		w.write("Search settings", "port")
		w.wait("Search results")
		tap()
		w.until(func() bool { return !w.shows("Search results") }, "%s does not leave the search", page)
	}
	for _, page := range []string{"Home", "Health", "Health"} {
		leaves(page, func() { w.Tap(page) })
	}
	w.Resize(ggui.Sz(500, 1400)) // the list is a menu here
	w.Settle(time.Second)
	leaves("Health in the menu", func() {
		w.Click(w.find(ggui.RoleSelect, "Pages").Rect.Center())
		w.Settle(time.Second)
		w.Click(w.find(ggui.RoleOption, "Health").Rect.Center())
	})
}

// A button in a message has no way to wait, so it says why nothing happens.
func TestAMessageButtonDuringAnotherStepSaysSo(t *testing.T) {
	s := newService(func(_ *config.Config, st *api.State) {
		st.Folders = []api.Folder{{MountID: "5", Alias: "shop", Path: "/shop", Source: api.SourceMine}}
	})
	s.hold = make(chan struct{})
	defer close(s.hold)
	w := openWindow(t, s, Options{})
	w.Tap("Folders")
	w.press("Close: shop")
	w.wait("Open again")
	w.Tap("Home")
	w.press("Start the Hub")
	w.press("Open again")
	w.wait("Another step still runs. Try again when it ends.")
	w.want(s, "detach default 5", "start default")
}

func TestTheKoreanButtonOpensAFolderNow(t *testing.T) {
	w := window{ggui.ProbeBuilder(ggui.WithHost(func(h ggui.Host) ggui.Widget {
		return Build(h, newService(func(_ *config.Config, st *api.State) {
			st.Phase = api.PhaseRunning
			st.Folders = []api.Folder{{Alias: "shop", Path: "/shop", Saved: "/shop", Source: api.SourceSaved}}
		}), Options{Lang: "ko"})
	}), ggui.Sz(1000, 1400)), t}
	t.Cleanup(w.Close)
	w.wait("1. Hub")
	w.Tap("폴더")
	w.wait("지금 열기: shop")
}
