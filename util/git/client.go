package git

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/bmatcuk/doublestar/v4"
	"github.com/cenkalti/backoff/v5"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	skeemaknownhosts "github.com/skeema/knownhosts"
	"golang.org/x/crypto/ssh"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilnet "k8s.io/apimachinery/pkg/util/net"

	"github.com/argoproj/argo-cd/v3/common"
	certutil "github.com/argoproj/argo-cd/v3/util/cert"
	"github.com/argoproj/argo-cd/v3/util/env"
	executil "github.com/argoproj/argo-cd/v3/util/exec"
	"github.com/argoproj/argo-cd/v3/util/proxy"
	"github.com/argoproj/argo-cd/v3/util/versions"
)

var (
	ErrInvalidRepoURL   = errors.New("repo URL is invalid")
	ErrNoNoteFound      = errors.New("no note found")
	ErrRevisionNotFound = errors.New("revision not found")
)

// Values returned by CommitSignatureStatus for the GPG signature status code
// (git's %G? placeholder). The full set is documented under PRETTY FORMATS
// in git-log(1); only G and U represent good signatures that callers should
// accept (U = good but unknown trust, expected when the signing key has not
// been ultimately trusted in the local keyring).
const (
	SignatureStatusGood             = "G"
	SignatureStatusGoodUnknownTrust = "U"
)

const headRevision = "HEAD"

// builtinGitConfig configuration contains statements that are needed
// for correct ArgoCD operation. These settings will override any
// user-provided configuration of same options.
var builtinGitConfig = map[string]string{
	"maintenance.autoDetach": "false",
	"gc.autoDetach":          "false",
	// Never treat a directory as a bare repository unless it is named with
	// --git-dir or GIT_DIR, so a work tree whose .git is broken cannot be used
	// as a bare repository with its committed config.
	"safe.bareRepository": "explicit",
}

// BuiltinGitConfigEnv contains builtin git configuration in the
// format acceptable by Git.
var BuiltinGitConfigEnv []string

// CommitMetadata contains metadata about a commit that is related in some way to another commit.
type CommitMetadata struct {
	// Author is the author of the commit.
	// Comes from the Argocd-reference-commit-author trailer.
	Author mail.Address
	// Date is the date of the commit, formatted as by `git show -s --format=%aI`.
	// May be an empty string if the date is unknown.
	// Comes from the Argocd-reference-commit-date trailer.
	Date string
	// Subject is the commit message subject, i.e. `git show -s --format=%s`.
	// Comes from the Argocd-reference-commit-subject trailer.
	Subject string
	// Body is the commit message body, excluding the subject, i.e. `git show -s --format=%b`.
	// Comes from the Argocd-reference-commit-body trailer.
	Body string
	// SHA is the commit hash.
	// Comes from the Argocd-reference-commit-sha trailer.
	SHA string
	// RepoURL is the URL of the repository where the commit is located.
	// Comes from the Argocd-reference-commit-repourl trailer.
	// This value is not validated beyond confirming that it's a URL, and it should not be used to construct UI links
	// unless it is properly validated and/or sanitized first.
	RepoURL string
}

// RevisionReference contains a reference to a some information that is related in some way to another commit. For now,
// it supports only references to a commit. In the future, it may support other types of references.
type RevisionReference struct {
	// Commit contains metadata about the commit that is related in some way to another commit.
	Commit *CommitMetadata
}

type RevisionMetadata struct {
	// Author is the author of the commit. Corresponds to the output of `git log -n 1 --pretty='format:%an <%ae>'`.
	Author string
	// Date is the date of the commit. Corresponds to the output of `git log -n 1 --pretty='format:%ad'`.
	Date time.Time
	Tags []string
	// Message is the commit message.
	Message string
	// References contains metadata about information that is related in some way to this commit. This data comes from
	// git commit trailers starting with "Argocd-reference-". We currently only support a single reference to a commit,
	// but we return an array to allow for future expansion.
	References []RevisionReference
}

// this should match reposerver/repository/repository.proto/RefsList
type Refs struct {
	Branches []string
	Tags     []string
	// heads and remotes are also refs, but are not needed at this time.
}

type gitRefCache interface {
	SetGitReferences(repo string, references []*plumbing.Reference) error
	GetGitReferences(repo string, references *[]*plumbing.Reference) (string, error)
	GetOrLockGitReferences(repo string, lockId string, references *[]*plumbing.Reference) (string, error)
	UnlockGitReferences(repo string, lockId string) error
}

// Client is a generic git client interface.
//
// Methods that write to the clone (Fetch, Checkout*, SetAuthor, GetCommitNote,
// AddAndPushNote) ignore context cancellation and deadlines, running until
// they finish or hit ARGOCD_EXEC_TIMEOUT: killing them part way throws away
// work that later requests on the same shared clone would reuse, and can leave
// lock files behind (#30953). Read-only methods honour cancellation.
type Client interface {
	Root() string
	RepoURL() string
	Init() error
	Fetch(ctx context.Context, revision string, depth int64, usePartialClone bool) error
	// FetchSparseBlobs pre-fetches blobs needed for the given sparse checkout paths in a single
	// batch request. This should be called after a --filter=blob:none fetch and before checkout,
	// to avoid slow individual lazy-fetch requests during git checkout.
	FetchSparseBlobs(revision string, paths []string) error
	ConfigureSparseCheckout(paths []string) error
	DisableSparseCheckout() error
	Checkout(ctx context.Context, revision string, submoduleEnabled bool, cleanState bool) (string, error)
	LsRefs() (*Refs, error)
	LsRemote(revision string) (string, error)
	LsFiles(ctx context.Context, path string, enableNewGitFileGlobbing bool) ([]string, error)
	CommitSHA(ctx context.Context) (string, error)
	RevisionMetadata(ctx context.Context, revision string) (*RevisionMetadata, error)
	// Deprecated: To be removed in the next major version when Signature verification is replaced with Source Integrity.
	VerifyCommitSignature(ctx context.Context, revision string) (string, error)
	// IsAnnotatedTag determines if the revision is, or resolves to an annotated tag.
	IsAnnotatedTag(ctx context.Context, revision string) bool
	// LsSignatures gets a list of revisions including their GPG signature info.
	// If revision is an annotated tag or a semantic constraint matching an annotated tag, its signature is reported as well
	// If deep==true, list the commits backwards in history until a signed "seal commit" or repo init commit. The listing includes those seal commits.
	// If deep==false, examines the revision only. Checking the annotated tag signature if the revision is an annotated tag, commit signature otherwise.
	LsSignatures(ctx context.Context, revision string, deep bool) ([]RevisionSignatureInfo, string, error)
	ChangedFiles(ctx context.Context, revision string, targetRevision string) ([]string, error)
	// FindCommitWithTrailer returns the SHA of the newest commit that is reachable from revision but not from
	// sinceRevision and carries a trailer with the given key and value. It returns an empty string when no such
	// commit exists. Both revisions must be commit SHAs. Trailer keys are matched case-insensitively.
	FindCommitWithTrailer(ctx context.Context, sinceRevision string, revision string, key string, value string) (string, error)
	IsRevisionPresent(ctx context.Context, revision string) bool
	// SetAuthor sets the author name and email in the git configuration.
	SetAuthor(ctx context.Context, name, email string) (string, error)
	// CheckoutOrOrphan checks out the branch. If the branch does not exist, it creates an orphan branch.
	CheckoutOrOrphan(ctx context.Context, branch string, submoduleEnabled bool) (string, error)
	// CheckoutOrNew checks out the given branch. If the branch does not exist, it creates an empty branch based on
	// the base branch.
	CheckoutOrNew(ctx context.Context, branch, base string, submoduleEnabled bool) (string, error)
	// Commit stages all changes and creates a single commit. If signingKeyID
	// is non-empty, the commit is GPG-signed with the given key from the
	// shared GNUPGHOME (common.GetGnuPGHomePath()); the key's passphrase, if
	// any, must already be cached in gpg-agent. Returns the git output.
	Commit(message, signingKeyID string) (string, error)
	// Push pushes the target branch to origin.
	Push(branch string) (string, error)
	// CommitSignatureStatus returns git's signature status code (%G?) and the
	// long key ID used to sign the given revision (%GK). Used to assert a
	// freshly created signed commit was produced by the expected key before
	// pushing. Pass an exact commit SHA so the check is pinned to the commit
	// being verified. See the SignatureStatus* constants for the values that
	// indicate a usable signature.
	CommitSignatureStatus(ctx context.Context, revision string) (status, keyID string, err error)
	// GetCommitNote gets the note associated with the DRY sha stored in the specific namespace
	GetCommitNote(ctx context.Context, sha string, namespace string) (string, error)
	// AddAndPushNote adds a note to a DRY sha and then pushes it.
	AddAndPushNote(ctx context.Context, sha string, namespace string, note string) error
	// HasFileChanged returns the output of git diff considering whether it is tracked or un-tracked
	HasFileChanged(ctx context.Context, filePath string) (bool, error)
	// EnsureNotShallow ensures that the repository is not shallow. If it is, it converts it to a full repository.
	EnsureNotShallow(ctx context.Context) error
}

type EventHandlers struct {
	OnLsRemote func(repo string) func()
	OnFetch    func(repo string) func()
	OnPush     func(repo string) func()
}

// nativeGitClient implements Client interface using git CLI
type nativeGitClient struct {
	EventHandlers

	// URL of the repository
	repoURL string
	// Root path of repository
	root string
	// Authenticator credentials for private repositories
	creds Creds
	// Whether to connect insecurely to repository, e.g. don't verify certificate
	insecure bool
	// Whether the repository is LFS enabled
	enableLfs bool
	// gitRefCache knows how to cache git refs
	gitRefCache gitRefCache
	// indicates if client allowed to load refs from cache
	loadRefFromCache bool
	// HTTP/HTTPS proxy used to access repository
	proxy string
	// list of targets that shouldn't use the proxy, applies only if the proxy is set
	noProxy string
	// git configuration environment variables
	gitConfigEnv []string
	// tagPrefix filters git tags to only those with this prefix when resolving semver constraints.
	// The prefix is stripped before comparison and re-added to the resolved tag name.
	tagPrefix string
	// optimizedLsRemoteEnabled uses native git ls-remote with server-side ref narrowing when possible.
	optimizedLsRemoteEnabled bool
}

type runOpts struct {
	SkipErrorLogging bool
	CaptureStderr    bool
	Dir              string
	Redactor         func(string) string
	StderrWriter     io.Writer
}

var (
	maxAttemptsCount = 1
	maxRetryDuration time.Duration
	retryDuration    time.Duration
	factor           int64
)

func init() {
	if countStr := os.Getenv(common.EnvGitAttemptsCount); countStr != "" {
		cnt, err := strconv.Atoi(countStr)
		if err != nil {
			panic(fmt.Sprintf("Invalid value in %s env variable: %v", common.EnvGitAttemptsCount, err))
		}
		maxAttemptsCount = int(math.Max(float64(cnt), 1))
	}

	maxRetryDuration = env.ParseDurationFromEnv(common.EnvGitRetryMaxDuration, common.DefaultGitRetryMaxDuration, 0, math.MaxInt64)
	retryDuration = env.ParseDurationFromEnv(common.EnvGitRetryDuration, common.DefaultGitRetryDuration, 0, math.MaxInt64)
	factor = env.ParseInt64FromEnv(common.EnvGitRetryFactor, common.DefaultGitRetryFactor, 0, math.MaxInt64)

	BuiltinGitConfigEnv = append(BuiltinGitConfigEnv, fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(builtinGitConfig)))
	idx := 0
	for k, v := range builtinGitConfig {
		BuiltinGitConfigEnv = append(BuiltinGitConfigEnv, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", idx, k))
		BuiltinGitConfigEnv = append(BuiltinGitConfigEnv, fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", idx, v))
		idx++
	}
}

type ClientOpts func(c *nativeGitClient)

// WithCache sets git revisions cacher as well as specifies if client should tries to use cached resolved revision
func WithCache(cache gitRefCache, loadRefFromCache bool) ClientOpts {
	return func(c *nativeGitClient) {
		c.gitRefCache = cache
		c.loadRefFromCache = loadRefFromCache
	}
}

func WithBuiltinGitConfig(enable bool) ClientOpts {
	return func(c *nativeGitClient) {
		if enable {
			c.gitConfigEnv = BuiltinGitConfigEnv
		} else {
			c.gitConfigEnv = nil
		}
	}
}

// WithEventHandlers sets the git client event handlers
func WithEventHandlers(handlers EventHandlers) ClientOpts {
	return func(c *nativeGitClient) {
		c.EventHandlers = handlers
	}
}

// WithTagPrefix sets a tag prefix to filter and strip when resolving semver constraints via LsRemote.
// Only tags with this prefix are considered; the prefix is stripped before comparison and re-added to the result.
func WithTagPrefix(prefix string) ClientOpts {
	return func(c *nativeGitClient) {
		c.tagPrefix = prefix
	}
}

// WithOptimizedLsRemote enables native Git ref resolution for HEAD, branches, and tags.
func WithOptimizedLsRemote(enabled bool) ClientOpts {
	return func(c *nativeGitClient) {
		c.optimizedLsRemoteEnabled = enabled
	}
}

func NewClientExt(rawRepoURL string, root string, creds Creds, insecure bool, enableLfs bool, proxy string, noProxy string, opts ...ClientOpts) (Client, error) {
	client := &nativeGitClient{
		repoURL:      rawRepoURL,
		root:         root,
		creds:        creds,
		insecure:     insecure,
		enableLfs:    enableLfs,
		proxy:        proxy,
		noProxy:      noProxy,
		gitConfigEnv: BuiltinGitConfigEnv,
	}
	for i := range opts {
		opts[i](client)
	}
	return client, nil
}

var gitClientTimeout = env.ParseDurationFromEnv("ARGOCD_GIT_REQUEST_TIMEOUT", 15*time.Second, 0, math.MaxInt64)

func newGitRequestContext(timeout time.Duration) (context.Context, context.CancelFunc) {
	// Match http.Client semantics: a zero timeout means no timeout.
	if timeout == 0 {
		return context.WithCancel(context.Background())
	}
	return context.WithTimeout(context.Background(), timeout)
}

// gitCleanupGracePeriod is the minimum age a temporary pack file must reach
// before cleanupOrphanedTempPackfiles will remove it. A fetch is killed at
// ARGOCD_EXEC_TIMEOUT (plus the fatal-timeout grace), so twice that comfortably
// exceeds the longest a fetch can be in flight; anything older cannot belong to
// a live fetch (for example a concurrent fetch from another repo-server replica
// sharing an RWX cache volume).
var gitCleanupGracePeriod = 2 * env.ParseDurationFromEnv("ARGOCD_EXEC_TIMEOUT", 90*time.Second, 0, math.MaxInt64)

// Returns a HTTP client object suitable for go-git to use using the following
// pattern:
//   - If insecure is true, always returns a client with certificate verification
//     turned off.
//   - If one or more custom certificates are stored for the repository, returns
//     a client with those certificates in the list of root CAs used to verify
//     the server's certificate.
//   - Otherwise (and on non-fatal errors), a default HTTP client is returned.
func GetRepoHTTPClient(repoURL string, insecure bool, creds Creds, proxyURL string, noProxy string) *http.Client {
	// Default HTTP client
	customHTTPClient := &http.Client{
		// 15 second timeout by default
		Timeout: gitClientTimeout,
		// don't follow redirect
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	proxyFunc := proxy.GetCallback(proxyURL, noProxy)

	// Callback function to return any configured client certificate
	// We never return err, but an empty cert instead.
	clientCertFunc := func(_ *tls.CertificateRequestInfo) (*tls.Certificate, error) {
		var err error
		cert := tls.Certificate{}

		// If we aren't called with GenericHTTPSCreds, then we just return an empty cert
		httpsCreds, ok := creds.(GenericHTTPSCreds)
		if !ok {
			return &cert, nil
		}

		// If the creds contain client certificate data, we return a TLS.Certificate
		// populated with the cert and its key.
		if httpsCreds.HasClientCert() {
			cert, err = tls.X509KeyPair([]byte(httpsCreds.GetClientCertData()), []byte(httpsCreds.GetClientCertKey()))
			if err != nil {
				log.Errorf("Could not load Client Certificate: %v", err)
				return &cert, nil
			}
		}

		return &cert, nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = proxyFunc
	transport.TLSClientConfig = &tls.Config{
		GetClientCertificate: clientCertFunc,
	}
	transport.DisableKeepAlives = true
	customHTTPClient.Transport = transport
	if insecure {
		transport.TLSClientConfig.InsecureSkipVerify = true
		return customHTTPClient
	}
	parsedURL, err := url.Parse(repoURL)
	if err != nil {
		return customHTTPClient
	}
	serverCertificatePem, err := certutil.GetCertificateForConnect(parsedURL.Host)
	if err != nil {
		return customHTTPClient
	}
	if len(serverCertificatePem) > 0 {
		certPool := certutil.GetCertPoolFromPEMData(serverCertificatePem)
		transport.TLSClientConfig.RootCAs = certPool
	}
	return customHTTPClient
}

// resolveSSHHostKeyConfig returns a HostKeyCallback bound to Argo CD's
// ssh_known_hosts file together with the HostKeyAlgorithms registered for the
// given repo URL. Populating HostKeyAlgorithms is required to avoid
// "knownhosts: key mismatch" handshake failures with go-git v5.16+ (see
// go-git/go-git#1551).
func resolveSSHHostKeyConfig(repoURL string) (ssh.HostKeyCallback, []string, error) {
	db, err := skeemaknownhosts.NewDB(certutil.GetSSHKnownHostsDataPath())
	if err != nil {
		return nil, nil, err
	}
	var algos []string
	if hostWithPort := SSHHostWithPort(repoURL); hostWithPort != "" {
		algos = db.HostKeyAlgorithms(hostWithPort)
	}
	return db.HostKeyCallback(), algos, nil
}

// buildSSHAuth returns a go-git SSH AuthMethod for repoURL. When creds is non
// nil the supplied private key is used; otherwise the auth falls back to the
// local ssh-agent (mirroring go-git's DefaultAuthBuilder). In both cases
// host-key verification is wired against Argo CD's ssh_known_hosts file rather
// than the user's ~/.ssh/known_hosts, and HostKeyAlgorithms is populated to
// avoid "knownhosts: key mismatch" with go-git v5.16+ (go-git/go-git#1551).
func buildSSHAuth(repoURL string, creds *SSHCreds) (transport.AuthMethod, error) {
	user := ""
	if isSSH, u := IsSSHURL(repoURL); isSSH {
		user = u
	}

	// Insecure mode short-circuits known_hosts verification entirely.
	if creds != nil && creds.insecure {
		signer, err := ssh.ParsePrivateKey([]byte(creds.sshPrivateKey))
		if err != nil {
			return nil, err
		}
		auth := &PublicKeysWithOptions{}
		auth.User = user
		auth.Signer = signer
		auth.HostKeyCallback = ssh.InsecureIgnoreHostKey()
		return auth, nil
	}

	cb, algos, err := resolveSSHHostKeyConfig(repoURL)
	if err != nil {
		// Returning the error rather than continuing with a nil callback
		// avoids handing back an AuthMethod with no host-key verification.
		// For the no-credentials path, newAuth catches this and lets go-git
		// fall back to its DefaultAuthBuilder.
		return nil, fmt.Errorf("could not set up SSH known hosts callback for %s: %w", SanitizeRepoURL(repoURL), err)
	}

	if creds == nil {
		// No explicit credentials: use ssh-agent, same as go-git's default,
		// but with our known_hosts wired in.
		agentAuth, err := gitssh.NewSSHAgentAuth(user)
		if err != nil {
			return nil, err
		}
		agentAuth.HostKeyCallback = cb
		agentAuth.HostKeyAlgorithms = algos
		return agentAuth, nil
	}

	signer, err := ssh.ParsePrivateKey([]byte(creds.sshPrivateKey))
	if err != nil {
		return nil, err
	}
	auth := &PublicKeysWithOptions{}
	auth.User = user
	auth.Signer = signer
	auth.HostKeyCallback = cb
	// PublicKeysWithOptions.ClientConfig sets cfg.HostKeyAlgorithms from the
	// wrapper field, then go-git's SetHostKeyCallback overwrites it from the
	// embedded helper field — so both must be populated.
	auth.HostKeyAlgorithms = algos
	auth.PublicKeys.HostKeyAlgorithms = algos
	return auth, nil
}

func newAuth(repoURL string, creds Creds) (transport.AuthMethod, error) {
	switch creds := creds.(type) {
	case SSHCreds:
		return buildSSHAuth(repoURL, &creds)
	case HTTPSCreds:
		if creds.bearerToken != "" {
			return &githttp.TokenAuth{Token: creds.bearerToken}, nil
		}
		auth := githttp.BasicAuth{Username: creds.username, Password: creds.password}
		if auth.Username == "" {
			auth.Username = "x-access-token"
		}
		return &auth, nil
	case GitHubAppCreds:
		token, err := creds.getAccessToken()
		if err != nil {
			return nil, err
		}
		auth := githttp.BasicAuth{Username: "x-access-token", Password: token}
		return &auth, nil
	case GoogleCloudCreds:
		username, err := creds.getUsername()
		if err != nil {
			return nil, fmt.Errorf("failed to get username from creds: %w", err)
		}
		token, err := creds.getAccessToken()
		if err != nil {
			return nil, fmt.Errorf("failed to get access token from creds: %w", err)
		}

		auth := githttp.BasicAuth{Username: username, Password: token}
		return &auth, nil
	case AzureWorkloadIdentityCreds:
		token, err := creds.GetAzureDevOpsAccessToken()
		if err != nil {
			return nil, fmt.Errorf("failed to get access token from creds: %w", err)
		}

		auth := githttp.TokenAuth{Token: token}
		return &auth, nil
	case AzureServicePrincipalCreds:
		token, err := creds.getAccessToken()
		if err != nil {
			return nil, fmt.Errorf("failed to get access token from creds: %w", err)
		}
		auth := githttp.TokenAuth{Token: token}
		return &auth, nil
	case CodeCommitCreds:
		username, password, err := creds.basicAuth()
		if err != nil {
			return nil, err
		}
		return &githttp.BasicAuth{Username: username, Password: password}, nil
	}

	// Without explicit credentials, go-git's DefaultAuthBuilder would fall
	// back to ssh-agent and read known_hosts from ~/.ssh / $SSH_KNOWN_HOSTS,
	// ignoring Argo CD's ssh_known_hosts ConfigMap. Build the same auth
	// ourselves so we can wire in the Argo CD-managed known_hosts.
	if isSSH, _ := IsSSHURL(repoURL); isSSH {
		auth, err := buildSSHAuth(repoURL, nil)
		if err != nil {
			log.Debugf("falling back to go-git default SSH auth for %s: %v", repoURL, err)
			return nil, nil
		}
		return auth, nil
	}

	return nil, nil
}

func (m *nativeGitClient) Root() string {
	return m.root
}

func (m *nativeGitClient) RepoURL() string {
	return m.repoURL
}

// Init initializes a local git repository and sets the remote origin
func (m *nativeGitClient) Init() error {
	// Probe with the git CLI instead of go-git's PlainOpen. After
	// `git sparse-checkout init --cone` runs, git writes
	// `extensions.worktreeConfig = true` even at `core.repositoryformatversion = 0`.
	// The git CLI tolerates this combination, but go-git enforces the spec strictly
	// and PlainOpen fails with "core.repositoryformatversion does not support extension:
	// worktreeconfig", causing the subsequent Init() call to return an error and the
	// whole sync to fail. A bare existence check is not enough either: a corrupt or
	// half-created .git dir (e.g. from a pod killed mid-init) must fall through to
	// the RemoveAll+re-init below so the workdir self-heals instead of wedging every
	// subsequent operation. --resolve-git-dir validates exactly this .git directory
	// without walking up to a parent repository.
	gitDir := filepath.Join(m.root, ".git")
	if info, err := os.Stat(gitDir); err == nil && info.IsDir() {
		probe := exec.CommandContext(context.Background(), "git", "rev-parse", "--resolve-git-dir", gitDir)
		_, err := m.runCmdOutput(probe, runOpts{SkipErrorLogging: true})
		if err == nil {
			return nil
		}
		// Only reinitialize when git ran and rejected the dir; a failed exec or timeout must not wipe a clone.
		var cmdErr *executil.CmdError
		if !errors.As(err, &cmdErr) || cmdErr.Stderr == "" {
			return fmt.Errorf("failed to probe repository at %s: %w", m.root, err)
		}
		log.Warnf("Repository at %s is corrupt or incomplete; reinitializing", m.root)
	}
	log.Infof("Initializing %s to %s", m.repoURL, m.root)
	err := os.RemoveAll(m.root)
	if err != nil {
		return fmt.Errorf("unable to clean repo at %s: %w", m.root, err)
	}
	err = os.MkdirAll(m.root, 0o755)
	if err != nil {
		return err
	}
	repo, err := git.PlainInit(m.root, false)
	if err != nil {
		return err
	}
	_, err = repo.CreateRemote(&config.RemoteConfig{
		Name: git.DefaultRemoteName,
		URLs: []string{m.repoURL},
	})
	return err
}

// IsLFSEnabled returns true if the repository is LFS enabled
func (m *nativeGitClient) IsLFSEnabled() bool {
	return m.enableLfs
}

func (m *nativeGitClient) fetch(ctx context.Context, revision string, depth int64, usePartialClone bool) error {
	args := []string{"fetch", "origin"}
	if revision != "" {
		args = append(args, revision)
	}

	if usePartialClone {
		args = append(args, "--filter=blob:none")
	}

	switch {
	case depth > 0:
		args = append(args, "--depth", strconv.FormatInt(depth, 10))
	case !usePartialClone:
		// Only add --tags if we're doing a full fetch (no partial clone, no depth limit)
		args = append(args, "--tags")
	default:
		// Debug, not Warn: this runs on every fetch. The docs recommend setting depth with sparse paths.
		log.Debugf("Partial clone of %s requested without a depth limit; fetching full history (commits and trees) which may be slow on large repositories. Set the repository's depth to bound history.", m.repoURL)
	}

	args = append(args, "--force")

	// Skip --prune only for explicit-revision partial-clone fetches: fetching a
	// specific SHA updates FETCH_HEAD without touching remote-tracking refs, and
	// --prune would force a full ref advertisement that can take 30-60s on repos
	// with thousands of tags/branches. Default-refspec fetches must keep --prune
	// even for partial clones — they already require the full advertisement, and
	// without pruning a deleted-then-recreated branch hierarchy (e.g. "feature"
	// deleted, "feature/sub" created) permanently wedges every subsequent default
	// fetch with a "cannot lock ref" directory/file conflict.
	if !usePartialClone || revision == "" {
		args = append(args, "--prune")
	}
	// SHA-only fetches write no refs, and git sends no haves for a detached HEAD by default,
	// so without HEAD as a tip every fetch re-downloads all commits and trees.
	// Older git (e.g. 2.39) aborts on an unborn HEAD tip, so skip it on a fresh workdir.
	if usePartialClone && m.IsRevisionPresent(ctx, "HEAD") {
		args = append(args, "--negotiation-tip=HEAD")
		if revision == "" {
			args = append(args, "--negotiation-tip=refs/*")
		}
	}

	return m.runCredentialedCmd(ctx, args...)
}

func (m *nativeGitClient) fetchUnshallow(ctx context.Context) error {
	return m.runCredentialedCmd(ctx, "fetch", "origin", "--tags", "--force", "--prune", "--unshallow")
}

// IsRevisionPresent checks to see if the given revision already exists locally.
// GIT_NO_LAZY_FETCH=1 prevents partial clone repos from triggering a network
// round-trip to the promisor remote, which can hang or timeout without credentials.
func (m *nativeGitClient) IsRevisionPresent(ctx context.Context, revision string) bool {
	if revision == "" {
		return false
	}

	cmd := exec.CommandContext(ctx, "git", "cat-file", "-t", revision)
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=1")
	out, err := m.runCmdOutput(cmd, runOpts{SkipErrorLogging: true})
	if out == "commit" && err == nil {
		return true
	}
	return false
}

// cleanupOrphanedTempPackfiles removes leftover objects/pack/tmp_{pack,idx,rev,mtimes}_* files
// produced by a git fetch/index-pack that was killed (for example by the exec
// timeout) before it could finalize the pack. Git treats these as garbage and
// never prunes them itself, so without this cleanup they accumulate on every
// failed fetch into the reused cache directory and can grow the repo-server
// volume without bound. This is best-effort: failures are logged, not returned.
//
// Within a single repo-server the per-repository lock (reposerver/repository/
// lock.go) already serializes fetch/checkout per cache directory, so no
// in-process fetch is writing these files when we get here. To stay safe across
// processes too (for example several repo-server replicas sharing an RWX cache
// volume), only files older than a grace window are removed, so a temp file that
// a concurrent fetch is still writing is never deleted.
func (m *nativeGitClient) cleanupOrphanedTempPackfiles() {
	// git's index-pack streams these temp files into objects/pack/ during a fetch
	// and renames them to pack-<hash>.* on finalize; a killed fetch strands them.
	// This is a best-effort superset across git versions (tmp_rev_/tmp_mtimes_
	// are newer). The receive-pack quarantine dir (tmp_objdir-*) is a directory
	// and is skipped below, so it is intentionally not listed here.
	tempPrefixes := []string{"tmp_pack_", "tmp_idx_", "tmp_rev_", "tmp_mtimes_"}
	packDir := filepath.Join(m.root, ".git", "objects", "pack")
	entries, err := os.ReadDir(packDir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Warnf("git cleanup: cannot read pack dir %s: %v", packDir, err)
		}
		return
	}

	var removed int
	var reclaimed int64
	for _, entry := range entries {
		// Only remove git's interrupted-fetch temp files (the tempPrefixes
		// above); finalized pack-*.{pack,idx,rev} files and any subdirectories
		// must be left untouched.
		name := entry.Name()
		if entry.IsDir() {
			continue
		}
		isTempPack := false
		for _, prefix := range tempPrefixes {
			if strings.HasPrefix(name, prefix) {
				isTempPack = true
				break
			}
		}
		if !isTempPack {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			// Can't determine the age, so don't risk deleting a live temp file.
			continue
		}
		if time.Since(info.ModTime()) < gitCleanupGracePeriod {
			// Still within the grace window: a concurrent fetch may be writing
			// it. Leave it; a later sweep reclaims it once it is stale.
			continue
		}
		path := filepath.Join(packDir, name)
		if rerr := os.Remove(path); rerr != nil {
			log.Warnf("git cleanup: failed to remove orphaned temp pack %s: %v", path, rerr)
			continue
		}
		removed++
		reclaimed += info.Size()
	}

	if removed > 0 {
		log.Infof("git cleanup: removed %d orphaned temp pack file(s) (%d bytes) for %s", removed, reclaimed, m.repoURL)
	}
}

// Fetch fetches latest updates from origin.
// If usePartialClone is true, uses --filter=blob:none for partial clone (downloads commits/trees but not blobs).
// If depth > 0, uses --depth for shallow clone (limits history depth).
// Both options can be used together for maximum bandwidth savings.
func (m *nativeGitClient) Fetch(ctx context.Context, revision string, depth int64, usePartialClone bool) error {
	ctx = context.WithoutCancel(ctx)

	if m.OnFetch != nil {
		done := m.OnFetch(m.repoURL)
		defer done()
	}

	err := m.fetch(ctx, revision, depth, usePartialClone)
	if err != nil {
		m.cleanupOrphanedTempPackfiles()
		return err
	}

	return nil
}

// ConfigureSparseCheckout configures git sparse-checkout with the given paths
// This limits which files are checked out in the working directory
func (m *nativeGitClient) ConfigureSparseCheckout(paths []string) error {
	if len(paths) == 0 {
		return errors.New("sparse checkout requires at least one path")
	}

	paths, err := NormalizeSparsePaths(paths)
	if err != nil {
		return err
	}
	// Sparse checkout with partial clones omits non-sparse blobs, whereas Checkout
	// runs lsLargeFiles and fetches LFS objects for the full revision.
	if m.enableLfs {
		return errors.New("sparse paths cannot be used with Git LFS")
	}

	ctx := context.Background()

	// Unchanged paths: skip init/set, which rewrite the index on every checkout under the repo lock.
	list := exec.CommandContext(ctx, "git", "-c", "core.quotePath=false", "sparse-checkout", "list")
	if out, err := m.runCmdOutput(list, runOpts{SkipErrorLogging: true}); err == nil && slices.Equal(normalizeSparsePaths(strings.Split(out, "\n")), paths) {
		return nil
	}

	// go-git's PlainInit (used by Init()) writes a config without
	// core.repositoryformatversion. When that key is absent, git ignores
	// extensions.worktreeConfig — where sparse-checkout state is stored — so the
	// configuration below would be written but silently never honored, and
	// checkouts would produce a full working tree ("this worktree is not sparse").
	if _, err := m.runCmd(ctx, "config", "core.repositoryformatversion", "0"); err != nil {
		return fmt.Errorf("failed to set core.repositoryformatversion: %w", err)
	}

	// init and set rewrite a populated worktree, lazily fetching blobs newly in the cone, which needs credentials.
	run := func(args ...string) error {
		if m.isPartialClone() {
			_, err := m.runCredentialedCmdOutput(ctx, runOpts{}, args...)
			return err
		}
		_, err := m.runCmd(ctx, args...)
		return err
	}

	// Initialize sparse-checkout with cone mode and sparse index.
	// --sparse-index collapses out-of-cone directories to single index entries,
	// dramatically reducing index size and speeding up git status/checkout/diff operations.
	if err := run("sparse-checkout", "init", "--cone", "--sparse-index"); err != nil {
		return fmt.Errorf("failed to initialize sparse-checkout: %w", err)
	}

	// Set the sparse-checkout paths. The "--" sentinel forces git to treat every
	// subsequent argument as a positional path even on git versions where
	// `sparse-checkout set` honors flag parsing.
	args := append([]string{"sparse-checkout", "set", "--"}, paths...)
	if err := run(args...); err != nil {
		return fmt.Errorf("failed to set sparse-checkout paths: %w", err)
	}

	log.Debugf("Configured sparse checkout with paths: %v", paths)
	return nil
}

// DisableSparseCheckout disables sparse-checkout so that the full working tree
// is restored. It is a no-op when sparse-checkout is not currently enabled, so
// callers can invoke it unconditionally to reconcile stale on-disk sparse state
// (e.g. a workdir poisoned by a previous sparse checkout).
func (m *nativeGitClient) DisableSparseCheckout() error {
	ctx := context.Background()
	// core.sparseCheckout is the authoritative marker: "git sparse-checkout disable"
	// sets it to false but leaves .git/info/sparse-checkout on disk, so the config
	// value (not file presence) distinguishes an active sparse checkout. The --get
	// exits non-zero when the key is unset (never-sparse workdir); skip in that case.
	probe := exec.CommandContext(ctx, "git", "config", "--bool", "--get", "core.sparseCheckout")
	if out, err := m.runCmdOutput(probe, runOpts{SkipErrorLogging: true}); err != nil || strings.TrimSpace(out) != "true" {
		return nil
	}
	// Restoring the full tree lazily fetches the missing blobs, which needs credentials.
	var err error
	if m.isPartialClone() {
		_, err = m.runCredentialedCmdOutput(ctx, runOpts{}, "sparse-checkout", "disable")
	} else {
		_, err = m.runCmd(ctx, "sparse-checkout", "disable")
	}
	if err != nil {
		return fmt.Errorf("failed to disable sparse-checkout: %w", err)
	}
	return nil
}

// FetchSparseBlobs pre-fetches the blobs under the given sparse checkout paths at revision.
// Call this after a --filter=blob:none fetch and before checkout. It lists the tree with
// "git ls-tree", finds missing blobs with "git cat-file --batch-check", and fetches them
// from the promisor remote in batches.
func (m *nativeGitClient) FetchSparseBlobs(revision string, paths []string) error {
	// Repository secrets skip API normalization; ls-tree rejects forms like "/charts".
	paths = normalizeSparsePaths(paths)
	if len(paths) == 0 || revision == "" {
		return nil
	}

	ctx := context.Background()

	// List only the blobs in the tree at this revision; rev-list --objects would walk
	// history and fetch every past version of every file under the sparse paths.
	// Gitlinks (submodules) are commits, not blobs, so filter by type.
	lsTreeArgs := append([]string{"ls-tree", "-r", "--format=%(objecttype) %(objectname)", revision, "--"}, paths...)
	treeList, err := m.runCmd(ctx, lsTreeArgs...)
	if err != nil {
		log.Warnf("Failed to list objects for sparse paths; falling back to on-demand lazy fetching from the promisor remote during checkout: %v", err)
		return nil // Non-fatal: checkout will still work via lazy fetching
	}
	var blobs []string
	for line := range strings.SplitSeq(treeList, "\n") {
		if sha, found := strings.CutPrefix(line, "blob "); found {
			blobs = append(blobs, sha)
		}
	}
	if len(blobs) == 0 {
		return nil
	}

	// GIT_NO_LAZY_FETCH=1 makes cat-file report missing blobs instead of fetching them one by one.
	cmd := exec.CommandContext(ctx, "git", "cat-file", "--batch-check=%(objectname)")
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=1")
	cmd.Stdin = strings.NewReader(strings.Join(blobs, "\n") + "\n")
	checkOut, err := m.runCmdOutput(cmd, runOpts{})
	if err != nil {
		log.Warnf("Failed to check for missing blobs for sparse paths; falling back to on-demand lazy fetching from the promisor remote during checkout: %v", err)
		return nil
	}
	var missingBlobs []string
	for line := range strings.SplitSeq(checkOut, "\n") {
		if sha, found := strings.CutSuffix(line, " missing"); found {
			missingBlobs = append(missingBlobs, sha)
		}
	}

	if len(missingBlobs) == 0 {
		log.Debugf("All blobs for sparse paths already present locally")
		return nil
	}

	log.Infof("Pre-fetching %d missing blobs for sparse paths", len(missingBlobs))

	// Fetch in chunks to avoid exceeding OS argument length limits (ARG_MAX).
	const batchSize = 500
	for i := 0; i < len(missingBlobs); i += batchSize {
		end := min(i+batchSize, len(missingBlobs))
		batch := missingBlobs[i:end]
		// Like git's own promisor fetch: no tag auto-follow or ref negotiation, and keep FETCH_HEAD,
		// which the checkout fallback reads right after this pre-fetch.
		args := []string{"-c", "fetch.negotiationAlgorithm=noop", "fetch", "--no-tags", "--no-write-fetch-head", "origin"}
		if err := m.runCredentialedCmd(ctx, slices.Concat(args, batch)...); err != nil {
			log.Warnf("Sparse-checkout blob pre-fetch failed for batch %d-%d of %d; falling back to on-demand lazy fetching from the promisor remote during checkout: %v", i, end, len(missingBlobs), err)
			return nil // Non-fatal: checkout will still work via lazy fetching
		}
	}

	log.Infof("Successfully pre-fetched %d blobs for sparse paths", len(missingBlobs))
	return nil
}

// LsFiles lists the local working tree, including only files that are under source control
func (m *nativeGitClient) LsFiles(ctx context.Context, path string, enableNewGitFileGlobbing bool) ([]string, error) {
	if enableNewGitFileGlobbing {
		// This is the new way with safer globbing

		// evaluating the root path for symlinks
		realRoot, err := filepath.EvalSymlinks(m.root)
		if err != nil {
			return nil, err
		}
		// searching for the pattern inside the root path
		allFiles, err := doublestar.FilepathGlob(filepath.Join(realRoot, path))
		if err != nil {
			return nil, err
		}
		var files []string
		for _, file := range allFiles {
			link, err := filepath.EvalSymlinks(file)
			if err != nil {
				return nil, err
			}
			absPath, err := filepath.Abs(link)
			if err != nil {
				return nil, err
			}

			if strings.HasPrefix(absPath, realRoot) {
				// removing the repository root prefix from the file path
				relativeFile, err := filepath.Rel(realRoot, file)
				if err != nil {
					return nil, err
				}
				files = append(files, relativeFile)
			} else {
				log.Warnf("Absolute path for %s is outside of repository, ignoring it", file)
			}
		}
		return files, nil
	}
	// This is the old and default way
	// -t tags each entry; "S" (skip-worktree) entries are outside the sparse cone
	// and not on disk, so callers reading them would fail.
	out, err := m.runCmd(ctx, "ls-files", "-t", "--full-name", "-z", "--", path)
	if err != nil {
		return nil, err
	}
	var files []string
	for entry := range strings.SplitSeq(out, "\000") {
		tag, file, ok := strings.Cut(entry, " ")
		if !ok || tag == "S" {
			continue
		}
		files = append(files, file)
	}
	return files, nil
}

// lsLargeFiles lists all files that have references to LFS storage
func (m *nativeGitClient) lsLargeFiles(ctx context.Context) ([]string, error) {
	out, err := m.runCmd(ctx, "lfs", "ls-files", "-n")
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	var files []string
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if line != "" {
			files = append(files, line)
		}
	}
	return files, nil
}

// Submodule embed other repositories into this repository
func (m *nativeGitClient) submodule(ctx context.Context) error {
	if err := m.runCredentialedCmd(ctx, "submodule", "sync", "--recursive"); err != nil {
		return err
	}
	return m.runCredentialedCmd(ctx, "submodule", "update", "--init", "--recursive")
}

func (m *nativeGitClient) isPartialClone() bool {
	matches, err := filepath.Glob(filepath.Join(m.root, ".git", "objects", "pack", "*.promisor"))
	if err != nil {
		// filepath.Glob only errors on a malformed pattern (impossible here).
		return false
	}
	return len(matches) > 0
}

// Checkout checks out the specified revision. For partial-clone repos (detected
// via isPartialClone) the command is run through the credentialed path so that
// any lazy blob fetches triggered by `git checkout` can authenticate against
// the promisor remote. For non-partial repos the plain runCmd path is used so
// we don't mint OAuth/JWT tokens (GitHub App, GCP, Azure WorkloadIdentity) on
// every checkout — a no-op that adds latency and consumes provider rate limits.
func (m *nativeGitClient) Checkout(ctx context.Context, revision string, submoduleEnabled bool, cleanState bool) (string, error) {
	ctx = context.WithoutCancel(ctx)
	if revision == "" || revision == headRevision {
		revision = "origin/HEAD"
	}
	var out string
	var err error
	if m.isPartialClone() {
		out, err = m.runCredentialedCmdOutput(ctx, runOpts{}, "checkout", "--force", revision)
	} else {
		out, err = m.runCmd(ctx, "checkout", "--force", revision)
	}
	if err != nil {
		return out, fmt.Errorf("failed to checkout %s: %w", revision, err)
	}
	// We must populate LFS content by using lfs checkout, if we have at least
	// one LFS reference in the current revision.
	if m.IsLFSEnabled() {
		largeFiles, err := m.lsLargeFiles(ctx)
		if err != nil {
			return "", fmt.Errorf("failed to list LFS files: %w", err)
		}
		if len(largeFiles) > 0 {
			if err := m.runCredentialedCmd(ctx, "lfs", "fetch", "--include=", "--exclude=", "origin", "HEAD"); err != nil {
				return "", fmt.Errorf("failed to fetch LFS files: %w", err)
			}
			if out, err := m.runCmd(ctx, "lfs", "checkout"); err != nil {
				return out, fmt.Errorf("failed to checkout LFS files: %w", err)
			}
		}
	}
	if _, err := os.Stat(m.root + "/.gitmodules"); !os.IsNotExist(err) {
		if submoduleEnabled {
			if err := m.submodule(ctx); err != nil {
				return "", fmt.Errorf("failed to update submodules: %w", err)
			}
		}
	}
	if cleanState || submoduleEnabled {
		// NOTE
		// The double “f” in the arguments is not a typo: the first “f” tells
		// `git clean` to delete untracked files and directories, and the second “f”
		// tells it to clean untracked nested Git repositories (for example a
		// submodule which has since been removed).
		if out, err := m.runCmd(ctx, "clean", "-ffdx"); err != nil {
			return out, fmt.Errorf("failed to clean: %w", err)
		}
	}
	return "", nil
}

func (m *nativeGitClient) getRefsFromCacheOrFetch(cacheKey string, logPrefix string, fetch func() ([]*plumbing.Reference, error)) ([]*plumbing.Reference, error) {
	needsUnlock := false
	if m.gitRefCache != nil && m.loadRefFromCache {
		myLockUUID, err := uuid.NewRandom()
		if err != nil {
			log.Debugf("Error generating %s git references cache lock id, bypassing cache lock: %v", logPrefix, err)
		} else {
			myLockID := myLockUUID.String()
			var res []*plumbing.Reference
			foundLockID, err := m.gitRefCache.GetOrLockGitReferences(cacheKey, myLockID, &res)
			isLockOwner := myLockID == foundLockID
			if !isLockOwner && err == nil {
				// Valid value already in cache
				return res, nil
			} else if !isLockOwner && err != nil {
				// Error getting value from cache
				log.Debugf("Error getting %s git references from cache: %v", logPrefix, err)
				return nil, err
			}
			needsUnlock = true
			// Defer a soft reset of the cache lock, if the value is set this call will be ignored
			defer func() {
				if needsUnlock {
					err := m.gitRefCache.UnlockGitReferences(cacheKey, myLockID)
					if err != nil {
						log.Debugf("Error unlocking %s git references from cache: %v", logPrefix, err)
					}
				}
			}()
		}
	}

	res, err := fetch()
	if err == nil && m.gitRefCache != nil {
		if err := m.gitRefCache.SetGitReferences(cacheKey, res); err != nil {
			log.Warnf("Failed to store %s git references to cache: %v", logPrefix, err)
		} else {
			// Since we successfully overwrote the lock with valid data, we don't need to unlock
			needsUnlock = false
		}
	}
	return res, annotateInvalidPktLen(err)
}

// invalidPktLenAuthHint is appended when go-git's pkt-line scanner rejects a
// ref advertisement. Hosts such as Azure DevOps answer an unauthenticated
// ls-remote with an HTML login page and HTTP 200, and go-git reports that only
// as ErrInvalidPktLen (see dagger/dagger#11112).
const invalidPktLenAuthHint = "check repository authentication"

// annotateInvalidPktLen keeps go-git's original error and adds a short hint
// when that error is the invalid pkt-len sentinel. Other errors are unchanged.
func annotateInvalidPktLen(err error) error {
	if err == nil || !errors.Is(err, pktline.ErrInvalidPktLen) {
		return err
	}
	return fmt.Errorf("%w: %s", err, invalidPktLenAuthHint)
}

func (m *nativeGitClient) getRefs() ([]*plumbing.Reference, error) {
	return m.getRefsFromCacheOrFetch(m.repoURL, "full", func() ([]*plumbing.Reference, error) {
		if m.OnLsRemote != nil {
			done := m.OnLsRemote(m.repoURL)
			defer done()
		}

		repo, err := git.Init(memory.NewStorage(), nil)
		if err != nil {
			return nil, err
		}
		remote, err := repo.CreateRemote(&config.RemoteConfig{
			Name: git.DefaultRemoteName,
			URLs: []string{m.repoURL},
		})
		if err != nil {
			return nil, err
		}
		auth, err := newAuth(m.repoURL, m.creds)
		if err != nil {
			return nil, err
		}
		return listRemote(remote, &git.ListOptions{Auth: auth}, m.insecure, m.creds, m.proxy, m.noProxy)
	})
}

func (m *nativeGitClient) LsRefs() (*Refs, error) {
	refs, err := m.getRefs()
	if err != nil {
		return nil, err
	}

	sortedRefs := &Refs{
		Branches: []string{},
		Tags:     []string{},
	}

	for _, revision := range refs {
		if revision.Name().IsBranch() {
			sortedRefs.Branches = append(sortedRefs.Branches, revision.Name().Short())
		} else if revision.Name().IsTag() {
			sortedRefs.Tags = append(sortedRefs.Tags, revision.Name().Short())
		}
	}

	log.Debugf("LsRefs resolved %d branches and %d tags on repository", len(sortedRefs.Branches), len(sortedRefs.Tags))

	// Would prefer to sort by last modified date but that info does not appear to be available without resolving each ref
	sort.Strings(sortedRefs.Branches)
	sort.Strings(sortedRefs.Tags)

	return sortedRefs, nil
}

// LsRemote resolves the commit SHA of a specific branch, tag (with semantic versioning or not),
// or HEAD. If the supplied revision does not resolve, and "looks" like a 7+ hexadecimal commit SHA,
// it will return the revision string. Otherwise, it returns an error indicating that the revision could
// not be resolved. This method runs with in-memory storage and is safe to run concurrently,
// or to be run without a git repository locally cloned.
func (m *nativeGitClient) LsRemote(revision string) (res string, err error) {
	for attempt := range maxAttemptsCount {
		res, err = m.lsRemote(revision)
		if err == nil {
			return res, nil
		} else if apierrors.IsInternalError(err) || apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) ||
			apierrors.IsTooManyRequests(err) || utilnet.IsProbableEOF(err) || utilnet.IsConnectionReset(err) {
			// Formula: timeToWait = duration * factor^retry_number
			// Note that timeToWait should equal to duration for the first retry attempt.
			// When timeToWait is more than maxDuration retry should be performed at maxDuration.
			timeToWait := float64(retryDuration) * math.Pow(float64(factor), float64(attempt))
			if maxRetryDuration > 0 {
				timeToWait = math.Min(float64(maxRetryDuration), timeToWait)
			}
			time.Sleep(time.Duration(timeToWait))
		}
	}
	return res, err
}

func getGitTags(refs []*plumbing.Reference) []string {
	var tags []string
	for _, ref := range refs {
		if ref.Name().IsTag() {
			tags = append(tags, ref.Name().Short())
		}
	}
	return tags
}

func (m *nativeGitClient) optimizedLsRemoteCacheKey() string {
	return fmt.Sprintf("ls-remote-optimized|%s|HEAD,heads,tags", m.repoURL)
}

func (m *nativeGitClient) getOptimizedLsRemoteRefs() ([]*plumbing.Reference, error) {
	return m.getRefsFromCacheOrFetch(m.optimizedLsRemoteCacheKey(), "optimized", func() ([]*plumbing.Reference, error) {
		if m.OnLsRemote != nil {
			done := m.OnLsRemote(m.repoURL)
			defer done()
		}

		var refs []*plumbing.Reference
		var refsErr error
		var headRef *plumbing.Reference
		var headErr error
		// Neither remote query depends on the other, so overlap them to avoid
		// holding the cache lock for the sum of both request durations.
		var wg sync.WaitGroup
		wg.Go(func() {
			refs, refsErr = m.runLsRemote("ls-remote", "--heads", "--tags", "--", m.repoURL)
		})
		wg.Go(func() {
			headRef, headErr = m.runTargetedHeadFetch()
		})
		wg.Wait()

		if refsErr != nil {
			return nil, refsErr
		}
		if headErr != nil {
			// A missing remote HEAD does not prevent branch and tag resolution. Keep
			// the non-empty narrowed snapshot and represent HEAD by its absence.
			if errors.Is(headErr, ErrRevisionNotFound) && len(refs) > 0 {
				return refs, nil
			}
			return nil, headErr
		}
		return append(refs, headRef), nil
	})
}

func (m *nativeGitClient) lsRemoteOptimized(revision string) (string, bool, error) {
	if !m.optimizedLsRemoteEnabled {
		return "", false, nil
	}
	// The default resolver must see the complete advertisement before treating a
	// hexadecimal name as a truncated SHA, because it may instead name a ref.
	if IsTruncatedCommitSHA(revision) {
		return "", false, nil
	}

	isHeadRevision := revision == "" || revision == headRevision
	isCoveredFullRef := false
	if strings.HasPrefix(revision, "refs/") {
		refName := plumbing.ReferenceName(revision)
		if !refName.IsBranch() && !refName.IsTag() {
			return "", false, nil
		}
		isCoveredFullRef = true
	}

	refs, err := m.getOptimizedLsRemoteRefs()
	if err != nil {
		if errors.Is(err, ErrRevisionNotFound) && (isHeadRevision || isCoveredFullRef) {
			if revision == "" {
				revision = headRevision
			}
			return "", true, fmt.Errorf("unable to resolve '%s' to a commit SHA: %w", revision, ErrRevisionNotFound)
		}
		return "", false, err
	}
	res, err := m.resolveRevisionWithoutTruncatedSHAFallback(revision, refs)
	if err != nil {
		if isHeadRevision {
			return "", true, err
		}
		// Short names can refer to refs outside the narrowed namespaces. Preserve
		// the full resolver for those cases.
		if !strings.HasPrefix(revision, "refs/") {
			return "", false, nil
		}
		return "", true, err
	}
	return res, true, nil
}

func (m *nativeGitClient) runTargetedHeadFetch() (*plumbing.Reference, error) {
	ctx, cancel := newGitRequestContext(gitClientTimeout)
	defer cancel()

	gitDir, err := os.MkdirTemp("", "argocd-ls-remote-head-")
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary Git directory for HEAD resolution: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(gitDir); err != nil {
			log.Debugf("Failed to remove temporary Git directory for HEAD resolution: %v", err)
		}
	}()

	// git ls-remote cannot combine HEAD with --heads and --tags while retaining
	// protocol v2 server-side narrowing. A dry-run fetch from a fresh bare
	// repository sends a bounded set of HEAD-related ref-prefix values. Git still
	// transfers a pack during a dry-run, so depth limits it to the tip commit and
	// the tree filter omits trees and blobs when the server supports filtering.
	// This runs inside the shared optimized cache fill, so concurrent callers
	// produce one bulk query and one HEAD query per cache refresh.
	initCmd := exec.CommandContext(ctx, "git", "init", "--bare", "--quiet", ".")
	if _, err := m.runCmdOutput(initCmd, runOpts{Dir: gitDir}); err != nil {
		return nil, fmt.Errorf("failed to initialize temporary Git directory for HEAD resolution: %w", err)
	}

	var stderr bytes.Buffer
	out, err := m.runCredentialedCmdOutput(ctx, runOpts{
		Dir:          gitDir,
		Redactor:     repoURLRedactor(m.repoURL),
		StderrWriter: &stderr,
	},
		"--git-dir=.",
		"-c", "protocol.version=2",
		"fetch",
		"--dry-run",
		"--porcelain",
		"--no-tags",
		"--depth=1",
		"--filter=tree:0",
		"--",
		m.repoURL,
		headRevision,
	)
	stderrOutput := stderr.String()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("targeted Git HEAD query timed out after %s: %w", gitClientTimeout, ctxErr)
		}
		if strings.Contains(stderrOutput, "couldn't find remote ref") {
			return nil, fmt.Errorf("targeted Git HEAD query returned no ref: %w", ErrRevisionNotFound)
		}
		return nil, err
	}
	if strings.Contains(stderrOutput, "filtering not recognized by server") {
		log.Warnf("Git server for %s ignored object filtering; targeted HEAD resolution may transfer the full tip tree", SanitizeRepoURL(m.repoURL))
	}
	headRef, err := parseTargetedHeadFetchOutput(out)
	if err != nil {
		return nil, err
	}

	// The fetch output contains the tag object hash when HEAD points to an
	// annotated tag. Peel it to a commit to match the existing go-git resolver.
	peelCmd := exec.CommandContext(ctx, "git", "--git-dir=.", "rev-parse", "--verify", headRef.Hash().String()+"^{commit}")
	peeledOutput, err := m.runCmdOutput(peelCmd, runOpts{Dir: gitDir})
	if err != nil {
		return nil, fmt.Errorf("failed to peel targeted Git HEAD query result: %w", err)
	}
	peeledHash := strings.TrimSpace(peeledOutput)
	if !plumbing.IsHash(peeledHash) {
		return nil, fmt.Errorf("targeted Git HEAD query returned malformed peeled hash: %q", peeledHash)
	}
	return plumbing.NewHashReference(headRevision, plumbing.NewHash(peeledHash)), nil
}

func parseTargetedHeadFetchOutput(out string) (*plumbing.Reference, error) {
	scanner := bufio.NewScanner(strings.NewReader(out))
	var headRef *plumbing.Reference
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 4 || fields[3] != "FETCH_HEAD" || !plumbing.IsHash(fields[2]) {
			return nil, fmt.Errorf("malformed targeted Git HEAD query line: %q", line)
		}
		if headRef != nil {
			return nil, errors.New("targeted Git HEAD query returned multiple refs")
		}
		headRef = plumbing.NewHashReference(headRevision, plumbing.NewHash(fields[2]))
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if headRef == nil {
		return nil, fmt.Errorf("targeted Git HEAD query returned no ref: %w", ErrRevisionNotFound)
	}
	return headRef, nil
}

func (m *nativeGitClient) runLsRemote(args ...string) ([]*plumbing.Reference, error) {
	ctx, cancel := newGitRequestContext(gitClientTimeout)
	defer cancel()

	// ls-remote does not need a local repository. Disable repository discovery so
	// config found under the shared temp directory cannot influence the command.
	args = append([]string{"--git-dir=" + os.DevNull, "-c", "protocol.version=2"}, args...)
	out, err := m.runCredentialedCmdOutput(ctx, runOpts{Dir: os.TempDir(), Redactor: repoURLRedactor(m.repoURL)}, args...)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("git ls-remote timed out after %s: %w", gitClientTimeout, ctxErr)
		}
		return nil, err
	}
	return parseLsRemoteOutput(out)
}

func parseLsRemoteOutput(out string) ([]*plumbing.Reference, error) {
	refsByName := map[plumbing.ReferenceName]*plumbing.Reference{}
	var orderedNames []plumbing.ReferenceName

	addRef := func(ref *plumbing.Reference) {
		name := ref.Name()
		if _, ok := refsByName[name]; !ok {
			orderedNames = append(orderedNames, name)
		}
		refsByName[name] = ref
	}

	scanner := bufio.NewScanner(strings.NewReader(out))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if after, ok := strings.CutPrefix(line, "ref: "); ok {
			targetName, refName, ok := strings.Cut(after, "\t")
			if !ok {
				return nil, fmt.Errorf("malformed ls-remote symbolic ref line: %q", line)
			}
			addRef(plumbing.NewSymbolicReference(plumbing.ReferenceName(refName), plumbing.ReferenceName(targetName)))
			continue
		}

		hash, refName, ok := strings.Cut(line, "\t")
		if !ok || !plumbing.IsHash(hash) {
			return nil, fmt.Errorf("malformed ls-remote ref line: %q", line)
		}
		refName = strings.TrimSuffix(refName, "^{}")
		addRef(plumbing.NewHashReference(plumbing.ReferenceName(refName), plumbing.NewHash(hash)))
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}

	refs := make([]*plumbing.Reference, 0, len(orderedNames))
	for _, name := range orderedNames {
		refs = append(refs, refsByName[name])
	}
	return refs, nil
}

func repoURLRedactor(repoURL string) func(string) string {
	sanitizedRepoURL := SanitizeRepoURL(repoURL)

	replacements := []struct{ old, new string }{
		{repoURL, sanitizedRepoURL},
	}

	// In some cases, the path from the repo URL may get removed, so we need to also redact only the shorter part
	// e.g. GIT_TERMINAL_PROMPT=false git clone https://user@github.com/aprgoproj/argo-cd.git </dev/null
	//      Cloning into 'argo-cd'...
	//      fatal: could not read Password for 'https://user@github.com': terminal prompts disabled
	if u, err := url.Parse(repoURL); err == nil && u.User != nil {
		withUserinfo := u.Scheme + "://" + u.User.String() + "@" + u.Host
		withoutUserinfo := u.Scheme + "://" + u.Host
		replacements = append(replacements, struct{ old, new string }{withUserinfo, withoutUserinfo})

		if _, hasPassword := u.User.Password(); hasPassword {
			// also redact just the username if the password is not present in the output
			userOnly := u.Scheme + "://" + u.User.Username() + "@" + u.Host
			replacements = append(replacements, struct{ old, new string }{userOnly, withoutUserinfo})
		}
	}

	return func(text string) string {
		for _, r := range replacements {
			if r.old != "" && r.old != r.new {
				text = strings.ReplaceAll(text, r.old, r.new)
			}
		}
		return text
	}
}

func (m *nativeGitClient) lsRemote(revision string) (string, error) {
	if IsCommitSHA(revision) {
		return revision, nil
	}

	if res, handled, err := m.lsRemoteOptimized(revision); handled {
		return res, err
	} else if err != nil {
		log.Debugf("optimized ls-remote failed for revision '%s', falling back to default resolver: %v", revision, err)
	}

	refs, err := m.getRefs()
	if err != nil {
		return "", fmt.Errorf("failed to list refs: %w", err)
	}

	return m.resolveRevision(revision, refs)
}

func (m *nativeGitClient) resolveRevision(revision string, refs []*plumbing.Reference) (string, error) {
	return m.resolveRevisionWithOptions(revision, refs, true)
}

func (m *nativeGitClient) resolveRevisionWithoutTruncatedSHAFallback(revision string, refs []*plumbing.Reference) (string, error) {
	return m.resolveRevisionWithOptions(revision, refs, false)
}

func (m *nativeGitClient) resolveRevisionWithOptions(revision string, refs []*plumbing.Reference, allowTruncatedSHAFallback bool) (string, error) {
	if revision == "" {
		revision = headRevision
	}

	maxV, err := versions.MaxVersion(revision, getGitTags(refs), m.tagPrefix)
	if err == nil {
		revision = maxV
	}

	// refToHash keeps a maps of remote refs to their hash
	// (e.g. refs/heads/master -> a67038ae2e9cb9b9b16423702f98b41e36601001)
	refToHash := make(map[string]string)

	// refToResolve remembers ref name of the supplied revision if we determine the revision is a
	// symbolic reference (like HEAD), in which case we will resolve it from the refToHash map
	refToResolve := ""

	// A remote can carry a branch literally named "HEAD" alongside the symbolic HEAD. Git follows the
	// symbolic ref, so "HEAD" must not resolve to refs/heads/HEAD. HEAD is the only advertised ref
	// living outside refs/, so it is also the only revision whose short name match can be outranked by
	// a later ref; shortMatch defers that decision. Every other revision still resolves on first match.
	mayShadowHead := revision == "HEAD"
	shortMatch := ""

	isShortRef := IsShortRef(revision)
	log.Debugf("Attempting to resolve revision '%s' (is short ref: %t)", revision, isShortRef)

	for _, ref := range refs {
		refName := ref.Name().String()
		hash := ref.Hash().String()
		if ref.Type() == plumbing.HashReference {
			refToHash[refName] = hash
		}
		// log.Debugf("%s\t%s", hash, refName)
		if (isShortRef && ref.Name().Short() == revision) || refName == revision {
			if ref.Type() == plumbing.HashReference {
				// No other ref can carry this exact name, so nothing later in the listing can outrank
				// it - not even a symbolic reference, which would have to be this very ref.
				if refName == revision || !mayShadowHead {
					log.Debugf("revision '%s' resolved to '%s'", revision, hash)
					return hash, nil
				}
				if shortMatch == "" {
					shortMatch = hash
				}
			}
			if ref.Type() == plumbing.SymbolicReference {
				refToResolve = ref.Target().String()
			}
		}
	}

	if refToResolve != "" {
		// If refToResolve is non-empty, we are resolving symbolic reference (e.g. HEAD).
		// It should exist in our refToHash map
		if hash, ok := refToHash[refToResolve]; ok {
			log.Debugf("symbolic reference '%s' (%s) resolved to '%s'", revision, refToResolve, hash)
			return hash, nil
		}
	}

	if shortMatch != "" {
		log.Debugf("revision '%s' resolved to '%s'", revision, shortMatch)
		return shortMatch, nil
	}

	// We support the ability to use a truncated commit-SHA (e.g. first 7 characters of a SHA)
	if allowTruncatedSHAFallback && IsTruncatedCommitSHA(revision) {
		log.Debugf("revision '%s' assumed to be commit sha", revision)
		return revision, nil
	}

	// If we get here, revision string had non hexadecimal characters (indicating its a branch, tag,
	// or symbolic ref) and we were unable to resolve it to a commit SHA.
	return "", fmt.Errorf("unable to resolve '%s' to a commit SHA: %w", revision, ErrRevisionNotFound)
}

// CommitSHA returns current commit sha from `git rev-parse HEAD`
func (m *nativeGitClient) CommitSHA(ctx context.Context) (string, error) {
	out, err := m.runCmd(ctx, "rev-parse", headRevision)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// RevisionMetadata returns the meta-data for the commit
func (m *nativeGitClient) RevisionMetadata(ctx context.Context, revision string) (*RevisionMetadata, error) {
	out, err := m.runCmd(ctx, "show", "-s", "--format=%H%n%an <%ae>%n%at%n%B", revision)
	if err != nil {
		return nil, err
	}
	segments := strings.SplitN(out, "\n", 4)
	if len(segments) != 4 {
		return nil, fmt.Errorf("expected 4 segments, got %v", segments)
	}
	commitSHA := segments[0]
	author := segments[1]
	authorDateUnixTimestamp, _ := strconv.ParseInt(segments[2], 10, 64)
	message := strings.TrimSpace(segments[3])

	cmd := exec.CommandContext(ctx, "git", "interpret-trailers", "--parse")
	cmd.Stdin = strings.NewReader(message)
	out, err = m.runCmdOutput(cmd, runOpts{})
	if err != nil {
		return nil, fmt.Errorf("failed to interpret trailers for revision %q in repo %q: %w", revision, SanitizeRepoURL(m.repoURL), err)
	}
	relatedCommits, _ := GetReferences(log.WithFields(log.Fields{"repo": m.repoURL, "revision": revision}), out)

	tags, err := m.remoteTagsPointingAt(commitSHA)
	if err != nil {
		// Shallow and partial clones have no local tag refs, so the remote ref list is
		// preferred. Without it, fall back to the tags present in the local clone.
		log.Debugf("Failed to list remote tags for revision %q in repo %q, falling back to local tags: %v", revision, SanitizeRepoURL(m.repoURL), err)
		out, err = m.runCmd(ctx, "tag", "--points-at", revision)
		if err != nil {
			return nil, err
		}
		tags = strings.Fields(out)
	}

	return &RevisionMetadata{
		Author:     author,
		Date:       time.Unix(authorDateUnixTimestamp, 0),
		Tags:       tags,
		Message:    message,
		References: relatedCommits,
	}, nil
}

// remoteTagsPointingAt returns the sorted names of the remote tags that point at commitSHA. It
// reads the remote ref list, in which annotated tags are already peeled to their commit, so it
// needs no tag refs or objects in the local clone.
func (m *nativeGitClient) remoteTagsPointingAt(commitSHA string) ([]string, error) {
	refs, err := m.getTagRefs()
	if err != nil {
		return nil, err
	}

	tags := []string{}
	for _, ref := range refs {
		if ref.Type() == plumbing.HashReference && ref.Name().IsTag() && ref.Hash().String() == commitSHA {
			tags = append(tags, ref.Name().Short())
		}
	}
	sort.Strings(tags)
	return tags, nil
}

// getTagRefs returns a remote ref list that includes all tags. With optimized ls-remote enabled it
// reuses the ref list that revision resolution cached, and on a cache miss lists only tags, so it
// never starts the HEAD fetch that getOptimizedLsRemoteRefs runs.
func (m *nativeGitClient) getTagRefs() ([]*plumbing.Reference, error) {
	if !m.optimizedLsRemoteEnabled {
		return m.getRefs()
	}
	if m.gitRefCache != nil && m.loadRefFromCache {
		var refs []*plumbing.Reference
		if _, err := m.gitRefCache.GetGitReferences(m.optimizedLsRemoteCacheKey(), &refs); err == nil && len(refs) > 0 {
			return refs, nil
		}
	}
	refs, err := func() ([]*plumbing.Reference, error) {
		if m.OnLsRemote != nil {
			done := m.OnLsRemote(m.repoURL)
			defer done()
		}
		return m.runLsRemote("ls-remote", "--tags", "--", m.repoURL)
	}()
	if err != nil {
		log.Debugf("ls-remote --tags failed while listing tags, falling back to default ref list: %v", err)
		return m.getRefs()
	}
	return refs, nil
}

func truncate(str string) string {
	if utf8.RuneCountInString(str) > 100 {
		return string([]rune(str)[0:97]) + "..."
	}
	return str
}

var shaRegex = regexp.MustCompile(`^[0-9a-f]{5,40}$`)

// GetReferences extracts related commit metadata from the commit message trailers. If referenced commit
// metadata is present, we return a slice containing a single metadata object. If no related commit metadata is found,
// we return a nil slice.
//
// If a trailer fails validation, we log an error and skip that trailer. We truncate the trailer values to 100
// characters to avoid excessively long log messages.
//
// We also return the commit message body with all valid Argocd-reference-commit-* trailers removed.
func GetReferences(logCtx *log.Entry, commitMessageBody string) ([]RevisionReference, string) {
	unrelatedLines := strings.Builder{}
	var relatedCommit CommitMetadata
	scanner := bufio.NewScanner(strings.NewReader(commitMessageBody))
	for scanner.Scan() {
		line := scanner.Text()
		updated := updateCommitMetadata(logCtx, &relatedCommit, line)
		if !updated {
			unrelatedLines.WriteString(line + "\n")
		}
	}
	var relatedCommits []RevisionReference
	if relatedCommit != (CommitMetadata{}) {
		relatedCommits = append(relatedCommits, RevisionReference{
			Commit: &relatedCommit,
		})
	}
	return relatedCommits, unrelatedLines.String()
}

// updateCommitMetadata checks if the line is a valid Argocd-reference-commit-* trailer. If so, it updates
// the relatedCommit object and returns true. If the line is not a valid trailer, it returns false.
func updateCommitMetadata(logCtx *log.Entry, relatedCommit *CommitMetadata, line string) bool {
	if !strings.HasPrefix(line, "Argocd-reference-commit-") {
		return false
	}
	parts := strings.SplitN(line, ": ", 2)
	if len(parts) != 2 {
		return false
	}
	trailerKey := parts[0]
	trailerValue := parts[1]
	switch trailerKey {
	case "Argocd-reference-commit-repourl":
		_, err := url.Parse(trailerValue)
		if err != nil {
			logCtx.Errorf("failed to parse repo URL %q: %v", truncate(trailerValue), err)
			return false
		}
		relatedCommit.RepoURL = trailerValue
	case "Argocd-reference-commit-author":
		address, err := mail.ParseAddress(trailerValue)
		if err != nil || address == nil {
			logCtx.Errorf("failed to parse author email %q: %v", truncate(trailerValue), err)
			return false
		}
		relatedCommit.Author = *address
	case "Argocd-reference-commit-date":
		// Validate that it's the correct date format.
		t, err := time.Parse(time.RFC3339, trailerValue)
		if err != nil {
			logCtx.Errorf("failed to parse date %q with RFC3339 format: %v", truncate(trailerValue), err)
			return false
		}
		relatedCommit.Date = t.Format(time.RFC3339)
	case "Argocd-reference-commit-subject":
		relatedCommit.Subject = trailerValue
	case "Argocd-reference-commit-body":
		body := ""
		err := json.Unmarshal([]byte(trailerValue), &body)
		if err != nil {
			logCtx.Errorf("failed to parse body %q as JSON: %v", truncate(trailerValue), err)
			return false
		}
		relatedCommit.Body = body
	case "Argocd-reference-commit-sha":
		if !shaRegex.MatchString(trailerValue) {
			logCtx.Errorf("invalid commit SHA %q in trailer %s: must be a lowercase hex string 5-40 characters long", truncate(trailerValue), trailerKey)
			return false
		}
		relatedCommit.SHA = trailerValue
	default:
		return false
	}
	return true
}

// VerifyCommitSignature Runs verify-commit on a given revision and returns the output
//
// Deprecated: To be removed in the next major version when Signature verification is replaced with Source Integrity.
func (m *nativeGitClient) VerifyCommitSignature(ctx context.Context, revision string) (string, error) {
	cmd := m.cmdWithGPG(ctx, "git-verify-wrapper.sh", revision)
	out, err := m.runCmdOutput(cmd, runOpts{})
	if err != nil {
		log.Errorf("error verifying commit signature: %v", err)
		return "", errors.New("permission denied")
	}
	return out, nil
}

type (
	GPGVerificationResult string
	RevisionSignatureInfo struct {
		Revision           string
		VerificationResult GPGVerificationResult
		SignatureKeyID     string
		Date               string
		AuthorIdentity     string
		Subject            string
	}
)

const (
	GPGVerificationResultGood             GPGVerificationResult = "signed"                         // All good
	GPGVerificationResultBad              GPGVerificationResult = "bad signature"                  // Not able to cryptographically verify signature
	GPGVerificationResultUntrusted        GPGVerificationResult = "signed with untrusted key"      // The trust level of the key in the gpg keyring is not sufficient
	GPGVerificationResultExpiredSignature GPGVerificationResult = "expired signature"              // Signature have expired
	GPGVerificationResultExpiredKey       GPGVerificationResult = "signed with expired key"        // Signed with a key expired at the time of the signing
	GPGVerificationResultRevokedKey       GPGVerificationResult = "signed with revoked key"        // Signed with a key that is revoked
	GPGVerificationResultMissingKey       GPGVerificationResult = "signed with key not in keyring" // The key used to sign was not added to the gpg keyring
	GPGVerificationResultUnsigned         GPGVerificationResult = "unsigned"                       // Commit it not signed at all
)

func gpgVerificationFromGpgCode(gpgCode string) (GPGVerificationResult, error) {
	// GPG code presented by `git verify-tag --raw`
	// https://github.com/gpg/gnupg/blob/master/doc/DETAILS#general-status-codes
	switch gpgCode {
	case "GOODSIG":
		return GPGVerificationResultGood, nil
	case "BADSIG":
		return GPGVerificationResultBad, nil
	case "EXPSIG":
		return GPGVerificationResultExpiredSignature, nil
	case "EXPKEYSIG":
		return GPGVerificationResultExpiredKey, nil
	case "REVKEYSIG":
		return GPGVerificationResultRevokedKey, nil
	case "ERRSIG":
		return GPGVerificationResultMissingKey, nil
	default:
		return "", fmt.Errorf("unable to parse VerificationResult from '%s'", gpgCode)
	}
}

func gpgVerificationFromGitRevParse(oneLetter string) (GPGVerificationResult, error) {
	// The letters each represent a given verification result, as output by git rev-parse pretty format.
	// See PRETTY FORMAT in git-rev-list(1) for more information.
	// https://github.com/git/git/blob/5e6e4854e086ba0025bc7dc11e6b475c92a2f556/gpg-interface.c#L188
	switch oneLetter {
	case "G":
		return GPGVerificationResultGood, nil
	case "B":
		return GPGVerificationResultBad, nil
	case "U":
		return GPGVerificationResultUntrusted, nil
	case "X":
		return GPGVerificationResultExpiredSignature, nil
	case "Y":
		return GPGVerificationResultExpiredKey, nil
	case "R":
		return GPGVerificationResultRevokedKey, nil
	case "E":
		return GPGVerificationResultMissingKey, nil
	case "N":
		return GPGVerificationResultUnsigned, nil
	default:
		return "", fmt.Errorf("unable to parse VerificationResult from '%s'", oneLetter)
	}
}

var gpgKeyIdRegexp = regexp.MustCompile("[0-9a-zA-Z]{16}")

// hasLocalRef reports whether the given fully-qualified ref (e.g. "refs/tags/v1")
// is present in the local repository. `git show-ref --verify --quiet` exits 0
// when present and non-zero when missing; we treat any error as "missing".
func (m *nativeGitClient) hasLocalRef(ctx context.Context, ref string) bool {
	cmd := exec.CommandContext(ctx, "git", "show-ref", "--verify", "--quiet", ref)
	_, err := m.runCmdOutput(cmd, runOpts{SkipErrorLogging: true})
	return err == nil
}

// ensureLocalTagRef materializes refs/tags/<tagRevision> from the remote when
// it isn't already in the local refdb. Partial-clone fetches intentionally
// omit --tags to avoid an expensive full ref advertisement, so tag refs
// referenced by callers like signature verification can be absent. The
// targeted refspec + --no-tags keeps the network cost to a single tag.
func (m *nativeGitClient) ensureLocalTagRef(ctx context.Context, tagRevision string) error {
	ref := "refs/tags/" + tagRevision
	if m.hasLocalRef(ctx, ref) {
		return nil
	}
	args := []string{"fetch", "--no-tags", "origin", ref + ":" + ref}
	if m.IsRevisionPresent(ctx, "HEAD") {
		args = append(args, "--negotiation-tip=HEAD")
	}
	return m.runCredentialedCmd(ctx, args...)
}

func (m *nativeGitClient) tagSignature(ctx context.Context, tagRevision string) (*RevisionSignatureInfo, error) {
	const zeroByte = "\x00"
	const gitFormatZeroByte = "%00"

	// On partial clones, fetches skip --tags so refs/tags/<x> may be missing.
	// Fault it in before reading from the local refdb. A fetch failure here
	// is non-fatal: the subsequent for-each-ref will report "no tag found"
	// with the caller-friendly error path below.
	if err := m.ensureLocalTagRef(ctx, tagRevision); err != nil {
		log.Debugf("failed to fault-in tag ref %q before signature lookup: %v", tagRevision, err)
	}
	// Unlike for commits, there is no elegant way to slurp all signature info for tag. So this extracts details needed
	// for RevisionSignatureInfo from 2 different git invocations.
	cmd := m.cmdWithGPG(ctx, "git", "for-each-ref", "refs/tags/"+tagRevision, `--format=%(taggerdate:rfc2822)`+gitFormatZeroByte+`%(taggername) %(taggeremail)`+gitFormatZeroByte+`%(subject)`)
	tagOut, err := m.runCmdOutput(cmd, runOpts{})
	if err != nil {
		return nil, err
	}
	if tagOut == "" {
		return nil, fmt.Errorf("no tag found: %q", tagRevision)
	}
	tagInfo := strings.SplitN(tagOut, zeroByte, 3)
	if len(tagInfo) != 3 {
		return nil, fmt.Errorf("failed to parse tag %q for revisions %q", tagOut, tagRevision)
	}

	cmd = m.cmdWithGPG(ctx, "git", "verify-tag", "refs/tags/"+tagRevision, "--raw")
	tagGpgOut, err := m.runCmdOutput(cmd, runOpts{
		CaptureStderr:    true, // The structured --raw output is printed to stderr only
		SkipErrorLogging: true, // Unsigned returns rc=1
	})
	status, keyId, err := evaluateGpgSignStatus(err, tagGpgOut)
	if err != nil {
		return nil, fmt.Errorf("gpg failed verifying git tag %q: %s", tagRevision, err.Error())
	}
	info, err := validateRevisionSignatureInfo(&RevisionSignatureInfo{
		Revision:           tagRevision,
		VerificationResult: status,
		SignatureKeyID:     keyId,
		Date:               tagInfo[0],
		AuthorIdentity:     tagInfo[1],
		Subject:            tagInfo[2],
	})
	if err != nil {
		return nil, fmt.Errorf("failed building revision gpg signature info for tag %q: %s", tagRevision, err.Error())
	}
	return info, err
}

func evaluateGpgSignStatus(cmdErr error, tagGpgOut string) (result GPGVerificationResult, keyId string, err error) {
	if cmdErr != nil {
		// Commit is not signed
		if tagGpgOut == "error: no signature found" {
			return GPGVerificationResultUnsigned, "", nil
		}

		// Parse the output to extract info, ERRSIG causes `rc!=0`
		if !strings.Contains(tagGpgOut, "[GNUPG:] ERRSIG ") {
			return "", "", cmdErr
		}
	}

	// https://github.com/gpg/gnupg/blob/master/doc/DETAILS#general-status-codes
	re := regexp.MustCompile(`\[GNUPG:] (GOODSIG|BADSIG|EXPSIG|EXPKEYSIG|REVKEYSIG|ERRSIG) ([0-9A-F]+) `)
	for line := range strings.Lines(tagGpgOut) {
		match := re.FindAllStringSubmatch(line, -1)
		switch len(match) {
		case 0:
			continue
		case 1:
			result, err := gpgVerificationFromGpgCode(match[0][1])
			if err != nil {
				return "", "", err
			}
			return result, match[0][2], nil
		default:
			return "", "", fmt.Errorf("too many matches parsing line %q", line)
		}
	}

	return "", "", fmt.Errorf("unexpected `git verify-tag --raw` output: %q", tagGpgOut)
}

func (m *nativeGitClient) LsSignatures(ctx context.Context, unresolvedRevision string, deep bool) ([]RevisionSignatureInfo, string, error) {
	if deep {
		shallow, err := m.isShallowRepo(ctx)
		if err != nil {
			return nil, "", fmt.Errorf("failed listing signatures: %w", err)
		}
		if shallow {
			return nil, "", errors.New("shallow repository lacks history required for deep signature verification, use full clone")
		}
	}

	legacyVerification := ""

	// Resolve eventual semantic tag constraint before annotated tag detection
	if versions.IsConstraint(unresolvedRevision) {
		resolvedRevision, err := m.resolveSemverRevisionForSignature(ctx, unresolvedRevision)
		if err != nil {
			return nil, "", err
		}
		unresolvedRevision = resolvedRevision
	}
	// LsRefs, ensureLocalTagRef and tagSignature take short tag names. Object lookups keep the
	// qualified name: a tag named after a commit SHA would otherwise resolve to the commit.
	tagName := strings.TrimPrefix(unresolvedRevision, "refs/tags/")

	// Partial-clone fetches omit --tags, so an annotated-tag revision may have no
	// local ref here: VerifyCommitSignature would run against an unknown name and
	// IsAnnotatedTag would return false, silently verifying the commit's signature
	// instead of the tag's. When the name doesn't resolve locally, fault the tag
	// ref in before either check. Failure is non-fatal: for branch/SHA revisions
	// there is no such tag and the checks below behave as before.
	if m.isPartialClone() && !m.resolvesLocally(unresolvedRevision) {
		// Sparse fetches are SHA-only, so branch names have no local ref either: only fault in names the
		// cached ls-remote lists as tags (or when it fails), not branches.
		if refs, err := m.LsRefs(); err != nil || slices.Contains(refs.Tags, tagName) {
			if err := m.ensureLocalTagRef(ctx, tagName); err != nil {
				log.Debugf("failed to fault-in tag ref %q before signature verification: %v", tagName, err)
			}
		}
	}

	legacyVerification, err := m.VerifyCommitSignature(ctx, unresolvedRevision)
	if err != nil {
		return nil, "", err
	}

	var signatures []RevisionSignatureInfo
	if m.IsAnnotatedTag(ctx, unresolvedRevision) {
		signature, err := m.tagSignature(ctx, tagName)
		if err != nil {
			return nil, "", err
		}
		signatures = append(signatures, *signature)

		// Check just the annotated tag
		if !deep {
			return signatures, legacyVerification, nil
		}
	}

	commitSignaturesRawOut, err := m.listRawSignatures(ctx, deep)
	if err != nil {
		return nil, "", err
	}

	const zeroByte = "\x00"

	// Final LF will be cut by executil
	for line := range strings.SplitSeq(commitSignaturesRawOut, "\n") {
		if line == "" {
			continue
		}

		r := strings.SplitN(line, zeroByte, 6)

		if len(r) < 6 {
			return nil, "", fmt.Errorf("invalid rev-list output for %q (fields=%d)", unresolvedRevision, len(r))
		}

		revision := r[0]
		result, err := gpgVerificationFromGitRevParse(r[1])
		if err != nil {
			return nil, "", err
		}
		signatureInfo, err := validateRevisionSignatureInfo(&RevisionSignatureInfo{
			Revision:           revision,
			VerificationResult: result,
			SignatureKeyID:     r[2],
			Date:               r[3],
			AuthorIdentity:     r[4],
			Subject:            r[5],
		})
		if err != nil {
			return nil, "", fmt.Errorf("failed building revision gpg signature info for %q at %q: %s", unresolvedRevision, revision, err.Error())
		}
		signatures = append(signatures, *signatureInfo)
	}

	return signatures, legacyVerification, nil
}

func (m *nativeGitClient) resolveSemverRevisionForSignature(ctx context.Context, constraint string) (string, error) {
	resolve := func(refs []*plumbing.Reference) (string, error) {
		return versions.MaxVersion(constraint, getGitTags(refs), m.tagPrefix)
	}
	validate := func(resolvedRevision string, refs []*plumbing.Reference) (string, error) {
		resolvedSHA, err := m.resolveRevisionWithoutTruncatedSHAFallback(resolvedRevision, refs)
		if err != nil {
			return "", err
		}
		checkedOutSHA, err := m.CommitSHA(ctx)
		if err != nil {
			return "", fmt.Errorf("failed to read checked out commit while verifying semantic version constraint %q: %w", constraint, err)
		}
		if resolvedSHA != checkedOutSHA {
			return "", fmt.Errorf("semantic version constraint %q resolved to tag %q at %s, but the checked out commit is %s", constraint, resolvedRevision, resolvedSHA, checkedOutSHA)
		}
		return resolvedRevision, nil
	}

	if m.optimizedLsRemoteEnabled {
		refs, err := m.getOptimizedLsRemoteRefs()
		if err == nil {
			resolvedRevision, resolveErr := resolve(refs)
			if resolveErr == nil {
				return validate(resolvedRevision, refs)
			}
			err = resolveErr
		}
		log.Debugf("optimized ls-remote failed to resolve semantic version constraint %q for signature verification, falling back to default resolver: %v", constraint, err)
	}

	refs, err := m.getRefs()
	if err != nil {
		return "", err
	}
	resolvedRevision, err := resolve(refs)
	if err != nil {
		return "", err
	}
	if m.optimizedLsRemoteEnabled {
		return validate(resolvedRevision, refs)
	}
	return resolvedRevision, nil
}

// validateRevisionSignatureInfo makes sure the RevisionSignatureInfo is valid
func validateRevisionSignatureInfo(info *RevisionSignatureInfo) (*RevisionSignatureInfo, error) {
	if info.Revision == "" {
		return nil, errors.New("no revision specified")
	}
	if info.Date == "" {
		return nil, errors.New("no date specified")
	}
	if info.AuthorIdentity == "" {
		return nil, errors.New("no author specified")
	}
	// Unsigned have no key ID, other states must have key ID
	if info.VerificationResult == GPGVerificationResultUnsigned {
		if info.SignatureKeyID != "" {
			return nil, fmt.Errorf("a gpg signing key id %q specified for unsigned commit", info.SignatureKeyID)
		}
	} else {
		if !gpgKeyIdRegexp.MatchString(info.SignatureKeyID) {
			return nil, fmt.Errorf("invalid gpg signing key %q", info.SignatureKeyID)
		}
	}

	return info, nil
}

// returns raw output of the git rev-list command with zero byte separated fields
func (m *nativeGitClient) listRawSignatures(ctx context.Context, deep bool) (string, error) {
	revisionSha, err := m.CommitSHA(ctx)
	if err != nil {
		return "", err
	}

	// This is using a two-step approach to solve the following problem: find all ancestors of a given revision in git history DAG,
	// stopping on a signed seal commit, or an init commit. Note there might be multiple seal commits that separate the revision
	// form init commit in case the history merged past the most recent seal commit.
	//
	// 1) Find all seal commits based on the trailer in their message. This searches the entire git history, which is unnecessary,
	//    but there does not seem to be a decent way to stop on the most recent seal commits in each branch with a single git invocation.
	//    Found commits are later eliminated to the correctly signed and trusted ones - this is to make sure that unsigned
	//    or untrusted commits with a seal trailer do not stop the history verification.
	// 2) Find all the ancestor commits from the given revision stopping on any of the identified seal commits.

	// See git-rev-list(1) for description of the format string

	var commitFilterArgs []string
	if deep {
		// Find all seal commits with their signing indicator
		cmd := m.cmdWithGPG(ctx, "git", "rev-list", `--pretty=format:%G?,%H`, "--no-commit-header", "--grep=Argocd-gpg-seal:", "--regexp-ignore-case", revisionSha)
		sealCommitsRawOut, err := m.runCmdOutput(cmd, runOpts{})
		if err != nil {
			return "", err
		}

		commitFilterArgs, err = m.getSealRevListFilter(ctx, revisionSha, sealCommitsRawOut)
		if err != nil {
			return "", err
		}
	} else {
		// List only the one revision - no seal commit search done
		commitFilterArgs = []string{revisionSha, "-1", "--"}
	}

	const gitPrettyFormatZeroByte = "%x00"

	// Find all commits until the criteria, including
	lsArgs := append([]string{"rev-list", `--pretty=format:%H` + gitPrettyFormatZeroByte + `%G?` + gitPrettyFormatZeroByte + `%GK` + gitPrettyFormatZeroByte + `%aD` + gitPrettyFormatZeroByte + `%an <%ae>` + gitPrettyFormatZeroByte + `%s`, "--no-commit-header"}, commitFilterArgs...)
	commitSignaturesRawOut, err := m.runCmdOutput(m.cmdWithGPG(ctx, "git", lsArgs...), runOpts{})
	if err != nil {
		return "", err
	}
	return commitSignaturesRawOut, nil
}

// getSealRevListFilter create arguments for `git rev-list` to search the history all the way until the seal commits found.
func (m *nativeGitClient) getSealRevListFilter(ctx context.Context, revision string, sealCommitsRawOut string) ([]string, error) {
	// Keep only seal commits with a valid signature
	var sealCommits []string
	for line := range strings.SplitSeq(sealCommitsRawOut, "\n") {
		if strings.HasPrefix(line, "G,") {
			sealCommits = append(sealCommits, line[2:])
		}
	}
	sealCommitsLen := len(sealCommits)
	log.Debugf("Found %d seal commits for %s", sealCommitsLen, revision)

	// No (correctly signed) seal commits found - verify all ancestry
	if sealCommitsLen == 0 {
		return []string{revision, "--"}, nil
	}

	// Resolve, in case revision is not a commit number
	sha, err := m.CommitSHA(ctx)
	if err != nil {
		return nil, err
	}
	if sha == sealCommits[0] {
		// Currently on seal commit - verify just this one
		return []string{revision, "-1", "--"}, nil
	}

	// Some seal commits in history - filter until those
	return append([]string{"--boundary", revision, "--not"}, sealCommits...), nil
}

// resolvesLocally reports whether the revision resolves to an object already
// present in the local repository. GIT_NO_LAZY_FETCH=1 prevents partial clone
// repos from triggering an uncredentialed network round-trip to the promisor
// remote, which can hang or time out.
func (m *nativeGitClient) resolvesLocally(revision string) bool {
	cmd := exec.CommandContext(context.Background(), "git", "cat-file", "-t", revision)
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=1")
	_, err := m.runCmdOutput(cmd, runOpts{SkipErrorLogging: true})
	return err == nil
}

// IsAnnotatedTag returns true if the revision is an annotated tag existing in the repository, and false for everything else.
// GIT_NO_LAZY_FETCH=1 prevents partial clone repos from triggering an
// uncredentialed lazy fetch when the object is not present locally.
func (m *nativeGitClient) IsAnnotatedTag(ctx context.Context, revision string) bool {
	cmd := exec.CommandContext(ctx, "git", "cat-file", "-t", revision)
	cmd.Env = append(cmd.Env, "GIT_NO_LAZY_FETCH=1")
	out, err := m.runCmdOutput(cmd, runOpts{SkipErrorLogging: true})
	// a lightweight tag returns "commit" - makes sense in the git world
	if err == nil && out == "tag" {
		return true
	}
	return false
}

// ChangedFiles returns a list of files changed between two revisions
func (m *nativeGitClient) ChangedFiles(ctx context.Context, revision string, targetRevision string) ([]string, error) {
	if revision == targetRevision {
		return []string{}, nil
	}

	if !IsCommitSHA(revision) || !IsCommitSHA(targetRevision) {
		return []string{}, errors.New("invalid revision provided, must be SHA")
	}

	// --no-renames: rename detection reads blob contents, which on a partial clone
	// triggers an uncredentialed lazy fetch. It also reports both old and new paths.
	out, err := m.runCmd(ctx, "diff", "--name-only", "--no-renames", fmt.Sprintf("%s..%s", revision, targetRevision))
	if err != nil {
		return nil, fmt.Errorf("failed to diff %s..%s: %w", revision, targetRevision, err)
	}

	if out == "" {
		return []string{}, nil
	}

	files := strings.Split(out, "\n")
	return files, nil
}

var trailerKeyRegex = regexp.MustCompile(`^[A-Za-z0-9-]+$`)

// FindCommitWithTrailer returns the SHA of the newest commit that is reachable from revision but not from
// sinceRevision and carries a trailer with the given key and value
func (m *nativeGitClient) FindCommitWithTrailer(ctx context.Context, sinceRevision string, revision string, key string, value string) (string, error) {
	if !IsCommitSHA(sinceRevision) || !IsCommitSHA(revision) {
		return "", errors.New("invalid revision provided, must be SHA")
	}
	if !trailerKeyRegex.MatchString(key) {
		return "", fmt.Errorf("invalid trailer key %q", key)
	}
	if value == "" {
		return "", errors.New("trailer value must not be empty")
	}

	format := "--format=%H %(trailers:key=" + key + ",valueonly,unfold,separator=%x1F)"
	out, err := m.runCmd(ctx, "log", format, fmt.Sprintf("%s..%s", sinceRevision, revision))
	if err != nil {
		return "", fmt.Errorf("failed to list commits in %s..%s: %w", sinceRevision, revision, err)
	}

	for line := range strings.SplitSeq(out, "\n") {
		sha, values, _ := strings.Cut(line, " ")
		if slices.Contains(strings.Split(values, "\x1f"), value) {
			return sha, nil
		}
	}
	return "", nil
}

// config runs a git config command.
func (m *nativeGitClient) config(ctx context.Context, args ...string) (string, error) {
	args = append([]string{"config"}, args...)
	out, err := m.runCmd(ctx, args...)
	if err != nil {
		return out, fmt.Errorf("failed to run git config: %w", err)
	}
	return out, nil
}

// SetAuthor sets the author name and email in the git configuration.
func (m *nativeGitClient) SetAuthor(ctx context.Context, name, email string) (string, error) {
	ctx = context.WithoutCancel(ctx)
	if name != "" {
		out, err := m.config(ctx, "--local", "user.name", name)
		if err != nil {
			return out, err
		}
	}
	if email != "" {
		out, err := m.config(ctx, "--local", "user.email", email)
		if err != nil {
			return out, err
		}
	}
	return "", nil
}

// CheckoutOrOrphan checks out the branch. If the branch does not exist, it creates an orphan branch.
func (m *nativeGitClient) CheckoutOrOrphan(ctx context.Context, branch string, submoduleEnabled bool) (string, error) {
	ctx = context.WithoutCancel(ctx)
	out, err := m.Checkout(ctx, branch, submoduleEnabled, true)
	if err != nil {
		// If the branch doesn't exist, create it as an orphan branch.
		if !strings.Contains(err.Error(), "did not match any file(s) known to git") {
			return out, fmt.Errorf("failed to checkout branch: %w", err)
		}
		out, err = m.runCmd(ctx, "switch", "--orphan", branch)
		if err != nil {
			return out, fmt.Errorf("failed to create orphan branch: %w", err)
		}

		// Make an empty initial commit.
		out, err = m.runCmd(ctx, "commit", "--allow-empty", "-m", "Initial commit for "+branch)
		if err != nil {
			return out, fmt.Errorf("failed to commit initial commit: %w", err)
		}

		// Push the commit.
		err = m.runCredentialedCmd(ctx, "push", "origin", branch)
		if err != nil {
			return "", fmt.Errorf("failed to push to branch: %w", err)
		}
	}
	return "", nil
}

// CheckoutOrNew checks out the given branch. If the branch does not exist, it creates an empty branch based on
// the base branch.
func (m *nativeGitClient) CheckoutOrNew(ctx context.Context, branch, base string, submoduleEnabled bool) (string, error) {
	ctx = context.WithoutCancel(ctx)
	out, err := m.Checkout(ctx, branch, submoduleEnabled, true)
	if err != nil {
		if !strings.Contains(err.Error(), "did not match any file(s) known to git") {
			return out, fmt.Errorf("failed to checkout branch: %w", err)
		}
		// If the branch does not exist, create any empty branch based on the sync branch
		// First, checkout the sync branch.
		out, err = m.Checkout(ctx, base, submoduleEnabled, true)
		if err != nil {
			return out, fmt.Errorf("failed to checkout sync branch: %w", err)
		}

		out, err = m.runCmd(ctx, "checkout", "-b", branch)
		if err != nil {
			return out, fmt.Errorf("failed to create branch: %w", err)
		}
	}
	return "", nil
}

// Commit stages all changes and creates a single commit. If signingKeyID is
// non-empty, the commit is GPG-signed with that key from the shared GNUPGHOME;
// the key's passphrase, if any, must already be cached in gpg-agent so gpg can
// sign non-interactively.
func (m *nativeGitClient) Commit(message, signingKeyID string) (string, error) {
	ctx := context.Background()
	if out, err := m.runCmd(ctx, "add", "."); err != nil {
		return out, fmt.Errorf("failed to add files: %w", err)
	}

	if signingKeyID == "" {
		out, err := m.runCmd(ctx, "commit", "-m", message)
		if err != nil {
			if strings.Contains(out, "nothing to commit, working tree clean") {
				return out, nil
			}
			return out, fmt.Errorf("failed to commit: %w", err)
		}
		return out, nil
	}

	// Signed commit: configure the signing key on this invocation only (no
	// persistent git config writes) and route through cmdWithGPG so gpg sees
	// the configured GNUPGHOME.
	args := []string{
		"-c", "user.signingkey=" + signingKeyID,
		"-c", "commit.gpgsign=true",
		"commit", "-m", message,
	}
	cmd := m.cmdWithGPG(ctx, "git", args...)
	out, err := m.runCmdOutput(cmd, runOpts{})
	if err != nil {
		// Unlike the unsigned path we do NOT swallow "nothing to commit": a
		// signed commit is only requested when we expect a real change, and
		// silently returning would leave the caller verifying the signature of
		// a stale HEAD it never created.
		return out, fmt.Errorf("failed to create signed commit: %w", err)
	}
	return out, nil
}

// Push pushes the target branch to origin.
func (m *nativeGitClient) Push(branch string) (string, error) {
	if m.OnPush != nil {
		done := m.OnPush(m.repoURL)
		defer done()
	}
	if err := m.runCredentialedCmd(context.Background(), "push", "origin", branch); err != nil {
		return "", fmt.Errorf("failed to push: %w", err)
	}
	return "", nil
}

// CommitSignatureStatus returns the GPG signature status code (%G?) and the
// signing key ID (%GK) for the given revision. Status is "N" (and keyID "")
// when the commit carries no signature. See man git-log under PRETTY FORMATS
// for codes; for our purposes "G" (good) and "U" (good but unknown trust) are
// acceptable and everything else — including "N" — must be rejected.
func (m *nativeGitClient) CommitSignatureStatus(ctx context.Context, revision string) (string, string, error) {
	cmd := m.cmdWithGPG(ctx, "git", "log", "-1", "--pretty=format:%G?:%GK", revision, "--")
	out, err := m.runCmdOutput(cmd, runOpts{})
	if err != nil {
		return "", "", fmt.Errorf("failed to read signature status of %q: %w", revision, err)
	}
	parts := strings.SplitN(strings.TrimSpace(out), ":", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("unexpected signature status output: %q", out)
	}
	return parts[0], parts[1], nil
}

// GetCommitNote gets the note associated with the DRY sha stored in the specific namespace
func (m *nativeGitClient) GetCommitNote(ctx context.Context, sha string, namespace string) (string, error) {
	ctx = context.WithoutCancel(ctx)
	if strings.TrimSpace(namespace) == "" {
		namespace = "commit"
	}
	// fetch first
	// cli command: git fetch origin refs/notes/source-hydrator:refs/notes/source-hydrator
	notesRef := "refs/notes/" + namespace
	_ = m.runCredentialedCmd(ctx, "fetch", "origin", fmt.Sprintf("%s:%s", notesRef, notesRef)) // Ignore fetch error for best effort

	ref := "--ref=" + namespace
	out, err := m.runCmd(ctx, "notes", ref, "show", sha)
	if err != nil {
		if strings.Contains(err.Error(), "no note found") {
			return out, fmt.Errorf("failed to get commit note: %w", ErrNoNoteFound)
		}
		return out, fmt.Errorf("failed to get commit note: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// AddAndPushNote adds a note to a DRY sha and then pushes it.
// It uses a retry mechanism to handle concurrent note updates from multiple clients.
func (m *nativeGitClient) AddAndPushNote(ctx context.Context, sha string, namespace string, note string) error {
	ctx = context.WithoutCancel(ctx)
	if namespace == "" {
		namespace = "commit"
	}
	ref := "--ref=" + namespace
	notesRef := "refs/notes/" + namespace

	// Configure exponential backoff with jitter to handle concurrent note updates
	b := backoff.NewExponentialBackOff()
	b.InitialInterval = 50 * time.Millisecond
	b.MaxInterval = 1 * time.Second

	attempt := 0
	permanent := false
	operation := func() (struct{}, error) {
		attempt++

		// Fetch the latest notes BEFORE adding to merge concurrent updates
		// Use + prefix to force update local ref (safe because we want latest remote notes)
		fetchErr := m.runCredentialedCmd(ctx, "fetch", "origin", fmt.Sprintf("+%s:%s", notesRef, notesRef))
		// Ignore "couldn't find remote ref" errors (notes don't exist yet - first time)
		if fetchErr != nil && !strings.Contains(fetchErr.Error(), "couldn't find remote ref") {
			log.Debugf("Failed to fetch notes (will continue): %v", fetchErr)
		}

		// Add note locally (use -f to overwrite if this specific commit already has a note locally)
		_, err := m.runCmd(ctx, "notes", ref, "add", "-f", "-m", note, sha)
		if err != nil {
			return struct{}{}, backoff.Permanent(fmt.Errorf("failed to add note: %w", err))
		}

		if m.OnPush != nil {
			done := m.OnPush(m.repoURL)
			defer done()
		}

		// Push WITHOUT -f flag to avoid overwriting other notes
		err = m.runCredentialedCmd(ctx, "push", "origin", notesRef)
		if err == nil {
			if attempt > 1 {
				log.Debugf("AddAndPushNote succeeded after %d retries for commit %s", attempt-1, sha)
			}
			return struct{}{}, nil
		}

		log.Debugf("AddAndPushNote push failed (attempt %d): %v", attempt, err)

		// Check if this is a retryable error
		if !isRetryableNotePushError(err.Error()) {
			permanent = true
			return struct{}{}, backoff.Permanent(fmt.Errorf("failed to push note: %w", err))
		}

		return struct{}{}, err
	}

	_, err := backoff.Retry(ctx, operation,
		backoff.WithBackOff(b),
		backoff.WithMaxElapsedTime(5*time.Second),
	)
	if err != nil {
		if permanent {
			// The operation already prefixed this error; prefixing again would duplicate it.
			return err
		}
		return fmt.Errorf("failed to push note after %d attempts: %w", attempt, err)
	}
	return nil
}

// isRetryableNotePushError reports whether a failed git notes push is caused by a
// concurrent update to the same notes ref and is therefore safe to retry after
// re-fetching the remote ref. Multiple application controller shards can hydrate
// and push to the same refs/notes ref at once, and git reports the resulting
// collision through several different messages depending on the git version and
// server, including "cannot lock ref" when the server already holds the ref lock.
func isRetryableNotePushError(errStr string) bool {
	return strings.Contains(errStr, "fetch first") || // Remote updated after our fetch (concurrent push completed between our fetch and push)
		strings.Contains(errStr, "reference already exists") || // Concurrent push is holding the lock (git server-side lock)
		strings.Contains(errStr, "incorrect old value") || // Git detected our local ref is stale (concurrent update)
		strings.Contains(errStr, "failed to update ref") || // Generic ref update failure that may include transient issues
		strings.Contains(errStr, "cannot lock ref") // Server could not lock the notes ref because a concurrent push from another shard holds it
}

// HasFileChanged returns the output of git diff considering whether it is tracked or un-tracked
func (m *nativeGitClient) HasFileChanged(ctx context.Context, filePath string) (bool, error) {
	// Step 1: Is it UNTRACKED? (file is new to git)
	_, err := m.runCmd(ctx, "ls-files", "--error-unmatch", filePath)
	if err != nil {
		// File is NOT tracked by git → means it's new/unadded
		return true, nil
	}
	// use git diff --quiet and check exit code .. --cached is to consider files staged for deletion
	_, err = m.runCmd(ctx, "diff", "--quiet", "--", filePath)
	if err == nil {
		return false, nil // No changes
	}
	// Exit code 1 indicates: changes found
	if strings.Contains(err.Error(), "exit status 1") {
		return true, nil
	}
	// always return the actual wrapped error
	return false, fmt.Errorf("git diff failed: %w", err)
}

func (m *nativeGitClient) EnsureNotShallow(ctx context.Context) error {
	isShallow, err := m.isShallowRepo(ctx)
	if err != nil {
		return err
	}
	if !isShallow {
		return nil
	}
	err = m.fetchUnshallow(ctx)
	if err != nil {
		return fmt.Errorf("failed to unshallow repo: %w", err)
	}
	// check again, if origin is also shallow --unshallow succeeds and local repo remains shallow
	isShallow, err = m.isShallowRepo(ctx)
	if err != nil {
		return fmt.Errorf("failed to check if repository is shallow after unshallowing: %w", err)
	}
	if !isShallow {
		return nil
	}

	// Still shallow after --unshallow is ambiguous; hasActiveShallowBoundary decides:
	// - active (return error, do not wipe): origin tip has a missing parent, or a
	//   root tip is listed in .git/shallow — origin cannot deepen / wipe cannot help
	// - not active (wipe+clone): tip histories are complete and .git/shallow is
	//   stale (e.g. rewritten history) — a fresh full clone should recover
	active, err := m.hasActiveShallowBoundary(ctx)
	if err != nil {
		return fmt.Errorf("failed to check for active shallow boundary: %w", err)
	}
	if active {
		return fmt.Errorf("repository is still shallow after unshallowing: %s", SanitizeRepoURL(m.repoURL))
	}

	err = m.wipeAndClone(ctx)
	if err != nil {
		return fmt.Errorf("failed to wipe and re-clone repository: %w", err)
	}

	isShallow, err = m.isShallowRepo(ctx)
	if err != nil {
		return fmt.Errorf("failed to check if repository is shallow after wiping and cloning: %w", err)
	}
	if isShallow {
		return fmt.Errorf("repository is still shallow after wiping and re-cloning: %s", SanitizeRepoURL(m.repoURL))
	}

	return nil
}

// hasActiveShallowBoundary reports if an origin tip is truncated.
// When the active shallow boundary is present, wiping and re-cloning the repository
// to fix the stale shallow state would not work.
// When there is no shallow boundary, wiping and re-cloning the repository would work.
//
// Returns true when any refs/remotes/origin/* tip:
//   - has a missing parent object (typical multi-commit shallow origin), or
//   - is a root commit listed in .git/shallow (single-commit / orphan shallow
//     origin: no parent to be missing, only the shallow marker remains).
//
// Returns false (wipe helps) when every origin tip has complete ancestry, even
// if a tip SHA is still named in .git/shallow but its parents are present
// (stale marker after for example history rewrite with GCing the unreacheable objects).
//
// No origin hash tips also returns true.
func (m *nativeGitClient) hasActiveShallowBoundary(ctx context.Context) (bool, error) {
	errActiveShallowBoundary := errors.New("active shallow boundary")

	shallowSet, err := m.readShallowCommits(ctx)
	if err != nil {
		return false, err
	}

	repo, err := git.PlainOpen(m.root)
	if err != nil {
		return false, fmt.Errorf("failed to open repository: %w", err)
	}
	iter, err := repo.References()
	if err != nil {
		return false, fmt.Errorf("failed to list refs: %w", err)
	}
	defer iter.Close()

	checked := 0
	err = iter.ForEach(func(ref *plumbing.Reference) error {
		name := ref.Name()
		if !name.IsRemote() || !strings.HasPrefix(name.String(), "refs/remotes/origin/") {
			return nil
		}
		// skip symbolic refs (e.g. origin/HEAD that point to another refs)
		// hash refs are enough
		if ref.Type() != plumbing.HashReference {
			return nil
		}
		tip := ref.Hash()
		complete, err := hasCompleteHistory(repo, tip)
		if err != nil {
			return err
		}
		if !complete {
			return errActiveShallowBoundary
		}
		if _, inShallow := shallowSet[tip]; inShallow {
			commit, err := repo.CommitObject(tip)
			if err != nil {
				return fmt.Errorf("failed to load tip %s: %w", tip, err)
			}
			if len(commit.ParentHashes) == 0 {
				// root tip in .git/shallow: no missing parent to detect.
				return errActiveShallowBoundary
			}
		}
		checked++
		return nil
	})
	if errors.Is(err, errActiveShallowBoundary) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// No origin hash tips: refuse wipe.
	if checked == 0 {
		return true, nil
	}
	return false, nil
}

// readShallowCommits returns the set of OIDs listed in the repository's shallow file.
func (m *nativeGitClient) readShallowCommits(ctx context.Context) (map[plumbing.Hash]struct{}, error) {
	pathOut, err := m.runCmd(ctx, "rev-parse", "--git-path", "shallow")
	if err != nil {
		return nil, fmt.Errorf("failed to resolve shallow file path: %w", err)
	}
	shallowPath := strings.TrimSpace(pathOut)
	if !filepath.IsAbs(shallowPath) {
		shallowPath = filepath.Join(m.root, shallowPath)
	}

	data, err := os.ReadFile(shallowPath)
	if err != nil {
		if os.IsNotExist(err) {
			return map[plumbing.Hash]struct{}{}, nil
		}
		return nil, fmt.Errorf("failed to read shallow file: %w", err)
	}

	set := make(map[plumbing.Hash]struct{})
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		hash := plumbing.NewHash(line)
		if hash.IsZero() {
			continue
		}
		set[hash] = struct{}{}
	}
	return set, nil
}

// hasCompleteHistory reports whether tip's ancestry has all parent objects.
// Shallow boundaries still advertise ParentHashes whose objects are missing.
func hasCompleteHistory(repo *git.Repository, tip plumbing.Hash) (bool, error) {
	errIncompleteHistory := errors.New("incomplete history")

	iter, err := repo.Log(&git.LogOptions{From: tip})
	if err != nil {
		return false, fmt.Errorf("failed to walk history from %s: %w", tip, err)
	}
	defer iter.Close()

	err = iter.ForEach(func(c *object.Commit) error {
		for _, parent := range c.ParentHashes {
			if _, err := repo.CommitObject(parent); err != nil {
				return errIncompleteHistory
			}
		}
		return nil
	})
	if errors.Is(err, errIncompleteHistory) {
		return false, nil
	}
	return err == nil, err
}

// wipeAndClone replaces the local cache with a fresh full clone from origin.
// Prefer clone over init+fetch: fetching without --depth from a shallow origin can
// leave an empty non-shallow repo, while clone preserves origin's shallow state.
func (m *nativeGitClient) wipeAndClone(ctx context.Context) error {
	log.Infof("Wiping and re-cloning %s at %s", SanitizeRepoURL(m.repoURL), m.root)

	// clear contents in place so m.root remains - the reposerver
	// cache parent is 0300 (wx-only), so the directory cannot be removed
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return fmt.Errorf("cannot wipe repo: failed to read directory %s: %w", m.root, err)
	}
	for _, entry := range entries {
		err := os.RemoveAll(filepath.Join(m.root, entry.Name()))
		if err != nil {
			return fmt.Errorf("cannot wipe repo: failed to remove entry %s: %w", entry.Name(), err)
		}
	}

	// --no-checkout: checkoutRevision checks out the target revision as necessary
	_, err = m.runCredentialedCmdOutput(ctx, runOpts{Redactor: repoURLRedactor(m.repoURL)}, "clone", "--no-checkout", m.repoURL, ".")
	if err != nil {
		return fmt.Errorf("failed to clone repository: %w", err)
	}

	if m.IsLFSEnabled() {
		largeFiles, err := m.lsLargeFiles(ctx)
		if err == nil && len(largeFiles) > 0 {
			err = m.runCredentialedCmd(ctx, "lfs", "fetch", "--all")
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// isShallowRepo returns true if the repository is shallow
func (m *nativeGitClient) isShallowRepo(ctx context.Context) (bool, error) {
	out, err := m.runCmd(ctx, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return false, fmt.Errorf("failed to check if repository is shallow: %w", err)
	}

	return strings.TrimSpace(out) == "true", nil
}

// cmdWithGPG creates git Cmd with a GPG-enabled environment
func (m *nativeGitClient) cmdWithGPG(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(cmd.Env, "GNUPGHOME="+common.GetGnuPGHomePath(), "LANG=C")
	return cmd
}

// runCmd is a convenience function to run a command in a given directory and return its output
func (m *nativeGitClient) runCmd(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	return m.runCmdOutput(cmd, runOpts{})
}

func credentialedGitArgs(args []string, environ []string) []string {
	for _, e := range environ {
		if strings.HasPrefix(e, forceBasicAuthHeaderEnv+"=") {
			args = append([]string{"--config-env", "http.extraHeader=" + forceBasicAuthHeaderEnv}, args...)
		} else if strings.HasPrefix(e, bearerAuthHeaderEnv+"=") {
			args = append([]string{"--config-env", "http.extraHeader=" + bearerAuthHeaderEnv}, args...)
		}
	}
	return args
}

// runCredentialedCmd is a convenience function to run a git command with username/password credentials
func (m *nativeGitClient) runCredentialedCmd(ctx context.Context, args ...string) error {
	_, err := m.runCredentialedCmdOutput(ctx, runOpts{}, args...)
	return humanizeAuthPromptError(m.repoURL, err)
}

// gitTerminalPromptDisabledMsg is the substring Git prints when it needs
// credentials it wasn't given and interactive prompts are disabled
// (GIT_TERMINAL_PROMPT=0). It signals a failed git authentication, not an actual
// terminal problem.
const gitTerminalPromptDisabledMsg = "terminal prompts disabled"

// humanizeAuthPromptError rewrites Git's misleading "terminal prompts disabled"
// failure into an authentication error, since the raw message reads as a tty
// problem when the real cause is that no credentials matched the repository URL.
// Any other error is returned unchanged.
func humanizeAuthPromptError(repoURL string, err error) error {
	if err == nil || !strings.Contains(err.Error(), gitTerminalPromptDisabledMsg) {
		return err
	}
	return fmt.Errorf("failed to authenticate to git repository %q: no credentials matched this URL: %w", SanitizeRepoURL(repoURL), err)
}

// runCredentialedCmdOutput is a convenience function to run a git command with credentials and return its output.
func (m *nativeGitClient) runCredentialedCmdOutput(ctx context.Context, ropts runOpts, args ...string) (string, error) {
	closer, environ, err := m.creds.Environ()
	if err != nil {
		return "", err
	}
	defer func() { _ = closer.Close() }()

	args = credentialedGitArgs(args, environ)

	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(cmd.Env, environ...)
	return m.runCmdOutput(cmd, ropts)
}

// gitCancelGracePeriod is how long a cancelled git command has to exit after
// SIGTERM before it is killed. It reads ARGOCD_EXEC_FATAL_TIMEOUT, the same
// env var util/exec uses to bound its own timeout-then-SIGKILL escalation, so
// one knob governs both. Duplicating the read here instead of sharing an
// accessor with util/exec is a shortcut; a later layer should clean it up.
//
// Unlike util/exec, where ARGOCD_EXEC_FATAL_TIMEOUT=0 intentionally disables
// the fatal-SIGKILL escalation, a zero result here would become cmd.WaitDelay,
// which disables os/exec's own bound on waiting for inherited pipes to close.
// Reject zero (and negative) so it falls back to the default instead of
// removing the bound entirely.
func gitCancelGracePeriod() time.Duration {
	return env.ParseDurationFromEnv("ARGOCD_EXEC_FATAL_TIMEOUT", 10*time.Second, time.Nanosecond, math.MaxInt64)
}

func (m *nativeGitClient) runCmdOutput(cmd *exec.Cmd, ropts runOpts) (string, error) {
	if ropts.Dir == "" {
		cmd.Dir = m.root
	} else {
		cmd.Dir = ropts.Dir
	}
	cmd.Env = append(os.Environ(), cmd.Env...)
	// Set $HOME to nowhere, so we can execute Git regardless of any external
	// authentication keys (e.g. in ~/.ssh) -- this is especially important for
	// running tests on local machines and/or CircleCI.
	cmd.Env = append(cmd.Env, "HOME=/dev/null")
	// Skip LFS for most Git operations except when explicitly requested
	cmd.Env = append(cmd.Env, "GIT_LFS_SKIP_SMUDGE=1")
	// Disable Git terminal prompts in case we're running with a tty
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=false")
	// Add Git configuration options that are essential for ArgoCD operation
	cmd.Env = append(cmd.Env, m.gitConfigEnv...)

	// For HTTPS repositories, we need to consider insecure repositories as well
	// as custom CA bundles from the cert database.
	if IsHTTPSURL(m.repoURL) {
		if m.insecure {
			cmd.Env = append(cmd.Env, "GIT_SSL_NO_VERIFY=true")
		} else {
			parsedURL, err := url.Parse(m.repoURL)
			// We don't fail if we cannot parse the URL, but log a warning in that
			// case. And we execute the command in a verbatim way.
			if err != nil {
				log.Warnf("runCmdOutput: Could not parse repo URL '%s'", m.repoURL)
			} else {
				caPath, err := certutil.GetCertBundlePathForRepository(parsedURL.Host)
				if err == nil && caPath != "" {
					cmd.Env = append(cmd.Env, "GIT_SSL_CAINFO="+caPath)
				}
			}
		}
	}
	cmd.Env = proxy.UpsertEnv(cmd, m.proxy, m.noProxy)
	// On context cancellation, send SIGTERM (not os/exec's default SIGKILL) so git can
	// remove its lock files; os/exec sends SIGKILL if git is still running after WaitDelay.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = gitCancelGracePeriod()
	opts := executil.ExecRunOpts{
		TimeoutBehavior: executil.TimeoutBehavior{
			Signal:     syscall.SIGTERM,
			ShouldWait: true,
		},
		SkipErrorLogging: ropts.SkipErrorLogging,
		CaptureStderr:    ropts.CaptureStderr,
		Redactor:         ropts.Redactor,
		StderrWriter:     ropts.StderrWriter,
	}
	return executil.RunWithExecRunOpts(cmd, opts)
}
