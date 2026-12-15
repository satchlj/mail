#!/bin/sh
# Build the Go server/sync/CLI/MCP binaries and static web frontend for Linux.
#   deploy/linux/build-linux.sh [amd64|arm64]
set -eu

repo=$(cd "$(dirname "$0")/../.." && pwd)
arch=${1:-$(uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')}
version=${UNIFIED_MAIL_VERSION:-$(git -C "$repo" rev-parse --short HEAD 2>/dev/null || echo dev)}
out=$repo/build/linux-$arch
mkdir -p "$out/bin"

echo "==> Building Go binaries (linux/$arch, version $version)"
(
	cd "$repo"
	for bin in mail-api mail-sync mail-cli mail-mcp push-relay; do
		CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath \
			-ldflags="-s -w -X main.version=$version" \
			-o "$out/bin/$bin" "./cmd/$bin"
	done
)

echo "==> Building static web frontend"
(
	cd "$repo/web"
	UNIFIED_MAIL_WEB_BUILD_DIR="$out/web" npm run build
)

echo "==> Built linux/$arch bundle in $out"
