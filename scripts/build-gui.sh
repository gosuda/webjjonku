#!/bin/sh
# Builds the control panel webjjonku-gui, with its web page inside.
#
# Usage: sh scripts/build-gui.sh [windows|macos|linux]
# The default is the system of this computer, and GOARCH chooses another processor.
# The result is in gui/build.
# WEBJJONKU_VERSION (such as v1.2.3) and WEBJJONKU_COMMIT name the version,
# as for scripts/repro-build.sh.
set -eu

cd -- "$(dirname -- "$0")/../gui"
export CGO_ENABLED=0
target=${1:-$(go env GOHOSTOS)}
[ "$target" != darwin ] || target=macos

flags=
set --
if [ -n "${WEBJJONKU_VERSION:-}" ]; then
	flags="-X gosuda.org/webjjonku/internal/cli.Version=$WEBJJONKU_VERSION"
	number=${WEBJJONKU_VERSION#v}
	set -- --version "${number%%-*}"
fi
if [ -n "${WEBJJONKU_COMMIT:-}" ]; then
	flags="$flags -X gosuda.org/webjjonku/internal/cli.Commit=$WEBJJONKU_COMMIT"
fi

# The page and its loader must come from the same Go version.
assets=$PWD/internal/webserver/assets
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
GOOS=js GOARCH=wasm go build -trimpath -ldflags "-s -w" -o "$work/main.wasm" ./cmd/webjjonku-gui
gzip -9 -n -c "$work/main.wasm" >"$assets/main.wasm.gz"
cp -f -- "$(go env GOROOT)/lib/wasm/wasm_exec.js" "$assets/wasm_exec.js"

# GOARCH is for the program. The tool itself runs on this computer.
GOBIN=$work GOOS=$(go env GOHOSTOS) GOARCH=$(go env GOHOSTARCH) \
	go install github.com/ironpark/ggui/cmd/ggui@v0.26.0
"$work/ggui" build \
	--config cmd/webjjonku-gui/ggui.toml --target "$target" --ldflags "$flags" "$@"
cp -f -- THIRD_PARTY_LICENSES.txt ../LICENSE build/
