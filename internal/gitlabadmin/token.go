package gitlabadmin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/logging"
)

// projectPermissions are the fine-grained permissions a job token has in the
// job's project: git clone (download_code), plus what the GitLab MCP tools
// check. A job that may push also gets push_code. Other projects get at most
// read access (see readaccess.go).
var projectPermissions = []string{
	"download_code",
	"read_project", "read_repository", "read_code", "read_commit", "read_branch", "read_label",
	"read_work_item", "create_work_item", "update_work_item",
	"read_merge_request", "create_merge_request", "update_merge_request",
	"read_pipeline", "read_job",
}

// Token is a personal access token of the bot user.
type Token struct {
	ID    int64  // used to revoke it
	Value string // the secret
}

// CreateJobToken creates a fine-grained token of the bot user, named name,
// for a job in project projectID that the user named asker started. With git
// and the GitLab MCP server, the token can work in project projectID, and
// read the other projects that both the bot and asker can read (see
// findReadableProjects). Only if canPush may it push to project projectID;
// jobs on merge requests from forks must not, or they would push the fork's
// code into the project. Revoke it with RevokeToken when the job ends; if
// that fails, it still expires on its own (see makeExpiryDate).
func (c *Client) CreateJobToken(ctx context.Context, name string, projectID int64, asker string, canPush bool) (Token, error) {
	bot, err := c.findUser(ctx, c.botUsername)
	if err != nil {
		return Token{}, err
	}

	if bot == nil {
		return Token{}, fmt.Errorf("gitlabadmin: no bot user named %q", c.botUsername)
	}

	askerUser, err := c.findUser(ctx, asker)
	if err != nil {
		return Token{}, err
	}

	if askerUser == nil {
		return Token{}, fmt.Errorf("gitlabadmin: no user named %q", asker)
	}

	project, _, err := c.api.Projects.GetProject(projectID, nil, gitlab.WithContext(ctx))
	if err != nil {
		return Token{}, fmt.Errorf("gitlabadmin: get project %d: %w", projectID, err)
	}

	readable, err := c.findReadableProjects(ctx, bot, askerUser, project)
	if err != nil {
		return Token{}, err
	}

	permissions := slices.Clone(projectPermissions)
	if canPush {
		permissions = append(permissions, "push_code")
	}

	logging.Get(ctx).Info("gitlabadmin: creating job token", "name", name, "project", projectID, "asker", asker, "can_push", canPush,
		"bot_user_id", bot.ID, "asker_user_id", askerUser.ID,
		"read_projects", readable.full, "code_read_projects", readable.codeOnly)

	expiresAt := gitlab.ISOTime(makeExpiryDate(time.Now(), c.minLifetime))
	opts := &gitlab.CreatePersonalAccessTokenOptions{
		Name:      new(name),
		ExpiresAt: &expiresAt,
		GranularScopes: []*gitlab.GranularScopeOptions{
			// execute_mcp_tool lets the token call the MCP server at all.
			{
				Access:      new(gitlab.GranularScopeAccessUser),
				Permissions: []string{"execute_mcp_tool"},
			},
			{
				Access:      new(gitlab.GranularScopeAccessSelectedMemberships),
				ProjectIDs:  []int64{projectID},
				Permissions: permissions,
			},
		},
	}
	// GitLab rejects a scope with no projects.
	if len(readable.full) > 0 {
		opts.GranularScopes = append(opts.GranularScopes, &gitlab.GranularScopeOptions{
			Access:      new(gitlab.GranularScopeAccessSelectedMemberships),
			ProjectIDs:  readable.full,
			Permissions: readPermissions,
		})
	}

	if len(readable.codeOnly) > 0 {
		opts.GranularScopes = append(opts.GranularScopes, &gitlab.GranularScopeOptions{
			Access:      new(gitlab.GranularScopeAccessSelectedMemberships),
			ProjectIDs:  readable.codeOnly,
			Permissions: codeReadPermissions,
		})
	}

	created, _, err := c.api.Users.CreatePersonalAccessToken(bot.ID, opts, gitlab.WithContext(ctx))
	if err != nil {
		return Token{}, fmt.Errorf("gitlabadmin: create token: %w", err)
	}

	if created.ID == 0 || created.Token == "" {
		return Token{}, errors.New("gitlabadmin: create token: response has no token")
	}

	return Token{ID: created.ID, Value: created.Token}, nil
}

// RevokeToken revokes the token with the given ID.
func (c *Client) RevokeToken(ctx context.Context, id int64) error {
	if _, err := c.api.PersonalAccessTokens.RevokePersonalAccessTokenByID(id, gitlab.WithContext(ctx)); err != nil {
		return fmt.Errorf("gitlabadmin: revoke token %d: %w", id, err)
	}

	return nil
}

// makeExpiryDate returns the expires_at date, in UTC, for a token that must
// stay valid for at least minLifetime from now. GitLab takes a date and the
// token stops working when that day starts in UTC, so the date is the day
// after the one minLifetime from now ends in.
func makeExpiryDate(now time.Time, minLifetime time.Duration) time.Time {
	return now.UTC().Add(minLifetime).AddDate(0, 0, 1)
}
