package pull_request

import (
	"context"
	"regexp"
	"time"
)

type PullRequest struct {
	// Number is a number that will be the ID of the pull request.
	// Gitlab uses int64 for the pull request number.
	Number int64
	// Title of the pull request.
	Title string
	// Branch is the name of the branch from which the pull request originated.
	Branch string
	// TargetBranch is the name of the target branch of the pull request.
	TargetBranch string
	// HeadSHA is the SHA of the HEAD from which the pull request originated.
	HeadSHA string
	// Labels of the pull request.
	Labels []string
	// Author is the author of the pull request.
	Author string
	// Time when pull request was created
	CreatedAt time.Time
	// Time when pull request was updated
	UpdatedAt time.Time
}

// IsCreatedBefore reports whether the PR was created before now-within.
func (p PullRequest) IsCreatedBefore(now time.Time, within *time.Duration) bool {
	return within != nil && p.CreatedAt.Before(now.Add(-*within))
}

// IsUpdatedBefore reports whether the PR was updated before now-within.
func (p PullRequest) IsUpdatedBefore(now time.Time, within *time.Duration) bool {
	return within != nil && p.UpdatedAt.Before(now.Add(-*within))
}

func utcOrZero(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.UTC()
}

type PullRequestService interface {
	// List gets a list of pull requests.
	List(ctx context.Context) ([]*PullRequest, error)
}

type Filter struct {
	BranchMatch       *regexp.Regexp
	TargetBranchMatch *regexp.Regexp
	TitleMatch        *regexp.Regexp
	CreatedWithin     *time.Duration
	UpdatedWithin     *time.Duration
}
