package pull_request

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"time"

	log "github.com/sirupsen/logrus"

	argoprojiov1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func compileTimeDurationFilter(filterValue *string, filterName string) (*time.Duration, error) {
	if filterValue == nil {
		return nil, nil
	}

	d, err := time.ParseDuration(*filterValue)
	if err != nil {
		return nil, fmt.Errorf("error parsing %s duration %s: %w", filterName, *filterValue, err)
	}

	if d <= 0 {
		return nil, fmt.Errorf("%s duration must be greater than 0, got %s", filterName, *filterValue)
	}

	return &d, nil
}

func compileFilters(filters []argoprojiov1alpha1.PullRequestGeneratorFilter) ([]*Filter, error) {
	outFilters := make([]*Filter, 0, len(filters))
	for _, filter := range filters {
		outFilter := &Filter{}
		var err error
		if filter.BranchMatch != nil {
			outFilter.BranchMatch, err = regexp.Compile(*filter.BranchMatch)
			if err != nil {
				return nil, fmt.Errorf("error compiling BranchMatch regexp %q: %w", *filter.BranchMatch, err)
			}
		}
		if filter.TargetBranchMatch != nil {
			outFilter.TargetBranchMatch, err = regexp.Compile(*filter.TargetBranchMatch)
			if err != nil {
				return nil, fmt.Errorf("error compiling TargetBranchMatch regexp %q: %w", *filter.TargetBranchMatch, err)
			}
		}
		if filter.TitleMatch != nil {
			outFilter.TitleMatch, err = regexp.Compile(*filter.TitleMatch)
			if err != nil {
				return nil, fmt.Errorf("error compiling TitleMatch regexp %q: %w", *filter.TitleMatch, err)
			}
		}
		if outFilter.CreatedWithin, err = compileTimeDurationFilter(filter.CreatedWithin, "CreatedWithin"); err != nil {
			return nil, err
		}
		if outFilter.UpdatedWithin, err = compileTimeDurationFilter(filter.UpdatedWithin, "UpdatedWithin"); err != nil {
			return nil, err
		}
		outFilters = append(outFilters, outFilter)
	}
	return outFilters, nil
}

// containsAnyExcludedLabels returns true if gotLabels contains any of the excludedLabels
func containsAnyExcludedLabels(excludedLabels []string, gotLabels []string) bool {
	for _, excluded := range excludedLabels {
		if slices.Contains(gotLabels, excluded) {
			return true
		}
	}
	return false
}

func matchFilter(pullRequest *PullRequest, filter *Filter, now time.Time) bool {
	if filter.BranchMatch != nil && !filter.BranchMatch.MatchString(pullRequest.Branch) {
		return false
	}
	if filter.TargetBranchMatch != nil && !filter.TargetBranchMatch.MatchString(pullRequest.TargetBranch) {
		return false
	}
	if filter.TitleMatch != nil && !filter.TitleMatch.MatchString(pullRequest.Title) {
		return false
	}
	if pullRequest.IsCreatedBefore(now, filter.CreatedWithin) {
		return false
	}
	if pullRequest.IsUpdatedBefore(now, filter.UpdatedWithin) {
		return false
	}

	return true
}

func ListPullRequests(ctx context.Context, provider PullRequestService, filters []argoprojiov1alpha1.PullRequestGeneratorFilter) ([]*PullRequest, error) {
	compiledFilters, err := compileFilters(filters)
	if err != nil {
		return nil, err
	}

	pullRequests, err := provider.List(ctx)
	if err != nil {
		return nil, err
	}

	if len(compiledFilters) == 0 {
		return pullRequests, nil
	}

	now := time.Now().UTC()
	filteredPullRequests := make([]*PullRequest, 0, len(pullRequests))
	for _, pullRequest := range pullRequests {
		matches := false
		for _, filter := range compiledFilters {
			matches = matchFilter(pullRequest, filter, now)
			if matches {
				filteredPullRequests = append(filteredPullRequests, pullRequest)
				break
			}
		}

		if !matches {
			log.WithFields(log.Fields{
				"number": pullRequest.Number,
				"branch": pullRequest.Branch,
			}).Debug("pull request filtered out")
		}
	}

	return filteredPullRequests, nil
}
