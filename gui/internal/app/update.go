package app

import (
	"context"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"gosuda.org/webjjonku/gui/internal/catalog"
	api "gosuda.org/webjjonku/internal/controlapi"
)

// news is what the page Home says about versions.
type news struct {
	step     api.UpdateStep
	version  string
	mine     string // the version of this program
	page     string // describes the newest version
	byHand   bool
	problem  string // why the last try failed
	outdated bool   // a restart gives the Hub a newer version
}

func (a *app) news() *ggui.DerivedValue[news] {
	return from(a, func(v view) news {
		n := news{step: v.Update.Step, version: v.Update.Version, mine: "v" + strings.TrimPrefix(v.Version, "v"), page: v.Update.Page, byHand: v.Update.ByHand}
		if v.Update.Problem != nil {
			n.problem = v.Update.Problem.Message
		}
		n.outdated = slices.ContainsFunc(v.Profiles, func(p api.Profile) bool { return p.Name == v.Profile && p.Outdated })
		return n
	})
}

// versions stands above the page Home while there is something to do about a version.
func (a *app) versions() ggui.Widget {
	return ggui.View(a.news(), func(n news) ggui.Widget {
		var rows []ggui.Widget
		say := func(title, text string, button *ui.ButtonWidget) {
			alert := ui.Alert(title, text)
			if button != nil {
				alert = alert.Action(button.Size(ui.ButtonSmall))
			}
			rows = append(rows, message(ion, alert))
		}
		switch n.step {
		case api.UpdateReady:
			say(a.t("WebJjonku %s is available", n.version),
				a.t("You have %s. Your settings and folders stay as they are.", n.mine), a.install(n))
		case api.UpdateInstalling:
			say(a.t("WebJjonku %s is on its way", n.version), a.t("You can continue to work."), nil)
		case api.UpdateInstalled:
			say(a.t("WebJjonku %s is installed", n.version), a.again(), nil)
		}
		if n.outdated {
			say(a.t("The Hub still runs an older version"), a.t("Restart it to use the new one."),
				ui.Button(a.t("Restart now"), a.restart).BindDisabled(a.busy))
		}
		if len(rows) == 0 {
			return ggui.Empty()
		}
		return widget.Padding(widget.Column(rows...).Gap(12).Stretch(), 0, 0, 30, 0)
	})
}

// again says how the installed version comes into use.
func (a *app) again() string {
	if a.opts.Web {
		return a.t("Stop webjjonku-gui in its terminal and start it again to use it.")
	}
	return a.t("Close this program and open it again to use it.")
}

// install is the button for a version that is ready.
func (a *app) install(n news) *ui.ButtonWidget {
	if n.byHand {
		return a.download(n)
	}
	return ui.Button(a.t("Update now"), func(u ggui.UI) {
		profile := u.Peek(a.profile)
		a.refresh() // shows the step while the work runs
		a.do(profile, func(ctx context.Context, _ string) error { return a.api.InstallUpdate(ctx, n.version) },
			func(u ggui.UI, err *api.Error) {
				if err != nil {
					a.explain(u, profile, err)
				}
			})
	})
}

func (a *app) download(n news) *ui.ButtonWidget {
	return ui.Button(a.t("Open the download page"), a.show(n.page))
}

// show opens a web page, or gives its address if that does not work.
func (a *app) show(page string) ggui.Action {
	return func(u ggui.UI) {
		if err := a.opts.Open(page); err != nil {
			ui.Toast(a.t("The page did not open"), page).Error().Show(u)
		}
	}
}

// updates is the part of the page Health about the version of this program.
func (a *app) updates() ggui.Widget {
	id := catalog.DoUpdate
	return a.mark(ggui.View(a.news(), func(n news) ggui.Widget {
		var says ggui.Widget = ggui.Empty()
		buttons := []ggui.Widget{a.focus[id].Attach(ui.Button(a.label(id), a.look).Outline().
			Disabled(n.step == api.UpdateLooking || n.step == api.UpdateInstalling))}
		text := func(s string, args ...any) { says = widget.Text(a.t(s, args...)).Color(soft) }
		switch n.step {
		case api.UpdateUnknown:
			if n.problem != "" {
				text("The newest version is not known. Check your internet connection and try again.")
			}
		case api.UpdateLooking:
			says = a.moment()
		case api.UpdateNone:
			text("This is the newest version.")
		case api.UpdateNoNumber:
			text("This copy does not know its version. The newest one is %s.", n.version)
			buttons = append(buttons, a.download(n).Outline())
		case api.UpdateNoFile:
			text("Version %s is not ready for this kind of computer.", n.version)
			buttons = append(buttons, a.download(n).Outline())
		case api.UpdateReady:
			text("Version %s is available.", n.version)
			buttons = append([]ggui.Widget{a.install(n)}, buttons...)
			if !n.byHand {
				buttons = append(buttons, goLink(a.t("What is new"), a.show(n.page)))
			}
		case api.UpdateInstalling:
			says = a.moment()
		case api.UpdateInstalled:
			says = widget.Text(a.t("Version %s is installed.", n.version) + " " + a.again()).Color(sky)
			buttons = nil
		}
		parts := []ggui.Widget{says}
		if n.problem != "" {
			if n.step == api.UpdateReady {
				parts = append(parts, widget.Text(a.t("The last try did not work.")).Color(amber))
			}
			parts = append(parts, widget.Text(a.t("Details: %s", n.problem)).Color(quiet))
		}
		if len(buttons) > 0 {
			parts = append(parts, widget.Wrap(buttons...).Gap(8))
		}
		return widget.Column(parts...).Gap(12).Stretch()
	}), id)
}

func (a *app) look(u ggui.UI) {
	a.refresh()
	// The page shows the answer, also when there is none.
	a.do(u.Peek(a.profile), func(ctx context.Context, _ string) error { return a.api.LookForUpdate(ctx) },
		func(ggui.UI, *api.Error) {})
}
