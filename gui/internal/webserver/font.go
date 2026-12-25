//go:build !js

package webserver

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"golang.org/x/image/font/sfnt"
)

// uiFont returns an installed font for the letters that the fonts of the panel do not have,
// because a browser does not give its fonts to a page. The one for Korean also has the
// letters of many other languages. It returns false if there is none.
func uiFont() ([]byte, int, bool) {
	switch runtime.GOOS {
	case "windows":
		return korean(filepath.Join(os.Getenv("SystemRoot"), "Fonts", "malgun.ttf"), 0)
	case "darwin":
		return korean("/System/Library/Fonts/AppleSDGothicNeo.ttc", 0)
	}
	out, err := exec.Command("fc-match", "-f", "%{file}|%{index}", ":lang=ko").Output()
	if err != nil {
		return nil, 0, false
	}
	return korean(matched(string(out)))
}

// matched reads the answer of fc-match. The upper half of the index names the style of a
// variable font, and only the lower half is the face.
func matched(answer string) (file string, face int) {
	file, number, _ := strings.Cut(answer, "|")
	face, err := strconv.Atoi(number)
	if err != nil {
		return "", 0
	}
	return file, face & 0xffff
}

// korean reads a font and requires a Korean letter in it. fc-match names the closest font
// even if none has one.
func korean(file string, face int) ([]byte, int, bool) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, 0, false
	}
	fonts, err := sfnt.ParseCollection(data)
	if err != nil {
		return nil, 0, false
	}
	font, err := fonts.Font(face)
	if err != nil {
		return nil, 0, false
	}
	glyph, err := font.GlyphIndex(nil, '가')
	return data, face, err == nil && glyph != 0
}
