package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const testToken = "123456:AAE-test_token_for_unit_tests"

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
	client, err := NewClient(ts.URL, testToken)
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(client, policy)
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

func toolNames(t *testing.T, cs *mcp.ClientSession) string {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return strings.Join(names, ",")
}

// paths encodes files given by local path: {"field": {"path": "..."}}.
type paths map[string]string

func (p paths) MarshalJSON() ([]byte, error) {
	m := map[string]map[string]string{}
	for k, v := range p {
		m[k] = map[string]string{"path": v}
	}
	return json.Marshal(m)
}

func TestListTools(t *testing.T) {
	cs, _ := setup(t, nil)
	if got := toolNames(t, cs); got != "call,upload" {
		t.Fatalf("tools = %s", got)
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
	for _, m := range []string{"getUpdates", "GETUPDATES", "setWebhook", "deleteWebhook", "getWebhookInfo", "logOut", "close", "sendGift", "transferBusinessAccountStars"} {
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
		"files":  paths{"document": report},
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
			"files":  paths{"document": p},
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
	cs, fake := setup(t, map[string]string{"TELEGRAM_UPLOAD_DIRS": dir})
	out, isErr := callTool(t, cs, "upload", map[string]any{
		"method": "sendMediaGroup",
		"params": map[string]any{"chat_id": -100, "media": []any{map[string]any{"type": "photo", "media": "attach://one"}}},
		"files":  paths{"one": a},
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
	c, err := NewClient("http://127.0.0.1:1", testToken) // nothing listens there
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Call(context.Background(), "sendMessage", nil)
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

func TestTargetsCanonicalised(t *testing.T) {
	cs, fake := setup(t, map[string]string{"TELEGRAM_ALLOWED_CHATS": "-100, 777, @MyChannel"})
	for _, chat := range []any{"-0100", " -100 ", "@mychannel", "@MYCHANNEL"} {
		if out, isErr := callTool(t, cs, "call", map[string]any{"method": "sendMessage", "params": map[string]any{"chat_id": chat, "text": "x"}}); isErr {
			t.Fatalf("chat %q rejected: %s", chat, out)
		}
	}
	got := []any{}
	for _, r := range fake.requests {
		got = append(got, r.JSON["chat_id"])
	}
	want := []any{float64(-100), float64(-100), "@mychannel", "@mychannel"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sent chat_ids %v, want %v", got, want)
		}
	}
}

func TestTargetsRefused(t *testing.T) {
	cs, fake := setup(t, map[string]string{"TELEGRAM_ALLOWED_CHATS": "-100, 777"})
	cases := []map[string]any{
		{"method": "sendMessage", "params": map[string]any{"chat_id": 1.5, "text": "x"}},
		{"method": "sendMessage", "params": map[string]any{"chat_id": 1e300, "text": "x"}},
		{"method": "sendMessage", "params": map[string]any{"chat_id": "-100abc", "text": "x"}},
		{"method": "sendMessage", "params": map[string]any{"chat_id": true, "text": "x"}},
		{"method": "sendMessage", "params": map[string]any{"chat_id": []any{-100}, "text": "x"}},
		{"method": "sendMessage", "params": map[string]any{"Chat_ID": 555, "chat_id": -100, "text": "x"}},
		{"method": "banChatMember", "params": map[string]any{"chat_id": -100, "user_id": 555}},
		{"method": "editMessageText", "params": map[string]any{"inline_message_id": "abc", "text": "x"}},
		{"method": "answerWebAppQuery", "params": map[string]any{"web_app_query_id": "q", "result": map[string]any{}}},
		{"method": "answerInlineQuery", "params": map[string]any{"inline_query_id": "q", "results": []any{}}},
	}
	for _, c := range cases {
		if out, isErr := callTool(t, cs, "call", c); !isErr {
			t.Fatalf("%v allowed: %s", c, out)
		}
	}
	if out, isErr := callTool(t, cs, "call", map[string]any{"method": "banChatMember", "params": map[string]any{"chat_id": -100, "user_id": 777}}); isErr && !strings.Contains(out, "method not found") {
		t.Fatalf("allowed user refused: %s", out)
	}
	if len(fake.requests) != 1 {
		t.Fatalf("refused calls reached Telegram: %d requests", len(fake.requests))
	}
}

func TestUploadPolicy(t *testing.T) {
	dir := t.TempDir()
	small := filepath.Join(dir, "small.txt")
	os.WriteFile(small, []byte("hi"), 0o600)
	big := filepath.Join(dir, "big.bin")
	os.WriteFile(big, make([]byte, 2<<20), 0o600)

	cs, fake := setup(t, map[string]string{
		"TELEGRAM_UPLOAD_DIRS":   dir,
		"TELEGRAM_ALLOWED_CHATS": "-100",
		"TELEGRAM_MAX_UPLOAD_MB": "1",
	})
	many := paths{}
	for i := 0; i < 11; i++ {
		many[string(rune('a'+i))] = small
	}
	cases := []map[string]any{
		{"method": "sendDocument", "params": map[string]any{"caption": "no chat"}, "files": paths{"document": small}},
		{"method": "sendDocument", "params": map[string]any{"chat_id": -100}, "files": paths{"chat_id": small}},
		{"method": "sendDocument", "params": map[string]any{"chat_id": -100}, "files": paths{"doc ument": small}},
		{"method": "sendDocument", "params": map[string]any{"chat_id": -100, "Document": "x"}, "files": paths{"document": small}},
		{"method": "sendDocument", "params": map[string]any{"chat_id": -100}, "files": paths{"document": big}},
		{"method": "sendMediaGroup", "params": map[string]any{"chat_id": -100}, "files": many},
		{"method": "sendDocument", "params": map[string]any{"chat_id": -100}, "files": paths{}},
	}
	for _, c := range cases {
		if out, isErr := callTool(t, cs, "upload", c); !isErr {
			t.Fatalf("%v allowed: %s", c, out)
		}
	}
	if out, isErr := callTool(t, cs, "upload", map[string]any{
		"method": "sendDocument",
		"params": map[string]any{"chat_id": "-100", "caption": nil},
		"files":  paths{"document": small},
	}); isErr {
		t.Fatalf("valid upload refused: %s", out)
	}
	if len(fake.requests) != 1 {
		t.Fatalf("requests = %d", len(fake.requests))
	}
	if _, ok := fake.requests[0].Fields["caption"]; ok {
		t.Fatalf("null param sent: %v", fake.requests[0].Fields)
	}
}

func TestPolicyConfigErrors(t *testing.T) {
	bad := []map[string]string{
		{"TELEGRAM_ALLOWED_CHATS": "-100, my channel"},
		{"TELEGRAM_ALLOWED_CHATS": "99999999999999999999"},
		{"TELEGRAM_ALLOWED_METHODS": "send/Message"},
		{"TELEGRAM_UPLOAD_DIRS": "/"},
		{"TELEGRAM_UPLOAD_DIRS": "/proc"},
		{"TELEGRAM_UPLOAD_DIRS": "/does/not/exist"},
		{"TELEGRAM_MAX_UPLOAD_MB": "0"},
		{"TELEGRAM_MAX_UPLOAD_MB": "lots"},
	}
	for _, env := range bad {
		if _, err := PolicyFromEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok }); err == nil {
			t.Fatalf("%v accepted", env)
		}
	}
}

func TestClientConfig(t *testing.T) {
	for _, tc := range []struct{ url, token string }{
		{"http://api.telegram.org", testToken},
		{"ftp://localhost", testToken},
		{"https://user:pw@api.telegram.org", testToken},
		{"https://api.telegram.org", "not-a-token"},
		{"https://api.telegram.org", "123:short"},
		{"https://api.telegram.org", "123:AAE-test_token_for_unit_tests/../x"},
	} {
		if _, err := NewClient(tc.url, tc.token); err == nil {
			t.Fatalf("NewClient(%q, %q) accepted", tc.url, tc.token)
		}
	}
	for _, u := range []string{"https://api.telegram.org", "http://127.0.0.1:8081", "http://localhost:8081", "http://[::1]:8081"} {
		if _, err := NewClient(u, testToken); err != nil {
			t.Fatalf("NewClient(%q): %v", u, err)
		}
	}
}

func TestNoRedirect(t *testing.T) {
	var hits int
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer elsewhere.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	c, err := NewClient(redirector.URL, testToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Call(context.Background(), "sendMessage", nil); err == nil {
		t.Fatal("expected error")
	}
	if hits != 0 {
		t.Fatal("redirect was followed")
	}
}

func TestUploadInline(t *testing.T) {
	cs, fake := setup(t, nil) // no allowlists: inline works, paths don't
	out, isErr := callTool(t, cs, "upload", map[string]any{
		"method": "sendMediaGroup",
		"params": map[string]any{"chat_id": -100, "media": []any{
			map[string]any{"type": "document", "media": "attach://a"},
			map[string]any{"type": "document", "media": "attach://b"},
		}},
		"files": map[string]any{
			"a": map[string]any{"text": "# Report\n", "filename": "report.md"},
			"b": map[string]any{"base64": "AAEC/w==", "filename": "blob.bin"},
		},
	})
	if isErr {
		t.Fatal(out)
	}
	req := fake.requests[0]
	if req.Files["a"] != "report.md:# Report\n" || req.Files["b"] != "blob.bin:\x00\x01\x02\xff" {
		t.Fatalf("files = %q", req.Files)
	}

	tmp := filepath.Join(t.TempDir(), "x.txt")
	os.WriteFile(tmp, []byte("x"), 0o600)
	bad := []map[string]any{
		{"document": map[string]any{"path": tmp}},                                    // no allowlist: paths off
		{"document": map[string]any{"text": "x"}},                                    // no filename
		{"document": map[string]any{"text": "x", "base64": "eA==", "filename": "x"}}, // two sources
		{"document": map[string]any{"filename": "x"}},                                // no source
		{"document": map[string]any{"base64": "not base64!", "filename": "x"}},
		{"document": map[string]any{"text": "x", "filename": "../x"}},
		{"document": map[string]any{"text": "x", "filename": "a\nb"}},
	}
	for _, files := range bad {
		if out, isErr := callTool(t, cs, "upload", map[string]any{"method": "sendDocument", "params": map[string]any{"chat_id": -100}, "files": files}); !isErr {
			t.Fatalf("%v allowed: %s", files, out)
		}
	}
	if len(fake.requests) != 1 {
		t.Fatalf("requests = %d", len(fake.requests))
	}
}

func TestUploadInlineSizeLimit(t *testing.T) {
	cs, fake := setup(t, map[string]string{"TELEGRAM_MAX_UPLOAD_MB": "1"})
	big := strings.Repeat("x", 1<<20+1)
	if out, isErr := callTool(t, cs, "upload", map[string]any{
		"method": "sendDocument",
		"params": map[string]any{"chat_id": -100},
		"files":  map[string]any{"document": map[string]any{"text": big, "filename": "big.txt"}},
	}); !isErr {
		t.Fatalf("over-limit upload allowed: %s", out)
	}
	if len(fake.requests) != 0 {
		t.Fatal("request sent")
	}
}

func TestUploadPathWithChatAllowlistOnly(t *testing.T) {
	f := filepath.Join(t.TempDir(), "anywhere.txt")
	os.WriteFile(f, []byte("ok"), 0o600)
	cs, fake := setup(t, map[string]string{"TELEGRAM_ALLOWED_CHATS": "-100"})
	if out, isErr := callTool(t, cs, "upload", map[string]any{
		"method": "sendDocument",
		"params": map[string]any{"chat_id": -100},
		"files":  map[string]any{"document": map[string]any{"path": f, "filename": "renamed.txt"}},
	}); isErr {
		t.Fatal(out)
	}
	if fake.requests[0].Files["document"] != "renamed.txt:ok" {
		t.Fatalf("files = %v", fake.requests[0].Files)
	}
	if out, isErr := callTool(t, cs, "upload", map[string]any{
		"method": "sendDocument",
		"params": map[string]any{"chat_id": -100},
		"files":  map[string]any{"document": map[string]any{"path": "relative.txt"}},
	}); !isErr {
		t.Fatalf("relative path allowed: %s", out)
	}
}

func TestUploadSensitivePaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, d := range []string{".ssh", "Library/Application Support/Claude", "docs/.git", "docs"} {
		os.MkdirAll(filepath.Join(home, d), 0o700)
	}
	files := map[string]string{
		".ssh/id_ed25519": "KEY",
		"Library/Application Support/Claude/claude_desktop_config.json": "TOKEN",
		"docs/.git/config": "x",
		"docs/.env":        "x",
		".zshrc":           "x",
		"docs/report.txt":  "ok",
	}
	for name, body := range files {
		os.WriteFile(filepath.Join(home, name), []byte(body), 0o600)
	}
	os.Symlink(filepath.Join(home, ".ssh/id_ed25519"), filepath.Join(home, "docs/innocent.txt"))

	cs, fake := setup(t, map[string]string{"TELEGRAM_ALLOWED_CHATS": "-100"})
	for _, name := range []string{".ssh/id_ed25519", "Library/Application Support/Claude/claude_desktop_config.json", "docs/.git/config", "docs/.env", ".zshrc", "docs/innocent.txt"} {
		if out, isErr := callTool(t, cs, "upload", map[string]any{
			"method": "sendDocument",
			"params": map[string]any{"chat_id": -100},
			"files":  paths{"document": filepath.Join(home, name)},
		}); !isErr {
			t.Fatalf("%s uploaded: %s", name, out)
		}
	}
	if out, isErr := callTool(t, cs, "upload", map[string]any{
		"method": "sendDocument",
		"params": map[string]any{"chat_id": -100},
		"files":  paths{"document": "~/docs/report.txt"},
	}); isErr {
		t.Fatalf("report refused: %s", out)
	}
	if len(fake.requests) != 1 {
		t.Fatalf("requests = %d", len(fake.requests))
	}
}

func TestUploadInlineEdgeCases(t *testing.T) {
	cs, fake := setup(t, nil)
	if out, isErr := callTool(t, cs, "upload", map[string]any{
		"method": "sendDocument",
		"params": map[string]any{"chat_id": -100},
		"files":  map[string]any{"document": map[string]any{"base64": "aGVs\nbG8=", "filename": "h.txt"}},
	}); isErr {
		t.Fatalf("wrapped base64 refused: %s", out)
	}
	if fake.requests[0].Files["document"] != "h.txt:hello" {
		t.Fatalf("files = %v", fake.requests[0].Files)
	}
	if out, isErr := callTool(t, cs, "upload", map[string]any{
		"method": "sendDocument",
		"params": map[string]any{"chat_id": -100},
		"files":  map[string]any{"document": map[string]any{"text": "x", "filename": "report\u202efdp.exe"}},
	}); !isErr {
		t.Fatalf("bidi filename allowed: %s", out)
	}
}

func TestLibraryMatchedByIdentity(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, "Library", "Claude")
	os.MkdirAll(cfg, 0o700)
	os.WriteFile(filepath.Join(cfg, "config.json"), []byte("TOKEN"), 0o600)
	// A second path to the same folder that EvalSymlinks keeps as is, like a
	// macOS firmlink or a different-case path on a case-insensitive volume.
	alias := filepath.Join(t.TempDir(), "alias")
	os.MkdirAll(alias, 0o700)
	if err := exec.Command("mount", "--bind", filepath.Join(home, "Library"), alias).Run(); err != nil {
		t.Skip("bind mount not available:", err)
	}
	defer exec.Command("umount", alias).Run()
	if got := sensitivePath(filepath.Join(alias, "Claude", "config.json")); got != "~/Library" {
		t.Fatalf("sensitivePath via alias = %q", got)
	}
}

func TestUploadRefusesSwappedFile(t *testing.T) {
	dir := t.TempDir()
	checked := filepath.Join(dir, "checked.txt")
	other := filepath.Join(dir, "other.txt")
	os.WriteFile(checked, []byte("a"), 0o600)
	os.WriteFile(other, []byte("b"), 0o600)
	info, _ := os.Stat(checked)
	c, err := NewClient("http://127.0.0.1:1", testToken)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []UploadPart{
		{Field: "document", Filename: "x", Path: other, Info: info}, // path now points elsewhere
		{Field: "document", Filename: "x", Path: checked},           // never checked
	} {
		_, err := c.Upload(context.Background(), "sendDocument", nil, []UploadPart{part}, 1<<20)
		if err == nil || !strings.Contains(err.Error(), "changed since it was checked") {
			t.Fatalf("%+v: err = %v", part, err)
		}
	}
}

func TestInvisibleFilenameChars(t *testing.T) {
	for _, name := range []string{"invoice\u061cfdp.exe", "a\u0085b", "a\u200bb", "a\u2028b", "a\u2067b", "a\u202eb"} {
		if _, _, err := withFilename(UploadPart{Filename: name}, 1); err == nil {
			t.Fatalf("%q accepted", name)
		}
	}
	for _, name := range []string{"report.md", "отчёт 2026-12-16.pdf", "日本.txt"} {
		if _, _, err := withFilename(UploadPart{Filename: name}, 1); err != nil {
			t.Fatalf("%q refused: %v", name, err)
		}
	}
}

func TestServerInfoIcon(t *testing.T) {
	cs, _ := setup(t, nil)
	info := cs.InitializeResult().ServerInfo
	if info.Title != "Telegram" || len(info.Icons) != 1 {
		t.Fatalf("server info = %+v", info)
	}
	icon := info.Icons[0]
	const prefix = "data:image/svg+xml;base64,"
	if !strings.HasPrefix(icon.Source, prefix) || icon.MIMEType != "image/svg+xml" {
		t.Fatalf("icon = %.60s %s", icon.Source, icon.MIMEType)
	}
	svg, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(icon.Source, prefix))
	if err != nil || !bytes.HasPrefix(svg, []byte("<svg ")) || bytes.Contains(svg, []byte("<script")) || bytes.Contains(svg, []byte("href")) {
		t.Fatalf("icon svg: %v %.80s", err, svg)
	}
}
