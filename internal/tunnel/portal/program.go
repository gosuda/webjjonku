package portal

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	officialReleases = "https://github.com/gosuda/portal-tunnel/releases"
	officialList     = "https://api.github.com/repos/gosuda/portal-tunnel/releases?per_page=100"

	// testedVersion is the version that this package was written for. A newer version with the
	// same major number has the same options, so the newest one is used.
	testedVersion = "v2.9.0"

	versionTimeout  = 10 * time.Second
	downloadTimeout = 20 * time.Minute // for about 35 MB on a slow connection
	updateTimeout   = 2 * time.Minute  // while an older version waits, so that the Hub is not offline for long
	maxProgramSize  = 256 << 20
	maxListSize     = 32 << 20
)

// releases is the official place of the Portal program and its place on this computer, which
// all profiles share: <dir>/<version>/<program>, and beside it its checksum.
type releases struct {
	url      string // the page for people
	list     string // the same releases for programs
	dir      string
	client   *http.Client
	patience time.Duration // for an update
}

func newReleases(configDir string) releases {
	dir := filepath.Join(stateDir(configDir), "program")
	if cache, err := os.UserCacheDir(); err == nil {
		dir = filepath.Join(cache, "webjjonku", "portal")
	}
	dir = filepath.Join(dir, runtime.GOOS+"-"+runtime.GOARCH) // different computers can share a home folder
	return releases{url: officialReleases, list: officialList, dir: dir, client: &http.Client{CheckRedirect: onlyHTTPS}, patience: updateTimeout}
}

func onlyHTTPS(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" || len(via) >= 10 {
		return fmt.Errorf("refused to follow the redirect to %s", req.URL.Redacted())
	}
	return nil
}

// InstalledVersion returns the version of the Portal program on this computer, or "".
func InstalledVersion(configDir string) string { return newReleases(configDir).installed() }

// ensure returns the newest official version and gets it if this computer does not have it.
// If that fails, an installed version still works: then problem says what went wrong.
func (r releases) ensure(ctx context.Context, onDownload func(version string)) (version string, problem, err error) {
	have, limit := r.installed(), downloadTimeout
	if have != "" {
		limit = r.patience
	}
	version, problem = r.newest(ctx)
	if problem != nil {
		version = cmp.Or(have, testedVersion)
	}
	if version == have {
		return have, problem, nil
	}
	if err = r.install(ctx, version, limit, onDownload); err == nil {
		return version, problem, nil
	}
	if have != "" {
		return have, err, nil
	}
	return "", nil, err
}

func (r releases) program(version string) string { return filepath.Join(r.dir, version, asset()) }

// asset is the name of the program for this computer, on the official page and here.
func asset() string {
	name := "portal-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

// installed returns the newest version on this computer that is complete and undamaged, or "".
func (r releases) installed() string {
	entries, _ := os.ReadDir(r.dir)
	versions := make([]string, 0, len(entries))
	for _, e := range entries {
		if fits(e.Name()) {
			versions = append(versions, e.Name())
		}
	}
	slices.SortFunc(versions, func(a, b string) int { return compareVersions(b, a) })
	for _, v := range versions {
		if want, err := os.ReadFile(r.program(v) + ".sha256"); err == nil && len(want) > 0 && string(want) == fileSum(r.program(v)) {
			return v
		}
	}
	return ""
}

// newest asks the official project for its newest version that fits.
func (r releases) newest(ctx context.Context) (version string, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("look for the newest Portal version: %w", err)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	version, err = r.latest(ctx)
	if err == nil && !fits(version) {
		return r.newestThatFits(ctx)
	}
	return version, err
}

// latest returns the version to which the page "latest" leads.
func (r releases) latest(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, r.url+"/latest", nil)
	if err != nil {
		return "", err
	}
	stay := *r.client
	stay.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := stay.Do(req)
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	place, err := resp.Location()
	if err != nil {
		return "", fmt.Errorf("%s answered %s", req.URL, resp.Status)
	}
	version := path.Base(place.Path)
	if _, ok := parseVersion(version); !ok {
		return "", fmt.Errorf("%q is not a version", version)
	}
	return version, nil
}

// newestThatFits looks through all releases, when the latest one has another major version.
func (r releases) newestThatFits(ctx context.Context) (version string, err error) {
	var list bytes.Buffer
	var all []struct {
		Name       string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := r.get(ctx, r.list, &list, maxListSize); err != nil {
		return "", err
	}
	if err := json.Unmarshal(list.Bytes(), &all); err != nil {
		return "", fmt.Errorf("read the list of releases: %w", err)
	}
	for _, one := range all {
		if fits(one.Name) && !one.Draft && !one.Prerelease && (version == "" || compareVersions(one.Name, version) > 0) {
			version = one.Name
		}
	}
	if version == "" {
		return "", fmt.Errorf("none of %d releases fits", len(all))
	}
	return version, nil
}

// install gets a version, compares it with its published checksum, and removes other versions.
func (r releases) install(ctx context.Context, version string, limit time.Duration, onDownload func(version string)) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("download Portal %s for %s/%s: %w", version, runtime.GOOS, runtime.GOARCH, err)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	from := r.url + "/download/" + version + "/" + asset()
	var published strings.Builder
	if err := r.get(ctx, from+".sha256", &published, 4<<10); err != nil {
		return err
	}
	want, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(published.String())), " ")

	program := r.program(version)
	folder := filepath.Dir(program)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(folder, "*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	sum := sha256.New()
	if own := ownProgram(want); own != nil {
		_, err = io.Copy(io.MultiWriter(tmp, sum), own)
		_ = own.Close()
	} else {
		onDownload(version)
		err = r.get(ctx, from, io.MultiWriter(tmp, sum), maxProgramSize)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != want {
		return fmt.Errorf("the file has the checksum %s, but the published checksum is %q", got, want)
	}
	if err := os.Chmod(tmp.Name(), 0o700); err != nil {
		return err
	}
	// Windows does not replace a program that runs. It is the same one if another Hub was faster.
	if err := os.Rename(tmp.Name(), program); err != nil && fileSum(program) != want {
		return err
	}
	if err := os.WriteFile(program+".sha256", []byte(want), 0o600); err != nil {
		return err
	}
	r.removeOthers(version)
	return nil
}

// ownProgram opens the Portal program that the person installed, if it is the published one.
func ownProgram(want string) io.ReadCloser {
	name, err := exec.LookPath("portal")
	if err != nil || fileSum(name) != want {
		return nil
	}
	f, err := os.Open(name)
	if err != nil {
		return nil
	}
	return f
}

// removeOthers removes the other versions. One that still runs on Windows stays until next time.
func (r releases) removeOthers(version string) {
	entries, _ := os.ReadDir(r.dir)
	for _, e := range entries {
		if _, ok := parseVersion(e.Name()); ok && e.Name() != version {
			_ = os.RemoveAll(filepath.Join(r.dir, e.Name()))
		}
	}
}

func (r releases) get(ctx context.Context, from string, to io.Writer, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", from, resp.Status)
	}
	n, err := io.Copy(to, io.LimitReader(resp.Body, limit+1))
	if err == nil && n > limit {
		err = fmt.Errorf("%s is larger than %d bytes", from, limit)
	}
	return err
}

func fileSum(name string) string {
	f, err := os.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, f); err != nil {
		return ""
	}
	return hex.EncodeToString(sum.Sum(nil))
}

func parseVersion(v string) (n [3]int, ok bool) {
	_, err := fmt.Sscanf(v, "v%d.%d.%d", &n[0], &n[1], &n[2])
	return n, err == nil && fmt.Sprintf("v%d.%d.%d", n[0], n[1], n[2]) == v
}

func compareVersions(a, b string) int {
	x, _ := parseVersion(a)
	y, _ := parseVersion(b)
	return slices.Compare(x[:], y[:])
}

// fits reports whether this package can use a version of the program.
func fits(v string) bool {
	n, ok := parseVersion(v)
	tested, _ := parseVersion(testedVersion)
	return ok && n[0] == tested[0] && compareVersions(v, testedVersion) >= 0
}
