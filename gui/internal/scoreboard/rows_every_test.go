package scoreboard

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/inspect"
	"github.com/ironpark/ggui/widget"

	"gosuda.org/webjjonku/gui/internal/catalog"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/failure"
	"gosuda.org/webjjonku/internal/settings"
	"gosuda.org/webjjonku/internal/update"
	"gosuda.org/webjjonku/internal/update/updatetest"
)

// controls are the roles that a person works with.
var controls = []ggui.Role{
	ggui.RoleButton, ggui.RoleCheckbox, ggui.RoleRadio, ggui.RoleSwitch, ggui.RoleTextField, ggui.RoleSelect,
	ggui.RoleOption, ggui.RoleTab, ggui.RoleDisclosure, ggui.RoleCombobox, ggui.RoleSpinButton, ggui.RoleLink,
}

const longName = "a-project-with-a-name-that-is-much-longer-than-most-names"

func isControl(n ggui.SemNode) bool { return slices.Contains(controls, n.Role) }

// crowded is a panel on which every page shows as much as it can: folders, lists, keys, a
// relay, a change that waits for a restart, options of this run, a second profile, and a newer
// version of this program.
func crowded(t *testing.T, o setup) *panel {
	t.Helper()
	const token = "relay-shared-secret-token-12345"
	folder := filepath.Join(realDir(t), longName)
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	address := relayServer(t, token)
	o.config = func(c *config.Config) {
		c.Roots = []string{folder}
		c.Relay.URL, c.Relay.Token = address, token
		c.Auth.StaticKey, c.Auth.ExtraRedirectHosts = fixedKey, []string{"app.example.com"}
		c.Git.AllowedGitEmails = []string{"*@a-company-with-a-long-name.example.com"}
	}
	releases := updatetest.New(t, "v0.9.0")
	releases.Publish(t, update.Panel, "v0.9.0", nil)
	o.updates = &update.Updater{Page: releases.Page, Program: update.Panel, Version: "0.8.2"}
	x := open(t, o)
	if err := errors.Join(x.s.LookForUpdate(t.Context()), x.s.CreateProfile(t.Context(), "work", true)); err != nil {
		t.Fatal(err)
	}
	recordProblem(t, x.dir)
	x.startWith("--no-secret-shield")
	if _, err := x.s.Attach(t.Context(), defaultProfile, realDir(t), "for-now", nil); err != nil {
		t.Fatal(err)
	}
	save := func(id string, value any) {
		raw, _ := json.Marshal(value)
		if _, err := x.s.Save(t.Context(), defaultProfile, map[string]json.RawMessage{id: raw}, nil); err != nil {
			t.Fatal(err)
		}
	}
	// Git tells the email of a folder late, and the folder then gets a longer name. The notice
	// below comes with a later state, so the window has the emails too.
	x.until("Git email of both folders", func() bool {
		st, err := x.s.State(t.Context(), defaultProfile)
		if err != nil {
			t.Fatal(err)
		}
		blocked := 0 // the list of allowed emails above has none of these folders
		for _, p := range st.Profiles {
			for _, f := range p.Folders {
				if f.CommitsBlocked {
					blocked++
				}
			}
		}
		return blocked == 2
	})
	save("port", freePort(t))
	x.until("notice about the restart", func() bool { return x.waiting() != "" })
	x.waitFor(x.text("Update now"))
	return x
}

func recordProblem(t *testing.T, dir string) failure.Record {
	t.Helper()
	store, err := failure.NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec := store.Record(failure.Input{
		Time: time.Now(), Version: "v1", Class: failure.ClassPanic, Component: "hub", Tool: "edit",
		Error: "it broke", Detail: "while it wrote a file", Args: `{"path":"a.txt"}`,
		Stack: []failure.Frame{{Function: "main.run", File: "main.go", Line: 7}},
	})
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return rec
}

// fillPage opens what a page hides, and everything that it shows only after a click.
func (x *panel) fillPage(page catalog.Page) {
	x.t.Helper()
	x.goTo(page)
	switch page {
	case catalog.Remote:
		x.reach("tunnel.portal.relayUrl")
		x.fill(x.label("tunnel.portal.serviceName"), "my-computer")
	case catalog.Folders:
		if n, _ := x.find(ggui.RoleSwitch, x.label(settings.Roots)); n.Checked == ggui.TriOn {
			x.click(ggui.RoleSwitch, x.label(settings.Roots))
		}
	case catalog.Health:
		x.press(x.text("Check now"))
		// The result moves everything below it.
		x.until("result of the check", func() bool { return !x.shows(x.text("One moment")) })
		x.press(x.text("Show recorded problems"))
		x.waitFor("it broke")
	}
}

// surfaces are the pages, the search, and the dialogs.
var surfaces = func() map[string]func(*panel) {
	out := map[string]func(*panel){
		"search": func(x *panel) { x.search("port") },
		"question": func(x *panel) {
			x.goTo(catalog.Connect)
			x.press(x.label(catalog.DoRotate))
			x.waitFor(x.text("Make new keys?"))
		},
		"new profile": func(x *panel) {
			x.goTo(catalog.Home)
			x.press(x.label(catalog.DoProfile))
			x.waitFor(x.text("Profile name"))
		},
		"recorded problem": func(x *panel) {
			x.fillPage(catalog.Health)
			for _, n := range x.nodes() {
				if n.Role == ggui.RoleButton && strings.HasPrefix(n.Name, x.text("Open: %s", "")) {
					x.press(n.Name)
					break
				}
			}
			x.waitFor("main.go:7")
		},
	}
	for _, p := range catalog.Pages() {
		out["page "+string(p.Page)] = func(x *panel) { x.fillPage(p.Page) }
	}
	return out
}()

// folderDialog exists only in the browser. The desktop uses the dialog of the computer.
func folderDialog(x *panel) {
	x.goTo(catalog.Folders)
	x.press(x.label(catalog.DoAttach))
	x.until("list of folders", func() bool {
		n, ok := x.find(ggui.RoleTextField, x.text("Folder path"))
		return ok && n.Value != ""
	})
}

// eachSurface looks at all surfaces, one after another in the same windows.
func eachSurface(s *scorer, check func(x *panel), langs ...string) {
	all := maps.Clone(surfaces)
	all["folder dialog"] = folderDialog
	var web, both []*window
	for _, lang := range langs {
		web = append(web, &window{x: crowded(s.t, setup{lang: lang, web: true})})
		both = append(both, &window{x: crowded(s.t, setup{lang: lang})})
	}
	both = append(both, web...)
	for name, show := range all {
		windows := both
		if name == "folder dialog" {
			windows = web
		}
		s.check(name, func(t *testing.T) {
			for _, w := range windows {
				w.use(t, func(x *panel) {
					x.keys("escape") // closes the dialog of a check that failed
					show(x)
					x.still(func() { check(x) })
					x.keys("escape")
				})
			}
		})
	}
}

func rowKeyboard(s *scorer) {
	eachSurface(s, reachesEverything, english)
	for name, change := range byKeyboard {
		s.check(name, func(t *testing.T) { change(open(t, setup{})) })
	}
}

// focused is the control that has the keyboard.
func (x *panel) focused() (ggui.SemNode, bool) { return x.p.Semantics().Focused() }

// inFront returns the controls that a person can use now: those of the open dialog, or all.
func (x *panel) inFront() []ggui.SemNode {
	return slices.DeleteFunc(x.front(), func(n ggui.SemNode) bool { return !isControl(n) || n.Disabled })
}

// front returns what is in the open dialog, or everything if none is open.
func (x *panel) front() []ggui.SemNode {
	all := x.nodes()
	front := -1
	for i, n := range all {
		if n.Role == ggui.RoleDialog {
			front = i
		}
	}
	var out []ggui.SemNode
	for i, n := range all {
		inside := front < 0
		for at := i; at >= 0 && !inside; at = all[at].Parent {
			inside = at == front
		}
		if inside {
			out = append(out, n)
		}
	}
	return out
}

// reachesEverything presses Tab until it is back at the first control. A group of tabs or
// radio buttons is one stop. The checks in byKeyboard use the arrow keys inside it.
func reachesEverything(x *panel) {
	x.t.Helper()
	key := func(n ggui.SemNode) string { return fmt.Sprintf("%s %q", n.Role, n.Name) }
	want := map[string]int{}
	radios := false
	for _, n := range x.inFront() {
		switch n.Role {
		case ggui.RoleTab:
		case ggui.RoleRadio:
			radios = true
		default:
			want[key(n)]++
		}
	}
	for _, n := range x.nodes() {
		if n.Role == ggui.RoleTabs && len(want) > 0 && slices.ContainsFunc(x.inFront(), func(n ggui.SemNode) bool { return n.Role == ggui.RoleTab }) {
			want[key(n)]++
		}
	}
	seen := map[string]int{}
	places := map[ggui.NodeID]bool{}
	visit := func() bool {
		n, ok := x.focused()
		if !ok || places[n.ID] {
			return false
		}
		places[n.ID] = true
		seen[key(n)]++
		if n.Rect.Size.W <= 0 || n.Rect.Size.H <= 0 {
			x.t.Errorf("the keyboard is on %s outside the window", key(n))
		}
		return true
	}
	for range 200 {
		x.p.Key("tab")
		x.p.Settle(time.Second)
		if !visit() {
			break
		}
	}
	for name, n := range want {
		if seen[name] < n {
			x.t.Errorf("Tab reaches %d of %d: %s", seen[name], n, name)
		}
	}
	if radios && !slices.ContainsFunc(slices.Collect(maps.Keys(seen)), func(k string) bool { return strings.HasPrefix(k, string(ggui.RoleRadio)+" ") }) {
		x.t.Error("Tab reaches no radio button")
	}
	if x.t.Failed() {
		x.t.Log(x.dump())
	}
}

// tabTo moves the keyboard to a control.
func (x *panel) tabTo(role ggui.Role, name string) {
	x.t.Helper()
	for range 200 {
		x.p.Key("tab")
		x.p.Settle(time.Second)
		if n, ok := x.focused(); ok && n.Role == role && n.Name == name {
			return
		}
	}
	x.t.Fatalf("Tab does not reach %s %q:\n%s", role, name, x.dump())
}

func (x *panel) keys(keys ...string) {
	x.p.Key(keys...)
	x.p.Settle(time.Second)
}

// keyPage opens a page with the keyboard.
func (x *panel) keyPage(page catalog.Page) {
	x.t.Helper()
	x.tabTo(ggui.RoleTabs, x.text("Pages"))
	x.keys("home")
	for _, p := range catalog.Pages() {
		if p.Page == page {
			title := p.Name
			if page == catalog.Home {
				title = "1. The Hub"
			}
			x.keys("enter")
			x.until("page "+string(page), func() bool { _, ok := x.find(ggui.RoleHeading, x.text(title)); return ok })
			return
		}
		x.keys("down")
	}
}

func (x *panel) requires(id string, want any) {
	x.t.Helper()
	x.until(fmt.Sprintf("%s = %v on the disk", id, want), func() bool { return x.disk(id) == want })
}

// byKeyboard changes one control of each kind, or answers one dialog, without a click.
var byKeyboard = map[string]func(*panel){
	"list of pages": func(x *panel) {
		for _, p := range catalog.Pages() {
			x.keyPage(p.Page)
		}
	},
	"switch and question": func(x *panel) {
		x.keyPage(catalog.Permissions)
		x.tabTo(ggui.RoleSwitch, x.label("shieldSecrets"))
		x.keys("space")
		x.waitFor(x.text("Yes, change it"))
		x.keys("escape")
		if x.asks() || x.disk("shieldSecrets") != true {
			x.t.Error("Escape does not cancel")
		}
		x.tabTo(ggui.RoleSwitch, x.label("shieldSecrets"))
		x.keys("space")
		x.waitFor(x.text("Yes, change it"))
		x.tabTo(ggui.RoleButton, x.text("Yes, change it"))
		x.keys("enter")
		x.requires("shieldSecrets", false)
	},
	"text field": func(x *panel) {
		x.keyPage(catalog.Remote)
		x.tabTo(ggui.RoleTextField, x.label("port"))
		x.keys("cmd+a")
		x.p.Text("4321")
		x.keys("enter")
		x.requires("port", 4321.0)
	},
	"drop-down list": func(x *panel) {
		x.keyPage(catalog.Behavior)
		x.tabTo(ggui.RoleSelect, x.label("snapCompact.mode"))
		x.keys("space", "down", "enter")
		x.requires("snapCompact.mode", "file_only")
	},
	"radio buttons and hidden section": func(x *panel) {
		x.keyPage(catalog.Remote)
		x.tabTo(ggui.RoleDisclosure, x.text("Options for Portal"))
		x.keys("enter")
		x.tabTo(ggui.RoleSwitch, x.label("tunnel.portal.monitor.enabled"))
		x.keys("space")
		x.requires("tunnel.portal.monitor.enabled", false)
		x.tabTo(ggui.RoleRadio, x.text(catalog.Choice(settings.TunnelProvider, "off")))
		x.keys("down")
		if _, ok := x.find(ggui.RoleTextField, x.label(settings.RelayURL)); !ok {
			x.t.Error("one arrow key does not choose the relay server")
		}
		x.keys("down")
		x.tabTo(ggui.RoleButton, x.text("Save"))
		x.keys("enter")
		x.waitFor(x.text("Yes, change it"))
		x.tabTo(ggui.RoleButton, x.text("Yes, change it"))
		x.keys("enter")
		x.requires(settings.TunnelProvider, "portal")
	},
	"list": func(x *panel) {
		x.keyPage(catalog.Permissions)
		x.tabTo(ggui.RoleTextField, x.label("git.allowedGitEmails"))
		x.p.Text("me@example.com")
		x.keys("enter")
		x.waitFor(x.text("Remove: %s", "me@example.com"))
		x.tabTo(ggui.RoleButton, x.text("Remove: %s", "me@example.com"))
		x.keys("enter")
		x.until("empty list", func() bool { v, _ := x.disk("git.allowedGitEmails").([]any); return len(v) == 0 })
	},
	"search": func(x *panel) {
		x.keyPage(catalog.Health)
		x.keys("cmd+k")
		x.p.Text("fall asleep")
		x.p.Settle(time.Second)
		x.tabTo(ggui.RoleLink, x.label("keepAwake")+", "+x.text(entry(x.t, "keepAwake").Help)+", "+x.text("Behavior"))
		x.keys("enter")
		if n, _ := x.focused(); n.Name != x.label("keepAwake") {
			x.t.Fatalf("the search leads to %s %q", n.Role, n.Name)
		}
		x.keys("space")
		x.requires("keepAwake", true)
	},
	"Hub": func(x *panel) {
		x.tabTo(ggui.RoleButton, x.label(catalog.DoStart))
		x.keys("enter")
		x.waitFor(x.text("The Hub is running"))
		x.tabTo(ggui.RoleButton, x.label(catalog.DoStop))
		x.keys("space")
		x.waitFor(x.text("The Hub stopped"))
	},
}

func rowNames(s *scorer) {
	eachSurface(s, func(x *panel) {
		for _, n := range x.inFront() {
			if strings.TrimSpace(n.Name) == "" {
				x.t.Errorf("a %s has no name:\n%s", n.Role, x.dump())
			}
		}
	}, english, korean)
}

func rowSizes(s *scorer) {
	for _, lang := range []string{english, korean} {
		var windows []*window
		for _, web := range []bool{false, true} {
			windows = append(windows, &window{x: crowded(s.t, setup{lang: lang, web: web})})
		}
		for _, width := range []float64{380, 800, 1280} {
			s.check(fmt.Sprintf("%g px %s", width, lang), func(t *testing.T) {
				for _, w := range windows {
					w.use(t, func(x *panel) {
						x.p.ClearDiagnostics()
						fits(x, width)
					})
				}
			})
		}
	}
}

// fits goes through all pages, the search, and the dialogs in a low window. Every control and
// every text must be between the left and the right edge of the window, no button may be
// smaller than its text needs, no sentence may become a narrow column, and no text may be cut.
// Only the name of a folder may be, because its card also shows the whole path. The buttons
// that answer a dialog must be in sight without a scroll, and in a high window they must be
// at its end.
func fits(x *panel, width float64) {
	x.t.Helper()
	const wide, tall, low, narrowest = 1280, 1000, 480, 120
	const folders = "folder dialog"
	var drawn *inspect.Frame
	x.p.OnInspect(func(f *inspect.Frame) { drawn = f })
	places := maps.Clone(surfaces)
	places["long question"] = func(x *panel) {
		x.goTo(catalog.Home)
		x.press(x.label(catalog.DoRestart))
		x.waitFor(x.text("Restart the Hub?"))
	}
	if x.web {
		places[folders] = folderDialog
	}
	for place, show := range places {
		x.keys("escape")
		x.p.Resize(ggui.Sz(wide, tall))
		show(x)
		endsAtItsButtons(x, place)
		needs := map[string]ggui.Size{}
		for _, n := range x.front() {
			// The folders of the list are as wide as the dialog, and not as their text.
			listed := place == folders && n.Name != x.text("Cancel") && n.Name != x.text("Choose this folder")
			if n.Role == ggui.RoleButton && !listed {
				needs[n.Name] = n.Full.Size
			}
		}
		x.keys("escape")
		x.p.Resize(ggui.Sz(width, low))
		show(x)
		x.aim.Lock()
		x.p.Frame()
		dialog := slices.ContainsFunc(x.nodes(), func(n ggui.SemNode) bool { return n.Role == ggui.RoleDialog })
		for _, n := range drawn.Nodes {
			if text, ok := n.Instance.(*widget.TextWidget); ok && text.Truncated() && text.String() != longName {
				x.t.Errorf("%s: the text %q is cut", place, text)
			}
		}
		var before []ggui.SemNode
		for _, n := range x.front() {
			if n.Name == "" && n.Value == "" {
				continue
			}
			if n.Full.Origin.X < -0.5 || n.Full.Origin.X+n.Full.Size.W > width+0.5 {
				x.t.Errorf("%s: %s %q goes from %.0f to %.0f in a window of %.0f", place, n.Role, n.Name,
					n.Full.Origin.X, n.Full.Origin.X+n.Full.Size.W, width)
			}
			need, button := needs[n.Name]
			if button = button && n.Role == ggui.RoleButton; button && (n.Full.Size.W < need.W-0.5 || n.Full.Size.H < need.H-0.5) {
				x.t.Errorf("%s: %s %q is cut from %v to %v", place, n.Role, n.Name, need, n.Full.Size)
			}
			if dialog && button && !whole(n) {
				x.t.Errorf("%s: only a scroll shows the button %q", place, n.Name)
			}
			if n.Role == ggui.RoleText && len(n.Name) > 40 && n.Full.Size.W < narrowest {
				x.t.Errorf("%s: the text %q is only %.0f wide", place, n.Name, n.Full.Size.W)
			}
			for _, other := range before {
				// The heading of a dialog has the place of the whole line, also below its button.
				line := dialog && (n.Role == ggui.RoleHeading || other.Role == ggui.RoleHeading)
				if place != folders && !line && (isControl(n) || isControl(other)) && meet(n.Rect, other.Rect) {
					x.t.Errorf("%s: %s %q goes into %s %q", place, n.Role, n.Name, other.Role, other.Name)
				}
			}
			before = append(before, n)
			if !isControl(n) {
				continue
			}
			if n.Offscreen {
				x.p.PerformAction(n.ID, ggui.SemanticsAction{Kind: ggui.ActionScrollIntoView})
				x.p.Settle(time.Second)
				if now, ok := x.find(n.Role, n.Name); !n.Disabled && (!ok || !whole(now)) {
					x.t.Errorf("%s: no scroll shows %s %q", place, n.Role, n.Name)
				}
			}
		}
		x.aim.Unlock()
	}
	x.p.StrictDiagnostics(x.t)
}

// endsAtItsButtons checks that the open dialog is only as high as what it shows.
func endsAtItsButtons(x *panel, place string) {
	x.t.Helper()
	const margin = 40
	var end, last float64
	for _, n := range x.front() {
		switch bottom := n.Full.Origin.Y + n.Full.Size.H; n.Role {
		case ggui.RoleDialog:
			end = bottom
		case ggui.RoleButton:
			if whole(n) { // not a folder that only a scroll shows
				last = max(last, bottom)
			}
		}
	}
	if end > last+margin {
		x.t.Errorf("%s: %.0f empty below the buttons of the dialog", place, end-last)
	}
}

// meet reports whether two places overlap and none of them is inside the other, as a part of
// a control is.
func meet(a, b ggui.Rect) bool {
	low := ggui.Pt(max(a.Origin.X, b.Origin.X), max(a.Origin.Y, b.Origin.Y))
	common := ggui.Sz(min(a.Origin.X+a.Size.W, b.Origin.X+b.Size.W)-low.X, min(a.Origin.Y+a.Size.H, b.Origin.Y+b.Size.H)-low.Y)
	return common.W > 1 && common.H > 1 && common != a.Size && common != b.Size
}

var oneBuild sync.Mutex // more builds at a time are not faster

func rowPlatforms(s *scorer) {
	for _, target := range []string{
		"windows/amd64", "windows/arm64", "darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64", "js/wasm",
	} {
		s.check(target, func(t *testing.T) {
			goos, arch, _ := strings.Cut(target, "/")
			oneBuild.Lock()
			defer oneBuild.Unlock()
			cmd := exec.Command("go", "build", "-o", filepath.Join(t.TempDir(), "program"), "../../cmd/webjjonku-gui")
			cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+arch)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%v\n%s", err, out)
			}
		})
	}
}
