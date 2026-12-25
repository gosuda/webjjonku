// Package plex has the fonts of the control panel, IBM Plex. They make it look the same on
// every computer, and they have all Korean letters.
package plex

import "github.com/ironpark/ggui"

const (
	light   = "IBMPlexSansKR-Light.ttf"
	regular = "IBMPlexSansKR-Regular.ttf"
	medium  = "IBMPlexSansKR-Medium.ttf"
	mono    = "IBMPlexMono-Regular.ttf"
)

// Names lists the files that Fonts reads.
func Names() []string { return []string{light, regular, medium, mono} }

// Fonts returns the font for texts and the one for paths and addresses. The others draw the
// letters that they do not have. Without others, ggui looks for a letter in all fonts of the
// computer, which it cannot do in a browser. Fonts panics if a file is no font.
func Fonts(read func(name string) []byte, others ...*ggui.Font) (sans, code *ggui.Font) {
	font := func(name string) *ggui.Font { return ggui.MustFont(read(name)) }
	sans, code = font(regular).WithWeight(ggui.WeightLight, font(light)).WithWeight(ggui.WeightMedium, font(medium)), font(mono)
	if len(others) > 0 {
		sans.Fallback(others...)
		code.Fallback(append([]*ggui.Font{sans}, others...)...)
	}
	return sans, code
}
