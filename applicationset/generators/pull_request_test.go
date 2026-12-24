package generators

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pullrequest "github.com/argoproj/argo-cd/v3/applicationset/services/pull_request"
	"github.com/argoproj/argo-cd/v3/applicationset/utils"
	argoprojiov1alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
)

func parseTimeFromString(t string) time.Time {
	pt, _ := time.Parse(time.RFC3339, t)

	return pt
}

func TestPullRequestGithubGenerateParams(t *testing.T) {
	ctx := t.Context()
	cases := []struct {
		selectFunc                  func(context.Context, *argoprojiov1alpha1.PullRequestGenerator, *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error)
		values                      map[string]string
		expected                    []map[string]any
		expectedErr                 error
		applicationSet              argoprojiov1alpha1.ApplicationSet
		continueOnRepoNotFoundError bool
	}{
		{
			selectFunc: func(context.Context, *argoprojiov1alpha1.PullRequestGenerator, *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
				return pullrequest.NewFakeService(
					ctx,
					[]*pullrequest.PullRequest{
						{
							Number:       1,
							Title:        "title1",
							Branch:       "branch1",
							TargetBranch: "master",
							HeadSHA:      "089d92cbf9ff857a39e6feccd32798ca700fb958",
							Author:       "testName",
							CreatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
							UpdatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
						},
					},
					nil,
				)
			},
			expected: []map[string]any{
				{
					"number":             "1",
					"title":              "title1",
					"branch":             "branch1",
					"branch_slug":        "branch1",
					"target_branch":      "master",
					"target_branch_slug": "master",
					"head_sha":           "089d92cbf9ff857a39e6feccd32798ca700fb958",
					"head_short_sha":     "089d92cb",
					"head_short_sha_7":   "089d92c",
					"author":             "testName",
					"created_at":         "2011-01-26T19:01:12Z",
					"updated_at":         "2011-01-26T19:01:12Z",
				},
			},
			expectedErr: nil,
		},
		{
			selectFunc: func(context.Context, *argoprojiov1alpha1.PullRequestGenerator, *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
				return pullrequest.NewFakeService(
					ctx,
					[]*pullrequest.PullRequest{
						{
							Number:       2,
							Title:        "title2",
							Branch:       "feat/areally+long_pull_request_name_to_test_argo_slugification_and_branch_name_shortening_feature",
							TargetBranch: "feat/anotherreally+long_pull_request_name_to_test_argo_slugification_and_branch_name_shortening_feature",
							HeadSHA:      "9b34ff5bd418e57d58891eb0aa0728043ca1e8be",
							Author:       "testName",
							CreatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
							UpdatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
						},
					},
					nil,
				)
			},
			expected: []map[string]any{
				{
					"number":             "2",
					"title":              "title2",
					"branch":             "feat/areally+long_pull_request_name_to_test_argo_slugification_and_branch_name_shortening_feature",
					"branch_slug":        "feat-areally-long-pull-request-name-to-test-argo",
					"target_branch":      "feat/anotherreally+long_pull_request_name_to_test_argo_slugification_and_branch_name_shortening_feature",
					"target_branch_slug": "feat-anotherreally-long-pull-request-name-to-test",
					"head_sha":           "9b34ff5bd418e57d58891eb0aa0728043ca1e8be",
					"head_short_sha":     "9b34ff5b",
					"head_short_sha_7":   "9b34ff5",
					"author":             "testName",
					"created_at":         "2011-01-26T19:01:12Z",
					"updated_at":         "2011-01-26T19:01:12Z",
				},
			},
			expectedErr: nil,
		},
		{
			selectFunc: func(context.Context, *argoprojiov1alpha1.PullRequestGenerator, *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
				return pullrequest.NewFakeService(
					ctx,
					[]*pullrequest.PullRequest{
						{
							Number:       1,
							Title:        "title1",
							Branch:       "a-very-short-sha",
							TargetBranch: "master",
							HeadSHA:      "abcd",
							Author:       "testName",
							CreatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
							UpdatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
						},
					},
					nil,
				)
			},
			expected: []map[string]any{
				{
					"number":             "1",
					"title":              "title1",
					"branch":             "a-very-short-sha",
					"branch_slug":        "a-very-short-sha",
					"target_branch":      "master",
					"target_branch_slug": "master",
					"head_sha":           "abcd",
					"head_short_sha":     "abcd",
					"head_short_sha_7":   "abcd",
					"author":             "testName",
					"created_at":         "2011-01-26T19:01:12Z",
					"updated_at":         "2011-01-26T19:01:12Z",
				},
			},
			expectedErr: nil,
		},
		{
			selectFunc: func(context.Context, *argoprojiov1alpha1.PullRequestGenerator, *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
				return pullrequest.NewFakeService(
					ctx,
					[]*pullrequest.PullRequest{
						{
							Number:       1,
							Title:        "title1",
							Branch:       "my_branch",
							TargetBranch: "master",
							HeadSHA:      "abcd",
							Author:       "testName",
							CreatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
							UpdatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
						},
					},
					nil,
				)
			},
			values: map[string]string{
				"foo":       "bar",
				"pr_branch": "{{ branch }}",
			},
			expected: []map[string]any{
				{
					"number":             "1",
					"title":              "title1",
					"branch":             "my_branch",
					"branch_slug":        "my-branch",
					"target_branch":      "master",
					"target_branch_slug": "master",
					"head_sha":           "abcd",
					"head_short_sha":     "abcd",
					"head_short_sha_7":   "abcd",
					"author":             "testName",
					"values.foo":         "bar",
					"values.pr_branch":   "my_branch",
					"created_at":         "2011-01-26T19:01:12Z",
					"updated_at":         "2011-01-26T19:01:12Z",
				},
			},
			expectedErr: nil,
		},
		{
			selectFunc: func(context.Context, *argoprojiov1alpha1.PullRequestGenerator, *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
				return pullrequest.NewFakeService(
					ctx,
					nil,
					errors.New("fake error"),
				)
			},
			expected:    nil,
			expectedErr: errors.New("error listing repos: fake error"),
		},
		{
			selectFunc: func(context.Context, *argoprojiov1alpha1.PullRequestGenerator, *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
				return pullrequest.NewFakeService(
					ctx,
					nil,
					pullrequest.NewRepositoryNotFoundError(errors.New("repository not found")),
				)
			},
			expected:                    []map[string]any{},
			expectedErr:                 nil,
			continueOnRepoNotFoundError: true,
		},
		{
			selectFunc: func(context.Context, *argoprojiov1alpha1.PullRequestGenerator, *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
				return pullrequest.NewFakeService(
					ctx,
					nil,
					pullrequest.NewRepositoryNotFoundError(errors.New("repository not found")),
				)
			},
			expected:                    nil,
			expectedErr:                 errors.New("error listing repos: repository not found"),
			continueOnRepoNotFoundError: false,
		},
		{
			selectFunc: func(context.Context, *argoprojiov1alpha1.PullRequestGenerator, *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
				return pullrequest.NewFakeService(
					ctx,
					[]*pullrequest.PullRequest{
						{
							Number:       1,
							Title:        "title1",
							Branch:       "branch1",
							TargetBranch: "master",
							HeadSHA:      "089d92cbf9ff857a39e6feccd32798ca700fb958",
							Labels:       []string{"preview"},
							Author:       "testName",
							CreatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
							UpdatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
						},
					},
					nil,
				)
			},
			expected: []map[string]any{
				{
					"number":             "1",
					"title":              "title1",
					"branch":             "branch1",
					"branch_slug":        "branch1",
					"target_branch":      "master",
					"target_branch_slug": "master",
					"head_sha":           "089d92cbf9ff857a39e6feccd32798ca700fb958",
					"head_short_sha":     "089d92cb",
					"head_short_sha_7":   "089d92c",
					"labels":             []string{"preview"},
					"author":             "testName",
					"created_at":         "2011-01-26T19:01:12Z",
					"updated_at":         "2011-01-26T19:01:12Z",
				},
			},
			expectedErr: nil,
			applicationSet: argoprojiov1alpha1.ApplicationSet{
				Spec: argoprojiov1alpha1.ApplicationSetSpec{
					// Application set is using Go Template.
					GoTemplate: true,
				},
			},
		},
		{
			selectFunc: func(context.Context, *argoprojiov1alpha1.PullRequestGenerator, *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
				return pullrequest.NewFakeService(
					ctx,
					[]*pullrequest.PullRequest{
						{
							Number:       1,
							Title:        "title1",
							Branch:       "branch1",
							TargetBranch: "master",
							HeadSHA:      "089d92cbf9ff857a39e6feccd32798ca700fb958",
							Labels:       []string{"preview"},
							Author:       "testName",
							CreatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
							UpdatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
						},
					},
					nil,
				)
			},
			expected: []map[string]any{
				{
					"number":             "1",
					"title":              "title1",
					"branch":             "branch1",
					"branch_slug":        "branch1",
					"target_branch":      "master",
					"target_branch_slug": "master",
					"head_sha":           "089d92cbf9ff857a39e6feccd32798ca700fb958",
					"head_short_sha":     "089d92cb",
					"head_short_sha_7":   "089d92c",
					"author":             "testName",
					"created_at":         "2011-01-26T19:01:12Z",
					"updated_at":         "2011-01-26T19:01:12Z",
				},
			},
			expectedErr: nil,
			applicationSet: argoprojiov1alpha1.ApplicationSet{
				Spec: argoprojiov1alpha1.ApplicationSetSpec{
					// Application set is using fasttemplate.
					GoTemplate: false,
				},
			},
		},
		{
			selectFunc: func(context.Context, *argoprojiov1alpha1.PullRequestGenerator, *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
				return pullrequest.NewFakeService(
					ctx,
					[]*pullrequest.PullRequest{
						{
							Number:       1,
							Title:        "title1",
							Branch:       "my_branch",
							TargetBranch: "master",
							HeadSHA:      "abcd",
							Author:       "testName",
							Labels:       []string{"preview", "preview:team1"},
							CreatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
							UpdatedAt:    parseTimeFromString("2011-01-26T19:01:12Z"),
						},
					},
					nil,
				)
			},
			values: map[string]string{
				"preview_env": "{{ regexFind \"(team1|team2)\" (.labels | join \",\") }}",
			},
			expected: []map[string]any{
				{
					"number":             "1",
					"title":              "title1",
					"branch":             "my_branch",
					"branch_slug":        "my-branch",
					"target_branch":      "master",
					"target_branch_slug": "master",
					"head_sha":           "abcd",
					"head_short_sha":     "abcd",
					"head_short_sha_7":   "abcd",
					"author":             "testName",
					"labels":             []string{"preview", "preview:team1"},
					"values":             map[string]string{"preview_env": "team1"},
					"created_at":         "2011-01-26T19:01:12Z",
					"updated_at":         "2011-01-26T19:01:12Z",
				},
			},
			expectedErr: nil,
			applicationSet: argoprojiov1alpha1.ApplicationSet{
				Spec: argoprojiov1alpha1.ApplicationSetSpec{
					// Application set is using fasttemplate.
					GoTemplate: true,
				},
			},
		},
	}

	for _, c := range cases {
		gen := PullRequestGenerator{
			selectServiceProviderFunc: c.selectFunc,
		}
		generatorConfig := argoprojiov1alpha1.ApplicationSetGenerator{
			PullRequest: &argoprojiov1alpha1.PullRequestGenerator{
				Values:                      c.values,
				ContinueOnRepoNotFoundError: c.continueOnRepoNotFoundError,
			},
		}

		got, gotErr := gen.GenerateParams(&generatorConfig, &c.applicationSet, nil)
		if c.expectedErr != nil {
			require.EqualError(t, gotErr, c.expectedErr.Error())
		} else {
			require.NoError(t, gotErr)
		}
		assert.ElementsMatch(t, c.expected, got)
	}
}

// Azure DevOps returns no last updated time, so its pull requests have a zero UpdatedAt.
func TestPullRequestGenerateParamsWithoutUpdatedAt(t *testing.T) {
	createdAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	gen := PullRequestGenerator{
		selectServiceProviderFunc: func(ctx context.Context, _ *argoprojiov1alpha1.PullRequestGenerator, _ *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
			return pullrequest.NewFakeService(ctx, []*pullrequest.PullRequest{{
				Number:       7,
				Branch:       "feature",
				TargetBranch: "main",
				HeadSHA:      "cd4973d9d14a08ffe6b641a89a68891d6aac8056",
				CreatedAt:    createdAt,
			}}, nil)
		},
	}
	generate := func(filter argoprojiov1alpha1.PullRequestGeneratorFilter) ([]map[string]any, error) {
		return gen.GenerateParams(&argoprojiov1alpha1.ApplicationSetGenerator{
			PullRequest: &argoprojiov1alpha1.PullRequestGenerator{
				Filters: []argoprojiov1alpha1.PullRequestGeneratorFilter{filter},
			},
		}, &argoprojiov1alpha1.ApplicationSet{}, nil)
	}

	t.Run("createdWithin matches and updated_at is the zero time", func(t *testing.T) {
		got, err := generate(argoprojiov1alpha1.PullRequestGeneratorFilter{CreatedWithin: new("24h")})
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, "7", got[0]["number"])
		assert.Equal(t, createdAt.Format(time.RFC3339), got[0]["created_at"])
		assert.Equal(t, "0001-01-01T00:00:00Z", got[0]["updated_at"])
	})

	t.Run("updatedWithin matches nothing", func(t *testing.T) {
		got, err := generate(argoprojiov1alpha1.PullRequestGeneratorFilter{UpdatedWithin: new("24h")})
		require.NoError(t, err)
		assert.Empty(t, got)
	})
}

func TestPullRequestGenerateParamsAzureDevOpsUpdatedWithin(t *testing.T) {
	cases := []struct {
		name         string
		generator    argoprojiov1alpha1.PullRequestGenerator
		expectedErr  error
		expectedPRs  int
		providerUsed bool
	}{
		{
			name: "Azure DevOps with updatedWithin returns an error",
			generator: argoprojiov1alpha1.PullRequestGenerator{
				AzureDevOps: &argoprojiov1alpha1.PullRequestGeneratorAzureDevOps{Organization: "org", Project: "project", Repo: "repo"},
				Filters: []argoprojiov1alpha1.PullRequestGeneratorFilter{
					{BranchMatch: new("feature-.*")},
					{UpdatedWithin: new("24h")},
				},
			},
			expectedErr: ErrAzureDevOpsUpdatedWithin,
		},
		{
			name: "Azure DevOps with createdWithin works",
			generator: argoprojiov1alpha1.PullRequestGenerator{
				AzureDevOps: &argoprojiov1alpha1.PullRequestGeneratorAzureDevOps{Organization: "org", Project: "project", Repo: "repo"},
				Filters:     []argoprojiov1alpha1.PullRequestGeneratorFilter{{CreatedWithin: new("24h")}},
			},
			expectedPRs:  1,
			providerUsed: true,
		},
		{
			name: "other providers with updatedWithin work",
			generator: argoprojiov1alpha1.PullRequestGenerator{
				Github:  &argoprojiov1alpha1.PullRequestGeneratorGithub{Owner: "owner", Repo: "repo"},
				Filters: []argoprojiov1alpha1.PullRequestGeneratorFilter{{UpdatedWithin: new("24h")}},
			},
			expectedPRs:  1,
			providerUsed: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			recent := time.Now().Add(-time.Hour).UTC()
			providerUsed := false
			gen := PullRequestGenerator{
				selectServiceProviderFunc: func(ctx context.Context, _ *argoprojiov1alpha1.PullRequestGenerator, _ *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
					providerUsed = true
					return pullrequest.NewFakeService(ctx, []*pullrequest.PullRequest{{
						Number:       3,
						Branch:       "feature-x",
						TargetBranch: "main",
						HeadSHA:      "cd4973d9d14a08ffe6b641a89a68891d6aac8056",
						CreatedAt:    recent,
						UpdatedAt:    recent,
					}}, nil)
				},
			}

			got, err := gen.GenerateParams(&argoprojiov1alpha1.ApplicationSetGenerator{PullRequest: &c.generator}, &argoprojiov1alpha1.ApplicationSet{}, nil)
			if c.expectedErr != nil {
				require.ErrorIs(t, err, c.expectedErr)
			} else {
				require.NoError(t, err)
			}
			assert.Len(t, got, c.expectedPRs)
			assert.Equal(t, c.providerUsed, providerUsed)
		})
	}
}

// branch_slug used to read gosimple/slug globals that the slugify template function also set.
func TestPullRequestBranchSlugIgnoresSlugifyTemplateOptions(t *testing.T) {
	utils.SlugifyName(10, false, "x")

	branch := "feat/areally+long_pull_request_name_to_test_argo_slugification_and_branch_name_shortening_feature"
	gen := PullRequestGenerator{
		selectServiceProviderFunc: func(context.Context, *argoprojiov1alpha1.PullRequestGenerator, *argoprojiov1alpha1.ApplicationSet) (pullrequest.PullRequestService, error) {
			return pullrequest.NewFakeService(t.Context(), []*pullrequest.PullRequest{{
				Number:       1,
				Branch:       branch,
				TargetBranch: "master",
				HeadSHA:      "9b34ff5bd418e57d58891eb0aa0728043ca1e8be",
			}}, nil)
		},
	}
	got, err := gen.GenerateParams(&argoprojiov1alpha1.ApplicationSetGenerator{PullRequest: &argoprojiov1alpha1.PullRequestGenerator{}}, &argoprojiov1alpha1.ApplicationSet{}, nil)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "feat-areally-long-pull-request-name-to-test-argo", got[0]["branch_slug"])
}

func TestAllowedSCMProviderPullRequest(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		providerConfig *argoprojiov1alpha1.PullRequestGenerator
	}{
		{
			name: "Error Github",
			providerConfig: &argoprojiov1alpha1.PullRequestGenerator{
				Github: &argoprojiov1alpha1.PullRequestGeneratorGithub{
					API: "https://myservice.mynamespace.svc.cluster.local",
				},
			},
		},
		{
			name: "Error Gitlab",
			providerConfig: &argoprojiov1alpha1.PullRequestGenerator{
				GitLab: &argoprojiov1alpha1.PullRequestGeneratorGitLab{
					API: "https://myservice.mynamespace.svc.cluster.local",
				},
			},
		},
		{
			name: "Error Gitea",
			providerConfig: &argoprojiov1alpha1.PullRequestGenerator{
				Gitea: &argoprojiov1alpha1.PullRequestGeneratorGitea{
					API: "https://myservice.mynamespace.svc.cluster.local",
				},
			},
		},
		{
			name: "Error Bitbucket",
			providerConfig: &argoprojiov1alpha1.PullRequestGenerator{
				BitbucketServer: &argoprojiov1alpha1.PullRequestGeneratorBitbucketServer{
					API: "https://myservice.mynamespace.svc.cluster.local",
				},
			},
		},
		{
			// https://github.com/argoproj/argo-cd/security/advisories/GHSA-8f76-vwjj-hxgq
			name: "Error Bitbucket Cloud",
			providerConfig: &argoprojiov1alpha1.PullRequestGenerator{
				Bitbucket: &argoprojiov1alpha1.PullRequestGeneratorBitbucket{
					API: "https://myservice.mynamespace.svc.cluster.local",
				},
			},
		},
		{
			// https://github.com/argoproj/argo-cd/security/advisories/GHSA-8f76-vwjj-hxgq
			name: "Error AzureDevOps",
			providerConfig: &argoprojiov1alpha1.PullRequestGenerator{
				AzureDevOps: &argoprojiov1alpha1.PullRequestGeneratorAzureDevOps{
					API: "https://myservice.mynamespace.svc.cluster.local",
				},
			},
		},
	}

	for _, testCase := range cases {
		testCaseCopy := testCase

		t.Run(testCaseCopy.name, func(t *testing.T) {
			t.Parallel()

			pullRequestGenerator := NewPullRequestGenerator(nil, NewSCMConfig("", []string{
				"github.myorg.com",
				"gitlab.myorg.com",
				"gitea.myorg.com",
				"bitbucket.myorg.com",
				"azuredevops.myorg.com",
			}, true, true, nil, true))

			applicationSetInfo := argoprojiov1alpha1.ApplicationSet{
				Name: "set",
				Spec: argoprojiov1alpha1.ApplicationSetSpec{
					Generators: []argoprojiov1alpha1.ApplicationSetGenerator{{
						PullRequest: testCaseCopy.providerConfig,
					}},
				},
			}

			_, err := pullRequestGenerator.GenerateParams(&applicationSetInfo.Spec.Generators[0], &applicationSetInfo, nil)

			require.Error(t, err, "Must return an error")
			var expectedError ErrDisallowedSCMProvider
			assert.ErrorAs(t, err, &expectedError)
		})
	}
}

func TestSCMProviderDisabled_PRGenerator(t *testing.T) {
	generator := NewPullRequestGenerator(nil, NewSCMConfig("", []string{}, false, true, nil, true))

	applicationSetInfo := argoprojiov1alpha1.ApplicationSet{
		Name: "set",
		Spec: argoprojiov1alpha1.ApplicationSetSpec{
			Generators: []argoprojiov1alpha1.ApplicationSetGenerator{{
				PullRequest: &argoprojiov1alpha1.PullRequestGenerator{
					Github: &argoprojiov1alpha1.PullRequestGeneratorGithub{
						API: "https://myservice.mynamespace.svc.cluster.local",
					},
				},
			}},
		},
	}

	_, err := generator.GenerateParams(&applicationSetInfo.Spec.Generators[0], &applicationSetInfo, nil)
	assert.ErrorIs(t, err, ErrSCMProvidersDisabled)
}
