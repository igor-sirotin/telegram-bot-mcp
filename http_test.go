package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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
	URL  string
	fake *fakeTelegram
	auth *authServer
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
	if status, _ := he.tokenReq(t, form(refresh, clientID)); status != http.StatusBadRequest {
		t.Fatalf("refresh token reuse: %d", status)
	}
}

func TestHTTPStaticToken(t *testing.T) {
	static := strings.Repeat("s", 40)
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
