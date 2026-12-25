package plex

import (
	"bytes"
	"image/color"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"golang.org/x/image/font/sfnt"
)

// The panel is in Korean on every computer, also on one without Korean letters.
func TestTheFontsHaveAllKoreanLetters(t *testing.T) {
	for _, name := range Names() {
		font, err := sfnt.Parse(Read(name))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		has := func(letter rune) bool {
			glyph, err := font.GlyphIndex(nil, letter)
			return err == nil && glyph != 0
		}
		for letter := '!'; letter <= '~'; letter++ {
			if !has(letter) {
				t.Errorf("%s has no %c", name, letter)
			}
		}
		if !strings.Contains(name, "KR") {
			continue
		}
		for letter := '가'; letter <= '힣'; letter++ {
			if !has(letter) {
				t.Fatalf("%s has no %c", name, letter)
			}
		}
	}
}

// The window finds letters that IBM Plex does not have in any font of the computer.
func TestOtherLettersComeFromTheWholeComputer(t *testing.T) {
	sans, code := Fonts(Read)
	for name, font := range map[string]*ggui.Font{regular: sans, mono: code} {
		draw := func(font *ggui.Font) []byte {
			return ggui.RenderText("ไทย हिन्दी বাংলা", ggui.TextStyle{Font: font, Size: 40, Color: color.Black}, 0).Pix
		}
		if !bytes.Equal(draw(font), draw(ggui.MustFont(Read(name)))) {
			t.Errorf("%s does not look through all fonts", name)
		}
	}
}
