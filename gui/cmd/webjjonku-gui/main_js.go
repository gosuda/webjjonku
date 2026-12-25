package main

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"syscall/js"

	"github.com/ironpark/ggui"

	"gosuda.org/webjjonku/gui/internal/app"
	"gosuda.org/webjjonku/gui/internal/plex"
	"gosuda.org/webjjonku/gui/internal/webclient"
)

// main runs in the browser. app.js signed in before and stored the answer of the server.
func main() {
	page := js.Global()
	origin := page.Get("location").Get("origin").String()
	var signIn struct{ Session, Profile, Language string }
	stored := page.Get("sessionStorage").Call("getItem", "webjjonku").String()
	if err := json.Unmarshal([]byte(stored), &signIn); err != nil {
		page.Call("webjjonkuSignedOut")
		return
	}
	files := map[string][]byte{}
	for _, name := range plex.Names() {
		if files[name], _ = load(origin + "/font/" + name); files[name] == nil {
			page.Call("webjjonkuSignedOut") // the server ended
			return
		}
	}
	others := []*ggui.Font{ggui.DefaultFont()}
	if font := computerFont(origin); font != nil {
		others = append(others, font)
	}
	client := &webclient.Client{
		Origin: origin, Session: signIn.Session, SignedOut: func() { page.Call("webjjonkuSignedOut") },
	}
	err := ggui.Run(ggui.Config{Title: "WebJjonku"}, ggui.WithHost(func(h ggui.Host) ggui.Widget {
		sans, code := plex.Fonts(func(name string) []byte { return files[name] }, others...)
		ggui.SetDefaultFont(sans)
		ggui.SetDefaultMonoFont(code)
		return app.Build(h, client, app.Options{Web: true, Profile: signIn.Profile, Lang: signIn.Language, Copy: copyText})
	}))
	if err != nil {
		log.Print(err)
	}
}

// copyText puts a text on the clipboard. A browser can refuse it, for example without a click.
func copyText(text string) error {
	clipboard := js.Global().Get("navigator").Get("clipboard")
	if !clipboard.Truthy() {
		return errors.New("this browser has no clipboard")
	}
	answer := make(chan error, 1)
	copied := js.FuncOf(func(js.Value, []js.Value) any { answer <- nil; return nil })
	refused := js.FuncOf(func(_ js.Value, why []js.Value) any {
		answer <- errors.New(js.Global().Get("String").Invoke(why[0]).String())
		return nil
	})
	defer copied.Release()
	defer refused.Release()
	clipboard.Call("writeText", text).Call("then", copied, refused)
	return <-answer
}

// load gets a file from the server. It returns nil if there is none.
func load(address string) ([]byte, http.Header) {
	res, err := http.Get(address)
	if err != nil {
		return nil, nil
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusOK {
		return nil, nil
	}
	return data, res.Header
}

// computerFont is an installed font of the computer. It draws the letters of other
// languages, for example in the names of folders. It is nil if the computer has none.
func computerFont(origin string) *ggui.Font {
	data, header := load(origin + "/font/ui")
	face, err := strconv.Atoi(header.Get("X-Font-Index"))
	if err != nil {
		return nil
	}
	font, err := webclient.ParseFont(data, face)
	if err != nil {
		return nil
	}
	return font
}
