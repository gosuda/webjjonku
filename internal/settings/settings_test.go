package settings_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/settings"
)

func leaves(t reflect.Type, prefix string) []string {
	var out []string
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if f.Type.Kind() == reflect.Struct {
			out = append(out, leaves(f.Type, prefix+name+".")...)
			continue
		}
		out = append(out, prefix+name)
	}
	return out
}

func raw(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A new config field without a registry entry has no control in the GUI.
func TestRegistryCoversEveryConfigField(t *testing.T) {
	want := leaves(reflect.TypeFor[config.Config](), "")
	var got []string
	for _, s := range settings.All() {
		got = append(got, s.ID)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("registry = %v\nconfig   = %v", got, want)
	}
}

// Each value must land on the field that its JSON path names.
func TestApplyWritesTheNamedField(t *testing.T) {
	dir := t.TempDir()
	samples := map[string]any{
		"roots": []string{dir}, "activeRoot": filepath.Join(dir, "sub"),
		"git.allowedGitEmails": []string{"a@example.com"}, "auth.extraRedirectHosts": []string{"example.com"},
		"port": 4001, "basePath": "/tools", "publicUrl": "https://example.com",
		"auth.staticKey": strings.Repeat("k", 24), "tunnel.provider": "relay",
		"relay.url": "https://relay.example.com", "relay.token": "tok",
		"tunnel.portal.relayUrl": "https://portal.example.com", "tunnel.portal.serviceName": "my-box",
		"tunnel.portal.tlsCertFile": "/c.pem", "tunnel.portal.tlsKeyFile": "/k.pem",
		"tunnel.portal.monitor.dnsResolver": "127.0.0.1:53", "tunnel.portal.monitor.baselineFile": "/b.json",
		"snapCompact.mode": config.SnapModeFileOnly, "snapCompact.frameSize": 1024,
		"snapCompact.minTokens": 10, "snapCompact.minSavingsPct": 20, "snapCompact.fontPath": "/f.ttf",
	}
	values := map[string]json.RawMessage{}
	cfg := config.Default()
	for _, s := range settings.All() {
		if s.Kind == settings.KindBool {
			old, err := settings.Value(cfg, s.ID)
			if err != nil {
				t.Fatal(err)
			}
			samples[s.ID] = string(old) != "true"
		}
		if _, ok := samples[s.ID]; !ok {
			t.Fatalf("no sample for %s", s.ID)
		}
		values[s.ID] = raw(t, samples[s.ID])
	}
	// One sign-in mode must stay on.
	values["auth.oauthEnabled"] = raw(t, true)
	if err := settings.Apply(cfg, values); err != nil {
		t.Fatal(err)
	}
	encoded := map[string]any{}
	if err := json.Unmarshal(raw(t, cfg), &encoded); err != nil {
		t.Fatal(err)
	}
	for id, want := range values {
		got := any(encoded)
		for key := range strings.SplitSeq(id, ".") {
			got, _ = got.(map[string]any)[key]
		}
		if string(raw(t, got)) != string(want) {
			t.Errorf("%s on disk = %s, want %s", id, raw(t, got), want)
		}
		if v, err := settings.Value(cfg, id); err != nil || string(v) != string(want) {
			t.Errorf("Value(%s) = %s, %v, want %s", id, v, err, want)
		}
	}
}

func TestApplyIsAllOrNothingAndNamesTheBadSetting(t *testing.T) {
	outside := t.TempDir()
	for _, tc := range []struct {
		name   string
		values map[string]any
		id     string
	}{
		{"unknown", map[string]any{"nope": 1}, "nope"},
		{"wrong type", map[string]any{"allowWrite": "yes"}, "allowWrite"},
		{"null", map[string]any{"allowWrite": nil}, "allowWrite"},
		{"range", map[string]any{"allowWrite": false, "port": 70000}, "port"},
		{"choice", map[string]any{"tunnel.provider": "portal=https://x.example"}, "tunnel.provider"},
		{"validation", map[string]any{"allowWrite": false, "publicUrl": "ftp://x"}, "publicUrl"},
		{"group blames the bad member", map[string]any{"tunnel.provider": "relay", "relay.url": "nope", "relay.token": "t"}, "relay.url"},
		{"half a certificate", map[string]any{"tunnel.portal.tlsCertFile": "/c.pem"}, "tunnel.portal.tlsCertFile"},
		{"a certificate, its key, and a bad server for names", map[string]any{"tunnel.provider": "portal", "tunnel.portal.tlsCertFile": "/c.pem",
			"tunnel.portal.tlsKeyFile": "/k.pem", "tunnel.portal.monitor.dnsResolver": "1.1.1.1"}, "tunnel.portal.monitor.dnsResolver"},
		{"two bad values and a certificate", map[string]any{"tunnel.provider": "portal", "tunnel.portal.relayUrl": "http://x.example", "tunnel.portal.tlsCertFile": "/c.pem",
			"tunnel.portal.tlsKeyFile": "/k.pem", "tunnel.portal.monitor.dnsResolver": "1.1.1.1"}, "tunnel.portal.relayUrl"},
		{"half a certificate among others", map[string]any{"tunnel.provider": "portal", "tunnel.portal.serviceName": "shop", "tunnel.portal.tlsKeyFile": "/k.pem"}, "tunnel.portal.tlsKeyFile"},
		{"keyless without a server", map[string]any{"allowWrite": false, "tunnel.portal.keyless": true}, "tunnel.portal.keyless"},
		{"keyless and no server", map[string]any{"tunnel.portal.relayUrl": "", "tunnel.portal.keyless": true}, "tunnel.portal.keyless"},
		{"relay address with portal", map[string]any{"tunnel.provider": "portal", "relay.url": "https://r.example"}, "relay.url"},
		{"main folder outside", map[string]any{"roots": []string{}, "activeRoot": outside}, "activeRoot"},
		{"a website with its scheme", map[string]any{"auth.extraRedirectHosts": []string{"ok.example.com", "https://app.example.com"}}, "auth.extraRedirectHosts"},
		{"a website with a page", map[string]any{"auth.extraRedirectHosts": []string{"app.example.com/callback"}}, "auth.extraRedirectHosts"},
		{"a website with a port", map[string]any{"auth.extraRedirectHosts": []string{"app.example.com:443"}}, "auth.extraRedirectHosts"},
		{"two websites in one", map[string]any{"auth.extraRedirectHosts": []string{"a.example.com, b.example.com"}}, "auth.extraRedirectHosts"},
		{"every website", map[string]any{"auth.extraRedirectHosts": []string{"*.example.com"}}, "auth.extraRedirectHosts"},
		{"last sign-in method", map[string]any{"auth.magicLinkEnabled": false, "auth.bearerEnabled": false, "auth.oauthEnabled": false}, "auth.magicLinkEnabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Default()
			values := map[string]json.RawMessage{}
			for id, v := range tc.values {
				values[id] = raw(t, v)
			}
			err := settings.Apply(cfg, values)
			var bad *settings.Error
			if !errors.As(err, &bad) || bad.ID != tc.id {
				t.Fatalf("Apply = %v, want an error for %s", err, tc.id)
			}
			if ids := settings.Changed(config.Default(), cfg); len(ids) != 0 {
				t.Fatalf("a rejected save changed %v", ids)
			}
		})
	}
}

// An old config file can hold a main folder outside its folders. Other settings must
// stay editable.
func TestStaleMainFolderDoesNotBlockOtherSettings(t *testing.T) {
	cfg := config.Default()
	cfg.ActiveRoot = t.TempDir()
	if err := settings.Apply(cfg, map[string]json.RawMessage{"allowWrite": raw(t, false)}); err != nil {
		t.Fatal(err)
	}
}

// A person can have edited the file by hand. They must be able to correct the list step by step.
func TestAnOldBadWebsiteDoesNotBlockTheList(t *testing.T) {
	cfg := config.Default()
	cfg.Auth.ExtraRedirectHosts = []string{"https://a.example.com", "https://b.example.com"}
	for _, list := range [][]string{{"https://a.example.com", "https://b.example.com", "app.example.com"}, {"https://b.example.com"}, {}} {
		if err := settings.Apply(cfg, map[string]json.RawMessage{"auth.extraRedirectHosts": raw(t, list)}); err != nil {
			t.Fatalf("%q: %v", list, err)
		}
	}
}

// The Hub has the resolved path of a folder that it opened, also after the folder is gone.
func TestAFolderThatIsGoneIsStillTheSame(t *testing.T) {
	target, here := t.TempDir(), t.TempDir()
	target, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	for name, to := range map[string]string{"parent": target, "itself": filepath.Join(target, "shop")} {
		if err := os.Symlink(to, filepath.Join(here, name)); err != nil {
			t.Skipf("this account may not create links: %v", err)
		}
	}
	shop := filepath.Join(target, "shop")
	for _, path := range []string{filepath.Join(here, "parent", "shop"), filepath.Join(here, "itself"), shop + string(filepath.Separator)} {
		if !settings.SameFolder(path, shop) {
			t.Errorf("%s is not %s", path, shop)
		}
	}
	if settings.SameFolder(filepath.Join(here, "shop"), shop) {
		t.Error("two folders that are gone are not the same")
	}
	if err := os.Symlink(filepath.Join(here, "loop"), filepath.Join(here, "loop")); err != nil || settings.SameFolder(filepath.Join(here, "loop"), shop) {
		t.Errorf("a link to itself: %v", err)
	}
}

// Two programs do not mean the same folder with a path that is not complete.
func TestAPathThatIsNotCompleteEqualsNoFolder(t *testing.T) {
	folder, here := t.TempDir(), t.TempDir()
	if err := os.Symlink(folder, filepath.Join(here, "link")); err != nil {
		t.Skipf("this account may not create links: %v", err)
	}
	t.Chdir(here)
	if settings.SameFolder("link", folder) || settings.Inside([]string{"link"}, folder) || settings.Inside([]string{folder}, "link") {
		t.Fatal("a path that is not complete was followed")
	}
	if !settings.SameFolder(filepath.Join(here, "link"), folder) || !settings.SameFolder("link", "link") {
		t.Fatal("two names of one folder differ")
	}
}

func TestRelayAddressAndProviderStayInStep(t *testing.T) {
	provider := func(cfg *config.Config) string {
		v, err := settings.Value(cfg, "tunnel.provider")
		if err != nil {
			t.Fatal(err)
		}
		return strings.Trim(string(v), `"`)
	}
	apply := func(cfg *config.Config, values map[string]any) {
		t.Helper()
		in := map[string]json.RawMessage{}
		for id, v := range values {
			in[id] = raw(t, v)
		}
		if err := settings.Apply(cfg, in); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.Default()
	if provider(cfg) != "off" {
		t.Fatalf("default provider = %s", provider(cfg))
	}
	apply(cfg, map[string]any{"relay.url": "https://r.example"})
	if provider(cfg) != "relay" {
		t.Fatalf("provider after an address = %s, want relay", provider(cfg))
	}
	apply(cfg, map[string]any{"relay.url": ""})
	if provider(cfg) != "off" {
		t.Fatalf("provider after clearing the address = %s, want off", provider(cfg))
	}
	apply(cfg, map[string]any{"tunnel.provider": "off", "relay.url": "https://r.example"})
	if provider(cfg) != "off" || cfg.Relay.URL != "https://r.example" {
		t.Fatalf("off with an address = %s, %q", provider(cfg), cfg.Relay.URL)
	}

	legacy := config.Default()
	legacy.Relay.URL = "https://r.example"
	if provider(legacy) != "relay" {
		t.Fatalf("legacy address reads as %s, want relay", provider(legacy))
	}
	before := *legacy
	apply(legacy, map[string]any{"tunnel.provider": "off"})
	if got, want := settings.Changed(&before, legacy), []string{"tunnel.provider", "relay.url"}; !slices.Equal(got, want) {
		t.Fatalf("Changed = %v, want %v so that Undo can restore both", got, want)
	}
}

// testdata/effect.json is the hand-written record of what a running Hub picks up. A wrong
// entry in the registry would hide a change that has no effect until a restart.
func TestRestartSettingsMatchTheRecordedEffect(t *testing.T) {
	data, err := os.ReadFile("testdata/effect.json")
	if err != nil {
		t.Fatal(err)
	}
	effect := map[string]string{}
	if err := json.Unmarshal(data, &effect); err != nil {
		t.Fatal(err)
	}
	ids := leaves(reflect.TypeFor[config.Config](), "")
	if len(effect) != len(ids) {
		t.Errorf("effect.json has %d entries for %d config fields", len(effect), len(ids))
	}
	for _, id := range ids {
		s, ok := settings.ByID(id)
		if !ok {
			t.Errorf("%s is not registered", id)
			continue
		}
		switch effect[id] {
		case "live", "restart":
			if s.Restart != (effect[id] == "restart") {
				t.Errorf("%s: Restart = %v, recorded effect is %s", id, s.Restart, effect[id])
			}
		case "restart_when_cleared":
			if s.Restart || id != settings.SnapFontPath {
				t.Errorf("%s: only the font path waits for a restart when it is cleared", id)
			}
		default:
			t.Errorf("%s has no recorded effect", id)
		}
	}
}

func TestPendingNamesOnlyRestartSettings(t *testing.T) {
	boot := config.Default()
	boot.SnapCompact.FontPath = "/f.ttf"
	now := *boot
	now.AllowWrite = false
	now.Auth.BearerEnabled = false
	now.SnapCompact.FontPath = "/g.ttf"
	if got, want := settings.Pending(boot, &now), []string{"auth.bearerEnabled"}; !slices.Equal(got, want) {
		t.Fatalf("Pending = %v, want %v", got, want)
	}
	now.SnapCompact.FontPath = ""
	if got := settings.Pending(boot, &now); !slices.Contains(got, "snapCompact.fontPath") {
		t.Fatalf("Pending = %v, want the cleared font", got)
	}
}

func TestRisksReportOnlyNewExposure(t *testing.T) {
	safe := config.Default()
	safe.AllowWrite, safe.AllowShell, safe.Git.AllowPush, safe.ForceReadOnlyAnnotations = false, false, false, false
	open := *safe
	open.AllowWrite, open.AllowShell, open.Git.AllowPush = true, true, true
	open.ShieldSecrets, open.ForceReadOnlyAnnotations, open.TrustProxy = false, true, true
	open.Relay.URL = "https://r.example" // no provider: still a relay
	want := []settings.Risk{
		settings.RiskWrite, settings.RiskShell, settings.RiskPush, settings.RiskSecrets,
		settings.RiskReadOnly, settings.RiskProxy, settings.RiskRelay,
	}
	if got := settings.Risks(safe, &open); !slices.Equal(got, want) {
		t.Fatalf("Risks = %v, want %v", got, want)
	}
	if got := settings.Risks(&open, safe); len(got) != 0 {
		t.Fatalf("closing access is not a risk, got %v", got)
	}
	portal := *safe
	portal.Tunnel.Provider = config.TunnelProviderPortal
	if got := settings.Risks(safe, &portal); !slices.Equal(got, []settings.Risk{settings.RiskPortal}) {
		t.Fatalf("Risks = %v, want portal", got)
	}
}

// In Keyless mode the owner of the server could pretend to be this Hub. So the question is about
// one server, and comes again for another one.
func TestKeylessIsAQuestionOfTrustInOneServer(t *testing.T) {
	const server, other = "https://portal.example.com", "https://other.example.com"
	change := func(cfg *config.Config, values map[string]any) (*config.Config, []settings.Risk) {
		t.Helper()
		next, encoded := *cfg, map[string]json.RawMessage{}
		for id, v := range values {
			encoded[id] = raw(t, v)
		}
		if err := settings.Apply(&next, encoded); err != nil {
			t.Fatalf("%v: %v", values, err)
		}
		return &next, settings.Risks(cfg, &next)
	}
	asked := []settings.Risk{"keyless"}
	named, _ := change(config.Default(), map[string]any{"tunnel.portal.relayUrl": server})
	keyless, risks := change(named, map[string]any{"tunnel.portal.keyless": true})
	if !slices.Equal(risks, asked) {
		t.Errorf("the switch asks %v", risks)
	}
	if _, risks = change(keyless, map[string]any{"tunnel.portal.relayUrl": other}); !slices.Equal(risks, asked) {
		t.Errorf("another server asks %v", risks)
	}
	for id, v := range map[string]any{"tunnel.portal.keyless": false, "tunnel.portal.serviceName": "my-box", "tunnel.portal.relayUrl": server} {
		if _, risks = change(keyless, map[string]any{id: v}); len(risks) != 0 {
			t.Errorf("%s = %v asks %v", id, v, risks)
		}
	}
	// A certificate of the person stays on this computer, so the server gets no trust until it is gone.
	own, risks := change(named, map[string]any{"tunnel.portal.keyless": true, "tunnel.portal.tlsCertFile": "/c.pem", "tunnel.portal.tlsKeyFile": "/k.pem"})
	if len(risks) != 0 {
		t.Errorf("with an own certificate it asks %v", risks)
	}
	if _, risks = change(own, map[string]any{"tunnel.portal.tlsCertFile": "", "tunnel.portal.tlsKeyFile": ""}); !slices.Equal(risks, asked) {
		t.Errorf("without the own certificate it asks %v", risks)
	}
	// Without a named server there is nobody to trust.
	if public, _ := change(keyless, map[string]any{"tunnel.portal.relayUrl": ""}); string(raw(t, public.Tunnel.Portal)) != string(raw(t, config.Default().Tunnel.Portal)) {
		t.Errorf("after the address is gone: %s", raw(t, public.Tunnel.Portal))
	}
}

// The folder chooser of a system gives such a name as it is, and Windows ignores only the
// plain space at the end. A path that someone typed or pasted loses the spaces around it.
func TestAFolderNameCanEndWithASpace(t *testing.T) {
	base := t.TempDir()
	named, plain := filepath.Join(base, "photos\u3000"), filepath.Join(base, "plain")
	for _, dir := range []string{named, plain} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for in, want := range map[string]string{
		named: named, " " + plain + " ": plain, plain + "\u3000": plain, " " + filepath.Join(base, "gone") + " ": filepath.Join(base, "gone"),
	} {
		cfg := config.Default()
		err := settings.Apply(cfg, map[string]json.RawMessage{settings.Roots: raw(t, []string{in}), settings.ActiveRoot: raw(t, in)})
		if err != nil || !slices.Equal(cfg.Roots, []string{want}) || cfg.ActiveRoot != want {
			t.Errorf("%q: folders %q, main folder %q (%v)", in, cfg.Roots, cfg.ActiveRoot, err)
		}
	}
}
