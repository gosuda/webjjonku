// Package update replaces a WebJjonku program with the newest official version.
package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/gofrs/flock"

	"gosuda.org/webjjonku/internal/platform"
	"gosuda.org/webjjonku/internal/release"
	"gosuda.org/webjjonku/internal/sharedfile"
)

// The two programs of a release.
const (
	CLI   = "webjjonku"
	Panel = "webjjonku-gui"
)

const (
	officialReleases = "https://github.com/gosuda/webjjonku/releases"

	checkTimeout   = 15 * time.Second
	installTimeout = 20 * time.Minute // for about 30 MB on a slow connection
	tryTimeout     = 30 * time.Second // a virus scanner can delay the first start
	maxListSize    = 1 << 20
	maxProgramSize = 256 << 20
)

var (
	// ErrByHand means that this program cannot replace itself here.
	ErrByHand = errors.New("this program cannot replace itself on this system")
	// ErrNoFile means that a release has no file for this program and system.
	ErrNoFile = errors.New("the release has no file for this program on this system")
	// ErrFolder means that the person who runs this program cannot change its folder.
	ErrFolder = errors.New("this user cannot change the folder of the program")
	// ErrBusy means that another process updates the same program.
	ErrBusy = errors.New("another update of this program runs now")
)

// Updater looks for a newer version of one program and installs it.
type Updater struct {
	release.Page
	Program string // CLI or Panel
	Version string // of the program that runs
	Path    string // its file; empty selects the file of this process
}

// Found is the answer of a check.
type Found struct {
	Latest string // the newest official version, such as v1.2.3
	Newer  bool   // it came after the version of this program
	File   bool   // it has a file for this program and system, if it is newer
}

// New returns the updater for the program that runs.
func New(program, version string) Updater {
	return Updater{Page: release.Page{URL: officialReleases, Client: release.Client()}, Program: program, Version: version}
}

// About returns the page that describes a version, or all of them.
func (u Updater) About(version string) string {
	if version == "" {
		return u.URL
	}
	return u.URL + "/tag/" + version
}

// Known reports whether a program knows which version it is. A build from a folder without
// the history of the project does not.
func Known(version string) bool {
	number, _, ok := parse(version)
	return ok && number != "v0.0.0"
}

// Newer reports whether an official version came after the version of a program. It is false
// for a program that does not know its version.
func Newer(latest, version string) bool {
	_, official := release.Parse(latest)
	return official && Older(version, latest)
}

// Older reports whether one program came before another one. It is false if one of them does
// not know its version, and for two builds that came before the same version.
func Older(version, than string) bool {
	a, before, _ := parse(version)
	b, alsoBefore, _ := parse(than)
	order := release.Compare(a, b)
	return Known(version) && Known(than) && (order < 0 || order == 0 && before && !alsoBefore)
}

// parse splits a version such as 1.2.3-0.20260102030405-abcdef+dirty into v1.2.3 and
// whether it came before that version.
func parse(version string) (number string, before, ok bool) {
	version, _, _ = strings.Cut("v"+strings.TrimPrefix(version, "v"), "+")
	number, _, before = strings.Cut(version, "-")
	_, ok = release.Parse(number)
	return number, before, ok
}

// Check asks the official project for its newest version.
func (u Updater) Check(ctx context.Context) (found Found, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("look for the newest version: %w", err)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if found.Latest, err = u.Latest(ctx); err != nil {
		return found, err
	}
	if found.Newer = Newer(found.Latest, u.Version); !found.Newer {
		return found, nil
	}
	// An older release has fewer programs, and a new one gets its files after its page.
	_, err = u.sum(ctx, found.Latest)
	if errors.Is(err, ErrNoFile) {
		return found, nil
	}
	found.File = err == nil
	return found, err
}

// Install puts a version in the place of this program and returns its file. A program that
// runs continues with its old version until its next start.
func (u Updater) Install(ctx context.Context, version string) (file string, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("install %s %s: %w", u.Program, version, err)
		}
	}()
	if u.ByHand() {
		return "", fmt.Errorf("%w: get it from %s", ErrByHand, u.About(version))
	}
	if file, err = u.file(); err != nil {
		return "", err
	}
	done, err := alone(file)
	if err != nil {
		return "", err
	}
	defer done()
	clean(file)
	// The new file is beside the old one, so that it can take its place in one step.
	dir, name := beside(file)
	fresh, err := create(dir, name+"*.new"+ending())
	if err != nil {
		return "", err
	}
	defer os.Remove(fresh.Name())
	defer fresh.Close()

	ctx, cancel := context.WithTimeout(ctx, installTimeout)
	defer cancel()
	if err := u.download(ctx, version, fresh); err != nil {
		return "", err
	}
	if err := errors.Join(fresh.Sync(), fresh.Close(), os.Chmod(fresh.Name(), 0o755)); err != nil {
		return "", err
	}
	if err := try(ctx, fresh.Name(), version); err != nil {
		return "", err
	}
	return file, replace(file, fresh.Name())
}

// Clean removes what earlier updates left: an old program that still ran, or the files of an
// update that was stopped.
func (u Updater) Clean() {
	file, err := u.file()
	if err != nil || len(leftovers(file)) == 0 {
		return
	}
	if done, err := alone(file); err == nil {
		defer done()
		clean(file)
	}
}

func clean(file string) {
	for _, left := range leftovers(file) {
		_ = os.Remove(left)
	}
}

func leftovers(file string) (files []string) {
	dir, prefix := beside(file)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if name := e.Name(); strings.HasPrefix(name, prefix) && strings.Contains(name, ".new") || isOld(filepath.Base(file), name) {
			files = append(files, filepath.Join(dir, name))
		}
	}
	return files
}

// beside returns the folder of a program, and how the names of the files for its update start.
func beside(file string) (dir, prefix string) {
	return filepath.Dir(file), "." + filepath.Base(file) + "."
}

// create makes a new file in the folder of a program. Without the right to do this, a
// download would be for nothing.
func create(dir, pattern string) (*os.File, error) {
	f, err := os.CreateTemp(dir, pattern)
	if errors.Is(err, os.ErrPermission) {
		err = fmt.Errorf("%w: %s", ErrFolder, dir)
	}
	return f, err
}

// alone lets one process at a time update a program.
func alone(file string) (done func(), err error) {
	dir, prefix := beside(file)
	name := filepath.Join(dir, prefix+"lock")
	lock := flock.New(name, flock.SetPermissions(0o644)) // another user can come after root
	held, err := lock.TryLock()
	if errors.Is(err, os.ErrPermission) || sharedfile.Busy(err) {
		// Windows can refuse the file also while another process removes it.
		probe, err := create(dir, prefix+"*.new")
		if err != nil {
			return nil, err
		}
		_ = probe.Close()
		_ = os.Remove(probe.Name())
		return nil, ErrBusy
	}
	if err != nil {
		return nil, err
	}
	// The process before this one can have removed the file after this one opened it. Then the
	// name is free for the next process, and this lock stops nobody.
	if !held || !same(lock, name) {
		_ = lock.Unlock()
		return nil, ErrBusy
	}
	return func() {
		removed := os.Remove(name) == nil
		_ = lock.Unlock()
		if !removed { // Windows keeps a file that somebody has open
			_ = os.Remove(name)
		}
	}, nil
}

// same reports whether a lock still is the file with a name.
func same(lock *flock.Flock, name string) bool {
	mine, err := lock.Stat()
	if err != nil {
		return false
	}
	now, err := os.Stat(name)
	return err == nil && os.SameFile(mine, now)
}

// ByHand reports whether only the person can install a new version. On a Mac the control
// panel is a signed folder, and not one file.
func (u Updater) ByHand() bool { return u.Program == Panel && runtime.GOOS == "darwin" }

// file returns the file of the program, and not a link to it.
func (u Updater) file() (string, error) {
	file := u.Path
	if file == "" {
		var err error
		if file, err = os.Executable(); err != nil {
			return "", err
		}
	}
	return filepath.EvalSymlinks(file)
}

func ending() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// folder is the name of the folder in the archive of a version, and archive the file that
// contains it.
func (u Updater) folder(version string) string {
	return fmt.Sprintf("%s-%s-%s-%s", u.Program, version, runtime.GOOS, runtime.GOARCH)
}

func (u Updater) archive(version string) string {
	if runtime.GOOS == "windows" {
		return u.folder(version) + ".zip"
	}
	return u.folder(version) + ".tar.gz"
}

// sum returns the published checksum of the archive.
func (u Updater) sum(ctx context.Context, version string) (string, error) {
	var list bytes.Buffer
	if err := u.Get(ctx, u.File(version, "SHA256SUMS"), &list, maxListSize); err != nil {
		return "", err
	}
	for line := range strings.Lines(list.String()) {
		// The second column starts with a star for a file that was read as binary.
		if f := strings.Fields(line); len(f) == 2 && strings.TrimPrefix(f[1], "*") == u.archive(version) {
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrNoFile, u.archive(version))
}

// download writes the program of a version, after it compared the archive with its checksum.
func (u Updater) download(ctx context.Context, version string, to *os.File) error {
	want, err := u.sum(ctx, version)
	if err != nil {
		return err
	}
	archive, err := os.CreateTemp(filepath.Dir(to.Name()), filepath.Base(to.Name())+".*.archive")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	if err := u.Get(ctx, u.File(version, u.archive(version)), archive, maxProgramSize); err != nil {
		return err
	}
	if got := release.Sum(archive.Name()); got != want {
		return fmt.Errorf("the file has the checksum %s, but the published checksum is %s", cmp.Or(got, "(none)"), want)
	}
	program, err := open(archive, u.folder(version)+"/"+u.Program+ending())
	if err != nil {
		return fmt.Errorf("read %s: %w", u.archive(version), err)
	}
	n, err := io.Copy(to, io.LimitReader(program, maxProgramSize+1))
	if err == nil && n > maxProgramSize {
		err = fmt.Errorf("the program is larger than %d bytes", maxProgramSize)
	}
	return err
}

// open finds one file in an archive.
func open(archive *os.File, name string) (io.Reader, error) {
	info, err := archive.Stat()
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "windows" {
		files, err := zip.NewReader(archive, info.Size())
		if err != nil {
			return nil, err
		}
		return files.Open(name)
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	plain, err := gzip.NewReader(archive)
	if err != nil {
		return nil, err
	}
	for files := tar.NewReader(plain); ; {
		h, err := files.Next()
		if err == io.EOF {
			return nil, fmt.Errorf("%s: %w", name, os.ErrNotExist)
		}
		if err != nil {
			return nil, err
		}
		if h.Name == name && h.Typeflag == tar.TypeReg {
			return files, nil
		}
	}
}

// try starts the new program once. It must work on this computer and be the right version.
func try(ctx context.Context, file, version string) error {
	ctx, cancel := context.WithTimeout(ctx, tryTimeout)
	defer cancel()
	var out []byte
	var err error
	// A process that this one starts at the same moment, such as Git, has the open files until it
	// really runs. Until then, a Unix system does not start a file that this one just wrote.
	for pause := time.Millisecond; pause < 2*time.Second; pause *= 2 {
		cmd := exec.CommandContext(ctx, file, "--version")
		platform.HideConsole(cmd)
		if out, err = cmd.CombinedOutput(); !errors.Is(err, syscall.ETXTBSY) {
			break
		}
		time.Sleep(pause)
	}
	if err != nil {
		return fmt.Errorf("the new program does not start: %w: %s", err, bytes.TrimSpace(out))
	}
	for word := range strings.FieldsSeq(string(out)) {
		if strings.TrimPrefix(word, "v") == strings.TrimPrefix(version, "v") {
			return nil
		}
	}
	return fmt.Errorf("the new program is not %s: %s", version, bytes.TrimSpace(out))
}
