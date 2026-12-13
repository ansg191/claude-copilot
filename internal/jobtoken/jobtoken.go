// Package jobtoken gives each job its own short-lived GitLab token of the bot
// that works only in the job's project. It calls the GitLab API as an
// administrator.
package jobtoken

import (
	"context"
	"errors"
	"fmt"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// projectPermissions are the fine-grained permissions a job token has in the
// job's project: git clone and push (download_code, push_code), plus what the
// GitLab MCP tools check. They are granted for that one project only.
var projectPermissions = []string{
	"download_code", "push_code",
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

// Issuer creates and revokes the bot's job tokens with an administrator's
// token. The orchestrator is trusted with that token; it never goes into a
// sandbox.
type Issuer struct {
	api         *gitlab.Client // authenticated as the administrator
	botUsername string
	minLifetime time.Duration // a job token stays valid at least this long
}

// NewIssuer returns an Issuer for the GitLab at baseURL. adminToken is a
// legacy token of an administrator with the api scope. minLifetime is how
// long a job token must stay valid; pass the longest a job may run.
func NewIssuer(baseURL, adminToken, botUsername string, minLifetime time.Duration) (*Issuer, error) {
	api, err := gitlab.NewClient(adminToken, gitlab.WithBaseURL(baseURL))
	if err != nil {
		return nil, fmt.Errorf("jobtoken: %w", err)
	}
	return &Issuer{api: api, botUsername: botUsername, minLifetime: minLifetime}, nil
}

// CreateProjectToken creates a fine-grained token of the bot user, named
// name, that can use git and the GitLab MCP server in project projectID and
// nowhere else. Revoke it with RevokeToken when the job ends; if that fails,
// it still expires on its own (see makeExpiryDate).
func (i *Issuer) CreateProjectToken(ctx context.Context, name string, projectID int64) (Token, error) {
	botID, err := i.findBotID(ctx)
	if err != nil {
		return Token{}, err
	}

	expiresAt := gitlab.ISOTime(makeExpiryDate(time.Now(), i.minLifetime))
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
				Permissions: projectPermissions,
			},
		},
	}
	created, _, err := i.api.Users.CreatePersonalAccessToken(botID, opts, gitlab.WithContext(ctx))
	if err != nil {
		return Token{}, fmt.Errorf("jobtoken: create token: %w", err)
	}
	if created.ID == 0 || created.Token == "" {
		return Token{}, errors.New("jobtoken: create token: response has no token")
	}
	return Token{ID: created.ID, Value: created.Token}, nil
}

// RevokeToken revokes the token with the given ID.
func (i *Issuer) RevokeToken(ctx context.Context, id int64) error {
	if _, err := i.api.PersonalAccessTokens.RevokePersonalAccessTokenByID(id, gitlab.WithContext(ctx)); err != nil {
		return fmt.Errorf("jobtoken: revoke token %d: %w", id, err)
	}
	return nil
}

// findBotID returns the bot user's ID.
func (i *Issuer) findBotID(ctx context.Context) (int64, error) {
	users, _, err := i.api.Users.ListUsers(&gitlab.ListUsersOptions{Username: new(i.botUsername)}, gitlab.WithContext(ctx))
	if err != nil {
		return 0, fmt.Errorf("jobtoken: find bot user: %w", err)
	}
	for _, u := range users {
		if u.Username == i.botUsername {
			return u.ID, nil
		}
	}
	return 0, fmt.Errorf("jobtoken: find bot user: no user named %q", i.botUsername)
}

// makeExpiryDate returns the expires_at date, in UTC, for a token that must
// stay valid for at least minLifetime from now. GitLab takes a date and the
// token stops working when that day starts in UTC, so the date is the day
// after the one minLifetime from now ends in.
func makeExpiryDate(now time.Time, minLifetime time.Duration) time.Time {
	return now.UTC().Add(minLifetime).AddDate(0, 0, 1)
}
