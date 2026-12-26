package scoreboard

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"gosuda.org/webjjonku/gui/internal/catalog"
	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/settings"
)

// file is config.json as it is on the disk.
func (x *panel) file() string {
	x.t.Helper()
	data, err := os.ReadFile(filepath.Join(x.dir, config.ConfigFileName))
	if err != nil {
		x.t.Fatal(err)
	}
	return string(data)
}

// cancels makes a risky change, reads the question, and answers with Cancel.
func (x *panel) cancels(change func(), risks ...settings.Risk) {
	x.t.Helper()
	before := x.file()
	change()
	for _, risk := range risks {
		_, consequence := catalog.Risk(risk)
		x.waitFor(x.text(consequence))
	}
	x.press(x.text("Cancel"))
	x.until("end of the question", func() bool { _, open := x.find(ggui.RoleButton, x.text("Cancel")); return !open })
	if x.shows(x.text("Saved")) || x.file() != before {
		x.t.Errorf("Cancel changed the settings from %s\nto %s", before, x.file())
	}
}

// startWith starts the Hub as a terminal does, with options for this run only.
func (x *panel) startWith(args ...string) {
	x.t.Helper()
	program, err := hubProgram()
	if err != nil {
		x.t.Fatal(err)
	}
	if _, _, err := hub.StartDetached(x.t.Context(), x.dir, hub.SpawnHubOptions{
		BinaryPath: program, ConfigDir: x.dir, Profile: hub.DefaultProfile, ExtraArgs: append([]string{"--keep-hub"}, args...),
	}); err != nil {
		x.t.Fatal(err)
	}
	x.waitFor(x.text("Apps can connect now."))
}

func (x *panel) pid() float64 { x.t.Helper(); return hubStatus(x.t, x.dir)["pid"].(float64) }

// riskyControls has one line for each control that opens access.
var riskyControls = map[string]struct {
	risk   settings.Risk
	config func(*config.Config)
	change func(*panel)
}{
	"allowWrite":               {settings.RiskWrite, func(c *config.Config) { c.AllowWrite = false }, turn("allowWrite", true)},
	"allowShell":               {settings.RiskShell, func(c *config.Config) { c.AllowShell = false }, turn("allowShell", true)},
	"git.allowPush":            {settings.RiskPush, func(c *config.Config) { c.Git.AllowPush = false }, turn("git.allowPush", true)},
	"shieldSecrets":            {settings.RiskSecrets, nil, turn("shieldSecrets", false)},
	"forceReadOnlyAnnotations": {settings.RiskReadOnly, func(c *config.Config) { c.ForceReadOnlyAnnotations = false }, turn("forceReadOnlyAnnotations", true)},
	"trustProxy":               {settings.RiskProxy, nil, turn("trustProxy", true)},
	"tunnel.provider=portal":   {settings.RiskPortal, nil, func(x *panel) { x.enter(settings.TunnelProvider, "portal") }},
	"tunnel.provider=relay": {settings.RiskRelay, nil, func(x *panel) {
		x.reach(settings.TunnelProvider)
		x.click(ggui.RoleRadio, x.text(catalog.Choice(settings.TunnelProvider, "relay")))
		x.fill(x.label(settings.RelayURL), "https://relay.example.com")
		x.press(x.text("Save"))
	}},
	"relay.url alone": {settings.RiskRelay, nil, func(x *panel) {
		x.finds(settings.RelayURL, settings.RelayURL)
		x.fill(x.label(settings.RelayURL), "https://relay.example.com")
		x.p.Key("enter")
	}},
	"tunnel.portal.keyless": {settings.RiskKeyless, func(c *config.Config) { prepare(c, "tunnel.portal.keyless") }, turn("tunnel.portal.keyless", true)},
	"another keyless server": {settings.RiskKeyless, func(c *config.Config) {
		c.Tunnel.Portal.RelayURL, c.Tunnel.Portal.Keyless = "https://one.example.com", true
	}, func(x *panel) { x.enter("tunnel.portal.relayUrl", "https://two.example.com") }},
	"Turn on Portal": {settings.RiskPortal, nil, func(x *panel) { x.press(x.label(catalog.DoPortal)) }},
	"whole home folder": {settings.RiskHome, nil, func(x *panel) {
		home, err := os.UserHomeDir()
		if err != nil {
			x.t.Fatal(err)
		}
		x.reach(settings.Roots)
		x.pick(x.label(catalog.DoAttach), home)
	}},
}

func turn(id string, on bool) func(*panel) { return func(x *panel) { x.t.Helper(); x.enter(id, on) } }

func rowRisks(s *scorer) {
	for name, c := range riskyControls {
		s.check(name, func(t *testing.T) {
			x := open(t, setup{config: c.config})
			x.cancels(func() { c.change(x) }, c.risk)
			if running(x.dir) {
				t.Error("Cancel started the Hub")
			}
		})
	}
	for _, risk := range settings.AllRisks() {
		covered := false
		for _, c := range riskyControls {
			covered = covered || c.risk == risk
		}
		if !covered {
			s.check(string(risk), func(t *testing.T) { t.Error("no control for this risk is checked") })
		}
	}
	s.check("restart of a limited Hub", func(t *testing.T) {
		x := open(t, setup{})
		x.startWith("--read-only", "--no-shell", "--no-push")
		pid := x.pid()
		x.cancels(func() { x.press(x.label(catalog.DoRestart)) }, settings.RiskWrite, settings.RiskShell, settings.RiskPush)
		st, err := x.s.State(t.Context(), defaultProfile)
		if err != nil || x.pid() != pid || string(st.Values["allowWrite"]) != "false" {
			t.Errorf("Cancel did not leave the Hub alone: process %v, then %v, allowWrite %s (%v)", pid, x.pid(), st.Values["allowWrite"], err)
		}
	})
	s.check("options of one run", func(t *testing.T) {
		x := open(t, setup{})
		x.startWith("--no-secret-shield", "--trust-proxy")
		x.change("watchdogReminder")
		if x.disk("shieldSecrets") != true || x.disk("trustProxy") != false {
			t.Errorf("another change saved the options of this run: %s", x.file())
		}
		for id, risk := range map[string]settings.Risk{"shieldSecrets": settings.RiskSecrets, "trustProxy": settings.RiskProxy} {
			x.reach(id)
			x.p.Advance(10 * 1e9) // the message about the last save goes away
			x.cancels(func() { x.press(x.text("Keep this value: %s", x.label(id))) }, risk)
		}
	})
}

// refuses requires the advice of a setting at its control, and an unchanged file.
func (x *panel) refuses(id string, change func()) {
	x.t.Helper()
	before := x.file()
	change()
	role, name := x.target(id)
	x.advises(x.text(entry(x.t, id).Fix), role, name)
	if x.shows(x.text("Saved")) || x.file() != before {
		x.t.Errorf("a bad value is on the disk: %s", x.file())
	}
}

// advises requires a text next to a control, where a person sees it without a scroll. The
// reason can stand below it.
func (x *panel) advises(advice string, role ggui.Role, name string) {
	x.t.Helper()
	x.waitFor(advice)
	control, ok := x.find(role, name)
	near := slices.ContainsFunc(x.nodes(), func(n ggui.SemNode) bool {
		gap := max(n.Full.Origin.Y-control.Full.Origin.Y-control.Full.Size.H, control.Full.Origin.Y-n.Full.Origin.Y-n.Full.Size.H)
		return strings.HasPrefix(n.Name, advice) && whole(n) && gap < 120
	})
	if !ok || !near || !whole(control) && control.Role != ggui.RoleButton {
		x.t.Errorf("a person does not see the advice %q at its control:\n%s", advice, x.dump())
	}
}

// strange are texts that a field with any rule refuses at least one of.
var strange = []string{"?", "a b", "http://", "-", "/a//b"}

func rowInvalid(s *scorer) {
	for _, id := range leaves() {
		setting, _ := settings.ByID(id)
		bad := samples[id].bad
		if bad != nil {
			s.check(id, func(t *testing.T) {
				x := open(t, setup{})
				x.refuses(id, func() { x.enter(id, bad) })
				if setting.Kind == settings.KindInt {
					x.refuses(id, func() { x.enter(id, "many") })
				}
			})
			continue
		}
		if groups[id] != nil || id == settings.Roots || id == settings.ActiveRoot {
			continue
		}
		for _, text := range strange {
			raw, _ := json.Marshal(text)
			if setting.Kind == settings.KindList {
				raw, _ = json.Marshal([]string{text})
			} else if setting.Kind != settings.KindText {
				break
			}
			if err := settings.Apply(config.Default(), map[string]json.RawMessage{id: raw}); err != nil {
				s.check(id, func(t *testing.T) { t.Errorf("no bad value is known for this field, but %q is one", text) })
				break
			}
		}
	}
	for _, id := range groups["tunnel.portal.tlsKeyFile"] {
		s.check(id, func(t *testing.T) {
			x := open(t, setup{})
			x.refuses(id, func() { x.enter(id, samples[id].to) })
		})
	}
	signIn := []string{"auth.magicLinkEnabled", "auth.bearerEnabled", "auth.oauthEnabled"}
	for _, last := range signIn {
		s.check(last, func(t *testing.T) {
			x := open(t, setup{config: func(c *config.Config) {
				values := map[string]json.RawMessage{}
				for _, id := range signIn {
					values[id], _ = json.Marshal(id == last)
				}
				if err := settings.Apply(c, values); err != nil {
					t.Fatal(err)
				}
			}})
			x.refuses(last, func() { x.enter(last, false) })
			if n, _ := x.find(x.target(last)); n.Checked != ggui.TriOn {
				t.Error("the switch shows a value that is not saved")
			}
		})
	}
	s.check(settings.Roots, func(t *testing.T) {
		both(t, func(t *testing.T, web bool) {
			x := open(t, setup{web: web})
			gone := filepath.Join(realDir(t), "gone")
			if !web {
				x.refuses(settings.Roots, func() { x.enter(settings.Roots, gone) })
				return
			}
			before := x.file()
			x.reach(settings.Roots)
			x.press(x.label(catalog.DoAttach))
			x.fill(x.text("Folder path"), gone)
			x.p.Key("enter")
			x.advises(x.text("This folder does not exist, or you may not read it. Check the path."), ggui.RoleTextField, x.text("Folder path"))
			if x.file() != before {
				t.Errorf("a missing folder is on the disk: %s", x.file())
			}
		})
	})
	s.check(settings.ActiveRoot, func(t *testing.T) {
		x := open(t, setup{config: func(c *config.Config) { c.Roots = []string{realDir(t)} }})
		x.reach(settings.ActiveRoot)
		x.refuses(settings.ActiveRoot, func() { x.pick(x.text("Choose a folder inside"), realDir(t)) })
	})
}

// failingSave is a computer on which the settings file cannot be written.
type failingSave struct{ api.API }

func (failingSave) Save(context.Context, string, map[string]json.RawMessage, []settings.Risk) (api.SaveResult, error) {
	return api.SaveResult{}, &api.Error{Code: api.CodeInternal, Message: "the disk is full"}
}

func rowUndo(s *scorer) {
	undone := func(x *panel, before map[string]any) {
		x.t.Helper()
		x.press(x.text("Undo"))
		x.waitFor(x.text("Undone"))
		for id, now := range x.values() {
			if !reflect.DeepEqual(now, before[id]) {
				x.t.Errorf("after Undo %s = %v, want %v", id, now, before[id])
			}
		}
	}
	for _, id := range leaves() {
		s.check(id, func(t *testing.T) {
			folder := realDir(t)
			x := open(t, setup{config: func(c *config.Config) { c.Roots = []string{folder}; prepare(c, id) }})
			before := x.values()
			switch id {
			case settings.Roots:
				x.enter(id, realDir(t))
				x.saved()
				x.waitFor(x.text("The Hub is running"))
			case settings.ActiveRoot:
				x.enter(id, folder)
				x.saved()
			default:
				x.change(id)
			}
			if reflect.DeepEqual(x.values()[id], before[id]) {
				t.Fatal("the save changed nothing")
			}
			undone(x, before)
		})
	}
	s.check("relay to off", func(t *testing.T) {
		x := open(t, setup{config: func(c *config.Config) {
			c.Relay.URL, c.Relay.Token = "https://relay.example.com", "relay-password-1"
		}})
		before := x.values()
		x.enter(settings.TunnelProvider, "off")
		x.saved()
		if url := x.values()[settings.RelayURL]; url != "" {
			t.Fatalf("the relay is still %v", url)
		}
		undone(x, before)
		if x.disk(settings.RelayURL) != "https://relay.example.com" {
			t.Error("the address did not come back")
		}
	})
	s.check("failed save", func(t *testing.T) {
		x := open(t, setup{wrap: func(real api.API) api.API { return failingSave{real} }})
		x.enter("watchdogReminder", false)
		title, _ := catalog.Problem(api.CodeInternal)
		x.waitFor(x.text(title))
		x.waitFor("the disk is full")
		if n, _ := x.find(x.target("watchdogReminder")); x.shows(x.text("Saved")) || n.Checked != ggui.TriOn {
			t.Errorf("a failed save looks successful:\n%s", x.dump())
		}
	})
}

// values reads every value of config.json. An absent one gets the value that it stands for.
func (x *panel) values() map[string]any {
	x.t.Helper()
	out := map[string]any{}
	for _, id := range leaves() {
		if out[id] = x.disk(id); out[id] == nil {
			out[id] = ""
		}
	}
	if out["tunnel.portal.monitor.enabled"] == "" {
		out["tunnel.portal.monitor.enabled"] = true
	}
	if out[settings.TunnelProvider] == "" {
		out[settings.TunnelProvider] = "off"
		if out[settings.RelayURL] != "" {
			out[settings.TunnelProvider] = "relay"
		}
	}
	return out
}

// waiting returns the names of the changes that the banner lists, or "".
func (x *panel) waiting() string {
	all := x.nodes()
	for i, n := range all {
		if n.Name == x.text("Some changes wait for a restart") {
			return all[i+1].Name
		}
	}
	return ""
}

func (x *panel) restart() {
	x.t.Helper()
	x.press(x.text("Restart now"))
	x.waitFor(x.text("Restart the Hub?"))
	x.press(x.text("Restart the Hub")) // the answer to the question
}

func rowRestart(s *scorer) {
	effect := map[string]string{}
	readFile(s.t, "../../../../internal/settings/testdata/effect.json", &effect)
	for _, id := range leaves() {
		s.check(id, func(t *testing.T) { takesEffect(t, id, effect[id]) })
	}

	refused := func(t *testing.T, x *panel, text string) {
		t.Helper()
		pid := x.pid()
		x.restart()
		x.waitFor(text)
		if x.pid() != pid {
			t.Error("the old Hub is gone")
		}
	}
	s.check("deleted folder", func(t *testing.T) {
		folder := realDir(t)
		x := open(t, setup{config: func(c *config.Config) { c.Roots = []string{folder} }})
		x.start()
		x.change("keepAwake")
		// The Hub holds the folder open on Windows, so the saved entry changes instead.
		cfg, err := config.Load(x.dir)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Roots = []string{folder, filepath.Join(folder, "gone")}
		if err := config.SaveAtomic(x.dir, cfg); err != nil {
			t.Fatal(err)
		}
		title, _ := catalog.Problem(api.CodeFolderMissing)
		refused(t, x, x.text(title))
	})
	s.check("busy port", func(t *testing.T) {
		busy, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer busy.Close()
		x := open(t, setup{config: func(c *config.Config) { c.Roots = []string{realDir(t)} }})
		x.start()
		x.enter("port", busy.Addr().(*net.TCPAddr).Port)
		x.saved()
		title, _ := catalog.Problem(api.CodePortInUse)
		refused(t, x, x.text(title))
	})
}

// listed waits for the banner and looks for the change of a setting in it.
func (x *panel) listed(id string) {
	x.t.Helper()
	x.until("notice about the restart", func() bool { return x.waiting() != "" })
	if !slices.Contains(strings.Split(x.waiting(), ", "), x.label(id)) {
		x.t.Fatalf("the banner lists %q, without %q", x.waiting(), x.label(id))
	}
}

// takesEffect changes a setting of a running Hub. Either the change works at once, or the
// banner lists it until a restart that keeps the folders. While Portal is off, one of its
// options is in the banner only if the next start uses Portal. If not, the panel says that the
// change has no effect, and the Hub alone knows that it waits.
func takesEffect(t *testing.T, id, effect string) {
	unused := strings.HasPrefix(id, "tunnel.portal.")
	if unused {
		x := open(t, setup{config: func(c *config.Config) { prepare(c, id); c.Tunnel.Provider = "portal" }})
		x.startWith("--tunnel", "off") // the Hub must not connect to a public server
		x.change(id)
		x.listed(id)
	}
	folder, forNow := realDir(t), realDir(t)
	x := open(t, setup{config: func(c *config.Config) {
		c.Roots = []string{folder}
		prepare(c, id)
		if effect == "restart_when_cleared" {
			c.SnapCompact.FontPath = "/fonts/old.ttf"
		}
	}})
	const token = "relay-shared-secret-token-12345"
	if strings.HasPrefix(id, "relay.") {
		x.to = map[string]any{settings.RelayURL: relayServer(t, token), "relay.token": token}
	}
	if id == "port" {
		x.to = map[string]any{id: freePort(t)}
	}
	x.start()
	open := func(want ...string) {
		t.Helper()
		got := mounts(t, x.dir)
		if len(got) != len(want) || slices.ContainsFunc(want, func(f string) bool { return got[f] == nil }) {
			t.Errorf("the Hub has %v, want %v", got, want)
		}
	}
	atOnce := func() {
		t.Helper()
		if list := x.waiting(); list != "" {
			t.Errorf("%q waits for a restart", list)
		}
	}

	switch id {
	case settings.Roots:
		x.enter(id, forNow)
		x.saved()
		open(folder, forNow)
		x.press(x.text("Take off the list") + ": " + filepath.Base(folder))
		x.until("end of the folder", func() bool { return mounts(t, x.dir)[folder] == nil })
		open(forNow)
		atOnce()
		return
	case settings.ActiveRoot:
		x.enter(id, folder)
		x.saved()
		atOnce()
		return
	}
	if _, err := x.s.Attach(t.Context(), defaultProfile, forNow, "", nil); err != nil {
		t.Fatal(err)
	}
	isUsed := func(want bool) {
		t.Helper()
		st, err := hub.QueryStatus(t.Context(), x.dir)
		if err != nil {
			t.Fatal(err)
		}
		used, _ := settings.Value(st.Config, id)
		var now any
		if _ = json.Unmarshal(used, &now); !reflect.DeepEqual(now, stored(id, x.sample(id))) {
			t.Errorf("the running Hub has %s, want %v", used, x.sample(id))
		}
		if waits := slices.Contains(st.RestartPending, id); waits == want {
			t.Errorf("the change waits for a restart of the Hub: %v", waits)
		}
	}
	x.change(id)
	if effect == "live" {
		atOnce()
		isUsed(true)
		return
	}
	if effect == "restart_when_cleared" {
		atOnce()
		x.p.Advance(10 * 1e9) // the message about the last save goes away
		x.enter(id, "")
		x.saved()
	}
	if unused {
		x.waitFor(x.text("This change has no effect while Portal is off."))
		atOnce()
		isUsed(false)
		x.goTo(catalog.Home)
		x.press(x.label(catalog.DoRestart))
		x.waitFor(x.text("Restart the Hub?"))
		x.press(x.text("Restart the Hub"))
		x.waitFor(x.text("The Hub is running again"))
		atOnce()
		open(folder, forNow)
		isUsed(true)
		return
	}
	x.listed(id)
	if id == settings.TunnelProvider { // a restart would connect to a public server
		x.press(x.text("Undo"))
		x.until("end of the notice", func() bool { return x.waiting() == "" })
		return
	}
	x.restart()
	x.waitFor(x.text("The Hub is running again"))
	atOnce()
	open(folder, forNow)
	if id == "port" {
		if got := hubStatus(t, x.dir)["port"]; got != stored(id, x.to[id]) {
			t.Errorf("the Hub uses port %v, want %v", got, x.to[id])
		}
	}
	if strings.HasPrefix(id, "relay.") {
		x.goTo(catalog.Home)
		x.waitFor(x.text("Apps on the internet can connect too."))
	}
}

func rowSecrets(s *scorer) {
	const relayPassword = "relay-shared-secret-token-12345"
	for name, own := range map[string]bool{"made keys": false, "own key": true} {
		s.check(name, func(t *testing.T) {
			both(t, func(t *testing.T, web bool) {
				address := relayServer(t, relayPassword)
				x := open(t, setup{web: web, config: func(c *config.Config) {
					c.Relay.URL, c.Relay.Token = address, relayPassword
					if own {
						c.Auth.StaticKey = fixedKey
					}
				}})
				x.start()
				hidesSecrets(x, own)
			})
		})
	}
}

// hidesSecrets looks for the keys of the files on every page, before and after Show.
func hidesSecrets(x *panel, own bool) {
	x.t.Helper()
	keys := storedKeys(x.t, x.dir)
	keys["relay.token"] = "relay-shared-secret-token-12345"
	if own {
		for _, name := range []string{"auth.staticKey", "magicUrl", "bearerKey", "approveKey"} {
			keys[name] = fixedKey
		}
	}
	nowhere := func(when string) {
		x.t.Helper()
		st, err := x.s.State(x.t.Context(), defaultProfile)
		if err != nil {
			x.t.Fatal(err)
		}
		state, _ := json.Marshal(st)
		for _, page := range catalog.Pages() {
			x.goTo(page.Page)
			if page.Page == catalog.Remote {
				x.reach("tunnel.portal.relayUrl") // opens the closed part
			}
			for name, key := range keys {
				if x.shows(key) || strings.Contains(string(state), key) {
					x.t.Errorf("%s: %s is on the page %s or in the state", when, name, page.Page)
				}
			}
		}
	}
	nowhere("at the start")
	buttons := map[string]string{"magicUrl": "Private link address", "bearerKey": "Access key value", "approveKey": "Approval key"}
	for name, key := range keys {
		label := x.text(buttons[name])
		if buttons[name] == "" {
			label = x.label(name)
			x.reach(name)
		} else {
			x.goTo(catalog.Connect)
		}
		x.press(x.text("Show: %s", label))
		x.waitFor(key)
	}
	nowhere("after another page")

	const typed = "a-new-relay-password"
	x.reach("relay.token")
	x.fill(x.label("relay.token"), typed)
	if x.shows(typed) {
		x.t.Error("the field shows a new secret")
	}
}

// storedKeys reads the keys that the Hub made from its own file.
func storedKeys(t *testing.T, dir string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{}
	for name, field := range map[string]string{"magicUrl": "magicKey", "bearerKey": "bearerKey", "approveKey": "approveKey"} {
		if keys[name], _ = state[field].(string); len(keys[name]) < 16 {
			t.Fatalf("auth.json has no %s", field)
		}
	}
	return keys
}
