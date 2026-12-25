//go:build !js

package plex

import "embed"

// A browser gets the files from the web server, so that the page starts sooner.
//
//go:embed *.ttf
var files embed.FS

// Read returns one of the files, or nil.
func Read(name string) []byte {
	data, _ := files.ReadFile(name)
	return data
}
