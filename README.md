# Mail (by satchlj)

A fast, calm, self-hosted web and Android inbox that brings your **Gmail** and **IMAP** accounts together on top of [`notmuch`](https://notmuchmail.org/).

- **One inbox for Gmail & IMAP:** Syncs Gmail via [`lieer`](https://github.com/gauteh/lieer) (native Gmail API + labels) and any IMAP provider via [`isync`/`mbsync`](https://isync.sourceforge.io/) + `msmtp`, indexed locally in `notmuch`.
- **Fast Go backend + SvelteKit UI:** Keyboard-first desktop inbox, full-text notmuch search, snooze, sender blocklist/screener, rich & plain-text compose, drafts, thread/message PDF & EML export, and live SSE updates.
- **Built-in browser Gmail OAuth:** Connect and re-authorize Gmail accounts right from the Settings page—no SSH port forwarding needed on headless servers.
- **Web Push & self-hosted Android app:** Zero-dependency VAPID Web Push works in any modern browser/PWA, plus an optional Capacitor Android APK (`com.satchlj.mail`) supporting HTTP Basic Auth, OIDC/Authelia, or Tailscale/VPN.
- **Scriptable & agent-ready:** Ships with an interactive/non-interactive setup wizard (`mail-sync init`), structured diagnostics (`mail-sync doctor --json`), a JSON CLI (`mail-cli`), and an optional OAuth-protected MCP server (`mail-mcp`).

---

## Architecture

Mail ships as small, single-purpose Go binaries backed by standard Maildir + `notmuch` storage:

| Binary | Role |
|---|---|
| `mail-api` | Local HTTP API (`127.0.0.1:8377`) + static SvelteKit web UI + SSE revision stream |
| `mail-sync` | Periodic & IMAP-IDLE sync daemon (`lieer` + `mbsync` + `notmuch new`), snooze wake-up, sender screener, `init` wizard, and `doctor` |
| `mail-cli` | JSON-first CLI client for scripts and AI agents (HTTPS OAuth or `--ssh` tunnel) |
| `mail-mcp` | Optional Model Context Protocol (MCP) server for LLM clients |
| `push-relay` | Optional stateless FCM push wake-up relay for self-hosted Android deployments |

`mail-api` intentionally binds to `127.0.0.1` and delegates authentication to your reverse proxy (Caddy, nginx, Authelia, Authentik, or Tailscale Serve).

---

## Quick Start (Bare-Metal Linux)

See [deploy/linux/INSTALL.md](deploy/linux/INSTALL.md) (human & AI-agent ready) or [docs/self-hosting.md](docs/self-hosting.md) for the full walkthrough.

```sh
# 1. Install prerequisites (Debian/Ubuntu)
sudo apt-get update && sudo apt-get install -y notmuch isync msmtp ca-certificates pipx
pipx install lieer && pipx ensurepath   # only needed for Gmail accounts

# 2. Download & install binaries, web UI, and systemd units
curl -fsSL https://raw.githubusercontent.com/satchlj/mail/main/deploy/linux/install.sh \
  | sudo sh -s -- --from-github satchlj/mail

# 3. Run the setup wizard (or pass --non-interactive flags)
mail-sync init

# 4. Verify dependencies, permissions, and config
mail-sync doctor "$(whoami)"

# 5. Start the API and sync daemon
sudo systemctl enable --now "mail-api@$(whoami)" "mail-sync@$(whoami)"
```

Then put Caddy (see [deploy/linux/Caddyfile.example](deploy/linux/Caddyfile.example)), nginx, or Tailscale Serve in front of `127.0.0.1:8377`.

### Setting up with an AI agent?
Hand your coding agent [deploy/linux/INSTALL.md](deploy/linux/INSTALL.md). It uses `mail-sync init --non-interactive` and `mail-sync doctor --json` so the agent can configure accounts and verify every prerequisite deterministically.

---

## Building from Source

Requires Go 1.24+ and Node.js 24+:

```sh
# Build Linux release tarball (amd64 or arm64)
deploy/linux/package-release.sh amd64

# Run tests
go vet ./...
go test -race ./...
cd web && npm ci && npm test && npm run check
```

## Documentation

- [Bare-Metal Linux Install Guide (Human & Agent)](deploy/linux/INSTALL.md)
- [Self-Hosting Deep Dive (Gmail OAuth, Web Push, Reverse Proxy)](docs/self-hosting.md)
- [Android App (`com.satchlj.mail`)](ANDROID.md)
- [CLI Client (`mail-cli`)](cli/README.md)
- [MCP Server (`mail-mcp`)](docs/mcp.md)

## License

[MIT](LICENSE)
