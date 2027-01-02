package repository

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	goio "io"
	"io/fs"
	"net/mail"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	imagev1 "github.com/opencontainers/image-spec/specs-go/v1"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/argoproj/argo-cd/v3/util/oci"

	cacheutil "github.com/argoproj/argo-cd/v3/util/cache"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/cache"
	repositorymocks "github.com/argoproj/argo-cd/v3/reposerver/cache/mocks"
	"github.com/argoproj/argo-cd/v3/reposerver/metrics"
	fileutil "github.com/argoproj/argo-cd/v3/test/fixture/path"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/git"
	gitmocks "github.com/argoproj/argo-cd/v3/util/git/mocks"
	"github.com/argoproj/argo-cd/v3/util/helm"
	helmmocks "github.com/argoproj/argo-cd/v3/util/helm/mocks"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	iomocks "github.com/argoproj/argo-cd/v3/util/io/mocks"
	ocimocks "github.com/argoproj/argo-cd/v3/util/oci/mocks"
	"github.com/argoproj/argo-cd/v3/util/settings"
)

var sourceIntegrityReqStrict = &v1alpha1.SourceIntegrity{
	Git: &v1alpha1.SourceIntegrityGit{
		Policies: []*v1alpha1.SourceIntegrityGitPolicy{
			{
				Repos: []v1alpha1.SourceIntegrityGitPolicyRepo{{URL: "*"}},
				GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
					Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
					Keys: []string{"f24e21389b25a3c1", "ffffffffff25a3c1"},
				},
			},
		},
	},
}

var LsSignaturesMockOk = func(_ context.Context, _ string, _ bool) (info []git.RevisionSignatureInfo, legacy string, err error) {
	return []git.RevisionSignatureInfo{
		{
			Revision:           "d71589b8001a0bd78bb311cb03c9d129c6f91de1",
			VerificationResult: git.GPGVerificationResultGood,
			SignatureKeyID:     "f24e21389b25a3c1",
			Date:               "Fri Oct 31 14:42:39 2025 +0100",
			AuthorIdentity:     "Jane Doe <jdoe@acme.com>",
			Subject:            "Add tests",
		},
	}, "", nil
}

var LsSignaturesMockGitError = func(_ context.Context, _ string, _ bool) (info []git.RevisionSignatureInfo, legacy string, err error) {
	return []git.RevisionSignatureInfo{{
		Revision:           "171589b8001a0bd78bb311cb03c9d129c6f91de1",
		VerificationResult: git.GPGVerificationResultExpiredKey,
		SignatureKeyID:     "EXPIRED",
		Date:               "Fri Oct 31 14:42:39 2025 +0100",
		AuthorIdentity:     "Late Fred <lfred@acme.com>",
		Subject:            "Expired key",
	}, {
		Revision:           "111589b8001a0bd78bb311cb03c9d129c6f91de1",
		VerificationResult: git.GPGVerificationResultUnsigned,
		SignatureKeyID:     "",
		Date:               "Fri Oct 31 14:42:39 2025 +0100",
		AuthorIdentity:     "Unsigned <unsigned@acme.com>",
		Subject:            "Unsigned commit",
	}}, "", nil
}

var sourceIntegrityResultGitError = &v1alpha1.SourceIntegrityCheckResult{Checks: []v1alpha1.SourceIntegrityCheckResultItem{{
	Name: "GIT/GPG",
	Problems: []string{
		"Failed verifying revision 171589b8001a0bd78bb311cb03c9d129c6f91de1 by 'Late Fred <lfred@acme.com>': signed with expired key (key_id=EXPIRED)",
		"Failed verifying revision 111589b8001a0bd78bb311cb03c9d129c6f91de1 by 'Unsigned <unsigned@acme.com>': unsigned (key_id=)",
	},
}}}

type clientFunc func(*gitmocks.Client, *helmmocks.Client, *ocimocks.Client, *iomocks.TempPaths)

type repoCacheMocks struct {
	mock.Mock
	cacheutilCache *cacheutil.Cache
	cache          *cache.Cache
	mockCache      *repositorymocks.MockRepoCache
}

type newGitRepoHelmChartOptions struct {
	chartName string
	// valuesFiles is a map of the values file name to the key/value pairs to be written to the file
	valuesFiles map[string]map[string]string
}

type newGitRepoOptions struct {
	path             string
	createPath       bool
	remote           string
	addEmptyCommit   bool
	helmChartOptions newGitRepoHelmChartOptions
}

func newCacheMocks() *repoCacheMocks {
	return newCacheMocksWithOpts(1*time.Minute, 1*time.Minute, 10*time.Second)
}

func newCacheMocksWithOpts(repoCacheExpiration, revisionCacheExpiration, revisionCacheLockTimeout time.Duration) *repoCacheMocks {
	mockRepoCache := repositorymocks.NewMockRepoCache(&repositorymocks.MockCacheOptions{
		RepoCacheExpiration:     1 * time.Minute,
		RevisionCacheExpiration: 1 * time.Minute,
		ReadDelay:               0,
		WriteDelay:              0,
	})
	cacheutilCache := cacheutil.NewCache(mockRepoCache.RedisClient)
	return &repoCacheMocks{
		cacheutilCache: cacheutilCache,
		cache:          cache.NewCache(cacheutilCache, repoCacheExpiration, revisionCacheExpiration, revisionCacheLockTimeout),
		mockCache:      mockRepoCache,
	}
}

func newServiceWithMocks(t *testing.T, root string) (*Service, *gitmocks.Client, *repoCacheMocks) {
	t.Helper()
	root, err := filepath.Abs(root)
	if err != nil {
		panic(err)
	}
	return newServiceWithOpt(t, func(gitClient *gitmocks.Client, helmClient *helmmocks.Client, ociClient *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitClient.EXPECT().FetchSparseBlobs(mock.Anything, mock.Anything).Maybe().Return(nil)
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
		gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
		gitClient.EXPECT().LsRemote(mock.Anything).Return(mock.Anything, nil)
		gitClient.EXPECT().CommitSHA(mock.Anything).Return(mock.Anything, nil)
		gitClient.EXPECT().Root().Return(root)
		gitClient.EXPECT().RepoURL().Return("https://fake.com/fake_group/fake_repo.git")
		gitClient.EXPECT().IsAnnotatedTag(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().VerifyCommitSignature(mock.Anything, mock.Anything).Return("", nil)

		chart := "my-chart"
		oobChart := "out-of-bounds-chart"
		version := "1.1.0"
		helmClient.EXPECT().GetIndex(mock.Anything, mock.AnythingOfType("bool"), mock.Anything).Return(&helm.Index{Entries: map[string]helm.Entries{
			chart:    {{Version: "1.0.0"}, {Version: version}},
			oobChart: {{Version: "1.0.0"}, {Version: version}},
		}}, nil)
		helmClient.EXPECT().GetTags(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		helmClient.EXPECT().ExtractChart(mock.Anything, chart, version, false, int64(0), false).Return("./testdata/my-chart", utilio.NopCloser, nil)
		helmClient.EXPECT().ExtractChart(mock.Anything, oobChart, version, false, int64(0), false).Return("./testdata2/out-of-bounds-chart", utilio.NopCloser, nil)
		helmClient.EXPECT().CleanChartCache(chart, version).Return(nil)
		helmClient.EXPECT().CleanChartCache(oobChart, version).Return(nil)

		ociClient.EXPECT().GetTags(mock.Anything, mock.Anything).Return(nil, nil)
		ociClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything, mock.Anything).Return("", nil)
		ociClient.EXPECT().Extract(mock.Anything, mock.Anything).Return("./testdata/my-chart", utilio.NopCloser, nil)
		ociClient.EXPECT().CleanCache(mock.Anything).Return(nil)

		paths.EXPECT().Add(mock.Anything, mock.Anything).Return()
		paths.EXPECT().GetPath(mock.Anything).Return(root, nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(root)
		paths.EXPECT().GetPaths().Return(map[string]string{"fake-nonce": root})
	}, root)
}

func newServiceWithOpt(t *testing.T, cf clientFunc, root string) (*Service, *gitmocks.Client, *repoCacheMocks) {
	t.Helper()
	helmClient := &helmmocks.Client{}
	gitClient := &gitmocks.Client{}
	ociClient := &ocimocks.Client{}
	paths := &iomocks.TempPaths{}
	cf(gitClient, helmClient, ociClient, paths)
	cacheMocks := newCacheMocks()
	t.Cleanup(cacheMocks.mockCache.StopRedisCallback)
	service := NewService(metrics.NewMetricsServer(), cacheMocks.cache, RepoServerInitConstants{ParallelismLimit: 1}, &git.NoopCredsStore{}, root)

	service.newGitClient = func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (client git.Client, e error) {
		return gitClient, nil
	}
	service.newHelmClient = func(_ string, _ helm.Creds, _ bool, _ string, _ string, _ ...helm.ClientOpts) helm.Client {
		return helmClient
	}
	service.newOCIClient = func(_ string, _ oci.Creds, _ string, _ string, _ []string, _ ...oci.ClientOpts) (oci.Client, error) {
		return ociClient, nil
	}
	service.gitRepoInitializer = func(_ string) goio.Closer {
		return utilio.NopCloser
	}
	service.gitRepoPaths = paths
	return service, gitClient, cacheMocks
}

func newService(t *testing.T, root string) *Service {
	t.Helper()
	service, _, _ := newServiceWithMocks(t, root)
	return service
}

func newServiceWithCommitSHA(t *testing.T, root, revision string) *Service {
	t.Helper()
	var revisionErr error

	commitSHARegex := regexp.MustCompile("^[0-9A-Fa-f]{40}$")
	if !commitSHARegex.MatchString(revision) {
		revisionErr = errors.New("not a commit SHA")
	}

	service, gitClient, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
		gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
		gitClient.EXPECT().LsRemote(revision).Return(revision, revisionErr)
		gitClient.EXPECT().IsAnnotatedTag(mock.Anything, revision).Return(revisionErr != nil)
		gitClient.EXPECT().VerifyCommitSignature(mock.Anything, mock.Anything).Return("", nil)
		gitClient.EXPECT().CommitSHA(mock.Anything).Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
		gitClient.EXPECT().Root().Return(root)
		paths.EXPECT().GetPath(mock.Anything).Return(root, nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(root)
	}, root)

	service.newGitClient = func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (client git.Client, e error) {
		return gitClient, nil
	}

	return service
}

func TestGenerateYamlManifestInDir(t *testing.T) {
	service := newService(t, "../../manifests/base")

	src := v1alpha1.ApplicationSource{Path: "."}
	q := apiclient.ManifestRequest{
		Repo:               &v1alpha1.Repository{},
		ApplicationSource:  &src,
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	}

	// update this value if we add/remove manifests
	const countOfManifests = 53

	res1, err := service.GenerateManifest(t.Context(), &q)

	require.NoError(t, err)
	assert.Len(t, res1.Manifests, countOfManifests)

	// this will test concatenated manifests to verify we split YAMLs correctly
	res2, err := GenerateManifests(t.Context(), "./testdata/concatenated", "/", "", &q, false, &git.NoopCredsStore{}, resource.MustParse("0"), nil)
	require.NoError(t, err)
	assert.Len(t, res2.Manifests, 3)
}

func Test_GenerateManifest_KustomizeWithVersionOverride(t *testing.T) {
	t.Parallel()

	service := newService(t, "../../util/kustomize/testdata/kustomize-with-version-override")

	src := v1alpha1.ApplicationSource{Path: "."}
	q := apiclient.ManifestRequest{
		Repo:               &v1alpha1.Repository{},
		ApplicationSource:  &src,
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
		KustomizeOptions: &v1alpha1.KustomizeOptions{
			Versions: []v1alpha1.KustomizeVersion{},
		},
	}

	_, err := service.GenerateManifest(t.Context(), &q)
	require.ErrorAs(t, err, &settings.KustomizeVersionNotRegisteredError{Version: "v1.2.3"})

	q.KustomizeOptions.Versions = []v1alpha1.KustomizeVersion{
		{
			Name: "v1.2.3",
			Path: "kustomize",
		},
	}

	res, err := service.GenerateManifest(t.Context(), &q)
	require.NoError(t, err)
	assert.NotNil(t, res)
}

func Test_GenerateManifests_NoOutOfBoundsAccess(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name                    string
		outOfBoundsFilename     string
		outOfBoundsFileContents string
		mustNotContain          string // Optional string that must not appear in error or manifest output. If empty, use outOfBoundsFileContents.
	}{
		{
			name:                    "out of bounds JSON file should not appear in error output",
			outOfBoundsFilename:     "test.json",
			outOfBoundsFileContents: `{"some": "json"}`,
		},
		{
			name:                    "malformed JSON file contents should not appear in error output",
			outOfBoundsFilename:     "test.json",
			outOfBoundsFileContents: "$",
		},
		{
			name:                "out of bounds JSON manifest should not appear in manifest output",
			outOfBoundsFilename: "test.json",
			// JSON marshalling is deterministic. So if there's a leak, exactly this should appear in the manifests.
			outOfBoundsFileContents: `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"test","namespace":"default"},"type":"Opaque"}`,
		},
		{
			name:                    "out of bounds YAML manifest should not appear in manifest output",
			outOfBoundsFilename:     "test.yaml",
			outOfBoundsFileContents: "apiVersion: v1\nkind: Secret\nmetadata:\n  name: test\n  namespace: default\ntype: Opaque",
			mustNotContain:          `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"test","namespace":"default"},"type":"Opaque"}`,
		},
	}

	for _, testCase := range testCases {
		testCaseCopy := testCase
		t.Run(testCaseCopy.name, func(t *testing.T) {
			t.Parallel()

			outOfBoundsDir := t.TempDir()
			outOfBoundsFile := path.Join(outOfBoundsDir, testCaseCopy.outOfBoundsFilename)
			err := os.WriteFile(outOfBoundsFile, []byte(testCaseCopy.outOfBoundsFileContents), os.FileMode(0o444))
			require.NoError(t, err)

			repoDir := t.TempDir()
			err = os.Symlink(outOfBoundsFile, path.Join(repoDir, testCaseCopy.outOfBoundsFilename))
			require.NoError(t, err)

			mustNotContain := testCaseCopy.outOfBoundsFileContents
			if testCaseCopy.mustNotContain != "" {
				mustNotContain = testCaseCopy.mustNotContain
			}

			q := apiclient.ManifestRequest{
				Repo: &v1alpha1.Repository{}, ApplicationSource: &v1alpha1.ApplicationSource{}, ProjectName: "something",
				ProjectSourceRepos: []string{"*"},
			}
			res, err := GenerateManifests(t.Context(), repoDir, "", "", &q, false, &git.NoopCredsStore{}, resource.MustParse("0"), nil)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), mustNotContain)
			require.ErrorContains(t, err, "illegal filepath")
			assert.Nil(t, res)
		})
	}
}

func TestGenerateManifests_MissingSymlinkDestination(t *testing.T) {
	repoDir := t.TempDir()
	err := os.Symlink("/obviously/does/not/exist", path.Join(repoDir, "test.yaml"))
	require.NoError(t, err)

	q := apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &v1alpha1.ApplicationSource{}, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}
	_, err = GenerateManifests(t.Context(), repoDir, "", "", &q, false, &git.NoopCredsStore{}, resource.MustParse("0"), nil)
	require.NoError(t, err)
}

func TestGenerateManifests_K8SAPIResetCache(t *testing.T) {
	service := newService(t, "../../manifests/base")

	src := v1alpha1.ApplicationSource{Path: "."}
	q := apiclient.ManifestRequest{
		KubeVersion:        "v1.16.0",
		Repo:               &v1alpha1.Repository{},
		ApplicationSource:  &src,
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	}

	cachedFakeResponse := &apiclient.ManifestResponse{Manifests: []string{"Fake"}, Revision: mock.Anything}

	key := cache.NewManifestKey(mock.Anything, &src, q.GetRefSources(), q.GetNamespace(), q.GetTrackingMethod(),
		q.GetAppLabelKey(), q.GetAppName(), q.GetInstallationID(), q.GetSourceIntegrity(), &q, nil,
	)
	err := service.cache.SetManifests(key, &cache.CachedManifestResponse{ManifestResponse: cachedFakeResponse})
	require.NoError(t, err)

	res, err := service.GenerateManifest(t.Context(), &q)
	require.NoError(t, err)
	assert.Equal(t, cachedFakeResponse, res)

	q.KubeVersion = "v1.17.0"
	res, err = service.GenerateManifest(t.Context(), &q)
	require.NoError(t, err)
	assert.NotEqual(t, cachedFakeResponse, res)
	assert.Greater(t, len(res.Manifests), 1)
}

func TestGenerateManifests_EmptyCache(t *testing.T) {
	service, gitMocks, mockCache := newServiceWithMocks(t, "../../manifests/base")

	src := v1alpha1.ApplicationSource{Path: "."}
	q := apiclient.ManifestRequest{
		Repo:               &v1alpha1.Repository{},
		ApplicationSource:  &src,
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	}

	key := cache.NewManifestKey(mock.Anything, &src, q.GetRefSources(), q.GetNamespace(), q.GetTrackingMethod(),
		q.GetAppLabelKey(), q.GetAppName(), q.GetInstallationID(), q.GetSourceIntegrity(), &q, nil,
	)
	err := service.cache.SetManifests(key, &cache.CachedManifestResponse{ManifestResponse: nil})
	require.NoError(t, err)

	res, err := service.GenerateManifest(t.Context(), &q)
	require.NoError(t, err)
	assert.NotEmpty(t, res.Manifests)
	mockCache.mockCache.AssertCacheCalledTimes(t, &repositorymocks.CacheCallCounts{
		ExternalSets:    2,
		ExternalGets:    2,
		ExternalDeletes: 1,
	})
	gitMocks.AssertCalled(t, "LsRemote", mock.Anything)
	gitMocks.AssertCalled(t, "Fetch", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

// TestGenerateManifest_FailFastWhenAtCapacity verifies the end-to-end fail-fast
// path: with --parallelism-limit-fail-fast enabled and the parallelism limit
// already saturated, GenerateManifest rejects the request with ResourceExhausted
// instead of queuing, and the rejection is treated as backpressure rather than a
// failed generation attempt (nothing is written to the manifest cache, so it does
// not count toward the consecutive-failure count that pauses generation).
func TestGenerateManifest_FailFastWhenAtCapacity(t *testing.T) {
	service, _, mockCache := newServiceWithMocks(t, "../../manifests/base")
	// newServiceWithMocks builds the service with ParallelismLimit 1, so the
	// semaphore already exists; just turn on fail-fast. Enable generation pausing
	// too (PauseGenerationAfterFailedGenerationAttempts > 0), which arms the
	// error-caching path that records a failed generation attempt — without it
	// that path is dead code and the "not counted as a failure" check below can
	// never fail.
	service.initConstants.ParallelismLimitFailFast = true
	service.initConstants.PauseGenerationAfterFailedGenerationAttempts = 3

	// Saturate the single slot so the next generation has nowhere to run.
	require.True(t, service.parallelismLimitSemaphore.TryAcquire(1))
	defer service.parallelismLimitSemaphore.Release(1)

	src := v1alpha1.ApplicationSource{Path: "."}
	q := apiclient.ManifestRequest{
		Repo:               &v1alpha1.Repository{},
		ApplicationSource:  &src,
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
		NoCache:            true, // skip the cache so we reach the parallelism gate
	}

	res, err := service.GenerateManifest(t.Context(), &q)

	// 1) Rejected immediately with ResourceExhausted so the client can retry on
	// another replica (the graceful scale-out behavior).
	require.Error(t, err)
	assert.Equal(t, codes.ResourceExhausted, status.Code(err))
	assert.Nil(t, res)

	// 2) It is not recorded as a failed generation attempt: generation pausing is
	// enabled above, so a counted failure would SetManifests an error entry.
	// Asserting zero cache writes proves the rejection was treated as backpressure.
	mockCache.mockCache.AssertCacheCalledTimes(t, &repositorymocks.CacheCallCounts{})
}

// Test that when Generate manifest is called with a source that is ref only it does not try to generate manifests or hit the manifest cache
// but it does resolve and cache the revision
func TestGenerateManifest_RefOnlyShortCircuit(t *testing.T) {
	lsremoteCalled := false
	dir := t.TempDir()
	repopath := dir + "/tmprepo"
	repoRemote := "file://" + repopath
	cacheMocks := newCacheMocks()
	t.Cleanup(cacheMocks.mockCache.StopRedisCallback)
	service := NewService(metrics.NewMetricsServer(), cacheMocks.cache, RepoServerInitConstants{ParallelismLimit: 1}, &git.NoopCredsStore{}, repopath)
	service.newGitClient = func(rawRepoURL string, root string, creds git.Creds, insecure bool, enableLfs bool, proxy string, noProxy string, opts ...git.ClientOpts) (client git.Client, e error) {
		opts = append(opts, git.WithEventHandlers(git.EventHandlers{
			// Primary check, we want to make sure ls-remote is not called when the item is in cache
			OnLsRemote: func(_ string) func() {
				return func() {
					lsremoteCalled = true
				}
			},
			OnFetch: func(_ string) func() {
				return func() {
					assert.Fail(t, "Fetch should not be called from GenerateManifest when the source is ref only")
				}
			},
		}))
		gitClient, err := git.NewClientExt(rawRepoURL, root, creds, insecure, enableLfs, proxy, noProxy, opts...)
		return gitClient, err
	}
	revision := initGitRepo(t, newGitRepoOptions{
		path:           repopath,
		createPath:     true,
		remote:         repoRemote,
		addEmptyCommit: true,
	})
	src := v1alpha1.ApplicationSource{RepoURL: repoRemote, TargetRevision: "HEAD", Ref: "test-ref"}
	repo := &v1alpha1.Repository{
		Repo: repoRemote,
	}
	q := apiclient.ManifestRequest{
		Repo:               repo,
		Revision:           "HEAD",
		HasMultipleSources: true,
		ApplicationSource:  &src,
		ProjectName:        "default",
		ProjectSourceRepos: []string{"*"},
	}
	_, err := service.GenerateManifest(t.Context(), &q)
	require.NoError(t, err)
	cacheMocks.mockCache.AssertCacheCalledTimes(t, &repositorymocks.CacheCallCounts{
		ExternalSets: 2,
		ExternalGets: 2,
	})
	assert.True(t, lsremoteCalled, "ls-remote should be called when the source is ref only")
	var revisions [][2]string
	require.NoError(t, cacheMocks.cacheutilCache.GetItem("git-refs|"+repoRemote, &revisions))
	assert.ElementsMatch(t, [][2]string{{"refs/heads/main", revision}, {"HEAD", "ref: refs/heads/main"}}, revisions)
}

// Test that calling manifest generation on source helm reference helm files that when the revision is cached it does not call ls-remote
func TestGenerateManifestsHelmWithRefs_CachedNoLsRemote(t *testing.T) {
	// Use os.MkdirTemp instead of t.TempDir() because the async goroutine in
	// runManifestGenAsync sets directory permissions to 0o000 (via
	// directoryPermissionInitializer) after GenerateManifest returns, racing
	// with t.TempDir()'s implicit RemoveAll cleanup.
	dir, mkErr := os.MkdirTemp("", "TestGenerateManifestsHelmWithRefs_CachedNoLsRemote")
	require.NoError(t, mkErr)
	repopath := dir + "/tmprepo"
	cacheMocks := newCacheMocks()
	t.Cleanup(func() {
		cacheMocks.mockCache.StopRedisCallback()
	})
	service := NewService(metrics.NewMetricsServer(), cacheMocks.cache, RepoServerInitConstants{ParallelismLimit: 1}, &git.NoopCredsStore{}, repopath)
	var gitClient git.Client
	var err error
	service.newGitClient = func(rawRepoURL string, root string, creds git.Creds, insecure bool, enableLfs bool, proxy string, noProxy string, opts ...git.ClientOpts) (client git.Client, e error) {
		opts = append(opts, git.WithEventHandlers(git.EventHandlers{
			// Primary check, we want to make sure ls-remote is not called when the item is in cache
			OnLsRemote: func(_ string) func() {
				return func() {
					assert.Fail(t, "LsRemote should not be called when the item is in cache")
				}
			},
		}))
		gitClient, err = git.NewClientExt(rawRepoURL, root, creds, insecure, enableLfs, proxy, noProxy, opts...)
		return gitClient, err
	}
	repoRemote := "file://" + repopath
	revision := initGitRepo(t, newGitRepoOptions{
		path:       repopath,
		createPath: true,
		remote:     repoRemote,
		helmChartOptions: newGitRepoHelmChartOptions{
			chartName:   "my-chart",
			valuesFiles: map[string]map[string]string{"test.yaml": {"testval": "test"}},
		},
	})
	src := v1alpha1.ApplicationSource{RepoURL: repoRemote, Path: ".", TargetRevision: "HEAD", Helm: &v1alpha1.ApplicationSourceHelm{
		ValueFiles: []string{"$ref/test.yaml"},
	}}
	repo := &v1alpha1.Repository{
		Repo: repoRemote,
	}
	q := apiclient.ManifestRequest{
		Repo:               repo,
		Revision:           "HEAD",
		HasMultipleSources: true,
		ApplicationSource:  &src,
		ProjectName:        "default",
		ProjectSourceRepos: []string{"*"},
		RefSources:         map[string]*v1alpha1.RefTarget{"$ref": {TargetRevision: "HEAD", Repo: *repo}},
	}
	err = cacheMocks.cacheutilCache.SetItem("git-refs|"+repoRemote, [][2]string{{"HEAD", revision}}, nil)
	require.NoError(t, err)
	_, err = service.GenerateManifest(t.Context(), &q)
	require.NoError(t, err)
	// The ref source has the same repository and revision as the application source, so the git refs are only
	// looked up once to resolve the revision of both sources.
	cacheMocks.mockCache.AssertCacheCalledTimes(t, &repositorymocks.CacheCallCounts{
		ExternalSets: 2,
		ExternalGets: 3,
	})
}

// ensure we can use a semver constraint range (>= 1.0.0) and get back the correct chart (1.0.0)
func TestHelmManifestFromChartRepo(t *testing.T) {
	root := t.TempDir()
	service, gitMocks, mockCache := newServiceWithMocks(t, root)
	source := &v1alpha1.ApplicationSource{Chart: "my-chart", TargetRevision: ">= 1.0.0"}
	request := &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: source, NoCache: true, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}
	response, err := service.GenerateManifest(t.Context(), request)
	require.NoError(t, err)
	assert.NotNil(t, response)
	assert.Equal(t, &apiclient.ManifestResponse{
		Manifests:  []string{"{\"apiVersion\":\"v1\",\"kind\":\"ConfigMap\",\"metadata\":{\"name\":\"my-map\"}}"},
		Namespace:  "",
		Server:     "",
		Revision:   "1.1.0",
		SourceType: "Helm",
		Commands:   []string{`helm template . --include-crds`},
	}, response)
	mockCache.mockCache.AssertCacheCalledTimes(t, &repositorymocks.CacheCallCounts{
		ExternalSets: 1,
		ExternalGets: 0,
	})
	gitMocks.AssertNotCalled(t, "LsRemote", mock.Anything)
}

// TestHelmManifestFromChartRepo_InvalidReleaseName asserts that a release name
// containing Go template syntax is rejected, and that the error identifies the
// offending field. Helm evaluates --name-template as a Go template with sprig
// loaded, so such a value must never reach the helm binary.
func TestHelmManifestFromChartRepo_InvalidReleaseName(t *testing.T) {
	root := t.TempDir()
	service, _, _ := newServiceWithMocks(t, root)

	for _, releaseName := range []string{
		`{{ env "REDIS_PASSWORD" }}`,
		`{{ printf "%x" (env "REDIS_PASSWORD") }}`,
		"UPPERCASE",
		"has_underscore",
	} {
		t.Run(releaseName, func(t *testing.T) {
			source := &v1alpha1.ApplicationSource{
				Chart:          "my-chart",
				TargetRevision: ">= 1.0.0",
				Helm:           &v1alpha1.ApplicationSourceHelm{ReleaseName: releaseName},
			}
			request := &apiclient.ManifestRequest{
				Repo: &v1alpha1.Repository{}, ApplicationSource: source, NoCache: true,
				ProjectName: "something", ProjectSourceRepos: []string{"*"},
			}
			_, err := service.GenerateManifest(t.Context(), request)
			require.Error(t, err)
			require.ErrorContains(t, err, "invalid spec.source.helm.releaseName")
			assert.NotContains(t, err.Error(), "REDIS_PASSWORD=")
		})
	}
}

func TestHelmChartReferencingExternalValues(t *testing.T) {
	service := newService(t, ".")
	spec := v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{RepoURL: "https://helm.example.com", Chart: "my-chart", TargetRevision: ">= 1.0.0", Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"$ref/testdata/my-chart/my-chart-values.yaml"},
			}},
			{Ref: "ref", RepoURL: "https://git.example.com/test/repo"},
		},
	}
	refSources, err := argo.GetRefSources(t.Context(), spec.Sources, spec.Project, func(_ context.Context, _ string, _ string) (*v1alpha1.Repository, error) {
		return &v1alpha1.Repository{
			Repo: "https://git.example.com/test/repo",
		}, nil
	}, []string{})
	require.NoError(t, err)
	request := &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &spec.Sources[0], NoCache: true, RefSources: refSources, HasMultipleSources: true, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}
	response, err := service.GenerateManifest(t.Context(), request)
	require.NoError(t, err)
	assert.NotNil(t, response)
	assert.Equal(t, &apiclient.ManifestResponse{
		Manifests:  []string{"{\"apiVersion\":\"v1\",\"kind\":\"ConfigMap\",\"metadata\":{\"name\":\"my-map\"}}"},
		Namespace:  "",
		Server:     "",
		Revision:   "1.1.0",
		SourceType: "Helm",
		Commands:   []string{`helm template . --values ./testdata/my-chart/my-chart-values.yaml --include-crds`},
	}, response)
}

func TestHelmChartReferencingExternalValues_InvalidRefs(t *testing.T) {
	spec := v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{RepoURL: "https://helm.example.com", Chart: "my-chart", TargetRevision: ">= 1.0.0", Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"$ref/testdata/my-chart/my-chart-values.yaml"},
			}},
			{RepoURL: "https://git.example.com/test/repo"},
		},
	}

	// Empty refsource
	service := newService(t, ".")

	getRepository := func(_ context.Context, _ string, _ string) (*v1alpha1.Repository, error) {
		return &v1alpha1.Repository{
			Repo: "https://git.example.com/test/repo",
		}, nil
	}

	refSources, err := argo.GetRefSources(t.Context(), spec.Sources, spec.Project, getRepository, []string{})
	require.NoError(t, err)

	request := &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &spec.Sources[0], NoCache: true, RefSources: refSources, HasMultipleSources: true, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}
	response, err := service.GenerateManifest(t.Context(), request)
	require.Error(t, err)
	assert.Nil(t, response)

	// Invalid ref
	service = newService(t, ".")

	spec.Sources[1].Ref = "Invalid"
	refSources, err = argo.GetRefSources(t.Context(), spec.Sources, spec.Project, getRepository, []string{})
	require.NoError(t, err)

	request = &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &spec.Sources[0], NoCache: true, RefSources: refSources, HasMultipleSources: true, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}
	response, err = service.GenerateManifest(t.Context(), request)
	require.Error(t, err)
	assert.Nil(t, response)

	// Helm chart as ref (unsupported)
	service = newService(t, ".")

	spec.Sources[1].Ref = "ref"
	spec.Sources[1].Chart = "helm-chart"
	refSources, err = argo.GetRefSources(t.Context(), spec.Sources, spec.Project, getRepository, []string{})
	require.NoError(t, err)

	request = &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &spec.Sources[0], NoCache: true, RefSources: refSources, HasMultipleSources: true, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}
	response, err = service.GenerateManifest(t.Context(), request)
	require.Error(t, err)
	assert.Nil(t, response)
}

// TestHelmChartReferencingExternalValues_RefSourceDepthIsHonored is a regression
// test for https://github.com/argoproj/argo-cd/issues/27811. For multi-source
// Applications whose primary source is a Helm chart (or any non-git artifact),
// the depth configured on the referenced git source must be propagated to the
// git fetch. Previously the depth of the primary source was incorrectly used,
// which is unset (0) for Helm/OCI primary sources and therefore caused full
// git fetches regardless of the referenced repository's configured depth.
func TestHelmChartReferencingExternalValues_RefSourceDepthIsHonored(t *testing.T) {
	const refSourceDepth int64 = 1
	service, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, helmClient *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(false)
		// Strict expectation: Fetch must be invoked with the referenced source's
		// depth (refSourceDepth), not the primary source's depth (which is 0
		// because the primary source is Helm and Repository.Depth is unset).
		// Any call with a different depth would fail this assertion.
		gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, refSourceDepth, mock.Anything).Return(nil)
		gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
		gitClient.EXPECT().LsRemote(mock.Anything).Return(mock.Anything, nil)
		gitClient.EXPECT().CommitSHA(mock.Anything).Return(mock.Anything, nil)
		gitClient.EXPECT().Root().Return(".")
		gitClient.EXPECT().RepoURL().Return("https://git.example.com/test/repo")
		gitClient.EXPECT().IsAnnotatedTag(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().VerifyCommitSignature(mock.Anything, mock.Anything).Return("", nil)

		helmClient.EXPECT().GetIndex(mock.Anything, mock.AnythingOfType("bool"), mock.Anything).Return(&helm.Index{Entries: map[string]helm.Entries{
			"my-chart": {{Version: "1.0.0"}, {Version: "1.1.0"}},
		}}, nil)
		helmClient.EXPECT().GetTags(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
		helmClient.EXPECT().ExtractChart(mock.Anything, "my-chart", "1.1.0", false, int64(0), false).Return("./testdata/my-chart", utilio.NopCloser, nil)
		helmClient.EXPECT().CleanChartCache("my-chart", "1.1.0").Return(nil)

		paths.EXPECT().Add(mock.Anything, mock.Anything).Return()
		paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
		paths.EXPECT().GetPaths().Return(map[string]string{"fake-nonce": "."})
	}, ".")

	spec := v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{RepoURL: "https://helm.example.com", Chart: "my-chart", TargetRevision: ">= 1.0.0", Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"$ref/testdata/my-chart/my-chart-values.yaml"},
			}},
			{Ref: "ref", RepoURL: "https://git.example.com/test/repo"},
		},
	}
	refSources, err := argo.GetRefSources(t.Context(), spec.Sources, spec.Project, func(_ context.Context, _ string, _ string) (*v1alpha1.Repository, error) {
		return &v1alpha1.Repository{
			Repo:  "https://git.example.com/test/repo",
			Depth: refSourceDepth,
		}, nil
	}, []string{})
	require.NoError(t, err)
	request := &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &spec.Sources[0], NoCache: true, RefSources: refSources, HasMultipleSources: true, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}
	response, err := service.GenerateManifest(t.Context(), request)
	require.NoError(t, err)
	assert.NotNil(t, response)
}

func TestHelmChartReferencingSameRepoAndRevision_ResolvesRevisionOnce(t *testing.T) {
	const (
		repoURL   = "https://git.example.com/test/repo"
		oldSHA    = "1111111111111111111111111111111111111111"
		newSHA    = "2222222222222222222222222222222222222222"
		branch    = "main"
		chartPath = "testdata/my-chart"
	)
	root, err := filepath.Abs(".")
	require.NoError(t, err)
	service, gitClient, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
		gitClient.EXPECT().DisableSparseCheckout().Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(true)
		gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
		gitClient.EXPECT().LsRemote(branch).Return(oldSHA, nil).Once()
		gitClient.EXPECT().LsRemote(branch).Return(newSHA, nil).Once()
		gitClient.EXPECT().LsRemote(newSHA).Return(newSHA, nil).Maybe()
		gitClient.EXPECT().Root().Return(root)
		gitClient.EXPECT().IsAnnotatedTag(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().VerifyCommitSignature(mock.Anything, mock.Anything).Return("", nil)

		paths.EXPECT().GetPath(mock.Anything).Return(root, nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(root)
		paths.EXPECT().GetPaths().Return(map[string]string{"fake-nonce": root})
	}, root)

	spec := v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{RepoURL: repoURL, Path: chartPath, TargetRevision: branch, Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"$ref/testdata/my-chart/my-chart-values.yaml"},
			}},
			{Ref: "ref", RepoURL: repoURL, TargetRevision: branch},
		},
	}
	for _, noCache := range []bool{true, false} {
		t.Run(fmt.Sprintf("noCache=%t", noCache), func(t *testing.T) {
			refSources, err := argo.GetRefSources(t.Context(), spec.Sources, spec.Project, func(_ context.Context, _ string, _ string) (*v1alpha1.Repository, error) {
				return &v1alpha1.Repository{Repo: repoURL}, nil
			}, []string{})
			require.NoError(t, err)
			request := &apiclient.ManifestRequest{
				Repo: &v1alpha1.Repository{Repo: repoURL}, ApplicationSource: &spec.Sources[0], Revision: branch, NoCache: noCache, RefSources: refSources, HasMultipleSources: true,
				ProjectName: "something", ProjectSourceRepos: []string{"*"},
			}
			response, err := service.GenerateManifest(t.Context(), request)
			require.NoError(t, err)
			require.NotNil(t, response)
		})
	}
	gitClient.AssertExpectations(t)
}

func TestHelmChartReferencingExternalValues_OutOfBounds_Symlink(t *testing.T) {
	service := newService(t, ".")
	err := os.Mkdir("testdata/oob-symlink", 0o755)
	require.NoError(t, err)
	t.Cleanup(func() {
		err = os.RemoveAll("testdata/oob-symlink")
		require.NoError(t, err)
	})
	// Create a symlink to a file outside the repo
	err = os.Symlink("../../../values.yaml", "./testdata/oob-symlink/oob-symlink.yaml")
	// Create a regular file to reference from another source
	err = os.WriteFile("./testdata/oob-symlink/values.yaml", []byte("foo: bar"), 0o644)
	require.NoError(t, err)
	spec := v1alpha1.ApplicationSpec{
		Project: "default",
		Sources: []v1alpha1.ApplicationSource{
			{RepoURL: "https://helm.example.com", Chart: "my-chart", TargetRevision: ">= 1.0.0", Helm: &v1alpha1.ApplicationSourceHelm{
				// Reference `ref` but do not use the oob symlink. The mere existence of the link should be enough to
				// cause an error.
				ValueFiles: []string{"$ref/testdata/oob-symlink/values.yaml"},
			}},
			{Ref: "ref", RepoURL: "https://git.example.com/test/repo"},
		},
	}
	refSources, err := argo.GetRefSources(t.Context(), spec.Sources, spec.Project, func(_ context.Context, _ string, _ string) (*v1alpha1.Repository, error) {
		return &v1alpha1.Repository{
			Repo: "https://git.example.com/test/repo",
		}, nil
	}, []string{})
	require.NoError(t, err)
	request := &apiclient.ManifestRequest{Repo: &v1alpha1.Repository{}, ApplicationSource: &spec.Sources[0], NoCache: true, RefSources: refSources, HasMultipleSources: true}
	_, err = service.GenerateManifest(t.Context(), request)
	require.Error(t, err)
}

func TestHelmChartReferencingOCIValues(t *testing.T) {
	service := newService(t, ".")
	spec := v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{RepoURL: "https://helm.example.com", Chart: "my-chart", TargetRevision: ">= 1.0.0", Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"$ref/testdata/oci-ref-values/values.yaml"},
			}},
			{Ref: "ref", RepoURL: "oci://registry.example.com/config/app-values"},
		},
	}
	refSources, err := argo.GetRefSources(t.Context(), spec.Sources, spec.Project, func(_ context.Context, _ string, _ string) (*v1alpha1.Repository, error) {
		return &v1alpha1.Repository{
			Repo: "oci://registry.example.com/config/app-values",
		}, nil
	}, []string{})
	require.NoError(t, err)
	request := &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &spec.Sources[0], NoCache: true, RefSources: refSources, HasMultipleSources: true, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}
	response, err := service.GenerateManifest(t.Context(), request)
	require.NoError(t, err)
	assert.NotNil(t, response)
	assert.Equal(t, &apiclient.ManifestResponse{
		Manifests:  []string{"{\"apiVersion\":\"v1\",\"kind\":\"ConfigMap\",\"metadata\":{\"name\":\"my-map\"}}"},
		Namespace:  "",
		Server:     "",
		Revision:   "1.1.0",
		SourceType: "Helm",
		// The OCI-extracted directory is redacted to "." (it is a randomized temp path in
		// production), so the value file path is shown relative to the OCI extraction root.
		Commands: []string{`helm template . --values ./testdata/oci-ref-values/values.yaml --include-crds`},
	}, response)
}

func TestHelmChartReferencingOCIValues_InvalidRefs(t *testing.T) {
	// Test with non-existent ref - should fail
	service := newService(t, ".")
	spec := v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{RepoURL: "https://helm.example.com", Chart: "my-chart", TargetRevision: ">= 1.0.0", Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"$ref/testdata/non-existent-values/values.yaml"},
			}},
			{Ref: "ref", RepoURL: "oci://registry.example.com/config/app-values"},
		},
	}

	getRepository := func(_ context.Context, _ string, _ string) (*v1alpha1.Repository, error) {
		return &v1alpha1.Repository{
			Repo: "oci://registry.example.com/config/app-values",
		}, nil
	}

	refSources, err := argo.GetRefSources(t.Context(), spec.Sources, spec.Project, getRepository, []string{})
	require.NoError(t, err)

	request := &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &spec.Sources[0], NoCache: true, RefSources: refSources, HasMultipleSources: true, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}
	response, err := service.GenerateManifest(t.Context(), request)
	require.Error(t, err)
	assert.Nil(t, response)

	// Test with invalid ref name
	spec = v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{RepoURL: "https://helm.example.com", Chart: "my-chart", TargetRevision: ">= 1.0.0", Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"$invalidRef/testdata/oci-ref-values/values.yaml"},
			}},
			{Ref: "ref", RepoURL: "oci://registry.example.com/config/app-values"},
		},
	}

	refSources, err = argo.GetRefSources(t.Context(), spec.Sources, spec.Project, getRepository, []string{})
	require.NoError(t, err)

	request = &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &spec.Sources[0], NoCache: true, RefSources: refSources, HasMultipleSources: true, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}
	response, err = service.GenerateManifest(t.Context(), request)
	require.Error(t, err)
	assert.Nil(t, response)
}

// TestGenerateManifest_RejectsChartOnRefSource is the end-to-end regression: a multi-source
// Helm app whose ref source carries a 'chart' field must fail manifest generation rather than
// silently ignore the chart. GenerateManifest rejects at the resolveReferencedSources guard,
// which runs before the duplicated guard in runManifestGenAsync.
func TestGenerateManifest_RejectsChartOnRefSource(t *testing.T) {
	service := newService(t, ".")
	spec := v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{RepoURL: "https://helm.example.com", Chart: "my-chart", TargetRevision: ">= 1.0.0", Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"$ref/testdata/oci-ref-values/values.yaml"},
			}},
			{Ref: "ref", RepoURL: "oci://registry.example.com/config/app-values", Chart: "app-chart"},
		},
	}
	refSources, err := argo.GetRefSources(t.Context(), spec.Sources, spec.Project, func(_ context.Context, _ string, _ string) (*v1alpha1.Repository, error) {
		return &v1alpha1.Repository{Repo: "oci://registry.example.com/config/app-values"}, nil
	}, []string{})
	require.NoError(t, err)
	request := &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &spec.Sources[0], NoCache: true, RefSources: refSources, HasMultipleSources: true, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}
	response, err := service.GenerateManifest(t.Context(), request)
	require.Error(t, err)
	require.ErrorContains(t, err, "'chart' field defined")
	assert.Nil(t, response)
}

// TestRunManifestGenAsync_NoRefSourcesSendsOneError: with no ref sources at all, the goroutine must
// send a single error and return. The error channel is unbuffered and read once, so a second send
// would block forever and leak the goroutine.
func TestRunManifestGenAsync_NoRefSourcesSendsOneError(t *testing.T) {
	service := newService(t, ".")
	q := &apiclient.ManifestRequest{
		Repo:               &v1alpha1.Repository{},
		HasMultipleSources: true,
		ApplicationSource:  &v1alpha1.ApplicationSource{Helm: &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$values/values.yaml"}}},
	}
	errCh := make(chan error)
	ch := &generateManifestCh{responseCh: make(chan *apiclient.ManifestResponse), tarDoneCh: make(chan bool), errCh: errCh}
	opContextSrc := func() (*operationContext, error) { return &operationContext{appPath: "."}, nil }

	go service.runManifestGenAsync(t.Context(), ".", "sha", "HEAD", opContextSrc, q, nil, ch)

	err := <-errCh
	require.ErrorContains(t, err, "but no source has a 'ref' field defined")
	select {
	case _, open := <-errCh:
		assert.False(t, open, "expected the error channel to be closed, not a second error")
	case <-time.After(5 * time.Second):
		t.Fatal("runManifestGenAsync did not return after sending the error")
	}
}

// TestHelmChartReferencingOCIValues_GlobErrorRedactsExtractionDir: a glob over an OCI $ref that
// hits a dangling symlink fails with the matched path in the message. The extracted artifact lives
// outside rootDir, so the gRPC sanitizer does not cover it and helmTemplate must redact it itself.
func TestHelmChartReferencingOCIValues_GlobErrorRedactsExtractionDir(t *testing.T) {
	ociDir := t.TempDir()
	require.NoError(t, os.Symlink("missing.yaml", filepath.Join(ociDir, "broken.yaml")))
	service := newService(t, ".")
	ociClient := &ocimocks.Client{}
	ociClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything, mock.Anything).Return("", nil)
	ociClient.EXPECT().Extract(mock.Anything, mock.Anything).Return(ociDir, utilio.NopCloser, nil)
	ociClient.EXPECT().CleanCache(mock.Anything).Return(nil)
	service.newOCIClient = func(_ string, _ oci.Creds, _ string, _ string, _ []string, _ ...oci.ClientOpts) (oci.Client, error) {
		return ociClient, nil
	}
	spec := v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{RepoURL: "https://helm.example.com", Chart: "my-chart", TargetRevision: ">= 1.0.0", Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"$ref/*.yaml"},
			}},
			{Ref: "ref", RepoURL: "oci://registry.example.com/config/app-values"},
		},
	}
	refSources, err := argo.GetRefSources(t.Context(), spec.Sources, spec.Project, func(_ context.Context, _ string, _ string) (*v1alpha1.Repository, error) {
		return &v1alpha1.Repository{Repo: "oci://registry.example.com/config/app-values"}, nil
	}, []string{})
	require.NoError(t, err)
	_, err = service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &spec.Sources[0], NoCache: true, RefSources: refSources, HasMultipleSources: true, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	})
	require.ErrorContains(t, err, "error resolving symlink for glob match")
	assert.NotContains(t, err.Error(), ociDir)
}

// TestGenerateManifest_OCIRefOnlySourceIsSkipped verifies that a ref-only OCI source (empty
// path, 'ref' set, no chart) is treated like a Git ref-only source: manifest generation is
// skipped and the revision is resolved via the OCI client (the digest), not the git resolver.
// Otherwise the OCI values artifact would be parsed as Kubernetes manifests and fail.
// TestGenerateManifest_RefOnlySourceFallsBackToTargetRevision: an empty request revision must fall
// back to the source's targetRevision, as runRepoOperation does for every other source.
func TestGenerateManifest_RefOnlySourceFallsBackToTargetRevision(t *testing.T) {
	const digest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, _ *iomocks.TempPaths) {
		ociClient.EXPECT().ResolveRevision(mock.Anything, "1.0.0", mock.Anything).Return(digest, nil)
	}, ".")

	response, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{Repo: "oci://registry.example.com/oci-ref-values"},
		ApplicationSource: &v1alpha1.ApplicationSource{
			RepoURL:        "oci://registry.example.com/oci-ref-values",
			TargetRevision: "1.0.0",
			Ref:            "values",
		},
		HasMultipleSources: true,
	})
	require.NoError(t, err)
	assert.Equal(t, digest, response.Revision)
}

func TestGenerateManifest_OCIRefOnlySourceIsSkipped(t *testing.T) {
	const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, _ *iomocks.TempPaths) {
		ociClient.EXPECT().ResolveRevision(mock.Anything, "1.0.0", mock.Anything).Return(digest, nil)
	}, ".")

	source := &v1alpha1.ApplicationSource{
		RepoURL:        "oci://registry.example.com/oci-ref-values",
		TargetRevision: "1.0.0",
		Ref:            "values",
	}
	request := &apiclient.ManifestRequest{
		Repo:               &v1alpha1.Repository{Repo: "oci://registry.example.com/oci-ref-values"},
		ApplicationSource:  source,
		Revision:           "1.0.0",
		NoCache:            true,
		HasMultipleSources: true,
	}

	response, err := service.GenerateManifest(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, digest, response.Revision, "ref-only OCI source should resolve to the OCI digest")
	assert.Empty(t, response.Manifests, "ref-only OCI source must not generate manifests")
}

func TestGenerateManifestsUseExactRevision(t *testing.T) {
	service, gitClient, _ := newServiceWithMocks(t, ".")

	src := v1alpha1.ApplicationSource{Path: "./testdata/recurse", Directory: &v1alpha1.ApplicationSourceDirectory{Recurse: true}}

	q := apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &src, Revision: "abc", ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}

	res1, err := service.GenerateManifest(t.Context(), &q)
	require.NoError(t, err)
	assert.Len(t, res1.Manifests, 2)
	assert.Equal(t, "abc", gitClient.Calls[0].Arguments[0])
}

func TestRecurseManifestsInDir(t *testing.T) {
	service := newService(t, ".")

	src := v1alpha1.ApplicationSource{Path: "./testdata/recurse", Directory: &v1alpha1.ApplicationSourceDirectory{Recurse: true}}

	q := apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &src, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}

	res1, err := service.GenerateManifest(t.Context(), &q)
	require.NoError(t, err)
	assert.Len(t, res1.Manifests, 2)
}

func TestInvalidManifestsInDir(t *testing.T) {
	service := newService(t, ".")

	src := v1alpha1.ApplicationSource{Path: "./testdata/invalid-manifests", Directory: &v1alpha1.ApplicationSourceDirectory{Recurse: true}}

	q := apiclient.ManifestRequest{Repo: &v1alpha1.Repository{}, ApplicationSource: &src}

	_, err := service.GenerateManifest(t.Context(), &q)
	require.Error(t, err)
}

func TestSkippedInvalidManifestsInDir(t *testing.T) {
	service := newService(t, ".")

	src := v1alpha1.ApplicationSource{Path: "./testdata/invalid-manifests-skipped", Directory: &v1alpha1.ApplicationSourceDirectory{Recurse: true}}

	q := apiclient.ManifestRequest{Repo: &v1alpha1.Repository{}, ApplicationSource: &src}

	_, err := service.GenerateManifest(t.Context(), &q)
	require.NoError(t, err)
}

func TestInvalidMetadata(t *testing.T) {
	service := newService(t, ".")

	src := v1alpha1.ApplicationSource{Path: "./testdata/invalid-metadata", Directory: &v1alpha1.ApplicationSourceDirectory{Recurse: true}}
	q := apiclient.ManifestRequest{Repo: &v1alpha1.Repository{}, ApplicationSource: &src, AppLabelKey: "test", AppName: "invalid-metadata", TrackingMethod: "annotation+label"}
	_, err := service.GenerateManifest(t.Context(), &q)
	assert.ErrorContains(t, err, "contains non-string value in the map under key \"invalid\"")
}

func TestNilMetadataAccessors(t *testing.T) {
	service := newService(t, ".")
	expected := "{\"apiVersion\":\"v1\",\"kind\":\"ConfigMap\",\"metadata\":{\"annotations\":{\"argocd.argoproj.io/tracking-id\":\"nil-metadata-accessors:/ConfigMap:/my-map\"},\"labels\":{\"test\":\"nil-metadata-accessors\"},\"name\":\"my-map\"},\"stringData\":{\"foo\":\"bar\"}}"

	src := v1alpha1.ApplicationSource{Path: "./testdata/nil-metadata-accessors", Directory: &v1alpha1.ApplicationSourceDirectory{Recurse: true}}
	q := apiclient.ManifestRequest{Repo: &v1alpha1.Repository{}, ApplicationSource: &src, AppLabelKey: "test", AppName: "nil-metadata-accessors", TrackingMethod: "annotation+label"}
	res, err := service.GenerateManifest(t.Context(), &q)
	require.NoError(t, err)
	assert.Len(t, res.Manifests, 1)
	assert.Equal(t, expected, res.Manifests[0])
}

func TestGenerateJsonnetManifestInDir(t *testing.T) {
	service := newService(t, ".")

	q := apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{},
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: "./testdata/jsonnet",
			Directory: &v1alpha1.ApplicationSourceDirectory{
				Jsonnet: v1alpha1.ApplicationSourceJsonnet{
					ExtVars: []v1alpha1.JsonnetVar{{Name: "extVarString", Value: "extVarString"}, {Name: "extVarCode", Value: "\"extVarCode\"", Code: true}},
					TLAs:    []v1alpha1.JsonnetVar{{Name: "tlaString", Value: "tlaString"}, {Name: "tlaCode", Value: "\"tlaCode\"", Code: true}},
					Libs:    []string{"testdata/jsonnet/vendor"},
				},
			},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	}
	res1, err := service.GenerateManifest(t.Context(), &q)
	require.NoError(t, err)
	assert.Len(t, res1.Manifests, 2)
}

func TestGenerateJsonnetManifestInRootDir(t *testing.T) {
	service := newService(t, "testdata/jsonnet-1")

	q := apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{},
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: ".",
			Directory: &v1alpha1.ApplicationSourceDirectory{
				Jsonnet: v1alpha1.ApplicationSourceJsonnet{
					ExtVars: []v1alpha1.JsonnetVar{{Name: "extVarString", Value: "extVarString"}, {Name: "extVarCode", Value: "\"extVarCode\"", Code: true}},
					TLAs:    []v1alpha1.JsonnetVar{{Name: "tlaString", Value: "tlaString"}, {Name: "tlaCode", Value: "\"tlaCode\"", Code: true}},
					Libs:    []string{"."},
				},
			},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	}
	res1, err := service.GenerateManifest(t.Context(), &q)
	require.NoError(t, err)
	assert.Len(t, res1.Manifests, 2)
}

func TestGenerateJsonnetLibOutside(t *testing.T) {
	service := newService(t, ".")

	q := apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{},
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: "./testdata/jsonnet",
			Directory: &v1alpha1.ApplicationSourceDirectory{
				Jsonnet: v1alpha1.ApplicationSourceJsonnet{
					Libs: []string{"../../../testdata/jsonnet/vendor"},
				},
			},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	}
	_, err := service.GenerateManifest(t.Context(), &q)
	require.ErrorContains(t, err, "file '../../../testdata/jsonnet/vendor' resolved to outside repository root")
}

func TestGenerateJsonnetImportAbsoluteOutsideRepoRoot(t *testing.T) {
	service := newService(t, ".")

	q := apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{},
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path:      "./testdata/jsonnet-import-abs-outside",
			Directory: &v1alpha1.ApplicationSourceDirectory{},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	}
	_, err := service.GenerateManifest(t.Context(), &q)
	require.ErrorContains(t, err, "resolves outside repository root")
}

func TestGenerateJsonnetImportTraversalOutsideRepoRoot(t *testing.T) {
	service := newService(t, ".")

	q := apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{},
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path:      "./testdata/jsonnet-import-traversal-outside",
			Directory: &v1alpha1.ApplicationSourceDirectory{},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	}
	_, err := service.GenerateManifest(t.Context(), &q)
	require.ErrorContains(t, err, "resolves outside repository root")
}

// A non-terminating virtual file like /dev/zero must be rejected before it
// is read: go-jsonnet's FileImporter reads the whole file into memory
// unconditionally, so validating only after that read would let an import
// of /dev/zero hang and exhaust repo-server memory rather than error out.
func TestGenerateJsonnetImportDeviceFileOutsideRepoRoot(t *testing.T) {
	service := newService(t, ".")

	q := apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{},
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path:      "./testdata/jsonnet-import-device-outside",
			Directory: &v1alpha1.ApplicationSourceDirectory{},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	}

	done := make(chan error, 1)
	go func() {
		_, err := service.GenerateManifest(t.Context(), &q)
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorContains(t, err, "resolves outside repository root")
	case <-time.After(10 * time.Second):
		t.Fatal("GenerateManifest did not return: import of /dev/zero must be rejected before it is read")
	}
}

func TestManifestGenErrorCacheByNumRequests(t *testing.T) {
	// Returns the state of the manifest generation cache, by querying the cache for the previously set result
	getRecentCachedEntry := func(service *Service, manifestRequest *apiclient.ManifestRequest) *cache.CachedManifestResponse {
		assert.NotNil(t, service)
		assert.NotNil(t, manifestRequest)

		cachedManifestResponse := &cache.CachedManifestResponse{}
		key := cache.NewManifestKey(mock.Anything, manifestRequest.ApplicationSource, manifestRequest.GetRefSources(), manifestRequest.GetNamespace(), manifestRequest.GetTrackingMethod(),
			manifestRequest.GetAppLabelKey(), manifestRequest.GetAppName(), manifestRequest.GetInstallationID(), manifestRequest.GetSourceIntegrity(), manifestRequest, nil,
		)
		err := service.cache.GetManifests(key, cachedManifestResponse)
		require.NoError(t, err)
		return cachedManifestResponse
	}

	// Example:
	// With repo server (test) parameters:
	// - PauseGenerationAfterFailedGenerationAttempts: 2
	// - PauseGenerationOnFailureForRequests: 4
	// - TotalCacheInvocations: 10
	//
	// After 2 manifest generation failures in a row, the next 4 manifest generation requests should be cached,
	// with the next 2 after that being uncached. Here's how it looks...
	//
	//  request count) result
	// --------------------------
	// 1) Attempt to generate manifest, fails.
	// 2) Second attempt to generate manifest, fails.
	// 3) Return cached error attempt from #2
	// 4) Return cached error attempt from #2
	// 5) Return cached error attempt from #2
	// 6) Return cached error attempt from #2. Max response limit hit, so reset cache entry.
	// 7) Attempt to generate manifest, fails.
	// 8) Attempt to generate manifest, fails.
	// 9) Return cached error attempt from #8
	// 10) Return cached error attempt from #8

	// The same pattern PauseGenerationAfterFailedGenerationAttempts generation attempts, followed by
	// PauseGenerationOnFailureForRequests cached responses, should apply for various combinations of
	// both parameters.

	tests := []struct {
		PauseGenerationAfterFailedGenerationAttempts int
		PauseGenerationOnFailureForRequests          int
		TotalCacheInvocations                        int
	}{
		{2, 4, 10},
		{3, 5, 10},
		{1, 2, 5},
	}
	for _, tt := range tests {
		testName := fmt.Sprintf("gen-attempts-%d-pause-%d-total-%d", tt.PauseGenerationAfterFailedGenerationAttempts, tt.PauseGenerationOnFailureForRequests, tt.TotalCacheInvocations)
		t.Run(testName, func(t *testing.T) {
			service := newService(t, ".")

			service.initConstants = RepoServerInitConstants{
				ParallelismLimit: 1,
				PauseGenerationAfterFailedGenerationAttempts: tt.PauseGenerationAfterFailedGenerationAttempts,
				PauseGenerationOnFailureForMinutes:           0,
				PauseGenerationOnFailureForRequests:          tt.PauseGenerationOnFailureForRequests,
			}

			totalAttempts := service.initConstants.PauseGenerationAfterFailedGenerationAttempts + service.initConstants.PauseGenerationOnFailureForRequests

			for invocationCount := range tt.TotalCacheInvocations {
				adjustedInvocation := invocationCount % totalAttempts

				fmt.Printf("%d )-------------------------------------------\n", invocationCount)

				manifestRequest := &apiclient.ManifestRequest{
					Repo:    &v1alpha1.Repository{},
					AppName: "test",
					ApplicationSource: &v1alpha1.ApplicationSource{
						Path: "./testdata/invalid-helm",
					},
				}

				res, err := service.GenerateManifest(t.Context(), manifestRequest)

				// Verify invariant: res != nil xor err != nil
				if err != nil {
					assert.Nil(t, res, "both err and res are non-nil res: %v   err: %v", res, err)
				} else {
					assert.NotNil(t, res, "both err and res are nil")
				}

				cachedManifestResponse := getRecentCachedEntry(service, manifestRequest)

				isCachedError := err != nil && strings.HasPrefix(err.Error(), cachedManifestGenerationPrefix)

				if adjustedInvocation < service.initConstants.PauseGenerationAfterFailedGenerationAttempts {
					// GenerateManifest should not return cached errors for the first X responses, where X is the FailGenAttempts constants
					require.False(t, isCachedError)

					require.NotNil(t, cachedManifestResponse)
					assert.Nil(t, cachedManifestResponse.ManifestResponse)
					assert.NotEqual(t, 0, cachedManifestResponse.FirstFailureTimestamp)

					// Internal cache consec failures value should increase with invocations, cached response should stay the same,
					assert.Equal(t, cachedManifestResponse.NumberOfConsecutiveFailures, adjustedInvocation+1)
					assert.Equal(t, 0, cachedManifestResponse.NumberOfCachedResponsesReturned)
				} else {
					// GenerateManifest SHOULD return cached errors for the next X responses, where X is the
					// PauseGenerationOnFailureForRequests constant
					assert.True(t, isCachedError)
					require.NotNil(t, cachedManifestResponse)
					assert.Nil(t, cachedManifestResponse.ManifestResponse)
					assert.NotEqual(t, 0, cachedManifestResponse.FirstFailureTimestamp)

					// Internal cache values should update correctly based on number of return cache entries, consecutive failures should stay the same
					assert.Equal(t, cachedManifestResponse.NumberOfConsecutiveFailures, service.initConstants.PauseGenerationAfterFailedGenerationAttempts)
					assert.Equal(t, cachedManifestResponse.NumberOfCachedResponsesReturned, (adjustedInvocation - service.initConstants.PauseGenerationAfterFailedGenerationAttempts + 1))
				}
			}
		})
	}
}

func TestManifestGenErrorCacheFileContentsChange(t *testing.T) {
	tmpDir := t.TempDir()

	service := newService(t, tmpDir)

	service.initConstants = RepoServerInitConstants{
		ParallelismLimit: 1,
		PauseGenerationAfterFailedGenerationAttempts: 2,
		PauseGenerationOnFailureForMinutes:           0,
		PauseGenerationOnFailureForRequests:          4,
	}

	for step := range 3 {
		// step 1) Attempt to generate manifests against invalid helm chart (should return uncached error)
		// step 2) Attempt to generate manifest against valid helm chart (should succeed and return valid response)
		// step 3) Attempt to generate manifest against invalid helm chart (should return cached value from step 2)

		errorExpected := step%2 == 0

		// Ensure that the target directory will succeed or fail, so we can verify the cache correctly handles it
		err := os.RemoveAll(tmpDir)
		require.NoError(t, err)
		err = os.MkdirAll(tmpDir, 0o777)
		require.NoError(t, err)
		if errorExpected {
			// Copy invalid helm chart into temporary directory, ensuring manifest generation will fail
			err = fileutil.CopyDir("./testdata/invalid-helm", tmpDir)
			require.NoError(t, err)
		} else {
			// Copy valid helm chart into temporary directory, ensuring generation will succeed
			err = fileutil.CopyDir("./testdata/my-chart", tmpDir)
			require.NoError(t, err)
		}

		res, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
			Repo:    &v1alpha1.Repository{},
			AppName: "test",
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: ".",
			},
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		})

		fmt.Println("-", step, "-", res != nil, err != nil, errorExpected)
		fmt.Println("    err: ", err)
		fmt.Println("    res: ", res)

		if step < 2 {
			if errorExpected {
				require.Error(t, err, "error return value and error expected did not match")
				assert.Nil(t, res, "GenerateManifest return value and expected value did not match")
			} else {
				require.NoError(t, err, "error return value and error expected did not match")
				assert.NotNil(t, res, "GenerateManifest return value and expected value did not match")
			}
		}

		if step == 2 {
			require.NoError(t, err, "error ret val was non-nil on step 3")
			assert.NotNil(t, res, "GenerateManifest ret val was nil on step 3")
		}
	}
}

func TestManifestGenErrorCacheByMinutesElapsed(t *testing.T) {
	tests := []struct {
		// Test with a range of pause expiration thresholds
		PauseGenerationOnFailureForMinutes int
	}{
		{1}, {2}, {10}, {24 * 60},
	}
	for _, tt := range tests {
		testName := fmt.Sprintf("pause-time-%d", tt.PauseGenerationOnFailureForMinutes)
		t.Run(testName, func(t *testing.T) {
			service := newService(t, ".")

			// Here we simulate the passage of time by overriding the now() function of Service
			currentTime := time.Now()
			service.now = func() time.Time {
				return currentTime
			}

			service.initConstants = RepoServerInitConstants{
				ParallelismLimit: 1,
				PauseGenerationAfterFailedGenerationAttempts: 1,
				PauseGenerationOnFailureForMinutes:           tt.PauseGenerationOnFailureForMinutes,
				PauseGenerationOnFailureForRequests:          0,
			}

			// 1) Put the cache into the failure state
			for x := range 2 {
				res, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
					Repo:    &v1alpha1.Repository{},
					AppName: "test",
					ApplicationSource: &v1alpha1.ApplicationSource{
						Path: "./testdata/invalid-helm",
					},
				})

				assert.True(t, err != nil && res == nil)

				// Ensure that the second invocation triggers the cached error state
				if x == 1 {
					assert.True(t, strings.HasPrefix(err.Error(), cachedManifestGenerationPrefix))
				}
			}

			// 2) Jump forward X-1 minutes in time, where X is the expiration boundary
			currentTime = currentTime.Add(time.Duration(tt.PauseGenerationOnFailureForMinutes-1) * time.Minute)
			res, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
				Repo:    &v1alpha1.Repository{},
				AppName: "test",
				ApplicationSource: &v1alpha1.ApplicationSource{
					Path: "./testdata/invalid-helm",
				},
			})

			// 3) Ensure that the cache still returns a cached copy of the last error
			assert.True(t, err != nil && res == nil)
			assert.True(t, strings.HasPrefix(err.Error(), cachedManifestGenerationPrefix))

			// 4) Jump forward 2 minutes in time, such that the pause generation time has elapsed and we should return to normal state
			currentTime = currentTime.Add(2 * time.Minute)

			res, err = service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
				Repo:    &v1alpha1.Repository{},
				AppName: "test",
				ApplicationSource: &v1alpha1.ApplicationSource{
					Path: "./testdata/invalid-helm",
				},
			})

			// 5) Ensure that the service no longer returns a cached copy of the last error
			assert.True(t, err != nil && res == nil)
			assert.False(t, strings.HasPrefix(err.Error(), cachedManifestGenerationPrefix))
		})
	}
}

func TestManifestGenErrorCacheRespectsNoCache(t *testing.T) {
	service := newService(t, ".")

	service.initConstants = RepoServerInitConstants{
		ParallelismLimit: 1,
		PauseGenerationAfterFailedGenerationAttempts: 1,
		PauseGenerationOnFailureForMinutes:           0,
		PauseGenerationOnFailureForRequests:          4,
	}

	// 1) Put the cache into the failure state
	for x := range 2 {
		res, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
			Repo:    &v1alpha1.Repository{},
			AppName: "test",
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: "./testdata/invalid-helm",
			},
		})

		assert.True(t, err != nil && res == nil)

		// Ensure that the second invocation is cached
		if x == 1 {
			assert.True(t, strings.HasPrefix(err.Error(), cachedManifestGenerationPrefix))
		}
	}

	// 2) Call generateManifest with NoCache enabled
	res, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{},
		AppName: "test",
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: "./testdata/invalid-helm",
		},
		NoCache: true,
	})

	// 3) Ensure that the cache returns a new generation attempt, rather than a previous cached error
	assert.True(t, err != nil && res == nil)
	assert.False(t, strings.HasPrefix(err.Error(), cachedManifestGenerationPrefix))

	// 4) Call generateManifest
	res, err = service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{},
		AppName: "test",
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: "./testdata/invalid-helm",
		},
	})

	// 5) Ensure that the subsequent invocation, after nocache, is cached
	assert.True(t, err != nil && res == nil)
	assert.True(t, strings.HasPrefix(err.Error(), cachedManifestGenerationPrefix))
}

func TestGenerateHelmKubeVersion(t *testing.T) {
	service := newService(t, "../../util/helm/testdata/redis")

	res, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{},
		AppName: "test",
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: ".",
			Helm: &v1alpha1.ApplicationSourceHelm{
				KubeVersion: "1.30.11+IKS",
			},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	})

	require.NoError(t, err)
	assert.Len(t, res.Commands, 1)
	assert.Contains(t, res.Commands[0], "--kube-version 1.30.11")
}

func TestGenerateHelmWithValues(t *testing.T) {
	service := newService(t, "../../util/helm/testdata/redis")

	res, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{},
		AppName: "test",
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: ".",
			Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles:   []string{"values-production.yaml"},
				ValuesObject: &runtime.RawExtension{Raw: []byte(`cluster: {slaveCount: 2}`)},
			},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	})

	require.NoError(t, err)

	replicasVerified := false
	for _, src := range res.Manifests {
		obj := unstructured.Unstructured{}
		err = json.Unmarshal([]byte(src), &obj)
		require.NoError(t, err)

		if obj.GetKind() == "Deployment" && obj.GetName() == "test-redis-slave" {
			var dep appsv1.Deployment
			err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &dep)
			require.NoError(t, err)
			assert.Equal(t, int32(2), *dep.Spec.Replicas)
			replicasVerified = true
		}
	}
	assert.True(t, replicasVerified)
}

func TestHelmWithMissingValueFiles(t *testing.T) {
	service := newService(t, "../../util/helm/testdata/redis")
	missingValuesFile := "values-prod-overrides.yaml"

	req := &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{},
		AppName: "test",
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: ".",
			Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"values-production.yaml", missingValuesFile},
			},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	}

	// Should fail since we're passing a non-existent values file, and error should indicate that
	_, err := service.GenerateManifest(t.Context(), req)
	require.ErrorContains(t, err, missingValuesFile+": no such file or directory")

	// Should template without error even if defining a non-existent values file
	req.ApplicationSource.Helm.IgnoreMissingValueFiles = true
	_, err = service.GenerateManifest(t.Context(), req)
	require.NoError(t, err)
}

func TestGenerateHelmWithEnvVars(t *testing.T) {
	service := newService(t, "../../util/helm/testdata/redis")

	res, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{},
		AppName: "production",
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: ".",
			Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"values-$ARGOCD_APP_NAME.yaml"},
			},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	})

	require.NoError(t, err)

	replicasVerified := false
	for _, src := range res.Manifests {
		obj := unstructured.Unstructured{}
		err = json.Unmarshal([]byte(src), &obj)
		require.NoError(t, err)

		if obj.GetKind() == "Deployment" && obj.GetName() == "production-redis-slave" {
			var dep appsv1.Deployment
			err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &dep)
			require.NoError(t, err)
			assert.Equal(t, int32(3), *dep.Spec.Replicas)
			replicasVerified = true
		}
	}
	assert.True(t, replicasVerified)
}

// The requested value file (`../minio/values.yaml`) is outside the app path (`./util/helm/testdata/redis`), however
// since the requested value is still under the repo directory (`~/go/src/github.com/argoproj/argo-cd`), it is allowed
func TestGenerateHelmWithValuesDirectoryTraversal(t *testing.T) {
	service := newService(t, "../../util/helm/testdata")
	_, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{},
		AppName: "test",
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: "./redis",
			Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles:   []string{"../minio/values.yaml"},
				ValuesObject: &runtime.RawExtension{Raw: []byte(`cluster: {slaveCount: 2}`)},
			},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	})
	require.NoError(t, err)

	// Test the case where the path is "."
	service = newService(t, "./testdata")
	_, err = service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{},
		AppName: "test",
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: "./my-chart",
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	})
	require.NoError(t, err)
}

func TestChartRepoWithOutOfBoundsSymlink(t *testing.T) {
	service := newService(t, ".")
	source := &v1alpha1.ApplicationSource{Chart: "out-of-bounds-chart", TargetRevision: ">= 1.0.0"}
	request := &apiclient.ManifestRequest{Repo: &v1alpha1.Repository{}, ApplicationSource: source, NoCache: true}
	_, err := service.GenerateManifest(t.Context(), request)
	assert.ErrorContains(t, err, "chart contains out-of-bounds symlinks")
}

// This is a Helm first-class app with a values file inside the repo directory
// (`~/go/src/github.com/argoproj/argo-cd/reposerver/repository`), so it is allowed
func TestHelmManifestFromChartRepoWithValueFile(t *testing.T) {
	service := newService(t, ".")
	source := &v1alpha1.ApplicationSource{
		Chart:          "my-chart",
		TargetRevision: ">= 1.0.0",
		Helm: &v1alpha1.ApplicationSourceHelm{
			ValueFiles: []string{"./my-chart-values.yaml"},
		},
	}
	request := &apiclient.ManifestRequest{
		Repo:               &v1alpha1.Repository{},
		ApplicationSource:  source,
		NoCache:            true,
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	}
	response, err := service.GenerateManifest(t.Context(), request)
	require.NoError(t, err)
	assert.NotNil(t, response)
	assert.Equal(t, &apiclient.ManifestResponse{
		Manifests:  []string{"{\"apiVersion\":\"v1\",\"kind\":\"ConfigMap\",\"metadata\":{\"name\":\"my-map\"}}"},
		Namespace:  "",
		Server:     "",
		Revision:   "1.1.0",
		SourceType: "Helm",
		Commands:   []string{`helm template . --values ./testdata/my-chart/my-chart-values.yaml --include-crds`},
	}, response)
}

// This is a Helm first-class app with a values file outside the repo directory
// (`~/go/src/github.com/argoproj/argo-cd/reposerver/repository`), so it is not allowed
func TestHelmManifestFromChartRepoWithValueFileOutsideRepo(t *testing.T) {
	service := newService(t, ".")
	source := &v1alpha1.ApplicationSource{
		Chart:          "my-chart",
		TargetRevision: ">= 1.0.0",
		Helm: &v1alpha1.ApplicationSourceHelm{
			ValueFiles: []string{"../my-chart-2/my-chart-2-values.yaml"},
		},
	}
	request := &apiclient.ManifestRequest{Repo: &v1alpha1.Repository{}, ApplicationSource: source, NoCache: true}
	_, err := service.GenerateManifest(t.Context(), request)
	require.Error(t, err)
}

func TestHelmManifestFromChartRepoWithValueFileLinks(t *testing.T) {
	t.Run("Valid symlink", func(t *testing.T) {
		service := newService(t, ".")
		source := &v1alpha1.ApplicationSource{
			Chart:          "my-chart",
			TargetRevision: ">= 1.0.0",
			Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"my-chart-link.yaml"},
			},
		}
		request := &apiclient.ManifestRequest{
			Repo: &v1alpha1.Repository{}, ApplicationSource: source, NoCache: true, ProjectName: "something",
			ProjectSourceRepos: []string{"*"},
		}
		_, err := service.GenerateManifest(t.Context(), request)
		require.NoError(t, err)
	})
}

func TestGenerateHelmWithURL(t *testing.T) {
	service := newService(t, "../../util/helm/testdata/redis")

	_, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{},
		AppName: "test",
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: ".",
			Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles:   []string{"https://raw.githubusercontent.com/argoproj/argocd-example-apps/master/helm-guestbook/values.yaml"},
				ValuesObject: &runtime.RawExtension{Raw: []byte(`cluster: {slaveCount: 2}`)},
			},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
		HelmOptions:        &v1alpha1.HelmOptions{ValuesFileSchemes: []string{"https"}},
	})
	require.NoError(t, err)
}

// The requested value file (`../minio/values.yaml`) is outside the repo directory
// (`~/go/src/github.com/argoproj/argo-cd/util/helm/testdata/redis`), so it is blocked
func TestGenerateHelmWithValuesDirectoryTraversalOutsideRepo(t *testing.T) {
	t.Run("Values file with relative path pointing outside repo root", func(t *testing.T) {
		service := newService(t, "../../util/helm/testdata/redis")
		_, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
			Repo:    &v1alpha1.Repository{},
			AppName: "test",
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: ".",
				Helm: &v1alpha1.ApplicationSourceHelm{
					ValueFiles:   []string{"../minio/values.yaml"},
					ValuesObject: &runtime.RawExtension{Raw: []byte(`cluster: {slaveCount: 2}`)},
				},
			},
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		})
		assert.ErrorContains(t, err, "outside repository root")
	})

	t.Run("Values file with relative path pointing inside repo root", func(t *testing.T) {
		service := newService(t, "./testdata")
		_, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
			Repo:    &v1alpha1.Repository{},
			AppName: "test",
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: "./my-chart",
				Helm: &v1alpha1.ApplicationSourceHelm{
					ValueFiles:   []string{"../my-chart/my-chart-values.yaml"},
					ValuesObject: &runtime.RawExtension{Raw: []byte(`cluster: {slaveCount: 2}`)},
				},
			},
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		})
		require.NoError(t, err)
	})

	t.Run("Values file with absolute path stays within repo root", func(t *testing.T) {
		service := newService(t, "./testdata")
		_, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
			Repo:    &v1alpha1.Repository{},
			AppName: "test",
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: "./my-chart",
				Helm: &v1alpha1.ApplicationSourceHelm{
					ValueFiles:   []string{"/my-chart/my-chart-values.yaml"},
					ValuesObject: &runtime.RawExtension{Raw: []byte(`cluster: {slaveCount: 2}`)},
				},
			},
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		})
		require.NoError(t, err)
	})

	t.Run("Values file with absolute path using back-references outside repo root", func(t *testing.T) {
		service := newService(t, "./testdata")
		_, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
			Repo:    &v1alpha1.Repository{},
			AppName: "test",
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: "./my-chart",
				Helm: &v1alpha1.ApplicationSourceHelm{
					ValueFiles:   []string{"/../../../my-chart-values.yaml"},
					ValuesObject: &runtime.RawExtension{Raw: []byte(`cluster: {slaveCount: 2}`)},
				},
			},
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		})
		assert.ErrorContains(t, err, "outside repository root")
	})

	t.Run("Remote values file from forbidden protocol", func(t *testing.T) {
		service := newService(t, "./testdata")
		_, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
			Repo:    &v1alpha1.Repository{},
			AppName: "test",
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: "./my-chart",
				Helm: &v1alpha1.ApplicationSourceHelm{
					ValueFiles:   []string{"file://../../../../my-chart-values.yaml"},
					ValuesObject: &runtime.RawExtension{Raw: []byte(`cluster: {slaveCount: 2}`)},
				},
			},
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		})
		assert.ErrorContains(t, err, "is not allowed")
	})

	t.Run("Remote values file from custom allowed protocol", func(t *testing.T) {
		service := newService(t, "./testdata")
		_, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
			Repo:    &v1alpha1.Repository{},
			AppName: "test",
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: "./my-chart",
				Helm: &v1alpha1.ApplicationSourceHelm{
					ValueFiles: []string{"s3://my-bucket/my-chart-values.yaml"},
				},
			},
			HelmOptions:        &v1alpha1.HelmOptions{ValuesFileSchemes: []string{"s3"}},
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		})
		assert.ErrorContains(t, err, "s3://my-bucket/my-chart-values.yaml: no such file or directory")
	})
}

// File parameter should not allow traversal outside of the repository root
func TestGenerateHelmWithAbsoluteFileParameter(t *testing.T) {
	service := newService(t, "../..")

	file, err := os.CreateTemp(t.TempDir(), "external-secret.txt")
	require.NoError(t, err)
	externalSecretPath := file.Name()
	defer func() { _ = os.RemoveAll(externalSecretPath) }()
	expectedFileContent, err := os.ReadFile("../../util/helm/testdata/external/external-secret.txt")
	require.NoError(t, err)
	err = os.WriteFile(externalSecretPath, expectedFileContent, 0o644)
	require.NoError(t, err)
	defer func() {
		if err = file.Close(); err != nil {
			panic(err)
		}
	}()

	_, err = service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{},
		AppName: "test",
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: "./util/helm/testdata/redis",
			Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles:   []string{"values-production.yaml"},
				ValuesObject: &runtime.RawExtension{Raw: []byte(`cluster: {slaveCount: 2}`)},
				FileParameters: []v1alpha1.HelmFileParameter{{
					Name: "passwordContent",
					Path: externalSecretPath,
				}},
			},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	})
	require.Error(t, err)
}

// The requested file parameter (`../external/external-secret.txt`) is outside the app path
// (`./util/helm/testdata/redis`), however since the requested value is still under the repo
// directory (`~/go/src/github.com/argoproj/argo-cd`), it is allowed. It is used as a means of
// providing direct content to a helm chart via a specific key.
func TestGenerateHelmWithFileParameter(t *testing.T) {
	service := newService(t, "../../util/helm/testdata")

	res, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{},
		AppName: "test",
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path: "./redis",
			Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles:   []string{"values-production.yaml"},
				Values:       `cluster: {slaveCount: 10}`,
				ValuesObject: &runtime.RawExtension{Raw: []byte(`cluster: {slaveCount: 2}`)},
				FileParameters: []v1alpha1.HelmFileParameter{{
					Name: "passwordContent",
					Path: "../external/external-secret.txt",
				}},
			},
		},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	})
	require.NoError(t, err)
	assert.Contains(t, res.Manifests[6], `"replicas":2`, "ValuesObject should override Values")
}

func TestGenerateNullList(t *testing.T) {
	service := newService(t, ".")

	t.Run("null list", func(t *testing.T) {
		res1, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
			Repo:               &v1alpha1.Repository{},
			ApplicationSource:  &v1alpha1.ApplicationSource{Path: "./testdata/null-list"},
			NoCache:            true,
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		})
		require.NoError(t, err)
		assert.Len(t, res1.Manifests, 1)
		assert.Contains(t, res1.Manifests[0], "prometheus-operator-operator")
	})

	t.Run("empty list", func(t *testing.T) {
		res1, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
			Repo:               &v1alpha1.Repository{},
			ApplicationSource:  &v1alpha1.ApplicationSource{Path: "./testdata/empty-list"},
			NoCache:            true,
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		})
		require.NoError(t, err)
		assert.Len(t, res1.Manifests, 1)
		assert.Contains(t, res1.Manifests[0], "prometheus-operator-operator")
	})

	t.Run("weird list", func(t *testing.T) {
		res1, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
			Repo:               &v1alpha1.Repository{},
			ApplicationSource:  &v1alpha1.ApplicationSource{Path: "./testdata/weird-list"},
			NoCache:            true,
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		})
		require.NoError(t, err)
		assert.Len(t, res1.Manifests, 2)
	})
}

func TestIdentifyAppSourceTypeByAppDirWithKustomizations(t *testing.T) {
	sourceType, err := GetAppSourceType(t.Context(), &v1alpha1.ApplicationSource{}, "./testdata/kustomization_yaml", "./testdata", "testapp", map[string]bool{}, []string{}, []string{})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.ApplicationSourceTypeKustomize, sourceType)

	sourceType, err = GetAppSourceType(t.Context(), &v1alpha1.ApplicationSource{}, "./testdata/kustomization_yml", "./testdata", "testapp", map[string]bool{}, []string{}, []string{})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.ApplicationSourceTypeKustomize, sourceType)

	sourceType, err = GetAppSourceType(t.Context(), &v1alpha1.ApplicationSource{}, "./testdata/Kustomization", "./testdata", "testapp", map[string]bool{}, []string{}, []string{})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.ApplicationSourceTypeKustomize, sourceType)
}

func TestGenerateFromUTF16(t *testing.T) {
	q := apiclient.ManifestRequest{
		Repo:               &v1alpha1.Repository{},
		ApplicationSource:  &v1alpha1.ApplicationSource{},
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
	}
	res1, err := GenerateManifests(t.Context(), "./testdata/utf-16", "/", "", &q, false, &git.NoopCredsStore{}, resource.MustParse("0"), nil)
	require.NoError(t, err)
	assert.Len(t, res1.Manifests, 2)
}

func TestListApps(t *testing.T) {
	service := newService(t, "./testdata")

	res, err := service.ListApps(t.Context(), &apiclient.ListAppsRequest{Repo: &v1alpha1.Repository{}})
	require.NoError(t, err)

	expectedApps := map[string]string{
		"Kustomization":                     "Kustomize",
		"app-parameters/multi":              "Kustomize",
		"app-parameters/single-app-only":    "Kustomize",
		"app-parameters/single-global":      "Kustomize",
		"app-parameters/single-global-helm": "Helm",
		"in-bounds-values-file-link":        "Helm",
		"invalid-helm":                      "Helm",
		"invalid-kustomize":                 "Kustomize",
		"kustomization_yaml":                "Kustomize",
		"kustomization_yml":                 "Kustomize",
		"my-chart":                          "Helm",
		"my-chart-2":                        "Helm",
		"oci-dependencies":                  "Helm",
		"out-of-bounds-values-file-link":    "Helm",
		"values-files":                      "Helm",
		"helm-with-dependencies":            "Helm",
		"helm-with-dependencies-alias":      "Helm",
		"helm-with-local-dependency":        "Helm",
		"simple-chart":                      "Helm",
		"broken-schema-verification":        "Helm",
	}
	assert.Equal(t, expectedApps, res.Apps)
}

func TestListRefs_InvalidRepoURL(t *testing.T) {
	service := newService(t, ".")

	_, err := service.ListRefs(t.Context(), &apiclient.ListRefsRequest{
		Repo: &v1alpha1.Repository{Repo: "https://exa mple.com/repo.git"},
	})

	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestListRefs_NilRepo(t *testing.T) {
	service := newService(t, ".")

	_, err := service.ListRefs(t.Context(), &apiclient.ListRefsRequest{})

	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestGetAppDetails_NonExistentPath(t *testing.T) {
	service := newService(t, "../../util/kustomize/testdata/kustomization_yaml")

	_, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
		Repo: &v1alpha1.Repository{},
		Source: &v1alpha1.ApplicationSource{
			Path: "does-not-exist",
		},
	})

	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestGetAppDetails_NonExistentRevision(t *testing.T) {
	service, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().LsRemote("does-not-exist").Return("", fmt.Errorf("unable to resolve 'does-not-exist' to a commit SHA: %w", git.ErrRevisionNotFound))
		gitClient.EXPECT().Root().Return(".")
		paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
	}, ".")

	_, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
		Repo: &v1alpha1.Repository{Repo: "https://git.example.com/test/repo"},
		Source: &v1alpha1.ApplicationSource{
			Path:           ".",
			TargetRevision: "does-not-exist",
		},
	})

	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	expected := `
# HELP argocd_git_lsremote_fail_total Number of git ls-remote requests failures by repo server
# TYPE argocd_git_lsremote_fail_total counter
argocd_git_lsremote_fail_total{repo="https://git.example.com/test/repo",revision="does-not-exist"} 1
`
	require.NoError(t, testutil.GatherAndCompare(service.metricsServer.PrometheusRegistry, strings.NewReader(expected), "argocd_git_lsremote_fail_total"))
}

func TestGitFetchFailMetricUsesRepoURL(t *testing.T) {
	revision := "632039659e542ed7de0c170a4fcc1c571b288fc0"
	service, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().LsRemote(revision).Return(revision, nil)
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
		gitClient.EXPECT().DisableSparseCheckout().Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(errors.New("fetch failed"))
		gitClient.EXPECT().Root().Return("/tmp/_argocd-repo/6df2fbec")
		gitClient.EXPECT().RepoURL().Return("https://git.example.com/test/repo")
		paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
	}, ".")

	_, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
		Repo: &v1alpha1.Repository{Repo: "https://git.example.com/test/repo"},
		Source: &v1alpha1.ApplicationSource{
			Path:           ".",
			TargetRevision: revision,
		},
	})
	require.Error(t, err)

	expected := `
# HELP argocd_git_fetch_fail_total Number of git fetch requests failures by repo server
# TYPE argocd_git_fetch_fail_total counter
argocd_git_fetch_fail_total{repo="https://git.example.com/test/repo",revision="632039659e542ed7de0c170a4fcc1c571b288fc0"} 1
`
	require.NoError(t, testutil.GatherAndCompare(service.metricsServer.PrometheusRegistry, strings.NewReader(expected), "argocd_git_fetch_fail_total"))
}

func TestGetAppDetailsHelm(t *testing.T) {
	service := newService(t, "../../util/helm/testdata/dependency")

	res, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
		Repo: &v1alpha1.Repository{},
		Source: &v1alpha1.ApplicationSource{
			Path: ".",
		},
	})

	require.NoError(t, err)
	assert.NotNil(t, res.Helm)

	assert.Equal(t, "Helm", res.Type)
	assert.Equal(t, []string{"values-production.yaml", "values.yaml"}, res.Helm.ValueFiles)
}

func TestGetAppDetailsHelmUsesCache(t *testing.T) {
	service := newService(t, "../../util/helm/testdata/dependency")

	res, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
		Repo: &v1alpha1.Repository{},
		Source: &v1alpha1.ApplicationSource{
			Path: ".",
		},
	})

	require.NoError(t, err)
	assert.NotNil(t, res.Helm)

	assert.Equal(t, "Helm", res.Type)
	assert.Equal(t, []string{"values-production.yaml", "values.yaml"}, res.Helm.ValueFiles)
}

func TestGetAppDetailsHelm_WithNoValuesFile(t *testing.T) {
	service := newService(t, "../../util/helm/testdata/api-versions")

	res, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
		Repo: &v1alpha1.Repository{},
		Source: &v1alpha1.ApplicationSource{
			Path: ".",
		},
	})

	require.NoError(t, err)
	assert.NotNil(t, res.Helm)

	assert.Equal(t, "Helm", res.Type)
	assert.Empty(t, res.Helm.ValueFiles)
	assert.Empty(t, res.Helm.Values)
}

func TestGetAppDetailsKustomize(t *testing.T) {
	service := newService(t, "../../util/kustomize/testdata/kustomization_yaml")

	res, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
		Repo: &v1alpha1.Repository{},
		Source: &v1alpha1.ApplicationSource{
			Path: ".",
		},
	})

	require.NoError(t, err)

	assert.Equal(t, "Kustomize", res.Type)
	assert.NotNil(t, res.Kustomize)
	assert.Equal(t, []string{"nginx:1.15.4", "registry.k8s.io/nginx-slim:0.8"}, res.Kustomize.Images)
}

func TestGetAppDetailsKustomize_CustomVersion(t *testing.T) {
	service := newService(t, "../../util/kustomize/testdata/kustomize-with-version-override")

	q := &apiclient.RepoServerAppDetailsQuery{
		Repo: &v1alpha1.Repository{},
		Source: &v1alpha1.ApplicationSource{
			Path: ".",
		},
		KustomizeOptions: &v1alpha1.KustomizeOptions{},
	}

	_, err := service.GetAppDetails(t.Context(), q)
	require.ErrorAs(t, err, &settings.KustomizeVersionNotRegisteredError{Version: "v1.2.3"})

	q.KustomizeOptions.Versions = []v1alpha1.KustomizeVersion{
		{
			Name: "v1.2.3",
			Path: "kustomize",
		},
	}

	res, err := service.GetAppDetails(t.Context(), q)
	require.NoError(t, err)
	assert.Equal(t, "Kustomize", res.Type)
}

func TestGetHelmCharts(t *testing.T) {
	service := newService(t, "../..")
	res, err := service.GetHelmCharts(t.Context(), &apiclient.HelmChartsRequest{Repo: &v1alpha1.Repository{}})

	// fix flakiness
	sort.Slice(res.Items, func(i, j int) bool {
		return res.Items[i].Name < res.Items[j].Name
	})

	require.NoError(t, err)
	assert.Len(t, res.Items, 2)

	item := res.Items[0]
	assert.Equal(t, "my-chart", item.Name)
	assert.Equal(t, []string{"1.0.0", "1.1.0"}, item.Versions)

	item2 := res.Items[1]
	assert.Equal(t, "out-of-bounds-chart", item2.Name)
	assert.Equal(t, []string{"1.0.0", "1.1.0"}, item2.Versions)
}

func TestGetRevisionMetadata(t *testing.T) {
	service, gitClient, _ := newServiceWithMocks(t, "../..")
	now := time.Now()

	gitClient.EXPECT().LsSignatures(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(LsSignaturesMockOk)
	gitClient.EXPECT().RevisionMetadata(mock.Anything, mock.Anything).Return(&git.RevisionMetadata{
		Message: "test",
		Author:  "author",
		Date:    now,
		Tags:    []string{"tag1", "tag2"},
		References: []git.RevisionReference{
			{
				Commit: &git.CommitMetadata{
					Author: mail.Address{
						Name:    "test-name",
						Address: "test-email@example.com",
					},
					Date:    now.Format(time.RFC3339),
					Subject: "test-subject",
					SHA:     "test-sha",
					RepoURL: "test-repo-url",
				},
			},
		},
	}, nil)

	res, err := service.GetRevisionMetadata(t.Context(), &apiclient.RepoServerRevisionMetadataRequest{
		Repo:            &v1alpha1.Repository{},
		Revision:        "c0b400fc458875d925171398f9ba9eabd5529923",
		SourceIntegrity: sourceIntegrityReqStrict,
		CheckSignature:  true, // nolint:staticcheck
	})

	require.NoError(t, err)
	assert.Equal(t, "test", res.Message)
	assert.Equal(t, now, res.Date.Time)
	assert.Equal(t, "author", res.Author)
	assert.Equal(t, []string{"tag1", "tag2"}, res.Tags)
	assert.True(t, res.SourceIntegrityResult.IsValid())
	require.Len(t, res.References, 1)
	require.NotNil(t, res.References[0].Commit)
	assert.Equal(t, "test-sha", res.References[0].Commit.SHA)

	// Check for truncated revision value
	res, err = service.GetRevisionMetadata(t.Context(), &apiclient.RepoServerRevisionMetadataRequest{
		Repo:            &v1alpha1.Repository{},
		Revision:        "c0b400f",
		SourceIntegrity: sourceIntegrityReqStrict,
		CheckSignature:  true, // nolint:staticcheck
	})

	require.NoError(t, err)
	assert.Equal(t, "test", res.Message)
	assert.Equal(t, now, res.Date.Time)
	assert.Equal(t, "author", res.Author)
	assert.Equal(t, []string{"tag1", "tag2"}, res.Tags)
	assert.True(t, res.SourceIntegrityResult.IsValid())

	// Cache hit, but SourceIntegrity removed, will be recreated without SourceIntegrityResult
	res, err = service.GetRevisionMetadata(t.Context(), &apiclient.RepoServerRevisionMetadataRequest{
		Repo:            &v1alpha1.Repository{},
		Revision:        "c0b400fc458875d925171398f9ba9eabd5529923",
		SourceIntegrity: nil,
		CheckSignature:  false, // nolint:staticcheck
	})
	require.NoError(t, err)
	assert.Nil(t, res.SourceIntegrityResult)

	// Cache miss - signature info should not be in result
	res, err = service.GetRevisionMetadata(t.Context(), &apiclient.RepoServerRevisionMetadataRequest{
		Repo:            &v1alpha1.Repository{},
		Revision:        "da52afd3b2df1ec49470603d8bbb46954dab1091",
		SourceIntegrity: nil,
		CheckSignature:  false, // nolint:staticcheck
	})
	require.NoError(t, err)
	assert.Nil(t, res.SourceIntegrityResult)
	assert.Empty(t, res.SignatureInfo) // nolint:staticcheck

	// Cache miss on the previous entry that did not have signature info - recreated
	res, err = service.GetRevisionMetadata(t.Context(), &apiclient.RepoServerRevisionMetadataRequest{
		Repo:            &v1alpha1.Repository{},
		Revision:        "da52afd3b2df1ec49470603d8bbb46954dab1091",
		SourceIntegrity: sourceIntegrityReqStrict,
		CheckSignature:  true, // nolint:staticcheck
	})
	require.NoError(t, err)
	require.NotNil(t, res.SourceIntegrityResult)
	assert.True(t, res.SourceIntegrityResult.IsValid())
	assert.NotEmpty(t, res.SignatureInfo) // nolint:staticcheck
}

func TestGetSignatureVerificationResult(t *testing.T) {
	// Commit with signature and verification requested
	{
		service, gitClient, _ := newServiceWithMocks(t, "../../manifests/base")
		gitClient.EXPECT().LsSignatures(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(LsSignaturesMockOk)

		src := v1alpha1.ApplicationSource{Path: "."}
		q := apiclient.ManifestRequest{
			Repo:               &v1alpha1.Repository{},
			ApplicationSource:  &src,
			SourceIntegrity:    sourceIntegrityReqStrict,
			VerifySignature:    true, // nolint:staticcheck
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		}

		res, err := service.GenerateManifest(t.Context(), &q)
		require.NoError(t, err)
		assert.True(t, res.SourceIntegrityResult.IsValid())
		require.NoError(t, res.SourceIntegrityResult.AsError())
	}
	// Commit with signature and verification not requested
	{
		service, gitClient, _ := newServiceWithMocks(t, "../../manifests/base")
		gitClient.EXPECT().LsSignatures(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(LsSignaturesMockOk)

		src := v1alpha1.ApplicationSource{Path: "."}
		q := apiclient.ManifestRequest{
			Repo:               &v1alpha1.Repository{},
			ApplicationSource:  &src,
			SourceIntegrity:    nil,
			VerifySignature:    false, // nolint:staticcheck
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		}

		res, err := service.GenerateManifest(t.Context(), &q)
		require.NoError(t, err)
		assert.Nil(t, res.SourceIntegrityResult)
		gitClient.AssertNotCalled(t, "LsSignatures", mock.Anything, mock.Anything, mock.Anything)
	}
	// Commit without signature and verification requested
	{
		service, gitClient, _ := newServiceWithMocks(t, "../../manifests/base")
		gitClient.EXPECT().LsSignatures(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(LsSignaturesMockGitError)

		src := v1alpha1.ApplicationSource{Path: "."}
		q := apiclient.ManifestRequest{
			Repo:               &v1alpha1.Repository{},
			ApplicationSource:  &src,
			SourceIntegrity:    sourceIntegrityReqStrict,
			VerifySignature:    true, // nolint:staticcheck
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		}

		res, err := service.GenerateManifest(t.Context(), &q)
		require.NoError(t, err)
		assert.Equal(t, sourceIntegrityResultGitError, res.SourceIntegrityResult)
		require.Error(t, res.SourceIntegrityResult.AsError())
	}
	// Commit without signature and verification not requested
	{
		service, gitClient, _ := newServiceWithMocks(t, "../../manifests/base")

		src := v1alpha1.ApplicationSource{Path: "."}
		q := apiclient.ManifestRequest{
			Repo:               &v1alpha1.Repository{},
			ApplicationSource:  &src,
			SourceIntegrity:    nil,
			VerifySignature:    false, // nolint:staticcheck
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		}

		res, err := service.GenerateManifest(t.Context(), &q)
		require.NoError(t, err)
		assert.Nil(t, res.SourceIntegrityResult)
		gitClient.AssertNotCalled(t, "LsSignatures", mock.Anything, mock.Anything, mock.Anything)
	}
}

func Test_newEnv(t *testing.T) {
	assert.Equal(t, &v1alpha1.Env{
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_NAME", Value: "my-app-name"},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_NAMESPACE", Value: "my-namespace"},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_PROJECT_NAME", Value: "my-project-name"},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_REVISION", Value: "my-revision"},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_REVISION_SHORT", Value: "my-revi"},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_REVISION_SHORT_8", Value: "my-revis"},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_SOURCE_REPO_URL", Value: "https://github.com/my-org/my-repo"},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_SOURCE_PATH", Value: "my-path"},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_SOURCE_TARGET_REVISION", Value: "my-target-revision"},
	}, newEnv(&apiclient.ManifestRequest{
		AppName:     "my-app-name",
		Namespace:   "my-namespace",
		ProjectName: "my-project-name",
		Repo:        &v1alpha1.Repository{Repo: "https://github.com/my-org/my-repo"},
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path:           "my-path",
			TargetRevision: "my-target-revision",
		},
	}, "my-revision"))
}

func TestService_newHelmClientResolveRevision(t *testing.T) {
	service := newService(t, ".")

	t.Run("EmptyRevision", func(t *testing.T) {
		_, _, err := service.newHelmClientResolveRevision(t.Context(), &v1alpha1.Repository{}, "", "my-chart", true)
		assert.EqualError(t, err, "invalid revision: failed to determine semver constraint: improper constraint: ")
	})
	t.Run("InvalidRevision", func(t *testing.T) {
		_, _, err := service.newHelmClientResolveRevision(t.Context(), &v1alpha1.Repository{}, "???", "my-chart", true)
		assert.EqualError(t, err, "invalid revision: failed to determine semver constraint: improper constraint: ???")
	})
}

func TestGetAppDetailsWithAppParameterFile(t *testing.T) {
	t.Run("No app name set and app specific file exists", func(t *testing.T) {
		service := newService(t, ".")
		runWithTempTestdata(t, "multi", func(t *testing.T, path string) {
			t.Helper()
			details, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
				Repo: &v1alpha1.Repository{},
				Source: &v1alpha1.ApplicationSource{
					Path: path,
				},
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"quay.io/argoprojlabs/argocd-e2e-container:0.2"}, details.Kustomize.Images)
		})
	})
	t.Run("No app specific override", func(t *testing.T) {
		service := newService(t, ".")
		runWithTempTestdata(t, "single-global", func(t *testing.T, path string) {
			t.Helper()
			details, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
				Repo: &v1alpha1.Repository{},
				Source: &v1alpha1.ApplicationSource{
					Path: path,
				},
				AppName: "testapp",
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"quay.io/argoprojlabs/argocd-e2e-container:0.2"}, details.Kustomize.Images)
		})
	})
	t.Run("Only app specific override", func(t *testing.T) {
		service := newService(t, ".")
		runWithTempTestdata(t, "single-app-only", func(t *testing.T, path string) {
			t.Helper()
			details, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
				Repo: &v1alpha1.Repository{},
				Source: &v1alpha1.ApplicationSource{
					Path: path,
				},
				AppName: "testapp",
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"quay.io/argoprojlabs/argocd-e2e-container:0.3"}, details.Kustomize.Images)
		})
	})
	t.Run("App specific override", func(t *testing.T) {
		service := newService(t, ".")
		runWithTempTestdata(t, "multi", func(t *testing.T, path string) {
			t.Helper()
			details, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
				Repo: &v1alpha1.Repository{},
				Source: &v1alpha1.ApplicationSource{
					Path: path,
				},
				AppName: "testapp",
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"quay.io/argoprojlabs/argocd-e2e-container:0.3"}, details.Kustomize.Images)
		})
	})
	t.Run("App specific overrides containing non-mergeable field", func(t *testing.T) {
		service := newService(t, ".")
		runWithTempTestdata(t, "multi", func(t *testing.T, path string) {
			t.Helper()
			details, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
				Repo: &v1alpha1.Repository{},
				Source: &v1alpha1.ApplicationSource{
					Path: path,
				},
				AppName: "unmergeable",
			})
			require.NoError(t, err)
			assert.Equal(t, []string{"quay.io/argoprojlabs/argocd-e2e-container:0.3"}, details.Kustomize.Images)
		})
	})
	t.Run("Broken app-specific overrides", func(t *testing.T) {
		service := newService(t, ".")
		runWithTempTestdata(t, "multi", func(t *testing.T, path string) {
			t.Helper()
			_, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
				Repo: &v1alpha1.Repository{},
				Source: &v1alpha1.ApplicationSource{
					Path: path,
				},
				AppName: "broken",
			})
			require.Error(t, err)
		})
	})
}

// There are unit test that will use kustomize set and by that modify the
// kustomization.yaml. For proper testing, we need to copy the testdata to a
// temporary path, run the tests, and then throw the copy away again.
func mkTempParameters(ctx context.Context, source string) string {
	tempDir, err := os.MkdirTemp("./testdata", "app-parameters")
	if err != nil {
		panic(err)
	}
	cmd := exec.CommandContext(ctx, "cp", "-R", source, tempDir)
	err = cmd.Run()
	if err != nil {
		os.RemoveAll(tempDir)
		panic(err)
	}
	return tempDir
}

// Simple wrapper run a test with a temporary copy of the testdata, because
// the test would modify the data when run.
func runWithTempTestdata(t *testing.T, path string, runner func(t *testing.T, path string)) {
	t.Helper()
	tempDir := mkTempParameters(t.Context(), "./testdata/app-parameters")
	runner(t, filepath.Join(tempDir, "app-parameters", path))
	os.RemoveAll(tempDir)
}

func TestGenerateManifestsWithAppParameterFile(t *testing.T) {
	t.Run("Single global override", func(t *testing.T) {
		runWithTempTestdata(t, "single-global", func(t *testing.T, path string) {
			t.Helper()
			service := newService(t, ".")
			manifests, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
				Repo: &v1alpha1.Repository{},
				ApplicationSource: &v1alpha1.ApplicationSource{
					Path: path,
				},
				ProjectName:        "something",
				ProjectSourceRepos: []string{"*"},
			})
			require.NoError(t, err)
			resourceByKindName := make(map[string]*unstructured.Unstructured)
			for _, manifest := range manifests.Manifests {
				var un unstructured.Unstructured
				err := yaml.Unmarshal([]byte(manifest), &un)
				require.NoError(t, err)
				resourceByKindName[fmt.Sprintf("%s/%s", un.GetKind(), un.GetName())] = &un
			}
			deployment, ok := resourceByKindName["Deployment/guestbook-ui"]
			require.True(t, ok)
			containers, ok, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
			require.True(t, ok)
			image, ok, _ := unstructured.NestedString(containers[0].(map[string]any), "image")
			require.True(t, ok)
			assert.Equal(t, "quay.io/argoprojlabs/argocd-e2e-container:0.2", image)
		})
	})

	t.Run("Single global override Helm", func(t *testing.T) {
		runWithTempTestdata(t, "single-global-helm", func(t *testing.T, path string) {
			t.Helper()
			service := newService(t, ".")
			manifests, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
				Repo: &v1alpha1.Repository{},
				ApplicationSource: &v1alpha1.ApplicationSource{
					Path: path,
				},
				ProjectName:        "something",
				ProjectSourceRepos: []string{"*"},
			})
			require.NoError(t, err)
			resourceByKindName := make(map[string]*unstructured.Unstructured)
			for _, manifest := range manifests.Manifests {
				var un unstructured.Unstructured
				err := yaml.Unmarshal([]byte(manifest), &un)
				require.NoError(t, err)
				resourceByKindName[fmt.Sprintf("%s/%s", un.GetKind(), un.GetName())] = &un
			}
			deployment, ok := resourceByKindName["Deployment/guestbook-ui"]
			require.True(t, ok)
			containers, ok, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
			require.True(t, ok)
			image, ok, _ := unstructured.NestedString(containers[0].(map[string]any), "image")
			require.True(t, ok)
			assert.Equal(t, "quay.io/argoprojlabs/argocd-e2e-container:0.2", image)
		})
	})

	t.Run("Application specific override", func(t *testing.T) {
		service := newService(t, ".")
		runWithTempTestdata(t, "single-app-only", func(t *testing.T, path string) {
			t.Helper()
			manifests, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
				Repo: &v1alpha1.Repository{},
				ApplicationSource: &v1alpha1.ApplicationSource{
					Path: path,
				},
				AppName:            "testapp",
				ProjectName:        "something",
				ProjectSourceRepos: []string{"*"},
			})
			require.NoError(t, err)
			resourceByKindName := make(map[string]*unstructured.Unstructured)
			for _, manifest := range manifests.Manifests {
				var un unstructured.Unstructured
				err := yaml.Unmarshal([]byte(manifest), &un)
				require.NoError(t, err)
				resourceByKindName[fmt.Sprintf("%s/%s", un.GetKind(), un.GetName())] = &un
			}
			deployment, ok := resourceByKindName["Deployment/guestbook-ui"]
			require.True(t, ok)
			containers, ok, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
			require.True(t, ok)
			image, ok, _ := unstructured.NestedString(containers[0].(map[string]any), "image")
			require.True(t, ok)
			assert.Equal(t, "quay.io/argoprojlabs/argocd-e2e-container:0.3", image)
		})
	})

	t.Run("Multi-source with source as ref only does not generate manifests", func(t *testing.T) {
		service := newService(t, ".")
		runWithTempTestdata(t, "single-app-only", func(t *testing.T, _ string) {
			t.Helper()
			manifests, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
				Repo: &v1alpha1.Repository{},
				ApplicationSource: &v1alpha1.ApplicationSource{
					Path:  "",
					Chart: "",
					Ref:   "test",
				},
				AppName:            "testapp-multi-ref-only",
				ProjectName:        "something",
				ProjectSourceRepos: []string{"*"},
				HasMultipleSources: true,
			})
			require.NoError(t, err)
			assert.Empty(t, manifests.Manifests)
			assert.NotEmpty(t, manifests.Revision)
		})
	})

	t.Run("Application specific override for other app", func(t *testing.T) {
		service := newService(t, ".")
		runWithTempTestdata(t, "single-app-only", func(t *testing.T, path string) {
			t.Helper()
			manifests, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
				Repo: &v1alpha1.Repository{},
				ApplicationSource: &v1alpha1.ApplicationSource{
					Path: path,
				},
				AppName:            "testapp2",
				ProjectName:        "something",
				ProjectSourceRepos: []string{"*"},
			})
			require.NoError(t, err)
			resourceByKindName := make(map[string]*unstructured.Unstructured)
			for _, manifest := range manifests.Manifests {
				var un unstructured.Unstructured
				err := yaml.Unmarshal([]byte(manifest), &un)
				require.NoError(t, err)
				resourceByKindName[fmt.Sprintf("%s/%s", un.GetKind(), un.GetName())] = &un
			}
			deployment, ok := resourceByKindName["Deployment/guestbook-ui"]
			require.True(t, ok)
			containers, ok, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "containers")
			require.True(t, ok)
			image, ok, _ := unstructured.NestedString(containers[0].(map[string]any), "image")
			require.True(t, ok)
			assert.Equal(t, "quay.io/argoprojlabs/argocd-e2e-container:0.1", image)
		})
	})

	t.Run("Override info does not appear in cache key", func(t *testing.T) {
		service := newService(t, ".")
		runWithTempTestdata(t, "single-global", func(t *testing.T, path string) {
			t.Helper()
			source := &v1alpha1.ApplicationSource{
				Path: path,
			}
			sourceCopy := source.DeepCopy() // make a copy in case GenerateManifest mutates it.
			_, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
				Repo:               &v1alpha1.Repository{},
				ApplicationSource:  sourceCopy,
				AppName:            "test",
				ProjectName:        "something",
				ProjectSourceRepos: []string{"*"},
			})
			require.NoError(t, err)
			res := &cache.CachedManifestResponse{}
			// Try to pull from the cache with a `source` that does not include any overrides. Overrides should not be
			// part of the cache key, because you can't get the overrides without a repo operation. And avoiding repo
			// operations is the point of the cache.
			q := apiclient.ManifestRequest{
				AppName:    "test",
				RefSources: v1alpha1.RefTargetRevisionMapping{},
			}
			key := cache.NewManifestKey(mock.Anything, source, q.GetRefSources(), q.GetNamespace(), q.GetTrackingMethod(),
				q.GetAppLabelKey(), q.GetAppName(), q.GetInstallationID(), q.GetSourceIntegrity(), &q, nil,
			)
			err = service.cache.GetManifests(key, res)
			require.NoError(t, err)
		})
	})
}

func TestGenerateManifestWithAnnotatedAndRegularGitTagHashes(t *testing.T) {
	regularGitTagHash := "632039659e542ed7de0c170a4fcc1c571b288fc0"
	annotatedGitTaghash := "95249be61b028d566c29d47b19e65c5603388a41"
	invalidGitTaghash := "invalid-tag"
	actualCommitSHA := "632039659e542ed7de0c170a4fcc1c571b288fc0"

	tests := []struct {
		name            string
		ctx             context.Context
		manifestRequest *apiclient.ManifestRequest
		wantError       bool
		service         *Service
	}{
		{
			name: "Case: Git tag hash matches latest commit SHA (regular tag)",
			ctx:  t.Context(),
			manifestRequest: &apiclient.ManifestRequest{
				Repo: &v1alpha1.Repository{},
				ApplicationSource: &v1alpha1.ApplicationSource{
					TargetRevision: regularGitTagHash,
				},
				NoCache:            true,
				ProjectName:        "something",
				ProjectSourceRepos: []string{"*"},
			},
			wantError: false,
			service:   newServiceWithCommitSHA(t, ".", regularGitTagHash),
		},

		{
			name: "Case: Git tag hash does not match latest commit SHA (annotated tag)",
			ctx:  t.Context(),
			manifestRequest: &apiclient.ManifestRequest{
				Repo: &v1alpha1.Repository{},
				ApplicationSource: &v1alpha1.ApplicationSource{
					TargetRevision: annotatedGitTaghash,
				},
				NoCache:            true,
				ProjectName:        "something",
				ProjectSourceRepos: []string{"*"},
			},
			wantError: false,
			service:   newServiceWithCommitSHA(t, ".", annotatedGitTaghash),
		},

		{
			name: "Case: Git tag hash is invalid",
			ctx:  t.Context(),
			manifestRequest: &apiclient.ManifestRequest{
				Repo: &v1alpha1.Repository{},
				ApplicationSource: &v1alpha1.ApplicationSource{
					TargetRevision: invalidGitTaghash,
				},
				NoCache:            true,
				ProjectName:        "something",
				ProjectSourceRepos: []string{"*"},
			},
			wantError: true,
			service:   newServiceWithCommitSHA(t, ".", invalidGitTaghash),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manifestResponse, err := tt.service.GenerateManifest(tt.ctx, tt.manifestRequest)
			if !tt.wantError {
				require.NoError(t, err)
				assert.Equal(t, manifestResponse.Revision, actualCommitSHA)
			} else {
				assert.Errorf(t, err, "expected an error but did not throw one")
			}
		})
	}
}

func TestGenerateManifestWithAnnotatedTagsAndMultiSourceApp(t *testing.T) {
	annotatedGitTaghash := "95249be61b028d566c29d47b19e65c5603388a41"

	service := newServiceWithCommitSHA(t, ".", annotatedGitTaghash)

	refSources := map[string]*v1alpha1.RefTarget{}

	refSources["$global"] = &v1alpha1.RefTarget{
		TargetRevision: annotatedGitTaghash,
	}

	refSources["$default"] = &v1alpha1.RefTarget{
		TargetRevision: annotatedGitTaghash,
	}

	manifestRequest := &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{},
		ApplicationSource: &v1alpha1.ApplicationSource{
			TargetRevision: annotatedGitTaghash,
			Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"$global/values.yaml", "$default/secrets.yaml"},
			},
		},
		HasMultipleSources: true,
		NoCache:            true,
		RefSources:         refSources,
	}

	response, err := service.GenerateManifest(t.Context(), manifestRequest)
	require.NoError(t, err)
	assert.Equalf(t, response.Revision, annotatedGitTaghash, "returned SHA %s is different from expected annotated tag %s", response.Revision, annotatedGitTaghash)
}

func TestGenerateMultiSourceHelmWithFileParameter(t *testing.T) {
	expectedFileContent, err := os.ReadFile("../../util/helm/testdata/external/external-secret.txt")
	require.NoError(t, err)

	service := newService(t, "../../util/helm/testdata")

	testCases := []struct {
		name            string
		refSources      map[string]*v1alpha1.RefTarget
		expectedContent string
		expectedErr     bool
	}{{
		name: "Successfully resolve multi-source ref for helm set-file",
		refSources: map[string]*v1alpha1.RefTarget{
			"$global": {
				TargetRevision: "HEAD",
			},
		},
		expectedContent: string(expectedFileContent),
		expectedErr:     false,
	}, {
		name:            "Failed to resolve multi-source ref for helm set-file",
		refSources:      map[string]*v1alpha1.RefTarget{},
		expectedContent: "DOES-NOT-EXIST",
		expectedErr:     true,
	}}

	for i := range testCases {
		tc := testCases[i]
		t.Run(tc.name, func(t *testing.T) {
			manifestRequest := &apiclient.ManifestRequest{
				Repo: &v1alpha1.Repository{},
				ApplicationSource: &v1alpha1.ApplicationSource{
					Ref:            "$global",
					Path:           "./redis",
					TargetRevision: "HEAD",
					Helm: &v1alpha1.ApplicationSourceHelm{
						ValueFiles: []string{"$global/redis/values-production.yaml"},
						FileParameters: []v1alpha1.HelmFileParameter{{
							Name: "passwordContent",
							Path: "$global/external/external-secret.txt",
						}},
					},
				},
				HasMultipleSources: true,
				NoCache:            true,
				RefSources:         tc.refSources,
			}

			res, err := service.GenerateManifest(t.Context(), manifestRequest)

			if !tc.expectedErr {
				require.NoError(t, err)

				// Check that any of the manifests contains the secret
				idx := slices.IndexFunc(res.Manifests, func(content string) bool {
					return strings.Contains(content, tc.expectedContent)
				})
				assert.GreaterOrEqual(t, idx, 0, "No manifest contains the value set with the helm fileParameters")
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func TestFindResources(t *testing.T) {
	testCases := []struct {
		name          string
		include       string
		exclude       string
		expectedNames []string
	}{{
		name:          "Include One Match",
		include:       "subdir/deploymentSub.yaml",
		expectedNames: []string{"nginx-deployment-sub"},
	}, {
		name:          "Include Everything",
		include:       "*.yaml",
		expectedNames: []string{"nginx-deployment", "nginx-deployment-sub"},
	}, {
		name:          "Include Subdirectory",
		include:       "**/*.yaml",
		expectedNames: []string{"nginx-deployment-sub"},
	}, {
		name:          "Include No Matches",
		include:       "nothing.yaml",
		expectedNames: []string{},
	}, {
		name:          "Exclude - One Match",
		exclude:       "subdir/deploymentSub.yaml",
		expectedNames: []string{"nginx-deployment"},
	}, {
		name:          "Exclude - Everything",
		exclude:       "*.yaml",
		expectedNames: []string{},
	}}
	for i := range testCases {
		tc := testCases[i]
		t.Run(tc.name, func(t *testing.T) {
			objs, err := findManifests(&log.Entry{}, "testdata/app-include-exclude", ".", nil, v1alpha1.ApplicationSourceDirectory{
				Recurse: true,
				Include: tc.include,
				Exclude: tc.exclude,
			}, map[string]bool{}, resource.MustParse("0"))
			require.NoError(t, err)
			var names []string
			for i := range objs {
				names = append(names, objs[i].GetName())
			}
			assert.ElementsMatch(t, tc.expectedNames, names)
		})
	}
}

func TestFindManifests_Exclude(t *testing.T) {
	objs, err := findManifests(&log.Entry{}, "testdata/app-include-exclude", ".", nil, v1alpha1.ApplicationSourceDirectory{
		Recurse: true,
		Exclude: "subdir/deploymentSub.yaml",
	}, map[string]bool{}, resource.MustParse("0"))

	require.NoError(t, err)
	require.Len(t, objs, 1)

	assert.Equal(t, "nginx-deployment", objs[0].GetName())
}

func TestFindManifests_Exclude_NothingMatches(t *testing.T) {
	objs, err := findManifests(&log.Entry{}, "testdata/app-include-exclude", ".", nil, v1alpha1.ApplicationSourceDirectory{
		Recurse: true,
		Exclude: "nothing.yaml",
	}, map[string]bool{}, resource.MustParse("0"))

	require.NoError(t, err)
	require.Len(t, objs, 2)

	assert.ElementsMatch(t,
		[]string{"nginx-deployment", "nginx-deployment-sub"}, []string{objs[0].GetName(), objs[1].GetName()})
}

func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp(".", "")
	require.NoError(t, err)
	t.Cleanup(func() {
		err = os.RemoveAll(dir)
		if err != nil {
			panic(err)
		}
	})
	absDir, err := filepath.Abs(dir)
	require.NoError(t, err)
	return absDir
}

func walkFor(t *testing.T, root string, testPath string, run func(info fs.FileInfo)) {
	t.Helper()
	hitExpectedPath := false
	err := filepath.Walk(root, func(path string, info fs.FileInfo, err error) error {
		if path == testPath {
			require.NoError(t, err)
			hitExpectedPath = true
			run(info)
		}
		return nil
	})
	require.NoError(t, err)
	assert.True(t, hitExpectedPath, "did not hit expected path when walking directory")
}

func Test_getPotentiallyValidManifestFile(t *testing.T) {
	// These tests use filepath.Walk instead of os.Stat to get file info, because FileInfo from os.Stat does not return
	// true for IsSymlink like os.Walk does.

	// These tests do not use t.TempDir() because those directories can contain symlinks which cause test to fail
	// InBound checks.

	t.Run("non-JSON/YAML is skipped with an empty ignore message", func(t *testing.T) {
		appDir := tempDir(t)
		filePath := filepath.Join(appDir, "not-json-or-yaml")
		file, err := os.OpenFile(filePath, os.O_RDONLY|os.O_CREATE, 0o644)
		require.NoError(t, err)
		err = file.Close()
		require.NoError(t, err)

		walkFor(t, appDir, filePath, func(info fs.FileInfo) {
			realFileInfo, ignoreMessage, err := getPotentiallyValidManifestFile(filePath, info, appDir, appDir, "", "", false)
			assert.Nil(t, realFileInfo)
			assert.Empty(t, ignoreMessage)
			require.NoError(t, err)
		})
	})

	t.Run("circular link should throw an error", func(t *testing.T) {
		appDir := tempDir(t)

		aPath := filepath.Join(appDir, "a.json")
		bPath := filepath.Join(appDir, "b.json")
		err := os.Symlink(bPath, aPath)
		require.NoError(t, err)
		err = os.Symlink(aPath, bPath)
		require.NoError(t, err)

		walkFor(t, appDir, aPath, func(info fs.FileInfo) {
			realFileInfo, ignoreMessage, err := getPotentiallyValidManifestFile(aPath, info, appDir, appDir, "", "", false)
			assert.Nil(t, realFileInfo)
			assert.Empty(t, ignoreMessage)
			assert.ErrorContains(t, err, "too many links")
		})
	})

	t.Run("symlink with missing destination should throw an error", func(t *testing.T) {
		appDir := tempDir(t)

		aPath := filepath.Join(appDir, "a.json")
		bPath := filepath.Join(appDir, "b.json")
		err := os.Symlink(bPath, aPath)
		require.NoError(t, err)

		walkFor(t, appDir, aPath, func(info fs.FileInfo) {
			realFileInfo, ignoreMessage, err := getPotentiallyValidManifestFile(aPath, info, appDir, appDir, "", "", false)
			assert.Nil(t, realFileInfo)
			assert.NotEmpty(t, ignoreMessage)
			require.NoError(t, err)
		})
	})

	t.Run("out-of-bounds symlink should throw an error", func(t *testing.T) {
		appDir := tempDir(t)

		linkPath := filepath.Join(appDir, "a.json")
		err := os.Symlink("..", linkPath)
		require.NoError(t, err)

		walkFor(t, appDir, linkPath, func(info fs.FileInfo) {
			realFileInfo, ignoreMessage, err := getPotentiallyValidManifestFile(linkPath, info, appDir, appDir, "", "", false)
			assert.Nil(t, realFileInfo)
			assert.Empty(t, ignoreMessage)
			assert.ErrorContains(t, err, "illegal filepath in symlink")
		})
	})

	t.Run("symlink to a non-regular file should be skipped with warning", func(t *testing.T) {
		appDir := tempDir(t)

		dirPath := filepath.Join(appDir, "test.dir")
		err := os.MkdirAll(dirPath, 0o644)
		require.NoError(t, err)
		linkPath := filepath.Join(appDir, "test.json")
		err = os.Symlink(dirPath, linkPath)
		require.NoError(t, err)

		walkFor(t, appDir, linkPath, func(info fs.FileInfo) {
			realFileInfo, ignoreMessage, err := getPotentiallyValidManifestFile(linkPath, info, appDir, appDir, "", "", false)
			assert.Nil(t, realFileInfo)
			assert.Contains(t, ignoreMessage, "non-regular file")
			require.NoError(t, err)
		})
	})

	t.Run("non-included file should be skipped with no message", func(t *testing.T) {
		appDir := tempDir(t)

		filePath := filepath.Join(appDir, "not-included.yaml")
		file, err := os.OpenFile(filePath, os.O_RDONLY|os.O_CREATE, 0o644)
		require.NoError(t, err)
		err = file.Close()
		require.NoError(t, err)

		walkFor(t, appDir, filePath, func(info fs.FileInfo) {
			realFileInfo, ignoreMessage, err := getPotentiallyValidManifestFile(filePath, info, appDir, appDir, "*.json", "", false)
			assert.Nil(t, realFileInfo)
			assert.Empty(t, ignoreMessage)
			require.NoError(t, err)
		})
	})

	t.Run("excluded file should be skipped with no message", func(t *testing.T) {
		appDir := tempDir(t)

		filePath := filepath.Join(appDir, "excluded.json")
		file, err := os.OpenFile(filePath, os.O_RDONLY|os.O_CREATE, 0o644)
		require.NoError(t, err)
		err = file.Close()
		require.NoError(t, err)

		walkFor(t, appDir, filePath, func(info fs.FileInfo) {
			realFileInfo, ignoreMessage, err := getPotentiallyValidManifestFile(filePath, info, appDir, appDir, "", "excluded.*", false)
			assert.Nil(t, realFileInfo)
			assert.Empty(t, ignoreMessage)
			require.NoError(t, err)
		})
	})

	t.Run("symlink to a regular file is potentially valid", func(t *testing.T) {
		appDir := tempDir(t)

		filePath := filepath.Join(appDir, "regular-file")
		file, err := os.OpenFile(filePath, os.O_RDONLY|os.O_CREATE, 0o644)
		require.NoError(t, err)
		err = file.Close()
		require.NoError(t, err)

		linkPath := filepath.Join(appDir, "link.json")
		err = os.Symlink(filePath, linkPath)
		require.NoError(t, err)

		walkFor(t, appDir, linkPath, func(info fs.FileInfo) {
			realFileInfo, ignoreMessage, err := getPotentiallyValidManifestFile(linkPath, info, appDir, appDir, "", "", false)
			assert.NotNil(t, realFileInfo)
			assert.Empty(t, ignoreMessage)
			require.NoError(t, err)
		})
	})

	t.Run("a regular file is potentially valid", func(t *testing.T) {
		appDir := tempDir(t)

		filePath := filepath.Join(appDir, "regular-file.json")
		file, err := os.OpenFile(filePath, os.O_RDONLY|os.O_CREATE, 0o644)
		require.NoError(t, err)
		err = file.Close()
		require.NoError(t, err)

		walkFor(t, appDir, filePath, func(info fs.FileInfo) {
			realFileInfo, ignoreMessage, err := getPotentiallyValidManifestFile(filePath, info, appDir, appDir, "", "", false)
			assert.NotNil(t, realFileInfo)
			assert.Empty(t, ignoreMessage)
			require.NoError(t, err)
		})
	})

	t.Run("realFileInfo is for the destination rather than the symlink", func(t *testing.T) {
		appDir := tempDir(t)

		filePath := filepath.Join(appDir, "regular-file")
		file, err := os.OpenFile(filePath, os.O_RDONLY|os.O_CREATE, 0o644)
		require.NoError(t, err)
		err = file.Close()
		require.NoError(t, err)

		linkPath := filepath.Join(appDir, "link.json")
		err = os.Symlink(filePath, linkPath)
		require.NoError(t, err)

		walkFor(t, appDir, linkPath, func(info fs.FileInfo) {
			realFileInfo, ignoreMessage, err := getPotentiallyValidManifestFile(linkPath, info, appDir, appDir, "", "", false)
			assert.NotNil(t, realFileInfo)
			assert.Equal(t, filepath.Base(filePath), realFileInfo.Name())
			assert.Empty(t, ignoreMessage)
			require.NoError(t, err)
		})
	})
}

func Test_getPotentiallyValidManifests(t *testing.T) {
	// Tests which return no manifests and an error check to make sure the directory exists before running. A missing
	// directory would produce those same results.

	logCtx := log.WithField("test", "test")

	t.Run("unreadable file throws error", func(t *testing.T) {
		appDir := t.TempDir()
		unreadablePath := filepath.Join(appDir, "unreadable.json")
		err := os.WriteFile(unreadablePath, []byte{}, 0o666)
		require.NoError(t, err)
		err = os.Chmod(appDir, 0o000)
		require.NoError(t, err)

		manifests, err := getPotentiallyValidManifests(logCtx, appDir, appDir, false, false, "", "", resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.Error(t, err)

		// allow cleanup
		err = os.Chmod(appDir, 0o777)
		if err != nil {
			panic(err)
		}
	})

	t.Run("no recursion when recursion is disabled", func(t *testing.T) {
		manifests, err := getPotentiallyValidManifests(logCtx, "./testdata/recurse", "./testdata/recurse", false, false, "", "", resource.MustParse("0"))
		assert.Len(t, manifests, 1)
		require.NoError(t, err)
	})

	t.Run("recursion when recursion is enabled", func(t *testing.T) {
		manifests, err := getPotentiallyValidManifests(logCtx, "./testdata/recurse", "./testdata/recurse", true, false, "", "", resource.MustParse("0"))
		assert.Len(t, manifests, 2)
		require.NoError(t, err)
	})

	t.Run("non-JSON/YAML is skipped", func(t *testing.T) {
		manifests, err := getPotentiallyValidManifests(logCtx, "./testdata/non-manifest-file", "./testdata/non-manifest-file", false, false, "", "", resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.NoError(t, err)
	})

	t.Run("circular link should throw an error", func(t *testing.T) {
		const testDir = "./testdata/circular-link"
		require.DirExists(t, testDir)
		t.Cleanup(func() {
			os.Remove(path.Join(testDir, "a.json"))
			os.Remove(path.Join(testDir, "b.json"))
		})
		t.Chdir(testDir)
		require.NoError(t, fileutil.CreateSymlink(t, "a.json", "b.json"))
		require.NoError(t, fileutil.CreateSymlink(t, "b.json", "a.json"))
		manifests, err := getPotentiallyValidManifests(logCtx, "./testdata/circular-link", "./testdata/circular-link", false, false, "", "", resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.Error(t, err)
	})

	t.Run("out-of-bounds symlink should throw an error", func(t *testing.T) {
		require.DirExists(t, "./testdata/out-of-bounds-link")
		manifests, err := getPotentiallyValidManifests(logCtx, "./testdata/out-of-bounds-link", "./testdata/out-of-bounds-link", false, false, "", "", resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.Error(t, err)
	})

	t.Run("symlink to a regular file works", func(t *testing.T) {
		repoRoot, err := filepath.Abs("./testdata/in-bounds-link")
		require.NoError(t, err)
		appPath, err := filepath.Abs("./testdata/in-bounds-link/app")
		require.NoError(t, err)
		manifests, err := getPotentiallyValidManifests(logCtx, appPath, repoRoot, false, false, "", "", resource.MustParse("0"))
		assert.Len(t, manifests, 1)
		require.NoError(t, err)
	})

	t.Run("symlink to nowhere should be ignored", func(t *testing.T) {
		manifests, err := getPotentiallyValidManifests(logCtx, "./testdata/link-to-nowhere", "./testdata/link-to-nowhere", false, false, "", "", resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.NoError(t, err)
	})

	t.Run("link to over-sized manifest fails", func(t *testing.T) {
		repoRoot, err := filepath.Abs("./testdata/in-bounds-link")
		require.NoError(t, err)
		appPath, err := filepath.Abs("./testdata/in-bounds-link/app")
		require.NoError(t, err)
		// The file is 35 bytes.
		manifests, err := getPotentiallyValidManifests(logCtx, appPath, repoRoot, false, false, "", "", resource.MustParse("34"))
		assert.Empty(t, manifests)
		assert.ErrorIs(t, err, ErrExceededMaxCombinedManifestFileSize)
	})

	t.Run("group of files should be limited at precisely the sum of their size", func(t *testing.T) {
		// There is a total of 10 files, ech file being 10 bytes.
		manifests, err := getPotentiallyValidManifests(logCtx, "./testdata/several-files", "./testdata/several-files", false, false, "", "", resource.MustParse("365"))
		assert.Len(t, manifests, 10)
		require.NoError(t, err)

		manifests, err = getPotentiallyValidManifests(logCtx, "./testdata/several-files", "./testdata/several-files", false, false, "", "", resource.MustParse("100"))
		assert.Empty(t, manifests)
		assert.ErrorIs(t, err, ErrExceededMaxCombinedManifestFileSize)
	})
}

// Test_getPotentiallyValidManifestFile_disableExtensionFilter verifies how the file-level
// extension gate behaves as disableExtensionFilter is toggled. When false (the default), only
// standard manifest extensions are considered (unchanged behavior). When true, the built-in
// extension check is bypassed and include/exclude become the only filters.
func Test_getPotentiallyValidManifestFile_disableExtensionFilter(t *testing.T) {
	testCases := []struct {
		name                   string
		fileName               string
		include                string
		exclude                string
		disableExtensionFilter bool
		expectValid            bool
	}{
		{
			name:        "filter on: custom extension is skipped (default behavior)",
			fileName:    "secret.yaml.sealed",
			expectValid: false,
		},
		{
			name:        "filter on: standard extension is still valid",
			fileName:    "deployment.yaml",
			expectValid: true,
		},
		{
			name:                   "filter off: custom extension matched by include is valid",
			fileName:               "secret.yaml.sealed",
			include:                "{*.yaml.sealed,*.yaml}",
			disableExtensionFilter: true,
			expectValid:            true,
		},
		{
			name:                   "filter off: custom extension not matched by include is skipped",
			fileName:               "secret.yaml.sealed",
			include:                "*.yaml",
			disableExtensionFilter: true,
			expectValid:            false,
		},
		{
			name:                   "filter off: file not matched by include is skipped",
			fileName:               "README.md",
			include:                "{*.yaml.sealed,*.yaml}",
			disableExtensionFilter: true,
			expectValid:            false,
		},
		{
			name:                   "filter off: exclude still filters when include is empty",
			fileName:               "secret.yaml.sealed",
			exclude:                "*.sealed",
			disableExtensionFilter: true,
			expectValid:            false,
		},
		{
			name:                   "filter off: empty include and exclude considers any file",
			fileName:               "config.txt",
			disableExtensionFilter: true,
			expectValid:            true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			appDir := tempDir(t)
			filePath := filepath.Join(appDir, tc.fileName)
			file, err := os.OpenFile(filePath, os.O_RDONLY|os.O_CREATE, 0o644)
			require.NoError(t, err)
			require.NoError(t, file.Close())

			walkFor(t, appDir, filePath, func(info fs.FileInfo) {
				realFileInfo, ignoreMessage, err := getPotentiallyValidManifestFile(filePath, info, appDir, appDir, tc.include, tc.exclude, tc.disableExtensionFilter)
				require.NoError(t, err)
				assert.Empty(t, ignoreMessage)
				if tc.expectValid {
					assert.NotNil(t, realFileInfo)
				} else {
					assert.Nil(t, realFileInfo)
				}
			})
		})
	}
}

// Test_getPotentiallyValidManifests_disableExtensionFilter verifies directory-level behavior:
// the safe default when the filter is on, the "consider everything" behavior (plus warning) when
// the filter is disabled with no include/exclude, and that exclude alone still narrows the set.
func Test_getPotentiallyValidManifests_disableExtensionFilter(t *testing.T) {
	manifestBody := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: x\n")
	writeFiles := func(t *testing.T, names ...string) string {
		t.Helper()
		appDir := t.TempDir()
		for _, name := range names {
			require.NoError(t, os.WriteFile(filepath.Join(appDir, name), manifestBody, 0o644))
		}
		return appDir
	}

	t.Run("filter on: custom extensions are excluded, standard ones kept", func(t *testing.T) {
		appDir := writeFiles(t, "secret.yaml.sealed", "deployment.yaml")
		manifests, err := getPotentiallyValidManifests(log.WithField("test", "test"), appDir, appDir, false, false, "", "", resource.MustParse("0"))
		require.NoError(t, err)
		assert.Len(t, manifests, 1) // only deployment.yaml; the .sealed file is filtered by the extension regex
	})

	t.Run("filter off with include picks up custom extensions", func(t *testing.T) {
		appDir := writeFiles(t, "secret.yaml.sealed", "deployment.yaml", "README.md")
		manifests, err := getPotentiallyValidManifests(log.WithField("test", "test"), appDir, appDir, false, true, "{*.yaml.sealed,*.yaml}", "", resource.MustParse("0"))
		require.NoError(t, err)
		assert.Len(t, manifests, 2) // secret.yaml.sealed + deployment.yaml; README.md is not in include
	})

	t.Run("filter off with exclude only still narrows the set", func(t *testing.T) {
		appDir := writeFiles(t, "secret.yaml.sealed", "notes.md")
		manifests, err := getPotentiallyValidManifests(log.WithField("test", "test"), appDir, appDir, false, true, "", "*.md", resource.MustParse("0"))
		require.NoError(t, err)
		assert.Len(t, manifests, 1) // notes.md excluded, secret.yaml.sealed kept
	})

	t.Run("filter off with both include and exclude: exclude subtracts from include", func(t *testing.T) {
		appDir := writeFiles(t, "secret.yaml.sealed", "config.yaml.sealed", "app.yaml", "README.md")
		// include matches both *.yaml.sealed and *.yaml; exclude then removes anything matching secret.*
		manifests, err := getPotentiallyValidManifests(log.WithField("test", "test"), appDir, appDir, false, true, "{*.yaml.sealed,*.yaml}", "secret.*", resource.MustParse("0"))
		require.NoError(t, err)
		// kept: config.yaml.sealed, app.yaml. dropped: secret.yaml.sealed (excluded), README.md (not in include)
		assert.Len(t, manifests, 2)
	})

	t.Run("filter off with empty include and exclude considers every file and warns", func(t *testing.T) {
		logger, hook := logtest.NewNullLogger()
		appDir := writeFiles(t, "secret.yaml.sealed", "notes.txt", "deployment.yaml")

		manifests, err := getPotentiallyValidManifests(logger.WithField("test", "test"), appDir, appDir, false, true, "", "", resource.MustParse("0"))
		require.NoError(t, err)
		assert.Len(t, manifests, 3) // every file is a candidate

		require.Len(t, hook.Entries, 1)
		assert.Equal(t, log.WarnLevel, hook.LastEntry().Level)
		assert.Contains(t, hook.LastEntry().Message, "all files in the directory will be read")
	})
}

// Test_findManifests_disableExtensionFilter is an end-to-end check that a file with a custom
// extension is not just selected as a candidate but actually parsed into a manifest object.
func Test_findManifests_disableExtensionFilter(t *testing.T) {
	sealedSecret := []byte("apiVersion: bitnami.com/v1alpha1\nkind: SealedSecret\nmetadata:\n  name: my-secret\n")

	t.Run("custom extension is rendered when the extension filter is disabled and include matches", func(t *testing.T) {
		appDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(appDir, "my-secret.yaml.sealed"), sealedSecret, 0o644))

		objs, err := findManifests(log.WithField("test", "test"), appDir, appDir, nil, v1alpha1.ApplicationSourceDirectory{
			DisableExtensionFilter: true,
			Include:                "{*.yaml.sealed,*.yaml}",
		}, map[string]bool{}, resource.MustParse("0"))
		require.NoError(t, err)
		require.Len(t, objs, 1)
		assert.Equal(t, "SealedSecret", objs[0].GetKind())
		assert.Equal(t, "my-secret", objs[0].GetName())
	})

	t.Run("custom extension is ignored when the extension filter is on (default)", func(t *testing.T) {
		appDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(appDir, "my-secret.yaml.sealed"), sealedSecret, 0o644))

		objs, err := findManifests(log.WithField("test", "test"), appDir, appDir, nil, v1alpha1.ApplicationSourceDirectory{
			Include: "{*.yaml.sealed,*.yaml}",
		}, map[string]bool{}, resource.MustParse("0"))
		require.NoError(t, err)
		assert.Empty(t, objs) // extension regex filters it out before include is consulted
	})
}

func Test_findManifests(t *testing.T) {
	logCtx := log.WithField("test", "test")
	noRecurse := v1alpha1.ApplicationSourceDirectory{Recurse: false}

	t.Run("unreadable file throws error", func(t *testing.T) {
		appDir := t.TempDir()
		unreadablePath := filepath.Join(appDir, "unreadable.json")
		err := os.WriteFile(unreadablePath, []byte{}, 0o666)
		require.NoError(t, err)
		err = os.Chmod(appDir, 0o000)
		require.NoError(t, err)

		manifests, err := findManifests(logCtx, appDir, appDir, nil, noRecurse, nil, resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.Error(t, err)

		// allow cleanup
		err = os.Chmod(appDir, 0o777)
		if err != nil {
			panic(err)
		}
	})

	t.Run("no recursion when recursion is disabled", func(t *testing.T) {
		manifests, err := findManifests(logCtx, "./testdata/recurse", "./testdata/recurse", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Len(t, manifests, 2)
		require.NoError(t, err)
	})

	t.Run("recursion when recursion is enabled", func(t *testing.T) {
		recurse := v1alpha1.ApplicationSourceDirectory{Recurse: true}
		manifests, err := findManifests(logCtx, "./testdata/recurse", "./testdata/recurse", nil, recurse, nil, resource.MustParse("0"))
		assert.Len(t, manifests, 4)
		require.NoError(t, err)
	})

	t.Run("non-JSON/YAML is skipped", func(t *testing.T) {
		manifests, err := findManifests(logCtx, "./testdata/non-manifest-file", "./testdata/non-manifest-file", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.NoError(t, err)
	})

	t.Run("circular link should throw an error", func(t *testing.T) {
		const testDir = "./testdata/circular-link"
		require.DirExists(t, testDir)
		t.Cleanup(func() {
			os.Remove(path.Join(testDir, "a.json"))
			os.Remove(path.Join(testDir, "b.json"))
		})
		t.Chdir(testDir)
		require.NoError(t, fileutil.CreateSymlink(t, "a.json", "b.json"))
		require.NoError(t, fileutil.CreateSymlink(t, "b.json", "a.json"))
		manifests, err := findManifests(logCtx, "./testdata/circular-link", "./testdata/circular-link", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.Error(t, err)
	})

	t.Run("out-of-bounds symlink should throw an error", func(t *testing.T) {
		require.DirExists(t, "./testdata/out-of-bounds-link")
		manifests, err := findManifests(logCtx, "./testdata/out-of-bounds-link", "./testdata/out-of-bounds-link", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.Error(t, err)
	})

	t.Run("symlink to a regular file works", func(t *testing.T) {
		repoRoot, err := filepath.Abs("./testdata/in-bounds-link")
		require.NoError(t, err)
		appPath, err := filepath.Abs("./testdata/in-bounds-link/app")
		require.NoError(t, err)
		manifests, err := findManifests(logCtx, appPath, repoRoot, nil, noRecurse, nil, resource.MustParse("0"))
		assert.Len(t, manifests, 1)
		require.NoError(t, err)
	})

	t.Run("symlink to nowhere should be ignored", func(t *testing.T) {
		manifests, err := findManifests(logCtx, "./testdata/link-to-nowhere", "./testdata/link-to-nowhere", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.NoError(t, err)
	})

	t.Run("link to over-sized manifest fails", func(t *testing.T) {
		repoRoot, err := filepath.Abs("./testdata/in-bounds-link")
		require.NoError(t, err)
		appPath, err := filepath.Abs("./testdata/in-bounds-link/app")
		require.NoError(t, err)
		// The file is 35 bytes.
		manifests, err := findManifests(logCtx, appPath, repoRoot, nil, noRecurse, nil, resource.MustParse("34"))
		assert.Empty(t, manifests)
		assert.ErrorIs(t, err, ErrExceededMaxCombinedManifestFileSize)
	})

	t.Run("group of files should be limited at precisely the sum of their size", func(t *testing.T) {
		// There is a total of 10 files, each file being 10 bytes.
		manifests, err := findManifests(logCtx, "./testdata/several-files", "./testdata/several-files", nil, noRecurse, nil, resource.MustParse("365"))
		assert.Len(t, manifests, 10)
		require.NoError(t, err)

		manifests, err = findManifests(logCtx, "./testdata/several-files", "./testdata/several-files", nil, noRecurse, nil, resource.MustParse("364"))
		assert.Empty(t, manifests)
		assert.ErrorIs(t, err, ErrExceededMaxCombinedManifestFileSize)
	})

	t.Run("jsonnet isn't counted against size limit", func(t *testing.T) {
		// repoRoot must be absolute: the jsonnet importer confines resolved imports to repoRoot.
		repoRoot, err := filepath.Abs("./testdata/jsonnet-and-json")
		require.NoError(t, err)

		// Each file is 36 bytes. Only the 36-byte json file should be counted against the limit.
		manifests, err := findManifests(logCtx, repoRoot, repoRoot, nil, noRecurse, nil, resource.MustParse("36"))
		assert.Len(t, manifests, 2)
		require.NoError(t, err)

		manifests, err = findManifests(logCtx, repoRoot, repoRoot, nil, noRecurse, nil, resource.MustParse("35"))
		assert.Empty(t, manifests)
		assert.ErrorIs(t, err, ErrExceededMaxCombinedManifestFileSize)
	})

	t.Run("partially valid YAML file throws an error", func(t *testing.T) {
		require.DirExists(t, "./testdata/partially-valid-yaml")
		manifests, err := findManifests(logCtx, "./testdata/partially-valid-yaml", "./testdata/partially-valid-yaml", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.Error(t, err)
	})

	t.Run("invalid manifest throws an error", func(t *testing.T) {
		require.DirExists(t, "./testdata/invalid-manifests")
		manifests, err := findManifests(logCtx, "./testdata/invalid-manifests", "./testdata/invalid-manifests", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.Error(t, err)
	})

	t.Run("invalid manifest containing '+argocd:skip-file-rendering' doesn't throw an error", func(t *testing.T) {
		require.DirExists(t, "./testdata/invalid-manifests-skipped")
		manifests, err := findManifests(logCtx, "./testdata/invalid-manifests-skipped", "./testdata/invalid-manifests-skipped", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.NoError(t, err)
	})

	t.Run("irrelevant YAML gets skipped, relevant YAML gets parsed", func(t *testing.T) {
		manifests, err := findManifests(logCtx, "./testdata/irrelevant-yaml", "./testdata/irrelevant-yaml", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Len(t, manifests, 1)
		require.NoError(t, err)
	})

	t.Run("multiple JSON objects in one file throws an error", func(t *testing.T) {
		require.DirExists(t, "./testdata/json-list")
		manifests, err := findManifests(logCtx, "./testdata/json-list", "./testdata/json-list", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.Error(t, err)
	})

	t.Run("invalid JSON throws an error", func(t *testing.T) {
		require.DirExists(t, "./testdata/invalid-json")
		manifests, err := findManifests(logCtx, "./testdata/invalid-json", "./testdata/invalid-json", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Empty(t, manifests)
		require.Error(t, err)
	})

	t.Run("valid JSON returns manifest and no error", func(t *testing.T) {
		manifests, err := findManifests(logCtx, "./testdata/valid-json", "./testdata/valid-json", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Len(t, manifests, 1)
		require.NoError(t, err)
	})

	t.Run("YAML with an empty document doesn't throw an error", func(t *testing.T) {
		manifests, err := findManifests(logCtx, "./testdata/yaml-with-empty-document", "./testdata/yaml-with-empty-document", nil, noRecurse, nil, resource.MustParse("0"))
		assert.Len(t, manifests, 1)
		require.NoError(t, err)
	})
}

func TestTestRepoHelmOCI(t *testing.T) {
	service := newService(t, ".")
	tests := []struct {
		repoURL string
		wantErr string
	}{
		{repoURL: "demo.goharbor.io", wantErr: ""},
		{repoURL: "192.168.100.150:1843", wantErr: ""},
		{repoURL: "https://demo.goharbor.io", wantErr: "OCI Helm repository URL should include hostname and port only"},
		{repoURL: "https://192.168.100.150:1843", wantErr: "OCI Helm repository URL should include hostname and port only"},
	}
	for _, tt := range tests {
		t.Run(tt.repoURL, func(t *testing.T) {
			_, err := service.TestRepository(t.Context(), &apiclient.TestRepositoryRequest{
				Repo: &v1alpha1.Repository{
					Repo:      tt.repoURL,
					Type:      "helm",
					EnableOCI: true,
				},
			})
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tt.wantErr)
			}
		})
	}
}

func TestTestRepositoryUnsupportedType(t *testing.T) {
	service := newService(t, ".")
	_, err := service.TestRepository(t.Context(), &apiclient.TestRepositoryRequest{
		Repo: &v1alpha1.Repository{
			Repo: "https://example.com/repo",
			Type: "bogus",
		},
	})
	assert.ErrorContains(t, err, `unsupported repository type "bogus"`)
}

func Test_getHelmDependencyRepos(t *testing.T) {
	repo1 := "https://charts.bitnami.com/bitnami"
	repo2 := "https://eventstore.github.io/EventStore.Charts"

	repos, err := getHelmDependencyRepos("../../util/helm/testdata/dependency")
	require.NoError(t, err)
	assert.Len(t, repos, 2)
	assert.Equal(t, repos[0].Repo, repo1)
	assert.Equal(t, repos[1].Repo, repo2)
}

func TestResolveRevision(t *testing.T) {
	expectedRevision := "03b17e0233e64787ffb5fcf65c740cc2a20822ba"
	service, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().LsRemote("v2.2.2").Return(expectedRevision, nil)
		gitClient.EXPECT().Root().Return(".")
		paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
	}, ".")
	repo := &v1alpha1.Repository{Repo: "https://github.com/argoproj/argo-cd"}
	app := &v1alpha1.Application{Spec: v1alpha1.ApplicationSpec{Source: &v1alpha1.ApplicationSource{}}}
	resolveRevisionResponse, err := service.ResolveRevision(t.Context(), &apiclient.ResolveRevisionRequest{
		Repo:              repo,
		App:               app,
		AmbiguousRevision: "v2.2.2",
	})

	expectedResolveRevisionResponse := &apiclient.ResolveRevisionResponse{
		Revision:          expectedRevision,
		AmbiguousRevision: fmt.Sprintf("v2.2.2 (%s)", expectedRevision),
	}

	assert.NotNil(t, resolveRevisionResponse.Revision)
	require.NoError(t, err)
	assert.Equal(t, expectedResolveRevisionResponse, resolveRevisionResponse)
}

func TestResolveRevisionNegativeScenarios(t *testing.T) {
	service, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().LsRemote("v2.a.2").Return("", fmt.Errorf("unable to resolve '%s' to a commit SHA", "v2.a.2"))
		gitClient.EXPECT().Root().Return(".")
		paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
	}, ".")
	repo := &v1alpha1.Repository{Repo: "https://github.com/argoproj/argo-cd"}
	app := &v1alpha1.Application{Spec: v1alpha1.ApplicationSpec{Source: &v1alpha1.ApplicationSource{}}}
	resolveRevisionResponse, err := service.ResolveRevision(t.Context(), &apiclient.ResolveRevisionRequest{
		Repo:              repo,
		App:               app,
		AmbiguousRevision: "v2.a.2",
	})

	expectedResolveRevisionResponse := &apiclient.ResolveRevisionResponse{
		Revision:          "",
		AmbiguousRevision: "",
	}

	assert.NotNil(t, resolveRevisionResponse.Revision)
	require.Error(t, err)
	assert.Equal(t, expectedResolveRevisionResponse, resolveRevisionResponse)
}

func TestDirectoryPermissionInitializer(t *testing.T) {
	dir := t.TempDir()

	file, err := os.CreateTemp(dir, "")
	require.NoError(t, err)
	utilio.Close(file)

	// remove read permissions
	require.NoError(t, os.Chmod(dir, 0o000))

	// Remember to restore permissions when the test finishes so dir can
	// be removed properly.
	t.Cleanup(func() {
		require.NoError(t, os.Chmod(dir, 0o777))
	})

	// make sure permission are restored
	closer := directoryPermissionInitializer(dir)
	_, err = os.ReadFile(file.Name())
	require.NoError(t, err)

	// make sure permission are removed by closer
	utilio.Close(closer)
	_, err = os.ReadFile(file.Name())
	require.Error(t, err)
}

func addHelmToGitRepo(t *testing.T, options newGitRepoOptions) {
	t.Helper()
	ctx := t.Context()
	err := os.WriteFile(filepath.Join(options.path, "Chart.yaml"), []byte("name: test\nversion: v1.0.0"), 0o777)
	require.NoError(t, err)
	for valuesFileName, values := range options.helmChartOptions.valuesFiles {
		valuesFileContents, err := yaml.Marshal(values)
		require.NoError(t, err)
		err = os.WriteFile(filepath.Join(options.path, valuesFileName), valuesFileContents, 0o777)
		require.NoError(t, err)
	}
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, "git", "add", "-A")
	cmd.Dir = options.path
	require.NoError(t, cmd.Run())
	cmd = exec.CommandContext(ctx, "git", "commit", "-m", "Initial commit")
	cmd.Dir = options.path
	require.NoError(t, cmd.Run())
}

func initGitRepo(t *testing.T, options newGitRepoOptions) (revision string) {
	t.Helper()
	if options.createPath {
		require.NoError(t, os.Mkdir(options.path, 0o755))
	}
	ctx := t.Context()

	cmd := exec.CommandContext(ctx, "git", "init", "-b", "main", options.path)
	cmd.Dir = options.path
	require.NoError(t, cmd.Run())

	if options.remote != "" {
		cmd = exec.CommandContext(ctx, "git", "remote", "add", "origin", options.path)
		cmd.Dir = options.path
		require.NoError(t, cmd.Run())
	}

	commitAdded := options.addEmptyCommit || options.helmChartOptions.chartName != ""
	if options.addEmptyCommit {
		cmd = exec.CommandContext(ctx, "git", "commit", "-m", "Initial commit", "--allow-empty")
		cmd.Dir = options.path
		require.NoError(t, cmd.Run())
	} else if options.helmChartOptions.chartName != "" {
		addHelmToGitRepo(t, options)
	}

	if commitAdded {
		var revB bytes.Buffer
		cmd = exec.CommandContext(ctx, "git", "rev-parse", "HEAD", options.path)
		cmd.Dir = options.path
		cmd.Stdout = &revB
		require.NoError(t, cmd.Run())
		revision = strings.Split(revB.String(), "\n")[0]
	}
	return revision
}

func TestInit(t *testing.T) {
	dir := t.TempDir()

	// service.Init sets permission to 0300. Restore permissions when the test
	// finishes so dir can be removed properly.
	t.Cleanup(func() {
		require.NoError(t, os.Chmod(dir, 0o777))
	})

	repoPath := path.Join(dir, "repo1")
	initGitRepo(t, newGitRepoOptions{path: repoPath, remote: "https://github.com/argo-cd/test-repo1", createPath: true, addEmptyCommit: false})

	service := newService(t, ".")
	service.rootDir = dir

	require.NoError(t, service.Init())

	_, err := os.ReadDir(dir)
	require.Error(t, err)
	initGitRepo(t, newGitRepoOptions{path: path.Join(dir, "repo2"), remote: "https://github.com/argo-cd/test-repo2", createPath: true, addEmptyCommit: false})
}

// TestInit_RegistersSparseWorkdir verifies that the restart-recovery loop in
// Service.Init registers sparse-checkout workdirs under the sparse-aware path
// key. go-git's PlainOpen rejects these repos (extensions.worktreeConfig at
// repositoryformatversion 0), so a PlainOpen-gated loop would silently orphan
// every sparse workdir on restart and re-clone from scratch.
func TestInit_RegistersSparseWorkdir(t *testing.T) {
	dir := t.TempDir()

	// service.Init sets permission to 0300. Restore permissions when the test
	// finishes so dir can be removed properly.
	t.Cleanup(func() {
		require.NoError(t, os.Chmod(dir, 0o777))
	})

	repoPath := path.Join(dir, "repo1")
	// initGitRepo points the origin remote at the local repo path.
	initGitRepo(t, newGitRepoOptions{path: repoPath, remote: repoPath, createPath: true, addEmptyCommit: true})
	runGit(t, repoPath, "sparse-checkout", "init", "--cone", "--sparse-index")
	runGit(t, repoPath, "sparse-checkout", "set", "--", "charts")

	service := newService(t, ".")
	service.rootDir = dir
	paths := &iomocks.TempPaths{}
	expectedKey := repoPathKey(v1alpha1.Repository{Repo: repoPath, SparsePaths: []string{"charts"}})
	paths.EXPECT().Add(expectedKey, repoPath).Return().Once()
	service.gitRepoPaths = paths

	require.NoError(t, service.Init())
	paths.AssertExpectations(t)
}

// TestCheckoutRevisionCanGetNonstandardRefs shows that we can fetch a revision that points to a non-standard ref. In
// other words, we haven't regressed and caused this issue again: https://github.com/argoproj/argo-cd/issues/4935
func TestCheckoutRevisionCanGetNonstandardRefs(t *testing.T) {
	rootPath := t.TempDir()

	sourceRepoPath, err := os.MkdirTemp(rootPath, "")
	require.NoError(t, err)

	// Create a repo such that one commit is on a non-standard ref _and nowhere else_. This is meant to simulate, for
	// example, a GitHub ref for a pull into one repo from a fork of that repo.
	runGit(t, sourceRepoPath, "init")
	runGit(t, sourceRepoPath, "checkout", "-b", "main") // make sure there's a main branch to switch back to
	runGit(t, sourceRepoPath, "commit", "-m", "empty", "--allow-empty")
	runGit(t, sourceRepoPath, "checkout", "-b", "branch")
	runGit(t, sourceRepoPath, "commit", "-m", "empty", "--allow-empty")
	sha := runGit(t, sourceRepoPath, "rev-parse", "HEAD")
	runGit(t, sourceRepoPath, "update-ref", "refs/pull/123/head", strings.TrimSuffix(sha, "\n"))
	runGit(t, sourceRepoPath, "checkout", "main")
	runGit(t, sourceRepoPath, "branch", "-D", "branch")

	destRepoPath, err := os.MkdirTemp(rootPath, "")
	require.NoError(t, err)

	gitClient, err := git.NewClientExt("file://"+sourceRepoPath, destRepoPath, &git.NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	pullSha, err := gitClient.LsRemote("refs/pull/123/head")
	require.NoError(t, err)

	err = checkoutRevision(t.Context(), gitClient, "does-not-exist", false, 0, nil, true)
	require.Error(t, err)

	err = checkoutRevision(t.Context(), gitClient, pullSha, false, 0, nil, true)
	require.NoError(t, err)
}

func TestCheckoutRevisionPresentSkipFetch(t *testing.T) {
	revision := "0123456789012345678901234567890123456789"
	ctx := t.Context()

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
	gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision).Return(true)
	gitClient.EXPECT().DisableSparseCheckout().Return(nil).Once()
	gitClient.EXPECT().Checkout(ctx, revision, mock.Anything, mock.Anything).Return("", nil)

	err := checkoutRevision(ctx, gitClient, revision, false, 0, nil, true)
	require.NoError(t, err)
}

// TestCheckoutRevisionReconfiguresSparseOnEveryCall guarantees that the sparse
// cone is re-applied even when IsRevisionPresent returns true (the fast-path
// that skips fetch). If we only configured sparse-checkout inside the
// !revisionPresent branch, a prior ConfigureSparseCheckout-failure fallback
// that ran DisableSparseCheckout would silently produce a full working tree
// on every subsequent checkout at the same revision.
func TestCheckoutRevisionReconfiguresSparseOnEveryCall(t *testing.T) {
	revision := "0123456789012345678901234567890123456789"
	sparsePaths := []string{"charts"}
	ctx := t.Context()

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
	gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
	gitClient.EXPECT().IsRevisionPresent(ctx, revision).Return(true)
	gitClient.EXPECT().ConfigureSparseCheckout(sparsePaths).Return(nil).Once()
	gitClient.EXPECT().FetchSparseBlobs(revision, sparsePaths).Return(nil).Maybe()
	gitClient.EXPECT().Checkout(ctx, revision, mock.Anything, mock.Anything).Return("", nil)

	err := checkoutRevision(ctx, gitClient, revision, false, 0, sparsePaths, true)
	require.NoError(t, err)
}

// TestCheckoutRevisionConfigureSparseFailureFails verifies that an invalid sparse
// configuration fails the checkout instead of silently fetching the whole repo.
// testify-mock fails on unexpected calls, so the absence of a Fetch expectation
// is what enforces "no fetch".
func TestCheckoutRevisionConfigureSparseFailureFails(t *testing.T) {
	revision := "0123456789012345678901234567890123456789"
	sparsePaths := []string{"charts"}
	ctx := t.Context()

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
	gitClient.EXPECT().IsRevisionPresent(ctx, revision).Return(false)
	gitClient.EXPECT().ConfigureSparseCheckout(sparsePaths).Return(errors.New("boom")).Once()

	err := checkoutRevision(ctx, gitClient, revision, false, 0, sparsePaths, true)
	require.ErrorContains(t, err, "boom")
	assert.Equal(t, codes.Internal, status.Code(err))
}

func TestCheckoutRevisionInvalidSparsePathsIsInvalidArgument(t *testing.T) {
	revision := "0123456789012345678901234567890123456789"
	ctx := t.Context()

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
	gitClient.EXPECT().IsRevisionPresent(ctx, revision).Return(false)

	err := checkoutRevision(ctx, gitClient, revision, false, 0, []string{"../x"}, true)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	gitClient.AssertNotCalled(t, "ConfigureSparseCheckout", mock.Anything)
}

// TestCheckoutRevisionSparseExplicitFetchFallsBackToDefaultRefspec verifies
// that when a git server rejects an explicit-SHA fetch (e.g.
// uploadpack.allowReachableSHA1InWant disabled), the sparse path falls back to
// a default-refspec partial fetch instead of failing permanently — mirroring
// the non-sparse default behavior (#8845).
func TestCheckoutRevisionSparseExplicitFetchFallsBackToDefaultRefspec(t *testing.T) {
	revision := "0123456789012345678901234567890123456789"
	sparsePaths := []string{"charts"}
	ctx := t.Context()

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
	gitClient.EXPECT().IsRevisionPresent(ctx, revision).Return(false)
	gitClient.EXPECT().ConfigureSparseCheckout(sparsePaths).Return(nil).Once()
	gitClient.EXPECT().Fetch(ctx, revision, int64(0), true).Return(errors.New("Server does not allow request for unadvertised object")).Once()
	gitClient.EXPECT().Fetch(ctx, "", int64(0), true).Return(nil).Once()
	gitClient.EXPECT().FetchSparseBlobs(revision, sparsePaths).Return(nil).Maybe()
	gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
	gitClient.EXPECT().Checkout(ctx, revision, mock.Anything, mock.Anything).Return("", nil)

	err := checkoutRevision(ctx, gitClient, revision, false, 0, sparsePaths, true)
	require.NoError(t, err)
}

// The fallback fetch after a failed checkout must pre-fetch blobs again, or the retry
// lazily fetches every in-cone blob one request at a time.
func TestCheckoutRevisionSparseFallbackPrefetchesBlobs(t *testing.T) {
	revision := "0123456789012345678901234567890123456789"
	sparsePaths := []string{"charts"}
	ctx := t.Context()

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
	gitClient.EXPECT().IsRevisionPresent(ctx, revision).Return(false)
	gitClient.EXPECT().ConfigureSparseCheckout(sparsePaths).Return(nil)
	gitClient.EXPECT().Fetch(ctx, revision, int64(0), true).Return(nil).Twice()
	gitClient.EXPECT().FetchSparseBlobs(revision, sparsePaths).Return(nil).Once()
	gitClient.EXPECT().FetchSparseBlobs("FETCH_HEAD", sparsePaths).Return(nil).Once()
	gitClient.EXPECT().Checkout(ctx, revision, mock.Anything, mock.Anything).Return("", errors.New("reference is not a tree")).Once()
	gitClient.EXPECT().Checkout(ctx, "FETCH_HEAD", mock.Anything, mock.Anything).Return("", nil).Once()

	require.NoError(t, checkoutRevision(ctx, gitClient, revision, false, 0, sparsePaths, true))
	gitClient.AssertExpectations(t)
}

// TestCheckoutRevisionSparseFallbackPreservesDepth is a regression test for the
// previous fallback behavior where, after a Checkout failure on a sparse repo,
// `Fetch(revision, 0, true)` was issued — silently defeating the caller's Depth
// configuration on every fallback. The fallback must thread `depth` through so
// a sparse + shallow repo stays shallow.
func TestCheckoutRevisionSparseFallbackPreservesDepth(t *testing.T) {
	revision := "0123456789012345678901234567890123456789"
	sparsePaths := []string{"charts"}
	const depth int64 = 1
	ctx := t.Context()

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
	gitClient.EXPECT().IsRevisionPresent(ctx, revision).Return(false)
	gitClient.EXPECT().ConfigureSparseCheckout(sparsePaths).Return(nil).Once()
	// Both the initial sparse fetch AND the post-Checkout-failure fallback must
	// preserve depth. .Times(2) forces the mock to fail if either call drops
	// depth (e.g., reverts to Fetch(revision, 0, true)).
	gitClient.EXPECT().Fetch(ctx, revision, depth, true).Return(nil).Times(2)
	gitClient.EXPECT().FetchSparseBlobs(mock.Anything, sparsePaths).Return(nil).Maybe()
	// First Checkout fails to drive the fallback path.
	gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
	gitClient.EXPECT().Checkout(ctx, revision, mock.Anything, mock.Anything).Return("", errors.New("simulated checkout failure")).Once()
	gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
	gitClient.EXPECT().Checkout(ctx, "FETCH_HEAD", mock.Anything, mock.Anything).Return("", nil).Once()

	err := checkoutRevision(ctx, gitClient, revision, false, depth, sparsePaths, true)
	require.NoError(t, err)
}

func TestCheckoutRevisionEnsureNotShallow(t *testing.T) {
	t.Parallel()

	revision := "0123456789012345678901234567890123456789"

	t.Run("calls EnsureNotShallow when depth is 0", func(t *testing.T) {
		t.Parallel()

		gitClient := gitmocks.NewClient(t)
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil).Once()
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision).Return(true)
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
		gitClient.EXPECT().Checkout(mock.Anything, revision, mock.Anything, mock.Anything).Return("", nil)

		err := checkoutRevision(t.Context(), gitClient, revision, false, 0, nil, true)
		require.NoError(t, err)
	})
	t.Run("skips EnsureNotShallow when depth is greater than 0", func(t *testing.T) {
		t.Parallel()

		gitClient := gitmocks.NewClient(t)
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision).Return(true)
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
		gitClient.EXPECT().Checkout(mock.Anything, revision, mock.Anything, mock.Anything).Return("", nil)

		err := checkoutRevision(t.Context(), gitClient, revision, false, 1, nil, true)
		require.NoError(t, err)
	})
	t.Run("returns error when EnsureNotShallow fails", func(t *testing.T) {
		t.Parallel()

		gitClient := gitmocks.NewClient(t)
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(errors.New("ensure not shallow failed")).Once()
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)

		err := checkoutRevision(t.Context(), gitClient, revision, false, 0, nil, true)
		require.Error(t, err)
		require.ErrorContains(t, err, "Failed to ensure repo is not shallow: ensure not shallow failed")
	})
}

func TestCheckoutRevisionNotPresentCallFetch(t *testing.T) {
	revision := "0123456789012345678901234567890123456789"

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
	gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision).Return(false)
	gitClient.EXPECT().DisableSparseCheckout().Return(nil).Once()
	gitClient.EXPECT().Fetch(mock.Anything, "", mock.Anything, mock.Anything).Return(nil)
	gitClient.EXPECT().Checkout(mock.Anything, revision, mock.Anything, mock.Anything).Return("", nil)

	err := checkoutRevision(t.Context(), gitClient, revision, false, 0, nil, true)
	require.NoError(t, err)
}

func TestFetch(t *testing.T) {
	revision1 := "0123456789012345678901234567890123456789"
	revision2 := "abcdefabcdefabcdefabcdefabcdefabcdefabcd"

	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
	gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision1).Once().Return(true)
	gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision2).Once().Return(false)
	gitClient.EXPECT().Fetch(mock.Anything, "", mock.Anything, mock.Anything).Return(nil)
	gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision1).Once().Return(true)
	gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision2).Once().Return(true)

	err := fetch(t.Context(), gitClient, []string{revision1, revision2}, 0, false)
	require.NoError(t, err)
}

func TestFetchWithDepth(t *testing.T) {
	revision1 := "0123456789012345678901234567890123456789"
	revision2 := "abcdefabcdefabcdefabcdefabcdefabcdefabcd"

	t.Run("skips fetch when all revisions present", func(t *testing.T) {
		gitClient := &gitmocks.Client{}
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision1).Once().Return(true)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision2).Once().Return(true)

		err := fetch(t.Context(), gitClient, []string{revision1, revision2}, 1, false)
		require.NoError(t, err)
	})

	t.Run("fetches only missing revisions with depth", func(t *testing.T) {
		gitClient := &gitmocks.Client{}
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision1).Once().Return(true)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision2).Once().Return(false)
		// After the initial check finds a missing revision, the per-revision loop runs
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision1).Once().Return(true)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision2).Once().Return(false)
		gitClient.EXPECT().Fetch(mock.Anything, revision2, int64(1), false).Return(nil)

		err := fetch(t.Context(), gitClient, []string{revision1, revision2}, 1, false)
		require.NoError(t, err)
	})

	t.Run("returns error on fetch failure", func(t *testing.T) {
		gitClient := &gitmocks.Client{}
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision1).Once().Return(false)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, revision1).Once().Return(false)
		gitClient.EXPECT().Fetch(mock.Anything, revision1, int64(1), false).Return(errors.New("fetch failed"))

		err := fetch(t.Context(), gitClient, []string{revision1, revision2}, 1, false)
		require.Error(t, err)
	})
}

// TestFetchRevisionCanGetNonstandardRefs shows that we can fetch a revision that points to a non-standard ref. In
func TestFetchRevisionCanGetNonstandardRefs(t *testing.T) {
	rootPath := t.TempDir()

	sourceRepoPath, err := os.MkdirTemp(rootPath, "")
	require.NoError(t, err)

	// Create a repo such that one commit is on a non-standard ref _and nowhere else_. This is meant to simulate, for
	// example, a GitHub ref for a pull into one repo from a fork of that repo.
	runGit(t, sourceRepoPath, "init")
	runGit(t, sourceRepoPath, "checkout", "-b", "main") // make sure there's a main branch to switch back to
	runGit(t, sourceRepoPath, "commit", "-m", "empty", "--allow-empty")
	runGit(t, sourceRepoPath, "checkout", "-b", "branch")
	runGit(t, sourceRepoPath, "commit", "-m", "empty", "--allow-empty")
	sha := runGit(t, sourceRepoPath, "rev-parse", "HEAD")
	runGit(t, sourceRepoPath, "update-ref", "refs/pull/123/head", strings.TrimSuffix(sha, "\n"))
	runGit(t, sourceRepoPath, "checkout", "main")
	runGit(t, sourceRepoPath, "branch", "-D", "branch")

	destRepoPath, err := os.MkdirTemp(rootPath, "")
	require.NoError(t, err)

	gitClient, err := git.NewClientExt("file://"+sourceRepoPath, destRepoPath, &git.NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	// We should initialize repository
	err = gitClient.Init()
	require.NoError(t, err)

	pullSha, err := gitClient.LsRemote("refs/pull/123/head")
	require.NoError(t, err)

	err = fetch(t.Context(), gitClient, []string{"does-not-exist"}, 0, false)
	require.Error(t, err)

	err = fetch(t.Context(), gitClient, []string{pullSha}, 0, false)
	require.NoError(t, err)
}

// runGit runs a git command in the given working directory. If the command succeeds, it returns the combined standard
// and error output. If it fails, it stops the test with a failure message.
func runGit(t *testing.T, workDir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = workDir
	out, err := cmd.CombinedOutput()
	stringOut := string(out)
	require.NoError(t, err, stringOut)
	return stringOut
}

func Test_walkHelmValueFilesInPath(t *testing.T) {
	t.Run("does not exist", func(t *testing.T) {
		var files []string
		root := "/obviously/does/not/exist"
		err := filepath.Walk(root, walkHelmValueFilesInPath(root, &files))
		require.Error(t, err)
		assert.Empty(t, files)
	})
	t.Run("values files", func(t *testing.T) {
		var files []string
		root := "./testdata/values-files"
		err := filepath.Walk(root, walkHelmValueFilesInPath(root, &files))
		require.NoError(t, err)
		assert.Len(t, files, 5)
	})
	t.Run("unrelated root", func(t *testing.T) {
		var files []string
		root := "./testdata/values-files"
		unrelatedRoot := "/different/root/path"
		err := filepath.Walk(root, walkHelmValueFilesInPath(unrelatedRoot, &files))
		require.Error(t, err)
	})
}

func Test_populateHelmAppDetails(t *testing.T) {
	sha := "632039659e542ed7de0c170a4fcc1c571b288fc0"
	service := newService(t, ".")
	emptyTempPaths := utilio.NewRandomizedTempPaths(t.TempDir())
	res := apiclient.RepoAppDetailsResponse{}
	q := apiclient.RepoServerAppDetailsQuery{
		Repo: &v1alpha1.Repository{},
		Source: &v1alpha1.ApplicationSource{
			Helm: &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"exclude.yaml", "has-the-word-values.yaml"}},
		},
	}
	appPath, err := filepath.Abs("./testdata/values-files/")
	require.NoError(t, err)
	err = service.populateHelmAppDetails(t.Context(), &res, appPath, appPath, sha, "main", &q, emptyTempPaths, nil, nil)
	require.NoError(t, err)
	assert.Len(t, res.Helm.Parameters, 3)
	assert.Len(t, res.Helm.ValueFiles, 5)
}

func Test_populateHelmAppDetailsWithRef(t *testing.T) {
	dummyErrMsg := "dummy error"
	repoURL := "https://github.com/foo/bar"
	refRepoURL := "https://github.com/foo/baz"
	unusedRefRepoURL := "https://github.com/unused/baz"
	ociRepoURL := "oci://foocr.io"
	ociDigest := "sha256:5f2f0e9f7f9b6ee0f0b0a0e0d0c0b0a0900000000000000000000000000000000"
	repoRoot := "./testdata/my-chart/"
	refRoot := "./testdata/values-files/"
	refName := "$values"
	refNameA := "$valuesA"
	refNameB := "$valuesB"
	refNameUnused := "$valuesU"
	targetRevision := "main"
	sha := "888839659e542ed7de0c170a4fcc1c571b288888"
	refTargetRevision := targetRevision
	refTargetRevision2 := "dev"
	refSha := "999932039659e542ed7de0c170a4fcc1c5799999"
	refSha2 := "777732039659e542ed7de0c170a4fcc1c5777777"
	absRefRoot, err := filepath.Abs(refRoot)
	require.NoError(t, err)
	queryTemplate := apiclient.RepoServerAppDetailsQuery{
		Repo: &v1alpha1.Repository{
			Repo: repoURL,
			Type: "git",
		},
		Source: &v1alpha1.ApplicationSource{
			Helm: &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$values/dir/values.yaml"}},
		},
		RefSources: map[string]*v1alpha1.RefTarget{
			refName: {
				Repo: v1alpha1.Repository{
					Type: "git",
					Repo: refRepoURL,
				},
				TargetRevision: refTargetRevision,
			},
		},
	}
	var appPath string
	var res apiclient.RepoAppDetailsResponse

	// repoPathKey generates the cache key used by newClient/getResolvedRefValueFile
	// to look up repository paths. Matches the format in repository.go's newClient().
	repoPathKey := func(repoURL string) string {
		return git.NormalizeGitURL(repoURL) + "|"
	}

	testCases := []struct {
		name        string
		makeQuery   func() apiclient.RepoServerAppDetailsQuery
		testResults func(t *testing.T)
		mockOpts    clientFunc
		// make new client for accessing the referenced repository
		newGitClient func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (client git.Client, e error)
		// commits already recorded in the app details cache key for the referenced repositories
		refSourceCommitSHAs cache.ResolvedRevisions
	}{
		{
			// The commit recorded in the cache key must be the one checked out, so a branch moved
			// between the two lookups cannot store its parameters under the old commit.
			name: "recorded commit is checked out without resolving the branch again",
			makeQuery: func() apiclient.RepoServerAppDetailsQuery {
				return queryTemplate
			},
			refSourceCommitSHAs: map[string]string{git.NormalizeGitURL(refRepoURL): refSha2},
			mockOpts: func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				paths.EXPECT().GetPath(repoPathKey(refRepoURL)).Return(refRoot, nil)
				paths.EXPECT().GetPathIfExists(repoPathKey(refRepoURL)).Return(refRoot)
			},
			newGitClient: func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (gitClient git.Client, e error) {
				client := gitmocks.Client{}
				// No LsRemote expectation: the branch must not be resolved a second time.
				client.EXPECT().Root().Return(refRoot)
				client.EXPECT().Init().Return(nil)
				client.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				client.EXPECT().IsRevisionPresent(mock.Anything, refSha2).Return(true)
				client.EXPECT().DisableSparseCheckout().Return(nil)
				client.EXPECT().Checkout(mock.Anything, refSha2, false, true).Return("", nil)
				t.Cleanup(func() { client.AssertExpectations(t) })
				return &client, nil
			},
			testResults: func(t *testing.T) {
				t.Helper()
				require.NoError(t, err)
				assert.Len(t, res.Helm.Parameters, 1)
			},
		},
		{
			name: "success",
			makeQuery: func() apiclient.RepoServerAppDetailsQuery {
				return queryTemplate
			},
			mockOpts: func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				paths.EXPECT().GetPath(repoPathKey(refRepoURL)).Return(refRoot, nil)
				paths.EXPECT().GetPathIfExists(repoPathKey(refRepoURL)).Return(refRoot)
				paths.EXPECT().GetPathIfExists(repoPathKey(refRepoURL)).Return(refRoot)
				paths.EXPECT().GetPathIfExists(repoPathKey(refRepoURL)).Return(refRoot)
			},
			newGitClient: func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (gitClient git.Client, e error) {
				client := gitmocks.Client{}
				client.EXPECT().LsRemote(refTargetRevision).Return(refSha, nil)
				client.EXPECT().Root().Return(refRoot)
				client.EXPECT().Init().Return(nil)
				client.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				client.EXPECT().IsRevisionPresent(mock.Anything, refSha).Return(true)
				client.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				client.EXPECT().Checkout(mock.Anything, refSha, false, true).Return("", nil)
				return &client, nil
			},

			testResults: func(t *testing.T) {
				t.Helper()
				require.NoError(t, err)
				assert.Len(t, res.Helm.Parameters, 1)
				// The values must come from the referenced values file ./testdata/values-files/dir/values.yaml
				for _, v := range res.Helm.Parameters {
					require.NotNil(t, v)
					assert.Equal(t, v1alpha1.HelmParameter{Name: "values", Value: "yaml", ForceString: false}, *v)
				}
			},
		},
		{
			name: "ref_checkout_error",
			makeQuery: func() apiclient.RepoServerAppDetailsQuery {
				return queryTemplate
			},
			mockOpts: func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				paths.EXPECT().GetPath(repoPathKey(refRepoURL)).Return(refRoot, nil)
			},
			newGitClient: func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (gitClient git.Client, e error) {
				client := gitmocks.Client{}
				client.EXPECT().LsRemote("main").Return(refSha, nil)
				client.EXPECT().Root().Return(refRoot)
				client.EXPECT().Init().Return(nil)
				client.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				client.EXPECT().IsRevisionPresent(mock.Anything, refSha).Return(true)
				client.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				client.EXPECT().Checkout(mock.Anything, refSha, false, true).Return("", fmt.Errorf("%s", dummyErrMsg))
				// one error is not enough: checkout falls back to fetch specific revision
				client.EXPECT().Fetch(mock.Anything, refSha, int64(0), false).Return(fmt.Errorf("%s", dummyErrMsg))
				client.EXPECT().RepoURL().Return(refRepoURL)
				return &client, nil
			},

			testResults: func(t *testing.T) {
				t.Helper()
				require.Error(t, err)
				require.ErrorContains(t, err, fmt.Sprintf("failed to acquire lock for referenced repo %q:", refRepoURL))
				assert.ErrorContains(t, err, dummyErrMsg)
			},
		},
		{
			name: "same_repo_diff_revision_error",
			makeQuery: func() apiclient.RepoServerAppDetailsQuery {
				query := queryTemplate
				query.RefSources = map[string]*v1alpha1.RefTarget{
					refName: {
						Repo: v1alpha1.Repository{
							Type: "git",
							Repo: repoURL,
						},
						TargetRevision: refTargetRevision2,
					},
				}
				return query
			},

			mockOpts: func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				paths.EXPECT().GetPath(repoPathKey(repoURL)).Return(repoRoot, nil)
			},
			newGitClient: func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (gitClient git.Client, e error) {
				client := gitmocks.Client{}
				client.EXPECT().LsRemote(refTargetRevision2).Return(refSha, nil)
				return &client, nil
			},

			testResults: func(t *testing.T) {
				t.Helper()
				expMsg := fmt.Sprintf("cannot reference a different revision of the same repository (%s references %q which resolves to %q while the application references %q which resolves to %q", refName, refTargetRevision2, refSha, targetRevision, sha)
				require.Error(t, err)
				require.ErrorContains(t, err, expMsg)
			},
		},
		{
			name: "same_repo_same_revision_reuses_commit_sha",
			makeQuery: func() apiclient.RepoServerAppDetailsQuery {
				query := queryTemplate
				query.Source = query.Source.DeepCopy()
				query.Source.TargetRevision = targetRevision
				query.RefSources = map[string]*v1alpha1.RefTarget{
					refName: {
						Repo: v1alpha1.Repository{
							Type: "git",
							Repo: repoURL,
						},
						TargetRevision: targetRevision,
					},
				}
				return query
			},
			mockOpts: func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				paths.EXPECT().GetPath(repoPathKey(repoURL)).Return(refRoot, nil)
				paths.EXPECT().GetPathIfExists(repoPathKey(repoURL)).Return(refRoot)
			},
			newGitClient: func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (gitClient git.Client, e error) {
				client := gitmocks.Client{}
				client.EXPECT().Root().Return(refRoot)
				client.EXPECT().Init().Return(nil)
				client.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				client.EXPECT().DisableSparseCheckout().Return(nil)
				client.EXPECT().IsRevisionPresent(mock.Anything, sha).Return(true)
				client.EXPECT().Checkout(mock.Anything, sha, false, true).Return("", nil)
				return &client, nil
			},
			testResults: func(t *testing.T) {
				t.Helper()
				require.NoError(t, err)
				assert.Len(t, res.Helm.Parameters, 1)
			},
		},
		{
			name: "same_repo_empty_source_revision_falls_back_to_revision_arg",
			makeQuery: func() apiclient.RepoServerAppDetailsQuery {
				query := queryTemplate
				query.RefSources = map[string]*v1alpha1.RefTarget{
					refName: {
						Repo: v1alpha1.Repository{
							Type: "git",
							Repo: repoURL,
						},
						TargetRevision: targetRevision,
					},
				}
				return query
			},
			mockOpts: func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				paths.EXPECT().GetPath(repoPathKey(repoURL)).Return(refRoot, nil)
				paths.EXPECT().GetPathIfExists(repoPathKey(repoURL)).Return(refRoot)
			},
			newGitClient: func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (gitClient git.Client, e error) {
				client := gitmocks.Client{}
				client.EXPECT().Root().Return(refRoot)
				client.EXPECT().Init().Return(nil)
				client.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				client.EXPECT().DisableSparseCheckout().Return(nil)
				client.EXPECT().IsRevisionPresent(mock.Anything, sha).Return(true)
				client.EXPECT().Checkout(mock.Anything, sha, false, true).Return("", nil)
				return &client, nil
			},
			testResults: func(t *testing.T) {
				t.Helper()
				require.NoError(t, err)
				assert.Len(t, res.Helm.Parameters, 1)
			},
		},
		{
			name: "same_ref_repo_diff_revision_error",
			makeQuery: func() apiclient.RepoServerAppDetailsQuery {
				query := queryTemplate
				delete(query.RefSources, "$values")
				query.RefSources["$valuesA"] = &v1alpha1.RefTarget{
					Repo: v1alpha1.Repository{
						Type: "git",
						Repo: refRepoURL,
					},
					TargetRevision: refTargetRevision,
				}
				query.RefSources["$valuesB"] = &v1alpha1.RefTarget{
					Repo: v1alpha1.Repository{
						Type: "git",
						Repo: refRepoURL,
					},
					TargetRevision: refTargetRevision2,
				}
				query.Source.Helm.ValueFiles = []string{"$valuesA/dir/values.yaml", "$valuesB/dir/values.yaml"}
				return query
			},

			mockOpts: func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				paths.EXPECT().GetPath(repoPathKey(repoURL)).Return(repoRoot, nil)
				paths.EXPECT().GetPath(repoPathKey(refRepoURL)).Return(refRoot, nil)
				paths.EXPECT().GetPath(repoPathKey(refRepoURL)).Return(refRoot, nil)
			},
			newGitClient: func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (gitClient git.Client, e error) {
				client := gitmocks.Client{}
				client.EXPECT().LsRemote("main").Return(refSha, nil)
				client.EXPECT().LsRemote("dev").Return(refSha2, nil)
				client.EXPECT().Root().Return(refRoot)
				client.EXPECT().Init().Return(nil)
				client.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				client.EXPECT().IsRevisionPresent(mock.Anything, refSha).Return(true)
				client.EXPECT().IsRevisionPresent(mock.Anything, refSha2).Return(true)
				client.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				client.EXPECT().Checkout(mock.Anything, refSha, false, true).Return("", nil)
				client.EXPECT().Checkout(mock.Anything, refSha2, false, true).Return("", nil)
				return &client, nil
			},

			testResults: func(t *testing.T) {
				t.Helper()
				expMsg := fmt.Sprintf("cannot reference multiple revisions for the same repository (%s references %q which resolves to %q while %s references %q which resolves to %q)", refNameB, refTargetRevision2, refSha2, refNameA, refTargetRevision, refSha)
				require.Error(t, err)
				require.ErrorContains(t, err, expMsg)
			},
		},
		{
			// `main` and the commit `main` points to spell one revision two ways. The recorded commit
			// settles the comparison, so neither spelling triggers another ls-remote.
			name: "same_ref_repo_diff_spelling_same_commit",
			makeQuery: func() apiclient.RepoServerAppDetailsQuery {
				query := queryTemplate
				delete(query.RefSources, "$values")
				query.RefSources["$valuesA"] = &v1alpha1.RefTarget{
					Repo:           v1alpha1.Repository{Type: "git", Repo: refRepoURL},
					TargetRevision: refTargetRevision,
				}
				query.RefSources["$valuesB"] = &v1alpha1.RefTarget{
					Repo:           v1alpha1.Repository{Type: "git", Repo: refRepoURL},
					TargetRevision: refSha,
				}
				query.Source.Helm.ValueFiles = []string{"$valuesA/dir/values.yaml", "$valuesB/dir/values.yaml"}
				return query
			},
			refSourceCommitSHAs: map[string]string{git.NormalizeGitURL(refRepoURL): refSha},
			mockOpts: func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				paths.EXPECT().GetPath(repoPathKey(refRepoURL)).Return(refRoot, nil)
				paths.EXPECT().GetPathIfExists(repoPathKey(refRepoURL)).Return(refRoot)
			},
			newGitClient: func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (gitClient git.Client, e error) {
				client := gitmocks.Client{}
				client.EXPECT().Root().Return(refRoot)
				client.EXPECT().Init().Return(nil)
				client.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				client.EXPECT().IsRevisionPresent(mock.Anything, refSha).Return(true)
				client.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				client.EXPECT().Checkout(mock.Anything, refSha, false, true).Return("", nil)
				return &client, nil
			},
			testResults: func(t *testing.T) {
				t.Helper()
				require.NoError(t, err)
				assert.Len(t, res.Helm.Parameters, 1)
			},
		},
		{
			name: "ref_revision_resolution_error",
			makeQuery: func() apiclient.RepoServerAppDetailsQuery {
				return queryTemplate
			},
			mockOpts: func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				// paths.EXPECT().GetPath(repoPathKey(repoURL)).Return(repoRoot, nil)
				paths.EXPECT().GetPath(repoPathKey(refRepoURL)).Return(refRoot, nil)
			},
			newGitClient: func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (gitClient git.Client, e error) {
				client := gitmocks.Client{}
				client.EXPECT().LsRemote("main").Return("", fmt.Errorf("%s", dummyErrMsg))
				client.EXPECT().Root().Return(refRoot)
				return &client, nil
			},
			testResults: func(t *testing.T) {
				t.Helper()
				require.Error(t, err)
				require.ErrorContains(t, err, "failed to get git client for repo "+refRepoURL)
				assert.NotContains(t, err.Error(), dummyErrMsg, "the detailed cause is logged, not surfaced")
			},
		},
		{
			name: "oci_referenced_repo_is_extracted",
			makeQuery: func() apiclient.RepoServerAppDetailsQuery {
				query := queryTemplate
				// Own the Source rather than mutating the template shared with the other cases.
				query.Source = &v1alpha1.ApplicationSource{
					Helm: &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$values/dir/values.yaml"}},
				}
				query.RefSources = map[string]*v1alpha1.RefTarget{
					refName: {
						Repo: v1alpha1.Repository{
							Type: "oci",
							Repo: ociRepoURL,
						},
						TargetRevision: refTargetRevision2,
					},
				}
				return query
			},
			mockOpts: func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, paths *iomocks.TempPaths) {
				paths.EXPECT().GetPath(repoPathKey(repoURL)).Return(repoRoot, nil)
				ociClient.EXPECT().ResolveRevision(mock.Anything, refTargetRevision2, mock.Anything).Return(ociDigest, nil)
				ociClient.EXPECT().Extract(mock.Anything, ociDigest).Return(absRefRoot, utilio.NopCloser, nil)
			},
			newGitClient: func(_ string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (gitClient git.Client, e error) {
				client := gitmocks.Client{}
				return &client, nil
			},
			testResults: func(t *testing.T) {
				t.Helper()
				require.NoError(t, err)
				assert.Len(t, res.Helm.Parameters, 1)
			},
		},
		{
			name: "unused_refsource_is_not_checked_out",
			makeQuery: func() apiclient.RepoServerAppDetailsQuery {
				q := queryTemplate
				// Add a second ref source but do NOT reference it in ValueFiles.
				q.RefSources = map[string]*v1alpha1.RefTarget{
					refName: {
						Repo: v1alpha1.Repository{
							Type: "git",
							Repo: refRepoURL,
						},
						TargetRevision: refTargetRevision,
					},
					refNameUnused: {
						Repo: v1alpha1.Repository{
							Type: "git",
							Repo: unusedRefRepoURL,
						},
						TargetRevision: "main",
					},
				}
				// Keep ValueFiles referencing only $values
				q.Source.Helm.ValueFiles = []string{"$values/dir/values.yaml"}
				return q
			},
			mockOpts: func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				paths.EXPECT().GetPath(repoPathKey(refRepoURL)).Return(refRoot, nil)
				paths.EXPECT().GetPathIfExists(repoPathKey(refRepoURL)).Return(refRoot)
				paths.EXPECT().GetPathIfExists(repoPathKey(refRepoURL)).Return(refRoot)
				paths.EXPECT().GetPathIfExists(repoPathKey(refRepoURL)).Return(refRoot)
				// No expectations for "https://github.com/foo/unused" on purpose: it should not be used.
			},
			newGitClient: func(repo string, _ string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (git.Client, error) {
				if repo == unusedRefRepoURL {
					return nil, fmt.Errorf("newGitClient should not be called for unused ref source: %s", repo)
				}

				client := gitmocks.Client{}
				client.EXPECT().LsRemote(refTargetRevision).Return(refSha, nil)
				client.EXPECT().Root().Return(refRoot)
				client.EXPECT().Init().Return(nil)
				client.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				client.EXPECT().IsRevisionPresent(mock.Anything, refSha).Return(true)
				client.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				client.EXPECT().Checkout(mock.Anything, refSha, false, true).Return("", nil)
				return &client, nil
			},
			testResults: func(t *testing.T) {
				t.Helper()
				require.NoError(t, err)
				assert.Len(t, res.Helm.Parameters, 1)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			query := tc.makeQuery()
			service, _, _ := newServiceWithOpt(t, tc.mockOpts, ".")
			service.newGitClient = tc.newGitClient
			appPath, err = filepath.Abs(repoRoot)
			require.NoError(t, err)
			res = apiclient.RepoAppDetailsResponse{}
			err = service.populateHelmAppDetails(t.Context(), &res, appPath, appPath, sha, "main", &query, service.gitRepoPaths, tc.refSourceCommitSHAs, nil)
			tc.testResults(t)
		})
	}
}

// GetAppDetails must resolve and extract OCI $ref sources itself: the service-wide s.ociPaths is
// keyed by repo URL + digest for the OCI client's cache and can never satisfy the normalized-URL
// lookup done when resolving $ref value files.
func Test_populateHelmAppDetailsWithOCIRef(t *testing.T) {
	const ociRepoURL = "oci://foocr.io/values"
	const digest = "sha256:5f2f0e9f7f9b6ee0f0b0a0e0d0c0b0a0900000000000000000000000000000000"

	appPath, err := filepath.Abs("./testdata/my-chart/")
	require.NoError(t, err)
	emptyTempPaths := utilio.NewRandomizedTempPaths(t.TempDir())

	ociRef := func(revision string) *v1alpha1.RefTarget {
		return &v1alpha1.RefTarget{
			Repo:           v1alpha1.Repository{Type: "oci", Repo: ociRepoURL},
			TargetRevision: revision,
		}
	}
	newQuery := func(refSources map[string]*v1alpha1.RefTarget, valueFiles ...string) apiclient.RepoServerAppDetailsQuery {
		return apiclient.RepoServerAppDetailsQuery{
			Repo:       &v1alpha1.Repository{Type: "git", Repo: "https://github.com/foo/bar"},
			Source:     &v1alpha1.ApplicationSource{Helm: &v1alpha1.ApplicationSourceHelm{ValueFiles: valueFiles}},
			RefSources: refSources,
		}
	}
	// extractedDir returns a directory standing in for the extracted OCI artifact.
	extractedDir := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "values.yaml"), []byte("from: oci\n"), 0o644))
		return dir
	}

	t.Run("value file is resolved from the extracted artifact", func(t *testing.T) {
		ociDir := extractedDir(t)
		service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, _ *iomocks.TempPaths) {
			ociClient.EXPECT().ResolveRevision(mock.Anything, "v1.0.0", mock.Anything).Return(digest, nil)
			ociClient.EXPECT().Extract(mock.Anything, digest).Return(ociDir, utilio.NopCloser, nil)
		}, ".")

		q := newQuery(map[string]*v1alpha1.RefTarget{"$values": ociRef("v1.0.0")}, "$values/values.yaml")
		res := apiclient.RepoAppDetailsResponse{}
		require.NoError(t, service.populateHelmAppDetails(t.Context(), &res, appPath, appPath, "sha", "main", &q, emptyTempPaths, nil, nil))
		assert.Equal(t, []*v1alpha1.HelmParameter{{Name: "from", Value: "oci"}}, res.Helm.Parameters)
	})

	t.Run("extracted artifact is released once the request completes", func(t *testing.T) {
		ociDir := extractedDir(t)
		closed := false
		service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, _ *iomocks.TempPaths) {
			ociClient.EXPECT().ResolveRevision(mock.Anything, "v1.0.0", mock.Anything).Return(digest, nil)
			ociClient.EXPECT().Extract(mock.Anything, digest).Return(ociDir, utilio.NewCloser(func() error {
				closed = true
				return nil
			}), nil)
		}, ".")

		q := newQuery(map[string]*v1alpha1.RefTarget{"$values": ociRef("v1.0.0")}, "$values/values.yaml")
		res := apiclient.RepoAppDetailsResponse{}
		require.NoError(t, service.populateHelmAppDetails(t.Context(), &res, appPath, appPath, "sha", "main", &q, emptyTempPaths, nil, nil))
		assert.True(t, closed, "the OCI closer must run before populateHelmAppDetails returns")
	})

	t.Run("a repository referenced twice is extracted once", func(t *testing.T) {
		ociDir := extractedDir(t)
		var ociClient *ocimocks.Client
		service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, c *ocimocks.Client, _ *iomocks.TempPaths) {
			ociClient = c
			c.EXPECT().ResolveRevision(mock.Anything, "v1.0.0", mock.Anything).Return(digest, nil)
			c.EXPECT().Extract(mock.Anything, digest).Return(ociDir, utilio.NopCloser, nil)
		}, ".")

		q := newQuery(map[string]*v1alpha1.RefTarget{"$a": ociRef("v1.0.0"), "$b": ociRef("v1.0.0")}, "$a/values.yaml", "$b/values.yaml")
		res := apiclient.RepoAppDetailsResponse{}
		require.NoError(t, service.populateHelmAppDetails(t.Context(), &res, appPath, appPath, "sha", "main", &q, emptyTempPaths, nil, nil))
		ociClient.AssertNumberOfCalls(t, "Extract", 1)
	})

	t.Run("a repository referenced by tag and by its digest is extracted once", func(t *testing.T) {
		ociDir := extractedDir(t)
		var ociClient *ocimocks.Client
		service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, c *ocimocks.Client, _ *iomocks.TempPaths) {
			ociClient = c
			c.EXPECT().ResolveRevision(mock.Anything, "v1.0.0", mock.Anything).Return(digest, nil)
			c.EXPECT().ResolveRevision(mock.Anything, digest, mock.Anything).Return(digest, nil)
			c.EXPECT().Extract(mock.Anything, digest).Return(ociDir, utilio.NopCloser, nil)
		}, ".")

		q := newQuery(map[string]*v1alpha1.RefTarget{"$a": ociRef("v1.0.0"), "$b": ociRef(digest)}, "$a/values.yaml", "$b/values.yaml")
		res := apiclient.RepoAppDetailsResponse{}
		require.NoError(t, service.populateHelmAppDetails(t.Context(), &res, appPath, appPath, "sha", "main", &q, emptyTempPaths, nil, nil))
		ociClient.AssertNumberOfCalls(t, "Extract", 1)
	})

	t.Run("conflicting revisions for the same repository are rejected", func(t *testing.T) {
		ociDir := extractedDir(t)
		service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, _ *iomocks.TempPaths) {
			ociClient.EXPECT().ResolveRevision(mock.Anything, "v1.0.0", mock.Anything).Return(digest, nil)
			ociClient.EXPECT().ResolveRevision(mock.Anything, "v2.0.0", mock.Anything).Return("sha256:0000000000000000000000000000000000000000000000000000000000000000", nil)
			ociClient.EXPECT().Extract(mock.Anything, digest).Return(ociDir, utilio.NopCloser, nil)
		}, ".")

		q := newQuery(map[string]*v1alpha1.RefTarget{"$a": ociRef("v1.0.0"), "$b": ociRef("v2.0.0")}, "$a/values.yaml", "$b/values.yaml")
		res := apiclient.RepoAppDetailsResponse{}
		err := service.populateHelmAppDetails(t.Context(), &res, appPath, appPath, "sha", "main", &q, emptyTempPaths, nil, nil)
		require.ErrorContains(t, err, "cannot reference multiple revisions for the same repository")
	})

	t.Run("extraction failure is surfaced", func(t *testing.T) {
		service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, _ *iomocks.TempPaths) {
			ociClient.EXPECT().ResolveRevision(mock.Anything, "v1.0.0", mock.Anything).Return(digest, nil)
			ociClient.EXPECT().Extract(mock.Anything, digest).Return("", nil, errors.New("layer digest mismatch"))
		}, ".")

		q := newQuery(map[string]*v1alpha1.RefTarget{"$values": ociRef("v1.0.0")}, "$values/values.yaml")
		res := apiclient.RepoAppDetailsResponse{}
		err := service.populateHelmAppDetails(t.Context(), &res, appPath, appPath, "sha", "main", &q, emptyTempPaths, nil, nil)
		require.ErrorContains(t, err, "failed to extract OCI image")
		// The underlying cause must not leak to the client.
		assert.NotContains(t, err.Error(), "layer digest mismatch")
	})

	t.Run("value file read errors do not leak the extracted artifact path", func(t *testing.T) {
		ociDir := t.TempDir()
		// A directory in place of the value file makes GetParameters fail with the full path in the message.
		require.NoError(t, os.Mkdir(filepath.Join(ociDir, "values.yaml"), 0o755))
		service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, _ *iomocks.TempPaths) {
			ociClient.EXPECT().ResolveRevision(mock.Anything, "v1.0.0", mock.Anything).Return(digest, nil)
			ociClient.EXPECT().Extract(mock.Anything, digest).Return(ociDir, utilio.NopCloser, nil)
		}, ".")

		q := newQuery(map[string]*v1alpha1.RefTarget{"$values": ociRef("v1.0.0")}, "$values/values.yaml")
		res := apiclient.RepoAppDetailsResponse{}
		err := service.populateHelmAppDetails(t.Context(), &res, appPath, appPath, "sha", "main", &q, emptyTempPaths, nil, nil)
		require.ErrorContains(t, err, "failed to read value file")
		assert.NotContains(t, err.Error(), ociDir)
	})

	t.Run("a glob hitting a dangling symlink does not leak the extraction dir", func(t *testing.T) {
		ociDir := extractedDir(t)
		require.NoError(t, os.Symlink("missing.yaml", filepath.Join(ociDir, "broken.yaml")))
		service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, _ *iomocks.TempPaths) {
			ociClient.EXPECT().ResolveRevision(mock.Anything, "v1.0.0", mock.Anything).Return(digest, nil)
			ociClient.EXPECT().Extract(mock.Anything, digest).Return(ociDir, utilio.NopCloser, nil)
		}, ".")

		q := newQuery(map[string]*v1alpha1.RefTarget{"$values": ociRef("v1.0.0")}, "$values/*.yaml")
		res := apiclient.RepoAppDetailsResponse{}
		err := service.populateHelmAppDetails(t.Context(), &res, appPath, appPath, "sha", "main", &q, emptyTempPaths, nil, nil)
		require.ErrorContains(t, err, "error resolving symlink for glob match")
		assert.NotContains(t, err.Error(), ociDir)
	})

	t.Run("an OCI ref that is not referenced by any value file is not extracted", func(t *testing.T) {
		service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, _ *iomocks.TempPaths) {
			// No OCI expectations: touching the registry here would fail the test.
		}, ".")

		q := newQuery(map[string]*v1alpha1.RefTarget{"$values": ociRef("v1.0.0")}, "my-chart-values.yaml")
		res := apiclient.RepoAppDetailsResponse{}
		require.NoError(t, service.populateHelmAppDetails(t.Context(), &res, appPath, appPath, "sha", "main", &q, emptyTempPaths, nil, nil))
	})
}

// TestGetAppDetails_OCIRefResolvedAtConfiguredRevision is a regression test for the full GetAppDetails
// path with the cache enabled, which is how the repository API calls it. The app-details cache key
// builder used to overwrite the shared RefTarget.TargetRevision in place (with "" because GetAppDetails
// passes no resolved revisions), so the OCI $ref was then re-resolved at an empty revision instead of
// the configured one. populateHelmAppDetails-level tests bypass the cache and cannot catch this.
func TestGetAppDetails_OCIRefResolvedAtConfiguredRevision(t *testing.T) {
	root, err := filepath.Abs("./testdata/my-chart")
	require.NoError(t, err)
	ociDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ociDir, "values.yaml"), []byte("from: oci\n"), 0o644))

	const digest = "sha256:5f2f0e9f7f9b6ee0f0b0a0e0d0c0b0a0900000000000000000000000000000000"
	primarySHA := "632039659e542ed7de0c170a4fcc1c571b288fc0"
	service, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
		gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
		gitClient.EXPECT().LsRemote(mock.Anything).Return(primarySHA, nil)
		gitClient.EXPECT().CommitSHA(mock.Anything).Return(primarySHA, nil)
		gitClient.EXPECT().Root().Return(root)
		gitClient.EXPECT().RepoURL().Return("https://github.com/foo/bar")
		gitClient.EXPECT().IsAnnotatedTag(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().VerifyCommitSignature(mock.Anything, mock.Anything).Return("", nil)

		// Only the configured revision may be resolved. Resolving "" (or anything else) fails the test.
		ociClient.EXPECT().ResolveRevision(mock.Anything, "v1.0.0", mock.Anything).Return(digest, nil)
		ociClient.EXPECT().Extract(mock.Anything, digest).Return(ociDir, utilio.NopCloser, nil)

		paths.EXPECT().Add(mock.Anything, mock.Anything).Return()
		paths.EXPECT().GetPath(mock.Anything).Return(root, nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(root)
		paths.EXPECT().GetPaths().Return(map[string]string{"fake-nonce": root})
	}, root)

	refSources := map[string]*v1alpha1.RefTarget{
		"$values": {Repo: v1alpha1.Repository{Type: "oci", Repo: "oci://foocr.io/values"}, TargetRevision: "v1.0.0"},
	}
	res, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
		Repo:       &v1alpha1.Repository{Type: "git", Repo: "https://github.com/foo/bar"},
		Source:     &v1alpha1.ApplicationSource{Path: ".", TargetRevision: "main", Helm: &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$values/values.yaml"}}},
		RefSources: refSources,
		// NoCache is deliberately false: this is how server/repository calls GetAppDetails.
	})
	require.NoError(t, err)
	assert.Equal(t, []*v1alpha1.HelmParameter{{Name: "from", Value: "oci"}}, res.Helm.Parameters)
	assert.Equal(t, "v1.0.0", refSources["$values"].TargetRevision, "the request's RefTarget must not be mutated")
}

// TestGetAppDetails_OCIRefMovedTagInvalidatesCache is a regression test: the app-details cache key
// used to ignore the resolved ref revisions, so once a response was cached, moving the referenced
// OCI tag to a new digest kept returning the stale Helm parameters.
func TestGetAppDetails_OCIRefMovedTagInvalidatesCache(t *testing.T) {
	root, err := filepath.Abs("./testdata/my-chart")
	require.NoError(t, err)
	ociDirV1 := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ociDirV1, "values.yaml"), []byte("from: first\n"), 0o644))
	ociDirV2 := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(ociDirV2, "values.yaml"), []byte("from: second\n"), 0o644))

	const digestV1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	const digestV2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	primarySHA := "632039659e542ed7de0c170a4fcc1c571b288fc0"
	service, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
		gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
		gitClient.EXPECT().LsRemote(mock.Anything).Return(primarySHA, nil)
		gitClient.EXPECT().CommitSHA(mock.Anything).Return(primarySHA, nil)
		gitClient.EXPECT().Root().Return(root)
		gitClient.EXPECT().RepoURL().Return("https://github.com/foo/bar")
		gitClient.EXPECT().IsAnnotatedTag(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().VerifyCommitSignature(mock.Anything, mock.Anything).Return("", nil)

		// Each GetAppDetails call resolves the ref exactly once, for the cache key; extraction reuses
		// that digest. The tag points at digestV1 for the first call and digestV2 for the second.
		ociClient.EXPECT().ResolveRevision(mock.Anything, "v1.0.0", mock.Anything).Return(digestV1, nil).Once()
		ociClient.EXPECT().ResolveRevision(mock.Anything, "v1.0.0", mock.Anything).Return(digestV2, nil).Once()
		ociClient.EXPECT().Extract(mock.Anything, digestV1).Return(ociDirV1, utilio.NopCloser, nil).Once()
		ociClient.EXPECT().Extract(mock.Anything, digestV2).Return(ociDirV2, utilio.NopCloser, nil).Once()

		paths.EXPECT().Add(mock.Anything, mock.Anything).Return()
		paths.EXPECT().GetPath(mock.Anything).Return(root, nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(root)
		paths.EXPECT().GetPaths().Return(map[string]string{"fake-nonce": root})
	}, root)

	newQuery := func() *apiclient.RepoServerAppDetailsQuery {
		return &apiclient.RepoServerAppDetailsQuery{
			Repo:   &v1alpha1.Repository{Type: "git", Repo: "https://github.com/foo/bar"},
			Source: &v1alpha1.ApplicationSource{Path: ".", TargetRevision: "main", Helm: &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$values/values.yaml"}}},
			RefSources: map[string]*v1alpha1.RefTarget{
				"$values": {Repo: v1alpha1.Repository{Type: "oci", Repo: "oci://foocr.io/values"}, TargetRevision: "v1.0.0"},
			},
		}
	}

	res, err := service.GetAppDetails(t.Context(), newQuery())
	require.NoError(t, err)
	assert.Equal(t, []*v1alpha1.HelmParameter{{Name: "from", Value: "first"}}, res.Helm.Parameters)

	// The tag now resolves to a different digest: the cached entry must not be served.
	res, err = service.GetAppDetails(t.Context(), newQuery())
	require.NoError(t, err)
	assert.Equal(t, []*v1alpha1.HelmParameter{{Name: "from", Value: "second"}}, res.Helm.Parameters)
}

func Test_populateHelmAppDetails_values_symlinks(t *testing.T) {
	service := newService(t, ".")
	sha := "632039659e542ed7de0c170a4fcc1c571b288fc0"
	emptyTempPaths := utilio.NewRandomizedTempPaths(t.TempDir())
	t.Run("inbound", func(t *testing.T) {
		res := apiclient.RepoAppDetailsResponse{}
		q := apiclient.RepoServerAppDetailsQuery{Repo: &v1alpha1.Repository{}, Source: &v1alpha1.ApplicationSource{}}
		err := service.populateHelmAppDetails(t.Context(), &res, "./testdata/in-bounds-values-file-link/", "./testdata/in-bounds-values-file-link/", "dummy_sha", "main", &q, emptyTempPaths, nil, nil)
		require.NoError(t, err)
		assert.NotEmpty(t, res.Helm.Values)
		assert.NotEmpty(t, res.Helm.Parameters)
	})

	t.Run("out of bounds", func(t *testing.T) {
		res := apiclient.RepoAppDetailsResponse{}
		q := apiclient.RepoServerAppDetailsQuery{Repo: &v1alpha1.Repository{}, Source: &v1alpha1.ApplicationSource{}}
		err := service.populateHelmAppDetails(t.Context(), &res, "./testdata/out-of-bounds-values-file-link/", "./testdata/out-of-bounds-values-file-link/", sha, "main", &q, emptyTempPaths, nil, nil)
		require.NoError(t, err)
		assert.Empty(t, res.Helm.Values)
		assert.Empty(t, res.Helm.Parameters)
	})
}

func TestGetHelmRepos_OCIHelmDependenciesWithHelmRepo(t *testing.T) {
	q := apiclient.ManifestRequest{Repos: []*v1alpha1.Repository{}, HelmRepoCreds: []*v1alpha1.RepoCreds{
		{URL: "example.com", Username: "test", Password: "test", EnableOCI: true},
	}}

	helmRepos, err := getHelmRepos("./testdata/oci-dependencies", q.Repos, q.HelmRepoCreds)
	require.NoError(t, err)

	assert.Len(t, helmRepos, 1)
	assert.Equal(t, "test", helmRepos[0].GetUsername())
	assert.True(t, helmRepos[0].EnableOci)
	assert.Equal(t, "example.com/myrepo", helmRepos[0].Repo)
}

func TestGetHelmRepos_OCIHelmDependenciesWithRepo(t *testing.T) {
	q := apiclient.ManifestRequest{Repos: []*v1alpha1.Repository{{Repo: "example.com", Username: "test", Password: "test", EnableOCI: true}}, HelmRepoCreds: []*v1alpha1.RepoCreds{}}

	helmRepos, err := getHelmRepos("./testdata/oci-dependencies", q.Repos, q.HelmRepoCreds)
	require.NoError(t, err)

	assert.Len(t, helmRepos, 1)
	assert.Equal(t, "test", helmRepos[0].GetUsername())
	assert.True(t, helmRepos[0].EnableOci)
	assert.Equal(t, "example.com/myrepo", helmRepos[0].Repo)
}

// https://github.com/argoproj/argo-cd/security/advisories/GHSA-94mc-2ch7-r5r5
// Only the repositories a chart's dependencies reference may be added to Helm,
// so that one broken registered repository can't break other charts' dependency builds.
func TestGetHelmRepos_ExcludesUnrelatedRepos(t *testing.T) {
	q := apiclient.ManifestRequest{Repos: []*v1alpha1.Repository{
		{Repo: "example.com", Username: "test", Password: "test", EnableOCI: true},
		{Repo: "https://unrelated.example.com/charts", Name: "unrelated", Type: "helm"},
		{Repo: "https://other-team.example.com/charts", Name: "unrelated", Type: "helm"},
	}, HelmRepoCreds: []*v1alpha1.RepoCreds{}}

	helmRepos, err := getHelmRepos("./testdata/oci-dependencies", q.Repos, q.HelmRepoCreds)
	require.NoError(t, err)

	require.Len(t, helmRepos, 1)
	assert.Equal(t, "example.com/myrepo", helmRepos[0].Repo)
}

func TestGetHelmRepos_OCIDependenciesWithHelmRepo(t *testing.T) {
	q := apiclient.ManifestRequest{Repos: []*v1alpha1.Repository{}, HelmRepoCreds: []*v1alpha1.RepoCreds{
		{URL: "oci://example.com", Username: "test", Password: "test", Type: "oci"},
	}}

	helmRepos, err := getHelmRepos("./testdata/oci-dependencies", q.Repos, q.HelmRepoCreds)
	require.NoError(t, err)

	assert.Len(t, helmRepos, 1)
	assert.Equal(t, "test", helmRepos[0].GetUsername())
	assert.True(t, helmRepos[0].EnableOci)
	assert.Equal(t, "example.com/myrepo", helmRepos[0].Repo)
}

func TestGetHelmRepos_OCIDependenciesWithRepo(t *testing.T) {
	q := apiclient.ManifestRequest{Repos: []*v1alpha1.Repository{{Repo: "oci://example.com", Username: "test", Password: "test", Type: "oci"}}, HelmRepoCreds: []*v1alpha1.RepoCreds{}}

	helmRepos, err := getHelmRepos("./testdata/oci-dependencies", q.Repos, q.HelmRepoCreds)
	require.NoError(t, err)

	assert.Len(t, helmRepos, 1)
	assert.Equal(t, "test", helmRepos[0].GetUsername())
	assert.True(t, helmRepos[0].EnableOci)
	assert.Equal(t, "example.com/myrepo", helmRepos[0].Repo)
}

func TestGetHelmRepo_NamedRepos(t *testing.T) {
	q := apiclient.ManifestRequest{
		Repos: []*v1alpha1.Repository{{
			Name:     "custom-repo",
			Repo:     "https://example.com",
			Username: "test",
		}},
	}

	helmRepos, err := getHelmRepos("./testdata/helm-with-dependencies", q.Repos, q.HelmRepoCreds)
	require.NoError(t, err)

	assert.Len(t, helmRepos, 1)
	assert.Equal(t, "test", helmRepos[0].GetUsername())
	assert.Equal(t, "https://example.com", helmRepos[0].Repo)
}

func TestGetHelmRepo_NamedReposAlias(t *testing.T) {
	q := apiclient.ManifestRequest{
		Repos: []*v1alpha1.Repository{{
			Name:     "custom-repo-alias",
			Repo:     "https://example.com",
			Username: "test-alias",
		}},
	}

	helmRepos, err := getHelmRepos("./testdata/helm-with-dependencies-alias", q.Repos, q.HelmRepoCreds)
	require.NoError(t, err)

	assert.Len(t, helmRepos, 1)
	assert.Equal(t, "test-alias", helmRepos[0].GetUsername())
	assert.Equal(t, "https://example.com", helmRepos[0].Repo)
}

func TestErrorGetGitDirectories(t *testing.T) {
	// test not using the cache
	root := "./testdata/git-files-dirs"

	type fields struct {
		service *Service
	}
	type args struct {
		ctx     context.Context
		request *apiclient.GitDirectoriesRequest
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    *apiclient.GitDirectoriesResponse
		wantErr assert.ErrorAssertionFunc
	}{
		{name: "InvalidRepo", fields: fields{service: newService(t, ".")}, args: args{
			ctx: t.Context(),
			request: &apiclient.GitDirectoriesRequest{
				Repo:             nil,
				SubmoduleEnabled: false,
				Revision:         "HEAD",
			},
		}, want: nil, wantErr: assert.Error},
		{name: "InvalidResolveRevision", fields: fields{service: func() *Service {
			s, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				gitClient.EXPECT().LsRemote(mock.Anything).Return("", errors.New("ah error"))
				gitClient.EXPECT().Root().Return(root)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
			}, ".")
			return s
		}()}, args: args{
			ctx: t.Context(),
			request: &apiclient.GitDirectoriesRequest{
				Repo:             &v1alpha1.Repository{Repo: "not-a-valid-url"},
				SubmoduleEnabled: false,
				Revision:         "sadfsadf",
			},
		}, want: nil, wantErr: assert.Error},
		{name: "ErrorListingSignatures", fields: fields{service: func() *Service {
			s, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				gitClient.EXPECT().LsRemote(mock.Anything).Return("", errors.New("ah error"))
				gitClient.EXPECT().LsSignatures(mock.Anything, mock.Anything, mock.Anything).Return([]git.RevisionSignatureInfo{}, "", errors.New("the thing have exploded"))
				gitClient.EXPECT().Root().Return(root)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
			}, ".")
			return s
		}()}, args: args{
			ctx: t.Context(),
			request: &apiclient.GitDirectoriesRequest{
				Repo:             &v1alpha1.Repository{Repo: "not-a-valid-url"},
				SubmoduleEnabled: false,
				Revision:         "sadfsadf",
				SourceIntegrity:  sourceIntegrityReqStrict,
			},
		}, want: nil, wantErr: assert.Error},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.fields.service
			got, err := s.GetGitDirectories(tt.args.ctx, tt.args.request)
			if !tt.wantErr(t, err, fmt.Sprintf("GetGitDirectories(%v, %v)", tt.args.ctx, tt.args.request)) {
				return
			}
			assert.Equalf(t, tt.want, got, "GetGitDirectories(%v, %v)", tt.args.ctx, tt.args.request)
		})
	}
}

func TestGetGitDirectories(t *testing.T) {
	// test not using the cache
	root := "./testdata/git-files-dirs"
	s, _, cacheMocks := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
		gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return("", nil)
		gitClient.EXPECT().LsRemote("HEAD").Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
		gitClient.EXPECT().Root().Return(root)
		paths.EXPECT().GetPath(mock.Anything).Return(root, nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(root)
	}, root)
	dirRequest := &apiclient.GitDirectoriesRequest{
		Repo:             &v1alpha1.Repository{Repo: "a-url.com"},
		SubmoduleEnabled: false,
		Revision:         "HEAD",
	}
	directories, err := s.GetGitDirectories(t.Context(), dirRequest)
	require.NoError(t, err)
	assert.ElementsMatch(t, directories.GetPaths(), []string{"app", "app/bar", "app/foo/bar", "somedir", "app/foo"})

	// do the same request again to use the cache
	// we only allow CheckOut to be called once in the mock
	directories, err = s.GetGitDirectories(t.Context(), dirRequest)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"app", "app/bar", "app/foo/bar", "somedir", "app/foo"}, directories.GetPaths())
	cacheMocks.mockCache.AssertCacheCalledTimes(t, &repositorymocks.CacheCallCounts{
		ExternalSets: 1,
		ExternalGets: 2,
	})
}

func TestGetGitDirectoriesWithHiddenDirSupported(t *testing.T) {
	// test not using the cache
	root := "./testdata/git-files-dirs"
	s, _, cacheMocks := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
		gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return("", nil)
		gitClient.EXPECT().LsRemote("HEAD").Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
		gitClient.EXPECT().Root().Return(root)
		paths.EXPECT().GetPath(mock.Anything).Return(root, nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(root)
	}, root)
	s.initConstants.IncludeHiddenDirectories = true
	dirRequest := &apiclient.GitDirectoriesRequest{
		Repo:             &v1alpha1.Repository{Repo: "a-url.com"},
		SubmoduleEnabled: false,
		Revision:         "HEAD",
	}
	directories, err := s.GetGitDirectories(t.Context(), dirRequest)
	require.NoError(t, err)
	assert.ElementsMatch(t, directories.GetPaths(), []string{"app", "app/bar", "app/foo/bar", "somedir", "app/foo", "app/bar/.hidden"})

	// do the same request again to use the cache
	// we only allow CheckOut to be called once in the mock
	directories, err = s.GetGitDirectories(t.Context(), dirRequest)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"app", "app/bar", "app/foo/bar", "somedir", "app/foo", "app/bar/.hidden"}, directories.GetPaths())
	cacheMocks.mockCache.AssertCacheCalledTimes(t, &repositorymocks.CacheCallCounts{
		ExternalSets: 1,
		ExternalGets: 2,
	})
}

func TestErrorGetGitFiles(t *testing.T) {
	// test not using the cache
	root := ""

	type fields struct {
		service *Service
	}
	type args struct {
		ctx     context.Context
		request *apiclient.GitFilesRequest
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    *apiclient.GitFilesResponse
		wantErr assert.ErrorAssertionFunc
	}{
		{name: "InvalidRepo", fields: fields{service: newService(t, ".")}, args: args{
			ctx: t.Context(),
			request: &apiclient.GitFilesRequest{
				Repo:             nil,
				SubmoduleEnabled: false,
				Revision:         "HEAD",
			},
		}, want: nil, wantErr: assert.Error},
		{name: "InvalidResolveRevision", fields: fields{service: func() *Service {
			s, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				gitClient.EXPECT().LsRemote(mock.Anything).Return("", errors.New("ah error"))
				gitClient.EXPECT().Root().Return(root)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
			}, ".")
			return s
		}()}, args: args{
			ctx: t.Context(),
			request: &apiclient.GitFilesRequest{
				Repo:             &v1alpha1.Repository{Repo: "not-a-valid-url"},
				SubmoduleEnabled: false,
				Revision:         "sadfsadf",
			},
		}, want: nil, wantErr: assert.Error},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.fields.service
			got, err := s.GetGitFiles(tt.args.ctx, tt.args.request)
			if !tt.wantErr(t, err, fmt.Sprintf("GetGitFiles(%v, %v)", tt.args.ctx, tt.args.request)) {
				return
			}
			assert.Equalf(t, tt.want, got, "GetGitFiles(%v, %v)", tt.args.ctx, tt.args.request)
		})
	}
}

func TestGetGitFiles(t *testing.T) {
	// test not using the cache
	files := []string{
		"./testdata/git-files-dirs/somedir/config.yaml",
		"./testdata/git-files-dirs/config.yaml", "./testdata/git-files-dirs/config.yaml", "./testdata/git-files-dirs/app/foo/bar/config.yaml",
	}
	root := ""
	s, _, cacheMocks := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
		gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return("", nil)
		gitClient.EXPECT().LsRemote("HEAD").Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
		gitClient.EXPECT().Root().Return(root)
		gitClient.EXPECT().LsFiles(mock.Anything, mock.Anything, mock.Anything).Once().Return(files, nil)
		paths.EXPECT().GetPath(mock.Anything).Return(root, nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(root)
	}, root)
	filesRequest := &apiclient.GitFilesRequest{
		Repo:             &v1alpha1.Repository{Repo: "a-url.com"},
		SubmoduleEnabled: false,
		Revision:         "HEAD",
	}

	// expected map
	expected := make(map[string][]byte)
	for _, filePath := range files {
		fileContents, err := os.ReadFile(filePath)
		require.NoError(t, err)
		expected[filePath] = fileContents
	}

	fileResponse, err := s.GetGitFiles(t.Context(), filesRequest)
	require.NoError(t, err)
	assert.Equal(t, expected, fileResponse.GetMap())

	// do the same request again to use the cache
	// we only allow LsFiles to be called once in the mock
	fileResponse, err = s.GetGitFiles(t.Context(), filesRequest)
	require.NoError(t, err)
	assert.Equal(t, expected, fileResponse.GetMap())
	cacheMocks.mockCache.AssertCacheCalledTimes(t, &repositorymocks.CacheCallCounts{
		ExternalSets: 1,
		ExternalGets: 2,
	})
}

func TestErrorUpdateRevisionForPaths(t *testing.T) {
	// test not using the cache
	root := ""

	type fields struct {
		service *Service
	}
	type args struct {
		ctx     context.Context
		request *apiclient.UpdateRevisionForPathsRequest
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    *apiclient.UpdateRevisionForPathsResponse
		wantErr assert.ErrorAssertionFunc
	}{
		{name: "InvalidRepo", fields: fields{service: newService(t, ".")}, args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo:           nil,
				Revision:       "HEAD",
				SyncedRevision: "sadfsadf",
				Paths:          []string{"."},
			},
		}, want: nil, wantErr: assert.Error},
		{name: "InvalidResolveRevision", fields: fields{service: func() *Service {
			s, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				gitClient.EXPECT().LsRemote(mock.Anything).Return("", errors.New("ah error"))
				gitClient.EXPECT().Root().Return(root)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
			}, ".")
			return s
		}()}, args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo:           &v1alpha1.Repository{Repo: "not-a-valid-url", Type: "git"},
				Revision:       "sadfsadf",
				SyncedRevision: "HEAD",
				Paths:          []string{"."},
			},
		}, want: nil, wantErr: assert.Error},
		{name: "InvalidResolveSyncedRevision", fields: fields{service: func() *Service {
			s, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				gitClient.EXPECT().LsRemote("HEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
				gitClient.EXPECT().LsRemote(mock.Anything).Return("", errors.New("ah error"))
				gitClient.EXPECT().Root().Return(root)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
			}, ".")
			return s
		}()}, args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo:           &v1alpha1.Repository{Repo: "not-a-valid-url", Type: "git"},
				Revision:       "HEAD",
				SyncedRevision: "sadfsadf",
				Paths:          []string{"."},
			},
		}, want: nil, wantErr: assert.Error},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.fields.service
			got, err := s.UpdateRevisionForPaths(tt.args.ctx, tt.args.request)
			if !tt.wantErr(t, err, fmt.Sprintf("UpdateRevisionForPaths(%v, %v)", tt.args.ctx, tt.args.request)) {
				return
			}
			assert.Equalf(t, tt.want, got, "UpdateRevisionForPaths(%v, %v)", tt.args.ctx, tt.args.request)
		})
	}
}

func TestUpdateRevisionForPaths(t *testing.T) {
	type fields struct {
		service *Service
		cache   *repoCacheMocks
	}
	type args struct {
		ctx     context.Context
		request *apiclient.UpdateRevisionForPathsRequest
	}
	type cacheHit struct {
		revision         string
		previousRevision string
	}
	tests := []struct {
		name           string
		fields         fields
		args           args
		want           *apiclient.UpdateRevisionForPathsResponse
		wantErr        assert.ErrorAssertionFunc
		cacheHit       *cacheHit
		cacheCallCount *repositorymocks.CacheCallCounts
	}{
		{name: "NoPathAbort", fields: func() fields {
			s, _, c := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, _ *iomocks.TempPaths) {
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo:           &v1alpha1.Repository{Repo: "a-url.com", Type: "git"},
				Revision:       "",
				SyncedRevision: "",
				Paths:          []string{},
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{Changes: true}, wantErr: assert.NoError},
		{name: "OCIRepoWithEmptyTypeShortCircuits", fields: func() fields {
			// Regression test: empty Type on an oci:// repo URL must not be normalized to "git",
			// otherwise the call falls through to git LsRemote and fails with
			// "unsupported scheme oci".
			s, _, c := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, _ *iomocks.TempPaths) {
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo:           &v1alpha1.Repository{Repo: "oci://example.com/foo"},
				Revision:       "1.0.0",
				SyncedRevision: "0.9.0",
				Paths:          []string{"."},
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{}, wantErr: assert.NoError},
		{name: "SameResolvedRevisionAbort", fields: func() fields {
			s, _, c := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				gitClient.EXPECT().LsRemote("HEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
				gitClient.EXPECT().LsRemote("SYNCEDHEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo:           &v1alpha1.Repository{Repo: "a-url.com", Type: "git"},
				Revision:       "HEAD",
				SyncedRevision: "SYNCEDHEAD",
				Paths:          []string{"."},
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{
			Revision: "632039659e542ed7de0c170a4fcc1c571b288fc0",
		}, wantErr: assert.NoError, cacheCallCount: &repositorymocks.CacheCallCounts{
			ExternalRenames: 0,
			ExternalGets:    0,
			ExternalSets:    0,
		}},
		{name: "ChangedFilesDoNothing", fields: func() fields {
			s, _, c := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().Init().Return(nil)
				gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "632039659e542ed7de0c170a4fcc1c571b288fc0").Once().Return(false)
				gitClient.EXPECT().Checkout(mock.Anything, "632039659e542ed7de0c170a4fcc1c571b288fc0", mock.Anything, mock.Anything).Once().Return("", nil)
				// fetch
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "1e67a504d03def3a6a1125d934cb511680f72555").Once().Return(false)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "1e67a504d03def3a6a1125d934cb511680f72555").Once().Return(true)
				gitClient.EXPECT().LsRemote("HEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
				gitClient.EXPECT().LsRemote("SYNCEDHEAD").Once().Return("1e67a504d03def3a6a1125d934cb511680f72555", nil)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
				gitClient.EXPECT().Root().Return("")
				gitClient.EXPECT().ChangedFiles(mock.Anything, mock.Anything, mock.Anything).Return([]string{"app.yaml"}, nil)
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo:           &v1alpha1.Repository{Repo: "a-url.com", Type: "git"},
				Revision:       "HEAD",
				SyncedRevision: "SYNCEDHEAD",
				Paths:          []string{"."},
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{
			Revision: "632039659e542ed7de0c170a4fcc1c571b288fc0",
			Changes:  true,
		}, wantErr: assert.NoError, cacheCallCount: &repositorymocks.CacheCallCounts{
			ExternalRenames: 0,
			ExternalGets:    1,
			ExternalSets:    1,
		}},
		{name: "NoChangesUpdateCache", fields: func() fields {
			s, _, c := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().Init().Return(nil)
				gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "632039659e542ed7de0c170a4fcc1c571b288fc0").Once().Return(false)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "1e67a504d03def3a6a1125d934cb511680f72555").Once().Return(false)
				// fetch
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "1e67a504d03def3a6a1125d934cb511680f72555").Once().Return(true)
				gitClient.EXPECT().LsRemote("HEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
				gitClient.EXPECT().LsRemote("SYNCEDHEAD").Once().Return("1e67a504d03def3a6a1125d934cb511680f72555", nil)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
				gitClient.EXPECT().Root().Return("")
				gitClient.EXPECT().ChangedFiles(mock.Anything, mock.Anything, mock.Anything).Return([]string{}, nil)
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo:              &v1alpha1.Repository{Repo: "a-url.com", Type: "git"},
				Revision:          "HEAD",
				SyncedRevision:    "SYNCEDHEAD",
				Paths:             []string{"."},
				AppLabelKey:       "app.kubernetes.io/name",
				AppName:           "no-change-update-cache",
				Namespace:         "default",
				TrackingMethod:    "annotation+label",
				ApplicationSource: &v1alpha1.ApplicationSource{Path: "."},
				KubeVersion:       "v1.16.0",
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{
			Revision: "632039659e542ed7de0c170a4fcc1c571b288fc0", Changes: false,
		}, wantErr: assert.NoError, cacheHit: &cacheHit{
			previousRevision: "1e67a504d03def3a6a1125d934cb511680f72555",
			revision:         "632039659e542ed7de0c170a4fcc1c571b288fc0",
		}, cacheCallCount: &repositorymocks.CacheCallCounts{
			ExternalRenames: 1,
			ExternalGets:    1,
			ExternalSets:    1,
		}},
		{name: "NoChangesHelmMultiSourceUpdateCache", fields: func() fields {
			s, _, c := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().Init().Return(nil)
				gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "632039659e542ed7de0c170a4fcc1c571b288fc0").Once().Return(false)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				// fetch
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "1e67a504d03def3a6a1125d934cb511680f72555").Once().Return(true)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().LsRemote("HEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
				gitClient.EXPECT().LsRemote("SYNCEDHEAD").Once().Return("1e67a504d03def3a6a1125d934cb511680f72555", nil)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
				gitClient.EXPECT().Root().Return("")
				gitClient.EXPECT().ChangedFiles(mock.Anything, mock.Anything, mock.Anything).Return([]string{}, nil)
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo:              &v1alpha1.Repository{Repo: "a-url.com", Type: "git"},
				Revision:          "HEAD",
				SyncedRevision:    "SYNCEDHEAD",
				Paths:             []string{"."},
				AppLabelKey:       "app.kubernetes.io/name",
				AppName:           "no-change-update-cache",
				Namespace:         "default",
				TrackingMethod:    "annotation+label",
				ApplicationSource: &v1alpha1.ApplicationSource{Path: ".", Helm: &v1alpha1.ApplicationSourceHelm{ReleaseName: "test"}},
				KubeVersion:       "v1.16.0",

				HasMultipleSources: true,
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{
			Revision: "632039659e542ed7de0c170a4fcc1c571b288fc0", Changes: false,
		}, wantErr: assert.NoError, cacheHit: &cacheHit{
			previousRevision: "1e67a504d03def3a6a1125d934cb511680f72555",
			revision:         "632039659e542ed7de0c170a4fcc1c571b288fc0",
		}, cacheCallCount: &repositorymocks.CacheCallCounts{
			ExternalRenames: 1,
			ExternalGets:    1,
			ExternalSets:    1,
		}},
		{name: "NoChangesHelmWithRefMultiSourceUpdateCache", fields: func() fields {
			s, _, c := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().Init().Return(nil)
				gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "632039659e542ed7de0c170a4fcc1c571b288fc0").Once().Return(false)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				// fetch
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "1e67a504d03def3a6a1125d934cb511680f72555").Once().Return(true)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "732039659e542ed7de0c170a4fcc1c571b288fc1").Once().Return(true)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "2e67a504d03def3a6a1125d934cb511680f72554").Once().Return(true)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().LsRemote("HEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
				gitClient.EXPECT().LsRemote("SYNCEDHEAD").Once().Return("1e67a504d03def3a6a1125d934cb511680f72555", nil)
				gitClient.EXPECT().LsRemote("HEAD-1").Once().Return("732039659e542ed7de0c170a4fcc1c571b288fc1", nil)
				gitClient.EXPECT().LsRemote("SYNCEDHEAD-1").Once().Return("2e67a504d03def3a6a1125d934cb511680f72554", nil)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
				gitClient.EXPECT().Root().Return("")
				gitClient.EXPECT().ChangedFiles(mock.Anything, mock.Anything, mock.Anything).Return([]string{}, nil)
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo: &v1alpha1.Repository{Repo: "url.com", Type: "helm"},
				RefSources: v1alpha1.RefTargetRevisionMapping{
					"$values":   {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "HEAD"},
					"$values_2": {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "HEAD-1"},
				},
				SyncedRefSources: v1alpha1.RefTargetRevisionMapping{
					"$values":   {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "SYNCEDHEAD"},
					"$values_2": {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "SYNCEDHEAD-1"},
				},
				Revision:           "0.0.1",
				SyncedRevision:     "0.0.1",
				Paths:              []string{"."},
				AppLabelKey:        "app.kubernetes.io/name",
				AppName:            "no-change-update-cache",
				Namespace:          "default",
				TrackingMethod:     "annotation+label",
				ApplicationSource:  &v1alpha1.ApplicationSource{Path: ".", Helm: &v1alpha1.ApplicationSourceHelm{ReleaseName: "test", ValueFiles: []string{"$values/path", "$values_2/path"}}},
				KubeVersion:        "v1.16.0",
				HasMultipleSources: true,
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{
			Revision: "0.0.1", Changes: false,
		}, wantErr: assert.NoError, cacheHit: &cacheHit{
			previousRevision: "0.0.1",
			revision:         "0.0.1",
		}, cacheCallCount: &repositorymocks.CacheCallCounts{
			ExternalRenames: 1,
			ExternalGets:    2,
			ExternalSets:    2,
		}},
		{name: "NoChangesHelmWithRefMultiSource_IgnoreUnusedRef", fields: func() fields {
			s, _, c := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().Init().Return(nil)
				gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "632039659e542ed7de0c170a4fcc1c571b288fc0").Once().Return(false)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				// fetch
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "1e67a504d03def3a6a1125d934cb511680f72555").Once().Return(true)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "732039659e542ed7de0c170a4fcc1c571b288fc1").Once().Return(true)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "2e67a504d03def3a6a1125d934cb511680f72554").Once().Return(true)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().LsRemote("HEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
				gitClient.EXPECT().LsRemote("SYNCEDHEAD").Once().Return("1e67a504d03def3a6a1125d934cb511680f72555", nil)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
				gitClient.EXPECT().Root().Return("")
				gitClient.EXPECT().ChangedFiles(mock.Anything, mock.Anything, mock.Anything).Return([]string{}, nil)
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo: &v1alpha1.Repository{Repo: "url.com", Type: "helm"},
				RefSources: v1alpha1.RefTargetRevisionMapping{
					"$values":   {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "HEAD"},
					"$values_2": {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "HEAD-1"},
				},
				SyncedRefSources: v1alpha1.RefTargetRevisionMapping{
					"$values":   {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "SYNCEDHEAD"},
					"$values_2": {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "SYNCEDHEAD-1"},
				},
				Revision:           "0.0.1",
				SyncedRevision:     "0.0.1",
				Paths:              []string{"."},
				AppLabelKey:        "app.kubernetes.io/name",
				AppName:            "no-change-update-cache",
				Namespace:          "default",
				TrackingMethod:     "annotation+label",
				ApplicationSource:  &v1alpha1.ApplicationSource{Path: ".", Helm: &v1alpha1.ApplicationSourceHelm{ReleaseName: "test", ValueFiles: []string{"$values/path"}}},
				KubeVersion:        "v1.16.0",
				HasMultipleSources: true,
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{
			Revision: "0.0.1", Changes: false,
		}, wantErr: assert.NoError, cacheHit: &cacheHit{
			previousRevision: "0.0.1",
			revision:         "0.0.1",
		}, cacheCallCount: &repositorymocks.CacheCallCounts{
			ExternalRenames: 1,
			ExternalGets:    1,
			ExternalSets:    1,
		}},
		{name: "NoChangesHelmWithRefMultiSource_UndefinedRef", fields: func() fields {
			s, _, c := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().Init().Return(nil)
				gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "632039659e542ed7de0c170a4fcc1c571b288fc0").Once().Return(false)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				// fetch
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "1e67a504d03def3a6a1125d934cb511680f72555").Once().Return(true)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "732039659e542ed7de0c170a4fcc1c571b288fc1").Once().Return(true)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "2e67a504d03def3a6a1125d934cb511680f72554").Once().Return(true)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().LsRemote("HEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
				gitClient.EXPECT().LsRemote("SYNCEDHEAD").Once().Return("1e67a504d03def3a6a1125d934cb511680f72555", nil)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
				gitClient.EXPECT().Root().Return("")
				gitClient.EXPECT().ChangedFiles(mock.Anything, mock.Anything, mock.Anything).Return([]string{}, nil)
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo: &v1alpha1.Repository{Repo: "url.com", Type: "helm"},
				RefSources: v1alpha1.RefTargetRevisionMapping{
					"$values":   {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "HEAD"},
					"$values_2": {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "HEAD-1"},
				},
				SyncedRefSources: v1alpha1.RefTargetRevisionMapping{
					"$values":   {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "SYNCEDHEAD"},
					"$values_2": {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "SYNCEDHEAD-1"},
				},
				Revision:           "0.0.1",
				SyncedRevision:     "0.0.1",
				Paths:              []string{"."},
				AppLabelKey:        "app.kubernetes.io/name",
				AppName:            "no-change-update-cache",
				Namespace:          "default",
				TrackingMethod:     "annotation+label",
				ApplicationSource:  &v1alpha1.ApplicationSource{Path: ".", Helm: &v1alpha1.ApplicationSourceHelm{ReleaseName: "test", ValueFiles: []string{"$values_3/path"}}},
				KubeVersion:        "v1.16.0",
				HasMultipleSources: true,
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{
			Revision: "0.0.1", Changes: true,
		}, wantErr: assert.Error, cacheHit: nil},
		{name: "IgnoreRefSourcesForGitSource", fields: func() fields {
			s, _, c := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().Init().Return(nil)
				gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "632039659e542ed7de0c170a4fcc1c571b288fc0").Once().Return(false)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				// fetch
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "1e67a504d03def3a6a1125d934cb511680f72555").Once().Return(true)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "732039659e542ed7de0c170a4fcc1c571b288fc1").Once().Return(true)
				gitClient.EXPECT().IsRevisionPresent(mock.Anything, "2e67a504d03def3a6a1125d934cb511680f72554").Once().Return(true)
				gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Once().Return(nil)
				gitClient.EXPECT().LsRemote("HEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
				gitClient.EXPECT().LsRemote("SYNCEDHEAD").Once().Return("1e67a504d03def3a6a1125d934cb511680f72555", nil)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
				gitClient.EXPECT().Root().Return("")
				gitClient.EXPECT().ChangedFiles(mock.Anything, mock.Anything, mock.Anything).Return([]string{}, nil)
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo: &v1alpha1.Repository{Repo: "https://github.com", Type: "git"},
				RefSources: v1alpha1.RefTargetRevisionMapping{
					"$values_2": {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "HEAD-1"},
				},
				SyncedRefSources: v1alpha1.RefTargetRevisionMapping{
					"$values_2": {Repo: v1alpha1.Repository{Repo: "a-url.com"}, Chart: "test", TargetRevision: "SYNCEDHEAD-1"},
				},
				Revision:       "HEAD",
				SyncedRevision: "SYNCEDHEAD",
				Paths:          []string{"."},
				AppLabelKey:    "app.kubernetes.io/name",
				AppName:        "no-change-update-cache",
				Namespace:      "default",
				TrackingMethod: "annotation+label",
				ApplicationSource: &v1alpha1.ApplicationSource{
					Path:           ".",
					Helm:           &v1alpha1.ApplicationSourceHelm{ReleaseName: "test", ValueFiles: []string{"path"}},
					RepoURL:        "https://github.com",
					TargetRevision: "HEAD",
				},
				KubeVersion:        "v1.16.0",
				HasMultipleSources: true,
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{
			Revision: "632039659e542ed7de0c170a4fcc1c571b288fc0", Changes: false,
		}, wantErr: assert.NoError, cacheHit: &cacheHit{
			previousRevision: "632039659e542ed7de0c170a4fcc1c571b288fc0",
			revision:         "1e67a504d03def3a6a1125d934cb511680f72555",
		}, cacheCallCount: &repositorymocks.CacheCallCounts{
			ExternalRenames: 1,
			ExternalGets:    1,
			ExternalSets:    1,
		}},
		{name: "UntypedHelmSourceWithRefSourcesNotTreatedAsGit", fields: func() fields {
			// An untyped Helm chart source (Type is empty) with ref sources must not be
			// treated as git. Before the fix, the empty type was assumed to be git, so any
			// git client call here would resolve a git revision against the Helm repository
			// URL and fail with "repository not found" (issue #28890). The mocks below make
			// any git resolution fail so that the test only passes when the git path is skipped.
			s, _, c := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				gitClient.EXPECT().LsRemote(mock.Anything).Return("", errors.New("failed to list refs: repository not found"))
				gitClient.EXPECT().Root().Return("")
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo: &v1alpha1.Repository{Repo: "https://charts.example.com"},
				RefSources: v1alpha1.RefTargetRevisionMapping{
					"$values": {Repo: v1alpha1.Repository{Repo: "a-url.com"}, TargetRevision: "HEAD"},
				},
				SyncedRefSources: v1alpha1.RefTargetRevisionMapping{
					"$values": {Repo: v1alpha1.Repository{Repo: "a-url.com"}, TargetRevision: "SYNCEDHEAD"},
				},
				Revision:           "0.0.1",
				SyncedRevision:     "0.0.2",
				Paths:              []string{"."},
				AppLabelKey:        "app.kubernetes.io/name",
				AppName:            "untyped-helm-source",
				Namespace:          "default",
				TrackingMethod:     "annotation+label",
				ApplicationSource:  &v1alpha1.ApplicationSource{Chart: "my-chart", Helm: &v1alpha1.ApplicationSourceHelm{ReleaseName: "test"}},
				KubeVersion:        "v1.16.0",
				HasMultipleSources: true,
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{
			Revision: "0.0.1",
			Changes:  false,
		}, wantErr: assert.NoError, cacheCallCount: &repositorymocks.CacheCallCounts{
			ExternalRenames: 0,
			ExternalGets:    0,
			ExternalSets:    0,
		}},
		{name: "ExplicitGitTypeWithHelmSourceStillTreatedAsGit", fields: func() fields {
			// A repository with an explicitly configured git type must keep using the git
			// path even when the application source carries a chart name. Only a type that
			// Normalize defaulted to git may be overridden by the application source type,
			// otherwise a multi source app whose git repo also sets a chart would stop
			// having its git revision resolved at all.
			s, _, c := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				gitClient.EXPECT().LsRemote("HEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
				gitClient.EXPECT().LsRemote("SYNCEDHEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo:              &v1alpha1.Repository{Repo: "a-url.com", Type: "git"},
				Revision:          "HEAD",
				SyncedRevision:    "SYNCEDHEAD",
				Paths:             []string{"."},
				ApplicationSource: &v1alpha1.ApplicationSource{Chart: "my-chart"},
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{
			Revision: "632039659e542ed7de0c170a4fcc1c571b288fc0",
			Changes:  false,
		}, wantErr: assert.NoError, cacheCallCount: &repositorymocks.CacheCallCounts{
			ExternalRenames: 0,
			ExternalGets:    0,
			ExternalSets:    0,
		}},
		{name: "OCIRefSourceChangedResolvesViaOCIClient", fields: func() fields {
			// Regression test: an OCI ref source must be resolved through the OCI client, not the
			// git resolver. SyncedRefSources holds the digest resolved at sync time while RefSources
			// holds the requested tag; when they differ the digest is re-resolved and any change is
			// conservatively reported. No git expectations are set, so any git call fails the test.
			s, _, c := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, _ *iomocks.TempPaths) {
				ociClient.EXPECT().ResolveRevision(mock.Anything, "1.0.0", mock.Anything).Once().Return("sha256:newdigest", nil)
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo: &v1alpha1.Repository{Repo: "url.com", Type: "helm"},
				RefSources: v1alpha1.RefTargetRevisionMapping{
					"$values": {Repo: v1alpha1.Repository{Repo: "oci://a-url.com/chart"}, TargetRevision: "1.0.0"},
				},
				SyncedRefSources: v1alpha1.RefTargetRevisionMapping{
					"$values": {Repo: v1alpha1.Repository{Repo: "oci://a-url.com/chart"}, TargetRevision: "sha256:olddigest"},
				},
				Revision:           "0.0.1",
				SyncedRevision:     "0.0.1",
				Paths:              []string{"."},
				AppLabelKey:        "app.kubernetes.io/name",
				AppName:            "oci-ref-changed",
				Namespace:          "default",
				TrackingMethod:     "annotation+label",
				ApplicationSource:  &v1alpha1.ApplicationSource{Path: ".", Helm: &v1alpha1.ApplicationSourceHelm{ReleaseName: "test", ValueFiles: []string{"$values/values.yaml"}}},
				KubeVersion:        "v1.16.0",
				HasMultipleSources: true,
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{
			Revision: "0.0.1",
			Changes:  true,
		}, wantErr: assert.NoError, cacheCallCount: &repositorymocks.CacheCallCounts{
			ExternalRenames: 0,
			ExternalGets:    0,
			ExternalSets:    0,
		}},
		{name: "OCIRefSourceUnchangedResolvesViaOCIClient", fields: func() fields {
			// When the requested OCI tag resolves to the same digest that was synced, no change is
			// reported and no cache move happens. Again no git expectations are set.
			s, _, c := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, _ *iomocks.TempPaths) {
				ociClient.EXPECT().ResolveRevision(mock.Anything, "1.0.0", mock.Anything).Once().Return("sha256:samedigest", nil)
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo: &v1alpha1.Repository{Repo: "url.com", Type: "helm"},
				RefSources: v1alpha1.RefTargetRevisionMapping{
					"$values": {Repo: v1alpha1.Repository{Repo: "oci://a-url.com/chart"}, TargetRevision: "1.0.0"},
				},
				SyncedRefSources: v1alpha1.RefTargetRevisionMapping{
					"$values": {Repo: v1alpha1.Repository{Repo: "oci://a-url.com/chart"}, TargetRevision: "sha256:samedigest"},
				},
				Revision:           "0.0.1",
				SyncedRevision:     "0.0.1",
				Paths:              []string{"."},
				AppLabelKey:        "app.kubernetes.io/name",
				AppName:            "oci-ref-unchanged",
				Namespace:          "default",
				TrackingMethod:     "annotation+label",
				ApplicationSource:  &v1alpha1.ApplicationSource{Path: ".", Helm: &v1alpha1.ApplicationSourceHelm{ReleaseName: "test", ValueFiles: []string{"$values/values.yaml"}}},
				KubeVersion:        "v1.16.0",
				HasMultipleSources: true,
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{
			Revision: "0.0.1",
			Changes:  false,
		}, wantErr: assert.NoError, cacheCallCount: &repositorymocks.CacheCallCounts{
			ExternalRenames: 0,
			ExternalGets:    0,
			ExternalSets:    0,
		}},
		{name: "UntypedHelmSingleSourceShortCircuits", fields: func() fields {
			// Regression test for issue #29388: a single source application with an
			// untyped Helm chart source (Type is empty, no ref sources at all) and the
			// manifest-generate-paths annotation must not be treated as git. Before the
			// fix, Normalize defaulted the empty type to git and the chart version was
			// resolved as a git revision against the Helm repository URL, failing with
			// "unable to resolve git revision : failed to list refs: repository not
			// found". The mocks below make any git resolution fail so that the test only
			// passes when the git path is skipped entirely.
			s, _, c := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
				gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
				gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
				gitClient.EXPECT().LsRemote(mock.Anything).Return("", errors.New("failed to list refs: repository not found"))
				gitClient.EXPECT().Root().Return("")
				paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
				paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
			}, ".")
			return fields{
				service: s,
				cache:   c,
			}
		}(), args: args{
			ctx: t.Context(),
			request: &apiclient.UpdateRevisionForPathsRequest{
				Repo:              &v1alpha1.Repository{Repo: "https://charts.example.com"},
				Revision:          "1.2.3",
				SyncedRevision:    "1.2.2",
				Paths:             []string{"."},
				AppLabelKey:       "app.kubernetes.io/name",
				AppName:           "untyped-helm-single-source",
				Namespace:         "default",
				TrackingMethod:    "annotation+label",
				ApplicationSource: &v1alpha1.ApplicationSource{Chart: "my-chart", Helm: &v1alpha1.ApplicationSourceHelm{ReleaseName: "test"}},
				KubeVersion:       "v1.16.0",
			},
		}, want: &apiclient.UpdateRevisionForPathsResponse{}, wantErr: assert.NoError, cacheCallCount: &repositorymocks.CacheCallCounts{
			ExternalRenames: 0,
			ExternalGets:    0,
			ExternalSets:    0,
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.fields.service
			cache := tt.fields.cache

			if tt.cacheHit != nil {
				cache.mockCache.On("Rename", tt.cacheHit.previousRevision, tt.cacheHit.revision, mock.Anything).Return(nil)
			}

			got, err := s.UpdateRevisionForPaths(tt.args.ctx, tt.args.request)
			if !tt.wantErr(t, err, fmt.Sprintf("UpdateRevisionForPaths(%v, %v)", tt.args.ctx, tt.args.request)) {
				return
			}
			assert.Equalf(t, tt.want, got, "UpdateRevisionForPaths(%v, %v)", tt.args.ctx, tt.args.request)

			if tt.cacheCallCount != nil {
				cache.mockCache.AssertCacheCalledTimes(t, tt.cacheCallCount)
			}
		})
	}
}

// Sibling apps comparing on a cold repo cache share one checkout of the new revision. Fetching the
// synced revision per caller made concurrent shallow fetches fail on .git/shallow.lock.
func TestUpdateRevisionForPaths_ConcurrentColdCache(t *testing.T) {
	const apps = 16

	remoteDir := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = remoteDir
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	// Random content per commit keeps the fetch of a synced revision slow enough to overlap.
	commit := func() string {
		t.Helper()
		buf := make([]byte, 16*1024)
		require.NoError(t, os.MkdirAll(filepath.Join(remoteDir, "app"), 0o755))
		for i := range 500 {
			_, err := rand.Read(buf)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(remoteDir, "app", fmt.Sprintf("f%04d", i)), buf, 0o644))
		}
		runGit("add", ".")
		runGit("commit", "-m", "c")
		return runGit("rev-parse", "HEAD")
	}
	runGit("init", "-b", "main")
	// Apps alternate between two synced revisions.
	syncedRevisions := []string{commit(), commit()}
	revision := commit()

	// Detached auto-maintenance after fetch outlives the test and races TempDir cleanup.
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "maintenance.auto")
	t.Setenv("GIT_CONFIG_VALUE_0", "false")
	t.Setenv("GIT_CONFIG_KEY_1", "gc.auto")
	t.Setenv("GIT_CONFIG_VALUE_1", "0")

	repoURL := "file://" + remoteDir
	for _, depth := range []int64{0, 1} {
		t.Run(fmt.Sprintf("depth=%d", depth), func(t *testing.T) {
			cacheMocks := newCacheMocks()
			t.Cleanup(cacheMocks.mockCache.StopRedisCallback)
			s := NewService(metrics.NewMetricsServer(), cacheMocks.cache, RepoServerInitConstants{ParallelismLimit: 1}, &git.NoopCredsStore{}, t.TempDir())
			s.gitRepoInitializer = func(_ string) goio.Closer { return utilio.NopCloser }

			start := make(chan struct{})
			errs := make([]error, apps)
			var wg sync.WaitGroup
			for i := range apps {
				wg.Go(func() {
					<-start
					_, errs[i] = s.UpdateRevisionForPaths(t.Context(), &apiclient.UpdateRevisionForPathsRequest{
						Repo:              &v1alpha1.Repository{Repo: repoURL, Type: "git", Depth: depth},
						Revision:          revision,
						SyncedRevision:    syncedRevisions[i%len(syncedRevisions)],
						Paths:             []string{"app"},
						AppName:           fmt.Sprintf("app-%d", i),
						ApplicationSource: &v1alpha1.ApplicationSource{RepoURL: repoURL, Path: "app"},
					})
				})
			}
			close(start)
			wg.Wait()

			for i, err := range errs {
				assert.NoError(t, err, "app-%d", i)
			}
		})
	}
}

// A synced revision that cannot be fetched (e.g. force-pushed away) falls back to treating the
// source as changed instead of failing the comparison, and the fallback is not cached.
func TestUpdateRevisionForPaths_UnfetchableSyncedRevision(t *testing.T) {
	repoPath := filepath.Join(t.TempDir(), "remote")
	repoURL := "file://" + repoPath
	revision := initGitRepo(t, newGitRepoOptions{path: repoPath, createPath: true, remote: repoURL, addEmptyCommit: true})
	syncedRevision := strings.Repeat("a", 40)

	for _, depth := range []int64{0, 1} {
		t.Run(fmt.Sprintf("depth=%d", depth), func(t *testing.T) {
			cacheMocks := newCacheMocks()
			t.Cleanup(cacheMocks.mockCache.StopRedisCallback)
			s := NewService(metrics.NewMetricsServer(), cacheMocks.cache, RepoServerInitConstants{ParallelismLimit: 1}, &git.NoopCredsStore{}, t.TempDir())
			s.gitRepoInitializer = func(_ string) goio.Closer { return utilio.NopCloser }

			res, err := s.UpdateRevisionForPaths(t.Context(), &apiclient.UpdateRevisionForPathsRequest{
				Repo:              &v1alpha1.Repository{Repo: repoURL, Type: "git", Depth: depth},
				Revision:          revision,
				SyncedRevision:    syncedRevision,
				Paths:             []string{"."},
				AppName:           "app",
				ApplicationSource: &v1alpha1.ApplicationSource{RepoURL: repoURL, Path: "."},
			})
			require.NoError(t, err)
			assert.True(t, res.Changes)
			assert.Equal(t, revision, res.Revision)

			_, err = cacheMocks.cache.GetGitFilesChanges(repoURL, revision, syncedRevision)
			require.ErrorIs(t, err, cache.ErrCacheMiss)

			expected := fmt.Sprintf(`
# HELP argocd_git_fetch_fail_total Number of git fetch requests failures by repo server
# TYPE argocd_git_fetch_fail_total counter
argocd_git_fetch_fail_total{repo=%q,revision=%q} 1
`, repoURL, syncedRevision)
			require.NoError(t, testutil.GatherAndCompare(s.metricsServer.PrometheusRegistry, strings.NewReader(expected), "argocd_git_fetch_fail_total"))
		})
	}
}

func TestUpdateRevisionForPaths_LsRemoteFailMetric(t *testing.T) {
	s, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().LsRemote("HEAD").Once().Return("632039659e542ed7de0c170a4fcc1c571b288fc0", nil)
		gitClient.EXPECT().LsRemote("sadfsadf").Return("", errors.New("ah error"))
		gitClient.EXPECT().Root().Maybe().Return("/tmp/_argocd-repo/6df2fbec")
		paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
	}, ".")

	_, err := s.UpdateRevisionForPaths(t.Context(), &apiclient.UpdateRevisionForPathsRequest{
		Repo:           &v1alpha1.Repository{Repo: "https://git.example.com/test/repo", Type: "git"},
		Revision:       "HEAD",
		SyncedRevision: "sadfsadf",
		Paths:          []string{"."},
	})
	require.ErrorContains(t, err, "unable to resolve git revision sadfsadf: ah error")

	expected := `
# HELP argocd_git_lsremote_fail_total Number of git ls-remote requests failures by repo server
# TYPE argocd_git_lsremote_fail_total counter
argocd_git_lsremote_fail_total{repo="https://git.example.com/test/repo",revision="sadfsadf"} 1
`
	require.NoError(t, testutil.GatherAndCompare(s.metricsServer.PrometheusRegistry, strings.NewReader(expected), "argocd_git_lsremote_fail_total"))
}

func TestFindCommitWithTrailer(t *testing.T) {
	const key = "Argocd-Resume"
	const code = "k3v9x2m7q4t8w1zp"
	repoPath := filepath.Join(t.TempDir(), "remote")
	repoURL := "file://" + repoPath
	rolledBack := initGitRepo(t, newGitRepoOptions{path: repoPath, createPath: true, remote: repoURL, addEmptyCommit: true})
	commit := func(messages ...string) string {
		args := []string{"commit", "--allow-empty"}
		for _, message := range messages {
			args = append(args, "-m", message)
		}
		runGit(t, repoPath, args...)
		return strings.TrimSpace(runGit(t, repoPath, "rev-parse", "HEAD"))
	}
	unrelated := commit("chore: bump replicas")
	fixed := commit("fix: correct the image tag", key+": "+code)
	head := commit("docs: update the runbook")

	newTestService := func(t *testing.T) (*Service, *repoCacheMocks) {
		t.Helper()
		cacheMocks := newCacheMocks()
		t.Cleanup(cacheMocks.mockCache.StopRedisCallback)
		s := NewService(metrics.NewMetricsServer(), cacheMocks.cache, RepoServerInitConstants{ParallelismLimit: 1}, &git.NoopCredsStore{}, t.TempDir())
		s.gitRepoInitializer = func(_ string) goio.Closer { return utilio.NopCloser }
		return s, cacheMocks
	}
	request := func(since, revision, value string) *apiclient.FindCommitWithTrailerRequest {
		return &apiclient.FindCommitWithTrailerRequest{
			Repo:          &v1alpha1.Repository{Repo: repoURL, Type: "git"},
			SinceRevision: since,
			Revision:      revision,
			Key:           key,
			Value:         value,
		}
	}

	t.Run("returns the commit that carries the trailer", func(t *testing.T) {
		s, cacheMocks := newTestService(t)

		res, err := s.FindCommitWithTrailer(t.Context(), request(rolledBack, head, code))
		require.NoError(t, err)
		assert.Equal(t, fixed, res.Revision)

		cached, err := cacheMocks.cache.GetCommitWithTrailer(repoURL, rolledBack, head, key, code)
		require.NoError(t, err)
		assert.Equal(t, fixed, cached)
	})

	t.Run("returns nothing and caches nothing when no commit in the range carries the trailer", func(t *testing.T) {
		s, cacheMocks := newTestService(t)

		res, err := s.FindCommitWithTrailer(t.Context(), request(rolledBack, unrelated, code))
		require.NoError(t, err)
		assert.Empty(t, res.Revision)

		_, err = cacheMocks.cache.GetCommitWithTrailer(repoURL, rolledBack, unrelated, key, code)
		require.ErrorIs(t, err, cache.ErrCacheMiss)
	})

	t.Run("ignores a trailer on the rolled back revision and before it", func(t *testing.T) {
		s, _ := newTestService(t)

		res, err := s.FindCommitWithTrailer(t.Context(), request(fixed, head, code))
		require.NoError(t, err)
		assert.Empty(t, res.Revision)
	})

	t.Run("ignores a trailer with another value", func(t *testing.T) {
		s, _ := newTestService(t)

		res, err := s.FindCommitWithTrailer(t.Context(), request(rolledBack, head, "0000000000000000"))
		require.NoError(t, err)
		assert.Empty(t, res.Revision)
	})

	shallowRequest := func(since, revision string, depth int64) *apiclient.FindCommitWithTrailerRequest {
		req := request(since, revision, code)
		req.Repo.Depth = depth
		return req
	}

	t.Run("finds a trailer on the current commit when the depth does not reach the rolled back revision", func(t *testing.T) {
		s, _ := newTestService(t)

		res, err := s.FindCommitWithTrailer(t.Context(), shallowRequest(rolledBack, fixed, 1))
		require.NoError(t, err)
		assert.Equal(t, fixed, res.Revision)
	})

	t.Run("misses a trailer on an earlier commit outside the depth", func(t *testing.T) {
		s, _ := newTestService(t)

		res, err := s.FindCommitWithTrailer(t.Context(), shallowRequest(rolledBack, head, 1))
		require.NoError(t, err)
		assert.Empty(t, res.Revision)
	})

	t.Run("finds a trailer on an earlier commit once the depth reaches it", func(t *testing.T) {
		s, _ := newTestService(t)

		res, err := s.FindCommitWithTrailer(t.Context(), shallowRequest(rolledBack, head, 2))
		require.NoError(t, err)
		assert.Equal(t, fixed, res.Revision)
	})

	t.Run("answers from the cache", func(t *testing.T) {
		s, cacheMocks := newTestService(t)
		since := strings.Repeat("a", 40)
		revision := strings.Repeat("b", 40)
		require.NoError(t, cacheMocks.cache.SetCommitWithTrailer(repoURL, since, revision, key, code, revision))

		res, err := s.FindCommitWithTrailer(t.Context(), request(since, revision, code))
		require.NoError(t, err)
		assert.Equal(t, revision, res.Revision)
	})

	t.Run("fails when the rolled back revision cannot be fetched", func(t *testing.T) {
		s, cacheMocks := newTestService(t)
		since := strings.Repeat("a", 40)

		_, err := s.FindCommitWithTrailer(t.Context(), request(since, head, code))
		require.Error(t, err)

		_, err = cacheMocks.cache.GetCommitWithTrailer(repoURL, since, head, key, code)
		require.ErrorIs(t, err, cache.ErrCacheMiss)
	})

	t.Run("rejects a request without a repository or with unresolved revisions", func(t *testing.T) {
		s, _ := newTestService(t)

		_, err := s.FindCommitWithTrailer(t.Context(), &apiclient.FindCommitWithTrailerRequest{SinceRevision: rolledBack, Revision: head, Key: key, Value: code})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		_, err = s.FindCommitWithTrailer(t.Context(), request("main", head, code))
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		_, err = s.FindCommitWithTrailer(t.Context(), request(rolledBack, "HEAD", code))
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})
}

func TestHasPathChanges(t *testing.T) {
	repoPath := filepath.Join(t.TempDir(), "remote")
	repoURL := "file://" + repoPath
	initGitRepo(t, newGitRepoOptions{path: repoPath, createPath: true, remote: repoURL, addEmptyCommit: true})
	commitFile := func(file, content string) string {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(repoPath, file)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(repoPath, file), []byte(content), 0o644))
		runGit(t, repoPath, "add", file)
		runGit(t, repoPath, "commit", "-m", "update "+file)
		return strings.TrimSpace(runGit(t, repoPath, "rev-parse", "HEAD"))
	}
	commitFile("app-a/manifest.yaml", "replicas: 1\n")
	rolledBack := commitFile("app-b/manifest.yaml", "replicas: 1\n")
	otherApp := commitFile("app-b/manifest.yaml", "replicas: 2\n")
	runGit(t, repoPath, "commit", "--allow-empty", "-m", "empty")
	empty := strings.TrimSpace(runGit(t, repoPath, "rev-parse", "HEAD"))
	ownApp := commitFile("app-a/manifest.yaml", "replicas: 3\n")

	newTestService := func(t *testing.T) (*Service, *repoCacheMocks) {
		t.Helper()
		cacheMocks := newCacheMocks()
		t.Cleanup(cacheMocks.mockCache.StopRedisCallback)
		s := NewService(metrics.NewMetricsServer(), cacheMocks.cache, RepoServerInitConstants{ParallelismLimit: 1}, &git.NoopCredsStore{}, t.TempDir())
		s.gitRepoInitializer = func(_ string) goio.Closer { return utilio.NopCloser }
		return s, cacheMocks
	}
	request := func(since, revision string, paths ...string) *apiclient.HasPathChangesRequest {
		return &apiclient.HasPathChangesRequest{
			Repo:          &v1alpha1.Repository{Repo: repoURL, Type: "git"},
			SinceRevision: since,
			Revision:      revision,
			Paths:         paths,
		}
	}

	t.Run("reports no change when only another path changed and caches the changed files", func(t *testing.T) {
		s, cacheMocks := newTestService(t)

		res, err := s.HasPathChanges(t.Context(), request(rolledBack, otherApp, "app-a"))
		require.NoError(t, err)
		assert.False(t, res.Changed)

		files, err := cacheMocks.cache.GetGitFilesChanges(repoURL, otherApp, rolledBack)
		require.NoError(t, err)
		assert.Equal(t, []string{"app-b/manifest.yaml"}, files)
	})

	t.Run("reports a change when a file under the path changed", func(t *testing.T) {
		s, _ := newTestService(t)

		res, err := s.HasPathChanges(t.Context(), request(rolledBack, ownApp, "app-a"))
		require.NoError(t, err)
		assert.True(t, res.Changed)
	})

	t.Run("reports no change when no file changed between the revisions", func(t *testing.T) {
		s, _ := newTestService(t)

		res, err := s.HasPathChanges(t.Context(), request(otherApp, empty, "app-a"))
		require.NoError(t, err)
		assert.False(t, res.Changed)
	})

	t.Run("reports no change for the same revision", func(t *testing.T) {
		s, _ := newTestService(t)

		res, err := s.HasPathChanges(t.Context(), request(rolledBack, rolledBack, "app-a"))
		require.NoError(t, err)
		assert.False(t, res.Changed)
	})

	t.Run("answers from the cache", func(t *testing.T) {
		s, cacheMocks := newTestService(t)
		since := strings.Repeat("a", 40)
		revision := strings.Repeat("b", 40)
		require.NoError(t, cacheMocks.cache.SetGitFilesChanges(repoURL, revision, since, []string{"app-a/manifest.yaml"}))

		res, err := s.HasPathChanges(t.Context(), request(since, revision, "app-a"))
		require.NoError(t, err)
		assert.True(t, res.Changed)
	})

	t.Run("fails and caches nothing when the rolled back revision cannot be fetched", func(t *testing.T) {
		s, cacheMocks := newTestService(t)
		since := strings.Repeat("a", 40)

		_, err := s.HasPathChanges(t.Context(), request(since, ownApp, "app-a"))
		require.Error(t, err)

		_, err = cacheMocks.cache.GetGitFilesChanges(repoURL, ownApp, since)
		require.ErrorIs(t, err, cache.ErrCacheMiss)
	})

	t.Run("rejects revisions that are not commit SHAs", func(t *testing.T) {
		s, _ := newTestService(t)

		_, err := s.HasPathChanges(t.Context(), request(rolledBack, "HEAD", "app-a"))
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("rejects a request without paths", func(t *testing.T) {
		s, _ := newTestService(t)

		_, err := s.HasPathChanges(t.Context(), request(rolledBack, ownApp))
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})
}

func TestUpdateRevisionForPaths_CallerMustPersistResolvedRevision(t *testing.T) {
	// UpdateRevisionForPaths renames the manifest cache entry from the synced
	// revision to the resolved revision. Callers are expected to persist the
	// returned resolved revision so that subsequent calls use it as the new
	// SyncedRevision. If a caller re-uses the old SyncedRevision, the cache
	// entry will not be found (it was already renamed) and the call returns
	// Changes=true as a safe fallback.
	resolvedRevision := "632039659e542ed7de0c170a4fcc1c571b288fc0"
	syncedRevision := "1e67a504d03def3a6a1125d934cb511680f72555"

	s, _, cacheMocks := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
		gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
		gitClient.EXPECT().LsRemote("HEAD").Return(resolvedRevision, nil)
		gitClient.EXPECT().LsRemote(syncedRevision).Return(syncedRevision, nil)
		gitClient.EXPECT().LsRemote(resolvedRevision).Return(resolvedRevision, nil)
		gitClient.EXPECT().Root().Return("")
		gitClient.EXPECT().ChangedFiles(mock.Anything, mock.Anything, mock.Anything).Return([]string{}, nil)
		paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
	}, ".")

	request := &apiclient.UpdateRevisionForPathsRequest{
		Repo:              &v1alpha1.Repository{Repo: "a-url.com", Type: "git"},
		Revision:          "HEAD",
		SyncedRevision:    syncedRevision,
		Paths:             []string{"."},
		AppLabelKey:       "app.kubernetes.io/name",
		AppName:           "test-persist-revision",
		Namespace:         "default",
		TrackingMethod:    "annotation+label",
		ApplicationSource: &v1alpha1.ApplicationSource{Path: "."},
	}

	// Seed the manifest cache for the synced revision.
	key := cache.NewManifestKey(syncedRevision, request.ApplicationSource, request.GetRefSources(), request.GetNamespace(), request.GetTrackingMethod(),
		request.GetAppLabelKey(), request.GetAppName(), request.GetInstallationID(), request.GetSourceIntegrity(), request, nil,
	)
	err := cacheMocks.cache.SetManifests(
		key, &cache.CachedManifestResponse{ManifestResponse: &apiclient.ManifestResponse{Revision: syncedRevision}},
	)
	require.NoError(t, err)

	// First call: no file changes, cache renamed from syncedRevision to resolvedRevision
	resp1, err := s.UpdateRevisionForPaths(t.Context(), request)
	require.NoError(t, err)
	assert.False(t, resp1.Changes, "First call should detect no changes")
	assert.Equal(t, resolvedRevision, resp1.Revision)

	// Second call with the OLD SyncedRevision: cache miss because the entry
	// was already renamed. No path changes were detected, so this is not treated
	// as a manifest change that should trigger automated sync.
	resp2, err := s.UpdateRevisionForPaths(t.Context(), request)
	require.NoError(t, err)
	assert.False(t, resp2.Changes, "Repeating with old SyncedRevision after cache rename must not report changes")

	// Third call with the RESOLVED revision as SyncedRevision: the caller
	// persisted the resolved revision from the first call. The cache entry
	// exists under the resolved revision key, so revisions match and it
	// returns Changes=false without needing a cache lookup.
	request.SyncedRevision = resolvedRevision
	resp3, err := s.UpdateRevisionForPaths(t.Context(), request)
	require.NoError(t, err)
	assert.False(t, resp3.Changes, "Using the resolved revision as SyncedRevision should detect no changes")
	assert.Equal(t, resolvedRevision, resp3.Revision)
}

func TestUpdateRevisionForPaths_SiblingPathChangesCacheMiss(t *testing.T) {
	// Regression for issue #29430: when a mono-repo commit only touches a sibling
	// application path, UpdateRevisionForPaths must not report Changes=true just
	// because the manifest cache entry could not be renamed.
	resolvedRevision := "632039659e542ed7de0c170a4fcc1c571b288fc0"
	syncedRevision := "1e67a504d03def3a6a1125d934cb511680f72555"

	s, _, cacheMocks := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
		gitClient.EXPECT().DisableSparseCheckout().Return(nil)
		gitClient.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
		gitClient.EXPECT().LsRemote("HEAD").Return(resolvedRevision, nil)
		gitClient.EXPECT().LsRemote(syncedRevision).Return(syncedRevision, nil)
		gitClient.EXPECT().Root().Return("")
		gitClient.EXPECT().ChangedFiles(mock.Anything, mock.Anything, mock.Anything).Return([]string{"app/testargo2/values.yaml"}, nil)
		paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
	}, ".")

	request := &apiclient.UpdateRevisionForPathsRequest{
		Repo:              &v1alpha1.Repository{Repo: "a-url.com", Type: "git"},
		Revision:          "HEAD",
		SyncedRevision:    syncedRevision,
		Paths:             []string{"app/testargo1"},
		AppLabelKey:       "app.kubernetes.io/name",
		AppName:           "testargo1",
		Namespace:         "default",
		TrackingMethod:    "annotation+label",
		ApplicationSource: &v1alpha1.ApplicationSource{Path: "app/testargo1", Helm: &v1alpha1.ApplicationSourceHelm{ReleaseName: "testargo1"}},
	}

	key := cache.NewManifestKey(syncedRevision, request.ApplicationSource, request.GetRefSources(), request.GetNamespace(), request.GetTrackingMethod(),
		request.GetAppLabelKey(), request.GetAppName(), request.GetInstallationID(), request.GetSourceIntegrity(), request, nil,
	)
	err := cacheMocks.cache.SetManifests(
		key, &cache.CachedManifestResponse{ManifestResponse: &apiclient.ManifestResponse{Revision: syncedRevision}},
	)
	require.NoError(t, err)

	cacheMocks.mockCache.On("Rename", syncedRevision, resolvedRevision, mock.Anything).Return(cache.ErrCacheMiss)

	resp, err := s.UpdateRevisionForPaths(t.Context(), request)
	require.NoError(t, err)
	assert.False(t, resp.Changes, "sibling path changes must not be reported as application changes on cache miss")
	assert.Equal(t, resolvedRevision, resp.Revision)
}

func TestConsistentManifestCacheKey(t *testing.T) {
	revision := "HEAD"

	request := &apiclient.UpdateRevisionForPathsRequest{
		Repo:              &v1alpha1.Repository{Repo: "a-url.com", Type: "git"},
		Revision:          revision,
		SyncedRevision:    "1e67a504d03def3a6a1125d934cb511680f72555",
		Paths:             []string{"."},
		AppLabelKey:       "app.kubernetes.io/name",
		AppName:           "test-persist-revision",
		Namespace:         "default",
		TrackingMethod:    "annotation+label",
		ApplicationSource: &v1alpha1.ApplicationSource{Path: "."},
		SourceIntegrity:   sourceIntegrityReqStrict,
	}

	manifestRequest := &apiclient.ManifestRequest{
		Repo:              &v1alpha1.Repository{Repo: "a-url.com", Type: "git"},
		Revision:          revision,
		AppLabelKey:       "app.kubernetes.io/name",
		AppName:           "test-persist-revision",
		Namespace:         "default",
		TrackingMethod:    "annotation+label",
		ApplicationSource: &v1alpha1.ApplicationSource{Path: "."},
		SourceIntegrity:   sourceIntegrityReqStrict,
	}

	assert.Equal(t,
		cache.NewManifestKey(revision, request.ApplicationSource, request.GetRefSources(), request.GetNamespace(), request.GetTrackingMethod(),
			request.GetAppLabelKey(), request.GetAppName(), request.GetInstallationID(), request.GetSourceIntegrity(), request, nil).String(),
		cache.NewManifestKey(revision, manifestRequest.ApplicationSource, manifestRequest.GetRefSources(), manifestRequest.GetNamespace(), manifestRequest.GetTrackingMethod(),
			manifestRequest.GetAppLabelKey(), manifestRequest.GetAppName(), manifestRequest.GetInstallationID(), manifestRequest.GetSourceIntegrity(), manifestRequest, nil).String(),
	)
}

func Test_getRepoSanitizerRegex(t *testing.T) {
	r := getRepoSanitizerRegex("/tmp/_argocd-repo")
	msg := r.ReplaceAllString("error message containing /tmp/_argocd-repo/SENSITIVE and other stuff", "<path to cached source>")
	assert.Equal(t, "error message containing <path to cached source> and other stuff", msg)
	msg = r.ReplaceAllString("error message containing /tmp/_argocd-repo/SENSITIVE/with/trailing/path and other stuff", "<path to cached source>")
	assert.Equal(t, "error message containing <path to cached source>/with/trailing/path and other stuff", msg)
}

func TestGetRefs_CacheWithLockDisabled(t *testing.T) {
	// Test that when the lock is disabled the default behavior still works correctly
	// Also shows the current issue with the git requests due to cache misses
	dir := t.TempDir()
	initGitRepo(t, newGitRepoOptions{
		path:           dir,
		createPath:     false,
		remote:         "",
		addEmptyCommit: true,
	})
	// Test in-memory and redis
	cacheMocks := newCacheMocksWithOpts(1*time.Minute, 1*time.Minute, 0)
	t.Cleanup(cacheMocks.mockCache.StopRedisCallback)
	var wg sync.WaitGroup
	numberOfCallers := 10
	for range numberOfCallers {
		wg.Go(func() {
			client, err := git.NewClientExt("file://"+dir, t.TempDir(), git.NopCreds{}, true, false, "", "", git.WithCache(cacheMocks.cache, true))
			require.NoError(t, err)
			refs, err := client.LsRefs()
			require.NoError(t, err)
			assert.NotNil(t, refs)
			assert.NotEmpty(t, refs.Branches, "Expected branches to be populated")
			assert.NotEmpty(t, refs.Branches[0])
		})
	}
	wg.Wait()
	// Unlock should not have been called
	cacheMocks.mockCache.AssertNumberOfCalls(t, "UnlockGitReferences", 0)
	// Lock should not have been called
	cacheMocks.mockCache.AssertNumberOfCalls(t, "TryLockGitRefCache", 0)
}

func TestGetRefs_CacheDisabled(t *testing.T) {
	// Test that default get refs with cache disabled does not call GetOrLockGitReferences
	dir := t.TempDir()
	initGitRepo(t, newGitRepoOptions{
		path:           dir,
		createPath:     false,
		remote:         "",
		addEmptyCommit: true,
	})
	cacheMocks := newCacheMocks()
	t.Cleanup(cacheMocks.mockCache.StopRedisCallback)
	client, err := git.NewClientExt("file://"+dir, t.TempDir(), git.NopCreds{}, true, false, "", "", git.WithCache(cacheMocks.cache, false))
	require.NoError(t, err)
	refs, err := client.LsRefs()
	require.NoError(t, err)
	assert.NotNil(t, refs)
	assert.NotEmpty(t, refs.Branches, "Expected branches to be populated")
	assert.NotEmpty(t, refs.Branches[0])
	// Unlock should not have been called
	cacheMocks.mockCache.AssertNumberOfCalls(t, "UnlockGitReferences", 0)
	cacheMocks.mockCache.AssertNumberOfCalls(t, "GetOrLockGitReferences", 0)
}

func TestGetRefs_CacheWithLock(t *testing.T) {
	// Test that there is only one call to SetGitReferences for the same repo which is done after the ls-remote
	dir := t.TempDir()
	initGitRepo(t, newGitRepoOptions{
		path:           dir,
		createPath:     false,
		remote:         "",
		addEmptyCommit: true,
	})
	cacheMocks := newCacheMocks()
	t.Cleanup(cacheMocks.mockCache.StopRedisCallback)
	var wg sync.WaitGroup
	numberOfCallers := 10
	for range numberOfCallers {
		wg.Go(func() {
			client, err := git.NewClientExt("file://"+dir, t.TempDir(), git.NopCreds{}, true, false, "", "", git.WithCache(cacheMocks.cache, true))
			require.NoError(t, err)
			refs, err := client.LsRefs()
			require.NoError(t, err)
			assert.NotNil(t, refs)
			assert.NotEmpty(t, refs.Branches, "Expected branches to be populated")
			assert.NotEmpty(t, refs.Branches[0])
		})
	}
	wg.Wait()
	// Unlock should not have been called
	cacheMocks.mockCache.AssertNumberOfCalls(t, "UnlockGitReferences", 0)
	cacheMocks.mockCache.AssertNumberOfCalls(t, "GetOrLockGitReferences", 0)
}

func TestGetRefs_CacheUnlockedOnUpdateFailed(t *testing.T) {
	// Worst case the ttl on the lock expires and the lock is removed
	// however if the holder of the lock fails to update the cache the caller should remove the lock
	// to allow other callers to attempt to update the cache as quickly as possible
	dir := t.TempDir()
	initGitRepo(t, newGitRepoOptions{
		path:           dir,
		createPath:     false,
		remote:         "",
		addEmptyCommit: true,
	})
	cacheMocks := newCacheMocks()
	t.Cleanup(cacheMocks.mockCache.StopRedisCallback)
	repoURL := "file://" + dir
	client, err := git.NewClientExt(repoURL, t.TempDir(), git.NopCreds{}, true, false, "", "", git.WithCache(cacheMocks.cache, true))
	require.NoError(t, err)
	refs, err := client.LsRefs()
	require.NoError(t, err)
	assert.NotNil(t, refs)
	assert.NotEmpty(t, refs.Branches, "Expected branches to be populated")
	assert.NotEmpty(t, refs.Branches[0])
	var output [][2]string
	err = cacheMocks.cacheutilCache.GetItem(fmt.Sprintf("git-refs|%s|%s", repoURL, common.CacheVersion), &output)
	require.Error(t, err, "Should be a cache miss")
	assert.Empty(t, output, "Expected cache to be empty for key")
	cacheMocks.mockCache.AssertNumberOfCalls(t, "UnlockGitReferences", 0)
	cacheMocks.mockCache.AssertNumberOfCalls(t, "GetOrLockGitReferences", 0)
}

func TestGetRefs_CacheLockTryLockGitRefCacheError(t *testing.T) {
	// Worst case the ttl on the lock expires and the lock is removed
	// however if the holder of the lock fails to update the cache the caller should remove the lock
	// to allow other callers to attempt to update the cache as quickly as possible
	dir := t.TempDir()
	initGitRepo(t, newGitRepoOptions{
		path:           dir,
		createPath:     false,
		remote:         "",
		addEmptyCommit: true,
	})
	cacheMocks := newCacheMocks()
	t.Cleanup(cacheMocks.mockCache.StopRedisCallback)
	repoURL := "file://" + dir
	// buf := bytes.Buffer{}
	// log.SetOutput(&buf)
	client, err := git.NewClientExt(repoURL, t.TempDir(), git.NopCreds{}, true, false, "", "", git.WithCache(cacheMocks.cache, true))
	require.NoError(t, err)
	refs, err := client.LsRefs()
	require.NoError(t, err)
	assert.NotNil(t, refs)
}

func TestGetRevisionChartDetails(t *testing.T) {
	t.Run("Test revision semver", func(t *testing.T) {
		root := t.TempDir()
		service := newService(t, root)
		_, err := service.GetRevisionChartDetails(t.Context(), &apiclient.RepoServerRevisionChartDetailsRequest{
			Repo: &v1alpha1.Repository{
				Repo:      "file://" + root,
				Name:      "test-repo-name",
				Type:      "helm",
				EnableOCI: true,
			},
			Name:     "test-name",
			Revision: "test-revision",
		})
		assert.ErrorContains(t, err, "invalid revision")
	})

	t.Run("Test GetRevisionChartDetails", func(t *testing.T) {
		root := t.TempDir()
		service := newService(t, root)
		repoURL := "file://" + root
		err := service.cache.SetRevisionChartDetails(repoURL, "my-chart", "1.1.0", &v1alpha1.ChartDetails{
			Description: "test-description",
			Home:        "test-home",
			Maintainers: []string{"test-maintainer"},
		})
		require.NoError(t, err)
		chartDetails, err := service.GetRevisionChartDetails(t.Context(), &apiclient.RepoServerRevisionChartDetailsRequest{
			Repo: &v1alpha1.Repository{
				Repo: "file://" + root,
				Name: "test-repo-name",
				Type: "helm",
			},
			Name:     "my-chart",
			Revision: "1.1.0",
		})
		require.NoError(t, err)
		assert.Equal(t, "test-description", chartDetails.Description)
		assert.Equal(t, "test-home", chartDetails.Home)
		assert.Equal(t, []string{"test-maintainer"}, chartDetails.Maintainers)
	})
}

func TestGetOCIMetadata(t *testing.T) {
	digest := "sha256:9bbd48edfdc7c85bc6a17c9e4153b365dcc17723d73b9b385700b3205a968765"
	repoURL := "oci://registry.example.com/myorg/mychart"
	req := &apiclient.RepoServerRevisionChartDetailsRequest{
		Repo:     &v1alpha1.Repository{Repo: repoURL, Type: "oci"},
		Name:     "mychart",
		Revision: digest,
	}

	t.Run("cache hit returns metadata without invoking oci client", func(t *testing.T) {
		service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, _ *iomocks.TempPaths) {
			// No DigestMetadata expectation: if it is called, the mock's
			// AssertExpectations (via t.Cleanup) will fail the test.
			_ = ociClient
		}, t.TempDir())

		cached := &v1alpha1.OCIMetadata{Version: "1.2.3", Authors: "cached@example.com"}
		require.NoError(t, service.cache.SetOCIMetadata(repoURL, digest, cached))

		got, err := service.GetOCIMetadata(t.Context(), req)
		require.NoError(t, err)
		assert.Equal(t, cached, got)
	})

	t.Run("cache miss fetches from remote and populates cache", func(t *testing.T) {
		service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, _ *iomocks.TempPaths) {
			ociClient.EXPECT().DigestMetadata(mock.Anything, digest).Return(&imagev1.Manifest{
				Annotations: map[string]string{
					"org.opencontainers.image.version":     "2.0.0",
					"org.opencontainers.image.authors":     "remote@example.com",
					"org.opencontainers.image.description": "from remote",
				},
			}, nil).Once()
		}, t.TempDir())

		got, err := service.GetOCIMetadata(t.Context(), req)
		require.NoError(t, err)
		assert.Equal(t, "2.0.0", got.Version)
		assert.Equal(t, "remote@example.com", got.Authors)
		assert.Equal(t, "from remote", got.Description)

		cached, err := service.cache.GetOCIMetadata(repoURL, digest)
		require.NoError(t, err)
		assert.Equal(t, got, cached)

		// A second call must be served from cache — .Once() on the mock above
		// would fail if DigestMetadata were invoked again.
		got2, err := service.GetOCIMetadata(t.Context(), req)
		require.NoError(t, err)
		assert.Equal(t, got, got2)
	})
}

func Test_GenerateManifests_Commands(t *testing.T) {
	t.Run("helm", func(t *testing.T) {
		service := newService(t, "testdata/my-chart")

		// Fill the manifest request with as many parameters affecting Helm commands as possible.
		q := apiclient.ManifestRequest{
			AppName:     "test-app",
			Namespace:   "test-namespace",
			KubeVersion: "1.2.3+something",
			ApiVersions: []string{"v1/Test", "v2/Test"},
			Repo:        &v1alpha1.Repository{},
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: ".",
				Helm: &v1alpha1.ApplicationSourceHelm{
					FileParameters: []v1alpha1.HelmFileParameter{
						{
							Name: "test-file-param-name",
							Path: "test-file-param.yaml",
						},
					},
					Parameters: []v1alpha1.HelmParameter{
						{
							Name: "test-param-name",
							// Use build env var to test substitution.
							Value:       "test-value-$ARGOCD_APP_NAME",
							ForceString: true,
						},
						{
							Name: "test-param-bool-name",
							// Use build env var to test substitution.
							Value: "false",
						},
					},
					PassCredentials:      true,
					SkipCrds:             true,
					SkipSchemaValidation: false,
					ValueFiles: []string{
						"my-chart-values.yaml",
					},
					Values: "test: values",
				},
			},
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		}

		res, err := service.GenerateManifest(t.Context(), &q)

		require.NoError(t, err)
		assert.Equal(t, []string{"helm template test-app . --namespace test-namespace --kube-version 1.2.3 --set test-param-bool-name=false --set-string test-param-name=test-value-test-app --set-file test-file-param-name=./test-file-param.yaml --values ./my-chart-values.yaml --values <temp file with values from source.helm.values/valuesObject> --api-versions v1/Test --api-versions v2/Test"}, res.Commands)

		t.Run("with overrides", func(t *testing.T) {
			// These can be set explicitly instead of using inferred values. Make sure the overrides apply.
			q.ApplicationSource.Helm.APIVersions = []string{"v3", "v4"}
			q.ApplicationSource.Helm.KubeVersion = "5.6.7+something"
			q.ApplicationSource.Helm.Namespace = "different-namespace"
			q.ApplicationSource.Helm.ReleaseName = "different-release-name"

			res, err = service.GenerateManifest(t.Context(), &q)

			require.NoError(t, err)
			assert.Equal(t, []string{"helm template different-release-name . --namespace different-namespace --kube-version 5.6.7 --set test-param-bool-name=false --set-string test-param-name=test-value-test-app --set-file test-file-param-name=./test-file-param.yaml --values ./my-chart-values.yaml --values <temp file with values from source.helm.values/valuesObject> --api-versions v3 --api-versions v4"}, res.Commands)
		})
	})

	t.Run("helm with dependencies", func(t *testing.T) {
		// This test makes sure we still get commands, even if we hit the code path that has to run "helm dependency build."
		// We don't actually return the "helm dependency build" command, because we expect that the user is able to read
		// the "helm template" and figure out how to fix it.
		t.Cleanup(func() {
			err := os.Remove("testdata/helm-with-local-dependency/Chart.lock")
			require.NoError(t, err)
			err = os.RemoveAll("testdata/helm-with-local-dependency/charts")
			require.NoError(t, err)
			err = os.Remove(path.Join("testdata/helm-with-local-dependency", helmDepUpMarkerFile))
			require.NoError(t, err)
		})

		service := newService(t, "testdata/helm-with-local-dependency")

		q := apiclient.ManifestRequest{
			AppName:   "test-app",
			Namespace: "test-namespace",
			Repo:      &v1alpha1.Repository{},
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: ".",
			},
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		}

		res, err := service.GenerateManifest(t.Context(), &q)

		require.NoError(t, err)
		assert.Equal(t, []string{"helm template test-app . --namespace test-namespace --include-crds"}, res.Commands)
	})

	t.Run("kustomize", func(t *testing.T) {
		// Write test files to a temp dir, because the test mutates kustomization.yaml in place.
		tempDir := t.TempDir()
		err := os.WriteFile(path.Join(tempDir, "kustomization.yaml"), []byte(`
resources:
- guestbook.yaml
`), os.FileMode(0o600))
		require.NoError(t, err)
		err = os.WriteFile(path.Join(tempDir, "guestbook.yaml"), []byte(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: guestbook-ui
`), os.FileMode(0o400))
		require.NoError(t, err)
		err = os.Mkdir(path.Join(tempDir, "component"), os.FileMode(0o700))
		require.NoError(t, err)
		err = os.WriteFile(path.Join(tempDir, "component", "kustomization.yaml"), []byte(`
apiVersion: kustomize.config.k8s.io/v1alpha1
kind: Component
images:
- name: old
  newName: new
`), os.FileMode(0o400))
		require.NoError(t, err)

		service := newService(t, tempDir)

		// Fill the manifest request with as many parameters affecting Kustomize commands as possible.
		q := apiclient.ManifestRequest{
			AppName:     "test-app",
			Namespace:   "test-namespace",
			KubeVersion: "1.2.3+something",
			ApiVersions: []string{"v1/Test", "v2/Test"},
			Repo:        &v1alpha1.Repository{},
			KustomizeOptions: &v1alpha1.KustomizeOptions{
				BuildOptions: "--enable-helm",
			},
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: ".",
				Kustomize: &v1alpha1.ApplicationSourceKustomize{
					APIVersions: []string{"v1", "v2"},
					CommonAnnotations: map[string]string{
						// Use build env var to test substitution.
						"test": "annotation-$ARGOCD_APP_NAME",
					},
					CommonAnnotationsEnvsubst: true,
					CommonLabels: map[string]string{
						"test": "label",
					},
					Components:             []string{"component"},
					ForceCommonAnnotations: true,
					ForceCommonLabels:      true,
					Images: v1alpha1.KustomizeImages{
						"image=override",
					},
					KubeVersion:           "5.6.7+something",
					LabelWithoutSelector:  true,
					LabelIncludeTemplates: true,
					NamePrefix:            "test-prefix",
					NameSuffix:            "test-suffix",
					Namespace:             "override-namespace",
					Replicas: v1alpha1.KustomizeReplicas{
						{
							Name:  "guestbook-ui",
							Count: intstr.Parse("1337"),
						},
					},
				},
			},
			ProjectName:        "something",
			ProjectSourceRepos: []string{"*"},
		}

		res, err := service.GenerateManifest(t.Context(), &q)
		require.NoError(t, err)
		assert.Equal(t, []string{
			"kustomize edit set nameprefix -- test-prefix",
			"kustomize edit set namesuffix -- test-suffix",
			"kustomize edit set image image=override",
			"kustomize edit set replicas guestbook-ui=1337",
			"kustomize edit add label --force --without-selector --include-templates test:label",
			"kustomize edit add annotation --force test:annotation-test-app",
			"kustomize edit set namespace -- override-namespace",
			"kustomize edit add component component",
			"kustomize build . --enable-helm --helm-kube-version 5.6.7 --helm-api-versions v1 --helm-api-versions v2",
		}, res.Commands)
	})
}

func Test_SkipSchemaValidation(t *testing.T) {
	t.Run("helm", func(t *testing.T) {
		service := newService(t, "testdata/broken-schema-verification")

		q := apiclient.ManifestRequest{
			AppName: "test-app",
			Repo:    &v1alpha1.Repository{},
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: ".",
				Helm: &v1alpha1.ApplicationSourceHelm{
					SkipSchemaValidation: true,
				},
			},
		}

		res, err := service.GenerateManifest(t.Context(), &q)

		require.NoError(t, err)
		assert.Equal(t, []string{"helm template test-app . --include-crds --skip-schema-validation"}, res.Commands)
	})
	t.Run("helm", func(t *testing.T) {
		service := newService(t, "testdata/broken-schema-verification")

		q := apiclient.ManifestRequest{
			AppName: "test-app",
			Repo:    &v1alpha1.Repository{},
			ApplicationSource: &v1alpha1.ApplicationSource{
				Path: ".",
				Helm: &v1alpha1.ApplicationSourceHelm{
					SkipSchemaValidation: false,
				},
			},
		}

		_, err := service.GenerateManifest(t.Context(), &q)

		require.ErrorContains(t, err, "values don't meet the specifications of the schema(s)")
	})
}

func TestGenerateManifest_OCISourceSkipsGitClient(t *testing.T) {
	svc := newService(t, t.TempDir())

	gitCalled := false
	svc.newGitClient = func(_, _ string, _ git.Creds, _, _ bool, _, _ string, _ ...git.ClientOpts) (git.Client, error) {
		gitCalled = true
		return nil, errors.New("git should not be called for OCI")
	}

	req := &apiclient.ManifestRequest{
		HasMultipleSources: true,
		Repo: &v1alpha1.Repository{
			Repo: "oci://example.com/foo",
		},
		ApplicationSource: &v1alpha1.ApplicationSource{
			Path:           "",
			TargetRevision: "v1",
			Ref:            "foo",
			RepoURL:        "oci://example.com/foo",
		},
		ProjectName:        "foo-project",
		ProjectSourceRepos: []string{"*"},
	}

	_, err := svc.GenerateManifest(t.Context(), req)
	require.NoError(t, err)

	// verify that newGitClient was never invoked
	assert.False(t, gitCalled, "GenerateManifest should not invoke Git for OCI sources")
}

func TestGetHelmRepos_InsecureOCIForceHttpPropagatedFromRepo(t *testing.T) {
	q := apiclient.ManifestRequest{
		Repos: []*v1alpha1.Repository{{
			Repo:                 "oci://example.com",
			Username:             "test",
			Password:             "test",
			Type:                 "oci",
			InsecureOCIForceHttp: true,
		}},
		HelmRepoCreds: []*v1alpha1.RepoCreds{},
	}

	helmRepos, err := getHelmRepos("./testdata/oci-dependencies", q.Repos, q.HelmRepoCreds)
	require.NoError(t, err)

	require.Len(t, helmRepos, 1)
	assert.True(t, helmRepos[0].InsecureOCIForceHttp)
}

func TestGetHelmRepos_InsecureOCIForceHttpPropagatedFromRepoCreds(t *testing.T) {
	q := apiclient.ManifestRequest{
		Repos: []*v1alpha1.Repository{},
		HelmRepoCreds: []*v1alpha1.RepoCreds{{
			URL:                  "oci://example.com",
			Username:             "test",
			Password:             "test",
			Type:                 "oci",
			InsecureOCIForceHttp: true,
		}},
	}

	helmRepos, err := getHelmRepos("./testdata/oci-dependencies", q.Repos, q.HelmRepoCreds)
	require.NoError(t, err)

	require.Len(t, helmRepos, 1)
	assert.True(t, helmRepos[0].InsecureOCIForceHttp)
}

func Test_checkoutRevision_PartialClone_UsesFilteredFetch(t *testing.T) {
	ctx := t.Context()
	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
	gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
	gitClient.EXPECT().IsRevisionPresent(ctx, "abc123").Return(false)
	gitClient.EXPECT().ConfigureSparseCheckout([]string{"./mypath"}).Return(nil)

	// The key assertion: Fetch must be called with usePartialClone=true (3rd arg)
	gitClient.EXPECT().Fetch(ctx, "abc123", int64(0), true).Return(nil)
	// Pre-fetch blobs for sparse paths before checkout
	gitClient.EXPECT().FetchSparseBlobs("abc123", []string{"./mypath"}).Return(nil)
	gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
	gitClient.EXPECT().Checkout(ctx, "abc123", false, true).Return("", nil)

	err := checkoutRevision(ctx, gitClient, "abc123", false, 0, []string{"./mypath"}, true)
	require.NoError(t, err)
	gitClient.AssertExpectations(t)
}

func Test_checkoutRevision_NonPartialClone_UsesFullFetch(t *testing.T) {
	// Without partial clone, Fetch should be called with usePartialClone=false
	ctx := t.Context()
	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
	gitClient.EXPECT().IsRevisionPresent(ctx, "abc123").Return(false)
	gitClient.EXPECT().DisableSparseCheckout().Return(nil).Once()

	// Full fetch: usePartialClone=false
	gitClient.EXPECT().Fetch(ctx, "", int64(0), false).Return(nil)
	gitClient.EXPECT().Checkout(ctx, "abc123", false, true).Return("", nil)

	err := checkoutRevision(ctx, gitClient, "abc123", false, 0, nil, true)
	require.NoError(t, err)
	gitClient.AssertExpectations(t)
}

func Test_checkoutRevision_PartialClone_PrefetchesSparseBlobs(t *testing.T) {
	// Verify that FetchSparseBlobs is called before Checkout for partial clone repos
	ctx := t.Context()
	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
	gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
	gitClient.EXPECT().IsRevisionPresent(ctx, "abc123").Return(false)
	gitClient.EXPECT().ConfigureSparseCheckout([]string{"./app1", "./app2"}).Return(nil)
	gitClient.EXPECT().Fetch(ctx, "abc123", int64(0), true).Return(nil)
	gitClient.EXPECT().FetchSparseBlobs("abc123", []string{"./app1", "./app2"}).Return(nil)
	gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
	gitClient.EXPECT().Checkout(ctx, "abc123", false, true).Return("", nil)

	err := checkoutRevision(ctx, gitClient, "abc123", false, 0, []string{"./app1", "./app2"}, true)
	require.NoError(t, err)
	gitClient.AssertExpectations(t)
}

func Test_checkoutRevision_NonPartialClone_SkipsPrefetch(t *testing.T) {
	// Verify that FetchSparseBlobs is NOT called for non-partial-clone repos
	ctx := t.Context()
	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
	gitClient.EXPECT().IsRevisionPresent(ctx, "abc123").Return(false)
	gitClient.EXPECT().DisableSparseCheckout().Return(nil).Once()
	gitClient.EXPECT().Fetch(ctx, "", int64(0), false).Return(nil)
	gitClient.EXPECT().Checkout(ctx, "abc123", false, true).Return("", nil)
	// FetchSparseBlobs should NOT be called — no expectation set

	err := checkoutRevision(ctx, gitClient, "abc123", false, 0, nil, true)
	require.NoError(t, err)
	gitClient.AssertExpectations(t)
}

func Test_fetch_PartialClone_UsesFilteredFetch(t *testing.T) {
	// Bug: fetch() always calls Fetch("", 0, false) even for partial clone repos,
	// causing a full unfiltered fetch with --tags that times out on large repos.
	ctx := t.Context()
	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().IsRevisionPresent(ctx, "abc123").Return(false).Once()

	gitClient.EXPECT().IsRevisionPresent(ctx, "abc123").Return(false).Once()
	// The revision is fetched first: a default-refspec partial fetch pulls every branch's commits and trees.
	gitClient.EXPECT().Fetch(ctx, "abc123", int64(0), true).Return(nil).Once()
	gitClient.EXPECT().IsRevisionPresent(ctx, "abc123").Return(true).Once()

	err := fetch(ctx, gitClient, []string{"abc123"}, 0, true)
	require.NoError(t, err)
	gitClient.AssertExpectations(t)
	gitClient.AssertNotCalled(t, "Fetch", ctx, "", mock.Anything, mock.Anything)
}

// A ref name fetched explicitly only lands in FETCH_HEAD, so fetch must fall back rather than report success.
func Test_fetch_PartialClone_RefNameNotPresentFallsBack(t *testing.T) {
	ctx := t.Context()
	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().IsRevisionPresent(ctx, "main").Return(false).Times(3)
	gitClient.EXPECT().Fetch(ctx, "main", int64(0), true).Return(nil).Once()
	gitClient.EXPECT().Fetch(ctx, "", int64(0), true).Return(nil).Once()
	gitClient.EXPECT().IsRevisionPresent(ctx, "main").Return(true).Once()

	require.NoError(t, fetch(ctx, gitClient, []string{"main"}, 0, true))
	gitClient.AssertExpectations(t)
}

func Test_fetch_NonPartialClone_UsesFullFetch(t *testing.T) {
	ctx := t.Context()
	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().IsRevisionPresent(ctx, "abc123").Return(false).Once()

	// Without partial clone, should use usePartialClone=false (includes --tags)
	gitClient.EXPECT().Fetch(ctx, "", int64(0), false).Return(nil)
	// After fetch, revision is now present
	gitClient.EXPECT().IsRevisionPresent(ctx, "abc123").Return(true).Once()

	err := fetch(ctx, gitClient, []string{"abc123"}, 0, false)
	require.NoError(t, err)
	gitClient.AssertExpectations(t)
}

func Test_fetch_PartialClone_FallbackToDefaultRefspec(t *testing.T) {
	// When the server refuses the explicit fetch, fall back to a filtered default-refspec fetch.
	ctx := t.Context()
	gitClient := &gitmocks.Client{}
	gitClient.EXPECT().IsRevisionPresent(ctx, "abc123").Return(false).Twice()
	gitClient.EXPECT().Fetch(ctx, "abc123", int64(0), true).Return(errors.New("Server does not allow request for unadvertised object")).Once()
	gitClient.EXPECT().Fetch(ctx, "", int64(0), true).Return(nil).Once()
	gitClient.EXPECT().IsRevisionPresent(ctx, "abc123").Return(true).Once()

	err := fetch(ctx, gitClient, []string{"abc123"}, 0, true)
	require.NoError(t, err)
	gitClient.AssertExpectations(t)
}

func TestErrorGetOciDirectories(t *testing.T) {
	type fields struct {
		service *Service
	}
	type args struct {
		ctx     context.Context
		request *apiclient.OciDirectoriesRequest
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    *apiclient.OciDirectoriesResponse
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name:   "InvalidRepo",
			fields: fields{service: newService(t, ".")},
			args: args{
				ctx: t.Context(),
				request: &apiclient.OciDirectoriesRequest{
					Repo:     nil,
					Revision: "v1.0.0",
				},
			},
			want:    nil,
			wantErr: assert.Error,
		},
		{
			name: "ErrorResolveRevision",
			fields: fields{service: func() *Service {
				s, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, paths *iomocks.TempPaths) {
					ociClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything, mock.Anything).Return("", errors.New("unable to resolve revision"))
					paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
					paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
				}, ".")
				return s
			}()},
			args: args{
				ctx: t.Context(),
				request: &apiclient.OciDirectoriesRequest{
					Repo:     &v1alpha1.Repository{Repo: "ghcr.io/example/invalid"},
					Revision: "invalid-tag",
				},
			},
			want:    nil,
			wantErr: assert.Error,
		},
		{
			name: "ErrorExtractingArtifact",
			fields: fields{service: func() *Service {
				s, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, paths *iomocks.TempPaths) {
					ociClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything, mock.Anything).Return("sha256:abc123", nil)
					ociClient.EXPECT().Extract(mock.Anything, mock.Anything).Return("", nil, errors.New("extraction failed"))
					paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
					paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
				}, ".")
				return s
			}()},
			args: args{
				ctx: t.Context(),
				request: &apiclient.OciDirectoriesRequest{
					Repo:     &v1alpha1.Repository{Repo: "oci://ghcr.io/example/manifests"},
					Revision: "v1.0.0",
				},
			},
			want:    nil,
			wantErr: assert.Error,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.fields.service
			got, err := s.GetOciDirectories(tt.args.ctx, tt.args.request)
			if !tt.wantErr(t, err, fmt.Sprintf("GetOciDirectories(%v, %v)", tt.args.ctx, tt.args.request)) {
				return
			}
			assert.Equalf(t, tt.want, got, "GetOciDirectories(%v, %v)", tt.args.ctx, tt.args.request)
		})
	}
}

func TestGetOciDirectories(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "apps", "prod"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "apps", "staging"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "config"), 0o755))

	s, _, cacheMocks := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, paths *iomocks.TempPaths) {
		ociClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything, mock.Anything).Return("sha256:abc123", nil)
		ociClient.EXPECT().Extract(mock.Anything, mock.Anything).Return(tmpDir, utilio.NopCloser, nil)
		paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
	}, ".")

	dirRequest := &apiclient.OciDirectoriesRequest{
		Repo:     &v1alpha1.Repository{Repo: "oci://ghcr.io/example/manifests"},
		Revision: "v1.0.0",
	}

	dirResponse, err := s.GetOciDirectories(t.Context(), dirRequest)
	require.NoError(t, err)
	assert.NotNil(t, dirResponse)

	paths := dirResponse.GetPaths()
	assert.Contains(t, paths, "apps")
	assert.Contains(t, paths, "apps/prod")
	assert.Contains(t, paths, "apps/staging")
	assert.Contains(t, paths, "config")

	dirResponse2, err := s.GetOciDirectories(t.Context(), dirRequest)
	require.NoError(t, err)
	assert.Equal(t, paths, dirResponse2.GetPaths())

	cacheMocks.mockCache.AssertCacheCalledTimes(t, &repositorymocks.CacheCallCounts{
		ExternalSets: 1,
		ExternalGets: 2,
	})
}

func TestErrorGetOciFiles(t *testing.T) {
	type fields struct {
		service *Service
	}
	type args struct {
		ctx     context.Context
		request *apiclient.OciFilesRequest
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    *apiclient.OciFilesResponse
		wantErr assert.ErrorAssertionFunc
	}{
		{
			name:   "InvalidRepo",
			fields: fields{service: newService(t, ".")},
			args: args{
				ctx: t.Context(),
				request: &apiclient.OciFilesRequest{
					Repo:     nil,
					Revision: "v1.0.0",
					Glob:     "*.json",
				},
			},
			want:    nil,
			wantErr: assert.Error,
		},
		{
			name: "ErrorResolveRevision",
			fields: fields{service: func() *Service {
				s, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, paths *iomocks.TempPaths) {
					ociClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything, mock.Anything).Return("", errors.New("unable to resolve revision"))
					paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
					paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
				}, ".")
				return s
			}()},
			args: args{
				ctx: t.Context(),
				request: &apiclient.OciFilesRequest{
					Repo:     &v1alpha1.Repository{Repo: "ghcr.io/example/invalid"},
					Revision: "invalid-tag",
					Glob:     "*.json",
				},
			},
			want:    nil,
			wantErr: assert.Error,
		},
		{
			name: "ErrorExtractingArtifact",
			fields: fields{service: func() *Service {
				s, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, paths *iomocks.TempPaths) {
					ociClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything, mock.Anything).Return("sha256:abc123", nil)
					ociClient.EXPECT().Extract(mock.Anything, mock.Anything).Return("", nil, errors.New("extraction failed"))
					paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
					paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
				}, ".")
				return s
			}()},
			args: args{
				ctx: t.Context(),
				request: &apiclient.OciFilesRequest{
					Repo:     &v1alpha1.Repository{Repo: "oci://ghcr.io/example/manifests"},
					Revision: "v1.0.0",
					Glob:     "*.json",
				},
			},
			want:    nil,
			wantErr: assert.Error,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.fields.service
			got, err := s.GetOciFiles(tt.args.ctx, tt.args.request)
			if !tt.wantErr(t, err, fmt.Sprintf("GetOciFiles(%v, %v)", tt.args.ctx, tt.args.request)) {
				return
			}
			assert.Equalf(t, tt.want, got, "GetOciFiles(%v, %v)", tt.args.ctx, tt.args.request)
		})
	}
}

func TestGetOciFiles(t *testing.T) {
	t.Run("subdirectory pattern", func(t *testing.T) {
		tmpDir := t.TempDir()
		// Create test files
		prodConfig := []byte(`{"cluster": "production", "replicas": 3}`)
		stagingConfig := []byte(`{"cluster": "staging", "replicas": 1}`)

		require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "config"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "config", "prod.json"), prodConfig, 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "config", "staging.json"), stagingConfig, 0o644))
		require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "config", "values.yaml"), []byte("foo: bar"), 0o644))

		s, _, cacheMocks := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, paths *iomocks.TempPaths) {
			ociClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything, mock.Anything).Return("sha256:abc123", nil)
			ociClient.EXPECT().Extract(mock.Anything, mock.Anything).Return(tmpDir, utilio.NopCloser, nil)
			paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
			paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
		}, ".")

		filesRequest := &apiclient.OciFilesRequest{
			Repo:     &v1alpha1.Repository{Repo: "oci://ghcr.io/example/manifests"},
			Revision: "v1.0.0",
			Glob:     "config/*.json",
		}

		fileResponse, err := s.GetOciFiles(t.Context(), filesRequest)
		require.NoError(t, err)
		assert.NotNil(t, fileResponse)

		files := fileResponse.GetFiles()
		assert.Len(t, files, 2)
		assert.Equal(t, prodConfig, files["config/prod.json"])
		assert.Equal(t, stagingConfig, files["config/staging.json"])
		assert.NotContains(t, files, "config/values.yaml")

		fileResponse2, err := s.GetOciFiles(t.Context(), filesRequest)
		require.NoError(t, err)
		assert.Equal(t, files, fileResponse2.GetFiles())

		cacheMocks.mockCache.AssertCacheCalledTimes(t, &repositorymocks.CacheCallCounts{
			ExternalSets: 1,
			ExternalGets: 2,
		})
	})

	t.Run("dot glob returns all regular files", func(t *testing.T) {
		cases := []struct {
			name string
			glob string
		}{
			{name: "empty string defaults to dot", glob: ""},
			{name: "explicit dot", glob: "."},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tmpDir := t.TempDir()
				rootYaml := []byte("root: true")
				appsYaml := []byte("apps: true")
				require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "apps", "prod"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "root.yaml"), rootYaml, 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "apps", "prod.yaml"), appsYaml, 0o644))
				require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "apps", "prod", "nested.yaml"), []byte("nested: true"), 0o644))

				s, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, ociClient *ocimocks.Client, paths *iomocks.TempPaths) {
					ociClient.EXPECT().ResolveRevision(mock.Anything, mock.Anything, mock.Anything).Return("sha256:abc123", nil)
					ociClient.EXPECT().Extract(mock.Anything, mock.Anything).Return(tmpDir, utilio.NopCloser, nil)
					paths.EXPECT().GetPath(mock.Anything).Return(".", nil)
					paths.EXPECT().GetPathIfExists(mock.Anything).Return(".")
				}, ".")

				req := &apiclient.OciFilesRequest{
					Repo:     &v1alpha1.Repository{Repo: "oci://ghcr.io/example/manifests"},
					Revision: "v1.0.0",
					Glob:     tc.glob,
				}

				resp, err := s.GetOciFiles(t.Context(), req)
				require.NoError(t, err)
				require.NotNil(t, resp)

				files := resp.GetFiles()

				assert.Len(t, files, 3)
				assert.YAMLEq(t, string(rootYaml), string(files["root.yaml"]))
				assert.YAMLEq(t, string(appsYaml), string(files["apps/prod.yaml"]))
				assert.Equal(t, []byte("nested: true"), files["apps/prod/nested.yaml"])
				for key := range files {
					assert.False(t, strings.HasPrefix(key, "/"), "key %q should be a relative path", key)
					assert.False(t, strings.HasPrefix(key, "./"), "key %q should not start with ./", key)
				}
			})
		}
	})
}

// A primary source with a tagPrefix that references its own repository at the same targetRevision must
// reuse the already-resolved commit: resolving the ref again without the prefix would yield a different
// commit and trip the same-repository guard.
func TestHelmChartReferencingSameRepoAndRevision_TagPrefix(t *testing.T) {
	const (
		repoURL   = "https://git.example.com/test/repo"
		sha       = "1111111111111111111111111111111111111111"
		revision  = "^1.0.0"
		chartPath = "testdata/my-chart"
	)
	root, err := filepath.Abs(".")
	require.NoError(t, err)
	service, gitClient, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		gitClient.EXPECT().Init().Return(nil)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(true)
		gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil)
		gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil)
		gitClient.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return("", nil)
		gitClient.EXPECT().LsRemote(revision).Return(sha, nil).Once()
		gitClient.EXPECT().Root().Return(root)
		gitClient.EXPECT().IsAnnotatedTag(mock.Anything, mock.Anything).Return(false)
		gitClient.EXPECT().VerifyCommitSignature(mock.Anything, mock.Anything).Return("", nil)
		paths.EXPECT().GetPath(mock.Anything).Return(root, nil)
		paths.EXPECT().GetPathIfExists(mock.Anything).Return(root)
		paths.EXPECT().GetPaths().Return(map[string]string{"fake-nonce": root})
	}, root)

	spec := v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{RepoURL: repoURL, Path: chartPath, TargetRevision: revision, TagPrefix: "myapp/", Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"$ref/testdata/my-chart/my-chart-values.yaml"},
			}},
			{Ref: "ref", RepoURL: repoURL, TargetRevision: revision},
		},
	}
	refSources, err := argo.GetRefSources(t.Context(), spec.Sources, spec.Project, func(_ context.Context, _ string, _ string) (*v1alpha1.Repository, error) {
		return &v1alpha1.Repository{Repo: repoURL}, nil
	}, []string{})
	require.NoError(t, err)
	request := &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{Repo: repoURL}, ApplicationSource: &spec.Sources[0], Revision: revision, NoCache: true, RefSources: refSources, HasMultipleSources: true,
		ProjectName: "something", ProjectSourceRepos: []string{"*"},
	}
	response, err := service.GenerateManifest(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, sha, response.Revision)
	gitClient.AssertExpectations(t)
}

// The OCI ref tag is resolved once by runRepoOperation; manifest generation must reuse that digest
// instead of asking the registry again.
func TestHelmChartReferencingOCIValues_ResolvesRevisionOnce(t *testing.T) {
	const digest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, helmClient *helmmocks.Client, ociClient *ocimocks.Client, paths *iomocks.TempPaths) {
		paths.EXPECT().GetPaths().Return(nil)
		helmClient.EXPECT().GetIndex(mock.Anything, mock.AnythingOfType("bool"), mock.Anything).Return(&helm.Index{Entries: map[string]helm.Entries{
			"my-chart": {{Version: "1.1.0"}},
		}}, nil)
		helmClient.EXPECT().ExtractChart(mock.Anything, "my-chart", "1.1.0", false, int64(0), false).Return("./testdata/my-chart", utilio.NopCloser, nil)
		helmClient.EXPECT().CleanChartCache("my-chart", "1.1.0").Return(nil)
		ociClient.EXPECT().ResolveRevision(mock.Anything, "1.0.0", mock.Anything).Return(digest, nil).Once()
		ociClient.EXPECT().CleanCache(digest).Return(nil)
		ociClient.EXPECT().Extract(mock.Anything, digest).Return("./testdata/my-chart", utilio.NopCloser, nil)
	}, ".")
	spec := v1alpha1.ApplicationSpec{
		Sources: []v1alpha1.ApplicationSource{
			{RepoURL: "https://helm.example.com", Chart: "my-chart", TargetRevision: ">= 1.0.0", Helm: &v1alpha1.ApplicationSourceHelm{
				ValueFiles: []string{"$ref/testdata/oci-ref-values/values.yaml"},
			}},
			{Ref: "ref", RepoURL: "oci://registry.example.com/config/app-values", TargetRevision: "1.0.0"},
		},
	}
	refSources, err := argo.GetRefSources(t.Context(), spec.Sources, spec.Project, func(_ context.Context, _ string, _ string) (*v1alpha1.Repository, error) {
		return &v1alpha1.Repository{Repo: "oci://registry.example.com/config/app-values"}, nil
	}, []string{})
	require.NoError(t, err)
	request := &apiclient.ManifestRequest{
		Repo: &v1alpha1.Repository{}, ApplicationSource: &spec.Sources[0], NoCache: true, RefSources: refSources, HasMultipleSources: true, ProjectName: "something",
		ProjectSourceRepos: []string{"*"},
	}
	_, err = service.GenerateManifest(t.Context(), request)
	require.NoError(t, err)
}

func TestVerifyHelmProvenance(t *testing.T) {
	si := &v1alpha1.SourceIntegrity{Helm: &v1alpha1.SourceIntegrityHelm{Policies: []*v1alpha1.SourceIntegrityHelmPolicy{{
		Repos:      []v1alpha1.SourceIntegrityHelmPolicyRepo{{URL: "https://helm.example.com/*"}},
		Provenance: &v1alpha1.SourceIntegrityHelmPolicyProvenance{Keys: []string{"D56C4FCA57A46444"}},
	}}}}
	source := &v1alpha1.ApplicationSource{RepoURL: "https://helm.example.com/charts", Chart: "my-chart"}
	// extracted returns an extraction path with the given files saved next to it.
	extracted := func(t *testing.T, siblings map[string]string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "my-chart")
		for suffix, content := range siblings {
			require.NoError(t, os.WriteFile(path+suffix, []byte(content), 0o600))
		}
		return path
	}

	t.Run("no matching policy is not checked", func(t *testing.T) {
		other := &v1alpha1.ApplicationSource{RepoURL: "https://other.example.com", Chart: "my-chart"}
		result, err := verifyHelmProvenance(t.Context(), si, other, extracted(t, nil), "my-chart", "1.1.0")
		require.NoError(t, err)
		assert.Nil(t, result)
	})

	t.Run("no chart digest is an error", func(t *testing.T) {
		_, err := verifyHelmProvenance(t.Context(), si, source, extracted(t, nil), "my-chart", "1.1.0")
		require.EqualError(t, err, "could not access chart for provenance verification: https://helm.example.com/charts is not a Helm chart")
	})

	t.Run("chart without .prov is an error", func(t *testing.T) {
		_, err := verifyHelmProvenance(t.Context(), si, source, extracted(t, map[string]string{helm.ChartDigestSuffix: "sha256:2222"}), "my-chart", "1.1.0")
		require.EqualError(t, err, "could not access chart for provenance verification: chart has no provenance file (.prov)")
	})
}

func TestGenerateManifest_HelmProvenance(t *testing.T) {
	root := t.TempDir()
	chartPath := filepath.Join(root, "my-chart")
	require.NoError(t, os.Mkdir(chartPath, 0o700))
	require.NoError(t, os.WriteFile(chartPath+helm.ChartDigestSuffix, []byte("sha256:2222"), 0o600))
	service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, helmClient *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		paths.EXPECT().GetPaths().Return(map[string]string{"fake-nonce": root})
		helmClient.EXPECT().GetIndex(mock.Anything, mock.Anything, mock.Anything).Return(&helm.Index{Entries: map[string]helm.Entries{"my-chart": {{Version: "1.1.0"}}}}, nil)
		helmClient.EXPECT().CleanChartCache("my-chart", "1.1.0").Return(nil)
		helmClient.EXPECT().ExtractChart(mock.Anything, "my-chart", "1.1.0", false, int64(0), false).Return(chartPath, utilio.NopCloser, nil)
	}, root)

	_, err := service.GenerateManifest(t.Context(), &apiclient.ManifestRequest{
		Repo:               &v1alpha1.Repository{Repo: "https://helm.example.com"},
		ApplicationSource:  &v1alpha1.ApplicationSource{Chart: "my-chart", TargetRevision: ">= 1.0.0", RepoURL: "https://helm.example.com"},
		NoCache:            true,
		ProjectName:        "something",
		ProjectSourceRepos: []string{"*"},
		SourceIntegrity: &v1alpha1.SourceIntegrity{Helm: &v1alpha1.SourceIntegrityHelm{Policies: []*v1alpha1.SourceIntegrityHelmPolicy{{
			Repos:      []v1alpha1.SourceIntegrityHelmPolicyRepo{{URL: "*"}},
			Provenance: &v1alpha1.SourceIntegrityHelmPolicyProvenance{Keys: []string{"D56C4FCA57A46444"}},
		}}}},
	})
	require.ErrorContains(t, err, "chart has no provenance file (.prov)")
}

func TestFetchSyncedRevisionReleasesLockOnPanic(t *testing.T) {
	s, _, _ := newServiceWithMocks(t, ".")
	revision := "0123456789012345678901234567890123456789"
	root := t.TempDir()

	panicking := &gitmocks.Client{}
	panicking.EXPECT().Root().Return(root)
	panicking.EXPECT().IsRevisionPresent(mock.Anything, revision).Return(false)
	panicking.EXPECT().Fetch(mock.Anything, revision, int64(1), false).RunAndReturn(func(context.Context, string, int64, bool) error {
		panic("fetch failed")
	})
	require.Panics(t, func() {
		_ = s.fetchSyncedRevision(t.Context(), panicking, revision, 1, false)
	})

	healthy := &gitmocks.Client{}
	healthy.EXPECT().Root().Return(root)
	healthy.EXPECT().IsRevisionPresent(mock.Anything, revision).Return(false)
	healthy.EXPECT().Fetch(mock.Anything, revision, int64(1), false).Return(nil)
	done := make(chan error, 1)
	go func() {
		done <- s.fetchSyncedRevision(t.Context(), healthy, revision, 1, false)
	}()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("fetch lock is still held after a panic in an earlier fetch")
	}
}

const (
	inspectTargetRevision   = "v1.0.0"
	inspectResolvedRevision = "632039659e542ed7de0c170a4fcc1c571b288fc0"
)

func defaultInspectGitPolicy() *v1alpha1.SourceIntegrityGitPolicy {
	return &v1alpha1.SourceIntegrityGitPolicy{
		GPG: &v1alpha1.SourceIntegrityGitPolicyGPG{
			Mode: v1alpha1.SourceIntegrityGitPolicyGPGModeStrict,
			Keys: []string{"f24e21389b25a3c1"},
		},
	}
}

func defaultInspectGitRequest() *apiclient.InspectGitSourceIntegrityRequest {
	return &apiclient.InspectGitSourceIntegrityRequest{
		Repo: &v1alpha1.Repository{
			Repo: "https://github.com/argoproj/argo-cd.git",
		},
		Revision: inspectTargetRevision,
		Policy:   defaultInspectGitPolicy(),
	}
}

func setupInspectGitService(t *testing.T, configure func(*gitmocks.Client)) *Service {
	t.Helper()
	root := t.TempDir()
	service, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		paths.EXPECT().GetPath(mock.Anything).Return(root, nil)
		gitClient.EXPECT().LsRemote(inspectTargetRevision).Return(inspectResolvedRevision, nil)
		gitClient.EXPECT().Root().Return(root)
		gitClient.EXPECT().IsRevisionPresent(mock.Anything, inspectResolvedRevision).Return(false)
		configure(gitClient)
	}, root)
	return service
}

func expectInspectGitFetchAndCheckout(gitClient *gitmocks.Client) {
	gitClient.EXPECT().Init().Return(nil)
	gitClient.EXPECT().Fetch(mock.Anything, "", mock.Anything, mock.Anything).Return(nil).Once()
	gitClient.EXPECT().DisableSparseCheckout().Maybe().Return(nil).Once()
	gitClient.EXPECT().EnsureNotShallow(mock.Anything).Return(nil).Once()
	gitClient.EXPECT().Checkout(mock.Anything, inspectResolvedRevision, mock.Anything, mock.Anything).Return("", nil).Once()
}

func TestInspectGitSourceIntegrity(t *testing.T) {
	t.Run("invalid request repo nil", func(t *testing.T) {
		service := setupInspectGitService(t, func(_ *gitmocks.Client) { /* no-op */ })
		_, err := service.InspectGitSourceIntegrity(t.Context(), &apiclient.InspectGitSourceIntegrityRequest{
			Repo:      nil,
			Policy:    defaultInspectGitPolicy(),
			Revision:  inspectTargetRevision,
			TagPrefix: "",
		})
		require.Error(t, err)
		require.ErrorContains(t, err, "must pass a valid repo")
	})
	t.Run("invalid request policy nil", func(t *testing.T) {
		service := setupInspectGitService(t, func(_ *gitmocks.Client) { /* no-op */ })
		_, err := service.InspectGitSourceIntegrity(t.Context(), &apiclient.InspectGitSourceIntegrityRequest{
			Repo: &v1alpha1.Repository{
				Repo: "https://github.com/argoproj/argo-cd.git",
			},
			Policy:    nil,
			Revision:  inspectTargetRevision,
			TagPrefix: "",
		})
		require.Error(t, err)
		require.ErrorContains(t, err, "must pass a valid git source integrity policy")
	})

	t.Run("all valid has empty commits in resp", func(t *testing.T) {
		service := setupInspectGitService(t, func(gitClient *gitmocks.Client) {
			expectInspectGitFetchAndCheckout(gitClient)
			gitClient.EXPECT().
				LsSignatures(mock.Anything, inspectTargetRevision, true).
				RunAndReturn(LsSignaturesMockOk)
		})

		resp, err := service.InspectGitSourceIntegrity(t.Context(), defaultInspectGitRequest())
		require.NoError(t, err)
		assert.Equal(t, inspectResolvedRevision, resp.ResolvedRevision)
		assert.Empty(t, resp.Commits)
	})

	t.Run("all invalid has all in resp", func(t *testing.T) {
		service := setupInspectGitService(t, func(gitClient *gitmocks.Client) {
			expectInspectGitFetchAndCheckout(gitClient)
			gitClient.EXPECT().
				LsSignatures(mock.Anything, inspectTargetRevision, true).
				RunAndReturn(LsSignaturesMockGitError)
		})

		resp, err := service.InspectGitSourceIntegrity(t.Context(), defaultInspectGitRequest())
		require.NoError(t, err)
		require.Len(t, resp.Commits, 2)
		assert.Equal(t, "171589b8001a0bd78bb311cb03c9d129c6f91de1", resp.Commits[0].Revision)
		assert.Equal(t, "Late Fred <lfred@acme.com>", resp.Commits[0].Author)
		assert.Equal(t, "Fri Oct 31 14:42:39 2025 +0100", resp.Commits[0].Date)
		assert.Equal(t, "EXPIRED", resp.Commits[0].KeyId)
		assert.Equal(t, "Expired key", resp.Commits[0].Subject)
		assert.Equal(t, "signed with expired key (key_id=EXPIRED)", resp.Commits[0].VerificationResult)
		assert.Equal(t, "111589b8001a0bd78bb311cb03c9d129c6f91de1", resp.Commits[1].Revision)
		assert.Equal(t, "Unsigned <unsigned@acme.com>", resp.Commits[1].Author)
		assert.Equal(t, "Fri Oct 31 14:42:39 2025 +0100", resp.Commits[1].Date)
		assert.Empty(t, resp.Commits[1].KeyId)
		assert.Equal(t, "unsigned (key_id=)", resp.Commits[1].VerificationResult)
		assert.Equal(t, "Unsigned commit", resp.Commits[1].Subject)
	})

	t.Run("some valid some invalid has only invalid in resp", func(t *testing.T) {
		service := setupInspectGitService(t, func(gitClient *gitmocks.Client) {
			expectInspectGitFetchAndCheckout(gitClient)
			gitClient.EXPECT().
				LsSignatures(mock.Anything, inspectTargetRevision, true).
				RunAndReturn(func(_ context.Context, _ string, _ bool) ([]git.RevisionSignatureInfo, string, error) {
					return []git.RevisionSignatureInfo{
						{
							Revision:           "d71589b8001a0bd78bb311cb03c9d129c6f91de1",
							VerificationResult: git.GPGVerificationResultGood,
							SignatureKeyID:     "f24e21389b25a3c1",
							Date:               "Fri Oct 31 14:42:39 2025 +0100",
							AuthorIdentity:     "Jane Doe <jdoe@acme.com>",
							Subject:            "Add test commit",
						},
						{
							Revision:           "111589b8001a0bd78bb311cb03c9d129c6f91de1",
							VerificationResult: git.GPGVerificationResultUnsigned,
							SignatureKeyID:     "",
							Date:               "Fri Oct 31 14:42:39 2025 +0100",
							AuthorIdentity:     "Unsigned <unsigned@acme.com>",
							Subject:            "Fix app port",
						},
					}, "", nil
				})
		})

		resp, err := service.InspectGitSourceIntegrity(t.Context(), defaultInspectGitRequest())
		require.NoError(t, err)
		require.Len(t, resp.Commits, 1)
		assert.Equal(t, "111589b8001a0bd78bb311cb03c9d129c6f91de1", resp.Commits[0].Revision)
		assert.Equal(t, "unsigned (key_id=)", resp.Commits[0].VerificationResult)
		assert.Equal(t, "Fix app port", resp.Commits[0].Subject)
	})

	t.Run("error listing signatures", func(t *testing.T) {
		service := setupInspectGitService(t, func(gitClient *gitmocks.Client) {
			expectInspectGitFetchAndCheckout(gitClient)
			gitClient.EXPECT().
				LsSignatures(mock.Anything, inspectTargetRevision, true).
				Return(nil, "", errors.New("boom"))
		})

		_, err := service.InspectGitSourceIntegrity(t.Context(), defaultInspectGitRequest())
		require.ErrorContains(t, err, "error listing signatures:")
		require.ErrorContains(t, err, "boom")
	})

	t.Run("error acquiring repo lock", func(t *testing.T) {
		service := setupInspectGitService(t, func(gitClient *gitmocks.Client) {
			gitClient.EXPECT().Init().Return(errors.New("init failed"))
			gitClient.EXPECT().RepoURL().Return("https://github.com/argoproj/argo-cd.git")
		})

		_, err := service.InspectGitSourceIntegrity(t.Context(), defaultInspectGitRequest())
		require.ErrorContains(t, err, "error acquiring repo lock:")
		require.ErrorContains(t, err, "init failed")
	})

	t.Run("LsRemote failure", func(t *testing.T) {
		root := t.TempDir()
		service, _, _ := newServiceWithOpt(t, func(gitClient *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
			paths.EXPECT().GetPath(mock.Anything).Return(root, nil)
			gitClient.EXPECT().LsRemote(inspectTargetRevision).Return("", errors.New("ls-remote failed"))
			gitClient.EXPECT().Root().Return(root)
		}, root)

		_, err := service.InspectGitSourceIntegrity(t.Context(), defaultInspectGitRequest())
		require.Error(t, err)
		require.ErrorContains(t, err, "ls-remote failed")
	})
}

// crossRefRepo is a git repository used by the cross-referencing multi-source tests below. It holds a Helm chart at
// "chart" and a values file at "values.yaml".
type crossRefRepo struct {
	url  string
	root string
	// shas maps the revisions requested for this repo to the commit SHAs they resolve to.
	shas map[string]string
	// lsRemote, if set, replaces shas to resolve revisions.
	lsRemote func(revision string) (string, error)
	// checkouts records the commit SHAs checked out in this repo.
	checkouts *[]string
	// checkoutErr, if set, makes every checkout of this repo fail.
	checkoutErr error
	// onCheckout, if set, is called at the start of every checkout of this repo.
	onCheckout func()
	// sparsePaths, if set, makes this a sparse checkout of url, which has its own checkout directory.
	sparsePaths []string
}

func newCrossRefRepo(t *testing.T, url, name string, shas map[string]string) crossRefRepo {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"chart/Chart.yaml":        "apiVersion: v2\nname: " + name + "\nversion: 0.1.0\n",
		"chart/templates/cm.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\ndata:\n  from: {{ .Values.from | quote }}\n",
		"chart/values.yaml":       "from: own-chart\n",
		"values.yaml":             "from: " + name + "-values\n",
	}
	for path, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(content), 0o644))
	}
	return crossRefRepo{url: url, root: root, shas: shas, checkouts: &[]string{}}
}

// newCrossRefService returns a service for the given repos. Every git client blocks in VerifyCommitSignature, which
// runs after an operation has locked its source's repo, until all expected operations have reached it or a short
// timeout passes. This makes operations that take their locks one by one hold their first lock at the same time.
func newCrossRefService(t *testing.T, operations int, repos ...crossRefRepo) *Service {
	t.Helper()
	var arrived atomic.Int32
	allArrived := make(chan struct{})
	barrier := func(context.Context, string) (string, error) {
		if arrived.Add(1) == int32(operations) {
			close(allArrived)
		}
		select {
		case <-allArrived:
		case <-time.After(2 * time.Second):
		}
		return "", nil
	}

	clients := map[string]*gitmocks.Client{}
	var checkoutsMu sync.Mutex
	service, _, _ := newServiceWithOpt(t, func(_ *gitmocks.Client, _ *helmmocks.Client, _ *ocimocks.Client, paths *iomocks.TempPaths) {
		allPaths := map[string]string{}
		for _, repo := range repos {
			client := &gitmocks.Client{}
			client.EXPECT().Root().Return(repo.root).Maybe()
			client.EXPECT().Init().Return(nil).Maybe()
			client.EXPECT().IsRevisionPresent(mock.Anything, mock.Anything).Return(true).Maybe()
			client.EXPECT().Checkout(mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, sha string, _ bool, _ bool) (string, error) {
				if repo.onCheckout != nil {
					repo.onCheckout()
				}
				if repo.checkoutErr != nil {
					return "", repo.checkoutErr
				}
				checkoutsMu.Lock()
				defer checkoutsMu.Unlock()
				*repo.checkouts = append(*repo.checkouts, sha)
				return "", nil
			}).Maybe()
			client.EXPECT().Fetch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
			client.EXPECT().DisableSparseCheckout().Return(nil).Maybe()
			client.EXPECT().ConfigureSparseCheckout(mock.Anything).Return(nil).Maybe()
			client.EXPECT().FetchSparseBlobs(mock.Anything, mock.Anything).Return(nil).Maybe()
			client.EXPECT().IsAnnotatedTag(mock.Anything, mock.Anything).Return(false).Maybe()
			client.EXPECT().EnsureNotShallow(mock.Anything).Return(nil).Maybe()
			client.EXPECT().VerifyCommitSignature(mock.Anything, mock.Anything).RunAndReturn(barrier).Maybe()
			if repo.lsRemote != nil {
				client.EXPECT().LsRemote(mock.Anything).RunAndReturn(repo.lsRemote).Maybe()
			}
			for revision, sha := range repo.shas {
				client.EXPECT().LsRemote(revision).Return(sha, nil).Maybe()
				client.EXPECT().LsRemote(sha).Return(sha, nil).Maybe()
			}
			clients[repo.root] = client
			key := repoPathKey(v1alpha1.Repository{Repo: repo.url, SparsePaths: repo.sparsePaths})
			allPaths[key] = repo.root
			paths.EXPECT().GetPath(key).Return(repo.root, nil).Maybe()
			paths.EXPECT().GetPathIfExists(key).Return(repo.root).Maybe()
		}
		paths.EXPECT().GetPaths().Return(allPaths).Maybe()
		paths.EXPECT().Add(mock.Anything, mock.Anything).Maybe()
	}, ".")
	service.newGitClient = func(rawRepoURL string, root string, _ git.Creds, _ bool, _ bool, _ string, _ string, _ ...git.ClientOpts) (git.Client, error) {
		client, ok := clients[root]
		if !ok {
			return nil, fmt.Errorf("unexpected repo %s", rawRepoURL)
		}
		return client, nil
	}
	// The deadlock needs operations to run concurrently.
	service.parallelismLimitSemaphore = nil
	return service
}

// crossRefManifestRequest renders the chart of repo at revision with the values file of refRepo at refRevision.
func crossRefManifestRequest(repo crossRefRepo, revision string, refRepo crossRefRepo, refRevision string) *apiclient.ManifestRequest {
	return &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{Repo: repo.url, Type: "git"},
		AppName: "app",
		ApplicationSource: &v1alpha1.ApplicationSource{
			RepoURL:        repo.url,
			Path:           "chart",
			TargetRevision: revision,
			Helm:           &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$ref/values.yaml"}},
		},
		RefSources: map[string]*v1alpha1.RefTarget{
			"$ref": {Repo: v1alpha1.Repository{Repo: refRepo.url, Type: "git"}, TargetRevision: refRevision},
		},
		HasMultipleSources: true,
		NoCache:            true,
		ProjectName:        "default",
		ProjectSourceRepos: []string{"*"},
	}
}

// waitAll fails the test if any of the operations has not finished within the timeout.
func waitAll(t *testing.T, timeout time.Duration, operations map[string]func()) {
	t.Helper()
	var wg sync.WaitGroup
	done := make(chan struct{})
	for _, op := range operations {
		wg.Go(op)
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(timeout):
		names := make([]string, 0, len(operations))
		for name := range operations {
			names = append(names, name)
		}
		t.Fatalf("operations %v did not finish within %s: repo locks deadlocked", names, timeout)
	}
}

// Regression test for https://github.com/argoproj/argo-cd/issues/24365: two multi-source apps whose sources $ref
// each other's repos at different revisions must not deadlock the repo-server.
func TestGenerateManifest_CrossReferencingSourcesDoNotDeadlock(t *testing.T) {
	repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{
		"pr-1": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1",
		"pr-2": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2",
	})
	repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{
		"old-head": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1",
		"new-head": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2",
	})
	service := newCrossRefService(t, 2, repoA, repoB)

	var chartRes, stackRes *apiclient.ManifestResponse
	var chartErr, stackErr error
	waitAll(t, 15*time.Second, map[string]func(){
		// The app chart from repo A, with values from repo B (locks A, then B)...
		"chart": func() {
			chartRes, chartErr = service.GenerateManifest(t.Context(), crossRefManifestRequest(repoA, "pr-1", repoB, "old-head"))
		},
		// ...while the shared stack from repo B at a newer HEAD renders with values from repo A (locks B, then A).
		"stack": func() {
			stackRes, stackErr = service.GenerateManifest(t.Context(), crossRefManifestRequest(repoB, "new-head", repoA, "pr-2"))
		},
	})

	require.NoError(t, chartErr)
	require.NoError(t, stackErr)
	require.Len(t, chartRes.Manifests, 1)
	require.Len(t, stackRes.Manifests, 1)
	assert.Contains(t, chartRes.Manifests[0], `"from":"repo-b-values"`)
	assert.Contains(t, stackRes.Manifests[0], `"from":"repo-a-values"`)
}

// Same as TestGenerateManifest_CrossReferencingSourcesDoNotDeadlock, but with app details (which also locks referenced
// sources) on one side.
func TestGetAppDetails_CrossReferencingSourcesDoNotDeadlock(t *testing.T) {
	repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{
		"pr-1": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1",
		"pr-2": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2",
	})
	repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{
		"old-head": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1",
		"new-head": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2",
	})
	service := newCrossRefService(t, 2, repoA, repoB)

	stackReq := crossRefManifestRequest(repoB, "new-head", repoA, "pr-2")
	var chartErr, detailsErr error
	var details *apiclient.RepoAppDetailsResponse
	waitAll(t, 15*time.Second, map[string]func(){
		"chart": func() {
			_, chartErr = service.GenerateManifest(t.Context(), crossRefManifestRequest(repoA, "pr-1", repoB, "old-head"))
		},
		"details": func() {
			details, detailsErr = service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
				Repo:       stackReq.Repo,
				Source:     stackReq.ApplicationSource,
				RefSources: stackReq.RefSources,
				NoCache:    true,
				AppName:    "app",
			})
		},
	})

	require.NoError(t, chartErr)
	require.NoError(t, detailsErr)
	require.NotNil(t, details.Helm)
	assert.Contains(t, details.Helm.Parameters, &v1alpha1.HelmParameter{Name: "from", Value: "repo-a-values"})
}

// A referenced source must be resolved once per operation: if its branch moves while the manifests are generated, the
// commit that is checked out must be the one the cache key records.
func TestGenerateManifest_ReferencedSourceResolvedOnce(t *testing.T) {
	const (
		oldHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1"
		newHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2"
	)
	repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{
		"pr-1": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1",
	})
	repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", nil)
	var resolutions atomic.Int32
	// The first resolution of HEAD sees the old commit; a commit lands on repo B right after it.
	repoB.lsRemote = func(revision string) (string, error) {
		switch revision {
		case "HEAD":
			if resolutions.Add(1) == 1 {
				return oldHead, nil
			}
			return newHead, nil
		case oldHead, newHead:
			return revision, nil
		}
		return "", fmt.Errorf("unexpected revision %s", revision)
	}
	service := newCrossRefService(t, 1, repoA, repoB)

	res, err := service.GenerateManifest(t.Context(), crossRefManifestRequest(repoA, "pr-1", repoB, "HEAD"))
	require.NoError(t, err)
	require.Len(t, res.Manifests, 1)
	assert.Equal(t, int32(1), resolutions.Load(), "referenced source HEAD resolved more than once")
	assert.Equal(t, []string{oldHead}, *repoB.checkouts)
}

// A source that $refs its own repository is checked out once: a ref to the same commit shares the source's checkout and
// lock, and a ref to another commit is rejected before any lock is taken.
func TestGenerateManifest_SelfReferencingSource(t *testing.T) {
	const (
		pr1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"
		pr2 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2"
	)

	t.Run("same commit", func(t *testing.T) {
		repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{"pr-1": pr1})
		service := newCrossRefService(t, 1, repoA)

		// "pr-1" and its commit SHA are different revisions that resolve to the same commit.
		res, err := service.GenerateManifest(t.Context(), crossRefManifestRequest(repoA, "pr-1", repoA, pr1))
		require.NoError(t, err)
		require.Len(t, res.Manifests, 1)
		assert.Contains(t, res.Manifests[0], `"from":"repo-a-values"`)
		assert.Equal(t, []string{pr1}, *repoA.checkouts)
	})

	t.Run("different commit", func(t *testing.T) {
		repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{"pr-1": pr1, "pr-2": pr2})
		service := newCrossRefService(t, 1, repoA)

		_, err := service.GenerateManifest(t.Context(), crossRefManifestRequest(repoA, "pr-1", repoA, "pr-2"))
		require.ErrorContains(t, err, "cannot reference a different revision of the same repository")
		assert.Empty(t, *repoA.checkouts)
	})

	t.Run("same commit with different sparse paths", func(t *testing.T) {
		// A sparse checkout of the same repository has its own checkout directory, so it must be checked out and
		// locked on its own instead of sharing the source's checkout.
		repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{"pr-1": pr1})
		sparseA := newCrossRefRepo(t, repoA.url, "repo-a-sparse", map[string]string{"pr-1": pr1})
		sparseA.sparsePaths = []string{"values"}
		service := newCrossRefService(t, 1, repoA, sparseA)

		req := crossRefManifestRequest(repoA, "pr-1", repoA, pr1)
		req.RefSources["$ref"].Repo.SparsePaths = sparseA.sparsePaths
		res, err := service.GenerateManifest(t.Context(), req)
		require.NoError(t, err)
		require.Len(t, res.Manifests, 1)
		assert.Contains(t, res.Manifests[0], `"from":"repo-a-sparse-values"`)
		assert.Equal(t, []string{pr1}, *repoA.checkouts)
		assert.Equal(t, []string{pr1}, *sparseA.checkouts)

		// Both checkouts are released.
		for _, repo := range []crossRefRepo{repoA, sparseA} {
			closer, err := service.repoLock.Lock(repo.root, "other", false, func(bool) (goio.Closer, error) { return utilio.NopCloser, nil })
			require.NoError(t, err)
			require.NoError(t, closer.Close())
		}
	})
}

// OCI and Helm chart sources are not locked by repoLock, so only their referenced git source is locked. It must stay
// locked until the manifests are generated, and be released afterwards.
func TestGenerateManifest_ChartSourceReferencingGitSource(t *testing.T) {
	const (
		digest  = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
		oldHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1"
		newHead = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2"
	)
	for _, kind := range []string{"oci", "helm"} {
		t.Run(kind, func(t *testing.T) {
			// The OCI artifact or Helm chart is extracted to the chart repo's directory.
			chart := newCrossRefRepo(t, "oci://registry.example.com/charts/app", "chart-app", nil)
			if kind == "helm" {
				chart.url = "https://charts.example.com"
			}
			repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{
				"old-head": oldHead,
				"new-head": newHead,
			})
			service := newCrossRefService(t, 1, repoB)
			var request func(refRevision string) *apiclient.ManifestRequest
			switch kind {
			case "oci":
				ociClient := &ocimocks.Client{}
				ociClient.EXPECT().ResolveRevision(mock.Anything, "1.0.0", mock.Anything).Return(digest, nil).Maybe()
				ociClient.EXPECT().CleanCache(digest).Return(nil).Maybe()
				ociClient.EXPECT().Extract(mock.Anything, digest).Return(chart.root, utilio.NopCloser, nil).Maybe()
				service.newOCIClient = func(_ string, _ oci.Creds, _ string, _ string, _ []string, _ ...oci.ClientOpts) (oci.Client, error) {
					return ociClient, nil
				}
				request = func(refRevision string) *apiclient.ManifestRequest {
					req := crossRefManifestRequest(chart, "1.0.0", repoB, refRevision)
					req.Repo = &v1alpha1.Repository{Repo: chart.url, Type: "oci"}
					return req
				}
			case "helm":
				helmClient := &helmmocks.Client{}
				helmClient.EXPECT().CleanChartCache("app", "1.0.0").Return(nil).Maybe()
				helmClient.EXPECT().ExtractChart(mock.Anything, "app", "1.0.0", false, mock.Anything, mock.Anything).Return(filepath.Join(chart.root, "chart"), utilio.NopCloser, nil).Maybe()
				service.newHelmClient = func(_ string, _ helm.Creds, _ bool, _ string, _ string, _ ...helm.ClientOpts) helm.Client {
					return helmClient
				}
				request = func(refRevision string) *apiclient.ManifestRequest {
					req := crossRefManifestRequest(chart, "1.0.0", repoB, refRevision)
					req.Repo = &v1alpha1.Repository{Repo: chart.url, Type: "helm"}
					req.ApplicationSource.Chart = "app"
					req.ApplicationSource.Path = ""
					return req
				}
			}

			// While Helm reads repo B's values file, repo B must still be locked: another operation cannot take it at
			// another commit.
			nop := func(_ bool) (goio.Closer, error) { return utilio.NopCloser, nil }
			var heldWhileRead atomic.Bool
			valuesRead := serveFileOnce(t, filepath.Join(repoB.root, "values.yaml"), []byte("from: repo-b-values\n"), func() {
				closer, acquired, err := service.repoLock.state(repoB.root).tryLock("probe", true, nop)
				if assert.NoError(t, err) && acquired {
					utilio.Close(closer)
				}
				heldWhileRead.Store(!acquired)
			})

			res, err := service.GenerateManifest(t.Context(), request("old-head"))
			require.NoError(t, err)
			require.Len(t, res.Manifests, 1)
			assert.Contains(t, res.Manifests[0], `"from":"repo-b-values"`)
			assert.Equal(t, []string{oldHead}, *repoB.checkouts)
			select {
			case <-valuesRead:
			case <-time.After(5 * time.Second):
				t.Fatal("Helm did not read repo B's values file")
			}
			assert.True(t, heldWhileRead.Load(), "repo B was released before Helm read its values")

			// Repo B is released once the manifests are generated.
			closer, acquired, err := service.repoLock.state(repoB.root).tryLock("probe", true, nop)
			require.NoError(t, err)
			require.True(t, acquired, "repo B was not released after the manifests were generated")
			utilio.Close(closer)

			// The lock on repo B was released, so it can be checked out at another commit.
			waitAll(t, 15*time.Second, map[string]func(){
				"new-head": func() {
					_, err = service.GenerateManifest(t.Context(), request("new-head"))
				},
			})
			require.NoError(t, err)
			assert.Equal(t, []string{oldHead, newHead}, *repoB.checkouts)
		})
	}
}

// resolveGitRefSource must not lock a referenced source while the caller holds another repository lock: if the caller
// passed the referenced sources it locked and this one is not among them, it fails instead.
func TestResolveGitRefSource_FailsIfReferencedSourceWasNotLocked(t *testing.T) {
	repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{
		"old-head": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1",
	})
	service := newCrossRefService(t, 1, repoB)
	refSource := &v1alpha1.RefTarget{Repo: v1alpha1.Repository{Repo: repoB.url, Type: "git"}, TargetRevision: "old-head"}
	_, _, err := service.resolveGitRefSource(t.Context(), refSourceResolveRequest{
		refSourceMapping:  refSource,
		normalizedRepoURL: refSource.Repo.NormalizeRepoURL(),
		refVar:            "$ref",
		lockedRefSources:  map[string]lockedRefSource{},
	})
	require.ErrorContains(t, err, "was not locked together with the source repository")
	assert.Empty(t, *repoB.checkouts)
}

// When a referenced source cannot be checked out, the error names that repository, and the source's own lock is
// released.
func TestGenerateManifest_ReferencedSourceCheckoutFails(t *testing.T) {
	repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{
		"pr-1": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1",
		"pr-2": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2",
	})
	repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{
		"old-head": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1",
	})
	repoB.checkoutErr = errors.New("checkout failed")
	service := newCrossRefService(t, 1, repoA, repoB)

	_, err := service.GenerateManifest(t.Context(), crossRefManifestRequest(repoA, "pr-1", repoB, "old-head"))
	require.ErrorContains(t, err, `failed to acquire lock for referenced repo "https://git.example.com/org/repo-b.git"`)
	require.ErrorContains(t, err, "checkout failed")

	// Repo A was released, so it can be locked at another revision.
	closer, done := lockQuickly(func() (goio.Closer, error) {
		return service.repoLock.Lock(repoA.root, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2", true, func(_ bool) (goio.Closer, error) {
			return utilio.NopCloser, nil
		})
	})
	require.True(t, done, "repo A was not released after the referenced source failed")
	utilio.Close(closer)
}

// A request that $refs repo B and is waiting for its own repo A must not hold B in the meantime: an unrelated request
// for B at another commit (e.g. a single-source app on B) must not wait behind the queue for A.
func TestGenerateManifest_WaitingForSourceDoesNotHoldReferencedSource(t *testing.T) {
	// Create B first so that its root sorts before A's, which is the order that LockAll tries them in.
	repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{
		"old-head": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1",
	})
	repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{
		"pr-2": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2",
	})
	require.Less(t, repoB.root, repoA.root)
	service := newCrossRefService(t, 1, repoA, repoB)
	nop := func(_ bool) (goio.Closer, error) { return utilio.NopCloser, nil }

	// Another operation is busy with repo A at another commit.
	holdA, err := service.repoLock.Lock(repoA.root, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1", true, nop)
	require.NoError(t, err)

	// Signal when the request first releases B, which it checks out (and so initializes) before trying A.
	releasedB := make(chan struct{})
	var releaseBOnce sync.Once
	initializer := service.gitRepoInitializer
	service.gitRepoInitializer = func(root string) goio.Closer {
		closer := initializer(root)
		if root != repoB.root {
			return closer
		}
		return utilio.NewCloser(func() error {
			defer releaseBOnce.Do(func() { close(releasedB) })
			return closer.Close()
		})
	}

	// The chart from A@pr-2 with values from B@old-head has to wait for it.
	done := make(chan error, 1)
	go func() {
		_, err := service.GenerateManifest(t.Context(), crossRefManifestRequest(repoA, "pr-2", repoB, "old-head"))
		done <- err
	}()
	select {
	case <-releasedB:
	case <-time.After(2 * time.Second):
		utilio.Close(holdA)
		t.Fatal("the request did not release repo B when it found repo A taken")
	}

	closer, ok, err := service.repoLock.state(repoB.root).tryLock("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2", true, nop)
	require.NoError(t, err)
	if ok {
		utilio.Close(closer)
	}
	utilio.Close(holdA)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not complete once repo A was released")
	}
	require.True(t, ok, "repo B at another commit was blocked by a request waiting for repo A")
}

// GetAppDetails only checks out the referenced sources that it reads: git sources referenced by value files.
func TestGetAppDetails_OnlyChecksOutReferencedSourcesItReads(t *testing.T) {
	for name, configure := range map[string]func(t *testing.T, q *apiclient.RepoServerAppDetailsQuery, refRepo crossRefRepo){
		"file parameter": func(_ *testing.T, q *apiclient.RepoServerAppDetailsQuery, refRepo crossRefRepo) {
			q.Source.Helm.FileParameters = []v1alpha1.HelmFileParameter{{Name: "extra", Path: "$extra/values.yaml"}}
			q.RefSources["$extra"] = &v1alpha1.RefTarget{Repo: v1alpha1.Repository{Repo: refRepo.url, Type: "git"}, TargetRevision: "main"}
		},
		"value file of a non-git repository": func(t *testing.T, q *apiclient.RepoServerAppDetailsQuery, refRepo crossRefRepo) {
			t.Helper()
			// Without a checkout, the value file is not available (and is ignored).
			require.NoError(t, os.Remove(filepath.Join(refRepo.root, "values.yaml")))
			q.Source.Helm.ValueFiles = append(q.Source.Helm.ValueFiles, "$extra/values.yaml")
			q.Source.Helm.IgnoreMissingValueFiles = true
			q.RefSources["$extra"] = &v1alpha1.RefTarget{Repo: v1alpha1.Repository{Repo: refRepo.url, Type: "helm"}, TargetRevision: "main"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{
				"pr-1": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1",
			})
			repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{
				"old-head": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1",
			})
			repoC := newCrossRefRepo(t, "https://git.example.com/org/repo-c.git", "repo-c", map[string]string{
				"main": "ccccccccccccccccccccccccccccccccccccccc1",
			})
			service := newCrossRefService(t, 1, repoA, repoB, repoC)
			req := crossRefManifestRequest(repoA, "pr-1", repoB, "old-head")
			q := &apiclient.RepoServerAppDetailsQuery{
				Repo:       req.Repo,
				Source:     req.ApplicationSource,
				RefSources: req.RefSources,
				NoCache:    true,
				AppName:    "app",
			}
			configure(t, q, repoC)

			details, err := service.GetAppDetails(t.Context(), q)
			require.NoError(t, err)
			require.NotNil(t, details.Helm)
			assert.Contains(t, details.Helm.Parameters, &v1alpha1.HelmParameter{Name: "from", Value: "repo-b-values"})
			assert.Equal(t, []string{"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1"}, *repoB.checkouts)
			assert.Empty(t, *repoC.checkouts, "GetAppDetails checked out a referenced source that it does not read")
		})
	}
}

// A source's .argocd-source.yaml can add value files from referenced sources that the source itself does not
// reference. GetAppDetails only reads it once the source is checked out, and then locks those sources too, together
// with the source, rather than failing or locking them while it holds the source's lock.
func TestGetAppDetails_LocksReferencedSourcesOfSourceOverrides(t *testing.T) {
	for name, tc := range map[string]struct {
		helm      *v1alpha1.ApplicationSourceHelm
		overrides string
	}{
		"source with value files": {
			helm:      &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$ref/values.yaml"}},
			overrides: "helm:\n  valueFiles:\n  - $ref/values.yaml\n  - $extra/values.yaml\n",
		},
		"source without helm": {
			overrides: "helm:\n  valueFiles:\n  - $ref/values.yaml\n  - $extra/values.yaml\n",
		},
		"overrides with an unknown ref": {
			// Value files of unknown refs are ignored, as they are without overrides.
			helm:      &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$ref/values.yaml"}},
			overrides: "helm:\n  ignoreMissingValueFiles: true\n  valueFiles:\n  - $ref/values.yaml\n  - $unknown/values.yaml\n  - $extra/values.yaml\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Create C first so that its root sorts before A's: LockAll then checks out C before it takes A, so A is
			// only held while C is checked out if C is locked while the operation holds A.
			repoC := newCrossRefRepo(t, "https://git.example.com/org/repo-c.git", "repo-c", map[string]string{
				"main": "ccccccccccccccccccccccccccccccccccccccc1",
			})
			repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{
				"pr-1": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1",
			})
			repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{
				"old-head": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1",
			})
			require.Less(t, repoC.root, repoA.root)
			require.NoError(t, os.WriteFile(filepath.Join(repoA.root, "chart", ".argocd-source.yaml"), []byte(tc.overrides), 0o644))

			nop := func(_ bool) (goio.Closer, error) { return utilio.NopCloser, nil }
			var service *Service
			var heldAWhileCheckingOutC atomic.Bool
			repoC.onCheckout = func() {
				// Probe at another revision. This only forces A's next checkout to clean.
				closer, ok, err := service.repoLock.state(repoA.root).tryLock("other", true, nop)
				if err == nil && ok {
					utilio.Close(closer)
				} else {
					heldAWhileCheckingOutC.Store(true)
				}
			}
			service = newCrossRefService(t, 1, repoA, repoB, repoC)
			req := crossRefManifestRequest(repoA, "pr-1", repoB, "old-head")
			req.ApplicationSource.Helm = tc.helm
			req.RefSources["$extra"] = &v1alpha1.RefTarget{Repo: v1alpha1.Repository{Repo: repoC.url, Type: "git"}, TargetRevision: "main"}
			newQuery := func() *apiclient.RepoServerAppDetailsQuery {
				return &apiclient.RepoServerAppDetailsQuery{
					Repo:       req.Repo,
					Source:     req.ApplicationSource.DeepCopy(),
					RefSources: req.RefSources,
					AppName:    "app",
				}
			}

			details, err := service.GetAppDetails(t.Context(), newQuery())
			require.NoError(t, err)
			require.NotNil(t, details.Helm)
			assert.Contains(t, details.Helm.Parameters, &v1alpha1.HelmParameter{Name: "from", Value: "repo-c-values"})
			assert.Equal(t, []string{"ccccccccccccccccccccccccccccccccccccccc1"}, *repoC.checkouts)
			assert.False(t, heldAWhileCheckingOutC.Load(), "repo C was locked while the operation held repo A")

			// All the locks were released.
			for _, repo := range []crossRefRepo{repoA, repoB, repoC} {
				closer, ok, err := service.repoLock.state(repo.root).tryLock("other", true, nop)
				require.NoError(t, err)
				require.True(t, ok, "the lock of %s was not released", repo.url)
				utilio.Close(closer)
			}
		})
	}
}

// When a ref added by the source's .argocd-source.yaml moves to another commit while the source stays at the same
// one, GetAppDetails returns the details at the ref's new commit rather than cached ones.
func TestGetAppDetails_SourceOverrideRefMovesWithCache(t *testing.T) {
	repoC := newCrossRefRepo(t, "https://git.example.com/org/repo-c.git", "repo-c", map[string]string{})
	var headC atomic.Value
	headC.Store("ccccccccccccccccccccccccccccccccccccccc1")
	repoC.lsRemote = func(string) (string, error) { return headC.Load().(string), nil }
	repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{
		"pr-1": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1",
	})
	repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{
		"old-head": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1",
	})
	require.NoError(t, os.WriteFile(filepath.Join(repoA.root, "chart", ".argocd-source.yaml"),
		[]byte("helm:\n  valueFiles:\n  - $ref/values.yaml\n  - $extra/values.yaml\n"), 0o644))
	service := newCrossRefService(t, 1, repoA, repoB, repoC)
	req := crossRefManifestRequest(repoA, "pr-1", repoB, "old-head")
	req.RefSources["$extra"] = &v1alpha1.RefTarget{Repo: v1alpha1.Repository{Repo: repoC.url, Type: "git"}, TargetRevision: "main"}
	getDetails := func() *apiclient.RepoAppDetailsResponse {
		t.Helper()
		details, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
			Repo:       req.Repo,
			Source:     req.ApplicationSource.DeepCopy(),
			RefSources: req.RefSources,
			AppName:    "app",
		})
		require.NoError(t, err)
		require.NotNil(t, details.Helm)
		return details
	}

	details := getDetails()
	assert.Contains(t, details.Helm.Parameters, &v1alpha1.HelmParameter{Name: "from", Value: "repo-c-values"})

	// Repo C's main branch moves to a commit with other values.
	headC.Store("ccccccccccccccccccccccccccccccccccccccc2")
	require.NoError(t, os.WriteFile(filepath.Join(repoC.root, "values.yaml"), []byte("from: repo-c-moved\n"), 0o644))

	details = getDetails()
	assert.Contains(t, details.Helm.Parameters, &v1alpha1.HelmParameter{Name: "from", Value: "repo-c-moved"})
	assert.Equal(t, []string{"ccccccccccccccccccccccccccccccccccccccc1", "ccccccccccccccccccccccccccccccccccccccc2"}, *repoC.checkouts)
}

// When GetAppDetails runs again to lock the refs added by the source's overrides (here $extra), the overrides' refs to
// a repository that the source already references are handled as without the second run: two refs to it at revisions
// that resolve to different commits are rejected, and a ref that the overrides move to another revision is read at the
// commit of the cache key, as on master.
func TestGetAppDetails_SourceOverrideRefToReferencedRepoAtAnotherRevision(t *testing.T) {
	const (
		b1 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1"
		b2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2"
	)
	for name, tc := range map[string]struct {
		otherRevision string
		// valueFiles are the value files of the overrides, besides $extra/values.yaml.
		valueFiles string
		wantErr    string
	}{
		"another commit": {
			otherRevision: "new-head",
			valueFiles:    "  - $ref/values.yaml\n  - $other/values.yaml\n",
			wantErr:       "cannot reference multiple revisions for the same repository",
		},
		"same commit": {
			otherRevision: b1,
			valueFiles:    "  - $ref/values.yaml\n  - $other/values.yaml\n",
		},
		"moved to another commit": {
			otherRevision: "new-head",
			valueFiles:    "  - $other/values.yaml\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{
				"pr-1": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1",
			})
			repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{
				"old-head": b1,
				"new-head": b2,
			})
			repoC := newCrossRefRepo(t, "https://git.example.com/org/repo-c.git", "repo-c", map[string]string{
				"main": "ccccccccccccccccccccccccccccccccccccccc1",
			})
			// $extra is not locked on the first run, so the request runs again with the refs of the overrides.
			require.NoError(t, os.WriteFile(filepath.Join(repoA.root, "chart", ".argocd-source.yaml"),
				[]byte("helm:\n  valueFiles:\n"+tc.valueFiles+"  - $extra/values.yaml\n"), 0o644))
			service := newCrossRefService(t, 1, repoA, repoB, repoC)
			req := crossRefManifestRequest(repoA, "pr-1", repoB, "old-head")
			req.RefSources["$other"] = &v1alpha1.RefTarget{Repo: v1alpha1.Repository{Repo: repoB.url, Type: "git"}, TargetRevision: tc.otherRevision}
			req.RefSources["$extra"] = &v1alpha1.RefTarget{Repo: v1alpha1.Repository{Repo: repoC.url, Type: "git"}, TargetRevision: "main"}

			details, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
				Repo:       req.Repo,
				Source:     req.ApplicationSource.DeepCopy(),
				RefSources: req.RefSources,
				AppName:    "app",
				NoCache:    true,
			})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.NotContains(t, *repoB.checkouts, b2)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, details.Helm)
			assert.Contains(t, details.Helm.Parameters, &v1alpha1.HelmParameter{Name: "from", Value: "repo-c-values"})
			// Repo B is checked out at the commit of the cache key, once per run.
			assert.Equal(t, []string{b1, b1}, *repoB.checkouts)
		})
	}
}

// When GetAppDetails runs again to lock the refs added by the source's overrides, it does not resolve the refs of the
// cache key a second time to plan its locks: with NoCache, that lookup would go to the remote again, and the request
// would fail if it did, although it has already resolved them.
func TestGetAppDetails_SourceOverrideRetryReusesResolvedRefs(t *testing.T) {
	repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{
		"pr-1": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1",
	})
	repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{})
	// Each run of the request resolves repo B once for its cache key. Any further lookup fails.
	var lookupsB atomic.Int32
	repoB.lsRemote = func(string) (string, error) {
		if lookupsB.Add(1) > 2 {
			return "", errors.New("ls-remote failed")
		}
		return "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1", nil
	}
	repoC := newCrossRefRepo(t, "https://git.example.com/org/repo-c.git", "repo-c", map[string]string{
		"main": "ccccccccccccccccccccccccccccccccccccccc1",
	})
	require.NoError(t, os.WriteFile(filepath.Join(repoA.root, "chart", ".argocd-source.yaml"),
		[]byte("helm:\n  valueFiles:\n  - $ref/values.yaml\n  - $extra/values.yaml\n"), 0o644))
	service := newCrossRefService(t, 1, repoA, repoB, repoC)
	req := crossRefManifestRequest(repoA, "pr-1", repoB, "old-head")
	req.RefSources["$extra"] = &v1alpha1.RefTarget{Repo: v1alpha1.Repository{Repo: repoC.url, Type: "git"}, TargetRevision: "main"}

	details, err := service.GetAppDetails(t.Context(), &apiclient.RepoServerAppDetailsQuery{
		Repo:       req.Repo,
		Source:     req.ApplicationSource.DeepCopy(),
		RefSources: req.RefSources,
		AppName:    "app",
		NoCache:    true,
	})
	require.NoError(t, err)
	require.NotNil(t, details.Helm)
	assert.Contains(t, details.Helm.Parameters, &v1alpha1.HelmParameter{Name: "from", Value: "repo-c-values"})
	assert.Equal(t, int32(2), lookupsB.Load())
}

// If another request caches the result while this one fails to check out a referenced source, this request returns
// the cached result, as it would have from its double-checked cache lookup before the referenced sources were locked
// together with the source.
func TestGenerateManifest_ReferencedSourceCheckoutFailsAfterResultWasCached(t *testing.T) {
	shasA := map[string]string{"pr-1": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"}
	shasB := map[string]string{"old-head": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1"}
	request := func(repo, refRepo crossRefRepo) *apiclient.ManifestRequest {
		req := crossRefManifestRequest(repo, "pr-1", refRepo, "old-head")
		req.NoCache = false
		return req
	}
	// The other request runs on a service whose checkouts work, and which shares this service's cache.
	peerA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", shasA)
	peerB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", shasB)
	peer := newCrossRefService(t, 1, peerA, peerB)

	repoA := newCrossRefRepo(t, peerA.url, "repo-a", shasA)
	repoB := newCrossRefRepo(t, peerB.url, "repo-b", shasB)
	repoB.checkoutErr = errors.New("checkout failed")
	var peerRes *apiclient.ManifestResponse
	repoB.onCheckout = func() {
		res, err := peer.GenerateManifest(t.Context(), request(peerA, peerB))
		if assert.NoError(t, err) {
			peerRes = res
		}
	}
	service := newCrossRefService(t, 1, repoA, repoB)
	service.cache = peer.cache

	res, err := service.GenerateManifest(t.Context(), request(repoA, repoB))
	require.NoError(t, err)
	require.NotNil(t, peerRes)
	require.Len(t, res.Manifests, 1)
	assert.Equal(t, peerRes.Manifests, res.Manifests)
	assert.Contains(t, res.Manifests[0], `"from":"repo-b-values"`)
	assert.Empty(t, *repoB.checkouts)
}

// Manifest generation from uploaded files (GenerateManifestWithFiles) holds no repository lock of its own, but must
// still lock its referenced sources together: two requests that $ref the same two repositories at different
// revisions, in opposite orders, must not deadlock.
func TestGenerateManifestWithFiles_ReferencedSourcesDoNotDeadlock(t *testing.T) {
	// Every first checkout waits until both requests have started one, so that requests that lock their
	// referenced sources one by one each hold one of them at the same time.
	var arrived atomic.Int32
	bothArrived := make(chan struct{})
	barrier := func() {
		if arrived.Add(1) == 2 {
			close(bothArrived)
		}
		select {
		case <-bothArrived:
		case <-time.After(2 * time.Second):
		}
	}
	repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{
		"b1": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1",
		"b2": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2",
	})
	repoC := newCrossRefRepo(t, "https://git.example.com/org/repo-c.git", "repo-c", map[string]string{
		"c1": "ccccccccccccccccccccccccccccccccccccccc1",
		"c2": "ccccccccccccccccccccccccccccccccccccccc2",
	})
	repoB.onCheckout, repoC.onCheckout = barrier, barrier
	service := newCrossRefService(t, 0, repoB, repoC)
	// The uploaded files: a chart, as in the referenced repositories.
	uploaded := newCrossRefRepo(t, "https://git.example.com/org/uploaded.git", "uploaded", nil)

	generate := func(refs [2]string, revisions map[string]string) error {
		q := &apiclient.ManifestRequest{
			Repo:    &v1alpha1.Repository{Repo: uploaded.url, Type: "git"},
			AppName: "app",
			ApplicationSource: &v1alpha1.ApplicationSource{
				RepoURL: uploaded.url,
				Path:    "chart",
				Helm:    &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{refs[0] + "/values.yaml", refs[1] + "/values.yaml"}},
			},
			RefSources: map[string]*v1alpha1.RefTarget{
				"$b": {Repo: v1alpha1.Repository{Repo: repoB.url, Type: "git"}, TargetRevision: revisions["$b"]},
				"$c": {Repo: v1alpha1.Repository{Repo: repoC.url, Type: "git"}, TargetRevision: revisions["$c"]},
			},
			HasMultipleSources: true,
			NoCache:            true,
			ProjectName:        "default",
			ProjectSourceRepos: []string{"*"},
		}
		promise := service.runManifestGen(t.Context(), uploaded.root, "streamed", "streamed", func() (*operationContext, error) {
			return &operationContext{appPath: filepath.Join(uploaded.root, "chart")}, nil
		}, q, nil)
		select {
		case err := <-promise.errCh:
			return err
		case <-promise.responseCh:
			return nil
		}
	}

	var err1, err2 error
	waitAll(t, 15*time.Second, map[string]func(){
		"b then c": func() {
			err1 = generate([2]string{"$b", "$c"}, map[string]string{"$b": "b1", "$c": "c1"})
		},
		"c then b": func() {
			err2 = generate([2]string{"$c", "$b"}, map[string]string{"$b": "b2", "$c": "c2"})
		},
	})
	require.NoError(t, err1)
	require.NoError(t, err2)
}

// Uploaded files are not a checkout of their repository, so a $ref to that repository is checked out like any other
// referenced repository instead of being rejected as a different revision of it.
func TestGenerateManifestWithFiles_ReferencesUploadedSourceRepository(t *testing.T) {
	const a1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1"
	repoA := newCrossRefRepo(t, "https://git.example.com/org/repo-a.git", "repo-a", map[string]string{"a1": a1})
	service := newCrossRefService(t, 0, repoA)
	uploaded := newCrossRefRepo(t, repoA.url, "uploaded", nil)
	q := &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{Repo: repoA.url, Type: "git"},
		AppName: "app",
		ApplicationSource: &v1alpha1.ApplicationSource{
			RepoURL: repoA.url,
			Path:    "chart",
			Helm:    &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$a/values.yaml"}},
		},
		RefSources: map[string]*v1alpha1.RefTarget{
			"$a": {Repo: v1alpha1.Repository{Repo: repoA.url, Type: "git"}, TargetRevision: "a1"},
		},
		HasMultipleSources: true,
		NoCache:            true,
		ProjectName:        "default",
		ProjectSourceRepos: []string{"*"},
	}
	promise := service.runManifestGen(t.Context(), uploaded.root, "streamed", "streamed", func() (*operationContext, error) {
		return &operationContext{appPath: filepath.Join(uploaded.root, "chart")}, nil
	}, q, nil)
	select {
	case err := <-promise.errCh:
		require.NoError(t, err)
	case res := <-promise.responseCh:
		require.Len(t, res.Manifests, 1)
		// The chart comes from the uploaded files, the values from the checkout of the repository.
		assert.Contains(t, res.Manifests[0], `"name":"uploaded"`)
		assert.Contains(t, res.Manifests[0], `"from":"repo-a-values"`)
	case <-time.After(15 * time.Second):
		t.Fatal("manifest generation did not finish")
	}
	assert.Equal(t, []string{a1}, *repoA.checkouts)
}

// Manifest generation from uploaded files must hold the locks of its referenced sources until the manifests have been
// generated, as they are read while rendering.
func TestGenerateManifestWithFiles_HoldsReferencedSourcesUntilGenerated(t *testing.T) {
	repoB := newCrossRefRepo(t, "https://git.example.com/org/repo-b.git", "repo-b", map[string]string{
		"b1": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb1",
	})
	service := newCrossRefService(t, 0, repoB)
	uploaded := newCrossRefRepo(t, "https://git.example.com/org/uploaded.git", "uploaded", nil)
	q := &apiclient.ManifestRequest{
		Repo:    &v1alpha1.Repository{Repo: uploaded.url, Type: "git"},
		AppName: "app",
		ApplicationSource: &v1alpha1.ApplicationSource{
			RepoURL: uploaded.url,
			Path:    "chart",
			Helm:    &v1alpha1.ApplicationSourceHelm{ValueFiles: []string{"$b/values.yaml"}},
		},
		RefSources: map[string]*v1alpha1.RefTarget{
			"$b": {Repo: v1alpha1.Repository{Repo: repoB.url, Type: "git"}, TargetRevision: "b1"},
		},
		HasMultipleSources: true,
		NoCache:            true,
		ProjectName:        "default",
		ProjectSourceRepos: []string{"*"},
	}
	// tryLockB reports whether another operation could take repo B at another commit now.
	nop := func(_ bool) (goio.Closer, error) { return utilio.NopCloser, nil }
	tryLockB := func() bool {
		closer, acquired, err := service.repoLock.state(repoB.root).tryLock("probe", true, nop)
		if assert.NoError(t, err) && acquired {
			utilio.Close(closer)
		}
		return acquired
	}
	// While Helm reads repo B's values file, repo B must still be locked.
	var heldWhileRead atomic.Bool
	valuesRead := serveFileOnce(t, filepath.Join(repoB.root, "values.yaml"), []byte("from: repo-b-values\n"), func() {
		heldWhileRead.Store(!tryLockB())
	})

	promise := service.runManifestGen(t.Context(), uploaded.root, "streamed", "streamed", func() (*operationContext, error) {
		return &operationContext{appPath: filepath.Join(uploaded.root, "chart")}, nil
	}, q, nil)
	select {
	case <-valuesRead:
	case err := <-promise.errCh:
		t.Fatalf("manifest generation failed before reading repo B's values file: %v", err)
	case <-time.After(15 * time.Second):
		t.Fatal("Helm did not read repo B's values file")
	}
	assert.True(t, heldWhileRead.Load(), "repo B was released before Helm read its values")
	select {
	case err := <-promise.errCh:
		require.NoError(t, err)
	case res := <-promise.responseCh:
		require.Len(t, res.Manifests, 1)
		assert.Contains(t, res.Manifests[0], `"from":"repo-b-values"`)
	case <-time.After(15 * time.Second):
		t.Fatal("manifest generation did not finish")
	}
	// Repo B is released once the manifests are generated.
	assert.Eventually(t, tryLockB, 5*time.Second, 10*time.Millisecond, "repo B was not released after the manifests were generated")
}
