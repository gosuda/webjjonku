package portal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/release"
)

// site stands in for the release page of the official project.
type site struct {
	*httptest.Server
	mu        sync.Mutex
	latest    string            // where the page "latest" leads
	list      string            // of all releases
	programs  map[string]string // by version
	checksums map[string]string // by version, in place of the right ones
	downloads []string
}

func newSite(t *testing.T, latest string, programs map[string]string) *site {
	s := &site{latest: latest, programs: programs, checksums: map[string]string{}}
	s.Server = httptest.NewTLSServer(s)
	t.Cleanup(s.Close)
	return s
}

func (s *site) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.URL.Path {
	case "/latest":
		if s.latest != "" {
			w.Header().Set("Location", s.URL+"/tag/"+s.latest)
			w.WriteHeader(http.StatusFound)
		}
		return
	case "/list":
		_, _ = w.Write([]byte(s.list))
		return
	}
	name := published()
	version, file, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/download/"), "/")
	program, ok := s.programs[version]
	switch {
	case ok && file == name:
		s.downloads = append(s.downloads, version)
		_, _ = w.Write([]byte(program))
	case ok && file == name+".sha256":
		sum := sha256.Sum256([]byte(program))
		text := hex.EncodeToString(sum[:])
		if wrong, ok := s.checksums[version]; ok {
			text = wrong
		}
		_, _ = w.Write([]byte(text + "  " + name + "\n"))
	default:
		http.NotFound(w, r)
	}
}

func (s *site) set(latest string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latest = latest
}

func (s *site) releases(dir string) releases {
	client := s.Client()
	client.CheckRedirect = release.OnlyHTTPS
	return releases{Page: release.Page{URL: s.URL, Client: client}, list: s.URL + "/list", dir: dir, patience: time.Minute}
}

// published is the name of the program on the page of a release.
func published() string {
	name := "portal-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

func quietly(string) {}

func (r releases) mustEnsure(t *testing.T, want, content string) (problem error) {
	t.Helper()
	version, problem, err := r.ensure(t.Context(), "", quietly)
	if err != nil || version != want {
		t.Fatalf("version %q, error %v, want %s", version, err, want)
	}
	if got, err := os.ReadFile(r.program(version)); err != nil || string(got) != content {
		t.Fatalf("the program is %q (%v), want %q", got, err, content)
	}
	return problem
}

func TestTheNewestOfficialVersionIsDownloadedOnce(t *testing.T) {
	s := newSite(t, "v2.9.0", map[string]string{"v2.9.0": "nine", "v2.10.1": "ten"})
	r := s.releases(filepath.Join(t.TempDir(), "new", "portal"))
	var told []string
	version, problem, err := r.ensure(t.Context(), "", func(v string) { told = append(told, v) })
	if version != "v2.9.0" || problem != nil || err != nil {
		t.Fatal(version, problem, err)
	}
	if fi, err := os.Stat(r.program(version)); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
		t.Fatalf("%v %v", fi, err)
	}
	r.mustEnsure(t, "v2.9.0", "nine")

	s.set("v2.10.1")
	r.mustEnsure(t, "v2.10.1", "ten")
	if want := []string{"v2.9.0", "v2.10.1"}; !slices.Equal(s.downloads, want) || !slices.Equal(told, want[:1]) {
		t.Errorf("downloads %v, told %v", s.downloads, told)
	}
}

func TestAnInstalledVersionWorksWithoutTheOfficialPage(t *testing.T) {
	s := newSite(t, "v2.9.0", map[string]string{"v2.9.0": "nine"})
	r := s.releases(t.TempDir())
	r.mustEnsure(t, "v2.9.0", "nine")

	s.set("v2.11.0") // its files are not there
	if problem := r.mustEnsure(t, "v2.9.0", "nine"); problem == nil || !strings.Contains(problem.Error(), "download Portal v2.11.0") || !strings.Contains(problem.Error(), "404") {
		t.Errorf("problem = %v", problem)
	}
	for _, odd := range []string{"", "nightly", "v2.9", "v02.9.1", "v2.9.1-rc1", "v2.9.1%2F..%2Fx"} {
		s.set(odd)
		if problem := r.mustEnsure(t, "v2.9.0", "nine"); problem == nil || !strings.Contains(problem.Error(), "newest Portal version") {
			t.Errorf("latest %q: problem = %v", odd, problem)
		}
	}
	s.Close()
	if problem := r.mustEnsure(t, "v2.9.0", "nine"); problem == nil {
		t.Error("nobody hears that the page does not answer")
	}
	r.dir = t.TempDir()
	if version, _, err := r.ensure(t.Context(), "", quietly); err == nil {
		t.Errorf("version %q out of nothing", version)
	}
}

// A program that is not the published one never gets a name under which it could start.
func TestAProgramWithAnotherChecksumIsRefused(t *testing.T) {
	s := newSite(t, "v2.9.0", map[string]string{"v2.9.0": "changed on the way"})
	r := s.releases(t.TempDir())
	for _, sum := range []string{strings.Repeat("0", 64), ""} {
		s.checksums["v2.9.0"] = sum
		if version, _, err := r.ensure(t.Context(), "", quietly); err == nil || !strings.Contains(err.Error(), "checksum") {
			t.Fatalf("version %q, error %v", version, err)
		}
		if files, _ := os.ReadDir(filepath.Join(r.dir, "v2.9.0")); len(files) != 0 {
			t.Fatalf("left behind: %v", files)
		}
	}
}

func TestADamagedProgramIsDownloadedAgain(t *testing.T) {
	s := newSite(t, "v2.9.0", map[string]string{"v2.9.0": "nine"})
	r := s.releases(t.TempDir())
	for name, damage := range map[string]func(program string) error{
		"changed":          func(program string) error { return os.WriteFile(program, []byte("other"), 0o700) },
		"removed":          os.Remove,
		"without checksum": func(program string) error { return os.Remove(program + ".sha256") },
	} {
		r.mustEnsure(t, "v2.9.0", "nine")
		if err := damage(r.program("v2.9.0")); err != nil {
			t.Fatal(name, err)
		}
		if got := r.installed(); len(got) != 0 {
			t.Errorf("%s: %s counts as installed", name, got)
		}
		r.mustEnsure(t, "v2.9.0", "nine")
	}
}

// Another major version can have other options, and an older one does not have all of them.
func TestOnlyAVersionThatFitsIsUsed(t *testing.T) {
	for _, latest := range []string{"v3.0.0", "v2.7.9", "v1.99.0"} {
		s := newSite(t, latest, map[string]string{latest: "strange", "v2.9.0": "nine", "v2.12.0": "twelve"})
		r := s.releases(t.TempDir())
		r.mustEnsure(t, "v2.9.0", "nine")
		s.set("v2.12.0")
		r.mustEnsure(t, "v2.12.0", "twelve")
		s.set(latest)
		r.mustEnsure(t, "v2.12.0", "twelve")
	}
}

// After a new major version, the fixes of this one still arrive.
func TestTheNewestVersionThatFitsIsFoundAfterANewMajorVersion(t *testing.T) {
	programs := map[string]string{"v3.0.0": "strange", "v2.9.0": "nine", "v2.9.7": "nine seven", "v2.10.0": "ten", "v2.11.0": "test"}
	const list = `[{"tag_name":"v3.0.0"},{"tag_name":"v2.11.0","prerelease":true},{"tag_name":"v2.12.0","draft":true},
		{"tag_name":"v2.9.7"},{"tag_name":"v2.10.0"},{"tag_name":"nightly"},{"tag_name":"v2.9.0"}]`
	s := newSite(t, "v3.0.0", programs)
	s.list = list
	r := s.releases(t.TempDir())
	if problem := r.mustEnsure(t, "v2.10.0", "ten"); problem != nil {
		t.Error(problem)
	}

	r = s.releases(t.TempDir())
	for _, s.list = range []string{"", "[]", `{"message":"API rate limit exceeded"}`} { // also with nothing installed
		if problem := r.mustEnsure(t, "v2.9.0", "nine"); problem == nil || !strings.Contains(problem.Error(), "newest Portal version") {
			t.Errorf("list %q: problem = %v", s.list, problem)
		}
	}
	s.list = list
	r.mustEnsure(t, "v2.10.0", "ten")
	s.list = ""
	r.mustEnsure(t, "v2.10.0", "ten")
}

// A slow line must not keep a Hub offline that has a version which works.
func TestAnUpdateThatTakesTooLongIsForLater(t *testing.T) {
	s := newSite(t, "v2.9.0", map[string]string{"v2.9.0": "nine", "v2.10.0": "ten"})
	r := s.releases(t.TempDir())
	r.mustEnsure(t, "v2.9.0", "nine")

	s.set("v2.10.0")
	official := s.Config.Handler
	slow := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, published()) {
			w.(http.Flusher).Flush()
			<-req.Context().Done()
			return
		}
		official.ServeHTTP(w, req)
	}))
	defer slow.Close()
	r.Page, r.patience = release.Page{URL: slow.URL, Client: slow.Client()}, 300*time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	version, problem, err := r.ensure(ctx, "", quietly)
	if version != "v2.9.0" || problem == nil || err != nil || ctx.Err() != nil {
		t.Errorf("version %q, problem %v, error %v, the test ended first: %v", version, problem, err, ctx.Err())
	}
}

// Computers with other processors can share a home folder, so each one has its own part of it.
func TestAnUpdateDoesNotTouchTheProgramOfAnotherComputer(t *testing.T) {
	r := newReleases(t.TempDir())
	if got, want := filepath.Base(r.dir), runtime.GOOS+"-"+runtime.GOARCH; got != want {
		t.Errorf("the versions are in %s, want %s", got, want)
	}
}

func TestADownloadThatIsTooLargeOrInsecureStops(t *testing.T) {
	s := newSite(t, "v2.9.0", map[string]string{"v2.9.0": "nine"})
	var got strings.Builder
	name := s.URL + "/download/v2.9.0/" + published()
	r := s.releases(t.TempDir())
	if err := r.Get(t.Context(), name, &got, 3); err == nil || !strings.Contains(err.Error(), "larger") {
		t.Errorf("4 bytes with a limit of 3: %v", err)
	}
	if err := r.Get(t.Context(), name, &got, 4); err != nil {
		t.Errorf("4 bytes with a limit of 4: %v", err)
	}
	open := httptest.NewServer(http.NotFoundHandler())
	defer open.Close()
	away := httptest.NewTLSServer(http.RedirectHandler(open.URL, http.StatusFound))
	defer away.Close()
	r.Client = away.Client()
	r.Client.CheckRedirect = release.OnlyHTTPS
	if err := r.Get(t.Context(), away.URL, &got, 10); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("a redirect without encryption: %v", err)
	}
}

func TestADownloadStopsWithTheHub(t *testing.T) {
	arrived := make(chan struct{})
	slow := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/latest" {
			w.Header().Set("Location", "/tag/v2.9.0")
			w.WriteHeader(http.StatusFound)
			return
		}
		if strings.HasSuffix(r.URL.Path, ".sha256") {
			return
		}
		w.(http.Flusher).Flush()
		close(arrived)
		<-r.Context().Done()
	}))
	defer slow.Close()
	r := releases{Page: release.Page{URL: slow.URL, Client: slow.Client()}, dir: t.TempDir()}
	ctx, stop := context.WithCancel(t.Context())
	go func() { <-arrived; stop() }()
	if version, _, err := r.ensure(ctx, "", quietly); err == nil {
		t.Fatalf("version %q", version)
	}
	if files, _ := os.ReadDir(filepath.Join(r.dir, "v2.9.0")); len(files) != 0 {
		t.Errorf("left behind: %v", files)
	}
}

// A person can have the official program already. The same file is then not downloaded.
func TestAnOfficialProgramOnThisComputerIsNotDownloaded(t *testing.T) {
	for _, c := range []struct {
		own       string
		downloads int
	}{{"nine", 0}, {"eight", 1}} {
		s := newSite(t, "v2.9.0", map[string]string{"v2.9.0": "nine"})
		own := t.TempDir()
		name := filepath.Join(own, "portal"+filepath.Ext(published()))
		if err := os.WriteFile(name, []byte(c.own), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", own)
		told := 0
		r := s.releases(t.TempDir())
		version, _, err := r.ensure(t.Context(), "", func(string) { told++ })
		if err != nil || version != "v2.9.0" || release.Sum(r.program(version)) == "" {
			t.Fatalf("version %q, error %v", version, err)
		}
		if len(s.downloads) != c.downloads || told != c.downloads {
			t.Errorf("own program %q: %d downloads, %d events, want %d", c.own, len(s.downloads), told, c.downloads)
		}
		if data, err := os.ReadFile(name); err != nil || string(data) != c.own {
			t.Errorf("the own program is changed: %q %v", data, err)
		}
	}
}

// The versions that were tested keep their checksums in the source. So a program that somebody
// changes later on the official page does not start, and one from before does not stay.
func TestATestedVersionKeepsItsChecksum(t *testing.T) {
	s := newSite(t, "v2.9.0", map[string]string{"v2.9.0": "changed on the page", "v2.10.0": "ten"})
	r := s.releases(t.TempDir())
	r.mustEnsure(t, "v2.9.0", "changed on the page")
	r.sums = map[string]string{"v2.9.0/" + published(): strings.Repeat("0", 64)}
	if got := r.installed(); len(got) != 0 {
		t.Errorf("%v counts as installed", got)
	}
	if version, _, err := r.ensure(t.Context(), "", quietly); err == nil || !strings.Contains(err.Error(), "tested") {
		t.Errorf("version %q, error %v", version, err)
	}
	s.set("v2.10.0")
	r.mustEnsure(t, "v2.10.0", "ten")
}

func TestEveryTestedVersionHasAChecksumForEachSystem(t *testing.T) {
	for _, version := range []string{oldestVersion, testedVersion} {
		for _, program := range []string{
			"portal-linux-amd64", "portal-linux-arm64", "portal-darwin-amd64", "portal-darwin-arm64",
			"portal-windows-amd64.exe", "portal-windows-arm64.exe",
		} {
			if len(testedSums[version+"/"+program]) != 64 {
				t.Errorf("%s of %s has no checksum", program, version)
			}
		}
	}
	if newReleases(t.TempDir()).sums == nil {
		t.Error("nobody uses the checksums")
	}
}
