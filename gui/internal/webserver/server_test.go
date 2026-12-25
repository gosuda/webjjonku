package webserver

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/image/font/gofont/goregular"

	"gosuda.org/webjjonku/gui/internal/plex"
	"gosuda.org/webjjonku/gui/internal/webclient"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/settings"
)

// recorder answers every call with its own arguments, so that a test sees both ways.
type recorder struct{ err error }

func (r recorder) echo(args ...any) (string, error) { return fmt.Sprint(args...), r.err }

func (r recorder) State(_ context.Context, p string) (api.State, error) {
	v, err := r.echo("State ", p)
	return api.State{Profile: v}, err
}
func (r recorder) Save(_ context.Context, p string, v map[string]json.RawMessage, c []settings.Risk) (api.SaveResult, error) {
	s, err := r.echo("Save ", p, " ", string(v["port"]), " ", c)
	return api.SaveResult{UndoID: s}, err
}
func (r recorder) Undo(_ context.Context, p, id string) (api.SaveResult, error) {
	v, err := r.echo("Undo ", p, " ", id)
	return api.SaveResult{UndoID: v}, err
}
func (r recorder) Secrets(_ context.Context, p string) (api.Secrets, error) {
	v, err := r.echo("Secrets ", p)
	return api.Secrets{BearerKey: v}, err
}
func (r recorder) Attach(_ context.Context, p, path, alias string, c []settings.Risk) (api.Folder, error) {
	v, err := r.echo("Attach ", p, " ", path, " ", alias, " ", c)
	return api.Folder{Path: v}, err
}
func (r recorder) Doctor(_ context.Context, p string) (api.Doctor, error) {
	v, err := r.echo("Doctor ", p)
	return api.Doctor{Checks: []api.Check{{Name: v}}}, err
}
func (r recorder) Failures(_ context.Context, p, class string) ([]api.Failure, error) {
	v, err := r.echo("Failures ", p, " ", class)
	return []api.Failure{{ID: v}}, err
}
func (r recorder) ListDirs(_ context.Context, path string) (api.DirList, error) {
	v, err := r.echo("ListDirs ", path)
	return api.DirList{Path: v}, err
}

// The other calls return only an error. This error carries their arguments.
func (r recorder) told(args ...any) error {
	return &api.Error{Code: api.CodeNotFound, Message: fmt.Sprint(args...)}
}
func (r recorder) StartHub(_ context.Context, p string) error { return r.told("StartHub ", p) }
func (r recorder) StopHub(_ context.Context, p string) error  { return r.told("StopHub ", p) }
func (r recorder) RestartHub(_ context.Context, p string, c []settings.Risk) error {
	return r.told("RestartHub ", p, " ", c)
}
func (r recorder) Detach(_ context.Context, p, id string) error {
	return r.told("Detach ", p, " ", id)
}
func (r recorder) RotateKeys(_ context.Context, p string) error   { return r.told("RotateKeys ", p) }
func (r recorder) RevokeTokens(_ context.Context, p string) error { return r.told("RevokeTokens ", p) }
func (r recorder) CreateProfile(_ context.Context, p string, limited bool) error {
	return r.told("CreateProfile ", p, " ", limited)
}
func (r recorder) SetLanguage(_ context.Context, lang string) error {
	return r.told("SetLanguage ", lang)
}
func (r recorder) SetAutoStart(_ context.Context, p string, on bool) error {
	return r.told("SetAutoStart ", p, " ", on)
}
func (r recorder) LookForUpdate(context.Context) error { return r.told("LookForUpdate") }
func (r recorder) InstallUpdate(_ context.Context, version string) error {
	return r.told("InstallUpdate ", version)
}

// page is a running server and the links that it printed.
type page struct {
	*Server
	links chan string
}

func serve(t *testing.T, service api.API, change ...func(*Server)) *page {
	t.Helper()
	return serveOn(t, 0, service, change...)
}

func serveOn(t *testing.T, port int, service api.API, change ...func(*Server)) *page {
	t.Helper()
	p := &page{links: make(chan string, 10)}
	files := fstest.MapFS{
		"index.html": {Data: []byte("<!DOCTYPE html>")}, "app.js": {Data: []byte("start()")}, wasmFile: {Data: []byte("\x1f\x8b")},
	}
	var err error
	p.Server, err = listen(service, Options{Port: port, Profile: "work", Language: "ko", Announce: func(l string) { p.links <- l }}, files)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range change {
		c(p.Server)
	}
	done := make(chan error, 1)
	ctx, stop := context.WithCancel(t.Context())
	go func() { done <- p.Serve(ctx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return p
}

// ask sends one request. A header "Host" changes the host.
func (p *page) ask(t *testing.T, method, path, body string, header map[string]string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, "http://"+p.host+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		req.Header.Set(k, v)
		if k == "Host" {
			req.Host = v
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, res.Header, string(data)
}

// token takes the newest link as a browser does.
func (p *page) token(t *testing.T) string {
	t.Helper()
	address, token, ok := strings.Cut(<-p.links, "/#t=")
	if !ok || address != "http://"+p.host || len(token) < 43 {
		t.Fatalf("link = %q and %q", address, token)
	}
	return token
}

func (p *page) signIn(t *testing.T) string {
	t.Helper()
	status, _, body := p.ask(t, http.MethodPost, "/api/session", `{"token":"`+p.token(t)+`"}`, nil)
	var answer struct{ Session, Profile, Language string }
	if err := json.Unmarshal([]byte(body), &answer); err != nil || status != http.StatusOK {
		t.Fatalf("sign-in: %d %s", status, body)
	}
	if answer.Profile != "work" || answer.Language != "ko" {
		t.Errorf("the first profile and language are %+v", answer)
	}
	return answer.Session
}

func TestEveryCallPassesItsArgumentsAndItsAnswer(t *testing.T) {
	p := serve(t, recorder{})
	c := &webclient.Client{Origin: "http://" + p.host, Session: p.signIn(t)}
	ctx := t.Context()
	risks := []settings.Risk{settings.RiskPortal}
	message := func(err error) string {
		known, ok := errors.AsType[*api.Error](err)
		if !ok || known.Code != api.CodeNotFound {
			t.Errorf("error = %v", err)
			return ""
		}
		return known.Message
	}
	state, err1 := c.State(ctx, "a")
	save, err2 := c.Save(ctx, "a", map[string]json.RawMessage{"port": json.RawMessage("7")}, risks)
	undo, err3 := c.Undo(ctx, "a", "u1")
	secrets, err4 := c.Secrets(ctx, "a")
	folder, err5 := c.Attach(ctx, "a", "/x", "y", risks)
	doctor, err6 := c.Doctor(ctx, "a")
	failures, err7 := c.Failures(ctx, "a", "panic")
	dirs, err8 := c.ListDirs(ctx, "/x")
	if err := errors.Join(err1, err2, err3, err4, err5, err6, err7, err8); err != nil {
		t.Fatal(err)
	}
	got := []string{
		state.Profile, save.UndoID, undo.UndoID, secrets.BearerKey, folder.Path, doctor.Checks[0].Name, failures[0].ID, dirs.Path,
		message(c.StartHub(ctx, "a")), message(c.StopHub(ctx, "a")), message(c.RestartHub(ctx, "a", risks)),
		message(c.Detach(ctx, "a", "m1")), message(c.RotateKeys(ctx, "a")), message(c.RevokeTokens(ctx, "a")),
		message(c.CreateProfile(ctx, "b", true)), message(c.SetLanguage(ctx, "ko")), message(c.SetAutoStart(ctx, "a", true)),
		message(c.LookForUpdate(ctx)), message(c.InstallUpdate(ctx, "v1.2.3")),
	}
	want := []string{
		"State a", "Save a 7 [portal]", "Undo a u1", "Secrets a", "Attach a /x y [portal]", "Doctor a", "Failures a panic", "ListDirs /x",
		"StartHub a", "StopHub a", "RestartHub a [portal]", "Detach a m1", "RotateKeys a", "RevokeTokens a",
		"CreateProfile b true", "SetLanguage ko", "SetAutoStart a true", "LookForUpdate", "InstallUpdate v1.2.3",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if methods := reflect.TypeFor[api.API]().NumMethod(); methods != len(want) || methods != len(calls) {
		t.Errorf("the API has %d methods, the server knows %d, and this test checks %d", methods, len(calls), len(want))
	}
}

// slowStart needs longer than the server gives a browser to receive an answer.
type slowStart struct{ recorder }

func (r slowStart) StartHub(ctx context.Context, p string) error {
	time.Sleep(4 * shortLimit)
	if err := ctx.Err(); err != nil {
		return err
	}
	return r.recorder.StartHub(ctx, p)
}

const shortLimit = 250 * time.Millisecond

// A Hub that cannot start needs longer than any fixed limit, for example behind a restart
// of the same profile. The person must read why it did not start.
func TestASlowOperationStillAnswers(t *testing.T) {
	p := serve(t, slowStart{}, func(s *Server) { s.ioLimit = shortLimit })
	c := &webclient.Client{Origin: "http://" + p.host, Session: p.signIn(t)}
	err := c.StartHub(t.Context(), "a")
	if known, ok := errors.AsType[*api.Error](err); !ok || known.Code != api.CodeNotFound || known.Message != "StartHub a" {
		t.Errorf("error = %v", err)
	}
}

func TestAnUnexpectedErrorKeepsItsReason(t *testing.T) {
	p := serve(t, recorder{err: errors.New("the disk is full")})
	c := &webclient.Client{Origin: "http://" + p.host, Session: p.signIn(t)}
	_, err := c.State(t.Context(), "")
	if known, ok := errors.AsType[*api.Error](err); !ok || known.Code != api.CodeInternal || known.Message != "the disk is full" {
		t.Errorf("error = %v", err)
	}
}

func TestOnlyThePageOfThisServerOnThisComputerGetsIn(t *testing.T) {
	p := serve(t, recorder{})
	token := p.token(t)
	good := `{"token":"` + token + `"}`
	for name, tc := range map[string]struct {
		method, path, body string
		header             map[string]string
		want               int
	}{
		"no session":           {"POST", "/api/State", "{}", nil, 401},
		"wrong session":        {"POST", "/api/State", "{}", map[string]string{"Authorization": "Bearer x"}, 401},
		"empty session":        {"POST", "/api/State", "{}", map[string]string{"Authorization": "Bearer "}, 401},
		"empty token":          {"POST", "/api/session", `{"token":""}`, nil, 401},
		"other host":           {"POST", "/api/session", good, map[string]string{"Host": "evil.example"}, 403},
		"name of this host":    {"GET", "/", "", map[string]string{"Host": strings.Replace(p.host, "127.0.0.1", "localhost", 1)}, 403},
		"foreign origin":       {"POST", "/api/session", good, map[string]string{"Origin": "http://127.0.0.1:1"}, 403},
		"origin of a file":     {"POST", "/api/session", good, map[string]string{"Origin": "null"}, 403},
		"forwarded":            {"POST", "/api/session", good, map[string]string{"X-Forwarded-For": "10.0.0.1"}, 403},
		"through a tunnel":     {"GET", "/", "", map[string]string{"Cf-Ray": "1"}, 403},
		"form":                 {"POST", "/api/session", good, map[string]string{"Content-Type": "text/plain"}, 415},
		"large body":           {"POST", "/api/session", `{"token":"` + strings.Repeat("x", maxBody) + `"}`, nil, 413},
		"not JSON":             {"POST", "/api/session", "x", nil, 400},
		"read of a call":       {"GET", "/api/State", "", nil, 404},
		"file that is no page": {"GET", "/server.go", "", nil, 404},
	} {
		status, header, body := p.ask(t, tc.method, tc.path, tc.body, tc.header)
		if status != tc.want {
			t.Errorf("%s: status %d, want %d (%s)", name, status, tc.want, body)
		}
		if header.Get("Content-Security-Policy") != policy || header.Get("X-Content-Type-Options") != "nosniff" || header.Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("%s: headers = %v", name, header)
		}
	}

	// None of these used the token. It works once, and a new link follows.
	header := map[string]string{"Origin": "http://" + p.host}
	status, answered, _ := p.ask(t, "POST", "/api/session", good, header)
	if status != 200 || answered.Get("Cache-Control") != "no-store" {
		t.Fatalf("sign-in: %d %v", status, answered)
	}
	if status, _, _ := p.ask(t, "POST", "/api/session", good, header); status != 401 {
		t.Errorf("second use of a token: %d", status)
	}
	if next := p.token(t); next == token {
		t.Error("the new link has the old token")
	}
}

// A browser leaves the usual port of http out of every address.
func TestAPageOnTheUsualPortOpens(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:80")
	if err != nil {
		t.Skipf("this account may not use port 80, or it is busy: %v", err)
	}
	l.Close()
	p := serveOn(t, 80, recorder{})
	browser := map[string]string{"Host": "127.0.0.1", "Origin": "http://127.0.0.1"}
	if status, _, body := p.ask(t, "GET", "/", "", browser); status != 200 {
		t.Fatalf("status %d: %s", status, body)
	}
	if link := <-p.links; !strings.HasPrefix(link, "http://127.0.0.1/#t=") {
		t.Fatalf("link = %q", link)
	}
	browser["Origin"] = "http://127.0.0.1:81"
	if status, _, _ := p.ask(t, "GET", "/", "", browser); status != 403 {
		t.Fatalf("a page of another port gets %d", status)
	}
}

func TestASessionEndsAfterItsLimitWithoutUse(t *testing.T) {
	p := serve(t, recorder{})
	clock := time.Now()
	p.mu.Lock()
	p.now = func() time.Time { return clock }
	p.mu.Unlock()
	signedOut := 0
	c := &webclient.Client{Origin: "http://" + p.host, Session: p.signIn(t), SignedOut: func() { signedOut++ }}
	for _, tc := range []struct {
		pause time.Duration
		ends  bool
	}{{sessionLimit - time.Minute, false}, {sessionLimit - time.Minute, false}, {sessionLimit + time.Minute, true}} {
		p.mu.Lock()
		clock = clock.Add(tc.pause)
		p.mu.Unlock()
		if _, err := c.State(t.Context(), ""); (err != nil) != tc.ends || (signedOut > 0) != tc.ends {
			t.Errorf("after %v without use: %v, signed out %d times", tc.pause, err, signedOut)
		}
	}
}

func TestTheServerListensOnThisComputerOnly(t *testing.T) {
	p := serve(t, recorder{})
	host, port, _ := net.SplitHostPort(p.listener.Addr().String())
	if host != "127.0.0.1" {
		t.Fatalf("the server listens on %s", host)
	}
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addresses {
		ip, _, _ := net.ParseCIDR(a.String())
		if ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			continue
		}
		if conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip.String(), port), time.Second); err == nil {
			conn.Close()
			t.Errorf("the server answers on %s", ip)
		}
	}
}

func TestThePageAndItsProgram(t *testing.T) {
	p := serve(t, recorder{})
	if status, header, body := p.ask(t, "GET", "/", "", nil); status != 200 || body != "<!DOCTYPE html>" || !strings.HasPrefix(header.Get("Content-Type"), "text/html") {
		t.Errorf("page: %d %v %s", status, header, body)
	}
	status, header, _ := p.ask(t, "GET", "/"+wasmFile, "", map[string]string{"Accept-Encoding": "gzip"})
	if status != 200 || header.Get("Content-Type") != "application/wasm" || header.Get("Content-Encoding") != "gzip" {
		t.Errorf("program: %d %v", status, header)
	}
	if _, err := pageFiles(fstest.MapFS{"assets/index.html": {}}); err == nil || !strings.Contains(err.Error(), "scripts/build-gui.sh") {
		t.Errorf("a build without the page: %v", err)
	}
}

// collection puts one font twice into a font collection.
func collection(font []byte) []byte {
	const header = 12 + 2*4
	out := append([]byte("ttcf"), make([]byte, header-4)...)
	binary.BigEndian.PutUint32(out[4:], 0x00010000)
	binary.BigEndian.PutUint32(out[8:], 2)
	binary.BigEndian.PutUint32(out[12:], header)
	binary.BigEndian.PutUint32(out[16:], header)
	moved := slices.Clone(font)
	for i := range int(binary.BigEndian.Uint16(moved[4:])) {
		at := moved[12+16*i+8:]
		binary.BigEndian.PutUint32(at, binary.BigEndian.Uint32(at)+header)
	}
	return append(out, moved...)
}

// The index of a variable font also has the number of a style, in its upper 16 bits.
func TestTheFaceOfAVariableFont(t *testing.T) {
	for answer, want := range map[string]int{"/f/a.ttc|1": 1, "/f/a.ttc|196610": 2} {
		if file, face := matched(answer); file != "/f/a.ttc" || face != want {
			t.Errorf("%s: %q, face %d", answer, file, face)
		}
	}
}

func TestTheFontsOfThePanelReachThePage(t *testing.T) {
	p := serve(t, recorder{})
	for _, name := range plex.Names() {
		status, header, body := p.ask(t, "GET", "/font/"+name, "", nil)
		if status != 200 || header.Get("Content-Type") != "font/ttf" || body != string(plex.Read(name)) {
			t.Errorf("%s: %d %v, %d bytes", name, status, header, len(body))
		}
	}
}

func TestTheFontOfTheComputerReachesThePage(t *testing.T) {
	p := serve(t, recorder{})
	ttc := collection(goregular.TTF)
	p.font = func() ([]byte, int, bool) { return ttc, 1, true }
	status, header, body := p.ask(t, "GET", "/font/ui", "", nil)
	if status != 200 || header.Get("X-Font-Index") != "1" {
		t.Fatalf("font: %d %v", status, header)
	}
	if _, err := webclient.ParseFont([]byte(body), 1); err != nil {
		t.Error(err)
	}
	if _, err := webclient.ParseFont([]byte(body), 2); err == nil {
		t.Error("a face that does not exist gives a font")
	}
	if _, err := webclient.ParseFont(goregular.TTF, 0); err != nil {
		t.Error(err)
	}

	// Go Regular has no Korean letters, so it is not offered.
	file := filepath.Join(t.TempDir(), "font.ttf")
	if err := os.WriteFile(file, goregular.TTF, 0o600); err != nil {
		t.Fatal(err)
	}
	p.font = func() ([]byte, int, bool) { return korean(file, 0) }
	if status, _, _ := p.ask(t, "GET", "/font/ui", "", nil); status != 404 {
		t.Errorf("a font without Korean letters: %d", status)
	}
}
