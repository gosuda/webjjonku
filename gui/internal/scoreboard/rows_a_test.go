package scoreboard

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/ironpark/ggui"

	"gosuda.org/webjjonku/gui/internal/catalog"
	"gosuda.org/webjjonku/internal/cli"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/settings"
)

const fixedKey = "my-own-key-with-30-characters-1"

// samples holds a new value and a bad one for each value of config.json. Folders are
// chosen by the checks. A value of config.json without a line here fails its checks.
var samples = map[string]struct{ to, bad any }{
	"port":                               {4321, 70000},
	"basePath":                           {"/jjonku", "/a?b"},
	"publicUrl":                          {"https://my.example.com", "ftp://my.example.com"},
	"trustProxy":                         {to: true},
	"allowWrite":                         {to: false},
	"allowShell":                         {to: false},
	"git.allowPush":                      {to: false},
	"git.allowedGitEmails":               {"me@example.com", "me"},
	"shieldSecrets":                      {to: false},
	"forceReadOnlyAnnotations":           {to: false},
	"keepAwake":                          {to: true},
	"watchdogReminder":                   {to: false},
	"auth.magicLinkEnabled":              {to: false},
	"auth.bearerEnabled":                 {to: false},
	"auth.oauthEnabled":                  {to: false},
	"auth.staticKey":                     {fixedKey, "short"},
	"auth.extraRedirectHosts":            {"app.example.com", "https://app.example.com"},
	"relay.url":                          {"https://relay.example.com", "relay.example.com"},
	"relay.token":                        {to: "relay-password-1"},
	"tunnel.provider":                    {to: "portal"},
	"tunnel.portal.relayUrl":             {"https://portal.example.com", "http://portal.example.com"},
	"tunnel.portal.keyless":              {to: true, bad: true}, // bad without a server, see prepare
	"tunnel.portal.serviceName":          {"my-computer", "My Computer"},
	"tunnel.portal.tlsCertFile":          {to: "/keys/cert.pem"},
	"tunnel.portal.tlsKeyFile":           {to: "/keys/key.pem"},
	"tunnel.portal.monitor.enabled":      {to: false},
	"tunnel.portal.monitor.dnsResolver":  {"8.8.8.8:53", "8.8.8.8"},
	"tunnel.portal.monitor.baselineFile": {to: "/rules/caa.json"},
	"snapCompact.enabled":                {to: false},
	"snapCompact.mode":                   {to: "file_only"},
	"snapCompact.frameSize":              {1024, 100},
	"snapCompact.minTokens":              {77, -1},
	"snapCompact.minSavingsPct":          {33, 200},
	"snapCompact.fontPath":               {to: "/fonts/font.ttf"},
	settings.Roots:                       {},
	settings.ActiveRoot:                  {},
}

// groups are settings that one Save button saves together, in the order of the form.
var groups = map[string][]string{
	"relay.url":                 {"tunnel.provider=relay", "relay.url", "relay.token"},
	"relay.token":               {"tunnel.provider=relay", "relay.url", "relay.token"},
	"tunnel.portal.tlsCertFile": {"tunnel.portal.tlsCertFile", "tunnel.portal.tlsKeyFile"},
	"tunnel.portal.tlsKeyFile":  {"tunnel.portal.tlsCertFile", "tunnel.portal.tlsKeyFile"},
}

// prepare gives a setting what it needs for its new value.
func prepare(c *config.Config, id string) {
	if id == "tunnel.portal.keyless" {
		c.Tunnel.Portal.RelayURL = "https://portal.example.com"
	}
}

// stored is a value as config.json holds it after the edit that enters v.
func stored(id string, v any) any {
	if s, _ := settings.ByID(id); s.Kind == settings.KindList {
		return []any{v}
	}
	if n, ok := v.(int); ok {
		return float64(n)
	}
	return v
}

func (x *panel) sample(id string) any {
	x.t.Helper()
	if v, ok := x.to[id]; ok {
		return v
	}
	v, ok := samples[id]
	if !ok {
		x.t.Fatalf("no sample value for %s", id)
	}
	return v.to
}

// change edits a setting to its sample value, together with its group, and saves it.
func (x *panel) change(id string) {
	x.t.Helper()
	group := groups[id]
	if group == nil {
		x.enter(id, x.sample(id))
		x.saved()
		return
	}
	for _, member := range group {
		member, choice, chooses := strings.Cut(member, "=")
		if chooses {
			x.reach(member)
			x.click(ggui.RoleRadio, x.text(catalog.Choice(member, choice)))
			continue
		}
		x.reach(member)
		_, name := x.target(member)
		x.fill(name, x.sample(member).(string))
	}
	x.press(x.text("Save"))
	x.saved()
}

func rowSettings(s *scorer) {
	for _, id := range leaves() {
		s.check(id, func(t *testing.T) {
			if id == settings.Roots || id == settings.ActiveRoot {
				both(t, func(t *testing.T, web bool) { changesFolder(t, id, web) })
				return
			}
			changes(t, id)
		})
	}
}

// changes edits a setting while the Hub is stopped, and looks at config.json.
func changes(t *testing.T, id string) {
	t.Helper()
	x := open(t, setup{config: func(c *config.Config) { prepare(c, id) }})
	before := x.disk(id)
	x.change(id)
	if want := stored(id, samples[id].to); reflect.DeepEqual(before, want) || !reflect.DeepEqual(x.disk(id), want) {
		t.Fatalf("%s was %v and is %v, want %v", id, before, x.disk(id), want)
	}
}

func changesFolder(t *testing.T, id string, web bool) {
	t.Helper()
	first, second := realDir(t), realDir(t)
	x := open(t, setup{web: web, config: func(c *config.Config) { c.Roots = []string{first} }})
	if id == settings.Roots {
		x.enter(id, second)
		x.saved()
		if got := x.disk(id); !reflect.DeepEqual(got, []any{first, second}) {
			t.Fatalf("roots = %v", got)
		}
		x.waitFor(x.text("The Hub is running")) // the list changes until then
		x.press(x.text("Take off the list") + ": " + filepath.Base(first))
		x.until("a shorter list on the disk", func() bool { return reflect.DeepEqual(x.disk(id), []any{second}) })
		return
	}
	x.enter(id, first)
	x.saved()
	if got := x.disk(id); got != first {
		t.Fatalf("activeRoot = %v, want %v", got, first)
	}
}

// printed is what a command prints with --json for a config directory.
func printed(t *testing.T, dir string, args ...string) map[string]any {
	t.Helper()
	program, err := hubProgram()
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(program, append([]string{"--config-dir", dir, "--json"}, args...)...).Output()
	if err != nil {
		t.Fatalf("webjjonku %v: %v %s", args, err, out)
	}
	var v map[string]any
	if err := json.Unmarshal(out, &v); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return v
}

func command(t *testing.T, name string) *cobra.Command {
	t.Helper()
	for _, c := range cli.NewRootCmd().Commands() {
		if c.Name() == name {
			return c
		}
	}
	t.Fatalf("webjjonku has no command %q", name)
	return nil
}

func rowConfigCommands(s *scorer) {
	for _, c := range command(s.t, "config").Commands() {
		name := c.Name()
		if name == "show" || name == "help" {
			continue
		}
		s.check(name, func(t *testing.T) {
			var ids []string
			for _, setting := range settings.All() {
				if setting.CLI == name {
					ids = append(ids, setting.ID)
				}
			}
			if len(ids) == 0 {
				t.Fatalf("no control for `webjjonku config %s`", name)
			}
			for _, id := range ids {
				changes(t, id)
			}
		})
	}
	s.check("show", func(t *testing.T) {
		// Three files, because at least one way to connect must stay on, and because a relay
		// and Portal exclude each other.
		for i, off := range []string{"auth.magicLinkEnabled", "auth.bearerEnabled", "auth.oauthEnabled"} {
			t.Run(off, func(t *testing.T) {
				t.Parallel()
				showsEverything(t, off, i == 0)
			})
		}
	})
}

func showsEverything(t *testing.T, off string, portal bool) {
	root := realDir(t)
	x := open(t, setup{config: func(c *config.Config) {
		values := map[string]json.RawMessage{}
		for id, sample := range samples {
			switch {
			case id == settings.Roots:
				values[id], _ = json.Marshal([]string{root})
			case id == settings.ActiveRoot:
				values[id], _ = json.Marshal(root)
			case strings.HasPrefix(id, "auth.") && strings.HasSuffix(id, "Enabled"):
				values[id], _ = json.Marshal(id != off)
			case portal && id == "relay.url", !portal && id == "tunnel.provider":
			default:
				if s, _ := settings.ByID(id); s.Kind == settings.KindList {
					values[id], _ = json.Marshal([]any{sample.to})
				} else {
					values[id], _ = json.Marshal(sample.to)
				}
			}
		}
		if err := settings.Apply(c, values); err != nil {
			t.Fatal(err)
		}
	}})
	shown := printed(t, x.dir, "config", "show")
	// The way to connect comes first, because looking at the relay changes the open form.
	ids := slices.DeleteFunc(leaves(), func(id string) bool { return id == settings.TunnelProvider })
	for _, id := range append([]string{settings.TunnelProvider}, ids...) {
		want := any(shown)
		for _, part := range strings.Split(id, ".") {
			object, _ := want.(map[string]any)
			want = object[part]
		}
		if want == nil || want == "" {
			continue // the command prints nothing for it here
		}
		x.reach(id)
		if !x.reads(id, want) {
			t.Errorf("the panel does not show %s = %v\n%s", id, want, x.dump())
		}
	}
}

// reads reports whether the open page shows a value of a setting.
func (x *panel) reads(id string, want any) bool {
	x.t.Helper()
	role, name := x.target(id)
	s, _ := settings.ByID(id)
	switch {
	case s.Secret:
		_, ok := x.find(ggui.RoleButton, x.text("Remove: %s", x.label(id)))
		return ok
	case id == settings.TunnelProvider:
		n, ok := x.find(role, x.text(catalog.Choice(id, want.(string))))
		return ok && n.Checked == ggui.TriOn
	case s.Kind == settings.KindList:
		return !slices.ContainsFunc(want.([]any), func(item any) bool { return !x.shows(item.(string)) })
	}
	n, ok := x.find(role, name)
	switch {
	case !ok:
		return false
	case s.Kind == settings.KindBool:
		return (n.Checked == ggui.TriOn) == want.(bool)
	case s.Kind == settings.KindChoice:
		return n.Value == x.text(catalog.Choice(id, want.(string)))
	case s.Kind == settings.KindInt:
		return n.Value == fmt.Sprintf("%.0f", want)
	default:
		return n.Value == want
	}
}
