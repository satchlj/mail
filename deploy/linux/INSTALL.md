# Bare-Metal Linux Installation Guide (Human & AI-Agent Ready)

This guide sets up **Mail** (by satchlj) on a bare-metal Linux host (`amd64` or `arm64`) using `systemd`, `notmuch`, `lieer` (for Gmail), and `isync`/`msmtp` (for standard IMAP/SMTP).

> **For AI coding agents:** Run the steps below in order, prefer `--non-interactive` for `mail-sync init`, and loop on `mail-sync doctor <user> --json` until `"ok": true` (and address any `warn` items whose `fix` applies). Never bind `mail-api` to `0.0.0.0` without an authenticating reverse proxy.

---

## 1. Install Prerequisites

### Debian / Ubuntu
```sh
sudo apt-get update
sudo apt-get install -y notmuch isync msmtp ca-certificates pipx
# Only needed if connecting Gmail accounts:
pipx install lieer
pipx ensurepath
```

### Fedora / RHEL
```sh
sudo dnf install -y notmuch isync msmtp ca-certificates pipx
pipx install lieer
```

### Arch Linux
```sh
sudo pacman -Sy --needed notmuch isync msmtp ca-certificates python-pipx
pipx install lieer
```

Optional (only needed for PDF export): install `chromium` or `google-chrome`.

---

## 2. Install Binaries, Web UI, and Systemd Units

Recommended (downloads the latest GitHub Release tarball, verifies `SHA256SUMS`, and installs binaries + web UI + systemd units):
```sh
curl -fsSL https://raw.githubusercontent.com/satchlj/mail/main/deploy/linux/install.sh \
  | sudo sh -s -- --from-github satchlj/mail
```

Or from a manually downloaded release tarball:
```sh
tar -xzf mail-<version>-linux-amd64.tar.gz
cd mail-<version>-linux-amd64
sudo ./install.sh
```

Or build directly from a git checkout on the host (requires Go 1.24+ and Node 24+):
```sh
deploy/linux/package-release.sh
tar -xzf build/dist/mail-*-linux-*.tar.gz
cd mail-*-linux-*
sudo ./install.sh
```

This installs:
- `/usr/local/bin/{mail-api,mail-sync,mail-cli,mail-mcp}`
- `/usr/local/share/mail/web`
- `/etc/systemd/system/mail-api@.service`
- `/etc/systemd/system/mail-sync@.service`

---

## 3. Configure Accounts

Run as the non-root Linux user who will own the mailbox (replace `alice` with your username).

### Interactive wizard (humans)
```sh
mail-sync init
```

### Non-interactive setup (agents & automation)
```sh
mail-sync init alice \
  --non-interactive \
  --display-name "Alice Example" \
  --public-origin https://mail.example.com \
  --gmail alice@gmail.com \
  --imap work:alice@example.com:imap.example.com:smtp.example.com
```

You can pass `--gmail` and `--imap` multiple times:
- `--gmail <email>` or `--gmail <short_name>:<email>`
- `--imap <short_name>:<email>:<imap_host>:<smtp_host>[:<pass_cmd>]`

`init` atomically writes:
- `~/.config/unified-mail/<user>.json` (`0600`)
- `~/.config/unified-mail/<user>.mbsyncrc` and `<user>.msmtprc` (`0600`, for IMAP accounts)
- `~/.notmuch-config` (`0600`, preserved if already present)
- `~/.mail/.notmuch/hooks/post-new` (`0755`)
- Account maildir directories and `.gmailieer.json` files

---

## 4. Verify with `doctor`

Human-readable output:
```sh
mail-sync doctor alice
```

Machine-readable JSON output (recommended for agents):
```sh
mail-sync doctor alice --json
```

Every check reports `"status": "ok" | "warn" | "fail"` along with an actionable `"fix"` command. Exit code is `0` when there are no failures (`--strict` also fails on warnings).

---

## 5. Authenticate Mail Accounts

### IMAP accounts (`mbsync` / `msmtp`)
If you didn't specify a custom `--imap ...:<pass_cmd>`, write your IMAP/SMTP app password to the `0600` file created by `init`:
```sh
printf '%s\n' 'YOUR_APP_PASSWORD' > ~/.config/unified-mail/pass-alice-work
chmod 600 ~/.config/unified-mail/pass-alice-work
```

### Gmail accounts (`lieer`)
1. Create a Google Cloud OAuth 2.0 **Web application** client with the Gmail API enabled and add `https://<your-domain>/api/oauth/gmail/callback` as an Authorized Redirect URI (publish the consent screen to **Production** so refresh tokens don't expire after 7 days; unverified personal apps under 100 users do not need Google verification).
2. Start the API + reverse proxy (Step 6), open **Settings → Gmail OAuth**, upload the downloaded client JSON, and click **Connect** for each Gmail account.
   - *(Alternative CLI sign-in using a Desktop OAuth client over SSH port forwarding: `ssh -L 8080:127.0.0.1:8080 host` then `mail-sync auth alice`.)*

Run your first manual sync and verify:
```sh
mail-sync --config ~/.config/unified-mail/alice.json all
mail-sync doctor alice --strict
```

---

## 6. Start Services & Put HTTPS + Auth in Front

Enable both systemd services for your user:
```sh
sudo systemctl enable --now mail-api@alice mail-sync@alice
curl -fsS http://127.0.0.1:8377/api/health
```

`mail-api` intentionally binds only to `127.0.0.1:8377` and delegates authentication to your reverse proxy. See `examples/Caddyfile.example` for a minimal Caddy config with `basic_auth` (make sure `OPTIONS` preflights bypass auth if you plan to use the Android app, and set `flush_interval -1` so `/api/events` SSE streams immediately). Authelia, Authentik, nginx + `auth_request`, and Tailscale Serve all work out of the box.

---

## 7. Mobile & Notifications

- **Web Push (PWA):** Works automatically on HTTPS with zero external accounts—open **Settings → Notifications** in any modern browser to subscribe (VAPID keys are auto-generated on first request).
- **Android app:** Install the self-hosted APK (`com.satchlj.mail`), enter your server URL (e.g. `https://mail.example.com`), and choose Basic Auth, OIDC, or No Auth (for Tailscale/VPN).
