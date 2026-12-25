// Package release reads the releases of a project on GitHub: its newest version, and the
// files of a version.
package release

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"slices"
)

// ErrNoFile means that nobody published a file, or that it is gone.
var ErrNoFile = errors.New("no such file")

// Page is the place of all releases of one project, such as https://github.com/gosuda/webjjonku/releases.
type Page struct {
	URL    string
	Client *http.Client
}

// Client returns an HTTP client that never leaves HTTPS.
func Client() *http.Client { return &http.Client{CheckRedirect: OnlyHTTPS} }

// OnlyHTTPS refuses a redirect to a place without encryption.
func OnlyHTTPS(req *http.Request, via []*http.Request) error {
	if req.URL.Scheme != "https" || len(via) >= 10 {
		return fmt.Errorf("refused to follow the redirect to %s", req.URL.Redacted())
	}
	return nil
}

// Latest returns the version to which the page "latest" leads. This page has no limit for the
// number of requests, unlike the API of GitHub.
func (p Page) Latest(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, p.URL+"/latest", nil)
	if err != nil {
		return "", err
	}
	stay := *p.Client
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
	if _, ok := Parse(version); !ok {
		return "", fmt.Errorf("%q is not a version", version)
	}
	return version, nil
}

// File returns the address of one file of a version.
func (p Page) File(version, name string) string { return p.URL + "/download/" + version + "/" + name }

// Get copies what an address answers, up to limit bytes.
func (p Page) Get(ctx context.Context, from string, to io.Writer, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, from, nil)
	if err != nil {
		return err
	}
	resp, err := p.Client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s answered %s", ErrNoFile, from, resp.Status)
	default:
		return fmt.Errorf("%s answered %s", from, resp.Status)
	}
	n, err := io.Copy(to, io.LimitReader(resp.Body, limit+1))
	if err == nil && n > limit {
		err = fmt.Errorf("%s is larger than %d bytes", from, limit)
	}
	return err
}

// Sum returns the SHA-256 checksum of a file, or "" if nobody can read it.
func Sum(name string) string {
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

// Parse reads a version such as v1.2.3. Anything else, also a test version, is not one.
func Parse(v string) (n [3]int, ok bool) {
	_, err := fmt.Sscanf(v, "v%d.%d.%d", &n[0], &n[1], &n[2])
	return n, err == nil && fmt.Sprintf("v%d.%d.%d", n[0], n[1], n[2]) == v
}

// Compare orders two versions.
func Compare(a, b string) int {
	x, _ := Parse(a)
	y, _ := Parse(b)
	return slices.Compare(x[:], y[:])
}
