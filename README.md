# telegram-bot-mcp

A small local MCP server that gives Claude the whole [Telegram Bot API](https://core.telegram.org/bots/api) through two tools.
It runs over stdio (Claude Desktop, Claude Code), is a single Go binary, and talks only to `api.telegram.org`.

It is built for sending. Methods that receive updates or change where they go (`getUpdates`, `setWebhook`,
`deleteWebhook`, `getWebhookInfo`, `logOut`, `close`) are denied by default, so it can share a bot with whatever already
receives its updates (an n8n Telegram Trigger, for example) without stealing or breaking them. Methods that spend the
bot's Telegram Stars (`sendGift`, `giftPremiumSubscription`, `upgradeGift`, `transferGift`, `transferBusinessAccountStars`,
`refundStarPayment`, `editUserStarSubscription`) are denied too.

## Tools

| Tool | What it does |
| --- | --- |
| `call` | Calls any Bot API method by name with JSON params: `sendMessage` (HTML or MarkdownV2, entities, inline keyboards, link previews), `editMessageText`, `sendPoll`, `setMessageReaction`, `pinChatMessage`, `setMyCommands`, ... New API methods work without a new release. Files already on Telegram or on a URL go here as a `file_id` or URL string. |
| `upload` | Same, as `multipart/form-data` with up to 10 files. Each file is one of `{"text": "...", "filename": "report.md"}` (content Claude wrote), `{"base64": "...", "filename": "chart.png"}` (small binaries) or `{"path": "/Users/me/report.pdf"}` (a local file, streamed). Example: `{"method": "sendDocument", "params": {"chat_id": -100123, "caption": "Report"}, "files": {"document": {"text": "# Daily\n...", "filename": "daily.md"}}}`. For `sendMediaGroup`, name the files and reference them as `attach://<name>` in `media`. |

Rich messages (Bot API 10.2+): `call` with `sendRichMessage` and `rich_message: {"html": "<h2>Report</h2><table>...</table>"}`
(or `"markdown"`). Inline media is `rich_message.media: [{"id": "chart", "media": {"type": "photo", "media": "attach://chart"}}]`,
placed with `<img src="tg://photo?id=chart">`; send it through `upload` with `files: {"chart": {...}}` for a local or
generated image.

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
        "TELEGRAM_ALLOWED_METHODS": "sendMessage, editMessageText, sendDocument, sendPhoto"
      }
    }
  }
}
```

Without installing, `go run` builds and caches it on first start (Claude Desktop doesn't see your shell's `PATH`, so
use the absolute path to `go`; pin a version):

```json
"telegram": {
  "command": "/opt/homebrew/bin/go",
  "args": ["run", "github.com/igor-sirotin/telegram-bot-mcp@v0.1.0"],
  "env": { "TELEGRAM_ALLOWED_CHATS": "-1001234567890" }
}
```

Pin a tag or commit rather than `@main`: a branch is re-resolved on every start, so the server would update itself
(and need the network) each time Claude Desktop launches. Restart Claude Desktop afterwards. Don't pass the token as an argument: arguments are visible to every process in `ps`.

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
| `TELEGRAM_ALLOWED_CHATS` | any | Comma-separated chat and user ids (numeric, or `@channel`) that calls may target. See below. |
| `TELEGRAM_ALLOWED_METHODS` | any | Comma-separated method allowlist, e.g. `sendMessage,sendDocument,editMessageText`. |
| `TELEGRAM_DENIED_METHODS` | the list above | Methods that are always refused. Replaces the default list; an empty string denies nothing. |
| `TELEGRAM_UPLOAD_DIRS` | unset | Optional path list (`:`-separated) that `upload` may read local files from. Symlinks are resolved before the check; `/`, `/proc`, `/sys` and `/dev` are refused. |
| `TELEGRAM_MAX_UPLOAD_MB` | `50` | Total size limit per upload call (Telegram's own limit is 50 MB; raise it only for a local Bot API server). |
| `TELEGRAM_API_URL` | `https://api.telegram.org` | For a [local Bot API server](https://github.com/tdlib/telegram-bot-api) or tests. |

Method names are matched case-insensitively, as the Bot API does.

With `TELEGRAM_ALLOWED_CHATS` set:

- `chat_id` and `user_id` must be in the list. The server sends the canonical value it checked (`"-0100"` becomes `-100`,
  `@Channel` becomes `@channel`), and refuses keys like `Chat_ID`.
- `upload` requires a `chat_id`.
- `upload` may read local files by absolute path: anywhere except hidden files and folders (`.ssh`, `.aws`, `.env`,
  `.git`, ...) and `~/Library` (Keychains, and Claude Desktop's config with this server's token), or only under
  `TELEGRAM_UPLOAD_DIRS` if set. With neither setting, uploads by path are off and only inline `text`/`base64` content works.
- Calls with `inline_message_id`, and `answerInlineQuery`, `answerWebAppQuery`, `savePreparedInlineMessage` are refused:
  their destination isn't a chat id, so the list can't cover them.
- Methods with no target at all (`getMe`, `setMyCommands`, `answerCallbackQuery`, ...) still work.

Set it. Claude reads web pages, mail and documents, and any of them can carry a prompt injection; the chat list is what
keeps such text from sending your data to someone else's chat. Without it the server logs a warning at startup.
For an unattended job, also narrow `TELEGRAM_ALLOWED_METHODS` to what the job needs (e.g. `sendMessage,sendDocument`),
since admin methods (`deleteMessage`, `banChatMember`, `createChatInviteLink`, ...) are allowed by default.

## Security notes

- The token never reaches the model: it is only in the request URL path, it is replaced with `<token>` in every error,
  and its format is checked at startup so it can't change the path. `getWebhookInfo` is denied so the receiver's
  webhook URL isn't exposed either.
- Only HTTPS to the API (plain HTTP only to a loopback Bot API server); redirects are not followed.
- Uploads by path need a chat allowlist or `TELEGRAM_UPLOAD_DIRS`, take absolute paths only, resolve symlinks before
  checking, refuse hidden paths and `~/Library` unless folders are configured, read only regular files, re-check the opened file, never send more than the size limit, and never read
  `/proc`, `/sys` or `/dev` (`/proc/self/environ` would hold an env token). Inline content touches no files at all.
- No telemetry, no other network calls. Dependencies: the official [MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk)
  and the standard library. CI runs `go mod verify` and `govulncheck`; workflow actions are pinned to commit SHAs.
- Logs go to stderr; stdout is the MCP channel. Requests and message contents are never logged.

## Development

```sh
go test -race ./...   # tests run against a fake Bot API (httptest), never the real one
go vet ./...
```

Releases: push a `vX.Y.Z` tag; the Release workflow builds the binaries and attaches them with `SHA256SUMS`.
