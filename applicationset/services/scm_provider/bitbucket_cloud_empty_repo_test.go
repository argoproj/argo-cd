package scm_provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// https://github.com/argoproj/argo-cd/issues/9845
//
// An empty Bitbucket Cloud repository has no main branch, so ListRepos hands back a Repository whose
// Branch is "". In single-branch mode GetBranches then asked the API for a branch with no name, which
// 404s and failed the whole generator run because of one empty repository.
func TestBitbucketCloudGetBranchesEmptyRepository(t *testing.T) {
	t.Run("single-branch mode makes no request for a repository with no main branch", func(t *testing.T) {
		server, requests := bitbucketCloudBranchServer(t, func(_ *http.Request) string {
			return "" // the handler turns this into a 500; the fix must never reach it
		})
		defer server.Close()

		repos, err := bitbucketCloudGetBranches(t, bitbucketCloudProvider(t, server.URL, false))
		require.NoError(t, err)
		assert.Empty(t, repos)
		assert.Empty(t, requests())
	})

	t.Run("all-branches mode returns nothing for a repository with no branches", func(t *testing.T) {
		server, requests := bitbucketCloudBranchServer(t, func(_ *http.Request) string {
			return bitbucketCloudBranchesPage(1, "")
		})
		defer server.Close()

		repos, err := bitbucketCloudGetBranches(t, bitbucketCloudProvider(t, server.URL, true))
		require.NoError(t, err)
		assert.Empty(t, repos)
		assert.Len(t, requests(), 1)
	})
}

func bitbucketCloudRepoJSON(slug, mainBranch string) string {
	main := ""
	if mainBranch != "" {
		main = fmt.Sprintf(`"mainbranch": {"type": "branch", "name": %q},`, mainBranch)
	}
	return fmt.Sprintf(`{
		"slug": %q,
		"uuid": "{%s-uuid}",
		"type": "repository",
		%s
		"links": {"clone": [
			{"href": "https://test-owner@bitbucket.org/test-owner/%s.git", "name": "https"},
			{"href": "git@bitbucket.org:test-owner/%s.git", "name": "ssh"}
		]}
	}`, slug, slug, main, slug, slug)
}

// One empty repository in the workspace must not stop the generator from producing branches for the
// other repositories.
func TestBitbucketCloudListReposSkipsEmptyRepository(t *testing.T) {
	var mu sync.Mutex
	var paths []string

	server := httptest.NewServer(http.HandlerFunc(func(res http.ResponseWriter, req *http.Request) {
		mu.Lock()
		paths = append(paths, req.URL.Path)
		mu.Unlock()

		switch req.URL.Path {
		case "/repositories/test-owner":
			res.WriteHeader(http.StatusOK)
			_, err := res.Write([]byte(fmt.Sprintf(`{"pagelen": 10, "page": 1, "size": 2, "values": [%s, %s]}`,
				bitbucketCloudRepoJSON("goodrepo", "main"),
				bitbucketCloudRepoJSON("emptyrepo", ""))))
			assert.NoError(t, err)
		case "/repositories/test-owner/goodrepo/refs/branches/main":
			res.WriteHeader(http.StatusOK)
			_, err := res.Write([]byte(`{"name": "main", "type": "branch",
				"target": {"hash": "dc1edb6c7d650d8ba67719ddf7b662ad8f8fb798"}}`))
			assert.NoError(t, err)
		default:
			// Includes /repositories/test-owner/emptyrepo/refs/branches/, which is what the bug requested.
			res.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	provider := bitbucketCloudProvider(t, server.URL, false)
	repos, err := ListRepos(t.Context(), provider, nil, "https")
	require.NoError(t, err)

	got := make([]string, 0, len(repos))
	for _, r := range repos {
		got = append(got, r.Repository+"/"+r.Branch)
	}
	assert.Equal(t, []string{"goodrepo/main"}, got)

	mu.Lock()
	defer mu.Unlock()
	for _, p := range paths {
		assert.False(t, strings.Contains(p, "emptyrepo/refs/branches"), "unexpected branch lookup for the empty repository: %s", p)
	}
}
