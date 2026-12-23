package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type CallInput struct {
	Method string         `json:"method" jsonschema:"Bot API method name, e.g. sendMessage, editMessageText, sendPoll, setMyCommands. See https://core.telegram.org/bots/api"`
	Params map[string]any `json:"params,omitempty" jsonschema:"method parameters exactly as in the Bot API docs; nested objects (reply_markup, entities, media, link_preview_options) are plain JSON"`
}

type UploadInput struct {
	Method string                `json:"method" jsonschema:"Bot API method that takes an InputFile, e.g. sendDocument, sendPhoto, sendVideo, sendAudio, sendMediaGroup"`
	Params map[string]any        `json:"params,omitempty" jsonschema:"other method parameters, e.g. chat_id, caption, parse_mode; for sendMediaGroup reference files as attach://<name> in media"`
	Files  map[string]UploadFile `json:"files" jsonschema:"form field (photo, document, ... or an attach:// name) to the file to send"`
}

type UploadFile struct {
	Path     string `json:"path,omitempty" jsonschema:"absolute path of a local file"`
	Text     string `json:"text,omitempty" jsonschema:"file content as UTF-8 text, e.g. a report you wrote (CSV, Markdown, JSON)"`
	Base64   string `json:"base64,omitempty" jsonschema:"file content as standard base64, for small binary files"`
	Filename string `json:"filename,omitempty" jsonschema:"file name shown in Telegram, e.g. report.md; defaults to the path's base name, required for text and base64"`
}

// maxFiles matches the largest media group Telegram accepts.
const maxFiles = 10

func boolPtr(b bool) *bool { return &b }

func NewServer(c *Client, p *Policy) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{
		Name:        "telegram-bot-mcp",
		Title:       "Telegram",
		Description: "Send messages and files through a Telegram bot.",
		Version:     version,
		WebsiteURL:  "https://github.com/igor-sirotin/telegram-bot-mcp",
		Icons:       []mcp.Icon{{Source: iconURI, MIMEType: "image/svg+xml", Sizes: []string{"any"}}},
	}, nil)

	mcp.AddTool(s, &mcp.Tool{
		Name: "call",
		Description: "Call any Telegram Bot API method with JSON parameters and return its result. " +
			"Use this for sending and editing messages (rich formatting via parse_mode HTML or MarkdownV2, or entities), " +
			"polls, reactions, pins, chat and bot settings, and any other method. " +
			"For long formatted posts (headings, lists, tables, code blocks, expandable sections, inline photos) use sendRichMessage " +
			"with rich_message {\"html\": \"<h2>..</h2><ul><li>..</li></ul><table>..</table>\"} (or \"markdown\"); " +
			"inline media goes in rich_message.media as [{\"id\": \"x\", \"media\": {\"type\": \"photo\", \"media\": \"<url or file_id>\"}}] " +
			"and is placed with <img src=\"tg://photo?id=x\">; for a local image use upload with media \"attach://x\". " +
			"Files already on Telegram or reachable by URL can be passed as a file_id or URL string here; use upload for local files." +
			policyNote(p),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Call Telegram Bot API",
			DestructiveHint: boolPtr(true),
			OpenWorldHint:   boolPtr(true),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in CallInput) (*mcp.CallToolResult, any, error) {
		if err := p.CheckMethod(in.Method); err != nil {
			return toolError(err), nil, nil
		}
		if err := p.CheckTargets(in.Params); err != nil {
			return toolError(err), nil, nil
		}
		if err := p.CheckFetch(in.Method, in.Params); err != nil {
			return toolError(err), nil, nil
		}
		res, err := c.Call(ctx, in.Method, in.Params)
		return result(res, err), nil, nil
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "upload",
		Description: "Call a Telegram Bot API method that sends files (multipart upload). Each file is given exactly one of: " +
			"path (a local file), text (content you write, e.g. a report) or base64 (small binary content). " +
			"Example: sendDocument with params {\"chat_id\": ..., \"caption\": \"Report\"} and files " +
			"{\"document\": {\"text\": \"...\", \"filename\": \"report.md\"}}. Returns the method's result." +
			uploadNote(p),
		Annotations: &mcp.ToolAnnotations{
			Title:           "Upload files via Telegram Bot API",
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(true),
		},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in UploadInput) (*mcp.CallToolResult, any, error) {
		if err := p.CheckMethod(in.Method); err != nil {
			return toolError(err), nil, nil
		}
		if err := p.CheckTargets(in.Params); err != nil {
			return toolError(err), nil, nil
		}
		if err := p.CheckFetch(in.Method, in.Params); err != nil {
			return toolError(err), nil, nil
		}
		if _, ok := in.Params["chat_id"]; p.Chats != nil && !ok {
			return toolError(errors.New("chat_id is required while TELEGRAM_ALLOWED_CHATS is set")), nil, nil
		}
		if len(in.Files) == 0 {
			return toolError(errors.New("files is empty; use call for methods without files")), nil, nil
		}
		if len(in.Files) > maxFiles {
			return toolError(fmt.Errorf("at most %d files per call", maxFiles)), nil, nil
		}
		fieldNames := make([]string, 0, len(in.Files))
		for field := range in.Files {
			fieldNames = append(fieldNames, field)
		}
		sort.Strings(fieldNames) // stable part order
		parts := make([]UploadPart, 0, len(in.Files))
		var total int64
		for _, field := range fieldNames {
			if err := CheckFileField(field, in.Params); err != nil {
				return toolError(err), nil, nil
			}
			part, size, err := p.preparePart(field, in.Files[field])
			if err != nil {
				return toolError(fmt.Errorf("files.%s: %w", field, err)), nil, nil
			}
			total += size
			parts = append(parts, part)
		}
		if total > p.MaxUploadBytes {
			return toolError(fmt.Errorf("files total %d bytes, over the %d byte limit", total, p.MaxUploadBytes)), nil, nil
		}
		res, err := c.Upload(ctx, in.Method, in.Params, parts, p.MaxUploadBytes)
		return result(res, err), nil, nil
	})

	return s
}

func policyNote(p *Policy) string {
	var parts []string
	if len(p.Denied) > 0 {
		parts = append(parts, "denied methods: "+keys(p.Denied))
	}
	if p.Allowed != nil {
		parts = append(parts, "allowed methods: "+keys(p.Allowed))
	}
	if p.Chats != nil {
		parts = append(parts, "allowed chat_id values: "+keys(p.Chats))
	}
	if p.NoFetch {
		parts = append(parts, "no URLs for files or images (send them with upload, inline); link previews are off")
	}
	if len(parts) == 0 {
		return ""
	}
	return " Policy: " + strings.Join(parts, "; ") + "."
}

func uploadNote(p *Policy) string {
	note := policyNote(p) + fmt.Sprintf(" At most %d files, %d MB in total.", maxFiles, p.MaxUploadBytes>>20)
	switch {
	case !p.PathUploads():
		note += " Local paths are disabled on this server; pass text or base64."
	case len(p.UploadDirs) > 0:
		note += " Local paths must be under " + strings.Join(p.UploadDirs, ", ") + "."
	}
	return note
}

// preparePart turns one files entry into an UploadPart and its size.
func (p *Policy) preparePart(field string, f UploadFile) (UploadPart, int64, error) {
	set := 0
	for _, v := range []string{f.Path, f.Text, f.Base64} {
		if v != "" {
			set++
		}
	}
	if set != 1 {
		return UploadPart{}, 0, errors.New("give exactly one of path, text, base64")
	}
	part := UploadPart{Field: field}
	switch {
	case f.Path != "":
		real, st, err := p.ResolveUpload(f.Path)
		if err != nil {
			return UploadPart{}, 0, err
		}
		part.Path = real
		part.Info = st
		part.Filename = filepath.Base(real)
		if f.Filename != "" {
			part.Filename = f.Filename
		}
		return withFilename(part, st.Size())
	case f.Text != "":
		part.Data = []byte(f.Text)
	default:
		if int64(base64.StdEncoding.DecodedLen(len(f.Base64))) > p.MaxUploadBytes+3 {
			return UploadPart{}, 0, fmt.Errorf("base64 content is over the %d byte limit", p.MaxUploadBytes)
		}
		// Tolerate line-wrapped base64.
		clean := strings.Map(func(r rune) rune {
			if r == ' ' || r == '\n' || r == '\r' || r == '\t' {
				return -1
			}
			return r
		}, f.Base64)
		data, err := base64.StdEncoding.DecodeString(clean)
		if err != nil {
			return UploadPart{}, 0, fmt.Errorf("invalid base64: %w", err)
		}
		part.Data = data
	}
	if f.Filename == "" {
		return UploadPart{}, 0, errors.New("filename is required for text and base64 content")
	}
	part.Filename = f.Filename
	return withFilename(part, int64(len(part.Data)))
}

// invisible reports control, format (bidi marks, zero-width) and line or
// paragraph separator characters.
func invisible(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Bidi_Control)
}

// withFilename validates the name Telegram shows: a plain file name, no
// directories, control characters or bidi overrides (which can disguise an
// extension, e.g. "report\u202Efdp.exe").
func withFilename(part UploadPart, size int64) (UploadPart, int64, error) {
	name := part.Filename
	if name == "" || name == "." || name == ".." || len(name) > 255 || strings.ContainsAny(name, "/\\") ||
		strings.IndexFunc(name, invisible) >= 0 {
		return UploadPart{}, 0, fmt.Errorf("invalid filename %q", name)
	}
	return part, size, nil
}

func keys(m map[string]bool) string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

func toolError(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}},
	}
}

func result(res json.RawMessage, err error) *mcp.CallToolResult {
	if err != nil {
		return toolError(err)
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(res)}}}
}
