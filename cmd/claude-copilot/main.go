// Command claude-copilot runs the GitLab bot service. It receives GitLab
// webhooks, queues the jobs that address the bot in Postgres, and runs each
// job as a Claude Code headless session inside a sandbox.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/ansg191/claude-copilot/internal/agent"
	"github.com/ansg191/claude-copilot/internal/config"
	"github.com/ansg191/claude-copilot/internal/dispatch"
	"github.com/ansg191/claude-copilot/internal/gitlabadmin"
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
		log.Fatalf("load config: %v", err)
	}

	store, err := postgres.Open(ctx, cfg.DatabaseURL, cfg.LeaseTimeout)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.Migrate(ctx); err != nil {
		log.Fatalf("migrate database: %v", err)
	}

	sandboxes, err := newSandboxProvider(ctx, cfg.SandboxKind)
	if err != nil {
		log.Fatalf("create sandbox provider: %v", err)
	}

	claude := agent.NewClaudeCode(cfg.ClaudeCommand, cfg.Model, cfg.MaxTurns)
	// Each job token must outlive the longest job.
	admin, err := gitlabadmin.NewClient(cfg.GitLabURL, cfg.GitLabAdminToken, cfg.BotUsername, cfg.MaxJobDuration)
	if err != nil {
		log.Fatalf("create GitLab admin client: %v", err)
	}
	run := runner.NewRunner(sandboxes, claude, store, admin, runner.Options{
		GitLabMCPURL:     cfg.GitLabMCPURL,
		AnthropicAPIKey:  cfg.AnthropicAPIKey,
		ClaudeOAuthToken: cfg.ClaudeOAuthToken,
		BotUsername:      cfg.BotUsername,
	})

	dispatcher := dispatch.NewDispatcher(store, run, cfg.Workers, cfg.PollInterval, cfg.LeaseTimeout, cfg.MaxJobDuration)
	dispatcher.Start(ctx)

	srv := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: webhook.NewHandler(cfg.WebhookSecret, cfg.BotUsername, store, admin),
	}
	// Stop accepting webhooks once SIGINT/SIGTERM cancels ctx; the dispatcher
	// workers observe the same ctx.
	go func() {
		<-ctx.Done()
		stop() // a second signal force-exits while workers drain
		_ = srv.Shutdown(context.Background())
	}()

	log.Printf("listening on %s", cfg.ListenAddr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	// Let in-flight jobs record their outcome before exiting.
	dispatcher.Wait()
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
