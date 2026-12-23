package main

// HTTP mode: the same tools over Streamable HTTP at /mcp, for Claude
// connectors (claude.ai, Claude cloud sessions and scheduled tasks).
//
// The server is its own minimal OAuth 2.1 authorization server, made for one
// owner: dynamic client registration for Claude's callback only, PKCE (S256),
// and a password page instead of user accounts. Everything it issues is an
// HMAC-signed blob, so nothing is stored; rotating TELEGRAM_MCP_SECRET revokes
// every client and token at once.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// claudeRedirects are the only OAuth callbacks a client may register: Claude's
// connector callback on both of its domains.
var claudeRedirects = []string{
	"https://claude.ai/api/mcp/auth_callback",
	"https://claude.com/api/mcp/auth_callback",
}

const (
	codeTTL      = 2 * time.Minute
	refreshGrace = 30 * time.Second
	accessTTL    = time.Hour
	refreshTTL   = 30 * 24 * time.Hour

	// defaultRemoteUploadBytes is the upload limit in HTTP mode unless
	// TELEGRAM_MAX_UPLOAD_MB says otherwise: files arrive base64 in the request.
	defaultRemoteUploadBytes = 5 << 20

	// maxConcurrentCalls bounds memory: a request with an inline file holds
	// several copies of it while it is decoded.
	maxConcurrentCalls = 4
)

// HTTPConfig is read from the environment in HTTP mode.
type HTTPConfig struct {
	BaseURL     string // public origin, e.g. https://tbot-mcp.example.com
	Secret      []byte // signs clients, codes and tokens
	Password    string // the owner's password on the authorize page
	StaticToken string // optional bearer token for clients that send a fixed header
	Redirects   []string
	Proxies     []*net.IPNet // peers whose X-Forwarded-For is trusted
	StateFile   string       // optional: where spent nonces and revoked grants survive restarts

	// Notify, if set, tells the owner about grants and replayed tokens
	// (main sends it to the first allowed chat).
	Notify func(text string)
}

// secretValue rejects values that are really unfilled .env placeholders or
// comments ("KEY=   # comment" parses as "# comment" in Docker Compose).
func secretValue(name, v string, minLen int) error {
	if len(v) < minLen {
		return fmt.Errorf("%s must be at least %d characters", name, minLen)
	}
	if strings.HasPrefix(v, "#") || strings.HasPrefix(v, "$(") || strings.HasPrefix(v, "${") || strings.HasPrefix(v, "<") || strings.Contains(v, "openssl ") {
		return fmt.Errorf("%s looks like a comment or an unexpanded command, not a generated value", name)
	}
	if distinct(v) < 10 {
		return fmt.Errorf("%s is too repetitive; generate it", name)
	}
	return nil
}

func HTTPConfigFromEnv(getenv func(string) (string, bool)) (*HTTPConfig, error) {
	get := func(k string) string { v, _ := getenv(k); return strings.TrimSpace(v) }
	cfg := &HTTPConfig{Redirects: claudeRedirects}

	base := get("TELEGRAM_MCP_PUBLIC_URL")
	if base == "" {
		return nil, errors.New("TELEGRAM_MCP_PUBLIC_URL is not set (the public https origin of this server)")
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("TELEGRAM_MCP_PUBLIC_URL: want an origin like https://host, got %q", base)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return nil, errors.New("TELEGRAM_MCP_PUBLIC_URL must use https")
	}
	if u.Port() != "" && ((u.Scheme == "https" && u.Port() == "443") || (u.Scheme == "http" && u.Port() == "80")) {
		return nil, fmt.Errorf("TELEGRAM_MCP_PUBLIC_URL: leave out the default port in %q", base)
	}
	cfg.BaseURL = u.Scheme + "://" + strings.ToLower(u.Host)

	secret := get("TELEGRAM_MCP_SECRET")
	if err := secretValue("TELEGRAM_MCP_SECRET", secret, 32); err != nil {
		return nil, fmt.Errorf("%w (openssl rand -hex 32)", err)
	}
	cfg.Secret = []byte(secret)

	cfg.Password = get("TELEGRAM_MCP_PASSWORD")
	if err := secretValue("TELEGRAM_MCP_PASSWORD", cfg.Password, 20); err != nil {
		return nil, fmt.Errorf("%w (use a generated password)", err)
	}
	if cfg.Password == secret {
		return nil, errors.New("TELEGRAM_MCP_PASSWORD must differ from TELEGRAM_MCP_SECRET")
	}

	if v := get("TELEGRAM_MCP_STATIC_TOKEN"); v != "" {
		if err := secretValue("TELEGRAM_MCP_STATIC_TOKEN", v, 32); err != nil {
			return nil, err
		}
		if v == secret || v == cfg.Password {
			return nil, errors.New("TELEGRAM_MCP_STATIC_TOKEN must differ from the secret and the password")
		}
		cfg.StaticToken = v
	}

	proxies := get("TELEGRAM_MCP_TRUSTED_PROXIES")
	if proxies == "" {
		proxies = "127.0.0.1/32,::1/128"
	}
	for _, s := range splitList(proxies) {
		if !strings.Contains(s, "/") {
			if ip := net.ParseIP(s); ip != nil && ip.To4() != nil {
				s += "/32"
			} else {
				s += "/128"
			}
		}
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			return nil, fmt.Errorf("TELEGRAM_MCP_TRUSTED_PROXIES: %w", err)
		}
		if ones, _ := n.Mask.Size(); ones == 0 {
			return nil, errors.New("TELEGRAM_MCP_TRUSTED_PROXIES: refusing a catch-all range")
		}
		cfg.Proxies = append(cfg.Proxies, n)
	}
	cfg.StateFile = get("TELEGRAM_MCP_STATE_FILE")
	return cfg, nil
}

func distinct(s string) int {
	seen := map[rune]bool{}
	for _, r := range s {
		seen[r] = true
	}
	return len(seen)
}

// claims is the payload of everything the server signs. Kind keeps one kind
// from being replayed as another (each kind also has its own key).
type claims struct {
	Kind      string   `json:"k"`
	Exp       int64    `json:"e,omitempty"` // unix seconds; 0 only for client ids
	Client    string   `json:"c,omitempty"` // client fingerprint
	Redirect  string   `json:"r,omitempty"` // code: the redirect_uri it was issued for
	Challenge string   `json:"x,omitempty"` // code: PKCE S256 challenge
	Nonce     string   `json:"n,omitempty"` // codes and refresh tokens are single use
	Family    string   `json:"f,omitempty"` // access and refresh: the grant (code nonce) they descend from
	Issued    int64    `json:"i,omitempty"` // client: registration time
	Redirects []string `json:"u,omitempty"` // client: registered redirect URIs
	Name      string   `json:"m,omitempty"` // client: client_name
}

const (
	kindClient  = "client"
	kindCode    = "code"
	kindAccess  = "access"
	kindRefresh = "refresh"
)

type authServer struct {
	cfg  *HTTPConfig
	keys map[string][]byte
	now  func() time.Time

	mu      sync.Mutex
	used    map[string]time.Time // spent code and refresh nonces, until they expire
	spentAt map[string]time.Time // when each nonce was spent in this process (refresh retry grace)
	revoked map[string]time.Time // grants (token families) revoked after a replay

	logins *limiter      // failed password attempts, per client address
	regs   *bucket       // client registrations
	calls  *bucket       // MCP requests
	slots  chan struct{} // concurrent MCP requests
}

func newAuthServer(cfg *HTTPConfig) *authServer {
	a := &authServer{
		cfg:     cfg,
		keys:    map[string][]byte{},
		now:     time.Now,
		used:    map[string]time.Time{},
		spentAt: map[string]time.Time{},
		revoked: map[string]time.Time{},
		logins:  newLimiter(5, 3*time.Minute),
		regs:    newBucket(600, 100*time.Millisecond),
		calls:   newBucket(60, time.Second),
		slots:   make(chan struct{}, maxConcurrentCalls),
	}
	// Keys are bound to this server's URL (tokens are only good here, RFC 8707
	// audience) and to the password, so changing either revokes everything.
	pw := sha256.Sum256([]byte(cfg.Password))
	for _, k := range []string{kindClient, kindCode, kindAccess, kindRefresh} {
		m := hmac.New(sha256.New, cfg.Secret)
		m.Write([]byte("telegram-bot-mcp\x00" + cfg.BaseURL + "\x00" + b64.EncodeToString(pw[:]) + "\x00" + k))
		a.keys[k] = m.Sum(nil)
	}
	return a
}

// state is what survives a restart when TELEGRAM_MCP_STATE_FILE is set.
type state struct {
	Used    map[string]int64 `json:"used"`
	Revoked map[string]int64 `json:"revoked"`
}

func (a *authServer) loadState() error {
	if a.cfg.StateFile == "" {
		return nil
	}
	b, err := os.ReadFile(a.cfg.StateFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var s state
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("%s: %w", a.cfg.StateFile, err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for n, e := range s.Used {
		a.used[n] = time.Unix(e, 0)
	}
	for f, e := range s.Revoked {
		a.revoked[f] = time.Unix(e, 0)
	}
	return nil
}

// saveStateLocked writes the state file; a.mu must be held. A failure is
// logged, not fatal: the in-memory state still holds.
func (a *authServer) saveStateLocked() {
	if a.cfg.StateFile == "" {
		return
	}
	if err := writeFileSync(a.cfg.StateFile, a.snapshotLocked()); err != nil {
		log.Printf("state: %v", err)
	}
}

func (a *authServer) snapshotLocked() state {
	s := state{Used: map[string]int64{}, Revoked: map[string]int64{}}
	for n, t := range a.used {
		s.Used[n] = t.Unix()
	}
	for f, t := range a.revoked {
		s.Revoked[f] = t.Unix()
	}
	return s
}

// writeFileSync replaces path atomically with v as JSON, synced to disk.
func writeFileSync(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (a *authServer) pruneLocked(now time.Time) {
	for n, t := range a.used {
		if now.After(t) {
			delete(a.used, n)
			delete(a.spentAt, n)
		}
	}
	for f, t := range a.revoked {
		if now.After(t) {
			delete(a.revoked, f)
		}
	}
}

// revoke ends a grant: its access and refresh tokens stop working.
func (a *authServer) revoke(family string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.revoked[family] = a.now().Add(refreshTTL + time.Hour)
	a.saveStateLocked()
}

func (a *authServer) isRevoked(family string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.revoked[family]
	return ok
}

func (a *authServer) notify(format string, args ...any) {
	if a.cfg.Notify != nil {
		go a.cfg.Notify(fmt.Sprintf(format, args...))
	}
}

// pkceVerifier is RFC 7636's code_verifier syntax.
var pkceVerifier = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

var b64 = base64.RawURLEncoding.Strict()

func (a *authServer) sign(c claims) string {
	payload, _ := json.Marshal(c)
	m := hmac.New(sha256.New, a.keys[c.Kind])
	m.Write(payload)
	return b64.EncodeToString(payload) + "." + b64.EncodeToString(m.Sum(nil))
}

var errBadToken = errors.New("invalid or expired")

func (a *authServer) verify(kind, tok string) (*claims, error) {
	p, s, ok := strings.Cut(tok, ".")
	if !ok || len(tok) > 4096 {
		return nil, errBadToken
	}
	payload, err1 := b64.DecodeString(p)
	sig, err2 := b64.DecodeString(s)
	if err1 != nil || err2 != nil {
		return nil, errBadToken
	}
	m := hmac.New(sha256.New, a.keys[kind])
	m.Write(payload)
	if !hmac.Equal(sig, m.Sum(nil)) {
		return nil, errBadToken
	}
	var c claims
	if err := json.Unmarshal(payload, &c); err != nil || c.Kind != kind {
		return nil, errBadToken
	}
	if kind != kindClient && (c.Exp == 0 || a.now().Unix() >= c.Exp) {
		return nil, errBadToken
	}
	return &c, nil
}

// spend marks a single-use nonce as used; false if it was used before.
func (a *authServer) spend(nonce string, exp int64) bool {
	ok, _ := a.spendAt(nonce, exp)
	return ok
}

// spendAt is spend that also says when an already spent nonce was spent
// (zero if not in this process).
func (a *authServer) spendAt(nonce string, exp int64) (bool, time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.pruneLocked(now)
	if _, ok := a.used[nonce]; ok {
		return false, a.spentAt[nonce]
	}
	a.used[nonce] = time.Unix(exp, 0)
	a.spentAt[nonce] = now
	a.saveStateLocked()
	return true, time.Time{}
}

func nonce() string {
	b := make([]byte, 16)
	rand.Read(b)
	return b64.EncodeToString(b)
}

// fingerprint names a client inside codes and tokens without repeating its id.
func fingerprint(clientID string) string {
	h := sha256.Sum256([]byte(clientID))
	return b64.EncodeToString(h[:12])
}

func (a *authServer) client(id string) (*claims, error) {
	c, err := a.verify(kindClient, id)
	if err != nil {
		return nil, errors.New("unknown client_id")
	}
	return c, nil
}

func (a *authServer) allowedRedirect(u string) bool {
	for _, r := range a.cfg.Redirects {
		if u == r {
			return true
		}
	}
	return false
}

func (a *authServer) resourceURL() string { return a.cfg.BaseURL + "/mcp" }

// checkResource accepts a missing resource parameter or one naming this server.
func (a *authServer) checkResource(r string) bool {
	return r == "" || r == a.resourceURL() || r == a.cfg.BaseURL || r == a.cfg.BaseURL+"/"
}

// bucket is a token bucket: up to size events, one more every per.
type bucket struct {
	mu     sync.Mutex
	size   float64
	tokens float64
	per    time.Duration
	last   time.Time
}

func newBucket(size int, per time.Duration) *bucket {
	return &bucket{size: float64(size), tokens: float64(size), per: per}
}

func (b *bucket) refill(now time.Time) {
	if !b.last.IsZero() {
		b.tokens = min(b.size, b.tokens+float64(now.Sub(b.last))/float64(b.per))
	}
	b.last = now
}

// take uses up one event; false if none was left.
func (b *bucket) take(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refill(now)
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// give returns an event taken by take.
func (b *bucket) give() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tokens = min(b.size, b.tokens+1)
}

// limiter keeps one bucket per key (client IP).
type limiter struct {
	mu      sync.Mutex
	size    int
	per     time.Duration
	buckets map[string]*bucket
	swept   time.Time
}

func newLimiter(size int, per time.Duration) *limiter {
	return &limiter{size: size, per: per, buckets: map[string]*bucket{}}
}

func (l *limiter) get(key string, now time.Time) *bucket {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buckets) > 10000 && now.Sub(l.swept) > time.Minute { // forget keys whose bucket has refilled
		l.swept = now
		for k, b := range l.buckets {
			b.mu.Lock()
			b.refill(now)
			full := b.tokens >= b.size
			b.mu.Unlock()
			if full {
				delete(l.buckets, k)
			}
		}
	}
	b, ok := l.buckets[key]
	if !ok {
		b = newBucket(l.size, l.per)
		l.buckets[key] = b
	}
	return b
}

// clientIP is the caller's address. From a peer in TELEGRAM_MCP_TRUSTED_PROXIES
// (the reverse proxy, which replaces the header) the last X-Forwarded-For entry
// is used; any other peer's header is ignored.
func (a *authServer) clientIP(r *http.Request) net.IP {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer := net.ParseIP(host)
	if peer == nil {
		return net.IPv4zero
	}
	for _, n := range a.cfg.Proxies {
		if !n.Contains(peer) {
			continue
		}
		if xff := r.Header.Values("X-Forwarded-For"); len(xff) > 0 {
			parts := strings.Split(xff[len(xff)-1], ",")
			if ip := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); ip != nil {
				return ip
			}
		}
		break
	}
	return peer
}

// limitKey groups IPv6 clients by /64, which one host usually owns whole.
func limitKey(ip net.IP) string {
	if ip.To4() == nil {
		return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
	}
	return ip.String()
}

// NewHTTPHandler serves the MCP endpoint and the OAuth endpoints Claude uses.
// It fails if the state file can't be read or written: replay protection
// must not silently fall back to memory.
func NewHTTPHandler(server *mcp.Server, cfg *HTTPConfig, maxBody int64) (http.Handler, error) {
	h, a := newHTTPHandler(server, cfg, maxBody)
	if err := a.loadState(); err != nil {
		return nil, fmt.Errorf("TELEGRAM_MCP_STATE_FILE: %w", err)
	}
	if cfg.StateFile != "" {
		a.mu.Lock()
		err := writeFileSync(cfg.StateFile, a.snapshotLocked())
		a.mu.Unlock()
		if err != nil {
			return nil, fmt.Errorf("TELEGRAM_MCP_STATE_FILE is not writable: %w", err)
		}
	}
	return h, nil
}

func newHTTPHandler(server *mcp.Server, cfg *HTTPConfig, maxBody int64) (http.Handler, *authServer) {
	a := newAuthServer(cfg)
	prmURL := cfg.BaseURL + "/.well-known/oauth-protected-resource/mcp"

	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		// Requests come through the edge proxy on loopback with the public Host;
		// they are authenticated below, which is what this check stands in for.
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        maxBody,
	})
	limited := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.calls.take(a.now()) {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		select {
		case a.slots <- struct{}{}:
			defer func() { <-a.slots }()
		case <-r.Context().Done():
			return
		}
		mcpHandler.ServeHTTP(w, r)
	})

	mux := http.NewServeMux()
	mux.Handle("/mcp", auth.RequireBearerToken(a.verifyBearer, &auth.RequireBearerTokenOptions{ResourceMetadataURL: prmURL})(limited))

	prm := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               a.resourceURL(),
		AuthorizationServers:   []string{cfg.BaseURL},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "telegram-bot-mcp",
	})
	mux.Handle("/.well-known/oauth-protected-resource", prm)
	mux.Handle("/.well-known/oauth-protected-resource/mcp", prm)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", a.metadata)
	mux.HandleFunc("POST /register", a.register)
	mux.HandleFunc("GET /authorize", a.authorizePage)
	mux.HandleFunc("POST /authorize", a.authorizeSubmit)
	mux.HandleFunc("POST /token", a.token)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) })
	return mux, a
}

func (a *authServer) verifyBearer(_ context.Context, tok string, _ *http.Request) (*auth.TokenInfo, error) {
	if a.cfg.StaticToken != "" {
		h1, h2 := sha256.Sum256([]byte(tok)), sha256.Sum256([]byte(a.cfg.StaticToken))
		if subtle.ConstantTimeCompare(h1[:], h2[:]) == 1 {
			return &auth.TokenInfo{UserID: "owner", Expiration: a.now().Add(time.Hour)}, nil
		}
	}
	c, err := a.verify(kindAccess, tok)
	if err != nil || a.isRevoked(c.Family) {
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenInfo{UserID: "owner", Expiration: time.Unix(c.Exp, 0)}, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func (a *authServer) metadata(w http.ResponseWriter, _ *http.Request) {
	b := a.cfg.BaseURL
	w.Header().Set("Access-Control-Allow-Origin", "*")
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         b,
		"authorization_endpoint":                         b + "/authorize",
		"token_endpoint":                                 b + "/token",
		"registration_endpoint":                          b + "/register",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"authorization_response_iss_parameter_supported": true,
	})
}

// register is RFC 7591 dynamic client registration for public clients whose
// redirect URIs are all Claude's callback. The client id is a signed copy of
// the registration, so nothing is stored. Every client is public (PKCE, no
// secret) whatever token_endpoint_auth_method it asks for; the response says so.
func (a *authServer) register(w http.ResponseWriter, r *http.Request) {
	if !a.regs.take(a.now()) {
		w.Header().Set("Retry-After", "60")
		oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many registrations")
		return
	}
	var req struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > len(a.cfg.Redirects) {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect_uris must list Claude's callback")
		return
	}
	for _, u := range req.RedirectURIs {
		if !a.allowedRedirect(u) {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "only Claude's connector callback is accepted")
			return
		}
	}
	name := cleanName(req.ClientName)
	id := a.sign(claims{Kind: kindClient, Redirects: req.RedirectURIs, Name: name, Nonce: nonce(), Issued: a.now().Unix()})
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  id,
		"client_id_issued_at":        a.now().Unix(),
		"client_name":                name,
		"redirect_uris":              req.RedirectURIs,
		"token_endpoint_auth_method": "none",
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
	})
}

// cleanName keeps a client_name printable and short; it is shown on the
// authorize page.
func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if invisible(r) || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)
	if rs := []rune(strings.TrimSpace(s)); len(rs) > 60 {
		s = string(rs[:60])
	}
	if s = strings.TrimSpace(s); s == "" {
		return "unnamed client"
	}
	return s
}

// authRequest is a validated authorization request.
type authRequest struct {
	ClientID, ClientName, RedirectURI, State, Challenge, Resource string
}

// parseAuthRequest checks an authorization request. An error before the
// redirect URI is known to be the client's must not redirect (RFC 6749 4.1.2.1).
func (a *authServer) parseAuthRequest(v url.Values) (*authRequest, error) {
	c, err := a.client(v.Get("client_id"))
	if err != nil {
		return nil, err
	}
	ar := &authRequest{
		ClientID:    v.Get("client_id"),
		ClientName:  c.Name,
		RedirectURI: v.Get("redirect_uri"),
		State:       v.Get("state"),
		Challenge:   v.Get("code_challenge"),
		Resource:    v.Get("resource"),
	}
	registered := false
	for _, u := range c.Redirects {
		if u == ar.RedirectURI && a.allowedRedirect(u) {
			registered = true
		}
	}
	if !registered {
		return nil, errors.New("redirect_uri is not registered for this client")
	}
	if v.Get("response_type") != "code" {
		return ar, errors.New("response_type must be code")
	}
	if v.Get("code_challenge_method") != "S256" || len(ar.Challenge) != 43 {
		return ar, errors.New("PKCE with code_challenge_method S256 is required")
	}
	if !a.checkResource(ar.Resource) {
		return ar, errors.New("unknown resource")
	}
	if len(ar.State) > 1024 {
		return ar, errors.New("state is too long")
	}
	return ar, nil
}

var authorizeTmpl = template.Must(template.New("authorize").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Connect telegram-bot-mcp</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:28rem;margin:4rem auto;padding:0 1rem}
input{font:inherit;width:100%;box-sizing:border-box;padding:.5rem;margin:.5rem 0}button{font:inherit;padding:.5rem 1rem}
.err{color:#b00}</style></head><body>
<h1>Connect telegram-bot-mcp</h1>
<p>A client calling itself <b>{{.ClientName}}</b> wants to send Telegram messages as this bot. It will return to <code>{{.Host}}</code>.</p>
<p>Only continue if you just pressed Connect in your own Claude account. Never enter the password from a link someone sent you.</p>
{{if .Error}}<p class="err">{{.Error}}</p>{{end}}
<form method="post" action="/authorize">
{{range $k, $v := .Fields}}<input type="hidden" name="{{$k}}" value="{{$v}}">{{end}}
<label>Owner password<input type="password" name="password" autocomplete="current-password" required autofocus></label>
<button type="submit">Allow</button>
</form></body></html>`))

func securityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'; "+
		"form-action 'self' https://claude.ai https://claude.com")
}

func (a *authServer) renderAuthorize(w http.ResponseWriter, status int, ar *authRequest, msg string) {
	securityHeaders(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	host := ar.RedirectURI
	if u, err := url.Parse(ar.RedirectURI); err == nil {
		host = u.Host
	}
	authorizeTmpl.Execute(w, map[string]any{
		"ClientName": ar.ClientName,
		"Host":       host,
		"Error":      msg,
		"Fields": map[string]string{
			"client_id": ar.ClientID, "redirect_uri": ar.RedirectURI, "state": ar.State,
			"code_challenge": ar.Challenge, "code_challenge_method": "S256",
			"response_type": "code", "resource": ar.Resource,
		},
	})
}

func plainError(w http.ResponseWriter, status int, msg string) {
	securityHeaders(w)
	http.Error(w, msg, status)
}

// redirectError sends an OAuth error back to a verified redirect URI.
func (a *authServer) redirectError(w http.ResponseWriter, r *http.Request, ar *authRequest, code, desc string) {
	q := url.Values{"error": {code}, "error_description": {desc}, "iss": {a.cfg.BaseURL}}
	if ar.State != "" {
		q.Set("state", ar.State)
	}
	http.Redirect(w, r, ar.RedirectURI+"?"+q.Encode(), http.StatusFound)
}

func (a *authServer) authorizePage(w http.ResponseWriter, r *http.Request) {
	ar, err := a.parseAuthRequest(r.URL.Query())
	switch {
	case ar == nil:
		plainError(w, http.StatusBadRequest, err.Error())
	case err != nil:
		a.redirectError(w, r, ar, "invalid_request", err.Error())
	default:
		a.renderAuthorize(w, http.StatusOK, ar, "")
	}
}

func (a *authServer) authorizeSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		plainError(w, http.StatusBadRequest, "bad form")
		return
	}
	ar, err := a.parseAuthRequest(r.PostForm)
	switch {
	case ar == nil:
		plainError(w, http.StatusBadRequest, err.Error())
		return
	case err != nil:
		a.redirectError(w, r, ar, "invalid_request", err.Error())
		return
	}
	// Login CSRF: another site must not be able to post this form (and burn
	// the owner's attempts). Sec-Fetch-Site decides where browsers send it;
	// otherwise Origin must be ours ("null" is not enough).
	if s := r.Header.Get("Sec-Fetch-Site"); s != "" {
		if s != "same-origin" && s != "none" {
			plainError(w, http.StatusForbidden, "cross-site request refused")
			return
		}
	} else if o := r.Header.Get("Origin"); o != "" && o != a.cfg.BaseURL {
		plainError(w, http.StatusForbidden, "cross-site request refused")
		return
	}
	// Each attempt is taken up front and given back when the password is
	// right, so parallel guesses can't all slip past the limit. There is no
	// global limit: it would let anyone lock the owner out, and the password
	// is generated, so guessing it is hopeless anyway.
	now, ip := a.now(), a.clientIP(r)
	mine := a.logins.get(limitKey(ip), now)
	if !mine.take(now) {
		log.Printf("authorize: %s locked out after failed attempts", ip)
		a.renderAuthorize(w, http.StatusTooManyRequests, ar, "Too many failed attempts. Try again in a few minutes.")
		return
	}
	got, want := sha256.Sum256([]byte(r.PostForm.Get("password"))), sha256.Sum256([]byte(a.cfg.Password))
	if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
		log.Printf("authorize: wrong password from %s", ip)
		a.renderAuthorize(w, http.StatusUnauthorized, ar, "Wrong password.")
		return
	}
	mine.give()
	code := a.sign(claims{
		Kind: kindCode, Exp: now.Add(codeTTL).Unix(), Client: fingerprint(ar.ClientID),
		Redirect: ar.RedirectURI, Challenge: ar.Challenge, Nonce: nonce(),
	})
	log.Printf("authorize: granted to client %s (%q) from %s", fingerprint(ar.ClientID), ar.ClientName, ip)
	a.notify("telegram-bot-mcp: a new connection was approved with the owner password.\nClient: %s (%s)\nFrom: %s\nIf this wasn't you, change TELEGRAM_MCP_SECRET and the password now.",
		ar.ClientName, fingerprint(ar.ClientID), ip)
	q := url.Values{"code": {code}, "iss": {a.cfg.BaseURL}}
	if ar.State != "" {
		q.Set("state", ar.State)
	}
	securityHeaders(w)
	http.Redirect(w, r, ar.RedirectURI+"?"+q.Encode(), http.StatusFound)
}

func (a *authServer) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "bad form")
		return
	}
	f := r.PostForm
	clientID := f.Get("client_id")
	if _, err := a.client(clientID); err != nil {
		oauthError(w, http.StatusUnauthorized, "invalid_client", err.Error())
		return
	}
	if !a.checkResource(f.Get("resource")) {
		oauthError(w, http.StatusBadRequest, "invalid_target", "unknown resource")
		return
	}
	fp := fingerprint(clientID)
	var family string
	switch f.Get("grant_type") {
	case "authorization_code":
		c, err := a.verify(kindCode, f.Get("code"))
		if err != nil || c.Client != fp || c.Redirect != f.Get("redirect_uri") {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "invalid code")
			return
		}
		sum := sha256.Sum256([]byte(f.Get("code_verifier")))
		if v := f.Get("code_verifier"); !pkceVerifier.MatchString(v) ||
			subtle.ConstantTimeCompare([]byte(b64.EncodeToString(sum[:])), []byte(c.Challenge)) != 1 {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
			return
		}
		// RFC 9700 4.14/2.1.1: a replayed code or refresh token means one of
		// two holders is an attacker, so the whole grant is revoked.
		if !a.spend(c.Nonce, c.Exp) {
			if a.isRevoked(c.Nonce) {
				oauthError(w, http.StatusBadRequest, "invalid_grant", "code already used")
				return
			}
			a.revoke(c.Nonce)
			log.Printf("token: authorization code replayed (client %s); grant revoked", fp)
			a.notify("telegram-bot-mcp: an authorization code was used twice (client %s). That grant is revoked; reconnect if it was yours.", fp)
			oauthError(w, http.StatusBadRequest, "invalid_grant", "code already used")
			return
		}
		family = c.Nonce
	case "refresh_token":
		c, err := a.verify(kindRefresh, f.Get("refresh_token"))
		if err != nil || c.Client != fp || c.Family == "" || a.isRevoked(c.Family) {
			oauthError(w, http.StatusBadRequest, "invalid_grant", "invalid refresh token")
			return
		}
		if first, at := a.spendAt(c.Nonce, c.Exp); !first {
			// A retry right after a lost response gets fresh tokens for the
			// same grant instead of killing it (RFC 9700 4.14.2 allows this).
			if !at.IsZero() && a.now().Sub(at) < refreshGrace {
				log.Printf("token: refresh retried within %s (client %s)", refreshGrace, fp)
				family = c.Family
				break
			}
			a.revoke(c.Family)
			log.Printf("token: refresh token replayed (client %s); grant revoked", fp)
			a.notify("telegram-bot-mcp: a refresh token was used twice (client %s), so it may have leaked. That connection is revoked; reconnect it in Claude.", fp)
			oauthError(w, http.StatusBadRequest, "invalid_grant", "refresh token already used")
			return
		}
		family = c.Family
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
		return
	}
	now := a.now()
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  a.sign(claims{Kind: kindAccess, Exp: now.Add(accessTTL).Unix(), Client: fp, Family: family}),
		"token_type":    "Bearer",
		"expires_in":    int(accessTTL.Seconds()),
		"refresh_token": a.sign(claims{Kind: kindRefresh, Exp: now.Add(refreshTTL).Unix(), Client: fp, Nonce: nonce(), Family: family}),
	})
}

// RunHTTP serves the handler on addr until ctx is done.
func RunHTTP(ctx context.Context, addr string, h http.Handler) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdown)
	}
}
