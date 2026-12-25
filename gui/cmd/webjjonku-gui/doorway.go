//go:build !js

package main

import (
	"fmt"
	"html"
	"os"
	"sync"
	"time"
)

// doorway opens the sign-in link through a file that only this user can read, so that no
// other program finds the token in the arguments of a process.
type doorway struct {
	open  func(address string) error
	snaps string // a folder that systems with snap packages have

	mu   sync.Mutex
	file string
}

const doorTime = time.Minute

func (d *doorway) lead(link string) error {
	f, err := d.create()
	if err != nil {
		return err
	}
	link = html.EscapeString(link)
	_, err = fmt.Fprintf(f, "<!DOCTYPE html>\n<meta charset=\"utf-8\">\n<meta name=\"referrer\" content=\"no-referrer\">\n"+
		"<meta http-equiv=\"refresh\" content=\"0; url=%s\">\n<title>WebJjonku</title>\n<a href=\"%s\">WebJjonku</a>\n", link, link)
	d.mu.Lock()
	d.file = f.Name()
	d.mu.Unlock()
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err == nil {
		err = d.open(f.Name())
	}
	if err != nil {
		d.close()
		return err
	}
	time.AfterFunc(doorTime, d.close)
	return nil
}

// create makes the file, with mode 0600. A browser from a snap package, such as Firefox on
// Ubuntu, has its own /tmp, and it reads only the files of the home folder that are not hidden.
func (d *doorway) create() (*os.File, error) {
	const name = "webjjonku-*.html"
	if _, err := os.Stat(d.snaps); err == nil {
		if home, err := os.UserHomeDir(); err == nil {
			if f, err := os.CreateTemp(home, name); err == nil {
				return f, nil
			}
		}
	}
	return os.CreateTemp("", name)
}

// close removes the file. It may run more than once.
func (d *doorway) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.file != "" {
		_ = os.Remove(d.file)
		d.file = ""
	}
}
