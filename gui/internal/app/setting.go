package app

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"gosuda.org/webjjonku/gui/internal/catalog"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
)

const relayToken = "relay.token"

// setting shows one setting by its kind.
func (a *app) setting(id string) ggui.Widget {
	s, _ := settings.ByID(id)
	switch {
	case id == settings.TunnelProvider:
		return a.row(id, ui.Radios(a.draftOf(id)).Options(s.Choices).
			Format(func(v string) string { return a.t(catalog.Choice(id, v)) }).Name(a.label(id)))
	case id == settings.ActiveRoot:
		return a.mainFolder()
	case s.Kind == settings.KindBool:
		return a.row(id, ui.Switch(chosen[bool](a, id), "").Name(a.label(id)))
	case s.Kind == settings.KindChoice:
		return a.row(id, ui.Select(chosen[string](a, id)).Options(s.Choices).Format(func(v string) string { return a.t(catalog.Choice(id, v)) }).Name(a.label(id)))
	case s.Kind == settings.KindList:
		return a.list(id)
	default:
		return a.row(id, widget.Column(a.input(id), a.saveButtons(id)).Gap(8).Stretch())
	}
}

// chosen binds a control that saves at once. It shows the choice also while the save waits,
// for example for a Hub that starts.
func chosen[T any](a *app, id string) ggui.Binding[T] {
	return ggui.Bind(func(r ggui.Read) T {
		if v, waits := r.Get(a.waiting)[id].(T); waits {
			return v
		}
		return saved[T](r.Get(a.state), id)
	}, func(u ggui.UI, v T) { a.save(u, map[string]any{id: v}) })
}

// row puts the label, the help, and every note about a setting around its control.
func (a *app) row(id string, control ggui.Widget) ggui.Widget {
	e, _ := catalog.ByID(id)
	s, _ := settings.ByID(id)
	field := ui.Field(a.label(id), a.focus[id].Attach(control)).Help(a.t(e.Help)).BindError(a.advice(id))
	var body ggui.Widget = field
	if s.Kind == settings.KindBool {
		body = switchLook(field.Horizontal())
	}
	technical := "config.json: " + id
	if s.CLI != "" {
		technical = "webjjonku config " + s.CLI
	}
	has := func(list func(view) []string) ggui.Readable[bool] {
		return from(a, func(v view) bool { return slices.Contains(list(v), id) })
	}
	return a.mark(widget.Column(
		body,
		ggui.If(has(func(v view) []string { return v.StartOverrides }), func() ggui.Widget { return a.override(s) }),
		a.note(has(func(v view) []string { return needRestart(v, v.RestartPending) }), "This change waits for a restart of the Hub."),
		ui.Mono(technical).Size(12).Color(faint),
		a.spot(endOf(id)),
	).Gap(6).Stretch(), id)
}

// override explains a value that the start command of the running Hub changed.
func (a *app) override(s settings.Setting) ggui.Widget {
	if isFolder(s.ID) {
		return ui.Caption(a.t("The running Hub was started with other folders. Its next restart opens the saved ones."))
	}
	text := ui.Caption(a.t("The running Hub uses this value only until its next restart. A change here saves the new value."))
	if s.Secret {
		return text
	}
	return widget.Column(text, ui.Button(a.t("Keep this value"), func(u ggui.UI) {
		a.save(u, map[string]any{s.ID: u.Peek(a.state).Values[s.ID]})
	}).Name(a.t("Keep this value: %s", a.label(s.ID))).Outline().Size(ui.ButtonSmall)).Gap(6)
}

func (a *app) note(when ggui.Readable[bool], sentence string) ggui.Widget {
	return ggui.If(when, func() ggui.Widget { return ui.Caption(a.t(sentence)) })
}

// savedText is the saved value as a person edits it. A secret shows nothing.
func savedText(v view, id string) string {
	switch s, _ := settings.ByID(id); {
	case s.Secret || s.Kind == settings.KindList:
		return ""
	case s.Kind == settings.KindInt:
		return strconv.Itoa(saved[int](v, id))
	default:
		return saved[string](v, id)
	}
}

// draftOf binds a control to the unsaved edit of a setting, or else to its saved value.
func (a *app) draftOf(id string) ggui.Binding[string] {
	d := a.drafts[id]
	return ggui.Bind(func(r ggui.Read) string {
		if r.Get(d.open) {
			return r.Get(d.text)
		}
		return savedText(r.Get(a.state), id)
	}, func(u ggui.UI, text string) {
		starts := strings.TrimSpace(text) != "" && (!u.Peek(d.open) || strings.TrimSpace(u.Peek(d.text)) == "")
		u.Set(d.text, text)
		_, waits := u.Peek(a.waiting)[id]
		edited := waits || text != savedText(u.Peek(a.state), id) // a save that runs changes the saved value
		if s, _ := settings.ByID(id); s.Secret {
			edited = strings.TrimSpace(text) != "" // nobody sees a space there, and one alone would remove the secret
		}
		if edited && !u.Peek(d.open) {
			u.Set(a.wanted, buttonsOf(id))
		}
		u.Set(d.open, edited)
		u.Set(a.problems[id], problem{})
		if (id == settings.RelayURL || id == relayToken) && edited && starts {
			// The search shows these fields also beside another choice. The first key picks the relay
			// server, as a click does, so that the page shows what Save does.
			u.Set(a.draftOf(settings.TunnelProvider), "relay")
		}
	})
}

func (a *app) input(id string, group ...string) *ui.TextFieldWidget {
	s, _ := settings.ByID(id)
	e, _ := catalog.ByID(id)
	if len(group) == 0 {
		group = []string{id}
	}
	field := ui.TextField(a.draftOf(id)).Name(a.label(id)).Placeholder(e.Example).
		OnSubmit(func(string) { ggui.RunAction(func(u ggui.UI) { a.saveDrafts(u, group...) }) })
	if s.Secret {
		field = field.Password()
	}
	return field
}

// saveButtons appear while one of the settings has an unsaved edit.
func (a *app) saveButtons(group ...string) ggui.Widget {
	edited := ggui.Derived(func(r ggui.Read) bool {
		return slices.ContainsFunc(group, func(id string) bool { return r.Get(a.drafts[id].open) })
	})
	spots := make([]string, len(group))
	for i, id := range group {
		spots[i] = buttonsOf(id)
	}
	return ggui.If(edited, func() ggui.Widget {
		return widget.Column(widget.Row(
			ui.Button(a.t("Save"), func(u ggui.UI) { a.saveDrafts(u, group...) }),
			ui.Button(a.t("Discard"), func(u ggui.UI) {
				for _, id := range group {
					u.Set(a.drafts[id].open, false)
					u.Set(a.problems[id], problem{})
				}
			}).Outline(),
		).Gap(8), a.spot(spots...))
	})
}

// saveDrafts saves the unsaved edits of a group in one step. The choice of Portal also saves
// the typed options for Portal. The Hub would else use another server than the page shows.
func (a *app) saveDrafts(u ggui.UI, group ...string) {
	if !slices.ContainsFunc(group, func(id string) bool { return u.Peek(a.drafts[id].open) }) {
		return // Enter in a field without an edit
	}
	choice := u.Peek(a.draftOf(settings.TunnelProvider)) // what the page shows, saved or not
	if choice == "portal" && slices.Contains(group, settings.TunnelProvider) {
		for id := range a.drafts {
			if strings.HasPrefix(id, portalPrefix) {
				group = append(group, id)
			}
		}
	}
	values, typed := map[string]any{}, map[string]string{}
	for _, id := range group {
		if !u.Peek(a.drafts[id].open) {
			continue
		}
		typed[id] = u.Peek(a.drafts[id].text)
		text := strings.TrimSpace(typed[id])
		values[id] = text
		if s, _ := settings.ByID(id); s.Kind == settings.KindInt {
			n, err := strconv.Atoi(text)
			if err != nil {
				a.reject(u, request{profile: u.Peek(a.profile), values: values}, &api.Error{Code: api.CodeInvalidValue, Field: id})
				return
			}
			values[id] = n
		}
	}
	r := request{profile: u.Peek(a.profile), values: values, typed: typed}
	// A relay address does not fit to another connection, so an edit there ends unsaved. Alone
	// it would turn on the relay server, also if the page shows the saved choice again.
	dropped := request{profile: r.profile, typed: map[string]string{}}
	for _, id := range []string{settings.RelayURL, relayToken} {
		if text, edited := values[id]; edited && text != "" && choice != "relay" {
			dropped.typed[id] = typed[id]
			delete(values, id)
			delete(typed, id)
		}
	}
	if len(dropped.typed) > 0 {
		r.next = func(u ggui.UI) {
			if d := a.drafts[settings.TunnelProvider]; a.shows(u, r.profile) && u.Peek(d.open) && u.Peek(d.text) == "relay" {
				return // the person chose it again during the save
			}
			a.settle(u, dropped)
			ui.Toast(a.t("The relay server is not saved"),
				a.t("Another connection is chosen, so what you typed for the relay server is not saved.")).Info().Show(u)
		}
	}
	if len(values) > 0 {
		a.send(u, r)
	} else if r.next != nil {
		r.next(u)
	}
}

// secret adds the controls that a saved secret needs.
func (a *app) secret(id string, group ...string) ggui.Widget {
	set := from(a, func(v view) bool { return saved[api.SecretValue](v, id).Set })
	return widget.Column(
		ggui.View(set, func(set bool) ggui.Widget {
			hint := a.t("Not set")
			if set {
				hint = a.t("Saved. Enter a new value to replace it.")
			}
			return a.input(id, group...).Placeholder(hint)
		}),
		ggui.If(set, func() ggui.Widget {
			return widget.Column(
				a.reveal(id, func(s api.Secrets) string { return s.Settings[id] }),
				widget.Row(ui.Button(a.t("Remove"), func(u ggui.UI) { a.save(u, map[string]any{id: ""}) }).
					Name(a.t("Remove: %s", a.label(id))).Outline().Size(ui.ButtonSmall)),
			).Gap(8).Stretch()
		}),
	).Gap(8).Stretch()
}

const hidden = "••••••••••••"

// reveal shows a secret as dots until the person asks for it.
func (a *app) reveal(id string, pick func(api.Secrets) string) ggui.Widget {
	value := ggui.Map(a.shown, func(m map[string]string) string { return m[id] })
	fetch := func(u ggui.UI, use func(ggui.UI, string)) {
		var secrets api.Secrets
		a.load(u, func(ctx context.Context, profile string) (err error) {
			secrets, err = a.api.Secrets(ctx, profile)
			return err
		}, func(u ggui.UI, err *api.Error) {
			switch {
			case err != nil:
				a.explain(u, u.Peek(a.profile), err)
			case pick(secrets) == "":
				ui.Toast(a.t("No keys yet"), a.t("The Hub makes the keys at its first start.")).Info().Show(u)
			default:
				use(u, pick(secrets))
			}
		})
	}
	set := func(u ggui.UI, v string) {
		next := maps.Clone(u.Peek(a.shown))
		next[id] = v
		u.Set(a.shown, next)
	}
	name := a.label(id)
	if name == "" {
		name = a.t(secretNames[id])
	}
	return widget.Wrap(
		ggui.View(value, func(v string) ggui.Widget {
			if v == "" {
				return ui.Mono(hidden)
			}
			return ui.Mono(v).Selectable()
		}),
		ggui.View(value, func(v string) ggui.Widget {
			if v == "" {
				return ui.Button(a.t("Show"), func(u ggui.UI) { fetch(u, set) }).
					Name(a.t("Show: %s", name)).Outline().Size(ui.ButtonSmall)
			}
			return ui.Button(a.t("Hide"), func(u ggui.UI) { set(u, "") }).
				Name(a.t("Hide: %s", name)).Outline().Size(ui.ButtonSmall)
		}),
		ui.Button(a.t("Copy"), func(u ggui.UI) { fetch(u, func(u ggui.UI, v string) { a.copy(u, name, v) }) }).
			Name(a.t("Copy: %s", name)).Outline().Size(ui.ButtonSmall),
	).Gap(8).Align(widget.AlignCenter)
}

func (a *app) copy(u ggui.UI, name, text string) {
	profile := u.Peek(a.profile)
	if a.opts.Copy == nil {
		clipboard := a.host.Clipboard()
		clipboard.Write(text)
		if clipboard.Read() != text {
			ui.Toast(a.t("Not copied"), a.t("Another program uses the clipboard. Try again.")).Error().Show(u)
			return
		}
		a.tell(u, profile, a.t("Copied"), name)
		return
	}
	a.read(profile, func(context.Context, string) error { return a.opts.Copy(text) }, func(u ggui.UI, err *api.Error) {
		if err != nil {
			ui.Toast(a.t("Not copied"), a.t("Allow this page to use the clipboard in the settings of the browser, and try again.")).Error().Show(u)
			return
		}
		a.tell(u, profile, a.t("Copied"), name)
	})
}

// list edits a setting that holds several texts.
func (a *app) list(id string) ggui.Widget {
	items := fromList(a, func(v view) []string { return saved[[]string](v, id) })
	rows := widget.EachKeyed(items, func(s string) string { return s },
		func(_ ggui.Build, item string, _ ggui.Source[string]) ggui.Widget {
			return widget.Box(widget.Row(
				widget.Expanded(ui.Mono(item)),
				ui.Button(a.t("Remove"), func(u ggui.UI) { a.remove(u, id, item) }).
					Name(a.t("Remove: %s", item)).Outline().Size(ui.ButtonSmall),
			).Gap(8).Align(widget.AlignCenter)).Pad(5, 5, 5, 14).Radius(10).Fill(thin(line, .06))
		}).Gap(6).Else(func() ggui.Widget { return ui.Caption(a.t("The list is empty.")) })

	d := a.drafts[id]
	submit := func(u ggui.UI) {
		if text := u.Peek(d.text); u.Peek(d.open) && strings.TrimSpace(text) != "" {
			a.send(u, request{profile: u.Peek(a.profile), typed: map[string]string{id: text}, list: id, edit: with(strings.TrimSpace(text))})
		}
	}
	e, _ := catalog.ByID(id)
	entry := ui.TextField(a.draftOf(id)).Name(a.label(id)).Placeholder(e.Example).
		OnSubmit(func(string) { ggui.RunAction(submit) })
	return a.row(id, widget.Column(rows, widget.Row(
		widget.Expanded(entry),
		ui.Button(a.t("Add"), submit).Name(a.t("Add: %s", a.label(id))).Outline().BindDisabled(ggui.Not(d.open)),
	).Gap(8)).Gap(10).Stretch())
}

// with adds one text to a list that does not have it.
func with(item string) func([]string) []string {
	return func(list []string) []string {
		if slices.Contains(list, item) {
			return list
		}
		return append(list, item)
	}
}

// remove takes one text out of a list.
func (a *app) remove(u ggui.UI, id, item string) {
	a.send(u, request{profile: u.Peek(a.profile), list: id, edit: func(list []string) []string {
		return slices.DeleteFunc(list, func(s string) bool { return s == item })
	}})
}

// mainFolder offers the saved folders and any folder inside them.
func (a *app) mainFolder() ggui.Widget {
	id := settings.ActiveRoot
	folder := chosen[string](a, id)
	options := ggui.Derived(func(r ggui.Read) []string {
		list := append([]string{""}, saved[[]string](r.Get(a.state), settings.Roots)...)
		if now := r.Get(folder); !slices.Contains(list, now) {
			list = append(list, now)
		}
		return list
	}).WithEqual(slices.Equal)
	choice := ui.Select(folder).BindOptions(options).Format(func(folder string) string {
		if folder == "" {
			return a.t("The first folder in the list")
		}
		return folder
	}).Name(a.label(id))
	return a.row(id, widget.Column(choice, widget.Row(ui.Button(a.t("Choose a folder inside"), func(u ggui.UI) {
		profile := u.Peek(a.profile)
		a.chooseFolder(u, a.t("Choose a folder inside"), func(u ggui.UI, folder string) {
			a.send(u, request{profile: profile, values: map[string]any{id: folder}})
		})
	}).Outline())).Gap(8).Stretch())
}
