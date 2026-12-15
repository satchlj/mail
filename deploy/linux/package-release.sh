#!/bin/sh
# Build a distributable Linux release tarball + SHA256SUMS.
#   deploy/linux/package-release.sh [amd64|arm64|all]
set -eu

repo=$(cd "$(dirname "$0")/../.." && pwd)
target=${1:-$(uname -m | sed -e 's/x86_64/amd64/' -e 's/aarch64/arm64/')}
version=${UNIFIED_MAIL_VERSION:-$(git -C "$repo" describe --tags --always 2>/dev/null || echo dev)}
dist=$repo/build/dist
mkdir -p "$dist"

package_arch() {
	arch=$1
	UNIFIED_MAIL_VERSION="$version" "$repo/deploy/linux/build-linux.sh" "$arch"
	stage=$repo/build/linux-$arch
	mkdir -p "$stage/systemd" "$stage/examples"
	cp "$repo/deploy/linux/mail-api@.service" "$stage/systemd/"
	cp "$repo/deploy/linux/mail-sync@.service" "$stage/systemd/"
	cp "$repo/deploy/linux/Caddyfile.example" "$stage/examples/"
	cp "$repo/deploy/linux/config.example.json" "$stage/examples/"
	cp "$repo/deploy/linux/install.sh" "$stage/install.sh"
	cp "$repo/deploy/linux/INSTALL.md" "$stage/INSTALL.md"
	chmod +x "$stage/install.sh"

	name="mail-${version}-linux-${arch}"
	tarball="$dist/${name}.tar.gz"
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	ln -s "$stage" "$tmp/$name"
	tar -C "$tmp" -chzf "$tarball" "$name"
	rm -rf "$tmp"
	trap - EXIT
	echo "==> Packed $tarball"
}

case "$target" in
	all)
		package_arch amd64
		package_arch arm64
		;;
	amd64|arm64)
		package_arch "$target"
		;;
	*)
		echo "usage: $0 [amd64|arm64|all]" >&2
		exit 2
		;;
esac

(
	cd "$dist"
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum mail-"${version}"-linux-*.tar.gz > SHA256SUMS
	else
		shasum -a 256 mail-"${version}"-linux-*.tar.gz > SHA256SUMS
	fi
)
echo "==> Wrote $dist/SHA256SUMS"
