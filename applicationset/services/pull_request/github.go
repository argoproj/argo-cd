package pull_request

import (
	"context"
	"fmt"
	"net/http"
	"os"

	"github.com/google/go-github/v69/github"

	appsetutils "github.com/argoproj/argo-cd/v3/applicationset/utils"
)

type GithubService struct {
	client         *github.Client
	owner          string
	repo           string
	labels         []string
	excludedLabels []string
}

var _ PullRequestService = (*GithubService)(nil)

func NewGithubService(token, url, owner, repo string, labels []string, excludedLabels []string, optionalHTTPClient ...*http.Client) (PullRequestService, error) {
	// Undocumented environment variable to set a default token, to be used in testing to dodge anonymous rate limits.
	if token == "" {
		token = os.Getenv("GITHUB_TOKEN")
	}

	var client *github.Client
	httpClient := appsetutils.GetOptionalHTTPClient(optionalHTTPClient...)

	if url == "" {
		if token == "" {
			client = github.NewClient(httpClient)
		} else {
			client = github.NewClient(httpClient).WithAuthToken(token)
		}
	} else {
		var err error
		if token == "" {
			client, err = github.NewClient(httpClient).WithEnterpriseURLs(url, url)
		} else {
			client, err = github.NewClient(httpClient).WithAuthToken(token).WithEnterpriseURLs(url, url)
		}
		if err != nil {
			return nil, err
		}
	}
	return &GithubService{
		client:         client,
		owner:          owner,
		repo:           repo,
		labels:         labels,
		excludedLabels: excludedLabels,
	}, nil
}

// githubListMaxAttempts is how many times List reads the pull requests before giving up on getting a consistent result.
const githubListMaxAttempts = 3

// List returns the open pull requests of the repository that match the label filters.
//
// The GitHub API pages this list by offset and computes each page from the pull requests that are open at the time of
// that request. When a pull request is closed or opened while the pages are being read, the pull requests after it
// move by one position. One of them can move from a page that has not been read yet onto a page that has, and it is
// then missing from the result although it is still open. A caller that treats a missing pull request as a closed one
// would delete its Application. List therefore verifies each page boundary, reads the list again when a boundary has
// moved, and returns an error when it cannot get a consistent result.
func (g *GithubService) List(ctx context.Context) ([]*PullRequest, error) {
	for attempt := 1; ; attempt++ {
		pullRequests, consistent, err := g.list(ctx)
		if err != nil || consistent {
			return pullRequests, err
		}
		if attempt == githubListMaxAttempts {
			return nil, fmt.Errorf("error listing pull requests for %s/%s: the list of open pull requests changed while it was being read, in each of %d attempts", g.owner, g.repo, githubListMaxAttempts)
		}
	}
}

// list reads the open pull requests once. It reports false when the pull requests moved between two page reads, in
// which case the result may be missing a pull request that is open, or may contain one twice.
func (g *GithubService) list(ctx context.Context) ([]*PullRequest, bool, error) {
	// Oldest first, so that a pull request opened while the pages are being read is added after the last position
	// and moves no other pull request. Only a closed or reopened pull request can then move the ones after it.
	opts := &github.PullRequestListOptions{
		Direction: "asc",
		PerPage:   100,
	}
	pullRequests := []*PullRequest{}
	// The position and number of the last pull request of the previous page, when there is a previous page.
	boundaryPosition := 0
	boundaryNumber := 0
	for {
		pulls, resp, err := g.client.PullRequests.List(ctx, g.owner, g.repo, opts)
		if err != nil {
			if resp != nil && resp.StatusCode == http.StatusNotFound {
				// return a custom error indicating that the repository is not found,
				// but also returning the empty result since the decision to continue or not in this case is made by the caller
				return pullRequests, true, NewRepositoryNotFoundError(err)
			}
			return nil, false, fmt.Errorf("error listing pull requests for %s/%s: %w", g.owner, g.repo, err)
		}
		if boundaryPosition > 0 {
			// This page continues the previous one only if the last pull request of the previous page is still at the
			// same position now that this page has been read.
			unchanged, err := g.isPullRequestAtPosition(ctx, boundaryPosition, boundaryNumber)
			if err != nil {
				if IsRepositoryNotFoundError(err) {
					// The repository was removed while its pull requests were being read. As for a page request, return
					// the empty result with the custom error and let the caller decide whether to continue.
					return []*PullRequest{}, true, err
				}
				return nil, false, err
			}
			if !unchanged {
				return nil, false, nil
			}
		}
		for _, pull := range pulls {
			if !containLabels(g.labels, pull.Labels) {
				continue
			}
			labelNames := getGithubPRLabelNames(pull.Labels)
			if containsAnyExcludedLabels(g.excludedLabels, labelNames) {
				continue
			}
			pullRequests = append(pullRequests, &PullRequest{
				Number:       int64(*pull.Number),
				Title:        *pull.Title,
				Branch:       *pull.Head.Ref,
				TargetBranch: *pull.Base.Ref,
				HeadSHA:      *pull.Head.SHA,
				Labels:       labelNames,
				Author:       *pull.User.Login,
			})
		}
		if resp.NextPage == 0 {
			break
		}
		if len(pulls) == 0 {
			// A page that is followed by another one cannot be empty.
			return nil, false, nil
		}
		boundaryPosition = max(opts.Page, 1) * opts.PerPage
		boundaryNumber = pulls[len(pulls)-1].GetNumber()
		opts.Page = resp.NextPage
	}
	return pullRequests, true, nil
}

// isPullRequestAtPosition returns true if the open pull request at the given 1-based position of the list is the one
// with the given number.
func (g *GithubService) isPullRequestAtPosition(ctx context.Context, position int, number int) (bool, error) {
	opts := &github.PullRequestListOptions{
		Direction: "asc",
		Page:      position,
		PerPage:   1,
	}
	pulls, resp, err := g.client.PullRequests.List(ctx, g.owner, g.repo, opts)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return false, NewRepositoryNotFoundError(err)
		}
		return false, fmt.Errorf("error listing pull requests for %s/%s: %w", g.owner, g.repo, err)
	}
	return len(pulls) == 1 && pulls[0].GetNumber() == number, nil
}

// containLabels returns true if gotLabels contains all expectedLabels
func containLabels(expectedLabels []string, gotLabels []*github.Label) bool {
	for _, expected := range expectedLabels {
		found := false
		for _, got := range gotLabels {
			if got.Name == nil {
				continue
			}
			if expected == *got.Name {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// Get the Github pull request label names.
func getGithubPRLabelNames(gitHubLabels []*github.Label) []string {
	var labelNames []string
	for _, gitHubLabel := range gitHubLabels {
		labelNames = append(labelNames, *gitHubLabel.Name)
	}
	return labelNames
}
