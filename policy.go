package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// DefaultDenied are methods that would consume or redirect updates, or log the
// bot out. Receiving is handled elsewhere, so this server never touches them
// unless TELEGRAM_DENIED_METHODS overrides the list.
var DefaultDenied = []string{"getUpdates", "setWebhook", "deleteWebhook", "logOut", "close"}

var methodName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)

// Policy decides which calls are allowed. Method names are case-insensitive,
// like the Bot API itself.
type Policy struct {
	Allowed    map[string]bool // nil: every method not denied
	Denied     map[string]bool
	Chats      map[string]bool // nil: any chat
	UploadDirs []string        // nil: any readable file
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
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' })
}

// PolicyFromEnv reads TELEGRAM_ALLOWED_METHODS, TELEGRAM_DENIED_METHODS,
// TELEGRAM_ALLOWED_CHATS and TELEGRAM_UPLOAD_DIRS.
func PolicyFromEnv(getenv func(string) (string, bool)) (*Policy, error) {
	p := &Policy{Denied: lowerSet(DefaultDenied)}
	if v, ok := getenv("TELEGRAM_ALLOWED_METHODS"); ok && strings.TrimSpace(v) != "" {
		p.Allowed = lowerSet(splitList(v))
	}
	if v, ok := getenv("TELEGRAM_DENIED_METHODS"); ok {
		p.Denied = lowerSet(splitList(v)) // set but empty: deny nothing
	}
	if v, ok := getenv("TELEGRAM_ALLOWED_CHATS"); ok && strings.TrimSpace(v) != "" {
		p.Chats = map[string]bool{}
		for _, c := range splitList(v) {
			p.Chats[c] = true
		}
	}
	if v, ok := getenv("TELEGRAM_UPLOAD_DIRS"); ok && strings.TrimSpace(v) != "" {
		for _, d := range filepath.SplitList(v) {
			if d = strings.TrimSpace(d); d == "" {
				continue
			}
			d, err := filepath.Abs(expandHome(d))
			if err != nil {
				return nil, err
			}
			if r, err := filepath.EvalSymlinks(d); err == nil {
				d = r
			}
			p.UploadDirs = append(p.UploadDirs, d)
		}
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
	return nil
}

// CheckChat enforces TELEGRAM_ALLOWED_CHATS on chat_id. Methods that take no
// chat_id (setMyCommands, answerCallbackQuery, ...) are not restricted.
func (p *Policy) CheckChat(params map[string]any) error {
	if p.Chats == nil {
		return nil
	}
	v, ok := params["chat_id"]
	if !ok {
		return nil
	}
	id, err := chatString(v)
	if err != nil {
		return err
	}
	if !p.Chats[id] {
		return fmt.Errorf("chat %s is not in TELEGRAM_ALLOWED_CHATS", id)
	}
	return nil
}

func chatString(v any) (string, error) {
	switch v := v.(type) {
	case string:
		return strings.TrimSpace(v), nil
	case float64:
		if v != float64(int64(v)) {
			return "", fmt.Errorf("chat_id %v is not an integer", v)
		}
		return strconv.FormatInt(int64(v), 10), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case int:
		return strconv.Itoa(v), nil
	default:
		return "", fmt.Errorf("chat_id must be a number or @username, got %T", v)
	}
}

// ResolveUpload returns the real path of a file allowed for upload.
func (p *Policy) ResolveUpload(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty file path")
	}
	abs, err := filepath.Abs(expandHome(path))
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	st, err := os.Stat(real)
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	if p.UploadDirs == nil {
		return real, nil
	}
	for _, d := range p.UploadDirs {
		if rel, err := filepath.Rel(d, real); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return real, nil
		}
	}
	return "", fmt.Errorf("%s is outside TELEGRAM_UPLOAD_DIRS", path)
}
