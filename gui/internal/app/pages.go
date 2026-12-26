package app

import (
	"bytes"
	"cmp"
	"context"
	"image/color"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/i18n"
	"github.com/ironpark/ggui/layout"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"

	"gosuda.org/webjjonku/gui/internal/catalog"
	"gosuda.org/webjjonku/internal/config"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
)

const (
	narrow     = 720 // below this width the page list becomes a menu
	maxResults = 8

	sectionPortal = "portal"
	portalPrefix  = "tunnel.portal."
	certFile      = portalPrefix + "tlsCertFile"
	keyFile       = portalPrefix + "tlsKeyFile"
)

// sectionOf names the closed section that holds a setting, or returns "".
func sectionOf(id string) string {
	if strings.HasPrefix(id, portalPrefix) {
		return sectionPortal
	}
	return ""
}

func (a *app) root() ggui.Widget {
	// A new language builds the pages again. Everything that a person typed is in a.
	page := ggui.View(a.lang, func(string) ggui.Widget { return widget.Box(a.frame()).Fill(ground) })
	page = ui.BindStrings(ggui.Map(a.lang, controlStrings), i18n.Provide(a.loc, page))
	return theme.ProvideStatic(night(), page)
}

// frame puts the page list, the profile, the search, and the language around the page.
func (a *app) frame() ggui.Widget {
	profile := a.profileSelect()
	search := a.searchField()
	language := ui.Select(ggui.Bind(
		func(r ggui.Read) string { return r.Get(a.lang) }, a.setLanguage,
	)).Options([]string{"en", "ko"}).Format(languageName).Name("Language / 언어")
	// The list calls back only for a page that it does not mark. So it marks none during a
	// search, and every page leads out of it.
	listed := ggui.Derived(func(r ggui.Read) string {
		if strings.TrimSpace(r.Get(a.query)) != "" {
			return ""
		}
		return r.Get(a.page)
	})
	page := ggui.Bind(
		func(r ggui.Read) string { return r.Get(listed) },
		func(u ggui.UI, key string) { a.goTo(u, catalog.Page(key)) },
	)

	names := map[string]string{}
	var keys []string
	var items []ui.SidebarEntry
	for _, p := range catalog.Pages() {
		key := string(p.Page)
		keys = append(keys, key)
		names[key] = a.t(p.Name)
		items = append(items, a.pageItem(p.Page, names[key], listed))
	}
	content := a.content()
	list := ui.Sidebar(page, items...).Width(sideWidth).Name(a.t("Pages")).
		Header(widget.Column(widget.Padding(wordmark(), 10, 8, 12, 8), profile, search).Gap(8).Stretch()).
		Footer(theme.Override(func(t *theme.Tokens) {
			t.InputBorder, t.Input = color.NRGBA{}, color.NRGBA{}
		}, widget.Column(language).Stretch()))
	rowsOf := func(unit float64) ggui.Widget {
		return theme.Override(func(t *theme.Tokens) { t.Space = layout.Px(unit) }, list)
	}
	return widget.Responsive(narrow,
		widget.Row(
			byHeight(lowWindow, rowsOf(unit), rowsOf(lowUnit)),
			widget.Expanded(content),
		).Stretch(),
		widget.Column(
			widget.Padding(widget.Column(
				widget.Row(widget.Expanded(profile), language).Gap(8),
				search,
				ui.Select(page).Options(keys).Format(func(k string) string { return names[k] }).Name(a.t("Pages")).
					Placeholder(a.t("Search results")),
			).Gap(8).Stretch(), 14),
			ui.Divider(),
			widget.Expanded(content),
		).Stretch())
}

func languageName(lang string) string {
	if lang == "ko" {
		return "한국어"
	}
	return "English"
}

func (a *app) setLanguage(u ggui.UI, lang string) {
	u.Set(a.lang, lang)
	profile := u.Peek(a.profile)
	a.read(profile, func(ctx context.Context, _ string) error { return a.api.SetLanguage(ctx, lang) },
		func(u ggui.UI, err *api.Error) {
			if err != nil {
				a.explain(u, profile, err)
			}
		})
}

func (a *app) profileSelect() ggui.Widget {
	type entry struct {
		Name    string
		Running bool
	}
	profiles := fromList(a, func(v view) []entry {
		list := make([]entry, len(v.Profiles))
		for i, p := range v.Profiles {
			list[i] = entry{p.Name, p.Running}
		}
		return list
	})
	return ggui.View(profiles, func(list []entry) ggui.Widget {
		names := make([]string, len(list))
		shown := map[string]string{}
		for i, p := range list {
			names[i], shown[p.Name] = p.Name, p.Name
			if p.Running {
				shown[p.Name] = a.t("%s (running)", p.Name)
			}
		}
		return ui.Select(ggui.Bind(func(r ggui.Read) string { return r.Get(a.profile) }, a.selectProfile)).
			Options(names).Format(func(name string) string { return cmp.Or(shown[name], name) }).Name(a.t("Profile"))
	})
}

func (a *app) searchField() ggui.Widget {
	field := a.search.Attach(ui.TextField(a.query).Name(a.t("Search settings")).
		Placeholder(a.t("Search settings")).
		OnSubmit(func(query string) {
			if found := catalog.Search(query); len(found) > 0 {
				ggui.RunAction(func(u ggui.UI) { a.open(u, found[0]) })
			}
		}).
		OnKey(func(ev ggui.KeyEvent) bool {
			if ev.Key != ggui.KeyEscape {
				return false
			}
			ggui.RunAction(func(u ggui.UI) { u.Set(a.query, "") })
			return true
		}))
	return widget.Stack(widget.FillX(theme.Override(func(t *theme.Tokens) { t.FieldPad.Left = 38 }, field))).
		Over(drawing(ggui.Size{}, func(c *ggui.Canvas, r ggui.Rect) {
			at := r.Origin.Add(ggui.Pt(13, (r.Size.H-17)/2))
			searchIcon().Draw(c, ggui.Rct(at, ggui.Sz(17, 17)), quiet, 0)
		}))
}

// content is everything beside the page list.
func (a *app) content() ggui.Widget {
	query := ggui.Map(a.query, strings.TrimSpace)
	body := ggui.If(ggui.Map(query, func(q string) bool { return q != "" }), func() ggui.Widget {
		return a.below(ggui.Empty(), ggui.View(query, a.results))
	}).Else(func() ggui.Widget { return ggui.View(a.shownPage(), a.pageOf) })
	a.area = widget.Scroll(body).BindOffset(a.scroll)
	return a.area
}

// shownPage is the chosen page, or Health while the settings cannot be read, or "" before
// the first state.
func (a *app) shownPage() ggui.Readable[string] {
	return ggui.Derived(func(r ggui.Read) string {
		switch v := r.Get(a.state); {
		case !v.ready:
			return ""
		case v.Values == nil:
			return string(catalog.Health)
		default:
			return r.Get(a.page)
		}
	})
}

func (a *app) pageOf(key string) ggui.Widget {
	a.fold = nil
	var build func() []ggui.Widget
	switch catalog.Page(key) {
	case catalog.Home:
		return widget.Column(a.hub(), a.under(widget.Column(a.versions(), a.banners()).Stretch(), a.homePage()...)).Stretch()
	case catalog.Folders:
		build = a.foldersPage
	case catalog.Connect:
		build = a.connectPage
	case catalog.Permissions:
		build = a.permissionsPage
	case catalog.Remote:
		build = a.remotePage
	case catalog.Behavior:
		build = a.behaviorPage
	case catalog.Health:
		build = a.healthPage
	default:
		return a.below(ggui.Empty(), widget.Padding(widget.Center(a.moment()), 46, 0))
	}
	var title, about string
	for _, p := range catalog.Pages() {
		if string(p.Page) == key {
			title, about = a.t(p.Name), a.t(p.About)
		}
	}
	return a.below(a.header(catalog.Page(key), title, about), build()...)
}

// below puts the messages and the sections of a page under its header, which can be empty.
func (a *app) below(header ggui.Widget, parts ...ggui.Widget) ggui.Widget {
	return widget.Column(header, a.under(a.banners(), parts...)).Stretch()
}

func (a *app) under(messages ggui.Widget, parts ...ggui.Widget) ggui.Widget {
	return margins(widget.Column(messages, sections(parts...)).Stretch(), 34, 56)
}

// moment stands where an answer comes soon.
func (a *app) moment() ggui.Widget {
	return widget.Row(ui.Spinner(), widget.Text(a.t("One moment"))).Gap(8)
}

func (a *app) results(query string) ggui.Widget {
	found := catalog.Search(query)
	if len(found) == 0 {
		return widget.Padding(ui.EmptyState(a.t("Nothing found"), a.t("Try another word, or look through the pages.")), 60, 20)
	}
	var items []ggui.Widget
	for _, e := range found[:min(maxResults, len(found))] {
		var page string
		for _, p := range catalog.Pages() {
			if p.Page == e.Page {
				page = a.t(p.Name)
			}
		}
		// The description of an item ends after two lines, and the help must not.
		items = append(items, linkRow(ui.Item(a.t(e.Label), "").
			Footer(widget.Column(ui.Caption(a.t(e.Help)), ui.Caption(page).Color(sky)).Gap(6).Stretch()).
			OnTap(func() { ggui.RunAction(func(u ggui.UI) { a.open(u, e) }) }), a.t(e.Label), a.t(e.Help), page))
	}
	return widget.Column(ui.Title(a.t("Search results")), ruled(6, items...)).Gap(26).Stretch()
}

// linkRow is a row that is one link. Its name has all of its texts, because a screen reader
// does not read what is inside a link.
func linkRow(row *ui.ItemWidget, texts ...string) ggui.Widget {
	row.SetName(strings.Join(slices.DeleteFunc(texts, func(s string) bool { return s == "" }), ", "))
	return bleed(theme.Override(func(t *theme.Tokens) { t.Space = layout.Px(6) }, row), itemPad)
}

// banner is what stands above every page. Its fields are texts, so an equal one does
// not repaint.
type banner struct {
	lost, configError, pending string
	noAnswer                   string   // why the running Hub tells nothing
	start                      api.Code // why the last start failed
	startDetail, freePort      string
}

func (a *app) banners() ggui.Widget {
	return ggui.View(from(a, func(v view) banner {
		var b banner
		if v.failed != nil {
			b.lost = v.failed.Error()
		}
		if v.ConfigError != nil {
			b.configError = v.ConfigError.Message
			return b
		}
		b.pending, b.noAnswer = strings.Join(needRestart(v, v.RestartPending), ","), v.NoAnswer
		if v.StartProblem != nil {
			b.start, b.startDetail, b.freePort = v.StartProblem.Code, v.StartProblem.Message, v.StartProblem.Suggestion
		}
		return b
	}), func(b banner) ggui.Widget {
		var rows []ggui.Widget
		if b.lost != "" {
			next := a.t("This window tries again by itself.")
			if a.opts.Web {
				next = a.t("Check that webjjonku-gui still runs in its terminal. If it does, open the newest link that it shows.")
			}
			rows = append(rows, warning(a.t("No connection to the control program"),
				next+"\n"+a.t("Details: %s", b.lost), nil))
		}
		if b.configError != "" {
			title, next := catalog.Problem(api.CodeConfigInvalid)
			rows = append(rows, warning(a.t(title), a.t(next)+"\n"+a.t("Details: %s", b.configError),
				ui.Button(a.t("Check the file again"), func(ggui.UI) { a.refresh() }).Outline().Size(ui.ButtonSmall)))
		}
		if b.noAnswer != "" {
			rows = append(rows, warning(a.t("The Hub does not answer"),
				a.t("Wait a moment. If this message stays, end the process with the number that the page Health shows. Then start the Hub again.")+
					"\n"+a.t("Details: %s", b.noAnswer), nil))
		}
		if b.start != "" {
			title, next := catalog.Problem(b.start)
			var fix ggui.Widget
			if port, bad := strconv.Atoi(b.freePort); bad == nil && b.start == api.CodePortInUse {
				fix = ui.Button(a.t("Use port %d", port), func(u ggui.UI) { a.save(u, map[string]any{"port": port}) }).
					Outline().Size(ui.ButtonSmall)
			}
			rows = append(rows, warning(a.t("The Hub did not start: %s", a.t(title)),
				a.t(next)+"\n"+a.t("Details: %s", b.startDetail), fix))
		}
		if b.pending != "" {
			rows = append(rows, message(ion, ui.Alert(a.t("Some changes wait for a restart"),
				a.labels(strings.Split(b.pending, ","))).
				Action(ui.Button(a.t("Restart now"), a.restart).BindDisabled(a.busy).Size(ui.ButtonSmall))))
		}
		if len(rows) == 0 {
			return ggui.Empty()
		}
		return widget.Padding(widget.Column(rows...).Gap(12).Stretch(), 0, 0, 30, 0)
	})
}

func (a *app) settings(ids ...string) []ggui.Widget {
	rows := make([]ggui.Widget, len(ids))
	for i, id := range ids {
		rows[i] = a.setting(id)
	}
	return rows
}

// text shows a sentence that depends on the state. An empty one takes no space.
func (a *app) text(sentence func(view) string) ggui.Widget {
	return ggui.View(from(a, sentence), func(s string) ggui.Widget {
		if s == "" {
			return ggui.Empty()
		}
		return widget.Text(a.t(s)).Color(soft)
	})
}

func (a *app) link(label string, page catalog.Page) ggui.Widget {
	return widget.Row(goLink(label, func(u ggui.UI) { a.goTo(u, page) }))
}

// Home

func (a *app) homePage() []ggui.Widget {
	var rights []ggui.Widget
	for _, id := range []string{"allowWrite", "allowShell", "git.allowPush", "shieldSecrets"} {
		rights = append(rights, widget.Column(ui.Divider(), widget.Padding(widget.Row(
			widget.Expanded(widget.Text(a.label(id))),
			ggui.View(from(a, func(v view) bool { return saved[bool](v, id) }), func(allowed bool) ggui.Widget {
				if allowed {
					return widget.Text(a.t("On")).Color(on.color())
				}
				return widget.Text(a.t("Off")).Color(off.color())
			}),
		).Gap(12), 12, 0)).Stretch())
	}
	return []ggui.Widget{
		section(a.t("2. Your projects"), widget.Column(
			ggui.View(ggui.Map(a.state, func(v view) []api.Profile { return v.Profiles }).
				WithEqual(func(x, y []api.Profile) bool { return reflect.DeepEqual(x, y) }), a.projects),
			widget.Row(a.mark(a.focus[catalog.DoProfile].Attach(
				ui.Button(a.t("New profile"), a.newProfile).Outline()), catalog.DoProfile)),
		).Gap(24).Stretch(), a.link(a.t("Add or change folders"), catalog.Folders)),
		section(a.t("3. Your AI app"), a.address(), a.link(a.t("Show how to connect"), catalog.Connect)),
		section(a.t("Use it from anywhere"), a.mark(widget.Column(
			a.connection(), a.relayWarning(savedRelay(a)),
			ggui.View(from(a, portalNow), a.portalButton),
		).Gap(14).Stretch(), catalog.DoPortal), a.link(a.t("More ways to connect"), catalog.Remote)),
		section(a.t("What apps may do"),
			widget.Responsive(420, widget.Grid(2, rights...).Gap(36).RowGap(0), widget.Column(rights...).Stretch()),
			a.link(a.t("Change permissions"), catalog.Permissions)),
	}
}

// hub is the top of the page Home: whether the Hub runs, its buttons, and the picture.
func (a *app) hub() ggui.Widget {
	phase := from(a, func(v view) api.Phase { return v.Phase })
	words := a.mark(widget.Column(
		ggui.View(phase, a.phaseText),
		ggui.View(phase, a.phaseButtons),
		ui.Divider(),
		a.opening(),
	).Gap(20).Stretch(), catalog.DoStart, catalog.DoStop, catalog.DoRestart, catalog.DoOpening)
	picture := a.picture()
	return hero(margins(widget.Responsive(twoColumns,
		widget.Row(widget.Flex(words, 43), widget.Flex(widget.Center(picture), 57)).Gap(16).Align(widget.AlignCenter),
		widget.Column(widget.Center(widget.Box(picture).MaxWidth(420)), words).Gap(8).Stretch(),
	), 26, 26))
}

// opening is the switch that starts the Hub together with this program.
func (a *app) opening() ggui.Widget {
	id := catalog.DoOpening
	e, _ := catalog.ByID(id)
	return switchLook(ui.Field(a.label(id), a.focus[id].Attach(ui.Switch(ggui.Bind(
		func(r ggui.Read) bool { return r.Get(a.state).AutoStart },
		func(u ggui.UI, on bool) {
			profile := u.Peek(a.profile)
			a.do(profile, func(ctx context.Context, profile string) error {
				return a.api.SetAutoStart(ctx, profile, on)
			}, func(u ggui.UI, err *api.Error) {
				if err != nil {
					a.explain(u, profile, err)
				}
			})
		},
	), "").Name(a.label(id)))).Help(a.t(e.Help)).Horizontal())
}

// portalNow is "on", "off", or "waits" for portalWaits. It is empty for a person who connects
// in another way. A running Hub uses a saved change only after a restart, and until then it
// counts what the Hub does.
func portalNow(v view) string {
	switch {
	case saved[string](v, settings.TunnelProvider) == "relay":
		return ""
	case v.Tunnel.Provider == "portal":
		return "on"
	case ownDomain(v):
		return ""
	case portalWaits(v):
		return "waits"
	}
	return "off"
}

// ownDomain reports whether the person saved an address that is not from Portal. It is another
// way to connect, and Portal would not replace it.
func ownDomain(v view) bool {
	own := saved[string](v, "publicUrl")
	return own != "" && !portalAddress(v, own)
}

// portalIdle reports whether nothing uses the options for Portal, now or after a restart. A
// connection that is off for one run only can come back with the restart.
func portalIdle(v view) bool {
	return v.Tunnel.Provider == "" && saved[string](v, settings.TunnelProvider) == settings.ProviderOff &&
		!slices.Contains(v.StartOverrides, settings.TunnelProvider)
}

// portalWaits reports whether the person saved options for Portal that nothing uses, and needs
// Portal for a connection.
func portalWaits(v view) bool {
	if !portalIdle(v) || ownDomain(v) {
		return false
	}
	usual := config.Default()
	return slices.ContainsFunc(settings.All(), func(s settings.Setting) bool {
		value, _ := settings.Value(usual, s.ID)
		return strings.HasPrefix(s.ID, portalPrefix) && !bytes.Equal(v.Values[s.ID], value) && !slices.Contains(v.StartOverrides, s.ID)
	})
}

// needRestart returns the changed settings that have an effect after a restart.
func needRestart(v view, changed []string) []string {
	return slices.DeleteFunc(slices.Clone(changed), func(id string) bool {
		return portalIdle(v) && strings.HasPrefix(id, portalPrefix)
	})
}

const portalOptionsWait = "Your options for Portal are saved, but they have no effect while Portal is off."

// portalButton turns Portal on or off. Other ways to connect are on their own page.
func (a *app) portalButton(now string) ggui.Widget {
	e, _ := catalog.ByID(catalog.DoPortal)
	switch now {
	case "off", "waits":
		text := e.Help
		if now == "waits" {
			text = portalOptionsWait
		}
		return a.turnOnPortal(text, "An option for Portal on the page Remote access is not saved yet. Save or discard it there first.",
			func(text string, button *ui.ButtonWidget) ggui.Widget {
				return widget.Column(widget.Text(text).Color(soft), widget.Row(a.focus[catalog.DoPortal].Attach(button.Outline()))).Gap(14).Stretch()
			})
	case "on":
		return widget.Row(a.focus[catalog.DoPortal].Attach(
			ui.Button(a.t("Turn off Portal"), func(u ggui.UI) { a.portal(u, false) }).Outline().BindDisabled(a.busy)))
	}
	return ggui.Empty()
}

// turnOnPortal shows a text with the button that turns Portal on. Portal would use the saved
// options, so the button waits, with the text unsaved, while the person has a typed one.
func (a *app) turnOnPortal(text, unsaved string, show func(text string, button *ui.ButtonWidget) ggui.Widget) ggui.Widget {
	typed := ggui.Derived(func(r ggui.Read) bool {
		for id, d := range a.drafts {
			if strings.HasPrefix(id, portalPrefix) && r.Get(d.open) {
				return true
			}
		}
		return false
	})
	return ggui.View(typed, func(typed bool) ggui.Widget {
		text := text
		if typed {
			text = unsaved
		}
		return show(a.t(text), ui.Button(a.label(catalog.DoPortal), func(u ggui.UI) { a.portal(u, true) }).
			BindDisabled(ggui.Derived(func(r ggui.Read) bool { return typed || r.Get(a.busy) })))
	})
}

// projects shows every folder of every profile with its status.
func (a *app) projects(profiles []api.Profile) ggui.Widget {
	groups := make([]ggui.Widget, len(profiles))
	for i, p := range profiles {
		var rows []ggui.Widget
		if len(profiles) > 1 {
			mark, phase := off, "Stopped"
			if p.Running {
				mark, phase = on, "Running"
			}
			rows = append(rows, widget.Row(widget.Expanded(ui.Heading(a.t("Profile %s", p.Name)).Size(15).Weight(ggui.WeightMedium)),
				a.status(mark, phase)).Gap(12))
		}
		if p.Unreadable {
			groups[i] = widget.Column(append(rows, widget.Text(
				a.t("The settings file of this profile cannot be read. Open the profile to see why.")).Color(amber))...).Gap(8).Stretch()
			continue
		}
		rows = append(rows, widget.Padding(ui.Caption(a.rights(p)), 0, 0, 8, 0))
		for _, f := range p.Folders {
			mark, status := folderStatus(f, p.Running)
			commits := a.commits(f)
			about := []ggui.Widget{location(f.Path)}
			if commits != "" {
				about = append(about, ui.Caption(commits))
			}
			item := ui.Item(f.Alias, "").Media(dot(mark)).Action(widget.Text(a.t(status)).Size(13).Color(mark.color())).
				Footer(widget.Padding(widget.Column(about...).Gap(3), 0, 0, 2, 22)).OnTap(func() {
				ggui.RunAction(func(u ggui.UI) {
					if u.Peek(a.profile) != p.Name {
						a.selectProfile(u, p.Name)
					}
					a.goTo(u, catalog.Folders)
				})
			})
			rows = append(rows, ui.Divider(), linkRow(item, f.Alias, f.Path, a.t(status), commits))
		}
		if len(p.Folders) == 0 {
			rows = append(rows, widget.Text(a.t("No folder yet. Add one, so that apps have something to work with.")).Color(soft))
		}
		groups[i] = widget.Column(rows...).Gap(4).Stretch()
	}
	return widget.Column(groups...).Gap(30).Stretch()
}

// status shows a state with its mark.
func (a *app) status(s state, text string) ggui.Widget {
	return widget.Row(dot(s), widget.Text(a.t(text)).Size(13).Color(s.color()).NoWrap()).Gap(8).Align(widget.AlignCenter)
}

// rights says in one line what apps may do in the folders of a profile.
func (a *app) rights(p api.Profile) string {
	var may []string
	for _, r := range []struct {
		on bool
		id string
	}{{p.Write, "allowWrite"}, {p.Shell, "allowShell"}, {p.Push, "git.allowPush"}} {
		if r.on {
			may = append(may, a.label(r.id))
		}
	}
	if len(may) == 0 {
		return a.t("Apps can only read here.")
	}
	return a.t("Allowed here: %s", strings.Join(may, ", "))
}

// folderStatus says whether apps can use a folder now.
func folderStatus(f api.Folder, running bool) (state, string) {
	switch {
	case f.Missing:
		return trouble, "Not found"
	case f.MountID != "":
		return on, "Ready"
	case running:
		return off, "Closed"
	}
	return off, "Opens with the Hub"
}

// commits says who commits in a folder, and whether the settings stop that.
func (a *app) commits(f api.Folder) string {
	switch {
	case f.CommitsBlocked && f.GitEmail == "":
		return a.t("Commits here are blocked, because Git has no email for this folder. The page Permissions lists the emails that may commit.")
	case f.CommitsBlocked:
		return a.t("Commits here are blocked, because the Git email %s is not in the list on the page Permissions.", f.GitEmail)
	case f.GitEmail != "":
		return a.t("Commits here use the email %s.", f.GitEmail)
	}
	return ""
}

func (a *app) phaseText(phase api.Phase) ggui.Widget {
	mark, title, text := off, "The Hub is stopped", "Apps cannot connect. Start the Hub to let them in."
	switch phase {
	case api.PhaseRunning:
		mark, title, text = on, "The Hub is running", "Apps can connect now."
	case api.PhaseStarting:
		title, text = "The Hub starts", "This takes a few seconds."
	case api.PhaseStopping:
		title, text = "The Hub stops", "This takes a few seconds."
	}
	step := ui.Heading(a.t("1. The Hub")).Size(14).Tracking(0).Color(soft)
	return widget.Column(
		widget.Row(dot(mark), step).Gap(10).Align(widget.AlignCenter),
		widget.Responsive(356, ui.Title(a.t(title)).Size(42), ui.Title(a.t(title))),
		widget.Text(a.t(text)).Size(15).Color(soft),
	).Gap(8).Stretch()
}

func (a *app) phaseButtons(phase api.Phase) ggui.Widget {
	button := func(id string, tap ggui.Action) *ui.ButtonWidget {
		return ui.Button(a.label(id), tap).BindDisabled(a.busy)
	}
	switch phase {
	case api.PhaseOffline:
		start := a.focus[catalog.DoStart].Attach(button(catalog.DoStart, a.start))
		return widget.Row(widget.Box(start).Radius(10).Shadow(ggui.ShadowStyle{Blur: 28, Color: thin(ion, .30)}))
	case api.PhaseRunning:
		return widget.Wrap(
			a.focus[catalog.DoStop].Attach(button(catalog.DoStop, a.stop).Outline()),
			a.focus[catalog.DoRestart].Attach(button(catalog.DoRestart, a.restart).Outline()),
		).Gap(10)
	default:
		return ui.Spinner()
	}
}

// ownAddress reports whether apps use an address of the person now, and not only later.
func ownAddress(v view) bool {
	return v.Tunnel.Provider == "" && !strings.HasPrefix(v.PublicURL, v.LocalURL)
}

// closedAddress reports whether apps get an address that only Portal can connect, and the
// Hub does not use Portal.
func closedAddress(v view) bool { return ownAddress(v) && portalAddress(v, v.PublicURL) }

// portalAddress reports whether Portal gives this address with the saved options. That is
// <name>.<server> with Keyless, and <name>.<identity>.<server> without it. If the options have
// no name, nothing tells an address of Portal from an own domain below the one of the server.
func portalAddress(v view, link string) bool {
	portal := config.PortalTunnelConfig{
		RelayURL: saved[string](v, portalPrefix+"relayUrl"), ServiceName: saved[string](v, portalPrefix+"serviceName"),
		Keyless: saved[bool](v, portalPrefix+"keyless"), TLSCertFile: saved[string](v, certFile),
	}
	server, _ := url.Parse(portal.RelayURL)
	address, _ := url.Parse(link)
	if server == nil || address == nil || server.Hostname() == "" {
		return false
	}
	parts, below := strings.CutSuffix(strings.ToLower(address.Hostname()), "."+strings.ToLower(server.Hostname()))
	name, identity, _ := strings.Cut(parts, ".")
	return below && name == portal.ServiceName &&
		(identity == "") == (portal.KeylessServer() != "") && !strings.Contains(identity, ".") &&
		slices.Contains([]string{"", "443", server.Port()}, address.Port())
}

// outside says whether apps on the internet can reach the running Hub.
func outside(v view) string {
	switch {
	case closedAddress(v):
		return "The Hub does not connect your address to the internet now."
	case ownAddress(v):
		return "Apps can also use your own web address, if it leads to this computer. The Hub does not check this."
	case v.Tunnel.Provider == "":
		return "Only programs on this computer can connect."
	case v.Tunnel.Connected && v.Tunnel.State == "warning":
		return "Apps on the internet can connect too, but a check of the connection gave a warning. Look at the recorded problems on the page Health."
	case v.Tunnel.Connected:
		return "Apps on the internet can connect too."
	}
	switch v.Tunnel.State {
	case "downloading":
		return "The Hub downloads the official Portal program. This can take a few minutes."
	case "pending_approval":
		return "The outside connection waits until the Portal server allows this computer."
	case "warning":
		return "The outside connection has a problem. Look at the recorded problems on the page Health."
	case "disconnected":
		return "The outside connection is lost. The Hub tries again."
	case "failed":
		return "The outside connection failed. Look at the recorded problems on the page Health."
	}
	if relayNeeds(v.Tunnel.Provider, saved[string](v, settings.RelayURL), saved[api.SecretValue](v, relayToken).Set) != "" {
		return "" // it cannot open, and relayWarning says why
	}
	return "The Hub opens the outside connection."
}

// connection shows what the outside connection does, through which server, and why it fails.
func (a *app) connection() ggui.Widget {
	type facts struct{ state, server, problem string }
	now := from(a, func(v view) facts {
		if v.Phase != api.PhaseRunning {
			return facts{}
		}
		return facts{outside(v), v.Tunnel.Relay, v.Tunnel.Problem}
	})
	return ggui.View(now, func(f facts) ggui.Widget {
		if f == (facts{}) {
			return ggui.Empty()
		}
		var rows []ggui.Widget
		if f.state != "" {
			rows = append(rows, widget.Text(a.t(f.state)).Color(soft))
		}
		if f.server != "" {
			rows = append(rows, ui.Caption(a.t("Server: %s", f.server)))
		}
		if f.problem != "" {
			rows = append(rows, ui.Caption(a.t("Details: %s", f.problem)))
		}
		return widget.Column(rows...).Gap(4).Stretch()
	})
}

// relayWarning lists what a relay connection still needs.
func (a *app) relayWarning(missing ggui.Readable[string]) ggui.Widget {
	return ggui.View(missing, func(ids string) ggui.Widget {
		if ids == "" {
			return ggui.Empty()
		}
		return warning(a.t("The relay server will not connect"),
			a.t("Still missing: %s", a.labels(strings.Split(ids, ","))), nil)
	})
}

func relayNeeds(provider, url string, token bool) string {
	var ids []string
	if provider == "relay" && url == "" {
		ids = append(ids, settings.RelayURL)
	}
	if provider == "relay" && !token {
		ids = append(ids, relayToken)
	}
	return strings.Join(ids, ",")
}

func savedRelay(a *app) ggui.Readable[string] {
	return from(a, func(v view) string {
		return relayNeeds(saved[string](v, settings.TunnelProvider), saved[string](v, settings.RelayURL),
			saved[api.SecretValue](v, relayToken).Set)
	})
}

// address shows the address for apps, and says who can use it.
func (a *app) address() ggui.Widget {
	link := from(a, func(v view) string { return v.MCPURL })
	return widget.Column(
		widget.Wrap(
			ggui.View(link, func(s string) ggui.Widget { return ui.Mono(s).Size(19).Color(ice).Selectable() }),
			ui.Button(a.t("Copy the address"), func(u ggui.UI) {
				a.copy(u, a.label(catalog.DoAddress), u.Peek(link))
			}),
		).Gap(18).RunGap(10).Align(widget.AlignCenter),
		a.text(func(v view) string {
			if closedAddress(v) {
				return "The Hub does not connect this address to the internet now, because Portal is off."
			}
			if ownAddress(v) {
				return "The Hub does not check whether this address leads to this computer."
			}
			if v.Tunnel.Provider == "" {
				return "Only programs on this computer can use this address. A web app such as ChatGPT also needs remote access."
			}
			if v.Tunnel.Provider == "portal" && !v.Tunnel.Connected && strings.HasPrefix(v.PublicURL, v.LocalURL) {
				return "This address works only on this computer. The address for the internet appears here when Portal is connected."
			}
			if v.Tunnel.Provider != "" && !v.Tunnel.Connected {
				return "This address does not work from the internet yet, because the outside connection is not ready."
			}
			return ""
		}),
	).Gap(12).Stretch()
}

// Folders

func (a *app) foldersPage() []ggui.Widget {
	type entry struct {
		api.Folder
		first bool
	}
	folders := fromList(a, func(v view) []entry {
		list := make([]entry, len(v.Folders))
		for i, f := range v.Folders {
			list[i] = entry{f, i == 0}
		}
		return list
	})
	list := widget.EachKeyed(folders, func(e entry) entry { return e },
		func(_ ggui.Build, e entry, _ ggui.Source[entry]) ggui.Widget {
			if e.first {
				return a.folder(e.Folder)
			}
			return widget.Column(ui.Divider(), a.folder(e.Folder)).Gap(20).Stretch()
		},
	).Gap(20).Else(func() ggui.Widget {
		return widget.Text(a.t("No folder yet. Add one, so that apps have something to work with.")).Color(soft)
	})

	id := settings.Roots
	e, _ := catalog.ByID(id)
	button := ui.Button(a.label(catalog.DoAttach), func(u ggui.UI) {
		profile := u.Peek(a.profile)
		a.chooseFolder(u, a.label(catalog.DoAttach), func(u ggui.UI, path string) { a.add(u, profile, path) })
	}).BindDisabled(a.busy)
	form := widget.Column(
		switchLook(ui.Field(a.label(id), a.focus[id].Attach(ui.Switch(a.keep, "").Name(a.label(id)))).
			Help(a.t(e.Help)).BindError(a.advice(id)).Horizontal()),
		ggui.If(ggui.Not(a.keep), a.forNow),
		widget.Row(a.focus[catalog.DoAttach].Attach(button)),
	).Gap(16).Stretch()
	otherRun := from(a, func(v view) bool { return slices.Contains(v.StartOverrides, id) })
	return []ggui.Widget{
		section(a.t("Your folders"), widget.Column(
			a.note(otherRun, "The running Hub was started with other folders. Its next restart opens the saved ones."),
			list,
		).Gap(12).Stretch()),
		section(a.label(catalog.DoAttach), a.mark(form, catalog.DoAttach, id)),
		section(a.t("For apps that do not choose a folder"), a.setting(settings.ActiveRoot)),
	}
}

// forNow explains a folder that stays open only as long as this program.
func (a *app) forNow() ggui.Widget {
	until := "The folder stays open until you close it or this window."
	if a.opts.Web {
		until = "The folder stays open after you close this browser tab. It closes when webjjonku-gui ends in its terminal."
	}
	return widget.Column(
		ui.Field(a.t("Name for the apps (optional)"), ui.TextField(a.drafts[catalog.DoAttach].text).Placeholder("my-project")).
			Help(a.t("Apps see this name. Leave it empty to use the name of the folder.")),
		ui.Caption(a.t(until)),
		ggui.View(from(a, func(v view) string { return strings.Join(v.Credentials, ", ") }), func(names string) ggui.Widget {
			if names == "" {
				return ggui.Empty()
			}
			return ui.Caption(a.t("Commands in this folder can use these sign-ins of your account: %s", names))
		}),
	).Gap(10).Stretch()
}

// location shows a whole path, or a text with one, because its end says which project it
// is. A line may also end after a backslash, which text alone does not allow.
func location(path string) ggui.Widget {
	return widget.Semantics(ui.Mono(strings.ReplaceAll(path, `\`, "\\\u200b")).Size(12.5).Color(soft), ggui.RoleText, path)
}

func (a *app) folder(f api.Folder) ggui.Widget {
	e, _ := catalog.ByID(settings.Roots)
	button := func(label string, tap ggui.Action) ggui.Widget {
		return ui.Button(a.t(label), tap).Name(a.t(label) + ": " + f.Alias).Outline().BindDisabled(a.busy)
	}
	var note string
	var actions []ggui.Widget
	switch {
	case f.Missing:
		note = "The Hub cannot find this folder now. It cannot start until the folder is back or removed from the list."
	case f.Source == api.SourceSaved:
		note = "Opens at every start of the Hub. Its files stay when you take it off the list."
	case f.Source == api.SourceMine:
		note = "Stays open until you close it or this program ends."
	case f.Source == api.SourceRun:
		note = "Stays open until the Hub restarts."
	case f.Saved != "":
		note = "This folder is on the list, and a terminal or another window opened it too. Apps can use it until it closes there."
	default:
		note = "A terminal or another window opened this folder. Apps can use it until it closes there."
	}
	if f.Saved == "" {
		actions = append(actions, button(e.Label, func(u ggui.UI) { a.saveFolder(u, u.Peek(a.profile), f.Path) }))
	} else {
		actions = append(actions, button("Take off the list", func(u ggui.UI) { a.remove(u, settings.Roots, f.Saved) }))
	}
	if f.Source == api.SourceMine {
		actions = append(actions, button("Close", func(u ggui.UI) { a.detach(u, f) }))
	}
	running := from(a, func(v view) bool { return v.Phase == api.PhaseRunning })
	rows := []ggui.Widget{
		widget.Row(widget.Expanded(widget.Text(f.Alias).Size(16).Weight(ggui.WeightMedium)),
			ggui.View(running, func(open bool) ggui.Widget {
				mark, status := folderStatus(f, open)
				return widget.Text(a.t(status)).Color(mark.color()).NoWrap()
			})).Gap(12),
		location(f.Path), ui.Caption(a.t(note)),
	}
	if text := a.commits(f); text != "" {
		rows = append(rows, ui.Caption(text))
	}
	rows = append(rows, widget.Padding(ggui.View(running, func(open bool) ggui.Widget {
		if open && f.MountID == "" && !f.Missing {
			now := button("Open now", func(u ggui.UI) { a.attach(u, u.Peek(a.profile), f.Path, "") })
			return widget.Wrap(append([]ggui.Widget{now}, actions...)...).Gap(10)
		}
		return widget.Wrap(actions...).Gap(10)
	}), 10, 0, 0, 0))
	mark := ggui.View(running, func(open bool) ggui.Widget {
		mark, _ := folderStatus(f, open)
		return dot(mark)
	})
	return widget.Row(widget.Padding(mark, 5, 0, 0, 0), widget.Expanded(widget.Column(rows...).Gap(4).Stretch())).
		Gap(14).Align(widget.AlignStart)
}

// Connect an app

const (
	magicURL   = "magicUrl"
	bearerKey  = "bearerKey"
	approveKey = "approveKey"
)

// secretNames names the keys that are no setting.
var secretNames = map[string]string{
	magicURL: "Private link address", bearerKey: "Access key value", approveKey: "Approval key",
}

func (a *app) connectPage() []ggui.Widget {
	count := from(a, func(v view) string {
		if v.SignIn.Clients == nil {
			return ""
		}
		return a.t("Apps that are signed in now: %d", *v.SignIn.Clients)
	})
	way := func(parts ...ggui.Widget) ggui.Widget { return widget.Column(parts...).Gap(12).Stretch() }
	return []ggui.Widget{
		section(a.label(catalog.DoAddress), a.mark(widget.Column(
			a.focus[catalog.DoAddress].Attach(a.address()),
			widget.Text(a.t("In your AI app, add a new connector (many apps call it an MCP server) and paste this address. The app then opens the approval page, or it asks for the access key.")).Color(soft),
		).Gap(12).Stretch(), catalog.DoAddress)),
		section(a.t("Ways to connect"), rows(
			way(a.setting("auth.magicLinkEnabled"),
				a.key(magicURL, func(s api.SignIn) bool { return s.MagicLink }, func(s api.Secrets) string { return s.MagicURL }),
				a.text(func(v view) string {
					if v.Tunnel.Provider == "portal" && saved[bool](v, "auth.magicLinkEnabled") {
						return "The private link does not work while Portal connects this computer to the internet."
					}
					return ""
				})),
			way(a.setting("auth.bearerEnabled"),
				a.key(bearerKey, func(s api.SignIn) bool { return s.Bearer }, func(s api.Secrets) string { return s.BearerKey })),
			way(a.setting("auth.oauthEnabled"),
				a.key(approveKey, func(s api.SignIn) bool { return s.OAuth }, func(s api.Secrets) string { return s.ApproveKey })),
			a.setting("auth.extraRedirectHosts"),
		)),
		section(a.t("Keys and sign-ins"), rows(
			a.row("auth.staticKey", widget.Column(a.secret("auth.staticKey"), a.saveButtons("auth.staticKey")).Gap(8).Stretch()),
			a.action(catalog.DoRotate, a.rotate),
			widget.Column(ggui.View(count, func(text string) ggui.Widget {
				if text == "" {
					return ggui.Empty()
				}
				return widget.Text(text)
			}), a.action(catalog.DoRevoke, a.revoke)).Gap(8).Stretch(),
		)),
	}
}

// key shows one connection key while its way to connect is in effect.
func (a *app) key(id string, used func(api.SignIn) bool, pick func(api.Secrets) string) ggui.Widget {
	return ggui.If(from(a, func(v view) bool { return used(v.SignIn) }), func() ggui.Widget {
		return widget.Box(widget.Column(ui.Caption(a.t(secretNames[id])), a.reveal(id, pick)).Gap(6).Stretch()).
			Pad(12, 16).Radius(10).Fill(thin(ion, .06))
	})
}

// action shows a button with its explanation.
func (a *app) action(id string, tap ggui.Action) ggui.Widget {
	e, _ := catalog.ByID(id)
	return a.mark(widget.Column(
		widget.Text(a.t(e.Help)).Color(soft),
		widget.Row(a.focus[id].Attach(ui.Button(a.label(id), tap).Outline().BindDisabled(a.busy))),
	).Gap(12).Stretch(), id)
}

// Permissions and Behavior

func (a *app) permissionsPage() []ggui.Widget {
	return []ggui.Widget{
		section(a.t("What apps may do"), rows(a.settings("allowWrite", "allowShell", "git.allowPush", "git.allowedGitEmails")...)),
		section(a.t("Protection"), rows(a.settings("shieldSecrets", "forceReadOnlyAnnotations")...)),
	}
}

func (a *app) behaviorPage() []ggui.Widget {
	return []ggui.Widget{
		section(a.t("While the Hub runs"), rows(a.settings("keepAwake", "watchdogReminder")...)),
		section(a.t("Long text as an image"), rows(a.settings("snapCompact.enabled", "snapCompact.mode", "snapCompact.frameSize",
			"snapCompact.minTokens", "snapCompact.minSavingsPct", settings.SnapFontPath)...)),
	}
}

// Remote access

func (a *app) remotePage() []ggui.Widget {
	group := []string{settings.TunnelProvider, settings.RelayURL, relayToken}
	provider, url := a.draftOf(settings.TunnelProvider), a.draftOf(settings.RelayURL)
	relay := ggui.Derived(func(r ggui.Read) bool {
		marked := r.Get(a.marked)
		return r.Get(provider) == "relay" || marked == settings.RelayURL || marked == relayToken ||
			r.Get(a.drafts[settings.RelayURL].open) || r.Get(a.drafts[relayToken].open)
	})
	missing := ggui.Derived(func(r ggui.Read) string {
		token := r.Get(a.drafts[relayToken].open) || saved[api.SecretValue](r.Get(a.state), relayToken).Set
		return relayNeeds(r.Get(provider), strings.TrimSpace(r.Get(url)), token)
	})
	waits := ggui.Derived(func(r ggui.Read) bool {
		return r.Get(provider) == settings.ProviderOff && portalWaits(r.Get(a.state))
	})
	portal := a.settings(portalPrefix+"relayUrl", portalPrefix+"keyless", portalPrefix+"serviceName")
	portal = append(portal,
		a.row(certFile, a.input(certFile, certFile, keyFile)),
		a.row(keyFile, a.input(keyFile, certFile, keyFile)),
		a.saveButtons(certFile, keyFile))
	portal = append(portal, a.settings(portalPrefix+"monitor.enabled", portalPrefix+"monitor.dnsResolver",
		portalPrefix+"monitor.baselineFile")...)
	a.fold = ui.Collapsible(a.sections[sectionPortal], a.t("Options for Portal"),
		widget.Padding(widget.Column(portal...).Gap(22).Stretch(), 14, foldPad))
	return []ggui.Widget{
		section(a.t("Outside connection"), widget.Column(
			a.connection(),
			a.setting(settings.TunnelProvider),
			ggui.If(waits, func() ggui.Widget {
				return a.turnOnPortal(portalOptionsWait, "You changed an option for Portal, but it is not saved yet. Save or discard the change first.",
					func(text string, button *ui.ButtonWidget) ggui.Widget {
						return message(ion, ui.Alert(a.t("Portal is not turned on"), text).Action(button))
					})
			}),
			ggui.If(relay, func() ggui.Widget {
				return widget.Column(
					a.row(settings.RelayURL, a.input(settings.RelayURL, group...)),
					a.row(relayToken, a.secret(relayToken, group...)),
				).Gap(18).Stretch()
			}),
			a.relayWarning(missing),
			a.saveButtons(group...),
			bleed(a.fold, foldPad),
		).Gap(18).Stretch()),
		section(a.t("Address on this computer"), rows(a.settings("port", "publicUrl", "basePath", "trustProxy")...)),
	}
}

// Health

// checkNames names the checks that are not the name of a program.
var checkNames = map[string]string{
	"config": "Settings file", "git": "Git", "hub": "Connection to the Hub", "failures": "List of recorded problems",
	"ripgrep": "Fast search (ripgrep)", "portal_program": "Portal program", "portal_identity": "Portal identity file",
}

// checkFixes says what to do after a failed check.
var checkFixes = map[string]string{
	"config": "Open the file, correct it, and check again. This program does not change it until then.",
	"git":    "Install Git, and then check again.", "hub": "Stop the Hub and start it again. Then check again.",
	"failures": "Close other programs that use the file with the recorded problems, and then check again.",
}

var failureNames = map[string]string{
	"": "All problems", "panic": "Sudden stops", "tool_internal": "Tools", "relay": "Outside connection",
	"auth": "Sign-in", "runtime": "The Hub",
}

func (a *app) healthPage() []ggui.Widget {
	type facts struct {
		version, dir string
		pid          int
	}
	about := from(a, func(v view) facts { return facts{v.Version, v.ConfigDir, v.PID} })
	return []ggui.Widget{
		section(a.label(catalog.DoCheck), a.mark(widget.Column(
			widget.Row(a.focus[catalog.DoCheck].Attach(ui.Button(a.t("Check now"), a.check).BindDisabled(a.checking))),
			ggui.If(a.checking, a.moment).Else(func() ggui.Widget { return ggui.View(a.checked, a.checks) }),
		).Gap(18).Stretch(), catalog.DoCheck)),
		section(a.label(catalog.DoFailures), a.mark(widget.Column(
			widget.Wrap(
				ui.Select(ggui.Bind(func(r ggui.Read) string { return r.Get(a.class) }, func(u ggui.UI, class string) {
					u.Set(a.class, class)
					a.listFailures(u)
				})).Options([]string{"", "panic", "tool_internal", "relay", "auth", "runtime"}).
					Format(func(class string) string { return a.t(failureNames[class]) }).Name(a.t("Kind of problem")),
				a.focus[catalog.DoFailures].Attach(ui.Button(a.t("Show recorded problems"), a.listFailures).Outline()),
			).Gap(8),
			ggui.View(a.failures, a.failureRows),
		).Gap(18).Stretch(), catalog.DoFailures)),
		section(a.t("About"), widget.Column(ggui.View(about, func(f facts) ggui.Widget {
			fact := func(name, value string) ggui.Widget {
				label, text := widget.Text(a.t(name)).Color(quiet), ui.Mono(value).Selectable()
				return widget.Responsive(420,
					widget.Row(widget.Box(label).Width(190), widget.Expanded(text)).Align(widget.AlignStart),
					widget.Column(label, text).Stretch())
			}
			rows := []ggui.Widget{fact("Version", f.version), fact("Folder with the settings", f.dir)}
			if f.pid != 0 {
				rows = append(rows, fact("Process number of the Hub", strconv.Itoa(f.pid)))
			}
			return widget.Column(rows...).Gap(8).Stretch()
		}), a.updates()).Gap(20).Stretch()),
	}
}

func (a *app) check(u ggui.UI) {
	var res api.Doctor
	u.Set(a.checking, true)
	a.load(u, func(ctx context.Context, profile string) (err error) {
		res, err = a.api.Doctor(ctx, profile)
		return err
	}, func(u ggui.UI, err *api.Error) {
		u.Set(a.checking, false)
		if err != nil {
			a.explain(u, u.Peek(a.profile), err)
			return
		}
		u.Set(a.checked, res)
	})
}

func (a *app) checks(res api.Doctor) ggui.Widget {
	if len(res.Checks) == 0 {
		return ggui.Empty()
	}
	summary := widget.Text(a.t("Everything that WebJjonku needs is here")).Size(16).Color(sky)
	if !res.Healthy {
		summary = widget.Text(a.t("Something needs your attention") + "\n" + a.t("Look at the lines with \"Problem\" below.")).Color(amber)
	}
	items := []ggui.Widget{summary}
	for _, c := range res.Checks {
		name := c.Name
		if text, ok := checkNames[c.Name]; ok {
			name = a.t(text)
		}
		mark, result, fix := on, "OK", ""
		switch {
		case c.Name == "hub" && !c.OK && c.Optional:
			mark, result, fix = off, "Not running", "Start the Hub on the page Home, so that apps can connect. Then check again."
		case c.Name == "portal_program" && !c.OK:
			mark, result, fix = off, "Not downloaded yet", "The Hub downloads it when it opens the outside connection."
		case c.Detail == "not_initialized":
			mark, result, fix = off, "Not made yet", "The Hub makes it when it opens the outside connection."
		case !c.OK && c.Optional:
			mark, result = off, "Not installed (optional)"
		case !c.OK:
			mark, result, fix = trouble, "Problem", checkFixes[c.Name]
		}
		detail := c.Detail
		switch {
		case c.Name == "failures" && c.OK:
			detail = a.t("Recorded: %s", c.Detail)
		case detail == "not_initialized":
			detail = ""
		}
		row := []ggui.Widget{widget.Row(widget.Expanded(widget.Text(name).Weight(ggui.WeightMedium)),
			widget.Text(a.t(result)).Color(mark.color())).Gap(12)}
		if detail != "" {
			row = append(row, location(detail))
		}
		if fix != "" {
			row = append(row, widget.Text(a.t(fix)).Color(soft))
		}
		items = append(items, widget.Row(widget.Padding(dot(mark), 4, 0, 0, 0),
			widget.Expanded(widget.Column(row...).Gap(3).Stretch())).Gap(14).Align(widget.AlignStart))
	}
	return ruled(14, items...)
}

func (a *app) listFailures(u ggui.UI) {
	class := u.Peek(a.class)
	var list []api.Failure
	a.load(u, func(ctx context.Context, profile string) (err error) {
		list, err = a.api.Failures(ctx, profile, class)
		return err
	}, func(u ggui.UI, err *api.Error) {
		if u.Peek(a.class) != class {
			return // the list of the kind that the person chose then comes too
		}
		if err != nil {
			a.explain(u, u.Peek(a.profile), err)
			return
		}
		u.Set(a.failures, failures{list, true})
	})
}

// failures is a loaded list, so that an empty one can say that there is nothing.
type failures struct {
	list   []api.Failure
	loaded bool
}

func (a *app) failureRows(f failures) ggui.Widget {
	if !f.loaded {
		return ggui.Empty()
	}
	if len(f.list) == 0 {
		return widget.Text(a.t("There are no recorded problems of this kind."))
	}
	items := make([]ggui.Widget, len(f.list))
	for i, rec := range f.list {
		when := rec.Time.Local().Format(timeFormat)
		where := []string{when, a.t(failureNames[rec.Class]), cmp.Or(rec.Component, rec.Tool)}
		where = slices.DeleteFunc(where, func(s string) bool { return s == "" })
		items[i] = widget.Row(
			widget.Expanded(widget.Column(widget.Text(shorten(rec.Message, 160)), ui.Caption(strings.Join(where, ", "))).Gap(3).Stretch()),
			ui.Button(a.t("Open"), func(u ggui.UI) { a.openFailure(u, rec) }).
				Name(a.t("Open: %s", when)).Outline().Size(ui.ButtonSmall),
		).Gap(12)
	}
	return ruled(14, items...)
}

const timeFormat = "2006-01-02 15:04:05"

func shorten(text string, limit int) string {
	text = strings.Join(strings.Fields(text), " ")
	if runes := []rune(text); len(runes) > limit {
		return string(runes[:limit]) + "..."
	}
	return text
}

// openFailure shows everything that the Hub wrote down about one problem.
func (a *app) openFailure(u ggui.UI, rec api.Failure) {
	var rows []ggui.Widget
	for _, f := range []struct{ name, value string }{
		{"Problem", rec.Message}, {"Kind of problem", a.t(failureNames[rec.Class])}, {"Time", rec.Time.Local().Format(timeFormat)},
		{"Program part", rec.Component}, {"Tool", rec.Tool}, {"More details", rec.Detail}, {"Input of the tool", rec.Args},
		{"Place in the program", strings.Join(rec.Stack, "\n")}, {"Number of the call", rec.CallID},
		{"Number of the chat", rec.ChatID}, {"Version of the Hub", rec.Version}, {"System", rec.System},
		{"Number of the record", rec.ID}, {"Fingerprint", rec.Fingerprint},
	} {
		if f.value != "" {
			rows = append(rows, widget.Column(ui.Caption(a.t(f.name)), ui.Mono(f.value).Selectable()).Gap(2).Stretch())
		}
	}
	var dialog ggui.OverlayHandle
	dialog = u.Present(ui.Dialog(a.t("Recorded problem"),
		scrolls(widget.Column(rows...).Gap(10).Stretch())).
		Footer(ui.Button(a.t("Close"), func(ggui.UI) { dialog.Dismiss() }).Outline()))
}
