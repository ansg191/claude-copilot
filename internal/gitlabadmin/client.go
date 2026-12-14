// Package gitlabadmin calls the GitLab API as an administrator, for what the
// orchestrator decides on the bot's behalf: who may trigger it, and the
// short-lived token each job gets, which can read only what both the bot and
// the person who asked can read.
package gitlabadmin

import (
	"context"
	"fmt"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// Client calls the GitLab API with an administrator's token. The
// orchestrator is trusted with that token; it never goes into a sandbox.
type Client struct {
	api         *gitlab.Client // authenticated as the administrator
	botUsername string
	minLifetime time.Duration // a job token stays valid at least this long
}

// NewClient returns a Client for the GitLab at baseURL. adminToken is a
// legacy token of an administrator with the api and sudo scopes. minLifetime
// is how long a job token must stay valid; pass the longest a job may run.
func NewClient(baseURL, adminToken, botUsername string, minLifetime time.Duration) (*Client, error) {
	api, err := gitlab.NewClient(adminToken, gitlab.WithBaseURL(baseURL))
	if err != nil {
		return nil, fmt.Errorf("gitlabadmin: %w", err)
	}

	return &Client{api: api, botUsername: botUsername, minLifetime: minLifetime}, nil
}

// findUser returns the user named username, or nil if there is none.
func (c *Client) findUser(ctx context.Context, username string) (*gitlab.User, error) {
	users, _, err := c.api.Users.ListUsers(&gitlab.ListUsersOptions{Username: new(username)}, gitlab.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("gitlabadmin: find user %q: %w", username, err)
	}

	for _, u := range users {
		if u.Username == username {
			return u, nil
		}
	}

	return nil, nil
}
