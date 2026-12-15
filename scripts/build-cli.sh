#!/bin/sh
# Standalone CLI client only: no backend binaries, CGO, or third-party packages.
set -eu
cd "$(dirname "$0")/.."
version=${MAIL_CLI_VERSION:-$(git rev-parse --short HEAD)}
mkdir -p build/cli
for target in darwin/arm64 darwin/amd64 linux/arm64 linux/amd64; do
    target_os=${target%/*}
    target_arch=${target#*/}
    CGO_ENABLED=0 GOOS="$target_os" GOARCH="$target_arch" go build -trimpath \
        -ldflags="-s -w -X main.version=$version" \
        -o "build/cli/mail-cli-$target_os-$target_arch" ./cmd/mail-cli
done
(cd build/cli && shasum -a 256 mail-cli-*) > build/cli/SHA256SUMS
printf 'Built laptop binaries in build/cli/\n'
