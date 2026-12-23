package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// DefaultDenied are refused unless TELEGRAM_DENIED_METHODS overrides the list:
//   - methods that would consume or redirect updates, or log the bot out
//     (receiving is handled elsewhere);
//   - getWebhookInfo, which exposes the receiver's webhook URL;
//   - methods that spend or move the bot's Telegram Stars or gifts.
var DefaultDenied = []string{
	"getUpdates", "setWebhook", "deleteWebhook", "getWebhookInfo", "logOut", "close",
	"sendGift", "giftPremiumSubscription", "upgradeGift", "transferGift",
	"transferBusinessAccountStars", "refundStarPayment", "editUserStarSubscription",
}

// inlineOnly are methods whose destination is not a chat_id but an inline or
// Web App query id. A chat allowlist cannot cover them, so they are refused
// while TELEGRAM_ALLOWED_CHATS is set.
var inlineOnly = []string{"answerInlineQuery", "answerWebAppQuery", "savePreparedInlineMessage"}

// targetKeys are params that name a chat or user a call acts on or reads
// from. They are checked at the top level and inside targetObjects.
var targetKeys = []string{"chat_id", "user_id", "from_chat_id", "sender_chat_id"}

// targetObjects are nested params whose own chat_id/user_id name a chat:
// reply_parameters can quote a message from another chat, scope sets
// commands for one.
var targetObjects = []string{"reply_parameters", "scope"}

var (
	methodName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,63}$`)
	fieldName  = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
	username   = regexp.MustCompile(`^@[A-Za-z][A-Za-z0-9_]{3,31}$`)
)

// maxSafeInt is the largest integer a float64 (a JSON number decoded into any)
// holds exactly. Telegram ids fit in 52 bits.
const maxSafeInt = 1<<53 - 1

// Policy decides which calls are allowed. Method names are case-insensitive,
// like the Bot API itself.
type Policy struct {
	Allowed        map[string]bool // nil: every method not denied
	Denied         map[string]bool
	Chats          map[string]bool // canonical ids / lowercase @usernames; nil: any chat
	UploadDirs     []string        // nil: no folder restriction (see ResolveUpload)
	MaxUploadBytes int64
	// NoPaths turns uploads by local path off whatever else is set. The HTTP
	// mode sets it: a remote client must never read files on the server.
	NoPaths bool
	// NoFetch refuses parameters that make Telegram's servers fetch a URL
	// (files by URL, images in rich messages) and turns link previews off,
	// so a prompt injection can't leak data in a URL's query string even
	// through an allowed chat. The HTTP mode sets it.
	NoFetch bool
}

func lowerSet(items []string) map[string]bool {
	m := map[string]bool{}
	for _, s := range items {
		if s = strings.TrimSpace(s); s != "" {
			m[strings.ToLower(s)] = true
		}
	}
	return m
}

func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' || r == '\t' })
}

// PolicyFromEnv reads TELEGRAM_ALLOWED_METHODS, TELEGRAM_DENIED_METHODS,
// TELEGRAM_ALLOWED_CHATS, TELEGRAM_UPLOAD_DIRS and TELEGRAM_MAX_UPLOAD_MB.
func PolicyFromEnv(getenv func(string) (string, bool)) (*Policy, error) {
	p := &Policy{Denied: lowerSet(DefaultDenied), MaxUploadBytes: 50 << 20}
	if v, ok := getenv("TELEGRAM_ALLOWED_METHODS"); ok && strings.TrimSpace(v) != "" {
		p.Allowed = lowerSet(splitList(v))
		for m := range p.Allowed {
			if !methodName.MatchString(m) {
				return nil, fmt.Errorf("TELEGRAM_ALLOWED_METHODS: invalid method %q", m)
			}
		}
	}
	if v, ok := getenv("TELEGRAM_DENIED_METHODS"); ok {
		p.Denied = lowerSet(splitList(v)) // set but empty: deny nothing
	}
	if v, ok := getenv("TELEGRAM_ALLOWED_CHATS"); ok && strings.TrimSpace(v) != "" {
		p.Chats = map[string]bool{}
		for _, c := range splitList(v) {
			id, err := canonicalTarget(c)
			if err != nil {
				return nil, fmt.Errorf("TELEGRAM_ALLOWED_CHATS: %w", err)
			}
			p.Chats[id] = true
		}
	}
	if v, ok := getenv("TELEGRAM_UPLOAD_DIRS"); ok && strings.TrimSpace(v) != "" {
		for _, d := range filepath.SplitList(v) {
			if d = strings.TrimSpace(d); d == "" {
				continue
			}
			abs, err := filepath.Abs(expandHome(d))
			if err != nil {
				return nil, err
			}
			real, err := filepath.EvalSymlinks(abs)
			if err != nil {
				return nil, fmt.Errorf("TELEGRAM_UPLOAD_DIRS: %w", err)
			}
			if real == string(filepath.Separator) || pseudoFS(real) {
				return nil, fmt.Errorf("TELEGRAM_UPLOAD_DIRS: %s is not allowed", d)
			}
			p.UploadDirs = append(p.UploadDirs, real)
		}
	}
	if v, ok := getenv("TELEGRAM_MAX_UPLOAD_MB"); ok && strings.TrimSpace(v) != "" {
		mb, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil || mb <= 0 || mb > 2000 {
			return nil, fmt.Errorf("TELEGRAM_MAX_UPLOAD_MB: want 1..2000, got %q", v)
		}
		p.MaxUploadBytes = mb << 20
	}
	return p, nil
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, p[1:])
		}
	}
	return p
}

// pseudoFS reports paths under Linux kernel filesystems: /proc/self/environ
// would hand out the token when it is passed in the environment.
func pseudoFS(p string) bool {
	for _, root := range []string{"/proc", "/sys", "/dev"} {
		if p == root || strings.HasPrefix(p, root+"/") {
			return true
		}
	}
	return false
}

func (p *Policy) CheckMethod(method string) error {
	if !methodName.MatchString(method) {
		return fmt.Errorf("invalid method name %q", method)
	}
	m := strings.ToLower(method)
	if p.Denied[m] {
		return fmt.Errorf("method %s is denied by this server's policy", method)
	}
	if p.Allowed != nil && !p.Allowed[m] {
		return fmt.Errorf("method %s is not in TELEGRAM_ALLOWED_METHODS", method)
	}
	if p.Chats != nil {
		for _, im := range inlineOnly {
			if strings.EqualFold(method, im) {
				return fmt.Errorf("method %s has no chat_id, so it is refused while TELEGRAM_ALLOWED_CHATS is set", method)
			}
		}
	}
	return nil
}

// CheckTargets enforces TELEGRAM_ALLOWED_CHATS on chat_id and user_id, and
// rewrites them to the canonical form it checked, so Telegram gets exactly the
// value that was allowed. Keys that differ from a target key only in case are
// refused rather than guessed at.
func (p *Policy) CheckTargets(params map[string]any) error {
	if err := p.checkTargetsIn(params, ""); err != nil {
		return err
	}
	for _, o := range targetObjects {
		for k := range params {
			if k != o && strings.EqualFold(k, o) {
				return fmt.Errorf("param %q: use %q", k, o)
			}
		}
		if v, ok := params[o]; ok && v != nil {
			m, ok := v.(map[string]any)
			if !ok {
				return fmt.Errorf("%s must be an object", o)
			}
			if err := p.checkTargetsIn(m, o+"."); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Policy) checkTargetsIn(params map[string]any, prefix string) error {
	for k := range params {
		for _, t := range targetKeys {
			if k != t && strings.EqualFold(k, t) {
				return fmt.Errorf("param %s%q: use %q", prefix, k, t)
			}
		}
	}
	if p.Chats == nil {
		return nil
	}
	if prefix == "" {
		for _, k := range []string{"inline_message_id", "business_connection_id"} {
			if _, ok := params[k]; ok {
				return fmt.Errorf("%s is refused while TELEGRAM_ALLOWED_CHATS is set", k)
			}
		}
	}
	for _, k := range targetKeys {
		v, ok := params[k]
		if !ok {
			continue
		}
		id, err := targetString(v)
		if err != nil {
			return fmt.Errorf("%s%s: %w", prefix, k, err)
		}
		if !p.Chats[id] {
			return fmt.Errorf("%s%s %s is not in TELEGRAM_ALLOWED_CHATS", prefix, k, id)
		}
		if n, err := strconv.ParseInt(id, 10, 64); err == nil {
			params[k] = n
		} else {
			params[k] = id
		}
	}
	return nil
}

// fileKeys are params (at any depth) that take an InputFile, which may be a
// URL for Telegram to download.
var fileKeys = map[string]bool{
	"photo": true, "document": true, "video": true, "audio": true, "animation": true, "voice": true,
	"video_note": true, "sticker": true, "thumbnail": true, "thumb": true, "cover": true, "media": true,
	"png_sticker": true, "tgs_sticker": true, "webm_sticker": true, "photo_url": true, "thumbnail_url": true,
}

var (
	// Under NoFetch a file param may only name a file already on Telegram or
	// an uploaded part; anything else could be a URL (with or without a
	// scheme) that Telegram downloads.
	fileIDOrAttach = regexp.MustCompile(`^(attach://[A-Za-z0-9_]{1,64}|[A-Za-z0-9_-]{20,255})$`)
	// richSource finds attributes that load a resource; their values must be
	// tg:// references to media passed in rich_message.media.
	richSource   = regexp.MustCompile(`(?i)\b(src|srcset|poster|data|background|lowsrc|action|formaction)\s*=\s*("[^"]*"|'[^']*'|[^\s>]+)`)
	richFetchTag = regexp.MustCompile(`(?i)(url\s*\(|@import|<\s*(link|meta|base|iframe|frame|object|embed|source|track|script|style|svg|image|form|input)\b)`)
	mdImage      = regexp.MustCompile(`!\[`)
	mdTgImage    = regexp.MustCompile(`!\[[^\]\[\n]*\]\(\s*<?tg://`)
	mdRefDef     = regexp.MustCompile(`(?m)^\s{0,3}\[[^\]\n]+\]:\s*\S`)
)

// linkPreviewMethods get link_preview_options forced off under NoFetch.
var linkPreviewMethods = map[string]bool{"sendmessage": true, "editmessagetext": true, "sendrichmessage": true}

// CheckFetch enforces NoFetch: nothing in params may make Telegram's servers
// fetch a URL. File params must be file_ids or attach:// parts, rich messages
// may only show media by tg:// reference, objects may not be smuggled in as
// JSON strings, and link previews are off.
func (p *Policy) CheckFetch(method string, params map[string]any) error {
	if !p.NoFetch {
		return nil
	}
	if err := checkNoFetch(params, ""); err != nil {
		return err
	}
	if linkPreviewMethods[strings.ToLower(method)] {
		params["link_preview_options"] = map[string]any{"is_disabled": true}
	}
	return nil
}

func checkNoFetch(v any, path string) error {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			kp := path + k
			s, ok := x.(string)
			if !ok {
				if err := checkNoFetch(x, kp+"."); err != nil {
					return err
				}
				continue
			}
			lk := strings.ToLower(k)
			switch {
			case fileKeys[lk]:
				if !fileIDOrAttach.MatchString(s) {
					return fmt.Errorf("%s: only a file_id or attach://name is accepted on this server (Telegram would fetch a URL); send the file inline with upload", kp)
				}
			case lk == "html":
				if err := checkRichHTML(s); err != nil {
					return fmt.Errorf("%s: %w", kp, err)
				}
			case lk == "markdown":
				if err := checkRichMarkdown(s); err != nil {
					return fmt.Errorf("%s: %w", kp, err)
				}
			default:
				// The Bot API also takes any object or array param as a JSON
				// string, which this check could not see into.
				if t := strings.TrimSpace(s); (strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")) && json.Valid([]byte(t)) {
					return fmt.Errorf("%s: pass objects and arrays as JSON values, not as strings", kp)
				}
			}
		}
	case []any:
		for i, x := range v {
			if s, ok := x.(string); ok {
				if t := strings.TrimSpace(s); (strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")) && json.Valid([]byte(t)) {
					return fmt.Errorf("%s%d: pass objects and arrays as JSON values, not as strings", path, i)
				}
				continue
			}
			if err := checkNoFetch(x, fmt.Sprintf("%s%d.", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

const noExternal = "external resources are refused on this server; put images in rich_message.media and reference them as tg://photo?id=..."

func checkRichHTML(s string) error {
	u := html.UnescapeString(s)
	if richFetchTag.MatchString(u) {
		return errors.New(noExternal)
	}
	for _, m := range richSource.FindAllStringSubmatch(u, -1) {
		val := strings.TrimSpace(strings.Trim(m[2], `"'`))
		if !strings.HasPrefix(strings.ToLower(val), "tg://") {
			return errors.New(noExternal)
		}
	}
	return nil
}

func checkRichMarkdown(s string) error {
	if mdRefDef.MatchString(s) {
		return errors.New("reference-style link definitions are refused on this server; use inline links")
	}
	if len(mdImage.FindAllStringIndex(s, -1)) != len(mdTgImage.FindAllStringIndex(s, -1)) {
		return errors.New(noExternal)
	}
	// Inline HTML is allowed in Markdown too.
	return checkRichHTML(s)
}

// canonicalTarget normalises a chat or user id: integers in decimal without
// leading zeros or "+", @usernames in lower case.
func canonicalTarget(s string) (string, error) {
	s = strings.TrimSpace(s)
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > maxSafeInt || n < -maxSafeInt {
			return "", fmt.Errorf("id %s out of range", s)
		}
		return strconv.FormatInt(n, 10), nil
	}
	if username.MatchString(s) {
		return strings.ToLower(s), nil
	}
	return "", fmt.Errorf("%q is neither a numeric id nor an @username", s)
}

func targetString(v any) (string, error) {
	switch v := v.(type) {
	case string:
		return canonicalTarget(v)
	case float64:
		if math.IsNaN(v) || math.Abs(v) > maxSafeInt || v != math.Trunc(v) {
			return "", fmt.Errorf("%v is not a valid id", v)
		}
		return strconv.FormatInt(int64(v), 10), nil
	case int64:
		return canonicalTarget(strconv.FormatInt(v, 10))
	case int:
		return canonicalTarget(strconv.Itoa(v))
	default:
		return "", fmt.Errorf("must be a number or @username, got %T", v)
	}
}

// CheckFileField validates a multipart field name for a local file.
func CheckFileField(field string, params map[string]any) error {
	if !fieldName.MatchString(field) {
		return fmt.Errorf("invalid file field %q", field)
	}
	reserved := append(append([]string{"inline_message_id", "business_connection_id"}, targetKeys...), targetObjects...)
	for _, t := range reserved {
		if strings.EqualFold(field, t) {
			return fmt.Errorf("file field %q is not allowed", field)
		}
	}
	for k := range params {
		if strings.EqualFold(k, field) {
			return fmt.Errorf("%q is both a param and a file", field)
		}
	}
	return nil
}

// PathUploads reports whether upload may read local files by path. Either
// TELEGRAM_UPLOAD_DIRS names where they may come from, or
// TELEGRAM_ALLOWED_CHATS limits where they can go; with neither, a prompt
// injection could send any file to any chat.
func (p *Policy) PathUploads() bool {
	return !p.NoPaths && (len(p.UploadDirs) > 0 || p.Chats != nil)
}

// sensitivePath reports why a path must not be uploaded when no
// TELEGRAM_UPLOAD_DIRS were configured: hidden files and folders hold keys and
// credentials (.ssh, .aws, .config/gh, .env, .git/config, .netrc), and
// ~/Library holds the Keychains and Claude Desktop's own config, which
// contains this server's token.
func sensitivePath(real string) string {
	for _, c := range strings.Split(filepath.ToSlash(real), "/") {
		if strings.HasPrefix(c, ".") && c != "." && c != ".." {
			return "hidden file or folder"
		}
	}
	// Compare by identity, not by string: macOS file systems ignore case
	// (~/library) and firmlinks (/System/Volumes/Data/Users/...) give the same
	// folder another path that EvalSymlinks keeps.
	var libs []os.FileInfo
	for _, home := range homeDirs() {
		if st, err := os.Stat(filepath.Join(home, "Library")); err == nil && st.IsDir() {
			libs = append(libs, st)
		}
	}
	for dir := real; ; dir = filepath.Dir(dir) {
		if st, err := os.Stat(dir); err == nil {
			for _, lib := range libs {
				if os.SameFile(st, lib) {
					return "~/Library"
				}
			}
		}
		if parent := filepath.Dir(dir); parent == dir {
			return ""
		}
	}
}

// homeDirs returns $HOME and the account's home from the user database, which
// differ if the server was started with another HOME.
func homeDirs() []string {
	var dirs []string
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		dirs = append(dirs, h)
	}
	if u, err := user.Current(); err == nil && u.HomeDir != "" && (len(dirs) == 0 || u.HomeDir != dirs[0]) {
		dirs = append(dirs, u.HomeDir)
	}
	return dirs
}

// ResolveUpload returns the real path of a file allowed for upload.
func (p *Policy) ResolveUpload(path string) (string, os.FileInfo, error) {
	if p.NoPaths {
		return "", nil, errors.New("uploads by path are disabled on this server; pass the content inline (text or base64)")
	}
	if !p.PathUploads() {
		return "", nil, errors.New("uploads by path need TELEGRAM_ALLOWED_CHATS or TELEGRAM_UPLOAD_DIRS; pass the content inline instead")
	}
	if path == "" {
		return "", nil, errors.New("empty file path")
	}
	if !filepath.IsAbs(expandHome(path)) {
		return "", nil, fmt.Errorf("%s: use an absolute path", path)
	}
	abs, err := filepath.Abs(expandHome(path))
	if err != nil {
		return "", nil, err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", nil, err
	}
	if pseudoFS(real) {
		return "", nil, fmt.Errorf("%s is not allowed", path)
	}
	if len(p.UploadDirs) == 0 {
		if reason := sensitivePath(real); reason != "" {
			return "", nil, fmt.Errorf("%s is not allowed (%s); set TELEGRAM_UPLOAD_DIRS to allow specific folders", path, reason)
		}
	}
	inside := len(p.UploadDirs) == 0
	for _, d := range p.UploadDirs {
		if rel, err := filepath.Rel(d, real); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			inside = true
			break
		}
	}
	if !inside {
		return "", nil, fmt.Errorf("%s is outside TELEGRAM_UPLOAD_DIRS", path)
	}
	st, err := os.Stat(real)
	if err != nil {
		return "", nil, err
	}
	if !st.Mode().IsRegular() {
		return "", nil, fmt.Errorf("%s is not a regular file", path)
	}
	if st.Size() > p.MaxUploadBytes {
		return "", nil, fmt.Errorf("%s is %d bytes, over the %d byte limit", path, st.Size(), p.MaxUploadBytes)
	}
	return real, st, nil
}
