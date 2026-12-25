package cli

import (
	"encoding/json"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/hub"
	"gosuda.org/webjjonku/internal/lock"
	"gosuda.org/webjjonku/internal/platform"
	"gosuda.org/webjjonku/internal/update"
	"gosuda.org/webjjonku/internal/update/updatetest"
)

// updatable makes the command update a small program with a version from a page on this
// computer.
func updatable(t *testing.T, version string) (page *updatetest.Page, file string) {
	t.Helper()
	page, file = updatetest.New(t, "v0.9.0"), updatetest.Installed(t, "0.8.2")
	page.Publish(t, update.CLI, "v0.9.0", updatetest.Program(t, "0.9.0"))
	before := newUpdater
	t.Cleanup(func() { newUpdater = before })
	newUpdater = func() update.Updater {
		return update.Updater{Page: page.Page, Program: update.CLI, Version: version, Path: file}
	}
	return page, file
}

func TestUpdateInstallsTheNewestVersion(t *testing.T) {
	_, file := updatable(t, "0.8.2")
	dir := t.TempDir()

	out, _, err := execCLI(t, "--config-dir", dir, "update", "--check")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"0.8.2", "v0.9.0", "webjjonku update"} {
		if !strings.Contains(out, want) {
			t.Errorf("the check says nothing about %q:\n%s", want, out)
		}
	}
	if got := updatetest.Says(t, file); got != "0.8.2" {
		t.Fatalf("a check installed %s", got)
	}

	out, _, err = execCLI(t, "--config-dir", dir, "update")
	if err != nil {
		t.Fatal(err)
	}
	if got := updatetest.Says(t, file); got != "0.9.0" {
		t.Errorf("the program says %s after the update", got)
	}
	if !strings.Contains(out, file) || strings.Contains(out, "older version") {
		t.Errorf("the update says:\n%s", out)
	}
	if entries, _ := os.ReadDir(dir); len(entries) > 0 {
		t.Errorf("the update wrote %v into the config directory", entries)
	}
}

func TestUpdateNamesTheHubsThatStillRunTheOldVersion(t *testing.T) {
	updatable(t, "0.8.2")
	dir := t.TempDir()
	for profile, version := range map[string]string{"work": "0.8.2", "new": "0.9.0", "older": ""} {
		runningHub(t, filepath.Join(dir, "profiles", profile), version)
	}
	out, _, err := execCLI(t, "--config-dir", dir, "--json", "update")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Current, Latest, Path    string
		UpdateAvailable, Updated bool
		Restart                  []string
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if got.Current != "0.8.2" || got.Latest != "v0.9.0" || !got.UpdateAvailable || !got.Updated || got.Path == "" {
		t.Errorf("the update says %+v", got)
	}
	if strings.Join(got.Restart, " ") != "older work" {
		t.Errorf("to restart: %q", got.Restart)
	}

	updatable(t, "0.8.2")
	if out, _, err = execCLI(t, "--config-dir", dir, "update"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "webjjonku down --profile work --config-dir \""+dir+"\"\n") || strings.Contains(out, "--profile new") {
		t.Errorf("the update says:\n%s", out)
	}
	// A person copies this line. In a Windows terminal, \" is a part of the text.
	if out, _, err = execCLI(t, "--config-dir", dir+string(filepath.Separator), "update", "--check"); err != nil || !strings.Contains(out, "--config-dir \""+dir+"\"\n") {
		t.Errorf("err = %v, the check says:\n%s", err, out)
	}
}

func TestTheCommandToCopyWorksInAWindowsTerminal(t *testing.T) {
	for dir, want := range map[string]string{`C:\cfg`: `"C:\cfg"`, `C:\cfg\`: `"C:\cfg"`, `E:\`: `"E:\."`, `\\nas\hub\`: `"\\nas\hub\."`} {
		if got := quoted(dir); runtime.GOOS == "windows" && got != want {
			t.Errorf("%s becomes %s, want %s", dir, got, want)
		}
	}
}

// In a terminal of root, the Hubs of root are the visible ones. The same line without sudo
// stops the Hub of the person.
func TestUpdateWithSudoNamesTheVisibleHubs(t *testing.T) {
	updatable(t, "0.8.2")
	home := t.TempDir()
	for name, value := range map[string]string{"WEBJJONKU_CONFIG_DIR": "", "HOME": home, "XDG_CONFIG_HOME": home, "APPDATA": home, "SUDO_USER": "nobody-with-this-name"} {
		t.Setenv(name, value)
	}
	dir, err := platform.DefaultConfigDir("work")
	if err != nil || !strings.HasPrefix(dir, home) {
		t.Fatal(dir, err)
	}
	runningHub(t, dir, "0.8.2")
	out, said, err := execCLI(t, "update")
	me, _ := user.Current()
	if err != nil || !strings.Contains(out, "sudo -u "+me.Username+" webjjonku down --profile work\n") || !strings.Contains(said, "without sudo") {
		t.Errorf("err = %v, out:\n%s\nerr:\n%s", err, out, said)
	}
	if out, _, err = execCLI(t, "--json", "update"); err != nil || !strings.Contains(out, `"work"`) {
		t.Errorf("err = %v, JSON:\n%s", err, out)
	}
}

// runningHub answers as a Hub with a version.
func runningHub(t *testing.T, dir, version string) {
	t.Helper()
	if err := config.SaveAtomic(dir, config.Default()); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	held, err := lock.Acquire(dir, lock.InstanceInfo{IPCNetwork: "tcp", IPCAddress: ln.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Release() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var req hub.Request
			_ = json.NewDecoder(conn).Decode(&req)
			_ = json.NewEncoder(conn).Encode(hub.Message{Type: hub.MsgTypeOK, Status: &hub.Status{Version: version, Config: config.Default()}})
			_ = conn.Close()
		}
	}()
}

func TestUpdateWithNothingToInstall(t *testing.T) {
	for name, c := range map[string]struct {
		version    string
		change     func(*updatetest.Page)
		says, fail string // fail is empty if there is no problem
	}{
		"newest":     {"0.9.0", nil, "No newer version", ""},
		"later":      {"0.9.1-0.20260102030405-abcdefabcdef", nil, "No newer version", ""},
		"no version": {"dev", nil, "", "does not know its version"},
		"no file": {"0.8.2", func(p *updatetest.Page) {
			p.Put("v0.9.0", "SHA256SUMS", []byte("00  webjjonku-v0.9.0-plan9-mips.tar.gz\n"))
		}, "", "has no file for"},
		"no answer": {"0.8.2", func(p *updatetest.Page) { p.SetLatest("") }, "", "look for the newest version"},
	} {
		t.Run(name, func(t *testing.T) {
			page, file := updatable(t, c.version)
			if c.change != nil {
				c.change(page)
			}
			out, _, err := execCLI(t, "--config-dir", t.TempDir(), "update")
			if c.fail == "" && err != nil || c.fail != "" && (err == nil || !strings.Contains(err.Error(), c.fail)) {
				t.Errorf("err = %v, want %q", err, c.fail)
			}
			if !strings.Contains(out, c.says) {
				t.Errorf("the update says:\n%s", out)
			}
			if got := updatetest.Says(t, file); got != "0.8.2" {
				t.Errorf("the program says %s", got)
			}
		})
	}
	// A check only tells, so these are no problems for it.
	for _, version := range []string{"dev", "0.9.0"} {
		updatable(t, version)
		if out, _, err := execCLI(t, "--config-dir", t.TempDir(), "update", "--check"); err != nil || !strings.Contains(out, "v0.9.0") {
			t.Errorf("the check for %s says %v:\n%s", version, err, out)
		}
	}
}

// The program is new then, and only the question for the Hubs has no answer.
func TestUpdateSaysThatItWorkedWithoutTheHubs(t *testing.T) {
	noConfig := func(value string) func(*testing.T) {
		return func(t *testing.T) {
			t.Setenv("WEBJJONKU_CONFIG_DIR", "")
			for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "APPDATA"} {
				t.Setenv(name, value)
			}
		}
	}
	for name, c := range map[string]struct {
		prepare func(*testing.T)
		want    string
	}{
		"no home folder": {noConfig(""), "are not known"},
		// sudo uses the home folder of root, where the Hubs of the person are not visible.
		"sudo": {func(t *testing.T) {
			noConfig(t.TempDir())(t)
			t.Setenv("SUDO_USER", "nobody-with-this-name")
		}, "without sudo"},
	} {
		t.Run(name, func(t *testing.T) {
			_, file := updatable(t, "0.8.2")
			c.prepare(t)
			out, said, err := execCLI(t, "update")
			if err != nil || !strings.Contains(out, "Updated from 0.8.2 to v0.9.0") || !strings.Contains(said, c.want) {
				t.Errorf("err = %v, out:\n%s\nerr:\n%s", err, out, said)
			}
			if out, _, err = execCLI(t, "--json", "update", "--check"); err != nil || !strings.Contains(out, `"restart": null`) {
				t.Errorf("err = %v, JSON:\n%s", err, out)
			}
			if got := updatetest.Says(t, file); got != "0.9.0" {
				t.Errorf("the program says %s", got)
			}
		})
	}
}
