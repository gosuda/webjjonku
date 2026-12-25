package scoreboard

import (
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"gosuda.org/webjjonku/internal/settings"
)

const (
	maxClicks  = 3
	firstFound = 3 // a person looks at this many results
)

func rowClicks(s *scorer) {
	for _, id := range leaves() {
		s.check(id, func(t *testing.T) {
			both(t, func(t *testing.T, web bool) {
				x := open(t, setup{web: web})
				x.clicks = 0
				x.reach(id)
				if x.clicks > maxClicks {
					t.Errorf("%d clicks", x.clicks)
				}
				role, name := x.target(id)
				if _, ok := x.scrollTo(role, name); !ok {
					t.Error("the control is outside the window")
				}
				if s, _ := settings.ByID(id); role != ggui.RoleTextField || s.Kind == settings.KindList {
					return
				}
				x.fill(name, "1")
				if n, ok := x.find(ggui.RoleButton, x.text("Save")); !ok || !whole(n) {
					t.Errorf("a person who types does not see the button Save: %v of %v", n.Rect, n.Full)
				}
			})
		})
	}
}

// search types a query and returns the names of the results in their order.
func (x *panel) search(query string) []string {
	x.t.Helper()
	x.fill(x.text("Search settings"), query)
	var out []string
	for _, n := range x.p.Semantics().All() {
		if n.Role == ggui.RoleLink {
			out = append(out, n.Name)
		}
	}
	return out
}

// finds requires a setting among the first results, and opens it from there.
func (x *panel) finds(query, id string) {
	x.t.Helper()
	found := x.search(query)
	for _, name := range found[:min(firstFound, len(found))] {
		if strings.HasPrefix(name, x.label(id)+", ") {
			x.click(ggui.RoleLink, name)
			if _, ok := x.scrollTo(x.target(id)); !ok {
				x.t.Errorf("the result for %q does not show the control of %s:\n%s", query, id, x.dump())
			}
			return
		}
	}
	x.t.Errorf("%q does not find %s in the first %d of %q", query, id, firstFound, found)
}

func rowSearchByName(s *scorer) {
	windows := inBoth(s.t, setup{})
	for _, id := range leaves() {
		s.check(id, func(t *testing.T) {
			setting, _ := settings.ByID(id)
			windows[english].use(t, func(x *panel) {
				x.finds(x.label(id), id)
				x.finds(id, id)
				if setting.CLI != "" {
					x.finds(setting.CLI, id)
					x.finds("webjjonku config "+setting.CLI, id)
				}
			})
			windows[korean].use(t, func(x *panel) { x.finds(x.label(id), id) })
		})
	}
}

func rowSearchByNeed(s *scorer) {
	var needs []struct{ Lang, Phrase, Want string }
	readFile(s.t, "needs.json", &needs)
	count := map[string]int{}
	windows := inBoth(s.t, setup{})
	for _, need := range needs {
		count[need.Lang]++
		s.check(need.Phrase, func(t *testing.T) {
			windows[need.Lang].use(t, func(x *panel) { x.finds(need.Phrase, need.Want) })
		})
	}
	if count[english] != 12 || count[korean] != 12 {
		s.t.Errorf("needs.json holds %v phrases, want 12 in each language", count)
	}
}
