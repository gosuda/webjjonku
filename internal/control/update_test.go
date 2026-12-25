package control_test

import (
	"strings"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/control"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/update"
	"gosuda.org/webjjonku/internal/update/updatetest"
)

// updatable returns a service whose program has the version 0.8.2, and the page with v0.9.0.
func updatable(t *testing.T, change func(*update.Updater)) (*control.Service, *updatetest.Page, string) {
	t.Helper()
	page := updatetest.New(t, "v0.9.0")
	u := update.Updater{Page: page.Page, Program: update.CLI, Version: "0.8.2", Path: updatetest.Installed(t, "0.8.2")}
	if change != nil {
		change(&u)
	}
	s, _ := newService(t, func(o *control.Options) { o.Updates, o.Version = &u, u.Version })
	return s, page, u.Path
}

func TestAnUpdateFromTheFirstLookToTheNewProgram(t *testing.T) {
	t.Parallel()
	s, page, file := updatable(t, nil)
	page.Publish(t, update.CLI, "v0.9.0", updatetest.Program(t, "0.9.0"))
	if got := state(t, s).Update; got != (api.Update{}) {
		t.Fatalf("before the first look: %+v", got)
	}
	if err := s.LookForUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := api.Update{Step: api.UpdateReady, Version: "v0.9.0", Page: page.URL + "/tag/v0.9.0"}
	if got := state(t, s).Update; got != want {
		t.Fatalf("after the look: %+v", got)
	}

	// The page shows the step while the download runs, also after the caller left.
	release := page.Hold()
	done := make(chan error)
	go func() { done <- s.InstallUpdate(t.Context(), "v0.9.0") }()
	waitForStep(t, s, api.UpdateInstalling)
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	want.Step = api.UpdateInstalled
	if got := state(t, s).Update; got != want {
		t.Errorf("after the installation: %+v", got)
	}
	if got := updatetest.Says(t, file); got != "0.9.0" {
		t.Errorf("the program says %s", got)
	}
	// The process still has its old version, so a look says nothing about the new file.
	if err := s.LookForUpdate(t.Context()); err != nil || state(t, s).Update != want {
		t.Errorf("after another look: %+v, %v", state(t, s).Update, err)
	}
}

func waitForStep(t *testing.T, s *control.Service, step api.UpdateStep) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); state(t, s).Update.Step != step; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the step is %+v and not %q", state(t, s).Update, step)
		}
	}
}

func TestALookThatFindsNothingToInstall(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		version, program string
		want             api.UpdateStep
	}{
		"newest version":    {"0.9.0", update.CLI, api.UpdateNone},
		"later build":       {"0.9.1-0.20260102030405-abcdefabcdef", update.CLI, api.UpdateNone},
		"no version":        {"dev", update.CLI, api.UpdateNoNumber},
		"no file for it":    {"0.8.2", update.Panel, api.UpdateNoFile},
		"no file, no value": {"", update.Panel, api.UpdateNoNumber},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, page, _ := updatable(t, func(u *update.Updater) { u.Version, u.Program = c.version, c.program })
			page.Publish(t, update.CLI, "v0.9.0", nil)
			if err := s.LookForUpdate(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := state(t, s).Update; got.Step != c.want || got.Version != "v0.9.0" {
				t.Errorf("the update is %+v, want %q", got, c.want)
			}
			wantCode(t, s.InstallUpdate(t.Context(), "v0.9.0"), api.CodeUpdateFailed)
		})
	}
}

func TestAnUpdateThatFailsCanBeTriedAgain(t *testing.T) {
	t.Parallel()
	s, page, file := updatable(t, nil)
	page.SetLatest("")
	wantCode(t, s.LookForUpdate(t.Context()), api.CodeUpdateLook)
	if got := state(t, s).Update; got.Step != api.UpdateUnknown || got.Problem == nil {
		t.Errorf("without an answer: %+v", got)
	}

	page.SetLatest("v0.9.0")
	page.Publish(t, update.CLI, "v0.9.0", updatetest.Program(t, "0.8.1"))
	if err := s.LookForUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	wantCode(t, s.InstallUpdate(t.Context(), "v0.8.1"), api.CodeUpdateFailed) // nobody saw this one
	if err := wantCode(t, s.InstallUpdate(t.Context(), "v0.9.0"), api.CodeUpdateFailed); !strings.Contains(err.Message, "is not v0.9.0") {
		t.Errorf("err = %v", err)
	}
	if got := state(t, s).Update; got.Step != api.UpdateReady || got.Problem == nil {
		t.Errorf("after the problem: %+v", got)
	}

	page.Publish(t, update.CLI, "v0.9.0", updatetest.Program(t, "0.9.0"))
	if err := s.InstallUpdate(t.Context(), "v0.9.0"); err != nil {
		t.Fatal(err)
	}
	if got := state(t, s).Update; got.Step != api.UpdateInstalled || got.Problem != nil || updatetest.Says(t, file) != "0.9.0" {
		t.Errorf("after the second try: %+v", got)
	}
}

func TestTheEndOfTheProgramStopsADownload(t *testing.T) {
	t.Parallel()
	s, page, file := updatable(t, nil)
	page.Publish(t, update.CLI, "v0.9.0", updatetest.Program(t, "0.9.0"))
	if err := s.LookForUpdate(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer page.Hold()()
	done := make(chan error, 1)
	go func() { done <- s.InstallUpdate(t.Context(), "v0.9.0") }()
	waitForStep(t, s, api.UpdateInstalling)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if left := updatetest.Beside(t, file); len(left) > 0 {
		t.Errorf("the program ended and left %v", left)
	}
	wantCode(t, <-done, api.CodeUpdateFailed)
}

func TestAHubOfAnOlderVersionIsOutdated(t *testing.T) {
	t.Parallel()
	outdated := func(s *control.Service) bool {
		t.Helper()
		p := state(t, s).Profiles[0]
		if !p.Running {
			t.Fatal("no Hub runs")
		}
		return p.Outdated
	}
	s, dir := newService(t, func(o *control.Options) { o.Version = "0.8.2" })
	if err := s.StartHub(t.Context(), profile); err != nil {
		t.Fatal(err)
	}
	st, err := hub.QueryStatus(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if st.Version == "" {
		t.Error("the Hub does not say its version")
	}

	older := olderHub(t, func(hub.Request) bool { return true }) // it does not say its version
	for version, want := range map[string]bool{"0.9.0": true, "dev": false} {
		opts := options(t, older)
		opts.Version = version
		s := control.New(opts)
		if got := outdated(s); got != want {
			t.Errorf("for the program %s the older Hub is outdated: %v", version, got)
		}
		_ = s.Close()
	}
}
