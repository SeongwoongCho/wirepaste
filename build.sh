#!/bin/sh
# Builds every download into dist/. Needs Go 1.24 or newer, on any system.
#   ./build.sh [version]      ./build.sh agents   only the part for the server, enough for "go build" and "go test"
set -eu
cd "$(dirname "$0")"
export CGO_ENABLED=0
version=${1:-dev}
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
build() { GOOS=$1 GOARCH=$2 go build -trimpath -buildvcs=false -ldflags "-s -w -buildid= -X main.version=$version ${5:-}" -o "$3" "$4"; }

mkdir -p agents
for arch in amd64 arm64; do
    build linux $arch "$tmp/agent" ./agent
    go run ./tools/pack agent "$tmp/agent" agents/$arch.gz
done
[ "$version" != agents ] || exit 0
go run ./tools/pack resources "$version" resources_windows_amd64.syso

rm -rf dist; mkdir dist
pids=
bg() { "$@" & pids="$pids $!"; }
bg build windows amd64 dist/wirepaste.exe . "-H windowsgui"
for arch in amd64 arm64; do
    bg build darwin $arch "$tmp/mac-$arch" .
    bg build linux $arch "$tmp/linux-$arch" .
done
for p in $pids; do wait "$p"; done
go run ./tools/pack downloads "$version" dist "$tmp"
ls -l dist
