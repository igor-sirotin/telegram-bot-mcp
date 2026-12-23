# telegram-bot-mcp

Stdio (and optional remote HTTP) MCP server for the Telegram Bot API (Go, official `github.com/modelcontextprotocol/go-sdk`). Used from Claude Desktop and Claude Code. Public repo.

- Two generic tools, `call` and `upload`. Don't add per-method tools: the point is full API coverage without code changes.
- Built for sending. Keep the update/webhook methods and the Stars-spending methods in `DefaultDenied`; updates are received elsewhere.
- Security model: `TELEGRAM_ALLOWED_CHATS` is the guard against prompt injection exfiltrating data. Any new param or method that names a destination or source chat must be covered by `Policy` (see `targetKeys`, `targetObjects`, `CheckTargets`, `inlineOnly`). Uploads by local path stay off unless `TELEGRAM_ALLOWED_CHATS` or `TELEGRAM_UPLOAD_DIRS` is set; inline text/base64 always works. Without `TELEGRAM_UPLOAD_DIRS`, hidden paths and `~/Library` are refused (`sensitivePath`): Claude Desktop's config there holds the token.
- HTTP mode (`http.go`, `-http`): Streamable HTTP plus a built-in, stateless single-owner OAuth server (DCR limited to Claude's callback, PKCE S256, owner password page, HMAC-signed client ids/codes/tokens). It forces `Policy.NoPaths` and `Policy.NoFetch` (nothing that makes Telegram fetch a URL: see `fileKeys`) and requires `TELEGRAM_ALLOWED_CHATS` and `TELEGRAM_ALLOWED_METHODS`; keep all of them. Replays revoke the grant (token family); grants and replays alert the owner chat. Never log tokens, codes or the password.
- `go vet ./...`, `go test -race ./...`, `gofmt`. CI runs all of them on PRs.
- Tests use the fake Bot API in `server_test.go` (`http_test.go` for HTTP mode); never hit the real API in tests.
- stdout is the MCP channel: log to stderr only.
- The token comes from `TELEGRAM_BOT_TOKEN` or the macOS Keychain. Never commit tokens; never put the token in tool output or errors (see `Client.redact`).
- Keep dependencies to the MCP SDK and the standard library.
- Changes go through PRs against `main`. Releases: push a `vX.Y.Z` tag.
