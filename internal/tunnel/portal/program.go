package portal

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"gosuda.org/webjjonku/internal/release"
)

const (
	officialReleases = "https://github.com/gosuda/portal-tunnel/releases"
	officialList     = "https://api.github.com/repos/gosuda/portal-tunnel/releases?per_page=100"

	// testedVersion is the version that this package was written for. A newer version with the
	// same major number has the same options, so the newest one is used. oldestVersion is the
	// first one that has them all, for a server that did not change to a newer one.
	testedVersion = "v2.9.0"
	oldestVersion = "v2.8.0"

	versionTimeout  = 10 * time.Second
	downloadTimeout = 20 * time.Minute // for about 35 MB on a slow connection
	updateTimeout   = 2 * time.Minute  // while an older version waits, so that the Hub is not offline for long
	maxProgramSize  = 256 << 20
	maxListSize     = 32 << 20

	// keepUnused is how long a version stays that no profile uses.
	keepUnused = 30 * 24 * time.Hour
)

// testedSums are the checksums of the versions that this package was tested with. So nobody can
// change these programs later, not even on the official page.
var testedSums = map[string]string{
	"v2.8.0/portal-darwin-amd64":      "1c419d3cddc3cd38156dba25fe495365754c053bd1d1527615221101a6ad3824",
	"v2.8.0/portal-darwin-arm64":      "02c893c7fe629ca29e170d74ac83becd63d93c215b8efee267d87f651da130fa",
	"v2.8.0/portal-linux-amd64":       "96ecec1190da4460fd435f83f6eb319dc1d2dbba220fdc94f9289ca151bac15b",
	"v2.8.0/portal-linux-arm64":       "385cf1a33e5b910eee621bf60a9fa9dc0dc8e20f66245cff6664b64df1968c65",
	"v2.8.0/portal-windows-amd64.exe": "6ca198d0242181a4ed9fb3b132a43a601b34db7279a96c0f56fb35c19679e73e",
	"v2.8.0/portal-windows-arm64.exe": "95401e629733bce46b7cdeec61c5f0325820499e849524d19932e4cc95150b72",
	"v2.9.0/portal-darwin-amd64":      "50c443e4272b9819be998cecd16d254e091357d911387eb5ef8cea3d814dd3cf",
	"v2.9.0/portal-darwin-arm64":      "3ee9d30bf320207425eddfd751a56013baf70bca91f13a25ca441bda3b41f9e4",
	"v2.9.0/portal-linux-amd64":       "7d060aa07d55547616c7de01ec99e4076cd188ca6e374742180e9c1186c28a9b",
	"v2.9.0/portal-linux-arm64":       "8b41319fad9dcaa6ec175a69987c4ba6e14e22734337531c203a7c438e9f5769",
	"v2.9.0/portal-windows-amd64.exe": "f9b3300ebaafeb273411a213f985746a0dcdfb0ada792d1d5bb216a8378762e7",
	"v2.9.0/portal-windows-arm64.exe": "87ae7aa6da8fed16abe6aa4655fe6f6c88bb63bb47b2ff794fa2544e3857e561",
}

// releases is the official place of the Portal program and its place on this computer, which
// all profiles share: <dir>/<version>/<program>, and beside it its checksum.
type releases struct {
	release.Page
	list     string            // the same releases for programs
	sums     map[string]string // known checksums, by <version>/<program>
	dir      string
	patience time.Duration // for an update
}

func newReleases(configDir string) releases {
	dir := filepath.Join(stateDir(configDir), "program")
	if cache, err := os.UserCacheDir(); err == nil {
		dir = filepath.Join(cache, "webjjonku", "portal")
	}
	dir = filepath.Join(dir, runtime.GOOS+"-"+runtime.GOARCH) // different computers can share a home folder
	return releases{
		Page: release.Page{URL: officialReleases, Client: release.Client()}, list: officialList, sums: testedSums,
		dir: dir, patience: updateTimeout,
	}
}

// InstalledVersions returns the versions of the Portal program on this computer, newest first.
func InstalledVersions(configDir string) []string { return newReleases(configDir).installed() }

// ensure returns the wanted version, or the newest official one if none is wanted, and gets it
// if this computer does not have it. If that fails, an installed version still works: then
// problem says what went wrong.
func (r releases) ensure(ctx context.Context, wanted string, onDownload func(version string)) (version string, problem, err error) {
	installed, limit := r.installed(), downloadTimeout
	newest := ""
	if len(installed) > 0 {
		newest, limit = installed[0], r.patience
	}
	if version = wanted; version == "" {
		if version, problem = r.newest(ctx); problem != nil {
			version = cmp.Or(newest, testedVersion)
		}
	}
	defer func() { r.used(version) }()
	if slices.Contains(installed, version) {
		return version, problem, nil
	}
	if err = r.install(ctx, version, limit, onDownload); err == nil {
		return version, problem, nil
	}
	// A server can run a version that nobody published. Then the newest one is the best choice.
	// After another problem, one that is here is better than a second download.
	if wanted != "" && ctx.Err() == nil && (newest == "" || errors.Is(err, release.ErrNoFile)) {
		other, _ := r.newest(ctx)
		if other = cmp.Or(other, newest, testedVersion); other != wanted {
			if slices.Contains(installed, other) || r.install(ctx, other, limit, onDownload) == nil {
				return other, err, nil
			}
		}
	}
	if newest != "" {
		return newest, err, nil
	}
	return "", nil, err
}

// used marks a version, so that an update for another profile does not remove it.
func (r releases) used(version string) {
	if version != "" {
		now := time.Now()
		_ = os.Chtimes(r.program(version)+".sha256", now, now)
	}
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

// installed returns the versions on this computer that are complete and undamaged, newest first.
func (r releases) installed() []string {
	entries, _ := os.ReadDir(r.dir)
	versions := make([]string, 0, len(entries))
	for _, e := range entries {
		if fits(e.Name()) {
			versions = append(versions, e.Name())
		}
	}
	slices.SortFunc(versions, func(a, b string) int { return release.Compare(b, a) })
	return slices.DeleteFunc(versions, func(v string) bool {
		want, err := os.ReadFile(r.program(v) + ".sha256")
		return err != nil || len(want) == 0 || string(want) != release.Sum(r.program(v)) || !r.known(v, string(want))
	})
}

// known reports whether a checksum is the right one for a tested version. Nobody can know the
// checksum of a version that came later.
func (r releases) known(version, sum string) bool {
	want, tested := r.sums[version+"/"+asset()]
	return !tested || want == sum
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
	version, err = r.Latest(ctx)
	if err == nil && !fits(version) {
		return r.newestThatFits(ctx)
	}
	return version, err
}

// newestThatFits looks through all releases, when the latest one has another major version.
func (r releases) newestThatFits(ctx context.Context) (version string, err error) {
	var list bytes.Buffer
	var all []struct {
		Name       string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := r.Get(ctx, r.list, &list, maxListSize); err != nil {
		return "", err
	}
	if err := json.Unmarshal(list.Bytes(), &all); err != nil {
		return "", fmt.Errorf("read the list of releases: %w", err)
	}
	for _, one := range all {
		if fits(one.Name) && !one.Draft && !one.Prerelease && (version == "" || release.Compare(one.Name, version) > 0) {
			version = one.Name
		}
	}
	if version == "" {
		return "", fmt.Errorf("none of %d releases fits", len(all))
	}
	return version, nil
}

// install gets a version, compares it with its published checksum, and removes unused versions.
func (r releases) install(ctx context.Context, version string, limit time.Duration, onDownload func(version string)) (err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("download Portal %s for %s/%s: %w", version, runtime.GOOS, runtime.GOARCH, err)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	from := r.File(version, asset())
	var published strings.Builder
	if err := r.Get(ctx, from+".sha256", &published, 4<<10); err != nil {
		return err
	}
	want, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(published.String())), " ")
	if !r.known(version, want) {
		return fmt.Errorf("the published checksum %q is not the one of the version that WebJjonku was tested with", want)
	}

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
		err = r.Get(ctx, from, io.MultiWriter(tmp, sum), maxProgramSize)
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
	if err := os.Rename(tmp.Name(), program); err != nil && release.Sum(program) != want {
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
	if err != nil || release.Sum(name) != want {
		return nil
	}
	f, err := os.Open(name)
	if err != nil {
		return nil
	}
	return f
}

// removeOthers removes the versions that no profile has used for a while. One that still runs
// on Windows stays until next time.
func (r releases) removeOthers(version string) {
	entries, _ := os.ReadDir(r.dir)
	for _, e := range entries {
		if _, ok := release.Parse(e.Name()); !ok || e.Name() == version {
			continue
		}
		last, err := os.Stat(r.program(e.Name()) + ".sha256")
		if err != nil { // another Hub can write it now
			last, err = e.Info()
		}
		if err == nil && time.Since(last.ModTime()) > keepUnused {
			_ = os.RemoveAll(filepath.Join(r.dir, e.Name()))
		}
	}
}

// fits reports whether this package can use a version of the program.
func fits(v string) bool {
	n, ok := release.Parse(v)
	tested, _ := release.Parse(testedVersion)
	return ok && n[0] == tested[0] && release.Compare(v, oldestVersion) >= 0
}
