package gitlabadmin

import (
	"context"
	"fmt"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// readPermissions are what a job token may read in other projects where the
// person who asked is a Reporter or above: code, issues and merge requests.
var readPermissions = []string{
	"download_code", "read_project", "read_repository", "read_code", "read_commit", "read_branch",
	"read_label", "read_work_item", "read_merge_request",
}

// codeReadPermissions are what a job token may read in other projects that
// the person who asked can see only because they are public or internal:
// the code alone. Issues are left out because the bot, as a member, could
// read confidential ones that the person cannot.
var codeReadPermissions = []string{
	"download_code", "read_project", "read_repository", "read_code", "read_commit", "read_branch",
}

// readableProjects are the projects, other than the job's own, that a job
// token may read.
type readableProjects struct {
	full     []int64 // readPermissions
	codeOnly []int64 // codeReadPermissions
}

// findReadableProjects returns the projects a job in jobProject may read for
// asker. That is every project both the bot and asker can read, and that is
// no more private than jobProject: whatever the bot reads may end up in a
// reply that everyone who can see jobProject can see.
//
// The bot can read a project where it is a Reporter or above. asker can read
// a project where they are a Reporter or above, and the code of a public
// project, or of an internal one unless they are an external user, when the
// project's repository is open to everyone who can see the project.
func (c *Client) findReadableProjects(ctx context.Context, bot, asker *gitlab.User, jobProject *gitlab.Project) (readableProjects, error) {
	var found readableProjects

	botProjects, err := c.listMemberProjects(ctx, bot, gitlab.ReporterPermissions)
	if err != nil {
		return found, err
	}

	askerProjects, err := c.listMemberProjects(ctx, asker, gitlab.ReporterPermissions)
	if err != nil {
		return found, err
	}

	askerIsReporter := make(map[int64]bool, len(askerProjects))
	for _, p := range askerProjects {
		askerIsReporter[p.ID] = true
	}

	for _, p := range botProjects {
		switch {
		case p.ID == jobProject.ID:
			// The job token has its own scope for the job's project.
		case !isAsOpenAs(p.Visibility, jobProject.Visibility):
			// More private than the job's project: skip.
		case askerIsReporter[p.ID]:
			found.full = append(found.full, p.ID)
		case isCodeOpenTo(p, asker):
			found.codeOnly = append(found.codeOnly, p.ID)
		}
	}

	return found, nil
}

// listMemberProjects lists the projects where user has at least the role
// minAccess, directly or through a group. It asks GitLab as that user (sudo).
func (c *Client) listMemberProjects(ctx context.Context, user *gitlab.User, minAccess gitlab.AccessLevelValue) ([]*gitlab.Project, error) {
	opts := &gitlab.ListProjectsOptions{
		PerPage:        100,
		Membership:     new(true),
		MinAccessLevel: new(minAccess),
	}

	projects, err := gitlab.ScanAndCollect(func(page gitlab.PaginationOptionFunc) ([]*gitlab.Project, *gitlab.Response, error) {
		return c.api.Projects.ListProjects(opts, page, gitlab.WithSudo(user.ID), gitlab.WithContext(ctx))
	})
	if err != nil {
		return nil, fmt.Errorf("gitlabadmin: list projects of %q: %w", user.Username, err)
	}

	return projects, nil
}

// isCodeOpenTo reports whether user can read project p's code without being a
// member of p.
func isCodeOpenTo(p *gitlab.Project, user *gitlab.User) bool {
	if p.RepositoryAccessLevel != gitlab.EnabledAccessControl {
		return false // only members may read the code
	}

	switch p.Visibility {
	case gitlab.PublicVisibility:
		return true
	case gitlab.InternalVisibility:
		return !user.External
	default:
		return false
	}
}

// isAsOpenAs reports whether a project with visibility v can be seen by at
// least everyone who can see a project with visibility other.
func isAsOpenAs(v, other gitlab.VisibilityValue) bool {
	return rankVisibility(v) >= rankVisibility(other)
}

// rankVisibility ranks a visibility by how many people can see a project
// with it: private (members) < internal (signed-in users) < public (anyone).
func rankVisibility(v gitlab.VisibilityValue) int {
	switch v {
	case gitlab.PublicVisibility:
		return 2
	case gitlab.InternalVisibility:
		return 1
	default:
		return 0
	}
}
