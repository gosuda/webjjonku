package scoreboard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/i18n"
	"github.com/ironpark/ggui/platform"

	"gosuda.org/webjjonku/gui/internal/app"
	"gosuda.org/webjjonku/gui/internal/catalog"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/control"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
	"gosuda.org/webjjonku/internal/sharedfile"
	"gosuda.org/webjjonku/internal/update"
)

// patience is long, because a busy computer needs many seconds to look for programs.
const patience = 90 * time.Second

// panel is the real control panel on the real service. A test uses it through what a
// person sees: roles, names, clicks, and keys.
type panel struct {
	t      *testing.T
	p      *ggui.Probe
	s      *control.Service
	dir    string
	web    bool
	loc    *i18n.Localizer
	picker *platform.StubFilePicker
	clicks int
	to     map[string]any // values that replace those of samples
	aim    *sync.Mutex    // held during a click or a look, see steady
}

// steady gives the window no new state while a test aims at a control and clicks it, or looks
// at one page several times. A state can change the page, for example if the Hub of a busy
// computer answers late. The click would then miss, and the looks would not agree.
type steady struct {
	api.API
	aim *sync.Mutex
}

func (s steady) State(ctx context.Context, profile string) (api.State, error) {
	st, err := s.API.State(ctx, profile)
	s.aim.Lock()
	defer s.aim.Unlock()
	return st, err
}

type setup struct {
	web    bool
	lang   string // "en" if empty
	size   ggui.Size
	config func(*config.Config)
	wrap   func(api.API) api.API
	// updates is where the panel looks for a newer version of itself, or nil.
	updates *update.Updater
}

var usedPorts sync.Map

func freePort(t *testing.T) int {
	t.Helper()
	for {
		// Systems give away the ports from 32768 up, also while a Hub of a test restarts.
		port := 20000 + rand.IntN(12000)
		if _, used := usedPorts.LoadOrStore(port, true); used {
			continue
		}
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			_ = ln.Close()
			return port
		}
	}
}

// hubProgram builds the CLI once. The service starts it as the Hub.
var hubProgram = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "webjjonku-scoreboard-")
	if err != nil {
		return "", err
	}
	name := filepath.Join(dir, "webjjonku")
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	cmd := exec.Command("go", "build", "-o", name, "./cmd/webjjonku")
	cmd.Dir = "../../.."
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("build the hub: %w\n%s", err, out)
	}
	return name, nil
})

func TestMain(m *testing.M) {
	code := m.Run()
	if name, err := hubProgram(); err == nil {
		_ = os.RemoveAll(filepath.Dir(name))
	}
	os.Exit(code)
}

func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// localOnly forbids every connection to a server that is not on this computer.
func localOnly(t *testing.T) func(*config.Config) error {
	return func(cfg *config.Config) error {
		switch provider := cfg.EffectiveTunnelProvider(); {
		case provider == config.TunnelProviderPortal,
			provider == config.TunnelProviderRelay && !strings.HasPrefix(cfg.Relay.URL, "http://127.0.0.1:"):
			t.Errorf("a test tried to open a %s connection", provider)
			return errors.New("outside connection")
		}
		return nil
	}
}

func newService(t *testing.T, dir string) *control.Service { return newServiceWith(t, dir, nil) }

func newServiceWith(t *testing.T, dir string, updates *update.Updater) *control.Service {
	t.Helper()
	program, err := hubProgram()
	if err != nil {
		t.Fatal(err)
	}
	opts := control.Options{BaseConfigDir: dir, BinaryPath: program, Version: "test", Updates: updates, StartGuard: localOnly(t)}
	if updates != nil {
		opts.Version = updates.Version
	}
	return control.New(opts)
}

// open shows the panel on a new config directory with a free port.
func open(t *testing.T, o setup) *panel {
	t.Helper()
	dir := realDir(t)
	cfg := config.Default()
	cfg.Port, cfg.KeepAwake = freePort(t), false
	if o.config != nil {
		o.config(cfg)
	}
	if err := config.SaveAtomic(dir, cfg); err != nil {
		t.Fatal(err)
	}
	s := newServiceWith(t, dir, o.updates)
	t.Cleanup(func() {
		for _, name := range []string{"default", "work"} {
			if err := s.StopHub(context.Background(), name); err != nil {
				t.Errorf("stop %s: %v", name, err)
			}
		}
		_ = s.Close()
	})
	return show(t, s, dir, o)
}

// show opens a window on a service.
func show(t *testing.T, s *control.Service, dir string, o setup) *panel {
	t.Helper()
	if o.size.W == 0 {
		o.size = ggui.Sz(1000, 800)
	}
	if o.lang == "" {
		o.lang = "en"
	}
	var service api.API = s
	if o.wrap != nil {
		service = o.wrap(s)
	}
	x := &panel{
		t: t, s: s, dir: dir, web: o.web, picker: &platform.StubFilePicker{},
		loc: i18n.New(ggui.State(o.lang), catalog.Korean()), aim: &sync.Mutex{},
	}
	service = steady{service, x.aim}
	x.p = ggui.ProbeBuilder(ggui.WithHost(func(h ggui.Host) ggui.Widget {
		sans, code := fonts()
		ggui.SetDefaultFont(sans)
		ggui.SetDefaultMonoFont(code)
		return app.Build(h, service, app.Options{Web: o.web, Lang: o.lang})
	}), o.size)
	x.p.SetDialogs(x.picker).SetClipboard(&platform.MemoryClipboard{})
	t.Cleanup(x.p.Close)
	x.waitFor(x.text("1. The Hub"))
	return x
}

// both runs a check in the window of the desktop and in the page of a browser.
func both(t *testing.T, check func(t *testing.T, web bool)) {
	t.Run("desktop", func(t *testing.T) { t.Parallel(); check(t, false) })
	t.Run("web", func(t *testing.T) { t.Parallel(); check(t, true) })
}

// text is a sentence as the window shows it.
func (x *panel) text(s string, args ...any) string { return x.loc.S(s, args...) }

func (x *panel) label(id string) string {
	x.t.Helper()
	e, ok := catalog.ByID(id)
	if !ok {
		x.t.Fatalf("the panel does not know %s", id)
	}
	return x.text(e.Label)
}

func (x *panel) until(what string, cond func() bool) {
	x.t.Helper()
	if !x.p.WaitFor(cond, patience) {
		x.t.Fatalf("no %s; the window shows:\n%s", what, x.dump())
	}
	x.p.Settle(time.Second)
}

// shows reports whether a text is anywhere on the page or in a control.
func (x *panel) shows(text string) bool {
	for _, n := range x.p.Semantics().All() {
		if strings.Contains(n.Name, text) || strings.Contains(n.Value, text) {
			return true
		}
	}
	return false
}

func (x *panel) waitFor(text string) {
	x.t.Helper()
	x.until(fmt.Sprintf("%q", text), func() bool { return x.shows(text) })
}

// nodes lists everything that a screen reader finds, in reading order.
func (x *panel) nodes() []ggui.SemNode {
	var out []ggui.SemNode
	for _, n := range x.p.Semantics().All() {
		out = append(out, n)
	}
	return out
}

func (x *panel) dump() string {
	var b strings.Builder
	tree := x.p.Semantics()
	for _, n := range tree.All() {
		depth := 0
		for at := n.Parent; at >= 0; at = tree.At(at).Parent {
			depth++
		}
		fmt.Fprintf(&b, "%s%s %q value=%q checked=%d off=%v disabled=%v\n", strings.Repeat("  ", depth), n.Role, n.Name, n.Value, n.Checked, n.Offscreen, n.Disabled)
	}
	return b.String()
}

// find returns the last control with this role and name, which is the one in front.
func (x *panel) find(role ggui.Role, name string) (ggui.SemNode, bool) {
	var found ggui.SemNode
	ok := false
	for _, n := range x.p.Semantics().All() {
		if n.Role == role && n.Name == name && !n.Disabled {
			found, ok = n, true
		}
	}
	return found, ok
}

// click scrolls a control into the window and clicks it.
func (x *panel) click(role ggui.Role, name string) {
	x.t.Helper()
	x.until(fmt.Sprintf("%s %q", role, name), func() bool {
		x.aim.Lock()
		_, ok := x.find(role, name)
		if !ok {
			x.aim.Unlock()
		}
		return ok
	})
	defer x.aim.Unlock()
	n, _ := x.find(role, name)
	if n.Offscreen || n.Rect != n.Full {
		x.p.PerformAction(n.ID, ggui.SemanticsAction{Kind: ggui.ActionScrollIntoView})
		x.p.Settle(time.Second)
		n, _ = x.find(role, name)
	}
	if n.Rect.Size.W <= 0 || n.Rect.Size.H <= 0 {
		x.t.Fatalf("%s %q is outside the window", role, name)
	}
	x.p.Click(n.Rect.Center())
	x.clicks++
	x.p.Settle(time.Second)
}

// still looks at the page while no new state can change it. A click inside would wait forever.
func (x *panel) still(look func()) {
	x.aim.Lock()
	defer x.aim.Unlock()
	x.p.Settle(time.Second)
	look()
}

func (x *panel) press(name string) { x.t.Helper(); x.click(ggui.RoleButton, name) }

// choose picks an option of a drop-down list.
func (x *panel) choose(name, option string) {
	x.t.Helper()
	x.click(ggui.RoleSelect, name)
	x.click(ggui.RoleOption, option)
}

// fill replaces the content of a text field.
func (x *panel) fill(name, text string) {
	x.t.Helper()
	x.click(ggui.RoleTextField, name)
	x.p.Key("cmd+a")
	if text == "" {
		x.p.Key("backspace")
	} else {
		x.p.Text(text)
	}
	x.p.Settle(time.Second)
}

func (x *panel) goTo(page catalog.Page) {
	x.t.Helper()
	for _, p := range catalog.Pages() {
		if p.Page != page {
			continue
		}
		if _, narrow := x.find(ggui.RoleSelect, x.text("Pages")); narrow {
			x.choose(x.text("Pages"), x.text(p.Name))
		} else {
			x.click(ggui.RoleTab, x.text(p.Name))
		}
		return
	}
	x.t.Fatalf("no page %q", page)
}

// target is the control that changes a setting.
func (x *panel) target(id string) (ggui.Role, string) {
	switch s, _ := settings.ByID(id); {
	case id == settings.Roots:
		return ggui.RoleButton, x.label(catalog.DoAttach)
	case id == settings.TunnelProvider:
		return ggui.RoleRadio, x.text(catalog.Choice(id, "portal"))
	case id == settings.ActiveRoot, s.Kind == settings.KindChoice:
		return ggui.RoleSelect, x.label(id)
	case s.Kind == settings.KindBool:
		return ggui.RoleSwitch, x.label(id)
	default:
		return ggui.RoleTextField, x.label(id)
	}
}

// reach opens the page of a setting and whatever hides its control there.
func (x *panel) reach(id string) {
	x.t.Helper()
	e, ok := catalog.ByID(id)
	if !ok {
		x.t.Fatalf("the panel does not know %s", id)
	}
	x.goTo(e.Page)
	visible := func() bool { _, ok := x.find(x.target(id)); return ok }
	if visible() {
		return
	}
	for _, role := range []ggui.Role{ggui.RoleDisclosure, ggui.RoleRadio} {
		var names []string
		for _, n := range x.p.Semantics().All() {
			if n.Role == role {
				names = append(names, n.Name)
			}
		}
		for _, name := range names {
			before := x.clicks
			x.click(role, name)
			if visible() {
				return
			}
			x.clicks = before // a person who knows the way does not try the others
		}
	}
	x.t.Fatalf("no control for %s on its page:\n%s", id, x.dump())
}

// pick answers the folder chooser of the desktop or of the browser page.
func (x *panel) pick(button, folder string) {
	x.t.Helper()
	x.picker.Paths = []string{folder}
	x.press(button)
	if !x.web {
		return
	}
	x.fill(x.text("Folder path"), folder)
	x.p.Key("enter")
	x.until("the folder "+folder, func() bool {
		n, ok := x.find(ggui.RoleTextField, x.text("Folder path"))
		choose, ready := x.find(ggui.RoleButton, x.text("Choose this folder"))
		return ok && ready && !choose.Disabled && n.Value == folder
	})
	x.press(x.text("Choose this folder"))
}

// enter makes one edit and saves it, but does not answer a question about a risk.
func (x *panel) enter(id string, value any) {
	x.t.Helper()
	x.reach(id)
	role, name := x.target(id)
	switch s, _ := settings.ByID(id); {
	case id == settings.Roots:
		x.pick(name, value.(string))
	case id == settings.TunnelProvider:
		x.click(role, x.text(catalog.Choice(id, value.(string))))
		x.press(x.text("Save"))
	case id == settings.ActiveRoot:
		x.choose(name, value.(string))
	case s.Kind == settings.KindChoice:
		x.choose(name, x.text(catalog.Choice(id, value.(string))))
	case s.Kind == settings.KindBool:
		if n, _ := x.find(role, name); (n.Checked == ggui.TriOn) == value.(bool) {
			x.t.Fatalf("%s is already %v", id, value)
		}
		x.click(role, name)
	default:
		x.fill(name, fmt.Sprint(value))
		x.p.Key("enter")
		x.p.Settle(time.Second)
	}
}

func (x *panel) asks() bool {
	_, ok := x.find(ggui.RoleButton, x.text("Yes, change it"))
	return ok
}

// saved waits for the message about a finished save, and accepts a risk before it.
func (x *panel) saved() {
	x.t.Helper()
	x.until("answer to the save", func() bool { return x.asks() || x.shows(x.text("Saved")) })
	if x.asks() {
		x.press(x.text("Yes, change it"))
	}
	x.waitFor(x.text("Saved"))
}

// onDisk reads one value of config.json by its path, without the code of the program.
func onDisk(t *testing.T, dir, id string) any {
	t.Helper()
	data, err := sharedfile.Read(filepath.Join(dir, config.ConfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	for _, part := range strings.Split(id, ".") {
		object, _ := v.(map[string]any)
		v = object[part]
	}
	return v
}

func (x *panel) disk(id string) any { x.t.Helper(); return onDisk(x.t, x.dir, id) }

// leaves lists the paths of all values in config.json, from the type itself.
func leaves() []string {
	var out []string
	var walk func(t reflect.Type, prefix string)
	walk = func(t reflect.Type, prefix string) {
		for f := range t.Fields() {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "" || name == "-" {
				continue
			}
			if f.Type.Kind() == reflect.Struct {
				walk(f.Type, prefix+name+".")
			} else {
				out = append(out, prefix+name)
			}
		}
	}
	walk(reflect.TypeFor[config.Config](), "")
	slices.Sort(out)
	return out
}
