# `mail-cli`

JSON-first command-line client for **Mail** (`mail-api`), designed for shell scripts and AI agents.

- Reads never mark mail as read.
- Mutating commands are never retried automatically.
- Structured JSON goes to `stdout`; JSON errors go to `stderr`.

## Building

```sh
# Current OS/arch
go build -o mail-cli ./cmd/mail-cli

# Cross-compile for macOS and Linux
scripts/build-cli.sh
```

## Configuration

Create `~/.config/unified-mail/config.json` (or pass `--url` / `--ssh` on each call):

```json
{
  "url": "https://mail.example.com",
  "issuer": "https://auth.example.com",
  "client_id": "mail-cli",
  "remote": "127.0.0.1:8377",
  "timeout": "180s"
}
```

### Authenticating

- **OIDC / Authelia:** `mail-cli auth login` (Authorization Code + PKCE; stores refresh token `0600` and refreshes silently).
- **SSH tunnel (no OIDC needed):** `mail-cli --ssh your-mail-host inbox` forwards over SSH to `127.0.0.1:8377`.

## Examples

```sh
mail-cli health
mail-cli inbox --limit 20
mail-cli search "from:alice@example.com tag:inbox"
mail-cli thread <thread-id> --text
mail-cli archive --thread <thread-id>
mail-cli draft save --account gmail --to bob@example.org --subject "Hello" --body "Draft text"
```

Run `mail-cli --help` for the complete command reference.
