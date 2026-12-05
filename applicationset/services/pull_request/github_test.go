package pull_request

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-github/v69/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContainLabels(t *testing.T) {
	t.Parallel()
	cases := []struct {
		Name       string
		Labels     []string
		PullLabels []*github.Label
		Expect     bool
	}{
		{
			Name:   "Match labels",
			Labels: []string{"label1", "label2"},
			PullLabels: []*github.Label{
				{Name: new("label1")},
				{Name: new("label2")},
				{Name: new("label3")},
			},
			Expect: true,
		},
		{
			Name:   "Not match labels",
			Labels: []string{"label1", "label4"},
			PullLabels: []*github.Label{
				{Name: new("label1")},
				{Name: new("label2")},
				{Name: new("label3")},
			},
			Expect: false,
		},
		{
			Name:   "No specify",
			Labels: []string{},
			PullLabels: []*github.Label{
				{Name: new("label1")},
				{Name: new("label2")},
				{Name: new("label3")},
			},
			Expect: true,
		},
	}

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			got := containLabels(c.Labels, c.PullLabels)
			require.Equal(t, got, c.Expect)
		})
	}
}

func TestGetGitHubPRLabelNames(t *testing.T) {
	t.Parallel()
	Tests := []struct {
		Name           string
		PullLabels     []*github.Label
		ExpectedResult []string
	}{
		{
			Name: "PR has labels",
			PullLabels: []*github.Label{
				{Name: new("label1")},
				{Name: new("label2")},
				{Name: new("label3")},
			},
			ExpectedResult: []string{"label1", "label2", "label3"},
		},
		{
			Name:           "PR does not have labels",
			PullLabels:     []*github.Label{},
			ExpectedResult: nil,
		},
	}
	for _, test := range Tests {
		t.Run(test.Name, func(t *testing.T) {
			t.Parallel()
			labels := getGithubPRLabelNames(test.PullLabels)
			require.Equal(t, test.ExpectedResult, labels)
		})
	}
}

func TestGitHubListFiltersLabels(t *testing.T) {
	t.Parallel()
	cases := []struct {
		Name           string
		Labels         []string
		ExcludedLabels []string
		ExpectedPRs    []int64
	}{
		{
			Name:           "No filters returns all PRs",
			Labels:         []string{},
			ExcludedLabels: []string{},
			ExpectedPRs:    []int64{1, 2, 3},
		},
		{
			Name:           "Filter by required label",
			Labels:         []string{"ready"},
			ExcludedLabels: []string{},
			ExpectedPRs:    []int64{1, 2}, // PR 3 doesn't have "ready"
		},
		{
			Name:           "Exclude by label",
			Labels:         []string{},
			ExcludedLabels: []string{"stale"},
			ExpectedPRs:    []int64{1, 3}, // PR 2 has "stale"
		},
		{
			Name:           "Both include and exclude",
			Labels:         []string{"ready"},
			ExcludedLabels: []string{"stale"},
			ExpectedPRs:    []int64{1}, // PR 1 has "ready" but not "stale"
		},
	}

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			server := httptest.NewServer(mux)
			defer server.Close()

			path := "/api/v3/repos/myorg/myrepo/pulls"
			mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
				// Return 3 PRs with different labels:
				// PR 1: ready
				// PR 2: ready, stale
				// PR 3: wip
				response := `[
					{"number": 1, "title": "PR 1", "head": {"ref": "branch1", "sha": "abc123"}, "base": {"ref": "main"}, "labels": [{"name": "ready"}], "user": {"login": "user1"}},
					{"number": 2, "title": "PR 2", "head": {"ref": "branch2", "sha": "def456"}, "base": {"ref": "main"}, "labels": [{"name": "ready"}, {"name": "stale"}], "user": {"login": "user2"}},
					{"number": 3, "title": "PR 3", "head": {"ref": "branch3", "sha": "ghi789"}, "base": {"ref": "main"}, "labels": [{"name": "wip"}], "user": {"login": "user3"}}
				]`
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(response))
			})

			svc, err := NewGithubService("", server.URL, "myorg", "myrepo", c.Labels, c.ExcludedLabels, nil)
			require.NoError(t, err)

			prs, err := svc.List(t.Context())
			require.NoError(t, err)

			var gotPRNumbers []int64
			for _, pr := range prs {
				gotPRNumbers = append(gotPRNumbers, pr.Number)
			}

			assert.Equal(t, c.ExpectedPRs, gotPRNumbers)
		})
	}
}

func TestGitHubListReturnsRepositoryNotFoundError(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	defer server.Close()

	path := "/api/v3/repos/nonexistent/nonexistent/pulls"

	mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
		// Return 404 status to simulate repository not found
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message": "404 Project Not Found"}`))
	})

	svc, err := NewGithubService("", server.URL, "nonexistent", "nonexistent", []string{}, []string{}, nil)
	require.NoError(t, err)

	prs, err := svc.List(t.Context())

	// Should return empty pull requests list
	assert.Empty(t, prs)

	// Should return RepositoryNotFoundError
	require.Error(t, err)
	assert.True(t, IsRepositoryNotFoundError(err), "Expected RepositoryNotFoundError but got: %v", err)
}

// fakeGitHubPulls serves a mutable list of open pull requests the way the GitHub REST API does: offset-based pages
// computed from the list as it is at the time of each request, with no snapshot shared between requests.
type fakeGitHubPulls struct {
	mu sync.Mutex
	// open holds the numbers of the open pull requests, oldest first.
	open     []int64
	requests int
	// positionCheckStatus, when set, makes every request for a single pull request (per_page=1) fail with this status.
	positionCheckStatus int
	// emptyPagesWithNext makes every page request return no pull requests together with a link to a next page.
	emptyPagesWithNext bool
	// afterRequest, when set, runs after each response has been computed, while the lock is still held. It lets a
	// test change the list of open pull requests between two requests of the same listing.
	afterRequest func(f *fakeGitHubPulls, page, perPage int)
}

// newFakeGitHubPulls returns a fake with open pull requests numbered 1..count, where #1 is the oldest.
func newFakeGitHubPulls(count int) *fakeGitHubPulls {
	f := &fakeGitHubPulls{}
	for number := 1; number <= count; number++ {
		f.open = append(f.open, int64(number))
	}
	return f
}

func (f *fakeGitHubPulls) closePullRequest(number int64) {
	f.open = slices.DeleteFunc(f.open, func(n int64) bool { return n == number })
}

// openPullRequest opens or reopens a pull request. It takes the position its number gives it among the open ones.
func (f *fakeGitHubPulls) openPullRequest(number int64) {
	f.open = append(f.open, number)
	slices.Sort(f.open)
}

func (f *fakeGitHubPulls) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++

	query := r.URL.Query()
	page, _ := strconv.Atoi(query.Get("page"))
	if page == 0 {
		page = 1
	}
	perPage, _ := strconv.Atoi(query.Get("per_page"))
	if perPage == 0 {
		perPage = 30
	}

	if f.positionCheckStatus != 0 && perPage == 1 {
		w.WriteHeader(f.positionCheckStatus)
		_, _ = w.Write([]byte(`{"message": "` + http.StatusText(f.positionCheckStatus) + `"}`))
		return
	}

	if f.emptyPagesWithNext {
		next := r.URL.Query()
		next.Set("page", strconv.Itoa(page+1))
		w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?%s>; rel="next"`, r.Host, r.URL.Path, next.Encode()))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
		return
	}

	// Like GitHub, serve the newest pull request first unless the request asks for the oldest first.
	ordered := slices.Clone(f.open)
	if query.Get("direction") != "asc" {
		slices.Reverse(ordered)
	}

	start := min((page-1)*perPage, len(ordered))
	end := min(start+perPage, len(ordered))
	pulls := []map[string]any{}
	for _, number := range ordered[start:end] {
		pulls = append(pulls, map[string]any{
			"number": number,
			"title":  fmt.Sprintf("PR %d", number),
			"head":   map[string]any{"ref": fmt.Sprintf("branch-%d", number), "sha": fmt.Sprintf("sha-%d", number)},
			"base":   map[string]any{"ref": "main"},
			"labels": []map[string]any{},
			"user":   map[string]any{"login": "user"},
		})
	}

	if end < len(ordered) {
		next := r.URL.Query()
		next.Set("page", strconv.Itoa(page+1))
		next.Set("per_page", strconv.Itoa(perPage))
		w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?%s>; rel="next"`, r.Host, r.URL.Path, next.Encode()))
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(pulls)

	if f.afterRequest != nil {
		f.afterRequest(f, page, perPage)
	}
}

func listGitHubPullRequestNumbers(t *testing.T, fake *fakeGitHubPulls) ([]int64, error) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/api/v3/repos/myorg/myrepo/pulls", fake)
	server := httptest.NewServer(mux)
	defer server.Close()

	svc, err := NewGithubService("", server.URL, "myorg", "myrepo", []string{}, []string{}, nil)
	require.NoError(t, err)

	prs, err := svc.List(t.Context())
	numbers := []int64{}
	for _, pr := range prs {
		numbers = append(numbers, pr.Number)
	}
	return numbers, err
}

func TestGitHubListPullRequestClosedDuringPagination(t *testing.T) {
	t.Parallel()
	// 101 open pull requests, read oldest first: #101 is the only one on the second page.
	fake := newFakeGitHubPulls(101)
	closed := false
	fake.afterRequest = func(f *fakeGitHubPulls, page, perPage int) {
		// An unrelated pull request is closed right after the first page has been read. Every later pull request
		// moves up one position, so #101 moves onto the first page, which has already been read.
		if !closed && page == 1 && perPage == 100 {
			closed = true
			f.closePullRequest(1)
		}
	}

	numbers, err := listGitHubPullRequestNumbers(t, fake)
	require.NoError(t, err)

	assert.Contains(t, numbers, int64(101), "a pull request that is still open must not be dropped from the listing")
	assert.NotContains(t, numbers, int64(1))
	assert.Len(t, numbers, 100)
}

func TestGitHubListPullRequestOpenedDuringPagination(t *testing.T) {
	t.Parallel()
	fake := newFakeGitHubPulls(101)
	opened := false
	fake.afterRequest = func(f *fakeGitHubPulls, page, perPage int) {
		// A pull request is opened right after the first page has been read. It is the newest, so it is added after
		// the last position and moves no other pull request.
		if !opened && page == 1 && perPage == 100 {
			opened = true
			f.openPullRequest(102)
		}
	}

	numbers, err := listGitHubPullRequestNumbers(t, fake)
	require.NoError(t, err)

	assert.Len(t, numbers, 102)
	assert.Equal(t, 3, fake.requests, "a pull request opened during the listing must not cause the list to be read again")
}

func TestGitHubListPullRequestReopenedDuringPagination(t *testing.T) {
	t.Parallel()
	// Pull requests #2..#102 are open and #1 is closed: #102 is the only one on the second page.
	fake := newFakeGitHubPulls(102)
	fake.closePullRequest(1)
	reopened := false
	fake.afterRequest = func(f *fakeGitHubPulls, page, perPage int) {
		// #1 is reopened right after the first page has been read. Every other pull request moves down one position,
		// so the last one of the first page is served again as the first one of the second page.
		if !reopened && page == 1 && perPage == 100 {
			reopened = true
			f.openPullRequest(1)
		}
	}

	numbers, err := listGitHubPullRequestNumbers(t, fake)
	require.NoError(t, err)

	assert.Len(t, numbers, 102)
	assert.Len(t, slices.Compact(slices.Sorted(slices.Values(numbers))), 102, "no pull request may be listed twice")
}

func TestGitHubListFailsWhenPaginationNeverSettles(t *testing.T) {
	t.Parallel()
	fake := newFakeGitHubPulls(150)
	fake.afterRequest = func(f *fakeGitHubPulls, page, perPage int) {
		// The oldest pull request is closed after every read of the first page, so no listing is ever consistent.
		if page == 1 && perPage == 100 {
			f.closePullRequest(f.open[0])
		}
	}

	numbers, err := listGitHubPullRequestNumbers(t, fake)

	// An error makes the ApplicationSet controller keep the Applications it has, where a short list would make it
	// delete the Applications of the pull requests that are missing.
	require.Error(t, err)
	assert.Empty(t, numbers)
}

func TestGitHubListFailsOnEmptyPageWithNextPage(t *testing.T) {
	t.Parallel()
	// An empty page that is followed by another one has no last pull request to check the next page against.
	fake := newFakeGitHubPulls(0)
	fake.emptyPagesWithNext = true

	numbers, err := listGitHubPullRequestNumbers(t, fake)

	// List reads the list again and gives up with an error. It neither panics nor follows the next links forever.
	require.Error(t, err)
	assert.Empty(t, numbers)
	assert.Equal(t, githubListMaxAttempts, fake.requests, "each attempt must stop at the empty page")
}

func TestGitHubListFailsWhenPositionCheckFails(t *testing.T) {
	t.Parallel()
	fake := newFakeGitHubPulls(101)
	fake.positionCheckStatus = http.StatusInternalServerError

	numbers, err := listGitHubPullRequestNumbers(t, fake)

	// The pages were read, but the list cannot be verified. Returning them anyway could drop an open pull request.
	require.Error(t, err)
	assert.False(t, IsRepositoryNotFoundError(err))
	assert.Empty(t, numbers)
}

func TestGitHubListReturnsRepositoryNotFoundErrorFromPositionCheck(t *testing.T) {
	t.Parallel()
	// The repository is removed after its pages have been read, so only the position check gets a 404.
	fake := newFakeGitHubPulls(101)
	fake.positionCheckStatus = http.StatusNotFound

	numbers, err := listGitHubPullRequestNumbers(t, fake)

	// The caller needs the same error as for a page request to apply continueOnRepoNotFoundError.
	require.Error(t, err)
	assert.True(t, IsRepositoryNotFoundError(err), "Expected RepositoryNotFoundError but got: %v", err)
	assert.Empty(t, numbers)
}

func TestGitHubListPaginationRequestCount(t *testing.T) {
	t.Parallel()
	cases := []struct {
		Name             string
		PullRequests     int
		ExpectedRequests int
	}{
		{Name: "a single page needs no extra request", PullRequests: 100, ExpectedRequests: 1},
		{Name: "two pages need one extra request", PullRequests: 101, ExpectedRequests: 3},
		{Name: "three pages need two extra requests", PullRequests: 250, ExpectedRequests: 5},
	}

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeGitHubPulls(c.PullRequests)

			numbers, err := listGitHubPullRequestNumbers(t, fake)
			require.NoError(t, err)

			assert.Len(t, numbers, c.PullRequests)
			assert.Equal(t, c.ExpectedRequests, fake.requests)
		})
	}
}

type mockRoundTripper struct {
	lastRequest *http.Request
}

func (m *mockRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	m.lastRequest = req
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`[]`)),
		Header:     make(http.Header),
		Request:    req,
	}, nil
}

// The token must be sent with or without an enterprise URL (#21292 dropped it when a URL was set).
func TestNewGithubService(t *testing.T) {
	// NewGithubService falls back to GITHUB_TOKEN when no token is given.
	t.Setenv("GITHUB_TOKEN", "")

	tests := []struct {
		name         string
		token        string
		url          string
		expectedHost string
	}{
		{"No token, no URL", "", "", "api.github.com"},
		{"Token, no URL", "dummy-token", "", "api.github.com"},
		{"No token, URL", "", "https://github.example.com", "github.example.com"},
		{"Token and URL", "dummy-token", "https://github.example.com", "github.example.com"},
	}

	owner := "test-owner"
	repo := "test-repo"
	labels := []string{"test-label-1", "test-label-2"}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mockTransport := &mockRoundTripper{}
			httpClient := &http.Client{Transport: mockTransport}

			service, err := NewGithubService(tt.token, tt.url, owner, repo, labels, nil, httpClient)
			require.NoError(t, err)

			gs, ok := service.(*GithubService)
			require.True(t, ok)
			assert.Equal(t, owner, gs.owner)
			assert.Equal(t, repo, gs.repo)
			assert.Equal(t, labels, gs.labels)

			_, err = gs.List(t.Context())
			require.NoError(t, err)

			require.NotNil(t, mockTransport.lastRequest)
			assert.Equal(t, tt.expectedHost, mockTransport.lastRequest.URL.Host)
			if tt.token != "" {
				assert.Equal(t, "Bearer "+tt.token, mockTransport.lastRequest.Header.Get("Authorization"))
			} else {
				assert.Empty(t, mockTransport.lastRequest.Header.Get("Authorization"))
			}
		})
	}
}
