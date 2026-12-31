# telegram-bot-mcp

A small local MCP server that gives Claude the whole [Telegram Bot API](https://core.telegram.org/bots/api) through two tools.
It runs over stdio (Claude Desktop, Claude Code) or, for Claude on the web and cloud tasks, over HTTP with OAuth
([Remote (HTTP) mode](#remote-http-mode)). It is a single Go binary and talks only to `api.telegram.org`.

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
- `from_chat_id`, `sender_chat_id`, and `chat_id`/`user_id` inside `reply_parameters` and `scope`, are checked the
  same way (they read from, quote or target a chat).
- Calls with `inline_message_id` or `business_connection_id`, and `answerInlineQuery`, `answerWebAppQuery`, `savePreparedInlineMessage` are refused:
  their destination isn't a chat id, so the list can't cover them.
- Methods with no target at all (`getMe`, `setMyCommands`, `answerCallbackQuery`, ...) still work.

Set it. Claude reads web pages, mail and documents, and any of them can carry a prompt injection; the chat list is what
keeps such text from sending your data to someone else's chat. Without it the server logs a warning at startup.
For an unattended job, also narrow `TELEGRAM_ALLOWED_METHODS` to what the job needs (e.g. `sendMessage,sendDocument`),
since admin methods (`deleteMessage`, `banChatMember`, `createChatInviteLink`, ...) are allowed by default.

## Remote (HTTP) mode

`-http <addr>` serves the same tools over Streamable HTTP at `/mcp`, so Claude on the web, Claude cloud sessions and
scheduled tasks can use it as a custom connector. The server is its own small OAuth 2.1 authorization server for one
owner: Claude registers itself (dynamic client registration), you approve it once by typing the owner password on the
server's `/authorize` page, and Claude gets a 1-hour access token and a 30-day refresh token.

```sh
docker build -t telegram-bot-mcp .
docker run --env-file .env -p 127.0.0.1:8093:8093 telegram-bot-mcp   # default command: -http :8093, so publish on loopback only
```

Put it behind a TLS reverse proxy that sets `X-Forwarded-For`, then add `https://<host>/mcp` in Claude under Settings,
Connectors, Add custom connector.

| Variable | Effect |
| --- | --- |
| `TELEGRAM_MCP_PUBLIC_URL` | Required. The public origin, e.g. `https://mcp.example.com` (https only). |
| `TELEGRAM_MCP_SECRET` | Required, 32+ characters (`openssl rand -hex 32`). Signs client ids, codes and tokens. |
| `TELEGRAM_MCP_PASSWORD` | Required, 20+ characters, from a password generator. Typed on the authorize page. |
| `TELEGRAM_MCP_STATE_FILE` | Recommended. A file on a volume that keeps spent codes and refresh tokens and revoked grants across restarts. The server won't start if it can't read or write it. |
| `TELEGRAM_MCP_ALERT_CHAT` | Where approval and replay alerts go. Must be an allowed chat; defaults to the only allowed chat, if there is just one. |
| `TELEGRAM_MCP_TRUSTED_PROXIES` | Peers whose `X-Forwarded-For` is used for the client address. Default `127.0.0.1,::1`. Only the reverse proxy belongs here. |
| `TELEGRAM_MCP_STATIC_TOKEN` | Optional, 32+ characters. Also accepted as `Authorization: Bearer <token>`, for clients that send a fixed header instead of OAuth. Never expires; prefer OAuth. |

Values that look like an unfilled `.env` line (starting with `#`, `$(` or containing `openssl `) are refused, because
Docker Compose reads `KEY=   # comment` as the value `# comment`.

HTTP mode is stricter than stdio:

- `TELEGRAM_ALLOWED_CHATS` and `TELEGRAM_ALLOWED_METHODS` are both required; the server won't start without them.
- Nothing makes Telegram fetch a URL, so data can't leave in a query string even through an allowed chat. File params
  (`photo`, `document`, `media`, `rich_message.media`, ...) accept only a `file_id` or `attach://name`; rich messages
  may load media only by `tg://` reference (entities decoded first; `src`, `srcset`, `poster`, CSS `url()`, `<svg>`,
  `<link>` and the like are checked; Markdown images must point at `tg://`, reference definitions are refused); objects
  passed as JSON strings are refused; and `link_preview_options` is forced to `{"is_disabled": true}` on
  `sendMessage`, `editMessageText` and `sendRichMessage`. Send files inline with `upload`.
- Uploads by local path are off.
- `TELEGRAM_MAX_UPLOAD_MB` defaults to 5 (the request carries the file base64-encoded, and decoding holds several
  copies); request bodies are capped to match, and at most 4 `/mcp` requests run at once. Give the container about
  256 MB and `GOMEMLIMIT=200MiB`.
- Only Claude's callback (`https://claude.ai/api/mcp/auth_callback`, and the `claude.com` one) can be registered as a
  redirect URI, PKCE S256 is required, and codes and refresh tokens are single use with rotation. A replayed code or
  refresh token revokes that whole grant (RFC 9700) and alerts you; a refresh retried within 30 seconds (a lost
  response) gets fresh tokens instead.
- Every approved connection sends an alert to the alert chat, with the client and its address. If you didn't
  just connect, change the secret and the password.
- The authorize page refuses cross-site posts (`Sec-Fetch-Site`, else `Origin`), sends `frame-ancestors 'none'`, `no-store` and
  `no-referrer`, and tells you to continue only if you started the connection yourself: anyone can register a client,
  so never approve a link someone sent you.
- 5 wrong passwords from one address (IPv6: one /64) lock it out, with one more attempt every 3 minutes. There is no
  global lockout, so nobody can lock you out; a generated 20+ character password makes guessing hopeless anyway.
  `/mcp` allows bursts of 60 requests, then one a second.
- Signing keys are derived from the secret, the public URL and the password, so tokens are only valid on this server,
  and changing the secret or the password revokes every client and token.

Use a separate bot for it. Anyone with the password, or a token, can send what the allowed methods allow to the
allowed chats, and nothing else.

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

## License

[Apache License 2.0](LICENSE). Release binaries contain third-party Go packages; their licenses are in
`THIRD_PARTY_NOTICES.txt`, attached to each release and included in the Docker image.

Not affiliated with, endorsed by or connected to Telegram. The name is used only to say which API this works with.
