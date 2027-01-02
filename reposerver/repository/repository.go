package repository

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	goio "io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	gosync "sync"
	"time"

	"github.com/TomOnTime/utfutil"
	"github.com/bmatcuk/doublestar/v4"
	imagev1 "github.com/opencontainers/image-spec/specs-go/v1"
	gocache "github.com/patrickmn/go-cache"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-cd/v3/util/sourceintegrity"

	"github.com/argoproj/argo-cd/v3/util/oci"

	"github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/kube"
	textutils "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/text"
	"github.com/argoproj/pkg/v2/sync"
	jsonpatch "github.com/evanphx/json-patch"
	"github.com/golang/protobuf/ptypes/empty"
	"github.com/google/go-jsonnet"
	"github.com/google/uuid"
	grpc_retry "github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/retry"
	log "github.com/sirupsen/logrus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8sversion "k8s.io/apimachinery/pkg/util/version"
	kubeyaml "k8s.io/apimachinery/pkg/util/yaml"

	pluginclient "github.com/argoproj/argo-cd/v3/cmpserver/apiclient"
	"github.com/argoproj/argo-cd/v3/common"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/reposerver/apiclient"
	"github.com/argoproj/argo-cd/v3/reposerver/cache"
	"github.com/argoproj/argo-cd/v3/reposerver/metrics"
	"github.com/argoproj/argo-cd/v3/util/app/discovery"
	apppathutil "github.com/argoproj/argo-cd/v3/util/app/path"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/cmp"
	"github.com/argoproj/argo-cd/v3/util/git"
	"github.com/argoproj/argo-cd/v3/util/glob"
	"github.com/argoproj/argo-cd/v3/util/grpc"
	"github.com/argoproj/argo-cd/v3/util/helm"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	"github.com/argoproj/argo-cd/v3/util/io/files"
	pathutil "github.com/argoproj/argo-cd/v3/util/io/path"
	"github.com/argoproj/argo-cd/v3/util/kustomize"
	"github.com/argoproj/argo-cd/v3/util/manifeststream"
	"github.com/argoproj/argo-cd/v3/util/settings"
	traceutil "github.com/argoproj/argo-cd/v3/util/trace"
	"github.com/argoproj/argo-cd/v3/util/versions"
)

const (
	cachedManifestGenerationPrefix = "Manifest generation error (cached)"
	helmDepUpMarkerFile            = ".argocd-helm-dep-up"
	repoSourceFile                 = ".argocd-source.yaml"
	appSourceFile                  = ".argocd-source-%s.yaml"
	skipFileRenderingMarker        = "+argocd:skip-file-rendering"
)

var ErrExceededMaxCombinedManifestFileSize = errors.New("exceeded max combined manifest file size")

var tracer = otel.Tracer("github.com/argoproj/argo-cd/v3/reposerver/repository")

// Service implements ManifestService interface
type Service struct {
	gitCredsStore             git.CredsStore
	rootDir                   string
	gitRepoPaths              utilio.TempPaths
	chartPaths                utilio.TempPaths
	ociPaths                  utilio.TempPaths
	gitRepoInitializer        func(rootPath string) goio.Closer
	repoLock                  *repositoryLock
	cache                     *cache.Cache
	parallelismLimitSemaphore *semaphore.Weighted
	metricsServer             *metrics.MetricsServer
	newOCIClient              func(repoURL string, creds oci.Creds, proxy string, noProxy string, mediaTypes []string, opts ...oci.ClientOpts) (oci.Client, error)
	newGitClient              func(rawRepoURL string, root string, creds git.Creds, insecure bool, enableLfs bool, proxy string, noProxy string, opts ...git.ClientOpts) (git.Client, error)
	newHelmClient             func(repoURL string, creds helm.Creds, enableOci bool, proxy string, noProxy string, opts ...helm.ClientOpts) helm.Client
	initConstants             RepoServerInitConstants
	// stores cached symlink validation results
	symlinksState *gocache.Cache
	// now is usually just time.Now, but may be replaced by unit tests for testing purposes
	now func() time.Time
}

type RepoServerInitConstants struct {
	OCIMediaTypes                                []string
	ParallelismLimit                             int64
	ParallelismLimitFailFast                     bool
	MaxConcurrentGRPCRequests                    int64
	PauseGenerationAfterFailedGenerationAttempts int
	PauseGenerationOnFailureForMinutes           int
	PauseGenerationOnFailureForRequests          int
	SubmoduleEnabled                             bool
	MaxCombinedDirectoryManifestsSize            resource.Quantity
	CMPTarExcludedGlobs                          []string
	AllowOutOfBoundsSymlinks                     bool
	StreamedManifestMaxExtractedSize             int64
	StreamedManifestMaxTarSize                   int64
	HelmManifestMaxExtractedSize                 int64
	HelmRegistryMaxIndexSize                     int64
	OCIManifestMaxExtractedSize                  int64
	DisableOCIManifestMaxExtractedSize           bool
	DisableHelmManifestMaxExtractedSize          bool
	IncludeHiddenDirectories                     bool
	CMPUseManifestGeneratePaths                  bool
	EnableBuiltinGitConfig                       bool
	GitLsRemoteOptimizedEnabled                  bool
	HelmUserAgent                                string
	HelmChartCacheExpiration                     time.Duration // Cache expiration for repo
}

var (
	manifestGenerateLock    = sync.NewKeyLock()
	syncedRevisionFetchLock = sync.NewKeyLock()
)

// NewService returns a new instance of the Manifest service
func NewService(metricsServer *metrics.MetricsServer, cache *cache.Cache, initConstants RepoServerInitConstants, gitCredsStore git.CredsStore, rootDir string) *Service {
	var parallelismLimitSemaphore *semaphore.Weighted
	if initConstants.ParallelismLimit > 0 {
		parallelismLimitSemaphore = semaphore.NewWeighted(initConstants.ParallelismLimit)
	}
	repoLock := NewRepositoryLock()
	gitRandomizedPaths := utilio.NewRandomizedTempPaths(rootDir)
	helmRandomizedPaths := utilio.NewRandomizedTempPaths(rootDir)
	ociRandomizedPaths := utilio.NewRandomizedTempPaths(rootDir)
	return &Service{
		parallelismLimitSemaphore: parallelismLimitSemaphore,
		repoLock:                  repoLock,
		cache:                     cache,
		metricsServer:             metricsServer,
		newGitClient:              git.NewClientExt,
		newOCIClient:              oci.NewClient,
		newHelmClient: func(repoURL string, creds helm.Creds, enableOci bool, proxy string, noProxy string, opts ...helm.ClientOpts) helm.Client {
			// Add User-Agent option if configured
			if initConstants.HelmUserAgent != "" {
				opts = append(opts, helm.WithUserAgent(initConstants.HelmUserAgent))
			}
			opts = append(opts, helm.WithHelmChartCacheExpiration(initConstants.HelmChartCacheExpiration))
			// Use helm.NewClient so that every repo-server request shares the process-wide lock,
			// exactly like oci.NewClient does. Without a shared lock, a hard refresh in one request
			// (CleanChartCache) can delete a chart archive that another request is still extracting.
			return helm.NewClient(repoURL, creds, enableOci, proxy, noProxy, opts...)
		},
		initConstants:      initConstants,
		now:                time.Now,
		gitCredsStore:      gitCredsStore,
		gitRepoPaths:       gitRandomizedPaths,
		chartPaths:         helmRandomizedPaths,
		ociPaths:           ociRandomizedPaths,
		gitRepoInitializer: directoryPermissionInitializer,
		rootDir:            rootDir,
		symlinksState:      gocache.New(12*time.Hour, time.Hour),
	}
}

func (s *Service) Init() error {
	_, err := os.Stat(s.rootDir)
	if os.IsNotExist(err) {
		return os.MkdirAll(s.rootDir, 0o300)
	}
	if err == nil {
		// give itself read permissions to list previously written directories
		err = os.Chmod(s.rootDir, 0o700)
	}
	var dirEntries []fs.DirEntry
	if err == nil {
		dirEntries, err = os.ReadDir(s.rootDir)
	}
	if err != nil {
		log.Warnf("Failed to restore cloned repositories paths: %v", err)
		return nil
	}

	for _, file := range dirEntries {
		if !file.IsDir() {
			continue
		}
		fullPath := filepath.Join(s.rootDir, file.Name())
		closer := s.gitRepoInitializer(fullPath)
		// Read the remote URL with the git CLI rather than go-git's PlainOpen:
		// PlainOpen rejects the sparse-checkout workdirs this loop must recover
		// (extensions.worktreeConfig at repositoryformatversion 0), which would
		// orphan them on every restart and force a fresh clone per repo.
		if remoteURL, err := getRemoteURLFromRepo(context.Background(), fullPath); err == nil && remoteURL != "" {
			sparsePaths, err := getSparseCheckoutPathsFromRepo(context.Background(), fullPath)
			if err != nil {
				// Non-sparse repos will fail here; that's normal, not worth a warning.
				log.Debugf("No sparse checkout configured for %s: %v", fullPath, err)
			}
			key := repoPathKey(v1alpha1.Repository{Repo: remoteURL, SparsePaths: sparsePaths})
			s.gitRepoPaths.Add(key, fullPath)
		}
		utilio.Close(closer)
	}
	// remove read permissions since no-one should be able to list the directories
	return os.Chmod(s.rootDir, 0o300)
}

// getRemoteURLFromRepo reads the origin remote URL from a git repository's config file.
// Reading the file directly (--file) avoids git's repository discovery, which would walk
// up to a parent repository when the directory is not a valid repo.
func getRemoteURLFromRepo(ctx context.Context, repoPath string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "config", "--file", filepath.Join(repoPath, ".git", "config"), "--get", "remote.origin.url")
	output, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(output)), nil
}

// getSparseCheckoutPathsFromRepo reads the sparse checkout configuration from a git repository
func getSparseCheckoutPathsFromRepo(ctx context.Context, repoPath string) ([]string, error) {
	// core.quotePath=false: git otherwise C-quotes non-ASCII paths, which would not hash like the configured ones.
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "-c", "core.quotePath=false", "sparse-checkout", "list")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%w: %s", err, msg)
		}
		return nil, err
	}

	var paths []string
	for line := range strings.SplitSeq(string(output), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			paths = append(paths, line)
		}
	}

	return paths, nil
}

// ListOCITags List a subset of the refs (currently, branches and tags) of a git repo
func (s *Service) ListOCITags(ctx context.Context, q *apiclient.ListRefsRequest) (*apiclient.Refs, error) {
	ociClient, err := s.newOCIClient(q.Repo.Repo, q.Repo.GetOCICreds(), q.Repo.Proxy, q.Repo.NoProxy, s.initConstants.OCIMediaTypes, s.ociClientStandardOpts()...)
	if err != nil {
		return nil, fmt.Errorf("error creating oci client: %w", err)
	}

	s.metricsServer.IncPendingRepoRequest(q.Repo.Repo)
	defer s.metricsServer.DecPendingRepoRequest(q.Repo.Repo)

	tags, err := ociClient.GetTags(ctx, false)
	if err != nil {
		return nil, err
	}

	res := apiclient.Refs{
		Tags: tags,
	}

	return &res, nil
}

// ListRefs List a subset of the refs (currently, branches and tags) of a git repo
func (s *Service) ListRefs(_ context.Context, q *apiclient.ListRefsRequest) (*apiclient.Refs, error) {
	if q.Repo == nil {
		return nil, status.Error(codes.InvalidArgument, "must pass a valid repo")
	}
	if git.NormalizeGitURL(q.Repo.Repo) == "" {
		return nil, status.Errorf(codes.InvalidArgument, "repository URL %q is invalid", q.Repo.Repo)
	}

	gitClient, err := s.newClient(q.Repo)
	if err != nil {
		return nil, fmt.Errorf("error creating git client: %w", err)
	}

	s.metricsServer.IncPendingRepoRequest(q.Repo.Repo)
	defer s.metricsServer.DecPendingRepoRequest(q.Repo.Repo)

	refs, err := gitClient.LsRefs()
	if err != nil {
		return nil, err
	}

	res := apiclient.Refs{
		Branches: refs.Branches,
		Tags:     refs.Tags,
	}

	return &res, nil
}

// ListApps lists the contents of a Git repo
func (s *Service) ListApps(ctx context.Context, q *apiclient.ListAppsRequest) (*apiclient.AppList, error) {
	gitClient, commitSHA, err := s.newClientResolveRevision(q.Repo, q.Revision)
	if err != nil {
		return nil, fmt.Errorf("error setting up git client and resolving given revision: %w", err)
	}

	var pathsSHA string
	if len(q.Repo.SparsePaths) > 0 {
		pathsSHA = git.ComputePathHash(q.Repo.SparsePaths)
	}

	if apps, err := s.cache.ListApps(q.Repo.Repo, commitSHA, pathsSHA); err == nil {
		log.Infof("cache hit: %s/%s", q.Repo.Repo, q.Revision)
		return &apiclient.AppList{Apps: apps}, nil
	}

	s.metricsServer.IncPendingRepoRequest(q.Repo.Repo)
	defer s.metricsServer.DecPendingRepoRequest(q.Repo.Repo)

	closer, err := s.repoLock.Lock(gitClient.Root(), commitSHA, true, func(clean bool) (goio.Closer, error) {
		return s.checkoutRevision(ctx, gitClient, commitSHA, s.initConstants.SubmoduleEnabled, q.Repo.Depth, q.Repo.SparsePaths, clean)
	})
	if err != nil {
		return nil, fmt.Errorf("error acquiring repository lock: %w", err)
	}

	defer utilio.Close(closer)
	apps, err := discovery.Discover(ctx, gitClient.Root(), gitClient.Root(), q.EnabledSourceTypes, s.initConstants.CMPTarExcludedGlobs, []string{})
	if err != nil {
		return nil, fmt.Errorf("error discovering applications: %w", err)
	}
	err = s.cache.SetApps(q.Repo.Repo, commitSHA, pathsSHA, apps)
	if err != nil {
		log.Warnf("cache set error %s/%s: %v", q.Repo.Repo, commitSHA, err)
	}
	res := apiclient.AppList{Apps: apps}
	return &res, nil
}

// ListPlugins lists the contents of a GitHub repo
func (s *Service) ListPlugins(_ context.Context, _ *empty.Empty) (*apiclient.PluginList, error) {
	pluginSockFilePath := common.GetPluginSockFilePath()

	sockFiles, err := os.ReadDir(pluginSockFilePath)
	if err != nil {
		return nil, fmt.Errorf("failed to get plugins from dir %v, error=%w", pluginSockFilePath, err)
	}

	var plugins []*apiclient.PluginInfo
	for _, file := range sockFiles {
		if file.Type() == os.ModeSocket {
			plugins = append(plugins, &apiclient.PluginInfo{Name: strings.TrimSuffix(file.Name(), ".sock")})
		}
	}

	res := apiclient.PluginList{Items: plugins}
	return &res, nil
}

type operationSettings struct {
	sem             *semaphore.Weighted
	semLimit        int64
	semFailFast     bool
	noCache         bool
	noRevisionCache bool
	allowConcurrent bool
	// appDetails is set for GetAppDetails, which resolves fewer referenced sources than manifest generation.
	appDetails bool
	// lockValueFiles, if set, are the Helm value files to lock the referenced sources of, instead of the source's
	// own. GetAppDetails sets them to the value files of the source with its .argocd-source.yaml overrides applied.
	lockValueFiles []string
}

// acquireParallelismSlot acquires a slot from the parallelism-limit semaphore, returning a release
// function that must always be called once the caller is done (it is a no-op when no semaphore is
// configured). When settings.semFailFast is true it returns a ResourceExhausted error immediately
// if the semaphore is already full, so that clients can retry on a different replica (graceful
// scale-out). Otherwise it blocks until a slot is free or ctx is cancelled, preserving the original
// blocking behaviour. In the blocking case the time spent waiting is reported via observeWait
// (which may be nil), including on failed acquisitions such as a cancelled context.
func acquireParallelismSlot(ctx context.Context, settings operationSettings, observeWait func(time.Duration)) (release func(), err error) {
	if settings.sem == nil {
		return func() {}, nil
	}
	if settings.semFailFast {
		if !settings.sem.TryAcquire(1) {
			return nil, status.Errorf(codes.ResourceExhausted,
				"repo-server manifest generation is at capacity (parallelismLimit=%d); retry with backoff",
				settings.semLimit)
		}
	} else {
		acquireStart := time.Now()
		err := settings.sem.Acquire(ctx, 1)
		if observeWait != nil {
			observeWait(time.Since(acquireStart))
		}
		if err != nil {
			return nil, err
		}
	}
	return func() { settings.sem.Release(1) }, nil
}

// operationContext contains request values which are generated by runRepoOperation (on demand) by a call to the
// provided operationContextSrc function.
type operationContext struct {
	// application path or helm chart path
	appPath string

	// output of 'git verify-(tag/commit)', if signature verification is enabled (otherwise "")
	//
	// Deprecated: rely on sourceIntegrityResult. will be removed with the next major version.
	verificationResult    string
	sourceIntegrityResult *v1alpha1.SourceIntegrityCheckResult

	// referenced ($ref) git sources that runRepoOperation has already checked out and locked for the duration of
	// the operation, keyed by normalized repo URL. nil if the caller has not locked the referenced sources, in which
	// case manifest generation locks them itself, together, through LockAll (see lockRefSourcesOfStreamedSource).
	lockedRefSources map[string]lockedRefSource
}

// lockedRefSource is a referenced ($ref) git repository that is checked out and locked for an operation.
type lockedRefSource struct {
	root      string
	commitSHA string
}

// The 'operation' function parameter of 'runRepoOperation' may call this function to retrieve operationContext data.
// Failure to generate either of these values will return an error which may be cached by
// the calling function (for example, 'runManifestGen')
type operationContextSrc = func() (*operationContext, error)

// runRepoOperation downloads either git folder or helm chart and executes specified operation
// - Returns a value from the cache if present (by calling getCached(...)); if no value is present, the
// provide operation(...) is called. The specific return type of this function is determined by the
// calling function, via the provided  getCached(...) and operation(...) function.
func (s *Service) runRepoOperation(
	ctx context.Context,
	revision string,
	repo *v1alpha1.Repository,
	source *v1alpha1.ApplicationSource,
	sourceIntegrity *v1alpha1.SourceIntegrity,
	cacheFn func(revision string, refSourceCommitSHAs cache.ResolvedRevisions, firstInvocation bool) (bool, error),
	operation func(repoRoot, commitSHA, revision string, ctxSrc operationContextSrc, refSourceCommitSHAs cache.ResolvedRevisions) error,
	settings operationSettings,
	hasMultipleSources bool,
	refSources map[string]*v1alpha1.RefTarget,
) error {
	if sanitizer, ok := grpc.SanitizerFromContext(ctx); ok {
		// make sure a randomized path replaced with '.' in the error message
		sanitizer.AddRegexReplacement(getRepoSanitizerRegex(s.rootDir), "<path to cached source>")
	}

	var ociClient oci.Client
	var gitClient git.Client
	var helmClient helm.Client
	var gitRepoURL string
	var err error
	gitClientOpts := git.WithCache(s.cache, !settings.noRevisionCache && !settings.noCache)
	revision = textutils.FirstNonEmpty(revision, source.TargetRevision)
	unresolvedRevision := revision

	switch {
	case source.IsOCI():
		ociClient, revision, err = s.newOCIClientResolveRevision(ctx, repo, revision, settings.noCache || settings.noRevisionCache)
	case source.IsHelm():
		var opts []helm.ClientOpts
		if sourceintegrity.HasCriteria(sourceIntegrity, *source) {
			opts = append(opts, helm.WithProvenance())
		}
		helmClient, revision, err = s.newHelmClientResolveRevision(ctx, repo, revision, source.Chart, settings.noCache || settings.noRevisionCache, opts...)
	default:
		gitRepoURL = source.RepoURL
		gitClient, revision, err = s.newClientResolveRevision(repo, revision, gitClientOpts, git.WithTagPrefix(source.TagPrefix))
	}

	if err != nil {
		return err
	}

	refResolver := refSourceResolver{
		hasMultipleSources:          hasMultipleSources,
		helmSource:                  source.Helm,
		refSources:                  refSources,
		newClientResolveRevision:    s.newClientResolveRevision,
		newOCIClientResolveRevision: s.newOCIClientResolveRevision,
		gitClientOpts:               gitClientOpts,
		// OCI has no ClientOpts equivalent, so pass the same no-cache decision that
		// gitClientOpts encodes above, keeping Git and OCI ref resolution consistent.
		ociNoRevisionCache: settings.noCache || settings.noRevisionCache,
		// gitRepoURL is only set when the primary source is a Git repository, so referenced
		// sources only reuse the resolved revision when that comparison is meaningful.
		sourceRepoURL:   gitRepoURL,
		sourceRevision:  unresolvedRevision,
		sourceCommitSHA: revision,
	}
	repoRefs, err := resolveReferencedSources(ctx, refResolver)
	if err != nil {
		return err
	}

	if !settings.noCache {
		if ok, err := cacheFn(revision, repoRefs, true); ok {
			return err
		}
	}

	// The referenced git sources are locked together with the source's own repository (see LockAll), rather than
	// by the operation while it holds the source's lock: two operations whose sources reference each other's
	// repositories would otherwise deadlock.
	//
	// As a consequence, the referenced sources are checked out before the double-checked cache lookup below, and a
	// referenced source may be held while the source's own repository is fetched. LockAll does not hold one of these
	// locks while it waits for another (except after repeated failed attempts, or while another operation is checking
	// out a repository it tries, see LockAll), so an operation queued behind another revision of its source does not
	// block other operations on the repositories it references.
	lockHelmSource, lockRepoRefs := source.Helm, repoRefs
	if settings.lockValueFiles != nil {
		// The referenced sources to lock differ from those of the cache key, which stays that of the source.
		lockHelmSource = &v1alpha1.ApplicationSourceHelm{}
		if source.Helm != nil {
			lockHelmSource = source.Helm.DeepCopy()
		}
		lockHelmSource.ValueFiles = settings.lockValueFiles
		// Refs to the same repository and target revision as those of the cache key reuse its commits instead of
		// resolving them again.
		refResolver.knownCommitSHAs = resolvedRefTargets(source.Helm, refSources, repoRefs)
		refResolver.helmSource = lockHelmSource
		lockRepoRefs, err = resolveReferencedSources(ctx, refResolver)
		if err != nil {
			return err
		}
		// Use the revisions of the cache key for the sources that it has, which may have moved since.
		maps.Copy(lockRepoRefs, repoRefs)
	}
	refLocks, lockedRefs, err := s.refSourceLocks(ctx, refSourceLocksRequest{
		helmSource:      lockHelmSource,
		refSources:      refSources,
		repoRefs:        lockRepoRefs,
		gitClientOpts:   gitClientOpts,
		sourceClient:    gitClient,
		sourceRepoURL:   gitRepoURL,
		sourceRevision:  unresolvedRevision,
		sourceCommitSHA: revision,
		appDetails:      settings.appDetails,
	})
	if err != nil {
		return err
	}

	// OCI artifacts and Helm charts are not locked by repoLock, so for them only the referenced sources need locking.
	// This is done right before running the operation, so that downloading the artifact does not hold those locks.
	lockRefSources := func() (goio.Closer, error) {
		return s.repoLock.LockAll(refLocks)
	}

	s.metricsServer.IncPendingRepoRequest(repo.Repo)
	defer s.metricsServer.DecPendingRepoRequest(repo.Repo)

	release, err := acquireParallelismSlot(ctx, settings, s.metricsServer.ObserveParallelismWaitDuration)
	if err != nil {
		return err
	}
	defer release()

	if source.IsOCI() {
		if settings.noCache {
			err = ociClient.CleanCache(revision)
			if err != nil {
				return err
			}
		}

		ociPath, closer, err := ociClient.Extract(ctx, revision)
		if err != nil {
			return err
		}
		defer utilio.Close(closer)

		if !s.initConstants.AllowOutOfBoundsSymlinks {
			err := s.checkOutOfBoundsSymlinks(ociPath, revision, settings.noCache)
			if err != nil {
				oobError := &apppathutil.OutOfBoundsSymlinkError{}
				if errors.As(err, &oobError) {
					log.WithFields(log.Fields{
						common.SecurityField: common.SecurityHigh,
						"repo":               repo.Repo,
						"digest":             revision,
						"file":               oobError.File,
					}).Warn("oci image contains out-of-bounds symlink")
					return fmt.Errorf("oci image contains out-of-bounds symlinks. file: %s", oobError.File)
				}
				return err
			}
		}

		appPath, err := apppathutil.Path(ociPath, source.Path)
		if err != nil {
			return err
		}

		refCloser, err := lockRefSources()
		if err != nil {
			return err
		}
		defer utilio.Close(refCloser)

		return operation(ociPath, revision, revision, func() (*operationContext, error) {
			return &operationContext{appPath, "", nil, lockedRefs}, nil
		}, repoRefs)
	} else if source.IsHelm() {
		if settings.noCache {
			err = helmClient.CleanChartCache(source.Chart, revision)
			if err != nil {
				return err
			}
		}
		helmPassCredentials := false
		if source.Helm != nil {
			helmPassCredentials = source.Helm.PassCredentials
		}
		chartPath, closer, err := helmClient.ExtractChart(ctx, source.Chart, revision, helmPassCredentials, s.initConstants.HelmManifestMaxExtractedSize, s.initConstants.DisableHelmManifestMaxExtractedSize)
		if err != nil {
			return err
		}
		defer utilio.Close(closer)
		if !s.initConstants.AllowOutOfBoundsSymlinks {
			err := s.checkOutOfBoundsSymlinks(chartPath, revision, settings.noCache)
			if err != nil {
				oobError := &apppathutil.OutOfBoundsSymlinkError{}
				if errors.As(err, &oobError) {
					log.WithFields(log.Fields{
						common.SecurityField: common.SecurityHigh,
						"chart":              source.Chart,
						"revision":           revision,
						"file":               oobError.File,
					}).Warn("chart contains out-of-bounds symlink")
					return fmt.Errorf("chart contains out-of-bounds symlinks. file: %s", oobError.File)
				}
				return err
			}
		}
		refCloser, err := lockRefSources()
		if err != nil {
			return err
		}
		defer utilio.Close(refCloser)

		return operation(chartPath, revision, revision, func() (*operationContext, error) {
			sourceIntegrityResult, err := verifyHelmProvenance(ctx, sourceIntegrity, source, chartPath, path.Base(source.Chart), revision)
			if err != nil {
				return nil, err
			}
			return &operationContext{chartPath, "", sourceIntegrityResult, lockedRefs}, nil
		}, repoRefs)
	}
	locks := append([]lockRequest{{
		path:            gitClient.Root(),
		revision:        revision,
		allowConcurrent: settings.allowConcurrent,
		init: func(clean bool) (goio.Closer, error) {
			return s.checkoutRevision(ctx, gitClient, revision, s.initConstants.SubmoduleEnabled, repo.Depth, repo.SparsePaths, clean)
		},
	}}, refLocks...)
	closer, err := s.repoLock.LockAll(locks)
	if err != nil {
		// While this request waited for its locks, another one may have cached the result for the same key. The
		// double-checked lookup below would have returned it, but a referenced source is checked out before it, so
		// look it up here before failing (it also covers a failed checkout of the source itself, which on its own
		// never reached that lookup). The key includes the referenced commits, so the entry is what this request
		// would have produced.
		if !settings.noCache {
			if ok, cacheErr := cacheFn(revision, repoRefs, false); ok {
				log.Warnf("serving the cached result of %s at %s after failing to lock its repositories: %v", repo.Repo, revision, err)
				return cacheErr
			}
		}
		return err
	}

	defer utilio.Close(closer)

	if !s.initConstants.AllowOutOfBoundsSymlinks {
		err := s.checkOutOfBoundsSymlinks(gitClient.Root(), revision, settings.noCache, ".git")
		if err != nil {
			oobError := &apppathutil.OutOfBoundsSymlinkError{}
			if errors.As(err, &oobError) {
				log.WithFields(log.Fields{
					common.SecurityField: common.SecurityHigh,
					"repo":               repo.Repo,
					"revision":           revision,
					"file":               oobError.File,
				}).Warn("repository contains out-of-bounds symlink")
				return fmt.Errorf("repository contains out-of-bounds symlinks. file: %s", oobError.File)
			}
			return err
		}
	}

	var commitSHA string
	if hasMultipleSources {
		commitSHA = revision
	} else {
		commit, err := gitClient.CommitSHA(ctx)
		if err != nil {
			return fmt.Errorf("failed to get commit SHA: %w", err)
		}
		commitSHA = commit
	}

	// double-check locking
	if !settings.noCache {
		if ok, err := cacheFn(revision, repoRefs, false); ok {
			return err
		}
	}

	// Here commitSHA refers to the SHA of the actual commit, whereas revision refers to the branch/tag name etc
	// We use the commitSHA to generate manifests and store them in cache, and revision to retrieve them from cache
	return operation(gitClient.Root(), commitSHA, revision, func() (*operationContext, error) {
		// Pass in the originalRevision to have access to the eventual tag name. Use resolved revision only if the originalRevision is unspecified.
		var rev string
		if unresolvedRevision != "" {
			rev = unresolvedRevision
		} else {
			rev = revision
		}
		sourceIntegrityResult, _, err := sourceintegrity.VerifyGit(ctx, sourceIntegrity, gitClient, rev)
		if err != nil {
			return nil, err
		}

		// Computed and passed to preserve API backwards compatibility only. Decisions are made based on SourceIntegrityResult.
		// TODO: Remove deprecated https://github.com/argoproj/argo-cd/issues/27695
		if gitClient.IsAnnotatedTag(ctx, revision) {
			rev = unresolvedRevision
		} else {
			rev = revision
		}
		verificationResult, err := gitClient.VerifyCommitSignature(ctx, rev) // nolint:staticcheck
		if err != nil {
			return nil, err
		}

		appPath, err := apppathutil.Path(gitClient.Root(), source.Path)
		if err != nil {
			return nil, err
		}

		return &operationContext{appPath, verificationResult, sourceIntegrityResult, lockedRefs}, nil
	}, repoRefs)
}

// verifyHelmProvenance checks a chart extracted to extractedPath, with the digest and .prov saved
// next to it (see helm.ChartProvenance), against the project's Helm provenance policy.
func verifyHelmProvenance(ctx context.Context, sourceIntegrity *v1alpha1.SourceIntegrity, source *v1alpha1.ApplicationSource, extractedPath, chartName, chartVersion string) (*v1alpha1.SourceIntegrityCheckResult, error) {
	return sourceintegrity.VerifyHelm(ctx, sourceIntegrity, source.RepoURL, chartName, chartVersion, func() (string, string, error) {
		chartDigest, provPath, err := helm.ChartProvenance(extractedPath)
		if err == nil && chartDigest == "" {
			err = fmt.Errorf("%s is not a Helm chart", source.RepoURL)
		}
		return chartDigest, provPath, err
	})
}

func getRepoSanitizerRegex(rootDir string) *regexp.Regexp {
	// This regex assumes that the sensitive part of the path (the component immediately after "rootDir") contains no
	// spaces. This assumption allows us to avoid sanitizing "more info" in "/tmp/_argocd-repo/SENSITIVE more info".
	//
	// The no-spaces assumption holds for our actual use case, which is "/tmp/_argocd-repo/{random UUID}". The UUID will
	// only ever contain digits and hyphens.
	return regexp.MustCompile(regexp.QuoteMeta(rootDir) + `/[^ /]*`)
}

// checkOutOfBoundsSymlinks validates symlinks and caches validation result in memory
func (s *Service) checkOutOfBoundsSymlinks(rootPath string, version string, noCache bool, skipPaths ...string) error {
	key := rootPath + "/" + version + "/" + strings.Join(skipPaths, ",")
	ok := false
	var checker any
	if !noCache {
		checker, ok = s.symlinksState.Get(key)
	}

	if !ok {
		checker = gosync.OnceValue(func() error {
			return apppathutil.CheckOutOfBoundsSymlinks(rootPath, skipPaths...)
		})
		s.symlinksState.Set(key, checker, gocache.DefaultExpiration)
	}

	return checker.(func() error)()
}

func (s *Service) GenerateManifest(ctx context.Context, q *apiclient.ManifestRequest) (res *apiclient.ManifestResponse, retErr error) {
	// The otelgrpc server handler already created the RPC span as the parent; this names
	// and annotates the manifest-generation work so it shows up in the reconcile trace.
	ctx, span := tracer.Start(ctx, "reposerver.GenerateManifest")
	if span.IsRecording() {
		span.SetAttributes(
			attribute.String("argocd.app.name", q.AppName),
			attribute.String("argocd.revision", q.Revision),
		)
		if q.Repo != nil {
			span.SetAttributes(attribute.String("argocd.repo.url", git.SanitizeRepoURL(q.Repo.Repo)))
		}
	}
	defer func() { traceutil.EndSpan(span, retErr) }()

	var err error

	// Skip this path for ref only sources. A ref-only source (empty path, 'ref' set, no
	// chart) contributes value files to other sources, not manifests of its own, so we only
	// resolve its revision for the cache key. This applies to OCI ref sources as well: those
	// must resolve the digest via the OCI client rather than the git resolver, and must not
	// fall through to manifest generation (which would parse a plain values.yaml as k8s YAML).
	if q.HasMultipleSources && q.ApplicationSource.Path == "" && !q.ApplicationSource.IsHelm() && q.ApplicationSource.IsRef() {
		log.Debugf("Skipping manifest generation for ref only source for application: %s and ref %s", q.AppName, q.ApplicationSource.Ref)
		var revision string
		targetRevision := textutils.FirstNonEmpty(q.Revision, q.ApplicationSource.TargetRevision)
		if q.ApplicationSource.IsOCI() {
			_, revision, err = s.newOCIClientResolveRevision(ctx, q.Repo, targetRevision, q.NoCache || q.NoRevisionCache)
		} else {
			_, revision, err = s.newClientResolveRevision(q.Repo, targetRevision, git.WithCache(s.cache, !q.NoRevisionCache && !q.NoCache))
		}
		res = &apiclient.ManifestResponse{
			Revision: revision,
		}
		return res, err
	}

	cacheFn := func(revision string, refSourceCommitSHAs cache.ResolvedRevisions, firstInvocation bool) (bool, error) {
		ok, resp, err := s.getManifestCacheEntry(revision, q, refSourceCommitSHAs, firstInvocation)
		res = resp
		return ok, err
	}

	tarConcluded := false
	var promise *ManifestResponsePromise

	operation := func(repoRoot, commitSHA, revision string, ctxSrc operationContextSrc, refSourceCommitSHAs cache.ResolvedRevisions) error {
		// do not generate manifests if Path and Chart fields are not set for a source in Multiple Sources
		if q.HasMultipleSources && q.ApplicationSource.Path == "" && q.ApplicationSource.Chart == "" {
			log.WithFields(map[string]any{
				"source": q.ApplicationSource,
			}).Debugf("not generating manifests as path and chart fields are empty")
			res = &apiclient.ManifestResponse{
				Revision: commitSHA,
			}
			return nil
		}

		promise = s.runManifestGen(ctx, repoRoot, commitSHA, revision, ctxSrc, q, refSourceCommitSHAs)
		// The fist channel to send the message will resume this operation.
		// The main purpose for using channels here is to be able to unlock
		// the repository as soon as the lock in not required anymore. In
		// case of CMP the repo is compressed (tgz) and sent to the cmp-server
		// for manifest generation.
		select {
		case err := <-promise.errCh:
			return err
		case resp := <-promise.responseCh:
			res = resp
		case tarDone := <-promise.tarDoneCh:
			tarConcluded = tarDone
		}
		return nil
	}

	settings := operationSettings{sem: s.parallelismLimitSemaphore, semLimit: s.initConstants.ParallelismLimit, semFailFast: s.initConstants.ParallelismLimitFailFast, noCache: q.NoCache, noRevisionCache: q.NoRevisionCache, allowConcurrent: q.ApplicationSource.AllowsConcurrentProcessing()}
	err = s.runRepoOperation(ctx, q.Revision, q.Repo, q.ApplicationSource, q.SourceIntegrity, cacheFn, operation, settings, q.HasMultipleSources, q.RefSources)

	// If tarDoneCh fired, the cmp-server is generating the manifests and
	// runManifestGenAsync will send exactly one more message, on responseCh
	// or errCh. Always receive it, even if res is already set: cacheFn may
	// have stored a stale cached response in res.
	if tarConcluded {
		select {
		case resp := <-promise.responseCh:
			res = resp
		case err := <-promise.errCh:
			return nil, err
		}
	}

	// Convert typed errors to gRPC status codes so callers can use status.Code()
	// rather than string matching.
	if _, ok := errors.AsType[*GlobNoMatchError](err); ok {
		return nil, status.Error(codes.NotFound, err.Error())
	}
	return res, err
}

func (s *Service) GenerateManifestWithFiles(stream apiclient.RepoServerService_GenerateManifestWithFilesServer) error {
	workDir, err := files.CreateTempDir("")
	if err != nil {
		return fmt.Errorf("error creating temp dir: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(workDir); err != nil {
			// we panic here as the workDir may contain sensitive information
			log.WithField(common.SecurityField, common.SecurityCritical).Errorf("error removing generate manifest workdir: %v", err)
			panic(fmt.Sprintf("error removing generate manifest workdir: %s", err))
		}
	}()

	req, metadata, err := manifeststream.ReceiveManifestFileStream(stream.Context(), stream, workDir, s.initConstants.StreamedManifestMaxTarSize, s.initConstants.StreamedManifestMaxExtractedSize)
	if err != nil {
		return fmt.Errorf("error receiving manifest file stream: %w", err)
	}

	if !s.initConstants.AllowOutOfBoundsSymlinks {
		err := apppathutil.CheckOutOfBoundsSymlinks(workDir)
		if err != nil {
			oobError := &apppathutil.OutOfBoundsSymlinkError{}
			if errors.As(err, &oobError) {
				log.WithFields(log.Fields{
					common.SecurityField: common.SecurityHigh,
					"file":               oobError.File,
				}).Warn("streamed files contains out-of-bounds symlink")
				return fmt.Errorf("streamed files contains out-of-bounds symlinks. file: %s", oobError.File)
			}
			return err
		}
	}

	promise := s.runManifestGen(stream.Context(), workDir, "streamed", metadata.Checksum, func() (*operationContext, error) {
		appPath, err := apppathutil.Path(workDir, req.ApplicationSource.Path)
		if err != nil {
			return nil, fmt.Errorf("failed to get app path: %w", err)
		}
		return &operationContext{appPath, "", nil, nil}, nil
	}, req, nil)

	var res *apiclient.ManifestResponse
	tarConcluded := false

	select {
	case err := <-promise.errCh:
		return err
	case tarDone := <-promise.tarDoneCh:
		tarConcluded = tarDone
	case resp := <-promise.responseCh:
		res = resp
	}

	if tarConcluded && res == nil {
		select {
		case resp := <-promise.responseCh:
			res = resp
		case err := <-promise.errCh:
			return err
		}
	}

	err = stream.SendAndClose(res)
	return err
}

type ManifestResponsePromise struct {
	responseCh <-chan *apiclient.ManifestResponse
	tarDoneCh  <-chan bool
	errCh      <-chan error
}

func NewManifestResponsePromise(responseCh <-chan *apiclient.ManifestResponse, tarDoneCh <-chan bool, errCh chan error) *ManifestResponsePromise {
	return &ManifestResponsePromise{
		responseCh: responseCh,
		tarDoneCh:  tarDoneCh,
		errCh:      errCh,
	}
}

type generateManifestCh struct {
	responseCh chan<- *apiclient.ManifestResponse
	tarDoneCh  chan<- bool
	errCh      chan<- error
}

// runManifestGen will be called by runRepoOperation if:
// - the cache does not contain a value for this key
// - or, the cache does contain a value for this key, but it is an expired manifest generation entry
// - or, NoCache is true
// Returns a ManifestResponse, or an error, but not both
func (s *Service) runManifestGen(ctx context.Context, repoRoot, commitSHA, revision string, opContextSrc operationContextSrc, q *apiclient.ManifestRequest, refSourceCommitSHAs cache.ResolvedRevisions) *ManifestResponsePromise {
	responseCh := make(chan *apiclient.ManifestResponse)
	tarDoneCh := make(chan bool)
	errCh := make(chan error)
	responsePromise := NewManifestResponsePromise(responseCh, tarDoneCh, errCh)

	channels := &generateManifestCh{
		responseCh: responseCh,
		tarDoneCh:  tarDoneCh,
		errCh:      errCh,
	}
	go s.runManifestGenAsync(ctx, repoRoot, commitSHA, revision, opContextSrc, q, refSourceCommitSHAs, channels)
	return responsePromise
}

// lockRefSourcesOfStreamedSource resolves and locks, through LockAll, the git sources referenced by q when its own
// source is not a repository checkout (manifest generation from uploaded files). It returns the closer that releases
// the locks, the locked checkouts and the resolved revisions, keyed by normalized repo URL.
func (s *Service) lockRefSourcesOfStreamedSource(ctx context.Context, q *apiclient.ManifestRequest) (goio.Closer, map[string]lockedRefSource, cache.ResolvedRevisions, error) {
	gitClientOpts := git.WithCache(s.cache, !q.NoRevisionCache && !q.NoCache)
	// The uploaded files are not a checkout of the source's repository, so a reference to that repository is checked
	// out like any other one.
	repoRefs, err := resolveReferencedSources(ctx, refSourceResolver{
		hasMultipleSources:          q.HasMultipleSources,
		helmSource:                  q.ApplicationSource.Helm,
		refSources:                  q.RefSources,
		newClientResolveRevision:    s.newClientResolveRevision,
		newOCIClientResolveRevision: s.newOCIClientResolveRevision,
		gitClientOpts:               gitClientOpts,
		ociNoRevisionCache:          q.NoCache || q.NoRevisionCache,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	refLocks, locked, err := s.refSourceLocks(ctx, refSourceLocksRequest{
		helmSource:    q.ApplicationSource.Helm,
		refSources:    q.RefSources,
		repoRefs:      repoRefs,
		gitClientOpts: gitClientOpts,
	})
	if err != nil {
		return nil, nil, nil, err
	}
	closer, err := s.repoLock.LockAll(refLocks)
	if err != nil {
		return nil, nil, nil, err
	}
	return closer, locked, repoRefs, nil
}

func (s *Service) runManifestGenAsync(ctx context.Context, repoRoot, commitSHA, revision string, opContextSrc operationContextSrc, q *apiclient.ManifestRequest, resolvedRefRevisions cache.ResolvedRevisions, ch *generateManifestCh) {
	defer func() {
		close(ch.errCh)
		close(ch.responseCh)
	}()

	// GenerateManifests mutates the source (applies overrides). Those overrides shouldn't be reflected in the cache
	// key. Overrides will break the cache anyway, because changes to overrides will change the revision.
	appSourceCopy := q.ApplicationSource.DeepCopy()
	repoRefs := make(map[string]repoRef)
	// OCI ref sources are extracted to a directory unique to this generation and removed
	// when it completes, so the repo URL -> extracted dir mapping must be request-scoped:
	// registering it in the service-wide s.ociPaths would let concurrent generations
	// referencing the same repo read each other's (possibly different-revision, possibly
	// already-deleted) directories.
	ociRefPaths := utilio.NewRandomizedTempPaths(os.TempDir())

	var manifestGenResult *apiclient.ManifestResponse
	opContext, err := opContextSrc()
	if err == nil {
		// Much of the multi-source handling logic is duplicated in resolveReferencedSources. If making changes here,
		// check whether they should be replicated in resolveReferencedSources.
		if q.HasMultipleSources {
			if q.ApplicationSource.Helm != nil {
				lockedRefSources := opContext.lockedRefSources
				if lockedRefSources == nil {
					// The caller (GenerateManifestWithFiles) holds no repository lock, so the referenced sources are
					// locked here, together, rather than one by one below.
					closer, locked, resolved, err := s.lockRefSourcesOfStreamedSource(ctx, q)
					if err != nil {
						ch.errCh <- err
						return
					}
					defer utilio.Close(closer)
					lockedRefSources, resolvedRefRevisions = locked, resolved
				}
				var sourceRepoURL string
				if !q.ApplicationSource.IsOCI() && !q.ApplicationSource.IsHelm() {
					sourceRepoURL = q.ApplicationSource.RepoURL
				}
				sourceRevision := textutils.FirstNonEmpty(q.Revision, q.ApplicationSource.TargetRevision)
				refFileParams := make([]string, 0)
				for _, fileParam := range q.ApplicationSource.Helm.FileParameters {
					refFileParams = append(refFileParams, fileParam.Path)
				}
				refCandidates := append(q.ApplicationSource.Helm.ValueFiles, refFileParams...)

				// Checkout every one of the referenced sources to the target revision before generating Manifests
				for _, valueFile := range refCandidates {
					if !strings.HasPrefix(valueFile, "$") {
						continue
					}
					refVar, _, _ := strings.Cut(valueFile, "/")

					refSourceMapping, ok := q.RefSources[refVar]
					if !ok {
						if len(q.RefSources) == 0 {
							ch.errCh <- fmt.Errorf("source referenced %q, but no source has a 'ref' field defined", refVar)
							return
						}
						refKeys := make([]string, 0)
						for refKey := range q.RefSources {
							refKeys = append(refKeys, refKey)
						}
						ch.errCh <- fmt.Errorf("source referenced %q, which is not one of the available sources (%s)", refVar, strings.Join(refKeys, ", "))
						return
					}
					// The 'chart' field is not honored for ref sources (see resolveReferencedSources).
					if refSourceMapping.Chart != "" {
						ch.errCh <- errors.New("source has a 'chart' field defined, but the 'chart' field is not supported for 'ref' sources")
						return
					}

					normalizedRepoURL := refSourceMapping.Repo.NormalizeRepoURL()
					closer, err := s.resolveRefSource(ctx, refSourceResolveRequest{
						refSourceMapping:         refSourceMapping,
						normalizedRepoURL:        normalizedRepoURL,
						refVar:                   refVar,
						noCache:                  q.NoCache,
						noRevisionCache:          q.NoRevisionCache,
						appRepoURL:               q.ApplicationSource.RepoURL,
						appRevision:              q.Revision,
						commitSHA:                commitSHA,
						sameRepoAndRevisionAsApp: isSameRepoAndRevision(sourceRepoURL, sourceRevision, refSourceMapping),
						ociRefPaths:              ociRefPaths,
						resolvedRevision:         resolvedRefRevisions[normalizedRepoURL],
						lockedRefSources:         lockedRefSources,
					}, repoRefs)
					if err != nil {
						ch.errCh <- err
						return
					}
					defer utilio.Close(closer)
				}
			}
		}

		manifestGenResult, err = GenerateManifests(ctx, opContext.appPath, repoRoot, commitSHA, q, false, s.gitCredsStore, s.initConstants.MaxCombinedDirectoryManifestsSize, s.gitRepoPaths, WithCMPTarDoneChannel(ch.tarDoneCh), WithCMPTarExcludedGlobs(s.initConstants.CMPTarExcludedGlobs), WithCMPUseManifestGeneratePaths(s.initConstants.CMPUseManifestGeneratePaths), WithOCIPaths(ociRefPaths))
	}
	refSourceCommitSHAs := make(map[string]string)
	if len(repoRefs) > 0 {
		for normalizedURL, repoRef := range repoRefs {
			refSourceCommitSHAs[normalizedURL] = repoRef.commitSHA
		}
	}
	manifestKey := cache.NewManifestKey(revision, appSourceCopy, q.GetRefSources(), q.GetNamespace(), q.GetTrackingMethod(),
		q.GetAppLabelKey(), q.GetAppName(), q.GetInstallationID(), q.GetSourceIntegrity(), q, refSourceCommitSHAs,
	)
	if q.Repo != nil {
		manifestKey.SparsePaths = q.Repo.SparsePaths
	}
	logCtx := log.WithFields(log.Fields{
		"application":  q.AppName,
		"appNamespace": q.Namespace,
		"cacheKey":     manifestKey.String(),
	})

	if err != nil {
		// If manifest generation error caching is enabled
		if s.initConstants.PauseGenerationAfterFailedGenerationAttempts > 0 {
			logCtx.Debug("getting manifests cache: GenerateManifests error")

			// Retrieve a new copy (if available) of the cached response: this ensures we are updating the latest copy of the cache,
			// rather than a copy of the cache that occurred before (a potentially lengthy) manifest generation.
			innerRes := &cache.CachedManifestResponse{}
			cacheErr := s.cache.GetManifests(manifestKey, innerRes)
			if cacheErr != nil && !errors.Is(cacheErr, cache.ErrCacheMiss) {
				logCtx.Warnf("manifest cache get error %s: %v", appSourceCopy.String(), cacheErr)
				ch.errCh <- cacheErr
				return
			}

			// If this is the first error we have seen, store the time (we only use the first failure, as this
			// value is used for PauseGenerationOnFailureForMinutes)
			if innerRes.FirstFailureTimestamp == 0 {
				innerRes.FirstFailureTimestamp = s.now().Unix()
			}

			logCtx.Info("setting manifests cache (error)")

			// Update the cache to include failure information
			innerRes.NumberOfConsecutiveFailures++
			innerRes.MostRecentError = err.Error()
			cacheErr = s.cache.SetManifests(manifestKey, innerRes)

			if cacheErr != nil {
				logCtx.Warnf("manifest cache set error %s: %v", appSourceCopy.String(), cacheErr)
				ch.errCh <- cacheErr
				return
			}
		}
		ch.errCh <- err
		return
	}

	logCtx.Info("setting manifests cache")

	// Otherwise, no error occurred, so ensure the manifest generation error data in the cache entry is reset before we cache the value
	manifestGenCacheEntry := cache.CachedManifestResponse{
		ManifestResponse:                manifestGenResult,
		NumberOfCachedResponsesReturned: 0,
		NumberOfConsecutiveFailures:     0,
		FirstFailureTimestamp:           0,
		MostRecentError:                 "",
	}
	manifestGenResult.Revision = commitSHA
	manifestGenResult.SourceIntegrityResult = opContext.sourceIntegrityResult
	// TODO: Remove deprecated https://github.com/argoproj/argo-cd/issues/27695
	manifestGenResult.VerifyResult = opContext.verificationResult // nolint:staticcheck
	err = s.cache.SetManifests(manifestKey, &manifestGenCacheEntry)
	if err != nil {
		log.Warnf("manifest cache set error %s/%s: %v", appSourceCopy.String(), revision, err)
	}
	ch.responseCh <- manifestGenCacheEntry.ManifestResponse
}

// getManifestCacheEntry returns false if the 'generate manifests' operation should be run by runRepoOperation, e.g.:
// - If the cache result is empty for the requested key
// - If the cache is not empty, but the cached value is a manifest generation error AND we have not yet met the failure threshold (e.g. res.NumberOfConsecutiveFailures > 0 && res.NumberOfConsecutiveFailures <  s.initConstants.PauseGenerationAfterFailedGenerationAttempts)
// - If the cache is not empty, but the cache value is an error AND that generation error has expired
// and returns true otherwise.
// If true is returned, either the second or third parameter (but not both) will contain a value from the cache (a ManifestResponse, or error, respectively)
func (s *Service) getManifestCacheEntry(revision string, q *apiclient.ManifestRequest, refSourceCommitSHAs cache.ResolvedRevisions, firstInvocation bool) (bool, *apiclient.ManifestResponse, error) {
	cacheKey := cache.NewManifestKey(revision, q.ApplicationSource, q.GetRefSources(), q.GetNamespace(), q.GetTrackingMethod(),
		q.GetAppLabelKey(), q.GetAppName(), q.GetInstallationID(), q.GetSourceIntegrity(), q, refSourceCommitSHAs,
	)
	if q.Repo != nil {
		cacheKey.SparsePaths = q.Repo.SparsePaths
	}
	logCtx := log.WithFields(log.Fields{
		"application":  q.AppName,
		"appNamespace": q.Namespace,
		"cacheKey":     cacheKey.String(),
	})
	logCtx.Debug("getting manifests cache: GenerateManifest API call")

	res := cache.CachedManifestResponse{}
	err := s.cache.GetManifests(cacheKey, &res)
	if err == nil {
		// The cache contains an existing value

		// If caching of manifest generation errors is enabled, and res is a cached manifest generation error...
		if s.initConstants.PauseGenerationAfterFailedGenerationAttempts > 0 && res.FirstFailureTimestamp > 0 {
			// If we are already in the 'manifest generation caching' state, due to too many consecutive failures...
			if res.NumberOfConsecutiveFailures >= s.initConstants.PauseGenerationAfterFailedGenerationAttempts {
				// Check if enough time has passed to try generation again (e.g. to exit the 'manifest generation caching' state)
				if s.initConstants.PauseGenerationOnFailureForMinutes > 0 {
					elapsedTimeInMinutes := int((s.now().Unix() - res.FirstFailureTimestamp) / 60)

					// After X minutes, reset the cache and retry the operation (e.g. perhaps the error is ephemeral and has passed)
					if elapsedTimeInMinutes >= s.initConstants.PauseGenerationOnFailureForMinutes {
						logCtx.Debug("deleting manifests cache: manifest hash did not match or cached response is empty")

						// We can now try again, so reset the cache state and run the operation below
						err = s.cache.DeleteManifests(cacheKey)
						if err != nil {
							logCtx.Warnf("manifest cache delete error %s/%s: %v", q.ApplicationSource.String(), revision, err)
						}
						logCtx.Infof("manifest error cache hit and reset: %s/%s", q.ApplicationSource.String(), revision)
						return false, nil, nil
					}
				}

				// Check if enough cached responses have been returned to try generation again (e.g. to exit the 'manifest generation caching' state)
				if s.initConstants.PauseGenerationOnFailureForRequests > 0 && res.NumberOfCachedResponsesReturned > 0 {
					if res.NumberOfCachedResponsesReturned >= s.initConstants.PauseGenerationOnFailureForRequests {
						logCtx.Debug("deleting manifests cache: reset after paused generation count")

						// We can now try again, so reset the error cache state and run the operation below
						err = s.cache.DeleteManifests(cacheKey)
						if err != nil {
							logCtx.Warnf("manifest cache delete error %s/%s: %v", q.ApplicationSource.String(), revision, err)
						}
						logCtx.Infof("manifest error cache hit and reset: %s/%s", q.ApplicationSource.String(), revision)
						return false, nil, nil
					}
				}

				// Otherwise, manifest generation is still paused
				logCtx.Infof("manifest error cache hit: %s/%s", q.ApplicationSource.String(), revision)

				// nolint:staticcheck // Error message constant is very old, best not to lowercase the first letter.
				cachedErrorResponse := fmt.Errorf(cachedManifestGenerationPrefix+": %s", res.MostRecentError)

				if firstInvocation {
					logCtx.Debug("setting manifests cache: update error count")

					// Increment the number of returned cached responses and push that new value to the cache
					// (if we have not already done so previously in this function)
					res.NumberOfCachedResponsesReturned++
					err = s.cache.SetManifests(cacheKey, &res)
					if err != nil {
						logCtx.Warnf("manifest cache set error %s/%s: %v", q.ApplicationSource.String(), revision, err)
					}
				}

				return true, nil, cachedErrorResponse
			}

			// Otherwise we are not yet in the manifest generation error state, and not enough consecutive errors have
			// yet occurred to put us in that state.
			logCtx.Infof("manifest error cache miss: %s/%s", q.ApplicationSource.String(), revision)
			return false, res.ManifestResponse, nil
		}

		logCtx.Info("manifest cache hit")
		return true, res.ManifestResponse, nil
	}

	if !errors.Is(err, cache.ErrCacheMiss) {
		logCtx.Warnf("manifest cache error %s: %v", q.ApplicationSource.String(), err)
	} else {
		logCtx.Info("manifest cache miss")
	}

	return false, nil, nil
}

func getHelmRepos(appPath string, repositories []*v1alpha1.Repository, helmRepoCreds []*v1alpha1.RepoCreds) ([]helm.HelmRepository, error) {
	dependencies, err := getHelmDependencyRepos(appPath)
	if err != nil {
		return nil, fmt.Errorf("error retrieving helm dependency repos: %w", err)
	}
	reposByName := make(map[string]*v1alpha1.Repository)
	reposByURL := make(map[string]*v1alpha1.Repository)
	for _, repo := range repositories {
		reposByURL[strings.TrimPrefix(repo.Repo, oci.URLPrefix)] = repo
		if repo.Name != "" {
			reposByName[repo.Name] = repo
		}
	}

	repos := make([]helm.HelmRepository, 0)
	for _, dep := range dependencies {
		// find matching repo credentials by URL or name
		repo, ok := reposByURL[dep.Repo]
		if !ok && dep.Name != "" {
			repo, ok = reposByName[dep.Name]
		}
		if !ok {
			// if no matching repo credentials found, use the repo creds from the credential list
			repo = &v1alpha1.Repository{Repo: dep.Repo, Name: dep.Name, EnableOCI: dep.EnableOCI}
			if repositoryCredential := getRepoCredential(helmRepoCreds, dep.Repo); repositoryCredential != nil {
				repo.EnableOCI = repositoryCredential.EnableOCI
				repo.Password = repositoryCredential.Password
				repo.Username = repositoryCredential.Username
				repo.SSHPrivateKey = repositoryCredential.SSHPrivateKey
				repo.TLSClientCertData = repositoryCredential.TLSClientCertData
				repo.TLSClientCertKey = repositoryCredential.TLSClientCertKey
				repo.UseAzureWorkloadIdentity = repositoryCredential.UseAzureWorkloadIdentity
				repo.InsecureOCIForceHttp = repositoryCredential.InsecureOCIForceHttp
			} else if repo.EnableOCI {
				// finally if repo is OCI and no credentials found, use the first OCI credential matching by hostname
				// see https://github.com/argoproj/argo-cd/issues/14636
				for _, cred := range repositories {
					if _, err = url.Parse(oci.URLPrefix + dep.Repo); err != nil {
						continue
					}
					// if the repo is OCI, don't match the repository URL exactly, but only as a dependent repository prefix just like in the getRepoCredential function
					// see https://github.com/argoproj/argo-cd/issues/12436
					if cred.EnableOCI && (strings.HasPrefix(dep.Repo, cred.Repo) || strings.HasPrefix(cred.Repo, dep.Repo)) || (cred.Type == "oci" && (strings.HasPrefix(oci.URLPrefix+dep.Repo, cred.Repo) || strings.HasPrefix(cred.Repo, oci.URLPrefix+dep.Repo))) {
						repo.Username = cred.Username
						repo.Password = cred.Password
						repo.UseAzureWorkloadIdentity = cred.UseAzureWorkloadIdentity
						repo.EnableOCI = true
						repo.InsecureOCIForceHttp = cred.InsecureOCIForceHttp
						break
					}
				}
			}
		}
		repos = append(repos, helm.HelmRepository{Name: repo.Name, Repo: repo.Repo, Creds: repo.GetHelmCreds(), EnableOci: repo.EnableOCI || repo.Type == "oci", InsecureOCIForceHttp: repo.InsecureOCIForceHttp})
	}
	return repos, nil
}

type dependencies struct {
	Dependencies []repositories `yaml:"dependencies"`
}

type repositories struct {
	Repository string `yaml:"repository"`
}

func getHelmDependencyRepos(appPath string) ([]*v1alpha1.Repository, error) {
	repos := make([]*v1alpha1.Repository, 0)
	f, err := os.ReadFile(filepath.Join(appPath, "Chart.yaml"))
	if err != nil {
		return nil, fmt.Errorf("error reading helm chart from %s: %w", filepath.Join(appPath, "Chart.yaml"), err)
	}

	d := &dependencies{}
	if err = yaml.Unmarshal(f, d); err != nil {
		return nil, fmt.Errorf("error unmarshalling the helm chart while getting helm dependency repos: %w", err)
	}

	for _, r := range d.Dependencies {
		if strings.HasPrefix(r.Repository, "@") {
			repos = append(repos, &v1alpha1.Repository{
				Name: r.Repository[1:],
			})
		} else if after, ok := strings.CutPrefix(r.Repository, "alias:"); ok {
			repos = append(repos, &v1alpha1.Repository{
				Name: after,
			})
		} else if u, err := url.Parse(r.Repository); err == nil && (u.Scheme == "https" || u.Scheme == "oci") {
			repo := &v1alpha1.Repository{
				// trimming oci:// prefix since it is currently not supported by Argo CD (OCI repos just have no scheme)
				Repo:      strings.TrimPrefix(r.Repository, oci.URLPrefix),
				Name:      sanitizeRepoName(r.Repository),
				EnableOCI: u.Scheme == "oci",
			}
			repos = append(repos, repo)
		}
	}

	return repos, nil
}

func sanitizeRepoName(repoName string) string {
	return strings.ReplaceAll(repoName, "/", "-")
}

// runHelmBuild executes `helm dependency build` in a given path and ensures that it is executed only once
// if multiple threads are trying to run it.
// Multiple goroutines might process same helm app in one repo concurrently when repo server process multiple
// manifest generation requests of the same commit.
func runHelmBuild(ctx context.Context, appPath string, h helm.Helm) error {
	manifestGenerateLock.Lock(appPath)
	defer manifestGenerateLock.Unlock(appPath)

	// the `helm dependency build` is potentially a time-consuming 1~2 seconds,
	// a marker file is used to check if command already run to avoid running it again unnecessarily
	// the file is removed when repository is re-initialized (e.g. when another commit is processed)
	markerFile := path.Join(appPath, helmDepUpMarkerFile)
	_, err := os.Stat(markerFile)
	if err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}

	err = h.DependencyBuild(ctx)
	if err != nil {
		return fmt.Errorf("error building helm chart dependencies: %w", err)
	}
	return os.WriteFile(markerFile, []byte("marker"), 0o644)
}

func isSourcePermitted(url string, repos []string) bool {
	p := v1alpha1.AppProject{Spec: v1alpha1.AppProjectSpec{SourceRepos: repos}}
	return p.IsSourcePermitted(v1alpha1.ApplicationSource{RepoURL: url})
}

// parseKubeVersion is an helper function to remove the non-semantic information supported by kubernetes
// that may not be supported in all helm versions: https://github.com/helm/helm/pull/31091
func parseKubeVersion(version string) (string, error) {
	if version == "" {
		return "", nil
	}

	kubeVersion, err := k8sversion.ParseGeneric(version)
	if err != nil {
		return "", err
	}
	return kubeVersion.String(), nil
}

func helmTemplate(ctx context.Context, appPath string, repoRoot string, env *v1alpha1.Env, q *apiclient.ManifestRequest, isLocal bool, gitRepoPaths utilio.TempPaths, ociPaths utilio.TempPaths) ([]*unstructured.Unstructured, string, error) {
	// We use the app name as Helm's release name property, which must not
	// contain any underscore characters and must not exceed 53 characters.
	// We are not interested in the fully qualified application name while
	// templating, thus, we just use the name part of the identifier.
	appName, _ := argo.ParseInstanceName(q.AppName, "")

	kubeVersion, err := parseKubeVersion(q.ApplicationSource.GetKubeVersionOrDefault(q.KubeVersion))
	if err != nil {
		return nil, "", fmt.Errorf("could not parse kubernetes version %s: %w", q.ApplicationSource.GetKubeVersionOrDefault(q.KubeVersion), err)
	}

	templateOpts := &helm.TemplateOpts{
		Name:        appName,
		Namespace:   q.ApplicationSource.GetNamespaceOrDefault(q.Namespace),
		KubeVersion: kubeVersion,
		APIVersions: q.ApplicationSource.GetAPIVersionsOrDefault(q.ApiVersions),
		Set:         map[string]string{},
		SetString:   map[string]string{},
		SetFile:     map[string]pathutil.ResolvedFilePath{},
	}

	appHelm := q.ApplicationSource.Helm
	var version string
	var passCredentials bool
	if appHelm != nil {
		if appHelm.Version != "" {
			version = appHelm.Version
		}
		if appHelm.ReleaseName != "" {
			// Validated again at the point of use in helm.Cmd.template(), which is
			// the authoritative check. Validating here as well lets us report which
			// field was at fault instead of surfacing a bare helm error.
			if err := helm.ValidateReleaseName(appHelm.ReleaseName); err != nil {
				return nil, "", fmt.Errorf("invalid spec.source.helm.releaseName: %w", err)
			}
			templateOpts.Name = appHelm.ReleaseName
		}
		if appHelm.Namespace != "" {
			templateOpts.Namespace = appHelm.Namespace
		}

		resolver := &valueFileResolver{
			appPath:                  appPath,
			repoRoot:                 repoRoot,
			env:                      env,
			allowedValueFilesSchemas: q.GetValuesFileSchemes(),
			refSources:               q.RefSources,
			gitRepoPaths:             gitRepoPaths,
			ociPaths:                 ociPaths,
			ignoreMissingValueFiles:  appHelm.IgnoreMissingValueFiles,
		}
		resolvedValueFiles, err := resolver.ResolveValueFiles(appHelm.ValueFiles)
		if err != nil {
			// Glob and symlink errors embed the matched path, which for an OCI $ref lives outside rootDir.
			return nil, "", redactPathsInError(fmt.Errorf("error resolving helm value files: %w", err), "", gitRepoPaths, ociPaths)
		}

		templateOpts.Values = resolvedValueFiles

		if !appHelm.ValuesIsEmpty() {
			rand, err := uuid.NewRandom()
			if err != nil {
				return nil, "", fmt.Errorf("error generating random filename for Helm values file: %w", err)
			}
			p := path.Join(os.TempDir(), rand.String())
			defer func() {
				// do not remove the directory if it is the source has Ref field set
				if q.ApplicationSource.Ref == "" {
					_ = os.RemoveAll(p)
				}
			}()
			err = os.WriteFile(p, appHelm.ValuesYAML(), 0o644)
			if err != nil {
				return nil, "", fmt.Errorf("error writing helm values file: %w", err)
			}
			templateOpts.ExtraValues = pathutil.ResolvedFilePath(p)
		}

		for _, p := range appHelm.Parameters {
			if p.ForceString {
				templateOpts.SetString[p.Name] = p.Value
			} else {
				templateOpts.Set[p.Name] = p.Value
			}
		}
		for _, p := range appHelm.FileParameters {
			resolvedPath, err := resolver.ResolveFileParameter(p.Path)
			if err != nil {
				return nil, "", redactPathsInError(err, "", gitRepoPaths, ociPaths)
			}
			templateOpts.SetFile[p.Name] = resolvedPath
		}
		passCredentials = appHelm.PassCredentials
		templateOpts.SkipCrds = appHelm.SkipCrds
		templateOpts.SkipSchemaValidation = appHelm.SkipSchemaValidation
		templateOpts.SkipTests = appHelm.SkipTests
	}
	if templateOpts.Name == "" {
		templateOpts.Name = q.AppName
	}
	for i, j := range templateOpts.Set {
		templateOpts.Set[i] = env.Envsubst(j)
	}
	for i, j := range templateOpts.SetString {
		templateOpts.SetString[i] = env.Envsubst(j)
	}

	var proxy string
	if q.Repo != nil {
		proxy = q.Repo.Proxy
	}

	helmRepos, err := getHelmRepos(appPath, q.Repos, q.HelmRepoCreds)
	if err != nil {
		return nil, "", fmt.Errorf("error getting helm repos: %w", err)
	}

	h, err := helm.NewHelmApp(appPath, helmRepos, isLocal, version, proxy, q.Repo.NoProxy, passCredentials, q.Repo.Insecure)
	if err != nil {
		return nil, "", fmt.Errorf("error initializing helm app object: %w", err)
	}

	defer h.Dispose()

	out, command, err := h.Template(templateOpts)
	if err != nil {
		if !helm.IsMissingDependencyErr(err) {
			return nil, "", redactPathsInError(err, templateOpts.ExtraValues, gitRepoPaths, ociPaths)
		}

		err = runHelmBuild(ctx, appPath, h)
		if err != nil {
			var reposNotPermitted []string
			// We do a sanity check here to give a nicer error message in case any of the Helm repositories are not permitted by
			// the AppProject which the application is a part of
			for _, repo := range helmRepos {
				msg := err.Error()

				chartCannotBeReached := strings.Contains(msg, "is not a valid chart repository or cannot be reached")
				couldNotDownloadChart := strings.Contains(msg, "could not download")

				if (chartCannotBeReached || couldNotDownloadChart) && !isSourcePermitted(repo.Repo, q.ProjectSourceRepos) {
					reposNotPermitted = append(reposNotPermitted, repo.Repo)
				}
			}

			if len(reposNotPermitted) > 0 {
				return nil, "", status.Errorf(codes.PermissionDenied, "helm repos %s are not permitted in project '%s'", strings.Join(reposNotPermitted, ", "), q.ProjectName)
			}

			return nil, "", redactPathsInError(err, templateOpts.ExtraValues, gitRepoPaths, ociPaths)
		}

		out, command, err = h.Template(templateOpts)
		if err != nil {
			return nil, "", redactPathsInError(err, templateOpts.ExtraValues, gitRepoPaths, ociPaths)
		}
	}
	objs, err := kube.SplitYAML([]byte(out))

	// Redact both Git and OCI temp paths: value files resolved from a $ref OCI source live
	// under ociPaths and would otherwise leak the reposerver filesystem path in the returned
	// helm template command.
	redactedCommand := redactPaths(command, templateOpts.ExtraValues, gitRepoPaths, ociPaths)

	return objs, redactedCommand, err
}

func getRepoCredential(repoCredentials []*v1alpha1.RepoCreds, repoURL string) *v1alpha1.RepoCreds {
	for _, cred := range repoCredentials {
		if cred.Type != "oci" {
			if strings.HasPrefix(strings.TrimPrefix(repoURL, oci.URLPrefix), cred.URL) {
				return cred
			}
		} else if strings.HasPrefix(oci.URLPrefix+repoURL, cred.URL) {
			cred.EnableOCI = true
			return cred
		}
	}
	return nil
}

type (
	GenerateManifestOpt func(*generateManifestOpt)
	generateManifestOpt struct {
		cmpTarDoneCh                chan<- bool
		cmpTarExcludedGlobs         []string
		cmpUseManifestGeneratePaths bool
		ociPaths                    utilio.TempPaths
	}
)

func newGenerateManifestOpt(opts ...GenerateManifestOpt) *generateManifestOpt {
	o := &generateManifestOpt{}
	for _, opt := range opts {
		opt(o)
	}
	return o
}

// WithCMPTarDoneChannel defines the channel to be used to signalize when the tarball
// generation is concluded when generating manifests with the CMP server. This is used
// to unlock the git repo as soon as possible.
func WithCMPTarDoneChannel(ch chan<- bool) GenerateManifestOpt {
	return func(o *generateManifestOpt) {
		o.cmpTarDoneCh = ch
	}
}

// WithCMPTarExcludedGlobs defines globs for files to filter out when streaming the tarball
// to a CMP sidecar.
func WithCMPTarExcludedGlobs(excludedGlobs []string) GenerateManifestOpt {
	return func(o *generateManifestOpt) {
		o.cmpTarExcludedGlobs = excludedGlobs
	}
}

// WithCMPUseManifestGeneratePaths enables or disables the use of the
// 'argocd.argoproj.io/manifest-generate-paths' annotation for manifest generation instead of transmit the whole repository.
func WithCMPUseManifestGeneratePaths(enabled bool) GenerateManifestOpt {
	return func(o *generateManifestOpt) {
		o.cmpUseManifestGeneratePaths = enabled
	}
}

// WithOCIPaths sets the OCI paths for manifest generation
func WithOCIPaths(ociPaths utilio.TempPaths) GenerateManifestOpt {
	return func(o *generateManifestOpt) {
		o.ociPaths = ociPaths
	}
}

// GenerateManifests generates manifests from a path. Overrides are applied as a side effect on the given ApplicationSource.
func GenerateManifests(ctx context.Context, appPath, repoRoot, revision string, q *apiclient.ManifestRequest, isLocal bool, gitCredsStore git.CredsStore, maxCombinedManifestQuantity resource.Quantity, gitRepoPaths utilio.TempPaths, opts ...GenerateManifestOpt) (_ *apiclient.ManifestResponse, retErr error) {
	ctx, span := tracer.Start(ctx, "reposerver.GenerateManifests")
	defer func() { traceutil.EndSpan(span, retErr) }()

	opt := newGenerateManifestOpt(opts...)
	var targetObjs []*unstructured.Unstructured

	resourceTracking := argo.NewResourceTracking()

	env := newEnv(q, revision)

	appSourceType, err := GetAppSourceType(ctx, q.ApplicationSource, appPath, repoRoot, q.AppName, q.EnabledSourceTypes, opt.cmpTarExcludedGlobs, env.Environ())
	if err != nil {
		return nil, fmt.Errorf("error getting app source type: %w", err)
	}
	span.SetAttributes(attribute.String("argocd.app.source_type", string(appSourceType)))
	repoURL := ""
	if q.Repo != nil {
		repoURL = q.Repo.Repo
	}

	var commands []string

	switch appSourceType {
	case v1alpha1.ApplicationSourceTypeHelm:
		var command string
		targetObjs, command, err = helmTemplate(ctx, appPath, repoRoot, env, q, isLocal, gitRepoPaths, opt.ociPaths)
		commands = append(commands, command)
	case v1alpha1.ApplicationSourceTypeKustomize:
		var kustomizeBinary string
		kustomizeBinary, err = settings.GetKustomizeBinaryPath(q.KustomizeOptions, *q.ApplicationSource)
		if err != nil {
			return nil, fmt.Errorf("error getting kustomize binary path: %w", err)
		}
		var kubeVersion string
		kubeVersion, err = parseKubeVersion(q.ApplicationSource.GetKubeVersionOrDefault(q.KubeVersion))
		if err != nil {
			return nil, fmt.Errorf("could not parse kubernetes version %s: %w", q.ApplicationSource.GetKubeVersionOrDefault(q.KubeVersion), err)
		}
		k := kustomize.NewKustomizeApp(repoRoot, appPath, q.Repo.GetGitCreds(gitCredsStore), repoURL, kustomizeBinary, q.Repo.Proxy, q.Repo.NoProxy)
		targetObjs, _, commands, err = k.Build(q.ApplicationSource.Kustomize, q.KustomizeOptions, env, &kustomize.BuildOpts{
			KubeVersion: kubeVersion,
			APIVersions: q.ApplicationSource.GetAPIVersionsOrDefault(q.ApiVersions),
		})
		if err != nil {
			return nil, err
		}
	case v1alpha1.ApplicationSourceTypePlugin:
		pluginName := ""
		if q.ApplicationSource.Plugin != nil {
			pluginName = q.ApplicationSource.Plugin.Name
		}
		// if pluginName is provided it has to be `<metadata.name>-<spec.version>` or just `<metadata.name>` if plugin version is empty
		targetObjs, err = runConfigManagementPluginSidecars(ctx, appPath, repoRoot, pluginName, env, q, q.Repo.GetGitCreds(gitCredsStore), opt.cmpTarDoneCh, opt.cmpTarExcludedGlobs, opt.cmpUseManifestGeneratePaths)
		if err != nil {
			return nil, fmt.Errorf("CMP processing failed for application %q: %w", q.AppName, err)
		}
	case v1alpha1.ApplicationSourceTypeDirectory:
		var directory *v1alpha1.ApplicationSourceDirectory
		if directory = q.ApplicationSource.Directory; directory == nil {
			directory = &v1alpha1.ApplicationSourceDirectory{}
		}
		logCtx := log.WithField("application", q.AppName)
		targetObjs, err = findManifests(logCtx, appPath, repoRoot, env, *directory, q.EnabledSourceTypes, maxCombinedManifestQuantity)
	}
	if err != nil {
		return nil, err
	}

	manifests := make([]string, 0)
	for _, obj := range targetObjs {
		if obj == nil {
			continue
		}

		var targets []*unstructured.Unstructured
		switch {
		case obj.IsList():
			err = obj.EachListItem(func(object runtime.Object) error {
				unstructuredObj, ok := object.(*unstructured.Unstructured)
				if ok {
					targets = append(targets, unstructuredObj)
					return nil
				}
				return errors.New("resource list item has unexpected type")
			})
			if err != nil {
				return nil, err
			}
		case isNullList(obj):
			// noop
		default:
			targets = []*unstructured.Unstructured{obj}
		}

		for _, target := range targets {
			if q.AppLabelKey != "" && q.AppName != "" && !kube.IsCRD(target) {
				err = resourceTracking.SetAppInstance(target, q.AppLabelKey, q.AppName, q.Namespace, v1alpha1.TrackingMethod(q.TrackingMethod), q.InstallationID)
				if err != nil {
					return nil, fmt.Errorf("failed to set app instance tracking info on manifest: %w", err)
				}
			}
			manifestStr, err := json.Marshal(target.Object)
			if err != nil {
				return nil, err
			}
			manifests = append(manifests, string(manifestStr))
		}
	}

	return &apiclient.ManifestResponse{
		Manifests:  manifests,
		SourceType: string(appSourceType),
		Commands:   commands,
	}, nil
}

func newEnv(q *apiclient.ManifestRequest, revision string) *v1alpha1.Env {
	shortRevision := shortenRevision(revision, 7)
	shortRevision8 := shortenRevision(revision, 8)
	return &v1alpha1.Env{
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_NAME", Value: q.AppName},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_NAMESPACE", Value: q.Namespace},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_PROJECT_NAME", Value: q.ProjectName},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_REVISION", Value: revision},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_REVISION_SHORT", Value: shortRevision},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_REVISION_SHORT_8", Value: shortRevision8},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_SOURCE_REPO_URL", Value: q.Repo.Repo},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_SOURCE_PATH", Value: q.ApplicationSource.Path},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_SOURCE_TARGET_REVISION", Value: q.ApplicationSource.TargetRevision},
	}
}

func shortenRevision(revision string, length int) string {
	if len(revision) > length {
		return revision[:length]
	}
	return revision
}

func newEnvRepoQuery(q *apiclient.RepoServerAppDetailsQuery, revision string) *v1alpha1.Env {
	return &v1alpha1.Env{
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_NAME", Value: q.AppName},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_REVISION", Value: revision},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_SOURCE_REPO_URL", Value: q.Repo.Repo},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_SOURCE_PATH", Value: q.Source.Path},
		&v1alpha1.EnvEntry{Name: "ARGOCD_APP_SOURCE_TARGET_REVISION", Value: q.Source.TargetRevision},
	}
}

// mergeSourceParameters merges parameter overrides from one or more files in
// the Git repo into the given ApplicationSource objects.
//
// If .argocd-source.yaml exists at application's path in repository, it will
// be read and merged. If appName is not the empty string, and a file named
// .argocd-source-<appName>.yaml exists, it will also be read and merged.
func mergeSourceParameters(source *v1alpha1.ApplicationSource, path, appName string) error {
	repoFilePath := filepath.Join(path, repoSourceFile)
	overrides := []string{repoFilePath}
	if appName != "" {
		overrides = append(overrides, filepath.Join(path, fmt.Sprintf(appSourceFile, appName)))
	}

	merged := *source.DeepCopy()

	for _, filename := range overrides {
		info, err := os.Stat(filename)
		switch {
		case os.IsNotExist(err):
			continue
		case info != nil && info.IsDir():
			continue
		case err != nil:
			// filename should be part of error message here
			return err
		}

		data, err := json.Marshal(merged)
		if err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
		patch, err := os.ReadFile(filename)
		if err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
		patch, err = yaml.YAMLToJSON(patch)
		if err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
		data, err = jsonpatch.MergePatch(data, patch)
		if err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
		err = json.Unmarshal(data, &merged)
		if err != nil {
			return fmt.Errorf("%s: %w", filename, err)
		}
	}

	// make sure only config management tools related properties are used and ignore everything else
	merged.Chart = source.Chart
	merged.Path = source.Path
	merged.RepoURL = source.RepoURL
	merged.TargetRevision = source.TargetRevision

	*source = merged
	return nil
}

// GetAppSourceType returns explicit application source type or examines a directory and determines its application source type.
// Overrides are applied as a side effect on the given source.
func GetAppSourceType(ctx context.Context, source *v1alpha1.ApplicationSource, appPath, repoPath, appName string, enableGenerateManifests map[string]bool, tarExcludedGlobs []string, env []string) (v1alpha1.ApplicationSourceType, error) {
	err := mergeSourceParameters(source, appPath, appName)
	if err != nil {
		return "", fmt.Errorf("error while parsing source parameters: %w", err)
	}

	appSourceType, err := source.ExplicitType()
	if err != nil {
		return "", err
	}
	if appSourceType != nil {
		if !discovery.IsManifestGenerationEnabled(*appSourceType, enableGenerateManifests) {
			log.Debugf("Manifest generation is disabled for '%s'. Assuming plain YAML manifest.", *appSourceType)
			return v1alpha1.ApplicationSourceTypeDirectory, nil
		}
		return *appSourceType, nil
	}
	appType, err := discovery.AppType(ctx, appPath, repoPath, enableGenerateManifests, tarExcludedGlobs, env)
	if err != nil {
		return "", fmt.Errorf("error getting app source type: %w", err)
	}
	return v1alpha1.ApplicationSourceType(appType), nil
}

// isNullList checks if the object is a "List" type where items is null instead of an empty list.
// Handles a corner case where obj.IsList() returns false when a manifest is like:
// ---
// apiVersion: v1
// items: null
// kind: ConfigMapList
func isNullList(obj *unstructured.Unstructured) bool {
	if _, ok := obj.Object["spec"]; ok {
		return false
	}
	if _, ok := obj.Object["status"]; ok {
		return false
	}
	field, ok := obj.Object["items"]
	if !ok {
		return false
	}
	return field == nil
}

var manifestFile = regexp.MustCompile(`^.*\.(yaml|yml|json|jsonnet)$`)

// findManifests looks at all yaml files in a directory and unmarshals them into a list of unstructured objects
func findManifests(logCtx *log.Entry, appPath string, repoRoot string, env *v1alpha1.Env, directory v1alpha1.ApplicationSourceDirectory, enabledManifestGeneration map[string]bool, maxCombinedManifestQuantity resource.Quantity) ([]*unstructured.Unstructured, error) {
	// Validate the directory before loading any manifests to save memory.
	potentiallyValidManifests, err := getPotentiallyValidManifests(logCtx, appPath, repoRoot, directory.Recurse, directory.DisableExtensionFilter, directory.Include, directory.Exclude, maxCombinedManifestQuantity)
	if err != nil {
		logCtx.Errorf("failed to get potentially valid manifests: %s", err)
		return nil, fmt.Errorf("failed to get potentially valid manifests: %w", err)
	}

	var objs []*unstructured.Unstructured
	for _, potentiallyValidManifest := range potentiallyValidManifests {
		manifestPath := potentiallyValidManifest.path
		manifestFileInfo := potentiallyValidManifest.fileInfo

		if strings.HasSuffix(manifestFileInfo.Name(), ".jsonnet") {
			if !discovery.IsManifestGenerationEnabled(v1alpha1.ApplicationSourceTypeDirectory, enabledManifestGeneration) {
				continue
			}
			vm, err := makeJsonnetVM(appPath, repoRoot, directory.Jsonnet, env)
			if err != nil {
				return nil, err
			}
			jsonStr, err := vm.EvaluateFile(manifestPath)
			if err != nil {
				return nil, status.Errorf(codes.FailedPrecondition, "Failed to evaluate jsonnet %q: %v", manifestFileInfo.Name(), err)
			}

			// attempt to unmarshal either array or single object
			var jsonObjs []*unstructured.Unstructured
			err = json.Unmarshal([]byte(jsonStr), &jsonObjs)
			if err == nil {
				objs = append(objs, jsonObjs...)
			} else {
				var jsonObj unstructured.Unstructured
				err = json.Unmarshal([]byte(jsonStr), &jsonObj)
				if err != nil {
					return nil, status.Errorf(codes.FailedPrecondition, "Failed to unmarshal generated json %q: %v", manifestFileInfo.Name(), err)
				}
				objs = append(objs, &jsonObj)
			}
		} else {
			err := getObjsFromYAMLOrJSON(logCtx, manifestPath, manifestFileInfo.Name(), &objs)
			if err != nil {
				return nil, err
			}
		}
	}
	return objs, nil
}

// getObjsFromYAMLOrJSON unmarshals the given yaml or json file and appends it to the given list of objects.
func getObjsFromYAMLOrJSON(logCtx *log.Entry, manifestPath string, filename string, objs *[]*unstructured.Unstructured) error {
	reader, err := utfutil.OpenFile(manifestPath, utfutil.UTF8)
	if err != nil {
		return status.Errorf(codes.FailedPrecondition, "Failed to open %q", manifestPath)
	}

	closeReader := func(reader goio.ReadCloser) {
		err := reader.Close()
		if err != nil {
			logCtx.Errorf("failed to close %q - potential memory leak", manifestPath)
		}
	}
	defer closeReader(reader)
	if strings.HasSuffix(filename, ".json") {
		var obj unstructured.Unstructured
		decoder := json.NewDecoder(reader)
		decoderErr := decoder.Decode(&obj)
		if decoderErr != nil {
			// Check to see if the file is potentially an OCI manifest
			reader, err := utfutil.OpenFile(manifestPath, utfutil.UTF8)
			if err != nil {
				return status.Errorf(codes.FailedPrecondition, "Failed to open %q", manifestPath)
			}
			defer closeReader(reader)
			manifest := imagev1.Manifest{}
			decoder := json.NewDecoder(reader)
			err = decoder.Decode(&manifest)
			if err != nil {
				// Not an OCI manifest, return original error
				return status.Errorf(codes.FailedPrecondition, "Failed to unmarshal %q: %v", filename, decoderErr)
			}
		}
		if decoder.More() {
			return status.Errorf(codes.FailedPrecondition, "Found multiple objects in %q. Only single objects are allowed in JSON files.", filename)
		}
		*objs = append(*objs, &obj)
	} else {
		yamlObjs, err := splitYAMLOrJSON(reader)
		if err != nil {
			if len(yamlObjs) > 0 {
				// If we get here, we had a multiple objects in a single YAML file which had some
				// valid k8s objects, but errors parsing others (within the same file). It's very
				// likely the user messed up a portion of the YAML, so report on that.
				return status.Errorf(codes.FailedPrecondition, "Failed to unmarshal %q: %v", filename, err)
			}
			// Read the whole file to check whether it looks like a manifest.
			out, rerr := utfutil.ReadFile(manifestPath, utfutil.UTF8)
			if rerr != nil {
				return status.Errorf(codes.FailedPrecondition, "Failed to read %q: %v", filename, rerr)
			}
			// Otherwise, let's see if it looks like a resource, if yes, we return error
			if bytes.Contains(out, []byte("apiVersion:")) &&
				bytes.Contains(out, []byte("kind:")) &&
				bytes.Contains(out, []byte("metadata:")) {
				return status.Errorf(codes.FailedPrecondition, "Failed to unmarshal %q: %v", filename, err)
			}
			// Otherwise, it might be an unrelated YAML file which we will ignore
		}
		*objs = append(*objs, yamlObjs...)
	}
	return nil
}

// splitYAMLOrJSON reads a YAML or JSON file and gets each document as an unstructured object. If the unmarshaller
// encounters an error, objects read up until the error are returned.
func splitYAMLOrJSON(reader goio.Reader) ([]*unstructured.Unstructured, error) {
	d := kubeyaml.NewYAMLOrJSONDecoder(reader, 4096)
	var objs []*unstructured.Unstructured
	for {
		u := &unstructured.Unstructured{}
		if err := d.Decode(&u); err != nil {
			if errors.Is(err, goio.EOF) {
				break
			}
			return objs, fmt.Errorf("failed to unmarshal manifest: %w", err)
		}
		if u == nil {
			continue
		}
		objs = append(objs, u)
	}
	return objs, nil
}

// getPotentiallyValidManifestFile checks whether the given path/FileInfo may be a valid manifest file. Returns a non-nil error if
// there was an error that should not be handled by ignoring the file. Returns non-nil realFileInfo if the file is a
// potential manifest. Returns a non-empty ignoreMessage if there's a message that should be logged about why the file
// was skipped. If realFileInfo is nil and the ignoreMessage is empty, there's no need to log the ignoreMessage; the
// file was skipped for a mundane reason.
//
// The file is still only a "potentially" valid manifest file because it could be invalid JSON or YAML, or it might not
// be a valid Kubernetes resource. This function tests everything possible without actually reading the file.
//
// repoPath must be absolute.
func getPotentiallyValidManifestFile(path string, f os.FileInfo, appPath, repoRoot, include, exclude string, disableExtensionFilter bool) (realFileInfo os.FileInfo, warning string, err error) {
	relPath, err := filepath.Rel(appPath, path)
	if err != nil {
		return nil, "", fmt.Errorf("failed to get relative path of %q: %w", path, err)
	}

	// When disableExtensionFilter is false (the default), only files with a standard manifest
	// extension like yaml/yml/json/jsonnet are considered. When true, the built-in extension check
	// is skipped and the user takes responsibility for filtering via include/exclude.
	if !disableExtensionFilter && !manifestFile.MatchString(f.Name()) {
		return nil, "", nil
	}

	// If the file is a symlink, these will be overridden with the destination file's info.
	relRealPath := relPath
	realFileInfo = f

	if files.IsSymlink(f) {
		realPath, ok, err := files.ResolveInbound(path, repoRoot)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Sprintf("destination of symlink %q is missing", relPath), nil
			}
			return nil, "", fmt.Errorf("failed to evaluate symlink at %q: %w", relPath, err)
		}
		if !ok {
			return nil, "", fmt.Errorf("illegal filepath in symlink at %q", relPath)
		}
		realFileInfo, err = os.Stat(realPath)
		if err != nil {
			if os.IsNotExist(err) {
				// This should have been caught by filepath.EvalSymlinks, but check again since that function's docs
				// don't promise to return this error.
				return nil, fmt.Sprintf("destination of symlink %q is missing at %q", relPath, realPath), nil
			}
			return nil, "", fmt.Errorf("failed to get file info for symlink at %q to %q: %w", relPath, realPath, err)
		}
		relRealPath, err = filepath.Rel(repoRoot, realPath)
		if err != nil {
			return nil, "", fmt.Errorf("failed to get relative path of %q: %w", realPath, err)
		}
	}

	// FileInfo.Size() behavior is platform-specific for non-regular files. Allow only regular files, so we guarantee
	// accurate file sizes.
	if !realFileInfo.Mode().IsRegular() {
		return nil, fmt.Sprintf("ignoring symlink at %q to non-regular file %q", relPath, relRealPath), nil
	}

	if exclude != "" && glob.Match(exclude, relPath) {
		return nil, "", nil
	}

	if include != "" && !glob.Match(include, relPath) {
		return nil, "", nil
	}

	// Read the whole file to check whether it looks like a manifest.
	out, rerr := utfutil.ReadFile(path, utfutil.UTF8)
	if rerr != nil {
		return nil, "", fmt.Errorf("failed to read %q: %w", relPath, rerr)
	}
	// skip file if it contains the skip-rendering marker
	if bytes.Contains(out, []byte(skipFileRenderingMarker)) {
		return nil, "", nil
	}
	return realFileInfo, "", nil
}

type potentiallyValidManifest struct {
	path     string
	fileInfo os.FileInfo
}

// getPotentiallyValidManifests ensures that 1) there are no errors while checking for potential manifest files in the given dir
// and 2) the combined file size of the potentially-valid manifest files does not exceed the limit.
func getPotentiallyValidManifests(logCtx *log.Entry, appPath string, repoRoot string, recurse, disableExtensionFilter bool, include string, exclude string, maxCombinedManifestQuantity resource.Quantity) ([]potentiallyValidManifest, error) {
	// When the built-in extension filter is disabled (disableExtensionFilter is true),
	// include/exclude become the only filters. If both are empty, every file in the
	// directory is read and treated as a candidate manifest, which can trip the
	// combined-size limit or cause false-positive matches. That's a valid choice for
	// repos where every file is a manifest, so we warn rather than fail.
	if disableExtensionFilter && include == "" && exclude == "" {
		logCtx.Warn("disableExtensionFilter is enabled without include or exclude; all files in the directory will be read and considered as manifests")
	}

	maxCombinedManifestFileSize := maxCombinedManifestQuantity.Value()
	currentCombinedManifestFileSize := int64(0)

	var potentiallyValidManifests []potentiallyValidManifest
	err := filepath.Walk(appPath, func(path string, f os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if f.IsDir() {
			if path != appPath && !recurse {
				return filepath.SkipDir
			}
			return nil
		}

		realFileInfo, warning, err := getPotentiallyValidManifestFile(path, f, appPath, repoRoot, include, exclude, disableExtensionFilter)
		if err != nil {
			return fmt.Errorf("invalid manifest file %q: %w", path, err)
		}
		if realFileInfo == nil {
			if warning != "" {
				logCtx.Warnf("skipping manifest file %q: %s", path, warning)
			}
			return nil
		}
		// Don't count jsonnet file size against max. It's jsonnet's responsibility to manage memory usage.
		if !strings.HasSuffix(f.Name(), ".jsonnet") {
			// We use the realFileInfo size (which is guaranteed to be a regular file instead of a symlink or other
			// non-regular file) because .Size() behavior is platform-specific for non-regular files.
			currentCombinedManifestFileSize += realFileInfo.Size()
			if maxCombinedManifestFileSize != 0 && currentCombinedManifestFileSize > maxCombinedManifestFileSize {
				return ErrExceededMaxCombinedManifestFileSize
			}
		}
		potentiallyValidManifests = append(potentiallyValidManifests, potentiallyValidManifest{path: path, fileInfo: f})
		return nil
	})
	if err != nil {
		// Not wrapping, because this error should be wrapped by the caller.
		return nil, err
	}

	return potentiallyValidManifests, nil
}

func makeJsonnetVM(appPath string, repoRoot string, sourceJsonnet v1alpha1.ApplicationSourceJsonnet, env *v1alpha1.Env) (*jsonnet.VM, error) {
	vm := jsonnet.MakeVM()
	for i, j := range sourceJsonnet.TLAs {
		sourceJsonnet.TLAs[i].Value = env.Envsubst(j.Value)
	}
	for i, j := range sourceJsonnet.ExtVars {
		sourceJsonnet.ExtVars[i].Value = env.Envsubst(j.Value)
	}
	for _, arg := range sourceJsonnet.TLAs {
		if arg.Code {
			vm.TLACode(arg.Name, arg.Value)
		} else {
			vm.TLAVar(arg.Name, arg.Value)
		}
	}
	for _, extVar := range sourceJsonnet.ExtVars {
		if extVar.Code {
			vm.ExtCode(extVar.Name, extVar.Value)
		} else {
			vm.ExtVar(extVar.Name, extVar.Value)
		}
	}

	// Jsonnet Imports relative to the repository path
	jpaths := []string{appPath}
	for _, p := range sourceJsonnet.Libs {
		// the jsonnet library path is relative to the repository root, not application path
		jpath, err := pathutil.ResolveFileOrDirectoryPath(repoRoot, repoRoot, p)
		if err != nil {
			return nil, err
		}
		jpaths = append(jpaths, string(jpath))
	}

	vm.Importer(&confinedImporter{
		FileImporter: &jsonnet.FileImporter{JPaths: jpaths},
		repoRoot:     repoRoot,
	})

	return vm, nil
}

// confinedImporter wraps a jsonnet.FileImporter and rejects any import whose
// resolved path (after symlink resolution) falls outside repoRoot, or that
// isn't a regular file, preventing import/importstr from reading files
// outside the checked-out repository (e.g. absolute paths like
// /proc/self/environ, or relative traversal).
//
// The candidate path is located and validated with stat calls only, before
// FileImporter.Import is ever invoked: FileImporter reads the full file
// unconditionally via os.ReadFile, so validating after that call would let
// an import of a non-terminating virtual file (e.g. /dev/zero) exhaust
// repo-server memory before the rejection ever runs.
type confinedImporter struct {
	*jsonnet.FileImporter
	repoRoot string
}

func (i *confinedImporter) Import(importedFrom, importedPath string) (jsonnet.Contents, string, error) {
	dir, _ := filepath.Split(importedFrom)
	foundAt, err := i.locate(dir, importedPath)
	if err != nil {
		return jsonnet.Contents{}, "", err
	}
	if err := i.validate(foundAt, importedPath); err != nil {
		return jsonnet.Contents{}, "", err
	}
	return i.FileImporter.Import(importedFrom, importedPath)
}

// locate mirrors the candidate search order of go-jsonnet's own
// FileImporter.Import/tryPath (importedFrom's directory, then JPaths in
// reverse order), but only stats each candidate instead of reading it.
func (i *confinedImporter) locate(dir, importedPath string) (string, error) {
	if filepath.IsAbs(importedPath) {
		if _, err := os.Lstat(importedPath); err != nil {
			if os.IsNotExist(err) {
				return "", fmt.Errorf("couldn't open import %q: no match locally or in the Jsonnet library paths", importedPath)
			}
			return "", err
		}
		return importedPath, nil
	}

	bases := make([]string, 0, len(i.JPaths)+1)
	bases = append(bases, dir)
	for _, jpath := range slices.Backward(i.JPaths) {
		bases = append(bases, jpath)
	}
	for _, base := range bases {
		absPath := filepath.Join(base, importedPath)
		if _, err := os.Lstat(absPath); err == nil {
			return absPath, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
	return "", fmt.Errorf("couldn't open import %q: no match locally or in the Jsonnet library paths", importedPath)
}

func (i *confinedImporter) validate(foundAt, importedPath string) error {
	resolved, ok, err := files.ResolveInbound(foundAt, i.repoRoot)
	if err != nil {
		return fmt.Errorf("failed to resolve jsonnet import %q: %w", importedPath, err)
	}
	if !ok {
		return fmt.Errorf("jsonnet import %q resolves outside repository root", importedPath)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return fmt.Errorf("failed to stat jsonnet import %q: %w", importedPath, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("jsonnet import %q is not a regular file", importedPath)
	}
	return nil
}

func getPluginEnvs(env *v1alpha1.Env, q *apiclient.ManifestRequest) ([]string, error) {
	kubeVersion, err := parseKubeVersion(q.KubeVersion)
	if err != nil {
		return nil, fmt.Errorf("could not parse kubernetes version %s: %w", q.KubeVersion, err)
	}
	envVars := env.Environ()
	envVars = append(envVars, "KUBE_VERSION="+kubeVersion)
	envVars = append(envVars, "KUBE_API_VERSIONS="+strings.Join(q.ApiVersions, ","))

	return getPluginParamEnvs(envVars, q.ApplicationSource.Plugin)
}

// getPluginParamEnvs gets environment variables for plugin parameter announcement generation.
func getPluginParamEnvs(envVars []string, plugin *v1alpha1.ApplicationSourcePlugin) ([]string, error) {
	env := envVars

	parsedEnv := make(v1alpha1.Env, len(env))
	for i, v := range env {
		parsedVar, err := v1alpha1.NewEnvEntry(v)
		if err != nil {
			return nil, errors.New("failed to parse env vars")
		}
		parsedEnv[i] = parsedVar
	}

	if plugin != nil {
		pluginEnv := plugin.Env
		for _, entry := range pluginEnv {
			newValue := parsedEnv.Envsubst(entry.Value)
			env = append(env, fmt.Sprintf("ARGOCD_ENV_%s=%s", entry.Name, newValue))
		}
		paramEnv, err := plugin.Parameters.Environ()
		if err != nil {
			return nil, fmt.Errorf("failed to generate env vars from parameters: %w", err)
		}
		env = append(env, paramEnv...)
	}

	return env, nil
}

func runConfigManagementPluginSidecars(ctx context.Context, appPath, repoPath, pluginName string, envVars *v1alpha1.Env, q *apiclient.ManifestRequest, creds git.Creds, tarDoneCh chan<- bool, tarExcludedGlobs []string, useManifestGeneratePaths bool) ([]*unstructured.Unstructured, error) {
	ctx, span := tracer.Start(ctx, "repository.runConfigManagementPluginSidecars")
	defer span.End()

	// compute variables.
	env, err := getPluginEnvs(envVars, q)
	if err != nil {
		return nil, err
	}

	// detect config management plugin server
	conn, cmpClient, err := discovery.DetectConfigManagementPlugin(ctx, appPath, repoPath, pluginName, env, tarExcludedGlobs)
	if err != nil {
		return nil, err
	}
	defer utilio.Close(conn)

	rootPath := repoPath
	if useManifestGeneratePaths {
		// Transmit the files under the common root path for all paths related to the manifest generate paths annotation.
		rootPath = getApplicationRootPath(q, appPath, repoPath)
		log.Debugf("common root path calculated for application %s: %s", q.AppName, rootPath)
	}

	pluginConfigResponse, err := cmpClient.CheckPluginConfiguration(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, fmt.Errorf("error calling cmp-server checkPluginConfiguration: %w", err)
	}

	if pluginConfigResponse.ProvideGitCreds {
		if creds != nil {
			closer, environ, err := creds.Environ()
			if err != nil {
				return nil, fmt.Errorf("failed to retrieve git creds environment variables: %w", err)
			}
			defer func() { _ = closer.Close() }()
			env = append(env, environ...)
		}
	}

	// generate manifests using commands provided in plugin config file in detected cmp-server sidecar
	cmpManifests, err := generateManifestsCMP(ctx, appPath, rootPath, env, cmpClient, tarDoneCh, tarExcludedGlobs)
	if err != nil {
		return nil, fmt.Errorf("error generating manifests in cmp: %w", err)
	}
	var manifests []*unstructured.Unstructured
	for _, manifestString := range cmpManifests.Manifests {
		manifestObjs, err := kube.SplitYAML([]byte(manifestString))
		if err != nil {
			sanitizedManifestString := manifestString
			if len(manifestString) > 1000 {
				sanitizedManifestString = sanitizedManifestString[:1000]
			}
			log.Debugf("Failed to convert generated manifests. Beginning of generated manifests: %q", sanitizedManifestString)
			return nil, fmt.Errorf("failed to convert CMP manifests to unstructured objects: %s", err.Error())
		}
		manifests = append(manifests, manifestObjs...)
	}
	return manifests, nil
}

// generateManifestsCMP will send the appPath files to the cmp-server over a gRPC stream.
// The cmp-server will generate the manifests. Returns a response object with the generated
// manifests.
func generateManifestsCMP(ctx context.Context, appPath, rootPath string, env []string, cmpClient pluginclient.ConfigManagementPluginServiceClient, tarDoneCh chan<- bool, tarExcludedGlobs []string) (*pluginclient.ManifestResponse, error) {
	ctx, span := tracer.Start(ctx, "repository.generateManifestsCMP")
	defer span.End()

	generateManifestStream, err := cmpClient.GenerateManifest(ctx, grpc_retry.Disable())
	if err != nil {
		return nil, fmt.Errorf("error getting generateManifestStream: %w", err)
	}
	opts := []cmp.SenderOption{
		cmp.WithTarDoneChan(tarDoneCh),
	}

	// Use the request context (ctx) rather than stream.Context() to avoid prematurely sending into a stream whose
	// context may have been canceled by the gRPC internals or server-side handling.
	err = cmp.SendRepoStream(ctx, appPath, rootPath, generateManifestStream, env, tarExcludedGlobs, opts...)
	if err != nil {
		return nil, fmt.Errorf("error sending file to cmp-server: %w", err)
	}

	return generateManifestStream.CloseAndRecv()
}

func (s *Service) GetAppDetails(ctx context.Context, q *apiclient.RepoServerAppDetailsQuery) (*apiclient.RepoAppDetailsResponse, error) {
	res := &apiclient.RepoAppDetailsResponse{}
	// The request's source, before the operation applies its .argocd-source.yaml overrides to q.Source.
	source := q.Source.DeepCopy()

	cacheFn := s.createGetAppDetailsCacheHandler(res, q)
	operation := func(repoRoot, commitSHA, revision string, ctxSrc operationContextSrc, refSourceCommitSHAs cache.ResolvedRevisions) error {
		opContext, err := ctxSrc()
		if err != nil {
			return err
		}

		env := newEnvRepoQuery(q, revision)

		appSourceType, err := GetAppSourceType(ctx, q.Source, opContext.appPath, repoRoot, q.AppName, q.EnabledSourceTypes, s.initConstants.CMPTarExcludedGlobs, env.Environ())
		if err != nil {
			return err
		}

		res.Type = string(appSourceType)

		switch appSourceType {
		case v1alpha1.ApplicationSourceTypeHelm:
			if err := s.populateHelmAppDetails(ctx, res, opContext.appPath, repoRoot, commitSHA, revision, q, s.gitRepoPaths, refSourceCommitSHAs, opContext.lockedRefSources); err != nil {
				return err
			}
		case v1alpha1.ApplicationSourceTypeKustomize:
			if err := populateKustomizeAppDetails(res, q, repoRoot, opContext.appPath, commitSHA, s.gitCredsStore); err != nil {
				return err
			}
		case v1alpha1.ApplicationSourceTypePlugin:
			if err := populatePluginAppDetails(ctx, res, opContext.appPath, repoRoot, q, s.initConstants.CMPTarExcludedGlobs); err != nil {
				return fmt.Errorf("failed to populate plugin app details: %w", err)
			}
		}
		// Key the entry by the resolved ref revisions (as the manifest cache does) so that moving a
		// referenced tag or changing a ref revision cannot return stale parameters from the cache.
		_ = s.cache.SetAppDetails(revision, q.Source, q.RefSources, res, v1alpha1.TrackingMethod(q.TrackingMethod), refSourceCommitSHAs, q.Repo.SparsePaths)
		return nil
	}

	settings := operationSettings{allowConcurrent: q.Source.AllowsConcurrentProcessing(), noCache: q.NoCache, noRevisionCache: q.NoCache || q.NoRevisionCache, appDetails: true}
	err := s.runRepoOperation(ctx, q.Source.TargetRevision, q.Repo, q.Source, nil, cacheFn, operation, settings, len(q.RefSources) > 0, q.RefSources)
	if notLocked, ok := errors.AsType[*refSourcesNotLockedError](err); ok {
		// The source's parameter overrides (.argocd-source.yaml), which are only known once it is checked out,
		// reference sources that the source does not. Locking them while holding the source's lock could deadlock, so
		// the operation released its locks and runs again with them locked too. This is done on every cache miss for
		// such a source, including every NoCache request.
		q.Source = source.DeepCopy()
		*res = apiclient.RepoAppDetailsResponse{}
		settings.lockValueFiles = notLocked.valueFiles
		err = s.runRepoOperation(ctx, q.Source.TargetRevision, q.Repo, q.Source, nil, cacheFn, operation, settings, len(q.RefSources) > 0, q.RefSources)
		if _, ok := errors.AsType[*refSourcesNotLockedError](err); ok {
			// The source moved between the two runs, to a revision whose overrides reference yet other sources.
			err = fmt.Errorf("the source's parameter overrides changed while its details were loaded, try again: %w", err)
		}
	}

	return res, toUserInputStatusError(err)
}

// toUserInputStatusError maps errors that are caused by invalid user input to a
// gRPC InvalidArgument status, so they are not reported as codes.Unknown (which
// implies a server fault and pollutes error-rate SLOs). Errors that already
// carry a non-Unknown gRPC status code are returned unchanged.
func toUserInputStatusError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok && status.Code(err) != codes.Unknown {
		return err
	}
	if errors.Is(err, apppathutil.ErrAppPathDoesNotExist) || errors.Is(err, git.ErrRevisionNotFound) {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return err
}

func (s *Service) createGetAppDetailsCacheHandler(res *apiclient.RepoAppDetailsResponse, q *apiclient.RepoServerAppDetailsQuery) func(revision string, refSourceCommitSHAs cache.ResolvedRevisions, _ bool) (bool, error) {
	return func(revision string, refSourceCommitSHAs cache.ResolvedRevisions, _ bool) (bool, error) {
		err := s.cache.GetAppDetails(revision, q.Source, q.RefSources, res, v1alpha1.TrackingMethod(q.TrackingMethod), refSourceCommitSHAs, q.Repo.SparsePaths)
		if err == nil {
			log.Infof("app details cache hit: %s/%s", revision, q.Source.Path)
			return true, nil
		}

		if !errors.Is(err, cache.ErrCacheMiss) {
			log.Warnf("app details cache error %s: %v", revision, q.Source)
		} else {
			log.Infof("app details cache miss: %s/%s", revision, q.Source)
		}
		return false, nil
	}
}

// refSourcesNotLockedError is returned by GetAppDetails' operation when the value files it reads, with the
// source's .argocd-source.yaml overrides applied, reference git sources that were not locked with the source.
type refSourcesNotLockedError struct {
	// repos are the referenced repositories that were not locked.
	repos []string
	// valueFiles are the value files to lock the referenced sources of.
	valueFiles []string
}

func (e *refSourcesNotLockedError) Error() string {
	return fmt.Sprintf("referenced sources %s were not locked together with the source repository", strings.Join(e.repos, ", "))
}

// populateHelmAppDetails fills in the Helm details of an app. lockedRefSources are the referenced git sources already
// checked out and locked by the caller (see operationContext). GetAppDetails locks every referenced source that is
// read here, so resolving one that is not in lockedRefSources fails (see resolveGitRefSource).
func (s *Service) populateHelmAppDetails(ctx context.Context, res *apiclient.RepoAppDetailsResponse, appPath, repoRoot, commitSHA, revision string, q *apiclient.RepoServerAppDetailsQuery, gitRepoPaths utilio.TempPaths, refSourceCommitSHAs cache.ResolvedRevisions, lockedRefSources map[string]lockedRefSource) error {
	var selectedValueFiles []string
	var availableValueFiles []string

	if q.Source.Helm != nil {
		selectedValueFiles = q.Source.Helm.ValueFiles
	}

	err := filepath.Walk(appPath, walkHelmValueFilesInPath(appPath, &availableValueFiles))
	if err != nil {
		return err
	}

	res.Helm = &apiclient.HelmAppSpec{ValueFiles: availableValueFiles}
	var version string
	var passCredentials bool
	if q.Source.Helm != nil {
		if q.Source.Helm.Version != "" {
			version = q.Source.Helm.Version
		}
		passCredentials = q.Source.Helm.PassCredentials
	}
	helmRepos, err := getHelmRepos(appPath, q.Repos, nil)
	if err != nil {
		return err
	}
	h, err := helm.NewHelmApp(appPath, helmRepos, false, version, q.Repo.Proxy, q.Repo.NoProxy, passCredentials, q.Repo.Insecure)
	if err != nil {
		return err
	}
	defer h.Dispose()

	// OCI $ref sources are extracted into a directory scoped to this request. The service-wide
	// s.ociPaths cannot be reused: it is keyed by repo URL + digest for the OCI client's own cache,
	// whereas value file resolution looks the extracted path up by normalized repo URL.
	ociRefPaths := utilio.NewRandomizedTempPaths(os.TempDir())

	if len(q.RefSources) > 0 {
		repoRefs := map[string]repoRef{}
		var mainRepoURL string
		if q.Repo.Type == "git" {
			mainRepoURL = q.Repo.Repo
		}
		sourceRevision := textutils.FirstNonEmpty(q.Source.TargetRevision, revision)
		refNames := []string{}
		for refName := range getReferencedSources(selectedValueFiles, q.RefSources) {
			refNames = append(refNames, refName)
		}
		sort.Strings(refNames)
		if lockedRefSources != nil {
			var notLocked []string
			seen := map[string]bool{}
			for _, refName := range refNames {
				refSource := q.RefSources[refName]
				if refSource.Repo.IsOCI() || refSource.Repo.Type != "git" {
					continue
				}
				normalizedRepoURL := refSource.Repo.NormalizeRepoURL()
				if _, ok := lockedRefSources[normalizedRepoURL]; !ok && !seen[normalizedRepoURL] {
					seen[normalizedRepoURL] = true
					notLocked = append(notLocked, refSource.Repo.Repo)
				}
			}
			if len(notLocked) > 0 {
				// Value files of unknown refs are ignored here, so they must not fail locking either.
				var valueFiles []string
				for _, valueFile := range selectedValueFiles {
					refVar, _, _ := strings.Cut(valueFile, "/")
					if _, ok := q.RefSources[refVar]; ok || !strings.HasPrefix(valueFile, "$") {
						valueFiles = append(valueFiles, valueFile)
					}
				}
				return &refSourcesNotLockedError{repos: notLocked, valueFiles: valueFiles}
			}
		}
		for _, refName := range refNames {
			refSource := q.RefSources[refName]
			if !refSource.Repo.IsOCI() && refSource.Repo.Type != "git" {
				continue
			}
			normalizedRepoURL := refSource.Repo.NormalizeRepoURL()
			closer, err := s.resolveRefSource(ctx, refSourceResolveRequest{
				refSourceMapping:         refSource,
				normalizedRepoURL:        normalizedRepoURL,
				refVar:                   refName,
				noCache:                  q.NoCache,
				noRevisionCache:          q.NoRevisionCache,
				appRepoURL:               mainRepoURL,
				appRevision:              revision,
				commitSHA:                commitSHA,
				sameRepoAndRevisionAsApp: isSameRepoAndRevision(mainRepoURL, sourceRevision, refSource),
				ociRefPaths:              ociRefPaths,
				resolvedRevision:         refSourceCommitSHAs[normalizedRepoURL],
				lockedRefSources:         lockedRefSources,
			}, repoRefs)
			if err != nil {
				return err
			}
			defer utilio.Close(closer)
		}
	}
	if resolvedValuesPath, _, err := pathutil.ResolveValueFilePathOrUrl(appPath, repoRoot, "values.yaml", []string{}); err == nil {
		if err := loadFileIntoIfExists(resolvedValuesPath, &res.Helm.Values); err != nil {
			return err
		}
	} else {
		log.Warnf("Values file %s is not allowed: %v", filepath.Join(appPath, "values.yaml"), err)
	}
	ignoreMissingValueFiles := false
	if q.Source.Helm != nil {
		ignoreMissingValueFiles = q.Source.Helm.IgnoreMissingValueFiles
	}
	resolver := &valueFileResolver{
		appPath:                  appPath,
		repoRoot:                 repoRoot,
		env:                      &v1alpha1.Env{},
		allowedValueFilesSchemas: q.GetValuesFileSchemes(),
		refSources:               q.RefSources,
		gitRepoPaths:             gitRepoPaths,
		ociPaths:                 ociRefPaths,
		ignoreMissingValueFiles:  ignoreMissingValueFiles,
	}
	resolvedSelectedValueFiles, err := resolver.ResolveValueFiles(selectedValueFiles)
	if err != nil {
		return redactPathsInError(fmt.Errorf("failed to resolve value files: %w", err), "", gitRepoPaths, ociRefPaths)
	}
	params, err := h.GetParameters(resolvedSelectedValueFiles, appPath, repoRoot)
	if err != nil {
		return redactPathsInError(err, "", gitRepoPaths, ociRefPaths)
	}
	for k, v := range params {
		res.Helm.Parameters = append(res.Helm.Parameters, &v1alpha1.HelmParameter{
			Name:  k,
			Value: v,
		})
	}
	for _, v := range fileParameters(q) {
		res.Helm.FileParameters = append(res.Helm.FileParameters, &v1alpha1.HelmFileParameter{
			Name: v.Name,
			Path: v.Path, // filepath.Join(appPath, v.Path),
		})
	}
	return nil
}

func loadFileIntoIfExists(path pathutil.ResolvedFilePath, destination *string) error {
	stringPath := string(path)
	info, err := os.Stat(stringPath)

	if err == nil && !info.IsDir() {
		bytes, err := os.ReadFile(stringPath)
		if err != nil {
			return fmt.Errorf("error reading file from %s: %w", stringPath, err)
		}
		*destination = string(bytes)
	}

	return nil
}

func walkHelmValueFilesInPath(root string, valueFiles *[]string) filepath.WalkFunc {
	return func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return fmt.Errorf("error reading helm values file from %s: %w", path, err)
		}

		filename := info.Name()
		fileNameExt := strings.ToLower(filepath.Ext(path))
		if strings.Contains(filename, "values") && (fileNameExt == ".yaml" || fileNameExt == ".yml") {
			relPath, err := filepath.Rel(root, path)
			if err != nil {
				return fmt.Errorf("error traversing path from %s to %s: %w", root, path, err)
			}
			*valueFiles = append(*valueFiles, relPath)
		}

		return nil
	}
}

func populateKustomizeAppDetails(res *apiclient.RepoAppDetailsResponse, q *apiclient.RepoServerAppDetailsQuery, repoRoot string, appPath string, reversion string, credsStore git.CredsStore) error {
	res.Kustomize = &apiclient.KustomizeAppSpec{}
	kustomizeBinary, err := settings.GetKustomizeBinaryPath(q.KustomizeOptions, *q.Source)
	if err != nil {
		return fmt.Errorf("failed to get kustomize binary path: %w", err)
	}
	k := kustomize.NewKustomizeApp(repoRoot, appPath, q.Repo.GetGitCreds(credsStore), q.Repo.Repo, kustomizeBinary, q.Repo.Proxy, q.Repo.NoProxy)
	fakeManifestRequest := apiclient.ManifestRequest{
		AppName:           q.AppName,
		Namespace:         "", // FIXME: omit it for now
		Repo:              q.Repo,
		ApplicationSource: q.Source,
	}
	env := newEnv(&fakeManifestRequest, reversion)
	_, images, _, err := k.Build(q.Source.Kustomize, q.KustomizeOptions, env, nil)
	if err != nil {
		return err
	}
	res.Kustomize.Images = images
	return nil
}

func populatePluginAppDetails(ctx context.Context, res *apiclient.RepoAppDetailsResponse, appPath string, repoPath string, q *apiclient.RepoServerAppDetailsQuery, tarExcludedGlobs []string) error {
	res.Plugin = &apiclient.PluginAppSpec{}

	envVars := []string{
		"ARGOCD_APP_NAME=" + q.AppName,
		"ARGOCD_APP_SOURCE_REPO_URL=" + q.Repo.Repo,
		"ARGOCD_APP_SOURCE_PATH=" + q.Source.Path,
		"ARGOCD_APP_SOURCE_TARGET_REVISION=" + q.Source.TargetRevision,
	}

	env, err := getPluginParamEnvs(envVars, q.Source.Plugin)
	if err != nil {
		return fmt.Errorf("failed to get env vars for plugin: %w", err)
	}

	pluginName := ""
	if q.Source != nil && q.Source.Plugin != nil {
		pluginName = q.Source.Plugin.Name
	}
	// detect config management plugin server (sidecar)
	conn, cmpClient, err := discovery.DetectConfigManagementPlugin(ctx, appPath, repoPath, pluginName, env, tarExcludedGlobs)
	if err != nil {
		return fmt.Errorf("failed to detect CMP for app: %w", err)
	}
	defer utilio.Close(conn)

	parametersAnnouncementStream, err := cmpClient.GetParametersAnnouncement(ctx, grpc_retry.Disable())
	if err != nil {
		return fmt.Errorf("error getting parametersAnnouncementStream: %w", err)
	}

	err = cmp.SendRepoStream(ctx, appPath, repoPath, parametersAnnouncementStream, env, tarExcludedGlobs)
	if err != nil {
		return fmt.Errorf("error sending file to cmp-server: %w", err)
	}

	announcement, err := parametersAnnouncementStream.CloseAndRecv()
	if err != nil {
		return fmt.Errorf("failed to get parameter announcement: %w", err)
	}

	res.Plugin = &apiclient.PluginAppSpec{
		ParametersAnnouncement: announcement.ParameterAnnouncements,
	}
	return nil
}

func (s *Service) GetRevisionMetadata(ctx context.Context, q *apiclient.RepoServerRevisionMetadataRequest) (*v1alpha1.RevisionMetadata, error) {
	if !git.IsCommitSHA(q.Revision) && !git.IsTruncatedCommitSHA(q.Revision) {
		return nil, fmt.Errorf("revision %s must be resolved", q.Revision)
	}

	metadata, err := s.cache.GetRevisionMetadata(q.Repo.Repo, q.Revision)
	if err == nil {
		// The SourceIntegrity criteria could have changed since this was cached - it could have been added, removed, or changed.
		// If present in request or the cached version, treat this as a cache miss.
		sourceIntegrity := (q.SourceIntegrity != nil && q.SourceIntegrity.Git != nil) || metadata.SourceIntegrityResult != nil
		// TODO: Remove deprecated https://github.com/argoproj/argo-cd/issues/27695
		signatureChecking := q.CheckSignature || metadata.SignatureInfo != "" // nolint:staticcheck
		if !sourceIntegrity && !signatureChecking {
			log.Infof("revision metadata cache hit: %s/%s", q.Repo.Repo, q.Revision)
			return metadata, nil
		}
		log.Infof("revision metadata cache hit, but need to regenerate due to source integrity checks: %s/%s", q.Repo.Repo, q.Revision)
	} else {
		if !errors.Is(err, cache.ErrCacheMiss) {
			log.Warnf("revision metadata cache error %s/%s: %v", q.Repo.Repo, q.Revision, err)
		} else {
			log.Infof("revision metadata cache miss: %s/%s", q.Repo.Repo, q.Revision)
		}
	}

	gitClient, _, err := s.newClientResolveRevision(q.Repo, q.Revision)
	if err != nil {
		return nil, err
	}

	s.metricsServer.IncPendingRepoRequest(q.Repo.Repo)
	defer s.metricsServer.DecPendingRepoRequest(q.Repo.Repo)

	closer, err := s.repoLock.Lock(gitClient.Root(), q.Revision, true, func(clean bool) (goio.Closer, error) {
		return s.checkoutRevision(ctx, gitClient, q.Revision, s.initConstants.SubmoduleEnabled, q.Repo.Depth, q.Repo.SparsePaths, clean)
	})
	if err != nil {
		return nil, fmt.Errorf("error acquiring repo lock: %w", err)
	}

	defer utilio.Close(closer)

	sourceIntegrityResult, legacySignatureInfo, err := sourceintegrity.VerifyGit(ctx, q.SourceIntegrity, gitClient, q.Revision)
	if err != nil {
		return nil, err
	}

	m, err := gitClient.RevisionMetadata(ctx, q.Revision)
	if err != nil {
		return nil, err
	}

	relatedRevisions := make([]v1alpha1.RevisionReference, len(m.References))
	for i := range m.References {
		if m.References[i].Commit == nil {
			continue
		}

		relatedRevisions[i] = v1alpha1.RevisionReference{
			Commit: &v1alpha1.CommitMetadata{
				Author:  m.References[i].Commit.Author.String(),
				Date:    m.References[i].Commit.Date,
				Subject: m.References[i].Commit.Subject,
				Body:    m.References[i].Commit.Body,
				SHA:     m.References[i].Commit.SHA,
				RepoURL: m.References[i].Commit.RepoURL,
			},
		}
	}
	metadata = &v1alpha1.RevisionMetadata{
		Author:                m.Author,
		Date:                  &metav1.Time{Time: m.Date},
		Tags:                  m.Tags,
		Message:               m.Message,
		References:            relatedRevisions,
		SourceIntegrityResult: sourceIntegrityResult,
		// TODO: Remove deprecated https://github.com/argoproj/argo-cd/issues/27695
		SignatureInfo: legacySignatureInfo, // nolint:staticcheck
	}
	_ = s.cache.SetRevisionMetadata(q.Repo.Repo, q.Revision, metadata)
	return metadata, nil
}

func (s *Service) GetOCIMetadata(ctx context.Context, q *apiclient.RepoServerRevisionChartDetailsRequest) (*v1alpha1.OCIMetadata, error) {
	metadata, err := s.cache.GetOCIMetadata(q.Repo.Repo, q.Revision)
	if err == nil {
		log.Infof("oci metadata cache hit: %s/%s", q.Repo.Repo, q.Revision)
		return metadata, nil
	}
	if errors.Is(err, cache.ErrCacheMiss) {
		log.Infof("oci metadata cache miss: %s/%s", q.Repo.Repo, q.Revision)
	} else {
		log.Warnf("oci metadata cache error %s/%s: %v", q.Repo.Repo, q.Revision, err)
	}

	client, err := s.newOCIClient(q.Repo.Repo, q.Repo.GetOCICreds(), q.Repo.Proxy, q.Repo.NoProxy, s.initConstants.OCIMediaTypes, s.ociClientStandardOpts()...)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize oci client: %w", err)
	}

	manifest, err := client.DigestMetadata(ctx, q.Revision)
	if err != nil {
		s.metricsServer.IncOCIDigestMetadataCounter(q.Repo.Repo, q.Revision)
		return nil, fmt.Errorf("failed to extract digest metadata for revision %q: %w", q.Revision, err)
	}

	a := manifest.Annotations
	metadata = &v1alpha1.OCIMetadata{
		CreatedAt: a["org.opencontainers.image.created"],
		Authors:   a["org.opencontainers.image.authors"],
		// TODO: add this field at a later stage
		// ImageURL:    a["org.opencontainers.image.url"],
		DocsURL:     a["org.opencontainers.image.documentation"],
		SourceURL:   a["org.opencontainers.image.source"],
		Version:     a["org.opencontainers.image.version"],
		Description: a["org.opencontainers.image.description"],
	}
	_ = s.cache.SetOCIMetadata(q.Repo.Repo, q.Revision, metadata)
	return metadata, nil
}

// GetRevisionChartDetails returns the helm chart details of a given version
func (s *Service) GetRevisionChartDetails(ctx context.Context, q *apiclient.RepoServerRevisionChartDetailsRequest) (*v1alpha1.ChartDetails, error) {
	details, err := s.cache.GetRevisionChartDetails(q.Repo.Repo, q.Name, q.Revision)
	if err == nil {
		log.Infof("revision chart details cache hit: %s/%s/%s", q.Repo.Repo, q.Name, q.Revision)
		return details, nil
	}
	if errors.Is(err, cache.ErrCacheMiss) {
		log.Infof("revision metadata cache miss: %s/%s/%s", q.Repo.Repo, q.Name, q.Revision)
	} else {
		log.Warnf("revision metadata cache error %s/%s/%s: %v", q.Repo.Repo, q.Name, q.Revision, err)
	}
	helmClient, revision, err := s.newHelmClientResolveRevision(ctx, q.Repo, q.Revision, q.Name, true)
	if err != nil {
		return nil, fmt.Errorf("helm client error: %w", err)
	}
	chartPath, closer, err := helmClient.ExtractChart(ctx, q.Name, revision, false, s.initConstants.HelmManifestMaxExtractedSize, s.initConstants.DisableHelmManifestMaxExtractedSize)
	if err != nil {
		return nil, fmt.Errorf("error extracting chart: %w", err)
	}
	defer utilio.Close(closer)
	helmCmd, err := helm.NewCmdWithVersion(chartPath, q.Repo.EnableOCI, q.Repo.Proxy, q.Repo.NoProxy)
	if err != nil {
		return nil, fmt.Errorf("error creating helm cmd: %w", err)
	}
	defer helmCmd.Close()
	helmDetails, err := helmCmd.InspectChart()
	if err != nil {
		return nil, fmt.Errorf("error inspecting chart: %w", err)
	}
	details, err = getChartDetails(helmDetails)
	if err != nil {
		return nil, fmt.Errorf("error getting chart details: %w", err)
	}
	_ = s.cache.SetRevisionChartDetails(q.Repo.Repo, q.Name, q.Revision, details)
	return details, nil
}

func fileParameters(q *apiclient.RepoServerAppDetailsQuery) []v1alpha1.HelmFileParameter {
	if q.Source.Helm == nil {
		return nil
	}
	return q.Source.Helm.FileParameters
}

// repoPathKey builds the cache key used to look up repository checkout paths.
// The key encodes both the normalized URL and (when sparse paths are configured) a
// hash of those paths so that each sparse-path permutation gets its own checkout.
func repoPathKey(repo v1alpha1.Repository) string {
	var pathsSHA string
	if len(repo.SparsePaths) > 0 {
		pathsSHA = git.ComputePathHash(repo.SparsePaths)
	}
	return git.NormalizeGitURL(repo.Repo) + "|" + pathsSHA
}

func (s *Service) newClient(repo *v1alpha1.Repository, opts ...git.ClientOpts) (git.Client, error) {
	repoPath, err := s.gitRepoPaths.GetPath(repoPathKey(*repo))
	if err != nil {
		return nil, err
	}
	opts = append(opts,
		git.WithEventHandlers(metrics.NewGitClientEventHandlers(s.metricsServer)),
		git.WithBuiltinGitConfig(s.initConstants.EnableBuiltinGitConfig),
		git.WithOptimizedLsRemote(s.initConstants.GitLsRemoteOptimizedEnabled))
	return s.newGitClient(repo.Repo, repoPath, repo.GetGitCreds(s.gitCredsStore), repo.IsInsecure(), repo.EnableLFS, repo.Proxy, repo.NoProxy, opts...)
}

// newClientResolveRevision is a helper to perform the common task of instantiating a git client
// and resolving a revision to a commit SHA
func (s *Service) newClientResolveRevision(repo *v1alpha1.Repository, revision string, opts ...git.ClientOpts) (git.Client, string, error) {
	gitClient, err := s.newClient(repo, opts...)
	if err != nil {
		return nil, "", err
	}
	commitSHA, err := gitClient.LsRemote(revision)
	if err != nil {
		s.metricsServer.IncGitLsRemoteFail(repo.Repo, revision)
		return nil, "", err
	}
	return gitClient, commitSHA, nil
}

func (s *Service) newOCIClientResolveRevision(ctx context.Context, repo *v1alpha1.Repository, revision string, noRevisionCache bool) (oci.Client, string, error) {
	ociClient, err := s.newOCIClient(repo.Repo, repo.GetOCICreds(), repo.Proxy, repo.NoProxy, s.initConstants.OCIMediaTypes, s.ociClientStandardOpts()...)
	if err != nil {
		return nil, "", fmt.Errorf("failed to initialize oci client: %w", err)
	}

	digest, err := ociClient.ResolveRevision(ctx, revision, noRevisionCache)
	if err != nil {
		return nil, "", fmt.Errorf("failed to resolve revision %q: %w", revision, err)
	}

	return ociClient, digest, nil
}

func (s *Service) newHelmClientResolveRevision(ctx context.Context, repo *v1alpha1.Repository, revision string, chart string, noRevisionCache bool, extraOpts ...helm.ClientOpts) (helm.Client, string, error) {
	enableOCI := repo.EnableOCI || helm.IsHelmOciRepo(repo.Repo)
	opts := append([]helm.ClientOpts{helm.WithIndexCache(s.cache), helm.WithChartPaths(s.chartPaths)}, extraOpts...)
	if repo.InsecureOCIForceHttp {
		opts = append(opts, helm.WithPlainHTTP())
	}
	helmClient := s.newHelmClient(repo.Repo, repo.GetHelmCreds(), enableOCI, repo.Proxy, repo.NoProxy, opts...)

	// Note: This check runs the risk of returning a version which is not found in the helm registry.
	if versions.IsVersion(revision) {
		return helmClient, revision, nil
	}

	var tags []string
	if enableOCI {
		var err error
		tags, err = helmClient.GetTags(ctx, chart, noRevisionCache)
		if err != nil {
			return nil, "", fmt.Errorf("unable to get tags: %w", err)
		}
	} else {
		index, err := helmClient.GetIndex(ctx, noRevisionCache, s.initConstants.HelmRegistryMaxIndexSize)
		if err != nil {
			return nil, "", err
		}
		entries, err := index.GetEntries(chart)
		if err != nil {
			return nil, "", err
		}
		tags = entries.Tags()
	}

	maxV, err := versions.MaxVersion(revision, tags, "")
	if err != nil {
		return nil, "", fmt.Errorf("invalid revision: %w", err)
	}

	return helmClient, maxV, nil
}

// directoryPermissionInitializer ensures the directory has read/write/execute permissions and returns
// a function that can be used to remove all permissions.
func directoryPermissionInitializer(rootPath string) goio.Closer {
	if _, err := os.Stat(rootPath); err == nil {
		if err := os.Chmod(rootPath, 0o700); err != nil {
			log.Warnf("Failed to restore read/write/execute permissions on %s: %v", rootPath, err)
		} else {
			log.Debugf("Successfully restored read/write/execute permissions on %s", rootPath)
		}
	}

	return utilio.NewCloser(func() error {
		if err := os.Chmod(rootPath, 0o000); err != nil {
			log.Warnf("Failed to remove permissions on %s: %v", rootPath, err)
		} else {
			log.Debugf("Successfully removed permissions on %s", rootPath)
		}
		return nil
	})
}

// checkoutRevision is a convenience function to initialize a repo, fetch, and checkout a revision
// Returns the 40 character commit SHA after the checkout has been performed
func (s *Service) checkoutRevision(ctx context.Context, gitClient git.Client, revision string, submoduleEnabled bool, depth int64, paths []string, clean bool) (_ goio.Closer, retErr error) {
	ctx, span := tracer.Start(ctx, "reposerver.checkoutRevision")
	span.SetAttributes(attribute.String("argocd.revision", revision))
	defer func() { traceutil.EndSpan(span, retErr) }()
	closer := s.gitRepoInitializer(gitClient.Root())
	err := checkoutRevision(ctx, gitClient, revision, submoduleEnabled, depth, paths, clean)
	if err != nil {
		s.metricsServer.IncGitFetchFail(gitClient.RepoURL(), revision)
	}
	return closer, err
}

// fetch is a convenience function to fetch revisions
// We assumed that the caller has already initialized the git repo, i.e. gitClient.Init() has been called
func (s *Service) fetch(ctx context.Context, gitClient git.Client, targetRevisions []string, depth int64, usePartialClone bool) error {
	err := fetch(ctx, gitClient, targetRevisions, depth, usePartialClone)
	if err != nil {
		for _, revision := range targetRevisions {
			s.metricsServer.IncGitFetchFail(gitClient.RepoURL(), revision)
		}
	}
	return err
}

func (s *Service) fetchSyncedRevision(ctx context.Context, gitClient git.Client, revision string, depth int64, usePartialClone bool) error {
	syncedRevisionFetchLock.Lock(gitClient.Root())
	defer syncedRevisionFetchLock.Unlock(gitClient.Root())
	return s.fetch(ctx, gitClient, []string{revision}, depth, usePartialClone)
}

func fetch(ctx context.Context, gitClient git.Client, targetRevisions []string, depth int64, usePartialClone bool) error {
	revisionPresent := true
	for _, revision := range targetRevisions {
		revisionPresent = gitClient.IsRevisionPresent(ctx, revision)
		if !revisionPresent {
			break
		}
	}
	// Fetching can be skipped if the revision is already present locally.
	if revisionPresent {
		return nil
	}
	if depth > 0 {
		for _, revision := range targetRevisions {
			if !gitClient.IsRevisionPresent(ctx, revision) {
				if err := gitClient.Fetch(ctx, revision, depth, usePartialClone); err != nil {
					return status.Errorf(codes.Internal, "Failed to fetch revision %s: %v", revision, err)
				}
			}
		}
		return nil
	}
	// Like checkoutRevision: a default-refspec partial fetch pulls every branch's commits and trees,
	// so try the explicit revisions first and fall back only if the server refuses them.
	if usePartialClone {
		var err error
		for _, revision := range targetRevisions {
			if !gitClient.IsRevisionPresent(ctx, revision) {
				if err = gitClient.Fetch(ctx, revision, 0, true); err != nil {
					break
				}
				// A ref name only lands in FETCH_HEAD.
				if !gitClient.IsRevisionPresent(ctx, revision) {
					err = fmt.Errorf("revision %s not present after explicit fetch", revision)
					break
				}
			}
		}
		if err == nil {
			return nil
		}
		log.Infof("Explicit partial fetch failed, falling back to default refspec: %v", err)
	}
	// Fetching with no revision first. Fetching with an explicit version can cause repo bloat. https://github.com/argoproj/argo-cd/issues/8845
	err := gitClient.Fetch(ctx, "", 0, usePartialClone)
	if err != nil {
		return err
	}
	for _, revision := range targetRevisions {
		if !gitClient.IsRevisionPresent(ctx, revision) {
			// When fetching with no revision, only refs/heads/* and refs/remotes/origin/* are fetched. If the
			// revision is not present after the default fetch, try explicitly fetching it.
			log.Infof("Revision %s not found after default fetch, fetching explicitly. Ref might not have been in the default refspec.", revision)

			if err := gitClient.Fetch(ctx, revision, 0, usePartialClone); err != nil {
				return status.Errorf(codes.Internal, "Failed to fetch revision %s: %v", revision, err)
			}
		}
	}
	return nil
}

func checkoutRevision(ctx context.Context, gitClient git.Client, revision string, submoduleEnabled bool, depth int64, sparsePaths []string, cleanState bool) error {
	err := gitClient.Init()
	if err != nil {
		return status.Errorf(codes.Internal, "Failed to initialize git repo: %v", err)
	}

	if depth == 0 {
		err = gitClient.EnsureNotShallow(ctx)
		if err != nil {
			return status.Errorf(codes.Internal, "Failed to ensure repo is not shallow: %v", err)
		}
	}

	revisionPresent := gitClient.IsRevisionPresent(ctx, revision)

	log.WithFields(map[string]any{
		"skipFetch":        revisionPresent,
		"sparseCheckout":   len(sparsePaths) > 0,
		"sparsePathsCount": len(sparsePaths),
	}).Debugf("Checking out revision %v", revision)

	// Reconcile sparse-checkout state on every invocation, in both directions, not
	// just when revisionPresent==false: a re-used workdir (e.g. after an Init()
	// recovery hash mismatch between user-supplied and git-normalized paths) may
	// carry stale sparse state, and a non-sparse checkout would then silently
	// generate manifests from the leftover truncated tree.
	useSparse := len(sparsePaths) > 0
	if useSparse {
		// Fail rather than fall back to a full fetch of what is presumably a large
		// mono-repo, which is what the user configured sparse paths to avoid.
		// Only invalid paths are the user's error; git failures (e.g. index.lock) are internal.
		if _, err := git.NormalizeSparsePaths(sparsePaths); err != nil {
			return status.Errorf(codes.InvalidArgument, "Failed to configure sparse checkout: %v", err)
		}
		if err := gitClient.ConfigureSparseCheckout(sparsePaths); err != nil {
			return status.Errorf(codes.Internal, "Failed to configure sparse checkout: %v", err)
		}
	} else if err := gitClient.DisableSparseCheckout(); err != nil {
		// Failing open here would silently generate manifests from a truncated tree,
		// which with auto-sync + prune deletes live resources.
		return status.Errorf(codes.Internal, "Failed to disable stale sparse-checkout state: %v", err)
	}

	// Fetching can be skipped if the revision is already present locally.
	if !revisionPresent {
		switch {
		case useSparse:
			// Use partial clone (--filter=blob:none) for minimal network transfer.
			// When depth > 0, both flags are combined for maximum bandwidth savings
			// (no blobs + limited history).
			log.Infof("Using partial clone with %d sparse paths for revision %s", len(sparsePaths), revision)
			if revision != "" {
				err = gitClient.Fetch(ctx, revision, depth, true)
				if err != nil {
					// Some git servers reject fetches for unadvertised objects
					// (uploadpack.allowReachableSHA1InWant disabled), so an explicit
					// fetch of a resolved SHA can fail where a default-refspec fetch
					// succeeds — the same reason the non-sparse path fetches "" by
					// default (see #8845). Fall back rather than failing permanently.
					log.Infof("Failed to fetch revision %s explicitly, falling back to default refspec fetch: %v", revision, err)
					err = gitClient.Fetch(ctx, "", depth, true)
				}
			} else {
				err = gitClient.Fetch(ctx, "", depth, true)
			}
		case depth > 0:
			err = gitClient.Fetch(ctx, revision, depth, false)
		default:
			// Fetching with no revision first. Fetching with an explicit version can cause repo bloat. https://github.com/argoproj/argo-cd/issues/8845
			err = gitClient.Fetch(ctx, "", depth, false)
		}

		if err != nil {
			return status.Errorf(codes.Internal, "Failed to fetch default: %v", err)
		}
	}

	// For partial clone repos, pre-fetch blobs for sparse paths in a single batch request
	// before checkout. Without this, git checkout lazy-fetches blobs individually which is
	// extremely slow (100+ seconds for directories with many files).
	if useSparse {
		if prefetchErr := gitClient.FetchSparseBlobs(revision, sparsePaths); prefetchErr != nil {
			log.Warnf("Sparse blob pre-fetch failed (checkout will still work via lazy fetch): %v", prefetchErr)
		}
	}

	_, err = gitClient.Checkout(ctx, revision, submoduleEnabled, cleanState)
	if err != nil {
		// When fetching with no revision, only refs/heads/* and refs/remotes/origin/* are fetched. If checkout fails
		// for the given revision, try explicitly fetching it.
		log.Infof("Failed to checkout revision %s: %v", revision, err)
		log.Infof("Fallback to fetching specific revision %s. ref might not have been in the default refspec fetched.", revision)

		if useSparse {
			err = gitClient.Fetch(ctx, revision, depth, true)
		} else {
			err = gitClient.Fetch(ctx, revision, depth, false)
		}
		if err != nil {
			return status.Errorf(codes.Internal, "Failed to checkout revision %s: %v", revision, err)
		}
		if useSparse {
			// The fetched commit may only be reachable through FETCH_HEAD.
			if prefetchErr := gitClient.FetchSparseBlobs("FETCH_HEAD", sparsePaths); prefetchErr != nil {
				log.Warnf("Sparse blob pre-fetch failed (checkout will still work via lazy fetch): %v", prefetchErr)
			}
		}

		_, err = gitClient.Checkout(ctx, "FETCH_HEAD", submoduleEnabled, cleanState)
		if err != nil {
			return status.Errorf(codes.Internal, "Failed to checkout FETCH_HEAD: %v", err)
		}
	}

	return err
}

func (s *Service) GetHelmCharts(ctx context.Context, q *apiclient.HelmChartsRequest) (*apiclient.HelmChartsResponse, error) {
	index, err := s.newHelmClient(q.Repo.Repo, q.Repo.GetHelmCreds(), q.Repo.EnableOCI, q.Repo.Proxy, q.Repo.NoProxy, helm.WithIndexCache(s.cache), helm.WithChartPaths(s.chartPaths)).GetIndex(ctx, true, s.initConstants.HelmRegistryMaxIndexSize)
	if err != nil {
		return nil, err
	}
	res := apiclient.HelmChartsResponse{}
	for chartName, entries := range index.Entries {
		res.Items = append(res.Items, &apiclient.HelmChart{
			Name:     chartName,
			Versions: entries.Tags(),
		})
	}
	return &res, nil
}

func (s *Service) TestRepository(ctx context.Context, q *apiclient.TestRepositoryRequest) (*apiclient.TestRepositoryResponse, error) {
	repo := q.Repo
	// per Type doc, "git" should be assumed if empty or absent
	if repo.Type == "" {
		repo.Type = "git"
	}
	checks := map[string]func() error{
		"git": func() error {
			return git.TestRepo(repo.Repo, repo.GetGitCreds(s.gitCredsStore), repo.IsInsecure(), repo.IsLFSEnabled(), repo.Proxy, repo.NoProxy)
		},
		"oci": func() error {
			client, err := oci.NewClient(repo.Repo, repo.GetOCICreds(), repo.Proxy, repo.NoProxy,
				s.initConstants.OCIMediaTypes, oci.WithEventHandlers(metrics.NewOCIClientEventHandlers(s.metricsServer)))
			if err != nil {
				return err
			}
			_, err = client.TestRepo(ctx)
			return err
		},
		"helm": func() error {
			if repo.EnableOCI {
				if !helm.IsHelmOciRepo(repo.Repo) {
					return errors.New("OCI Helm repository URL should include hostname and port only")
				}
				clientOpts := []helm.ClientOpts{}
				if repo.InsecureOCIForceHttp {
					clientOpts = append(clientOpts, helm.WithPlainHTTP())
				}
				_, err := helm.NewClient(repo.Repo, repo.GetHelmCreds(), repo.EnableOCI, repo.Proxy, repo.NoProxy, clientOpts...).TestHelmOCI(ctx)
				return err
			}
			_, err := helm.NewClient(repo.Repo, repo.GetHelmCreds(), repo.EnableOCI, repo.Proxy, repo.NoProxy).GetIndex(ctx, false, s.initConstants.HelmRegistryMaxIndexSize)
			return err
		},
	}
	apiResp := &apiclient.TestRepositoryResponse{VerifiedRepository: false}
	check, ok := checks[repo.Type]
	if !ok {
		return apiResp, fmt.Errorf("unsupported repository type %q", repo.Type)
	}
	err := check()
	if err != nil {
		return apiResp, fmt.Errorf("error testing repository connectivity: %w", err)
	}
	return apiResp, nil
}

// ResolveRevision resolves the revision/ambiguousRevision specified in the ResolveRevisionRequest request into a concrete revision.
func (s *Service) ResolveRevision(ctx context.Context, q *apiclient.ResolveRevisionRequest) (*apiclient.ResolveRevisionResponse, error) {
	repo := q.Repo
	app := q.App
	ambiguousRevision := q.AmbiguousRevision
	source := app.Spec.GetSourcePtrByIndex(int(q.SourceIndex))

	if source.IsOCI() {
		_, revision, err := s.newOCIClientResolveRevision(ctx, repo, ambiguousRevision, true)
		if err != nil {
			return &apiclient.ResolveRevisionResponse{Revision: "", AmbiguousRevision: ""}, err
		}
		return &apiclient.ResolveRevisionResponse{
			Revision:          revision,
			AmbiguousRevision: fmt.Sprintf("%v (%v)", ambiguousRevision, revision),
		}, nil
	}

	if source.IsHelm() {
		_, revision, err := s.newHelmClientResolveRevision(ctx, repo, ambiguousRevision, source.Chart, true)
		if err != nil {
			return &apiclient.ResolveRevisionResponse{Revision: "", AmbiguousRevision: ""}, err
		}
		return &apiclient.ResolveRevisionResponse{
			Revision:          revision,
			AmbiguousRevision: fmt.Sprintf("%v (%v)", ambiguousRevision, revision),
		}, nil
	}
	_, revision, err := s.newClientResolveRevision(repo, ambiguousRevision, git.WithCache(s.cache, !q.NoRevisionCache), git.WithTagPrefix(source.TagPrefix))
	if err != nil {
		return &apiclient.ResolveRevisionResponse{Revision: "", AmbiguousRevision: ""}, err
	}
	return &apiclient.ResolveRevisionResponse{
		Revision:          revision,
		AmbiguousRevision: fmt.Sprintf("%s (%s)", ambiguousRevision, revision),
	}, nil
}

func (s *Service) GetGitFiles(ctx context.Context, request *apiclient.GitFilesRequest) (*apiclient.GitFilesResponse, error) {
	repo := request.GetRepo()
	revision := request.GetRevision()
	gitPath := request.GetPath()
	noRevisionCache := request.GetNoRevisionCache()
	enableNewGitFileGlobbing := request.GetNewGitFileGlobbingEnabled()
	if gitPath == "" {
		gitPath = "."
	}

	if repo == nil {
		return nil, status.Error(codes.InvalidArgument, "must pass a valid repo")
	}

	gitClient, revision, err := s.newClientResolveRevision(repo, revision, git.WithCache(s.cache, !noRevisionCache))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to resolve git revision %s: %v", revision, err)
	}

	var pathsSHA string
	if len(repo.SparsePaths) > 0 {
		pathsSHA = git.ComputePathHash(repo.SparsePaths)
	}

	// check the cache and return the results if present
	if cachedFiles, err := s.cache.GetGitFiles(repo.Repo, revision, pathsSHA, gitPath); err == nil {
		log.Debugf("cache hit for repo: %s revision: %s pattern: %s", repo.Repo, revision, gitPath)
		return &apiclient.GitFilesResponse{
			Map: cachedFiles,
		}, nil
	}

	s.metricsServer.IncPendingRepoRequest(repo.Repo)
	defer s.metricsServer.DecPendingRepoRequest(repo.Repo)

	// cache miss, generate the results
	closer, err := s.repoLock.Lock(gitClient.Root(), revision, true, func(clean bool) (goio.Closer, error) {
		return s.checkoutRevision(ctx, gitClient, revision, request.GetSubmoduleEnabled(), repo.Depth, repo.SparsePaths, clean)
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to checkout git repo %s with revision %s pattern %s: %v", repo.Repo, revision, gitPath, err)
	}
	defer utilio.Close(closer)

	sourceIntegrityResult, _, err := sourceintegrity.VerifyGit(ctx, request.SourceIntegrity, gitClient, revision)
	if err != nil {
		return nil, err
	}
	if err := sourceIntegrityResult.AsError(); err != nil {
		return nil, err
	}

	if sourceIntegrityResult != nil {
		if err := sourceintegrity.CommitSignatureError(ctx, request.VerifyCommit, gitClient, revision, repo); err != nil { // nolint:staticcheck
			return nil, err
		}
	}

	gitFiles, err := gitClient.LsFiles(ctx, gitPath, enableNewGitFileGlobbing)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to list files. repo %s with revision %s pattern %s: %v", repo.Repo, revision, gitPath, err)
	}
	log.Debugf("listed %d git files from %s under %s", len(gitFiles), repo.Repo, gitPath)

	res := make(map[string][]byte)
	for _, filePath := range gitFiles {
		fileContents, err := os.ReadFile(filepath.Join(gitClient.Root(), filePath))
		if err != nil {
			return nil, status.Errorf(codes.Internal, "unable to read files. repo %s with revision %s pattern %s: %v", repo.Repo, revision, gitPath, err)
		}
		res[filePath] = fileContents
	}

	err = s.cache.SetGitFiles(repo.Repo, revision, pathsSHA, gitPath, res)
	if err != nil {
		log.Warnf("error caching git files for repo %s with revision %s pattern %s: %v", repo.Repo, revision, gitPath, err)
	}

	return &apiclient.GitFilesResponse{
		Map: res,
	}, nil
}

func (s *Service) GetGitDirectories(ctx context.Context, request *apiclient.GitDirectoriesRequest) (*apiclient.GitDirectoriesResponse, error) {
	repo := request.GetRepo()
	revision := request.GetRevision()
	noRevisionCache := request.GetNoRevisionCache()
	if repo == nil {
		return nil, status.Error(codes.InvalidArgument, "must pass a valid repo")
	}

	gitClient, revision, err := s.newClientResolveRevision(repo, revision, git.WithCache(s.cache, !noRevisionCache))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to resolve git revision %s: %v", revision, err)
	}

	var pathsSHA string
	if len(repo.SparsePaths) > 0 {
		pathsSHA = git.ComputePathHash(repo.SparsePaths)
	}

	// check the cache and return the results if present
	if cachedPaths, err := s.cache.GetGitDirectories(repo.Repo, revision, pathsSHA); err == nil {
		log.Debugf("cache hit for repo: %s revision: %s", repo.Repo, revision)
		return &apiclient.GitDirectoriesResponse{
			Paths: cachedPaths,
		}, nil
	}

	s.metricsServer.IncPendingRepoRequest(repo.Repo)
	defer s.metricsServer.DecPendingRepoRequest(repo.Repo)

	// cache miss, generate the results
	closer, err := s.repoLock.Lock(gitClient.Root(), revision, true, func(clean bool) (goio.Closer, error) {
		return s.checkoutRevision(ctx, gitClient, revision, request.GetSubmoduleEnabled(), repo.Depth, repo.SparsePaths, clean)
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to checkout git repo %s with revision %s: %v", repo.Repo, revision, err)
	}
	defer utilio.Close(closer)

	sourceIntegrityResult, _, err := sourceintegrity.VerifyGit(ctx, request.SourceIntegrity, gitClient, revision)
	if err != nil {
		return nil, err
	}
	if err := sourceIntegrityResult.AsError(); err != nil {
		return nil, err
	}

	if sourceIntegrityResult != nil {
		if err := sourceintegrity.CommitSignatureError(ctx, request.VerifyCommit, gitClient, revision, repo); err != nil { // nolint:staticcheck
			return nil, err
		}
	}

	paths, err := walkDirectoryTree(gitClient.Root(), s.initConstants.IncludeHiddenDirectories)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to walk directory tree: %v", err)
	}

	log.Debugf("found %d git paths from %s", len(paths), repo.Repo)
	err = s.cache.SetGitDirectories(repo.Repo, revision, pathsSHA, paths)
	if err != nil {
		log.Warnf("error caching git directories for repo %s with revision %s: %v", repo.Repo, revision, err)
	}

	return &apiclient.GitDirectoriesResponse{
		Paths: paths,
	}, nil
}

func (s *Service) gitSourceHasChanges(ctx context.Context, repo *v1alpha1.Repository, revision, syncedRevision string, refreshPaths []string, gitClientOpts git.ClientOpts) (string, string, bool, error) {
	if repo == nil {
		return revision, syncedRevision, true, status.Error(codes.InvalidArgument, "must pass a valid repo")
	}

	if len(refreshPaths) == 0 {
		// Always refresh if path is not specified
		return revision, syncedRevision, true, nil
	}

	gitClient, revision, err := s.newClientResolveRevision(repo, revision, gitClientOpts)
	if err != nil {
		return revision, syncedRevision, true, status.Errorf(codes.Internal, "unable to resolve git revision %s: %v", revision, err)
	}

	resolved, err := gitClient.LsRemote(syncedRevision)
	if err != nil {
		s.metricsServer.IncGitLsRemoteFail(repo.Repo, syncedRevision)
		return revision, resolved, true, status.Errorf(codes.Internal, "unable to resolve git revision %s: %v", syncedRevision, err)
	}
	syncedRevision = resolved

	// No need to compare if it is the same revision
	if revision == syncedRevision {
		return revision, syncedRevision, false, nil
	}

	files, err := s.cache.GetGitFilesChanges(repo.Repo, revision, syncedRevision)
	if err != nil {
		var compareErr error
		files, compareErr, err = s.gitFilesChanges(ctx, gitClient, repo, revision, syncedRevision)
		if err != nil {
			return revision, syncedRevision, true, err
		}
		if compareErr != nil {
			// Not cached: an empty file list would read as "no changes" on the next lookup.
			log.Warnf("%v, treating source as changed", compareErr)
			return revision, syncedRevision, true, nil
		}
	}

	if err := s.cache.SetGitFilesChanges(repo.Repo, revision, syncedRevision, files); err != nil {
		log.Warnf("Failed to store git files changes for `%s` repo in `%s...%s` with: %v", repo.Repo, revision, syncedRevision, err)
	}

	changed := false
	if len(files) != 0 {
		changed = apppathutil.AppFilesHaveChanged(refreshPaths, files)
	}

	return revision, syncedRevision, changed, nil
}

func (s *Service) gitFilesChanges(ctx context.Context, gitClient git.Client, repo *v1alpha1.Repository, revision, syncedRevision string) (files []string, compareErr error, err error) {
	s.metricsServer.IncPendingRepoRequest(repo.Repo)
	defer s.metricsServer.DecPendingRepoRequest(repo.Repo)

	closer, err := s.repoLock.Lock(gitClient.Root(), revision, true, func(clean bool) (goio.Closer, error) {
		return s.checkoutRevision(ctx, gitClient, revision, false, repo.Depth, repo.SparsePaths, clean)
	})
	if err != nil {
		return nil, nil, status.Errorf(codes.Internal, "unable to checkout git repo %s with revision %s: %v", repo.Repo, revision, err)
	}
	defer utilio.Close(closer)

	// Concurrent holders of the shared lock above may all miss syncedRevision; parallel shallow
	// fetches into one repo fail on .git/shallow.lock. Later holders find it present and skip.
	// Checked before locking so callers don't queue when it is already present.
	if !gitClient.IsRevisionPresent(ctx, syncedRevision) {
		err = s.fetchSyncedRevision(ctx, gitClient, syncedRevision, repo.Depth, len(repo.SparsePaths) > 0)
		if err != nil {
			return nil, fmt.Errorf("unable to fetch synced revision %s of repo %s: %w", syncedRevision, repo.Repo, err), nil
		}
	}

	files, err = gitClient.ChangedFiles(ctx, syncedRevision, revision)
	if err != nil {
		return nil, fmt.Errorf("unable to get changed files for repo %s from %s to %s: %w", repo.Repo, syncedRevision, revision, err), nil
	}
	return files, nil, nil
}

// HasPathChanges reports whether any file under the requested paths differs between two commits. Unlike the path
// check that decides whether to regenerate manifests, it fails when the commits cannot be compared, so a caller that
// waits for a change keeps waiting instead of treating the paths as changed.
func (s *Service) HasPathChanges(ctx context.Context, q *apiclient.HasPathChangesRequest) (*apiclient.HasPathChangesResponse, error) {
	repo := q.GetRepo()
	if repo == nil {
		return nil, status.Error(codes.InvalidArgument, "must pass a valid repo")
	}
	if !git.IsCommitSHA(q.SinceRevision) || !git.IsCommitSHA(q.Revision) {
		return nil, status.Errorf(codes.InvalidArgument, "revisions must be commit SHAs, got %q and %q", q.SinceRevision, q.Revision)
	}
	if len(q.Paths) == 0 {
		return nil, status.Error(codes.InvalidArgument, "must pass at least one path")
	}
	if q.SinceRevision == q.Revision {
		return &apiclient.HasPathChangesResponse{}, nil
	}

	files, err := s.cache.GetGitFilesChanges(repo.Repo, q.Revision, q.SinceRevision)
	if err != nil {
		gitClient, err := s.newClient(repo)
		if err != nil {
			return nil, err
		}
		var compareErr error
		files, compareErr, err = s.gitFilesChanges(ctx, gitClient, repo, q.Revision, q.SinceRevision)
		if err != nil {
			return nil, err
		}
		if compareErr != nil {
			return nil, status.Error(codes.Internal, compareErr.Error())
		}
		if err := s.cache.SetGitFilesChanges(repo.Repo, q.Revision, q.SinceRevision, files); err != nil {
			log.Warnf("Failed to store git files changes for `%s` repo in `%s...%s` with: %v", repo.Repo, q.Revision, q.SinceRevision, err)
		}
	}

	return &apiclient.HasPathChangesResponse{Changed: len(files) > 0 && apppathutil.AppFilesHaveChanged(q.Paths, files)}, nil
}

// FindCommitWithTrailer returns the newest commit that is reachable from the requested revision but not from
// sinceRevision and carries the requested commit message trailer. The response carries an empty revision when no
// commit in that range has the trailer.
func (s *Service) FindCommitWithTrailer(ctx context.Context, q *apiclient.FindCommitWithTrailerRequest) (*apiclient.FindCommitWithTrailerResponse, error) {
	repo := q.GetRepo()
	if repo == nil {
		return nil, status.Error(codes.InvalidArgument, "must pass a valid repo")
	}
	if !git.IsCommitSHA(q.SinceRevision) || !git.IsCommitSHA(q.Revision) {
		return nil, status.Errorf(codes.InvalidArgument, "revisions %q and %q must be resolved", q.SinceRevision, q.Revision)
	}

	commit, err := s.cache.GetCommitWithTrailer(repo.Repo, q.SinceRevision, q.Revision, q.Key, q.Value)
	if err == nil {
		return &apiclient.FindCommitWithTrailerResponse{Revision: commit}, nil
	}
	if !errors.Is(err, cache.ErrCacheMiss) {
		log.Warnf("commit trailer cache error %s %s..%s: %v", repo.Repo, q.SinceRevision, q.Revision, err)
	}

	gitClient, err := s.newClient(repo)
	if err != nil {
		return nil, err
	}

	s.metricsServer.IncPendingRepoRequest(repo.Repo)
	defer s.metricsServer.DecPendingRepoRequest(repo.Repo)

	closer, err := s.repoLock.Lock(gitClient.Root(), q.Revision, true, func(clean bool) (goio.Closer, error) {
		return s.checkoutRevision(ctx, gitClient, q.Revision, false, repo.Depth, repo.SparsePaths, clean)
	})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to checkout git repo %s with revision %s: %v", repo.Repo, q.Revision, err)
	}
	defer utilio.Close(closer)

	if !gitClient.IsRevisionPresent(ctx, q.SinceRevision) {
		err = s.fetchSyncedRevision(ctx, gitClient, q.SinceRevision, repo.Depth, len(repo.SparsePaths) > 0)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "unable to fetch revision %s of repo %s: %v", q.SinceRevision, repo.Repo, err)
		}
	}

	commit, err = gitClient.FindCommitWithTrailer(ctx, q.SinceRevision, q.Revision, q.Key, q.Value)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to search commits of repo %s: %v", repo.Repo, err)
	}
	if commit != "" {
		if err := s.cache.SetCommitWithTrailer(repo.Repo, q.SinceRevision, q.Revision, q.Key, q.Value, commit); err != nil {
			log.Warnf("Failed to store the commit trailer search of repo %s for %s..%s: %v", repo.Repo, q.SinceRevision, q.Revision, err)
		}
	}
	return &apiclient.FindCommitWithTrailerResponse{Revision: commit}, nil
}

// UpdateRevisionForPaths compares git revisions for single and multi-source applications
// and determines whether files in the specified paths have changed.
//
// For single-source applications, only the main git repository revision is compared.
// For multi-source applications, all related ref sources are compared (multiple git repositories
// referenced via `ref` in Helm value files).
//
// If no changes are detected, but revisions have advanced, the already cached manifest is copied
// from the old revision key to the new one, avoiding unnecessary regeneration.
//
// Example: cache contains manifest "x" under revision "a1a1a1". If the revision moves to "b2b2b2"
// and no relevant files have changed, "x" will be stored again under the new revision key.
func (s *Service) UpdateRevisionForPaths(ctx context.Context, request *apiclient.UpdateRevisionForPathsRequest) (*apiclient.UpdateRevisionForPathsResponse, error) {
	logCtx := log.WithFields(log.Fields{"application": request.AppName, "appNamespace": request.Namespace})

	// Store resolved revisions for cache update
	newRepoRefs := make(map[string]string, 0)
	oldRepoRefs := make(map[string]string, 0)
	rRevision := request.Revision
	sRevision := request.SyncedRevision
	revisionsAreDifferent := false
	repo := request.GetRepo()
	refreshPaths := request.GetPaths()

	if repo == nil {
		return nil, status.Error(codes.InvalidArgument, "must pass a valid repo")
	}
	// Remember whether the type was set by the caller before normalizing: Normalize
	// infers oci from an oci:// URL and otherwise defaults the type to git, so after the
	// call an empty type is indistinguishable from an explicit git type.
	typeWasUnset := repo.Type == ""
	// Normalize the repository in the request to ensure all fields are correctly set
	repo = repo.Normalize()

	// Determine whether the main source is a git source. A type that Normalize defaulted
	// to git must not be trusted on its own: an untyped Helm chart source would then have
	// its revision resolved against the chart repository URL as if it were a git repo and
	// fail with "repository not found" (issue #28890). In that case fall back to the
	// application source type.
	isGitSource := repo.Type == "git"
	if isGitSource && typeWasUnset && request.ApplicationSource != nil &&
		(request.ApplicationSource.IsHelm() || request.ApplicationSource.IsOCI()) {
		isGitSource = false
	}

	if len(refreshPaths) == 0 {
		// Always refresh if path is not specified
		return &apiclient.UpdateRevisionForPathsResponse{Changes: true}, nil
	}

	if !isGitSource && len(request.RefSources) == 0 {
		return &apiclient.UpdateRevisionForPathsResponse{}, nil
	}

	gitClientOpts := git.WithCache(s.cache, !request.NoRevisionCache)

	if isGitSource {
		if request.SyncedRevision != request.Revision {
			resolvedRevision, syncedRevision, sourceHasChanges, err := s.gitSourceHasChanges(ctx, request.Repo, request.Revision, request.SyncedRevision, refreshPaths, gitClientOpts)
			if err != nil {
				return nil, err
			}
			rRevision = resolvedRevision
			sRevision = syncedRevision

			if resolvedRevision != syncedRevision {
				revisionsAreDifferent = true
			}

			if sourceHasChanges {
				logCtx.Debugf("changes found for application %s in repo %s from revision %s to revision %s", request.AppName, request.Repo.Repo, syncedRevision, resolvedRevision)
				return &apiclient.UpdateRevisionForPathsResponse{
					Revision: rRevision,
					Changes:  true,
				}, nil
			}
		}
	}

	// Only SyncedRefSources that refer to a specific source should be compared
	refsToCompare := v1alpha1.RefTargetRevisionMapping{}

	refCandidates := make([]string, 0)
	if request.HasMultipleSources && request.ApplicationSource.Helm != nil {
		refFileParams := make([]string, 0)
		for _, fileParam := range request.ApplicationSource.Helm.FileParameters {
			refFileParams = append(refFileParams, fileParam.Path)
		}
		refCandidates = append(request.ApplicationSource.Helm.ValueFiles, refFileParams...)
	}

	for _, valueFile := range refCandidates {
		if !strings.HasPrefix(valueFile, "$") {
			continue
		}
		refName, _, _ := strings.Cut(valueFile, "/")
		if _, ok := refsToCompare[refName]; ok {
			continue
		}
		sRefSource, ok := request.SyncedRefSources[refName]
		if !ok {
			return &apiclient.UpdateRevisionForPathsResponse{Changes: true, Revision: rRevision}, fmt.Errorf("source referenced %q, but no source has a 'ref' field defined", refName)
		}
		refsToCompare[refName] = sRefSource
	}

	for refName, sRefSource := range refsToCompare {
		resolvedRevision := sRefSource.TargetRevision
		syncedRevision := sRefSource.TargetRevision
		var sourceHasChanges bool
		var err error

		// SyncedRefSources holds the revision resolved at sync time (an OCI digest for OCI
		// sources); RefSources holds the requested target (typically a tag). When they differ we
		// must re-resolve and compare, branching by source type: an OCI ref must go through the
		// OCI client, not the git resolver, otherwise creating a git client for an oci:// URL
		// fails and breaks reconciliation.
		requestedRevision := request.RefSources[refName].TargetRevision
		if sRefSource.TargetRevision != requestedRevision {
			if sRefSource.Repo.IsOCI() {
				// Unlike git, there is no cheap changed-files diff for an OCI artifact, so any
				// digest difference is conservatively reported as a change to force manifest
				// regeneration.
				_, resolvedRevision, err = s.newOCIClientResolveRevision(ctx, &sRefSource.Repo, requestedRevision, request.NoRevisionCache)
				if err != nil {
					return nil, status.Errorf(codes.Internal, "unable to resolve oci revision %s: %v", requestedRevision, err)
				}
				sourceHasChanges = resolvedRevision != syncedRevision
			} else {
				resolvedRevision, syncedRevision, sourceHasChanges, err = s.gitSourceHasChanges(ctx, &sRefSource.Repo, requestedRevision, sRefSource.TargetRevision, refreshPaths, gitClientOpts)
			}
			if err != nil {
				return nil, err
			}

			if resolvedRevision != syncedRevision {
				revisionsAreDifferent = true
			}

			if sourceHasChanges {
				logCtx.Debugf("changes found for application %s in repo %s from revision %s to revision %s", request.AppName, sRefSource.Repo.Repo, syncedRevision, resolvedRevision)
				return &apiclient.UpdateRevisionForPathsResponse{
					Revision: rRevision,
					Changes:  true,
				}, nil
			}
		}
		// Store resolved revision for cache update. Use NormalizeRepoURL so OCI refs key off the
		// normalized OCI URL, consistent with resolveReferencedSources and runManifestGenAsync.
		normalizedURL := sRefSource.Repo.NormalizeRepoURL()
		newRepoRefs[normalizedURL] = resolvedRevision
		oldRepoRefs[normalizedURL] = syncedRevision
	}

	// this check is necessary to ensure that revisions have changed since the last sync
	if !revisionsAreDifferent {
		return &apiclient.UpdateRevisionForPathsResponse{
			Changes:  false,
			Revision: rRevision,
		}, nil
	}

	// No changes detected, update the cache using resolved revisions
	err := s.updateCachedRevision(logCtx, sRevision, rRevision, request, oldRepoRefs, newRepoRefs)
	if err != nil {
		// Path filtering already established that no relevant files changed. A cache
		// rename failure (miss, Redis unreachable, etc.) must not flip Changes to true,
		// or automated sync will treat the revision advance as an application change
		// and sync unrelated sibling apps in a mono-repo (issue #29430).
		if errors.Is(err, cache.ErrCacheMiss) {
			logCtx.Info("manifest cache miss while moving manifests cache to the new revision")
		} else {
			logCtx.Warnf("error updating cached revision for source %s with revision %s: %v", request.ApplicationSource.RepoURL, rRevision, err)
		}
		return &apiclient.UpdateRevisionForPathsResponse{
			Revision: rRevision,
			Changes:  false,
		}, nil
	}

	return &apiclient.UpdateRevisionForPathsResponse{
		Revision: rRevision,
		Changes:  false,
	}, nil
}

func (s *Service) updateCachedRevision(logCtx *log.Entry, oldRev string, newRev string, request *apiclient.UpdateRevisionForPathsRequest, oldRepoRefs map[string]string, newRepoRefs map[string]string) error {
	oldKey := cache.NewManifestKey(oldRev, request.ApplicationSource, request.GetRefSources(), request.GetNamespace(),
		request.GetTrackingMethod(), request.GetAppLabelKey(), request.GetAppName(), request.GetInstallationID(),
		request.GetSourceIntegrity(), request, oldRepoRefs)
	newKey := cache.NewManifestKey(newRev, request.ApplicationSource, request.GetRefSources(), request.GetNamespace(),
		request.GetTrackingMethod(), request.GetAppLabelKey(), request.GetAppName(), request.GetInstallationID(),
		request.GetSourceIntegrity(), request, newRepoRefs)
	if repo := request.GetRepo(); repo != nil {
		oldKey.SparsePaths = repo.SparsePaths
		newKey.SparsePaths = repo.SparsePaths
	}

	logCtx = logCtx.WithFields(log.Fields{
		"old_cacheKey": oldKey.String(),
		"new_cacheKey": newKey.String(),
	})

	err := s.cache.SetNewRevisionManifests(oldKey, newKey)
	if err != nil {
		if errors.Is(err, cache.ErrCacheMiss) {
			return fmt.Errorf("manifest cache miss during comparison for application %s in repo %s from revision %s: %w", request.AppName, request.GetRepo().Repo, oldRev, cache.ErrCacheMiss)
		}
		return fmt.Errorf("manifest cache move error for %s: %w", request.AppName, err)
	}

	logCtx.Infof("manifest cache moved")
	return nil
}

func (s *Service) GetOciFiles(ctx context.Context, request *apiclient.OciFilesRequest) (*apiclient.OciFilesResponse, error) {
	repo := request.GetRepo()
	revision := request.GetRevision()
	ociPath := request.GetGlob()
	noRevisionCache := request.GetNoRevisionCache()
	if ociPath == "" {
		ociPath = "."
	}

	if repo == nil {
		return nil, status.Error(codes.InvalidArgument, "must pass a valid repo")
	}

	ociClient, digest, err := s.newOCIClientResolveRevision(ctx, repo, revision, noRevisionCache)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to resolve OCI revision %s: %v", revision, err)
	}

	// check the cache and return the results if present
	if cachedFiles, err := s.cache.GetOciFiles(repo.Repo, digest, ociPath); err == nil {
		log.Debugf("cache hit for OCI repo: %s revision: %s pattern: %s", repo.Repo, digest, ociPath)
		return &apiclient.OciFilesResponse{
			Files: cachedFiles,
		}, nil
	}

	s.metricsServer.IncPendingRepoRequest(repo.Repo)
	defer s.metricsServer.DecPendingRepoRequest(repo.Repo)

	// cache miss, extract the OCI artifact
	extractedPath, closer, err := ociClient.Extract(ctx, digest)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to extract OCI artifact %s with revision %s: %v", repo.Repo, digest, err)
	}
	defer utilio.Close(closer)

	globPattern := ociPath
	if globPattern == "." {
		globPattern = "**"
	}
	root, err := os.OpenRoot(extractedPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to open extracted path %s: %v", extractedPath, err)
	}
	defer root.Close()

	matchedFiles, err := doublestar.Glob(root.FS(), globPattern)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to match files. repo %s with revision %s pattern %s: %v", repo.Repo, digest, ociPath, err)
	}

	log.Infof("matched %d OCI files from %s under %s", len(matchedFiles), repo.Repo, ociPath)

	res := make(map[string][]byte)
	for _, filePath := range matchedFiles {
		fileInfo, err := root.Stat(filePath)
		if err != nil {
			if _, ok := errors.AsType[*fs.PathError](err); ok {
				log.WithFields(log.Fields{
					common.SecurityField: common.SecurityHigh,
					"repo":               repo.Repo,
					"digest":             digest,
					"path":               filePath,
				}).Warnf("skipping OCI file that does not resolve within the artifact root: %v", err)
				continue
			}
			return nil, status.Errorf(codes.Internal, "unable to stat file %s: %v", filePath, err)
		}
		if fileInfo.IsDir() {
			continue
		}

		fileContents, err := root.ReadFile(filePath)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "unable to read file. repo %s with revision %s pattern %s: %v", repo.Repo, digest, ociPath, err)
		}

		res[filePath] = fileContents
	}

	err = s.cache.SetOciFiles(repo.Repo, digest, ociPath, res)
	if err != nil {
		log.Warnf("error caching OCI files for repo %s with revision %s pattern %s: %v", repo.Repo, digest, ociPath, err)
	}

	return &apiclient.OciFilesResponse{
		Files: res,
	}, nil
}

// GetOciDirectories returns a set of directory paths for the given OCI artifact
func (s *Service) GetOciDirectories(ctx context.Context, request *apiclient.OciDirectoriesRequest) (*apiclient.OciDirectoriesResponse, error) {
	repo := request.GetRepo()
	revision := request.GetRevision()
	noRevisionCache := request.GetNoRevisionCache()
	if repo == nil {
		return nil, status.Error(codes.InvalidArgument, "must pass a valid repo")
	}

	ociClient, digest, err := s.newOCIClientResolveRevision(ctx, repo, revision, noRevisionCache)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to resolve OCI revision %s: %v", revision, err)
	}

	// check the cache and return the results if present
	if cachedPaths, err := s.cache.GetOciDirectories(repo.Repo, digest); err == nil {
		log.Debugf("cache hit for OCI repo: %s revision: %s", repo.Repo, digest)
		return &apiclient.OciDirectoriesResponse{
			Paths: cachedPaths,
		}, nil
	}

	s.metricsServer.IncPendingRepoRequest(repo.Repo)
	defer s.metricsServer.DecPendingRepoRequest(repo.Repo)

	// cache miss, extract the OCI artifact
	extractedPath, closer, err := ociClient.Extract(ctx, digest)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to extract OCI artifact %s with revision %s: %v", repo.Repo, digest, err)
	}
	defer utilio.Close(closer)

	paths, err := walkDirectoryTree(extractedPath, s.initConstants.IncludeHiddenDirectories)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "unable to walk directory tree: %v", err)
	}

	log.Debugf("found %d OCI paths from %s", len(paths), repo.Repo)
	err = s.cache.SetOciDirectories(repo.Repo, digest, paths)
	if err != nil {
		log.Warnf("error caching OCI directories for repo %s with revision %s: %v", repo.Repo, digest, err)
	}

	return &apiclient.OciDirectoriesResponse{
		Paths: paths,
	}, nil
}

func (s *Service) ociClientStandardOpts() []oci.ClientOpts {
	return []oci.ClientOpts{
		oci.WithIndexCache(s.cache),
		oci.WithImagePaths(s.ociPaths),
		oci.WithManifestMaxExtractedSize(s.initConstants.OCIManifestMaxExtractedSize),
		oci.WithDisableManifestMaxExtractedSize(s.initConstants.DisableOCIManifestMaxExtractedSize),
		oci.WithEventHandlers(metrics.NewOCIClientEventHandlers(s.metricsServer)),
	}
}

func (s *Service) InspectGitSourceIntegrity(ctx context.Context, request *apiclient.InspectGitSourceIntegrityRequest) (*apiclient.InspectGitSourceIntegrityResponse, error) {
	repo := request.GetRepo()
	policy := request.GetPolicy()
	if repo == nil {
		return nil, status.Error(codes.InvalidArgument, "must pass a valid repo")
	}
	if policy == nil || policy.GPG == nil {
		return nil, status.Error(codes.InvalidArgument, "must pass a valid git source integrity policy")
	}
	gitClient, resolvedRevision, err := s.newClientResolveRevision(repo, request.GetRevision(), git.WithTagPrefix(request.GetTagPrefix()))
	if err != nil {
		return nil, err
	}

	revision := request.GetRevision()
	if revision == "" {
		revision = resolvedRevision
	}

	s.metricsServer.IncPendingRepoRequest(repo.Repo)
	defer s.metricsServer.DecPendingRepoRequest(repo.Repo)

	closer, err := s.repoLock.Lock(gitClient.Root(), resolvedRevision, true, func(clean bool) (goio.Closer, error) {
		return s.checkoutRevision(ctx, gitClient, resolvedRevision, s.initConstants.SubmoduleEnabled, repo.Depth, repo.SparsePaths, clean)
	})
	if err != nil {
		return nil, fmt.Errorf("error acquiring repo lock: %w", err)
	}
	defer utilio.Close(closer)

	// passing original revision so we can resolve tags
	signatures, _, err := gitClient.LsSignatures(ctx, revision, policy.GPG.Mode == v1alpha1.SourceIntegrityGitPolicyGPGModeStrict)
	if err != nil {
		return nil, fmt.Errorf("error listing signatures: %w", err)
	}

	commits := make([]*apiclient.GitCommitInfo, 0, len(signatures))

	for _, signature := range signatures {
		verificationResult, valid := sourceintegrity.VerifyGPGSignatureInfo(policy.GPG, signature)

		if valid {
			// only report problematic signatures
			continue
		}

		commits = append(commits, &apiclient.GitCommitInfo{
			Revision:           signature.Revision,
			Author:             signature.AuthorIdentity,
			Date:               signature.Date,
			Subject:            signature.Subject,
			KeyId:              signature.SignatureKeyID,
			VerificationResult: verificationResult,
		})
	}

	return &apiclient.InspectGitSourceIntegrityResponse{
		ResolvedRevision: resolvedRevision,
		Commits:          commits,
	}, nil
}
