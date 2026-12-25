package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// This test binary plays more parts: a program without a console, as the Hub and the
// desktop window are, and a git.exe and its helpers that note whether they have a console window.
func init() {
	exe, _ := os.Executable()
	switch {
	case strings.EqualFold(filepath.Base(exe), "git.exe"):
		os.Exit(watchedGit())
	case slices.Contains([]string{"gpg.exe", "ssh-keygen.exe", "ssh.exe"}, filepath.Base(exe)):
		os.Exit(watchedHelper(strings.TrimSuffix(filepath.Base(exe), ".exe")))
	case os.Getenv("WORK_IN") != "":
		if err := workWithoutConsole(os.Getenv("WORK_IN")); err != nil {
			fmt.Print(err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func noteWindow(program string) {
	window, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleWindow").Call()
	log, err := os.OpenFile(os.Getenv("WINDOW_LIST"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(90)
	}
	_, _ = fmt.Fprintf(log, "window %t: %s %s\n", window != 0, program, strings.Join(os.Args[1:], " "))
	_ = log.Close()
}

// watchedHelper does what Git needs from a program that signs, or from a connection.
func watchedHelper(name string) int {
	noteWindow(name)
	last := os.Args[len(os.Args)-1]
	switch name {
	case "gpg":
		fmt.Fprint(os.Stderr, "\n[GNUPG:] SIG_CREATED \n")
		fmt.Print("-----BEGIN PGP SIGNATURE-----\n\ntest\n-----END PGP SIGNATURE-----\n")
	case "ssh-keygen":
		if os.WriteFile(last+".sig", []byte("-----BEGIN SSH SIGNATURE-----\ntest\n-----END SSH SIGNATURE-----\n"), 0o600) != nil {
			return 1
		}
	case "ssh":
		return realGit("receive-pack", strings.Trim(strings.TrimPrefix(last, "git-receive-pack "), "'"))
	}
	return 0
}

func watchedGit() int {
	noteWindow("git")
	return realGit(os.Args[1:]...)
}

func realGit(args ...string) int {
	cmd := exec.Command(os.Getenv("REAL_PROGRAM"), args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	_ = cmd.Run()
	return cmd.ProcessState.ExitCode()
}

// workWithoutConsole does what attaching a folder does. Then it commits without a signature,
// with one of gpg, and with one of ssh, and pushes to a folder and through ssh.
func workWithoutConsole(dir string) error {
	EffectiveIdentity(context.Background(), dir)
	if err := NewCheckpointManager(nil).EnsureProjectOpen(context.Background(), dir); err != nil {
		return err
	}
	for _, added := range []string{"", "[commit]\n\tgpgSign = true\n", "[gpg]\n\tformat = ssh\n"} {
		config, err := os.OpenFile(filepath.Join(dir, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		_, err = config.WriteString(added)
		if err = errors.Join(err, config.Close()); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("changed for "+added), 0o600); err != nil {
			return err
		}
		if _, err := Commit(context.Background(), dir, CommitRequest{Message: "note", StageAll: true}); err != nil {
			return err
		}
	}
	_, folder := Push(context.Background(), dir, "origin", "")
	_, ssh := Push(context.Background(), dir, "far", "")
	return errors.Join(folder, ssh)
}

// Only what starts a program of ssh may open a window, because that asks for a passphrase
// there. The program of gpg that asks has a dialog of its own.
func TestOnlyWhatCanAskOpensAConsoleWindow(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	bin, folder, remote := t.TempDir(), t.TempDir(), t.TempDir()
	helper := func(name string) string { return filepath.ToSlash(filepath.Join(bin, name)) }
	for _, name := range []string{"git.exe", "gpg.exe", "ssh-keygen.exe", "ssh.exe"} {
		if err := os.WriteFile(helper(name), program, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "--quiet", folder}, {"init", "--quiet", "--bare", remote},
		{"-C", folder, "remote", "add", "origin", remote},
		{"-C", folder, "remote", "add", "far", "https://example.invalid/fetch-only"},
		{"-C", folder, "remote", "set-url", "--push", "far", "example.invalid:" + filepath.ToSlash(remote)},
		{"-C", folder, "config", "core.sshCommand", helper("ssh.exe")},
		{"-C", folder, "config", "gpg.program", helper("gpg.exe")},
		{"-C", folder, "config", "gpg.ssh.program", helper("ssh-keygen.exe")},
		{"-C", folder, "config", "user.signingKey", helper("git.exe")},
		{"-C", folder, "config", "user.name", "a"}, {"-C", folder, "config", "user.email", "a@example.com"},
		{"-C", folder, "config", "commit.gpgSign", "false"},
		{"-C", folder, "commit", "--quiet", "--allow-empty", "-m", "first"},
	} {
		if out, err := exec.Command(git, args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	list := filepath.Join(t.TempDir(), "windows.txt")
	cmd := exec.Command(self)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "WORK_IN="+folder, "REAL_PROGRAM="+git, "WINDOW_LIST="+list)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.DETACHED_PROCESS}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	seen, err := os.ReadFile(list)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for line := range strings.Lines(string(seen)) {
		window, call, _ := strings.Cut(strings.TrimSpace(line), ": ")
		for _, what := range []string{"git commit --message", "git push origin", "git push far", "gpg", "ssh-keygen", "ssh"} {
			if name, args, _ := strings.Cut(what, " "); strings.HasPrefix(call, name+" ") && strings.Contains(call, " "+args) {
				call = what
				break
			}
		}
		if window == "window true" || !strings.HasPrefix(call, "git -c") {
			got = append(got, window+": "+call)
		}
	}
	want := []string{
		"window false: git commit --message", "window false: git commit --message", "window false: gpg", "window true: git commit --message", "window true: ssh-keygen",
		"window false: git push origin", "window true: git push far", "window true: ssh",
	}
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q; all calls:\n%s", got, want, seen)
	}
}
