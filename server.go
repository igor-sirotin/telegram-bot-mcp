package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type CallInput struct {
	Method string         `json:"method" jsonschema:"Bot API method name, e.g. sendMessage, editMessageText, sendPoll, setMyCommands. See https://core.telegram.org/bots/api"`
	Params map[string]any `json:"params,omitempty" jsonschema:"method parameters exactly as in the Bot API docs; nested objects (reply_markup, entities, media, link_preview_options) are plain JSON"`
}

type UploadInput struct {
	Method string            `json:"method" jsonschema:"Bot API method that takes an InputFile, e.g. sendDocument, sendPhoto, sendVideo, sendAudio, sendMediaGroup"`
	Params map[string]any    `json:"params,omitempty" jsonschema:"other method parameters, e.g. chat_id, caption, parse_mode; for sendMediaGroup reference files as attach://<name> in media"`
	Files  map[string]string `json:"files" jsonschema:"form field (photo, document, ... or an attach:// name) to absolute local file path"`
}

// maxFiles matches the largest media group Telegram accepts.
const maxFiles = 10

func boolPtr(b bool) *bool { return &b }

func NewServer(c *Client, p *Policy) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "telegram-bot-mcp", Version: version}, nil)

	mcp.AddTool(s, &mcp.Tool{
		Name: "call",
		Description: "Call any Telegram Bot API method with JSON parameters and return its result. " +
			"Use this for sending and editing messages (rich formatting via parse_mode HTML or MarkdownV2, or entities), " +
			"polls, reactions, pins, chat and bot settings, and any other method. " +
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
		res, err := c.Call(ctx, in.Method, in.Params)
		return result(res, err), nil, nil
	})

	if len(p.UploadDirs) == 0 {
		return s // uploads are off until TELEGRAM_UPLOAD_DIRS names where files may come from
	}

	mcp.AddTool(s, &mcp.Tool{
		Name: "upload",
		Description: "Call a Telegram Bot API method that sends local files (multipart upload), " +
			"e.g. sendDocument with files {\"document\": \"/path/report.pdf\"}. Returns the method's result." +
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
		if _, ok := in.Params["chat_id"]; p.Chats != nil && !ok {
			return toolError(errors.New("chat_id is required while TELEGRAM_ALLOWED_CHATS is set")), nil, nil
		}
		if len(in.Files) == 0 {
			return toolError(errors.New("files is empty; use call for methods without local files")), nil, nil
		}
		if len(in.Files) > maxFiles {
			return toolError(fmt.Errorf("at most %d files per call", maxFiles)), nil, nil
		}
		files := make(map[string]string, len(in.Files))
		var total int64
		for field, path := range in.Files {
			if err := CheckFileField(field, in.Params); err != nil {
				return toolError(err), nil, nil
			}
			real, err := p.ResolveUpload(path)
			if err != nil {
				return toolError(err), nil, nil
			}
			if st, err := os.Stat(real); err == nil {
				total += st.Size()
			}
			files[field] = real
		}
		if total > p.MaxUploadBytes {
			return toolError(fmt.Errorf("files total %d bytes, over the %d byte limit", total, p.MaxUploadBytes)), nil, nil
		}
		res, err := c.Upload(ctx, in.Method, in.Params, files, p.MaxUploadBytes)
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
	if len(parts) == 0 {
		return ""
	}
	return " Policy: " + strings.Join(parts, "; ") + "."
}

func uploadNote(p *Policy) string {
	return policyNote(p) + fmt.Sprintf(" Files must be under %s, at most %d MB in total.", strings.Join(p.UploadDirs, ", "), p.MaxUploadBytes>>20)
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
