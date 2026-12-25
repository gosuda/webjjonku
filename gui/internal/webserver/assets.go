//go:build !js

package webserver

import (
	"embed"
	"errors"
	"io/fs"
)

const wasmFile = "main.wasm.gz"

// The build script writes main.wasm.gz and wasm_exec.js. Git ignores them.
//
//go:embed assets
var embedded embed.FS

func pageFiles(built fs.FS) (fs.FS, error) {
	files, err := fs.Sub(built, "assets")
	if err != nil {
		return nil, err
	}
	if _, err := fs.Stat(files, wasmFile); err != nil {
		return nil, errors.New("this program was built without its web page: build it with scripts/build-gui.sh")
	}
	return files, nil
}
