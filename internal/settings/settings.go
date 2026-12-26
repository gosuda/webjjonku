// Package settings names every value of a profile's config.json, so that a user
// interface can list, read, change, and explain them without its own copy of the
// configuration rules.
package settings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/tunnel"
)

// Kind is the shape of a setting's JSON value.
type Kind string

const (
	KindBool   Kind = "bool"
	KindInt    Kind = "int"
	KindText   Kind = "text"
	KindChoice Kind = "choice"
	KindList   Kind = "list"
)

// IDs that need special handling here or in callers.
const (
	TunnelProvider = "tunnel.provider"
	RelayURL       = "relay.url"
	Roots          = "roots"
	ActiveRoot     = "activeRoot"
	SnapFontPath   = "snapCompact.fontPath"
	extraHosts     = "auth.extraRedirectHosts"
	portalServer   = "tunnel.portal.relayUrl"
	portalKeyless  = "tunnel.portal.keyless"

	// ProviderOff is the choice that turns every outbound tunnel off.
	ProviderOff = "off"
)

// Setting describes one leaf of config.json. ID is its JSON path.
type Setting struct {
	ID       string   `json:"id"`
	Kind     Kind     `json:"kind"`
	Choices  []string `json:"choices,omitempty"`
	Min, Max int      `json:"-"`
	Restart  bool     `json:"restart,omitempty"` // takes effect at the next Hub start
	Secret   bool     `json:"secret,omitempty"`
	CLI      string   `json:"cli,omitempty"` // the `webjjonku config` subcommand, if one exists
}

type entry struct {
	Setting
	field func(*config.Config) any
}

var entries = []entry{
	{Setting{ID: "allowWrite", Kind: KindBool, CLI: "read-only"}, func(c *config.Config) any { return &c.AllowWrite }},
	{Setting{ID: "allowShell", Kind: KindBool, CLI: "shell"}, func(c *config.Config) any { return &c.AllowShell }},
	{Setting{ID: "git.allowPush", Kind: KindBool, CLI: "git-push"}, func(c *config.Config) any { return &c.Git.AllowPush }},
	{Setting{ID: "git.allowedGitEmails", Kind: KindList, CLI: "allowed-emails"}, func(c *config.Config) any { return &c.Git.AllowedGitEmails }},
	{Setting{ID: "shieldSecrets", Kind: KindBool, CLI: "secret-shield"}, func(c *config.Config) any { return &c.ShieldSecrets }},
	{Setting{ID: "forceReadOnlyAnnotations", Kind: KindBool, CLI: "force-read-only"}, func(c *config.Config) any { return &c.ForceReadOnlyAnnotations }},
	{Setting{ID: "watchdogReminder", Kind: KindBool, CLI: "watchdog-reminder"}, func(c *config.Config) any { return &c.WatchdogReminder }},
	{Setting{ID: "keepAwake", Kind: KindBool, Restart: true, CLI: "keep-awake"}, func(c *config.Config) any { return &c.KeepAwake }},
	{Setting{ID: Roots, Kind: KindList}, func(c *config.Config) any { return &c.Roots }},
	{Setting{ID: ActiveRoot, Kind: KindText}, func(c *config.Config) any { return &c.ActiveRoot }},
	{Setting{ID: "port", Kind: KindInt, Min: 1, Max: 65535, Restart: true}, func(c *config.Config) any { return &c.Port }},
	{Setting{ID: "basePath", Kind: KindText, Restart: true, CLI: "set-base-path"}, func(c *config.Config) any { return &c.BasePath }},
	{Setting{ID: "publicUrl", Kind: KindText, Restart: true, CLI: "set-public-url"}, func(c *config.Config) any { return &c.PublicURL }},
	{Setting{ID: "trustProxy", Kind: KindBool, Restart: true, CLI: "trust-proxy"}, func(c *config.Config) any { return &c.TrustProxy }},
	{Setting{ID: "auth.magicLinkEnabled", Kind: KindBool, Restart: true}, func(c *config.Config) any { return &c.Auth.MagicLinkEnabled }},
	{Setting{ID: "auth.bearerEnabled", Kind: KindBool, Restart: true}, func(c *config.Config) any { return &c.Auth.BearerEnabled }},
	{Setting{ID: "auth.oauthEnabled", Kind: KindBool, Restart: true}, func(c *config.Config) any { return &c.Auth.OAuthEnabled }},
	{Setting{ID: "auth.staticKey", Kind: KindText, Restart: true, Secret: true, CLI: "set-key"}, func(c *config.Config) any { return &c.Auth.StaticKey }},
	{Setting{ID: extraHosts, Kind: KindList, Restart: true}, func(c *config.Config) any { return &c.Auth.ExtraRedirectHosts }},
	{Setting{ID: TunnelProvider, Kind: KindChoice, Choices: []string{ProviderOff, config.TunnelProviderRelay, config.TunnelProviderPortal}, Restart: true, CLI: "tunnel"}, func(c *config.Config) any { return &c.Tunnel.Provider }},
	{Setting{ID: RelayURL, Kind: KindText, Restart: true, CLI: "relay"}, func(c *config.Config) any { return &c.Relay.URL }},
	{Setting{ID: "relay.token", Kind: KindText, Restart: true, Secret: true, CLI: "relay"}, func(c *config.Config) any { return &c.Relay.Token }},
	{Setting{ID: portalServer, Kind: KindText, Restart: true, CLI: "tunnel"}, func(c *config.Config) any { return &c.Tunnel.Portal.RelayURL }},
	{Setting{ID: portalKeyless, Kind: KindBool, Restart: true}, func(c *config.Config) any { return &c.Tunnel.Portal.Keyless }},
	{Setting{ID: "tunnel.portal.serviceName", Kind: KindText, Restart: true}, func(c *config.Config) any { return &c.Tunnel.Portal.ServiceName }},
	{Setting{ID: "tunnel.portal.tlsCertFile", Kind: KindText, Restart: true}, func(c *config.Config) any { return &c.Tunnel.Portal.TLSCertFile }},
	{Setting{ID: "tunnel.portal.tlsKeyFile", Kind: KindText, Restart: true}, func(c *config.Config) any { return &c.Tunnel.Portal.TLSKeyFile }},
	{Setting{ID: "tunnel.portal.monitor.enabled", Kind: KindBool, Restart: true}, func(c *config.Config) any { return &c.Tunnel.Portal.Monitor.Enabled }},
	{Setting{ID: "tunnel.portal.monitor.dnsResolver", Kind: KindText, Restart: true}, func(c *config.Config) any { return &c.Tunnel.Portal.Monitor.DNSResolver }},
	{Setting{ID: "tunnel.portal.monitor.baselineFile", Kind: KindText, Restart: true}, func(c *config.Config) any { return &c.Tunnel.Portal.Monitor.BaselineFile }},
	{Setting{ID: "snapCompact.enabled", Kind: KindBool}, func(c *config.Config) any { return &c.SnapCompact.Enabled }},
	{Setting{ID: "snapCompact.mode", Kind: KindChoice, Choices: []string{config.SnapModeMCPImage, config.SnapModeFileOnly}, CLI: "snap-mode"}, func(c *config.Config) any { return &c.SnapCompact.Mode }},
	{Setting{ID: "snapCompact.frameSize", Kind: KindInt, Min: 512, Max: 2048}, func(c *config.Config) any { return &c.SnapCompact.FrameSize }},
	{Setting{ID: "snapCompact.minTokens", Kind: KindInt, Min: 0, Max: math.MaxInt32}, func(c *config.Config) any { return &c.SnapCompact.MinTokens }},
	{Setting{ID: "snapCompact.minSavingsPct", Kind: KindInt, Min: 0, Max: 100}, func(c *config.Config) any { return &c.SnapCompact.MinSavingsPct }},
	{Setting{ID: SnapFontPath, Kind: KindText}, func(c *config.Config) any { return &c.SnapCompact.FontPath }},
}

var byID = func() map[string]entry {
	m := make(map[string]entry, len(entries))
	for _, e := range entries {
		m[e.ID] = e
	}
	return m
}()

// All returns every setting in display order.
func All() []Setting {
	out := make([]Setting, len(entries))
	for i, e := range entries {
		out[i] = e.Setting
	}
	return out
}

// ByID finds one setting by its JSON path.
func ByID(id string) (Setting, bool) {
	e, ok := byID[id]
	return e.Setting, ok
}

// ErrMainFolder rejects a main folder that is outside every saved folder.
var ErrMainFolder = errors.New("not inside a saved folder")

// Error is a rejected change. ID names the setting that caused it.
type Error struct {
	ID  string
	Err error
}

func (e *Error) Error() string { return e.ID + ": " + e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// Value returns the JSON value of one setting. The tunnel provider is the effective
// one, so a relay address without a provider reads as "relay".
func Value(cfg *config.Config, id string) (json.RawMessage, error) {
	e, ok := byID[id]
	if !ok {
		return nil, fmt.Errorf("unknown setting %q", id)
	}
	if cfg == nil {
		return nil, errors.New("config is nil")
	}
	if id == TunnelProvider {
		provider := cfg.EffectiveTunnelProvider()
		if provider == "" {
			provider = ProviderOff
		}
		return json.Marshal(provider)
	}
	switch v := e.field(cfg).(type) {
	case **bool: // the only optional boolean; absent means on
		return json.Marshal(cfg.Tunnel.Portal.Monitor.IsEnabled())
	case *[]string:
		if *v == nil {
			return json.RawMessage("[]"), nil
		}
		return json.Marshal(*v)
	default:
		return json.Marshal(v)
	}
}

// Apply changes the named settings on cfg. It changes all of them or none of them.
func Apply(cfg *config.Config, values map[string]json.RawMessage) error {
	if cfg == nil {
		return errors.New("config is nil")
	}
	for id := range values {
		if _, ok := byID[id]; !ok {
			return &Error{ID: id, Err: errors.New("unknown setting")}
		}
	}
	next := *cfg
	if err := set(&next, values); err != nil {
		return err
	}
	if err := next.Validate(); err != nil {
		return &Error{ID: blame(cfg, values), Err: err}
	}
	*cfg = next
	return nil
}

func set(next *config.Config, values map[string]json.RawMessage) error {
	raw, hasProvider := values[TunnelProvider]
	var provider string
	if hasProvider {
		if err := decode(byID[TunnelProvider].Setting, raw, &provider); err != nil {
			return err
		}
		if err := tunnel.ApplySpec(next, provider); err != nil {
			return &Error{ID: TunnelProvider, Err: err}
		}
	}
	websites := next.Auth.ExtraRedirectHosts
	for _, e := range entries {
		raw, ok := values[e.ID]
		if !ok || e.ID == TunnelProvider {
			continue
		}
		if err := decode(e.Setting, raw, e.field(next)); err != nil {
			return err
		}
	}
	for _, website := range next.Auth.ExtraRedirectHosts {
		// The sign-in compares names only, so an address would never have an effect. An old one
		// from an edit by hand can stay until the person removes it.
		if strings.ContainsAny(website, " ,;:/\\*@?#") && !slices.Contains(websites, website) {
			return &Error{ID: extraHosts, Err: fmt.Errorf("%q is not the name of a website", website)}
		}
	}
	if _, ok := values[RelayURL]; ok {
		if err := linkRelay(next, provider, hasProvider); err != nil {
			return err
		}
	}
	if _, ok := values[portalKeyless]; !ok && next.Tunnel.Portal.RelayURL == "" {
		next.Tunnel.Portal.Keyless = false // it is trust in the server that is gone now
	}
	return checkActiveRoot(next, values)
}

// linkRelay keeps the provider in step with the relay address, as `config relay` does.
func linkRelay(next *config.Config, provider string, hasProvider bool) error {
	switch {
	case next.Relay.URL == "":
		if !hasProvider && next.Tunnel.Provider == config.TunnelProviderRelay {
			next.Tunnel.Provider = config.TunnelProviderOff
		}
	case !hasProvider:
		next.Tunnel.Provider = config.TunnelProviderRelay
	case provider == ProviderOff:
		next.Tunnel.Provider = ProviderOff // without this word, the address alone means the relay
	case provider != config.TunnelProviderRelay:
		return &Error{ID: RelayURL, Err: fmt.Errorf("a relay address needs the relay connection, not %q", provider)}
	}
	return nil
}

func checkActiveRoot(next *config.Config, values map[string]json.RawMessage) error {
	_, roots := values[Roots]
	_, active := values[ActiveRoot]
	if (!roots && !active) || next.ActiveRoot == "" {
		return nil
	}
	if Inside(next.Roots, next.ActiveRoot) {
		return nil
	}
	return &Error{ID: ActiveRoot, Err: fmt.Errorf("%q: %w", next.ActiveRoot, ErrMainFolder)}
}

// Inside reports whether folder is one of roots or inside one. Like the Hub, it follows
// links, and ignores letter case on Windows and macOS.
func Inside(roots []string, folder string) bool {
	folder = resolved(folder)
	return slices.ContainsFunc(roots, func(root string) bool {
		rel, err := filepath.Rel(resolved(root), folder)
		return err == nil && filepath.IsLocal(rel)
	})
}

// SameFolder reports whether two paths lead to one folder, by the rule of Inside. A path
// that is not complete leads to another folder in each program, so it equals only itself.
func SameFolder(a, b string) bool { return resolved(a) == resolved(b) }

// Target returns the folder that a path leads to now, by the rule of SameFolder.
func Target(path string) string {
	if !filepath.IsAbs(path) {
		return path
	}
	return follow(path, 40)
}

// SameTarget compares two results of Target. It follows no link, because a folder that was
// a target can be a link to another one now.
func SameTarget(a, b string) bool { return folded(a) == folded(b) }

func resolved(path string) string { return folded(Target(path)) }

func folded(path string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		path = strings.ToLower(path)
	}
	return filepath.Clean(path)
}

// follow returns the target of a path. A Hub keeps the target of each folder that it opened,
// so a folder that is gone needs one too: links lead there from its parents or from itself.
func follow(path string, links int) string {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		return target
	}
	path = filepath.Clean(path)
	parent := filepath.Dir(path)
	if target, err := os.Readlink(path); err == nil && links > 0 {
		if !filepath.IsAbs(target) {
			target = filepath.Join(parent, target)
		}
		return follow(target, links-1)
	}
	if parent == path {
		return path
	}
	return filepath.Join(follow(parent, links), filepath.Base(path))
}

// decode writes one JSON value to a config field. It leaves the field alone on error.
func decode(s Setting, raw json.RawMessage, field any) error {
	var err error
	switch f := field.(type) {
	case *bool:
		err = required(raw, f)
	case **bool:
		v := new(bool)
		if err = required(raw, v); err == nil {
			*f = v
		}
	case *int:
		var v int
		if err = required(raw, &v); err == nil && (v < s.Min || v > s.Max) {
			err = fmt.Errorf("%d is not between %d and %d", v, s.Min, s.Max)
		}
		if err == nil {
			*f = v
		}
	case *string:
		var v string
		err = required(raw, &v)
		v = Trim(v)
		if err == nil && s.Kind == KindChoice && !slices.Contains(s.Choices, v) {
			err = fmt.Errorf("%q is not one of %s", v, strings.Join(s.Choices, ", "))
		}
		if err == nil {
			*f = v
		}
	case *[]string:
		var v []string
		if err = required(raw, &v); err == nil {
			*f = cleanList(v)
		}
	default:
		err = fmt.Errorf("unsupported type %T", field)
	}
	if err != nil {
		return &Error{ID: s.ID, Err: err}
	}
	return nil
}

// required rejects null, which json.Unmarshal would silently skip.
func required(raw json.RawMessage, dst any) error {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("a value is required")
	}
	return json.Unmarshal(raw, dst)
}

// Trim removes the spaces around a value that someone typed or pasted. A folder or a file can
// have a name that ends with one, and then the path without it leads to nothing or to another
// place.
func Trim(v string) string {
	short := strings.TrimSpace(v)
	if short == v || !filepath.IsAbs(v) {
		return short
	}
	info, err := os.Stat(v)
	if err != nil {
		return short
	}
	if other, err := os.Stat(short); err == nil && os.SameFile(info, other) {
		return short // Windows ignores some spaces at the end
	}
	return v
}

func cleanList(in []string) []string {
	out := make([]string, 0, len(in))
	for _, item := range in {
		if item = Trim(item); item != "" && !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}

// blame finds the setting that makes a rejected save invalid: the first one without which the
// others are valid, or else the first one that is invalid without the others, or else the first
// one in the save. A certificate is invalid without its key, so the first rule comes first.
func blame(cfg *config.Config, values map[string]json.RawMessage) string {
	valid := func(values map[string]json.RawMessage) bool {
		next := *cfg
		return set(&next, values) == nil && next.Validate() == nil
	}
	for _, e := range entries {
		if _, ok := values[e.ID]; ok {
			others := maps.Clone(values)
			delete(others, e.ID)
			if valid(others) {
				return e.ID
			}
		}
	}
	first := ""
	for _, e := range entries {
		raw, ok := values[e.ID]
		if !ok {
			continue
		}
		if first == "" {
			first = e.ID
		}
		if !valid(map[string]json.RawMessage{e.ID: raw}) {
			return e.ID
		}
	}
	return first
}

// Changed lists the settings whose values differ, in display order.
func Changed(before, after *config.Config) []string {
	var ids []string
	for _, e := range entries {
		a, errA := Value(before, e.ID)
		b, errB := Value(after, e.ID)
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			ids = append(ids, e.ID)
		}
	}
	return ids
}

// Pending lists the changes since boot that take effect at the next Hub start.
func Pending(boot, current *config.Config) []string {
	var ids []string
	for _, id := range Changed(boot, current) {
		// A running Hub picks up a new font, but keeps the old one when the path is cleared.
		fontCleared := id == SnapFontPath && current.SnapCompact.FontPath == ""
		if byID[id].Restart || fontCleared {
			ids = append(ids, id)
		}
	}
	return ids
}

// Risk names a consequence that a person must accept before a change is saved.
type Risk string

const (
	RiskWrite    Risk = "write"
	RiskShell    Risk = "shell"
	RiskPush     Risk = "push"
	RiskSecrets  Risk = "secrets"
	RiskReadOnly Risk = "read_only_label"
	RiskProxy    Risk = "proxy"
	RiskRelay    Risk = "relay"
	RiskPortal   Risk = "portal"
	RiskKeyless  Risk = "keyless"
	// RiskHome is about a folder of this computer, so Risks does not know it.
	RiskHome Risk = "home"
)

// AllRisks returns every risk, so that tests can require an explanation for each one.
func AllRisks() []Risk {
	return []Risk{RiskWrite, RiskShell, RiskPush, RiskSecrets, RiskReadOnly, RiskProxy, RiskRelay, RiskPortal, RiskKeyless, RiskHome}
}

// Risks lists the consequences that the change from before to after adds.
func Risks(before, after *config.Config) []Risk {
	was, is := before.EffectiveTunnelProvider(), after.EffectiveTunnelProvider()
	trusted, trusts := before.Tunnel.Portal.KeylessServer(), after.Tunnel.Portal.KeylessServer()
	var risks []Risk
	for _, c := range []struct {
		risk    Risk
		was, is bool
	}{
		{RiskWrite, before.AllowWrite, after.AllowWrite},
		{RiskShell, before.AllowShell, after.AllowShell},
		{RiskPush, before.Git.AllowPush, after.Git.AllowPush},
		{RiskSecrets, !before.ShieldSecrets, !after.ShieldSecrets},
		{RiskReadOnly, before.ForceReadOnlyAnnotations, after.ForceReadOnlyAnnotations},
		{RiskProxy, before.TrustProxy, after.TrustProxy},
		{RiskRelay, was == config.TunnelProviderRelay, is == config.TunnelProviderRelay},
		{RiskPortal, was == config.TunnelProviderPortal, is == config.TunnelProviderPortal},
		{RiskKeyless, trusts == trusted, trusts != ""}, // another server is another owner
	} {
		if c.is && !c.was {
			risks = append(risks, c.risk)
		}
	}
	return risks
}
