package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Client is a minimal Telegram Bot API client: one HTTP POST per method call.
type Client struct {
	BaseURL string // e.g. https://api.telegram.org
	Token   string
	HTTP    *http.Client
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

func NewClient(baseURL, token string) *Client {
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		HTTP:    &http.Client{Timeout: 2 * time.Minute},
	}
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
	return c.do(ctx, method, "application/json", bytes.NewReader(body))
}

// Upload invokes a method as multipart/form-data. files maps a form field
// (e.g. "photo", "document", or an attach:// name) to a local file path.
// Non-string params are JSON-encoded, as the Bot API expects.
func (c *Client) Upload(ctx context.Context, method string, params map[string]any, files map[string]string) (json.RawMessage, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range params {
		var s string
		switch v := v.(type) {
		case string:
			s = v
		default:
			b, err := json.Marshal(v)
			if err != nil {
				return nil, fmt.Errorf("encode param %q: %w", k, err)
			}
			s = string(b)
		}
		if err := w.WriteField(k, s); err != nil {
			return nil, err
		}
	}
	for field, path := range files {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		part, err := w.CreateFormFile(field, filepath.Base(path))
		if err == nil {
			_, err = io.Copy(part, f)
		}
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return c.do(ctx, method, w.FormDataContentType(), &buf)
}

func (c *Client) do(ctx context.Context, method, contentType string, body io.Reader) (json.RawMessage, error) {
	url := c.BaseURL + "/bot" + c.Token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		return nil, c.redact(err)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, c.redact(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, c.redact(err)
	}
	var r apiResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("telegram %s: HTTP %d, non-JSON response", method, resp.StatusCode)
	}
	if !r.OK {
		e := &APIError{Method: method, Code: r.ErrorCode, Description: r.Description}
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
	if err == nil || c.Token == "" {
		return err
	}
	return fmt.Errorf("%s", strings.ReplaceAll(err.Error(), c.Token, "<token>"))
}
