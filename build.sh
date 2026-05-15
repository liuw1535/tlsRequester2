#!/usr/bin/env sh
set -eu

ROOT_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
BIN_DIR="$ROOT_DIR/bin"

mkdir -p "$BIN_DIR"

if [ -z "${GOCACHE:-}" ]; then
  export GOCACHE="$ROOT_DIR/.cache/go-build"
fi

if [ -z "${GOMODCACHE:-}" ]; then
  export GOMODCACHE="$ROOT_DIR/.cache/go-mod"
fi

if [ -z "${GOTMPDIR:-}" ]; then
  export GOTMPDIR="$ROOT_DIR/.cache/go-tmp"
fi

mkdir -p "$GOCACHE" "$GOMODCACHE" "$GOTMPDIR"

GO_BUILD_FLAGS="-trimpath -buildvcs=false"
GO_LDFLAGS="-s -w"

build_target() {
  goos="$1"
  goarch="$2"
  suffix="$3"
  exe="$4"

  echo "==> building ${goos}/${goarch}"

  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build \
    $GO_BUILD_FLAGS \
    -ldflags "$GO_LDFLAGS" \
    -o "$BIN_DIR/tls-requester-server_${suffix}${exe}" \
    "$ROOT_DIR/cmd/tls-requester-server"

  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build \
    $GO_BUILD_FLAGS \
    -ldflags "$GO_LDFLAGS" \
    -o "$BIN_DIR/tls-requester-cli_${suffix}${exe}" \
    "$ROOT_DIR/cmd/tls-requester-cli"
}

build_target linux amd64 linux_amd64 ""
build_target windows amd64 windows_amd64 ".exe"
build_target android arm64 android_arm64 ""

echo "==> done"
ls -lh "$BIN_DIR"/tls-requester-server_* "$BIN_DIR"/tls-requester-cli_*
