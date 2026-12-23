// Command telegram-bot-mcp is a local stdio MCP server that exposes the
// Telegram Bot API to Claude: any method by name, plus file uploads.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var version = ""

func init() {
	if version != "" {
		return // set with -ldflags "-X main.version=..."
	}
	version = "dev"
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		version = bi.Main.Version // go install ...@vX.Y.Z
	}
}

const defaultKeychainService = "telegram-bot-mcp"

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	httpAddr := flag.String("http", "", "serve Streamable HTTP with OAuth on this address (e.g. 127.0.0.1:8093) instead of stdio")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}

	// stdout is the MCP channel: log to stderr only.
	log.SetOutput(os.Stderr)
	log.SetFlags(0)
	log.SetPrefix("telegram-bot-mcp: ")

	token, err := loadToken(os.LookupEnv)
	if err != nil {
		log.Fatal(err)
	}
	policy, err := PolicyFromEnv(os.LookupEnv)
	if err != nil {
		log.Fatal(err)
	}
	baseURL := "https://api.telegram.org"
	if v := os.Getenv("TELEGRAM_API_URL"); v != "" {
		baseURL = v
	}

	client, err := NewClient(baseURL, token)
	if err != nil {
		log.Fatal(err)
	}
	if *httpAddr != "" {
		if err := runHTTP(*httpAddr, client, policy); err != nil {
			log.Fatal(err)
		}
		return
	}
	if policy.Chats == nil {
		log.Print("warning: TELEGRAM_ALLOWED_CHATS is not set; calls may target any chat the bot can reach")
	}
	if !policy.PathUploads() {
		log.Print("uploads by local path disabled: set TELEGRAM_ALLOWED_CHATS or TELEGRAM_UPLOAD_DIRS (inline content still works)")
	}

	server := NewServer(client, policy)
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Fatal(err)
	}
}

// runHTTP serves the tools to remote clients. It is stricter than stdio mode:
// a chat allowlist is required and uploads by local path are off.
func runHTTP(addr string, client *Client, policy *Policy) error {
	cfg, err := HTTPConfigFromEnv(os.LookupEnv)
	if err != nil {
		return err
	}
	if policy.Chats == nil {
		return errors.New("HTTP mode needs TELEGRAM_ALLOWED_CHATS")
	}
	if policy.Allowed == nil {
		return errors.New("HTTP mode needs TELEGRAM_ALLOWED_METHODS (e.g. sendMessage,sendRichMessage,sendDocument,sendPhoto)")
	}
	policy.NoPaths = true
	policy.NoFetch = true
	if owner, err := alertChat(policy); err != nil {
		return err
	} else if owner != nil {
		cfg.Notify = func(text string) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := client.Call(ctx, "sendMessage", map[string]any{"chat_id": owner, "text": text}); err != nil {
				log.Printf("notify: %v", err)
			}
		}
	} else {
		log.Print("warning: no alert chat; set TELEGRAM_MCP_ALERT_CHAT to be told about new connections")
	}
	if v, ok := os.LookupEnv("TELEGRAM_MAX_UPLOAD_MB"); !ok || strings.TrimSpace(v) == "" {
		policy.MaxUploadBytes = defaultRemoteUploadBytes
	}
	// Files arrive base64 encoded inside the JSON-RPC request.
	maxBody := policy.MaxUploadBytes/3*4 + 1<<20
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Printf("%s serving %s/mcp on %s", version, cfg.BaseURL, addr)
	h, err := NewHTTPHandler(NewServer(client, policy), cfg, maxBody)
	if err != nil {
		return err
	}
	return RunHTTP(ctx, addr, h)
}

// alertChat is where grant and replay alerts go: TELEGRAM_MCP_ALERT_CHAT
// (which must be allowed), or the only allowed chat.
func alertChat(p *Policy) (any, error) {
	id := strings.TrimSpace(os.Getenv("TELEGRAM_MCP_ALERT_CHAT"))
	if id == "" {
		if len(p.Chats) != 1 {
			return nil, nil
		}
		for c := range p.Chats {
			id = c
		}
	}
	c, err := canonicalTarget(id)
	if err != nil {
		return nil, fmt.Errorf("TELEGRAM_MCP_ALERT_CHAT: %w", err)
	}
	if !p.Chats[c] {
		return nil, errors.New("TELEGRAM_MCP_ALERT_CHAT must be in TELEGRAM_ALLOWED_CHATS")
	}
	if n, err := strconv.ParseInt(c, 10, 64); err == nil {
		return n, nil
	}
	return c, nil
}

// loadToken reads TELEGRAM_BOT_TOKEN, or on macOS falls back to the login
// Keychain (generic password, service TELEGRAM_KEYCHAIN_SERVICE or
// "telegram-bot-mcp").
func loadToken(getenv func(string) (string, bool)) (string, error) {
	if v, ok := getenv("TELEGRAM_BOT_TOKEN"); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v), nil
	}
	if runtime.GOOS != "darwin" {
		return "", errors.New("TELEGRAM_BOT_TOKEN is not set")
	}
	service := defaultKeychainService
	if v, ok := getenv("TELEGRAM_KEYCHAIN_SERVICE"); ok && v != "" {
		service = v
	}
	out, err := exec.Command("/usr/bin/security", "find-generic-password", "-s", service, "-w").Output()
	if err != nil {
		return "", fmt.Errorf("TELEGRAM_BOT_TOKEN is not set and Keychain item %q was not found: %w", service, err)
	}
	return strings.TrimSpace(string(out)), nil
}
