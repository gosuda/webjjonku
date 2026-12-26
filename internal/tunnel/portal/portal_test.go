package portal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/tunnel"
)

// This test program also plays the official program: the tests publish it on a site of their
// own, and the provider downloads and starts it like the real one.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "expose":
			playExpose(os.Args[2:])
		case "list":
			fmt.Print("RELAY                 VERSION\nhttps://one.example   v2.9.0\nhttps://two.example   unknown\n")
			return
		}
	}
	os.Exit(m.Run())
}

// part is what the official program does with one relay.
type part struct {
	Log    []string // lines for its output
	Errors string   // for its error output, after which it ends
	Deaf   bool     // it does not end when its input closes
}

// seen is what one start of the program looked like from its side.
type seen struct {
	Args   []string
	Env    []string
	Answer string // of the Hub
	Ended  bool   // because its input closed
}

func playExpose(args []string) {
	flags := flag.NewFlagSet("expose", flag.ExitOnError)
	flags.String("log-format", "", "")
	flags.Bool("exit-on-stdin-eof", false, "")
	flags.Bool("discovery", true, "")
	flags.Bool("tls-require-local", false, "")
	flags.Bool("tls-auto", false, "")
	flags.Bool("ban-mitm", false, "")
	flags.Bool("hide", false, "")
	for _, name := range []string{"name", "tls-cert", "tls-key", "tls-state-dir", "tls-monitor-state-dir", "tls-monitor-dns-resolver", "tls-monitor-baseline"} {
		flags.String(name, "", "")
	}
	relay, identity := flags.String("relays", "", ""), flags.String("identity-path", "", "")
	_ = flags.Parse(args)
	dir := filepath.Dir(*identity)
	parts := map[string]part{}
	data, err := os.ReadFile(filepath.Join(dir, "parts.json"))
	if err == nil {
		err = json.Unmarshal(data, &parts)
	}
	if err != nil {
		log.Fatal(err)
	}
	me, now := parts[*relay], seen{Args: args, Env: os.Environ()}
	write := func() {
		line, _ := json.Marshal(now)
		f, err := os.OpenFile(filepath.Join(dir, "seen.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			_, err = f.Write(append(line, '\n'))
			_ = f.Close()
		}
		if err != nil {
			log.Fatal(err)
		}
	}
	if resp, err := http.Get(flags.Arg(0) + "/mcp"); err == nil {
		answer, _ := io.ReadAll(resp.Body)
		now.Answer = string(answer)
	}
	write()
	for _, line := range me.Log {
		fmt.Println(line)
	}
	if me.Errors != "" {
		fmt.Fprint(os.Stderr, me.Errors)
		os.Exit(1)
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	if me.Deaf {
		select {}
	}
	now.Ended = true
	write()
	os.Exit(0)
}

var publish = sync.OnceValues(func() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(self)
	return string(data), err
})

// stage is a provider with a stand-in for the official program.
type stage struct {
	*provider
	t      *testing.T
	events chan tunnel.Event
	site   *site
	says   atomic.Pointer[string] // see answer
}

func newStage(t *testing.T, change func(*config.PortalTunnelConfig), parts map[string]part) *stage {
	t.Helper()
	program, err := publish()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Tunnel.Provider = config.TunnelProviderPortal
	if change != nil {
		change(&cfg.Tunnel.Portal)
	}
	s := &stage{t: t, events: make(chan tunnel.Event, 1000), site: newSite(t, "v2.9.0", map[string]string{"v2.9.0": program})}
	made, err := New(tunnel.Options{
		ConfigDir: t.TempDir(), Profile: "default", Config: cfg,
		ServeListener: func(ln net.Listener) error {
			return http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, "hello %s, you want %s", r.RemoteAddr, r.URL.Path)
			}))
		},
		OnEvent: func(ev tunnel.Event) { s.events <- ev },
	})
	if err != nil {
		t.Fatal(err)
	}
	s.provider = made.(*provider)
	s.releases = s.site.releases(t.TempDir())
	s.firstPause = 5 * time.Millisecond
	s.answer("") // no test asks a real server
	data, err := json.Marshal(parts)
	if err := errors.Join(err, os.MkdirAll(s.portalDir, 0o700), os.WriteFile(filepath.Join(s.portalDir, "parts.json"), data, 0o600)); err != nil {
		t.Fatal(err)
	}
	return s
}

// start runs the provider. The returned function stops it and waits for its end.
func (s *stage) start() (stop func()) {
	ctx, cancel := context.WithCancel(s.t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	stop = sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				s.t.Errorf("Run: %v", err)
			}
		case <-time.After(30 * time.Second):
			s.t.Error("Run does not end")
		}
	})
	s.t.Cleanup(stop)
	return stop
}

// next returns the next event with a state, and the states before it.
func (s *stage) next(state tunnel.State) (tunnel.Event, []tunnel.State) {
	s.t.Helper()
	var before []tunnel.State
	for {
		select {
		case ev := <-s.events:
			if ev.State == state {
				return ev, before
			}
			before = append(before, ev.State)
		case <-time.After(30 * time.Second):
			s.t.Fatalf("no event %q after %v", state, before)
		}
	}
}

func (s *stage) seen() (all []seen) {
	s.t.Helper()
	data, _ := os.ReadFile(filepath.Join(s.portalDir, "seen.jsonl"))
	for line := range bytes.Lines(data) {
		var one seen
		if err := json.Unmarshal(line, &one); err != nil {
			s.t.Fatal(err)
		}
		all = append(all, one)
	}
	return all
}

const (
	relayOne  = "https://one.example"
	isReady   = `{"level":"info","event":"relay_status","relay_url":"https://one.example","state":"ready","public_url":"https://box.0a.one.example/"}`
	isWaiting = `{"level":"info","event":"relay_status","state":"connecting","public_url":"","approval":"pending"}`
	isAgain   = `{"level":"info","event":"relay_status","state":"connecting","public_url":""}`
	hasFailed = `{"level":"warn","event":"relay_status","state":"failed","public_url":"","failure":"terminal","message":"relay failed"}`
)

func toRelayOne(c *config.PortalTunnelConfig) { c.RelayURL = relayOne }

// keyless is the option as config.json has it.
func keyless(c *config.PortalTunnelConfig) {
	_ = json.Unmarshal([]byte(`{"relayUrl":"`+relayOne+`","keyless":true}`), c)
}

func TestPortalIsDownloadedStartedAndStopped(t *testing.T) {
	t.Setenv("IDENTITY_JSON", "of another program")
	t.Setenv("WEBJJONKU_KEY", "a key that the relay must not get")
	t.Setenv("https_proxy", "http://proxy.example")
	s := newStage(t, toRelayOne, map[string]part{relayOne: {Log: []string{"no record", isWaiting, isReady}}})
	stop := s.start()

	if _, before := s.next(tunnel.StateDownloading); !slices.Equal(before, []tunnel.State{tunnel.StateConnecting}) {
		t.Errorf("before the download: %v", before)
	}
	if ev, _ := s.next(tunnel.StatePendingApproval); ev.RelayURL != relayOne {
		t.Errorf("it waits for %+v", ev)
	}
	ev, _ := s.next(tunnel.StateReady)
	if ev.PublicURL != "https://box.0a.one.example" || ev.RelayURL != relayOne || ev.Provider != "portal" || ev.Time.IsZero() {
		t.Errorf("ready: %+v", ev)
	}
	stop()

	all := s.seen()
	if len(all) != 2 || !all[1].Ended {
		t.Fatalf("the program did not end by itself: %+v", all)
	}
	if all[0].Answer != "hello portal, you want /mcp" {
		t.Errorf("the Hub answers %q", all[0].Answer)
	}
	env := strings.Join(all[0].Env, "\n")
	if strings.Contains(env, "IDENTITY_JSON") || strings.Contains(env, "WEBJJONKU") || !strings.Contains(strings.ToLower(env), "https_proxy=http://proxy.example") || !strings.Contains(env, "NO_COLOR=1") {
		t.Errorf("variables of the program:\n%s", env)
	}

	s.start() // the same version is not downloaded again
	if _, before := s.next(tunnel.StateReady); slices.Contains(before, tunnel.StateDownloading) || len(s.site.downloads) != 1 {
		t.Errorf("downloads %v, states %v", s.site.downloads, before)
	}
}

func TestAProgramThatDoesNotListenIsStopped(t *testing.T) {
	s := newStage(t, toRelayOne, map[string]part{relayOne: {Log: []string{isReady}, Deaf: true}})
	s.endGrace = 300 * time.Millisecond
	stop := s.start()
	s.next(tunnel.StateReady)
	begin := time.Now()
	stop()
	if took := time.Since(begin); took < s.endGrace || took > 20*time.Second {
		t.Errorf("it ended after %v", took)
	}
	if err := os.RemoveAll(s.releases.dir); err != nil { // Windows keeps the file of a running program
		t.Error(err)
	}
}

func TestTheReasonOfALostConnection(t *testing.T) {
	const refused = "invalid local tenant certificate: x509: certificate is valid for a, not b"
	for name, c := range map[string]struct {
		part
		want string
	}{
		"relay": {part{
			Log:    []string{`{"level":"error","error":"` + refused + `","message":"relay operation failed permanently; closing listener"}`, hasFailed},
			Errors: "8:35PM ERR portal tunnel exited with error error=\"every relay failed: relay https://one.example: " + refused + "\"\n",
		}, refused},
		"option": {part{Errors: "USAGE\n  portal expose\n8:34PM ERR portal tunnel exited with error error=\"certificate monitor DNS resolver must be an IP:port\"\n"},
			"certificate monitor DNS resolver must be an IP:port"},
		"name": {part{Errors: "9:01AM ERR portal tunnel exited with error error=\"every relay failed: relay https://one.example: hostname_conflict: hostname conflict\"\n"},
			"the name is taken at https://one.example; choose another name for the Portal address"},
		"one word": {part{Errors: "8:34PM ERR portal tunnel exited with error error=EOF\n"}, "EOF"},
		"crash": {part{Log: []string{isReady, isAgain, `{"level":"error","error":"no more attempts","message":"closing listener"}`}, Errors: "panic: oh\n"},
			"no more attempts"},
		"silence": {part{Errors: "\n"}, "the Portal program ended (exit status 1)"},
	} {
		s := newStage(t, toRelayOne, map[string]part{relayOne: c.part})
		stop := s.start()
		ev, before := s.next(tunnel.StateDisconnected)
		stop()
		if ev.Err == nil || ev.Err.Error() != c.want || ev.RelayURL != relayOne {
			t.Errorf("%s: %+v, want %q", name, ev, c.want)
		}
		if slices.Contains(before, tunnel.StateFailed) || slices.Contains(before, tunnel.StateWarning) {
			t.Errorf("%s: the reason appears twice: %v", name, before)
		}
	}
}

// A problem during the start is a warning at once, because the program tries for a long time.
func TestProblemsBecomeWarnings(t *testing.T) {
	baseline := `{"level":"warn","hostname":"box","error":"CAA baseline is unconfigured","message":"certificate monitor: CAA baseline unavailable or unconfigured"}`
	key := `{"level":"warn","hostname":"box","message":"certificate monitor: unrecognized public key observed"}`
	slow := `{"level":"warn","error":"connection refused","message":"operation failed; retrying"}`
	log := []string{
		`{"level":"warn","error":"listener hostname is unavailable","message":"tls passthrough self-probe failed"}`,
		slow, slow, baseline, isReady, slow, key, isAgain, slow, isReady,
	}
	for file, want := range map[string][]string{
		"": {"operation failed; retrying: connection refused", "certificate monitor: unrecognized public key observed (box)",
			"operation failed; retrying: connection refused"},
		"/rules.json": {"operation failed; retrying: connection refused",
			"certificate monitor: CAA baseline unavailable or unconfigured (box): CAA baseline is unconfigured",
			"certificate monitor: unrecognized public key observed (box)", "operation failed; retrying: connection refused"},
	} {
		s := newStage(t, func(c *config.PortalTunnelConfig) { c.RelayURL, c.Monitor.BaselineFile = relayOne, file }, nil)
		s.follow(strings.NewReader(strings.Join(log, "\n")), relayOne)
		close(s.events)
		var got []string
		var others []tunnel.State
		for ev := range s.events {
			if ev.State == tunnel.StateWarning {
				got = append(got, ev.Summary)
			} else {
				others = append(others, ev.State)
			}
		}
		if want := []tunnel.State{tunnel.StateReady, tunnel.StateConnecting, tunnel.StateReady}; !slices.Equal(others, want) {
			t.Errorf("states %v, want %v", others, want)
		}
		if !slices.Equal(got, want) {
			t.Errorf("baseline file %q: warnings\n%s\nwant\n%s", file, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// These problems of a connection that works concern everybody who uses it.
func TestAConnectionThatWorksCanGiveAWarning(t *testing.T) {
	renewal := `{"level":"warn","error":"the order is refused","hostname":"box","message":"tenant certificate issuance or renewal failed; retaining current TLS material"}`
	own := `{"level":"warn","error":"certificate has expired","message":"tenant certificate check failed; keeping the pinned chain"}`
	renewed := `{"level":"info","message":"tenant certificate renewed; presenting the new chain"}`
	stranger := `{"level":"warn","hostname":"box","spki_sha256":"%s","message":"certificate monitor: unrecognized public key observed"}`
	a, b := fmt.Sprintf(stranger, "11"), fmt.Sprintf(stranger, "22")
	offline := `{"level":"warn","hostname":"box","error":"read udp 10.0.0.5:%d->1.1.1.1:53: i/o timeout","message":"certificate monitor: CAA observation unavailable"}`
	decrypted := `{"level":"warn","reason":"exporter_mismatch","message":"tls termination suspected by self-probe"}`
	s := newStage(t, toRelayOne, nil)
	s.follow(strings.NewReader(strings.Join([]string{isReady, renewal, renewal, decrypted, a, b, a, b, fmt.Sprintf(offline, 53412), fmt.Sprintf(offline, 6100), isAgain, isReady, renewed, own, decrypted}, "\n")), relayOne)
	close(s.events)
	var got []string
	for ev := range s.events {
		if ev.State == tunnel.StateWarning {
			got = append(got, ev.Summary)
		}
	}
	want := []string{"tenant certificate issuance or renewal failed; retaining current TLS material (box): the order is refused",
		"tls termination suspected by self-probe",
		"certificate monitor: unrecognized public key observed (box, key 11)",
		"certificate monitor: unrecognized public key observed (box, key 22)",
		"certificate monitor: CAA observation unavailable (box): read udp 10.0.0.5:53412->1.1.1.1:53: i/o timeout",
		"tenant certificate check failed; keeping the pinned chain: certificate has expired",
		"tls termination suspected by self-probe"}
	if !slices.Equal(got, want) {
		t.Errorf("warnings\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The connection still exists after its certificate has expired, but no app can use it.
func TestAConnectionWithoutAnAddressDoesNotWork(t *testing.T) {
	for name, sign := range map[string]string{
		"with a short address": `{"level":"info","event":"relay_status","state":"ready","public_url":"","alias_url":"https://box.one.example"}`,
		"without one":          `{"level":"warn","error":"listener hostname is unavailable","message":"tls passthrough self-probe failed"}`,
	} {
		s := newStage(t, toRelayOne, nil)
		s.follow(strings.NewReader(strings.Join([]string{isReady, sign, sign, isReady}, "\n")), relayOne)
		close(s.events)
		var got []tunnel.State
		for ev := range s.events {
			got = append(got, ev.State)
		}
		if want := []tunnel.State{tunnel.StateReady, tunnel.StateConnecting, tunnel.StateReady}; !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}

// A Hub that stops while it looks for a new version does not start the old one.
func TestAStoppedHubStartsNothing(t *testing.T) {
	s := newStage(t, toRelayOne, nil)
	at := attempts{pause: s.firstPause}
	if err := s.ensureProgram(t.Context(), &at); err != nil {
		t.Fatal(err)
	}
	at.check = time.Time{}
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if err := s.ensureProgram(ctx, &at); !errors.Is(err, context.Canceled) {
		t.Errorf("error %v", err)
	}
}

// The owner of a relay can put a computer out later. The program then tries for a long time.
func TestARelayThatPutsThisComputerOut(t *testing.T) {
	out := `{"level":"%s","event":"relay_status","state":"connecting","public_url":"","approval":"refused","message":"%s"}`
	s := newStage(t, toRelayOne, nil)
	s.follow(strings.NewReader(strings.Join([]string{isReady, fmt.Sprintf(out, "info", "relay reconnecting"), fmt.Sprintf(out, "warn", "refused by relay"), isReady}, "\n")), relayOne)
	ev, _ := s.next(tunnel.StateDisconnected)
	if ev.Err == nil || ev.Err.Error() != "the owner of "+relayOne+" does not allow this computer" {
		t.Errorf("%+v", ev)
	}
	if _, before := s.next(tunnel.StateReady); len(before) != 0 {
		t.Errorf("then also %v", before)
	}
}

// A relay can register this computer and then refuse the certificate. The lines are from the
// official program with public relays. Without a clear word, a person waits for nothing.
func TestARelayThatGivesNoCertificate(t *testing.T) {
	const (
		host       = "box.0a.one.example"
		registered = `{"level":"info","event":"relay_status","relay_url":"https://one.example","state":"ready","public_url":"","alias_url":"https://box.one.example:443","message":"service ready"}`
		refused    = `{"level":"warn","error":"%s","hostname":"` + host + `","message":"tenant certificate issuance or renewal failed; retaining current TLS material"}`
	)
	for name, c := range map[string]struct {
		reason string
		state  tunnel.State
		want   string
	}{
		"not approved": {"tenant_issuance_not_approved: this service is not approved for automatic tenant certificate issuance",
			tunnel.StatePendingApproval, "portal waits until the owner of " + relayOne + " approves a certificate for " + host},
		"turned off": {"tenant_issuance_disabled: automatic tenant certificate issuance is disabled on this relay",
			tunnel.StateWarning, relayOne + " gives no certificates to its users; use another Portal server, or turn on Keyless if you trust the owner"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStage(t, toRelayOne, nil)
			line := fmt.Sprintf(refused, c.reason)
			s.follow(strings.NewReader(strings.Join([]string{registered, line, line, isReady}, "\n")), relayOne)
			ev, before := s.next(c.state)
			if ev.Summary != c.want || ev.RelayURL != relayOne || !slices.Equal(before, []tunnel.State{tunnel.StateConnecting}) {
				t.Errorf("%+v after %v, want %q", ev, before, c.want)
			}
			if _, between := s.next(tunnel.StateReady); len(between) != 0 { // the relay can change its mind
				t.Errorf("then also %v", between)
			}
		})
	}
}

// A line that is too long must not stop the program, which waits until somebody reads it.
func TestALongLineDoesNotBlockTheProgram(t *testing.T) {
	s := newStage(t, toRelayOne, map[string]part{relayOne: {
		Log: []string{isReady, strings.Repeat("x", 3<<20)}, Errors: "8:34PM ERR ended error=\"after the long line\"\n",
	}})
	s.start()
	if ev, _ := s.next(tunnel.StateDisconnected); ev.Err.Error() != "after the long line" {
		t.Errorf("%+v", ev)
	}
}

func TestOptionsOfTheProgram(t *testing.T) {
	off := false
	always := func(p *provider, more ...string) []string {
		return slices.Concat([]string{"expose", "--log-format", "json", "--exit-on-stdin-eof", "--relays", relayOne, "--discovery=false",
			"--identity-path", filepath.Join(p.portalDir, "identity.json"), "--tls-require-local"}, more, []string{"http://127.0.0.1:1"})
	}
	for name, c := range map[string]struct {
		cfg  config.PortalTunnelConfig
		want func(p *provider) []string
	}{
		"nothing set": {config.PortalTunnelConfig{}, func(p *provider) []string {
			return always(p, "--tls-auto", "--tls-state-dir", filepath.Join(p.portalDir, "tls"),
				"--tls-monitor-state-dir", filepath.Join(p.portalDir, "certificate-monitor"))
		}},
		"own certificate, no monitor": {config.PortalTunnelConfig{ServiceName: "my-box", TLSCertFile: "/c.pem", TLSKeyFile: "/k.pem",
			Monitor: config.PortalMonitorConfig{Enabled: &off, DNSResolver: "8.8.8.8:53", BaselineFile: "/b.json"}}, func(p *provider) []string {
			return always(p, "--name", "my-box", "--tls-cert", "/c.pem", "--tls-key", "/k.pem")
		}},
		"monitor": {config.PortalTunnelConfig{Monitor: config.PortalMonitorConfig{DNSResolver: "8.8.8.8:53", BaselineFile: "/b.json"}}, func(p *provider) []string {
			return always(p, "--tls-auto", "--tls-state-dir", filepath.Join(p.portalDir, "tls"),
				"--tls-monitor-state-dir", filepath.Join(p.portalDir, "certificate-monitor"),
				"--tls-monitor-dns-resolver", "8.8.8.8:53", "--tls-monitor-baseline", "/b.json")
		}},
	} {
		s := newStage(t, func(p *config.PortalTunnelConfig) { *p = c.cfg }, nil)
		if got, want := s.arguments(relayOne, c.cfg.ServiceName, "http://127.0.0.1:1"), c.want(s.provider); !slices.Equal(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, want)
		}
	}
}

// In Keyless mode the relay holds the certificate. The address is a name that each start must
// ask for again, and the program tests that the relay does not decrypt.
func TestKeylessKeepsItsAddress(t *testing.T) {
	s := newStage(t, keyless, map[string]part{relayOne: {Log: []string{isReady}}})
	for range 2 {
		stop := s.start()
		s.next(tunnel.StateReady)
		stop()
	}
	all := s.seen()
	first, second := all[0].Args, all[2].Args
	at := slices.Index(first, "--name") + 1
	if at == 0 || !regexp.MustCompile(`^hub-[a-z2-7]{16}$`).MatchString(first[at]) {
		t.Fatalf("no name in %q", first)
	}
	want := []string{"--log-format", "json", "--exit-on-stdin-eof", "--relays", relayOne, "--discovery=false",
		"--identity-path", filepath.Join(s.portalDir, "identity.json"), "--ban-mitm", "--hide", "--name", first[at]}
	if got := first[:len(first)-1]; !slices.Equal(got, want) {
		t.Errorf(" got %q\nwant %q", got, want)
	}
	if second[at] != first[at] {
		t.Errorf("the address starts with %s, and after a new start with %s", first[at], second[at])
	}
	other := newStage(t, keyless, map[string]part{relayOne: {Log: []string{isReady}}})
	other.start()
	other.next(tunnel.StateReady)
	if name := other.seen()[0].Args[at]; name == first[at] {
		t.Errorf("two computers use the name %s", name)
	}
}

func TestKeylessWithANameAndWithAnOwnCertificate(t *testing.T) {
	for name, c := range map[string]struct {
		change  func(*config.PortalTunnelConfig)
		with    []string
		without string
	}{
		"a name": {func(c *config.PortalTunnelConfig) { c.ServiceName = "my-box" }, []string{"--ban-mitm", "--hide", "--name", "my-box"}, "--tls"},
		"an own certificate stays here": {func(c *config.PortalTunnelConfig) { c.TLSCertFile, c.TLSKeyFile = "/c.pem", "/k.pem" },
			[]string{"--tls-require-local", "--tls-cert", "/c.pem", "--tls-key", "/k.pem"}, "--ban-mitm"},
	} {
		s := newStage(t, func(p *config.PortalTunnelConfig) { keyless(p); c.change(p) }, map[string]part{relayOne: {Log: []string{isReady}}})
		s.start()
		s.next(tunnel.StateReady)
		args := strings.Join(s.seen()[0].Args, " ")
		if !strings.Contains(args, strings.Join(c.with, " ")) || strings.Contains(args, c.without) {
			t.Errorf("%s: %s", name, args)
		}
	}
}

// After this only a person can decide, so the Hub must not connect to that server again.
func TestAServerThatDecryptsIsLeft(t *testing.T) {
	s := newStage(t, keyless, map[string]part{relayOne: {
		Log: []string{isReady, `{"level":"warn","ban_mitm":true,"reason":"exporter_mismatch","message":"tls termination suspected by self-probe; closing listener"}`,
			`{"level":"warn","event":"relay_status","state":"failed","public_url":"","failure":"mitm","message":"relay failed"}`},
		Errors: "8:34PM ERR portal tunnel exited with error error=\"every relay failed: relay https://one.example: tls termination suspected by self-probe\"\n",
	}})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := s.Run(ctx)
	close(s.events)
	if err == nil || ctx.Err() != nil || len(s.seen()) != 1 {
		t.Errorf("Run: %v (%v), after %d connections", err, ctx.Err(), len(s.seen()))
	}
	var last tunnel.Event
	states := map[tunnel.State]int{}
	for last = range s.events {
		states[last.State]++
	}
	if last.State != tunnel.StateFailed || last.RelayURL != relayOne || last.Err == nil || !strings.Contains(last.Err.Error(), relayOne+" can read") {
		t.Errorf("the last word is %+v", last)
	}
	if states[tunnel.StateWarning]+states[tunnel.StateDisconnected] != 0 || states[tunnel.StateFailed] != 1 {
		t.Errorf("the reason appears more than once: %v", states)
	}
}

// The address contains the name of the relay, so a problem of this computer must not change it.
func TestAProblemOfThisComputerDoesNotChangeTheAddress(t *testing.T) {
	const two = "https://two.example"
	for name, c := range map[string]struct {
		program string
		part    part
	}{
		"a program that cannot start": {program: "not a program"},
		"a crash":                     {part: part{Errors: "panic: oh\n"}},
		"a crash after a while":       {part: part{Log: []string{isReady}, Errors: "panic: oh\n"}},
	} {
		s := newStage(t, nil, map[string]part{relayOne: c.part, two: c.part})
		if c.program != "" {
			s.site.programs["v2.9.0"] = c.program
		}
		s.knowRelays()
		s.candidates = []string{relayOne, two}
		stop := s.start()
		for range 3 {
			if ev, _ := s.next(tunnel.StateDisconnected); ev.RelayURL != relayOne {
				t.Errorf("%s: %+v", name, ev)
			}
		}
		stop()
		if got := loadPortalState(filepath.Join(s.portalDir, portalStateFileName)).SelectedRelay; got != relayOne {
			t.Errorf("%s: the next start uses %q", name, got)
		}
	}
}

// Without a chosen relay, the official program names the first ones. A relay that fails is
// avoided, and the next one stays in use.
func TestTheProgramNamesTheRelaysAndAnotherOneFollows(t *testing.T) {
	s := newStage(t, nil, map[string]part{
		relayOne:              {Log: []string{hasFailed}, Errors: "8:34PM ERR ended error=\"it is full\"\n"},
		"https://two.example": {Log: []string{strings.ReplaceAll(isReady, "one", "two")}},
	})
	s.knowRelays()

	stop := s.start()
	if ev, _ := s.next(tunnel.StateDisconnected); ev.RelayURL != relayOne || ev.Err.Error() != "it is full" {
		t.Fatalf("first: %+v", ev)
	}
	if ev, _ := s.next(tunnel.StateReady); ev.RelayURL != "https://two.example" {
		t.Fatalf("then: %+v", ev)
	}
	stop()
	if got := loadPortalState(filepath.Join(s.portalDir, portalStateFileName)).SelectedRelay; got != "https://two.example" {
		t.Errorf("the next start uses %q", got)
	}
}

// knowRelays answers for all relays when the provider looks for the best one.
func (s *stage) knowRelays() {
	s.connectServers(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sdk/domain" {
			http.NotFound(w, r)
			return
		}
		if strings.HasPrefix(r.Host, "two") {
			time.Sleep(100 * time.Millisecond) // so one is the first choice
		}
		fmt.Fprint(w, `{"ok":true,"data":{"protocol_version":"10","namespaces":["local-tls-v1"],"tenant_certificate_issuance":true}}`)
	}))
}

// connectServers lets one test server answer for all Portal servers.
func (s *stage) connectServers(handler http.Handler) {
	relays := httptest.NewTLSServer(handler)
	s.t.Cleanup(relays.Close)
	s.httpClient = relays.Client()
	transport := s.httpClient.Transport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, relays.Listener.Addr().String())
	}
	transport.TLSClientConfig.ServerName = "example.com" // the name in the certificate of the test server
	s.httpClient.Transport = transport
}

func TestWithoutTheProgramTheHubTriesAgain(t *testing.T) {
	s := newStage(t, toRelayOne, map[string]part{relayOne: {Log: []string{isReady}}})
	programs := s.site.programs
	s.site.programs = nil
	s.start()
	if ev, _ := s.next(tunnel.StateDisconnected); ev.Err == nil || !strings.Contains(ev.Summary, "official Portal program") {
		t.Fatalf("%+v", ev)
	}
	s.site.mu.Lock()
	s.site.programs = programs
	s.site.mu.Unlock()
	s.next(tunnel.StateReady)
}

// A program that another Hub removed after an update is downloaded again.
func TestAMissingProgramIsDownloadedBeforeTheNextAttempt(t *testing.T) {
	s := newStage(t, toRelayOne, nil)
	at := attempts{pause: s.firstPause}
	for range 2 {
		if err := s.ensureProgram(t.Context(), &at); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.site.downloads) != 1 || time.Until(at.check) < 23*time.Hour {
		t.Fatalf("downloads %v, next check %v", s.site.downloads, at.check)
	}
	if err := os.RemoveAll(s.releases.dir); err != nil {
		t.Fatal(err)
	}
	at.pause = time.Minute // a virus scanner can remove it after each start, so the pause goes on
	s.note(&at, relayOne, true, false)
	if got := s.longest(&at); got != longestWait || at.pause != time.Minute {
		t.Errorf("without the program the pause is %v, and the longest one %v", at.pause, got)
	}
	if err := s.ensureProgram(t.Context(), &at); err != nil || len(s.site.downloads) != 2 || at.pause != time.Minute {
		t.Fatalf("downloads %v, pause %v, error %v", s.site.downloads, at.pause, err)
	}
	s.note(&at, relayOne, true, false)
	if got := s.longest(&at); got != longestPause || at.pause != s.firstPause {
		t.Errorf("with the program the pause is %v, and the longest one %v", at.pause, got)
	}

	other := newStage(t, toRelayOne, nil)
	other.site.Close()
	offline := attempts{pause: s.firstPause}
	if err := other.ensureProgram(t.Context(), &offline); err == nil || other.longest(&offline) != longestPause {
		t.Errorf("without a download the longest pause is %v, error %v", other.longest(&offline), err)
	}

	s.site.set("v2.10.0") // its files are not there, so it looks again soon
	at.check = time.Time{}
	if err := s.ensureProgram(t.Context(), &at); err != nil || at.version != "v2.9.0" || time.Until(at.check) > time.Hour || time.Until(at.check) < 50*time.Minute {
		t.Fatalf("version %s, next check %v, error %v", at.version, at.check, err)
	}
}

// The program always writes the port. An app that compares the address with the one of its
// sign-in must not see another address, because of a port that HTTPS has anyway.
func TestTheAddressHasNoDefaultPort(t *testing.T) {
	for program, want := range map[string]string{
		"https://box.0a.one.example:443":  "https://box.0a.one.example",
		"https://box.0a.one.example:443/": "https://box.0a.one.example",
		"https://box.0a.one.example:4430": "https://box.0a.one.example:4430",
		"https://box.0a.one.example":      "https://box.0a.one.example",
	} {
		s := newStage(t, toRelayOne, nil)
		s.follow(strings.NewReader(strings.ReplaceAll(isReady, "https://box.0a.one.example/", program)), relayOne)
		if ev, _ := s.next(tunnel.StateReady); ev.PublicURL != want || !strings.Contains(ev.Summary, "("+want+"/mcp)") {
			t.Errorf("%s: the address is %q in %q, want %q", program, ev.PublicURL, ev.Summary, want)
		}
	}
}
