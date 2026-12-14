// Package config loads the orchestrator's configuration from environment
// variables.
package config

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all orchestrator settings. Each field names its env var.
type Config struct {
	ListenAddr       string        // LISTEN_ADDR, default ":8080"
	DatabaseURL      string        // DATABASE_URL
	GitLabURL        string        // GITLAB_URL, e.g. "https://gitlab.com"
	GitLabAdminToken string        // GITLAB_ADMIN_TOKEN: administrator's token (api scope) that creates and revokes each job's bot token
	GitLabMCPURL     string        // GITLAB_MCP_URL, default GitLabURL + "/api/v4/mcp" (empty if GitLabURL is unset)
	WebhookSecret    string        // WEBHOOK_SECRET: the webhook's secret token, sent as X-Gitlab-Token
	WebhookSigning   string        // WEBHOOK_SIGNING_TOKEN: the webhook's signing token ("whsec_..."), which signs each delivery
	WebhookURL       string        // WEBHOOK_URL: project webhook URL as reachable by GitLab
	SystemHookSecret string        // SYSTEM_HOOK_SECRET: separate secret for GitLab system hooks
	BotUsername      string        // BOT_USERNAME, without "@"
	AnthropicAPIKey  string        // ANTHROPIC_API_KEY
	ClaudeOAuthToken string        // CLAUDE_CODE_OAUTH_TOKEN: from `claude setup-token`, used in place of ANTHROPIC_API_KEY
	ClaudeProxyURL   string        // CLAUDE_PROXY_URL, default none (no proxy): the Claude proxy's URL as sandboxes reach it
	ClaudeProxyAddr  string        // CLAUDE_PROXY_ADDR, default ":8081": where the Claude proxy listens
	Model            string        // CLAUDE_MODEL
	MaxTurns         int           // CLAUDE_MAX_TURNS, default 50
	ClaudeCommand    []string      // CLAUDE_COMMAND, default {"claude"}
	SandboxKind      string        // SANDBOX_KIND: local, docker, k8s or openshell; default "local"
	Workers          int           // WORKERS, default 2: max jobs (Claude sessions) running at once in this process
	PollInterval     time.Duration // POLL_INTERVAL, default 1s: idle wait between job claims
	LeaseTimeout     time.Duration // LEASE_TIMEOUT, default 2m: a running job with no heartbeat this long is dead
	MaxJobDuration   time.Duration // MAX_JOB_DURATION, default 1h: hard limit on one job
	LogLevel         string        // LOG_LEVEL: debug, info, warn or error; default "info"
	LogFormat        string        // LOG_FORMAT: text or json; default "text"
}

// Load reads the configuration from environment variables and applies
// defaults. It does no validation. Unparseable or non-positive numeric and
// duration values fall back to their defaults, and LeaseTimeout is raised to
// at least one second.
func Load() (Config, error) {
	cfg := Config{
		ListenAddr:       getEnvDefault("LISTEN_ADDR", ":8080"),
		DatabaseURL:      os.Getenv("DATABASE_URL"),
		GitLabURL:        os.Getenv("GITLAB_URL"),
		GitLabAdminToken: os.Getenv("GITLAB_ADMIN_TOKEN"),
		WebhookSecret:    os.Getenv("WEBHOOK_SECRET"),
		WebhookSigning:   os.Getenv("WEBHOOK_SIGNING_TOKEN"),
		WebhookURL:       os.Getenv("WEBHOOK_URL"),
		SystemHookSecret: os.Getenv("SYSTEM_HOOK_SECRET"),
		BotUsername:      os.Getenv("BOT_USERNAME"),
		AnthropicAPIKey:  os.Getenv("ANTHROPIC_API_KEY"),
		ClaudeOAuthToken: os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"),
		ClaudeProxyURL:   os.Getenv("CLAUDE_PROXY_URL"),
		ClaudeProxyAddr:  getEnvDefault("CLAUDE_PROXY_ADDR", ":8081"),
		Model:            os.Getenv("CLAUDE_MODEL"),
		MaxTurns:         getEnvInt("CLAUDE_MAX_TURNS", 50),
		ClaudeCommand:    claudeCommand(os.Getenv("CLAUDE_COMMAND")),
		SandboxKind:      getEnvDefault("SANDBOX_KIND", "local"),
		Workers:          getEnvInt("WORKERS", 2),
		PollInterval:     getEnvDuration("POLL_INTERVAL", time.Second),
		LeaseTimeout:     getEnvDuration("LEASE_TIMEOUT", 2*time.Minute),
		MaxJobDuration:   getEnvDuration("MAX_JOB_DURATION", time.Hour),
		LogLevel:         getEnvDefault("LOG_LEVEL", "info"),
		LogFormat:        getEnvDefault("LOG_FORMAT", "text"),
	}
	mcpDefault := ""
	if cfg.GitLabURL != "" {
		mcpDefault = strings.TrimSuffix(cfg.GitLabURL, "/") + "/api/v4/mcp"
	}
	if cfg.LeaseTimeout < minLeaseTimeout {
		cfg.LeaseTimeout = minLeaseTimeout
	}
	cfg.GitLabMCPURL = getEnvDefault("GITLAB_MCP_URL", mcpDefault)
	return cfg, nil
}

// claudeCommand splits v on whitespace, defaulting to {"claude"} when empty.
func claudeCommand(v string) []string {
	if f := strings.Fields(v); len(f) > 0 {
		return f
	}
	return []string{"claude"}
}

// minLeaseTimeout is the smallest LeaseTimeout; shorter values are raised to
// it so the store and the dispatcher agree on the lease.
const minLeaseTimeout = time.Second

func getEnvDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func getEnvInt(key string, def int) int {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	return n
}

func getEnvDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return def
	}
	return d
}
