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
	open func(address string) error

	mu   sync.Mutex
	file string
}

const doorTime = time.Minute

func (d *doorway) lead(link string) error {
	f, err := os.CreateTemp("", "webjjonku-*.html") // mode 0600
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

// close removes the file. It may run more than once.
func (d *doorway) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.file != "" {
		_ = os.Remove(d.file)
		d.file = ""
	}
}
