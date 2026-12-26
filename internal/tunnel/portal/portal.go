// Package portal connects the Hub to the internet through the official Portal program
// (https://github.com/gosuda/portal-tunnel). The program is not a part of WebJjonku: the Hub
// downloads the newest official version when a profile uses Portal, and supervises it.
package portal

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/platform"
	"gosuda.org/webjjonku/internal/sharedfile"
	"gosuda.org/webjjonku/internal/tunnel"
)

const (
	firstPause   = 2 * time.Second
	longestPause = 30 * time.Second
	longestWait  = time.Hour // between downloads of about 35 MB that bring no program
	healthyAfter = 30 * time.Second
	checkEvery   = 24 * time.Hour
	checkAgain   = time.Hour // after a check or a download that failed
	endGrace     = 5 * time.Second
	listTimeout  = 20 * time.Second
)

func init() {
	tunnel.Register(config.TunnelProviderPortal, New)
}

type provider struct {
	opts       tunnel.Options
	portalDir  string
	portalCfg  config.PortalTunnelConfig
	releases   releases
	httpClient *http.Client
	candidates []string // in place of the servers that the program knows
	firstPause time.Duration
	endGrace   time.Duration
}

// New constructs the tunnel.Provider for Portal.
func New(opts tunnel.Options) (tunnel.Provider, error) {
	if opts.Config == nil {
		return nil, errors.New("portal tunnel: config is nil")
	}
	if strings.TrimSpace(opts.ConfigDir) == "" {
		return nil, errors.New("portal tunnel: configDir is required")
	}
	if opts.ServeListener == nil {
		return nil, errors.New("portal tunnel: ServeListener is required")
	}
	return &provider{
		opts:       opts,
		portalDir:  stateDir(opts.ConfigDir),
		portalCfg:  opts.Config.Tunnel.Portal,
		releases:   newReleases(opts.ConfigDir),
		firstPause: firstPause,
		endGrace:   endGrace,
	}, nil
}

func stateDir(configDir string) string { return filepath.Join(configDir, "tunnels", "portal") }

func (p *provider) Name() string          { return config.TunnelProviderPortal }
func (p *provider) DedicatedOrigin() bool { return true }

func (p *provider) emit(ev tunnel.Event) {
	if p.opts.OnEvent == nil {
		return
	}
	ev.Time = time.Now().UTC()
	ev.Provider = config.TunnelProviderPortal
	p.opts.OnEvent(ev)
}

// attempts is what one attempt to connect leaves for the next one.
type attempts struct {
	version    string    // of the program
	wanted     string    // the version of the named server, or "" for the newest one
	check      time.Time // when to look for a newer version
	downloaded bool      // at the last look
	pause      time.Duration
	avoid      []string
}

func (p *provider) Run(ctx context.Context) error {
	if err := os.MkdirAll(p.portalDir, 0o700); err != nil {
		return fmt.Errorf("create portal state dir: %w", err)
	}
	_ = os.Chmod(p.portalDir, 0o700)
	at := attempts{pause: p.firstPause}
	for ctx.Err() == nil {
		if err := p.ensureProgram(ctx, &at); err != nil {
			p.lost(ctx, &at, "", "cannot get the official Portal program; trying again", err)
			continue
		}
		relayURL, err := selectRelay(ctx, relayPick{
			dir:        p.portalDir,
			explicit:   p.portalCfg.RelayURL,
			manualTLS:  p.ownCertificate(),
			candidates: p.candidates,
			seeds:      func(ctx context.Context) ([]string, error) { return knownRelays(ctx, p.releases.program(at.version)) },
			avoid:      at.avoid,
			client:     p.httpClient,
		})
		if err != nil {
			at.avoid = nil
			p.lost(ctx, &at, "", "portal relay selection failed; retrying...", err)
			continue
		}
		started := time.Now()
		end, err := p.connect(ctx, at.version, relayURL)
		if end.decrypts && ctx.Err() == nil { // only a person can decide what to do now
			err = errors.New(relayURL + " can read the traffic of this Hub; use another Portal server, and get new keys")
			p.emit(tunnel.Event{State: tunnel.StateFailed, RelayURL: relayURL, Summary: "portal closed the connection", Err: err})
			return err
		}
		p.note(&at, relayURL, end.ready && time.Since(started) >= healthyAfter, end.failed)
		p.lost(ctx, &at, relayURL, "portal disconnected from "+relayURL+"; reconnecting...", err)
	}
	return nil
}

// ensureProgram chooses the version. A server that the person named decides it, and is asked
// before each attempt. Otherwise it is the newest official one: the Hub looks for it before the
// first attempt, and then before an attempt on a later day.
func (p *provider) ensureProgram(ctx context.Context, at *attempts) error {
	wanted, server := p.serverVersion(ctx, at)
	if wanted == at.wanted && time.Now().Before(at.check) && p.has(at.version) {
		return nil
	}
	at.downloaded = false
	if wanted == "" {
		p.emit(tunnel.Event{State: tunnel.StateConnecting, Summary: "portal looks for the newest official version"})
	}
	version, problem, err := p.releases.ensure(ctx, wanted, func(version string) {
		at.downloaded = true
		p.emit(tunnel.Event{State: tunnel.StateDownloading, Summary: "portal downloads the official version " + version})
	})
	if err := cmp.Or(ctx.Err(), err); err != nil {
		return err
	}
	if version != at.version { // the same one again means that something removed it
		at.pause = p.firstPause
	}
	at.version, at.wanted, at.check = version, wanted, time.Now().Add(checkEvery)
	summary := "portal uses the official version " + version + server
	if problem != nil {
		at.check = time.Now().Add(checkAgain)
		summary += ", because it cannot get another one: " + problem.Error()
	}
	p.emit(tunnel.Event{State: tunnel.StateConnecting, Summary: summary})
	return nil
}

// serverVersion returns the version of the Portal server that the person named, and some words
// about it. It returns "" if there is no such server, or if the Hub cannot use its version. A
// server that does not answer now is no reason to change the version.
func (p *provider) serverVersion(ctx context.Context, at *attempts) (version, words string) {
	relayURL, err := normalizeRelayURL(p.portalCfg.RelayURL)
	if err != nil {
		return "", ""
	}
	answer, _, err := fetchDomainPayload(ctx, cmp.Or(p.httpClient, http.DefaultClient), relayURL)
	if err != nil {
		if installed := p.releases.installed(); at.version == "" && len(installed) > 0 {
			return installed[0], ""
		}
		return at.wanted, ""
	}
	if version = answer.Data.ReleaseVersion; fits(version) {
		return version, ", because " + relayURL + " runs " + version
	}
	return "", fmt.Sprintf(" (%s runs %.40q, which this Hub cannot use)", relayURL, version)
}

func (p *provider) has(version string) bool {
	_, err := os.Stat(p.releases.program(version))
	return err == nil
}

// note remembers a relay that failed soon, so that the next attempt uses another one. The
// address contains the name of the relay, so a problem of this computer must not count.
func (p *provider) note(at *attempts, relayURL string, healthy, failed bool) {
	switch {
	case healthy:
		at.avoid = nil
		if p.has(at.version) {
			at.pause = p.firstPause
		}
	case !failed:
	case slices.Contains(at.avoid, relayURL):
		at.avoid = []string{relayURL}
	default:
		at.avoid = append(at.avoid, relayURL)
	}
}

// lost tells that there is no connection, and waits before the next attempt.
func (p *provider) lost(ctx context.Context, at *attempts, relayURL, summary string, err error) {
	if ctx.Err() != nil {
		return
	}
	p.emit(tunnel.Event{State: tunnel.StateDisconnected, RelayURL: relayURL, Summary: summary, Err: err})
	select {
	case <-ctx.Done():
	case <-time.After(at.pause):
	}
	at.pause = min(at.pause*2, p.longest(at))
}

// longest is the limit of the pauses. A download that brings no program is not repeated often.
func (p *provider) longest(at *attempts) time.Duration {
	if at.downloaded && !p.has(at.version) {
		return longestWait
	}
	return longestPause
}

// ending is what the log of the program says about a connection that is over.
type ending struct {
	ready    bool // apps could connect
	failed   bool // because of the relay
	decrypts bool // the relay, so the program closed the connection
	reason   string
}

// connect runs the program until the connection ends.
func (p *provider) connect(ctx context.Context, version, relayURL string) (end ending, err error) {
	p.emit(tunnel.Event{State: tunnel.StateConnecting, RelayURL: relayURL, Summary: "portal " + version + " connects to " + relayURL})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return end, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan struct{})
	go func() {
		defer close(served)
		defer cancel() // a Hub that stops ends the program
		_ = p.opts.ServeListener(portalListener{ln})
	}()
	end, err = p.supervise(ctx, version, relayURL, "http://"+ln.Addr().String())
	_ = ln.Close()
	<-served
	return end, err
}

func (p *provider) supervise(ctx context.Context, version, relayURL, target string) (end ending, err error) {
	name, err := p.serviceName()
	if err != nil {
		return end, err
	}
	cmd := exec.Command(p.releases.program(version), p.arguments(relayURL, name, target)...)
	cmd.Env = programEnv(os.Environ())
	cmd.WaitDelay = p.endGrace
	var complaints tail
	cmd.Stderr = &complaints
	input, err := cmd.StdinPipe()
	if err != nil {
		return end, err
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		return end, err
	}
	group, err := platform.StartProcessGroup(cmd)
	if err != nil {
		return end, fmt.Errorf("start the Portal program: %w", err)
	}
	defer group.Close()
	ended := make(chan struct{})
	defer context.AfterFunc(ctx, func() {
		_ = input.Close() // it then says goodbye to the relay and ends
		select {
		case <-ended:
		case <-time.After(p.endGrace):
			_ = group.Kill()
		}
	})()
	end = p.follow(output, relayURL)
	err = cmd.Wait()
	close(ended)
	reason := cmp.Or(complaints.reason(relayURL), end.reason, fmt.Sprintf("the Portal program ended (%v)", err))
	if strings.HasPrefix(reason, "hostname_conflict") {
		reason = "the name is taken at " + relayURL + "; choose another name for the Portal address"
	}
	return end, errors.New(reason)
}

func (p *provider) ownCertificate() bool { return strings.TrimSpace(p.portalCfg.TLSCertFile) != "" }

func (p *provider) keyless() bool { return p.portalCfg.KeylessServer() != "" }

// serviceName is the first part of the public address. A connection with a certificate of this
// computer needs none, because its address contains the identity. In Keyless mode, the program
// would take a new name at each start, and every app would lose the address. So the Hub keeps
// one that nobody can guess.
func (p *provider) serviceName() (string, error) {
	if name := strings.TrimSpace(p.portalCfg.ServiceName); name != "" || !p.keyless() {
		return name, nil
	}
	path := filepath.Join(p.portalDir, "keyless-name")
	if data, err := sharedfile.Read(path); err == nil && keptName.Match(data) {
		return string(data), nil
	}
	name := "hub-" + strings.ToLower(rand.Text()[:16])
	if err := sharedfile.Write(path, []byte(name)); err != nil {
		return "", fmt.Errorf("keep the name of the Portal address: %w", err)
	}
	return name, nil
}

var keptName = regexp.MustCompile(`^hub-[a-z2-7]{16}$`)

// arguments keep the certificate on this computer, so that no relay can see the traffic. In
// Keyless mode the relay has it. The program then tests again and again that the relay passes
// the traffic on as it is, and does not show the address in the public list.
func (p *provider) arguments(relayURL, name, target string) []string {
	args := []string{
		"expose", "--log-format", "json", "--exit-on-stdin-eof",
		"--relays", relayURL, "--discovery=false",
		"--identity-path", filepath.Join(p.portalDir, "identity.json"),
	}
	if p.keyless() {
		return append(args, "--ban-mitm", "--hide", "--name", name, target)
	}
	args = append(args, "--tls-require-local")
	add := func(name, value string) {
		if value = strings.TrimSpace(value); value != "" {
			args = append(args, name, value)
		}
	}
	add("--name", name)
	if p.ownCertificate() {
		add("--tls-cert", p.portalCfg.TLSCertFile)
		add("--tls-key", p.portalCfg.TLSKeyFile)
	} else {
		args = append(args, "--tls-auto", "--tls-state-dir", filepath.Join(p.portalDir, "tls"))
	}
	if p.portalCfg.Monitor.IsEnabled() {
		add("--tls-monitor-state-dir", filepath.Join(p.portalDir, "certificate-monitor"))
		add("--tls-monitor-dns-resolver", p.portalCfg.Monitor.DNSResolver)
		add("--tls-monitor-baseline", p.portalCfg.Monitor.BaselineFile)
	}
	return append(args, target)
}

// programEnv keeps only what a network program needs. The official program also reads options
// from variables with common names such as IDENTITY_PATH, which belong to other programs here.
func programEnv(environ []string) []string {
	needed := []string{
		"PATH", "HOME", "TMPDIR", "SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
		"SYSTEMROOT", "WINDIR", "TEMP", "TMP", "USERPROFILE", "APPDATA", "LOCALAPPDATA",
	}
	env := slices.DeleteFunc(slices.Clone(environ), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return !slices.Contains(needed, strings.ToUpper(name))
	})
	return append(env, "NO_COLOR=1")
}

// record is one line of the log of the official program.
type record struct {
	Level     string `json:"level"`
	Message   string `json:"message"`
	Error     string `json:"error"`
	Event     string `json:"event"`
	State     string `json:"state"`
	PublicURL string `json:"public_url"`
	Approval  string `json:"approval"`
	Failure   string `json:"failure"`
	Hostname  string `json:"hostname"`
	Key       string `json:"spki_sha256"` // of a certificate
}

// follow turns the log of the program into events until the program ends.
func (p *provider) follow(log io.Reader, relayURL string) (end ending) {
	connected := false
	var status record           // the last one about the relay
	warned := map[string]bool{} // the program repeats some warnings every hour
	lines := bufio.NewScanner(log)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var r record
		if json.Unmarshal(lines.Bytes(), &r) != nil {
			continue
		}
		if connected && r.Error == "listener hostname is unavailable" { // often the only sign of an expired certificate
			r = record{Event: "relay_status", State: "ready"}
		}
		switch {
		case r.Event == "relay_status":
			if r.State == status.State && r.Approval == status.Approval && r.PublicURL == status.PublicURL {
				continue // it says the same in other words
			}
			status = r
			clear(warned)
			connected = r.State == "ready" && r.PublicURL != ""
			end.ready, end.failed, end.decrypts = end.ready || connected, r.State == "failed", r.Failure == "mitm"
			p.relayStatus(r, relayURL)
			if connected {
				end.reason = ""
			}
		case strings.Contains(r.Message, "baseline") && strings.TrimSpace(p.portalCfg.Monitor.BaselineFile) == "":
			// The program always asks for this file, which is optional.
		case strings.HasSuffix(r.Message, "self-probe; closing listener"):
			// The status after it says the same.
		case concernsEverybody(r, connected):
			if same := r.Key + strings.Map(noDigits, r.text()); !warned[same] {
				warned[same] = true
				p.emit(tunnel.Event{State: tunnel.StateWarning, RelayURL: relayURL, Summary: r.text()})
			}
		case connected || r.Error == "" || r.Error == end.reason || strings.Contains(r.Message, "self-probe"):
			// Problems of one request, a repeated problem, and a check that is too early.
		case strings.HasPrefix(r.Error, "tenant_issuance_"):
			end.reason = r.Error
			p.noCertificate(r, relayURL)
		case r.Level == "warn":
			end.reason = r.Error
			p.emit(tunnel.Event{State: tunnel.StateWarning, RelayURL: relayURL, Summary: r.text()})
		default:
			end.reason = r.Error
		}
	}
	_, _ = io.Copy(io.Discard, log) // after a line that is too long
	return end
}

// concernsEverybody reports whether a record warns about the connection itself and not about one
// request: a certificate that nobody here asked for, one that is not renewed or not valid, or a
// relay that decrypts the traffic.
func concernsEverybody(r record, connected bool) bool {
	return strings.HasPrefix(r.Message, "certificate monitor:") || strings.HasPrefix(r.Message, "tls termination suspected") ||
		connected && r.Level == "warn" && strings.HasPrefix(r.Message, "tenant certificate ")
}

// noDigits makes errors equal that differ only in the number of a local port.
func noDigits(c rune) rune {
	if c >= '0' && c <= '9' {
		return -1
	}
	return c
}

func (r record) text() string {
	text := r.Message
	switch {
	case r.Key != "":
		text += " (" + r.Hostname + ", key " + r.Key + ")"
	case r.Hostname != "":
		text += " (" + r.Hostname + ")"
	}
	if r.Error != "" {
		text += ": " + r.Error
	}
	return text
}

// noCertificate says what helps when a relay registers this computer but refuses the certificate
// for its name. The program keeps asking, so the connection opens if the relay changes its mind.
func (p *provider) noCertificate(r record, relayURL string) {
	ev := tunnel.Event{RelayURL: relayURL}
	switch code, _, _ := strings.Cut(r.Error, ":"); code {
	case "tenant_issuance_not_approved":
		ev.State, ev.Summary = tunnel.StatePendingApproval, "portal waits until the owner of "+relayURL+" approves a certificate for "+r.Hostname
	case "tenant_issuance_disabled":
		ev.State, ev.Summary = tunnel.StateWarning, relayURL+" gives no certificates to its users; use another Portal server, or turn on Keyless if you trust the owner"
	default:
		ev.State, ev.Summary = tunnel.StateWarning, r.text()
	}
	p.emit(ev)
}

func (p *provider) relayStatus(r record, relayURL string) {
	ev := tunnel.Event{RelayURL: relayURL}
	switch {
	case r.State == "ready" && r.PublicURL != "":
		// The program always writes the port. Apps compare the address as text, so it is the one
		// that they saved: without the port that HTTPS has anyway.
		ev.State, ev.PublicURL = tunnel.StateReady, strings.TrimSuffix(strings.TrimRight(r.PublicURL, "/"), ":443")
		ev.Summary = "portal is ready (" + ev.PublicURL + "/mcp)"
	case r.State == "connecting" && r.Approval == "pending":
		ev.State, ev.Summary = tunnel.StatePendingApproval, "portal waits until the owner of "+relayURL+" allows this computer"
	case r.State == "connecting" && r.Approval == "refused":
		ev.State, ev.Summary = tunnel.StateDisconnected, "portal has no permission; trying again"
		ev.Err = errors.New("the owner of " + relayURL + " does not allow this computer")
	case r.State == "connecting":
		ev.State, ev.Summary = tunnel.StateConnecting, "portal connects to "+relayURL
	case r.State == "ready":
		ev.State, ev.Summary = tunnel.StateConnecting, "portal waits for a valid certificate"
	default:
		return // the program ends now and says why
	}
	p.emit(ev)
}

// knownRelays asks the program for the public relays that it knows.
func knownRelays(ctx context.Context, program string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, "list")
	platform.HideConsole(cmd)
	cmd.Env = programEnv(os.Environ())
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ask the Portal program for its relays: %w", err)
	}
	var relays []string
	for line := range strings.Lines(string(out)) {
		if fields := strings.Fields(line); len(fields) > 0 && strings.HasPrefix(fields[0], "https://") {
			relays = append(relays, fields[0])
		}
	}
	return relays, nil
}

// tail keeps the end of what the program writes to its error output.
type tail struct{ bytes.Buffer }

func (t *tail) Write(b []byte) (int, error) {
	if t.Len() > 64<<10 {
		t.Reset()
	}
	return t.Buffer.Write(b)
}

// reason is the error in the last line, such as: 8:34PM ERR message error="the reason".
func (t *tail) reason(relayURL string) string {
	text := strings.TrimSpace(t.String())
	_, reason, _ := strings.Cut(text[strings.LastIndexByte(text, '\n')+1:], " error=")
	if plain, err := strconv.Unquote(reason); err == nil {
		reason = plain
	}
	return strings.TrimPrefix(reason, "every relay failed: relay "+relayURL+": ")
}

// portalListener gives the requests from the internet one name of their own, because the
// program sends them from this computer. So they never use up the limits of local programs.
type portalListener struct{ net.Listener }

func (l portalListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return portalConn{conn}, nil
}

type portalConn struct{ net.Conn }

func (portalConn) RemoteAddr() net.Addr { return portalAddr{} }

type portalAddr struct{}

func (portalAddr) Network() string { return "tcp" }
func (portalAddr) String() string  { return config.TunnelProviderPortal }
