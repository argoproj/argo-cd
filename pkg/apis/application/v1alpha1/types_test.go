package v1alpha1

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/sync/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/rest"

	argocdcommon "github.com/argoproj/argo-cd/v3/common"
	utilhttp "github.com/argoproj/argo-cd/v3/util/http"
)

func TestAppProject_IsSourcePermitted(t *testing.T) {
	testData := []struct {
		name        string
		projSources []string
		appSource   string
		isPermitted bool
	}{
		{
			name:        "wildcard permits any repository",
			projSources: []string{"*"},
			appSource:   "https://github.com/argoproj/test.git",
			isPermitted: true,
		},
		{
			name:        "exact repository URL",
			projSources: []string{"https://github.com/argoproj/test.git"},
			appSource:   "https://github.com/argoproj/test.git",
			isPermitted: true,
		},
		{
			name:        "SSH URL match ignores host case",
			projSources: []string{"ssh://git@GITHUB.com:argoproj/test"},
			appSource:   "ssh://git@github.com:argoproj/test",
			isPermitted: true,
		},
		{
			name:        "one path segment under the organization",
			projSources: []string{"https://github.com/argoproj/*"},
			appSource:   "https://github.com/argoproj/argoproj.git",
			isPermitted: true,
		},
		{
			name:        "second listed repository is permitted",
			projSources: []string{"https://github.com/test1/test.git", "https://github.com/test2/test.git"},
			appSource:   "https://github.com/test2/test.git",
			isPermitted: true,
		},
		{
			name:        "a different repository is not permitted",
			projSources: []string{"https://github.com/argoproj/test1.git"},
			appSource:   "https://github.com/argoproj/test2.git",
			isPermitted: false,
		},
		{
			name:        "one-segment glob does not match a different organization",
			projSources: []string{"https://github.com/argoproj/*.git"},
			appSource:   "https://github.com/argoproj1/test2.git",
			isPermitted: false,
		},
		{
			name:        "exact repository does not match a longer name",
			projSources: []string{"https://github.com/argoproj/foo"},
			appSource:   "https://github.com/argoproj/foo1",
			isPermitted: false,
		},
		{
			name:        "one star does not match two path segments",
			projSources: []string{"https://gitlab.com/group/*"},
			appSource:   "https://gitlab.com/group/repo/owner",
			isPermitted: false,
		},
		{
			name:        "exactly two path segments",
			projSources: []string{"https://gitlab.com/group/*/*"},
			appSource:   "https://gitlab.com/group/repo/owner",
			isPermitted: true,
		},
		{
			name:        "exactly three path segments",
			projSources: []string{"https://gitlab.com/group/*/*/*"},
			appSource:   "https://gitlab.com/group/sub-group/repo/owner",
			isPermitted: true,
		},
		{
			name:        "double star matches any depth under the group",
			projSources: []string{"https://gitlab.com/group/**"},
			appSource:   "https://gitlab.com/group/sub-group/repo/owner",
			isPermitted: true,
		},
		{
			name:        "double star matches a repository on github.com",
			projSources: []string{"https://github.com/**"},
			appSource:   "https://github.com/argoproj/argocd-example-apps.git",
			isPermitted: true,
		},
		{
			name:        "double star matches a nested path on github.com",
			projSources: []string{"https://github.com/**"},
			appSource:   "https://github.com/some-org/some-repo.git",
			isPermitted: true,
		},
		{
			name:        "double star does not match another host",
			projSources: []string{"https://github.com/**"},
			appSource:   "https://gitlab.com/group/repo.git",
			isPermitted: false,
		},
		{
			name:        "one star after the host does not match org/repo",
			projSources: []string{"https://github.com/*"},
			appSource:   "https://github.com/argoproj/test.git",
			isPermitted: false,
		},
		// Cases below were added to the original table.
		{
			name:        "wildcard permits an SSH URL",
			projSources: []string{"*"},
			appSource:   "git@github.com:argoproj/argo-cd.git",
			isPermitted: true,
		},
		{
			name:        "bare double star permits any repository",
			projSources: []string{"**"},
			appSource:   "https://gitlab.com/group/sub/repo",
			isPermitted: true,
		},
		{
			name:        "github.com double star does not match a longer host",
			projSources: []string{"https://github.com/**"},
			appSource:   "https://github.com.evil.com/org/repo",
			isPermitted: false,
		},
		{
			name:        "double star ignores hostname case",
			projSources: []string{"https://GitHub.com/**"},
			appSource:   "https://github.com/argoproj/argo-cd",
			isPermitted: true,
		},
		{
			name:        "one path segment does not include a nested path",
			projSources: []string{"https://github.com/argoproj/*"},
			appSource:   "https://github.com/argoproj/nested/repo",
			isPermitted: false,
		},
		// https://github.com/argoproj/argo-cd/issues/29584
		// * stays inside one path segment, so a wildcard on the organization name
		// admits a longer organization, and a wildcard on the repository name
		// admits a longer repository name.
		{
			name:        "one path segment does not include a longer organization name",
			projSources: []string{"https://github.com/acme/*"},
			appSource:   "https://github.com/acme-evil/repo",
			isPermitted: false,
		},
		{
			name:        "a wildcard on the organization name includes a longer organization",
			projSources: []string{"https://github.com/acme*/*"},
			appSource:   "https://github.com/acme-evil/repo",
			isPermitted: true,
		},
		{
			name:        "a wildcard on the repository name includes a longer repository name",
			projSources: []string{"https://github.com/acme/pay*"},
			appSource:   "https://github.com/acme/payroll-evil",
			isPermitted: true,
		},
		{
			name:        "one star after the host matches a single path segment",
			projSources: []string{"https://github.com/*"},
			appSource:   "https://github.com/argoproj",
			isPermitted: true,
		},
		{
			name:        "organizations starting with my-",
			projSources: []string{"https://github.com/my-*/*"},
			appSource:   "https://github.com/my-org/app",
			isPermitted: true,
		},
		{
			name:        "organizations starting with my- do not include a nested path",
			projSources: []string{"https://github.com/my-*/*"},
			appSource:   "https://github.com/my-org/nested/app",
			isPermitted: false,
		},
		{
			name:        "organizations starting with my- do not include an org named other",
			projSources: []string{"https://github.com/my-*/*"},
			appSource:   "https://github.com/other/app",
			isPermitted: false,
		},
		{
			name:        "my-org@evil.com is one path segment on github.com",
			projSources: []string{"https://github.com/my-*/*"},
			appSource:   "https://github.com/my-org@evil.com/app",
			isPermitted: true,
		},
		{
			name:        "an @ in the authority is a different host",
			projSources: []string{"https://github.com/my-*/*"},
			appSource:   "https://my-org@evil.com/app",
			isPermitted: false,
		},
		{
			name:        "exactly two path segments does not include one",
			projSources: []string{"https://gitlab.com/group/*/*"},
			appSource:   "https://gitlab.com/group/repo",
			isPermitted: false,
		},
		{
			name:        "exactly two path segments does not include three",
			projSources: []string{"https://gitlab.com/group/*/*"},
			appSource:   "https://gitlab.com/group/a/b/c",
			isPermitted: false,
		},
		{
			name:        "repository named my-app at any depth",
			projSources: []string{"https://github.com/**/my-app"},
			appSource:   "https://github.com/org/my-app",
			isPermitted: true,
		},
		{
			name:        "repository named my-app does not include my-app-extra",
			projSources: []string{"https://github.com/**/my-app"},
			appSource:   "https://github.com/org/my-app-extra",
			isPermitted: false,
		},
		{
			name:        "repository named my-app on any host",
			projSources: []string{"**/my-app"},
			appSource:   "https://gitlab.com/group/sub/my-app",
			isPermitted: true,
		},
		{
			name:        "repository named my-app on any host, including SSH",
			projSources: []string{"**/my-app"},
			appSource:   "git@gitlab.example.com:group/sub/my-app.git",
			isPermitted: true,
		},
		{
			name:        "any-host my-app does not include a longer name",
			projSources: []string{"**/my-app"},
			appSource:   "https://github.com/org/my-app-extra",
			isPermitted: false,
		},
		{
			name:        "question mark matches one character",
			projSources: []string{"https://github.com/org/repo-v?"},
			appSource:   "https://github.com/org/repo-v1",
			isPermitted: true,
		},
		{
			name:        "question mark matches a different single character",
			projSources: []string{"https://github.com/org/repo-v?"},
			appSource:   "https://github.com/org/repo-v2",
			isPermitted: true,
		},
		{
			name:        "question mark does not match two characters",
			projSources: []string{"https://github.com/org/repo-v?"},
			appSource:   "https://github.com/org/repo-v10",
			isPermitted: false,
		},
		{
			name:        "question mark does not match an empty suffix",
			projSources: []string{"https://github.com/org/repo-v?"},
			appSource:   "https://github.com/org/repo-v",
			isPermitted: false,
		},
		{
			name:        "question mark is not the start of a query string",
			projSources: []string{"https://github.com/org/repo-v?"},
			appSource:   "https://github.com/org/repo-v1?ref=main",
			isPermitted: false,
		},
		{
			name:        "character class matches service-a",
			projSources: []string{"https://github.com/org/service-[abc]/*"},
			appSource:   "https://github.com/org/service-a/app",
			isPermitted: true,
		},
		{
			name:        "character class matches service-b",
			projSources: []string{"https://github.com/org/service-[abc]/*"},
			appSource:   "https://github.com/org/service-b/app",
			isPermitted: true,
		},
		{
			name:        "character class does not match service-d",
			projSources: []string{"https://github.com/org/service-[abc]/*"},
			appSource:   "https://github.com/org/service-d/app",
			isPermitted: false,
		},
		{
			name:        "character class is one character",
			projSources: []string{"https://github.com/org/service-[abc]/*"},
			appSource:   "https://github.com/org/service-ab/app",
			isPermitted: false,
		},
		{
			name:        "brace list does not include an unrelated org",
			projSources: []string{"https://github.com/{argoproj,argoproj-labs}/*"},
			appSource:   "https://github.com/other/repo",
			isPermitted: false,
		},
		{
			name:        "brace host list does not include bitbucket",
			projSources: []string{"https://{github,gitlab}.com/myorg/*"},
			appSource:   "https://bitbucket.org/myorg/app",
			isPermitted: false,
		},
		// Braces and character classes in the host are parsed as part of the URL,
		// so the pattern does not permit the hosts it appears to name. A ? in
		// the host still matches one character.
		{
			name:        "a brace list in the host does not permit github.com",
			projSources: []string{"https://{github,gitlab}.com/myorg/*"},
			appSource:   "https://github.com/myorg/app",
			isPermitted: false,
		},
		{
			name:        "a brace list in the host does not permit gitlab.com",
			projSources: []string{"https://{github,gitlab}.com/myorg/*"},
			appSource:   "https://gitlab.com/myorg/app",
			isPermitted: false,
		},
		{
			name:        "a character class in the host does not permit git-a",
			projSources: []string{"https://git-[abc].example.com/**"},
			appSource:   "https://git-a.example.com/org/repo",
			isPermitted: false,
		},
		{
			name:        "a brace list in an SSH host does not permit the named host",
			projSources: []string{"git@{git,lab}.example.com:org/repo"},
			appSource:   "git@git.example.com:org/repo",
			isPermitted: false,
		},
		{
			name:        "a character class in an SSH host does not permit git-a",
			projSources: []string{"git@git-[ab].example.com:org/repo"},
			appSource:   "git@git-a.example.com:org/repo",
			isPermitted: false,
		},
		{
			name:        "a question mark in the host matches one character",
			projSources: []string{"https://git-?.example.com/**"},
			appSource:   "https://git-a.example.com/org/repo",
			isPermitted: true,
		},
		{
			name:        "a question mark in the host does not match two characters",
			projSources: []string{"https://git-?.example.com/**"},
			appSource:   "https://git-ab.example.com/org/repo",
			isPermitted: false,
		},
		{
			name:        "any subdomain of example.com",
			projSources: []string{"https://*.example.com/**"},
			appSource:   "https://git.example.com/org/repo",
			isPermitted: true,
		},
		{
			name:        "the apex example.com has no label for the star",
			projSources: []string{"https://*.example.com/**"},
			appSource:   "https://example.com/org/repo",
			isPermitted: false,
		},
		{
			name:        "a different registrable domain does not match",
			projSources: []string{"https://*.example.com/**"},
			appSource:   "https://example.com.evil.com/repo",
			isPermitted: false,
		},
		{
			name:        "userinfo does not change the host git.example.com",
			projSources: []string{"https://*.example.com/**"},
			appSource:   "https://evil.com@git.example.com/org/repo",
			isPermitted: true,
		},
		{
			name:        "a subdomain pattern does not match host evil.com",
			projSources: []string{"https://*.example.com/**"},
			appSource:   "https://git.example.com@evil.com/org/repo",
			isPermitted: false,
		},
		{
			name:        "organization names starting with argoproj",
			projSources: []string{"https://github.com/argoproj*/**"},
			appSource:   "https://github.com/argoproj/argo-cd",
			isPermitted: true,
		},
		{
			name:        "organization names starting with argoproj include argoproj-labs",
			projSources: []string{"https://github.com/argoproj*/**"},
			appSource:   "https://github.com/argoproj-labs/foo",
			isPermitted: true,
		},
		{
			name:        "organization names starting with argoproj stay on github.com",
			projSources: []string{"https://github.com/argoproj*/**"},
			appSource:   "https://argoproj@evil.com/foo",
			isPermitted: false,
		},
		{
			name:        "SSH organization pattern matches the scp URL",
			projSources: []string{"git@github.com:argoproj/*"},
			appSource:   "git@github.com:argoproj/argo-cd.git",
			isPermitted: true,
		},
		{
			name:        "SSH organization pattern matches the ssh form",
			projSources: []string{"git@github.com:argoproj/*"},
			appSource:   "ssh://git@github.com/argoproj/argo-cd",
			isPermitted: true,
		},
		{
			name:        "SSH organization pattern does not match the HTTPS URL",
			projSources: []string{"git@github.com:argoproj/*"},
			appSource:   "https://github.com/argoproj/argo-cd",
			isPermitted: false,
		},
		{
			name:        "SSH organization pattern does not include argoproj-labs",
			projSources: []string{"git@github.com:argoproj/*"},
			appSource:   "git@github.com:argoproj-labs/foo",
			isPermitted: false,
		},
		{
			name:        "ssh form of an organization pattern covers the scp URL",
			projSources: []string{"ssh://git@github.com/argoproj/*"},
			appSource:   "git@github.com:argoproj/argo-cd.git",
			isPermitted: true,
		},
		{
			name:        "git at double star matches an SSH URL",
			projSources: []string{"git@**"},
			appSource:   "git@github.com:org/repo.git",
			isPermitted: true,
		},
		{
			name:        "git at double star does not match HTTPS",
			projSources: []string{"git@**"},
			appSource:   "https://github.com/org/repo",
			isPermitted: false,
		},
		{
			name:        "SSH repos on a subdomain of example.com",
			projSources: []string{"git@*.example.com:org/*"},
			appSource:   "git@git.example.com:org/repo.git",
			isPermitted: true,
		},
		{
			name:        "SSH host pattern does not match the HTTPS URL",
			projSources: []string{"git@*.example.com:org/*"},
			appSource:   "https://git.example.com/org/repo",
			isPermitted: false,
		},
		// Application repository URLs should never include passwords, but these
		// cases test that anyway for completeness.
		{
			name:        "pattern userinfo is required",
			projSources: []string{"https://user:pass@github.com/org/*"},
			appSource:   "https://user:pass@github.com/org/app",
			isPermitted: true,
		},
		{
			name:        "pattern userinfo is not matched by a URL without it",
			projSources: []string{"https://user:pass@github.com/org/*"},
			appSource:   "https://github.com/org/app",
			isPermitted: false,
		},
		{
			name:        "pattern userinfo does not match a different user",
			projSources: []string{"https://user:pass@github.com/org/*"},
			appSource:   "https://other:secret@github.com/org/app",
			isPermitted: false,
		},
		{
			name:        "local repositories under /var/git",
			projSources: []string{"file:///var/git/**"},
			appSource:   "file:///var/git/team/app",
			isPermitted: true,
		},
		{
			name:        "local repositories under /var/git do not include /etc/passwd",
			projSources: []string{"file:///var/git/**"},
			appSource:   "file:///etc/passwd",
			isPermitted: false,
		},
		{
			name:        "one path segment under /var/git does not include a nested directory",
			projSources: []string{"file:///var/git/*"},
			appSource:   "file:///var/git/team/app",
			isPermitted: false,
		},
		{
			name:        "host character class does not include git-d",
			projSources: []string{"https://git-[abc].example.com/**"},
			appSource:   "https://git-d.example.com/org/repo",
			isPermitted: false,
		},
		{
			name:        "trailing slash matches that exact URL",
			projSources: []string{"https://github.com/argoproj/"},
			appSource:   "https://github.com/argoproj/",
			isPermitted: true,
		},
		{
			name:        "trailing slash does not match a child repository",
			projSources: []string{"https://github.com/argoproj/"},
			appSource:   "https://github.com/argoproj/argo-cd",
			isPermitted: false,
		},
		{
			name:        "matching SSH repos match",
			projSources: []string{"ssh://git@github.com:trusted/allowed-repo"},
			appSource:   "ssh://git@github.com:trusted/allowed-repo",
			isPermitted: true,
		},
		{
			name:        "SSH host wildcard pattern matches SSH URL with explicit port",
			projSources: []string{"ssh://git@git.example.com*/**"},
			appSource:   "ssh://git@git.example.com:2222/org/repo.git",
			isPermitted: true,
		},
		{
			name:        "explicit SSH port pattern does not match SCP path segment with same number",
			projSources: []string{"ssh://git@git.example.com:2222/**"},
			appSource:   "git@git.example.com:2222/org/repo.git",
			isPermitted: false,
		},
		{
			name:        "allow pattern with ? wildcard and .git suffix matches source with .git",
			projSources: []string{"https://github.com/org/repo-?.git"},
			appSource:   "https://github.com/org/repo-a.git",
			isPermitted: true,
		},
		{
			name:        "allow pattern with ? wildcard followed by = and .git suffix matches source",
			projSources: []string{"https://git.example.com/org/repo-?=prod.git"},
			appSource:   "https://git.example.com/org/repo-a=prod.git",
			isPermitted: true,
		},
		{
			name:        "allow pattern with ? wildcard followed by text and = and .git suffix matches source",
			projSources: []string{"https://git.example.com/org/repo-?x=prod.git"},
			appSource:   "https://git.example.com/org/repo-ax=prod.git",
			isPermitted: true,
		},
		{
			name:        "allow pattern with query .git suffix matches literal source",
			projSources: []string{"https://git.example.com/org/repo?ref=main.git"},
			appSource:   "https://git.example.com/org/repo?ref=main.git",
			isPermitted: true,
		},
		{
			name:        "allow pattern with .git before ? wildcard and = trims path .git",
			projSources: []string{"https://git.example.com/org/repo.git?x=prod.git"},
			appSource:   "https://git.example.com/org/repo.gitax=prod.git",
			isPermitted: true,
		},
		{
			name:        "allow pattern with .git before query without = matches literal source",
			projSources: []string{"https://git.example.com/org/repo.git?ref"},
			appSource:   "https://git.example.com/org/repo.git?ref",
			isPermitted: true,
		},
		{
			name:        "allow pattern with .git before query without = does not match dash separator",
			projSources: []string{"https://git.example.com/org/repo.git?ref"},
			appSource:   "https://git.example.com/org/repo-ref",
			isPermitted: false,
		},
		{
			name:        "allow pattern with .git before key=value query matches normalized source",
			projSources: []string{"https://git.example.com/org/repo.git?ref=main"},
			appSource:   "https://git.example.com/org/repo?ref=main",
			isPermitted: true,
		},
		{
			name:        "SCP allow pattern with ? in host matches SCP source",
			projSources: []string{"git@git-?.example.com:org/**"},
			appSource:   "git@git-a.example.com:org/repo.git",
			isPermitted: true,
		},
		{
			name:        "host character class after ? wildcard still rejects invalid host pattern",
			projSources: []string{"https://git-?[abc].example.com/**"},
			appSource:   "https://git-a.example.com/org/repo",
			isPermitted: false,
		},
		{
			name:        "an unparseable SSH entry does not permit a normal HTTPS repository",
			projSources: []string{"ssh://git@github.com:argoproj/argo-cd"},
			appSource:   "https://github.com/argoproj/argo-cd",
			isPermitted: false,
		},
		{
			name:        "an invalid percent-encoded entry does not permit a normal repository",
			projSources: []string{"https://github.com/%zz/org/repo"},
			appSource:   "https://github.com/argoproj/argo-cd",
			isPermitted: false,
		},
	}

	for _, data := range testData {
		t.Run(data.name, func(t *testing.T) {
			proj := AppProject{Spec: AppProjectSpec{SourceRepos: data.projSources}}
			assert.Equal(t, data.isPermitted, proj.IsSourcePermitted(ApplicationSource{RepoURL: data.appSource}),
				"sources: %#v\nrepoURL: %q", data.projSources, data.appSource)
		})
	}
}

func TestAppProject_IsNegatedSourcePermitted(t *testing.T) {
	testData := []struct {
		projSources []string
		appSource   string
		isPermitted bool
	}{{
		projSources: []string{"!https://github.com/argoproj/test.git"}, appSource: "https://github.com/argoproj/test.git", isPermitted: false,
	}, {
		projSources: []string{"!ssh://git@GITHUB.com:argoproj/test"}, appSource: "ssh://git@github.com:argoproj/test", isPermitted: false,
	}, {
		projSources: []string{"!https://github.com/argoproj/*"}, appSource: "https://github.com/argoproj/argoproj.git", isPermitted: false,
	}, {
		projSources: []string{"https://github.com/test1/test.git", "!https://github.com/test2/test.git"}, appSource: "https://github.com/test2/test.git", isPermitted: false,
	}, {
		projSources: []string{"!https://github.com/argoproj/foo*"}, appSource: "https://github.com/argoproj/foo1", isPermitted: false,
	}, {
		projSources: []string{"!https://gitlab.com/group/*/*"}, appSource: "https://gitlab.com/group/repo/owner", isPermitted: false,
	}, {
		projSources: []string{"!https://gitlab.com/group/*/*/*"}, appSource: "https://gitlab.com/group/sub-group/repo/owner", isPermitted: false,
	}, {
		projSources: []string{"!https://gitlab.com/group/**"}, appSource: "https://gitlab.com/group/sub-group/repo/owner", isPermitted: false,
	}, {
		// Negated domain-level wildcard: deny all GitHub repos
		projSources: []string{"!https://github.com/**"}, appSource: "https://github.com/argoproj/test.git", isPermitted: false,
	}, {
		// Combined patterns: allow all except GitHub
		projSources: []string{"*", "!https://github.com/**"}, appSource: "https://github.com/argoproj/test.git", isPermitted: false,
	}, {
		// Combined patterns: allow all except GitHub, but GitLab should work
		projSources: []string{"*", "!https://github.com/**"}, appSource: "https://gitlab.com/group/repo.git", isPermitted: true,
	}, {
		projSources: []string{"*"}, appSource: "https://github.com/argoproj/test.git", isPermitted: true,
	}, {
		projSources: []string{"https://github.com/argoproj/test1.git", "*"}, appSource: "https://github.com/argoproj/test2.git", isPermitted: true,
	}, {
		projSources: []string{"!https://github.com/argoproj/*.git", "*"}, appSource: "https://github.com/argoproj1/test2.git", isPermitted: true,
	}, {
		projSources: []string{"*", "!ssh://git@git.example.com*/**"}, appSource: "ssh://git@git.example.com:2222/org/repo.git", isPermitted: false,
	}, {
		projSources: []string{"*", "!ssh://git@git.example.com:2222/**"}, appSource: "git@git.example.com:2222/org/repo.git", isPermitted: true,
	}, {
		projSources: []string{"*", "!https://github.com/org/repo-?.git"}, appSource: "https://github.com/org/repo-a.git", isPermitted: false,
	}, {
		projSources: []string{"*", "!git@git-?.example.com:org/**"}, appSource: "git@git-a.example.com:org/repo.git", isPermitted: false,
	}, {
		projSources: []string{"*", "!https://git-?[abc].example.com/**"}, appSource: "https://git-aa.example.com/org/repo", isPermitted: false,
	}, {
		projSources: []string{"*", "!https://git.example.com/org/repo.git?ref=main"}, appSource: "https://git.example.com/org/repo.git?ref=main", isPermitted: false,
	}, {
		projSources: []string{"*", "!https://git.example.com/org/repo.git?ref=main"}, appSource: "https://git.example.com/org/other.git?ref=main", isPermitted: true,
	}, {
		projSources: []string{"*", "!https://git-?.example.com/org/repo.git?ref=main"}, appSource: "https://git-a.example.com/org/repo.git?ref=main", isPermitted: false,
	}, {
		projSources: []string{"*", "!https://git.example.com/org/repo-?=prod.git"}, appSource: "https://git.example.com/org/repo-a=prod.git", isPermitted: false,
	}, {
		projSources: []string{"*", "!https://git.example.com/org/repo?ref=main.git"}, appSource: "https://git.example.com/org/repo?ref=main.git", isPermitted: false,
	}, {
		projSources: []string{"*", "!https://git.example.com/org/repo-?x=prod.git"}, appSource: "https://git.example.com/org/repo-ax=prod.git", isPermitted: false,
	}, {
		projSources: []string{"*", "!https://git.example.com/org/repo.git?x=prod.git"}, appSource: "https://git.example.com/org/repo.gitax=prod.git", isPermitted: false,
	}, {
		projSources: []string{"*", "!https://git.example.com/org/repo.git?ref"}, appSource: "https://git.example.com/org/repo.git?ref", isPermitted: false,
	}, {
		projSources: []string{"*", "!https://git.example.com/org/repo.git?ref"}, appSource: "https://git.example.com/org/repo-ref", isPermitted: true,
	}}

	for _, data := range testData {
		proj := AppProject{
			Spec: AppProjectSpec{
				SourceRepos: data.projSources,
			},
		}
		assert.Equal(t, proj.IsSourcePermitted(ApplicationSource{
			RepoURL: data.appSource,
		}), data.isPermitted)
	}
}

func TestAppProject_IsDestinationPermitted(t *testing.T) {
	t.Parallel()
	testData := []struct {
		name        string
		projDest    []ApplicationDestination
		appDest     ApplicationDestination
		isPermitted bool
	}{
		{
			name: "server an namespace match",
			projDest: []ApplicationDestination{{
				Server: "https://kubernetes.default.svc", Namespace: "default",
			}},
			appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "default"},
			isPermitted: true,
		},
		{
			name: "namespace does not match",
			projDest: []ApplicationDestination{{
				Server: "https://kubernetes.default.svc", Namespace: "default",
			}},
			appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "kube-system"},
			isPermitted: false,
		},
		{
			name: "server does not match",
			projDest: []ApplicationDestination{{
				Server: "https://my-cluster", Namespace: "default",
			}},
			appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "default"},
			isPermitted: false,
		},
		{
			name: "wildcard namespace",
			projDest: []ApplicationDestination{{
				Server: "https://kubernetes.default.svc", Namespace: "*",
			}},
			appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "kube-system"},
			isPermitted: true,
		},
		{
			name: "wildcard server",
			projDest: []ApplicationDestination{{
				Server: "https://*.default.svc", Namespace: "default",
			}},
			appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "default"},
			isPermitted: true,
		},
		{
			name: "wildcard server and namespace",
			projDest: []ApplicationDestination{{
				Server: "https://team1-*", Namespace: "default",
			}},
			appDest:     ApplicationDestination{Server: "https://test2-dev-cluster", Namespace: "default"},
			isPermitted: false,
		},
		{
			name: "wildcard namespace with prefix",
			projDest: []ApplicationDestination{{
				Server: "https://kubernetes.default.svc", Namespace: "test-*",
			}},
			appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "test-foo"},
			isPermitted: true,
		},
		{
			name: "wildcard namespace without prefix",
			projDest: []ApplicationDestination{{
				Server: "https://kubernetes.default.svc", Namespace: "test-*",
			}},
			appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "test"},
			isPermitted: false,
		},
		{
			name: "wildcard server and namespace",
			projDest: []ApplicationDestination{{
				Server: "*", Namespace: "*",
			}},
			appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "test"},
			isPermitted: true,
		},
		{
			name: "wildcard server and namespace with name",
			projDest: []ApplicationDestination{{
				Server: "", Namespace: "*", Name: "test",
			}},
			appDest:     ApplicationDestination{Name: "test", Namespace: "test"},
			isPermitted: true,
		},
		{
			name: "wildcard server and namespace with different name",
			projDest: []ApplicationDestination{{
				Server: "", Namespace: "*", Name: "test2",
			}},
			appDest:     ApplicationDestination{Name: "test", Namespace: "test"},
			isPermitted: false,
		},
		/**
		  - name: host-cluster
		    namespace: '!{kube-system,argocd}'
		    server: 'https://kubernetes.default.svc'
		  - name: destination-cluster-01
		    namespace: '*'
		    server: 'https://eks-cluster-endpoint.ap-southeast-1.eks.amazonaws.com'

		  destination:
		    server: https://eks-cluster-endpoint.ap-southeast-1.eks.amazonaws.com
		    namespace: karpenter
		*/
		{
			name: "negated namespace with multiple values",
			projDest: []ApplicationDestination{
				{Name: "host-cluster", Server: "https://kubernetes.default.svc", Namespace: "!{kube-system,argocd}"},
				{Name: "destination-cluster-01", Server: "https://eks-cluster-endpoint.ap-southeast-1.eks.amazonaws.com", Namespace: "*"},
			},
			appDest:     ApplicationDestination{Server: "https://eks-cluster-endpoint.ap-southeast-1.eks.amazonaws.com", Namespace: "kube-system"},
			isPermitted: true,
		},
	}

	for _, data := range testData {
		t.Run(data.name, func(t *testing.T) {
			t.Parallel()
			proj := AppProject{
				Spec: AppProjectSpec{
					Destinations: data.projDest,
				},
			}
			destCluster := &Cluster{
				Server: data.appDest.Server,
				Name:   data.appDest.Name,
			}
			permitted, _ := proj.IsDestinationPermitted(destCluster, data.appDest.Namespace, func(_ string) ([]*Cluster, error) {
				return []*Cluster{}, nil
			})
			assert.Equal(t, data.isPermitted, permitted)
		})
	}
}

func TestAppProject_IsNegatedDestinationPermitted(t *testing.T) {
	testData := []struct {
		projDest    []ApplicationDestination
		appDest     ApplicationDestination
		isPermitted bool
	}{{
		projDest: []ApplicationDestination{{
			Server: "!https://kubernetes.default.svc", Namespace: "default",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "default"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "https://kubernetes.default.svc", Namespace: "!default",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "kube-system"},
		isPermitted: true,
	}, {
		projDest: []ApplicationDestination{{
			Server: "!https://my-cluster", Namespace: "default",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "default"},
		isPermitted: true,
	}, {
		projDest: []ApplicationDestination{{
			Server: "!https://kubernetes.default.svc", Namespace: "*",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "kube-system"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "!https://*.default.svc", Namespace: "default",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "default"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "!https://team1-*", Namespace: "default",
		}},
		appDest:     ApplicationDestination{Server: "https://test2-dev-cluster", Namespace: "default"},
		isPermitted: true,
	}, {
		projDest: []ApplicationDestination{{
			Server: "https://kubernetes.default.svc", Namespace: "!test-*",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "test-foo"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "https://kubernetes.default.svc", Namespace: "!test-*",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "test"},
		isPermitted: true,
	}, {
		projDest: []ApplicationDestination{{
			Server: "", Namespace: "*", Name: "!test",
		}},
		appDest:     ApplicationDestination{Name: "test", Namespace: "test"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "", Namespace: "*", Name: "!test2",
		}},
		appDest:     ApplicationDestination{Name: "test", Namespace: "test"},
		isPermitted: true,
	}, {
		projDest: []ApplicationDestination{{
			Server: "*", Namespace: "kube-system",
		}, {
			Server: "*", Namespace: "!kube-system",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "kube-system"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "*", Namespace: "*",
		}, {
			Server: "*", Namespace: "!kube-system",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "kube-system"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "https://kubernetes.default.svc", Namespace: "*",
		}, {
			Server: "!https://kubernetes.default.svc", Namespace: "*",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "kube-system"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "*", Namespace: "*",
		}, {
			Server: "!https://kubernetes.default.svc", Namespace: "kube-system",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "kube-system"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "*", Namespace: "*",
		}, {
			Server: "!https://kubernetes.default.svc", Namespace: "kube-system",
		}, {
			Server: "*", Namespace: "!kube-system",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "kube-system"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "*", Namespace: "*",
		}, {
			Server: "!https://kubernetes.default.svc", Namespace: "kube-system",
		}, {
			Server: "*", Namespace: "!kube-system",
		}},
		appDest:     ApplicationDestination{Server: "https://kubernetes.default.svc", Namespace: "default"},
		isPermitted: true,
	}, {
		projDest: []ApplicationDestination{{
			Server: "*", Namespace: "*",
		}, {
			Server: "!https://kubernetes.default.svc", Namespace: "kube-system",
		}, {
			Server: "*", Namespace: "!kube-system",
		}},
		appDest:     ApplicationDestination{Server: "https://test-dev-cluster", Namespace: "kube-system"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "", Namespace: "*", Name: "test",
		}, {
			Server: "", Namespace: "*", Name: "!test",
		}},
		appDest:     ApplicationDestination{Name: "test", Namespace: "test"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "*", Namespace: "test",
		}, {
			Server: "!https://test-server", Namespace: "other",
		}},
		appDest:     ApplicationDestination{Server: "https://test-server", Namespace: "test"},
		isPermitted: true,
	}, {
		projDest: []ApplicationDestination{{
			Server: "*", Namespace: "*",
		}, {
			Server: "https://test-server", Namespace: "!other",
		}},
		appDest:     ApplicationDestination{Server: "https://other-test-server", Namespace: "other"},
		isPermitted: true,
	}, {
		// Name deny pattern should NOT apply when namespace doesn't match (regression test for operator precedence fix)
		projDest: []ApplicationDestination{{
			Name: "*", Namespace: "*",
		}, {
			Name: "!bad", Namespace: "other",
		}},
		appDest:     ApplicationDestination{Name: "bad", Namespace: "test"},
		isPermitted: true,
	}, {
		// Name deny pattern should apply when namespace matches
		projDest: []ApplicationDestination{{
			Name: "*", Namespace: "*",
		}, {
			Name: "!bad", Namespace: "test",
		}},
		appDest:     ApplicationDestination{Name: "bad", Namespace: "test"},
		isPermitted: false,
	}}

	for _, data := range testData {
		proj := AppProject{
			Spec: AppProjectSpec{
				Destinations: data.projDest,
			},
		}
		destCluster := &Cluster{
			Server: data.appDest.Server,
			Name:   data.appDest.Name,
		}
		permitted, _ := proj.IsDestinationPermitted(destCluster, data.appDest.Namespace, func(_ string) ([]*Cluster, error) {
			return []*Cluster{}, nil
		})
		assert.Equalf(t, data.isPermitted, permitted, "appDest mismatch for %+v with project destinations %+v", data.appDest, data.projDest)
	}
}

// A deny pattern on one identifier of a destination entry must veto the
// destination even when the entry's other identifier matches the cluster.
func TestAppProject_IsDestinationPermitted_DenyNameOrServer(t *testing.T) {
	testData := []struct {
		name        string
		projDest    []ApplicationDestination
		appDest     ApplicationDestination
		isPermitted bool
	}{
		{
			name:        "cluster name denied, server matches",
			projDest:    []ApplicationDestination{{Name: "!bad-cluster", Server: "https://api.example.com", Namespace: "*"}},
			appDest:     ApplicationDestination{Server: "https://api.example.com", Name: "bad-cluster", Namespace: "default"},
			isPermitted: false,
		},
		{
			name:        "cluster server denied, name matches",
			projDest:    []ApplicationDestination{{Name: "good-cluster", Server: "!https://api.example.com", Namespace: "*"}},
			appDest:     ApplicationDestination{Server: "https://api.example.com", Name: "good-cluster", Namespace: "default"},
			isPermitted: false,
		},
		{
			name:        "deny pattern for a different cluster does not block an allowed one",
			projDest:    []ApplicationDestination{{Name: "!other-cluster", Server: "https://api.example.com", Namespace: "*"}},
			appDest:     ApplicationDestination{Server: "https://api.example.com", Name: "good-cluster", Namespace: "default"},
			isPermitted: true,
		},
		{
			name:        "name-only deny still blocks",
			projDest:    []ApplicationDestination{{Name: "!bad-cluster", Namespace: "*"}},
			appDest:     ApplicationDestination{Server: "https://api.example.com", Name: "bad-cluster", Namespace: "default"},
			isPermitted: false,
		},
	}

	for _, data := range testData {
		t.Run(data.name, func(t *testing.T) {
			proj := AppProject{
				Spec: AppProjectSpec{
					Destinations: data.projDest,
				},
			}
			destCluster := &Cluster{
				Server: data.appDest.Server,
				Name:   data.appDest.Name,
			}
			permitted, _ := proj.IsDestinationPermitted(destCluster, data.appDest.Namespace, func(_ string) ([]*Cluster, error) {
				return []*Cluster{}, nil
			})
			assert.Equal(t, data.isPermitted, permitted)
		})
	}
}

// A negated namespace must reject the namespace whether the destination entry
// selects the cluster by server or by name.
func TestAppProject_IsDestinationPermitted_NamespaceDenyOnNamedCluster(t *testing.T) {
	inCluster := ApplicationDestination{Server: "https://kubernetes.default.svc", Name: "in-cluster"}
	testData := []struct {
		name        string
		projDest    []ApplicationDestination
		namespace   string
		isPermitted bool
	}{
		{
			name:        "server entries deny the namespace",
			projDest:    []ApplicationDestination{{Server: "*", Namespace: "*"}, {Server: "*", Namespace: "!kube-system"}},
			namespace:   "kube-system",
			isPermitted: false,
		},
		{
			name:        "name entries deny the namespace",
			projDest:    []ApplicationDestination{{Name: "*", Namespace: "*"}, {Name: "*", Namespace: "!kube-system"}},
			namespace:   "kube-system",
			isPermitted: false,
		},
		{
			name:        "name entries allow other namespaces",
			projDest:    []ApplicationDestination{{Name: "*", Namespace: "*"}, {Name: "*", Namespace: "!kube-system"}},
			namespace:   "default",
			isPermitted: true,
		},
		{
			name:        "name deny entry next to a server allow entry",
			projDest:    []ApplicationDestination{{Server: "*", Namespace: "*"}, {Name: "in-cluster", Namespace: "!kube-system"}},
			namespace:   "kube-system",
			isPermitted: false,
		},
		{
			name:        "glob name deny entry next to a name allow entry",
			projDest:    []ApplicationDestination{{Name: "*", Namespace: "*"}, {Name: "in-*", Namespace: "!kube-*"}},
			namespace:   "kube-public",
			isPermitted: false,
		},
		{
			name:        "name deny entry for another cluster does not block",
			projDest:    []ApplicationDestination{{Server: "*", Namespace: "*"}, {Name: "other-cluster", Namespace: "!kube-system"}},
			namespace:   "kube-system",
			isPermitted: true,
		},
	}

	for _, data := range testData {
		t.Run(data.name, func(t *testing.T) {
			proj := AppProject{
				Spec: AppProjectSpec{
					Destinations: data.projDest,
				},
			}
			destCluster := &Cluster{
				Server: inCluster.Server,
				Name:   inCluster.Name,
			}
			permitted, err := proj.IsDestinationPermitted(destCluster, data.namespace, func(_ string) ([]*Cluster, error) {
				return []*Cluster{}, nil
			})
			require.NoError(t, err)
			assert.Equal(t, data.isPermitted, permitted)
		})
	}
}

func TestAppProject_IsDestinationPermitted_PermitOnlyProjectScopedClusters(t *testing.T) {
	testData := []struct {
		projDest    []ApplicationDestination
		appDest     ApplicationDestination
		clusters    []*Cluster
		isPermitted bool
	}{{
		projDest: []ApplicationDestination{{
			Server: "https://team1-*", Namespace: "default",
		}},
		clusters:    []*Cluster{},
		appDest:     ApplicationDestination{Server: "https://team1-something.com", Namespace: "default"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Server: "https://my-cluster.123.com", Namespace: "default",
		}},
		appDest: ApplicationDestination{Server: "https://my-cluster.123.com", Namespace: "default"},
		clusters: []*Cluster{{
			Server: "https://my-cluster.123.com",
		}},
		isPermitted: true,
	}, {
		projDest: []ApplicationDestination{{
			Server: "https://my-cluster.123.com", Namespace: "default",
		}},
		appDest: ApplicationDestination{Server: "https://some-other-cluster.example.com", Namespace: "default"},
		clusters: []*Cluster{{
			Server: "https://my-cluster.123.com",
		}},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Name: "some-server", Namespace: "default",
		}},
		clusters:    []*Cluster{},
		appDest:     ApplicationDestination{Name: "some-server", Namespace: "default"},
		isPermitted: false,
	}, {
		projDest: []ApplicationDestination{{
			Name: "some-other-server", Namespace: "default",
		}},
		appDest: ApplicationDestination{Name: "some-other-server", Namespace: "default"},
		clusters: []*Cluster{{
			Name: "some-other-server",
		}},
		isPermitted: true,
	}, {
		projDest: []ApplicationDestination{{
			Name: "some-server", Namespace: "default",
		}},
		appDest: ApplicationDestination{Name: "some-other-server", Namespace: "default"},
		clusters: []*Cluster{{
			Name: "some-server",
		}},
		isPermitted: false,
	}}

	for _, data := range testData {
		proj := AppProject{
			Spec: AppProjectSpec{
				PermitOnlyProjectScopedClusters: true,
				Destinations:                    data.projDest,
			},
		}
		destCluster := &Cluster{
			Server: data.appDest.Server,
			Name:   data.appDest.Name,
		}
		permitted, _ := proj.IsDestinationPermitted(destCluster, data.appDest.Namespace, func(_ string) ([]*Cluster, error) {
			return data.clusters, nil
		})
		assert.Equal(t, data.isPermitted, permitted)
	}

	proj := AppProject{
		Spec: AppProjectSpec{
			PermitOnlyProjectScopedClusters: true,
			Destinations: []ApplicationDestination{{
				Server: "https://my-cluster.123.com", Namespace: "default",
			}},
		},
	}
	_, err := proj.IsDestinationPermitted(&Cluster{Server: "https://my-cluster.123.com"}, "default", func(_ string) ([]*Cluster, error) {
		return nil, errors.New("some error")
	})
	assert.ErrorContains(t, err, "could not retrieve project clusters")
}

func TestAppProject_IsGroupKindPermitted(t *testing.T) {
	proj := AppProject{
		Spec: AppProjectSpec{
			NamespaceResourceWhitelist: []metav1.GroupKind{},
			NamespaceResourceBlacklist: []metav1.GroupKind{{Group: "apps", Kind: "Deployment"}},
		},
	}
	assert.False(t, proj.IsGroupKindNamePermitted(schema.GroupKind{Group: "apps", Kind: "ReplicaSet"}, "", true))
	assert.False(t, proj.IsGroupKindNamePermitted(schema.GroupKind{Group: "apps", Kind: "Deployment"}, "", true))

	proj2 := AppProject{
		Spec: AppProjectSpec{
			NamespaceResourceWhitelist: []metav1.GroupKind{{Group: "apps", Kind: "ReplicaSet"}},
			NamespaceResourceBlacklist: []metav1.GroupKind{{Group: "apps", Kind: "Deployment"}},
		},
	}
	assert.True(t, proj2.IsGroupKindNamePermitted(schema.GroupKind{Group: "apps", Kind: "ReplicaSet"}, "", true))
	assert.False(t, proj2.IsGroupKindNamePermitted(schema.GroupKind{Group: "apps", Kind: "Action"}, "", true))

	proj3 := AppProject{
		Spec: AppProjectSpec{
			ClusterResourceBlacklist: []ClusterResourceRestrictionItem{{Group: "", Kind: "Namespace"}},
		},
	}
	assert.False(t, proj3.IsGroupKindNamePermitted(schema.GroupKind{Group: "", Kind: "Namespace"}, "", false))

	proj4 := AppProject{
		Spec: AppProjectSpec{
			ClusterResourceWhitelist: []ClusterResourceRestrictionItem{{Group: "*", Kind: "*"}},
			ClusterResourceBlacklist: []ClusterResourceRestrictionItem{{Group: "*", Kind: "*"}},
		},
	}
	assert.False(t, proj4.IsGroupKindNamePermitted(schema.GroupKind{Group: "", Kind: "Namespace"}, "", false))
	assert.True(t, proj4.IsGroupKindNamePermitted(schema.GroupKind{Group: "apps", Kind: "Action"}, "", true))

	proj5 := AppProject{
		Spec: AppProjectSpec{
			ClusterResourceWhitelist:   []ClusterResourceRestrictionItem{},
			NamespaceResourceWhitelist: []metav1.GroupKind{{Group: "*", Kind: "*"}},
		},
	}
	assert.False(t, proj5.IsGroupKindNamePermitted(schema.GroupKind{Group: "", Kind: "Namespace"}, "", false))
	assert.True(t, proj5.IsGroupKindNamePermitted(schema.GroupKind{Group: "apps", Kind: "Action"}, "", true))

	proj6 := AppProject{
		Spec: AppProjectSpec{},
	}
	assert.False(t, proj6.IsGroupKindNamePermitted(schema.GroupKind{Group: "", Kind: "Namespace"}, "", false))
	assert.True(t, proj6.IsGroupKindNamePermitted(schema.GroupKind{Group: "apps", Kind: "Action"}, "", true))

	proj7 := AppProject{
		Spec: AppProjectSpec{
			ClusterResourceWhitelist: []ClusterResourceRestrictionItem{{Group: "", Kind: "Namespace", Name: "team1-*"}},
		},
	}
	assert.False(t, proj7.IsGroupKindNamePermitted(schema.GroupKind{Group: "", Kind: "Namespace"}, "other-namespace", false))
	assert.True(t, proj7.IsGroupKindNamePermitted(schema.GroupKind{Group: "", Kind: "Namespace"}, "team1-namespace", false))
}

func TestGlobMatch(t *testing.T) {
	tests := []struct {
		name          string
		pattern       string
		val           string
		allowNegation bool
		expected      bool
	}{
		{
			name:          "exact match",
			pattern:       "foo",
			val:           "foo",
			allowNegation: false,
			expected:      true,
		},
		{
			name:          "glob wildcard match",
			pattern:       "foo*",
			val:           "foobar",
			allowNegation: false,
			expected:      true,
		},
		{
			name:          "glob wildcard no match",
			pattern:       "foo*",
			val:           "bar",
			allowNegation: false,
			expected:      false,
		},
		{
			name:          "star matches everything",
			pattern:       "*",
			val:           "anything",
			allowNegation: false,
			expected:      true,
		},
		{
			name:          "deny pattern with negation allowed - match",
			pattern:       "!foo",
			val:           "foo",
			allowNegation: true,
			expected:      false,
		},
		{
			name:          "deny pattern with negation allowed - no match",
			pattern:       "!foo",
			val:           "bar",
			allowNegation: true,
			expected:      true,
		},
		{
			name:          "deny pattern ignored when negation not allowed",
			pattern:       "!foo",
			val:           "foo",
			allowNegation: false,
			expected:      false, // treated as literal pattern "!foo"
		},
		{
			name:          "deny pattern ignored when negation not allowed - no match",
			pattern:       "!foo",
			val:           "!foo",
			allowNegation: false,
			expected:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := globMatch(tt.pattern, tt.val, tt.allowNegation)
			require.Equal(t, tt.expected, result)
		})
	}
}

func TestAppProject_GetRoleByName(t *testing.T) {
	t.Run("NotExists", func(t *testing.T) {
		p := &AppProject{}
		role, i, err := p.GetRoleByName("test-role")
		require.Error(t, err)
		assert.Equal(t, -1, i)
		assert.Nil(t, role)
	})
	t.Run("NotExists", func(t *testing.T) {
		p := AppProject{Spec: AppProjectSpec{Roles: []ProjectRole{{Name: "test-role"}}}}
		role, i, err := p.GetRoleByName("test-role")
		require.NoError(t, err)
		assert.Equal(t, 0, i)
		assert.Equal(t, &ProjectRole{Name: "test-role"}, role)
	})
}

func TestAppProject_AddGroupToRole(t *testing.T) {
	t.Run("NoRole", func(t *testing.T) {
		p := &AppProject{}
		got, err := p.AddGroupToRole("test-role", "test-group")
		require.Error(t, err)
		assert.False(t, got)
	})
	t.Run("NoGroup", func(t *testing.T) {
		p := &AppProject{Spec: AppProjectSpec{Roles: []ProjectRole{{Name: "test-role", Groups: []string{}}}}}
		got, err := p.AddGroupToRole("test-role", "test-group")
		require.NoError(t, err)
		assert.True(t, got)
		assert.Len(t, p.Spec.Roles[0].Groups, 1)
	})
	t.Run("Exists", func(t *testing.T) {
		p := &AppProject{Spec: AppProjectSpec{Roles: []ProjectRole{{Name: "test-role", Groups: []string{"test-group"}}}}}
		got, err := p.AddGroupToRole("test-role", "test-group")
		require.NoError(t, err)
		assert.False(t, got)
	})
}

func TestAppProject_RemoveGroupFromRole(t *testing.T) {
	t.Run("NoRole", func(t *testing.T) {
		p := &AppProject{}
		got, err := p.RemoveGroupFromRole("test-role", "test-group")
		require.Error(t, err)
		assert.False(t, got)
	})
	t.Run("NoGroup", func(t *testing.T) {
		p := &AppProject{Spec: AppProjectSpec{Roles: []ProjectRole{{Name: "test-role", Groups: []string{}}}}}
		got, err := p.RemoveGroupFromRole("test-role", "test-group")
		require.NoError(t, err)
		assert.False(t, got)
	})
	t.Run("Exists", func(t *testing.T) {
		p := &AppProject{Spec: AppProjectSpec{Roles: []ProjectRole{{Name: "test-role", Groups: []string{"test-group"}}}}}
		got, err := p.RemoveGroupFromRole("test-role", "test-group")
		require.NoError(t, err)
		assert.True(t, got)
		assert.Empty(t, p.Spec.Roles[0].Groups)
	})
}

func newTestProject() *AppProject {
	p := AppProject{
		Name: "my-proj",
		Spec: AppProjectSpec{Roles: []ProjectRole{{Name: "my-role"}}, Destinations: []ApplicationDestination{{}}},
	}
	return &p
}

// TestAppProject_ValidateSources tests for an invalid source
func TestAppProject_ValidateSources(t *testing.T) {
	p := newTestProject()
	err := p.ValidateProject()
	require.NoError(t, err)
	badSources := []string{
		"!*",
		"!",
		"",
		"://invalid",
		"!https://github.com/org/bad%zz",
		"https://github.com/org/bad%zz",
		"!https://git-?[abc].example.com/**",
	}
	for _, badName := range badSources {
		p.Spec.SourceRepos = []string{badName}
		err = p.ValidateProject()
		require.Error(t, err, "expected error for invalid source %q", badName)
	}

	goodSources := []string{
		"*",
		"foo",
		"https://github.com/org/repo-?.git",
		"!https://github.com/org/repo-?.git",
		"git@git-?.example.com:org/**",
		"!ssh://git@git.example.com:2222/**",
	}
	for _, goodName := range goodSources {
		p.Spec.SourceRepos = []string{goodName}
		err = p.ValidateProject()
		require.NoError(t, err, "expected no error for valid source %q", goodName)
	}

	duplicateSources := []string{
		"foo",
		"foo",
	}
	p.Spec.SourceRepos = duplicateSources
	err = p.ValidateProject()
	require.Error(t, err)
}

// TestAppProject_ValidateDestinations tests for an invalid destination
func TestAppProject_ValidateDestinations(t *testing.T) {
	p := newTestProject()
	err := p.ValidateProject()
	require.NoError(t, err)
	badNamespaces := []string{
		"!*",
	}
	for _, badName := range badNamespaces {
		p.Spec.Destinations[0].Namespace = badName
		err = p.ValidateProject()
		require.Error(t, err)
	}

	goodNamespaces := []string{
		"*",
		"some-namespace",
	}
	for _, goodNamespace := range goodNamespaces {
		p.Spec.Destinations[0].Namespace = goodNamespace
		err = p.ValidateProject()
		require.NoError(t, err)
	}

	badServers := []string{
		"!*",
	}
	for _, badServer := range badServers {
		p.Spec.Destinations[0].Server = badServer
		err = p.ValidateProject()
		require.Error(t, err)
	}

	goodServers := []string{
		"*",
		"some-server",
	}
	for _, badName := range goodServers {
		p.Spec.Destinations[0].Server = badName
		err = p.ValidateProject()
		require.NoError(t, err)
	}

	badNames := []string{
		"!*",
	}
	for _, badName := range badNames {
		p.Spec.Destinations[0].Name = badName
		err = p.ValidateProject()
		require.Error(t, err)
	}

	goodNames := []string{
		"*",
		"some-name",
	}
	for _, goodName := range goodNames {
		p.Spec.Destinations[0].Name = goodName
		err = p.ValidateProject()
		require.NoError(t, err)
	}

	validDestination := ApplicationDestination{
		Server:    "some-server",
		Namespace: "some-namespace",
	}

	p.Spec.Destinations[0] = validDestination
	err = p.ValidateProject()
	require.NoError(t, err)

	// no duplicates allowed
	p.Spec.Destinations = []ApplicationDestination{validDestination, validDestination}
	err = p.ValidateProject()
	require.Error(t, err)

	cluster1Destination := ApplicationDestination{
		Name:      "cluster1",
		Namespace: "some-namespace",
	}
	cluster2Destination := ApplicationDestination{
		Name:      "cluster2",
		Namespace: "some-namespace",
	}
	// allow multiple destinations with blank server, same namespace but unique cluster name
	p.Spec.Destinations = []ApplicationDestination{cluster1Destination, cluster2Destination}
	err = p.ValidateProject()
	require.NoError(t, err)

	t.Run("must reject duplicate source namespaces", func(t *testing.T) {
		p.Spec.SourceNamespaces = []string{"argocd", "argocd"}
		err = p.ValidateProject()
		require.Error(t, err)
	})
}

// TestValidateRoleName tests for an invalid role name
func TestAppProject_ValidateRoleName(t *testing.T) {
	p := newTestProject()
	err := p.ValidateProject()
	require.NoError(t, err)
	badRoleNames := []string{
		"",
		" ",
		"my role",
		"my, role",
		"my,role",
		"my\nrole",
		"my\rrole",
		"my:role",
		"my-role-",
		"-my-role",
	}
	for _, badName := range badRoleNames {
		p.Spec.Roles[0].Name = badName
		err = p.ValidateProject()
		require.Error(t, err)
	}
	goodRoleNames := []string{
		"MY-ROLE",
		"1MY-ROLE1",
	}
	for _, goodName := range goodRoleNames {
		p.Spec.Roles[0].Name = goodName
		err = p.ValidateProject()
		require.NoError(t, err)
	}
}

// TestValidateGroupName tests for an invalid group name
func TestAppProject_ValidateGroupName(t *testing.T) {
	p := newTestProject()
	err := p.ValidateProject()
	require.NoError(t, err)
	p.Spec.Roles[0].Groups = []string{"mygroup"}
	err = p.ValidateProject()
	require.NoError(t, err)
	badGroupNames := []string{
		"",
		" ",
		"my, group",
		"my,group",
		"my\ngroup",
		"my\rgroup",
		" my:group",
		"my:group ",
	}
	for _, badName := range badGroupNames {
		p.Spec.Roles[0].Groups = []string{badName}
		err = p.ValidateProject()
		require.Error(t, err)
	}
	goodGroupNames := []string{
		"my:group",
	}
	for _, goodName := range goodGroupNames {
		p.Spec.Roles[0].Groups = []string{goodName}
		err = p.ValidateProject()
		require.NoError(t, err)
	}
}

func TestAppProject_ValidateSyncWindowList(t *testing.T) {
	t.Run("WorkingSyncWindow", func(t *testing.T) {
		p := newTestProjectWithSyncWindows()
		err := p.ValidateProject()
		require.NoError(t, err)
	})
	t.Run("HasNilSyncWindow", func(t *testing.T) {
		p := newTestProjectWithSyncWindows()
		err := p.ValidateProject()
		require.NoError(t, err)
		p.Spec.SyncWindows = append(p.Spec.SyncWindows, nil)
		err = p.ValidateProject()
		require.NoError(t, err)
	})

	t.Run("HasDuplicateSyncWindow", func(t *testing.T) {
		p := newTestProjectWithSyncWindows()
		err := p.ValidateProject()
		require.NoError(t, err)
		dup := *p.Spec.SyncWindows[0]
		p.Spec.SyncWindows = append(p.Spec.SyncWindows, &dup)
		err = p.ValidateProject()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "already exists")
	})

	t.Run("HasRequiredFields", func(t *testing.T) {
		p := newTestProjectWithSyncWindows()
		err := p.ValidateProject()
		require.NoError(t, err)
		p.Spec.SyncWindows[0].Applications = []string{}
		p.Spec.SyncWindows[0].Namespaces = []string{}
		p.Spec.SyncWindows[0].Clusters = []string{}
		err = p.ValidateProject()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "requires one of application, cluster or namespace")
	})
}

// TestInvalidPolicyRules checks various errors in policy rules
func TestAppProject_InvalidPolicyRules(t *testing.T) {
	p := newTestProject()
	err := p.ValidateProject()
	require.NoError(t, err)
	type badPolicy struct {
		policy string
		errmsg string
	}
	badPolicies := []badPolicy{
		// incorrect form
		{"g, proj:my-proj:my-role, applications, get, my-proj/*, allow", "must be of the form: 'p, sub, res, act, obj, eft'"},
		{"p, not, enough, parts", "must be of the form: 'p, sub, res, act, obj, eft'"},
		{"p, has, too, many, parts, to, split", "must be of the form: 'p, sub, res, act, obj, eft'"},
		// invalid subject
		{"p, , applications, get, my-proj/*, allow", "policy subject must be: 'proj:my-proj:my-role'"},
		{"p, proj:my-proj, applications, get, my-proj/*, allow", "policy subject must be: 'proj:my-proj:my-role'"},
		{"p, proj:my-proj:, applications, get, my-proj/*, allow", "policy subject must be: 'proj:my-proj:my-role'"},
		{"p, ::, applications, get, my-proj/*, allow", "policy subject must be: 'proj:my-proj:my-role'"},
		{"p, proj:different-my-proj:my-role, applications, get, my-proj/*, allow", "policy subject must be: 'proj:my-proj:my-role'"},
		// invalid resource
		{"p, proj:my-proj:my-role, , get, my-proj/*, allow", "resource must be: 'applications'"},
		{"p, proj:my-proj:my-role, applicationz, get, my-proj/*, allow", "resource must be: 'applications'"},
		{"p, proj:my-proj:my-role, projects, get, my-proj, allow", "resource must be: 'applications'"},
		// invalid action
		{"p, proj:my-proj:my-role, applications, , my-proj/*, allow", "invalid action"},
		{"p, proj:my-proj:my-role, applications, foo, my-proj/*, allow", "invalid action"},
		// invalid object
		{"p, proj:my-proj:my-role, applications, get, my-proj/, allow", "object must be of form"},
		{"p, proj:my-proj:my-role, applications, get, /, allow", "object must be of form"},
		{"p, proj:my-proj:my-role, applications, get, different-my-proj/*, allow", "object must be of form"},
		// invalid effect
		{"p, proj:my-proj:my-role, applications, get, my-proj/*, ", "effect must be: 'allow' or 'deny'"},
		{"p, proj:my-proj:my-role, applications, get, my-proj/*, foo", "effect must be: 'allow' or 'deny'"},
	}
	for _, bad := range badPolicies {
		p.Spec.Roles[0].Policies = []string{bad.policy}
		err = p.ValidateProject()
		assert.ErrorContains(t, err, bad.errmsg)
	}
}

// TestValidPolicyRules checks valid policy rules
func TestAppProject_ValidPolicyRules(t *testing.T) {
	p := newTestProject()
	err := p.ValidateProject()
	require.NoError(t, err)
	goodPolicies := []string{
		"p,proj:my-proj:my-role,applications,get,my-proj/*,allow",
		"p, proj:my-proj:my-role, applications, get, my-proj/*, allow",
		"p, proj:my-proj:my-role, applications, get, my-proj/*, deny",
		"p, proj:my-proj:my-role, applications, get, my-proj/foo, allow",
		"p, proj:my-proj:my-role, applications, get, my-proj/*-foo, allow",
		"p, proj:my-proj:my-role, applications, get, my-proj/foo-*, allow",
		"p, proj:my-proj:my-role, applications, get, my-proj/*-*, allow",
		"p, proj:my-proj:my-role, applications, get, my-proj/*.*, allow",
		"p, proj:my-proj:my-role, applications, *, my-proj/foo, allow",
		"p, proj:my-proj:my-role, applications, create, my-proj/foo, allow",
		"p, proj:my-proj:my-role, applications, update, my-proj/foo, allow",
		"p, proj:my-proj:my-role, applications, update/*, my-proj/foo, allow",
		"p, proj:my-proj:my-role, applications, update/*/Pod/*, my-proj/foo, allow",
		"p, proj:my-proj:my-role, applications, sync, my-proj/foo, allow",
		"p, proj:my-proj:my-role, applications, delete, my-proj/foo, allow",
		"p, proj:my-proj:my-role, applications, delete/*, my-proj/foo, allow",
		"p, proj:my-proj:my-role, applications, delete/*/Pod/*, my-proj/foo, allow",
		"p, proj:my-proj:my-role, applications, action/*, my-proj/foo, allow",
		"p, proj:my-proj:my-role, applications, action/apps/Deployment/restart, my-proj/foo, allow",
	}
	for _, good := range goodPolicies {
		p.Spec.Roles[0].Policies = []string{good}
		err = p.ValidateProject()
		require.NoError(t, err)
	}
}

// TestRoleGroupExists tests if a group has been defined in the Project role
func TestRoleGroupExists(t *testing.T) {
	tests := []struct {
		name     string
		role     *ProjectRole
		expected bool
	}{
		{
			name: "Project role group exists",
			role: &ProjectRole{
				Name:        "custom-project-role",
				Description: "The \"custom-project-role\" will be applied to the `some-user` group.",
				Groups:      []string{"some-user"},
				Policies:    []string{"roj:sample-test-project:custom-project-role, applications, *, *, allow"},
			},
			expected: true,
		},
		{
			name: "Project role group doesn't exist",
			role: &ProjectRole{
				Name:        "custom-project-role",
				Description: "The \"custom-project-role\" will be applied to the `some-user` group.",
				Policies:    []string{"roj:sample-test-project:custom-project-role, applications, *, *, allow"},
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual := RoleGroupExists(tt.role)
			assert.Equal(t, tt.expected, actual)
		})
	}
}

func TestExplicitType(t *testing.T) {
	src := ApplicationSource{
		Kustomize: &ApplicationSourceKustomize{
			NamePrefix: "foo",
		},
		Helm: &ApplicationSourceHelm{
			ValueFiles: []string{"foo"},
		},
	}
	explicitType, err := src.ExplicitType()
	require.Error(t, err)
	assert.Nil(t, explicitType)
	src = ApplicationSource{
		Helm: &ApplicationSourceHelm{
			ValueFiles: []string{"foo"},
		},
	}

	explicitType, err = src.ExplicitType()
	require.NoError(t, err)
	assert.Equal(t, ApplicationSourceTypeHelm, *explicitType)
}

func TestExplicitTypeWithDirectory(t *testing.T) {
	src := ApplicationSource{
		Helm:      &ApplicationSourceHelm{},
		Directory: &ApplicationSourceDirectory{},
	}
	_, err := src.ExplicitType()
	require.Error(t, err, "cannot add directory with any other types")
}

func TestAppSourceEquality(t *testing.T) {
	left := &ApplicationSource{
		Directory: &ApplicationSourceDirectory{
			Recurse: true,
		},
	}
	right := left.DeepCopy()
	assert.True(t, left.Equals(right))
	right.Directory.Recurse = false
	assert.False(t, left.Equals(right))
}

// TestAppSourceEquality_HelmValuesObject verifies that two semantically identical Helm valuesObject
// values compare equal even when their raw JSON byte representations differ. This happens in practice
// because the Kubernetes API server serializes the stored spec without HTML-escaping characters such as
// '&', '<' and '>', whereas a source supplied in a request is typically parsed with encoding/json, which
// does escape them. Without normalization this byte-level mismatch made GetAppDetails reject valid
// requests with a 403 (see isSourceInHistory).
func TestAppSourceEquality_HelmValuesObject(t *testing.T) {
	// jsonEscaped returns the JSON encoding that encoding/json produces, which HTML-escapes '&', '<' and
	// '>' into their \uXXXX form. This mirrors how a source supplied in a request is encoded, and differs
	// byte-for-byte from the unescaped JSON served by the Kubernetes API server.
	jsonEscaped := func(v any) []byte {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return b
	}

	tests := []struct {
		name     string
		a        []byte
		b        []byte
		expected bool
	}{
		{
			name:     "unescaped vs unicode-escaped ampersand",
			a:        []byte(`{"foo":"&"}`),                      // as served by the Kubernetes API server
			b:        jsonEscaped(map[string]string{"foo": "&"}), // {"foo":"&"} as encoded by a request
			expected: true,
		},
		{
			name:     "unescaped vs unicode-escaped angle brackets",
			a:        []byte(`{"k":"<a>"}`),
			b:        jsonEscaped(map[string]string{"k": "<a>"}), // {"k":"<a>"}
			expected: true,
		},
		{
			name:     "different map key ordering",
			a:        []byte(`{"a":1,"b":2}`),
			b:        []byte(`{"b":2,"a":1}`),
			expected: true,
		},
		{
			name:     "genuinely different values",
			a:        []byte(`{"foo":"&"}`),
			b:        []byte(`{"foo":"bar"}`),
			expected: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			left := &ApplicationSource{
				RepoURL: "https://example.com/repo.git",
				Helm:    &ApplicationSourceHelm{ValuesObject: &runtime.RawExtension{Raw: tc.a}},
			}
			right := &ApplicationSource{
				RepoURL: "https://example.com/repo.git",
				Helm:    &ApplicationSourceHelm{ValuesObject: &runtime.RawExtension{Raw: tc.b}},
			}
			assert.Equal(t, tc.expected, left.Equals(right))
			// Equals must be symmetric and must not mutate its operands.
			assert.Equal(t, tc.expected, right.Equals(left))
			assert.Equal(t, string(tc.a), string(left.Helm.ValuesObject.Raw))
			assert.Equal(t, string(tc.b), string(right.Helm.ValuesObject.Raw))
		})
	}
}

func TestAppSource_GetKubeVersionOrDefault(t *testing.T) {
	t.Parallel()
	defaultKV := "999.999.999"
	cases := []struct {
		name   string
		source *ApplicationSource
		expect string
	}{
		{
			"nil source returns default",
			nil,
			defaultKV,
		},
		{
			"source without Helm or Kustomize returns default",
			&ApplicationSource{},
			defaultKV,
		},
		{
			"source with empty Helm returns default",
			&ApplicationSource{Helm: &ApplicationSourceHelm{}},
			defaultKV,
		},
		{
			"source with empty Kustomize returns default",
			&ApplicationSource{Kustomize: &ApplicationSourceKustomize{}},
			defaultKV,
		},
		{
			"source with Helm override returns override",
			&ApplicationSource{Helm: &ApplicationSourceHelm{KubeVersion: "1.2.3"}},
			"1.2.3",
		},
		{
			"source with Kustomize override returns override",
			&ApplicationSource{Kustomize: &ApplicationSourceKustomize{KubeVersion: "1.2.3"}},
			"1.2.3",
		},
	}

	for _, tc := range cases {
		tcc := tc
		t.Run(tcc.name, func(t *testing.T) {
			t.Parallel()
			kv := tcc.source.GetKubeVersionOrDefault(defaultKV)
			assert.Equal(t, tcc.expect, kv)
		})
	}
}

func TestAppSource_GetAPIVersionsOrDefault(t *testing.T) {
	t.Parallel()
	defaultAPIVersions := []string{"v1", "v2"}
	cases := []struct {
		name   string
		source *ApplicationSource
		expect []string
	}{
		{
			"nil source returns default",
			nil,
			defaultAPIVersions,
		},
		{
			"source without Helm or Kustomize returns default",
			&ApplicationSource{},
			defaultAPIVersions,
		},
		{
			"source with empty Helm returns default",
			&ApplicationSource{Helm: &ApplicationSourceHelm{}},
			defaultAPIVersions,
		},
		{
			"source with empty Kustomize returns default",
			&ApplicationSource{Kustomize: &ApplicationSourceKustomize{}},
			defaultAPIVersions,
		},
		{
			"source with Helm override returns override",
			&ApplicationSource{Helm: &ApplicationSourceHelm{APIVersions: []string{"v3", "v4"}}},
			[]string{"v3", "v4"},
		},
		{
			"source with Kustomize override returns override",
			&ApplicationSource{Kustomize: &ApplicationSourceKustomize{APIVersions: []string{"v3", "v4"}}},
			[]string{"v3", "v4"},
		},
	}

	for _, tc := range cases {
		tcc := tc
		t.Run(tcc.name, func(t *testing.T) {
			t.Parallel()
			kv := tcc.source.GetAPIVersionsOrDefault(defaultAPIVersions)
			assert.Equal(t, tcc.expect, kv)
		})
	}
}

func TestAppSource_GetNamespaceOrDefault(t *testing.T) {
	t.Parallel()
	defaultNS := "default"
	cases := []struct {
		name   string
		source *ApplicationSource
		expect string
	}{
		{
			"nil source returns default",
			nil,
			defaultNS,
		},
		{
			"source without Helm or Kustomize returns default",
			&ApplicationSource{},
			defaultNS,
		},
		{
			"source with empty Helm returns default",
			&ApplicationSource{Helm: &ApplicationSourceHelm{}},
			defaultNS,
		},
		{
			"source with empty Kustomize returns default",
			&ApplicationSource{Kustomize: &ApplicationSourceKustomize{}},
			defaultNS,
		},
		{
			"source with Helm override returns override",
			&ApplicationSource{Helm: &ApplicationSourceHelm{Namespace: "not-default"}},
			"not-default",
		},
		{
			"source with Kustomize override returns override",
			&ApplicationSource{Kustomize: &ApplicationSourceKustomize{Namespace: "not-default"}},
			"not-default",
		},
	}

	for _, tc := range cases {
		tcc := tc
		t.Run(tcc.name, func(t *testing.T) {
			t.Parallel()
			kv := tcc.source.GetNamespaceOrDefault(defaultNS)
			assert.Equal(t, tcc.expect, kv)
		})
	}
}

func TestAppProjectSpec_DestinationClusters(t *testing.T) {
	tests := []struct {
		name         string
		destinations []ApplicationDestination
		want         []string
	}{
		{
			name:         "Empty",
			destinations: []ApplicationDestination{},
			want:         []string{},
		},
		{
			name:         "SingleValue",
			destinations: []ApplicationDestination{{Server: "foo"}},
			want:         []string{"foo"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := AppProjectSpec{Destinations: tt.destinations}
			require.Equal(t, tt.want, d.DestinationClusters(), "AppProjectSpec.DestinationClusters()")
		})
	}
}

func TestRepository_HasCredentials(t *testing.T) {
	tests := []struct {
		name string
		repo Repository
		want bool
	}{
		{
			name: "TestHasRepo",
			repo: Repository{Repo: "foo"},
			want: false,
		},
		{
			name: "TestHasUsername",
			repo: Repository{Username: "foo"},
			want: true,
		},
		{
			name: "TestHasPassword",
			repo: Repository{Password: "foo"},
			want: true,
		},
		{
			name: "TestHasBearerToken",
			repo: Repository{BearerToken: "foo"},
			want: true,
		},
		{
			name: "TestHasSSHPrivateKey",
			repo: Repository{SSHPrivateKey: "foo"},
			want: true,
		},
		{
			name: "TestHasTLSClientCertData",
			repo: Repository{TLSClientCertData: "foo"},
			want: true,
		},
		{
			name: "TestHasInsecureHostKey",
			repo: Repository{InsecureIgnoreHostKey: true},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, tt.repo.HasCredentials(), "Repository.HasCredentials()")
		})
	}
}

func TestRepository_IsInsecure(t *testing.T) {
	tests := []struct {
		name string
		repo Repository
		want bool
	}{
		{
			name: "TestHasRepo",
			repo: Repository{Repo: "foo"},
			want: false,
		},
		{
			name: "TestHasUsername",
			repo: Repository{Username: "foo"},
			want: false,
		},
		{
			name: "TestHasInsecure",
			repo: Repository{Insecure: true},
			want: true,
		},
		{
			name: "TestHasInsecureHostKey",
			repo: Repository{InsecureIgnoreHostKey: true},
			want: true,
		},
		{
			name: "TestHasEnableLFS",
			repo: Repository{EnableLFS: true},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, tt.repo.IsInsecure(), "Repository.IsInsecure()")
		})
	}
}

func TestRepository_IsLFSEnabled(t *testing.T) {
	tests := []struct {
		name string
		repo Repository
		want bool
	}{
		{
			name: "TestHasRepo",
			repo: Repository{Repo: "foo"},
			want: false,
		},
		{
			name: "TestHasUsername",
			repo: Repository{Username: "foo"},
			want: false,
		},
		{
			name: "TestHasInsecure",
			repo: Repository{Insecure: true},
			want: false,
		},
		{
			name: "TestHasInsecureHostKey",
			repo: Repository{InsecureIgnoreHostKey: true},
			want: false,
		},
		{
			name: "TestHasEnableLFS",
			repo: Repository{EnableLFS: true},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.want, tt.repo.IsLFSEnabled(), "Repository.IsLFSEnabled()")
		})
	}
}

func TestRepository_CopyCredentialsFromRepo(t *testing.T) {
	tests := []struct {
		name   string
		repo   *Repository
		source *Repository
		want   Repository
	}{
		{"Username", &Repository{Username: "foo"}, &Repository{}, Repository{Username: "foo"}},
		{"Password", &Repository{Password: "foo"}, &Repository{}, Repository{Password: "foo"}},
		{"BearerToken", &Repository{BearerToken: "foo"}, &Repository{}, Repository{BearerToken: "foo"}},
		{"SSHPrivateKey", &Repository{SSHPrivateKey: "foo"}, &Repository{}, Repository{SSHPrivateKey: "foo"}},
		{"InsecureHostKey", &Repository{InsecureIgnoreHostKey: true}, &Repository{}, Repository{InsecureIgnoreHostKey: true}},
		{"Insecure", &Repository{Insecure: true}, &Repository{}, Repository{Insecure: true}},
		{"EnableLFS", &Repository{EnableLFS: true}, &Repository{}, Repository{EnableLFS: true}},
		{"TLSClientCertData", &Repository{TLSClientCertData: "foo"}, &Repository{}, Repository{TLSClientCertData: "foo"}},
		{"TLSClientCertKey", &Repository{TLSClientCertKey: "foo"}, &Repository{}, Repository{TLSClientCertKey: "foo"}},
		{"SourceNil", &Repository{}, nil, Repository{}},

		{"SourceUsername", &Repository{}, &Repository{Username: "foo"}, Repository{Username: "foo"}},
		{"SourcePassword", &Repository{}, &Repository{Password: "foo"}, Repository{Password: "foo"}},
		{"SourcePassword", &Repository{}, &Repository{BearerToken: "foo"}, Repository{BearerToken: "foo"}},
		{"SourceSSHPrivateKey", &Repository{}, &Repository{SSHPrivateKey: "foo"}, Repository{SSHPrivateKey: "foo"}},
		{"SourceInsecureHostKey", &Repository{}, &Repository{InsecureIgnoreHostKey: true}, Repository{InsecureIgnoreHostKey: false}},
		{"SourceInsecure", &Repository{}, &Repository{Insecure: true}, Repository{Insecure: false}},
		{"SourceEnableLFS", &Repository{}, &Repository{EnableLFS: true}, Repository{EnableLFS: false}},
		{"SourceTLSClientCertData", &Repository{}, &Repository{TLSClientCertData: "foo"}, Repository{TLSClientCertData: "foo"}},
		{"SourceTLSClientCertKey", &Repository{}, &Repository{TLSClientCertKey: "foo"}, Repository{TLSClientCertKey: "foo"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.repo.DeepCopy()
			r.CopyCredentialsFromRepo(tt.source)
			assert.Equal(t, tt.want, *r)
		})
	}
}

func TestRepository_CopyCredentialsFrom(t *testing.T) {
	tests := []struct {
		name   string
		repo   *Repository
		source *RepoCreds
		want   Repository
	}{
		{"Username", &Repository{Username: "foo"}, &RepoCreds{}, Repository{Username: "foo"}},
		{"Password", &Repository{Password: "foo"}, &RepoCreds{}, Repository{Password: "foo"}},
		{"BearerToken", &Repository{BearerToken: "foo"}, &RepoCreds{}, Repository{BearerToken: "foo"}},
		{"SSHPrivateKey", &Repository{SSHPrivateKey: "foo"}, &RepoCreds{}, Repository{SSHPrivateKey: "foo"}},
		{"InsecureHostKey", &Repository{InsecureIgnoreHostKey: true}, &RepoCreds{}, Repository{InsecureIgnoreHostKey: true}},
		{"Insecure", &Repository{Insecure: true}, &RepoCreds{}, Repository{Insecure: true}},
		{"EnableLFS", &Repository{EnableLFS: true}, &RepoCreds{}, Repository{EnableLFS: true}},
		{"TLSClientCertData", &Repository{TLSClientCertData: "foo"}, &RepoCreds{}, Repository{TLSClientCertData: "foo"}},
		{"TLSClientCertKey", &Repository{TLSClientCertKey: "foo"}, &RepoCreds{}, Repository{TLSClientCertKey: "foo"}},
		{"SourceNil", &Repository{}, nil, Repository{}},

		{"SourceUsername", &Repository{}, &RepoCreds{Username: "foo"}, Repository{Username: "foo"}},
		{"SourcePassword", &Repository{}, &RepoCreds{Password: "foo"}, Repository{Password: "foo"}},
		{"SourceBearerToken", &Repository{}, &RepoCreds{BearerToken: "foo"}, Repository{BearerToken: "foo"}},
		{"SourceSSHPrivateKey", &Repository{}, &RepoCreds{SSHPrivateKey: "foo"}, Repository{SSHPrivateKey: "foo"}},
		{"SourceTLSClientCertData", &Repository{}, &RepoCreds{TLSClientCertData: "foo"}, Repository{TLSClientCertData: "foo"}},
		{"SourceTLSClientCertKey", &Repository{}, &RepoCreds{TLSClientCertKey: "foo"}, Repository{TLSClientCertKey: "foo"}},
		{"SourceContainsProxy", &Repository{}, &RepoCreds{Proxy: "http://proxy.argoproj.io:3128", NoProxy: ".example.com"}, Repository{Proxy: "http://proxy.argoproj.io:3128", NoProxy: ".example.com"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.repo.DeepCopy()
			r.CopyCredentialsFrom(tt.source)
			assert.Equal(t, tt.want, *r)
		})
	}
}

func TestRepository_CopySettingsFrom(t *testing.T) {
	tests := []struct {
		name   string
		source *Repository
		want   Repository
	}{
		{"TestNil", nil, Repository{}},
		{"TestHasRepo", &Repository{Repo: "foo"}, Repository{}},
		{"TestHasEnableLFS", &Repository{EnableLFS: true}, Repository{EnableLFS: true}},
		{"TestHasInsecure", &Repository{Insecure: true}, Repository{Insecure: true}},
		{"TestHasInsecureIgnoreHostKey", &Repository{InsecureIgnoreHostKey: true}, Repository{InsecureIgnoreHostKey: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := Repository{}
			repo.CopySettingsFrom(tt.source)
			assert.Equal(t, tt.want, repo)
		})
	}
}

func TestSyncStrategy_Force(t *testing.T) {
	type fields struct {
		Apply *SyncStrategyApply
		Hook  *SyncStrategyHook
	}
	tests := []struct {
		name   string
		fields fields
		want   bool
	}{
		{"TestZero", fields{}, false},
		{"TestApply", fields{Apply: &SyncStrategyApply{}}, false},
		{"TestForceApply", fields{Apply: &SyncStrategyApply{Force: true}}, true},
		{"TestHook", fields{Hook: &SyncStrategyHook{}}, false},
		{"TestForceHook", fields{Hook: &SyncStrategyHook{SyncStrategyApply{Force: true}}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &SyncStrategy{
				Apply: tt.fields.Apply,
				Hook:  tt.fields.Hook,
			}
			assert.Equalf(t, tt.want, m.Force(), "SyncStrategy.Force()")
		})
	}
}

func TestSyncOperation_IsApplyStrategy(t *testing.T) {
	type fields struct {
		SyncStrategy *SyncStrategy
	}
	tests := []struct {
		name   string
		fields fields
		want   bool
	}{
		{"TestZero", fields{}, false},
		{"TestSyncStrategy", fields{SyncStrategy: &SyncStrategy{}}, false},
		{"TestApplySyncStrategy", fields{SyncStrategy: &SyncStrategy{Apply: &SyncStrategyApply{}}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := &SyncOperation{
				SyncStrategy: tt.fields.SyncStrategy,
			}
			assert.Equalf(t, tt.want, o.IsApplyStrategy(), "SyncOperation.IsApplyStrategy()")
		})
	}
}

func TestResourceResults_Find(t *testing.T) {
	type args struct {
		group     string
		kind      string
		namespace string
		name      string
		phase     common.SyncPhase
	}
	foo := &ResourceResult{Group: "foo"}
	results := ResourceResults{
		&ResourceResult{Group: "bar"},
		foo,
	}
	tests := []struct {
		name  string
		r     ResourceResults
		args  args
		want  int
		want1 *ResourceResult
	}{
		{"TestNil", nil, args{}, 0, nil},
		{"TestNotFound", results, args{}, 0, nil},
		{"TestFound", results, args{group: "foo"}, 1, foo},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, got1 := tt.r.Find(tt.args.group, tt.args.kind, tt.args.namespace, tt.args.name, tt.args.phase)
			assert.Equal(t, tt.want, got, "ResourceResults.Find()")
			assert.Equal(t, tt.want1, got1, "ResourceResults.Find()")
		})
	}
}

func TestResourceResults_PruningRequired(t *testing.T) {
	needsPruning := &ResourceResult{Status: common.ResultCodePruneSkipped}
	pruneSkippedButNoPruneMessage := &ResourceResult{Status: common.ResultCodePruneSkipped, Message: "ignored (no prune)"}
	tests := []struct {
		name    string
		r       ResourceResults
		wantNum int
	}{
		{"TestNil", ResourceResults{}, 0},
		{"TestOne", ResourceResults{needsPruning}, 1},
		{"TestTwo", ResourceResults{needsPruning, needsPruning}, 2},
		{"TestPruneSkippedButNoPruneMessage", ResourceResults{pruneSkippedButNoPruneMessage}, 0},
		{"TestPruneSkippedButNoPruneMessage_and_OnePrune", ResourceResults{needsPruning, pruneSkippedButNoPruneMessage}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equalf(t, tt.wantNum, tt.r.PruningRequired(), "ResourceResults.PruningRequired()")
		})
	}
}

func TestApplicationSource_IsZero(t *testing.T) {
	tests := []struct {
		name   string
		source *ApplicationSource
		want   bool
	}{
		{"Nil", nil, true},
		{"Empty", &ApplicationSource{}, true},
		{"RepoURL", &ApplicationSource{RepoURL: "foo"}, false},
		{"Path", &ApplicationSource{Path: "foo"}, false},
		{"TargetRevision", &ApplicationSource{TargetRevision: "foo"}, false},
		{"Helm", &ApplicationSource{Helm: &ApplicationSourceHelm{ReleaseName: "foo"}}, false},
		{"Kustomize", &ApplicationSource{Kustomize: &ApplicationSourceKustomize{Images: KustomizeImages{""}}}, false},
		{"Directory", &ApplicationSource{Directory: &ApplicationSourceDirectory{Recurse: true}}, false},
		{"Plugin", &ApplicationSource{Plugin: &ApplicationSourcePlugin{Name: "foo"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.source.IsZero())
		})
	}
}

func TestApplicationSourceHelm_AddParameter(t *testing.T) {
	src := ApplicationSourceHelm{}
	t.Run("Add", func(t *testing.T) {
		src.AddParameter(HelmParameter{Value: "bar"})
		assert.ElementsMatch(t, []HelmParameter{{Value: "bar"}}, src.Parameters)
	})
	t.Run("Replace", func(t *testing.T) {
		src.AddParameter(HelmParameter{Value: "baz"})
		assert.ElementsMatch(t, []HelmParameter{{Value: "baz"}}, src.Parameters)
	})
}

func TestApplicationSourceHelm_AddFileParameter(t *testing.T) {
	src := ApplicationSourceHelm{}
	t.Run("Add", func(t *testing.T) {
		src.AddFileParameter(HelmFileParameter{Name: "foo", Path: "bar"})
		assert.ElementsMatch(t, []HelmFileParameter{{Name: "foo", Path: "bar"}}, src.FileParameters)
	})
	t.Run("Replace", func(t *testing.T) {
		src.AddFileParameter(HelmFileParameter{Name: "foo", Path: "baz"})
		assert.ElementsMatch(t, []HelmFileParameter{{Name: "foo", Path: "baz"}}, src.FileParameters)
	})
}

func TestNewHelmParameter(t *testing.T) {
	t.Run("Invalid", func(t *testing.T) {
		_, err := NewHelmParameter("garbage", false)
		require.EqualError(t, err, "expected helm parameter of the form param=value but received: garbage")
	})
	t.Run("NonString", func(t *testing.T) {
		p, err := NewHelmParameter("foo=bar", false)
		require.NoError(t, err)
		assert.Equal(t, &HelmParameter{Name: "foo", Value: "bar"}, p)
	})
	t.Run("String", func(t *testing.T) {
		p, err := NewHelmParameter("foo=bar", true)
		require.NoError(t, err)
		assert.Equal(t, &HelmParameter{Name: "foo", Value: "bar", ForceString: true}, p)
	})
}

func TestNewKustomizeReplica(t *testing.T) {
	t.Run("Valid", func(t *testing.T) {
		r, err := NewKustomizeReplica("my-deployment=2")
		require.NoError(t, err)
		assert.Equal(t, &KustomizeReplica{Name: "my-deployment", Count: intstr.Parse("2")}, r)
	})
	t.Run("InvalidFormat", func(t *testing.T) {
		_, err := NewKustomizeReplica("garbage")
		require.EqualError(t, err, "expected parameter of the form: name=count. Received: garbage")
	})
	t.Run("InvalidCount", func(t *testing.T) {
		_, err := NewKustomizeReplica("my-deployment=garbage")
		require.EqualError(t, err, "expected integer value for count. Received: garbage")
	})
}

func TestKustomizeReplica_GetIntCount(t *testing.T) {
	t.Run("String which can be converted to integer", func(t *testing.T) {
		kr := KustomizeReplica{
			Name:  "test",
			Count: intstr.FromString("2"),
		}
		count, err := kr.GetIntCount()
		require.NoError(t, err)
		assert.Equal(t, 2, count)
	})
	t.Run("String which cannot be converted to integer", func(t *testing.T) {
		kr := KustomizeReplica{
			Name:  "test",
			Count: intstr.FromString("garbage"),
		}
		count, err := kr.GetIntCount()
		require.EqualError(t, err, "expected integer value for count. Received: garbage")
		assert.Equal(t, 0, count)
	})
	t.Run("Integer", func(t *testing.T) {
		kr := KustomizeReplica{
			Name:  "test",
			Count: intstr.FromInt(2),
		}
		count, err := kr.GetIntCount()
		require.NoError(t, err)
		assert.Equal(t, 2, count)
	})
}

func TestApplicationSourceKustomize_MergeReplica(t *testing.T) {
	r1 := KustomizeReplica{
		Name:  "my-deployment",
		Count: intstr.FromInt(2),
	}
	r2 := KustomizeReplica{
		Name:  "my-deployment",
		Count: intstr.FromInt(4),
	}
	t.Run("Add", func(t *testing.T) {
		k := ApplicationSourceKustomize{Replicas: KustomizeReplicas{}}
		k.MergeReplica(r1)
		assert.Equal(t, KustomizeReplicas{r1}, k.Replicas)
	})
	t.Run("Replace", func(t *testing.T) {
		k := ApplicationSourceKustomize{Replicas: KustomizeReplicas{r1}}
		k.MergeReplica(r2)
		assert.Len(t, k.Replicas, 1)
		assert.Equal(t, k.Replicas[0].Name, r2.Name)
		assert.Equal(t, k.Replicas[0].Count, r2.Count)
	})
}

func TestApplicationSourceKustomize_FindByName(t *testing.T) {
	r1 := KustomizeReplica{
		Name:  "my-deployment",
		Count: intstr.FromInt(2),
	}
	r2 := KustomizeReplica{
		Name:  "my-statefulset",
		Count: intstr.FromInt(4),
	}
	Replicas := KustomizeReplicas{r1, r2}
	t.Run("Found", func(t *testing.T) {
		i1 := Replicas.FindByName("my-deployment")
		i2 := Replicas.FindByName("my-statefulset")
		assert.Equal(t, 0, i1)
		assert.Equal(t, 1, i2)
	})
	t.Run("Not Found", func(t *testing.T) {
		i := Replicas.FindByName("not-found")
		assert.Equal(t, -1, i)
	})
}

func TestApplicationSourceHelm_IsZero(t *testing.T) {
	tests := []struct {
		name   string
		source *ApplicationSourceHelm
		want   bool
	}{
		{"Nil", nil, true},
		{"Empty", &ApplicationSourceHelm{}, true},
		{"ValueFiles", &ApplicationSourceHelm{ValueFiles: []string{""}}, false},
		{"Parameters", &ApplicationSourceHelm{Parameters: []HelmParameter{{}}}, false},
		{"ReleaseName", &ApplicationSourceHelm{ReleaseName: "foa"}, false},
		{"FileParameters", &ApplicationSourceHelm{FileParameters: []HelmFileParameter{{}}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.source.IsZero())
		})
	}
}

func TestApplicationSourceKustomize_IsZero(t *testing.T) {
	tests := []struct {
		name   string
		source *ApplicationSourceKustomize
		want   bool
	}{
		{"Nil", nil, true},
		{"Empty", &ApplicationSourceKustomize{}, true},
		{"NamePrefix", &ApplicationSourceKustomize{NamePrefix: "foo"}, false},
		{"NameSuffix", &ApplicationSourceKustomize{NameSuffix: "foo"}, false},
		{"Images", &ApplicationSourceKustomize{Images: []KustomizeImage{""}}, false},
		{"Replicas", &ApplicationSourceKustomize{Replicas: []KustomizeReplica{{Name: "", Count: intstr.FromInt(0)}}}, false},
		{"CommonLabels", &ApplicationSourceKustomize{CommonLabels: map[string]string{"": ""}}, false},
		{"CommonAnnotations", &ApplicationSourceKustomize{CommonAnnotations: map[string]string{"": ""}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.source.IsZero())
		})
	}
}

func TestApplicationSourceJsonnet_IsZero(t *testing.T) {
	tests := []struct {
		name   string
		source *ApplicationSourceJsonnet
		want   bool
	}{
		{"Nil", nil, true},
		{"Empty", &ApplicationSourceJsonnet{}, true},
		{"ExtVars", &ApplicationSourceJsonnet{ExtVars: []JsonnetVar{{}}}, false},
		{"TLAs", &ApplicationSourceJsonnet{TLAs: []JsonnetVar{{}}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.source.IsZero())
		})
	}
}

func TestApplicationSourceDirectory_IsZero(t *testing.T) {
	tests := []struct {
		name   string
		source *ApplicationSourceDirectory
		want   bool
	}{
		{"Nil", nil, true},
		{"Empty", &ApplicationSourceDirectory{}, true},
		{"Recurse", &ApplicationSourceDirectory{Recurse: true}, false},
		{"Jsonnet", &ApplicationSourceDirectory{Jsonnet: ApplicationSourceJsonnet{ExtVars: []JsonnetVar{{}}}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.source.IsZero())
		})
	}
}

func TestApplicationSourcePlugin_IsZero(t *testing.T) {
	tests := []struct {
		name   string
		source *ApplicationSourcePlugin
		want   bool
	}{
		{"Nil", nil, true},
		{"Empty", &ApplicationSourcePlugin{}, true},
		{"Name", &ApplicationSourcePlugin{Name: "foo"}, false},
		{"Env", &ApplicationSourcePlugin{Env: Env{{}}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.source.IsZero())
		})
	}
}

func TestEnvEntry_IsZero(t *testing.T) {
	tests := []struct {
		name string
		env  *EnvEntry
		want bool
	}{
		{"Nil", nil, true},
		{"Empty", &EnvEntry{}, true},
		{"Name", &EnvEntry{Name: "FOO"}, false},
		{"Value", &EnvEntry{Value: "foo"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.env.IsZero())
		})
	}
}

func TestEnv_IsZero(t *testing.T) {
	tests := []struct {
		name string
		e    Env
		want bool
	}{
		{"Empty", Env{}, true},
		{"One", Env{{}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.e.IsZero())
		})
	}
}

func TestEnv_Envsubst(t *testing.T) {
	env := Env{&EnvEntry{"FOO", "bar"}}
	assert.Empty(t, env.Envsubst(""))
	assert.Equal(t, "bar", env.Envsubst("$FOO"))
	assert.Equal(t, "bar", env.Envsubst("${FOO}"))
	assert.Equal(t, "FOO", env.Envsubst("${FOO"))
	assert.Empty(t, env.Envsubst("$BAR"))
	assert.Empty(t, env.Envsubst("${BAR}"))
	assert.Equal(
		t,
		"echo bar; echo ; echo bar; echo ; echo FOO",
		env.Envsubst("echo $FOO; echo $BAR; echo ${FOO}; echo ${BAR}; echo ${FOO"),
	)
}

func TestEnv_Envsubst_Overlap(t *testing.T) {
	env := Env{&EnvEntry{"ARGOCD_APP_NAMESPACE", "default"}, &EnvEntry{"ARGOCD_APP_NAME", "guestbook"}}

	assert.Equal(
		t,
		"namespace: default; name: guestbook",
		env.Envsubst("namespace: $ARGOCD_APP_NAMESPACE; name: $ARGOCD_APP_NAME"),
	)
}

func TestEnv_Environ(t *testing.T) {
	tests := []struct {
		name string
		e    Env
		want []string
	}{
		{"Nil", nil, nil},
		{"Env", Env{{}}, nil},
		{"One", Env{{"FOO", "bar"}}, []string{"FOO=bar"}},
		{"Two", Env{{"FOO", "bar"}, {"FOO", "bar"}}, []string{"FOO=bar", "FOO=bar"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.e.Environ())
		})
	}
}

func TestKustomizeImage_Match(t *testing.T) {
	// no prefix
	assert.False(t, KustomizeImage("foo=1").Match("bar=1"))
	// mismatched delimiter
	assert.False(t, KustomizeImage("foo=1").Match("bar:1"))
	assert.False(t, KustomizeImage("foo:1").Match("bar=1"))
	assert.False(t, KustomizeImage("foobar:2").Match("foo:2"))
	assert.False(t, KustomizeImage("foobar@2").Match("foo@2"))
	// matches
	assert.True(t, KustomizeImage("foo=1").Match("foo=2"))
	assert.True(t, KustomizeImage("foo:1").Match("foo:2"))
	assert.True(t, KustomizeImage("foo@1").Match("foo@2"))
	assert.True(t, KustomizeImage("nginx").Match("nginx"))

	// registry with port
	assert.False(t, KustomizeImage("localhost:5000/foo:1").Match("localhost:5000/bar:2"))
	assert.False(t, KustomizeImage("registry.example.com:5000/team/foo:1.0").Match("registry.example.com:5000/team/bar:1.0"))
	assert.True(t, KustomizeImage("localhost:5000/foo:1").Match("localhost:5000/foo:2"))
	assert.True(t, KustomizeImage("registry.example.com:5000/team/bar:1.0").Match("registry.example.com:5000/team/bar:2.0"))
	assert.True(t, KustomizeImage("registry.example.com:5000/team/bar").Match("registry.example.com:5000/team/bar:2.0"))

	// tag vs digest
	assert.True(t, KustomizeImage("nginx:1.25").Match("nginx@sha256:12345"))
	assert.True(t, KustomizeImage("registry.example.com:5000/team/bar:1.0").Match("registry.example.com:5000/team/bar@sha256:12345"))
}

func TestApplicationSourceKustomize_MergeImage(t *testing.T) {
	t.Run("Add", func(t *testing.T) {
		k := ApplicationSourceKustomize{Images: KustomizeImages{}}
		k.MergeImage("foo=1")
		assert.Equal(t, KustomizeImages{"foo=1"}, k.Images)
	})
	t.Run("Replace", func(t *testing.T) {
		k := ApplicationSourceKustomize{Images: KustomizeImages{"foo=1"}}
		k.MergeImage("foo=2")
		assert.Equal(t, KustomizeImages{"foo=2"}, k.Images)
	})
	t.Run("ReplaceWithRegistryPort", func(t *testing.T) {
		k := ApplicationSourceKustomize{Images: KustomizeImages{
			"registry.example.com:5000/team/foo:1.0",
			"registry.example.com:5000/team/bar:1.0",
		}}
		k.MergeImage("registry.example.com:5000/team/bar:2.0")
		assert.Equal(t, KustomizeImages{
			"registry.example.com:5000/team/foo:1.0",
			"registry.example.com:5000/team/bar:2.0",
		}, k.Images)
	})
	t.Run("ReplaceTagWithDigest", func(t *testing.T) {
		k := ApplicationSourceKustomize{Images: KustomizeImages{
			"nginx:1.25",
		}}
		k.MergeImage("nginx@sha256:12345")
		assert.Equal(t, KustomizeImages{
			"nginx@sha256:12345",
		}, k.Images)
	})
}

func TestSyncWindows_HasWindows(t *testing.T) {
	t.Run("True", func(t *testing.T) {
		proj := newTestProjectWithSyncWindows()
		assert.True(t, proj.Spec.SyncWindows.HasWindows())
	})
	t.Run("False", func(t *testing.T) {
		proj := newTestProjectWithSyncWindows()
		err := proj.Spec.DeleteWindow(0)
		require.NoError(t, err)
		assert.False(t, proj.Spec.SyncWindows.HasWindows())
	})
}

func TestSyncWindows_Active(t *testing.T) {
	t.Run("WithTestProject", func(t *testing.T) {
		proj := newTestProjectWithSyncWindows()
		activeWindows, err := proj.Spec.SyncWindows.Active()
		require.NoError(t, err)
		assert.Len(t, *activeWindows, 1)
	})

	syncWindow := func(kind string, schedule string, duration string, timeZone string) *InlineSyncWindow {
		return &InlineSyncWindow{
			Kind:         kind,
			Schedule:     schedule,
			Duration:     duration,
			Applications: []string{},
			Namespaces:   []string{},
			TimeZone:     timeZone,
		}
	}

	timeWithHour := func(hour int, location *time.Location) time.Time {
		now := time.Now()
		return time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, location)
	}

	utcM4Zone := time.FixedZone("UTC-4", -4*60*60)

	tests := []struct {
		name           string
		syncWindow     SyncWindows
		currentTime    time.Time
		matchingIndex  int
		expectedLength int
		isErr          bool
	}{
		{
			name: "MatchFirst",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", ""),
				syncWindow("allow", "* 14 * * *", "2h", ""),
			},
			currentTime:    timeWithHour(11, time.UTC),
			matchingIndex:  0,
			expectedLength: 1,
		},
		{
			name: "MatchSecond",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", ""),
				syncWindow("allow", "* 14 * * *", "2h", ""),
			},
			currentTime:    timeWithHour(15, time.UTC),
			matchingIndex:  1,
			expectedLength: 1,
		},
		{
			name: "MatchBoth",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "3h", ""),
				syncWindow("allow", "* 11 * * *", "3h", ""),
			},
			currentTime:    timeWithHour(12, time.UTC),
			expectedLength: 2,
		},
		{
			name: "MatchNone",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", ""),
				syncWindow("allow", "* 14 * * *", "2h", ""),
			},
			currentTime:    timeWithHour(17, time.UTC),
			expectedLength: 0,
		},
		{
			name: "MatchFirst-NonUTC",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", ""),
				syncWindow("allow", "* 14 * * *", "2h", ""),
			},
			currentTime:    timeWithHour(11-4, utcM4Zone), // 11AM UTC is 7AM EDT
			matchingIndex:  0,
			expectedLength: 1,
		},
		{
			name: "MatchSecond-NonUTC",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", ""),
				syncWindow("allow", "* 14 * * *", "2h", ""),
			},
			currentTime:    timeWithHour(15-4, utcM4Zone),
			matchingIndex:  1,
			expectedLength: 1,
		},
		{
			name: "MatchNone-NonUTC",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", ""),
				syncWindow("allow", "* 14 * * *", "2h", ""),
			},
			currentTime:    timeWithHour(17-4, utcM4Zone),
			expectedLength: 0,
		},
		{
			name: "MatchFirst-TimeZoneSpecified",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", "America/New_York"),
				syncWindow("allow", "* 14 * * *", "2h", "America/New_York"),
			},
			currentTime:    timeWithHour(16, time.UTC),
			matchingIndex:  0,
			expectedLength: 1,
		},
		{
			name: "MatchSecond-TimeZoneSpecified",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", "America/New_York"),
				syncWindow("allow", "* 14 * * *", "2h", "America/New_York"),
			},
			currentTime:    timeWithHour(20, time.UTC),
			matchingIndex:  1,
			expectedLength: 1,
		},
		{
			name: "MatchNone-TimeZoneSpecified",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", "America/New_York"),
				syncWindow("allow", "* 14 * * *", "2h", "America/New_York"),
			},
			currentTime:    timeWithHour(22, time.UTC),
			expectedLength: 0,
		},
		{
			name: "MatchFirst-PositiveTimeZoneSpecified",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 8 * * *", "2h", "Asia/Dhaka"),
				syncWindow("allow", "* 12 * * *", "2h", "Asia/Dhaka"),
			},
			currentTime:    timeWithHour(3, time.UTC),
			matchingIndex:  0,
			expectedLength: 1,
		},
		{
			name: "MatchNone-InvalidSchedule",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * 7", "3h", ""),
				syncWindow("allow", "* 11 * * 7", "3h", ""),
			},
			currentTime:    timeWithHour(12, time.UTC),
			expectedLength: 0,
			isErr:          true,
		},
		{
			name: "MatchNone-InvalidDuration",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "3a", ""),
				syncWindow("allow", "* 11 * * *", "3a", ""),
			},
			currentTime:    timeWithHour(12, time.UTC),
			expectedLength: 0,
			isErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.syncWindow.active(tt.currentTime)
			if tt.isErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if result == nil {
				result = &SyncWindows{}
			}
			assert.Len(t, *result, tt.expectedLength)

			if len(*result) == 1 {
				assert.Equal(t, tt.syncWindow[tt.matchingIndex], (*result)[0])
			}
		})
	}
}

func TestSyncWindows_InactiveAllows(t *testing.T) {
	t.Run("WithTestProject", func(t *testing.T) {
		proj := newTestProjectWithSyncWindows()
		proj.Spec.SyncWindows[0].Schedule = "0 0 1 1 1"
		inactiveAllowWindows, err := proj.Spec.SyncWindows.InactiveAllows()
		require.NoError(t, err)
		assert.Len(t, *inactiveAllowWindows, 1)
	})

	syncWindow := func(kind string, schedule string, duration string, timeZone string) *InlineSyncWindow {
		return &InlineSyncWindow{
			Kind:         kind,
			Schedule:     schedule,
			Duration:     duration,
			Applications: []string{},
			Namespaces:   []string{},
			TimeZone:     timeZone,
		}
	}

	timeWithHour := func(hour int, location *time.Location) time.Time {
		now := time.Now()
		return time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, location)
	}

	utcM4Zone := time.FixedZone("UTC-4", -4*60*60)

	tests := []struct {
		name           string
		syncWindow     SyncWindows
		currentTime    time.Time
		matchingIndex  int
		expectedLength int
		isErr          bool
	}{
		{
			name: "MatchFirst",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", ""),
				syncWindow("allow", "* 5 * * *", "2h", ""),
			},
			currentTime:    timeWithHour(6, time.UTC),
			matchingIndex:  0,
			expectedLength: 1,
		},
		{
			name: "MatchSecond",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", ""),
				syncWindow("allow", "* 14 * * *", "2h", ""),
			},
			currentTime:    timeWithHour(11, time.UTC),
			matchingIndex:  1,
			expectedLength: 1,
		},
		{
			name: "MatchBoth",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", ""),
				syncWindow("allow", "* 14 * * *", "2h", ""),
			},
			currentTime:    timeWithHour(17, time.UTC),
			expectedLength: 2,
		},
		{
			name: "MatchNone",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "4h", ""),
				syncWindow("allow", "* 11 * * *", "4h", ""),
			},
			currentTime:    timeWithHour(12, time.UTC),
			expectedLength: 0,
		},
		{
			name: "MatchFirst-NonUTC",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", ""),
				syncWindow("allow", "* 5 * * *", "2h", ""),
			},
			currentTime:    timeWithHour(6-4, utcM4Zone), // 6AM UTC is 2AM EDT
			matchingIndex:  0,
			expectedLength: 1,
		},
		{
			name: "MatchSecond-NonUTC",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", ""),
				syncWindow("allow", "* 14 * * *", "2h", ""),
			},
			currentTime:    timeWithHour(11-4, utcM4Zone),
			matchingIndex:  1,
			expectedLength: 1,
		},
		{
			name: "MatchBoth-NonUTC",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", ""),
				syncWindow("allow", "* 14 * * *", "2h", ""),
			},
			currentTime:    timeWithHour(17-4, utcM4Zone),
			expectedLength: 2,
		},
		{
			name: "MatchNone-NonUTC",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "4h", ""),
				syncWindow("allow", "* 11 * * *", "4h", ""),
			},
			currentTime:    timeWithHour(12-4, utcM4Zone),
			expectedLength: 0,
		},
		{
			name: "MatchFirst-TimeZoneSpecified",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", "America/New_York"),
				syncWindow("allow", "* 5 * * *", "2h", "America/New_York"),
			},
			currentTime:    timeWithHour(11, time.UTC), // 6AM UTC is 2AM EDT
			matchingIndex:  0,
			expectedLength: 1,
		},
		{
			name: "MatchSecond-TimeZoneSpecified",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", "America/New_York"),
				syncWindow("allow", "* 14 * * *", "2h", "America/New_York"),
			},
			currentTime:    timeWithHour(16, time.UTC),
			matchingIndex:  1,
			expectedLength: 1,
		},
		{
			name: "MatchBoth-TimeZoneSpecified",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2h", "America/New_York"),
				syncWindow("allow", "* 14 * * *", "2h", "America/New_York"),
			},
			currentTime:    timeWithHour(6, time.UTC),
			expectedLength: 2,
		},
		{
			name: "MatchNone-TimeZoneSpecified",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "4h", ""),
				syncWindow("allow", "* 11 * * *", "4h", ""),
			},
			currentTime:    timeWithHour(12, time.UTC),
			expectedLength: 0,
		},
		{
			name: "MatchFirst-PositiveTimeZoneSpecified",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 8 * * *", "2h", "Asia/Dhaka"),
				syncWindow("allow", "* 12 * * *", "2h", "Asia/Dhaka"),
			},
			currentTime:    timeWithHour(7, time.UTC),
			matchingIndex:  0,
			expectedLength: 1,
		},
		{
			name: "MatchNone-InvalidSchedule",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * 7", "2h", ""),
			},
			currentTime:    timeWithHour(17, time.UTC),
			expectedLength: 0,
			isErr:          true,
		},
		{
			name: "MatchNone-InvalidDuration",
			syncWindow: SyncWindows{
				syncWindow("allow", "* 10 * * *", "2a", ""),
			},
			currentTime:    timeWithHour(17, time.UTC),
			expectedLength: 0,
			isErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.syncWindow.inactiveAllows(tt.currentTime)
			if tt.isErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if result == nil {
				result = &SyncWindows{}
			}
			assert.Len(t, *result, tt.expectedLength)

			if len(*result) == 1 {
				assert.Equal(t, tt.syncWindow[tt.matchingIndex], (*result)[0])
			}
		})
	}
}

func TestAppProjectSpec_AddWindow(t *testing.T) {
	proj := newTestProjectWithSyncWindows()
	tests := []struct {
		name        string
		p           *AppProject
		k           string
		s           string
		d           string
		a           []string
		n           []string
		c           []string
		m           bool
		t           string
		o           bool
		description string
		want        string
	}{
		{"MissingKind", proj, "", "* * * * *", "11", []string{"app1"}, []string{}, []string{}, false, "error", false, "", ""},
		{"MissingSchedule", proj, "allow", "", "", []string{"app1"}, []string{}, []string{}, false, "error", false, "", ""},
		{"MissingDuration", proj, "allow", "* * * * *", "", []string{"app1"}, []string{}, []string{}, false, "error", false, "", ""},
		{"BadSchedule", proj, "allow", "* * *", "1h", []string{"app1"}, []string{}, []string{}, false, "error", false, "", ""},
		{"BadDuration", proj, "deny", "* * * * *", "33mm", []string{"app1"}, []string{}, []string{}, false, "error", false, "", ""},
		{"WorkingApplication", proj, "allow", "1 * * * *", "1h", []string{"app1"}, []string{}, []string{}, false, "noError", false, "", ""},
		{"WorkingNamespace", proj, "deny", "3 * * * *", "1h", []string{}, []string{}, []string{"cluster"}, false, "noError", false, "", ""},
		{"WorkeringDescription", proj, "deny", "3 * * * *", "1h", []string{}, []string{}, []string{"cluster"}, false, "noError", false, "description", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			switch tt.want {
			case "error":
				require.Error(t, tt.p.Spec.AddWindow(tt.k, tt.s, tt.d, tt.a, tt.n, tt.c, tt.m, tt.t, tt.o, tt.description, false))
			case "noError":
				require.NoError(t, tt.p.Spec.AddWindow(tt.k, tt.s, tt.d, tt.a, tt.n, tt.c, tt.m, tt.t, tt.o, tt.description, false))
				require.NoError(t, tt.p.Spec.DeleteWindow(0))
			}
		})
	}
}

func TestAppProject_EffectiveSourceIntegrity(t *testing.T) {
	sourceIntegrity := func(repo string, mode SourceIntegrityGitPolicyGPGMode, keys ...string) *SourceIntegrity {
		return &SourceIntegrity{
			Git: &SourceIntegrityGit{
				Policies: []*SourceIntegrityGitPolicy{{
					Repos: []SourceIntegrityGitPolicyRepo{{URL: repo}},
					GPG: &SourceIntegrityGitPolicyGPG{
						Mode: mode,
						Keys: keys,
					},
				}},
			},
		}
	}
	tests := []struct {
		name     string
		spec     AppProjectSpec
		expected *SourceIntegrity
	}{
		{
			name:     "no old, no new",
			spec:     AppProjectSpec{},
			expected: nil,
		}, {
			name: "no old, new unchanged",
			spec: AppProjectSpec{
				SourceIntegrity: sourceIntegrity("https://github.com/*", SourceIntegrityGitPolicyGPGModeStrict, "FOO"),
			},
			expected: sourceIntegrity("https://github.com/*", SourceIntegrityGitPolicyGPGModeStrict, "FOO"),
		}, {
			name: "old, no new",
			spec: AppProjectSpec{
				SignatureKeys: []SignatureKey{{"LEGACY"}, {"KEYS"}, {"FOUND"}},
			},
			expected: sourceIntegrity("*", SourceIntegrityGitPolicyGPGModeHead, "LEGACY", "KEYS", "FOUND"),
		}, {
			name: "old ignored, replaced",
			spec: AppProjectSpec{
				SignatureKeys:   []SignatureKey{{"LEGACY"}, {"KEYS"}, {"FOUND"}},
				SourceIntegrity: sourceIntegrity("https://github.com/*", SourceIntegrityGitPolicyGPGModeStrict, "NEW_KEY"),
			},
			expected: sourceIntegrity("https://github.com/*", SourceIntegrityGitPolicyGPGModeStrict, "NEW_KEY"),
		}, {
			name: "old, not using Git checks",
			spec: AppProjectSpec{
				SignatureKeys:   []SignatureKey{{KeyID: "LEGACY_KEY"}},
				SourceIntegrity: &SourceIntegrity{}, // Once something non-git is supported, needs checking they merge
			},
			expected: sourceIntegrity("*", SourceIntegrityGitPolicyGPGModeHead, "LEGACY_KEY"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			appProj := &AppProject{Spec: tt.spec, Name: "sut"}
			assert.Equal(t, tt.expected, appProj.EffectiveSourceIntegrity())
		})
	}
}

func TestAppProjectSpecWindowWithDescription(t *testing.T) {
	proj := newTestProjectWithSyncWindows()
	require.NoError(t, proj.Spec.AddWindow("allow", "* * * * *", "1h", []string{"app1"}, []string{}, []string{}, false, "error", false, "Ticket AAAAA", false))
	require.Equal(t, "Ticket AAAAA", proj.Spec.SyncWindows[1].Description)

	require.NoError(t, proj.Spec.SyncWindows[1].Update("", "", []string{}, []string{}, []string{}, "", "Ticket BBBBB"))
	require.Equal(t, "Ticket BBBBB", proj.Spec.SyncWindows[1].Description)

	require.Error(t, proj.Spec.SyncWindows[1].Update("", "", []string{}, []string{}, []string{}, "", ""))
}

func TestAppProjectSpec_DeleteWindow(t *testing.T) {
	proj := newTestProjectWithSyncWindows()
	window2 := &InlineSyncWindow{Schedule: "1 * * * *", Duration: "2h"}
	proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, window2)
	t.Run("CannotFind", func(t *testing.T) {
		err := proj.Spec.DeleteWindow(3)
		require.Error(t, err)
		assert.Len(t, proj.Spec.SyncWindows, 2)
	})
	t.Run("Delete", func(t *testing.T) {
		err := proj.Spec.DeleteWindow(0)
		require.NoError(t, err)
		assert.Len(t, proj.Spec.SyncWindows, 1)
	})
}

func TestSyncWindows_Matches(t *testing.T) {
	proj := newTestProjectWithSyncWindows()
	app := newTestApp()
	t.Run("MatchNamespace", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Namespaces = []string{"default"}
		proj.Spec.SyncWindows[0].Clusters = nil
		proj.Spec.SyncWindows[0].Applications = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Namespaces = nil
	})
	t.Run("MatchCluster", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Clusters = []string{"cluster1"}
		proj.Spec.SyncWindows[0].Namespaces = nil
		proj.Spec.SyncWindows[0].Applications = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Clusters = nil
	})
	t.Run("MatchClusterName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Clusters = []string{"clusterName"}
		proj.Spec.SyncWindows[0].Namespaces = nil
		proj.Spec.SyncWindows[0].Applications = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Clusters = nil
	})
	t.Run("MatchAppName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-app"}
		proj.Spec.SyncWindows[0].Namespaces = nil
		proj.Spec.SyncWindows[0].Clusters = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
	})
	t.Run("MatchAppNameAndNamespace", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-app"}
		proj.Spec.SyncWindows[0].Namespaces = []string{"default"}
		proj.Spec.SyncWindows[0].Clusters = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
		proj.Spec.SyncWindows[0].Namespaces = nil
	})
	t.Run("MatchAppNameAndClusterName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-app"}
		proj.Spec.SyncWindows[0].Clusters = []string{"clusterName"}
		proj.Spec.SyncWindows[0].Namespaces = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
		proj.Spec.SyncWindows[0].Clusters = nil
	})
	t.Run("MatchNamespaceAndClusterName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Namespaces = []string{"default"}
		proj.Spec.SyncWindows[0].Clusters = []string{"clusterName"}
		proj.Spec.SyncWindows[0].Applications = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Namespaces = nil
		proj.Spec.SyncWindows[0].Clusters = nil
	})
	t.Run("MatchAppNameAndNamespaceAndClusterName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-app"}
		proj.Spec.SyncWindows[0].Namespaces = []string{"default"}
		proj.Spec.SyncWindows[0].Clusters = []string{"clusterName"}
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
		proj.Spec.SyncWindows[0].Namespaces = nil
		proj.Spec.SyncWindows[0].Clusters = nil
	})
	t.Run("MatchWildcardAppName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-*"}
		proj.Spec.SyncWindows[0].Clusters = nil
		proj.Spec.SyncWindows[0].Namespaces = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
	})
	t.Run("MatchWildcardAppNameAndNamespace", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-*"}
		proj.Spec.SyncWindows[0].Namespaces = []string{"default"}
		proj.Spec.SyncWindows[0].Clusters = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
		proj.Spec.SyncWindows[0].Namespaces = nil
	})
	t.Run("MatchWildcardAppNameAndWildcardClusterName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-*"}
		proj.Spec.SyncWindows[0].Clusters = []string{"clusterN*"}
		proj.Spec.SyncWindows[0].Namespaces = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
		proj.Spec.SyncWindows[0].Clusters = nil
	})
	t.Run("NoMatch", func(t *testing.T) {
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Nil(t, windows)
	})
}

func TestSyncWindows_Matches_AND_Operator(t *testing.T) {
	proj := newTestProjectWithSyncWindowsAndOperator()
	app := newTestApp()
	t.Run("MatchNamespace", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Namespaces = []string{"default"}
		proj.Spec.SyncWindows[0].Clusters = nil
		proj.Spec.SyncWindows[0].Applications = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Namespaces = nil
	})
	t.Run("MatchCluster", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Clusters = []string{"cluster1"}
		proj.Spec.SyncWindows[0].Namespaces = nil
		proj.Spec.SyncWindows[0].Applications = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Clusters = nil
	})
	t.Run("MatchClusterName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Clusters = []string{"clusterName"}
		proj.Spec.SyncWindows[0].Namespaces = nil
		proj.Spec.SyncWindows[0].Applications = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Clusters = nil
	})
	t.Run("MatchAppName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-app"}
		proj.Spec.SyncWindows[0].Namespaces = nil
		proj.Spec.SyncWindows[0].Clusters = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
	})
	t.Run("MatchAppNameAndNamespace", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-app"}
		proj.Spec.SyncWindows[0].Namespaces = []string{"default"}
		proj.Spec.SyncWindows[0].Clusters = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
		proj.Spec.SyncWindows[0].Namespaces = nil
	})
	t.Run("MatchAppNameAndClusterName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-app"}
		proj.Spec.SyncWindows[0].Clusters = []string{"clusterName"}
		proj.Spec.SyncWindows[0].Namespaces = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
		proj.Spec.SyncWindows[0].Clusters = nil
	})
	t.Run("MatchNamespaceAndClusterName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Namespaces = []string{"default"}
		proj.Spec.SyncWindows[0].Clusters = []string{"clusterName"}
		proj.Spec.SyncWindows[0].Applications = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Namespaces = nil
		proj.Spec.SyncWindows[0].Clusters = nil
	})
	t.Run("MatchAppNameAndNamespaceAndClusterName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-app"}
		proj.Spec.SyncWindows[0].Namespaces = []string{"default"}
		proj.Spec.SyncWindows[0].Clusters = []string{"clusterName"}
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
		proj.Spec.SyncWindows[0].Namespaces = nil
		proj.Spec.SyncWindows[0].Clusters = nil
	})
	t.Run("MatchWildcardAppName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-*"}
		proj.Spec.SyncWindows[0].Clusters = nil
		proj.Spec.SyncWindows[0].Namespaces = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
	})
	t.Run("MatchWildcardAppNameAndNamespace", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-*"}
		proj.Spec.SyncWindows[0].Namespaces = []string{"default"}
		proj.Spec.SyncWindows[0].Clusters = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
		proj.Spec.SyncWindows[0].Namespaces = nil
	})
	t.Run("MatchWildcardAppNameAndWildcardClusterName", func(t *testing.T) {
		proj.Spec.SyncWindows[0].Applications = []string{"test-*"}
		proj.Spec.SyncWindows[0].Clusters = []string{"clusterN*"}
		proj.Spec.SyncWindows[0].Namespaces = nil
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Len(t, *windows, 1)
		proj.Spec.SyncWindows[0].Applications = nil
		proj.Spec.SyncWindows[0].Clusters = nil
	})
	t.Run("NoMatch", func(t *testing.T) {
		windows := proj.Spec.SyncWindows.Matches(app)
		assert.Nil(t, windows)
	})
}

func TestSyncWindows_CanSync(t *testing.T) {
	t.Run("will allow manual sync if inactive-deny-window set with manual true", func(t *testing.T) {
		// given
		proj := newProjectBuilder().withInactiveDenyWindow(true).build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.True(t, canSync)
	})
	t.Run("will allow manual sync if inactive-deny-window set with manual false", func(t *testing.T) {
		// given
		proj := newProjectBuilder().withInactiveDenyWindow(false).build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.True(t, canSync)
	})
	t.Run("will deny manual sync if one inactive-allow-windows set with manual false", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withInactiveAllowWindow(true).
			withInactiveAllowWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will allow manual sync if on active-allow-window set with manual true", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveAllowWindow(true).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.True(t, canSync)
	})
	t.Run("will allow manual sync if on active-allow-window set with manual false", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveAllowWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.True(t, canSync)
	})
	t.Run("will allow auto sync if on active-allow-window", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveAllowWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(false, nil)

		// then
		require.NoError(t, err)
		assert.True(t, canSync)
	})
	t.Run("will allow manual sync active-allow and inactive-deny", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveAllowWindow(false).
			withInactiveDenyWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.True(t, canSync)
	})
	t.Run("will allow auto sync active-allow and inactive-deny", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveAllowWindow(false).
			withInactiveDenyWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(false, nil)

		// then
		require.NoError(t, err)
		assert.True(t, canSync)
	})
	t.Run("will deny manual sync inactive-allow", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withInactiveAllowWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will deny auto sync inactive-allow", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withInactiveAllowWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(false, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will allow manual sync inactive-allow with ManualSync enabled", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withInactiveAllowWindow(true).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.True(t, canSync)
	})
	t.Run("will deny auto sync inactive-allow with ManualSync enabled", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withInactiveAllowWindow(true).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(false, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will deny manual sync with inactive-allow and inactive-deny", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withInactiveAllowWindow(false).
			withInactiveDenyWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will deny auto sync with inactive-allow and inactive-deny", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withInactiveAllowWindow(false).
			withInactiveDenyWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(false, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will allow auto sync with active-allow and inactive-allow", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveAllowWindow(false).
			withInactiveAllowWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(false, nil)

		// then
		require.NoError(t, err)
		assert.True(t, canSync)
	})
	t.Run("will deny manual sync with active-deny", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveDenyWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will deny auto sync with active-deny", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveDenyWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(false, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will allow manual sync with active-deny with ManualSync enabled", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveDenyWindow(true).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.True(t, canSync)
	})
	t.Run("will deny auto sync with active-deny with ManualSync enabled", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveDenyWindow(true).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(false, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will deny manual sync with many active-deny having one with ManualSync disabled", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveDenyWindow(true).
			withActiveDenyWindow(true).
			withActiveDenyWindow(true).
			withActiveDenyWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will deny auto sync with many active-deny having one with ManualSync disabled", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveDenyWindow(true).
			withActiveDenyWindow(true).
			withActiveDenyWindow(true).
			withActiveDenyWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(false, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will deny manual sync with active-deny and active-allow windows with ManualSync disabled", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveAllowWindow(false).
			withActiveDenyWindow(false).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will allow manual sync with active-deny and active-allow windows with ManualSync enabled", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveAllowWindow(false).
			withActiveDenyWindow(true).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.NoError(t, err)
		assert.True(t, canSync)
	})
	t.Run("will deny auto sync with active-deny and active-allow windows with ManualSync enabled", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withActiveAllowWindow(false).
			withActiveDenyWindow(true).
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(false, nil)

		// then
		require.NoError(t, err)
		assert.False(t, canSync)
	})
	t.Run("will deny and return error with invalid windows", func(t *testing.T) {
		// given
		proj := newProjectBuilder().
			withInvalidWindows().
			build()

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(false, nil)

		// then
		require.Error(t, err)
		assert.False(t, canSync)
	})
	t.Run("will return error when inactive-allow has invalid schedule", func(t *testing.T) {
		// given
		proj := newTestProject()
		// Add an inactive allow window with invalid cron schedule
		invalidWindow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     "invalid-cron-schedule",
			Duration:     "1h",
			Applications: []string{"app1"},
			Namespaces:   []string{"public"},
			ManualSync:   false,
		}
		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, invalidWindow)

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid sync windows")
		assert.Contains(t, err.Error(), "cannot parse schedule")
		assert.False(t, canSync)
	})
	t.Run("will return error when inactive-allow has invalid duration", func(t *testing.T) {
		// given
		proj := newTestProject()
		// Add an inactive allow window with invalid duration
		invalidWindow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     inactiveCronSchedule(),
			Duration:     "invalid-duration",
			Applications: []string{"app1"},
			Namespaces:   []string{"public"},
			ManualSync:   false,
		}
		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, invalidWindow)

		// when
		canSync, err := proj.Spec.SyncWindows.CanSync(true, nil)

		// then
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid sync windows")
		assert.Contains(t, err.Error(), "cannot parse duration")
		assert.False(t, canSync)
	})
}

func TestSyncWindows_hasDeny(t *testing.T) {
	t.Run("True", func(t *testing.T) {
		proj := newTestProjectWithSyncWindows()
		deny := &InlineSyncWindow{Kind: "deny"}
		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, deny)
		hasDeny, manualEnabled := proj.Spec.SyncWindows.hasDeny()
		assert.True(t, hasDeny)
		assert.False(t, manualEnabled)
	})
	t.Run("TrueManualEnabled", func(t *testing.T) {
		proj := newTestProjectWithSyncWindows()
		deny := &InlineSyncWindow{Kind: "deny", ManualSync: true}
		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, deny)
		hasDeny, manualEnabled := proj.Spec.SyncWindows.hasDeny()
		assert.True(t, hasDeny)
		assert.True(t, manualEnabled)
	})
	t.Run("False", func(t *testing.T) {
		proj := newTestProjectWithSyncWindows()
		hasDeny, manualEnabled := proj.Spec.SyncWindows.hasDeny()
		assert.False(t, hasDeny)
		assert.False(t, manualEnabled)
	})
}

func TestSyncWindows_partition(t *testing.T) {
	// Always/never active, so the partition does not depend on the wall clock.
	always := func(kind string) *InlineSyncWindow {
		return &InlineSyncWindow{Kind: kind, Schedule: "* * * * *", Duration: "24h", Applications: []string{"*"}}
	}
	never := func(kind string) *InlineSyncWindow {
		return &InlineSyncWindow{Kind: kind, Schedule: "* * * * *", Duration: "0s", Applications: []string{"*"}}
	}

	t.Run("NoWindows", func(t *testing.T) {
		var windows SyncWindows
		active, inactiveAllows, err := windows.partition(time.Now())
		require.NoError(t, err)
		assert.Nil(t, active)
		assert.Nil(t, inactiveAllows)
	})

	t.Run("SplitsActiveFromInactiveAllows", func(t *testing.T) {
		windows := SyncWindows{always("allow"), always("deny"), never("allow"), never("deny")}
		active, inactiveAllows, err := windows.partition(time.Now())
		require.NoError(t, err)
		require.NotNil(t, active)
		assert.Len(t, *active, 2)
		// Inactive deny windows are not reported: only allow windows block.
		require.NotNil(t, inactiveAllows)
		require.Len(t, *inactiveAllows, 1)
		assert.Equal(t, "allow", (*inactiveAllows)[0].Kind)
	})

	t.Run("MatchesActiveAndInactiveAllows", func(t *testing.T) {
		windows := SyncWindows{always("allow"), always("deny"), never("allow"), never("deny")}
		now := time.Now()

		active, inactiveAllows, err := windows.partition(now)
		require.NoError(t, err)

		expectedActive, err := windows.active(now)
		require.NoError(t, err)
		expectedInactiveAllows, err := windows.inactiveAllows(now)
		require.NoError(t, err)

		assert.Equal(t, expectedActive, active)
		assert.Equal(t, expectedInactiveAllows, inactiveAllows)
	})

	t.Run("InvalidSchedule", func(t *testing.T) {
		windows := SyncWindows{{Kind: "allow", Schedule: "not a cron spec", Duration: "1h"}}
		_, _, err := windows.partition(time.Now())
		require.ErrorContains(t, err, "cannot parse schedule")
	})

	t.Run("InvalidDuration", func(t *testing.T) {
		windows := SyncWindows{{Kind: "allow", Schedule: "* * * * *", Duration: "not a duration"}}
		_, _, err := windows.partition(time.Now())
		require.ErrorContains(t, err, "cannot parse duration")
	})
}

func TestSyncWindows_canSyncWithActiveKinds(t *testing.T) {
	always := func(kind string) *InlineSyncWindow {
		return &InlineSyncWindow{Kind: kind, Schedule: "* * * * *", Duration: "24h", Applications: []string{"*"}}
	}
	never := func(kind string) *InlineSyncWindow {
		return &InlineSyncWindow{Kind: kind, Schedule: "* * * * *", Duration: "0s", Applications: []string{"*"}}
	}

	cases := []struct {
		name        string
		windows     SyncWindows
		canSync     bool
		allowActive bool
		denyActive  bool
	}{
		{name: "NoWindows", windows: nil, canSync: true},
		{name: "ActiveAllow", windows: SyncWindows{always("allow")}, canSync: true, allowActive: true},
		{name: "ActiveDeny", windows: SyncWindows{always("deny")}, canSync: false, denyActive: true},
		{name: "ActiveAllowAndDeny", windows: SyncWindows{always("allow"), always("deny")}, canSync: false, allowActive: true, denyActive: true},
		{name: "InactiveAllowBlocks", windows: SyncWindows{never("allow")}, canSync: false},
		{name: "InactiveDenyAllows", windows: SyncWindows{never("deny")}, canSync: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			canSync, allowActive, denyActive, err := c.windows.canSyncWithActiveKinds(false, nil)
			require.NoError(t, err)
			assert.Equal(t, c.canSync, canSync)
			assert.Equal(t, c.allowActive, allowActive)
			assert.Equal(t, c.denyActive, denyActive)

			// Must not drift from CanSync, which actually gates the sync.
			expected, err := c.windows.CanSync(false, nil)
			require.NoError(t, err)
			assert.Equal(t, expected, canSync)
		})
	}

	t.Run("InvalidSchedule", func(t *testing.T) {
		windows := SyncWindows{{Kind: "allow", Schedule: "not a cron spec", Duration: "1h"}}
		canSync, allowActive, denyActive, err := windows.canSyncWithActiveKinds(false, nil)
		require.ErrorContains(t, err, "cannot parse schedule")
		assert.False(t, canSync)
		assert.False(t, allowActive)
		assert.False(t, denyActive)
	})
}

// The evaluator exists only to avoid re-resolving schedules per application, so
// what matters is that it agrees with the direct path on every window shape.
func TestSyncWindowEvaluator(t *testing.T) {
	window := func(kind, duration string, apps ...string) *InlineSyncWindow {
		if len(apps) == 0 {
			apps = []string{"*"}
		}
		return &InlineSyncWindow{Kind: kind, Schedule: "* * * * *", Duration: duration, Applications: apps}
	}
	// Duration "0s" is never active: schedule.Next(currentTime) is always
	// strictly after currentTime. "24h" is always active.
	active := func(kind string, apps ...string) *InlineSyncWindow { return window(kind, "24h", apps...) }
	inactive := func(kind string, apps ...string) *InlineSyncWindow { return window(kind, "0s", apps...) }

	app := &Application{Name: "my-app", Namespace: "argocd"}

	cases := map[string]SyncWindows{
		"NoWindows":              nil,
		"ActiveAllow":            {active("allow")},
		"ActiveDeny":             {active("deny")},
		"ActiveAllowAndDeny":     {active("allow"), active("deny")},
		"InactiveAllow":          {inactive("allow")},
		"InactiveDeny":           {inactive("deny")},
		"InactiveAllowAndActive": {inactive("allow"), active("allow")},
		"NonMatching":            {active("deny", "some-other-app")},
		"MatchingAndNot":         {active("deny", "some-other-app"), inactive("allow", "my-app")},
		"Mixed":                  {active("allow"), inactive("allow"), active("deny", "some-other-app"), inactive("deny")},
	}

	for name, windows := range cases {
		t.Run(name, func(t *testing.T) {
			evaluator, err := windows.Evaluator(time.Now())
			require.NoError(t, err)

			canSync, allowActive, denyActive, err := evaluator.CanSyncWithActiveKinds(app)
			require.NoError(t, err)

			expectedCanSync, expectedAllow, expectedDeny, err := windows.Matches(app).canSyncWithActiveKinds(false, nil)
			require.NoError(t, err)

			assert.Equal(t, expectedCanSync, canSync, "canSync")
			assert.Equal(t, expectedAllow, allowActive, "allowActive")
			assert.Equal(t, expectedDeny, denyActive, "denyActive")
		})
	}

	// A malformed window is reported once when the evaluator is built, rather
	// than once per application.
	t.Run("MalformedWindowIsReportedAtBuild", func(t *testing.T) {
		windows := SyncWindows{{Kind: "allow", Schedule: "not a cron spec", Duration: "1h", Applications: []string{"*"}}}
		evaluator, err := windows.Evaluator(time.Now())
		require.ErrorContains(t, err, "cannot parse schedule")
		require.NotNil(t, evaluator, "the evaluator stays usable for the applications the window does not match")

		// The application matches it, so it fails closed.
		canSync, _, _, err := evaluator.CanSyncWithActiveKinds(app)
		require.ErrorContains(t, err, "cannot parse schedule")
		assert.False(t, canSync)
	})

	// A malformed window must only block the applications it matches: the
	// controller's own gate parses the matched windows and no others, so
	// failing the whole project would make the metric disagree with it.
	t.Run("MalformedWindowOnlyBlocksWhatItMatches", func(t *testing.T) {
		windows := SyncWindows{
			{Kind: "allow", Schedule: "* * * * *", Duration: "24h", Applications: []string{"my-app"}},
			{Kind: "deny", Schedule: "not a cron spec", Duration: "1h", Applications: []string{"some-other-app"}},
		}
		evaluator, err := windows.Evaluator(time.Now())
		require.ErrorContains(t, err, "cannot parse schedule", "the project still reports the broken window")
		require.NotNil(t, evaluator)

		canSync, allowActive, denyActive, err := evaluator.CanSyncWithActiveKinds(app)
		require.NoError(t, err)
		assert.True(t, canSync)
		assert.True(t, allowActive)
		assert.False(t, denyActive)

		// And the application it does match still fails closed.
		other := &Application{Name: "some-other-app", Namespace: "argocd"}
		canSync, _, _, err = evaluator.CanSyncWithActiveKinds(other)
		require.ErrorContains(t, err, "cannot parse schedule")
		assert.False(t, canSync)
	})

	// Every application of a project reads one instant, so a boundary crossed
	// mid-scrape cannot split them.
	t.Run("ReadsTheInstantItWasBuiltAt", func(t *testing.T) {
		// Active for one hour from midnight, in a window built at 00:30.
		windows := SyncWindows{{Kind: "deny", Schedule: "0 0 * * *", Duration: "1h", Applications: []string{"*"}}}
		midnight := time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC)

		evaluator, err := windows.Evaluator(midnight)
		require.NoError(t, err)
		canSync, _, denyActive, err := evaluator.CanSyncWithActiveKinds(app)
		require.NoError(t, err)
		assert.True(t, denyActive)
		assert.False(t, canSync)

		// Two hours later the same window is inactive, and a fresh evaluator
		// says so, but the old one keeps reporting its own instant.
		later, err := windows.Evaluator(midnight.Add(2 * time.Hour))
		require.NoError(t, err)
		canSync, _, denyActive, err = later.CanSyncWithActiveKinds(app)
		require.NoError(t, err)
		assert.False(t, denyActive)
		assert.True(t, canSync)

		canSync, _, denyActive, err = evaluator.CanSyncWithActiveKinds(app)
		require.NoError(t, err)
		assert.True(t, denyActive)
		assert.False(t, canSync)
	})
}

// canSyncAtTime backs the syncOverrun check, which asks whether a sync was
// allowed when the operation started: a past instant. Reading the time zone
// offset at time.Now() instead judged that instant with today's offset, so a DST
// transition between the two moved the window by an hour.
func TestSyncWindows_canSyncAtTimeAcrossDST(t *testing.T) {
	// Berlin is CET (+1) until March 29 2026 and CEST (+2) after it. A window
	// open 09:00-10:00 local, asked about 09:30 local on each side.
	windows := SyncWindows{{Kind: "allow", Schedule: "0 9 * * *", Duration: "1h", Applications: []string{"*"}, TimeZone: "Europe/Berlin"}}

	for name, checkTime := range map[string]time.Time{
		"CET":  time.Date(2026, 3, 20, 8, 30, 0, 0, time.UTC), // 09:30 CET
		"CEST": time.Date(2026, 4, 10, 7, 30, 0, 0, time.UTC), // 09:30 CEST
	} {
		t.Run("Inside/"+name, func(t *testing.T) {
			canSync, err := windows.canSyncAtTime(false, checkTime)
			require.NoError(t, err)
			assert.True(t, canSync, "the allow window is open at 09:30 local on both sides of the transition")
		})
	}

	for name, checkTime := range map[string]time.Time{
		"CET":  time.Date(2026, 3, 20, 12, 0, 0, 0, time.UTC),
		"CEST": time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC),
	} {
		t.Run("Outside/"+name, func(t *testing.T) {
			canSync, err := windows.canSyncAtTime(false, checkTime)
			require.NoError(t, err)
			assert.False(t, canSync)
		})
	}
}

// The offset must come from the instant being evaluated, not from time.Now():
// canSyncAtTime evaluates a past instant, and the evaluator a fixed one, so a
// DST transition between the two would shift the window by an hour.
func TestScheduleOffsetByTimeZone(t *testing.T) {
	window := &InlineSyncWindow{TimeZone: "America/New_York"}

	// 2026: EST until March 8, EDT until November 1.
	winter := window.scheduleOffsetByTimeZone(time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC))
	summer := window.scheduleOffsetByTimeZone(time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC))

	assert.Equal(t, -5*time.Hour, winter)
	assert.Equal(t, -4*time.Hour, summer)

	t.Run("UTCHasNoOffsetAtAnyInstant", func(t *testing.T) {
		utc := &InlineSyncWindow{TimeZone: "UTC"}
		assert.Zero(t, utc.scheduleOffsetByTimeZone(time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)))
		assert.Zero(t, utc.scheduleOffsetByTimeZone(time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)))
	})
}

func TestCacheSyncWindowValue(t *testing.T) {
	const limit = 16

	t.Run("StopsGrowingAtLimit", func(t *testing.T) {
		var cache sync.Map
		var count atomic.Int64

		for i := range limit + 10 {
			cacheSyncWindowValue(&cache, &count, limit, strconv.Itoa(i), i)
		}
		assert.Equal(t, int64(limit), count.Load())

		stored := 0
		cache.Range(func(_, _ any) bool {
			stored++
			return true
		})
		assert.Equal(t, limit, stored)
	})

	t.Run("DoesNotDoubleCountRepeatedKeys", func(t *testing.T) {
		var cache sync.Map
		var count atomic.Int64

		cacheSyncWindowValue(&cache, &count, limit, "same", 1)
		cacheSyncWindowValue(&cache, &count, limit, "same", 1)
		assert.Equal(t, int64(1), count.Load())
	})

	// Concurrent callers must not each see room under the limit and all insert.
	t.Run("HoldsTheLimitUnderConcurrency", func(t *testing.T) {
		var cache sync.Map
		var count atomic.Int64

		var wg sync.WaitGroup
		for i := range limit * 8 {
			wg.Go(func() {
				cacheSyncWindowValue(&cache, &count, limit, strconv.Itoa(i), i)
			})
		}
		wg.Wait()

		assert.LessOrEqual(t, count.Load(), int64(limit))
		stored := 0
		cache.Range(func(_, _ any) bool {
			stored++
			return true
		})
		assert.Equal(t, int(count.Load()), stored, "the count must track what is stored")
	})
}

func TestSyncWindowSchedule(t *testing.T) {
	t.Run("CachedScheduleIsReused", func(t *testing.T) {
		first, err := syncWindowSchedule("0 22 * * *")
		require.NoError(t, err)
		second, err := syncWindowSchedule("0 22 * * *")
		require.NoError(t, err)
		assert.Same(t, first, second)
	})

	t.Run("ParseErrorsAreNotCached", func(t *testing.T) {
		for range 2 {
			schedule, err := syncWindowSchedule("not a cron spec")
			require.ErrorContains(t, err, "cannot parse schedule")
			assert.Nil(t, schedule)
		}
	})
}

func TestSyncWindowLocation(t *testing.T) {
	t.Run("UTC", func(t *testing.T) {
		assert.Equal(t, time.UTC, syncWindowLocation(""))
		assert.Equal(t, time.UTC, syncWindowLocation("UTC"))
	})

	t.Run("NamedZoneMatchesLoadLocation", func(t *testing.T) {
		expected, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		// The second call comes from the cache and must report the same offset.
		for range 2 {
			loc := syncWindowLocation("America/New_York")
			_, cached := time.Now().In(loc).Zone()
			_, fresh := time.Now().In(expected).Zone()
			assert.Equal(t, fresh, cached)
		}
	})

	t.Run("InvalidZoneFallsBackToUTC", func(t *testing.T) {
		assert.Equal(t, time.UTC, syncWindowLocation("Not/AZone"))
	})
}

func TestSyncWindows_hasAllow(t *testing.T) {
	t.Run("NoWindows", func(t *testing.T) {
		proj := newTestProjectWithSyncWindows()
		_ = proj.Spec.DeleteWindow(0)
		assert.False(t, proj.Spec.SyncWindows.hasAllow())
	})
	t.Run("True", func(t *testing.T) {
		proj := newTestProjectWithSyncWindows()
		assert.True(t, proj.Spec.SyncWindows.hasAllow())
	})
	t.Run("NoWindows", func(t *testing.T) {
		proj := newTestProjectWithSyncWindows()
		proj.Spec.SyncWindows[0].Kind = "deny"
		assert.False(t, proj.Spec.SyncWindows.hasAllow())
	})
}

func TestSyncWindow_Active(t *testing.T) {
	window := &InlineSyncWindow{Schedule: "* * * * *", Duration: "1h"}
	t.Run("ActiveWindow", func(t *testing.T) {
		isActive, err := window.Active()
		require.NoError(t, err)
		assert.True(t, isActive)
	})

	syncWindow := func(kind string, schedule string, duration string) InlineSyncWindow {
		return InlineSyncWindow{
			Kind:         kind,
			Schedule:     schedule,
			Duration:     duration,
			Applications: []string{},
			Namespaces:   []string{},
		}
	}

	timeWithHour := func(hour int, location *time.Location) time.Time {
		now := time.Now()
		return time.Date(now.Year(), now.Month(), now.Day(), hour, 0, 0, 0, location)
	}

	utcM4Zone := time.FixedZone("UTC-4", -4*60*60) // Eastern Daylight Saving Time (EDT)

	tests := []struct {
		name           string
		syncWindow     InlineSyncWindow
		currentTime    time.Time
		expectedResult bool
		isErr          bool
	}{
		{
			name:           "Allow-active",
			syncWindow:     syncWindow("allow", "* 10 * * *", "2h"),
			currentTime:    timeWithHour(11, time.UTC),
			expectedResult: true,
		},
		{
			name:           "Allow-inactive",
			syncWindow:     syncWindow("allow", "* 10 * * *", "2h"),
			currentTime:    timeWithHour(13, time.UTC),
			expectedResult: false,
		},
		{
			name:           "Deny-active",
			syncWindow:     syncWindow("deny", "* 10 * * *", "2h"),
			currentTime:    timeWithHour(11, time.UTC),
			expectedResult: true,
		},
		{
			name:           "Deny-inactive",
			syncWindow:     syncWindow("deny", "* 10 * * *", "2h"),
			currentTime:    timeWithHour(13, time.UTC),
			expectedResult: false,
		},
		{
			name:           "Allow-active-NonUTC",
			syncWindow:     syncWindow("allow", "* 10 * * *", "2h"),
			currentTime:    timeWithHour(11-4, utcM4Zone), // 11AM UTC is 7AM EDT
			expectedResult: true,
		},
		{
			name:           "Allow-inactive-NonUTC",
			syncWindow:     syncWindow("allow", "* 10 * * *", "2h"),
			currentTime:    timeWithHour(13-4, utcM4Zone),
			expectedResult: false,
		},
		{
			name:           "Deny-active-NonUTC",
			syncWindow:     syncWindow("deny", "* 10 * * *", "2h"),
			currentTime:    timeWithHour(11-4, utcM4Zone),
			expectedResult: true,
		},
		{
			name:           "Deny-inactive-NonUTC",
			syncWindow:     syncWindow("deny", "* 10 * * *", "2h"),
			currentTime:    timeWithHour(13-4, utcM4Zone),
			expectedResult: false,
		},
		{
			name:           "Allow-inactive-InvalidSchedule",
			syncWindow:     syncWindow("allow", "* 10 * * 7", "2h"),
			currentTime:    timeWithHour(11, time.UTC),
			expectedResult: false,
			isErr:          true,
		},
		{
			name:           "Deny-inactive-InvalidSchedule",
			syncWindow:     syncWindow("deny", "* 10 * * 7", "2h"),
			currentTime:    timeWithHour(11, time.UTC),
			expectedResult: false,
			isErr:          true,
		},
		{
			name:           "Allow-inactive-InvalidDuration",
			syncWindow:     syncWindow("allow", "* 10 * * *", "2a"),
			currentTime:    timeWithHour(11, time.UTC),
			expectedResult: false,
			isErr:          true,
		},
		{
			name:           "Deny-inactive-InvalidDuration",
			syncWindow:     syncWindow("deny", "* 10 * * *", "2a"),
			currentTime:    timeWithHour(11, time.UTC),
			expectedResult: false,
			isErr:          true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.syncWindow.active(tt.currentTime)
			if tt.isErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestSyncWindow_Update(t *testing.T) {
	e := InlineSyncWindow{Kind: "allow", Schedule: "* * * * *", Duration: "1h", Applications: []string{"app1"}}
	t.Run("AddApplication", func(t *testing.T) {
		err := e.Update("", "", []string{"app1", "app2"}, []string{}, []string{}, "", "")
		require.NoError(t, err)
		assert.Equal(t, []string{"app1", "app2"}, e.Applications)
	})
	t.Run("AddNamespace", func(t *testing.T) {
		err := e.Update("", "", []string{}, []string{"namespace1"}, []string{}, "", "")
		require.NoError(t, err)
		assert.Equal(t, []string{"namespace1"}, e.Namespaces)
	})
	t.Run("AddCluster", func(t *testing.T) {
		err := e.Update("", "", []string{}, []string{}, []string{"cluster1"}, "", "")
		require.NoError(t, err)
		assert.Equal(t, []string{"cluster1"}, e.Clusters)
	})
	t.Run("MissingConfig", func(t *testing.T) {
		err := e.Update("", "", []string{}, []string{}, []string{}, "", "")
		require.EqualError(t, err, "cannot update: require one or more of schedule, duration, application, namespace, cluster or description")
	})
	t.Run("ChangeDuration", func(t *testing.T) {
		err := e.Update("", "10h", []string{}, []string{}, []string{}, "", "")
		require.NoError(t, err)
		assert.Equal(t, "10h", e.Duration)
	})
	t.Run("ChangeSchedule", func(t *testing.T) {
		err := e.Update("* 1 0 0 *", "", []string{}, []string{}, []string{}, "", "")
		require.NoError(t, err)
		assert.Equal(t, "* 1 0 0 *", e.Schedule)
	})
	t.Run("AddDescription", func(t *testing.T) {
		err := e.Update("", "", []string{}, []string{}, []string{}, "", "Ticket 123")
		require.NoError(t, err)
		assert.Equal(t, "Ticket 123", e.Description)
	})
}

func TestSyncWindow_Validate(t *testing.T) {
	window := &InlineSyncWindow{Kind: "allow", Schedule: "* * * * *", Duration: "1h"}
	t.Run("Validates", func(t *testing.T) {
		require.NoError(t, window.Validate())
	})
	t.Run("IncorrectKind", func(t *testing.T) {
		window.Kind = "wrong"
		require.Error(t, window.Validate())
	})
	t.Run("IncorrectSchedule", func(t *testing.T) {
		window.Kind = "allow"
		window.Schedule = "* * *"
		require.Error(t, window.Validate())
	})
	t.Run("IncorrectDuration", func(t *testing.T) {
		window.Kind = "allow"
		window.Schedule = "* * * * *"
		window.Duration = "1000days"
		require.Error(t, window.Validate())
	})
}

func TestApplicationStatus_GetConditions(t *testing.T) {
	status := ApplicationStatus{
		Conditions: []ApplicationCondition{
			{Type: ApplicationConditionInvalidSpecError},
			{Type: ApplicationConditionRepeatedResourceWarning},
		},
	}
	conditions := status.GetConditions(map[ApplicationConditionType]bool{
		ApplicationConditionInvalidSpecError: true,
	})
	assert.Equal(t, []ApplicationCondition{{Type: ApplicationConditionInvalidSpecError}}, conditions)
}

type projectBuilder struct {
	proj *AppProject
}

func newProjectBuilder() *projectBuilder {
	return &projectBuilder{
		proj: newTestProject(),
	}
}

func (b *projectBuilder) build() *AppProject {
	return b.proj
}

func (b *projectBuilder) withActiveAllowWindow(allowManual bool) *projectBuilder {
	window := newSyncWindow("allow", "* * * * *", allowManual, false)
	b.proj.Spec.SyncWindows = append(b.proj.Spec.SyncWindows, window)
	return b
}

func (b *projectBuilder) withActiveAllowWindowAndOperator(allowManual bool, andOperator bool) *projectBuilder {
	window := newSyncWindow("allow", "* * * * *", allowManual, andOperator)
	b.proj.Spec.SyncWindows = append(b.proj.Spec.SyncWindows, window)
	return b
}

func (b *projectBuilder) withInactiveAllowWindow(allowManual bool) *projectBuilder {
	window := newSyncWindow("allow", inactiveCronSchedule(), allowManual, false)
	b.proj.Spec.SyncWindows = append(b.proj.Spec.SyncWindows, window)
	return b
}

func (b *projectBuilder) withActiveDenyWindow(allowManual bool) *projectBuilder {
	window := newSyncWindow("deny", "* * * * *", allowManual, false)
	b.proj.Spec.SyncWindows = append(b.proj.Spec.SyncWindows, window)
	return b
}

func (b *projectBuilder) withInactiveDenyWindow(allowManual bool) *projectBuilder {
	window := newSyncWindow("deny", inactiveCronSchedule(), allowManual, false)
	b.proj.Spec.SyncWindows = append(b.proj.Spec.SyncWindows, window)
	return b
}

func (b *projectBuilder) withInvalidWindows() *projectBuilder {
	b.proj.Spec.SyncWindows = append(
		b.proj.Spec.SyncWindows,
		newSyncWindow("allow", "* 10 * * 7", false, false),
		newSyncWindow("deny", "* 10 * * 7", false, false),
		newSyncWindow("allow", "* 10 * * 7", true, false),
		newSyncWindow("deny", "* 10 * * 7", true, false),
	)
	return b
}

func inactiveCronSchedule() string {
	hourPlus10, _, _ := time.Now().Add(10 * time.Hour).Clock()
	return fmt.Sprintf("0 %d * * *", hourPlus10)
}

func newSyncWindow(kind, schedule string, allowManual bool, andOperator bool) *InlineSyncWindow {
	return &InlineSyncWindow{
		Kind:           kind,
		Schedule:       schedule,
		Duration:       "1h",
		Applications:   []string{"app1"},
		Namespaces:     []string{"public"},
		ManualSync:     allowManual,
		UseAndOperator: andOperator,
	}
}

func newTestProjectWithSyncWindows() *AppProject {
	return newProjectBuilder().withActiveAllowWindow(false).build()
}

func newTestProjectWithSyncWindowsAndOperator() *AppProject {
	return newProjectBuilder().withActiveAllowWindowAndOperator(false, true).build()
}

func newTestApp() *Application {
	a := &Application{
		Name: "test-app",
		Spec: ApplicationSpec{
			Destination: ApplicationDestination{
				Namespace: "default",
				Server:    "cluster1",
				Name:      "clusterName",
			},
		},
	}
	return a
}

func TestNewJsonnetVar(t *testing.T) {
	assert.Equal(t, JsonnetVar{}, NewJsonnetVar("", false))
	assert.Equal(t, JsonnetVar{Name: "a"}, NewJsonnetVar("a=", false))
	assert.Equal(t, JsonnetVar{Name: "a", Code: true}, NewJsonnetVar("a=", true))
	assert.Equal(t, JsonnetVar{Name: "a", Value: "b", Code: true}, NewJsonnetVar("a=b", true))
}

func testCond(t ApplicationConditionType, msg string, lastTransitionTime *metav1.Time) ApplicationCondition {
	return ApplicationCondition{
		Type:               t,
		Message:            msg,
		LastTransitionTime: lastTransitionTime,
	}
}

func TestSetConditions(t *testing.T) {
	fiveMinsAgo := &metav1.Time{Time: time.Now().Add(-5 * time.Minute)}
	tenMinsAgo := &metav1.Time{Time: time.Now().Add(-10 * time.Minute)}
	tests := []struct {
		name           string
		existing       []ApplicationCondition
		incoming       []ApplicationCondition
		evaluatedTypes map[ApplicationConditionType]bool
		expected       []ApplicationCondition
		validate       func(*testing.T, *Application)
	}{
		{
			name:     "new conditions with lastTransitionTime",
			existing: []ApplicationCondition{},
			incoming: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", fiveMinsAgo),
				testCond(ApplicationConditionSharedResourceWarning, "bar", tenMinsAgo),
			},
			evaluatedTypes: map[ApplicationConditionType]bool{
				ApplicationConditionInvalidSpecError:      true,
				ApplicationConditionSharedResourceWarning: true,
			},
			expected: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", fiveMinsAgo),
				testCond(ApplicationConditionSharedResourceWarning, "bar", tenMinsAgo),
			},
			validate: func(t *testing.T, a *Application) {
				t.Helper()
				assert.Equal(t, fiveMinsAgo, a.Status.Conditions[0].LastTransitionTime)
				assert.Equal(t, tenMinsAgo, a.Status.Conditions[1].LastTransitionTime)
			},
		},
		{
			name:     "new conditions without lastTransitionTime",
			existing: []ApplicationCondition{},
			incoming: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", nil),
				testCond(ApplicationConditionSharedResourceWarning, "bar", nil),
			},
			evaluatedTypes: map[ApplicationConditionType]bool{
				ApplicationConditionInvalidSpecError:      true,
				ApplicationConditionSharedResourceWarning: true,
			},
			expected: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", nil),
				testCond(ApplicationConditionSharedResourceWarning, "bar", nil),
			},
			validate: func(t *testing.T, a *Application) {
				t.Helper()
				// SetConditions should add timestamps for new conditions.
				assert.True(t, a.Status.Conditions[0].LastTransitionTime.After(fiveMinsAgo.Time))
				assert.True(t, a.Status.Conditions[1].LastTransitionTime.After(fiveMinsAgo.Time))
			},
		},
		{
			name: "condition cleared",
			existing: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", fiveMinsAgo),
				testCond(ApplicationConditionSharedResourceWarning, "bar", tenMinsAgo),
			},
			incoming: []ApplicationCondition{
				testCond(ApplicationConditionSharedResourceWarning, "bar", tenMinsAgo),
			},
			evaluatedTypes: map[ApplicationConditionType]bool{
				ApplicationConditionInvalidSpecError:      true,
				ApplicationConditionSharedResourceWarning: true,
			},
			expected: []ApplicationCondition{
				testCond(ApplicationConditionSharedResourceWarning, "bar", tenMinsAgo),
			},
			validate: func(t *testing.T, a *Application) {
				t.Helper()
				assert.Equal(t, tenMinsAgo.Time, a.Status.Conditions[0].LastTransitionTime.Time)
			},
		},
		{
			name: "all conditions cleared",
			existing: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", fiveMinsAgo),
				testCond(ApplicationConditionSharedResourceWarning, "bar", tenMinsAgo),
			},
			incoming: []ApplicationCondition{},
			evaluatedTypes: map[ApplicationConditionType]bool{
				ApplicationConditionInvalidSpecError:      true,
				ApplicationConditionSharedResourceWarning: true,
			},
			expected: []ApplicationCondition{},
		},
		{
			name: "existing condition lastTransitionTime preserved",
			existing: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", tenMinsAgo),
				testCond(ApplicationConditionSharedResourceWarning, "bar", tenMinsAgo),
			},
			incoming: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", fiveMinsAgo),
				testCond(ApplicationConditionSharedResourceWarning, "bar", fiveMinsAgo),
			},
			evaluatedTypes: map[ApplicationConditionType]bool{
				ApplicationConditionInvalidSpecError:      true,
				ApplicationConditionSharedResourceWarning: true,
			},
			expected: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", tenMinsAgo),
				testCond(ApplicationConditionSharedResourceWarning, "bar", tenMinsAgo),
			},
			validate: func(t *testing.T, a *Application) {
				t.Helper()
				assert.Equal(t, tenMinsAgo.Time, a.Status.Conditions[0].LastTransitionTime.Time)
				assert.Equal(t, tenMinsAgo.Time, a.Status.Conditions[1].LastTransitionTime.Time)
			},
		},
		{
			name: "existing condition lastTransitionTime updated if message changed",
			existing: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", tenMinsAgo),
				testCond(ApplicationConditionSharedResourceWarning, "bar", tenMinsAgo),
			},
			incoming: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", fiveMinsAgo),
				testCond(ApplicationConditionSharedResourceWarning, "bar changed message", fiveMinsAgo),
			},
			evaluatedTypes: map[ApplicationConditionType]bool{
				ApplicationConditionInvalidSpecError:      true,
				ApplicationConditionSharedResourceWarning: true,
			},
			expected: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", tenMinsAgo),
				testCond(ApplicationConditionSharedResourceWarning, "bar changed message", fiveMinsAgo),
			},
			validate: func(t *testing.T, a *Application) {
				t.Helper()
				assert.Equal(t, tenMinsAgo.Time, a.Status.Conditions[0].LastTransitionTime.Time)
				assert.Equal(t, fiveMinsAgo.Time, a.Status.Conditions[1].LastTransitionTime.Time)
			},
		},
		{
			name: "unevaluated condition types preserved",
			existing: []ApplicationCondition{
				testCond(ApplicationConditionInvalidSpecError, "foo", fiveMinsAgo),
				testCond(ApplicationConditionSharedResourceWarning, "bar", tenMinsAgo),
			},
			incoming: []ApplicationCondition{},
			evaluatedTypes: map[ApplicationConditionType]bool{
				ApplicationConditionInvalidSpecError: true,
			},
			expected: []ApplicationCondition{
				testCond(ApplicationConditionSharedResourceWarning, "bar", tenMinsAgo),
			},
			validate: func(t *testing.T, a *Application) {
				t.Helper()
				assert.Equal(t, tenMinsAgo.Time, a.Status.Conditions[0].LastTransitionTime.Time)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestApp()
			a.Status.Conditions = tt.existing
			a.Status.SetConditions(tt.incoming, tt.evaluatedTypes)
			assertConditions(t, tt.expected, a.Status.Conditions)
			if tt.validate != nil {
				tt.validate(t, a)
			}
		})
	}
}

// assertConditions compares two arrays of conditions without their timestamps, which may be
// difficult to strictly assert on as they can use time.Now(). Elements in each array are assumed
// to match positions.
func assertConditions(t *testing.T, expected []ApplicationCondition, actual []ApplicationCondition) {
	t.Helper()
	assert.Len(t, actual, len(expected))
	for i := range expected {
		assert.Equal(t, expected[i].Type, actual[i].Type)
		assert.Equal(t, expected[i].Message, actual[i].Message)
	}
}

func TestSyncPolicy_IsZero(t *testing.T) {
	var nilPolicy *SyncPolicy
	assert.True(t, nilPolicy.IsZero())
	assert.True(t, (&SyncPolicy{}).IsZero())
	assert.False(t, (&SyncPolicy{Automated: &SyncPolicyAutomated{}}).IsZero())
	assert.False(t, (&SyncPolicy{SyncOptions: SyncOptions{""}}).IsZero())
	assert.False(t, (&SyncPolicy{Retry: &RetryStrategy{}}).IsZero())
	assert.False(t, (&SyncPolicy{ManualDefaults: &SyncPolicyManualDefaults{Prune: new(true)}}).IsZero())
}

func TestSyncPolicy_GetPrune(t *testing.T) {
	var nilPolicy *SyncPolicy
	// No manualDefaults → legacy false (existing apps must not start pruning).
	assert.False(t, nilPolicy.GetPrune())
	assert.False(t, (&SyncPolicy{}).GetPrune())
	// Opt-in: empty manualDefaults applies field default prune=true.
	assert.True(t, (&SyncPolicy{ManualDefaults: &SyncPolicyManualDefaults{}}).GetPrune())
	assert.False(t, (&SyncPolicy{ManualDefaults: &SyncPolicyManualDefaults{Prune: new(false)}}).GetPrune())
	assert.True(t, (&SyncPolicy{ManualDefaults: &SyncPolicyManualDefaults{Prune: new(true)}}).GetPrune())

	// manualDefaults.prune is independent of automated.prune
	assert.False(t, (&SyncPolicy{
		Automated: &SyncPolicyAutomated{Prune: new(true)},
	}).GetPrune())
	assert.True(t, (&SyncPolicy{
		Automated:      &SyncPolicyAutomated{Prune: new(false)},
		ManualDefaults: &SyncPolicyManualDefaults{Prune: new(true)},
	}).GetPrune())
	assert.False(t, (&SyncPolicy{
		Automated:      &SyncPolicyAutomated{Prune: new(true)},
		ManualDefaults: &SyncPolicyManualDefaults{Prune: new(false)},
	}).GetPrune())
}

func TestNewSyncPolicyManualDefaults(t *testing.T) {
	m := NewSyncPolicyManualDefaults()
	require.NotNil(t, m)
	require.NotNil(t, m.Prune)
	assert.False(t, *m.Prune)
	assert.False(t, m.GetPrune())
	assert.False(t, m.GetDryRun())
	assert.False(t, m.GetApplyOnly())
	assert.False(t, m.GetForce())
}

func TestSyncPolicyManual_Defaults(t *testing.T) {
	var nilManual *SyncPolicyManualDefaults
	assert.True(t, nilManual.GetPrune())
	assert.False(t, nilManual.GetDryRun())
	assert.False(t, nilManual.GetApplyOnly())
	assert.False(t, nilManual.GetForce())

	m := &SyncPolicyManualDefaults{}
	assert.True(t, m.GetPrune())
	assert.False(t, m.GetDryRun())
	assert.False(t, m.GetApplyOnly())
	assert.False(t, m.GetForce())

	strategy := m.SyncStrategy()
	require.NotNil(t, strategy.Hook)
	assert.Nil(t, strategy.Apply)
	assert.False(t, strategy.Force())

	m = &SyncPolicyManualDefaults{
		Prune:     new(false),
		DryRun:    new(true),
		ApplyOnly: new(true),
		Force:     new(true),
	}
	assert.False(t, m.GetPrune())
	assert.True(t, m.GetDryRun())
	assert.True(t, m.GetApplyOnly())
	assert.True(t, m.GetForce())
	strategy = m.SyncStrategy()
	require.NotNil(t, strategy.Apply)
	assert.Nil(t, strategy.Hook)
	assert.True(t, strategy.Force())
}

func TestSyncOptions_HasOption(t *testing.T) {
	var nilOptions SyncOptions
	assert.False(t, nilOptions.HasOption("a=1"))
	assert.False(t, (&SyncOptions{}).HasOption("a=1"))
	assert.True(t, (&SyncOptions{"a=1"}).HasOption("a=1"))
}

func TestSyncOptions_AddOption(t *testing.T) {
	options := SyncOptions{}
	assert.Len(t, options.AddOption("a=1"), 1)
	assert.Len(t, options.AddOption("a=1").AddOption("a=1"), 1)
}

func TestSyncOptions_RemoveOption(t *testing.T) {
	options := SyncOptions{"a=1"}
	assert.Empty(t, options.RemoveOption("a=1"))
	assert.Empty(t, options.RemoveOption("a=1").RemoveOption("a=1"))
}

func TestRevisionHistories_Trunc(t *testing.T) {
	assert.Empty(t, RevisionHistories{}.Trunc(1))
	assert.Len(t, RevisionHistories{{}}.Trunc(1), 1)
	assert.Len(t, RevisionHistories{{}, {}}.Trunc(1), 1)
	// keep the last element, even with longer list
	assert.Equal(t, RevisionHistories{{Revision: "my-revision"}}, RevisionHistories{{}, {}, {Revision: "my-revision"}}.Trunc(1))
	// negative limit to 0
	assert.Empty(t, RevisionHistories{}.Trunc(-1))
}

func TestApplicationSpec_GetRevisionHistoryLimit(t *testing.T) {
	// default
	assert.Equal(t, 10, ApplicationSpec{}.GetRevisionHistoryLimit())
	// configured
	n := int64(11)
	assert.Equal(t, 11, ApplicationSpec{RevisionHistoryLimit: &n}.GetRevisionHistoryLimit())
}

func TestProjectNormalize(t *testing.T) {
	issuedAt := int64(1)
	secondIssuedAt := issuedAt + 1
	thirdIssuedAt := secondIssuedAt + 1
	fourthIssuedAt := thirdIssuedAt + 1

	testTokens := []JWTToken{{ID: "1", IssuedAt: issuedAt}, {ID: "2", IssuedAt: secondIssuedAt}}
	tokensByRole := make(map[string]JWTTokens)
	tokensByRole["test-role"] = JWTTokens{Items: testTokens}

	testTokens2 := []JWTToken{{IssuedAt: issuedAt}, {IssuedAt: thirdIssuedAt}, {IssuedAt: fourthIssuedAt}}

	t.Run("EmptyRolesToken", func(t *testing.T) {
		p := AppProject{Spec: AppProjectSpec{}}
		needNormalize := p.NormalizeJWTTokens()
		assert.False(t, needNormalize)
		assert.Nil(t, p.Spec.Roles)
		assert.Nil(t, p.Status.JWTTokensByRole)
	})
	t.Run("HasRoles_NoTokens", func(t *testing.T) {
		p := AppProject{Spec: AppProjectSpec{Roles: []ProjectRole{{Name: "test-role"}}}}
		needNormalize := p.NormalizeJWTTokens()
		assert.False(t, needNormalize)
	})
	t.Run("SpecRolesToken-StatusRolesTokenEmpty", func(t *testing.T) {
		p := AppProject{Spec: AppProjectSpec{Roles: []ProjectRole{{Name: "test-role", JWTTokens: testTokens}}}}
		needNormalize := p.NormalizeJWTTokens()
		assert.True(t, needNormalize)
		assert.ElementsMatch(t, p.Spec.Roles[0].JWTTokens, p.Status.JWTTokensByRole["test-role"].Items)
	})
	t.Run("SpecRolesEmpty-StatusRolesToken", func(t *testing.T) {
		p := AppProject{
			Spec:   AppProjectSpec{Roles: []ProjectRole{{Name: "test-role"}}},
			Status: AppProjectStatus{JWTTokensByRole: tokensByRole},
		}
		needNormalize := p.NormalizeJWTTokens()
		assert.True(t, needNormalize)
		assert.ElementsMatch(t, p.Spec.Roles[0].JWTTokens, p.Status.JWTTokensByRole["test-role"].Items)
	})
	t.Run("SpecRolesToken-StatusRolesToken-Same", func(t *testing.T) {
		p := AppProject{
			Spec:   AppProjectSpec{Roles: []ProjectRole{{Name: "test-role", JWTTokens: testTokens}}},
			Status: AppProjectStatus{JWTTokensByRole: tokensByRole},
		}
		needNormalize := p.NormalizeJWTTokens()
		assert.False(t, needNormalize)
		assert.ElementsMatch(t, p.Spec.Roles[0].JWTTokens, p.Status.JWTTokensByRole["test-role"].Items)
	})
	t.Run("SpecRolesToken-StatusRolesToken-DifferentToken", func(t *testing.T) {
		p := AppProject{
			Spec:   AppProjectSpec{Roles: []ProjectRole{{Name: "test-role", JWTTokens: testTokens2}}},
			Status: AppProjectStatus{JWTTokensByRole: tokensByRole},
		}
		needNormalize := p.NormalizeJWTTokens()
		assert.True(t, needNormalize)
		assert.ElementsMatch(t, p.Spec.Roles[0].JWTTokens, p.Status.JWTTokensByRole["test-role"].Items)
	})
	t.Run("SpecRolesToken-StatusRolesToken-DifferentRole", func(t *testing.T) {
		jwtTokens0 := []JWTToken{{IssuedAt: issuedAt}}
		jwtTokens1 := []JWTToken{{IssuedAt: issuedAt}, {IssuedAt: secondIssuedAt}}
		p := AppProject{
			Spec: AppProjectSpec{Roles: []ProjectRole{
				{Name: "test-role", JWTTokens: jwtTokens0},
				{Name: "test-role1", JWTTokens: jwtTokens1},
				{Name: "test-role2"},
			}},
			Status: AppProjectStatus{JWTTokensByRole: tokensByRole},
		}
		needNormalize := p.NormalizeJWTTokens()
		assert.True(t, needNormalize)
		assert.ElementsMatch(t, p.Spec.Roles[0].JWTTokens, p.Status.JWTTokensByRole["test-role"].Items)
		assert.ElementsMatch(t, p.Spec.Roles[1].JWTTokens, p.Status.JWTTokensByRole["test-role1"].Items)
		assert.ElementsMatch(t, p.Spec.Roles[2].JWTTokens, p.Status.JWTTokensByRole["test-role2"].Items)
	})
}

func TestRetryStrategy_NextRetryAtDefaultBackoff(t *testing.T) {
	retry := RetryStrategy{}
	now := time.Now()
	expectedTimes := map[int]time.Time{
		0:   now.Add(5 * time.Second),
		1:   now.Add(10 * time.Second),
		2:   now.Add(20 * time.Second),
		3:   now.Add(40 * time.Second),
		4:   now.Add(80 * time.Second),
		80:  now.Add(DefaultSyncRetryMaxDuration),
		100: now.Add(DefaultSyncRetryMaxDuration),
	}

	for i, expected := range expectedTimes {
		retryAt, err := retry.NextRetryAt(now, int64(i))
		require.NoError(t, err)
		assert.Equal(t, expected.Format(time.RFC850), retryAt.Format(time.RFC850))
	}
}

func TestRetryStrategy_NextRetryAtCustomBackoff(t *testing.T) {
	retry := RetryStrategy{
		Backoff: &Backoff{
			Duration:    "2s",
			Factor:      new(int64(3)),
			MaxDuration: "1m",
		},
	}
	now := time.Now()
	expectedTimes := []time.Time{
		now.Add(2 * time.Second),
		now.Add(6 * time.Second),
		now.Add(18 * time.Second),
		now.Add(54 * time.Second),
		now.Add(60 * time.Second),
	}

	for i, expected := range expectedTimes {
		retryAt, err := retry.NextRetryAt(now, int64(i))
		require.NoError(t, err)
		assert.Equal(t, expected.Format(time.RFC850), retryAt.Format(time.RFC850))
	}
}

func TestSourceAllowsConcurrentProcessing_KustomizeParams(t *testing.T) {
	t.Run("no params", func(t *testing.T) {
		src := ApplicationSource{Path: ".", Kustomize: &ApplicationSourceKustomize{
			NameSuffix: "test",
		}}

		assert.False(t, src.AllowsConcurrentProcessing())
	})

	t.Run("Has CommonAnnotations", func(t *testing.T) {
		src := ApplicationSource{Path: ".", Kustomize: &ApplicationSourceKustomize{
			CommonAnnotations: map[string]string{"foo": "bar"},
		}}

		assert.False(t, src.AllowsConcurrentProcessing())
	})

	t.Run("Has Patches", func(t *testing.T) {
		src := ApplicationSource{Path: ".", Kustomize: &ApplicationSourceKustomize{
			Patches: KustomizePatches{{
				Path: "test",
			}},
		}}

		assert.False(t, src.AllowsConcurrentProcessing())
	})
}

func TestUnSetCascadedDeletion(t *testing.T) {
	a := &Application{
		Name: "test",
		Finalizers: []string{
			"alpha",
			ForegroundPropagationPolicyFinalizer,
			"beta",
			BackgroundPropagationPolicyFinalizer,
			"gamma",
		},
	}
	a.UnSetCascadedDeletion()
	assert.ElementsMatch(t, []string{"alpha", "beta", "gamma"}, a.GetFinalizers())
}

func TestRemoveEnvEntry(t *testing.T) {
	t.Run("remove an env entry from empty list", func(t *testing.T) {
		plugins := &ApplicationSourcePlugin{
			Name: "test",
			Env: Env{
				&EnvEntry{"foo", "bar"},
				&EnvEntry{"alpha", "beta"},
				&EnvEntry{"gamma", "delta"},
			},
		}
		require.NoError(t, plugins.RemoveEnvEntry("alpha"))
		want := Env{&EnvEntry{"foo", "bar"}, &EnvEntry{"gamma", "delta"}}
		assert.Equal(t, want, plugins.Env)
	})
	t.Run("Remove only element from the list", func(t *testing.T) {
		plugins := &ApplicationSourcePlugin{
			Name: "test",
			Env:  Env{&EnvEntry{"foo", "bar"}},
		}
		require.NoError(t, plugins.RemoveEnvEntry("foo"))
		assert.Equal(t, Env{}, plugins.Env)
	})
	t.Run("Remove unknown element from the list", func(t *testing.T) {
		plugins := &ApplicationSourcePlugin{
			Name: "test",
			Env:  Env{&EnvEntry{"foo", "bar"}},
		}
		err := plugins.RemoveEnvEntry("key")
		require.EqualError(t, err, `unable to find env variable with key "key" for plugin "test"`)
		err = plugins.RemoveEnvEntry("bar")
		require.EqualError(t, err, `unable to find env variable with key "bar" for plugin "test"`)
		assert.Equal(t, Env{&EnvEntry{"foo", "bar"}}, plugins.Env)
	})
	t.Run("Remove element from an empty list", func(t *testing.T) {
		plugins := &ApplicationSourcePlugin{Name: "test"}
		err := plugins.RemoveEnvEntry("key")
		require.EqualError(t, err, `unable to find env variable with key "key" for plugin "test"`)
	})
}

func TestOrphanedResourcesMonitorSettings_IsWarn(t *testing.T) {
	settings := OrphanedResourcesMonitorSettings{}
	assert.False(t, settings.IsWarn())

	settings.Warn = new(false)
	assert.False(t, settings.IsWarn())

	settings.Warn = new(true)
	assert.True(t, settings.IsWarn())
}

func Test_isValidPolicyObject(t *testing.T) {
	policyTests := []struct {
		name    string
		policy  string
		isValid bool
	}{
		{
			name:    "policy with full wildcard",
			policy:  "some-project/*",
			isValid: true,
		},
		{
			name:    "policy with specified project and application",
			policy:  "some-project/some-application",
			isValid: true,
		},
		{
			name:    "policy with full wildcard namespace and application",
			policy:  "some-project/*/*",
			isValid: true,
		},
		{
			name:    "policy with wildcard namespace and specified application",
			policy:  "some-project/*/some-application",
			isValid: true,
		},
		{
			name:    "policy with specified namespace and wildcard application",
			policy:  "some-project/some-namespace/*",
			isValid: true,
		},
		{
			name:    "policy with wildcard prefix namespace and specified application",
			policy:  "some-project/some-name*/some-application",
			isValid: true,
		},
		{
			name:    "policy with specified namespace and wildcard prefixed application",
			policy:  "some-project/some-namespace/some-app*",
			isValid: true,
		},
		{
			name:    "policy with valid namespace and application",
			policy:  "some-project/some-namespace/some-application",
			isValid: true,
		},
		{
			name:    "policy with invalid namespace character",
			policy:  "some-project/some~namespace/some-application",
			isValid: false,
		},
		{
			name:    "policy with invalid application character",
			policy:  "some-project/some-namespace/some^application",
			isValid: false,
		},
	}

	for _, policyTest := range policyTests {
		assert.Equal(t, policyTest.isValid, isValidObject("some-project", policyTest.policy), policyTest.name)
	}
}

func Test_validatePolicy_projIsNotRegex(t *testing.T) {
	// Make sure the "." in "some.project" isn't treated as the regex wildcard.
	err := validatePolicy("some.project", "org-admin", "p, proj:some.project:org-admin, applications, *, some-project/*, allow")
	require.Error(t, err)

	err = validatePolicy("some.project", "org-admin", "p, proj:some.project:org-admin, applications, *, some.project/*, allow")
	require.NoError(t, err)

	err = validatePolicy("some-project", "org-admin", "p, proj:some-project:org-admin, applications, *, some-project/*, allow")
	require.NoError(t, err)
}

func Test_validatePolicy_ValidResource(t *testing.T) {
	err := validatePolicy("some-project", "org-admin", "p, proj:some-project:org-admin, applications, *, some-project/*, allow")
	require.NoError(t, err)
	err = validatePolicy("some-project", "org-admin", "p, proj:some-project:org-admin, applicationsets, *, some-project/*, allow")
	require.NoError(t, err)
	err = validatePolicy("some-project", "org-admin", "p, proj:some-project:org-admin, repositories, *, some-project/*, allow")
	require.NoError(t, err)
	err = validatePolicy("some-project", "org-admin", "p, proj:some-project:org-admin, clusters, *, some-project/*, allow")
	require.NoError(t, err)
	err = validatePolicy("some-project", "org-admin", "p, proj:some-project:org-admin, exec, *, some-project/*, allow")
	require.NoError(t, err)
	err = validatePolicy("some-project", "org-admin", "p, proj:some-project:org-admin, logs, *, some-project/*, allow")
	require.NoError(t, err)
	err = validatePolicy("some-project", "org-admin", "p, proj:some-project:org-admin, unknown, *, some-project/*, allow")
	require.Error(t, err)
}

func TestIsValidAction(t *testing.T) {
	tests := []struct {
		name   string
		action string
		want   bool
	}{
		// validActions direct matches
		{"ValidGet", "get", true},
		{"ValidCreate", "create", true},
		{"ValidUpdate", "update", true},
		{"ValidDelete", "delete", true},
		{"ValidSync", "sync", true},
		{"ValidOverride", "override", true},
		{"ValidWildcard", "*", true},

		// pattern matches
		{"MatchActionPattern", "action/foo", true},
		{"MatchUpdatePattern", "update/bar", true},
		{"MatchDeletePattern", "delete/baz", true},

		// near matches
		{"NoMatchActionSuffix", "actionfoo", false},
		{"NoMatchUpdateSuffix", "updatebar", false},
		{"NoMatchDeleteSuffix", "deletebaz", false},

		// invalid
		{"RandomString", "random", false},
		{"Empty", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isValidAction(tt.action)
			assert.Equal(t, tt.want, got, "isValidAction(%q)", tt.action)
		})
	}
}

func TestEnvsubst(t *testing.T) {
	env := Env{
		&EnvEntry{"foo", "bar"},
	}

	assert.Equal(t, "bar", env.Envsubst("$foo"))
	assert.Equal(t, "$foo", env.Envsubst("$$foo"))
}

func Test_validateGroupName(t *testing.T) {
	tcs := []struct {
		name      string
		groupname string
		isvalid   bool
	}{
		{"Just a double quote", "\"", false},
		{"Just two double quotes", "\"\"", false},
		{"Normal group name", "foo", true},
		{"Quoted with commas", "\"foo,bar,baz\"", true},
		{"Quoted without commas", "\"foo\"", true},
		{"Quoted with leading and trailing whitespace", "  \"foo\" ", false},
		{"Empty group name", "", false},
		{"Empty group name with quotes", "\"\"", false},
		{"Unquoted with comma", "foo,bar,baz", false},
		{"Improperly quoted 1", "\"foo,bar,baz", false},
		{"Improperly quoted 2", "foo,bar,baz\"", false},
		{"Runaway quote in unqouted string", "foo,bar\",baz", false},
		{"Runaway quote in quoted string", "\"foo,\"bar,baz\"", false},
		{"Invalid characters unqouted", "foo\nbar", false},
		{"Invalid characters qouted", "\"foo\nbar\"", false},
		{"Runaway quote 1", "\"foo", false},
		{"Runaway quote 2", "foo\"", false},
	}
	for _, tt := range tcs {
		t.Run(tt.name, func(t *testing.T) {
			err := validateGroupName(tt.groupname)
			if tt.isvalid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestGetCAPath(t *testing.T) {
	temppath := t.TempDir()
	cert, err := os.ReadFile("../../../../test/fixture/certs/argocd-test-server.crt")
	if err != nil {
		panic(err)
	}
	err = os.WriteFile(path.Join(temppath, "foo.example.com"), cert, 0o666)
	if err != nil {
		panic(err)
	}
	t.Setenv(argocdcommon.EnvVarTLSDataPath, temppath)
	validcert := []string{
		"https://foo.example.com",
		"oci://foo.example.com",
		"foo.example.com",
		"foo.example.com/charts",
		"https://foo.example.com:5000",
		"foo.example.com:5000",
		"foo.example.com:5000/charts",
		"ssh://foo.example.com",
	}
	invalidpath := []string{
		"https://bar.example.com",
		"oci://bar.example.com",
		"bar.example.com",
		"ssh://bar.example.com",
		"git@foo.example.com:organization/reponame.git",
		"ssh://git@foo.example.com:organization/reponame.git",
		"/some/invalid/thing",
		"../another/invalid/thing",
		"./also/invalid",
		"$invalid/as/well",
		"..",
		"://invalid",
	}

	for _, str := range validcert {
		path := getCAPath(str)
		assert.NotEmpty(t, path)
	}
	for _, str := range invalidpath {
		path := getCAPath(str)
		assert.Empty(t, path)
	}
}

func TestAppProjectIsSourceNamespacePermitted(t *testing.T) {
	app1 := &Application{
		Name:      "app1",
		Namespace: "argocd",
		Spec:      ApplicationSpec{},
	}
	app2 := &Application{
		Name:      "app2",
		Namespace: "some-ns",
		Spec:      ApplicationSpec{},
	}
	app3 := &Application{
		Name:      "app2",
		Namespace: "",
		Spec:      ApplicationSpec{},
	}
	app4 := &Application{
		Name:      "app2",
		Namespace: "other-ns",
		Spec:      ApplicationSpec{},
	}
	app5 := &Application{
		Name:      "app2",
		Namespace: "some-ns1",
		Spec:      ApplicationSpec{},
	}
	app6 := &Application{
		Name:      "app2",
		Namespace: "some-ns2",
		Spec:      ApplicationSpec{},
	}
	app7 := &Application{
		Name:      "app2",
		Namespace: "someotherns",
		Spec:      ApplicationSpec{},
	}
	t.Run("App in same namespace as controller", func(t *testing.T) {
		proj := &AppProject{
			Name:      "default",
			Namespace: "argocd",
			Spec: AppProjectSpec{
				SourceNamespaces: []string{"other-ns"},
			},
		}
		// app1 is installed to argocd namespace, controller as well
		assert.True(t, proj.IsAppNamespacePermitted(app1, "argocd"))
		// app2 is installed to some-ns namespace, controller as well
		assert.True(t, proj.IsAppNamespacePermitted(app2, "some-ns"))
		// app3 has no namespace set, so will be implicitly created in controller's namespace
		assert.True(t, proj.IsAppNamespacePermitted(app3, "argocd"))
	})
	t.Run("App not permitted when sourceNamespaces is empty", func(t *testing.T) {
		proj := &AppProject{
			Name:      "default",
			Namespace: "argocd",
			Spec: AppProjectSpec{
				SourceNamespaces: []string{},
			},
		}
		// app1 is installed to argocd namespace
		assert.True(t, proj.IsAppNamespacePermitted(app1, "argocd"))
		// app2 is installed to some-ns, controller running in argocd
		assert.False(t, proj.IsAppNamespacePermitted(app2, "argocd"))
	})

	t.Run("App permitted when sourceNamespaces has app namespace", func(t *testing.T) {
		proj := &AppProject{
			Name:      "default",
			Namespace: "argocd",
			Spec: AppProjectSpec{
				SourceNamespaces: []string{"some-ns"},
			},
		}
		// app2 is installed to some-ns, controller running in argocd
		assert.True(t, proj.IsAppNamespacePermitted(app2, "argocd"))
		// app4 is installed to other-ns, controller running in argocd
		assert.False(t, proj.IsAppNamespacePermitted(app4, "argocd"))
	})

	t.Run("App permitted by glob pattern", func(t *testing.T) {
		proj := &AppProject{
			Name:      "default",
			Namespace: "argocd",
			Spec: AppProjectSpec{
				SourceNamespaces: []string{"some-*"},
			},
		}
		// app5 is installed to some-ns1, controller running in argocd
		assert.True(t, proj.IsAppNamespacePermitted(app5, "argocd"))
		// app6 is installed to some-ns2, controller running in argocd
		assert.True(t, proj.IsAppNamespacePermitted(app6, "argocd"))
		// app7 is installed to someotherns, controller running in argocd
		assert.False(t, proj.IsAppNamespacePermitted(app7, "argocd"))
	})
}

func Test_RBACName(t *testing.T) {
	testApp := func(namespace, project string) *Application {
		return &Application{
			Name:      "test-app",
			Namespace: namespace,
			Spec: ApplicationSpec{
				Project: project,
			},
		}
	}
	t.Run("App in same namespace as controller when ns is argocd", func(t *testing.T) {
		a := testApp("argocd", "default")
		assert.Equal(t, "default/test-app", a.RBACName("argocd"))
	})
	t.Run("App in same namespace as controller when ns is not argocd", func(t *testing.T) {
		a := testApp("some-ns", "default")
		assert.Equal(t, "default/test-app", a.RBACName("some-ns"))
	})
	t.Run("App in different namespace as controller when ns is argocd", func(t *testing.T) {
		a := testApp("some-ns", "default")
		assert.Equal(t, "default/some-ns/test-app", a.RBACName("argocd"))
	})
	t.Run("App in different namespace as controller when ns is not argocd", func(t *testing.T) {
		a := testApp("some-ns", "default")
		assert.Equal(t, "default/some-ns/test-app", a.RBACName("other-ns"))
	})
	t.Run("App in same namespace as controller when project is not yet set", func(t *testing.T) {
		a := testApp("argocd", "")
		assert.Equal(t, "default/test-app", a.RBACName("argocd"))
	})
	t.Run("App in same namespace as controller when ns is not yet set", func(t *testing.T) {
		a := testApp("", "")
		assert.Equal(t, "default/test-app", a.RBACName("argocd"))
	})
}

func TestGetSummary(t *testing.T) {
	tree := ApplicationTree{}
	app := newTestApp()

	summary := tree.GetSummary(app)
	assert.Empty(t, summary.ExternalURLs)

	const annotationName = argocdcommon.AnnotationKeyLinkPrefix + "/my-link"
	const url = "https://example.com"
	app.Annotations = make(map[string]string)
	app.Annotations[annotationName] = url

	summary = tree.GetSummary(app)
	assert.Len(t, summary.ExternalURLs, 1)
	assert.Equal(t, url, summary.ExternalURLs[0])
}

func TestGetAppOfAppSummary(t *testing.T) {
	app := newTestApp()
	standardTree := &ApplicationTree{
		Nodes: []ResourceNode{
			{Name: "any-service", Kind: "Service"},
		},
	}

	summary := standardTree.GetSummary(app)
	assert.Empty(t, summary.ExternalURLs)
	assert.Empty(t, summary.Images)
	assert.False(t, summary.IsAppOfApps)

	appOfAppsTree := &ApplicationTree{
		Nodes: []ResourceNode{
			{Name: "children-app", Kind: "Application", Group: "argoproj.io"},
			{Name: "any-service", Kind: "Service", Group: ""},
		},
	}
	summary = appOfAppsTree.GetSummary(app)
	assert.True(t, summary.IsAppOfApps)
}

func TestApplicationSourcePluginParameters_Environ_string(t *testing.T) {
	params := ApplicationSourcePluginParameters{
		{
			Name:    "version",
			String_: new("1.2.3"),
		},
	}
	environ, err := params.Environ()
	require.NoError(t, err)
	assert.Len(t, environ, 2)
	assert.Contains(t, environ, "PARAM_VERSION=1.2.3")
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)
	assert.Contains(t, environ, fmt.Sprintf("ARGOCD_APP_PARAMETERS=%s", paramsJSON))
}

func TestApplicationSourcePluginParameters_Environ_array(t *testing.T) {
	params := ApplicationSourcePluginParameters{
		{
			Name:          "dependencies",
			OptionalArray: &OptionalArray{Array: []string{"redis", "minio"}},
		},
	}
	environ, err := params.Environ()
	require.NoError(t, err)
	assert.Len(t, environ, 3)
	assert.Contains(t, environ, "PARAM_DEPENDENCIES_0=redis")
	assert.Contains(t, environ, "PARAM_DEPENDENCIES_1=minio")
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)
	assert.Contains(t, environ, fmt.Sprintf("ARGOCD_APP_PARAMETERS=%s", paramsJSON))
}

func TestApplicationSourcePluginParameters_Environ_map(t *testing.T) {
	params := ApplicationSourcePluginParameters{
		{
			Name: "helm-parameters",
			OptionalMap: &OptionalMap{
				Map: map[string]string{
					"image.repo": "quay.io/argoproj/argo-cd",
					"image.tag":  "v2.4.0",
				},
			},
		},
	}
	environ, err := params.Environ()
	require.NoError(t, err)
	assert.Len(t, environ, 3)
	assert.Contains(t, environ, "PARAM_HELM_PARAMETERS_IMAGE_REPO=quay.io/argoproj/argo-cd")
	assert.Contains(t, environ, "PARAM_HELM_PARAMETERS_IMAGE_TAG=v2.4.0")
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)
	assert.Contains(t, environ, fmt.Sprintf("ARGOCD_APP_PARAMETERS=%s", paramsJSON))
}

func TestApplicationSourcePluginParameters_Environ_all(t *testing.T) {
	// Technically there's no rule against specifying multiple types as values. It's up to the CMP how to handle them.
	// Name collisions can happen for the convenience env vars. When in doubt, CMP authors should use the JSON env var.
	params := ApplicationSourcePluginParameters{
		{
			Name:    "some-name",
			String_: new("1.2.3"),
			OptionalArray: &OptionalArray{
				Array: []string{"redis", "minio"},
			},
			OptionalMap: &OptionalMap{
				Map: map[string]string{
					"image.repo": "quay.io/argoproj/argo-cd",
					"image.tag":  "v2.4.0",
				},
			},
		},
	}
	environ, err := params.Environ()
	require.NoError(t, err)
	assert.Len(t, environ, 6)
	assert.Contains(t, environ, "PARAM_SOME_NAME=1.2.3")
	assert.Contains(t, environ, "PARAM_SOME_NAME_0=redis")
	assert.Contains(t, environ, "PARAM_SOME_NAME_1=minio")
	assert.Contains(t, environ, "PARAM_SOME_NAME_IMAGE_REPO=quay.io/argoproj/argo-cd")
	assert.Contains(t, environ, "PARAM_SOME_NAME_IMAGE_TAG=v2.4.0")
	paramsJSON, err := json.Marshal(params)
	require.NoError(t, err)
	assert.Contains(t, environ, fmt.Sprintf("ARGOCD_APP_PARAMETERS=%s", paramsJSON))
}

func getApplicationSpec() *ApplicationSpec {
	return &ApplicationSpec{
		Source: &ApplicationSource{
			Path: "source",
		}, Sources: ApplicationSources{
			{
				Path: "sources/source1",
			}, {
				Path: "sources/source2",
			},
		},
	}
}

func TestGetSource(t *testing.T) {
	tests := []struct {
		name           string
		hasSources     bool
		hasSource      bool
		appSpec        *ApplicationSpec
		expectedSource ApplicationSource
	}{
		{"GetSource with Source and Sources field present", true, true, getApplicationSpec(), ApplicationSource{Path: "sources/source1"}},
		{"GetSource with only Sources field", true, false, getApplicationSpec(), ApplicationSource{Path: "sources/source1"}},
		{"GetSource with only Source field", false, true, getApplicationSpec(), ApplicationSource{Path: "source"}},
		{"GetSource with no Source and Sources field", false, false, getApplicationSpec(), ApplicationSource{}},
	}
	for _, testCase := range tests {
		testCopy := testCase
		t.Run(testCopy.name, func(t *testing.T) {
			if !testCopy.hasSources {
				testCopy.appSpec.Sources = nil
			}
			if !testCopy.hasSource {
				testCopy.appSpec.Source = nil
			}
			source := testCopy.appSpec.GetSource()
			assert.Equal(t, testCopy.expectedSource, source)
		})
	}
}

func TestGetSources(t *testing.T) {
	tests := []struct {
		name            string
		hasSources      bool
		hasSource       bool
		appSpec         *ApplicationSpec
		expectedSources ApplicationSources
	}{
		{"GetSources with Source and Sources field present", true, true, getApplicationSpec(), ApplicationSources{
			{Path: "sources/source1"},
			{Path: "sources/source2"},
		}},
		{"GetSources with only Sources field", true, false, getApplicationSpec(), ApplicationSources{
			{Path: "sources/source1"},
			{Path: "sources/source2"},
		}},
		{"GetSources with only Source field", false, true, getApplicationSpec(), ApplicationSources{
			{Path: "source"},
		}},
		{"GetSources with no Source and Sources field", false, false, getApplicationSpec(), ApplicationSources{}},
	}
	for _, testCase := range tests {
		testCopy := testCase
		t.Run(testCopy.name, func(t *testing.T) {
			if !testCopy.hasSources {
				testCopy.appSpec.Sources = nil
			}
			if !testCopy.hasSource {
				testCopy.appSpec.Source = nil
			}
			sources := testCopy.appSpec.GetSources()
			assert.Equal(t, testCopy.expectedSources, sources)
		})
	}
}

func TestOptionalArrayEquality(t *testing.T) {
	// Demonstrate that the JSON unmarshalling of an empty array parameter is an OptionalArray with the array field set
	// to an empty array.
	presentButEmpty := `{"array":[]}`
	param := ApplicationSourcePluginParameter{}
	err := json.Unmarshal([]byte(presentButEmpty), &param)
	require.NoError(t, err)
	jsonPresentButEmpty := param.OptionalArray
	require.Equal(t, &OptionalArray{Array: []string{}}, jsonPresentButEmpty)

	// We won't simulate the protobuf unmarshalling of an empty array parameter. By experimentation, this is how it's
	// unmarshalled.
	protobufPresentButEmpty := &OptionalArray{Array: nil}

	tests := []struct {
		name     string
		a        *OptionalArray
		b        *OptionalArray
		expected bool
	}{
		{"nil and nil", nil, nil, true},
		{"nil and empty", nil, jsonPresentButEmpty, false},
		{"nil and empty-containing-nil", nil, protobufPresentButEmpty, false},
		{"empty-containing-empty and nil", jsonPresentButEmpty, nil, false},
		{"empty-containing-nil and nil", protobufPresentButEmpty, nil, false},
		{"empty-containing-empty and empty-containing-empty", jsonPresentButEmpty, jsonPresentButEmpty, true},
		{"empty-containing-empty and empty-containing-nil", jsonPresentButEmpty, protobufPresentButEmpty, true},
		{"empty-containing-nil and empty-containing-empty", protobufPresentButEmpty, jsonPresentButEmpty, true},
		{"empty-containing-nil and empty-containing-nil", protobufPresentButEmpty, protobufPresentButEmpty, true},
		{"empty-containing-empty and non-empty", jsonPresentButEmpty, &OptionalArray{Array: []string{"a"}}, false},
		{"non-empty and empty-containing-nil", &OptionalArray{Array: []string{"a"}}, jsonPresentButEmpty, false},
		{"non-empty and non-empty", &OptionalArray{Array: []string{"a"}}, &OptionalArray{Array: []string{"a"}}, true},
		{"non-empty and non-empty different", &OptionalArray{Array: []string{"a"}}, &OptionalArray{Array: []string{"b"}}, false},
	}
	for _, testCase := range tests {
		testCopy := testCase
		t.Run(testCopy.name, func(t *testing.T) {
			assert.Equal(t, testCopy.expected, testCopy.a.Equals(testCopy.b))
		})
	}
}

func TestOptionalMapEquality(t *testing.T) {
	// Demonstrate that the JSON unmarshalling of an empty map parameter is an OptionalMap with the map field set
	// to an empty map.
	presentButEmpty := `{"map":{}}`
	param := ApplicationSourcePluginParameter{}
	err := json.Unmarshal([]byte(presentButEmpty), &param)
	require.NoError(t, err)
	jsonPresentButEmpty := param.OptionalMap
	require.Equal(t, &OptionalMap{Map: map[string]string{}}, jsonPresentButEmpty)

	// We won't simulate the protobuf unmarshalling of an empty map parameter. By experimentation, this is how it's
	// unmarshalled.
	protobufPresentButEmpty := &OptionalMap{Map: nil}

	tests := []struct {
		name     string
		a        *OptionalMap
		b        *OptionalMap
		expected bool
	}{
		{"nil and nil", nil, nil, true},
		{"nil and empty-containing-empty", nil, jsonPresentButEmpty, false},
		{"nil and empty-containing-nil", nil, protobufPresentButEmpty, false},
		{"empty-containing-empty and nil", jsonPresentButEmpty, nil, false},
		{"empty-containing-nil and nil", protobufPresentButEmpty, nil, false},
		{"empty-containing-empty and empty-containing-empty", jsonPresentButEmpty, jsonPresentButEmpty, true},
		{"empty-containing-empty and empty-containing-nil", jsonPresentButEmpty, protobufPresentButEmpty, true},
		{"empty-containing-empty and non-empty", jsonPresentButEmpty, &OptionalMap{Map: map[string]string{"a": "b"}}, false},
		{"empty-containing-nil and empty-containing-empty", protobufPresentButEmpty, jsonPresentButEmpty, true},
		{"empty-containing-nil and empty-containing-nil", protobufPresentButEmpty, protobufPresentButEmpty, true},
		{"non-empty and empty-containing-empty", &OptionalMap{Map: map[string]string{"a": "b"}}, jsonPresentButEmpty, false},
		{"non-empty and non-empty", &OptionalMap{Map: map[string]string{"a": "b"}}, &OptionalMap{Map: map[string]string{"a": "b"}}, true},
		{"non-empty and non-empty different", &OptionalMap{Map: map[string]string{"a": "b"}}, &OptionalMap{Map: map[string]string{"a": "c"}}, false},
	}
	for _, testCase := range tests {
		testCopy := testCase
		t.Run(testCopy.name, func(t *testing.T) {
			assert.Equal(t, testCopy.expected, testCopy.a.Equals(testCopy.b))
		})
	}
}

func TestApplicationSpec_GetSourcePtrByIndex(t *testing.T) {
	testCases := []struct {
		name        string
		application ApplicationSpec
		sourceIndex int
		expected    *ApplicationSource
	}{
		{
			name: "HasMultipleSources_ReturnsFirstSource",
			application: ApplicationSpec{
				Sources: []ApplicationSource{
					{RepoURL: "https://github.com/argoproj/test1.git"},
					{RepoURL: "https://github.com/argoproj/test2.git"},
				},
			},
			sourceIndex: 0,
			expected:    &ApplicationSource{RepoURL: "https://github.com/argoproj/test1.git"},
		},
		{
			name: "HasMultipleSources_ReturnsSourceAtIndex",
			application: ApplicationSpec{
				Sources: []ApplicationSource{
					{RepoURL: "https://github.com/argoproj/test1.git"},
					{RepoURL: "https://github.com/argoproj/test2.git"},
				},
			},
			sourceIndex: 1,
			expected:    &ApplicationSource{RepoURL: "https://github.com/argoproj/test2.git"},
		},
		{
			name: "HasSingleSource_ReturnsSource",
			application: ApplicationSpec{
				Source: &ApplicationSource{RepoURL: "https://github.com/argoproj/test.git"},
			},
			sourceIndex: 0,
			expected:    &ApplicationSource{RepoURL: "https://github.com/argoproj/test.git"},
		},
		{
			name: "HasSourceHydrator_NegativeIndex_ReturnsDrySource",
			application: ApplicationSpec{
				SourceHydrator: &SourceHydrator{
					DrySource: DrySource{
						RepoURL:        "https://github.com/argoproj/dry.git",
						Path:           "dry-path",
						TargetRevision: "main",
					},
					SyncSource: SyncSource{
						Path:         "sync-path",
						TargetBranch: "hydrated",
					},
				},
			},
			sourceIndex: -1,
			expected: &ApplicationSource{
				RepoURL:        "https://github.com/argoproj/dry.git",
				Path:           "dry-path",
				TargetRevision: "main",
			},
		},
		{
			name: "HasSourceHydrator_ZeroIndex_ReturnsSyncSource",
			application: ApplicationSpec{
				SourceHydrator: &SourceHydrator{
					DrySource: DrySource{
						RepoURL:        "https://github.com/argoproj/dry.git",
						Path:           "dry-path",
						TargetRevision: "main",
					},
					SyncSource: SyncSource{
						Path:         "sync-path",
						TargetBranch: "hydrated",
					},
				},
			},
			sourceIndex: 0,
			expected: &ApplicationSource{
				RepoURL:        "https://github.com/argoproj/dry.git",
				Path:           "sync-path",
				TargetRevision: "hydrated",
			},
		},
		{
			name: "HasSourceHydrator_PositiveIndex_ReturnsSyncSource",
			application: ApplicationSpec{
				SourceHydrator: &SourceHydrator{
					DrySource: DrySource{
						RepoURL:        "https://github.com/argoproj/dry.git",
						Path:           "dry-path",
						TargetRevision: "main",
					},
					SyncSource: SyncSource{
						Path:         "sync-path",
						TargetBranch: "hydrated",
					},
				},
			},
			sourceIndex: 1,
			expected: &ApplicationSource{
				RepoURL:        "https://github.com/argoproj/dry.git",
				Path:           "sync-path",
				TargetRevision: "hydrated",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := tc.application.GetSourcePtrByIndex(tc.sourceIndex)
			assert.Equal(t, tc.expected, actual)
		})
	}
}

func TestApplicationTree_GetShards(t *testing.T) {
	tree := &ApplicationTree{
		Nodes: []ResourceNode{
			{Name: "node 1"}, {Name: "node 2"}, {Name: "node 3"},
		},
		OrphanedNodes: []ResourceNode{
			{Name: "orph-node 1"}, {Name: "orph-node 2"}, {Name: "orph-node 3"},
		},
		Hosts: []HostInfo{
			{Name: "host 1"}, {Name: "host 2"}, {Name: "host 3"},
		},
	}

	shards := tree.GetShards(2)
	require.Len(t, shards, 5)
	require.Equal(t, &ApplicationTree{
		ShardsCount: 5,
		Nodes: []ResourceNode{
			{Name: "node 1"}, {Name: "node 2"},
		},
	}, shards[0])
	require.Equal(t, &ApplicationTree{
		Nodes:         []ResourceNode{{Name: "node 3"}},
		OrphanedNodes: []ResourceNode{{Name: "orph-node 1"}},
	}, shards[1])
	require.Equal(t, &ApplicationTree{
		OrphanedNodes: []ResourceNode{{Name: "orph-node 2"}, {Name: "orph-node 3"}},
	}, shards[2])
	require.Equal(t, &ApplicationTree{
		Hosts: []HostInfo{{Name: "host 1"}, {Name: "host 2"}},
	}, shards[3])
	require.Equal(t, &ApplicationTree{
		Hosts: []HostInfo{{Name: "host 3"}},
	}, shards[4])
}

func TestApplicationTree_Merge(t *testing.T) {
	tree := &ApplicationTree{}
	tree.Merge(&ApplicationTree{
		ShardsCount: 5,
		Nodes: []ResourceNode{
			{Name: "node 1"}, {Name: "node 2"},
		},
	})
	tree.Merge(&ApplicationTree{
		Nodes:         []ResourceNode{{Name: "node 3"}},
		OrphanedNodes: []ResourceNode{{Name: "orph-node 1"}},
	})
	tree.Merge(&ApplicationTree{
		OrphanedNodes: []ResourceNode{{Name: "orph-node 2"}, {Name: "orph-node 3"}},
	})
	tree.Merge(&ApplicationTree{
		Hosts: []HostInfo{{Name: "host 1"}, {Name: "host 2"}},
	})
	tree.Merge(&ApplicationTree{
		Hosts: []HostInfo{{Name: "host 3"}},
	})
	require.Equal(t, &ApplicationTree{
		Nodes: []ResourceNode{
			{Name: "node 1"}, {Name: "node 2"}, {Name: "node 3"},
		},
		OrphanedNodes: []ResourceNode{
			{Name: "orph-node 1"}, {Name: "orph-node 2"}, {Name: "orph-node 3"},
		},
		Hosts: []HostInfo{
			{Name: "host 1"}, {Name: "host 2"}, {Name: "host 3"},
		},
	}, tree)
}

func TestAppProject_ValidateDestinationServiceAccount(t *testing.T) {
	testData := []struct {
		server                string
		namespace             string
		defaultServiceAccount string
		expectedErrMsg        string
	}{
		{
			// Given, a project
			// When, a default destination service account with all valid fields is added to it,
			// Then, there is no error.
			server:                "https://192.168.99.100:8443",
			namespace:             "test-ns",
			defaultServiceAccount: "test-sa",
			expectedErrMsg:        "",
		},
		{
			// Given, a project
			// When, a default destination service account with negation glob pattern for server is added,
			// Then, there is an error with appropriate message.
			server:                "!abc",
			namespace:             "test-ns",
			defaultServiceAccount: "test-sa",
			expectedErrMsg:        "server has an invalid format, '!abc'",
		},
		{
			// Given, a project
			// When, a default destination service account with empty namespace is added to it,
			// Then, there is no error.
			server:                "https://192.168.99.100:8443",
			namespace:             "",
			defaultServiceAccount: "test-sa",
			expectedErrMsg:        "",
		},
		{
			// Given, a project,
			// When, a default destination service account with negation glob pattern for server is added,
			// Then, there is an error with appropriate message.
			server:                "!*",
			namespace:             "test-ns",
			defaultServiceAccount: "test-sa",
			expectedErrMsg:        "server has an invalid format, '!*'",
		},
		{
			// Given, a project,
			// When, a default destination service account with negation glob pattern for namespace is added,
			// Then, there is an error with appropriate message.
			server:                "https://192.168.99.100:8443",
			namespace:             "!*",
			defaultServiceAccount: "test-sa",
			expectedErrMsg:        "namespace has an invalid format, '!*'",
		},
		{
			// Given, a project,
			// When, a default destination service account with negation glob pattern for namespace is added,
			// Then, there is an error with appropriate message.
			server:                "https://192.168.99.100:8443",
			namespace:             "!abc",
			defaultServiceAccount: "test-sa",
			expectedErrMsg:        "namespace has an invalid format, '!abc'",
		},
		{
			// Given, a project,
			// When, a default destination service account with empty service account is added,
			// Then, there is an error with appropriate message.
			server:                "https://192.168.99.100:8443",
			namespace:             "test-ns",
			defaultServiceAccount: "",
			expectedErrMsg:        "defaultServiceAccount has an invalid format, ''",
		},
		{
			// Given, a project,
			// When, a default destination service account with service account having just white spaces is added,
			// Then, there is an error with appropriate message.
			server:                "https://192.168.99.100:8443",
			namespace:             "test-ns",
			defaultServiceAccount: "   ",
			expectedErrMsg:        "defaultServiceAccount has an invalid format, '   '",
		},
		{
			// Given, a project,
			// When, a default destination service account with service account having backwards slash char is added,
			// Then, there is an error with appropriate message.
			server:                "https://192.168.99.100:8443",
			namespace:             "test-ns",
			defaultServiceAccount: "test\\sa",
			expectedErrMsg:        "defaultServiceAccount has an invalid format, 'test\\sa'",
		},
		{
			// Given, a project,
			// When, a default destination service account with service account having forward slash char is added,
			// Then, there is an error with appropriate message.
			server:                "https://192.168.99.100:8443",
			namespace:             "test-ns",
			defaultServiceAccount: "test/sa",
			expectedErrMsg:        "defaultServiceAccount has an invalid format, 'test/sa'",
		},
		{
			// Given, a project,
			// When, a default destination service account with service account having square braces char is added,
			// Then, there is an error with appropriate message.
			server:                "https://192.168.99.100:8443",
			namespace:             "test-ns",
			defaultServiceAccount: "[test-sa]",
			expectedErrMsg:        "defaultServiceAccount has an invalid format, '[test-sa]'",
		},
		{
			// Given, a project,
			// When, a default destination service account with service account having curly braces char is added,
			// Then, there is an error with appropriate message.
			server:                "https://192.168.99.100:8443",
			namespace:             "test-ns",
			defaultServiceAccount: "{test-sa}",
			expectedErrMsg:        "defaultServiceAccount has an invalid format, '{test-sa}'",
		},
		{
			// Given, a project,
			// When, a default destination service account with service account having curly braces char is added,
			// Then, there is an error with appropriate message.
			server:                "[[ech*",
			namespace:             "test-ns",
			defaultServiceAccount: "test-sa",
			expectedErrMsg:        "server has an invalid format, '[[ech*'",
		},
		{
			// Given, a project,
			// When, a default destination service account with service account having curly braces char is added,
			// Then, there is an error with appropriate message.
			server:                "https://192.168.99.100:8443",
			namespace:             "[[ech*",
			defaultServiceAccount: "test-sa",
			expectedErrMsg:        "namespace has an invalid format, '[[ech*'",
		},
	}
	for _, data := range testData {
		proj := AppProject{
			Spec: AppProjectSpec{
				DestinationServiceAccounts: []ApplicationDestinationServiceAccount{
					{
						Server:                data.server,
						Namespace:             data.namespace,
						DefaultServiceAccount: data.defaultServiceAccount,
					},
				},
			},
		}
		err := proj.ValidateProject()
		if data.expectedErrMsg == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, data.expectedErrMsg)
		}
	}
}

func TestCluster_ParseProxyUrl(t *testing.T) {
	testData := []struct {
		url            string
		expectedErrMsg string
	}{
		{
			url:            "https://192.168.99.100:8443",
			expectedErrMsg: "",
		},
		{
			url:            "test://!abc",
			expectedErrMsg: "failed to parse proxy url, unsupported scheme \"test\", must be http, https, or socks5",
		},
		{
			url:            "http://192.168.99.100:8443",
			expectedErrMsg: "",
		},
		{
			url:            "socks5://192.168.99.100:8443",
			expectedErrMsg: "",
		},
	}
	for _, data := range testData {
		_, err := ParseProxyUrl(data.url)
		if data.expectedErrMsg == "" {
			require.NoError(t, err)
		} else {
			require.ErrorContains(t, err, data.expectedErrMsg)
		}
	}
}

func TestSyncWindow_Hash(t *testing.T) {
	tests := []struct {
		name        string
		window      *InlineSyncWindow
		expectError bool
		errorMsg    string
	}{
		{
			name: "valid sync window should hash successfully",
			window: &InlineSyncWindow{
				Kind:           "allow",
				Schedule:       "0 0 * * *",
				Duration:       "1h",
				TimeZone:       "UTC",
				ManualSync:     true,
				Applications:   []string{"app1", "app2"},
				Namespaces:     []string{"ns1", "ns2"},
				Clusters:       []string{"cluster1", "cluster2"},
				UseAndOperator: false,
				Description:    "test window",
			},
			expectError: false,
		},
		{
			name: "empty sync window should hash successfully",
			window: &InlineSyncWindow{
				Kind:     "deny",
				Schedule: "0 0 * * *",
				Duration: "30m",
			},
			expectError: false,
		},
		{
			name: "sync window with nil should hash successfully",
			window: &InlineSyncWindow{
				Kind:     "allow",
				Schedule: "0 0 * * *",
				Duration: "1h",
			},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hash, err := tt.window.HashIdentity()

			if tt.expectError {
				require.Error(t, err)
				if tt.errorMsg != "" {
					require.Contains(t, err.Error(), tt.errorMsg)
				}
			} else {
				require.NoError(t, err)
				require.NotZero(t, hash, "hash should not be zero for valid sync window")
			}
		})
	}

	// Test that different sync windows produce different hashes
	t.Run("different sync windows should have different hashes", func(t *testing.T) {
		window1 := &InlineSyncWindow{
			Kind:     "allow",
			Schedule: "0 0 * * *",
			Duration: "1h",
		}
		window2 := &InlineSyncWindow{
			Kind:     "deny",
			Schedule: "0 0 * * *",
			Duration: "1h",
		}
		window3 := &InlineSyncWindow{
			Kind:     "allow",
			Schedule: "0 1 * * *",
			Duration: "1h",
		}

		hash1, err1 := window1.HashIdentity()
		hash2, err2 := window2.HashIdentity()
		hash3, err3 := window3.HashIdentity()

		require.NoError(t, err1)
		require.NoError(t, err2)
		require.NoError(t, err3)

		require.NotEqual(t, hash1, hash2, "different kind should produce different hash")
		require.NotEqual(t, hash1, hash3, "different schedule should produce different hash")
		require.NotEqual(t, hash2, hash3, "different windows should produce different hashes")
	})

	// Test that identical sync windows produce the same hash
	t.Run("identical sync windows should have same hash", func(t *testing.T) {
		window1 := &InlineSyncWindow{
			Kind:     "allow",
			Schedule: "0 0 * * *",
			Duration: "1h",
			TimeZone: "UTC",
		}
		window2 := &InlineSyncWindow{
			Kind:     "allow",
			Schedule: "0 0 * * *",
			Duration: "1h",
			TimeZone: "UTC",
		}

		hash1, err1 := window1.HashIdentity()
		hash2, err2 := window2.HashIdentity()

		require.NoError(t, err1)
		require.NoError(t, err2)
		require.Equal(t, hash1, hash2, "identical windows should produce same hash")
	})

	// Test that windows with different ManualSync or Description but same core identity produce same hash
	t.Run("windows with different metadata should have same identity hash", func(t *testing.T) {
		window1 := &InlineSyncWindow{
			Kind:        "allow",
			Schedule:    "0 0 * * *",
			Duration:    "1h",
			ManualSync:  false,
			Description: "first window",
		}
		window2 := &InlineSyncWindow{
			Kind:        "allow",
			Schedule:    "0 0 * * *",
			Duration:    "1h",
			ManualSync:  true,
			Description: "second window with different description",
		}

		hash1, err1 := window1.HashIdentity()
		hash2, err2 := window2.HashIdentity()

		require.NoError(t, err1)
		require.NoError(t, err2)
		require.Equal(t, hash1, hash2, "windows with same core identity but different metadata should produce same hash")
	})
}

func TestSanitized(t *testing.T) {
	now := metav1.Now()
	cluster := &Cluster{
		ID:     "123",
		Server: "https://example.com",
		Name:   "example",
		Info: ClusterInfo{
			ConnectionState: ConnectionState{
				Status:     ConnectionStatusSuccessful,
				Message:    "Connection successful",
				ModifiedAt: &now,
			},
			ServerVersion:     "v1.0.0",
			CacheInfo:         ClusterCacheInfo{},
			ApplicationsCount: 0,
			APIVersions:       nil,
		},
		Namespaces: []string{"default", "kube-system"},
		Project:    "default",
		Labels: map[string]string{
			"env": "production",
		},
		Annotations: map[string]string{
			"annotation-key": "annotation-value",
		},
		Config: ClusterConfig{
			Username:    "admin",
			Password:    "password123",
			BearerToken: "abc",
			TLSClientConfig: TLSClientConfig{
				Insecure:   true,
				ServerName: "server",
				CertData:   []byte("random bytes we don't want to show in the API response"),
				KeyData:    []byte("random bytes we don't want to show in the API response"),
				CAData:     []byte("random bytes we don't want to show in the API response"),
				CATrust:    ClusterCATrustSystem,
			},
			ExecProviderConfig: &ExecProviderConfig{
				Command:    "this should be omitted in API",
				Args:       []string{"this should be omitted in API"},
				APIVersion: "this should be omitted in API",
			},
		},
	}

	assert.Equal(t, &Cluster{
		ID:     "123",
		Server: "https://example.com",
		Name:   "example",
		Info: ClusterInfo{
			ConnectionState: ConnectionState{
				Status:     ConnectionStatusSuccessful,
				Message:    "Connection successful",
				ModifiedAt: &now,
			},
			ServerVersion:     "v1.0.0",
			CacheInfo:         ClusterCacheInfo{},
			ApplicationsCount: 0,
			APIVersions:       nil,
		},
		Namespaces:  []string{"default", "kube-system"},
		Project:     "default",
		Labels:      map[string]string{"env": "production"},
		Annotations: map[string]string{"annotation-key": "annotation-value"},
		Config: ClusterConfig{
			TLSClientConfig: TLSClientConfig{
				Insecure:   true,
				ServerName: "server",
				CATrust:    ClusterCATrustSystem,
			},
		},
	}, cluster.Sanitized())
}

func TestCluster_HashIdentity(t *testing.T) {
	t.Run("valid cluster produces non-zero hash", func(t *testing.T) {
		cluster := &Cluster{
			ID:     "cluster-123",
			Server: "https://example.com:6443",
			Name:   "production-cluster",
			Config: ClusterConfig{
				TLSClientConfig: TLSClientConfig{
					Insecure: true,
				},
			},
		}
		hash := cluster.HashIdentity(0)
		require.NotZero(t, hash, "hash should not be zero")
	})

	t.Run("minimal cluster produces hash", func(t *testing.T) {
		cluster := &Cluster{
			Server: "https://minimal.example.com",
		}
		hash := cluster.HashIdentity(0)
		require.NotZero(t, hash)
	})

	t.Run("empty cluster produces hash", func(t *testing.T) {
		cluster := &Cluster{}
		hash := cluster.HashIdentity(0)
		require.NotZero(t, hash)
	})

	t.Run("deterministic - same cluster produces same hash", func(t *testing.T) {
		cluster := &Cluster{
			ID:     "test-id",
			Server: "https://test.example.com",
			Name:   "test-cluster",
			Config: ClusterConfig{
				BearerToken: "token123",
			},
		}
		hash1 := cluster.HashIdentity(0)
		hash2 := cluster.HashIdentity(0)
		assert.Equal(t, hash1, hash2, "identical clusters should produce identical hashes")
	})

	t.Run("different ID produces same hash", func(t *testing.T) {
		// ID has json:"-" tag so it's excluded from JSON marshaling,
		// therefore it doesn't affect the hash identity
		base := &Cluster{
			ID:     "same-id",
			Server: "https://same.example.com",
			Name:   "same-name",
			Config: ClusterConfig{},
		}
		different := &Cluster{
			ID:     "different-id",
			Server: "https://same.example.com",
			Name:   "same-name",
			Config: ClusterConfig{},
		}
		hash1 := base.HashIdentity(0)
		hash2 := different.HashIdentity(0)
		assert.Equal(t, hash1, hash2, "ID should not affect hash since it has json:\"-\" tag")
	})

	t.Run("different Server produces different hash", func(t *testing.T) {
		base := &Cluster{
			ID:     "same-id",
			Server: "https://same.example.com",
			Name:   "same-name",
			Config: ClusterConfig{},
		}
		different := &Cluster{
			ID:     "same-id",
			Server: "https://different.example.com",
			Name:   "same-name",
			Config: ClusterConfig{},
		}
		hash1 := base.HashIdentity(0)
		hash2 := different.HashIdentity(0)
		assert.NotEqual(t, hash1, hash2)
	})

	t.Run("different Name produces different hash", func(t *testing.T) {
		base := &Cluster{
			ID:     "same-id",
			Server: "https://same.example.com",
			Name:   "same-name",
			Config: ClusterConfig{},
		}
		different := &Cluster{
			ID:     "same-id",
			Server: "https://same.example.com",
			Name:   "different-name",
			Config: ClusterConfig{},
		}
		hash1 := base.HashIdentity(0)
		hash2 := different.HashIdentity(0)
		assert.NotEqual(t, hash1, hash2)
	})

	t.Run("non-identity fields do not affect hash", func(t *testing.T) {
		cluster1 := &Cluster{
			ID:         "test-id",
			Server:     "https://test.example.com",
			Name:       "test-cluster",
			Namespaces: []string{"ns1", "ns2"},
			Project:    "project1",
			Labels:     map[string]string{"env": "prod"},
			Info: ClusterInfo{
				ServerVersion:     "v1.28.0",
				ApplicationsCount: 5,
			},
			Config: ClusterConfig{
				BearerToken: "token123",
			},
		}
		cluster2 := &Cluster{
			ID:         "test-id",
			Server:     "https://test.example.com",
			Name:       "test-cluster",
			Namespaces: []string{"ns3"},
			Project:    "project2",
			Labels:     map[string]string{"env": "dev"},
			Info: ClusterInfo{
				ServerVersion:     "v1.30.0",
				ApplicationsCount: 10,
			},
			Config: ClusterConfig{
				BearerToken: "token123",
			},
		}
		hash1 := cluster1.HashIdentity(0)
		hash2 := cluster2.HashIdentity(0)
		assert.Equal(t, hash1, hash2, "clusters with same identity fields but different non-identity fields should have same hash")
	})

	t.Run("different Config produces different hash", func(t *testing.T) {
		base := &Cluster{
			ID:     "test-id",
			Server: "https://test.example.com",
			Name:   "test-cluster",
			Config: ClusterConfig{
				BearerToken: "token1",
			},
		}
		different := &Cluster{
			ID:     "test-id",
			Server: "https://test.example.com",
			Name:   "test-cluster",
			Config: ClusterConfig{
				BearerToken: "token2",
			},
		}
		hash1 := base.HashIdentity(0)
		hash2 := different.HashIdentity(0)
		assert.NotEqual(t, hash1, hash2)
	})
}

func TestSourceHydrator_Equals(t *testing.T) {
	tests := []struct {
		name     string
		a        SourceHydrator
		b        SourceHydrator
		expected bool
	}{
		{"different SourceHydrators", SourceHydrator{}, SourceHydrator{DrySource: DrySource{Helm: &ApplicationSourceHelm{Namespace: "test"}}}, false},
		{"equal SourceHydrators", SourceHydrator{DrySource: DrySource{Helm: &ApplicationSourceHelm{Namespace: "test"}}}, SourceHydrator{DrySource: DrySource{Helm: &ApplicationSourceHelm{Namespace: "test"}}}, true},
	}

	for _, testCase := range tests {
		testCopy := testCase
		t.Run(testCopy.name, func(t *testing.T) {
			assert.Equal(t, testCopy.expected, testCopy.a.DeepEquals(testCopy.b))
		})
	}
}

// The hydrator copies spec.sourceHydrator into the Application status and later compares the two to decide whether
// the config changed. The copy goes through JSON, which drops empty lists and maps (omitempty), while the API server
// keeps them in the spec exactly as the user wrote them. The comparison must not treat that as a change.
func TestSourceHydrator_DeepEquals_CopyStoredInStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		drySource string
	}{
		{"no tool config", `{}`},
		{"helm with value files", `{"helm":{"valueFiles":["values.yaml"]}}`},
		{"helm with values object", `{"helm":{"valuesObject":{"a":"b"}}}`},
		{"empty helm", `{"helm":{}}`},
		{"empty helm value files", `{"helm":{"valueFiles":[]}}`},
		{"empty helm parameters", `{"helm":{"parameters":[]}}`},
		{"empty helm file parameters", `{"helm":{"fileParameters":[]}}`},
		{"empty helm values object", `{"helm":{"valuesObject":{}}}`},
		{"empty kustomize", `{"kustomize":{}}`},
		{"empty kustomize common labels", `{"kustomize":{"commonLabels":{}}}`},
		{"empty kustomize common annotations", `{"kustomize":{"commonAnnotations":{}}}`},
		{"empty kustomize images", `{"kustomize":{"images":[]}}`},
		{"empty kustomize patches", `{"kustomize":{"patches":[]}}`},
		{"empty directory", `{"directory":{}}`},
		{"empty jsonnet ext vars", `{"directory":{"jsonnet":{"extVars":[]}}}`},
		{"empty jsonnet libs", `{"directory":{"jsonnet":{"libs":[]}}}`},
		{"empty plugin env", `{"plugin":{"name":"my-plugin","env":[]}}`},
		{"empty plugin parameters", `{"plugin":{"name":"my-plugin","parameters":[]}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// As read from the API server.
			spec := SourceHydrator{SyncSource: SyncSource{TargetBranch: "env/test", Path: "app"}}
			require.NoError(t, json.Unmarshal([]byte(tt.drySource), &spec.DrySource))

			// As written to the status and read back.
			data, err := json.Marshal(spec)
			require.NoError(t, err)
			var stored SourceHydrator
			require.NoError(t, json.Unmarshal(data, &stored))

			assert.True(t, spec.DeepEquals(stored), "spec %s was stored as %s", tt.drySource, data)
			assert.True(t, stored.DeepEquals(spec))
		})
	}
}

func TestSourceHydrator_GetSyncSource(t *testing.T) {
	hydrator := SourceHydrator{
		DrySource: DrySource{
			RepoURL:        "https://example.com/dry-repo",
			TargetRevision: "main",
			Path:           "dry",
		},
		SyncSource: SyncSource{
			RepoURL:      "https://example.com/sync-repo",
			TargetBranch: "hydrated",
			Path:         "sync-path",
		},
	}

	source := hydrator.GetSyncSource()
	assert.Equal(t, "https://example.com/sync-repo", source.RepoURL)
	assert.Equal(t, "sync-path", source.Path)
	assert.Equal(t, "hydrated", source.TargetRevision)
}

func TestSourceHydrator_GetSyncSource_DefaultRepoURL(t *testing.T) {
	hydrator := SourceHydrator{
		DrySource: DrySource{
			RepoURL:        "https://example.com/dry-repo",
			TargetRevision: "main",
			Path:           "dry",
		},
		SyncSource: SyncSource{
			TargetBranch: "hydrated",
			Path:         "sync-path",
		},
	}

	source := hydrator.GetSyncSource()
	assert.Equal(t, "https://example.com/dry-repo", source.RepoURL)
	assert.Equal(t, "sync-path", source.Path)
	assert.Equal(t, "hydrated", source.TargetRevision)
}

func TestApplicationSpec_GetHydrateToSource_UsesSyncSourceRepo(t *testing.T) {
	spec := ApplicationSpec{
		SourceHydrator: &SourceHydrator{
			DrySource: DrySource{
				RepoURL:        "https://example.com/dry-repo",
				TargetRevision: "main",
				Path:           "dry",
			},
			SyncSource: SyncSource{
				RepoURL:      "https://example.com/sync-repo",
				TargetBranch: "hydrated",
				Path:         "sync-path",
			},
			HydrateTo: &HydrateTo{TargetBranch: "staging"},
		},
	}

	source := spec.GetHydrateToSource()
	assert.Equal(t, "https://example.com/sync-repo", source.RepoURL)
	assert.Equal(t, "sync-path", source.Path)
	assert.Equal(t, "staging", source.TargetRevision)
}

func TestIgnoreDifferences_Equals(t *testing.T) {
	tests := []struct {
		name     string
		a        IgnoreDifferences
		b        IgnoreDifferences
		expected bool
	}{
		{
			name:     "nil and nil are equal",
			a:        nil,
			b:        nil,
			expected: true,
		},
		{
			name:     "nil and empty slice are equal",
			a:        nil,
			b:        IgnoreDifferences{},
			expected: true,
		},
		{
			name:     "empty slice and nil are equal",
			a:        IgnoreDifferences{},
			b:        nil,
			expected: true,
		},
		{
			name:     "empty slice and empty slice are equal",
			a:        IgnoreDifferences{},
			b:        IgnoreDifferences{},
			expected: true,
		},
		{
			name:     "non-empty slice and nil are not equal",
			a:        IgnoreDifferences{{Kind: "Deployment"}},
			b:        nil,
			expected: false,
		},
		{
			name:     "nil and non-empty slice are not equal",
			a:        nil,
			b:        IgnoreDifferences{{Kind: "Deployment"}},
			expected: false,
		},
		{
			name:     "equal non-empty slices are equal",
			a:        IgnoreDifferences{{Kind: "Deployment", JSONPointers: []string{"/spec/replicas"}}},
			b:        IgnoreDifferences{{Kind: "Deployment", JSONPointers: []string{"/spec/replicas"}}},
			expected: true,
		},
		{
			name:     "different non-empty slices are not equal",
			a:        IgnoreDifferences{{Kind: "Deployment"}},
			b:        IgnoreDifferences{{Kind: "Service"}},
			expected: false,
		},
	}

	for _, testCase := range tests {
		testCopy := testCase
		t.Run(testCopy.name, func(t *testing.T) {
			assert.Equal(t, testCopy.expected, testCopy.a.Equals(testCopy.b))
		})
	}
}

// TestSyncPolicyAutomatedSerialisation verifies that prune, selfHeal, and
// allowEmpty are serialised correctly as pointer types.  Nil pointers are
// omitted from JSON (no opinion), while explicit false or true are always
// present.  This is the key regression guard: before this fix the fields were
// plain bool with omitempty, so an explicit false was dropped from JSON merge
// patches, making it impossible to reset them from true back to false via GitOps.
func TestSyncPolicyAutomatedSerialisation(t *testing.T) {
	tests := []struct {
		name        string
		automated   SyncPolicyAutomated
		wantPresent map[string]bool // which keys must be present in JSON
		wantValues  map[string]bool // expected value for each present key
	}{
		{
			name:        "nil pointers omit all fields",
			automated:   SyncPolicyAutomated{Prune: nil, SelfHeal: nil, AllowEmpty: nil},
			wantPresent: map[string]bool{"prune": false, "selfHeal": false, "allowEmpty": false},
		},
		{
			name:        "explicit false is serialised",
			automated:   SyncPolicyAutomated{Prune: new(false), SelfHeal: new(false), AllowEmpty: new(false)},
			wantPresent: map[string]bool{"prune": true, "selfHeal": true, "allowEmpty": true},
			wantValues:  map[string]bool{"prune": false, "selfHeal": false, "allowEmpty": false},
		},
		{
			name:        "explicit true is serialised",
			automated:   SyncPolicyAutomated{Prune: new(true), SelfHeal: new(true), AllowEmpty: new(true)},
			wantPresent: map[string]bool{"prune": true, "selfHeal": true, "allowEmpty": true},
			wantValues:  map[string]bool{"prune": true, "selfHeal": true, "allowEmpty": true},
		},
		{
			name:        "mixed - each field independently controlled",
			automated:   SyncPolicyAutomated{Prune: new(true), SelfHeal: nil, AllowEmpty: new(false)},
			wantPresent: map[string]bool{"prune": true, "selfHeal": false, "allowEmpty": true},
			wantValues:  map[string]bool{"prune": true, "allowEmpty": false},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := json.Marshal(tt.automated)
			require.NoError(t, err)

			var raw map[string]any
			require.NoError(t, json.Unmarshal(data, &raw))

			for field, shouldBePresent := range tt.wantPresent {
				_, present := raw[field]
				assert.Equal(t, shouldBePresent, present, "field %q presence mismatch in JSON: %s", field, string(data))
				if shouldBePresent {
					assert.Equal(t, tt.wantValues[field], raw[field], "field %q value mismatch in JSON: %s", field, string(data))
				}
			}

			// Round-trip: unmarshal back and confirm pointer semantics are preserved.
			var got SyncPolicyAutomated
			require.NoError(t, json.Unmarshal(data, &got))
			assert.Equal(t, tt.automated.Prune, got.Prune)
			assert.Equal(t, tt.automated.SelfHeal, got.SelfHeal)
			assert.Equal(t, tt.automated.AllowEmpty, got.AllowEmpty)
		})
	}
}

func TestSyncWindows_SyncOverrun(t *testing.T) {
	t.Run("DenyWindowWithoutOverrunBlocksContinuingSync", func(t *testing.T) {
		// given - a deny window without allowSyncOverrun
		proj := newTestProjectWithSyncWindows()
		deny := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     "* * * * *",
			Duration:     "1h",
			Applications: []string{"*"},
		}
		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, deny)

		// Operation started 5 minutes ago
		operationStartTime := time.Now().Add(-5 * time.Minute)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be blocked
		require.NoError(t, err)
		assert.False(t, canSync)
	})

	t.Run("DenyWindowWithOverrunBlocksNewSync", func(t *testing.T) {
		// given - a deny window with allowSyncOverrun enabled
		proj := newTestProjectWithSyncWindows()
		deny := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     "* * * * *",
			Duration:     "1h",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}
		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, deny)

		// when - checking if new sync can start (no operation start time)
		canSync, err := proj.Spec.SyncWindows.CanSync(false, nil)

		// then - new sync should be blocked
		require.NoError(t, err)
		assert.False(t, canSync)
	})

	t.Run("DenyWindowWithOverrunBlocksSyncThatStartedDuringDeny", func(t *testing.T) {
		// given - a deny window with allowSyncOverrun enabled
		proj := newTestProjectWithSyncWindows()
		deny := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     "* * * * *", // Always active
			Duration:     "1h",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}
		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, deny)

		// Operation started 5 minutes ago (during the deny window, which was already active)
		operationStartTime := time.Now().Add(-5 * time.Minute)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be blocked because it wasn't allowed when it started
		require.NoError(t, err)
		assert.False(t, canSync)
	})

	t.Run("AllowsOverrunWhenAllDenyWindowsHaveIt", func(t *testing.T) {
		// given - all deny windows have syncOverrun enabled
		windows := SyncWindows{
			&InlineSyncWindow{Kind: "deny", SyncOverrun: true},
			&InlineSyncWindow{Kind: "deny", SyncOverrun: true},
		}

		// when - checking if overrun is allowed
		denyAllowsOverrun := windows.denyAllowsOverrun()

		// then - should return true (all deny windows allow it)
		assert.True(t, denyAllowsOverrun)
	})

	t.Run("DisallowsOverrunWhenOneDenyWindowDoesntHaveIt", func(t *testing.T) {
		// given - mixed deny windows, one without syncOverrun
		windows := SyncWindows{
			&InlineSyncWindow{Kind: "deny", SyncOverrun: false},
			&InlineSyncWindow{Kind: "deny", SyncOverrun: true},
		}

		// when - checking if overrun is allowed
		denyAllowsOverrun := windows.denyAllowsOverrun()

		// then - should return false (not all deny windows allow it)
		assert.False(t, denyAllowsOverrun)
	})

	t.Run("DisallowsOverrunWhenNoDenyWindowsHaveIt", func(t *testing.T) {
		// given - deny windows without syncOverrun
		windows := SyncWindows{
			&InlineSyncWindow{Kind: "deny", SyncOverrun: false},
		}

		// when - checking if overrun is allowed
		denyAllowsOverrun := windows.denyAllowsOverrun()

		// then - should return false
		assert.False(t, denyAllowsOverrun)
	})

	t.Run("AllowsOverrunIgnoresAllowWindows", func(t *testing.T) {
		// given - deny window with syncOverrun and allow windows
		windows := SyncWindows{
			&InlineSyncWindow{Kind: "allow", SyncOverrun: false},
			&InlineSyncWindow{Kind: "deny", SyncOverrun: true},
		}

		// when - checking if overrun is allowed
		denyAllowsOverrun := windows.denyAllowsOverrun()

		// then - should return true (only deny windows matter)
		assert.True(t, denyAllowsOverrun)
	})

	t.Run("AllowsSyncToContinueWhenStartedBeforeDenyWindowWithOverrun", func(t *testing.T) {
		// given - a deny window with syncOverrun that became active after operation started
		proj := newTestProjectWithSyncWindows() // Has an always-active allow window

		// Create a deny window that's currently active
		// Using current time to create a schedule that's active now
		now := time.Now().In(time.UTC)
		// Duration of 15 minutes means it will be active for 15 minutes starting from this minute
		schedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		deny := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     schedule,
			Duration:     "15m",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}
		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, deny)

		// Operation started 25 minutes ago, before this deny window became active
		operationStartTime := now.Add(-25 * time.Minute)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be allowed to continue (overrun)
		require.NoError(t, err)
		assert.True(t, canSync)
	})

	t.Run("DeniesSyncThatStartedWhenInactiveAllowsBlockedIt", func(t *testing.T) {
		// given - a deny window with syncOverrun that's currently active
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Create an allow window that's currently INACTIVE (was active 2 hours ago)
		// This creates a scenario where at operation start time (1 hour ago),
		// there were no active windows but inactive allows were present
		inactiveAllowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-3*time.Hour).Hour())
		inactiveAllow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     inactiveAllowSchedule,
			Duration:     "30m", // Was active 3 hours ago for 30 minutes
			Applications: []string{"*"},
			ManualSync:   false,
		}

		// Create a deny window that's currently active (just started)
		activeDenySchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		activeDeny := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     activeDenySchedule,
			Duration:     "1h",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, inactiveAllow, activeDeny)

		// Operation started 1 hour ago, when there were no active windows
		// but inactive allows were created after sync was started (which blocks syncs)
		operationStartTime := now.Add(-1 * time.Hour)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be denied because it was blocked by inactive allows
		// after it started (even though overrun is enabled)
		require.NoError(t, err)
		assert.False(t, canSync)
	})

	t.Run("AllowsSyncWhenStartedDuringAllowWindowWithOverrun", func(t *testing.T) {
		// given - an allow window with syncOverrun that's currently active
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Create an allow window with manual sync enabled that's was ACTIVE 1h ago
		allowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allowSchedule,
			Duration:     "30m",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, allow)

		// Operation started 45 minutes ago during allow
		operationStartTime := now.Add(-45 * time.Minute)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be allowed (allow with overrun enabled)
		require.NoError(t, err)
		assert.True(t, canSync)
	})

	t.Run("DeniesSyncWhenStartedDuringAllowWindowWithoutOverrun", func(t *testing.T) {
		// given - an allow window with syncOverrun that's currently active
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Create an allow window with manual sync enabled that's was ACTIVE 1h ago
		allowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allowSchedule,
			Duration:     "30m",
			Applications: []string{"*"},
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, allow)

		// Operation started 45 minutes ago during allow
		operationStartTime := now.Add(-45 * time.Minute)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be denied (allow without overrun enabled)
		require.NoError(t, err)
		assert.False(t, canSync)
	})

	t.Run("DeniesSyncStartedInAllowWithOverrunWhenTransitionsToDenyWithoutOverrun", func(t *testing.T) {
		// Scenario: Sync starts during an allow window with overrun enabled,
		// then a deny window WITHOUT overrun becomes active.
		// Expected: Sync is DENIED because the current deny window doesn't allow overrun.
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Create an allow window that WAS active 1 hour ago for 30 minutes, with overrun
		allowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allowSchedule,
			Duration:     "30m",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		// Create a deny window that's currently ACTIVE (without overrun)
		denySchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		deny := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     denySchedule,
			Duration:     "1h",
			Applications: []string{"*"},
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, allow, deny)

		// Sync started 45 minutes ago during the allow window
		operationStartTime := now.Add(-45 * time.Minute)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be denied because current deny window doesn't allow overrun
		require.NoError(t, err)
		assert.False(t, canSync)
	})

	t.Run("AllowsSyncStartedInAllowWithoutOverrunWhenTransitionsToDenyWithOverrun", func(t *testing.T) {
		// Scenario: Sync starts during an allow window WITHOUT overrun enabled,
		// then a deny window WITH overrun becomes active.
		// Expected: Sync is ALLOWED because the current deny window allows overrun,
		// and the sync was permitted when it started (even though the original allow didn't have overrun).
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Create an allow window that WAS active 1 hour ago for 30 minutes (no overrun)
		allowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allowSchedule,
			Duration:     "30m",
			Applications: []string{"*"},
		}

		// Create a deny window that's currently ACTIVE (with overrun)
		denySchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		deny := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     denySchedule,
			Duration:     "1h",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, allow, deny)

		// Sync started 45 minutes ago during the allow window
		operationStartTime := now.Add(-45 * time.Minute)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be allowed because current deny window allows overrun
		require.NoError(t, err)
		assert.True(t, canSync)
	})

	t.Run("AllowsSyncStartedInAllowWithOverrunWhenTransitionsToDenyWithOverrun", func(t *testing.T) {
		// Scenario: Sync starts during an allow window WITH overrun enabled,
		// then a deny window WITH overrun becomes active.
		// Expected: Sync is ALLOWED because both windows support overrun.
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Create an allow window that WAS active 1 hour ago for 30 minutes (with overrun)
		allowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allowSchedule,
			Duration:     "30m",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		// Create a deny window that's currently ACTIVE (with overrun)
		denySchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		deny := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     denySchedule,
			Duration:     "1h",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, allow, deny)

		// Sync started 45 minutes ago during the allow window
		operationStartTime := now.Add(-45 * time.Minute)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be ALLOWED because both windows allow overrun
		require.NoError(t, err)
		assert.True(t, canSync)
	})

	t.Run("DeniesSyncStartedInAllowWithoutOverrunWhenTransitionsToDenyWithoutOverrun", func(t *testing.T) {
		// Scenario: Sync starts during an allow window WITHOUT overrun enabled,
		// then a deny window WITHOUT overrun becomes active.
		// Expected: Sync is DENIED because neither window supports overrun.
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Create an allow window that WAS active 1 hour ago for 30 minutes (no overrun)
		allowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allowSchedule,
			Duration:     "30m",
			Applications: []string{"*"},
		}

		// Create a deny window that's currently ACTIVE (without overrun)
		denySchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		deny := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     denySchedule,
			Duration:     "1h",
			Applications: []string{"*"},
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, allow, deny)

		// Sync started 45 minutes ago during the allow window
		operationStartTime := now.Add(-45 * time.Minute)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be denied because neither window allows overrun
		require.NoError(t, err)
		assert.False(t, canSync)
	})

	t.Run("AllowsSyncStartedInAllowWhenMultipleConcurrentDenyWindowsAllHaveOverrun", func(t *testing.T) {
		// Scenario: Sync starts during an allow window,
		// then multiple deny windows become active simultaneously, ALL with overrun enabled.
		// Expected: Sync is ALLOWED because all currently active deny windows support overrun.
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Create an allow window that WAS active 1 hour ago
		allowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allowSchedule,
			Duration:     "30m",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		// Create first deny window that's currently ACTIVE with overrun
		deny1Schedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		deny1 := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     deny1Schedule,
			Duration:     "1h",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		// Create second deny window that's also currently ACTIVE with overrun
		deny2Schedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		deny2 := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     deny2Schedule,
			Duration:     "2h",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, allow, deny1, deny2)

		// Sync started 45 minutes ago during the allow window
		operationStartTime := now.Add(-45 * time.Minute)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be allowed because ALL active deny windows allow overrun
		require.NoError(t, err)
		assert.True(t, canSync)
	})

	t.Run("DeniesSyncStartedInAllowWhenOneConcurrentDenyWindowLacksOverrun", func(t *testing.T) {
		// Scenario: Sync starts during an allow window,
		// then multiple deny windows become active, but ONE lacks overrun.
		// Expected: Sync is DENIED because not all deny windows support overrun.
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Create an allow window that WAS active 1 hour ago
		allowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allowSchedule,
			Duration:     "30m",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		// Create first deny window that's currently ACTIVE with overrun
		deny1Schedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		deny1 := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     deny1Schedule,
			Duration:     "1h",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		// Create second deny window that's also currently ACTIVE WITHOUT overrun
		deny2Schedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		deny2 := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     deny2Schedule,
			Duration:     "2h",
			Applications: []string{"*"},
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, allow, deny1, deny2)

		// Sync started 45 minutes ago during the allow window
		operationStartTime := now.Add(-45 * time.Minute)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be denied because not all deny windows allow overrun
		require.NoError(t, err)
		assert.False(t, canSync)
	})

	t.Run("DeniesSyncWhenLeavingMultipleAllowWindowsWhereOneLacksOverrun", func(t *testing.T) {
		// Scenario: Sync starts during allow windows (multiple are active),
		// then all allow windows end, but ONE allow window does NOT have overrun enabled.
		// Expected: Sync is DENIED because ALL inactive allow windows must support overrun.
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Create first allow window that WAS active 1 hour ago WITH overrun
		allow1Schedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow1 := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allow1Schedule,
			Duration:     "30m",
			Applications: []string{"*"},
			SyncOverrun:  true, // Has overrun
		}

		// Create second allow window that WAS active 1 hour ago WITHOUT overrun
		allow2Schedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow2 := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allow2Schedule,
			Duration:     "30m",
			Applications: []string{"*"},
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, allow1, allow2)

		// Sync started 45 minutes ago during the allow windows
		operationStartTime := now.Add(-45 * time.Minute)

		// when - checking if sync can continue
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be denied because not all inactive allow windows have overrun
		require.NoError(t, err)
		assert.False(t, canSync)
	})

	t.Run("AllowsSyncWhenLeavingMultipleAllowWindowsWhereAllHaveOverrun", func(t *testing.T) {
		// Scenario: Sync starts during allow windows (multiple are active),
		// then all allow windows end, and ALL allow windows have overrun enabled.
		// Expected: Sync is ALLOWED because ALL inactive allow windows support overrun.
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Create first allow window that WAS active 1 hour ago WITH overrun
		allow1Schedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow1 := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allow1Schedule,
			Duration:     "30m",
			Applications: []string{"*"},
			SyncOverrun:  true, // Has overrun
		}

		// Create second allow window that WAS active 1 hour ago WITH overrun
		allow2Schedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow2 := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allow2Schedule,
			Duration:     "30m",
			Applications: []string{"*"},
			SyncOverrun:  true, // Also has overrun
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, allow1, allow2)

		// Sync started 45 minutes ago during the allow windows
		operationStartTime := now.Add(-45 * time.Minute)

		// when - checking if sync can continue=
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be allowed because all inactive allow windows have overrun
		require.NoError(t, err)
		assert.True(t, canSync)
	})

	t.Run("AllowsSyncInMultipleActiveAllowWindowsWhenOneLacksOverrunAndEnds", func(t *testing.T) {
		// Scenario: Sync starts during multiple ACTIVE allow windows (one with overrun, one without).
		// One window (without overrun) ends while the other (with overrun) is still active.
		// Expected: Sync is ALLOWED because there's still an active allow window.
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Create first allow window that WAS active 1 hour ago and ended (WITHOUT overrun)
		allow1Schedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow1 := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allow1Schedule,
			Duration:     "30m", // Ended 30 minutes ago
			Applications: []string{"*"},
			SyncOverrun:  false, // No overrun
		}

		// Create second allow window that's still ACTIVE (WITH overrun)
		allow2Schedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-1*time.Hour).Hour())
		allow2 := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     allow2Schedule,
			Duration:     "90m", // Still active for another 30 minutes
			Applications: []string{"*"},
			SyncOverrun:  true, // Has overrun
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, allow1, allow2)

		// Sync started 45 minutes ago when both windows were active
		operationStartTime := now.Add(-45 * time.Minute)

		// when - checking if sync can continue (allow2 still active, allow1 ended)
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be allowed because allow2 is still active
		require.NoError(t, err)
		assert.True(t, canSync)
	})

	t.Run("DeniesSyncWhenBothDenyAndAllowWindowsActiveAndDenyLacksOverrun", func(t *testing.T) {
		// Scenario: Multiple allow AND deny windows are simultaneously active.
		// Sync started during an earlier allow window.
		// Expected: Sync is DENIED if any active deny window lacks overrun.
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Sync started 2 hours ago during this allow window (which has since ended)
		pastAllowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-2*time.Hour).Hour())
		pastAllow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     pastAllowSchedule,
			Duration:     "30m",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		// Currently active allow window (WITH overrun)
		activeAllowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		activeAllow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     activeAllowSchedule,
			Duration:     "2h",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		// Currently active deny window (WITHOUT overrun)
		activeDenySchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		activeDeny := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     activeDenySchedule,
			Duration:     "1h",
			Applications: []string{"*"},
			SyncOverrun:  false, // No overrun
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, pastAllow, activeAllow, activeDeny)

		// Sync started 1 hour 45 minutes ago during pastAllow
		operationStartTime := now.Add(-105 * time.Minute)

		// when - checking if sync can continue (both allow and deny are active)
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be denied because deny window is active and lacks overrun
		require.NoError(t, err)
		assert.False(t, canSync)
	})

	t.Run("AllowsSyncWhenBothDenyAndAllowWindowsActiveAndDenyHasOverrun", func(t *testing.T) {
		// Scenario: Multiple allow AND deny windows are simultaneously active.
		// Sync started before the deny window became active.
		// Expected: Sync is ALLOWED if all active deny windows have overrun.
		proj := newTestProject()
		now := time.Now().In(time.UTC)

		// Sync started 2 hours ago during this allow window (which has since ended)
		pastAllowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Add(-2*time.Hour).Hour())
		pastAllow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     pastAllowSchedule,
			Duration:     "30m",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		// Currently active allow window (WITH overrun)
		activeAllowSchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		activeAllow := &InlineSyncWindow{
			Kind:         "allow",
			Schedule:     activeAllowSchedule,
			Duration:     "2h",
			Applications: []string{"*"},
			SyncOverrun:  true,
		}

		// Currently active deny window (WITH overrun)
		activeDenySchedule := fmt.Sprintf("%d %d * * *", now.Minute(), now.Hour())
		activeDeny := &InlineSyncWindow{
			Kind:         "deny",
			Schedule:     activeDenySchedule,
			Duration:     "1h",
			Applications: []string{"*"},
			SyncOverrun:  true, // Has overrun
		}

		proj.Spec.SyncWindows = append(proj.Spec.SyncWindows, pastAllow, activeAllow, activeDeny)

		// Sync started 1 hour 45 minutes ago during pastAllow (before deny became active)
		operationStartTime := now.Add(-105 * time.Minute)

		// when - checking if sync can continue (both allow and deny are active, deny has overrun)
		canSync, err := proj.Spec.SyncWindows.CanSync(false, &operationStartTime)

		// then - sync should be allowed because deny window has overrun enabled
		require.NoError(t, err)
		assert.True(t, canSync)
	})
}

func TestGetDrySource_PreservesAllFields(t *testing.T) {
	tests := []struct {
		name       string
		hydrator   SourceHydrator
		wantNil    []string
		wantNotNil []string
	}{
		{
			name: "preserves Helm configuration",
			hydrator: SourceHydrator{
				DrySource: DrySource{
					RepoURL:        "https://example.com/repo",
					Path:           "charts",
					TargetRevision: "main",
					Helm: &ApplicationSourceHelm{
						ValueFiles:  []string{"values.yaml"},
						ReleaseName: "my-release",
					},
				},
			},
			wantNotNil: []string{"Helm"},
			wantNil:    []string{"Kustomize", "Directory", "Plugin"},
		},
		{
			name: "preserves Kustomize configuration",
			hydrator: SourceHydrator{
				DrySource: DrySource{
					RepoURL:        "https://example.com/repo",
					Path:           "overlays/prod",
					TargetRevision: "main",
					Kustomize: &ApplicationSourceKustomize{
						NamePrefix: "prod-",
						Images:     KustomizeImages{"nginx=nginx:1.21"},
					},
				},
			},
			wantNotNil: []string{"Kustomize"},
			wantNil:    []string{"Helm", "Directory", "Plugin"},
		},
		{
			name: "preserves Directory configuration",
			hydrator: SourceHydrator{
				DrySource: DrySource{
					RepoURL:        "https://example.com/repo",
					Path:           "manifests",
					TargetRevision: "main",
					Directory: &ApplicationSourceDirectory{
						Recurse: true,
						Jsonnet: ApplicationSourceJsonnet{
							ExtVars: []JsonnetVar{{Name: "env", Value: "prod"}},
						},
					},
				},
			},
			wantNotNil: []string{"Directory"},
			wantNil:    []string{"Helm", "Kustomize", "Plugin"},
		},
		{
			name: "preserves Plugin configuration",
			hydrator: SourceHydrator{
				DrySource: DrySource{
					RepoURL:        "https://example.com/repo",
					Path:           ".",
					TargetRevision: "main",
					Plugin: &ApplicationSourcePlugin{
						Name: "my-plugin",
						Env:  Env{{Name: "FOO", Value: "bar"}},
					},
				},
			},
			wantNotNil: []string{"Plugin"},
			wantNil:    []string{"Helm", "Kustomize", "Directory"},
		},
		{
			name: "preserves multiple source types",
			hydrator: SourceHydrator{
				DrySource: DrySource{
					RepoURL:        "https://example.com/repo",
					Path:           ".",
					TargetRevision: "main",
					Helm: &ApplicationSourceHelm{
						ValueFiles: []string{"values.yaml"},
					},
					Kustomize: &ApplicationSourceKustomize{
						NamePrefix: "test-",
					},
				},
			},
			wantNotNil: []string{"Helm", "Kustomize"},
			wantNil:    []string{"Directory", "Plugin"},
		},
		{
			name: "handles nil source types",
			hydrator: SourceHydrator{
				DrySource: DrySource{
					RepoURL:        "https://example.com/repo",
					Path:           ".",
					TargetRevision: "main",
				},
			},
			wantNil: []string{"Helm", "Kustomize", "Directory", "Plugin"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := tt.hydrator.GetDrySource()

			// Verify basic fields are always copied
			assert.Equal(t, tt.hydrator.DrySource.RepoURL, source.RepoURL)
			assert.Equal(t, tt.hydrator.DrySource.Path, source.Path)
			assert.Equal(t, tt.hydrator.DrySource.TargetRevision, source.TargetRevision)

			// Verify source type fields are preserved
			fieldMap := map[string]any{
				"Helm":      source.Helm,
				"Kustomize": source.Kustomize,
				"Directory": source.Directory,
				"Plugin":    source.Plugin,
			}

			for _, field := range tt.wantNotNil {
				assert.NotNil(t, fieldMap[field], "expected %s to be preserved", field)
			}

			for _, field := range tt.wantNil {
				assert.Nil(t, fieldMap[field], "expected %s to be nil", field)
			}

			// Verify exact equality for non-nil fields
			if tt.hydrator.DrySource.Helm != nil {
				assert.Equal(t, tt.hydrator.DrySource.Helm, source.Helm)
			}
			if tt.hydrator.DrySource.Kustomize != nil {
				assert.Equal(t, tt.hydrator.DrySource.Kustomize, source.Kustomize)
			}
			if tt.hydrator.DrySource.Directory != nil {
				assert.Equal(t, tt.hydrator.DrySource.Directory, source.Directory)
			}
			if tt.hydrator.DrySource.Plugin != nil {
				assert.Equal(t, tt.hydrator.DrySource.Plugin, source.Plugin)
			}
		})
	}
}

type roundTripperFunc func(req *http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestClusterRESTConfigsApplyK8sRequestTimeoutWithTransportWrapper(t *testing.T) {
	originalTimeout := K8sServerSideTimeout
	K8sServerSideTimeout = time.Minute
	t.Cleanup(func() {
		K8sServerSideTimeout = originalTimeout
	})

	cluster := &Cluster{Server: "https://kubernetes.example"}

	rawConfig, err := cluster.RawRestConfig()
	require.NoError(t, err)
	assert.Zero(t, rawConfig.Timeout)
	assert.NotNil(t, rawConfig.WrapTransport)

	config, err := cluster.RESTConfig()
	require.NoError(t, err)
	assert.Zero(t, config.Timeout)
	assert.NotNil(t, config.WrapTransport)
}

func TestSetK8SConfigDefaultsDoesNotApplyExistingTransportWrapperTwice(t *testing.T) {
	originalTimeout := K8sServerSideTimeout
	K8sServerSideTimeout = time.Minute
	t.Cleanup(func() {
		K8sServerSideTimeout = originalTimeout
	})

	wrapCount := 0
	config := &rest.Config{
		Host: "https://kubernetes.example",
		WrapTransport: func(rt http.RoundTripper) http.RoundTripper {
			wrapCount++
			return rt
		},
	}

	require.NoError(t, SetK8SConfigDefaults(config))
	assert.Equal(t, 1, wrapCount)
	require.NotNil(t, config.WrapTransport)

	config.WrapTransport(config.Transport)
	assert.Equal(t, 1, wrapCount)
}

func TestSetK8SConfigDefaultsAddsServerSideTimeoutQuery(t *testing.T) {
	originalTimeout := K8sServerSideTimeout
	K8sServerSideTimeout = time.Minute
	t.Cleanup(func() {
		K8sServerSideTimeout = originalTimeout
	})

	config := &rest.Config{Host: "https://kubernetes.example/services/gateway/proxy/urn:cluster/"}
	require.NoError(t, SetK8SConfigDefaults(config))
	require.NotNil(t, config.WrapTransport)

	var receivedRequest *http.Request
	wrapped := config.WrapTransport(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		receivedRequest = req
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, config.Host+"api/v1/pods", http.NoBody)
	require.NoError(t, err)
	resp, err := wrapped.RoundTrip(req)
	require.NoError(t, err)
	require.NotNil(t, receivedRequest)
	assert.Equal(t, "1m0s", receivedRequest.URL.Query().Get("timeout"))
	_, hasDeadline := receivedRequest.Context().Deadline()
	assert.False(t, hasDeadline)
	require.NoError(t, resp.Body.Close())
}

func TestSetK8SConfigDefaultsAddsServerSideTimeoutToEveryRetryAttempt(t *testing.T) {
	originalTimeout := K8sServerSideTimeout
	K8sServerSideTimeout = 10 * time.Millisecond
	t.Cleanup(func() {
		K8sServerSideTimeout = originalTimeout
	})
	t.Setenv(utilhttp.EnvRetryMax, "1")
	t.Setenv(utilhttp.EnvRetryBaseBackoff, "1")

	config := &rest.Config{Host: "https://kubernetes.example"}
	require.NoError(t, SetK8SConfigDefaults(config))
	require.NotNil(t, config.WrapTransport)

	var receivedTimeouts []string
	wrapped := config.WrapTransport(roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		receivedTimeouts = append(receivedTimeouts, req.URL.Query().Get("timeout"))
		if len(receivedTimeouts) == 1 {
			return &http.Response{StatusCode: http.StatusInternalServerError, Body: http.NoBody}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}))

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://kubernetes.example/api/v1/pods", http.NoBody)
	require.NoError(t, err)
	resp, err := wrapped.RoundTrip(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, []string{"10ms", "10ms"}, receivedTimeouts)
	assert.NoError(t, req.Context().Err())
}

func TestCluster_RESTConfig_QPSAndBurst(t *testing.T) {
	tests := []struct {
		name          string
		config        ClusterConfig
		expectedQPS   float32
		expectedBurst int
	}{
		{
			name:          "defaults to global settings when unset",
			config:        ClusterConfig{},
			expectedQPS:   K8sClientConfigQPS,
			expectedBurst: K8sClientConfigBurst,
		},
		{
			name: "custom QPS and Burst",
			config: ClusterConfig{
				QPS:   12.5,
				Burst: 25,
			},
			expectedQPS:   12.5,
			expectedBurst: 25,
		},
		{
			name: "custom QPS only defaults Burst to 2x QPS",
			config: ClusterConfig{
				QPS: 15,
			},
			expectedQPS:   15,
			expectedBurst: 30,
		},
		{
			name: "custom QPS with low fractional value ensures minimum Burst of 1",
			config: ClusterConfig{
				QPS: 0.2,
			},
			expectedQPS:   0.2,
			expectedBurst: 1,
		},
		{
			name: "custom Burst only falls back QPS to global default",
			config: ClusterConfig{
				Burst: 42,
			},
			expectedQPS:   K8sClientConfigQPS,
			expectedBurst: 42,
		},
		{
			name: "negative values fall back to defaults",
			config: ClusterConfig{
				QPS:   -5,
				Burst: -10,
			},
			expectedQPS:   K8sClientConfigQPS,
			expectedBurst: K8sClientConfigBurst,
		},
		{
			name: "explicit Burst exceeding MaxInt32 clamped to MaxInt32",
			config: ClusterConfig{
				Burst: math.MaxInt64,
			},
			expectedQPS:   K8sClientConfigQPS,
			expectedBurst: math.MaxInt32,
		},
		{
			name: "derived Burst from very large QPS clamped to MaxInt32",
			config: ClusterConfig{
				QPS: math.MaxFloat32,
			},
			expectedQPS:   math.MaxFloat32,
			expectedBurst: math.MaxInt32,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := &Cluster{
				Server: "https://kubernetes.example",
				Config: tt.config,
			}

			rawConfig, err := cluster.RawRestConfig()
			require.NoError(t, err)
			assert.InDelta(t, tt.expectedQPS, rawConfig.QPS, 0.0001)
			assert.Equal(t, tt.expectedBurst, rawConfig.Burst)

			restConfig, err := cluster.RESTConfig()
			require.NoError(t, err)
			assert.InDelta(t, tt.expectedQPS, restConfig.QPS, 0.0001)
			assert.Equal(t, tt.expectedBurst, restConfig.Burst)
		})
	}
}

func TestSyncPolicy_IsRollbackAwareAutoSync(t *testing.T) {
	tests := []struct {
		name         string
		policy       *SyncPolicy
		defaultValue bool
		expected     bool
	}{
		{name: "nil policy uses default false", policy: nil, defaultValue: false, expected: false},
		{name: "nil policy uses default true", policy: nil, defaultValue: true, expected: true},
		{name: "no automated policy uses default", policy: &SyncPolicy{}, defaultValue: true, expected: true},
		{name: "automated without rollbackAware uses default", policy: &SyncPolicy{Automated: &SyncPolicyAutomated{}}, defaultValue: true, expected: true},
		{name: "explicit true overrides default false", policy: &SyncPolicy{Automated: &SyncPolicyAutomated{RollbackAware: new(true)}}, defaultValue: false, expected: true},
		{name: "explicit false overrides default true", policy: &SyncPolicy{Automated: &SyncPolicyAutomated{RollbackAware: new(false)}}, defaultValue: true, expected: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.policy.IsRollbackAwareAutoSync(tt.defaultValue))
		})
	}
}

func TestSyncPolicy_HasExplicitRollbackAware(t *testing.T) {
	tests := []struct {
		name     string
		policy   *SyncPolicy
		expected bool
	}{
		{name: "nil policy", policy: nil, expected: false},
		{name: "no automated policy", policy: &SyncPolicy{}, expected: false},
		{name: "automated without rollbackAware", policy: &SyncPolicy{Automated: &SyncPolicyAutomated{}}, expected: false},
		{name: "explicit true", policy: &SyncPolicy{Automated: &SyncPolicyAutomated{RollbackAware: new(true)}}, expected: true},
		{name: "explicit false", policy: &SyncPolicy{Automated: &SyncPolicyAutomated{RollbackAware: new(false)}}, expected: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.policy.HasExplicitRollbackAware())
		})
	}
}

func generateSelfSignedCertPEM(t *testing.T, cn string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestCluster_RESTConfig_DefaultCABundle(t *testing.T) {
	systemRootCA := generateSelfSignedCertPEM(t, "system-root-ca")
	withSystemRootCAs(t, systemRootCA)
	clusterCA := generateSelfSignedCertPEM(t, "cluster-ca")
	defaultCA := generateSelfSignedCertPEM(t, "default-ca")

	tests := []struct {
		name            string
		caData          []byte
		insecure        bool
		caTrust         ClusterCATrust
		defaultCABundle []byte
		expectedCAData  []byte
		expectedErr     string
	}{
		{
			name:            "cluster caData takes precedence and the default bundle is ignored (no merging)",
			caData:          clusterCA,
			defaultCABundle: defaultCA,
			expectedCAData:  clusterCA,
		},
		{
			name:            "only the default bundle is trusted when cluster caData is empty",
			defaultCABundle: defaultCA,
			expectedCAData:  defaultCA,
		},
		{
			name:            "bundle trusts only the default bundle",
			caTrust:         ClusterCATrustBundle,
			defaultCABundle: defaultCA,
			expectedCAData:  defaultCA,
		},
		{
			name:        "bundle fails without a default bundle",
			caTrust:     ClusterCATrustBundle,
			expectedErr: `caTrust is "bundle" but there is no CA bundle in the ca.crt key of the argocd-default-cluster-ca-cm ConfigMap`,
		},
		{
			name:            "system ignores the default bundle",
			caTrust:         ClusterCATrustSystem,
			defaultCABundle: defaultCA,
		},
		{
			name:            "bundle-and-system adds the default bundle to the system roots",
			caTrust:         ClusterCATrustBundleAndSystem,
			defaultCABundle: defaultCA,
			expectedCAData:  slices.Concat(systemRootCA, []byte("\n"), defaultCA),
		},
		{
			name:    "bundle-and-system without a default bundle uses the system roots",
			caTrust: ClusterCATrustBundleAndSystem,
		},
		{
			name:            "cluster caData takes precedence over bundle",
			caData:          clusterCA,
			caTrust:         ClusterCATrustBundle,
			expectedCAData:  clusterCA,
			defaultCABundle: defaultCA,
		},
		{
			name:            "unknown caTrust fails",
			caTrust:         "both",
			defaultCABundle: defaultCA,
			expectedErr:     `invalid caTrust "both"`,
		},
		{
			name:        "unknown caTrust fails even with cluster caData",
			caData:      clusterCA,
			caTrust:     "both",
			expectedErr: `invalid caTrust "both"`,
		},
		{
			name: "no CA is set when neither is configured",
		},
		{
			name:            "empty default bundle leaves the CA unset",
			defaultCABundle: []byte{},
		},
		{
			name:            "insecure cluster ignores the default bundle and keeps skipping verification",
			insecure:        true,
			defaultCABundle: defaultCA,
		},
		{
			name:     "insecure cluster without a default bundle is unchanged",
			insecure: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Cluster{
				Server:          "https://1.2.3.4",
				DefaultCABundle: tt.defaultCABundle,
				Config:          ClusterConfig{TLSClientConfig: TLSClientConfig{CAData: tt.caData, Insecure: tt.insecure, CATrust: tt.caTrust}},
			}
			if tt.expectedErr != "" {
				_, err := c.RawRestConfig()
				require.ErrorContains(t, err, tt.expectedErr)
				_, err = c.RESTConfig()
				require.ErrorContains(t, err, tt.expectedErr)
				return
			}
			rawConfig, err := c.RawRestConfig()
			require.NoError(t, err)
			assert.Equal(t, tt.insecure, rawConfig.Insecure)
			tlsConfig, err := rest.TLSConfigFor(rawConfig)
			require.NoError(t, err)
			if len(tt.expectedCAData) == 0 {
				assert.Empty(t, rawConfig.CAData)
				if tlsConfig != nil {
					assert.Nil(t, tlsConfig.RootCAs)
				}
			} else {
				assert.Equal(t, tt.expectedCAData, rawConfig.CAData)
				expectedPool := x509.NewCertPool()
				require.True(t, expectedPool.AppendCertsFromPEM(tt.expectedCAData))
				require.NotNil(t, tlsConfig)
				assert.True(t, tlsConfig.RootCAs.Equal(expectedPool), "the REST client must trust exactly the expected CA")
			}

			config, err := c.RESTConfig()
			require.NoError(t, err)
			assert.NotNil(t, config.Transport)
			assert.Empty(t, config.CAData)
		})
	}
}

func TestCluster_Sanitized_PreservesQPSAndBurst(t *testing.T) {
	cluster := &Cluster{
		Server: "https://kubernetes.example",
		Config: ClusterConfig{
			Username:    "sensitive-user",
			Password:    "sensitive-pass",
			BearerToken: "sensitive-token",
			QPS:         30.5,
			Burst:       61,
		},
	}

	sanitized := cluster.Sanitized()
	assert.InDelta(t, 30.5, sanitized.Config.QPS, 0.0001)
	assert.Equal(t, int64(61), sanitized.Config.Burst)
	assert.Empty(t, sanitized.Config.Username)
	assert.Empty(t, sanitized.Config.Password)
	assert.Empty(t, sanitized.Config.BearerToken)
}

func TestCluster_HashIdentity_IncludesQPSAndBurst(t *testing.T) {
	base := &Cluster{
		Server: "https://kubernetes.example",
		Name:   "example",
		Config: ClusterConfig{
			QPS:   10,
			Burst: 20,
		},
	}
	withDiffQPS := &Cluster{
		Server: "https://kubernetes.example",
		Name:   "example",
		Config: ClusterConfig{
			QPS:   25,
			Burst: 20,
		},
	}
	withDiffBurst := &Cluster{
		Server: "https://kubernetes.example",
		Name:   "example",
		Config: ClusterConfig{
			QPS:   10,
			Burst: 50,
		},
	}

	assert.NotEqual(t, base.HashIdentity(0), withDiffQPS.HashIdentity(0))
	assert.NotEqual(t, base.HashIdentity(0), withDiffBurst.HashIdentity(0))
}

func TestSyncOperation_IsRollback(t *testing.T) {
	var nilOp *SyncOperation
	assert.False(t, nilOp.IsRollback())
	assert.False(t, (&SyncOperation{}).IsRollback())
	assert.False(t, (&SyncOperation{Revision: "abc"}).IsRollback())
	assert.True(t, (&SyncOperation{RolledBackFromRevision: "abc"}).IsRollback())
	assert.True(t, (&SyncOperation{RolledBackFromRevisions: []string{"abc", "def"}}).IsRollback())
}

func TestCluster_DefaultCABundle_NotSerializedButDeepCopied(t *testing.T) {
	c := &Cluster{
		Server:          "https://1.2.3.4",
		Name:            "test-cluster",
		DefaultCABundle: []byte("default-ca-bundle"),
	}

	data, err := json.Marshal(c)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "DefaultCABundle")
	assert.NotContains(t, string(data), "default-ca-bundle")

	clone := c.DeepCopy()
	assert.Equal(t, c.DefaultCABundle, clone.DefaultCABundle)
	clone.DefaultCABundle[0] = 'X'
	assert.NotEqual(t, c.DefaultCABundle, clone.DefaultCABundle, "DeepCopy must not share the underlying bundle")
}

func TestApplicationSource_HasCommitMessages(t *testing.T) {
	tests := []struct {
		name     string
		source   ApplicationSource
		expected bool
	}{
		{name: "Git repository", source: ApplicationSource{RepoURL: "https://github.com/org/repo.git", Path: "."}, expected: true},
		{name: "Helm chart in a Git repository", source: ApplicationSource{RepoURL: "https://github.com/org/repo.git", Path: "chart", Helm: &ApplicationSourceHelm{}}, expected: true},
		{name: "Helm chart repository", source: ApplicationSource{RepoURL: "https://charts.example.com", Chart: "guestbook"}, expected: false},
		{name: "OCI artifact", source: ApplicationSource{RepoURL: "oci://registry.example.com/guestbook", Path: "."}, expected: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.source.HasCommitMessages())
		})
	}
}

func TestApplicationSpec_AutoSyncResumesWithTrailer(t *testing.T) {
	gitSource := ApplicationSource{RepoURL: "https://github.com/org/repo.git", Path: "."}
	helmSource := ApplicationSource{RepoURL: "https://charts.example.com", Chart: "guestbook"}
	ociSource := ApplicationSource{RepoURL: "oci://registry.example.com/guestbook", Path: "."}
	tests := []struct {
		name     string
		spec     ApplicationSpec
		expected bool
	}{
		{name: "no source", spec: ApplicationSpec{}, expected: false},
		{name: "Git source", spec: ApplicationSpec{Source: &gitSource}, expected: true},
		{name: "Helm chart repository source", spec: ApplicationSpec{Source: &helmSource}, expected: false},
		{name: "OCI source", spec: ApplicationSpec{Source: &ociSource}, expected: false},
		{name: "multiple sources without a Git repository", spec: ApplicationSpec{Sources: ApplicationSources{helmSource, ociSource}}, expected: false},
		{name: "multiple sources with a Git repository", spec: ApplicationSpec{Sources: ApplicationSources{helmSource, gitSource}}, expected: true},
		{
			name: "source hydrator",
			spec: ApplicationSpec{SourceHydrator: &SourceHydrator{
				DrySource:  DrySource{RepoURL: "https://github.com/org/repo.git", Path: ".", TargetRevision: "main"},
				SyncSource: SyncSource{TargetBranch: "env/dev", Path: "."},
			}},
			expected: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, tt.spec.AutoSyncResumesWithTrailer())
		})
	}
}

func TestClusterRawRestConfigFakeInClusterKubeconfig(t *testing.T) {
	writeKubeconfig := func(t *testing.T, dir, name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}
	// Only the second file sets current-context, so its server is used only if the files are merged.
	otherCluster := `apiVersion: v1
kind: Config
clusters:
- name: other
  cluster:
    server: https://other.example:6443
contexts:
- name: other
  context:
    cluster: other
users: []
`
	localCluster := `apiVersion: v1
kind: Config
clusters:
- name: local
  cluster:
    server: https://local.example:6443
contexts:
- name: local
  context:
    cluster: local
current-context: local
users: []
`
	tests := []struct {
		name  string
		files []string
	}{
		{name: "single file", files: []string{localCluster}},
		{name: "multiple files", files: []string{otherCluster, localCluster}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			paths := make([]string, 0, len(tt.files))
			for i, content := range tt.files {
				paths = append(paths, writeKubeconfig(t, dir, fmt.Sprintf("config-%d", i), content))
			}
			t.Setenv(EnvVarFakeInClusterConfig, "true")
			t.Setenv("KUBECONFIG", strings.Join(paths, string(os.PathListSeparator)))

			cluster := &Cluster{Server: KubernetesInternalAPIServerAddr}
			config, err := cluster.RawRestConfig()
			require.NoError(t, err)
			assert.Equal(t, "https://local.example:6443", config.Host)
		})
	}
}

func TestClusterRawRestConfigFakeInClusterMissingKubeconfig(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	t.Setenv(EnvVarFakeInClusterConfig, "true")
	t.Setenv("KUBECONFIG", missing)
	// Inside a pod these are set; a missing kubeconfig must not fall back to the pod's service account.
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "443")

	cluster := &Cluster{Server: KubernetesInternalAPIServerAddr}
	_, err := cluster.RawRestConfig()
	require.Error(t, err)
	assert.Contains(t, err.Error(), missing)
}
