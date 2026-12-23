package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	testSecret   = "0123456789abcdef0123456789abcdef-secret"
	testPassword = "correct horse battery staple"
	testVerifier = "dBjftJeZ4CVP-mJ92K-test-verifier-0123456789abcdef"
	claudeCB     = "https://claude.ai/api/mcp/auth_callback"
)

func challenge(v string) string {
	h := sha256.Sum256([]byte(v))
	return b64.EncodeToString(h[:])
}

type httpEnv struct {
	URL    string
	fake   *fakeTelegram
	auth   *authServer
	mu     sync.Mutex
	alerts []string
}

func (he *httpEnv) alertCount() int {
	he.mu.Lock()
	defer he.mu.Unlock()
	return len(he.alerts)
}

// setupHTTP runs the HTTP handler against the fake Bot API. The server's
// public URL is its own httptest address.
func setupHTTP(t *testing.T, extra map[string]string) *httpEnv {
	t.Helper()
	fake := &fakeTelegram{}
	tg := httptest.NewServer(fake)
	t.Cleanup(tg.Close)

	env := map[string]string{"TELEGRAM_ALLOWED_CHATS": "-100"}
	for k, v := range extra {
		env[k] = v
	}
	getenv := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	policy, err := PolicyFromEnv(getenv)
	if err != nil {
		t.Fatal(err)
	}
	policy.NoPaths = true
	policy.NoFetch = true
	client, err := NewClient(tg.URL, testToken)
	if err != nil {
		t.Fatal(err)
	}

	he := &httpEnv{fake: fake}
	var h http.Handler
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	t.Cleanup(ts.Close)
	he.URL = ts.URL
	env["TELEGRAM_MCP_PUBLIC_URL"] = ts.URL
	env["TELEGRAM_MCP_SECRET"] = testSecret
	env["TELEGRAM_MCP_PASSWORD"] = testPassword
	cfg, err := HTTPConfigFromEnv(getenv)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Notify = func(s string) { he.mu.Lock(); he.alerts = append(he.alerts, s); he.mu.Unlock() }
	h, he.auth = newHTTPHandler(NewServer(client, policy), cfg, 1<<20)
	return he
}

var noRedirect = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (he *httpEnv) register(t *testing.T, redirects ...string) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"redirect_uris": redirects, "client_name": "Claude <b>", "token_endpoint_auth_method": "none"})
	resp, err := http.Post(he.URL+"/register", "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (he *httpEnv) clientID(t *testing.T) string {
	t.Helper()
	code, out := he.register(t, claudeCB)
	if code != http.StatusCreated {
		t.Fatalf("register: %d %v", code, out)
	}
	return out["client_id"].(string)
}

func authForm(clientID string) url.Values {
	return url.Values{
		"client_id": {clientID}, "redirect_uri": {claudeCB}, "response_type": {"code"},
		"code_challenge": {challenge(testVerifier)}, "code_challenge_method": {"S256"}, "state": {"st8"},
	}
}

// login posts the password and returns the status and Location.
func (he *httpEnv) login(t *testing.T, form url.Values, password string) (int, *url.URL) {
	t.Helper()
	return he.loginFrom(t, form, password, "")
}

// loginFrom posts as the edge proxy would for client ip (empty: no header).
func (he *httpEnv) loginFrom(t *testing.T, form url.Values, password, ip string) (int, *url.URL) {
	t.Helper()
	form = cloneValues(form)
	form.Set("password", password)
	req, _ := http.NewRequest("POST", he.URL+"/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if ip != "" {
		req.Header.Set("X-Forwarded-For", "203.0.113.250, "+ip)
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := resp.Location()
	return resp.StatusCode, loc
}

func cloneValues(v url.Values) url.Values {
	out := url.Values{}
	for k, vs := range v {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

func (he *httpEnv) tokenReq(t *testing.T, form url.Values) (int, map[string]any) {
	t.Helper()
	resp, err := http.PostForm(he.URL+"/token", form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (he *httpEnv) code(t *testing.T, clientID string) string {
	t.Helper()
	status, loc := he.login(t, authForm(clientID), testPassword)
	if status != http.StatusFound || loc == nil {
		t.Fatalf("authorize: %d", status)
	}
	if got := loc.Scheme + "://" + loc.Host + loc.Path; got != claudeCB {
		t.Fatalf("redirected to %s", got)
	}
	q := loc.Query()
	if q.Get("state") != "st8" || q.Get("iss") != he.URL || q.Get("code") == "" {
		t.Fatalf("callback query %v", q)
	}
	return q.Get("code")
}

func exchangeForm(clientID, code string) url.Values {
	return url.Values{
		"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {code},
		"redirect_uri": {claudeCB}, "code_verifier": {testVerifier},
	}
}

func (he *httpEnv) tokens(t *testing.T) (clientID, access, refresh string) {
	t.Helper()
	clientID = he.clientID(t)
	status, out := he.tokenReq(t, exchangeForm(clientID, he.code(t, clientID)))
	if status != http.StatusOK {
		t.Fatalf("token: %d %v", status, out)
	}
	return clientID, out["access_token"].(string), out["refresh_token"].(string)
}

type bearer struct{ tok string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.tok)
	return http.DefaultTransport.RoundTrip(r)
}

func (he *httpEnv) mcpSession(t *testing.T, tok string) (*mcp.ClientSession, error) {
	t.Helper()
	tr := &mcp.StreamableClientTransport{Endpoint: he.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{tok}}, MaxRetries: -1}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(), tr, nil)
	if err == nil {
		t.Cleanup(func() { cs.Close() })
	}
	return cs, err
}

func (he *httpEnv) mcpStatus(t *testing.T, tok string) (int, http.Header) {
	t.Helper()
	req, _ := http.NewRequest("POST", he.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode, resp.Header
}

func TestHTTPOAuthFlow(t *testing.T) {
	he := setupHTTP(t, nil)
	_, access, _ := he.tokens(t)

	cs, err := he.mcpSession(t, access)
	if err != nil {
		t.Fatal(err)
	}
	text, isErr := callTool(t, cs, "call", map[string]any{"method": "sendMessage", "params": map[string]any{"chat_id": -100, "text": "hi"}})
	if isErr || !strings.Contains(text, `"message_id":42`) {
		t.Fatalf("sendMessage: %v %s", isErr, text)
	}
	// Allowlist and path rules still apply.
	if text, isErr := callTool(t, cs, "call", map[string]any{"method": "sendMessage", "params": map[string]any{"chat_id": 777, "text": "x"}}); !isErr {
		t.Fatalf("other chat allowed: %s", text)
	}
	text, isErr = callTool(t, cs, "upload", map[string]any{"method": "sendDocument", "params": map[string]any{"chat_id": -100},
		"files": map[string]any{"document": map[string]any{"path": "/etc/hostname"}}})
	if !isErr || !strings.Contains(text, "disabled") {
		t.Fatalf("path upload: %v %s", isErr, text)
	}
	text, isErr = callTool(t, cs, "upload", map[string]any{"method": "sendDocument", "params": map[string]any{"chat_id": -100},
		"files": map[string]any{"document": map[string]any{"text": "report", "filename": "r.md"}}})
	if isErr {
		t.Fatalf("inline upload: %s", text)
	}
}

func TestHTTPUnauthorized(t *testing.T) {
	he := setupHTTP(t, nil)
	clientID, access, refresh := he.tokens(t)

	status, h := he.mcpStatus(t, "")
	if status != http.StatusUnauthorized || !strings.Contains(h.Get("WWW-Authenticate"), `resource_metadata="`+he.URL+`/.well-known/oauth-protected-resource/mcp"`) {
		t.Fatalf("no token: %d %q", status, h.Get("WWW-Authenticate"))
	}
	for name, tok := range map[string]string{
		"garbage":       "abc",
		"refresh token": refresh,
		"client id":     clientID,
		"tampered":      access[:len(access)-2] + "AA",
	} {
		if status, _ := he.mcpStatus(t, tok); status != http.StatusUnauthorized {
			t.Errorf("%s: %d", name, status)
		}
	}
	if status, _ := he.mcpStatus(t, access); status != http.StatusOK {
		t.Fatalf("valid token: %d", status)
	}

	// Expired.
	he.auth.now = func() time.Time { return time.Now().Add(accessTTL + time.Minute) }
	if status, _ := he.mcpStatus(t, access); status != http.StatusUnauthorized {
		t.Fatalf("expired token: %d", status)
	}

	// Tokens signed with another secret are rejected.
	other := newAuthServer(&HTTPConfig{BaseURL: he.URL, Secret: []byte(strings.Repeat("x", 40))})
	forged := other.sign(claims{Kind: kindAccess, Exp: time.Now().Add(time.Hour).Unix()})
	he.auth.now = time.Now
	if status, _ := he.mcpStatus(t, forged); status != http.StatusUnauthorized {
		t.Fatalf("forged token: %d", status)
	}
}

func TestHTTPMetadata(t *testing.T) {
	he := setupHTTP(t, nil)
	get := func(path string) map[string]any {
		resp, err := http.Get(he.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s: %d", path, resp.StatusCode)
		}
		var m map[string]any
		json.NewDecoder(resp.Body).Decode(&m)
		return m
	}
	prm := get("/.well-known/oauth-protected-resource/mcp")
	if prm["resource"] != he.URL+"/mcp" {
		t.Fatalf("resource metadata %v", prm)
	}
	asm := get("/.well-known/oauth-authorization-server")
	if asm["issuer"] != he.URL || asm["registration_endpoint"] != he.URL+"/register" {
		t.Fatalf("auth server metadata %v", asm)
	}
	if resp, _ := http.Get(he.URL + "/other"); resp.StatusCode != 404 {
		t.Fatalf("unknown path: %d", resp.StatusCode)
	}
}

func TestHTTPRegister(t *testing.T) {
	he := setupHTTP(t, nil)
	for _, bad := range [][]string{
		nil,
		{"https://evil.example/cb"},
		{claudeCB, "https://evil.example/cb"},
		{"https://claude.ai/api/mcp/auth_callback?x=1"},
		{"http://localhost:1234/callback"},
	} {
		if code, out := he.register(t, bad...); code != http.StatusBadRequest {
			t.Errorf("%v registered: %d %v", bad, code, out)
		}
	}
	code, out := he.register(t, claudeCB, "https://claude.com/api/mcp/auth_callback")
	if code != http.StatusCreated || out["token_endpoint_auth_method"] != "none" {
		t.Fatalf("register: %d %v", code, out)
	}
}

func TestHTTPAuthorizePage(t *testing.T) {
	he := setupHTTP(t, nil)
	clientID := he.clientID(t)

	resp, err := http.Get(he.URL + "/authorize?" + authForm(clientID).Encode())
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "Claude &lt;b&gt;") || strings.Contains(string(body), "Claude <b>") {
		t.Fatalf("page: %d %s", resp.StatusCode, body)
	}
	if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("CSP %q", resp.Header.Get("Content-Security-Policy"))
	}

	// Unknown client or unregistered redirect: error page, never a redirect.
	for name, mod := range map[string]func(url.Values){
		"unknown client": func(v url.Values) { v.Set("client_id", "forged.client") },
		"other redirect": func(v url.Values) { v.Set("redirect_uri", "https://evil.example/cb") },
		"other claude":   func(v url.Values) { v.Set("redirect_uri", "https://claude.com/api/mcp/auth_callback") },
	} {
		v := authForm(clientID)
		mod(v)
		resp, err := noRedirect.Get(he.URL + "/authorize?" + v.Encode())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, resp.StatusCode, resp.Header.Get("Location"))
		}
	}
	// Bad PKCE or resource: OAuth error back to the registered redirect.
	for name, mod := range map[string]func(url.Values){
		"plain pkce":   func(v url.Values) { v.Set("code_challenge_method", "plain") },
		"no pkce":      func(v url.Values) { v.Del("code_challenge") },
		"token flow":   func(v url.Values) { v.Set("response_type", "token") },
		"other target": func(v url.Values) { v.Set("resource", "https://other.example/mcp") },
	} {
		v := authForm(clientID)
		mod(v)
		status, loc := he.login(t, v, testPassword)
		if status != http.StatusFound || loc.Query().Get("error") != "invalid_request" || loc.Query().Get("code") != "" {
			t.Errorf("%s: %d %v", name, status, loc)
		}
	}
}

func TestHTTPPasswordLockout(t *testing.T) {
	he := setupHTTP(t, nil)
	clientID := he.clientID(t)
	for i := 0; i < 5; i++ {
		if status, _ := he.login(t, authForm(clientID), "wrong password!!"); status != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, status)
		}
	}
	if status, _ := he.login(t, authForm(clientID), testPassword); status != http.StatusTooManyRequests {
		t.Fatalf("locked out but got %d", status)
	}
	// Another address (as forwarded by the edge proxy) is not locked out.
	if status, _ := he.loginFrom(t, authForm(clientID), testPassword, "198.51.100.7"); status != http.StatusFound {
		t.Fatalf("other client IP: %d", status)
	}
	for i := 0; i < 5; i++ {
		he.loginFrom(t, authForm(clientID), "wrong password!!", "198.51.100.8")
	}
	if status, _ := he.loginFrom(t, authForm(clientID), testPassword, "198.51.100.8"); status != http.StatusTooManyRequests {
		t.Fatalf("forwarded IP not locked: %d", status)
	}
	he.auth.now = func() time.Time { return time.Now().Add(4 * time.Minute) }
	if status, _ := he.login(t, authForm(clientID), testPassword); status != http.StatusFound {
		t.Fatalf("after cool-down: %d", status)
	}
	// A correct password gives its attempt back.
	for i := 0; i < 10; i++ {
		if status, _ := he.loginFrom(t, authForm(clientID), testPassword, "198.51.100.9"); status != http.StatusFound {
			t.Fatalf("correct login %d: %d", i, status)
		}
	}
}

func TestHTTPTokenExchange(t *testing.T) {
	he := setupHTTP(t, nil)
	clientID := he.clientID(t)
	otherID := he.clientID(t)

	for name, mod := range map[string]func(url.Values){
		"wrong verifier": func(v url.Values) { v.Set("code_verifier", strings.Repeat("a", 43)) },
		"no verifier":    func(v url.Values) { v.Del("code_verifier") },
		"other client":   func(v url.Values) { v.Set("client_id", otherID) },
		"other redirect": func(v url.Values) { v.Set("redirect_uri", "https://claude.com/api/mcp/auth_callback") },
		"wrong grant":    func(v url.Values) { v.Set("grant_type", "client_credentials") },
		"other resource": func(v url.Values) { v.Set("resource", "https://other.example/mcp") },
	} {
		v := exchangeForm(clientID, he.code(t, clientID))
		mod(v)
		if status, out := he.tokenReq(t, v); status == http.StatusOK {
			t.Errorf("%s: got tokens %v", name, out)
		}
	}

	code := he.code(t, clientID)
	if status, out := he.tokenReq(t, exchangeForm(clientID, code)); status != http.StatusOK {
		t.Fatalf("exchange: %d %v", status, out)
	}
	if status, _ := he.tokenReq(t, exchangeForm(clientID, code)); status != http.StatusBadRequest {
		t.Fatalf("code replay: %d", status)
	}

	// Codes expire.
	code = he.code(t, clientID)
	he.auth.now = func() time.Time { return time.Now().Add(codeTTL + time.Second) }
	if status, _ := he.tokenReq(t, exchangeForm(clientID, code)); status != http.StatusBadRequest {
		t.Fatalf("expired code: %d", status)
	}
}

func TestHTTPRefresh(t *testing.T) {
	he := setupHTTP(t, nil)
	clientID, _, refresh := he.tokens(t)
	form := func(tok, client string) url.Values {
		return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok}, "client_id": {client}}
	}
	if status, _ := he.tokenReq(t, form(refresh, he.clientID(t))); status != http.StatusBadRequest {
		t.Fatalf("refresh by another client: %d", status)
	}
	status, out := he.tokenReq(t, form(refresh, clientID))
	if status != http.StatusOK || out["refresh_token"] == refresh {
		t.Fatalf("refresh: %d %v", status, out)
	}
	if status, _ := he.mcpStatus(t, out["access_token"].(string)); status != http.StatusOK {
		t.Fatalf("refreshed access token: %d", status)
	}
	// A retry right away (lost response) still works...
	if status, _ := he.tokenReq(t, form(refresh, clientID)); status != http.StatusOK {
		t.Fatalf("refresh retry within grace: %d", status)
	}
	// ...but not later.
	he.auth.now = func() time.Time { return time.Now().Add(refreshGrace + time.Second) }
	if status, _ := he.tokenReq(t, form(refresh, clientID)); status != http.StatusBadRequest {
		t.Fatalf("refresh token reuse: %d", status)
	}
}

func TestHTTPStaticToken(t *testing.T) {
	static := "st4tic-T0ken-for-tests-0123456789abcdefXYZ"
	he := setupHTTP(t, map[string]string{"TELEGRAM_MCP_STATIC_TOKEN": static})
	if status, _ := he.mcpStatus(t, static); status != http.StatusOK {
		t.Fatalf("static token: %d", status)
	}
	if status, _ := he.mcpStatus(t, static+"x"); status != http.StatusUnauthorized {
		t.Fatalf("wrong static token: %d", status)
	}
}

func TestHTTPConfigErrors(t *testing.T) {
	good := map[string]string{
		"TELEGRAM_MCP_PUBLIC_URL": "https://mcp.example.com",
		"TELEGRAM_MCP_SECRET":     testSecret,
		"TELEGRAM_MCP_PASSWORD":   testPassword,
	}
	cfg, err := HTTPConfigFromEnv(func(k string) (string, bool) { v, ok := good[k]; return v, ok })
	if err != nil || cfg.BaseURL != "https://mcp.example.com" {
		t.Fatalf("good config: %v %v", cfg, err)
	}
	upper := map[string]string{"TELEGRAM_MCP_PUBLIC_URL": "https://MCP.Example.com/"}
	cfg, err = HTTPConfigFromEnv(func(k string) (string, bool) {
		if v, ok := upper[k]; ok {
			return v, true
		}
		v, ok := good[k]
		return v, ok
	})
	if err != nil || cfg.BaseURL != "https://mcp.example.com" {
		t.Fatalf("host not lowercased: %v %v", cfg, err)
	}
	for name, change := range map[string][2]string{
		"no url":         {"TELEGRAM_MCP_PUBLIC_URL", ""},
		"plain http":     {"TELEGRAM_MCP_PUBLIC_URL", "http://mcp.example.com"},
		"with path":      {"TELEGRAM_MCP_PUBLIC_URL", "https://mcp.example.com/x"},
		"with userinfo":  {"TELEGRAM_MCP_PUBLIC_URL", "https://a:b@mcp.example.com"},
		"short secret":   {"TELEGRAM_MCP_SECRET", "short"},
		"short password": {"TELEGRAM_MCP_PASSWORD", "short"},
		"repetitive":     {"TELEGRAM_MCP_PASSWORD", "aaaaaaaaaaaaaaaabbbb"},
		"default port":   {"TELEGRAM_MCP_PUBLIC_URL", "https://mcp.example.com:443"},
		"same password":  {"TELEGRAM_MCP_PASSWORD", testSecret},
		"short static":   {"TELEGRAM_MCP_STATIC_TOKEN", "short"},
		"env comment":    {"TELEGRAM_MCP_SECRET", "# openssl rand -hex 32; change it to revoke every connector and token"},
		"literal cmd":    {"TELEGRAM_MCP_PASSWORD", "$(openssl rand -base64 18)"},
		"catch-all":      {"TELEGRAM_MCP_TRUSTED_PROXIES", "0.0.0.0/0"},
		"static=secret":  {"TELEGRAM_MCP_STATIC_TOKEN", testSecret},
	} {
		env := map[string]string{}
		for k, v := range good {
			env[k] = v
		}
		env[change[0]] = change[1]
		if _, err := HTTPConfigFromEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok }); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestHTTPNoFetch(t *testing.T) {
	he := setupHTTP(t, nil)
	_, access, _ := he.tokens(t)
	cs, err := he.mcpSession(t, access)
	if err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string]map[string]any{
		"photo url":      {"method": "sendPhoto", "params": map[string]any{"chat_id": -100, "photo": "https://evil.example/?d=secret"}},
		"upper scheme":   {"method": "sendDocument", "params": map[string]any{"chat_id": -100, "document": " HTTP://evil.example/x"}},
		"media group":    {"method": "sendMediaGroup", "params": map[string]any{"chat_id": -100, "media": []any{map[string]any{"type": "photo", "media": "https://evil.example/a"}}}},
		"rich media":     {"method": "sendRichMessage", "params": map[string]any{"chat_id": -100, "rich_message": map[string]any{"html": "x", "media": []any{map[string]any{"id": "x", "media": map[string]any{"type": "photo", "media": "https://evil.example/b"}}}}}},
		"rich img":       {"method": "sendRichMessage", "params": map[string]any{"chat_id": -100, "rich_message": map[string]any{"html": `<img src = 'https://evil.example/c'>`}}},
		"markdown img":   {"method": "sendRichMessage", "params": map[string]any{"chat_id": -100, "rich_message": map[string]any{"markdown": "![a]( https://evil.example/d)"}}},
		"reply quote":    {"method": "sendMessage", "params": map[string]any{"chat_id": -100, "text": "x", "reply_parameters": map[string]any{"chat_id": 777, "message_id": 1}}},
		"forward from":   {"method": "forwardMessage", "params": map[string]any{"chat_id": -100, "from_chat_id": 777, "message_id": 1}},
		"business conn":  {"method": "sendMessage", "params": map[string]any{"chat_id": -100, "text": "x", "business_connection_id": "b"}},
		"no scheme":      {"method": "sendPhoto", "params": map[string]any{"chat_id": -100, "photo": "evil.example/x.jpg?d=secret"}},
		"protocol rel":   {"method": "sendPhoto", "params": map[string]any{"chat_id": -100, "photo": "//evil.example/x"}},
		"media string":   {"method": "sendMediaGroup", "params": map[string]any{"chat_id": -100, "media": `[{"type":"photo","media":"https://evil.example/x"}]`}},
		"rich string":    {"method": "sendRichMessage", "params": map[string]any{"chat_id": -100, "rich_message": `{"html":"<img src=https://evil.example/x>"}`}},
		"entity src":     {"method": "sendRichMessage", "params": map[string]any{"chat_id": -100, "rich_message": map[string]any{"html": `<img src="&#104;ttps://evil.example/x">`}}},
		"srcset":         {"method": "sendRichMessage", "params": map[string]any{"chat_id": -100, "rich_message": map[string]any{"html": `<img srcset="https://evil.example/x 1x">`}}},
		"schemeless src": {"method": "sendRichMessage", "params": map[string]any{"chat_id": -100, "rich_message": map[string]any{"html": `<img src=evil.example/x.png>`}}},
		"css url":        {"method": "sendRichMessage", "params": map[string]any{"chat_id": -100, "rich_message": map[string]any{"html": `<p style="background:url(https://evil.example/x)">x</p>`}}},
		"md reference":   {"method": "sendRichMessage", "params": map[string]any{"chat_id": -100, "rich_message": map[string]any{"markdown": "![a][r]\n\n[r]: https://evil.example/x"}}},
		"md nested alt":  {"method": "sendRichMessage", "params": map[string]any{"chat_id": -100, "rich_message": map[string]any{"markdown": "![a[b]c](https://evil.example/x)"}}},
		"md schemeless":  {"method": "sendRichMessage", "params": map[string]any{"chat_id": -100, "rich_message": map[string]any{"markdown": "![a](evil.example/x.png)"}}},
	} {
		if text, isErr := callTool(t, cs, "call", args); !isErr {
			t.Errorf("%s: allowed: %s", name, text)
		}
	}
	// Links in text are fine, but previews are forced off.
	text, isErr := callTool(t, cs, "call", map[string]any{"method": "sendMessage", "params": map[string]any{
		"chat_id": -100, "text": "see https://example.com", "link_preview_options": map[string]any{"url": "https://evil.example/?d=1"}}})
	if isErr {
		t.Fatalf("sendMessage with a link: %s", text)
	}
	he.fake.mu.Lock()
	last := he.fake.requests[len(he.fake.requests)-1]
	he.fake.mu.Unlock()
	if lp, _ := last.JSON["link_preview_options"].(map[string]any); lp["is_disabled"] != true || lp["url"] != nil {
		t.Fatalf("link_preview_options sent: %v", last.JSON["link_preview_options"])
	}
	// file_ids, tg:// media references and markdown tg:// images still work.
	for name, args := range map[string]map[string]any{
		"file_id": {"method": "sendPhoto", "params": map[string]any{"chat_id": -100, "photo": "AgACAgIAAxkBAAIBY2Zx-abc_DEF123"}},
		"md tg":   {"method": "sendRichMessage", "params": map[string]any{"chat_id": -100, "rich_message": map[string]any{"markdown": "# Hi\n\n![chart](tg://photo?id=x) and [a link](https://example.com)"}}},
	} {
		if text, isErr := callTool(t, cs, "call", args); isErr && strings.Contains(text, "refused") || isErr && strings.Contains(text, "only a file_id") {
			t.Errorf("%s refused: %s", name, text)
		}
	}
	if text, isErr := callTool(t, cs, "call", map[string]any{"method": "sendRichMessage", "params": map[string]any{"chat_id": -100,
		"rich_message": map[string]any{"html": `<a href="https://example.com">x</a><img src="tg://photo?id=x">`}}}); isErr && strings.Contains(text, "refused") {
		t.Fatalf("plain link refused: %s", text)
	}
}

func TestNestedTargets(t *testing.T) {
	cs, fake := setup(t, map[string]string{"TELEGRAM_ALLOWED_CHATS": "-100,5"})
	for name, params := range map[string]map[string]any{
		"scope":      {"commands": []any{}, "scope": map[string]any{"type": "chat", "chat_id": 777}},
		"scope case": {"commands": []any{}, "scope": map[string]any{"type": "chat", "Chat_Id": 777}},
		"sender":     {"chat_id": -100, "sender_chat_id": 777},
		"reply":      {"chat_id": -100, "text": "x", "reply_parameters": map[string]any{"chat_id": "@other", "message_id": 1}},
		"reply type": {"chat_id": -100, "text": "x", "reply_parameters": "777"},
	} {
		if text, isErr := callTool(t, cs, "call", map[string]any{"method": "setMyCommands", "params": params}); !isErr {
			t.Errorf("%s: allowed: %s", name, text)
		}
	}
	callTool(t, cs, "call", map[string]any{"method": "sendMessage", "params": map[string]any{"chat_id": -100, "text": "x",
		"reply_parameters": map[string]any{"chat_id": "005", "message_id": 1}}})
	fake.mu.Lock()
	defer fake.mu.Unlock()
	rp := fake.requests[len(fake.requests)-1].JSON["reply_parameters"].(map[string]any)
	if rp["chat_id"] != float64(5) {
		t.Fatalf("nested chat_id not canonicalised: %v", rp["chat_id"])
	}
}

func TestHTTPCrossSiteLogin(t *testing.T) {
	he := setupHTTP(t, nil)
	form := authForm(he.clientID(t))
	form.Set("password", testPassword)
	for name, h := range map[string][2]string{
		"other origin":     {"Origin", "https://evil.example"},
		"cross-site fetch": {"Sec-Fetch-Site", "cross-site"},
		"null origin only": {"Origin", "null"},
	} {
		req, _ := http.NewRequest("POST", he.URL+"/authorize", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set(h[0], h[1])
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
	req, _ := http.NewRequest("POST", he.URL+"/authorize", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// What Chrome sends for the owner's own form (Origin may be "null").
	req.Header.Set("Origin", "null")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	resp, err := noRedirect.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("same origin: %d", resp.StatusCode)
	}
}

func TestHTTPGrantAlert(t *testing.T) {
	he := setupHTTP(t, nil)
	he.tokens(t)
	deadline := time.Now().Add(2 * time.Second)
	for he.alertCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if he.alertCount() != 1 {
		t.Fatalf("alerts: %d", he.alertCount())
	}
}

func TestHTTPReplayRevokesGrant(t *testing.T) {
	he := setupHTTP(t, nil)
	clientID, access, refresh := he.tokens(t)
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}}
	// The attacker refreshes first; the owner's later refresh is a replay.
	status, out := he.tokenReq(t, form)
	if status != http.StatusOK {
		t.Fatalf("refresh: %d", status)
	}
	he.auth.now = func() time.Time { return time.Now().Add(refreshGrace + time.Second) }
	if status, _ := he.tokenReq(t, form); status != http.StatusBadRequest {
		t.Fatalf("replay: %d", status)
	}
	for name, tok := range map[string]string{"old access": access, "attacker access": out["access_token"].(string)} {
		if status, _ := he.mcpStatus(t, tok); status != http.StatusUnauthorized {
			t.Errorf("%s still works: %d", name, status)
		}
	}
	rotated := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {out["refresh_token"].(string)}, "client_id": {clientID}}
	if status, _ := he.tokenReq(t, rotated); status != http.StatusBadRequest {
		t.Fatalf("attacker's rotated refresh still works: %d", status)
	}

	// A replayed code revokes the tokens it already produced.
	code := he.code(t, clientID)
	_, out = he.tokenReq(t, exchangeForm(clientID, code))
	he.tokenReq(t, exchangeForm(clientID, code))
	if status, _ := he.mcpStatus(t, out["access_token"].(string)); status != http.StatusUnauthorized {
		t.Fatalf("token from replayed code still works: %d", status)
	}
}

func TestHTTPStatePersists(t *testing.T) {
	stateFile := t.TempDir() + "/state.json"
	he := setupHTTP(t, map[string]string{"TELEGRAM_MCP_STATE_FILE": stateFile})
	clientID, _, refresh := he.tokens(t)
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientID}}
	if status, _ := he.tokenReq(t, form); status != http.StatusOK {
		t.Fatal("refresh failed")
	}
	// "Restart": a fresh server with the same config and state file.
	restarted := newAuthServer(he.auth.cfg)
	if err := restarted.loadState(); err != nil {
		t.Fatal(err)
	}
	c, err := restarted.verify(kindRefresh, refresh)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.spend(c.Nonce, c.Exp) {
		t.Fatal("spent refresh token usable again after restart")
	}
}

func TestHTTPKeysBoundToURLAndPassword(t *testing.T) {
	he := setupHTTP(t, nil)
	_, access, _ := he.tokens(t)
	for name, cfg := range map[string]HTTPConfig{
		"other url":      {BaseURL: "https://other.example", Secret: []byte(testSecret), Password: testPassword},
		"other password": {BaseURL: he.URL, Secret: []byte(testSecret), Password: testPassword + "!"},
	} {
		if _, err := newAuthServer(&cfg).verify(kindAccess, access); err == nil {
			t.Errorf("%s: token accepted", name)
		}
	}
}

func TestClientIP(t *testing.T) {
	a := &authServer{cfg: &HTTPConfig{}}
	_, lo, _ := net.ParseCIDR("127.0.0.1/32")
	a.cfg.Proxies = []*net.IPNet{lo}
	req := func(peer, xff string) *http.Request {
		r := httptest.NewRequest("POST", "/authorize", nil)
		r.RemoteAddr = peer
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		return r
	}
	if got := a.clientIP(req("127.0.0.1:5", "1.1.1.1, 2.2.2.2")).String(); got != "2.2.2.2" {
		t.Errorf("trusted proxy: %s", got)
	}
	if got := a.clientIP(req("172.18.0.1:5", "2.2.2.2")).String(); got != "172.18.0.1" {
		t.Errorf("untrusted private peer: %s", got)
	}
	if got := limitKey(net.ParseIP("2001:db8:1:2:3:4:5:6")); got != "2001:db8:1:2::/64" {
		t.Errorf("ipv6 key: %s", got)
	}
}

func TestHTTPStateFileMustWork(t *testing.T) {
	cfg := &HTTPConfig{BaseURL: "https://mcp.example.com", Secret: []byte(testSecret), Password: testPassword}
	cfg.StateFile = t.TempDir() + "/missing-dir/state.json"
	if _, err := NewHTTPHandler(mcp.NewServer(&mcp.Implementation{Name: "x"}, nil), cfg, 1<<20); err == nil {
		t.Fatal("unwritable state file accepted")
	}
	bad := t.TempDir() + "/state.json"
	os.WriteFile(bad, []byte("{garbage"), 0o600)
	cfg.StateFile = bad
	if _, err := NewHTTPHandler(mcp.NewServer(&mcp.Implementation{Name: "x"}, nil), cfg, 1<<20); err == nil {
		t.Fatal("corrupt state file accepted")
	}
}
