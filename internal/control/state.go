package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"

	"gosuda.org/webjjonku/internal/auth"
	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/lock"
	"gosuda.org/webjjonku/internal/security"
	"gosuda.org/webjjonku/internal/settings"
)

// State implements controlapi.API. It does not wait for a running operation.
func (s *Service) State(ctx context.Context, name string) (api.State, error) {
	p, err := s.profile(name)
	if err != nil {
		return api.State{}, err
	}
	choices := s.choices()
	out := api.State{
		Profile:     p.name,
		ConfigDir:   p.dir,
		Version:     s.opts.Version,
		Platform:    runtime.GOOS,
		Phase:       p.currentPhase(),
		Credentials: hub.NotableEnvKeys(security.ScrubEnv(s.opts.Environ())),
		Language:    choices.Language,
		AutoStart:   choices.AutoStart[p.name],
		Update:      s.updateState(),
	}
	out.HomeDir, _ = os.UserHomeDir()
	if out.Profiles, err = s.listProfiles(ctx); err != nil {
		return api.State{}, internal(err)
	}

	var st *hub.Status
	if out.Phase == "" {
		out.Phase = api.PhaseOffline
		if st, err = p.live(ctx); err != nil {
			out.NoAnswer = err.Error()
			if info, _, _ := lock.ReadLive(p.dir); info != nil {
				out.PID = info.PID
			}
		}
	}
	if st != nil && st.Config != nil {
		out.Phase = api.PhaseRunning
		p.setStartProblem(nil)
		out.Values = values(st.Config)
		cfg, err := p.load()
		if err != nil {
			out.ConfigError, _ = errors.AsType[*api.Error](err)
			cfg = st.Config
		} else {
			// These two are the list for the next start. Folders shows what is open now.
			for _, id := range []string{settings.Roots, settings.ActiveRoot} {
				out.Values[id], _ = settings.Value(cfg, id)
			}
			out.StartOverrides = settings.Changed(cfg, st.Config)
			out.RestartRisks = settings.Risks(st.Config, cfg)
		}
		p.fillLive(&out, st)
		out.Folders = s.folders(p, st, st.Config, cfg.Roots)
		return out, nil
	}

	p.mu.Lock()
	out.StartProblem = p.startProblem
	p.mu.Unlock()
	cfg, err := p.load()
	if err != nil {
		out.ConfigError, _ = errors.AsType[*api.Error](err)
		return out, nil
	}
	out.Values = values(cfg)
	provider := cfg.EffectiveTunnelProvider()
	signIn := hub.EffectiveAuth(cfg.Auth, provider)
	out.Port = cfg.Port
	out.LocalURL = "http://127.0.0.1:" + strconv.Itoa(cfg.Port)
	out.PublicURL = hub.OfflineBaseURL(cfg, p.name, provider)
	out.MCPURL = out.PublicURL + "/mcp"
	out.Tunnel.Provider = provider
	out.SignIn = api.SignIn{
		MagicLink: signIn.MagicLinkEnabled, Bearer: signIn.BearerEnabled, OAuth: signIn.OAuthEnabled,
		PinnedKey: signIn.StaticKey != "",
	}
	out.Folders = s.folders(p, nil, cfg, cfg.Roots)
	return out, nil
}

func (p *profile) fillLive(out *api.State, st *hub.Status) {
	out.RestartPending, out.PID = st.RestartPending, st.PID
	out.Port, out.LocalURL, out.PublicURL, out.MCPURL = st.Port, st.LocalBaseURL, st.PublicBaseURL, st.MCPURL
	out.Tunnel = api.Tunnel{
		Provider: st.TunnelProvider, State: st.TunnelState, Connected: st.RelayConnected,
		Relay: st.RelayURL, Problem: p.problem(st.TunnelState),
	}
	out.SignIn = api.SignIn{
		MagicLink: st.Auth.MagicLinkEnabled, Bearer: st.Auth.BearerEnabled, OAuth: st.Auth.OAuthEnabled,
		PinnedKey: st.Auth.UsingStaticKey,
	}
	if st.AcceptsSettings {
		out.SignIn.Clients = &st.Auth.SignedInClients
	}
}

// problem returns why the outside connection does not work. The Hub writes down each
// reason, and the file is read again only after a change.
func (p *profile) problem(state string) string {
	switch state {
	case "warning", "disconnected", "failed":
	default:
		return ""
	}
	info, err := os.Stat(filepath.Join(p.dir, failure.DefaultFileName))
	if err != nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.relayLog.size != info.Size() || !p.relayLog.time.Equal(info.ModTime()) {
		p.relayLog = relayLog{size: info.Size(), time: info.ModTime()}
		if records, err := failure.LoadRecords(p.dir, 1, failure.ClassRelay); err == nil && len(records) > 0 {
			p.relayLog.newest = records[0].Error
		}
	}
	return p.relayLog.newest
}

// values returns every setting, with secrets reduced to whether they are set.
func values(cfg *config.Config) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage)
	for _, setting := range settings.All() {
		v, err := settings.Value(cfg, setting.ID)
		if err != nil {
			continue
		}
		if setting.Secret {
			v, _ = json.Marshal(api.SecretValue{Set: !bytes.Equal(v, []byte(`""`))})
		}
		out[setting.ID] = v
	}
	return out
}

func (s *Service) profileNames() ([]string, error) {
	base, err := hub.ResolveConfigDir(s.opts.BaseConfigDir, hub.DefaultProfile)
	if err != nil {
		return nil, err
	}
	names := []string{hub.DefaultProfile}
	entries, err := os.ReadDir(filepath.Join(base, "profiles"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() && config.ValidateProfile(e.Name()) == nil && e.Name() != hub.DefaultProfile {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// saved is what a change starts from and leads to. A running Hub can have other values
// than config.json, because its start command can change them for one run.
type saved struct {
	st         *hub.Status    // nil when the Hub is offline
	live, disk *config.Config // the same when the Hub is offline
}

func (p *profile) saved(ctx context.Context) (saved, error) {
	live, st, err := p.config(ctx)
	if err != nil {
		return saved{}, err
	}
	v := saved{st, live, live}
	if st != nil {
		v.disk, err = p.load()
	}
	return v, err
}

func (v saved) with(vals map[string]json.RawMessage) (saved, error) {
	live, disk := *v.live, *v.disk
	if err := errors.Join(settings.Apply(&live, vals), settings.Apply(&disk, vals)); err != nil {
		return saved{}, rejected(err)
	}
	return saved{v.st, &live, &disk}, nil
}

// withFolders completes a change of the saved folders or of the main folder. A Hub that
// started with other folders gets both saved values, because one alone may not fit its own.
// The main folder leaves together with the saved folder that holds it. Two spellings of one
// folder are one folder.
func (v saved) withFolders(vals map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	_, roots := vals[settings.Roots]
	_, active := vals[settings.ActiveRoot]
	vals = maps.Clone(vals)
	var kept []string
	if roots && json.Unmarshal(vals[settings.Roots], &kept) == nil && len(kept) > 0 {
		var once []string
		for _, folder := range kept {
			if !contains(once, folder) {
				once = append(once, folder)
			}
		}
		kept = once
		vals[settings.Roots], _ = json.Marshal(kept)
	}
	if roots == active {
		return vals, nil
	}
	missing := settings.Roots
	if roots {
		missing = settings.ActiveRoot
	}
	value, err := settings.Value(v.disk, missing)
	if err != nil {
		return nil, err
	}
	if roots && !settings.Inside(kept, v.disk.ActiveRoot) {
		value = json.RawMessage(`""`)
	}
	vals[missing] = value
	return vals, nil
}

func (v saved) changed(after saved) []string {
	return union(settings.Changed(v.live, after.live), settings.Changed(v.disk, after.disk))
}

func union[T comparable](a, b []T) []T {
	for _, x := range b {
		if !slices.Contains(a, x) {
			a = append(a, x)
		}
	}
	return a
}

// Save implements controlapi.API.
func (s *Service) Save(ctx context.Context, name string, vals map[string]json.RawMessage, confirmed []settings.Risk) (api.SaveResult, error) {
	var out api.SaveResult
	err := s.run(ctx, name, func(ctx context.Context, p *profile) error {
		before, err := p.saved(ctx)
		if err != nil {
			return err
		}
		vals, err := before.withFolders(vals)
		if err != nil {
			return err
		}
		after, err := before.with(vals)
		if err != nil {
			return err
		}
		risks := union(settings.Risks(before.live, after.live), settings.Risks(before.disk, after.disk))
		risks = append(risks, homeRisk(newFolders(before, after))...)
		if err := unconfirmed(risks, confirmed); err != nil {
			return err
		}
		if out, err = s.write(ctx, p, before, after, vals); err != nil || len(out.Changed) == 0 {
			return err
		}
		p.setStartProblem(nil)
		if err := p.release(ctx, newFolders(after, before)); err != nil {
			return err
		}
		autoStart := len(newFolders(before, after)) > 0 && s.firstAutoStart(p.name)
		// An undo writes the earlier values of config.json. For a value that the Hub had
		// only for this run and uses at once, that would not bring back what it did. The
		// folders of a run are not such a value, because a save leaves them open. A file that
		// stays the same has no earlier value.
		ofOneRun := slices.DeleteFunc(settings.Changed(before.disk, before.live), func(id string) bool {
			setting, _ := settings.ByID(id)
			return setting.Restart || id == settings.Roots || id == settings.ActiveRoot
		})
		if !overlap(out.Changed, ofOneRun) && len(settings.Changed(before.disk, after.disk)) > 0 {
			out.UndoID = p.remember(before.disk, after.disk, out.Changed, undoEntry{autoStart: autoStart})
		}
		return nil
	})
	return out, err
}

// Undo implements controlapi.API. It asks for no confirmation, because it only returns
// to the state just before the person's own change.
func (s *Service) Undo(ctx context.Context, name, undoID string) (api.SaveResult, error) {
	var out api.SaveResult
	err := s.run(ctx, name, func(ctx context.Context, p *profile) error {
		i := slices.IndexFunc(p.undo, func(u undoEntry) bool { return u.id == undoID })
		if i < 0 {
			return fail(api.CodeUndoExpired, "this change is too old")
		}
		entry := p.undo[i]
		before, err := p.saved(ctx)
		if err != nil {
			return err
		}
		for id, value := range entry.after {
			for _, cfg := range []*config.Config{before.live, before.disk} {
				if now, err := settings.Value(cfg, id); err != nil || !bytes.Equal(now, value) {
					return &api.Error{Code: api.CodeUndoExpired, Field: id, Message: "the setting changed again"}
				}
			}
		}
		after, err := before.with(entry.before)
		if err != nil {
			return err
		}
		if out, err = s.write(ctx, p, before, after, entry.before); err != nil {
			return err
		}
		p.setStartProblem(nil)
		p.undo = slices.Delete(p.undo, i, i+1)
		if entry.autoStart {
			return s.choose(func(c *panelChoices) {
				if c.AutoStart[p.name] { // An "off" is a later choice of the person.
					delete(c.AutoStart, p.name)
				}
			})
		}
		return nil
	})
	return out, err
}

func rejected(err error) error {
	bad, ok := errors.AsType[*settings.Error](err)
	if !ok {
		return err
	}
	code := api.CodeInvalidValue
	if errors.Is(err, settings.ErrMainFolder) {
		code = api.CodeMainFolder
	}
	return &api.Error{Code: code, Field: bad.ID, Message: bad.Err.Error()}
}

// write saves vals through the running Hub, or to the file when the Hub is offline.
func (s *Service) write(ctx context.Context, p *profile, before, after saved, vals map[string]json.RawMessage) (api.SaveResult, error) {
	changed := before.changed(after)
	if len(changed) == 0 {
		return api.SaveResult{}, nil
	}
	if err := p.canOpen(newFolders(before, after), ""); err != nil {
		return api.SaveResult{}, &api.Error{Code: api.CodeFolderMissing, Field: settings.Roots, Message: err.Error()}
	}
	st := before.st
	if st == nil {
		err := config.SaveAtomic(p.dir, after.disk)
		if err != nil {
			return api.SaveResult{}, err
		}
		// Another program may have started a Hub that read the file before this save.
		if st, err = p.running(ctx); err != nil {
			return api.SaveResult{}, err
		}
		if st == nil || st.Config == nil || !overlap(changed, settings.Changed(st.Config, after.disk)) {
			return api.SaveResult{Changed: changed}, nil
		}
		// A Hub compares each change with the file, so the file must not have it yet.
		if err := config.SaveAtomic(p.dir, before.disk); err != nil {
			return api.SaveResult{}, err
		}
	}
	if !st.AcceptsSettings {
		return api.SaveResult{}, fail(api.CodeHubOutdated, "the running hub is an older version")
	}
	st, err := hub.SendConfigPatch(ctx, p.dir, hub.ConfigPatch{Settings: vals})
	if err != nil {
		return api.SaveResult{}, err
	}
	pending := slices.DeleteFunc(slices.Clone(changed), func(id string) bool {
		return !slices.Contains(st.RestartPending, id)
	})
	return api.SaveResult{Changed: changed, Pending: pending}, nil
}

// newFolders returns the saved folders that a change adds.
func newFolders(before, after saved) []string {
	return slices.DeleteFunc(slices.Clone(after.disk.Roots), func(root string) bool {
		return slices.Contains(before.disk.Roots, root)
	})
}

func overlap(a, b []string) bool {
	return slices.ContainsFunc(a, func(id string) bool { return slices.Contains(b, id) })
}

// remember keeps what one save changed. The values can be secrets, so they stay here.
func (p *profile) remember(before, after *config.Config, changed []string, entry undoEntry) string {
	entry.before, entry.after = map[string]json.RawMessage{}, map[string]json.RawMessage{}
	// One of these alone can change the other one, see settings.Apply.
	if connection := []string{settings.TunnelProvider, settings.RelayURL}; overlap(changed, connection) {
		changed = union(slices.Clone(changed), connection)
	}
	for _, id := range changed {
		entry.before[id], _ = settings.Value(before, id)
		entry.after[id], _ = settings.Value(after, id)
	}
	p.undoSeq++
	entry.id = strconv.Itoa(p.undoSeq)
	p.undo = append(p.undo, entry)
	if len(p.undo) > maxUndo {
		p.undo = slices.Delete(p.undo, 0, len(p.undo)-maxUndo)
	}
	return entry.id
}

// Secrets implements controlapi.API.
func (s *Service) Secrets(ctx context.Context, name string) (api.Secrets, error) {
	out := api.Secrets{Settings: map[string]string{}}
	err := s.run(ctx, name, func(ctx context.Context, p *profile) error {
		cfg, st, err := p.config(ctx)
		if err != nil {
			return err
		}
		for _, setting := range settings.All() {
			if !setting.Secret {
				continue
			}
			raw, err := settings.Value(cfg, setting.ID)
			if err != nil {
				return err
			}
			var value string
			if err := json.Unmarshal(raw, &value); err != nil {
				return err
			}
			if value != "" {
				out.Settings[setting.ID] = value
			}
		}
		if st != nil {
			out.Ready, out.MagicURL, out.BearerKey, out.ApproveKey = true, st.MagicURL, st.BearerKey, st.ApproveKey
			return nil
		}
		// An engine would create the keys, and reading must not change anything.
		if _, err := os.Stat(filepath.Join(p.dir, auth.StateFileName)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		return p.withOfflineAuth(cfg, func(e *auth.Engine) error {
			out.Ready, out.MagicURL, out.BearerKey, out.ApproveKey = true, e.MagicURL(), e.BearerKey(), e.ApproveKey()
			return nil
		})
	})
	return out, err
}

// changeAuth changes the keys or the sign-ins: in the running Hub, or else in the files. A
// Hub that starts meanwhile can have read them before, so it makes the change too.
func (p *profile) changeAuth(ctx context.Context, cfg *config.Config, st *hub.Status, offline func(*auth.Engine) error, live func(context.Context, string) (*hub.Status, error)) error {
	if st == nil {
		if err := p.withOfflineAuth(cfg, offline); err != nil {
			return err
		}
		var err error
		if st, err = p.running(ctx); err != nil || st == nil {
			return err
		}
	}
	_, err := live(ctx, p.dir)
	return err
}

func (p *profile) withOfflineAuth(cfg *config.Config, use func(*auth.Engine) error) error {
	provider := cfg.EffectiveTunnelProvider()
	engine, err := auth.NewEngine(auth.Options{
		ConfigDir: p.dir, Profile: p.name,
		PublicBaseURL: hub.OfflineBaseURL(cfg, p.name, provider),
		AuthConfig:    hub.EffectiveAuth(cfg.Auth, provider),
		TrustProxy:    cfg.TrustProxy,
	})
	if err != nil {
		return err
	}
	return errors.Join(use(engine), engine.Close())
}

// RotateKeys implements controlapi.API.
func (s *Service) RotateKeys(ctx context.Context, name string) error {
	return s.run(ctx, name, func(ctx context.Context, p *profile) error {
		cfg, st, err := p.config(ctx)
		if err != nil {
			return err
		}
		if (st != nil && st.Auth.UsingStaticKey) || (st == nil && cfg.Auth.StaticKey != "") {
			return &api.Error{Code: api.CodeStaticKeyPinned, Field: "auth.staticKey"}
		}
		return p.changeAuth(ctx, cfg, st, func(e *auth.Engine) error {
			_, _, _, err := e.RotateKeys()
			return err
		}, hub.SendRotateKeys)
	})
}

// RevokeTokens implements controlapi.API.
func (s *Service) RevokeTokens(ctx context.Context, name string) error {
	return s.run(ctx, name, func(ctx context.Context, p *profile) error {
		cfg, st, err := p.config(ctx)
		if err != nil {
			return err
		}
		return p.changeAuth(ctx, cfg, st, (*auth.Engine).RevokeAll, hub.SendRevokeAll)
	})
}
