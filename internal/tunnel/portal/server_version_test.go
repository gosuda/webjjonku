package portal

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/tunnel"
)

const ended = "8:34PM ERR ended error=\"the server restarts\"\n"

// runs is an answer of a Portal server about the version of its program.
func runs(version string) string {
	return fmt.Sprintf(`{"ok":true,"data":{"protocol_version":"10","release_version":%q,"namespaces":["local-tls-v1"],"tenant_certificate_issuance":true}}`, version)
}

// officially publishes the same program for some versions. The last one is the newest.
func (s *stage) officially(versions ...string) {
	program := s.site.programs["v2.9.0"]
	clear(s.site.programs)
	for _, v := range versions {
		s.site.programs[v] = program
		s.site.set(v)
	}
}

// connects returns the version of the program that connects next.
func (s *stage) connects() string {
	s.t.Helper()
	for {
		ev, _ := s.next(tunnel.StateConnecting)
		if version, ok := strings.CutSuffix(strings.TrimPrefix(ev.Summary, "portal "), " connects to "+relayOne); ok {
			return version
		}
	}
}

// A profile that names a Portal server uses the version of that server, also after the server
// changes it. A newer official version does not matter.
func TestANamedServerDecidesTheVersion(t *testing.T) {
	s := newStage(t, toRelayOne, map[string]part{relayOne: {Log: []string{isReady}, Errors: ended}})
	s.officially("v2.8.0", "v2.9.0", "v2.10.0")
	s.answer(runs("v2.8.0"))
	s.start()
	if got := s.connects(); got != "v2.8.0" {
		t.Fatalf("version %s connects, want the one of the server", got)
	}
	s.answer(runs("v2.9.0"))
	for range 3 { // an attempt can be on its way already
		if s.connects() == "v2.9.0" {
			return
		}
	}
	t.Error("the version does not follow the server")
}

func TestAVersionOfTheServerThatTheHubCannotUse(t *testing.T) {
	for name, version := range map[string]string{
		"before Local TLS": "v2.7.4", "with other options": "v3.0.0", "of a developer": "v2.9.0-dev", "unknown": "",
		"no version": "../../v2.9.0", "not published": "v2.9.5",
	} {
		s := newStage(t, toRelayOne, nil)
		s.officially("v2.8.0", "v2.9.0", "v2.10.0")
		s.answer(runs(version))
		at := attempts{pause: s.firstPause}
		if err := s.ensureProgram(t.Context(), &at); err != nil || at.version != "v2.10.0" {
			t.Errorf("%s: version %q, error %v, want the newest official one", name, at.version, err)
		}
	}
}

// The server can move to such a version later. The one that it had is no better than the others then.
func TestAServerThatMovesToAVersionThatNobodyPublished(t *testing.T) {
	s := newStage(t, toRelayOne, nil)
	s.officially("v2.8.0", "v2.9.0", "v2.10.0")
	at := attempts{pause: s.firstPause}
	for _, step := range []struct{ server, want string }{{"v2.8.0", "v2.8.0"}, {"v2.10.5", "v2.10.0"}} {
		s.answer(runs(step.server))
		if err := s.ensureProgram(t.Context(), &at); err != nil || at.version != step.want {
			t.Errorf("the server runs %s: version %q, error %v, want %s", step.server, at.version, err, step.want)
		}
	}
}

// A server that does not answer now gives no reason to change the version.
func TestAServerThatDoesNotAnswerChangesNothing(t *testing.T) {
	s := newStage(t, toRelayOne, nil)
	s.officially("v2.8.0", "v2.10.0")
	s.answer(runs("v2.8.0"))
	at := attempts{pause: s.firstPause}
	for _, answer := range []string{runs("v2.8.0"), "", `{"ok":false}`} {
		s.answer(answer)
		again := attempts{pause: s.firstPause} // of a Hub that starts again
		for _, now := range []*attempts{&at, &again} {
			if err := s.ensureProgram(t.Context(), now); err != nil || now.version != "v2.8.0" {
				t.Errorf("answer %q: version %q, error %v", answer, now.version, err)
			}
		}
	}
	if want := []string{"v2.8.0"}; !slices.Equal(s.site.downloads, want) {
		t.Errorf("downloads %v, want %v", s.site.downloads, want)
	}
}

// All profiles share the programs, and their servers can have different versions.
func TestProfilesWithDifferentVersionsDoNotDisturbEachOther(t *testing.T) {
	named := newStage(t, toRelayOne, nil)
	named.officially("v2.8.0", "v2.10.0")
	named.answer(runs("v2.8.0"))
	free := newStage(t, func(*config.PortalTunnelConfig) {}, nil)
	free.releases = named.releases
	for range 2 {
		for s, want := range map[*stage]string{named: "v2.8.0", free: "v2.10.0"} {
			at := attempts{pause: s.firstPause}
			if err := s.ensureProgram(t.Context(), &at); err != nil || at.version != want {
				t.Errorf("version %q, error %v, want %s", at.version, err, want)
			}
		}
	}
	if len(named.site.downloads) != 2 {
		t.Errorf("downloads %v, want each version once", named.site.downloads)
	}

	// Nobody has used this one for a long time.
	old := time.Now().Add(-60 * 24 * time.Hour)
	if err := errors.Join(filepath.WalkDir(filepath.Join(named.releases.dir, "v2.8.0"), func(name string, _ os.DirEntry, err error) error {
		return errors.Join(err, os.Chtimes(name, old, old))
	})); err != nil {
		t.Fatal(err)
	}
	free.officially("v2.9.0", "v2.11.0")
	free.releases = free.site.releases(named.releases.dir)
	at := attempts{pause: free.firstPause}
	if err := free.ensureProgram(t.Context(), &at); err != nil || at.version != "v2.11.0" {
		t.Fatal(at.version, err)
	}
	entries, _ := os.ReadDir(named.releases.dir)
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if want := []string{"v2.10.0", "v2.11.0"}; !slices.Equal(left, want) {
		t.Errorf("on this computer: %v, want %v", left, want)
	}
}

// answer sets what each Portal server says about itself. An empty text means that none answers.
func (s *stage) answer(text string) {
	if s.says.Swap(&text) != nil {
		return
	}
	s.connectServers(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if text := *s.says.Load(); text != "" && r.URL.Path == "/sdk/domain" {
			fmt.Fprint(w, text)
			return
		}
		http.NotFound(w, r)
	}))
}

// A published version can have a problem now. With a version that works, that is a reason to
// wait, and not to take one that the server does not run.
func TestAProblemWithTheVersionOfTheServer(t *testing.T) {
	programs := map[string]string{"v2.8.0": "eight", "v2.9.0": "nine", "v2.10.0": "ten"}
	for name, c := range map[string]struct {
		installed, server, want string
		downloads               []string
	}{
		"another version works":             {"v2.8.0", "v2.9.0", "v2.8.0", []string{"v2.9.0"}},
		"another version works, the newest": {"v2.8.0", "v2.10.0", "v2.8.0", []string{"v2.10.0"}},
		"no version is here":                {"", "v2.9.0", "v2.10.0", []string{"v2.9.0", "v2.10.0"}},
		"no version is here, the newest":    {"", "v2.10.0", "", []string{"v2.10.0"}},
	} {
		s := newSite(t, "v2.8.0", programs)
		r := s.releases(t.TempDir())
		if c.installed != "" {
			r.mustEnsure(t, c.installed, programs[c.installed])
		}
		s.set("v2.10.0")
		s.downloads = nil
		s.checksums[c.server] = strings.Repeat("0", 64)
		version, problem, err := r.ensure(t.Context(), c.server, quietly)
		if version != c.want || (err != nil) != (c.want == "") || !strings.Contains(fmt.Sprint(problem, err), "download Portal "+c.server) {
			t.Errorf("%s: version %q, problem %v, error %v, want %q", name, version, problem, err, c.want)
		}
		if !slices.Equal(s.downloads, c.downloads) {
			t.Errorf("%s: downloads %v, want %v", name, s.downloads, c.downloads)
		}
	}
}

// Without a version here, the Hub tries one other version, and then waits before it tries again.
func TestOneOtherVersionIsTriedAtATime(t *testing.T) {
	s := newSite(t, "v2.10.0", map[string]string{"v2.8.0": "eight", "v2.9.0": "nine", "v2.10.0": "ten"})
	for version := range s.programs {
		s.checksums[version] = strings.Repeat("0", 64)
	}
	official, asked := s.Config.Handler, 0
	s.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/latest" {
			if asked++; asked%2 == 0 && asked < 9 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		official.ServeHTTP(w, r)
	})
	version, _, err := s.releases(t.TempDir()).ensure(t.Context(), "v2.8.0", quietly)
	if want := []string{"v2.8.0", "v2.10.0"}; err == nil || !slices.Equal(s.downloads, want) {
		t.Errorf("version %q, error %v, downloads %v, want %v", version, err, s.downloads, want)
	}
}
