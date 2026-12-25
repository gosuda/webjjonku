package scoreboard

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/ironpark/ggui"

	"gosuda.org/webjjonku/gui/internal/catalog"
	"gosuda.org/webjjonku/internal/cli"
	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/lock"
	"gosuda.org/webjjonku/internal/relay"
	"gosuda.org/webjjonku/internal/update"
	"gosuda.org/webjjonku/internal/update/updatetest"
)

const defaultProfile = "default"

// byPanel does the work of a command with the panel alone, and compares the effect with
// the running Hub, the disk, or the output of the command.
var byPanel = map[string]func(*testing.T){
	"up":          addsFolders,
	"serve":       startsTheHub,
	"down":        stopsTheHub,
	"status":      showsTheStatus,
	"rotate-link": makesNewKeys,
	"revoke":      signsOutApps,
	"doctor":      checksTheComputer,
	"failures":    showsRecordedProblems,
	"update":      installsANewVersion,
}

func rowCommands(s *scorer) {
	// Row A2 has the config commands. The user left the relay server and the licenses to
	// the command line, and the others only help with it.
	elsewhere := []string{"config", "relay", "license", "help", "completion", "_hub"}
	for _, c := range cli.NewRootCmd().Commands() {
		if name := c.Name(); !slices.Contains(elsewhere, name) {
			s.check(name, func(t *testing.T) {
				run, ok := byPanel[name]
				if !ok {
					t.Fatalf("the panel has nothing for `webjjonku %s`", name)
				}
				run(t)
			})
		}
	}
}

// hubStatus is what the running Hub says about itself.
func hubStatus(t *testing.T, dir string) map[string]any {
	t.Helper()
	status, ok := printed(t, dir, "status")["status"].(map[string]any)
	if !ok {
		t.Fatal("no Hub runs")
	}
	return status
}

// mounts returns the open folders of the running Hub by path.
func mounts(t *testing.T, dir string) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	open, _ := hubStatus(t, dir)["mounts"].([]any)
	for _, m := range open {
		m := m.(map[string]any)
		out[m["root"].(string)] = m
	}
	return out
}

func running(dir string) bool {
	_, live, _ := lock.ReadLive(dir)
	return live
}

func (x *panel) start() {
	x.t.Helper()
	if err := x.s.StartHub(x.t.Context(), defaultProfile); err != nil {
		x.t.Fatal(err)
	}
	x.goTo(catalog.Home)
	x.waitFor(x.text("Apps can connect now."))
}

// repository is a folder in which Git commits with an email.
func repository(t *testing.T, email string) string {
	t.Helper()
	dir := realDir(t)
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", email}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

func addsFolders(t *testing.T) {
	t.Run("first folder", func(t *testing.T) { t.Parallel(); both(t, addsTheFirstFolder) })
	t.Run("two ways", func(t *testing.T) { t.Parallel(); both(t, addsInTwoWays) })
}

// The first folder needs one button, also while the Hub is stopped. It is ready at once,
// and again after each start of the program.
func addsTheFirstFolder(t *testing.T, web bool) {
	x := open(t, setup{web: web})
	folder := realDir(t)
	x.goTo(catalog.Folders)
	x.pick(x.label(catalog.DoAttach), folder)
	x.saved()
	x.waitFor(x.text("The Hub is running"))
	ready := func() {
		t.Helper()
		if open := mounts(t, x.dir); len(open) != 1 || open[folder] == nil {
			t.Fatalf("the Hub has %v", open)
		}
	}
	ready()
	if err := x.s.StopHub(t.Context(), defaultProfile); err != nil {
		t.Fatal(err)
	}
	next := newService(t, x.dir)
	defer next.Close()
	next.StartChosen(t.Context()) // what the program does when it opens
	ready()
}

func addsInTwoWays(t *testing.T, web bool) {
	x := open(t, setup{web: web, config: func(c *config.Config) { c.Git.AllowedGitEmails = []string{"*@company.com"} }})
	forNow, always := repository(t, "me@home.example"), repository(t, "me@company.com")
	x.goTo(catalog.Folders)
	x.click(ggui.RoleSwitch, x.label("roots"))
	x.fill(x.text("Name for the apps (optional)"), "shop")
	x.pick(x.label(catalog.DoAttach), forNow)
	x.waitFor(x.text("The folder is open"))
	if m := mounts(t, x.dir)[forNow]; m == nil || m["alias"] != "shop" {
		t.Fatalf("the Hub has %v", mounts(t, x.dir))
	}
	x.waitFor(x.text("Commits here are blocked, because the Git email %s is not in the list on the page Permissions.", "me@home.example"))

	x.click(ggui.RoleSwitch, x.label("roots"))
	x.pick(x.label(catalog.DoAttach), always)
	x.saved()
	if open := mounts(t, x.dir); len(open) != 2 || open[always] == nil {
		t.Fatalf("the Hub has %v", open)
	}
	x.waitFor(x.text("Commits here use the email %s.", "me@company.com"))
	if err := x.s.Close(); err != nil { // the program ends
		t.Fatal(err)
	}
	x.until("end of the folder that was open for now", func() bool { return mounts(t, x.dir)[forNow] == nil })
	if open := mounts(t, x.dir); len(open) != 1 || open[always] == nil {
		t.Fatalf("after the end of the program the Hub has %v", open)
	}
}

func startsTheHub(t *testing.T) {
	folder := realDir(t)
	x := open(t, setup{config: func(c *config.Config) { c.Roots = []string{folder} }})
	check := func() {
		t.Helper()
		if open := mounts(t, x.dir); len(open) != 1 || open[folder] == nil {
			t.Fatalf("the Hub has %v", open)
		}
		if hubStatus(t, x.dir)["keepsRunning"] != true {
			t.Fatal("the Hub stops after its last terminal")
		}
	}
	x.press(x.label(catalog.DoStart))
	x.waitFor(x.text("The Hub is running"))
	check()

	x.click(ggui.RoleSwitch, x.label(catalog.DoOpening))
	x.until("choice for the next start", func() bool {
		st, err := x.s.State(t.Context(), defaultProfile)
		return err == nil && st.AutoStart
	})
	if err := x.s.StopHub(t.Context(), defaultProfile); err != nil {
		t.Fatal(err)
	}
	next := newService(t, x.dir)
	defer next.Close()
	next.StartChosen(t.Context()) // what the program does when it opens
	check()
}

func stopsTheHub(t *testing.T) {
	x := open(t, setup{config: func(c *config.Config) { c.Roots = []string{realDir(t)} }})
	x.start()
	x.press(x.label(catalog.DoStop))
	x.waitFor(x.text("Stop the Hub?"))
	x.press(x.text("Stop the Hub")) // the answer to the question
	x.waitFor(x.text("The Hub stopped"))
	if running(x.dir) {
		t.Fatal("the Hub still runs")
	}
}

// The panel replaces its own program, as the command does with its one.
func installsANewVersion(t *testing.T) {
	both(t, func(t *testing.T, web bool) {
		page, file := updatetest.New(t, "v0.9.0"), updatetest.Installed(t, "0.8.2")
		page.Publish(t, update.Panel, "v0.9.0", updatetest.Program(t, "0.9.0"))
		x := open(t, setup{web: web, updates: &update.Updater{Page: page.Page, Program: update.Panel, Version: "0.8.2", Path: file}})
		if x.goTo(catalog.Health); len(page.Asked()) > 0 {
			t.Error("the panel asked before the person did")
		}
		x.press(x.label(catalog.DoUpdate))
		x.waitFor(x.text("Version %s is available.", "v0.9.0"))
		if got := updatetest.Says(t, file); got != "0.8.2" {
			t.Fatalf("a look installed %s", got)
		}
		x.goTo(catalog.Home)
		x.press(x.text("Update now"))
		x.waitFor(x.text("WebJjonku %s is installed", "v0.9.0"))
		if got := updatetest.Says(t, file); got != "0.9.0" {
			t.Errorf("the program says %s", got)
		}
	})
}

func showsTheStatus(t *testing.T) {
	t.Run("one profile", func(t *testing.T) { t.Parallel(); showsOneHub(t) })
	t.Run("every project", func(t *testing.T) { t.Parallel(); showsEveryProject(t) })
	t.Run("outside connection", func(t *testing.T) { t.Parallel(); showsTheConnection(t) })
}

func showsOneHub(t *testing.T) {
	folder := realDir(t)
	x := open(t, setup{config: func(c *config.Config) { c.Roots, c.PublicURL = []string{folder}, "https://my.example.com" }})
	x.waitFor(x.text("The Hub is stopped"))
	x.start()
	status := hubStatus(t, x.dir)
	text := func(key string) string {
		if n, ok := status[key].(float64); ok {
			return strconv.Itoa(int(n))
		}
		return status[key].(string)
	}
	x.waitFor(x.text("The Hub is running"))
	x.waitFor(folder)
	x.waitFor(text("mcpUrl"))
	x.goTo(catalog.Health)
	x.waitFor(x.text("Process number of the Hub"))
	x.until("process number", func() bool { _, ok := x.find(ggui.RoleText, text("pid")); return ok })
	x.waitFor(text("configDir"))
	x.goTo(catalog.Remote)
	if n, ok := x.find(ggui.RoleTextField, x.label("port")); !ok || n.Value != text("port") {
		t.Fatalf("port = %q, want %s", n.Value, text("port"))
	}
}

// Home shows the folders and the state of every profile without a click.
func showsEveryProject(t *testing.T) {
	here, there, gone := realDir(t), realDir(t), filepath.Join(realDir(t), "gone")
	x := open(t, setup{config: func(c *config.Config) { c.Roots = []string{here} }})
	if err := x.s.CreateProfile(t.Context(), "work", true); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(gone, 0o700); err != nil {
		t.Fatal(err)
	}
	roots, _ := json.Marshal([]string{there, gone})
	if _, err := x.s.Save(t.Context(), "work", map[string]json.RawMessage{"roots": roots}, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	x.start()
	x.waitFor(gone)
	clicks := x.clicks
	for _, want := range []struct{ path, state string }{
		{here, "Ready"}, {there, "Opens with the Hub"}, {gone, "Not found"},
	} {
		if !x.shows(want.path + ", " + x.text(want.state)) {
			t.Errorf("%s is not %q on the first page:\n%s", want.path, want.state, x.dump())
		}
	}
	for _, text := range []string{x.text("Profile %s", "default"), x.text("Profile %s", "work"), x.text("Apps can only read here.")} {
		if !x.shows(text) {
			t.Errorf("no %q on the first page", text)
		}
	}
	if x.clicks != clicks {
		t.Error("the first page needed a click")
	}
}

// beside returns which of some texts is on the line of a path, or "".
func (x *panel) beside(path string, texts ...string) string {
	x.t.Helper()
	all := x.p.Semantics().All()
	var line ggui.Rect
	for _, n := range all {
		if strings.Contains(n.Name, path) && (line.Size.H == 0 || n.Full.Size.H < line.Size.H) {
			line = n.Full
		}
	}
	for _, n := range all {
		middle := n.Full.Center().Y
		if slices.Contains(texts, n.Name) && middle > line.Origin.Y && middle < line.Origin.Y+line.Size.H {
			return n.Name
		}
	}
	return ""
}

// relayServer is an outside server on this computer.
func relayServer(t *testing.T, token string) string {
	t.Helper()
	logger := zerolog.Nop()
	srv, err := relay.NewServer(relay.ServerConfig{Token: token, Logger: &logger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	web := httptest.NewServer(srv.Handler())
	t.Cleanup(web.Close)
	return web.URL
}

func showsTheConnection(t *testing.T) {
	const token = "relay-shared-secret-token-12345"
	address := relayServer(t, token)
	for name, c := range map[string]struct{ path, token, text string }{
		"accepted": {"", token, "Apps on the internet can connect too."},
		"rejected": {"", "wrong-" + token, "The outside connection is lost. The Hub tries again."},
		"unusable": {"/a//b", token, "The outside connection failed. Look at the recorded problems on the page Health."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := open(t, setup{config: func(cfg *config.Config) { cfg.Relay.URL, cfg.Relay.Token = address+c.path, c.token }})
			x.start()
			x.waitFor(x.text(c.text))
			x.waitFor(x.text("Server: %s", address))
			st, err := x.s.State(t.Context(), defaultProfile)
			if err != nil {
				t.Fatal(err)
			}
			works := name == "accepted"
			if x.shows(x.text("Apps on the internet can connect too.")) != works {
				t.Fatal("the page says something else about the connection than the Hub")
			}
			if !works && (st.Tunnel.Problem == "" || !x.shows(st.Tunnel.Problem)) {
				t.Fatalf("no reason on the page; the Hub says %q", st.Tunnel.Problem)
			}
		})
	}
}

func makesNewKeys(t *testing.T) {
	x := open(t, setup{})
	x.start()
	before := hubStatus(t, x.dir)
	x.goTo(catalog.Connect)
	x.press(x.label(catalog.DoRotate))
	x.waitFor(x.text("Make new keys?"))
	x.press(x.text("Make new keys"))
	x.waitFor(x.text("New keys are ready"))
	after := hubStatus(t, x.dir)
	for _, key := range []string{"magicUrl", "bearerKey", "approveKey"} {
		if before[key] == "" || before[key] == after[key] {
			t.Errorf("%s did not change", key)
		}
	}
	key := after["bearerKey"].(string)
	x.press(x.text("Show: %s", x.text("Access key value")))
	x.waitFor(key)
}

// signIn is what a web app does to get its own token: it registers, the person approves it
// with the approval key, and it exchanges the code.
func signIn(t *testing.T, status map[string]any) string {
	t.Helper()
	const back, verifier = "https://chatgpt.com/connector_platform_oauth_redirect", "a-verifier-with-at-least-forty-three-characters-1"
	base, app := status["publicBaseUrl"].(string), &http.Client{
		Timeout: patience, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	read := func(res *http.Response, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var b strings.Builder
		if _, err := io.Copy(&b, res.Body); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	var client struct {
		ID string `json:"client_id"`
	}
	_ = json.Unmarshal([]byte(read(app.Post(base+"/oauth/register", "application/json", strings.NewReader(
		`{"client_name":"ChatGPT","redirect_uris":["`+back+`"],"token_endpoint_auth_method":"none"}`)))), &client)
	sum := sha256.Sum256([]byte(verifier))
	page := read(app.Get(base + "/oauth/authorize?" + url.Values{
		"response_type": {"code"}, "client_id": {client.ID}, "redirect_uri": {back}, "resource": {status["mcpUrl"].(string)},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}.Encode()))
	form := regexp.MustCompile(`name="csrf_token"\s+value="([^"]+)"`).FindStringSubmatch(page)
	if form == nil {
		t.Fatalf("no approval page: %s", page)
	}
	res, err := app.PostForm(base+"/oauth/authorize", url.Values{
		"csrf_token": {form[1]}, "approval_key": {status["approveKey"].(string)}, "action": {"approve"},
	})
	read(res, err)
	location, _ := url.Parse(res.Header.Get("Location"))
	var token struct {
		Access string `json:"access_token"`
	}
	_ = json.Unmarshal([]byte(read(app.PostForm(base+"/oauth/token", url.Values{
		"grant_type": {"authorization_code"}, "client_id": {client.ID}, "code": {location.Query().Get("code")},
		"redirect_uri": {back}, "code_verifier": {verifier}, "resource": {status["mcpUrl"].(string)},
	}))), &token)
	if token.Access == "" {
		t.Fatal("the app got no token")
	}
	return token.Access
}

// letsIn reports whether the Hub accepts a token.
func letsIn(t *testing.T, address, token string) bool {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, address, strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode != http.StatusUnauthorized
}

func signsOutApps(t *testing.T) {
	x := open(t, setup{})
	x.start()
	status := hubStatus(t, x.dir)
	token := signIn(t, status)
	address := status["mcpUrl"].(string)
	if !letsIn(t, address, token) {
		t.Fatal("the app is not signed in")
	}
	x.goTo(catalog.Connect)
	x.waitFor(x.text("Apps that are signed in now: %d", 1))
	x.press(x.label(catalog.DoRevoke))
	x.waitFor(x.text("Sign out all apps?"))
	x.press(x.text("Sign out all apps"))
	x.waitFor(x.text("All apps are signed out"))
	x.waitFor(x.text("Apps that are signed in now: %d", 0))
	if letsIn(t, address, token) {
		t.Fatal("the token still works")
	}
}

func checksTheComputer(t *testing.T) {
	x := open(t, setup{})
	x.goTo(catalog.Health)
	x.press(x.text("Check now"))
	x.waitFor(x.text("Connection to the Hub"))
	if got := x.beside(x.text("Connection to the Hub"), x.text("OK"), x.text("Problem"), x.text("Not running")); got != x.text("Not running") {
		t.Errorf("a stopped Hub is %q", got)
	}
	x.waitFor(x.text("Start the Hub on the page Home, so that apps can connect. Then check again."))
	x.start()
	report := printed(t, x.dir, "doctor")
	x.goTo(catalog.Health)
	x.press(x.text("Check now"))
	x.until("new check", func() bool { return !x.shows(x.text("Not running")) })
	summary := "Everything that WebJjonku needs is here"
	if report["status"] != "healthy" {
		summary = "Something needs your attention"
	}
	x.waitFor(x.text(summary))
	for name, key := range map[string]string{
		"Git": "git", "Fast search (ripgrep)": "ripgrep", "Settings file": "config_valid", "Connection to the Hub": "hub_running",
	} {
		want := x.text("OK")
		if report[key] != true {
			want = x.text("Not installed (optional)")
		}
		if got := x.beside(x.text(name), x.text("OK"), x.text("Problem"), x.text("Not installed (optional)")); got != want {
			t.Errorf("%s: %q, and `webjjonku doctor` says %v", name, got, report[key])
		}
	}

	file := filepath.Join(x.dir, config.ConfigFileName)
	if err := os.WriteFile(file, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	x.press(x.text("Check now"))
	x.waitFor(x.text("Something needs your attention"))
	if got := x.beside(x.text("Settings file"), x.text("OK"), x.text("Problem")); got != x.text("Problem") {
		t.Errorf("a damaged file is %q", got)
	}
}

func showsRecordedProblems(t *testing.T) {
	x := open(t, setup{})
	rec := recordProblem(t, x.dir)
	x.goTo(catalog.Health)
	x.press(x.text("Show recorded problems"))
	x.waitFor("it broke")
	x.press(x.text("Open: %s", rec.Time.Local().Format("2006-01-02 15:04:05")))
	for _, want := range []string{rec.ID, "it broke", "while it wrote a file", "a.txt", "main.run", "main.go:7", "edit", rec.Fingerprint} {
		x.waitFor(want)
	}
}
