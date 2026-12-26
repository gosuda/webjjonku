package app

import (
	"context"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/platform"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"gosuda.org/webjjonku/gui/internal/catalog"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
)

// ask shows what follows from an action before it runs.
func (a *app) ask(u ggui.UI, title string, lines []string, yes string, action ggui.Action) {
	var dialog ggui.OverlayHandle
	dialog = a.question(u, title, lines,
		a.cancel(&dialog), answer(&dialog, yes, action).Destructive())
}

// question shows sentences, one per line, above the buttons that answer it.
func (a *app) question(u ggui.UI, title string, lines []string, buttons ...ggui.Widget) ggui.OverlayHandle {
	return u.Present(ui.Dialog(title, scrolls(widget.Text(strings.Join(lines, "\n")).Color(soft))).
		Footer(buttons...).CloseButton(false).Dismissible(false))
}

func (a *app) cancel(dialog *ggui.OverlayHandle) *ui.ButtonWidget {
	return ui.Button(a.t("Cancel"), func(ggui.UI) { dialog.Dismiss() }).Outline()
}

// answer closes the dialog before the action, because an action can open the next one.
func answer(dialog *ggui.OverlayHandle, label string, action ggui.Action) *ui.ButtonWidget {
	return ui.Button(label, func(ggui.UI) {
		dialog.Dismiss()
		ggui.RunAction(action)
	})
}

// scrolls makes the content of a dialog scroll in a low window, so that the buttons below it
// stay in sight. In a high window the dialog is only as high as its content.
func scrolls(content ggui.Widget) ggui.Widget {
	return widget.Shrinkable(widget.Scroll(content).FadeEdges(14))
}

func (a *app) askRisks(u ggui.UI, profile string, risks []settings.Risk, action ggui.Action) {
	title, _ := catalog.Risk(risks[0])
	yes := "Yes, change it"
	if len(risks) > 1 {
		title = "This change opens more access"
	} else if risks[0] == settings.RiskHome {
		yes = "Share everything"
	}
	lines := a.consequences(risks)
	lines[0] = a.about(u, profile, lines[0])
	a.ask(u, a.t(title), lines, a.t(yes), action)
}

func (a *app) consequences(risks []settings.Risk) []string {
	lines := make([]string, len(risks))
	for i, r := range risks {
		_, text := catalog.Risk(r)
		lines[i] = a.t(text)
	}
	return lines
}

// aliases names the attached folders that a set of sources attached.
func aliases(v view, from ...api.Source) string {
	var names []string
	for _, f := range v.Folders {
		if f.MountID != "" && slices.Contains(from, f.Source) {
			names = append(names, f.Alias)
		}
	}
	return strings.Join(names, ", ")
}

func (a *app) start(u ggui.UI) { a.startHub(u, u.Peek(a.profile)) }

func (a *app) startHub(u ggui.UI, profile string) {
	a.operate(u, profile, a.api.StartHub, func(u ggui.UI, err *api.Error) {
		if err != nil {
			a.explain(u, profile, err)
			return
		}
		a.tell(u, profile, a.t("The Hub is running"), a.t("Apps can connect now."))
	})
}

func (a *app) stop(u ggui.UI) {
	profile := u.Peek(a.profile)
	stop := func(u ggui.UI) {
		a.operate(u, profile, a.api.StopHub, func(u ggui.UI, err *api.Error) {
			if err != nil {
				a.explain(u, profile, err)
				return
			}
			a.tell(u, profile, a.t("The Hub stopped"), a.t("Apps cannot connect until you start it again."))
		})
	}
	names := aliases(u.Peek(a.state), api.SourceMine, api.SourceSaved, api.SourceRun, api.SourceOther)
	if names == "" {
		stop(u)
		return
	}
	a.ask(u, a.t("Stop the Hub?"), []string{
		a.t("All connected apps lose their connection."), a.t("These folders close: %s", names),
	}, a.t("Stop the Hub"), stop)
}

func (a *app) restart(u ggui.UI) {
	profile, v := u.Peek(a.profile), u.Peek(a.state)
	lines := a.restartEffects(v)
	if len(lines) == 0 {
		a.restartNow(u, profile)
		return
	}
	a.ask(u, a.t("Restart the Hub?"), lines, a.t("Restart the Hub"), func(u ggui.UI) {
		a.restartNow(u, profile, v.RestartRisks...)
	})
}

// restartEffects says what a restart of the running Hub changes.
func (a *app) restartEffects(v view) []string {
	var lines []string
	if names := aliases(v, api.SourceMine, api.SourceSaved); names != "" {
		lines = append(lines, a.t("These folders close for a moment and then return: %s", names))
	}
	if names := aliases(v, api.SourceOther); names != "" {
		lines = append(lines, a.t("These folders close. Open them again in their own terminal or window: %s", names))
	}
	if names := aliases(v, api.SourceRun); names != "" {
		lines = append(lines, a.t("These folders close, because they are not in the list of saved folders: %s", names))
	}
	if len(v.StartOverrides) > 0 {
		lines = append(lines, a.t("These settings return to their saved values: %s", a.labels(v.StartOverrides)))
	}
	return append(lines, a.consequences(v.RestartRisks)...)
}

// portal turns the connection through Portal on or off in one step: it saves the choice
// and starts or restarts the Hub.
func (a *app) portal(u ggui.UI, on bool) {
	profile, v := u.Peek(a.profile), u.Peek(a.state)
	running := v.Phase == api.PhaseRunning
	provider, title, yes := "off", a.t("Turn off Portal?"), a.t("Turn off Portal")
	lines := []string{a.t("Apps on the internet lose their connection to this computer.")}
	confirmed := v.RestartRisks
	if on {
		provider, title, yes = "portal", a.t("Turn on Portal?"), a.label(catalog.DoPortal)
		lines = a.consequences([]settings.Risk{settings.RiskPortal})
		confirmed = append(slices.Clone(confirmed), settings.RiskPortal)
		if v.SignIn.MagicLink {
			lines = append(lines, a.t("The private link does not work with Portal. Apps use the approval page or the access key."))
		}
	}
	if running {
		lines = append(append(lines, a.t("The Hub restarts, so connected apps wait for a moment.")), a.restartEffects(v)...)
	}
	a.ask(u, title, lines, yes, func(u ggui.UI) {
		a.operate(u, profile, func(ctx context.Context, profile string) error {
			value := map[string]json.RawMessage{settings.TunnelProvider: json.RawMessage(strconv.Quote(provider))}
			res, err := a.api.Save(ctx, profile, value, confirmed)
			if came := slices.Contains(res.Pending, settings.TunnelProvider); err != nil || !on && !running && !came {
				return err
			}
			return a.api.RestartHub(ctx, profile, confirmed)
		}, func(u ggui.UI, err *api.Error) {
			switch {
			case err != nil && err.Code == api.CodeConfirmationRequired: // the settings changed after the question
				a.askRisks(u, profile, err.Risks, func(u ggui.UI) { a.restartNow(u, profile, append(confirmed, err.Risks...)...) })
			case err != nil:
				a.explain(u, profile, err)
			case on:
				a.tell(u, profile, a.t("Portal is on"), a.t("The Hub opens the outside connection."))
			default:
				a.tell(u, profile, a.t("Portal is off"), a.t("Apps can no longer connect through Portal."))
			}
		})
	})
}

func (a *app) restartNow(u ggui.UI, profile string, confirmed ...settings.Risk) {
	a.operate(u, profile, func(ctx context.Context, profile string) error {
		return a.api.RestartHub(ctx, profile, confirmed)
	}, func(u ggui.UI, err *api.Error) {
		switch {
		case err == nil:
			a.tell(u, profile, a.t("The Hub is running again"), a.t("It uses all saved settings now."))
		case err.Code == api.CodeConfirmationRequired: // the settings changed after the question
			a.askRisks(u, profile, err.Risks, func(u ggui.UI) { a.restartNow(u, profile, append(confirmed, err.Risks...)...) })
		default:
			a.explain(u, profile, err)
		}
	})
}

func (a *app) rotate(u ggui.UI) {
	profile := u.Peek(a.profile)
	a.ask(u, a.t("Make new keys?"), []string{
		a.t("The old keys and the old private link stop working at once."),
		a.t("Apps that use the private link or the access key need the new one."),
		a.t("Apps that signed in with the approval page stay signed in. To stop them too, use \"Sign out all apps\"."),
	}, a.t("Make new keys"), func(u ggui.UI) {
		a.do(profile, a.api.RotateKeys, func(u ggui.UI, err *api.Error) {
			if err != nil {
				a.explain(u, profile, err)
				return
			}
			a.tell(u, profile, a.t("New keys are ready"), a.t("Copy the new address or key into your apps."))
		})
	})
}

func (a *app) revoke(u ggui.UI) {
	profile := u.Peek(a.profile)
	a.ask(u, a.t("Sign out all apps?"), []string{
		a.t("Every app that used the approval page must ask you again."),
		a.t("The private link and the access key still work."),
	}, a.t("Sign out all apps"), func(u ggui.UI) {
		a.do(profile, a.api.RevokeTokens, func(u ggui.UI, err *api.Error) {
			if err != nil {
				a.explain(u, profile, err)
				return
			}
			a.tell(u, profile, a.t("All apps are signed out"), a.t("An app that asks again needs your approval key."))
		})
	})
}

// attach opens a folder until this program ends. An empty name selects the one of the folder.
func (a *app) attach(u ggui.UI, profile, path, name string, confirmed ...settings.Risk) {
	a.operate(u, profile, func(ctx context.Context, profile string) error {
		_, err := a.api.Attach(ctx, profile, path, name, confirmed)
		return err
	}, func(u ggui.UI, err *api.Error) {
		if err != nil && err.Code == api.CodeConfirmationRequired {
			a.askRisks(u, profile, err.Risks, func(u ggui.UI) { a.attach(u, profile, path, name, err.Risks...) })
			return
		}
		if err != nil {
			a.explain(u, profile, err)
			return
		}
		a.used(u, profile, catalog.DoAttach, name) // the next folder has another name
		a.tell(u, profile, a.t("The folder is open"), path)
	})
}

// add opens a folder, at every start or only until this program ends.
func (a *app) add(u ggui.UI, profile, path string) {
	if u.Peek(a.keep) {
		a.saveFolder(u, profile, path)
	} else {
		a.attach(u, profile, path, u.Peek(a.drafts[catalog.DoAttach].text))
	}
}

// saveFolder opens a folder at every start, and also now: it starts a stopped Hub.
func (a *app) saveFolder(u ggui.UI, profile, path string) {
	a.send(u, request{profile: profile, list: settings.Roots, edit: with(path), next: func(u ggui.UI) {
		running := func(p api.Profile) bool { return p.Name == profile && p.Running }
		if !slices.ContainsFunc(u.Peek(a.state).Profiles, running) {
			a.startHub(u, profile)
		}
	}})
}

func (a *app) detach(u ggui.UI, f api.Folder) {
	profile := u.Peek(a.profile)
	a.operate(u, profile, func(ctx context.Context, profile string) error {
		return a.api.Detach(ctx, profile, f.MountID)
	}, func(u ggui.UI, err *api.Error) {
		if err != nil {
			a.explain(u, profile, err)
			return
		}
		ui.Toast(a.t("The folder is closed"), a.about(u, profile, f.Path)).Success().
			Action(a.t("Open again"), func(u ggui.UI) { a.attach(u, profile, f.Path, f.Alias) }).Show(u)
	})
}

// mayClose keeps the window open while its end would take folders away, and asks.
func (a *app) mayClose() bool {
	if a.closing.Active() {
		return false
	}
	owned := a.opts.Owned()
	if len(owned) == 0 {
		return true
	}
	var lines, hubs []string
	for _, o := range owned {
		if len(o.Folders) > 0 {
			names := make([]string, len(o.Folders))
			for i, f := range o.Folders {
				names[i] = baseName(f)
			}
			lines = append(lines, a.t("Profile %s: these folders close: %s", o.Profile, strings.Join(names, ", ")))
		}
		switch {
		case o.Hub:
			hubs = append(hubs, o.Profile)
		case o.Ends:
			lines = append(lines, a.t("Profile %s: its Hub stops too, unless a terminal uses it", o.Profile))
		case o.Unsure:
			lines = append(lines, a.t("Profile %s: this program cannot tell whether its Hub stops too. The Hub is an older version or does not answer", o.Profile))
		default:
			lines = append(lines, a.t("Profile %s: its Hub keeps running", o.Profile))
		}
	}
	if len(hubs) > 0 {
		lines = append(lines, a.t("\"Stop the Hub and close\" also disconnects every app and every other folder of: %s", strings.Join(hubs, ", ")))
	}
	quit := func(ggui.UI) { a.opts.Quit() }
	stop := func(u ggui.UI) {
		shown := u.Peek(a.profile)
		a.read(shown, func(ctx context.Context, _ string) error {
			var errs []error
			for _, profile := range hubs {
				errs = append(errs, a.api.StopHub(ctx, profile))
			}
			return errors.Join(errs...)
		}, func(u ggui.UI, err *api.Error) {
			if err != nil {
				a.explain(u, shown, err)
				return
			}
			a.opts.Quit()
		})
	}
	buttons := []ggui.Widget{a.cancel(&a.closing), answer(&a.closing, a.t("Close"), quit)}
	if len(hubs) > 0 { // three buttons are too wide for one row
		buttons = []ggui.Widget{widget.Expanded(widget.Column(
			answer(&a.closing, a.t("Close, keep the Hub running"), quit),
			answer(&a.closing, a.t("Stop the Hub and close"), stop).Outline(),
			a.cancel(&a.closing),
		).Gap(8).Stretch())}
	}
	ggui.RunAction(func(u ggui.UI) { a.closing = a.question(u, a.t("Close this window?"), lines, buttons...) })
	return false
}

// baseName is path.Base for the paths of any computer, because a browser runs this code
// for a Hub on Windows too.
func baseName(p string) string { return path.Base(strings.ReplaceAll(p, `\`, "/")) }

// chooseFolder asks for a folder with the dialog of the computer. A browser has none, and
// neither has a small Linux desktop.
func (a *app) chooseFolder(u ggui.UI, title string, use func(ggui.UI, string)) {
	if a.opts.Web {
		a.listFolders(u, title, use)
		return
	}
	profile, home := u.Peek(a.profile), u.Peek(a.state).HomeDir
	var chosen string
	none := false
	a.read(profile, func(context.Context, string) (err error) {
		chosen, err = a.host.Dialogs().PickFolder(platform.FileDialog{Title: title, Directory: home})
		none = errors.Is(err, platform.ErrUnsupported)
		if none || errors.Is(err, platform.ErrCanceled) {
			return nil
		}
		return err
	}, func(u ggui.UI, err *api.Error) {
		switch {
		case err != nil:
			a.explain(u, profile, err)
		case none:
			a.listFolders(u, title, use)
		case chosen != "":
			use(u, chosen)
		}
	})
}

// listFolders asks for a folder with a list of the folders of the computer.
func (a *app) listFolders(u ggui.UI, title string, use func(ggui.UI, string)) {
	profile, home := u.Peek(a.profile), u.Peek(a.state).HomeDir
	var dialog ggui.OverlayHandle
	shown := ggui.State(api.DirList{})
	location, problem, loading := ggui.State(""), ggui.State(""), ggui.State(false)
	latest := 0
	var field *ui.TextFieldWidget
	// open lists a folder, and then calls next, which may be nil.
	open := func(u ggui.UI, dir string, next func(ggui.UI)) {
		latest++
		request, typed := latest, u.Peek(location)
		u.Set(loading, true)
		var list api.DirList
		a.read(profile, func(ctx context.Context, _ string) (err error) {
			list, err = a.api.ListDirs(ctx, dir)
			return err
		}, func(u ggui.UI, err *api.Error) {
			if request != latest {
				return // the person went on to another folder
			}
			u.Set(loading, false)
			if err != nil {
				_, advice := catalog.Problem(err.Code)
				if err.Code == api.CodeFolderMissing {
					advice = "This folder does not exist, or you may not read it. Check the path."
				}
				u.Set(problem, a.t(advice))
				return
			}
			u.Set(problem, "")
			u.Set(shown, list)
			if u.Peek(location) != typed {
				return // the person types a path now
			}
			u.Set(location, list.Path)
			field.Input().Select(0, len(list.Path)) // a path that a person types or pastes replaces it
			if next != nil {
				next(u)
			}
		})
	}
	enter := func(u ggui.UI, dir string) { open(u, dir, nil) }
	field = ui.TextField(location).OnSubmit(func(dir string) { ggui.RunAction(func(u ggui.UI) { enter(u, dir) }) })
	body := widget.Shrinkable(widget.Column(
		ui.Field(a.t("Folder path"), field).BindError(problem),
		widget.Shrinkable(ggui.View(shown, func(l api.DirList) ggui.Widget {
			var rows []ggui.Widget
			if l.Path != "" && l.Path != "/" { // the parent of C:\ is the list of drives
				rows = append(rows, ui.Button(a.t("Up one folder"), func(u ggui.UI) { enter(u, l.Parent) }).Ghost().Start())
			}
			for _, d := range l.Dirs {
				rows = append(rows, ui.Button(d.Name, func(u ggui.UI) { enter(u, d.Path) }).Ghost().Start())
			}
			if l.Truncated {
				rows = append(rows, ui.Caption(a.t("The list is too long. Enter the path of the folder above.")))
			}
			return widget.Box(widget.Scroll(widget.Column(rows...).Gap(2).Stretch())).Height(280)
		})),
	).Gap(12).Stretch())
	dialog = u.Present(ui.Dialog(title, body).Footer(
		a.cancel(&dialog),
		// The chosen folder is the one in the field, also if the list still shows another one.
		ui.Button(a.t("Choose this folder"), func(u ggui.UI) {
			open(u, u.Peek(location), func(u ggui.UI) {
				dialog.Dismiss()
				use(u, u.Peek(location))
			})
		}).BindDisabled(ggui.Derived(func(r ggui.Read) bool { return r.Get(loading) || strings.TrimSpace(r.Get(location)) == "" })),
	))
	enter(u, home)
}

func (a *app) newProfile(u ggui.UI) {
	var dialog ggui.OverlayHandle
	name, problem, limited := ggui.State(""), ggui.State(""), ggui.State(false)
	create := func(u ggui.UI) {
		chosen, limit := strings.TrimSpace(u.Peek(name)), u.Peek(limited)
		a.do(chosen, func(ctx context.Context, _ string) error {
			return a.api.CreateProfile(ctx, chosen, limit)
		}, func(u ggui.UI, err *api.Error) {
			if err != nil {
				_, next := catalog.Problem(err.Code)
				u.Set(problem, a.t(next))
				return
			}
			dialog.Dismiss()
			a.selectProfile(u, chosen)
			a.tell(u, chosen, a.t("Profile created"), chosen)
		})
	}
	body := scrolls(widget.Column(
		widget.Text(a.t("A profile has its own settings, folders, keys, and Hub.")),
		ui.Field(a.t("Profile name"), ui.TextField(name).Placeholder("work").
			OnSubmit(func(string) { ggui.RunAction(create) })).BindError(problem),
		ui.Field(a.t("Only let apps read"), ui.Switch(limited, "").Name(a.t("Only let apps read"))).
			Help(a.t("Apps cannot change files, run commands, or push commits. You can allow it later.")).Horizontal(),
	).Gap(16).Stretch())
	dialog = u.Present(ui.Dialog(a.t("New profile"), body).Footer(
		a.cancel(&dialog),
		ui.Button(a.t("Create profile"), create),
	))
}
