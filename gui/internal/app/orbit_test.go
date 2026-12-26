package app

import (
	"encoding/json"
	"testing"

	"github.com/ironpark/ggui"

	api "gosuda.org/webjjonku/internal/controlapi"
)

// A name in the middle above its planet moves to the side at an edge, so it is not cut there.
func TestANameAtTheEdgeOfThePictureKeepsItsRoom(t *testing.T) {
	r := ggui.Rct(ggui.Pt(20, 0), ggui.Sz(400, 300))
	for _, c := range []struct {
		name     string
		x, align float64
		want     float64
	}{
		{"above, near the right edge", 350, .5, 150},
		{"above, near the left edge", 60, .5, 150},
		{"on the right side", 350, 0, 70},
		{"on the left side", 60, 1, 40},
	} {
		if got := room(r, c.x, c.align); got != c.want {
			t.Errorf("%s: %v units, want %v", c.name, got, c.want)
		}
	}
}

// The picture on the page Home never shows more than the Hub knows.
func TestThePictureShowsOnlyWhatWorks(t *testing.T) {
	folder := func(open bool) api.Folder {
		if open {
			return api.Folder{Alias: "shop", MountID: "5"}
		}
		return api.Folder{Alias: "blog"}
	}
	picture := func(change func(*view)) scene {
		v := view{ready: true, State: api.State{Phase: api.PhaseRunning, LocalURL: "http://127.0.0.1:3847", PublicURL: "http://127.0.0.1:3847"}}
		change(&v)
		return sceneOf(v)
	}

	for _, c := range []struct {
		name    string
		change  func(*view)
		outside string
		online  bool
	}{
		{"no connection", func(*view) {}, "Internet: not connected", false},
		{"a lost connection", func(v *view) { v.Tunnel = api.Tunnel{Provider: "portal", State: "disconnected"} }, "Internet: not connected", false},
		{"a connection", func(v *view) { v.Tunnel = api.Tunnel{Provider: "portal", Connected: true} }, "Internet", true},
		{"an address that nobody checked", func(v *view) { v.PublicURL = "http://192.168.0.5:8080" }, "Your own web address", false},
		{"an address of Portal without a connection", func(v *view) {
			v.PublicURL = "https://shop.portal.example.com"
			v.Values = map[string]json.RawMessage{
				"tunnel.portal.relayUrl": json.RawMessage(`"https://portal.example.com"`), "tunnel.portal.serviceName": json.RawMessage(`"shop"`),
				"tunnel.portal.keyless": json.RawMessage(`true`),
			}
		}, "Internet: not connected", false},
		{"a stopped Hub", func(v *view) { v.Phase, v.PublicURL = api.PhaseOffline, "https://my.example.com" }, "Internet: not connected", false},
	} {
		if s := picture(c.change); s.outside != c.outside || s.online != c.online {
			t.Errorf("%s: the picture shows %q, works %v, want %q, %v", c.name, s.outside, s.online, c.outside, c.online)
		}
	}

	for _, c := range []struct {
		name    string
		folders []api.Folder
		last    body
	}{
		{"three folders", []api.Folder{folder(true), folder(true), folder(false)}, body{"blog", false}},
		{"four open folders", []api.Folder{folder(true), folder(true), folder(true), folder(true)}, body{"+2", true}},
		{"a closed folder in the rest", []api.Folder{folder(true), folder(true), folder(true), folder(false)}, body{"+2", false}},
	} {
		if s := picture(func(v *view) { v.Folders = c.folders }); s.folders[2] != c.last {
			t.Errorf("%s: the last planet is %v, want %v", c.name, s.folders[2], c.last)
		}
	}
	if s := picture(func(v *view) {
		v.Phase, v.Folders = api.PhaseOffline, []api.Folder{folder(true), folder(true), folder(true), folder(true)}
	}); s.folders[2].open {
		t.Error("the rest of the folders is open without a Hub")
	}
}
