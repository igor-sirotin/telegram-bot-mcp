package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const testToken = "123456:TEST-token"

// fakeTelegram records requests and answers like the Bot API.
type fakeTelegram struct {
	mu       sync.Mutex
	requests []recorded
}

type recorded struct {
	Path   string
	JSON   map[string]any
	Fields map[string]string
	Files  map[string]string // field -> "filename:content"
}

func (f *fakeTelegram) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec := recorded{Path: r.URL.Path, Fields: map[string]string{}, Files: map[string]string{}}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		for k, v := range r.MultipartForm.Value {
			rec.Fields[k] = v[0]
		}
		for k, fh := range r.MultipartForm.File {
			fd, _ := fh[0].Open()
			b, _ := io.ReadAll(fd)
			fd.Close()
			rec.Files[k] = fh[0].Filename + ":" + string(b)
		}
	} else {
		_ = json.NewDecoder(r.Body).Decode(&rec.JSON)
	}
	f.mu.Lock()
	f.requests = append(f.requests, rec)
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if !strings.HasPrefix(r.URL.Path, "/bot"+testToken+"/") {
		w.WriteHeader(401)
		io.WriteString(w, `{"ok":false,"error_code":401,"description":"Unauthorized"}`)
		return
	}
	switch strings.ToLower(strings.TrimPrefix(r.URL.Path, "/bot"+testToken+"/")) { // the Bot API is case-insensitive
	case "sendmessage", "senddocument", "sendmediagroup":
		io.WriteString(w, `{"ok":true,"result":{"message_id":42,"chat":{"id":-100}}}`)
	case "flood":
		w.WriteHeader(429)
		io.WriteString(w, `{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 7","parameters":{"retry_after":7}}`)
	default:
		w.WriteHeader(400)
		io.WriteString(w, `{"ok":false,"error_code":400,"description":"Bad Request: method not found"}`)
	}
}

func setup(t *testing.T, env map[string]string) (*mcp.ClientSession, *fakeTelegram) {
	t.Helper()
	fake := &fakeTelegram{}
	ts := httptest.NewServer(fake)
	t.Cleanup(ts.Close)

	policy, err := PolicyFromEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(NewClient(ts.URL, testToken), policy)
	st, ct := mcp.NewInMemoryTransports()
	ctx := context.Background()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs, fake
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String(), res.IsError
}

func TestListTools(t *testing.T) {
	cs, _ := setup(t, nil)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "call,upload" {
		t.Fatalf("tools = %v", names)
	}
}

func TestCallSendMessage(t *testing.T) {
	cs, fake := setup(t, nil)
	out, isErr := callTool(t, cs, "call", map[string]any{
		"method": "sendMessage",
		"params": map[string]any{
			"chat_id":      -1001234567890,
			"text":         "<b>Daily</b> report",
			"parse_mode":   "HTML",
			"reply_markup": map[string]any{"inline_keyboard": [][]map[string]any{{{"text": "Open", "url": "https://example.com"}}}},
		},
	})
	if isErr {
		t.Fatalf("error: %s", out)
	}
	if !strings.Contains(out, `"message_id":42`) {
		t.Fatalf("result = %s", out)
	}
	req := fake.requests[0]
	if req.Path != "/bot"+testToken+"/sendMessage" {
		t.Fatalf("path = %s", req.Path)
	}
	if req.JSON["chat_id"].(float64) != -1001234567890 || req.JSON["parse_mode"] != "HTML" {
		t.Fatalf("body = %v", req.JSON)
	}
	if _, ok := req.JSON["reply_markup"].(map[string]any); !ok {
		t.Fatalf("reply_markup not passed as an object: %v", req.JSON["reply_markup"])
	}
}

func TestAPIErrors(t *testing.T) {
	cs, _ := setup(t, nil)
	out, isErr := callTool(t, cs, "call", map[string]any{"method": "flood"})
	if !isErr || !strings.Contains(out, "retry after 7s") {
		t.Fatalf("got %v %s", isErr, out)
	}
	out, isErr = callTool(t, cs, "call", map[string]any{"method": "noSuchMethod"})
	if !isErr || !strings.Contains(out, "method not found") {
		t.Fatalf("got %v %s", isErr, out)
	}
}

func TestDefaultDeny(t *testing.T) {
	cs, fake := setup(t, nil)
	for _, m := range []string{"getUpdates", "GETUPDATES", "setWebhook", "deleteWebhook", "logOut", "close"} {
		out, isErr := callTool(t, cs, "call", map[string]any{"method": m})
		if !isErr || !strings.Contains(out, "denied") {
			t.Fatalf("%s: got %v %s", m, isErr, out)
		}
	}
	for _, m := range []string{"../sendMessage", "sendMessage?x=1", ""} {
		if _, isErr := callTool(t, cs, "call", map[string]any{"method": m}); !isErr {
			t.Fatalf("%q accepted", m)
		}
	}
	if len(fake.requests) != 0 {
		t.Fatalf("denied calls reached Telegram: %v", fake.requests)
	}
}

func TestAllowlists(t *testing.T) {
	cs, fake := setup(t, map[string]string{
		"TELEGRAM_ALLOWED_METHODS": "sendMessage, sendDocument",
		"TELEGRAM_ALLOWED_CHATS":   "-100, @mychannel",
	})
	if out, isErr := callTool(t, cs, "call", map[string]any{"method": "sendPoll", "params": map[string]any{"chat_id": -100}}); !isErr {
		t.Fatalf("sendPoll allowed: %s", out)
	}
	if out, isErr := callTool(t, cs, "call", map[string]any{"method": "sendMessage", "params": map[string]any{"chat_id": 555, "text": "x"}}); !isErr || !strings.Contains(out, "TELEGRAM_ALLOWED_CHATS") {
		t.Fatalf("chat 555 allowed: %s", out)
	}
	for _, chat := range []any{-100, "-100", "@mychannel"} {
		if out, isErr := callTool(t, cs, "call", map[string]any{"method": "sendmessage", "params": map[string]any{"chat_id": chat, "text": "x"}}); isErr {
			t.Fatalf("chat %v rejected: %s", chat, out)
		}
	}
	if len(fake.requests) != 3 {
		t.Fatalf("requests = %d", len(fake.requests))
	}
}

func TestDeniedOverride(t *testing.T) {
	p, err := PolicyFromEnv(func(k string) (string, bool) {
		if k == "TELEGRAM_DENIED_METHODS" {
			return "", true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.CheckMethod("getUpdates"); err != nil {
		t.Fatal(err)
	}
}

func TestUpload(t *testing.T) {
	dir := t.TempDir()
	report := filepath.Join(dir, "report.txt")
	os.WriteFile(report, []byte("hello"), 0o600)
	outside := filepath.Join(t.TempDir(), "secret.txt")
	os.WriteFile(outside, []byte("secret"), 0o600)
	link := filepath.Join(dir, "link.txt")
	os.Symlink(outside, link)

	cs, fake := setup(t, map[string]string{"TELEGRAM_UPLOAD_DIRS": dir})

	out, isErr := callTool(t, cs, "upload", map[string]any{
		"method": "sendDocument",
		"params": map[string]any{"chat_id": -100, "caption": "Report", "reply_markup": map[string]any{"inline_keyboard": []any{}}},
		"files":  map[string]string{"document": report},
	})
	if isErr {
		t.Fatalf("upload failed: %s", out)
	}
	req := fake.requests[0]
	if req.Files["document"] != "report.txt:hello" {
		t.Fatalf("files = %v", req.Files)
	}
	if req.Fields["chat_id"] != "-100" || req.Fields["caption"] != "Report" || req.Fields["reply_markup"] != `{"inline_keyboard":[]}` {
		t.Fatalf("fields = %v", req.Fields)
	}

	for _, p := range []string{outside, link, dir, filepath.Join(dir, "missing")} {
		out, isErr := callTool(t, cs, "upload", map[string]any{
			"method": "sendDocument",
			"params": map[string]any{"chat_id": -100},
			"files":  map[string]string{"document": p},
		})
		if !isErr {
			t.Fatalf("%s uploaded: %s", p, out)
		}
	}
	if len(fake.requests) != 1 {
		t.Fatalf("requests = %d", len(fake.requests))
	}
}

func TestMediaGroupAttach(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.png")
	os.WriteFile(a, []byte("A"), 0o600)
	cs, fake := setup(t, nil)
	out, isErr := callTool(t, cs, "upload", map[string]any{
		"method": "sendMediaGroup",
		"params": map[string]any{"chat_id": -100, "media": []any{map[string]any{"type": "photo", "media": "attach://one"}}},
		"files":  map[string]string{"one": a},
	})
	if isErr {
		t.Fatal(out)
	}
	req := fake.requests[0]
	if req.Files["one"] != "a.png:A" || !strings.Contains(req.Fields["media"], "attach://one") {
		t.Fatalf("req = %+v", req)
	}
}

func TestTokenRedacted(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", testToken) // nothing listens there
	_, err := c.Call(context.Background(), "sendMessage", nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if strings.Contains(err.Error(), testToken) || !strings.Contains(err.Error(), "<token>") {
		t.Fatalf("error leaks token or lost URL: %v", err)
	}
}

func TestLoadToken(t *testing.T) {
	tok, err := loadToken(func(k string) (string, bool) {
		if k == "TELEGRAM_BOT_TOKEN" {
			return " abc \n", true
		}
		return "", false
	})
	if err != nil || tok != "abc" {
		t.Fatalf("%q %v", tok, err)
	}
}
