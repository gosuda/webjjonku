package catalog

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
)

func TestEverySettingHasAnEntry(t *testing.T) {
	for _, s := range settings.All() {
		if _, ok := ByID(s.ID); !ok {
			t.Errorf("no entry for %s", s.ID)
		}
		for _, c := range s.Choices {
			if Choice(s.ID, c) == c {
				t.Errorf("%s: option %q has no text", s.ID, c)
			}
		}
	}
	for _, e := range All() {
		if !e.IsSetting() && !strings.HasPrefix(e.ID, "do.") {
			t.Errorf("%s is no setting", e.ID)
		}
	}
}

func TestEveryTextHasKorean(t *testing.T) {
	need := func(where, text string) {
		if text == "" {
			t.Errorf("%s: empty text", where)
		} else if korean[text] == "" {
			t.Errorf("%s: no Korean for %q", where, text)
		}
	}
	for _, p := range Pages() {
		need("page", p.Name)
		if p.Page != Home {
			need("page", p.About)
		}
	}
	for _, e := range All() {
		need(e.ID, e.Label)
		need(e.ID, e.Help)
		if e.Fix != "" {
			need(e.ID, e.Fix)
		}
		if s, ok := settings.ByID(e.ID); ok {
			for _, c := range s.Choices {
				need(e.ID, Choice(e.ID, c))
			}
		}
	}
	for _, code := range api.Codes() {
		title, next := Problem(code)
		need(string(code), title)
		need(string(code), next)
	}
	for _, r := range settings.AllRisks() {
		title, consequence := Risk(r)
		need(string(r), title)
		need(string(r), consequence)
	}
}

// A Korean sentence takes the same values as the English one, in any order.
func TestKoreanTakesTheSameValues(t *testing.T) {
	verb := regexp.MustCompile(`%(?:\[(\d+)\])?([a-z])`)
	values := func(text string) []string {
		var out []string
		for i, m := range verb.FindAllStringSubmatch(text, -1) {
			at := m[1]
			if at == "" {
				at = strconv.Itoa(i + 1)
			}
			out = append(out, at+m[2])
		}
		slices.Sort(out)
		return out
	}
	for english, text := range korean {
		if a, b := values(english), values(text); !slices.Equal(a, b) {
			t.Errorf("%q takes %v, and %q takes %v", english, a, text, b)
		}
	}
}
