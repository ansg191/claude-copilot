package gitlabadmin

import (
	"context"
	"fmt"
	"net/http"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"

	"github.com/ansg191/claude-copilot/internal/logging"
)

// minTriggerAccess is the lowest role in a project that may trigger the bot
// there.
const minTriggerAccess = gitlab.DeveloperPermissions

// CanTrigger reports whether the user named username may trigger the bot in
// project projectID: they must be an active member with at least the
// Developer role, directly or through a group. A user who does not exist or
// is not a member may not.
func (c *Client) CanTrigger(ctx context.Context, projectID int64, username string) (bool, error) {
	log := logging.Get(ctx).With("project", projectID, "user", username)

	user, err := c.findUser(ctx, username)
	if err != nil {
		return false, err
	}

	if user == nil {
		log.Debug("gitlabadmin: may not trigger: no such user")
		return false, nil
	}

	member, resp, err := c.api.ProjectMembers.GetInheritedProjectMember(projectID, user.ID, gitlab.WithContext(ctx))
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		log.Debug("gitlabadmin: may not trigger: not a project member")
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("gitlabadmin: get member %q of project %d: %w", username, projectID, err)
	}

	allowed := member.State == "active" && member.AccessLevel >= minTriggerAccess
	log.Debug("gitlabadmin: checked trigger access", "state", member.State,
		"access_level", member.AccessLevel, "min_access_level", minTriggerAccess, "allowed", allowed)

	return allowed, nil
}
