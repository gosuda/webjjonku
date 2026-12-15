package security

import (
	"fmt"
	"path"
	"strings"
)

func isMKFSCommand(base string) bool {
	return base == "mkfs" || strings.HasPrefix(base, "mkfs.") || strings.HasPrefix(base, "newfs_")
}

func isDashCFlag(tok string) bool {
	if !strings.HasPrefix(tok, "-") || strings.HasPrefix(tok, "--") || len(tok) < 2 {
		return false
	}
	return strings.ContainsRune(tok[1:], 'c')
}

func checkRMArgs(args []decodedArg) error {
	var hasRecursive, hasForce, endOfFlags bool
	var targets []decodedArg

	for _, a := range args {
		arg := a.posix
		if !endOfFlags {
			if arg == "--" {
				endOfFlags = true
				continue
			}
			if arg == "--no-preserve-root" {
				return fmt.Errorf("%w: rm with --no-preserve-root", ErrBlockedCommand)
			}
			if arg == "--recursive" {
				hasRecursive = true
				continue
			}
			if arg == "--force" {
				hasForce = true
				continue
			}
			if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && len(arg) > 1 {
				if strings.ContainsAny(arg[1:], "rR") {
					hasRecursive = true
				}
				if strings.ContainsRune(arg[1:], 'f') {
					hasForce = true
				}
				continue
			}
		}
		targets = append(targets, a)
	}

	if hasRecursive && hasForce {
		for _, target := range targets {
			if isCatastrophicRMTarget(target.posix) {
				return fmt.Errorf("%w: recursive forced rm targeting %q", ErrBlockedCommand, target.posix)
			}
			for _, cand := range target.rmTargets {
				if isCatastrophicRMTarget(cand) {
					return fmt.Errorf("%w: recursive forced rm targeting %q", ErrBlockedCommand, cand)
				}
			}
		}
	}
	return nil
}

func isCatastrophicRMTarget(target string) bool {
	trimmed := strings.TrimSpace(target)
	if trimmed == "" {
		return false
	}

	for _, homePrefix := range []string{"~", "$HOME", "${HOME}"} {
		if trimmed == homePrefix {
			return true
		}
		if strings.HasPrefix(trimmed, homePrefix+"/") {
			if isNormalizedRootOrWildcard(trimmed[len(homePrefix):]) {
				return true
			}
		}
	}

	if strings.HasPrefix(trimmed, "/") {
		return isNormalizedRootOrWildcard(trimmed)
	}
	return false
}

func isNormalizedRootOrWildcard(p string) bool {
	cleaned := path.Clean(p)
	return cleaned == "/" || cleaned == "/*" || cleaned == "/**" || cleaned == "/.*"
}

func checkDDArgs(args []decodedArg) error {
	for _, a := range args {
		arg := a.posix
		if len(arg) >= 3 && strings.EqualFold(arg[:3], "of=") {
			target := strings.TrimSpace(arg[3:])
			cleaned := path.Clean(strings.ToLower(target))
			if strings.HasPrefix(cleaned, "/dev/") && !safeDDSinks[cleaned] {
				return fmt.Errorf("%w: dd writing directly to device %q", ErrBlockedCommand, target)
			}
		}
	}
	return nil
}

func checkDiskutilArgs(args []decodedArg) error {
	for _, a := range args {
		arg := strings.ToLower(a.posix)
		if strings.HasPrefix(arg, "-") {
			continue
		}
		if strings.HasPrefix(arg, "erase") || strings.HasPrefix(arg, "partition") || strings.HasPrefix(arg, "zero") {
			return fmt.Errorf("%w: destructive diskutil operation %q", ErrBlockedCommand, arg)
		}
		break
	}
	return nil
}

func checkPSRemoveArgs(args []decodedArg) error {
	var hasRecurse, hasForce bool
	var targets []string

	for _, a := range args {
		arg := unquoteWindowsArg(a.win)
		lower := strings.ToLower(arg)
		switch lower {
		case "-recurse", "-recurse:$true":
			hasRecurse = true
			continue
		case "-force", "-force:$true":
			hasForce = true
			continue
		}
		if strings.HasPrefix(lower, "-path:") {
			if val := unquoteWindowsArg(arg[len("-path:"):]); val != "" {
				targets = append(targets, val)
			}
			continue
		}
		if strings.HasPrefix(lower, "-literalpath:") {
			if val := unquoteWindowsArg(arg[len("-literalpath:"):]); val != "" {
				targets = append(targets, val)
			}
			continue
		}
		if strings.HasPrefix(lower, "-") {
			continue
		}
		targets = append(targets, arg)
	}

	if hasRecurse && hasForce {
		for _, target := range targets {
			if isCatastrophicPSRemoveTarget(target) {
				return fmt.Errorf("%w: recursive forced Remove-Item targeting %q", ErrBlockedCommand, target)
			}
		}
	}
	return nil
}

func isCatastrophicPSRemoveTarget(target string) bool {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(target), `\`, "/"))
	if s == "" {
		return false
	}
	for _, homePrefix := range []string{"~", "$home", "${home}", "$env:userprofile"} {
		if s == homePrefix {
			return true
		}
		if strings.HasPrefix(s, homePrefix+"/") {
			if isNormalizedRootOrWildcard(s[len(homePrefix):]) {
				return true
			}
		}
	}
	if len(s) >= 2 && s[0] >= 'a' && s[0] <= 'z' && s[1] == ':' {
		rest := s[2:]
		if rest == "" || (strings.HasPrefix(rest, "/") && isNormalizedRootOrWildcard(rest)) {
			return true
		}
		return false
	}
	if strings.HasPrefix(s, "/") {
		return isNormalizedRootOrWildcard(s)
	}
	return false
}

func checkCmdRDArgs(args []decodedArg) error {
	var hasS, hasQ bool
	var targets []string

	for _, a := range args {
		arg := unquoteWindowsArg(a.win)
		lower := strings.ToLower(arg)
		if sFlag, qFlag, ok := parseCmdRDSwitches(lower); ok {
			if sFlag {
				hasS = true
			}
			if qFlag {
				hasQ = true
			}
			continue
		}
		targets = append(targets, arg)
	}

	if hasS && hasQ {
		for _, target := range targets {
			if isCatastrophicCmdRDTarget(target) {
				return fmt.Errorf("%w: recursive quiet rd/rmdir targeting %q", ErrBlockedCommand, target)
			}
		}
	}
	return nil
}

// parseCmdRDSwitches parses standalone or glued cmd.exe rd/rmdir switches
// (such as "/s", "/q", "/s/q", "/q/s").
func parseCmdRDSwitches(lower string) (hasS, hasQ, ok bool) {
	if !strings.HasPrefix(lower, "/") || len(lower) < 2 {
		return false, false, false
	}
	parts := strings.Split(lower[1:], "/")
	for _, p := range parts {
		switch p {
		case "s":
			hasS = true
		case "q":
			hasQ = true
		default:
			return false, false, false
		}
	}
	return hasS, hasQ, true
}

func isCatastrophicCmdRDTarget(target string) bool {
	s := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(target), `\`, "/"))
	if s == "" {
		return false
	}
	if len(s) >= 2 && s[0] >= 'a' && s[0] <= 'z' && s[1] == ':' {
		s = s[2:]
	}
	if !strings.HasPrefix(s, "/") {
		return false
	}
	cleaned := path.Clean(s)
	return cleaned == "/" || cleaned == "/*" || cleaned == "/windows" || cleaned == "/windows/system32"
}

func checkFormatArgs(args []decodedArg) error {
	for _, a := range args {
		arg := unquoteWindowsArg(a.win)
		if len(arg) >= 2 && isASCIIAlpha(arg[0]) && arg[1] == ':' {
			return fmt.Errorf("%w: drive format command targeting %q", ErrBlockedCommand, arg)
		}
	}
	return nil
}
