# telegram-bot-mcp

Local stdio MCP server for the Telegram Bot API (Go, official `github.com/modelcontextprotocol/go-sdk`). Used from Claude Desktop and Claude Code. Public repo.

- Two generic tools, `call` and `upload`. Don't add per-method tools: the point is full API coverage without code changes.
- Built for sending. Keep the update/webhook methods and the Stars-spending methods in `DefaultDenied`; updates are received elsewhere.
- Security model: `TELEGRAM_ALLOWED_CHATS` is the guard against prompt injection exfiltrating data. Any new param or method that names a destination other than `chat_id`/`user_id` must be covered by `Policy` (see `CheckTargets`, `inlineOnly`). Uploads by local path stay off unless `TELEGRAM_ALLOWED_CHATS` or `TELEGRAM_UPLOAD_DIRS` is set; inline text/base64 always works. Without `TELEGRAM_UPLOAD_DIRS`, hidden paths and `~/Library` are refused (`sensitivePath`): Claude Desktop's config there holds the token.
- `go vet ./...`, `go test -race ./...`, `gofmt`. CI runs all of them on PRs.
- Tests use the fake Bot API in `server_test.go`; never hit the real API in tests.
- stdout is the MCP channel: log to stderr only.
- The token comes from `TELEGRAM_BOT_TOKEN` or the macOS Keychain. Never commit tokens; never put the token in tool output or errors (see `Client.redact`).
- Keep dependencies to the MCP SDK and the standard library.
- Changes go through PRs against `main`. Releases: push a `vX.Y.Z` tag.
