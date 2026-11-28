#!/usr/bin/env bash
# Verifies bit-for-bit build reproducibility by building HEAD from two
# independent clean git checkouts with separate Go build caches and comparing
# their SHA-256 digests.
#
# Usage: [GOOS=linux] [GOARCH=amd64] scripts/verify-repro.sh [PACKAGE]
set -euo pipefail

repo_root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
pkg=${1:-./cmd/webjjonku}
target_os=${GOOS:-linux}
target_arch=${GOARCH:-amd64}
target_goamd64=${GOAMD64:-}
target_goarm64=${GOARM64:-}
gomodcache=$(go env GOMODCACHE)

work=$(mktemp -d "${TMPDIR:-/tmp}/webjjonku-repro.XXXXXX")
cleanup() {
	status=$?
	trap - EXIT
	rm -rf -- "$work" || true
	exit "$status"
}
trap cleanup EXIT

sha256_file() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum -- "$1" | awk '{ print $1 }'
	else
		shasum -a 256 -- "$1" | awk '{ print $1 }'
	fi
}

head_sha=$(git -C "$repo_root" rev-parse HEAD)
go -C "$repo_root" mod download

build_isolated() {
	local slot="$1"
	local clone_dir="$work/$slot/src"
	local cache_dir="$work/$slot/gocache"
	local out_bin="$work/$slot/webjjonku"
	[ "$target_os" = "windows" ] && out_bin="${out_bin}.exe"

	mkdir -p -- "$work/$slot" "$cache_dir"
	git clone --local --no-hardlinks --no-checkout --quiet "$repo_root" "$clone_dir"
	git -C "$clone_dir" fetch --tags --quiet "$repo_root"
	git -C "$clone_dir" checkout --detach --quiet "$head_sha"

	GOOS="$target_os" \
	GOARCH="$target_arch" \
	GOAMD64="$target_goamd64" \
	GOARM64="$target_goarm64" \
	GOMODCACHE="$gomodcache" \
	GOCACHE="$cache_dir" \
		"$clone_dir/scripts/repro-build.sh" "$out_bin" "$pkg"

	printf '%s\n' "$out_bin"
}

bin_a=$(build_isolated a)
bin_b=$(build_isolated b)

sha_a=$(sha256_file "$bin_a")
sha_b=$(sha256_file "$bin_b")

printf 'commit:  %s\n' "$head_sha"
printf 'target:  %s/%s (%s)\n' "$target_os" "$target_arch" "$pkg"
printf 'build A: %s\n' "$sha_a"
printf 'build B: %s\n' "$sha_b"

if [ "$sha_a" != "$sha_b" ]; then
	printf 'reproducible build mismatch between isolated checkouts\n' >&2
	go version -m "$bin_a" >&2 || true
	go version -m "$bin_b" >&2 || true
	exit 1
fi

go version -m "$bin_a" | awk '$1 == "mod" || ($1 == "build" && $2 ~ /^(GOAMD64|GOARM64|vcs\.revision|vcs\.modified)/) { print }'
printf 'reproducible build verified (bit-for-bit identical)\n'
