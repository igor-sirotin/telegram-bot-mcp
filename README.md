# telegram-bot-mcp

A small local MCP server that gives Claude the whole [Telegram Bot API](https://core.telegram.org/bots/api) through two tools.
It runs over stdio (Claude Desktop, Claude Code), is a single Go binary, and talks only to `api.telegram.org`.

It is built for sending. Methods that receive updates or change where they go (`getUpdates`, `setWebhook`,
`deleteWebhook`, `logOut`, `close`) are denied by default, so it can share a bot with whatever already receives its updates
(an n8n Telegram Trigger, for example) without stealing or breaking them.

## Tools

| Tool | What it does |
| --- | --- |
| `call` | Calls any Bot API method by name with JSON params: `sendMessage` (HTML or MarkdownV2, entities, inline keyboards, link previews), `editMessageText`, `sendPoll`, `setMessageReaction`, `pinChatMessage`, `setMyCommands`, ... New API methods work without a new release. Files already on Telegram or on a URL go here as a `file_id` or URL string. |
| `upload` | Same, as `multipart/form-data` with local files: `{"method": "sendDocument", "params": {"chat_id": -100123, "caption": "Report"}, "files": {"document": "/Users/me/report.pdf"}}`. For `sendMediaGroup`, name the files and reference them as `attach://<name>` in `media`. |

Both return Telegram's `result` as JSON, or the API error (`429 ... retry after 7s`) as a tool error.

## Install

```sh
go install github.com/igor-sirotin/telegram-bot-mcp@latest   # -> ~/go/bin/telegram-bot-mcp
```

Or download a binary from [Releases](https://github.com/igor-sirotin/telegram-bot-mcp/releases) (macOS and Linux, arm64 and amd64).

### Token

Put the bot token in the macOS Keychain, so it isn't in any config file:

```sh
security add-generic-password -a "$USER" -s telegram-bot-mcp -w   # prompts for the token
```

Or set `TELEGRAM_BOT_TOKEN` in the server's `env`. The env var wins when both exist.

### Claude Desktop

`~/Library/Application Support/Claude/claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "telegram": {
      "command": "/Users/me/go/bin/telegram-bot-mcp",
      "env": {
        "TELEGRAM_ALLOWED_CHATS": "-1001234567890, 123456789",
        "TELEGRAM_UPLOAD_DIRS": "/Users/me/Reports"
      }
    }
  }
}
```

Restart Claude Desktop afterwards.

### Claude Code

```sh
claude mcp add telegram --scope user \
  -e TELEGRAM_ALLOWED_CHATS=-1001234567890 \
  -- ~/go/bin/telegram-bot-mcp
```

## Configuration

All optional except the token.

| Variable | Default | Effect |
| --- | --- | --- |
| `TELEGRAM_BOT_TOKEN` | | Bot token from @BotFather. |
| `TELEGRAM_KEYCHAIN_SERVICE` | `telegram-bot-mcp` | macOS Keychain service to read the token from when `TELEGRAM_BOT_TOKEN` is unset. |
| `TELEGRAM_ALLOWED_CHATS` | any | Comma-separated `chat_id` values (numeric ids or `@channel`) that calls may target. Calls without `chat_id` are not restricted. |
| `TELEGRAM_ALLOWED_METHODS` | any | Comma-separated method allowlist, e.g. `sendMessage,sendDocument,editMessageText`. |
| `TELEGRAM_DENIED_METHODS` | `getUpdates,setWebhook,deleteWebhook,logOut,close` | Methods that are always refused. Set it to an empty string to deny nothing. |
| `TELEGRAM_UPLOAD_DIRS` | any file | Path list (`:`-separated) that `upload` may read from. Symlinks are resolved before the check. |
| `TELEGRAM_API_URL` | `https://api.telegram.org` | For a [local Bot API server](https://github.com/tdlib/telegram-bot-api) or tests. |

Method names are matched case-insensitively, as the Bot API does.

I recommend setting `TELEGRAM_ALLOWED_CHATS` and `TELEGRAM_UPLOAD_DIRS`: together they stop a prompt injection from
sending local files to a chat you don't own.

## Security notes

- The token never reaches the model: it is only in the request URL, and it is replaced with `<token>` in every error message.
- No telemetry, no other network calls. Dependencies: the official [MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk) and the standard library.
- Logs go to stderr; stdout is the MCP channel.

## Development

```sh
go test -race ./...   # tests run against a fake Bot API (httptest), never the real one
go vet ./...
```

Releases: push a `vX.Y.Z` tag; the Release workflow builds the binaries and attaches them with `SHA256SUMS`.
