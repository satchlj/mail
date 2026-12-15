# Self-Hosting on Linux (Bare Metal + systemd)

For a concise, agent-ready runbook, see [deploy/linux/INSTALL.md](../deploy/linux/INSTALL.md). This document explains Gmail OAuth, reverse-proxy authentication, Web Push, and Android setup in detail.

## 1. Install system dependencies

```sh
sudo apt update
sudo apt install -y notmuch isync msmtp pipx ca-certificates
```

If you sync Gmail accounts (recommended — uses the Gmail API instead of IMAP):

```sh
pipx install lieer
pipx ensurepath
```

Optional: install Chromium (`sudo apt install -y chromium`) if you want thread/message **PDF export**. Everything else works without it.

> **Xapian check:** Run `notmuch --version`. Debian/Ubuntu LTS ships Xapian 1.4.x, which works as-is.

## 2. Install binaries and systemd units

Install from a GitHub Release tarball (recommended):

```sh
curl -fsSL https://raw.githubusercontent.com/satchlj/mail/main/deploy/linux/install.sh \
  | sudo sh -s -- --from-github satchlj/mail
```

Or build from source on macOS or Linux (requires Go 1.24+ and Node 24+):

```sh
deploy/linux/package-release.sh amd64   # or arm64
tar -xzf build/dist/mail-*-linux-amd64.tar.gz
cd mail-*-linux-amd64
sudo ./install.sh
```

## 3. Configure an instance

Run the interactive setup wizard as your mail user (e.g. `alice`):

```sh
mail-sync init
```

Or non-interactively:

```sh
mail-sync init alice \
  --non-interactive \
  --display-name "Alice Example" \
  --public-origin https://mail.example.com \
  --gmail alice@gmail.com \
  --imap work:alice@example.com:imap.example.com:smtp.example.com
```

Verify everything before starting services:

```sh
mail-sync doctor alice
# Or structured JSON for scripts / agents:
mail-sync doctor alice --json
```

## 4. Enable the systemd services

```sh
sudo systemctl enable --now mail-api@alice mail-sync@alice
journalctl -u mail-api@alice -u mail-sync@alice -f
```

## 5. Put a reverse proxy with authentication in front

`mail-api` binds to `127.0.0.1:8377` and intentionally has no built-in login. **Never expose it publicly without authentication in front.**

Options:
- **Caddy with HTTP Basic Auth** — see [deploy/linux/Caddyfile.example](../deploy/linux/Caddyfile.example).
- **Authelia / Authentik / Cloudflare Access** — put SSO forward-auth in front of `127.0.0.1:8377`.
- **Tailscale Serve** — keep it private to your tailnet (`tailscale serve https / http://127.0.0.1:8377`).

## 6. Connect Gmail accounts in the browser

Because Google deleted Lieer's built-in OAuth client, each self-hoster uses their own personal Google Cloud OAuth client (free; no CASA assessment required for personal use):

1. Open [Google Cloud Console](https://console.cloud.google.com/) and create a project.
2. Enable the **Gmail API** (**APIs & Services → Library → Gmail API → Enable**).
3. Configure **Google Auth Platform → Branding** and **Audience → Publish app** (production keeps refresh tokens from expiring every 7 days; ignore the "requires verification" banner for personal use under 100 users).
4. Under **Google Auth Platform → Clients → Create client**, choose **Web application**.
5. Add the Authorized Redirect URI shown on your Mail **Settings → Gmail sign-in** card:
   `https://<your-domain>/api/oauth/gmail/callback`
6. Download the client JSON, open **Settings → Gmail sign-in**, paste/save the JSON, and click **Sign in with Google** for each Gmail account.
   - Click **Advanced → Go to <your app>** on Google's unverified-app screen.
   - Tokens are written atomically (`0600`) to `<mail_root>/<lieer_dir>/.credentials.gmailieer.json` and sync starts automatically.

## 7. Mobile access & notifications

### Option A: PWA + Web Push (iOS, Android, Desktop)
1. Open `https://<your-domain>` in your mobile browser and add it to your Home Screen.
2. Open **Settings → Browser notifications → Enable**.
3. The server auto-generates a VAPID P-256 keypair in `<state_dir>/vapid.json` (`0600`) and delivers end-to-end encrypted (`aes128gcm`) push alerts directly from your server — no Firebase or third-party push server needed.

### Option B: Native Android APK (`com.satchlj.mail`)
Download the release APK from GitHub Releases (works cleanly with [Obtainium](https://obtainium.imranr.dev/)) or build it yourself — see [ANDROID.md](../ANDROID.md).

The app supports **HTTP Basic Auth (Caddy/nginx)**, **None (Tailscale/VPN)**, and **OIDC / Authelia** at runtime.

For Android FCM push notifications, choose one of:
- **Own Firebase project:** set `firebase_credentials` in `config.json` and place your `google-services.json` in `web/android/app/` before building the APK.
- **Stateless push relay:** set `push_relay_url` in `config.json` to a running `push-relay` instance (`cmd/push-relay`). Only an opaque wake-up (`kind: "new_mail"`, `thread_id`) is sent to the relay — never sender, subject, or body.
