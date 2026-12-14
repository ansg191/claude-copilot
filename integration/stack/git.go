package stack

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	gitlab "gitlab.com/gitlab-org/api/client-go/v3"
)

// MakeCloneURL returns project's HTTP clone URL with token in it, as git
// uses it in a job.
func MakeCloneURL(project *gitlab.Project, token string) string {
	return strings.Replace(project.HTTPURLToRepo, "://", "://oauth2:"+token+"@", 1)
}

// Clone clones url into a new temporary directory and returns it.
func Clone(ctx context.Context, url string) (string, error) {
	dir, err := os.MkdirTemp("", "integration-clone-")
	if err != nil {
		return "", err
	}

	if err := RunGit(ctx, dir, "clone", "--quiet", url, "."); err != nil {
		return "", err
	}

	return dir, nil
}

// PushNewBranch clones url, commits a file to a new branch, and pushes it.
func PushNewBranch(ctx context.Context, url, branch string) error {
	dir, err := Clone(ctx, url)
	if err != nil {
		return err
	}

	path := filepath.Join(dir, branch+".txt")
	if err := os.WriteFile(path, []byte(branch+"\n"), 0o644); err != nil {
		return err
	}

	if err := RunGit(ctx, dir, "add", "."); err != nil {
		return err
	}

	if err := RunGit(ctx, dir, "commit", "--quiet", "--message", "Add "+branch+".txt"); err != nil {
		return err
	}

	return RunGit(ctx, dir, "push", "--quiet", "origin", "HEAD:refs/heads/"+branch)
}

// RunGit runs git in dir without the user's git config, credentials or
// prompts, and returns an error with its output if it fails.
func RunGit(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir

	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=integration", "GIT_AUTHOR_EMAIL=integration@example.com",
		"GIT_COMMITTER_NAME=integration", "GIT_COMMITTER_EMAIL=integration@example.com",
	)

	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}

	return nil
}
