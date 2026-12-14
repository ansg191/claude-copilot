package config

import (
	"reflect"
	"testing"
	"time"
)

var envVars = []string{
	"LISTEN_ADDR", "DATABASE_URL", "GITLAB_URL", "GITLAB_ADMIN_TOKEN", "GITLAB_MCP_URL",
	"WEBHOOK_SECRET", "WEBHOOK_SIGNING_TOKEN", "WEBHOOK_URL", "SYSTEM_HOOK_SECRET", "BOT_USERNAME", "ANTHROPIC_API_KEY",
	"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_PROXY_URL", "CLAUDE_PROXY_ADDR",
	"CLAUDE_MODEL", "CLAUDE_MAX_TURNS", "CLAUDE_COMMAND", "SANDBOX_KIND",
	"WORKERS", "POLL_INTERVAL", "LEASE_TIMEOUT", "MAX_JOB_DURATION",
	"LOG_LEVEL", "LOG_FORMAT",
}

func TestEnvVarsCoverConfig(t *testing.T) {
	if n := reflect.TypeFor[Config]().NumField(); n != len(envVars) {
		t.Fatalf("Config has %d fields but envVars lists %d; update envVars", n, len(envVars))
	}
}

// clearEnv blanks every config variable for the duration of the test.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range envVars {
		t.Setenv(k, "")
	}
}

func loadConfig(t *testing.T, env map[string]string) Config {
	t.Helper()
	clearEnv(t)
	for k, v := range env {
		t.Setenv(k, v)
	}
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

func TestLoadDefaults(t *testing.T) {
	got := loadConfig(t, nil)
	want := Config{
		ListenAddr:      ":8080",
		ClaudeProxyAddr: ":8081",
		MaxTurns:        50,
		ClaudeCommand:   []string{"claude"},
		SandboxKind:     "local",
		Workers:         2,
		PollInterval:    time.Second,
		LeaseTimeout:    2 * time.Minute,
		MaxJobDuration:  time.Hour,
		LogLevel:        "info",
		LogFormat:       "text",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load() = %+v, want %+v", got, want)
	}
}

func TestLoadParsesEachVar(t *testing.T) {
	got := loadConfig(t, map[string]string{
		"LISTEN_ADDR":             "127.0.0.1:9000",
		"DATABASE_URL":            "postgres://db/x",
		"GITLAB_URL":              "https://gl.example.com",
		"GITLAB_ADMIN_TOKEN":      "admintok",
		"GITLAB_MCP_URL":          "https://mcp.example.com/m",
		"WEBHOOK_SECRET":          "sec",
		"WEBHOOK_SIGNING_TOKEN":   "whsec_abc",
		"WEBHOOK_URL":             "https://bot.example.com/webhook",
		"SYSTEM_HOOK_SECRET":      "system-sec",
		"BOT_USERNAME":            "claude-bot",
		"ANTHROPIC_API_KEY":       "key",
		"CLAUDE_CODE_OAUTH_TOKEN": "oauth",
		"CLAUDE_PROXY_URL":        "http://proxy:9001",
		"CLAUDE_PROXY_ADDR":       ":9001",
		"CLAUDE_MODEL":            "claude-opus-5-5",
		"CLAUDE_MAX_TURNS":        "7",
		"CLAUDE_COMMAND":          "npx claude",
		"SANDBOX_KIND":            "docker",
		"WORKERS":                 "5",
		"POLL_INTERVAL":           "250ms",
		"LEASE_TIMEOUT":           "30s",
		"MAX_JOB_DURATION":        "90m",
		"LOG_LEVEL":               "debug",
		"LOG_FORMAT":              "json",
	})
	want := Config{
		ListenAddr:       "127.0.0.1:9000",
		DatabaseURL:      "postgres://db/x",
		GitLabURL:        "https://gl.example.com",
		GitLabAdminToken: "admintok",
		GitLabMCPURL:     "https://mcp.example.com/m",
		WebhookSecret:    "sec",
		WebhookSigning:   "whsec_abc",
		WebhookURL:       "https://bot.example.com/webhook",
		SystemHookSecret: "system-sec",
		BotUsername:      "claude-bot",
		AnthropicAPIKey:  "key",
		ClaudeOAuthToken: "oauth",
		ClaudeProxyURL:   "http://proxy:9001",
		ClaudeProxyAddr:  ":9001",
		Model:            "claude-opus-5-5",
		MaxTurns:         7,
		ClaudeCommand:    []string{"npx", "claude"},
		SandboxKind:      "docker",
		Workers:          5,
		PollInterval:     250 * time.Millisecond,
		LeaseTimeout:     30 * time.Second,
		MaxJobDuration:   90 * time.Minute,
		LogLevel:         "debug",
		LogFormat:        "json",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Load() = %+v, want %+v", got, want)
	}
}

func TestLoadUnparseableFallsBackToDefault(t *testing.T) {
	got := loadConfig(t, map[string]string{
		"CLAUDE_MAX_TURNS": "lots",
		"WORKERS":          "2.5",
		"POLL_INTERVAL":    "soon",
		"LEASE_TIMEOUT":    "30", // missing unit
		"MAX_JOB_DURATION": "1 hour",
	})
	assertDefaultNumbers(t, got)
}

func TestLoadNonPositiveFallsBackToDefault(t *testing.T) {
	for _, v := range []string{"0", "-1"} {
		got := loadConfig(t, map[string]string{
			"CLAUDE_MAX_TURNS": v,
			"WORKERS":          v,
			"POLL_INTERVAL":    v + "s",
			"LEASE_TIMEOUT":    v + "s",
			"MAX_JOB_DURATION": v + "s",
		})
		assertDefaultNumbers(t, got)
	}
}

func assertDefaultNumbers(t *testing.T, got Config) {
	t.Helper()
	if got.MaxTurns != 50 || got.Workers != 2 {
		t.Errorf("ints = (%d, %d), want (50, 2)", got.MaxTurns, got.Workers)
	}
	if got.PollInterval != time.Second || got.LeaseTimeout != 2*time.Minute || got.MaxJobDuration != time.Hour {
		t.Errorf("durations = (%v, %v, %v), want defaults", got.PollInterval, got.LeaseTimeout, got.MaxJobDuration)
	}
}

func TestLoadClaudeCommandSplitsOnWhitespace(t *testing.T) {
	cases := map[string][]string{
		"claude":                  {"claude"},
		"  claude   --verbose \t": {"claude", "--verbose"},
		"docker run\n-i  img":     {"docker", "run", "-i", "img"},
		"  \t":                    {"claude"},
	}
	for in, want := range cases {
		got := loadConfig(t, map[string]string{"CLAUDE_COMMAND": in}).ClaudeCommand
		if !reflect.DeepEqual(got, want) {
			t.Errorf("CLAUDE_COMMAND=%q -> %q, want %q", in, got, want)
		}
	}
}

func TestLoadGitLabMCPURL(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"derived", map[string]string{"GITLAB_URL": "https://gl.example.com"}, "https://gl.example.com/api/v4/mcp"},
		{"trailing slash", map[string]string{"GITLAB_URL": "https://gl.example.com/"}, "https://gl.example.com/api/v4/mcp"},
		{"unset", nil, ""},
		{"override", map[string]string{"GITLAB_URL": "https://gl.example.com", "GITLAB_MCP_URL": "https://other/mcp"}, "https://other/mcp"},
		{"override without gitlab url", map[string]string{"GITLAB_MCP_URL": "https://other/mcp"}, "https://other/mcp"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := loadConfig(t, c.env).GitLabMCPURL; got != c.want {
				t.Errorf("GitLabMCPURL = %q, want %q", got, c.want)
			}
		})
	}
}

func TestLoadRaisesShortLeaseTimeout(t *testing.T) {
	if got := loadConfig(t, map[string]string{"LEASE_TIMEOUT": "500ms"}).LeaseTimeout; got != time.Second {
		t.Errorf("LeaseTimeout = %v, want 1s", got)
	}
}
