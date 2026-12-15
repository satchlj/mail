#!/bin/sh
# Bare-metal Linux installer for Mail (by satchlj).
#
# Run from an unpacked release directory:
#   sudo ./install.sh [--prefix /usr/local] [--install-deps] [--no-systemd]
#
# Or install directly from a GitHub Release:
#   curl -fsSL https://raw.githubusercontent.com/satchlj/mail/main/deploy/linux/install.sh \
#     | sudo sh -s -- --from-github satchlj/mail [--version v0.1.0] [--install-deps]
set -eu

PREFIX=/usr/local
INSTALL_DEPS=0
NO_SYSTEMD=0
FROM_GITHUB=
VERSION=latest
TARGET_USER=${SUDO_USER:-$(id -un)}

while [ $# -gt 0 ]; do
	case "$1" in
		--prefix)       PREFIX=$2; shift 2 ;;
		--install-deps) INSTALL_DEPS=1; shift ;;
		--no-systemd)   NO_SYSTEMD=1; shift ;;
		--from-github)  FROM_GITHUB=$2; shift 2 ;;
		--version)      VERSION=$2; shift 2 ;;
		--user)         TARGET_USER=$2; shift 2 ;;
		-h|--help)
			sed -n '2,10p' "$0"
			exit 0
			;;
		*)
			echo "install.sh: unknown option: $1" >&2
			exit 2
			;;
	esac
done

detect_arch() {
	case "$(uname -m)" in
		x86_64|amd64)  echo amd64 ;;
		aarch64|arm64) echo arm64 ;;
		*) echo "install.sh: unsupported architecture: $(uname -m)" >&2; exit 1 ;;
	esac
}

install_system_deps() {
	if command -v apt-get >/dev/null 2>&1; then
		echo "==> Installing system packages via apt-get (notmuch, isync, msmtp, pipx)"
		apt-get update -qq
		apt-get install -y -qq notmuch isync msmtp ca-certificates pipx
	elif command -v dnf >/dev/null 2>&1; then
		echo "==> Installing system packages via dnf (notmuch, isync, msmtp, pipx)"
		dnf install -y -q notmuch isync msmtp ca-certificates pipx
	elif command -v pacman >/dev/null 2>&1; then
		echo "==> Installing system packages via pacman (notmuch, isync, msmtp, python-pipx)"
		pacman -Sy --noconfirm --needed notmuch isync msmtp ca-certificates python-pipx
	else
		echo "install.sh: unrecognized package manager; install notmuch, isync, msmtp, and lieer manually." >&2
	fi

	if command -v pipx >/dev/null 2>&1 && [ -n "$TARGET_USER" ] && [ "$TARGET_USER" != "root" ]; then
		if ! su - "$TARGET_USER" -c 'command -v gmi >/dev/null 2>&1'; then
			echo "==> Installing lieer (gmi) for $TARGET_USER via pipx"
			su - "$TARGET_USER" -c 'pipx install lieer' || \
				echo "note: pipx install lieer failed (only needed for Gmail accounts)" >&2
		fi
	fi
}

BUNDLE_DIR=
TMP_DIR=
cleanup() {
	[ -n "$TMP_DIR" ] && rm -rf "$TMP_DIR"
}
trap cleanup EXIT

if [ -n "$FROM_GITHUB" ]; then
	arch=$(detect_arch)
	TMP_DIR=$(mktemp -d)
	if [ "$VERSION" = "latest" ]; then
		api="https://api.github.com/repos/${FROM_GITHUB}/releases/latest"
		VERSION=$(curl -fsSL "$api" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n1)
		[ -n "$VERSION" ] || { echo "install.sh: could not resolve latest release for $FROM_GITHUB" >&2; exit 1; }
	fi
	base_url="https://github.com/${FROM_GITHUB}/releases/download/${VERSION}"
	archive="mail-${VERSION}-linux-${arch}.tar.gz"
	echo "==> Downloading ${archive} (${VERSION})"
	curl -fsSL "${base_url}/${archive}" -o "$TMP_DIR/$archive"
	curl -fsSL "${base_url}/SHA256SUMS" -o "$TMP_DIR/SHA256SUMS"
	(
		cd "$TMP_DIR"
		expected=$(awk -v f="$archive" '$2 == f || $2 == ("*" f) { print $1 }' SHA256SUMS)
		[ -n "$expected" ] || { echo "install.sh: $archive not listed in SHA256SUMS" >&2; exit 1; }
		actual=$(sha256sum "$archive" | awk '{ print $1 }')
		[ "$actual" = "$expected" ] || { echo "install.sh: checksum mismatch for $archive" >&2; exit 1; }
		tar -xzf "$archive"
	)
	BUNDLE_DIR="$TMP_DIR/mail-${VERSION}-linux-${arch}"
else
	script_dir=$(cd "$(dirname "$0")" && pwd)
	if [ -d "$script_dir/bin" ] && [ -d "$script_dir/web" ]; then
		BUNDLE_DIR="$script_dir"
	else
		echo "install.sh: run from an unpacked release directory (containing bin/ and web/) or pass --from-github <owner/repo>" >&2
		exit 1
	fi
fi

if [ "$INSTALL_DEPS" -eq 1 ]; then
	install_system_deps
fi

BIN_DIR="$PREFIX/bin"
WEB_DIR="$PREFIX/share/mail/web"
echo "==> Installing binaries into $BIN_DIR"
install -d "$BIN_DIR"
for bin in mail-api mail-sync mail-cli mail-mcp push-relay; do
	if [ -f "$BUNDLE_DIR/bin/$bin" ]; then
		install -m 0755 "$BUNDLE_DIR/bin/$bin" "$BIN_DIR/$bin"
	fi
done

echo "==> Installing web assets into $WEB_DIR"
install -d "$(dirname "$WEB_DIR")"
rm -rf "${WEB_DIR}.new"
cp -R "$BUNDLE_DIR/web" "${WEB_DIR}.new"
rm -rf "$WEB_DIR"
mv "${WEB_DIR}.new" "$WEB_DIR"

if [ "$NO_SYSTEMD" -eq 0 ] && [ -d /etc/systemd/system ] && [ -d "$BUNDLE_DIR/systemd" ]; then
	echo "==> Installing systemd unit templates into /etc/systemd/system"
	for unit in "$BUNDLE_DIR"/systemd/*.service; do
		[ -f "$unit" ] || continue
		dst="/etc/systemd/system/$(basename "$unit")"
		sed "s|/usr/local|$PREFIX|g" "$unit" > "$dst"
		chmod 0644 "$dst"
	done
	if command -v systemctl >/dev/null 2>&1; then
		systemctl daemon-reload || true
	fi
fi

cat <<EOF

Installed Mail binaries to $BIN_DIR and web UI to $WEB_DIR.

Next steps (run as your mail user, e.g. $TARGET_USER):
  1. Run the setup wizard:
       mail-sync init
     (Or non-interactively for scripts/agents:
       mail-sync init $TARGET_USER --non-interactive --public-origin https://mail.example.com --gmail you@gmail.com)
  2. Verify prerequisites & config:
       mail-sync doctor $TARGET_USER
  3. Enable and start the services:
       sudo systemctl enable --now mail-api@$TARGET_USER mail-sync@$TARGET_USER
  4. Put an authenticated HTTPS reverse proxy (Caddy, nginx, or Tailscale Serve) in front of 127.0.0.1:8377.
EOF
