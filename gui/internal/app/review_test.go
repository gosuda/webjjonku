package app

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/inspect"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
)

// dialogFits checks the dialog in front: it is inside the window with all of its buttons, and
// no text of a button is cut. want is the number of buttons below the text.
func (w window) dialogFits(size ggui.Size, want int) {
	w.t.Helper()
	var drawn *inspect.Frame
	w.OnInspect(func(f *inspect.Frame) { drawn = f })
	w.Resize(ggui.Sz(size.W, size.H-1))
	w.Settle(time.Second)
	w.Resize(size)
	w.Settle(time.Second)
	w.Frame()
	for _, n := range drawn.Nodes {
		if text, ok := n.Instance.(*widget.TextWidget); ok && text.Truncated() {
			w.t.Errorf("%v: the text %q is cut", size, text)
		}
	}
	nodes, front := w.Semantics().All(), -1
	all := map[int]ggui.SemNode{}
	for i, n := range nodes {
		all[i] = n
		if n.Role == ggui.RoleDialog {
			front = i
		}
	}
	if front < 0 {
		w.t.Fatalf("%v: no dialog", size)
	}
	buttons := 0
	for i, n := range all {
		inside := false
		for at := i; at >= 0 && !inside; at = all[at].Parent {
			inside = at == front
		}
		if !inside || n.Role != ggui.RoleButton {
			continue
		}
		buttons++
		needs := natural(w.t, n.Name)
		if n.Full.Size.W < needs.W-0.5 || n.Full.Size.H < needs.H-0.5 {
			w.t.Errorf("%v: the button %q has %v, and its text needs %v", size, n.Name, n.Full.Size, needs)
		}
		if n.Offscreen || n.Full.Origin.Y+n.Full.Size.H > size.H || n.Full.Origin.X+n.Full.Size.W > size.W || n.Rect.Size != n.Full.Size {
			w.t.Errorf("%v: the button %q is at %v, outside of the window or of the dialog", size, n.Name, n.Full)
		}
	}
	if buttons < want {
		w.t.Errorf("%v: the dialog has %d buttons, want %d", size, buttons, want)
	}
}

// natural is the size of a button that has all the space it wants.
func natural(t *testing.T, label string) ggui.Size {
	t.Helper()
	p := ggui.ProbeWidget(theme.ProvideStatic(night(), widget.Center(ui.Button(label, func(ggui.UI) {}))), ggui.Sz(2000, 200))
	defer p.Close()
	n, ok := p.FindSemantics(ggui.RoleButton, label)
	if !ok {
		t.Fatalf("no button %q", label)
	}
	return n.Full.Size
}

func TestEveryQuestionShowsItsButtons(t *testing.T) {
	many := make([]api.Folder, 24)
	for i := range many {
		name := fmt.Sprintf("a-project-with-a-long-name-%d", i)
		many[i] = api.Folder{MountID: name, Alias: name, Path: "/" + name, Source: api.SourceOther}
	}
	for _, lang := range []string{"en", "ko"} {
		say := func(en, ko string) string { return map[string]string{"en": en, "ko": ko}[lang] }
		s := newService(func(_ *config.Config, st *api.State) { st.Phase, st.Folders = api.PhaseRunning, many })
		closing := make([]string, len(many))
		for i, f := range many {
			closing[i] = f.Path
		}
		owned := []api.Owned{{Profile: "default", Folders: []string{"/shop"}}, {Profile: "work", Folders: closing, Hub: true}}
		w := window{ggui.ProbeBuilder(ggui.WithHost(func(h ggui.Host) ggui.Widget {
			return Build(h, s, Options{Lang: lang, Owned: func() []api.Owned { return owned }, Quit: func() {}})
		}), ggui.Sz(1000, 1400)), t}
		t.Cleanup(w.Close)
		w.wait("1. ")
		for _, size := range []ggui.Size{ggui.Sz(1000, 1400), ggui.Sz(1000, 480), ggui.Sz(380, 480)} {
			w.Resize(size)
			w.RequestClose()
			w.wait(say("Close this window?", "이 창을 닫을까요?"))
			w.dialogFits(size, 3)
			w.Key("escape")
			w.Settle(time.Second)
		}
		w.Resize(ggui.Sz(1000, 1400))
		w.press(say("Restart the Hub", "Hub 다시 시작"))
		w.wait(many[23].Alias)
		for _, size := range []ggui.Size{ggui.Sz(1000, 1400), ggui.Sz(1000, 480), ggui.Sz(380, 480)} {
			w.Resize(size)
			w.dialogFits(size, 2)
		}
	}
}

// The person sees at once what they chose, and a second click does not ask for it again.
func TestASwitchReactsWhileItsSaveWaits(t *testing.T) {
	s := newService(func(cfg *config.Config, _ *api.State) { cfg.AllowWrite = true })
	s.hold = make(chan struct{})
	w := openWindow(t, s, Options{})
	w.Tap("Permissions")
	on := func() bool { return w.find(ggui.RoleSwitch, "Change files").Checked == ggui.TriOn }
	if !on() {
		t.Fatal("the switch is off at the start")
	}
	w.flip("Change files")
	if on() {
		t.Error("the switch does not show the choice while its save waits")
	}
	w.flip("Change files")
	w.wait("Another step still runs. Try again when it ends.")
	w.want(s, `save default {"allowWrite":false} []`)
	close(s.hold)
	w.wait("Saved")
	if on() {
		t.Error("the switch lost the saved value")
	}

	s.fail["save"] = &api.Error{Code: api.CodeInternal, Message: "the disk is full"}
	w.flip("Run commands")
	w.wait("the disk is full")
	if w.find(ggui.RoleSwitch, "Run commands").Checked != ggui.TriOn {
		t.Error("the switch shows a value that is not saved")
	}
}

func TestARefusedSaveIsShownOnEveryPage(t *testing.T) {
	s := newService(func(*config.Config, *api.State) {})
	s.hold = make(chan struct{})
	s.fail["save"] = &api.Error{Code: api.CodeInvalidValue, Field: "port", Message: "no"}
	w := openWindow(t, s, Options{})
	w.Tap("Remote access")
	w.write("Port number", "4001")
	w.press("Save")
	w.Tap("Home")
	close(s.hold)
	w.wait("Port number")
	w.wait("Enter a number from 1 to 65535.")
}

// A space is easy to type by accident, and nobody sees it in a hidden field.
func TestASpaceDoesNotRemoveASecret(t *testing.T) {
	s := newService(func(cfg *config.Config, _ *api.State) { cfg.Auth.StaticKey = strings.Repeat("k", 30) })
	w := openWindow(t, s, Options{})
	w.Tap("Connect an app")
	w.write("Your own fixed key", " ")
	w.Key("enter")
	w.Settle(time.Second)
	w.want(s)
}

// The end of each word is the end of the text for a moment, while a person types it.
func TestASecretKeepsTheSpacesBetweenItsWords(t *testing.T) {
	s := newService(func(cfg *config.Config, _ *api.State) {
		cfg.Tunnel.Provider, cfg.Relay.URL = "relay", "https://relay.example.com"
	})
	w := openWindow(t, s, Options{})
	enter := func(page, name string) {
		w.Tap(page)
		w.Click(w.find(ggui.RoleTextField, name).Rect.Center())
		for _, key := range "correct horse battery staple " { // the last space is an accident
			w.Text(string(key))
		}
		w.Settle(time.Second)
		w.Key("enter")
	}
	enter("Connect an app", "Your own fixed key") // which can have none, and must not become another key
	w.wait("Spaces and the characters / ? # \\ are not possible.")
	w.want(s)
	enter("Remote access", "Relay server password")
	w.want(s, `save default {"relay.token":"correct horse battery staple"} []`)
}

func TestTheMainFolderShowsTheChoiceWhileItsSaveWaits(t *testing.T) {
	for folder, choose := range map[string]func(window){
		"/blog": func(w window) {
			w.Click(w.find(ggui.RoleSelect, "Main folder").Rect.Center())
			w.Settle(time.Second)
			w.Click(w.find(ggui.RoleOption, "/blog").Rect.Center())
		},
		"/shop/api": func(w window) { // the list does not offer this one before
			w.press("Choose a folder inside")
			w.Click(w.find(ggui.RoleTextField, "Folder path").Rect.Center())
			w.Key("cmd+a")
			w.Text("/shop/api")
			w.press("Choose this folder")
		},
	} {
		s := slowDirs{newService(func(cfg *config.Config, _ *api.State) { cfg.Roots = []string{"/shop", "/blog"} }), nil}
		s.hold = make(chan struct{})
		w := openWindow(t, s, Options{Web: true})
		w.Tap("Folders")
		choose(w)
		w.want(s.service, fmt.Sprintf(`save default {"activeRoot":%q} []`, folder))
		w.Settle(time.Second)
		if got := w.find(ggui.RoleSelect, "Main folder").Value; got != folder {
			t.Errorf("the list shows %q while the save of %s waits", got, folder)
		}
		close(s.hold)
		w.wait("Saved")
	}
}

func TestTwoClicksCloseAFolderOnce(t *testing.T) {
	s := newService(func(_ *config.Config, st *api.State) {
		st.Phase = api.PhaseRunning
		st.Folders = []api.Folder{{MountID: "5", Alias: "shop", Path: "/shop", Source: api.SourceMine}}
	})
	closes := slowDetach{s, make(chan struct{})}
	w := openWindow(t, closes, Options{})
	w.Tap("Folders")
	at := w.find(ggui.RoleButton, "Close: shop").Rect.Center()
	w.Click(at)
	w.Settle(time.Second)
	w.Click(at)
	w.Settle(time.Second)
	close(closes.hold)
	w.wait("The folder is closed")
	w.want(s, "detach default 5")
}

type slowDetach struct {
	*service
	hold chan struct{}
}

func (s slowDetach) Detach(ctx context.Context, profile, id string) error {
	err := s.service.Detach(ctx, profile, id)
	<-s.hold
	return err
}

// The page Home has no button for Portal if the person connects in another way.
func TestASearchForPortalAlwaysLeadsToIt(t *testing.T) {
	for name, change := range map[string]func(*config.Config){
		"relay":   func(c *config.Config) { c.Tunnel.Provider, c.Relay.URL = "relay", "https://relay.example.com" },
		"address": func(c *config.Config) { c.PublicURL = "https://pc.example.com" },
		"nothing": func(*config.Config) {},
	} {
		w := openWindow(t, newService(func(c *config.Config, _ *api.State) { change(c) }), Options{})
		w.write("Search settings", "Turn on Portal")
		w.wait("Search results")
		for _, n := range w.Semantics().All() {
			if strings.HasPrefix(n.Name, "Turn on Portal, ") {
				w.Click(n.Rect.Center())
			}
		}
		w.Settle(time.Second)
		_, button := w.FindSemantics(ggui.RoleButton, "Turn on Portal")
		_, radio := w.FindSemantics(ggui.RoleRadio, "The internet, through public Portal servers")
		if button == radio {
			t.Errorf("%s: button %v, choice %v", name, button, radio)
		}
	}
}

func TestAnErrorAtAFieldFollowsTheLanguage(t *testing.T) {
	w := openWindow(t, newService(func(*config.Config, *api.State) {}), Options{})
	w.Tap("Remote access")
	w.write("Port number", "99999")
	w.press("Save")
	w.wait("Enter a number from 1 to 65535.")
	w.Click(w.find(ggui.RoleSelect, "Language / 언어").Rect.Center())
	w.Settle(time.Second)
	w.Click(w.find(ggui.RoleOption, "한국어").Rect.Center())
	w.wait("포트 번호")
	if w.shows("Enter a number from 1 to 65535.") {
		t.Error("the error stays in English")
	}
}

func TestTheCheckHasNoWordsOfTheProgram(t *testing.T) {
	s := slowCheck{newService(func(*config.Config, *api.State) {}), make(chan api.Doctor, 1)}
	s.answer <- api.Doctor{Healthy: true, Checks: []api.Check{{Name: "portal_identity", OK: true, Detail: "not_initialized"}}}
	w := openWindow(t, s, Options{})
	w.Tap("Health")
	w.press("Check now")
	w.wait("Portal identity file")
	if w.shows("not_initialized") {
		t.Error("the check shows not_initialized")
	}
	w.wait("The Hub makes it when it opens the outside connection.")

	// The result is about the Hub that was stopped then.
	w.Tap("Home")
	w.press("Start the Hub")
	w.wait("The Hub is running")
	w.Tap("Health")
	if w.shows("Portal identity file") {
		t.Error("the page shows a check from before the start of the Hub")
	}
}

func (s *service) SetLanguage(context.Context, string) error { return nil }
