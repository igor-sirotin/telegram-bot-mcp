# telegram-bot-mcp

Local stdio MCP server for the Telegram Bot API (Go, official `github.com/modelcontextprotocol/go-sdk`). Used from Claude Desktop and Claude Code. Public repo.

- Two generic tools, `call` and `upload`. Don't add per-method tools: the point is full API coverage without code changes.
- Built for sending. Keep `getUpdates`, `setWebhook`, `deleteWebhook`, `logOut`, `close` in the default deny list; updates are received elsewhere.
- `go vet ./...`, `go test -race ./...`, `gofmt`. CI runs all of them on PRs.
- Tests use the fake Bot API in `server_test.go`; never hit the real API in tests.
- stdout is the MCP channel: log to stderr only.
- The token comes from `TELEGRAM_BOT_TOKEN` or the macOS Keychain. Never commit tokens; never put the token in tool output or errors (see `Client.redact`).
- Keep dependencies to the MCP SDK and the standard library.
- Changes go through PRs against `main`. Releases: push a `vX.Y.Z` tag.
