package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/i18n"

	"gosuda.org/webjjonku/gui/internal/catalog"
)

// notShown are literals that look like a sentence and are none, or that are the same in
// both languages.
var notShown = map[string]bool{"English": true, "Language / 언어": true, "OK": true, "Git": true, "WebJjonku": true, "2006-01-02 15:04:05": true}

// Every sentence in this package needs a Korean text, also one that reaches the screen
// through a variable. So this looks at all literals that start like a sentence.
func TestEverySentenceHasKorean(t *testing.T) {
	loc := i18n.New(ggui.State("ko"), catalog.Korean())
	sentence := regexp.MustCompile(`^(\d\. |"|%)?[A-Z%][\w%]*[ a-z(:]`)
	drawing := regexp.MustCompile(`^M\d`)
	hangul := regexp.MustCompile(`\p{Hangul}`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			text, _ := strconv.Unquote(lit.Value)
			if notShown[text] || drawing.MatchString(text) || !sentence.MatchString(text) || hangul.MatchString(text) {
				return true
			}
			found++
			if loc.S(text) == text {
				t.Errorf("%s: no Korean for %q", file, text)
			}
			return true
		})
	}
	if found < 100 {
		t.Errorf("found only %d sentences", found)
	}
}
