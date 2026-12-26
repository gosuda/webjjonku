package control_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/settings"
)

// An undo brings back every value, also the ones that a rule changed together with the
// edited one. Each setting is changed from each of these states.
func TestAnUndoOfAnySaveBringsEveryValueBack(t *testing.T) {
	t.Parallel()
	a, b := realDir(t), realDir(t)
	const address = "https://relay.example.com"
	states := map[string]func(*config.Config){
		"new":                   func(*config.Config) {},
		"relay":                 func(c *config.Config) { c.Tunnel.Provider, c.Relay.URL, c.Relay.Token = "relay", address, "token" },
		"relay without a word":  func(c *config.Config) { c.Relay.URL = address },
		"relay without address": func(c *config.Config) { c.Tunnel.Provider = "relay" },
		"portal":                func(c *config.Config) { c.Tunnel.Provider = "portal" },
		"keyless": func(c *config.Config) {
			_ = json.Unmarshal([]byte(`{"tunnel":{"portal":{"relayUrl":"https://one.example.com","keyless":true}}}`), c)
		},
		"off with an address":     func(c *config.Config) { c.Tunnel.Provider, c.Relay.URL = "off", address },
		"certificate":             func(c *config.Config) { c.Tunnel.Portal.TLSCertFile, c.Tunnel.Portal.TLSKeyFile = "/c.pem", "/k.pem" },
		"one folder":              func(c *config.Config) { c.Roots = []string{a} },
		"two folders and a main":  func(c *config.Config) { c.Roots, c.ActiveRoot = []string{a, b}, b },
		"main folder in a folder": func(c *config.Config) { c.Roots, c.ActiveRoot = []string{filepath.Dir(a)}, a },
	}
	edits := []map[string]any{
		{"port": 4321}, {"basePath": "/x"}, {"publicUrl": "https://my.example.com"}, {"trustProxy": true},
		{"allowWrite": false}, {"allowShell": false}, {"git.allowPush": false}, {"git.allowedGitEmails": []string{"me@example.com"}},
		{"shieldSecrets": false}, {"forceReadOnlyAnnotations": false}, {"keepAwake": true}, {"watchdogReminder": false},
		{"auth.magicLinkEnabled": false}, {"auth.bearerEnabled": false}, {"auth.oauthEnabled": false},
		{"auth.staticKey": "my-own-key-with-30-characters-1"}, {"auth.extraRedirectHosts": []string{"app.example.com"}},
		{"relay.url": "https://other.example.com"}, {"relay.url": ""}, {"relay.token": "other"},
		{"tunnel.provider": "off"}, {"tunnel.provider": "relay"}, {"tunnel.provider": "portal"},
		{"tunnel.provider": "relay", "relay.url": "https://other.example.com", "relay.token": "other"},
		{"tunnel.portal.relayUrl": "https://portal.example.com"}, {"tunnel.portal.serviceName": "box"},
		{"tunnel.portal.relayUrl": ""}, {"tunnel.portal.keyless": true}, {"tunnel.portal.keyless": false},
		{"tunnel.portal.tlsCertFile": "/d.pem", "tunnel.portal.tlsKeyFile": "/l.pem"}, {"tunnel.portal.tlsCertFile": "", "tunnel.portal.tlsKeyFile": ""},
		{"tunnel.portal.monitor.enabled": false}, {"tunnel.portal.monitor.dnsResolver": "8.8.8.8:53"}, {"tunnel.portal.monitor.baselineFile": "/b.json"},
		{"snapCompact.enabled": false}, {"snapCompact.mode": "file_only"}, {"snapCompact.frameSize": 1024}, {"snapCompact.minTokens": 7},
		{"snapCompact.minSavingsPct": 33}, {"snapCompact.fontPath": "/f.ttf"},
		{"roots": []string{}}, {"roots": []string{a}}, {"roots": []string{b}}, {"roots": []string{a, b}}, {"activeRoot": a}, {"activeRoot": ""},
	}
	risks := []settings.Risk{settings.RiskWrite, settings.RiskShell, settings.RiskPush, settings.RiskSecrets, settings.RiskProxy, settings.RiskRelay, settings.RiskPortal, settings.RiskReadOnly, "keyless"}
	for name, state := range states {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, dir := newService(t, nil)
			cfg := onDisk(t, dir)
			state(cfg)
			if err := config.SaveAtomic(dir, cfg); err != nil {
				t.Fatal(err)
			}
			undone := 0
			for _, edit := range edits {
				before := onDisk(t, dir)
				res, err := s.Save(t.Context(), profile, vals(t, edit), risks)
				if err != nil || res.UndoID == "" {
					continue // not possible or no change from this state
				}
				if _, err := s.Undo(t.Context(), profile, res.UndoID); err != nil {
					t.Errorf("%v: undo: %v", edit, err)
				}
				undone++
				if changed := settings.Changed(before, onDisk(t, dir)); len(changed) > 0 {
					got, _ := json.Marshal(onDisk(t, dir))
					t.Errorf("%v: the undo did not bring back %v: %s", edit, changed, got)
				}
				if err := config.SaveAtomic(dir, before); err != nil {
					t.Fatal(err)
				}
			}
			if undone < 30 {
				t.Errorf("only %d changes were undone", undone)
			}
		})
	}
}
