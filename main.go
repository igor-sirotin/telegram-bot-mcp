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
	"runtime"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var version = "dev"

const defaultKeychainService = "telegram-bot-mcp"

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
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

	server := NewServer(NewClient(baseURL, token), policy)
	if err := server.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Fatal(err)
	}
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
