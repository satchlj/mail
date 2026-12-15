# Android App (`com.satchlj.mail`)

Mail ships an optional Capacitor Android app wrapping the SvelteKit frontend. By default, public builds are **self-hosted**: on first launch, the app prompts for your server URL (e.g. `https://mail.example.com`) and authentication mode (**HTTP Basic Auth**, **OIDC / Authelia**, or **None** for Tailscale/VPN), storing credentials in Android Keystore-backed `SecureStorage`.

## Installing a Release APK

Download the latest APK from GitHub Releases (or track `github.com/satchlj/mail` in [Obtainium](https://obtainium.imranr.dev/)).

## Building from Source

Prerequisites: Node.js 24+, JDK 21, and Android SDK (API 37).

```sh
cd web
npm ci
node scripts/build-android.mjs --self-hosted
./android/gradlew -p android assembleRelease
```

The APK is written to `web/android/app/build/outputs/apk/release/`.

### Signing Release APKs

Set environment variables before running `assembleRelease` (never commit keystores or passwords):

```sh
export ANDROID_KEYSTORE_FILE=/path/to/release.jks
export ANDROID_KEYSTORE_PASSWORD=...
export ANDROID_KEY_ALIAS=mail-release
export ANDROID_KEY_PASSWORD=...
./android/gradlew -p android assembleRelease
```

### Push Notifications (Optional)

- **Web Push (no Firebase needed):** works in the mobile browser PWA out of the box.
- **Android FCM with your own Firebase project:** place your `google-services.json` in `web/android/app/` before building and set `firebase_credentials` in your server's `config.json`.
- **Stateless push relay:** run `cmd/push-relay` with Firebase credentials and point your server's `push_relay_url` at it. The relay only forwards opaque wake-up signals (`kind: "new_mail"`, `thread_id`), never email metadata or content.

## Reverse Proxy CORS Note

The Capacitor WebView runs on origin `https://localhost`. `mail-api` allows `https://localhost` and `capacitor://localhost` by default (`native_origins`). If your reverse proxy enforces HTTP Basic Auth, allow `OPTIONS` preflight requests through to `mail-api` without authentication (see [deploy/linux/Caddyfile.example](deploy/linux/Caddyfile.example)).
