// Command claude-copilot runs the GitLab bot service. It receives GitLab
// webhooks, queues the jobs that address the bot in Postgres, and runs each
// job as a Claude Code headless session inside a sandbox.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	standardwebhooks "github.com/standard-webhooks/standard-webhooks/libraries/go"

	"github.com/ansg191/claude-copilot/internal/agent"
	"github.com/ansg191/claude-copilot/internal/claudeproxy"
	"github.com/ansg191/claude-copilot/internal/config"
	"github.com/ansg191/claude-copilot/internal/dispatch"
	"github.com/ansg191/claude-copilot/internal/gitlabadmin"
	"github.com/ansg191/claude-copilot/internal/logging"
	"github.com/ansg191/claude-copilot/internal/runner"
	"github.com/ansg191/claude-copilot/internal/sandbox"
	"github.com/ansg191/claude-copilot/internal/sandbox/docker"
	"github.com/ansg191/claude-copilot/internal/sandbox/k8s"
	"github.com/ansg191/claude-copilot/internal/sandbox/local"
	"github.com/ansg191/claude-copilot/internal/sandbox/openshell"
	"github.com/ansg191/claude-copilot/internal/storage/postgres"
	"github.com/ansg191/claude-copilot/internal/webhook"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		exitWithError("load config", err)
	}

	// Set the logger up first, so everything after logs in the right format.
	logger, err := logging.New(os.Stderr, cfg.LogLevel, cfg.LogFormat)
	if err != nil {
		exitWithError("set up logging", err)
	}
	slog.SetDefault(logger)
	logConfig(cfg)

	store, err := postgres.Open(ctx, cfg.DatabaseURL, cfg.LeaseTimeout)
	if err != nil {
		exitWithError("open database", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Migrate(ctx); err != nil {
		exitWithError("migrate database", err)
	}

	sandboxes, err := newSandboxProvider(ctx, cfg.SandboxKind)
	if err != nil {
		exitWithError("create sandbox provider", err)
	}

	claude := agent.NewClaudeCode(cfg.ClaudeCommand, cfg.Model, cfg.MaxTurns)
	// Each job token must outlive the longest job.
	admin, err := gitlabadmin.NewClient(cfg.GitLabURL, cfg.GitLabAdminToken, cfg.BotUsername, cfg.MaxJobDuration)
	if err != nil {
		exitWithError("create GitLab admin client", err)
	}
	opts := runner.Options{
		GitLabMCPURL:     cfg.GitLabMCPURL,
		AnthropicAPIKey:  cfg.AnthropicAPIKey,
		ClaudeOAuthToken: cfg.ClaudeOAuthToken,
		BotUsername:      cfg.BotUsername,
	}
	var proxySrv *http.Server
	if cfg.ClaudeProxyURL != "" {
		if cfg.SandboxKind == "openshell" {
			exitWithError("start Claude proxy", errors.New("CLAUDE_PROXY_URL does not work with the openshell sandbox, which keeps the credentials out of the sandbox itself"))
		}
		proxy := claudeproxy.NewProxy(anthropicURL, cfg.AnthropicAPIKey, cfg.ClaudeOAuthToken, store)
		opts.ClaudeProxy = proxy
		opts.ClaudeProxyURL = cfg.ClaudeProxyURL
		proxySrv = &http.Server{Addr: cfg.ClaudeProxyAddr, Handler: proxy, ReadHeaderTimeout: 30 * time.Second}
		go serveClaudeProxy(proxySrv)
	}
	run := runner.NewRunner(sandboxes, claude, store, admin, opts)

	dispatcher := dispatch.NewDispatcher(store, run, cfg.Workers, cfg.PollInterval, cfg.LeaseTimeout, cfg.MaxJobDuration)
	dispatcher.Start(ctx)

	var signing *standardwebhooks.Webhook
	if cfg.WebhookSigning != "" {
		signing, err = standardwebhooks.NewWebhook(cfg.WebhookSigning)
		if err != nil {
			exitWithError("read WEBHOOK_SIGNING_TOKEN", err)
		}
	}
	mux := http.NewServeMux()
	mux.Handle("/", webhook.NewHandler(cfg.WebhookSecret, signing, cfg.BotUsername, store, admin))
	if cfg.WebhookURL != "" || cfg.SystemHookSecret != "" {
		if cfg.WebhookURL == "" || cfg.SystemHookSecret == "" || (cfg.WebhookSecret == "" && cfg.WebhookSigning == "") {
			exitWithError("configure automatic webhooks", errors.New("WEBHOOK_URL, SYSTEM_HOOK_SECRET and project webhook authentication are required"))
		}
		if cfg.SystemHookSecret == cfg.WebhookSecret {
			exitWithError("configure automatic webhooks", errors.New("SYSTEM_HOOK_SECRET must differ from WEBHOOK_SECRET"))
		}
		mux.Handle("/system-hook", webhook.NewSystemHandler(cfg.SystemHookSecret, cfg.BotUsername,
			gitlabadmin.NewHookManager(admin, cfg.WebhookURL, cfg.WebhookSecret, cfg.WebhookSigning)))
	}
	srv := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: mux,
	}
	// Stop accepting webhooks once SIGINT/SIGTERM cancels ctx; the dispatcher
	// workers observe the same ctx.
	go func() {
		<-ctx.Done()
		slog.Info("shutting down: no new webhooks; waiting for running jobs")
		stop() // a second signal force-exits while workers drain
		_ = srv.Shutdown(context.Background())
	}()

	slog.Info("listening for webhooks", "addr", cfg.ListenAddr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		exitWithError("serve webhooks", err)
	}
	// Let in-flight jobs record their outcome before exiting.
	dispatcher.Wait()
	// Jobs use the Claude proxy until they end, so it stops last.
	if proxySrv != nil {
		_ = proxySrv.Shutdown(context.Background())
	}
	slog.Info("stopped")
}

// anthropicURL is where the Claude proxy forwards requests.
var anthropicURL = &url.URL{Scheme: "https", Host: "api.anthropic.com"}

// serveClaudeProxy serves the Claude proxy until srv is shut down. If it
// cannot listen, the service exits: jobs would fail without it.
func serveClaudeProxy(srv *http.Server) {
	slog.Info("listening for Claude Code API requests", "addr", srv.Addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		exitWithError("serve Claude proxy", err)
	}
}

// exitWithError logs msg and err, then exits with status 1.
func exitWithError(msg string, err error) {
	slog.Error(msg, "err", err)
	os.Exit(1)
}

// logConfig logs the settings the service runs with. Secrets are left out:
// it only says whether each one is set.
func logConfig(cfg config.Config) {
	slog.Info("starting claude-copilot",
		"listen_addr", cfg.ListenAddr,
		"gitlab_url", cfg.GitLabURL,
		"gitlab_mcp_url", cfg.GitLabMCPURL,
		"bot_username", cfg.BotUsername,
		"sandbox_kind", cfg.SandboxKind,
		"model", cfg.Model,
		"max_turns", cfg.MaxTurns,
		"workers", cfg.Workers,
		"poll_interval", cfg.PollInterval,
		"lease_timeout", cfg.LeaseTimeout,
		"max_job_duration", cfg.MaxJobDuration,
		"log_level", cfg.LogLevel,
		"has_gitlab_admin_token", cfg.GitLabAdminToken != "",
		"has_webhook_secret", cfg.WebhookSecret != "",
		"has_webhook_signing_token", cfg.WebhookSigning != "",
		"has_anthropic_api_key", cfg.AnthropicAPIKey != "",
		"has_claude_oauth_token", cfg.ClaudeOAuthToken != "",
		"claude_proxy_url", cfg.ClaudeProxyURL,
		"claude_proxy_addr", cfg.ClaudeProxyAddr,
	)
	if cfg.WebhookSecret == "" && cfg.WebhookSigning == "" {
		slog.Warn("neither WEBHOOK_SECRET nor WEBHOOK_SIGNING_TOKEN is set: every webhook will be rejected")
	}
	if cfg.AnthropicAPIKey == "" && cfg.ClaudeOAuthToken == "" {
		slog.Warn("neither ANTHROPIC_API_KEY nor CLAUDE_CODE_OAUTH_TOKEN is set: Claude Code may fail to log in")
	}
}

// newSandboxProvider builds the sandbox provider named by kind. This is the
// only place sandbox implementations are registered: adding a provider means
// a new internal/sandbox/<name> package plus one case here.
func newSandboxProvider(ctx context.Context, kind string) (sandbox.Provider, error) {
	switch kind {
	case "local":
		cfg, err := local.LoadConfig()
		if err != nil {
			return nil, fmt.Errorf("load local sandbox config: %w", err)
		}
		return local.NewProvider(ctx, cfg), nil
	case "docker":
		cfg, err := docker.LoadConfig()
		if err != nil {
			return nil, fmt.Errorf("load docker sandbox config: %w", err)
		}
		return docker.NewProvider(ctx, cfg)
	case "k8s":
		cfg, err := k8s.LoadConfig()
		if err != nil {
			return nil, fmt.Errorf("load k8s sandbox config: %w", err)
		}
		return k8s.NewProvider(ctx, cfg)
	case "openshell":
		cfg, err := openshell.LoadConfig()
		if err != nil {
			return nil, fmt.Errorf("load openshell sandbox config: %w", err)
		}
		return openshell.NewProvider(ctx, cfg)
	default:
		return nil, fmt.Errorf("unknown sandbox kind %q", kind)
	}
}
