// Package updatetest is a page of releases on this computer, for tests of an update.
package updatetest

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"gosuda.org/webjjonku/internal/release"
)

// Page answers like the page of the releases on GitHub.
type Page struct {
	release.Page
	mu     sync.Mutex
	latest string
	files  map[string][]byte // by <version>/<file>
	asked  []string
	gate   chan struct{} // a download waits for it, if there is one
}

// New returns a page whose newest version is latest.
func New(t testing.TB, latest string) *Page {
	p := &Page{latest: latest, files: map[string][]byte{}}
	srv := httptest.NewServer(http.HandlerFunc(p.answer))
	t.Cleanup(srv.Close)
	p.Page = release.Page{URL: srv.URL, Client: srv.Client()}
	return p
}

func (p *Page) answer(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.asked = append(p.asked, r.Method+" "+r.URL.Path)
	latest, gate := p.latest, p.gate
	content, ok := p.files[strings.TrimPrefix(r.URL.Path, "/download/")]
	p.mu.Unlock()
	switch {
	case r.URL.Path == "/latest" && latest != "":
		http.Redirect(w, r, "/tag/"+latest, http.StatusFound)
	case ok:
		if gate != nil && !strings.HasSuffix(r.URL.Path, "SHA256SUMS") {
			select {
			case <-gate:
			case <-r.Context().Done():
			}
		}
		_, _ = w.Write(content)
	default:
		http.NotFound(w, r)
	}
}

// SetLatest changes the newest version. An empty one makes the page answer with an error.
func (p *Page) SetLatest(version string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.latest = version
}

// Hold lets every download wait until the test calls the result.
func (p *Page) Hold() (release func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gate = make(chan struct{})
	return sync.OnceFunc(func() { close(p.gate) })
}

// Asked returns the requests since the last call.
func (p *Page) Asked() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	asked := p.asked
	p.asked = nil
	return asked
}

// Put sets one file of a version.
func (p *Page) Put(version, name string, content []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.files[version+"/"+name] = content
}

// Archive is the name of the file that the release workflow makes for this computer, and
// Entry the name of the program in it.
func Archive(program, version string) string {
	ending := ".tar.gz"
	if runtime.GOOS == "windows" {
		ending = ".zip"
	}
	return fmt.Sprintf("%s-%s-%s-%s%s", program, version, runtime.GOOS, runtime.GOARCH, ending)
}

func Entry(program, version string) string {
	name := fmt.Sprintf("%s-%s-%s-%s/%s", program, version, runtime.GOOS, runtime.GOARCH, program)
	return name + ending()
}

func ending() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

// Publish adds a version of a program, with its checksum.
func (p *Page) Publish(t testing.TB, program, version string, content []byte) {
	t.Helper()
	p.PublishAs(t, program, version, Entry(program, version), content)
}

// PublishAs is Publish with another name for the file in the archive.
func (p *Page) PublishAs(t testing.TB, program, version, entry string, content []byte) {
	t.Helper()
	archive := Pack(t, entry, content)
	p.Put(version, Archive(program, version), archive)
	p.Put(version, "SHA256SUMS", fmt.Appendf(nil, "%064d  other.zip\n%x  %s\n", 0, sha256.Sum256(archive), Archive(program, version)))
}

// Pack makes an archive with one file, of the kind that this system uses.
func Pack(t testing.TB, name string, content []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	var errs []error
	if runtime.GOOS == "windows" {
		files := zip.NewWriter(&out)
		f, err := files.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.Write(content)
		errs = append(errs, err, files.Close())
	} else {
		plain := gzip.NewWriter(&out)
		files := tar.NewWriter(plain)
		errs = append(errs, files.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}))
		_, err := files.Write(content)
		errs = append(errs, err, files.Close(), plain.Close())
	}
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

const source = `package main

import (
	"fmt"
	"os"
)

var version string

func main() {
	if len(os.Args) > 1 && os.Args[1] == "wait" {
		fmt.Println("ready")
		_, _ = os.Stdin.Read(make([]byte, 1))
		return
	}
	fmt.Printf("program version %s (abc)\n", version)
}
`

var programs sync.Map // by version

// Program returns a small program that says a version, or waits for its input with the
// argument "wait".
func Program(t testing.TB, version string) []byte {
	t.Helper()
	build, _ := programs.LoadOrStore(version, sync.OnceValues(func() ([]byte, error) {
		dir, err := os.MkdirTemp("", "update-test-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
		file, out := filepath.Join(dir, "main.go"), filepath.Join(dir, "program"+ending())
		if err := os.WriteFile(file, []byte(source), 0o600); err != nil {
			return nil, err
		}
		cmd := exec.Command("go", "build", "-ldflags", "-s -w -X main.version="+version, "-o", out, file)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if said, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("%w: %s", err, said)
		}
		return os.ReadFile(out)
	}))
	program, err := build.(func() ([]byte, error))()
	if err != nil {
		t.Fatal(err)
	}
	return program
}

// Installed puts a program with a version into a new folder and returns its file.
func Installed(t testing.TB, version string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "my-webjjonku"+ending())
	if err := os.WriteFile(file, Program(t, version), 0o755); err != nil {
		t.Fatal(err)
	}
	return file
}

// Says returns the version that a program says.
func Says(t testing.TB, file string) string {
	t.Helper()
	out, err := exec.Command(file).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return strings.Fields(string(out))[2]
}

// Beside returns the names of the other files in the folder of a program.
func Beside(t testing.TB, file string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(file))
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	return slices.DeleteFunc(names, func(name string) bool { return name == filepath.Base(file) })
}
