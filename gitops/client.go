package gitops

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/klog/v2"
)

// Client handles GitOps operations: cloning the GitOps repo over HTTPS
// using a GitHub token and committing deletions of PR environment directories.
type Client struct {
	repoURL string // e.g. https://github.com/example-org/k8s-deployments.git
	branch  string
	token   string // GitHub PAT with repo write access (GITOPS_TOKEN)
}

// NewClient creates a new GitOps client.
func NewClient(repoURL, branch, token string) *Client {
	return &Client{
		repoURL: repoURL,
		branch:  branch,
		token:   token,
	}
}

// authenticatedURL injects the token into the HTTPS clone URL so git can push
// without interactive credentials: https://x-access-token:<token>@github.com/...
func (c *Client) authenticatedURL() (string, error) {
	u, err := url.Parse(c.repoURL)
	if err != nil {
		return "", fmt.Errorf("parsing repo URL %q: %w", c.repoURL, err)
	}
	u.User = url.UserPassword("x-access-token", c.token)
	return u.String(), nil
}

// DeletePREnvironment removes the environments/pr-<number> directory from the
// GitOps repo and pushes the commit. This is the canonical way to delete a PR
// environment — ArgoCD ApplicationSet will pick up the deletion automatically.
func (c *Client) DeletePREnvironment(ctx context.Context, prNumber int, dryRun bool) error {
	dirName := fmt.Sprintf("pr-%d", prNumber)

	if dryRun {
		klog.Infof("[DRY-RUN] Would delete environments/%s from GitOps repo %s", dirName, c.repoURL)
		return nil
	}

	workDir, err := c.cloneRepo(ctx)
	if err != nil {
		return fmt.Errorf("cloning repo: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(workDir); err != nil {
			klog.Warningf("Failed to clean up work dir %s: %v", workDir, err)
		}
	}()

	envDir := filepath.Join(workDir, "environments", dirName)

	if _, err := os.Stat(envDir); os.IsNotExist(err) {
		klog.Infof("GitOps: environments/%s not found in repo, already deleted", dirName)
		return nil
	}

	if err := c.runGit(ctx, workDir, "rm", "-rf", filepath.Join("environments", dirName)); err != nil {
		return fmt.Errorf("git rm environments/%s: %w", dirName, err)
	}

	if err := c.configureGit(ctx, workDir); err != nil {
		return fmt.Errorf("configuring git: %w", err)
	}

	commitMsg := fmt.Sprintf("chore: cleanup PR #%d environment [skip ci]\n\nDeleted by pr-environment-reaper controller at %s",
		prNumber, time.Now().UTC().Format(time.RFC3339))

	if err := c.runGit(ctx, workDir, "commit", "-m", commitMsg); err != nil {
		return fmt.Errorf("git commit: %w", err)
	}

	if err := c.runGit(ctx, workDir, "push", "origin", c.branch); err != nil {
		return fmt.Errorf("git push: %w", err)
	}

	klog.Infof("GitOps: successfully deleted environments/%s and pushed commit", dirName)
	return nil
}

// ListPREnvironmentNumbers returns the set of PR numbers that have an
// environments/pr-<number> directory in the GitOps repo.
func (c *Client) ListPREnvironmentNumbers(ctx context.Context) (map[int]struct{}, error) {
	workDir, err := c.cloneRepo(ctx)
	if err != nil {
		return nil, fmt.Errorf("cloning repo: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(workDir); err != nil {
			klog.Warningf("Failed to clean up work dir %s: %v", workDir, err)
		}
	}()

	envDir := filepath.Join(workDir, "environments")
	entries, err := os.ReadDir(envDir)
	if err != nil {
		return nil, fmt.Errorf("reading environments dir: %w", err)
	}

	result := make(map[int]struct{})
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "pr-") {
			continue
		}
		var num int
		if _, err := fmt.Sscanf(name, "pr-%d", &num); err != nil {
			continue
		}
		result[num] = struct{}{}
	}

	klog.Infof("GitOps: found %d PR environment directories in repo", len(result))
	return result, nil
}

// cloneRepo performs a shallow clone of the GitOps repo into a temp directory
// using HTTPS + token auth, and returns the path to the cloned directory.
func (c *Client) cloneRepo(ctx context.Context) (string, error) {
	workDir, err := os.MkdirTemp("", "pr-reaper-gitops-*")
	if err != nil {
		return "", fmt.Errorf("creating temp dir: %w", err)
	}

	authURL, err := c.authenticatedURL()
	if err != nil {
		os.RemoveAll(workDir)
		return "", err
	}

	args := []string{
		"clone",
		"--depth=1",
		"--branch", c.branch,
		authURL,
		workDir,
	}

	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = os.Environ()

	out, err := cmd.CombinedOutput()
	if err != nil {
		os.RemoveAll(workDir)
		return "", fmt.Errorf("git clone failed: %w\noutput: %s", err, string(out))
	}

	klog.V(4).Infof("GitOps: cloned %s into %s", c.repoURL, workDir)
	return workDir, nil
}

// configureGit sets the git user name and email for commits.
func (c *Client) configureGit(ctx context.Context, workDir string) error {
	if err := c.runGit(ctx, workDir, "config", "user.name", "github-actions[bot]"); err != nil {
		return err
	}
	return c.runGit(ctx, workDir, "config", "user.email", "github-actions[bot]@users.noreply.github.com")
}

// runGit runs a git command in the given directory.
func (c *Client) runGit(ctx context.Context, workDir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = workDir
	cmd.Env = os.Environ()

	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s failed: %w\noutput: %s", strings.Join(args, " "), err, string(out))
	}

	klog.V(5).Infof("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	return nil
}
