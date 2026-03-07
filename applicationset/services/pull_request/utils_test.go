package pull_request

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	argoprojiov1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func TestFilterBranchMatchBadRegexp(t *testing.T) {
	t.Parallel()
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Title:        "PR branch1",
				Branch:       "branch1",
				TargetBranch: "master",
				HeadSHA:      "089d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			BranchMatch: new("("),
		},
	}
	_, err := ListPullRequests(t.Context(), provider, filters)
	require.Error(t, err)
}

func TestFilterBranchMatch(t *testing.T) {
	t.Parallel()
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Title:        "PR one",
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
			},
			{
				Number:       2,
				Title:        "PR two",
				Branch:       "two",
				TargetBranch: "master",
				HeadSHA:      "289d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name2",
			},
			{
				Number:       3,
				Title:        "PR three",
				Branch:       "three",
				TargetBranch: "master",
				HeadSHA:      "389d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name3",
			},
			{
				Number:       4,
				Title:        "PR four",
				Branch:       "four",
				TargetBranch: "master",
				HeadSHA:      "489d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name4",
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			BranchMatch: new("w"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Len(t, pullRequests, 1)
	assert.Equal(t, "two", pullRequests[0].Branch)
}

func TestFilterTargetBranchMatch(t *testing.T) {
	t.Parallel()
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Title:        "PR one",
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
			},
			{
				Number:       2,
				Title:        "PR two",
				Branch:       "two",
				TargetBranch: "branch1",
				HeadSHA:      "289d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name2",
			},
			{
				Number:       3,
				Title:        "PR three",
				Branch:       "three",
				TargetBranch: "branch2",
				HeadSHA:      "389d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name3",
			},
			{
				Number:       4,
				Title:        "PR four",
				Branch:       "four",
				TargetBranch: "branch3",
				HeadSHA:      "489d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name4",
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			TargetBranchMatch: new("1"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Len(t, pullRequests, 1)
	assert.Equal(t, "two", pullRequests[0].Branch)
}

func TestFilterTitleMatch(t *testing.T) {
	t.Parallel()
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Title:        "PR one - filter",
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
			},
			{
				Number:       2,
				Title:        "PR two - ignore",
				Branch:       "two",
				TargetBranch: "branch1",
				HeadSHA:      "289d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name2",
			},
			{
				Number:       3,
				Title:        "[filter] PR three",
				Branch:       "three",
				TargetBranch: "branch2",
				HeadSHA:      "389d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name3",
			},
			{
				Number:       4,
				Title:        "[ignore] PR four",
				Branch:       "four",
				TargetBranch: "branch3",
				HeadSHA:      "489d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name4",
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			TitleMatch: new("\\[filter]"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Len(t, pullRequests, 1)
	assert.Equal(t, "three", pullRequests[0].Branch)
}

func TestMultiFilterOrWithTitle(t *testing.T) {
	t.Parallel()
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Title:        "PR one - filter",
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
			},
			{
				Number:       2,
				Title:        "PR two - ignore",
				Branch:       "two",
				TargetBranch: "branch1",
				HeadSHA:      "289d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name2",
			},
			{
				Number:       3,
				Title:        "[filter] PR three",
				Branch:       "three",
				TargetBranch: "branch2",
				HeadSHA:      "389d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name3",
			},
			{
				Number:       4,
				Title:        "[ignore] PR four",
				Branch:       "four",
				TargetBranch: "branch3",
				HeadSHA:      "489d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name4",
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			TitleMatch: new("\\[filter]"),
		},
		{
			TitleMatch: new("- filter"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Len(t, pullRequests, 2)
	assert.Equal(t, "one", pullRequests[0].Branch)
	assert.Equal(t, "three", pullRequests[1].Branch)
}

func TestMultiFilterOr(t *testing.T) {
	t.Parallel()
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Title:        "PR one",
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
			},
			{
				Number:       2,
				Title:        "PR two",
				Branch:       "two",
				TargetBranch: "master",
				HeadSHA:      "289d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name2",
			},
			{
				Number:       3,
				Title:        "PR three",
				Branch:       "three",
				TargetBranch: "master",
				HeadSHA:      "389d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name3",
			},
			{
				Number:       4,
				Title:        "PR four",
				Branch:       "four",
				TargetBranch: "master",
				HeadSHA:      "489d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name4",
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			BranchMatch: new("w"),
		},
		{
			BranchMatch: new("r"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Len(t, pullRequests, 3)
	assert.Equal(t, "two", pullRequests[0].Branch)
	assert.Equal(t, "three", pullRequests[1].Branch)
	assert.Equal(t, "four", pullRequests[2].Branch)
}

func TestMultiFilterOrWithTargetBranchFilterOrWithTitleFilter(t *testing.T) {
	t.Parallel()
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Title:        "PR one",
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
			},
			{
				Number:       2,
				Title:        "PR two",
				Branch:       "two",
				TargetBranch: "branch1",
				HeadSHA:      "289d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name2",
			},
			{
				Number:       3,
				Title:        "PR three",
				Branch:       "three",
				TargetBranch: "branch2",
				HeadSHA:      "389d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name3",
			},
			{
				Number:       4,
				Title:        "PR four",
				Branch:       "four",
				TargetBranch: "branch3",
				HeadSHA:      "489d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name4",
			},
			{
				Number:       5,
				Title:        "PR title is different than branch name",
				Branch:       "five",
				TargetBranch: "branch3",
				HeadSHA:      "489d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name5",
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			BranchMatch:       new("w"),
			TargetBranchMatch: new("1"),
		},
		{
			BranchMatch:       new("r"),
			TargetBranchMatch: new("3"),
		},
		{
			TitleMatch: new("two"),
		},
		{
			BranchMatch: new("five"),
			TitleMatch:  new("PR title is different than branch name"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Len(t, pullRequests, 3)
	assert.Equal(t, "two", pullRequests[0].Branch)
	assert.Equal(t, "four", pullRequests[1].Branch)
	assert.Equal(t, "five", pullRequests[2].Branch)
	assert.Equal(t, "PR title is different than branch name", pullRequests[2].Title)
}

func TestCreatedWithinFilter(t *testing.T) {
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Title:        "PR one",
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
				CreatedAt:    time.Now().UTC().Add(-4 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-2 * time.Hour),
			},
			{
				Number:       2,
				Title:        "PR two",
				Branch:       "two",
				TargetBranch: "master",
				HeadSHA:      "289d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name2",
				CreatedAt:    time.Now().UTC().Add(-15 * 24 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-13 * time.Hour),
			},
			{
				Number:       3,
				Title:        "PR three",
				Branch:       "three",
				TargetBranch: "master",
				HeadSHA:      "389d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name3",
				CreatedAt:    time.Now().UTC().Add(-4 * 24 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-34 * time.Minute),
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			CreatedWithin: new("168h"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Len(t, pullRequests, 2)
	assert.Equal(t, int64(1), pullRequests[0].Number)
	assert.Equal(t, int64(3), pullRequests[1].Number)
}

func TestUpdatedWithinFilter(t *testing.T) {
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Title:        "PR one",
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
				CreatedAt:    time.Now().UTC().Add(-4 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-2 * time.Hour),
			},
			{
				Number:       2,
				Title:        "PR two",
				Branch:       "two",
				TargetBranch: "master",
				HeadSHA:      "289d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name2",
				CreatedAt:    time.Now().UTC().Add(-15 * 24 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-13 * time.Hour),
			},
			{
				Number:       3,
				Title:        "PR three",
				Branch:       "three",
				TargetBranch: "master",
				HeadSHA:      "389d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name3",
				CreatedAt:    time.Now().UTC().Add(-4 * 24 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-34 * time.Minute),
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			UpdatedWithin: new("60m"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Len(t, pullRequests, 1)
	assert.Equal(t, int64(3), pullRequests[0].Number)
}

func TestCreatedUpdatedWithinComboFilter(t *testing.T) {
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Title:        "PR one",
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
				CreatedAt:    time.Now().UTC().Add(-4 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-2 * time.Hour),
			},
			{
				Number:       2,
				Title:        "PR two",
				Branch:       "two",
				TargetBranch: "master",
				HeadSHA:      "289d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name2",
				CreatedAt:    time.Now().UTC().Add(-15 * 24 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-13 * time.Hour),
			},
			{
				Number:       3,
				Title:        "PR three",
				Branch:       "three",
				TargetBranch: "master",
				HeadSHA:      "389d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name3",
				CreatedAt:    time.Now().UTC().Add(-4 * 24 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-34 * time.Minute),
			},
			{
				Number:       4,
				Title:        "PR four",
				Branch:       "four",
				TargetBranch: "master",
				HeadSHA:      "289d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name4",
				CreatedAt:    time.Now().UTC().Add(-2 * 24 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-15 * time.Hour),
			},
			{
				Number:       5,
				Title:        "PR five",
				Branch:       "five",
				TargetBranch: "master",
				HeadSHA:      "389d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name5",
				CreatedAt:    time.Now().UTC().Add(-9 * 24 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-56 * time.Minute),
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			CreatedWithin: new("72h"),
			UpdatedWithin: new("24h"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Len(t, pullRequests, 2)
	assert.Equal(t, int64(1), pullRequests[0].Number)
	assert.Equal(t, int64(4), pullRequests[1].Number)
}

func TestCompileFiltersInvalidDurationFormat(t *testing.T) {
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
				CreatedAt:    time.Now().UTC().Add(-1 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-1 * time.Hour),
			},
		},
		nil,
	)
	for _, invalid := range []string{"abc", "1d", "1week", "1.5.5h"} {
		filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{{CreatedWithin: &invalid}}
		_, err := ListPullRequests(t.Context(), provider, filters)
		require.Error(t, err)
	}
}

func TestCompileFiltersZeroDuration(t *testing.T) {
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
				CreatedAt:    time.Now().UTC().Add(-1 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-1 * time.Hour),
			},
		},
		nil,
	)
	for _, zero := range []string{"0", "0s", "0h", "0m"} {
		filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{{CreatedWithin: &zero}}
		_, err := ListPullRequests(t.Context(), provider, filters)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be greater than 0")
	}
	for _, zero := range []string{"0", "0s", "0h", "0m"} {
		filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{{UpdatedWithin: &zero}}
		_, err := ListPullRequests(t.Context(), provider, filters)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be greater than 0")
	}
}

func TestCompileFiltersNegativeDuration(t *testing.T) {
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
				CreatedAt:    time.Now().UTC().Add(-1 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-1 * time.Hour),
			},
		},
		nil,
	)
	for _, neg := range []string{"-1h", "-30m", "-1ms"} {
		filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{{CreatedWithin: &neg}}
		_, err := ListPullRequests(t.Context(), provider, filters)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be greater than 0")

		filters = []argoprojiov1alpha1.PullRequestGeneratorFilter{{UpdatedWithin: &neg}}
		_, err = ListPullRequests(t.Context(), provider, filters)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must be greater than 0")
	}
}

func TestCompileFiltersVeryLargeDuration(t *testing.T) {
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
				CreatedAt:    time.Now().UTC().Add(-1 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-1 * time.Hour),
			},
		},
		nil,
	)

	// Duration that overflows time.Duration max
	overflow := "2562048h"
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{{CreatedWithin: &overflow}}
	_, err := ListPullRequests(t.Context(), provider, filters)
	require.Error(t, err)
}

func TestDurationFilterBoundaryBehavior(t *testing.T) {
	// PR created at now-1h, PR should not be included by a "1h" CreatedWithin filter.
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
				CreatedAt:    time.Now().UTC().Add(-1 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-1 * time.Hour),
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			CreatedWithin: new("1h"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Len(t, pullRequests, 0)
}

func TestDurationFilterZeroTimeValue(t *testing.T) {
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
				// CreatedAt and UpdatedAt left as zero time.Time{}
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			CreatedWithin: new("24h"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Empty(t, pullRequests)
}

func TestUpdatedDurationFilterBoundaryBehavior(t *testing.T) {
	// PR updated at now-1h, PR should not be included by a "1h" UpdatedWithin filter.
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
				CreatedAt:    time.Now().UTC().Add(-1 * time.Hour),
				UpdatedAt:    time.Now().UTC().Add(-1 * time.Hour),
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			UpdatedWithin: new("1h"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Len(t, pullRequests, 0)
}

func TestUpdatedDurationFilterZeroTimeValue(t *testing.T) {
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
				// UpdatedAt left as zero time.Time{}
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{
		{
			UpdatedWithin: new("24h"),
		},
	}
	pullRequests, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Empty(t, pullRequests)
}

func TestNoFilters(t *testing.T) {
	t.Parallel()
	provider, _ := NewFakeService(
		t.Context(),
		[]*PullRequest{
			{
				Number:       1,
				Title:        "PR one",
				Branch:       "one",
				TargetBranch: "master",
				HeadSHA:      "189d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name1",
			},
			{
				Number:       2,
				Title:        "PR two",
				Branch:       "two",
				TargetBranch: "master",
				HeadSHA:      "289d92cbf9ff857a39e6feccd32798ca700fb958",
				Author:       "name2",
			},
		},
		nil,
	)
	filters := []argoprojiov1alpha1.PullRequestGeneratorFilter{}
	repos, err := ListPullRequests(t.Context(), provider, filters)
	require.NoError(t, err)
	assert.Len(t, repos, 2)
	assert.Equal(t, "one", repos[0].Branch)
	assert.Equal(t, "two", repos[1].Branch)
}

func TestContainsAnyExcludedLabels(t *testing.T) {
	t.Parallel()
	cases := []struct {
		Name           string
		ExcludedLabels []string
		GotLabels      []string
		Expect         bool
	}{
		{
			Name:           "Has excluded label",
			ExcludedLabels: []string{"stale", "wip"},
			GotLabels:      []string{"label1", "stale"},
			Expect:         true,
		},
		{
			Name:           "Does not have excluded labels",
			ExcludedLabels: []string{"stale", "wip"},
			GotLabels:      []string{"label1", "label2"},
			Expect:         false,
		},
		{
			Name:           "No excluded labels specified",
			ExcludedLabels: []string{},
			GotLabels:      []string{"stale"},
			Expect:         false,
		},
		{
			Name:           "No labels",
			ExcludedLabels: []string{"stale"},
			GotLabels:      []string{},
			Expect:         false,
		},
	}

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			got := containsAnyExcludedLabels(c.ExcludedLabels, c.GotLabels)
			require.Equal(t, c.Expect, got)
		})
	}
}
