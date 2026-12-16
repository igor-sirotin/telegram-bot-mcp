package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

const (
	callTimeout   = 60 * time.Second
	uploadTimeout = 10 * time.Minute
	maxResponse   = 16 << 20
)

var tokenFormat = regexp.MustCompile(`^[0-9]{1,20}:[A-Za-z0-9_-]{20,100}$`)

// Client is a minimal Telegram Bot API client: one HTTP POST per method call.
type Client struct {
	baseURL string // e.g. https://api.telegram.org
	token   string
	http    *http.Client
}

// APIError is an error returned by the Bot API ("ok": false).
type APIError struct {
	Method      string
	Code        int
	Description string
	RetryAfter  int
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("telegram %s: %d %s", e.Method, e.Code, e.Description)
	if e.RetryAfter > 0 {
		msg += fmt.Sprintf(" (retry after %ds)", e.RetryAfter)
	}
	return msg
}

type apiResponse struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	ErrorCode   int             `json:"error_code"`
	Description string          `json:"description"`
	Parameters  *struct {
		RetryAfter      int   `json:"retry_after"`
		MigrateToChatID int64 `json:"migrate_to_chat_id"`
	} `json:"parameters"`
}

// NewClient checks the token format (it becomes part of the URL path) and
// that the API is reached over HTTPS, or plain HTTP only on loopback.
func NewClient(baseURL, token string) (*Client, error) {
	if !tokenFormat.MatchString(token) {
		return nil, errors.New("bot token has an unexpected format (want <digits>:<secret> from @BotFather)")
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("invalid API URL %q", baseURL)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return nil, fmt.Errorf("API URL %q: use https (plain http only on loopback)", baseURL)
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http: &http.Client{
			// The Bot API never redirects; don't carry a request elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Call invokes a method with a JSON body and returns the raw "result".
func (c *Client) Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if params == nil {
		params = map[string]any{}
	}
	body, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("encode params: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return c.do(ctx, method, "application/json", bytes.NewReader(body))
}

// UploadPart is one file in a multipart call: either a local file at Path
// (already checked by the caller) or inline Data.
type UploadPart struct {
	Field    string // form field: photo, document, ... or an attach:// name
	Filename string
	Path     string
	Info     os.FileInfo // what Path was when it was checked
	Data     []byte
}

// Upload invokes a method as multipart/form-data. Non-string params are
// JSON-encoded, as the Bot API expects; null params are left out. Local files
// are streamed, not buffered, and never past maxBytes.
func (c *Client) Upload(ctx context.Context, method string, params map[string]any, parts []UploadPart, maxBytes int64) (json.RawMessage, error) {
	fields := make(map[string]string, len(params))
	for k, v := range params {
		switch v := v.(type) {
		case nil:
			continue
		case string:
			fields[k] = v
		default:
			b, err := json.Marshal(v)
			if err != nil {
				return nil, fmt.Errorf("encode param %q: %w", k, err)
			}
			fields[k] = string(b)
		}
	}

	// Open local files up front so errors surface before any bytes are sent,
	// and re-check what was opened: the path may have changed since it was
	// resolved.
	readers := make([]io.Reader, len(parts))
	var opened []*os.File
	defer func() {
		for _, f := range opened {
			f.Close()
		}
	}()
	for i, part := range parts {
		if part.Path == "" {
			readers[i] = bytes.NewReader(part.Data)
			continue
		}
		f, err := os.Open(part.Path)
		if err != nil {
			return nil, err
		}
		opened = append(opened, f)
		st, err := f.Stat()
		if err != nil {
			return nil, err
		}
		// The opened file must be the one that was checked: a directory on the
		// path could have been swapped for a symlink in between.
		if !st.Mode().IsRegular() || st.Size() > maxBytes || part.Info == nil || !os.SameFile(st, part.Info) {
			return nil, fmt.Errorf("%s changed since it was checked", part.Path)
		}
		readers[i] = io.LimitReader(f, maxBytes) // never more than allowed, even if the file grows
	}

	pr, pw := io.Pipe()
	w := multipart.NewWriter(pw)
	go func() {
		err := func() error {
			for k, v := range fields {
				if err := w.WriteField(k, v); err != nil {
					return err
				}
			}
			for i, part := range parts {
				fw, err := w.CreateFormFile(part.Field, part.Filename)
				if err != nil {
					return err
				}
				if _, err := io.Copy(fw, readers[i]); err != nil {
					return fmt.Errorf("read %s: %w", part.Filename, err)
				}
			}
			return w.Close()
		}()
		pw.CloseWithError(err)
	}()

	ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()
	res, err := c.do(ctx, method, w.FormDataContentType(), pr)
	pr.Close() // unblock the writer if the request ended early
	return res, err
}

func (c *Client) do(ctx context.Context, method, contentType string, body io.Reader) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/bot"+c.token+"/"+method, body)
	if err != nil {
		return nil, c.redact(err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.redact(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, c.redact(err)
	}
	if len(raw) > maxResponse {
		return nil, fmt.Errorf("telegram %s: response over %d bytes", method, maxResponse)
	}
	var r apiResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("telegram %s: HTTP %d, non-JSON response", method, resp.StatusCode)
	}
	if !r.OK {
		e := &APIError{Method: method, Code: r.ErrorCode, Description: r.Description}
		if e.Code == 0 {
			e.Code = resp.StatusCode
		}
		if r.Parameters != nil {
			e.RetryAfter = r.Parameters.RetryAfter
			if r.Parameters.MigrateToChatID != 0 {
				e.Description += fmt.Sprintf(" (chat migrated to %d)", r.Parameters.MigrateToChatID)
			}
		}
		return nil, e
	}
	return r.Result, nil
}

// redact strips the bot token from errors: net/http errors include the URL.
func (c *Client) redact(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	msg = strings.ReplaceAll(msg, c.token, "<token>")
	msg = strings.ReplaceAll(msg, url.PathEscape(c.token), "<token>")
	return errors.New(msg)
}
