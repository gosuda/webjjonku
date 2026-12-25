package webserver

import (
	"context"

	"gosuda.org/webjjonku/gui/internal/webclient"
	api "gosuda.org/webjjonku/internal/controlapi"
)

// calls are the methods of controlapi.API by their name in the address.
var calls = map[string]func(context.Context, api.API, webclient.Request) (any, error){
	"State": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return a.State(ctx, r.Profile)
	},
	"Save": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return a.Save(ctx, r.Profile, r.Values, r.Confirmed)
	},
	"Undo": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return a.Undo(ctx, r.Profile, r.UndoID)
	},
	"Secrets": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return a.Secrets(ctx, r.Profile)
	},
	"StartHub": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return nil, a.StartHub(ctx, r.Profile)
	},
	"StopHub": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return nil, a.StopHub(ctx, r.Profile)
	},
	"RestartHub": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return nil, a.RestartHub(ctx, r.Profile, r.Confirmed)
	},
	"Attach": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return a.Attach(ctx, r.Profile, r.Path, r.Alias, r.Confirmed)
	},
	"Detach": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return nil, a.Detach(ctx, r.Profile, r.MountID)
	},
	"RotateKeys": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return nil, a.RotateKeys(ctx, r.Profile)
	},
	"RevokeTokens": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return nil, a.RevokeTokens(ctx, r.Profile)
	},
	"Doctor": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return a.Doctor(ctx, r.Profile)
	},
	"Failures": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return a.Failures(ctx, r.Profile, r.Class)
	},
	"CreateProfile": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return nil, a.CreateProfile(ctx, r.Profile, r.Restricted)
	},
	"ListDirs": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return a.ListDirs(ctx, r.Path)
	},
	"SetLanguage": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return nil, a.SetLanguage(ctx, r.Language)
	},
	"SetAutoStart": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return nil, a.SetAutoStart(ctx, r.Profile, r.On)
	},
	"LookForUpdate": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return nil, a.LookForUpdate(ctx)
	},
	"InstallUpdate": func(ctx context.Context, a api.API, r webclient.Request) (any, error) {
		return nil, a.InstallUpdate(ctx, r.Version)
	},
}
