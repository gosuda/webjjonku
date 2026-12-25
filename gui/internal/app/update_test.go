package app

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
)

func (s *service) setUpdate(u api.Update) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.Update = u
}

func (s *service) LookForUpdate(context.Context) error {
	err := s.call("look")
	if s.wait(); err != nil {
		s.setUpdate(api.Update{Problem: asError(err)})
		return err
	}
	s.setUpdate(api.Update{Step: api.UpdateReady, Version: "v0.9.0", Page: "https://example.com/v0.9.0"})
	return nil
}

func (s *service) InstallUpdate(_ context.Context, version string) error {
	now := s.state.Update
	err := s.call("install %s", version)
	now.Step = api.UpdateInstalling
	s.setUpdate(now)
	if s.wait(); err != nil {
		now.Step, now.Problem = api.UpdateReady, asError(err)
		s.setUpdate(now)
		return err
	}
	now.Step = api.UpdateInstalled
	s.setUpdate(now)
	return nil
}

func withUpdate(u api.Update) *service {
	return newService(func(_ *config.Config, st *api.State) { st.Version, st.Update = "0.8.2", u })
}

var ready = api.Update{Step: api.UpdateReady, Version: "v0.9.0", Page: "https://example.com/v0.9.0"}

func TestHomeOffersANewVersion(t *testing.T) {
	for _, c := range []struct {
		web  bool
		next string
	}{
		{false, "Close this program and open it again to use it."},
		{true, "Stop webjjonku-gui in its terminal and start it again to use it."},
	} {
		s := withUpdate(ready)
		s.hold = make(chan struct{})
		w := openWindow(t, s, Options{Web: c.web})
		w.wait("WebJjonku v0.9.0 is available")
		w.wait("You have v0.8.2.")
		w.press("Update now")
		w.wait("WebJjonku v0.9.0 is on its way")
		if _, still := w.FindSemantics(ggui.RoleButton, "Update now"); still {
			t.Error("a second click is possible")
		}
		close(s.hold)
		w.wait("WebJjonku v0.9.0 is installed")
		w.wait(c.next)
		w.want(s, "install v0.9.0")
		w.Tap("Folders")
		w.until(func() bool { return !w.shows("is installed") }, "the message follows the person to each page")
	}
}

func TestAnUpdateThatFailsSaysWhatToDo(t *testing.T) {
	s := withUpdate(ready)
	s.fail["install"] = &api.Error{Code: api.CodeUpdateFolder, Message: "C:\\Windows"}
	w := openWindow(t, s, Options{})
	w.press("Update now")
	w.wait("This program may not change its own folder")
	w.wait("Details: C:\\Windows")
	w.wait("WebJjonku v0.9.0 is available") // to try again
	w.Tap("Health")
	w.wait("The last try did not work")
}

func TestHealthLooksForAnUpdate(t *testing.T) {
	s := withUpdate(api.Update{})
	s.fail["look"] = &api.Error{Code: api.CodeUpdateLook, Message: "no such host"}
	var opened []string
	w := openWindow(t, s, Options{Open: func(url string) error {
		if opened = append(opened, url); len(opened) > 1 {
			return errors.New("no browser")
		}
		return nil
	}})
	w.Tap("Health")
	w.press("Look for updates")
	w.wait("The newest version is not known")
	w.wait("no such host")

	s.mu.Lock()
	delete(s.fail, "look")
	s.mu.Unlock()
	w.press("Look for updates")
	w.wait("Version v0.9.0 is available.")
	w.press("What is new")
	w.press("What is new")
	w.wait("The page did not open")
	if want := "https://example.com/v0.9.0"; !slices.Equal(opened, []string{want, want}) {
		t.Errorf("it opens %v", opened)
	}
	w.press("Update now")
	w.wait("Version v0.9.0 is installed.")
	w.want(s, "look", "look", "install v0.9.0")
}

func TestHealthSaysWhyThereIsNothingToInstall(t *testing.T) {
	for step, want := range map[api.UpdateStep]string{
		api.UpdateNone:     "This is the newest version.",
		api.UpdateNoNumber: "This copy does not know its version. The newest one is v0.9.0.",
		api.UpdateNoFile:   "Version v0.9.0 is not ready for this kind of computer.",
		api.UpdateLooking:  "One moment",
	} {
		u := ready
		u.Step = step
		w := openWindow(t, withUpdate(u), Options{})
		if w.shows("v0.9.0") {
			t.Errorf("%s: the page Home speaks of an update", step)
		}
		w.Tap("Health")
		w.wait(want)
		if _, offered := w.FindSemantics(ggui.RoleButton, "Update now"); offered {
			t.Errorf("%s: the page offers the update", step)
		}
	}
}

// On a Mac the person moves the new program into its place.
func TestAnUpdateByHandLeadsToItsPage(t *testing.T) {
	u := ready
	u.ByHand = true
	var opened []string
	s := withUpdate(u)
	w := openWindow(t, s, Options{Open: func(url string) error { opened = append(opened, url); return nil }})
	w.press("Open the download page")
	w.until(func() bool { return len(opened) > 0 }, "no page opens")
	if !slices.Equal(opened, []string{u.Page}) {
		t.Errorf("it opens %v", opened)
	}
	w.want(s)
}

func TestHomeSaysThatTheHubIsOlder(t *testing.T) {
	s := newService(func(_ *config.Config, st *api.State) { st.Phase = api.PhaseRunning })
	s.state.Profiles[0].Outdated = true
	w := openWindow(t, s, Options{})
	w.wait("The Hub still runs an older version")
	w.press("Restart now")
	w.want(s, "restart default []")
}
