package git

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/test/fixture/log"
	"github.com/argoproj/argo-cd/v3/test/fixture/path"
	"github.com/argoproj/argo-cd/v3/test/fixture/test"
	"github.com/argoproj/argo-cd/v3/util/proxy"
)

func setupGitEnv(t *testing.T) {
	t.Helper()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(cwd, "testdata", "gitconfig"))
}

func TestIsCommitSHA(t *testing.T) {
	t.Parallel()
	assert.True(t, IsCommitSHA("9d921f65f3c5373b682e2eb4b37afba6592e8f8b"))
	assert.True(t, IsCommitSHA("9D921F65F3C5373B682E2EB4B37AFBA6592E8F8B"))
	assert.False(t, IsCommitSHA("gd921f65f3c5373b682e2eb4b37afba6592e8f8b"))
	assert.False(t, IsCommitSHA("master"))
	assert.False(t, IsCommitSHA("HEAD"))
	assert.False(t, IsCommitSHA("9d921f6")) // only consider 40 characters hex strings as a commit-sha
	assert.True(t, IsTruncatedCommitSHA("9d921f6"))
	assert.False(t, IsTruncatedCommitSHA("9d921f")) // we only consider 7+ characters
	assert.False(t, IsTruncatedCommitSHA("branch-name"))
}

func TestEnsurePrefix(t *testing.T) {
	t.Parallel()
	data := [][]string{
		{"world", "hello", "helloworld"},
		{"helloworld", "hello", "helloworld"},
		{"example.com", "https://", "https://example.com"},
		{"https://example.com", "https://", "https://example.com"},
		{"cd", "argo", "argocd"},
		{"argocd", "argo", "argocd"},
		{"", "argocd", "argocd"},
		{"argocd", "", "argocd"},
	}
	for _, table := range data {
		result := ensurePrefix(table[0], table[1])
		assert.Equal(t, table[2], result)
	}
}

func TestIsSSHURL(t *testing.T) {
	t.Parallel()
	data := map[string]bool{
		"git://github.com/argoproj/test.git":     false,
		"git@GITHUB.com:argoproj/test.git":       true,
		"git@github.com:test":                    true,
		"git@github.com:test.git":                true,
		"https://github.com/argoproj/test":       false,
		"https://github.com/argoproj/test.git":   false,
		"ssh://git@GITHUB.com:argoproj/test":     true,
		"ssh://git@GITHUB.com:argoproj/test.git": true,
		"ssh://git@github.com:test.git":          true,
	}
	for k, v := range data {
		isSSH, _ := IsSSHURL(k)
		assert.Equal(t, v, isSSH)
	}
}

func TestIsSSHURLUserName(t *testing.T) {
	t.Parallel()
	isSSH, user := IsSSHURL("ssh://john@john-server.org:29418/project")
	assert.True(t, isSSH)
	assert.Equal(t, "john", user)

	isSSH, user = IsSSHURL("john@john-server.org:29418/project")
	assert.True(t, isSSH)
	assert.Equal(t, "john", user)

	isSSH, user = IsSSHURL("john@doe.org@john-server.org:29418/project")
	assert.True(t, isSSH)
	assert.Equal(t, "john@doe.org", user)

	isSSH, user = IsSSHURL("ssh://john@doe.org@john-server.org:29418/project")
	assert.True(t, isSSH)
	assert.Equal(t, "john@doe.org", user)

	isSSH, user = IsSSHURL("john@doe.org@john-server.org:project")
	assert.True(t, isSSH)
	assert.Equal(t, "john@doe.org", user)

	isSSH, user = IsSSHURL("john@doe.org@john-server.org:29418/project")
	assert.True(t, isSSH)
	assert.Equal(t, "john@doe.org", user)
}

func TestSSHHostWithPort(t *testing.T) {
	t.Parallel()
	data := map[string]string{
		"git@github.com:argoproj/test.git":            "github.com:22",
		"ssh://git@github.com/argoproj/test.git":      "github.com:22",
		"ssh://git@github.com:2222/argoproj/test.git": "github.com:2222",
		"ssh://john@john-server.org:29418/project":    "john-server.org:29418",
		"https://github.com/argoproj/test":            "",
		"":                                            "",
	}
	for repoURL, want := range data {
		assert.Equal(t, want, SSHHostWithPort(repoURL), "input: %q", repoURL)
	}
}

func TestSameURL(t *testing.T) {
	t.Parallel()
	data := map[string]string{
		"git@GITHUB.com:argoproj/test":                     "git@github.com:argoproj/test.git",
		"git@GITHUB.com:argoproj/test.git":                 "git@github.com:argoproj/test.git",
		"git@GITHUB.com:test":                              "git@github.com:test.git",
		"git@GITHUB.com:test.git":                          "git@github.com:test.git",
		"https://GITHUB.com/argoproj/test":                 "https://github.com/argoproj/test.git",
		"https://GITHUB.com/argoproj/test.git":             "https://github.com/argoproj/test.git",
		"https://github.com/FOO":                           "https://github.com/foo",
		"https://github.com/TEST":                          "https://github.com/TEST.git",
		"https://github.com/TEST.git":                      "https://github.com/TEST.git",
		"https://github.com:4443/TEST":                     "https://github.com:4443/TEST.git",
		"https://github.com:4443/TEST.git":                 "https://github.com:4443/TEST",
		"ssh://git@GITHUB.com/argoproj/test":               "git@github.com:argoproj/test.git",
		"ssh://git@GITHUB.com/argoproj/test.git":           "git@github.com:argoproj/test.git",
		"ssh://git@GITHUB.com/test.git":                    "git@github.com:test.git",
		"ssh://git@github.com/test":                        "git@github.com:test.git",
		" https://github.com/argoproj/test ":               "https://github.com/argoproj/test.git", //nolint:gocritic // This includes whitespaces for testing
		"\thttps://github.com/argoproj/test\n":             "https://github.com/argoproj/test.git",
		"https://1234.visualstudio.com/myproj/_git/myrepo": "https://1234.visualstudio.com/myproj/_git/myrepo",
		"https://dev.azure.com/1234/myproj/_git/myrepo":    "https://dev.azure.com/1234/myproj/_git/myrepo",
		"git.example.com:org/repo.git":                     "git.example.com:org/repo",
	}
	for k, v := range data {
		assert.True(t, SameURL(k, v))
	}
}

func TestNormalizeGitURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "ssh with port 22 and .git suffix",
			in:   "ssh://git@github.com:22/org/repo.git",
			want: "ssh://git@github.com:22/org/repo",
		},
		{
			name: "ssh with custom port 2222",
			in:   "ssh://git@github.com:2222/org/repo.git",
			want: "ssh://git@github.com:2222/org/repo",
		},
		{
			name: "ssh without port keeps normalized ssh-less form",
			in:   "ssh://git@github.com/org/repo.git",
			want: "git@github.com/org/repo",
		},
		{
			name: "scp-style ssh normalizes to same form as ssh without port",
			in:   "git@github.com:org/repo.git",
			want: "git@github.com/org/repo",
		},
		{
			name: "scp-style ssh with numeric path prefix",
			in:   "git@github.com:22/org/repo.git",
			want: "git@github.com/22/org/repo",
		},
		{
			name: "ssh with IPv6 host and port",
			in:   "ssh://git@[::1]:2222/org/repo.git",
			want: "ssh://git@[::1]:2222/org/repo",
		},
		{
			name: "ssh with IPv6 host without port",
			in:   "ssh://git@[::1]/org/repo.git",
			want: "ssh://git@[::1]/org/repo",
		},
		{
			name: "ssh with password in userinfo",
			in:   "ssh://user:pass@github.com/org/repo.git",
			want: "ssh://user:pass@github.com/org/repo",
		},
		{
			name: "ssh with colon in path",
			in:   "ssh://git@github.com/org:sub/repo.git",
			want: "git@github.com/org:sub/repo",
		},
		{
			name: "ssh with colon in query",
			in:   "git@github.com?x=a:b",
			want: "git@github.com?x=a:b",
		},
		{
			name: "ssh with authority-only host ending in .git retains scheme for idempotence",
			in:   "ssh://alias.git",
			want: "ssh://alias.git",
		},
		{
			name: "ssh with authority-only host ending in .git and query retains scheme",
			in:   "ssh://alias.git?x=1",
			want: "ssh://alias.git?x=1",
		},
		{
			name: "scp pattern with ? wildcard in hostname rewrites colon",
			in:   "git@git-?.example.com:org/**",
			want: "git@git-?.example.com/org/**",
		},
		{
			name: "repeated .git suffix",
			in:   "https://github.com/org/repo.git.git",
			want: "https://github.com/org/repo",
		},
		{
			name: ".git in query is preserved while path suffix is trimmed",
			in:   "https://github.com/org/repo.git?query=.git",
			want: "https://github.com/org/repo?query=.git",
		},
		{
			name: ".git in fragment is preserved while path suffix is trimmed",
			in:   "https://github.com/org/repo.git#frag.git",
			want: "https://github.com/org/repo#frag.git",
		},
		{
			name: "trailing slash after .git is preserved",
			in:   "https://github.com/org/repo.git/",
			want: "https://github.com/org/repo.git/",
		},
		{
			name: "encoded slash in path preserves %2f when trimming .git",
			in:   "https://github.com/org/a%2Fb.git",
			want: "https://github.com/org/a%2fb",
		},
		{
			name: "percent-encoded .git suffix is trimmed",
			in:   "https://github.com/org/repo%2egit",
			want: "https://github.com/org/repo",
		},
		{
			name: "mixed encoded path and repeated .git suffixes",
			in:   "https://github.com/org/a%2Fb%2Egit.git",
			want: "https://github.com/org/a%2fb",
		},
		{
			name: "non-ASCII UTF-8 path",
			in:   "https://github.com/org/café.git",
			want: "https://github.com/org/caf%c3%a9",
		},
		{
			name: "scp style without user trims .git suffix",
			in:   "git.example.com:org/repo.git",
			want: "git.example.com:org/repo",
		},
		{
			name: "scp style without user trims repeated .git and preserves query and fragment",
			in:   "git.example.com:org/repo.git.git?query=.git#frag.git",
			want: "git.example.com:org/repo?query=.git#frag.git",
		},
		{
			name: "scp style without user preserves trailing slash",
			in:   "git.example.com:org/repo.git/",
			want: "git.example.com:org/repo.git/",
		},
		{
			name: "invalid URL returns empty string",
			in:   "://invalid",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			normalized := NormalizeGitURL(tt.in)
			assert.Equal(t, tt.want, normalized)
			// Fixed-point idempotence: normalizing an already-normalized URL must not change it.
			assert.Equal(t, normalized, NormalizeGitURL(normalized), "NormalizeGitURL is not idempotent for %q", tt.in)
			if normalized != "" {
				assert.True(t, SameURL(tt.in, normalized), "SameURL(%q, %q) should be true", tt.in, normalized)
			}
		})
	}
}

func TestNormalizeGitURLForMatching(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "explicit SSH port strips scheme while preserving port separator",
			in:   "ssh://git@git.example.com:2222/org/repo.git",
			want: "git@git.example.com:2222/org/repo",
		},
		{
			name: "wildcard SSH host pattern normalizes consistently with explicit port URL",
			in:   "ssh://git@git.example.com*/**",
			want: "git@git.example.com*/**",
		},
		{
			name: "SCP numeric path keeps slash distinct from explicit port",
			in:   "git@git.example.com:2222/org/repo.git",
			want: "git@git.example.com/2222/org/repo",
		},
		{
			name: "IPv6 SSH URL strips scheme",
			in:   "ssh://git@[2001:db8::1]/org/repo.git",
			want: "git@[2001:db8::1]/org/repo",
		},
		{
			name: "SSH URL with userinfo password strips scheme",
			in:   "ssh://user:pass@git.example.com/org/repo.git",
			want: "user:pass@git.example.com/org/repo",
		},
		{
			name: "HTTPS URL retains scheme",
			in:   "https://github.com/org/repo.git",
			want: "https://github.com/org/repo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, NormalizeGitURLForMatching(tt.in))
		})
	}
}

func TestNormalizeGitURLPatternForMatching(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "HTTPS pattern with ? wildcard trims .git suffix",
			in:   "https://github.com/org/repo-?.git",
			want: "https://github.com/org/repo-?",
		},
		{
			name: "SCP pattern with ? in host and path rewrites colon and trims .git",
			in:   "git@git-?.example.com:org/repo-?.git",
			want: "git@git-?.example.com/org/repo-?",
		},
		{
			name: "SSH explicit port pattern with ? in host and path preserves port",
			in:   "ssh://git@git-?.example.com:2222/org/repo-?.git",
			want: "git@git-?.example.com:2222/org/repo-?",
		},
		{
			name: "userless SCP pattern with ? wildcard trims .git",
			in:   "git.example.com:org/repo-?.git",
			want: "git.example.com:org/repo-?",
		},
		{
			name: "percent-encoded path with ? wildcard trims .git consistently",
			in:   "https://github.com/org/a%2Fb-?.git",
			want: "https://github.com/org/a%2fb-?",
		},
		{
			name: "pattern containing default placeholder avoids collision",
			in:   "https://github.com/org/xqmark0z-?.git",
			want: "https://github.com/org/xqmark0z-?",
		},
		{
			name: "query-bearing HTTPS pattern trims .git before query",
			in:   "https://git.example.com/org/repo.git?ref=main",
			want: "https://git.example.com/org/repo?ref=main",
		},
		{
			name: "host ? wildcard combined with query trims .git before query",
			in:   "https://git-?.example.com/org/repo.git?ref=main",
			want: "https://git-?.example.com/org/repo?ref=main",
		},
		{
			name: "path ? wildcard combined with query trims .git before query",
			in:   "https://github.com/org/repo-?.git?ref=main",
			want: "https://github.com/org/repo-??ref=main",
		},
		{
			name: "query value containing ? wildcard trims path .git",
			in:   "https://git.example.com/org/repo.git?ref=v?",
			want: "https://git.example.com/org/repo?ref=v?",
		},
		{
			name: "path ? wildcard followed by = trims .git suffix",
			in:   "https://git.example.com/org/repo-?=prod.git",
			want: "https://git.example.com/org/repo-?=prod",
		},
		{
			name: "host character class after ? wildcard is still rejected",
			in:   "https://git-?[abc].example.com/**",
			want: "",
		},
		{
			name: "invalid percent-escape with ? wildcard returns empty string",
			in:   "https://github.com/%zz/repo-?.git",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, NormalizeGitURLPatternForMatching(tt.in))
		})
	}
}

func TestSanitizeRepoURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"no credentials", "https://github.com/argoproj/argo-cd.git", "https://github.com/argoproj/argo-cd.git"},
		{"strips user and password", "https://user:p@ss@github.com/argoproj/argo-cd.git", "https://github.com/argoproj/argo-cd.git"},
		{"strips token-only userinfo", "https://token@github.com/org/repo", "https://github.com/org/repo"},
		{"scp-style ssh left unchanged", "git@github.com:argoproj/argo-cd.git", "git@github.com:argoproj/argo-cd.git"},
		{"unparseable returned unchanged", "://not a url", "://not a url"},
		{"empty returned unchanged", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, SanitizeRepoURL(tt.in))
		})
	}
}

func TestCustomHTTPClient(t *testing.T) {
	proxy.UseTestingProxyCallback()

	certFile, err := filepath.Abs("../../test/fixture/certs/argocd-test-client.crt")
	require.NoError(t, err)
	assert.NotEmpty(t, certFile)

	keyFile, err := filepath.Abs("../../test/fixture/certs/argocd-test-client.key")
	require.NoError(t, err)
	assert.NotEmpty(t, keyFile)

	certData, err := os.ReadFile(certFile)
	require.NoError(t, err)
	assert.NotEmpty(t, string(certData))

	keyData, err := os.ReadFile(keyFile)
	require.NoError(t, err)
	assert.NotEmpty(t, string(keyData))

	// Get HTTPSCreds with client cert creds specified, and insecure connection
	creds := NewHTTPSCreds("test", "test", "", string(certData), string(keyData), false, &NoopCredsStore{}, false)
	client := GetRepoHTTPClient("https://localhost:9443/foo/bar", false, creds, "http://proxy:5000", "")
	assert.NotNil(t, client)
	assert.NotNil(t, client.Transport)
	if client.Transport != nil {
		transport := client.Transport.(*http.Transport)
		assert.NotNil(t, transport.TLSClientConfig)
		assert.True(t, transport.DisableKeepAlives)
		assert.False(t, transport.TLSClientConfig.InsecureSkipVerify)
		assert.NotNil(t, transport.TLSClientConfig.GetClientCertificate)
		assert.Nil(t, transport.TLSClientConfig.RootCAs)
		if transport.TLSClientConfig.GetClientCertificate != nil {
			cert, err := transport.TLSClientConfig.GetClientCertificate(nil)
			require.NoError(t, err)
			if err == nil {
				assert.NotNil(t, cert)
				assert.NotEmpty(t, cert.Certificate)
				assert.NotNil(t, cert.PrivateKey)
			}
		}
		proxy, err := transport.Proxy(nil)
		require.NoError(t, err)
		assert.NotNil(t, proxy) // nil would mean no proxy is used
		assert.Equal(t, "http://proxy:5000", proxy.String())
	}

	t.Setenv("http_proxy", "http://proxy-from-env:7878")

	// Get HTTPSCreds without client cert creds, but insecure connection
	creds = NewHTTPSCreds("test", "test", "", "", "", true, &NoopCredsStore{}, false)
	client = GetRepoHTTPClient("https://localhost:9443/foo/bar", true, creds, "", "")
	assert.NotNil(t, client)
	assert.NotNil(t, client.Transport)
	if client.Transport != nil {
		transport := client.Transport.(*http.Transport)
		assert.NotNil(t, transport.TLSClientConfig)
		assert.True(t, transport.DisableKeepAlives)
		assert.True(t, transport.TLSClientConfig.InsecureSkipVerify)
		assert.NotNil(t, transport.TLSClientConfig.GetClientCertificate)
		assert.Nil(t, transport.TLSClientConfig.RootCAs)
		if transport.TLSClientConfig.GetClientCertificate != nil {
			cert, err := transport.TLSClientConfig.GetClientCertificate(nil)
			require.NoError(t, err)
			if err == nil {
				assert.NotNil(t, cert)
				assert.Empty(t, cert.Certificate)
				assert.Nil(t, cert.PrivateKey)
			}
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://proxy-from-env:7878", http.NoBody)
		require.NoError(t, err)
		proxy, err := transport.Proxy(req)
		require.NoError(t, err)
		assert.Equal(t, "http://proxy-from-env:7878", proxy.String())
	}
	// GetRepoHTTPClient with root ca
	cert, err := os.ReadFile("../../test/fixture/certs/argocd-test-server.crt")
	require.NoError(t, err)
	temppath := t.TempDir()
	defer os.RemoveAll(temppath)
	err = os.WriteFile(filepath.Join(temppath, "127.0.0.1"), cert, 0o666)
	require.NoError(t, err)
	t.Setenv(common.EnvVarTLSDataPath, temppath)
	client = GetRepoHTTPClient("https://127.0.0.1", false, creds, "", "")
	assert.NotNil(t, client)
	assert.NotNil(t, client.Transport)
	if client.Transport != nil {
		transport := client.Transport.(*http.Transport)
		assert.NotNil(t, transport.TLSClientConfig)
		assert.True(t, transport.DisableKeepAlives)
		assert.False(t, transport.TLSClientConfig.InsecureSkipVerify)
		assert.NotNil(t, transport.TLSClientConfig.RootCAs)
	}
}

func TestLsRemote(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()

	// A local repository with the branch and tags the cases below resolve, so the
	// test does not depend on reaching github.com.
	repoDir := t.TempDir()
	require.NoError(t, runCmd(ctx, repoDir, "git", "init", "--initial-branch=master"))
	commit := func(message string) string {
		require.NoError(t, runCmd(ctx, repoDir, "git", "commit", "--allow-empty", "-m", message))
		out, err := outputCmd(ctx, repoDir, "git", "rev-parse", "HEAD")
		require.NoError(t, err)
		return strings.TrimSpace(string(out))
	}
	tags := map[string]string{}
	for _, tag := range []string{"release-0.8", "v0.8.0", "v0.8.1", "v0.8.2", "v2.9.0", "v2.10.3", "v2.10.4", "v2.11.0-rc1"} {
		tags[tag] = commit(tag)
		require.NoError(t, runCmd(ctx, repoDir, "git", "tag", tag))
	}
	head := commit("head")

	clnt, err := NewClientExt("file://"+repoDir, t.TempDir(), NopCreds{}, false, false, "", "")
	require.NoError(t, err)

	testCases := []struct {
		name           string
		revision       string
		expectedCommit string
	}{
		{
			name:           "should resolve symbolic link reference",
			revision:       "HEAD",
			expectedCommit: head,
		},
		{
			name:           "should resolve branch name",
			revision:       "master",
			expectedCommit: head,
		},
		{
			name:           "should resolve tag without semantic versioning",
			revision:       "release-0.8",
			expectedCommit: tags["release-0.8"],
		},
		{
			name:           "should resolve a pinned tag with semantic versioning",
			revision:       "v0.8.0",
			expectedCommit: tags["v0.8.0"],
		},
		{
			name:           "should resolve a range tag with semantic versioning",
			revision:       "v0.8.*", // it should resolve to v0.8.2
			expectedCommit: tags["v0.8.2"],
		},
		{
			name:           "should resolve a range tag with semantic versioning without the 'v' prefix",
			revision:       "0.8.*", // it should resolve to v0.8.2
			expectedCommit: tags["v0.8.2"],
		},
		{
			name:           "should resolve a conditional range tag with semantic versioning",
			revision:       ">=v2.9.0 <2.10.4", // it should resolve to v2.10.3
			expectedCommit: tags["v2.10.3"],
		},
		{
			name:           "should resolve a star range tag with semantic versioning",
			revision:       "*", // it should resolve to v2.10.4, skipping the pre-release
			expectedCommit: tags["v2.10.4"],
		},
		{
			name:           "should resolve a star range suffixed tag with semantic versioning",
			revision:       "*-0", // pre-releases included: it should resolve to v2.11.0-rc1
			expectedCommit: tags["v2.11.0-rc1"],
		},
		{
			name:           "should resolve commit sha",
			revision:       tags["v0.8.1"],
			expectedCommit: tags["v0.8.1"],
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			commitSHA, err := clnt.LsRemote(tc.revision)
			require.NoError(t, err)
			assert.True(t, IsCommitSHA(commitSHA))
			assert.Equal(t, tc.expectedCommit, commitSHA)
		})
	}

	// We do not resolve truncated git hashes and return the commit as-is if it appears to be a commit
	t.Run("truncated commit", func(t *testing.T) {
		commitSHA, err := clnt.LsRemote(head[:7])
		require.NoError(t, err)
		assert.False(t, IsCommitSHA(commitSHA))
		assert.True(t, IsTruncatedCommitSHA(commitSHA))
	})

	t.Run("unresolvable revisions", func(t *testing.T) {
		xfail := []string{
			"unresolvable",
			head[:6], // too short (6 characters)
		}

		for _, revision := range xfail {
			_, err := clnt.LsRemote(revision)
			require.ErrorContains(t, err, "unable to resolve")
			require.ErrorIs(t, err, ErrRevisionNotFound)
		}
	})
}

// Running this test requires git-lfs to be installed on your machine.
func TestLFSClient(t *testing.T) {
	setupGitEnv(t)
	// temporary disable LFS test
	// TODO(alexmt): dockerize tests in and enabled it
	t.Skip()

	tempDir := t.TempDir()

	client, err := NewClientExt("https://github.com/argoproj-labs/argocd-testrepo-lfs", tempDir, NopCreds{}, false, true, "", "")
	require.NoError(t, err)

	commitSHA, err := client.LsRemote("HEAD")
	require.NoError(t, err)
	assert.NotEmpty(t, commitSHA)

	err = client.Init()
	require.NoError(t, err)

	err = client.Fetch(t.Context(), "", 0)
	require.NoError(t, err)

	_, err = client.Checkout(t.Context(), commitSHA, true, true)
	require.NoError(t, err)

	largeFiles, err := client.(*nativeGitClient).lsLargeFiles(t.Context())
	require.NoError(t, err)
	assert.Len(t, largeFiles, 3)

	fileHandle, err := os.Open(tempDir + "/test3.yaml")
	require.NoError(t, err)
	if err == nil {
		defer func() {
			if err = fileHandle.Close(); err != nil {
				require.NoError(t, err)
			}
		}()
		text, err := io.ReadAll(fileHandle)
		require.NoError(t, err)
		if err == nil {
			assert.Equal(t, "This is not a YAML, sorry.\n", string(text))
		}
	}
}

func TestVerifyCommitSignature(t *testing.T) {
	setupGitEnv(t)
	p := t.TempDir()

	client, err := NewClientExt("https://github.com/argoproj/argocd-example-apps.git", p, NopCreds{}, false, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	// Use shallow fetch to avoid timeout fetching the entire repo
	err = client.Fetch(t.Context(), "", 1)
	require.NoError(t, err)

	commitSHA, err := client.LsRemote("HEAD")
	require.NoError(t, err)

	_, err = client.Checkout(t.Context(), commitSHA, true, true)
	require.NoError(t, err)

	// Fetch the specific commits needed for signature verification
	signedCommit := "723b86e01bea11dcf72316cb172868fcbf05d69e"
	unsignedCommit := "1ccdee0a611224ccc6b9ff7919fe7002f905436e"
	err = client.Fetch(t.Context(), signedCommit, 1)
	require.NoError(t, err)
	err = client.Fetch(t.Context(), unsignedCommit, 1)
	require.NoError(t, err)

	// 28027897aad1262662096745f2ce2d4c74d02b7f is a commit that is signed in the repo
	// It doesn't matter whether we know the key or not at this stage
	{
		out, err := client.VerifyCommitSignature(t.Context(), signedCommit)
		require.NoError(t, err)
		assert.NotEmpty(t, out)
		assert.Contains(t, out, "gpg: Signature made")
	}

	// 85d660f0b967960becce3d49bd51c678ba2a5d24 is a commit that is not signed
	{
		out, err := client.VerifyCommitSignature(t.Context(), unsignedCommit)
		require.NoError(t, err)
		assert.Empty(t, out)
	}
}

func TestNewFactory(t *testing.T) {
	setupGitEnv(t)
	addBinDirToPath := path.NewBinDirToPath(t)
	defer addBinDirToPath.Close()
	closer := log.Debug()
	defer closer()
	type args struct {
		url                   string
		insecureIgnoreHostKey bool
	}
	tests := []struct {
		name string
		args args
	}{
		{"GitHub", args{url: "https://github.com/argoproj/argocd-example-apps"}},
	}
	for _, tt := range tests {
		if tt.name == "PrivateSSHRepo" {
			test.Flaky(t)
		}

		dirName := t.TempDir()

		client, err := NewClientExt(tt.args.url, dirName, NopCreds{}, tt.args.insecureIgnoreHostKey, false, "", "")
		require.NoError(t, err)
		commitSHA, err := client.LsRemote("HEAD")
		require.NoError(t, err)

		err = client.Init()
		require.NoError(t, err)

		err = client.Fetch(t.Context(), "", 0)
		require.NoError(t, err)

		// Do a second fetch to make sure we can treat `already up-to-date` error as not an error
		err = client.Fetch(t.Context(), "", 0)
		require.NoError(t, err)

		_, err = client.Checkout(t.Context(), commitSHA, true, true)
		require.NoError(t, err)

		revisionMetadata, err := client.RevisionMetadata(t.Context(), commitSHA)
		require.NoError(t, err)
		assert.NotNil(t, revisionMetadata)
		assert.Regexp(t, "^.*<.*>$", revisionMetadata.Author)
		assert.Empty(t, revisionMetadata.Tags)
		assert.NotEmpty(t, revisionMetadata.Date)
		assert.NotEmpty(t, revisionMetadata.Message)

		commitSHA2, err := client.CommitSHA(t.Context())
		require.NoError(t, err)

		assert.Equal(t, commitSHA, commitSHA2)
	}
}

func TestListRevisions(t *testing.T) {
	setupGitEnv(t)
	dir := t.TempDir()

	repoURL := "https://github.com/argoproj/argo-cd.git"
	client, err := NewClientExt(repoURL, dir, NopCreds{}, false, false, "", "")
	require.NoError(t, err)

	lsResult, err := client.LsRefs()
	require.NoError(t, err)

	testBranch := "master"
	testTag := "v1.0.0"

	assert.Contains(t, lsResult.Branches, testBranch)
	assert.Contains(t, lsResult.Tags, testTag)
	assert.NotContains(t, lsResult.Branches, testTag)
	assert.NotContains(t, lsResult.Tags, testBranch)
}

func TestLsFiles(t *testing.T) {
	setupGitEnv(t)
	tmpDir1 := t.TempDir()
	tmpDir2 := t.TempDir()
	ctx := t.Context()

	client, err := NewClientExt("", tmpDir1, NopCreds{}, false, false, "", "")
	require.NoError(t, err)

	require.NoError(t, runCmd(ctx, tmpDir1, "git", "init"))

	// Setup files
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir1, "a.yaml"), []byte{}, 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir1, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir1, "subdir", "b.yaml"), []byte{}, 0o644))

	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir2, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir2, "c.yaml"), []byte{}, 0o644))

	require.NoError(t, os.Symlink(filepath.Join(tmpDir2, "c.yaml"), filepath.Join(tmpDir1, "link.yaml")))

	require.NoError(t, runCmd(ctx, tmpDir1, "git", "add", "."))
	require.NoError(t, runCmd(ctx, tmpDir1, "git", "commit", "-m", "Initial commit"))

	tests := []struct {
		name           string
		pattern        string
		safeGlobbing   bool
		expectedResult []string
	}{
		{
			name:           "Old globbing with symlinks and subdir",
			pattern:        "*.yaml",
			safeGlobbing:   false,
			expectedResult: []string{"a.yaml", "link.yaml", "subdir/b.yaml"},
		},
		{
			name:           "Safe globbing excludes symlinks",
			pattern:        "*.yaml",
			safeGlobbing:   true,
			expectedResult: []string{"a.yaml"},
		},
		{
			name:           "Safe globbing excludes external paths",
			pattern:        filepath.Join(tmpDir2, "*.yaml"),
			safeGlobbing:   true,
			expectedResult: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lsResult, err := client.LsFiles(t.Context(), tt.pattern, tt.safeGlobbing)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedResult, lsResult)
		})
	}
}

func TestLsFilesForGitFileGeneratorGlobbingPatterns(t *testing.T) {
	setupGitEnv(t)
	tmpDir := t.TempDir()
	ctx := t.Context()

	client, err := NewClientExt("", tmpDir, NopCreds{}, false, false, "", "")
	require.NoError(t, err)

	err = runCmd(ctx, tmpDir, "git", "init")
	require.NoError(t, err)

	// Setup directory structure and files
	files := []string{
		"cluster-charts/cluster1/mychart/charts/mysubchart/values.yaml",
		"cluster-charts/cluster1/mychart/values.yaml",
		"cluster-charts/cluster1/myotherchart/values.yaml",
		"cluster-charts/cluster2/values.yaml",
		"some-path/values.yaml",
		"some-path/staging/values.yaml",
		"cluster-config/engineering/production/config.json",
		"cluster-config/engineering/dev/config.json",
		"p1/p2/config.json",
		"p1/app2/config.json",
		"p1/app3/config.json",
		"p1/config.json",
	}
	for _, file := range files {
		dir := filepath.Dir(file)
		require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, dir), 0o755))
		_, err := os.Create(filepath.Join(tmpDir, file))
		require.NoError(t, err)
	}
	require.NoError(t, runCmd(ctx, tmpDir, "git", "add", "."))
	require.NoError(t, runCmd(ctx, tmpDir, "git", "commit", "-m", "Initial commit"))

	tests := []struct {
		name                 string
		pattern              string
		isNewGlobbingEnabled bool
		expected             []string
	}{
		{
			name:                 "**/config.json (isNewGlobbingEnabled)",
			pattern:              "**/config.json",
			isNewGlobbingEnabled: true,
			expected: []string{
				"cluster-config/engineering/production/config.json",
				"cluster-config/engineering/dev/config.json",
				"p1/config.json",
				"p1/p2/config.json",
				"p1/app2/config.json",
				"p1/app3/config.json",
			},
		},
		{
			name:                 "**/config.json (non-isNewGlobbingEnabled)",
			pattern:              "**/config.json",
			isNewGlobbingEnabled: false,
			expected: []string{
				"cluster-config/engineering/production/config.json",
				"cluster-config/engineering/dev/config.json",
				"p1/config.json",
				"p1/p2/config.json",
				"p1/app2/config.json",
				"p1/app3/config.json",
			},
		},
		{
			name:                 "some-path/*.yaml (isNewGlobbingEnabled)",
			pattern:              "some-path/*.yaml",
			isNewGlobbingEnabled: true,
			expected:             []string{"some-path/values.yaml"},
		},
		{
			name:                 "some-path/*.yaml (non-isNewGlobbingEnabled)",
			pattern:              "some-path/*.yaml",
			isNewGlobbingEnabled: false,
			expected: []string{
				"some-path/values.yaml",
				"some-path/staging/values.yaml",
			},
		},
		{
			name:                 "p1/**/config.json (isNewGlobbingEnabled)",
			pattern:              "p1/**/config.json",
			isNewGlobbingEnabled: true,
			expected: []string{
				"p1/config.json",
				"p1/p2/config.json",
				"p1/app2/config.json",
				"p1/app3/config.json",
			},
		},
		{
			name:                 "p1/**/config.json (non-isNewGlobbingEnabled)",
			pattern:              "p1/**/config.json",
			isNewGlobbingEnabled: false,
			expected: []string{
				"p1/p2/config.json",
				"p1/app2/config.json",
				"p1/app3/config.json",
			},
		},
		{
			name:                 "cluster-config/**/config.json (isNewGlobbingEnabled)",
			pattern:              "cluster-config/**/config.json",
			isNewGlobbingEnabled: true,
			expected: []string{
				"cluster-config/engineering/production/config.json",
				"cluster-config/engineering/dev/config.json",
			},
		},
		{
			name:                 "cluster-config/**/config.json (isNewGlobbingEnabled=false)",
			pattern:              "cluster-config/**/config.json",
			isNewGlobbingEnabled: false,
			expected: []string{
				"cluster-config/engineering/dev/config.json",
				"cluster-config/engineering/production/config.json",
			},
		},
		{
			name:                 "cluster-config/*/dev/config.json (isNewGlobbingEnabled)",
			pattern:              "cluster-config/*/dev/config.json",
			isNewGlobbingEnabled: true,
			expected:             []string{"cluster-config/engineering/dev/config.json"},
		},
		{
			name:                 "cluster-config/*/dev/config.json (isNewGlobbingEnabled=false)",
			pattern:              "cluster-config/*/dev/config.json",
			isNewGlobbingEnabled: false,
			expected:             []string{"cluster-config/engineering/dev/config.json"},
		},
		{
			name:                 "cluster-charts/*/*/values.yaml (isNewGlobbingEnabled)",
			pattern:              "cluster-charts/*/*/values.yaml",
			isNewGlobbingEnabled: true,
			expected: []string{
				"cluster-charts/cluster1/mychart/values.yaml",
				"cluster-charts/cluster1/myotherchart/values.yaml",
			},
		},
		{
			name:                 "cluster-charts/*/*/values.yaml (isNewGlobbingEnabled=false)",
			pattern:              "cluster-charts/*/*/values.yaml",
			isNewGlobbingEnabled: false,
			expected: []string{
				"cluster-charts/cluster1/mychart/values.yaml",
				"cluster-charts/cluster1/myotherchart/values.yaml",
				"cluster-charts/cluster1/mychart/charts/mysubchart/values.yaml",
			},
		},
		{
			name:                 "cluster-charts/*/values.yaml (isNewGlobbingEnabled)",
			pattern:              "cluster-charts/*/values.yaml",
			isNewGlobbingEnabled: true,
			expected: []string{
				"cluster-charts/cluster2/values.yaml",
			},
		},
		{
			name:                 "cluster-charts/*/values.yaml (non-isNewGlobbingEnabled)",
			pattern:              "cluster-charts/*/values.yaml",
			isNewGlobbingEnabled: false,
			expected: []string{
				"cluster-charts/cluster2/values.yaml",
				"cluster-charts/cluster1/mychart/values.yaml",
				"cluster-charts/cluster1/myotherchart/values.yaml",
				"cluster-charts/cluster1/mychart/charts/mysubchart/values.yaml",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lsResult, err := client.LsFiles(t.Context(), tt.pattern, tt.isNewGlobbingEnabled)
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.expected, lsResult)
		})
	}
}

func TestAnnotatedTagHandling(t *testing.T) {
	setupGitEnv(t)
	dir := t.TempDir()

	client, err := NewClientExt("https://github.com/argoproj/argo-cd.git", dir, NopCreds{}, false, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	// Test annotated tag resolution
	commitSHA, err := client.LsRemote("v1.0.0") // Known annotated tag
	require.NoError(t, err)

	// Verify we get commit SHA, not tag SHA
	assert.True(t, IsCommitSHA(commitSHA))

	// Test tag reference handling
	refs, err := client.LsRefs()
	require.NoError(t, err)

	// Verify tag exists in the list and points to a valid commit SHA
	assert.Contains(t, refs.Tags, "v1.0.0", "Tag v1.0.0 should exist in refs")
}

func TestIsShortRef(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		revision string
		expected bool
	}{
		// Short refs (should return true)
		{
			name:     "short branch name",
			revision: "master",
			expected: true,
		},
		{
			name:     "short branch name with slashes",
			revision: "feature/my-feature",
			expected: true,
		},
		{
			name:     "short branch name with multiple slashes",
			revision: "release/v1.0/bugfix",
			expected: true,
		},
		{
			name:     "short tag name",
			revision: "v1.0.0",
			expected: true,
		},
		{
			name:     "short tag name without version prefix",
			revision: "release-1.0",
			expected: true,
		},
		{
			name:     "simple branch name",
			revision: "main",
			expected: true,
		},
		{
			name:     "branch with hyphens",
			revision: "my-feature-branch",
			expected: true,
		},
		{
			name:     "branch with underscores",
			revision: "my_feature_branch",
			expected: true,
		},
		// Full refs (should return false)
		{
			name:     "full branch ref",
			revision: "refs/heads/master",
			expected: false,
		},
		{
			name:     "full tag ref",
			revision: "refs/tags/v1.0.0",
			expected: false,
		},
		{
			name:     "full remote branch ref",
			revision: "refs/remotes/origin/master",
			expected: false,
		},
		{
			name:     "full branch ref with slashes in name",
			revision: "refs/heads/feature/my-feature",
			expected: false,
		},
		{
			name:     "full tag ref with slashes in name",
			revision: "refs/tags/release/v1.0.0",
			expected: false,
		},
		{
			name:     "full remote branch ref with slashes",
			revision: "refs/remotes/origin/feature/branch",
			expected: false,
		},
		{
			name:     "full pull request ref",
			revision: "refs/pull/123/head",
			expected: false,
		},
		{
			name:     "full notes ref",
			revision: "refs/notes/commits",
			expected: false,
		},
		// Special cases
		{
			name:     "HEAD",
			revision: "HEAD",
			expected: true,
		},
		{
			name:     "commit SHA",
			revision: "9d921f65f3c5373b682e2eb4b37afba6592e8f8b",
			expected: true,
		},
		{
			name:     "truncated commit SHA",
			revision: "9d921f6",
			expected: true,
		},
		{
			name:     "empty string",
			revision: "",
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := IsShortRef(tt.revision)
			assert.Equal(t, tt.expected, result, "IsShortRef(%q) = %v, expected %v", tt.revision, result, tt.expected)
		})
	}
}
