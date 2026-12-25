// Command slowgit is a git that needs a long time to read all files of a large repository:
// `git add` waits until the test creates the file SLOW_GIT, and gives up after some
// minutes, because a test program that stops early never creates it. On Windows it starts itself
// again first, because git.exe of Git for Windows is only a starter too. It also starts a
// filter program, as Git does for files of Git LFS, which holds the error output open.
package main

import (
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

func main() {
	if os.Getenv("GIT_FILTER") != "" {
		filter()
		return
	}
	next := os.Getenv("REAL_GIT")
	dir, _ := os.Getwd()
	if only := os.Getenv("SLOW_GIT_IN"); slices.Contains(os.Args, "add") && (only == "" || strings.EqualFold(dir, only)) {
		if runtime.GOOS == "windows" && os.Getenv("GIT_STARTER") == "" {
			_ = os.Setenv("GIT_STARTER", "done")
			next, _ = os.Executable()
		} else {
			add()
		}
	}
	cmd := exec.Command(next, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	_ = cmd.Run()
	os.Exit(cmd.ProcessState.ExitCode())
}

// filter ends with the test, or after a minute.
func filter() {
	for range 6000 {
		if _, err := os.Stat(os.Getenv("SLOW_GIT")); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func add() {
	gate := os.Getenv("SLOW_GIT")
	self, _ := os.Executable()
	helper := exec.Command(self)
	helper.Env = append(os.Environ(), "GIT_FILTER=yes")
	helper.Stderr = os.Stderr
	_ = helper.Start()
	for i := 0; ; i++ {
		if i == 12000 {
			os.Exit(1)
		}
		_ = os.WriteFile(gate+".turns", []byte(strconv.Itoa(i)), 0o600) // shows the test that this git still runs
		if _, err := os.Stat(gate); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if fails := os.Getenv("FAILING_GIT"); fails != "" {
		time.Sleep(time.Second)
		if _, err := os.Stat(gate + ".failed"); err != nil || fails == "always" {
			_ = os.WriteFile(gate+".failed", nil, 0o600)
			os.Exit(1)
		}
	}
}
