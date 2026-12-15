package lsp

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const specialFileMask = os.ModeNamedPipe | os.ModeDevice | os.ModeCharDevice | os.ModeSocket

// CheckRegularFile rejects FIFOs, devices, sockets, and directories before reading.
func CheckRegularFile(path string) error {
	linfo, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if linfo.Mode()&specialFileMask != 0 {
		return fmt.Errorf("%w: %s", ErrSpecialFile, path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode()&specialFileMask != 0 {
		return fmt.Errorf("%w: %s", ErrSpecialFile, path)
	}
	if info.IsDir() {
		return fmt.Errorf("path is a directory: %s", path)
	}
	return nil
}

// ReadFileSafe validates that path is not a special file before reading its bytes.
func ReadFileSafe(path string) (string, error) {
	if err := CheckRegularFile(path); err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// PathToURI converts a local Unix or Windows filesystem path into an RFC 8089 file:// URI.
func PathToURI(absPath string) string {
	if absPath == "" {
		return ""
	}
	if isWindowsDrivePath(absPath) {
		slashed := strings.ReplaceAll(absPath, `\`, "/")
		// Normalize drive letter to uppercase for stable URI keys.
		drive := strings.ToUpper(slashed[:1])
		rest := slashed[2:]
		if !strings.HasPrefix(rest, "/") {
			rest = "/" + rest
		}
		return "file:///" + drive + ":" + escapeURIPath(rest)
	}
	if strings.HasPrefix(absPath, `\\`) {
		slashed := strings.TrimPrefix(strings.ReplaceAll(absPath, `\`, "/"), "//")
		slashIdx := strings.IndexByte(slashed, '/')
		if slashIdx < 0 {
			return "file://" + slashed
		}
		host := slashed[:slashIdx]
		rest := slashed[slashIdx:]
		return "file://" + host + escapeURIPath(rest)
	}

	slashed := filepath.ToSlash(absPath)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	return "file://" + escapeURIPath(slashed)
}

// URIToPath converts a file:// URI into a local path, handling Unix paths and Windows drive letters.
func URIToPath(rawURI string) (string, error) {
	u, err := url.Parse(rawURI)
	if err != nil {
		return "", fmt.Errorf("parse file uri %q: %w", rawURI, err)
	}
	if !strings.EqualFold(u.Scheme, "file") {
		return "", fmt.Errorf("unsupported uri scheme %q", u.Scheme)
	}
	p := u.Path
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		unc := "//" + u.Host + p
		if runtime.GOOS == "windows" {
			return filepath.FromSlash(unc), nil
		}
		return unc, nil
	}
	if len(p) >= 3 && p[0] == '/' && isASCIIAlpha(p[1]) && p[2] == ':' {
		drivePath := strings.ToUpper(p[1:2]) + p[2:]
		if runtime.GOOS == "windows" {
			return filepath.FromSlash(drivePath), nil
		}
		return drivePath, nil
	}
	if runtime.GOOS == "windows" {
		return filepath.FromSlash(p), nil
	}
	return filepath.Clean(p), nil
}

func escapeURIPath(slashed string) string {
	parts := strings.Split(slashed, "/")
	for i, part := range parts {
		if part == "" {
			continue
		}
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func isWindowsDrivePath(p string) bool {
	return len(p) >= 2 && isASCIIAlpha(p[0]) && p[1] == ':'
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func relativeDisplayPath(root, absPath string) string {
	if root != "" {
		if rel, err := filepath.Rel(root, absPath); err == nil && rel != "" && !strings.HasPrefix(rel, "..") {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(absPath)
}

const maxSymlinkHops = 40

func isPathWithinRoot(root, candidate string) bool {
	if root == "" {
		return true
	}
	canonRoot, err := resolvePathWithSymlinks(root)
	if err != nil {
		return false
	}
	canonCand, err := resolvePathWithSymlinks(candidate)
	if err != nil {
		return false
	}
	return isLexicallyWithinRoot(canonRoot, canonCand)
}

func isLexicallyWithinRoot(absRoot, absCand string) bool {
	rel, err := filepath.Rel(absRoot, absCand)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolvePathWithSymlinks canonicalizes path by resolving all symlinks, including
// dangling symlinks and non-existent trailing path components. It fails closed on
// symlink loops or unresolvable filesystem errors.
func resolvePathWithSymlinks(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)

	// Fast path: full path exists and has no dangling symlinks or loops.
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}

	vol := filepath.VolumeName(abs)
	resolved := vol + string(filepath.Separator)
	parts := splitPathSegments(abs[len(vol):])
	hops := 0

	for len(parts) > 0 {
		seg := parts[0]
		parts = parts[1:]
		switch seg {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}

		var extra []string
		var err error
		resolved, extra, hops, err = stepSegment(resolved, seg, hops)
		if err != nil {
			return "", err
		}
		if len(extra) > 0 {
			parts = append(extra, parts...)
		}
	}

	return filepath.Clean(resolved), nil
}

func stepSegment(resolved, seg string, hops int) (string, []string, int, error) {
	next := filepath.Join(resolved, seg)
	info, err := os.Lstat(next)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return next, nil, hops, nil
		}
		return "", nil, hops, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return next, nil, hops, nil
	}
	hops++
	if hops > maxSymlinkHops {
		return "", nil, hops, errors.New("too many symlink levels")
	}
	target, readErr := os.Readlink(next)
	if readErr != nil {
		return "", nil, hops, readErr
	}
	if filepath.IsAbs(target) {
		tVol := filepath.VolumeName(target)
		return tVol + string(filepath.Separator), splitPathSegments(target[len(tVol):]), hops, nil
	}
	return filepath.Dir(next), splitPathSegments(target), hops, nil
}

func splitPathSegments(p string) []string {
	raw := strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == filepath.Separator
	})
	return raw
}
