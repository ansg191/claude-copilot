package stack

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/gitlabadmin"
)

const (
	// ComposeProject keeps the test stack's containers and volumes apart
	// from the development stack's.
	ComposeProject = "claude-copilot-integration"
	gitlabURL      = "http://host.docker.internal:8929"
	BotUsername    = "claude"
	// botURL is where GitLab reaches the bot, by its compose service name.
	botURL = "http://claude-copilot:8080"
	// ProjectHookURL is where the webhooks the bot adds to projects send
	// their deliveries.
	ProjectHookURL = botURL + "/project-hook"
	// databaseURL is the bot's Postgres, from the host.
	databaseURL = "postgres://claude_copilot:claude_copilot@localhost:5432/claude_copilot?sslmode=disable"
	// bootTimeout is how long GitLab and the bot may take to start.
	bootTimeout = 15 * time.Minute
)

// Stack is the GitLab, Postgres and bot from compose.yaml, set up with only
// an admin token and the bot's service account.
type Stack struct {
	AdminToken       string         // root's token, scopes api and sudo; the bot uses it too
	Admin            *gitlab.Client // the GitLab API as root
	Root             *gitlab.User   // the administrator
	Bot              *gitlab.User   // the bot's service account
	SystemHookSecret string         // the system hook's secret token
	DB               *pgxpool.Pool  // the bot's database
	// Orchestrator creates and revokes job tokens as the bot does.
	Orchestrator *gitlabadmin.Client
}

// Start starts GitLab and Postgres, sets GitLab up, and starts the bot with
// workers workers.
func Start(ctx context.Context, workers int) (*Stack, error) {
	slog.Info("starting GitLab and Postgres (GitLab takes a few minutes)")

	err := runCompose(ctx, nil, "up", "--detach", "--wait", "--wait-timeout", "900", "gitlab", "postgres")
	if err != nil {
		return nil, err
	}
	// On first boot GitLab reports healthy while `gitlab-ctl reconfigure` is
	// still restarting its services, so wait for that and for the API too.
	if err := WaitFor(ctx, "gitlab-ctl reconfigure to finish", isReconfigureDone); err != nil {
		return nil, err
	}

	if err := WaitFor(ctx, "the GitLab API", isAPIUp); err != nil {
		return nil, err
	}

	slog.Info("setting GitLab up")

	s := &Stack{}
	if s.AdminToken, err = createAdminToken(ctx); err != nil {
		return nil, err
	}

	if s.Admin, err = gitlab.NewClient(s.AdminToken, gitlab.WithBaseURL(gitlabURL+"/api/v4")); err != nil {
		return nil, err
	}

	if s.Root, _, err = s.Admin.Users.CurrentUser(gitlab.WithContext(ctx)); err != nil {
		return nil, fmt.Errorf("get root: %w", err)
	}

	s.Bot, _, err = s.Admin.Users.CreateServiceAccountUser(&gitlab.CreateServiceAccountUserOptions{
		Username: new(BotUsername),
		Name:     new("Claude"),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("create the bot: %w", err)
	}
	// GitLab blocks webhooks to local addresses, such as the bot's, by default.
	_, _, err = s.Admin.Settings.UpdateSettings(&gitlab.UpdateSettingsOptions{
		AllowLocalRequestsFromWebHooksAndServices: new(true),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("allow local webhooks: %w", err)
	}
	// The system hook tells the bot when it joins or leaves a project, so
	// it can add or remove the project's webhook.
	s.SystemHookSecret = rand.Text()

	_, _, err = s.Admin.SystemHooks.AddHook(&gitlab.AddHookOptions{
		URL:                    new(botURL + "/system-hook"),
		Token:                  new(s.SystemHookSecret),
		PushEvents:             new(false),
		TagPushEvents:          new(false),
		MergeRequestsEvents:    new(false),
		RepositoryUpdateEvents: new(false),
	}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("add the system hook: %w", err)
	}

	s.Orchestrator, err = gitlabadmin.NewClient(gitlabURL, s.AdminToken, BotUsername, time.Hour)
	if err != nil {
		return nil, err
	}

	slog.Info("starting the bot", "workers", workers)

	env := []string{
		"BOT_USERNAME=" + BotUsername,
		"GITLAB_ADMIN_TOKEN=" + s.AdminToken,
		"PUBLIC_URL=" + botURL,
		"SYSTEM_HOOK_SECRET=" + s.SystemHookSecret,
		"WORKERS=" + strconv.Itoa(workers),
	}
	if err := runCompose(ctx, env, "up", "--detach", "--wait", "claude-copilot"); err != nil {
		return nil, err
	}

	if err := WaitFor(ctx, "the bot", isBotUp); err != nil {
		return nil, err
	}

	if s.DB, err = pgxpool.New(ctx, databaseURL); err != nil {
		return nil, fmt.Errorf("connect to the database: %w", err)
	}

	return s, nil
}

// PrintBotLogs writes the bot's logs to stderr. Stop deletes them with the
// bot's container, so this is the only way to see them in CI.
func PrintBotLogs(ctx context.Context) error {
	slog.Info("the bot's logs")
	return runCompose(ctx, nil, "logs", "--timestamps", "--no-color", "claude-copilot")
}

// Stop removes the stack's containers and volumes.
func Stop(ctx context.Context) error {
	slog.Info("removing the stack")
	return runCompose(ctx, nil, "down", "--volumes", "--remove-orphans")
}

// createAdminToken creates a token for root with the Rails runner, since
// there is no token to call the API with yet.
func createAdminToken(ctx context.Context) (string, error) {
	const script = `
		user = User.find_by_username("root")
		result = PersonalAccessTokens::CreateService.new(
			current_user: user, target_user: user, organization_id: user.organization_id,
			params: { name: "integration", scopes: [:api, :sudo], expires_at: 1.day.from_now },
		).execute
		abort("error: #{result.message}") unless result.success?
		puts "TOKEN=#{result.payload[:personal_access_token].token}"
	`

	var out bytes.Buffer

	cmd := makeComposeCmd(ctx, nil, "exec", "-T", "gitlab", "gitlab-rails", "runner", script)

	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("create the admin token: %w", err)
	}

	for line := range strings.Lines(out.String()) {
		if token, ok := strings.CutPrefix(strings.TrimSpace(line), "TOKEN="); ok {
			return token, nil
		}
	}

	return "", errors.New("create the admin token: no token in the Rails runner's output")
}

// runCompose runs docker compose on the test stack, with env added to its
// environment.
func runCompose(ctx context.Context, env []string, args ...string) error {
	cmd := makeComposeCmd(ctx, env, args...)

	cmd.Stdout = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker compose %s: %w", args[0], err)
	}

	return nil
}

// makeComposeCmd makes a docker compose command for the test stack: the
// files compose.yaml and integration/compose.yaml, and no .env.
func makeComposeCmd(ctx context.Context, env []string, args ...string) *exec.Cmd {
	base := []string{
		"compose", "--project-name", ComposeProject, "--env-file", os.DevNull,
		"--file", "compose.yaml", "--file", "integration/compose.yaml",
	}
	cmd := exec.CommandContext(ctx, "docker", append(base, args...)...)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stderr = os.Stderr

	return cmd
}

// WaitFor calls isReady every second until it returns true, giving up
// after bootTimeout.
func WaitFor(ctx context.Context, what string, isReady func(context.Context) bool) error {
	ctx, cancel := context.WithTimeout(ctx, bootTimeout)
	defer cancel()

	for !isReady(ctx) {
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for %s: %w", what, ctx.Err())
		case <-time.After(time.Second):
		}
	}

	return nil
}

func isReconfigureDone(ctx context.Context) bool {
	// pgrep fails when nothing matches; [r] keeps it from matching itself.
	cmd := makeComposeCmd(ctx, nil, "exec", "-T", "gitlab", "pgrep", "-f", "gitlab-ctl [r]econfigure")
	cmd.Stderr = nil

	return cmd.Run() != nil && ctx.Err() == nil
}

// isAPIUp reports whether GitLab answers API requests. Without a token, a
// working API answers 401.
func isAPIUp(ctx context.Context) bool {
	return getStatus(ctx, gitlabURL+"/api/v4/version") == http.StatusUnauthorized
}

// isBotUp reports whether the bot serves webhooks. A GET there gets 405.
func isBotUp(ctx context.Context) bool {
	return getStatus(ctx, "http://localhost:8080/project-hook") == http.StatusMethodNotAllowed
}

// getStatus GETs url and returns the response's status code, or 0 if there
// is no response.
func getStatus(ctx context.Context, url string) int {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}

	resp.Body.Close()

	return resp.StatusCode
}
