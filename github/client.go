package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"k8s.io/klog/v2"
)

const (
	apiBase = "https://api.github.com"
)

var deployLabelPattern = regexp.MustCompile(`(?i)(DEPLOY|scheduler-deploy)`)

// PullRequest represents a GitHub pull request.
type PullRequest struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Head   struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Labels    []Label   `json:"labels"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Label represents a GitHub label.
type Label struct {
	Name string `json:"name"`
}

// Client is a minimal GitHub API client.
type Client struct {
	token      string
	repo       string
	httpClient *http.Client
}

// NewClient creates a new GitHub API client.
func NewClient(token, repo string) *Client {
	return &Client{
		token: token,
		repo:  repo,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// GetDeployedPRNumbers returns the set of PR numbers that are open and have a deploy label.
func (c *Client) GetDeployedPRNumbers(ctx context.Context) (map[int]struct{}, error) {
	prs, err := c.listOpenPRsWithDeployLabel(ctx)
	if err != nil {
		return nil, err
	}

	result := make(map[int]struct{}, len(prs))
	for _, pr := range prs {
		result[pr.Number] = struct{}{}
	}

	klog.Infof("GitHub: found %d open PRs with deploy labels", len(result))
	return result, nil
}

// listOpenPRsWithDeployLabel fetches all open PRs with a deploy label, handling pagination.
func (c *Client) listOpenPRsWithDeployLabel(ctx context.Context) ([]PullRequest, error) {
	var all []PullRequest
	page := 1

	for {
		url := fmt.Sprintf("%s/repos/%s/pulls?state=open&per_page=100&page=%d", apiBase, c.repo, page)
		prs, nextPage, err := c.fetchPRPage(ctx, url)
		if err != nil {
			return nil, fmt.Errorf("fetching PR page %d: %w", page, err)
		}

		for _, pr := range prs {
			if hasDeployLabel(pr.Labels) {
				all = append(all, pr)
				klog.V(4).Infof("GitHub: PR #%d (%s) has deploy label", pr.Number, pr.Head.Ref)
			}
		}

		if nextPage == 0 {
			break
		}
		page = nextPage
	}

	return all, nil
}

// fetchPRPage fetches a single page of PRs and returns the next page number (0 if last page).
func (c *Client) fetchPRPage(ctx context.Context, url string) ([]PullRequest, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("creating request: %w", err)
	}

	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("executing request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		resetStr := resp.Header.Get("X-RateLimit-Reset")
		klog.Warningf("GitHub API rate limited (status %d). Reset at: %s", resp.StatusCode, resetStr)
		return nil, 0, fmt.Errorf("GitHub API rate limited (status %d)", resp.StatusCode)
	}

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(resp.Body)
		return nil, 0, fmt.Errorf("GitHub API returned status %d: %s", resp.StatusCode, string(errBody))
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, fmt.Errorf("reading response body: %w", err)
	}

	// GitHub occasionally returns JSON null instead of [] for empty result sets.
	// Treat null as an error: an empty list is safe, but null is ambiguous and
	// could cause the reaper to incorrectly treat ALL PR environments as orphans.
	if string(body) == "null" || string(body) == "null\n" {
		return nil, 0, fmt.Errorf("GitHub API returned null body (expected array) — treating as transient error to avoid false-positive deletions")
	}

	var prs []PullRequest
	if err := json.Unmarshal(body, &prs); err != nil {
		return nil, 0, fmt.Errorf("decoding response: %w", err)
	}

	nextPage := parseNextPage(resp.Header.Get("Link"))
	return prs, nextPage, nil
}

// hasDeployLabel checks if any label matches the deploy pattern.
func hasDeployLabel(labels []Label) bool {
	for _, l := range labels {
		if deployLabelPattern.MatchString(l.Name) {
			return true
		}
	}
	return false
}

// parseNextPage parses the GitHub Link header to find the next page number.
// Returns 0 if there is no next page.
func parseNextPage(linkHeader string) int {
	if linkHeader == "" {
		return 0
	}

	for _, part := range strings.Split(linkHeader, ",") {
		part = strings.TrimSpace(part)
		if !strings.Contains(part, `rel="next"`) {
			continue
		}

		urlPart := strings.Split(part, ";")[0]
		urlPart = strings.Trim(strings.TrimSpace(urlPart), "<>")

		for _, param := range strings.Split(urlPart, "&") {
			if strings.HasPrefix(param, "page=") {
				pageStr := strings.TrimPrefix(param, "page=")
				n, err := strconv.Atoi(pageStr)
				if err == nil {
					return n
				}
			}
		}
	}

	return 0
}
