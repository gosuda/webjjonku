package gitops

import "testing"

func TestAnAddressOfSSHIsKnown(t *testing.T) {
	for address, want := range map[string]bool{
		"ssh://git@example.com/a.git": true, "git+ssh://example.com/a": true, "ssh+git://example.com/a": true,
		"git@example.com:a/b.git": true, "work:a.git": true, "[::1]:a.git": true,
		"https://example.com/a.git": false, "http://127.0.0.1:3000/a:b": false, "git://example.com/a": false, "file:///srv/a.git": false,
		"/srv/a.git": false, "../a.git": false, "/srv/my work: a": false, ":a": false, "./a:b": false, `C:\src\a`: false, "C:/src/a": false, `\\server\share\a:b`: false, "": false,
	} {
		if got := usesSSH(address); got != want {
			t.Errorf("%q: %v, want %v", address, got, want)
		}
	}
}
