#!/bin/sh
# Builds a deterministic, reproducible Go executable from this repository.
#
# Usage: scripts/repro-build.sh OUTPUT [PACKAGE]
# Reads GOOS, GOARCH, GOAMD64, GOARM64, and optional external overrides
# WEBJJONKU_VERSION / WEBJJONKU_COMMIT / WEBJJONKU_BUILD_TAGS from the
# environment, selecting deterministic per-OS defaults when unset.
# Scrubs ambient environment variables with `env -i` and pins the Go
# toolchain from go.mod, module proxy, architecture level, and linker flags.
set -eu

out=${1:?usage: repro-build.sh OUTPUT [PACKAGE]}
pkg=${2:-./cmd/webjjonku}
repo_root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)

go_bin=${GO:-go}
go_path=$(command -v "$go_bin")
gobin_dir=$(dirname -- "$go_path")
goos=${GOOS:-$("$go_bin" env GOHOSTOS)}
goarch=${GOARCH:-$("$go_bin" env GOHOSTARCH)}
toolchain="go$(awk '$1 == "go" { print $2; exit }' "$repo_root/go.mod")"
gomodcache=${GOMODCACHE:-$("$go_bin" env GOMODCACHE)}
gocache=${GOCACHE:-$("$go_bin" env GOCACHE)}
home_dir=${HOME:-/tmp}
tmp_dir=${TMPDIR:-/tmp}
goproxy=${WEBJJONKU_GOPROXY:-https://proxy.golang.org,direct}
gosumdb=${WEBJJONKU_GOSUMDB:-sum.golang.org}
buildvcs=${WEBJJONKU_BUILDVCS:-true}
buildtags=${WEBJJONKU_BUILD_TAGS:-}
ext_version=${WEBJJONKU_VERSION:-}
ext_commit=${WEBJJONKU_COMMIT:-}

case "$goos" in
linux|windows)
	default_goamd64=v2
	;;
*)
	default_goamd64=v1
	;;
esac
case "$goos" in
darwin)
	default_goarm64=v8.4
	;;
windows)
	default_goarm64=v8.1
	;;
*)
	default_goarm64=v8.0
	;;
esac
goamd64=${GOAMD64:-$default_goamd64}
goarm64=${GOARM64:-$default_goarm64}

ldflags="-s -w -buildid="
if [ -n "$ext_version" ]; then
	ldflags="$ldflags -X gosuda.org/webjjonku/internal/cli.Version=$ext_version"
fi
if [ -n "$ext_commit" ]; then
	ldflags="$ldflags -X gosuda.org/webjjonku/internal/cli.Commit=$ext_commit"
fi

mkdir -p -- "$(dirname -- "$out")"
out_abs="$(CDPATH= cd -- "$(dirname -- "$out")" && pwd)/$(basename -- "$out")"

set -- \
	PATH="$gobin_dir:${PATH:-/usr/local/bin:/usr/bin:/bin}" \
	HOME="$home_dir" \
	TMPDIR="$tmp_dir" \
	LC_ALL=C \
	TZ=UTC \
	GOMODCACHE="$gomodcache" \
	GOCACHE="$gocache" \
	GOENV=off \
	GOWORK=off \
	GO111MODULE=on \
	GOPROXY="$goproxy" \
	GOSUMDB="$gosumdb" \
	GOTOOLCHAIN="$toolchain" \
	GOTELEMETRY=off \
	GOFIPS140=off \
	GOEXPERIMENT= \
	GODEBUG= \
	GOFLAGS= \
	CGO_ENABLED=0 \
	GOOS="$goos" \
	GOARCH="$goarch" \
	GOAMD64="$goamd64" \
	GOARM64="$goarm64" \
	GO386=sse2 \
	GOARM=7
if [ -n "${SYSTEMROOT:-}" ]; then
	set -- "$@" SYSTEMROOT="$SYSTEMROOT"
fi
if [ -n "${USERPROFILE:-}" ]; then
	set -- "$@" USERPROFILE="$USERPROFILE"
fi
if [ -n "${LOCALAPPDATA:-}" ]; then
	set -- "$@" LOCALAPPDATA="$LOCALAPPDATA"
fi

if [ -n "$buildtags" ]; then
	exec env -i "$@" "$go_bin" build \
		-C "$repo_root" \
		-mod=readonly \
		-pgo=off \
		-trimpath \
		-buildmode=exe \
		-compiler=gc \
		"-buildvcs=$buildvcs" \
		"-tags=$buildtags" \
		"-ldflags=$ldflags" \
		-o "$out_abs" \
		"$pkg"
fi

exec env -i "$@" "$go_bin" build \
	-C "$repo_root" \
	-mod=readonly \
	-pgo=off \
	-trimpath \
	-buildmode=exe \
	-compiler=gc \
	"-buildvcs=$buildvcs" \
	"-ldflags=$ldflags" \
	-o "$out_abs" \
	"$pkg"
