package control

import (
	"cmp"
	"context"
	"errors"

	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/update"
)

func (s *Service) updateState() api.Update {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.update
}

// updateStep runs one step of an update alone, and keeps what it leads to. The step ends with
// the service and not with its caller, because a browser tab can close.
func (s *Service) updateStep(during api.UpdateStep, step func(ctx context.Context, now *api.Update) *api.Error) error {
	if s.opts.Updates == nil {
		return fail(api.CodeUpdateLook, "this program has no page with updates")
	}
	s.updating.Lock()
	defer s.updating.Unlock()
	now := s.updateState()
	set := func(u api.Update) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.update = u
	}
	if now.Step == api.UpdateInstalled { // the version of this process says nothing anymore
		return nil
	}
	now.Problem = nil
	shown := now
	shown.Step = during
	set(shown)
	problem := step(s.closing, &now)
	now.Problem = problem
	set(now)
	if problem != nil {
		return problem
	}
	return nil
}

// LookForUpdate implements controlapi.API.
func (s *Service) LookForUpdate(context.Context) error {
	return s.updateStep(api.UpdateLooking, func(ctx context.Context, now *api.Update) *api.Error {
		u := s.opts.Updates
		*now = api.Update{}
		found, err := u.Check(ctx)
		if err != nil {
			return fail(api.CodeUpdateLook, "%v", err)
		}
		*now = api.Update{Step: api.UpdateNone, Version: found.Latest, Page: u.About(found.Latest), ByHand: u.ByHand()}
		switch {
		case !update.Known(u.Version):
			now.Step = api.UpdateNoNumber
		case found.File:
			now.Step = api.UpdateReady
		case found.Newer:
			now.Step = api.UpdateNoFile
		}
		return nil
	})
}

// InstallUpdate implements controlapi.API. The version is the one that the person saw.
func (s *Service) InstallUpdate(_ context.Context, version string) error {
	return s.updateStep(api.UpdateInstalling, func(ctx context.Context, now *api.Update) *api.Error {
		if now.Step != api.UpdateReady || now.Version != version {
			return fail(api.CodeUpdateFailed, "%q is not the version that is ready", version)
		}
		_, err := s.opts.Updates.Install(ctx, version)
		if errors.Is(err, update.ErrFolder) {
			return fail(api.CodeUpdateFolder, "%v", err)
		}
		if err != nil {
			return fail(api.CodeUpdateFailed, "%v", err)
		}
		now.Step = api.UpdateInstalled
		return nil
	})
}

// outdated reports whether a restart of a Hub starts a newer version: the one of this program,
// or the one that took its place.
func (s *Service) outdated(st *hub.Status) bool {
	next := s.opts.Version
	if now := s.updateState(); now.Step == api.UpdateInstalled {
		next = cmp.Or(now.Version, next)
	}
	return update.Known(next) && (st.Version == "" || update.Older(st.Version, next))
}
