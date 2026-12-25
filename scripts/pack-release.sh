#!/bin/sh
# Packs a folder into an archive that is the same for the same files and commit.
#
# Usage: scripts/pack-release.sh FOLDER
# Replaces FOLDER with FOLDER.zip if GOOS is windows, or else with FOLDER.tar.gz.
# 'webjjonku update' and webjjonku-gui read these archives, see internal/update.
set -eu

folder=${1:?usage: pack-release.sh FOLDER}
time=$(git log -1 --format=%ct HEAD)
cd -- "$(dirname -- "$folder")"
name=$(basename -- "$folder")

find "$name" -exec touch -h -d "@$time" {} +
if [ "${GOOS:-}" = windows ]; then
	find "$name" | LC_ALL=C sort | TZ=UTC zip -X -q "$name.zip" -@
else
	tar --sort=name --mtime="@$time" --owner=0 --group=0 --numeric-owner -cf "$name.tar" "$name"
	gzip -n "$name.tar"
fi
rm -rf -- "$name"
