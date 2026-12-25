package scoreboard

import (
	"context"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"gosuda.org/webjjonku/gui/internal/catalog"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
)

var hangul = regexp.MustCompile(`\p{Hangul}`)

// sentenceTests look at every sentence of the panel, not only at the settings.
var sentenceTests = []string{"TestEverySentenceHasKorean", "TestEveryTextHasKorean", "TestKoreanTakesTheSameValues"}

// sentences runs those tests once and returns what is wrong.
var sentences = sync.OnceValue(func() string {
	out, err := exec.Command("go", "test", "-count=1", "-v", "-run", "^("+strings.Join(sentenceTests, "|")+")$", "../app", "../catalog").CombinedOutput()
	for _, name := range sentenceTests {
		if err != nil || !strings.Contains(string(out), "--- PASS: "+name) {
			return name + ": " + string(out)
		}
	}
	return ""
})

func rowTexts(s *scorer) {
	windows := inBoth(s.t, setup{})
	for _, id := range leaves() {
		s.check(id, func(t *testing.T) {
			if problem := sentences(); problem != "" {
				t.Error(problem)
			}
			e := entry(t, id)
			for lang, w := range windows {
				w.use(t, func(x *panel) {
					label, help := x.text(e.Label), x.text(e.Help)
					if label == "" || help == "" || strings.Contains(label, help) || strings.Trim(help, ". ") == label {
						t.Errorf("%s: label %q, help %q", lang, label, help)
					}
					if lang == korean && !(hangul.MatchString(label) && hangul.MatchString(help)) {
						t.Errorf("no Korean in %q or %q", label, help)
					}
					x.reach(id)
					if !x.shows(label) || !x.shows(help) {
						t.Errorf("%s: the page does not show %q and %q:\n%s", lang, label, help, x.dump())
					}
				})
			}
		})
	}
}

// pathIn returns the first config.json path that a text holds. A path of one
// plain word, like port, is also an English word and does not count.
func pathIn(text string) string {
	for _, setting := range settings.All() {
		plain := !strings.Contains(setting.ID, ".") && strings.ToLower(setting.ID) == setting.ID
		if !plain && strings.Contains(text, setting.ID) {
			return setting.ID
		}
	}
	return ""
}

func TestAPathInATextIsFound(t *testing.T) {
	for _, setting := range settings.All() {
		want := setting.ID
		if want == "port" || want == "roots" {
			want = "" // These two paths are also plain English words.
		}
		if got := pathIn("Change " + setting.ID + " here."); got != want {
			t.Errorf("a text with %s: found %q, want %q", setting.ID, got, want)
		}
	}
	if got := pathIn("This report names an important port and its support."); got != "" {
		t.Errorf("a plain sentence: found %q", got)
	}
}

func rowPlainWords(s *scorer) {
	var terms []string
	readFile(s.t, "jargon.json", &terms)
	jargon := make([]*regexp.Regexp, len(terms))
	for i, term := range terms {
		jargon[i] = regexp.MustCompile(`(?i)(^|[^a-z])` + regexp.QuoteMeta(term) + `s?($|[^a-z])`)
	}
	windows := inBoth(s.t, setup{})
	for _, e := range catalog.All() {
		s.check(e.ID, func(t *testing.T) {
			for _, w := range windows {
				label, help := w.x.text(e.Label), w.x.text(e.Help)
				if n := utf8.RuneCountInString(label); n > 40 {
					t.Errorf("the label %q has %d characters", label, n)
				}
				if n := utf8.RuneCountInString(help); n > 200 {
					t.Errorf("the help %q has %d characters", help, n)
				}
				for _, text := range []string{label, help} {
					for i, word := range jargon {
						if word.MatchString(text) {
							t.Errorf("%q uses the term %q", text, terms[i])
						}
					}
					if path := pathIn(text); path != "" {
						t.Errorf("%q holds the path %s", text, path)
					}
				}
			}
		})
	}
}

// failing gives one answer to each start of the Hub.
type failing struct {
	api.API
	code api.Code
}

const programError = "dial tcp 127.0.0.1: connectex: refused"

func (f failing) StartHub(context.Context, string) error {
	return &api.Error{Code: f.code, Message: programError}
}

func rowErrors(s *scorer) {
	inEach := func(t *testing.T, check func(t *testing.T, lang string)) {
		for _, lang := range []string{english, korean} {
			t.Run(lang, func(t *testing.T) { t.Parallel(); check(t, lang) })
		}
	}
	for _, code := range api.Codes() {
		s.check(string(code), func(t *testing.T) {
			inEach(t, func(t *testing.T, lang string) {
				x := open(t, setup{lang: lang, wrap: func(real api.API) api.API { return failing{real, code} }})
				x.press(x.label(catalog.DoStart))
				x.waitFor(programError)
				title, next := catalog.Problem(code)
				x.explains(lang, title, next)
			})
		})
	}
	for _, id := range leaves() {
		if samples[id].bad == nil {
			continue
		}
		s.check(id, func(t *testing.T) {
			inEach(t, func(t *testing.T, lang string) {
				x := open(t, setup{lang: lang})
				x.enter(id, samples[id].bad)
				x.explains(lang, entry(t, id).Fix)
			})
		})
	}
}

// explains requires sentences on the page, in the language of the page.
func (x *panel) explains(lang string, texts ...string) {
	x.t.Helper()
	for _, english := range texts {
		text := x.text(english)
		if text == "" || !strings.Contains(text, " ") || lang == korean && !hangul.MatchString(text) {
			x.t.Errorf("%q is no %s sentence", text, lang)
		}
		x.waitFor(text)
	}
}
