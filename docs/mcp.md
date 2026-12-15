# `mail-mcp` — Model Context Protocol Server

`mail-mcp` exposes your self-hosted **Mail** (`mail-api`) instance over Streamable HTTP MCP with OAuth 2.0 Bearer Token protection (RS256 `at+jwt` verification + live token introspection + pinned username/subject).

## Security Model

- Reads cover all configured accounts (or a scoped account).
- Drafts and sends are pinned to a single `--account` configured at startup.
- Every request requires a valid OAuth token unless `--insecure-dev-no-auth` is explicitly passed on a loopback listen address (`127.0.0.1` / `::1`).
- Never bind `mail-mcp` directly to `0.0.0.0` without TLS and OAuth.

## Running

```sh
mail-mcp \
  --listen 127.0.0.1:8396 \
  --upstream http://127.0.0.1:8377 \
  --account work \
  --resource https://mail.example.com/mcp \
  --issuer https://auth.example.com \
  --client-id mail-mcp-client \
  --introspection-client-id mail-mcp-introspect \
  --client-secret-file /etc/mail-mcp/introspect.secret \
  --allowed-username alice
```

For local development/testing over loopback only:

```sh
mail-mcp --insecure-dev-no-auth --listen 127.0.0.1:8396 --upstream http://127.0.0.1:8377 --account work
```

All flags can also be set via `UNIFIED_MAIL_MCP_*` environment variables; run `mail-mcp --help` for the full list.
