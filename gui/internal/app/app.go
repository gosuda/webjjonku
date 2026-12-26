// Package app is the control panel that the desktop window and the browser share.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/i18n"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"gosuda.org/webjjonku/gui/internal/catalog"
	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
)

const (
	refreshEvery   = 2 * time.Second
	defaultProfile = "default"
)

// Options says where the control panel runs.
type Options struct {
	// Web is true in a browser, which has no folder dialog and no window to close.
	Web bool
	// Copy puts a text on the clipboard of a browser, which can refuse it. Nil uses the
	// clipboard of the window.
	Copy func(string) error
	// Lang is "en" or "ko". Empty selects the saved choice, then the system language.
	Lang string
	// Profile is the first profile to show. Empty selects the default one.
	Profile string
	// Owned lists what ends or stays when the window closes, and Quit closes it. Both
	// are nil in a browser.
	Owned func() []api.Owned
	Quit  func()
	// Open shows a web page in the browser of the person. Nil uses the one of the system.
	Open func(url string) error
}

// view is what the pages show: the last state, and why there is no newer one.
type view struct {
	api.State
	ready  bool
	failed *api.Error
}

// draft is an edit that is not saved. A refresh never overwrites it.
type draft struct {
	text *ggui.StateValue[string]
	open *ggui.StateValue[bool]
}

// problem says why a value was refused: an English sentence and a detail of the computer.
type problem struct{ fix, detail string }

// typed is a draft of a profile that is not shown.
type typed struct {
	text string
	open bool
}

type app struct {
	api  api.API
	opts Options
	host ggui.Host
	port ggui.Port
	ctx  context.Context
	wake chan struct{}

	lang    *ggui.StateValue[string]
	loc     *i18n.Localizer
	profile *ggui.StateValue[string]
	page    *ggui.StateValue[string]
	query   *ggui.StateValue[string]
	state   *ggui.StateValue[view]
	busy    *ggui.StateValue[bool]              // a start, stop, restart, or attach runs
	marked  *ggui.StateValue[string]            // the entry that a search opened
	shown   *ggui.StateValue[map[string]string] // secrets that the person revealed
	scroll  *ggui.StateValue[float64]
	wanted  *ggui.StateValue[string] // the spot that comes into the window next
	area    *widget.ScrollWidget     // the part of the window that scrolls
	fold    *ui.CollapsibleWidget    // the part of the page that opens and closes, or nil
	keep    *ggui.StateValue[bool]   // a new folder opens at every start

	checked  *ggui.StateValue[api.Doctor]
	checking *ggui.StateValue[bool]
	class    *ggui.StateValue[string] // the kind of recorded problems to show
	failures *ggui.StateValue[failures]

	drafts   map[string]draft
	left     map[string]map[string]typed          // the drafts of the profiles that the person left
	problems map[string]*ggui.StateValue[problem] // by setting ID, shown at the field
	waiting  *ggui.StateValue[map[string]any]     // by setting ID, the values of saves that run
	sections map[string]*ggui.StateValue[bool]
	focus    map[string]*ggui.FocusRef // by entry ID
	search   ggui.FocusRef

	fetches atomic.Int64 // numbers every request for the state
	applied int64        // the newest one that the pages show

	lists   sync.Mutex         // one edit of a list runs at a time
	closing ggui.OverlayHandle // the question before the window closes
}

// Build returns the root of the control panel.
func Build(host ggui.Host, service api.API, opts Options) ggui.Widget {
	if opts.Profile == "" {
		opts.Profile = defaultProfile
	}
	if opts.Open == nil {
		opts.Open = platform.OpenURL
	}
	return ggui.Component(func(b ggui.Build) ggui.Widget {
		ctx, cancel := context.WithCancel(context.Background())
		b.OnCleanup(cancel)
		a := &app{
			api: service, opts: opts, host: host, port: b.Port(), ctx: ctx, wake: make(chan struct{}, 1),
			lang:     ggui.State(startLanguage(opts.Lang)),
			profile:  ggui.State(opts.Profile),
			page:     ggui.State(string(catalog.Home)),
			query:    ggui.State(""),
			state:    ggui.State(view{}),
			busy:     ggui.State(false),
			marked:   ggui.State(""),
			shown:    ggui.State(map[string]string{}),
			scroll:   ggui.State(0.0),
			wanted:   ggui.State(""),
			keep:     ggui.State(true),
			checked:  ggui.State(api.Doctor{}),
			checking: ggui.State(false),
			class:    ggui.State(""),
			failures: ggui.State(failures{}),
			drafts:   map[string]draft{},
			left:     map[string]map[string]typed{},
			problems: map[string]*ggui.StateValue[problem]{},
			waiting:  ggui.State(map[string]any{}),
			sections: map[string]*ggui.StateValue[bool]{sectionPortal: ggui.State(false)},
			focus:    map[string]*ggui.FocusRef{},
		}
		a.loc = i18n.New(a.lang, catalog.Korean())
		for _, e := range catalog.All() {
			a.focus[e.ID] = &ggui.FocusRef{}
			a.problems[e.ID] = ggui.State(problem{})
			a.drafts[e.ID] = draft{ggui.State(""), ggui.State(false)}
		}
		host.Shortcut("cmd+k", a.search.Focus)
		if opts.Owned != nil {
			host.OnCloseRequest(a.mayClose)
		}
		go a.poll()
		return a.root()
	})
}

func startLanguage(chosen string) string {
	if chosen != "" {
		return chosen
	}
	if match := i18n.Match([]string{"en", "ko"}, platform.SystemLanguages()); match != "" {
		return match
	}
	return "en"
}

// t returns a sentence in the chosen language.
func (a *app) t(sentence string, args ...any) string { return a.loc.S(sentence, args...) }

// advice is the problem at a field in the language of now.
func (a *app) advice(id string) ggui.Readable[string] { return ggui.Map(a.problems[id], a.sentence) }

func (a *app) sentence(p problem) string {
	text := ""
	if p.fix != "" {
		text = a.t(p.fix)
	}
	if p.detail != "" {
		text += "\n" + a.t("Details: %s", p.detail)
	}
	return text
}

func (a *app) label(id string) string {
	e, _ := catalog.ByID(id)
	return a.t(e.Label)
}

func (a *app) labels(ids []string) string {
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = a.label(id)
	}
	return strings.Join(names, ", ")
}

// from derives a value from the state. Equal values do not repaint anything.
func from[T comparable](a *app, read func(view) T) *ggui.DerivedValue[T] {
	return ggui.Map(a.state, read)
}

func fromList[T comparable](a *app, read func(view) []T) *ggui.DerivedValue[[]T] {
	return ggui.Map(a.state, read).WithEqual(slices.Equal)
}

// saved decodes the saved value of a setting.
func saved[T any](v view, id string) T {
	var out T
	_ = json.Unmarshal(v.Values[id], &out) // absent before the first state
	return out
}

func (a *app) poll() {
	for {
		profile := make(chan string, 1)
		if !a.port.Post(func(u ggui.UI) { profile <- u.Peek(a.profile) }) {
			return
		}
		select {
		case <-a.ctx.Done():
			return
		case name := <-profile:
			show := a.fetch(name)
			a.port.Post(show)
		}
		select {
		case <-a.ctx.Done():
			return
		case <-a.wake:
		case <-time.After(refreshEvery):
		}
	}
}

// refresh asks for a new state now.
func (a *app) refresh() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// fetch reads the state and returns the step that shows it. A slow answer never replaces
// the answer to a later request.
func (a *app) fetch(profile string) func(ggui.UI) {
	n := a.fetches.Add(1)
	st, err := a.api.State(a.ctx, profile)
	return func(u ggui.UI) {
		if n < a.applied || u.Peek(a.profile) != profile {
			return
		}
		a.applied = n
		next := u.Peek(a.state)
		if next.failed = asError(err); err == nil {
			first := !next.ready
			next.State, next.ready = st, true
			if first && a.opts.Lang == "" && st.Language != "" {
				u.Set(a.lang, st.Language)
			}
		}
		u.Set(a.state, next)
	}
}

func asError(err error) *api.Error {
	if err == nil {
		return nil
	}
	if known, ok := errors.AsType[*api.Error](err); ok {
		return known
	}
	return &api.Error{Code: api.CodeInternal, Message: err.Error()}
}

// work is one call of the service for a profile. An action keeps the profile that it began
// with, because the person can show another one before an answer or a button in a message.
type work func(ctx context.Context, profile string) error

// read runs a call away from the interface, and then calls done.
func (a *app) read(profile string, call work, done func(ggui.UI, *api.Error)) {
	go func() {
		err := asError(call(a.ctx, profile))
		a.port.Post(func(u ggui.UI) { done(u, err) })
	}()
}

// load is read for an answer about the shown profile. It drops the answer if the person
// chose another profile meanwhile.
func (a *app) load(u ggui.UI, call work, done func(ggui.UI, *api.Error)) {
	profile := u.Peek(a.profile)
	a.read(profile, call, func(u ggui.UI, err *api.Error) {
		if a.shows(u, profile) {
			done(u, err)
		}
	})
}

func (a *app) shows(u ggui.UI, profile string) bool { return u.Peek(a.profile) == profile }

// do is read for a call that changes something. It also shows the new state, and hides the
// keys on the page, because the change can give others.
func (a *app) do(profile string, call work, done func(ggui.UI, *api.Error)) {
	var show func(ggui.UI)
	a.read(profile, func(ctx context.Context, profile string) error {
		err := call(ctx, profile)
		show = a.fetch(profile)
		return err
	}, func(u ggui.UI, err *api.Error) {
		show(u)
		if err == nil && a.shows(u, profile) {
			u.Set(a.shown, map[string]string{})
		}
		done(u, err)
	})
}

// operate is do for a call that starts or stops the Hub. Buttons for such calls wait
// until it ends.
func (a *app) operate(u ggui.UI, profile string, call work, done func(ggui.UI, *api.Error)) {
	if u.Peek(a.busy) { // a button in a message does not wait
		a.notYet(u)
		return
	}
	u.Set(a.busy, true)
	a.refresh() // shows the phase while the work runs
	a.do(profile, call, func(u ggui.UI, err *api.Error) {
		u.Set(a.busy, false)
		if a.shows(u, profile) {
			u.Set(a.checked, api.Doctor{}) // it was about the Hub from before
		}
		done(u, err)
	})
}

func (a *app) notYet(u ggui.UI) {
	ui.Toast(a.t("One moment"), a.t("Another step still runs. Try again when it ends.")).Info().Show(u)
}

// about adds the name of the profile to a message if the person sees another one now.
func (a *app) about(u ggui.UI, profile, text string) string {
	if a.shows(u, profile) {
		return text
	}
	return a.t("Profile %s", profile) + "\n" + text
}

// explain shows a problem with its next step. The technical reason comes last.
func (a *app) explain(u ggui.UI, profile string, err *api.Error) {
	title, next := catalog.Problem(err.Code)
	text := a.about(u, profile, a.t(next))
	if err.Message != "" {
		text += "\n" + a.t("Details: %s", err.Message)
	}
	toast := ui.Toast(a.t(title), text).Error().Duration(15 * time.Second)
	if port, bad := strconv.Atoi(err.Suggestion); bad == nil && err.Code == api.CodePortInUse {
		toast = toast.Action(a.t("Use port %d", port), func(u ggui.UI) {
			a.send(u, request{profile: profile, values: map[string]any{"port": port}})
		})
	}
	toast.Show(u)
}

func (a *app) tell(u ggui.UI, profile, title, text string) {
	ui.Toast(title, a.about(u, profile, text)).Success().Show(u)
}

// request is one wish to save settings of a profile, all or none.
type request struct {
	profile string
	values  map[string]any    // by setting
	typed   map[string]string // the unsaved texts that it saves, by setting
	// list is a setting that edit changes, in place of values. The edit begins with the
	// newest list, so that it keeps every change before it.
	list      string
	edit      func([]string) []string
	next      func(ggui.UI) // runs after the save, or nil
	confirmed []settings.Risk
}

func (r request) on(v view) map[string]any {
	if r.edit == nil {
		return r.values
	}
	return map[string]any{r.list: r.edit(saved[[]string](v, r.list))}
}

func encoded(values map[string]any) map[string]json.RawMessage {
	raw := make(map[string]json.RawMessage, len(values))
	for id, v := range values {
		raw[id], _ = json.Marshal(v) // strings, numbers, and lists of strings only
	}
	return raw
}

func (a *app) save(u ggui.UI, values map[string]any) {
	a.send(u, request{profile: u.Peek(a.profile), values: values})
}

// send saves. It asks before a change that opens access, shows a refused value at its
// field, and offers to undo a finished change.
func (a *app) send(u ggui.UI, r request) {
	if a.shows(u, r.profile) {
		values := r.on(u.Peek(a.state))
		for id := range r.values {
			if _, waits := u.Peek(a.waiting)[id]; waits {
				a.notYet(u)
				return
			}
		}
		for id := range values {
			u.Set(a.problems[id], problem{})
		}
		if bad := refused(u.Peek(a.state), encoded(values)); bad != nil {
			a.reject(u, r, bad)
			return
		}
		now := maps.Clone(u.Peek(a.waiting))
		maps.Copy(now, r.values)
		u.Set(a.waiting, now)
	}
	var res api.SaveResult
	a.do(r.profile, func(ctx context.Context, profile string) (err error) {
		var now view
		if r.edit != nil {
			a.lists.Lock()
			defer a.lists.Unlock()
			if now.State, err = a.api.State(ctx, profile); err != nil {
				return err
			}
		}
		res, err = a.api.Save(ctx, profile, encoded(r.on(now)), r.confirmed)
		return err
	}, func(u ggui.UI, err *api.Error) {
		if a.shows(u, r.profile) {
			now := maps.Clone(u.Peek(a.waiting))
			maps.DeleteFunc(now, func(id string, _ any) bool { _, ends := r.values[id]; return ends })
			u.Set(a.waiting, now)
			for id := range r.values {
				if d := a.drafts[id]; u.Peek(d.open) && u.Peek(d.text) == savedText(u.Peek(a.state), id) {
					u.Set(d.open, false) // it was an edit only while this save ran
				}
			}
		}
		switch {
		case err == nil:
			a.settle(u, r)
			a.reportSave(u, r.profile, res)
			if r.next != nil {
				r.next(u)
			}
		case err.Code == api.CodeConfirmationRequired:
			a.askRisks(u, r.profile, err.Risks, func(u ggui.UI) {
				r.confirmed = append(r.confirmed, err.Risks...)
				a.send(u, r)
			})
		default:
			a.reject(u, r, err)
		}
	})
}

// settle ends the unsaved edits that are saved now. An advice can also end, because the
// person followed it at another control.
func (a *app) settle(u ggui.UI, r request) {
	for id, text := range r.typed {
		a.used(u, r.profile, id, text)
	}
	if !a.shows(u, r.profile) {
		return
	}
	for id, d := range a.drafts {
		if !u.Peek(d.open) {
			u.Set(a.problems[id], problem{})
		}
	}
}

// used ends the draft of a text that has its effect now. A text that the person typed since
// then stays.
func (a *app) used(u ggui.UI, profile, id, text string) {
	if !a.shows(u, profile) {
		if a.left[profile][id].text == text {
			delete(a.left[profile], id)
		}
	} else if d := a.drafts[id]; u.Peek(d.text) == text {
		u.Set(d.text, "")
		u.Set(d.open, false)
	}
}

// refused checks values with the rules of the settings file, so that a bad one is not
// sent. The service checks folders, because only it knows this computer's paths.
func refused(v view, values map[string]json.RawMessage) *api.Error {
	known := map[string]json.RawMessage{}
	next := map[string]json.RawMessage{}
	for id, raw := range v.Values {
		if s, _ := settings.ByID(id); !s.Secret && !isFolder(id) {
			known[id] = raw
		}
	}
	for id, raw := range values {
		if !isFolder(id) {
			next[id] = raw
		}
	}
	cfg := config.Default()
	if settings.Apply(cfg, known) != nil {
		return nil // the service decides
	}
	bad, ok := errors.AsType[*settings.Error](settings.Apply(cfg, next))
	if !ok {
		return nil
	}
	return &api.Error{Code: api.CodeInvalidValue, Field: bad.ID, Message: bad.Err.Error()}
}

func isFolder(id string) bool { return id == settings.Roots || id == settings.ActiveRoot }

// reject shows why a value was refused, next to its field if the person sees one.
func (a *app) reject(u ggui.UI, r request, err *api.Error) {
	e, ok := catalog.ByID(err.Field)
	if _, edited := r.values[err.Field]; !ok || !(edited || err.Field == r.list) || e.Fix == "" || !a.shows(u, r.profile) {
		a.explain(u, r.profile, err)
		return
	}
	why := problem{fix: e.Fix}
	if isFolder(err.Field) { // the disk has many reasons
		why.detail = err.Message
	}
	u.Set(a.problems[err.Field], why)
	if u.Peek(a.page) != string(e.Page) || u.Peek(a.query) != "" { // the person went on meanwhile
		ui.Toast(a.label(err.Field), a.sentence(why)).Error().Duration(15*time.Second).
			Action(a.t("Open"), func(u ggui.UI) { a.open(u, e) }).Show(u)
		return
	}
	if section := sectionOf(err.Field); section != "" {
		u.Set(a.sections[section], true)
	}
	a.focus[err.Field].Focus()
	u.Set(a.wanted, endOf(err.Field))
}

func (a *app) reportSave(u ggui.UI, profile string, res api.SaveResult) {
	if len(res.Changed) == 0 {
		a.tell(u, profile, a.t("Nothing changed"), a.t("This value was already saved."))
		return
	}
	text := a.about(u, profile, a.labels(res.Changed))
	switch {
	case len(res.Pending) == 0:
	case a.shows(u, profile) && len(needRestart(u.Peek(a.state), res.Pending)) == 0:
		text += "\n" + a.t("This change has no effect while Portal is off.")
	default:
		text += "\n" + a.t("Restart the Hub to use the change.")
	}
	toast := ui.Toast(a.t("Saved"), text).Success().Duration(8 * time.Second)
	if res.UndoID != "" {
		toast = toast.Action(a.t("Undo"), func(ggui.UI) { a.undo(profile, res.UndoID) })
	}
	toast.Show(u)
}

func (a *app) undo(profile, id string) {
	a.do(profile, func(ctx context.Context, profile string) error {
		_, err := a.api.Undo(ctx, profile, id)
		return err
	}, func(u ggui.UI, err *api.Error) {
		if err != nil {
			a.explain(u, profile, err)
			return
		}
		a.tell(u, profile, a.t("Undone"), a.t("The earlier value is back."))
	})
}

// open leaves the search and shows one entry on its page.
func (a *app) open(u ggui.UI, e catalog.Entry) {
	if e.ID == catalog.DoPortal && portalNow(u.Peek(a.state)) == "" {
		e, _ = catalog.ByID(settings.TunnelProvider) // the page Home has no button for Portal then
	}
	a.leave(u)
	u.Set(a.query, "")
	u.Set(a.page, string(e.Page))
	u.Set(a.marked, e.ID)
	if section := sectionOf(e.ID); section != "" {
		u.Set(a.sections[section], true)
	}
	a.focus[e.ID].Focus()
	u.Set(a.wanted, endOf(e.ID))
}

// endOf and buttonsOf name the spots below a setting and below its Save button.
func endOf(id string) string     { return "end of " + id }
func buttonsOf(id string) string { return "buttons of " + id }

// spot is an invisible place that scrolls into the window when a.wanted names it. The
// focus shows only the control, but the advice and the Save button are below it.
func (a *app) spot(names ...string) ggui.Widget {
	return ggui.Leaf(func(_ *ggui.Layout, c ggui.Constraints) ggui.Size {
		return c.Constrain(ggui.Size{})
	}, func(p *ggui.Paint) {
		wanted, place := p.Get(a.wanted), p.Rect()
		if slices.Contains(names, wanted) {
			from := p.Get(a.scroll)
			a.port.Post(func(u ggui.UI) {
				if u.Peek(a.wanted) != wanted {
					return // the person left the page
				}
				place.Origin.Y += from - u.Peek(a.scroll) // the focus scrolls after this paint
				a.area.Reveal(place)
				if a.fold == nil || a.fold.Progress() <= 0 || a.fold.Progress() >= 1 { // else the page is still too short
					u.Set(a.wanted, "")
				}
			})
		}
	})
}

func (a *app) goTo(u ggui.UI, page catalog.Page) {
	a.leave(u)
	u.Set(a.query, "")
	u.Set(a.page, string(page))
}

// leave hides the secrets and the mark of the page that the person leaves, and ends its scroll.
func (a *app) leave(u ggui.UI) {
	u.Set(a.marked, "")
	u.Set(a.wanted, "")
	u.Set(a.shown, map[string]string{})
	u.Set(a.scroll, 0)
}

func (a *app) selectProfile(u ggui.UI, name string) {
	a.leave(u)
	left := map[string]typed{}
	for id, d := range a.drafts {
		left[id] = typed{u.Peek(d.text), u.Peek(d.open)}
	}
	a.left[u.Peek(a.profile)] = left
	u.Set(a.profile, name)
	u.Set(a.keep, true)
	u.Set(a.checked, api.Doctor{})
	u.Set(a.checking, false)
	u.Set(a.failures, failures{})
	u.Set(a.state, view{State: api.State{Profiles: u.Peek(a.state).Profiles}})
	for id, d := range a.drafts {
		u.Set(d.text, a.left[name][id].text)
		u.Set(d.open, a.left[name][id].open)
		u.Set(a.problems[id], problem{})
	}
	u.Set(a.waiting, map[string]any{})
	a.refresh()
}
