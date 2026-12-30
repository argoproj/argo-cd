package git

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/endpointcreds"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	utilio "github.com/argoproj/argo-cd/v3/util/io"
)

// codeCommitHostRegexp matches the HTTPS Git endpoints of AWS CodeCommit. The first capture group is the region.
var codeCommitHostRegexp = regexp.MustCompile(`^git-codecommit(?:-fips)?\.([a-z0-9-]+)\.amazonaws\.(?:com|com\.cn|eu)$`)

// Environment variables that EKS injects into a Pod whose service account is linked to an IAM role.
const (
	// IRSA, set by the EKS Pod Identity webhook.
	envAWSRoleARN              = "AWS_ROLE_ARN"
	envAWSWebIdentityTokenFile = "AWS_WEB_IDENTITY_TOKEN_FILE"
	envAWSRoleSessionName      = "AWS_ROLE_SESSION_NAME"
	// EKS Pod Identity, set by the EKS Pod Identity webhook for the Pod Identity agent.
	envAWSContainerCredentialsFullURI     = "AWS_CONTAINER_CREDENTIALS_FULL_URI"
	envAWSContainerAuthorizationTokenFile = "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE"
)

// eksPodIdentityAgentIPs are the addresses of the EKS Pod Identity agent on the node. It is a variable
// so tests can add the address of a local fake agent.
var eksPodIdentityAgentIPs = []net.IP{net.ParseIP("169.254.170.23"), net.ParseIP("fd00:ec2::23")}

// codeCommitRetrieveTimeout bounds how long fetching AWS credentials may take for a single Git operation.
const codeCommitRetrieveTimeout = 30 * time.Second

// codeCommitRefreshTimeout bounds a single request to STS or the EKS Pod Identity agent. The credentials
// cache shares one refresh between callers and ignores their cancellation, so without this bound a
// request that never gets a response would block every later Git operation for the region. It is a
// variable so tests can shorten it.
var codeCommitRefreshTimeout = codeCommitRetrieveTimeout

var (
	// codeCommitProviders caches one AWS credentials provider per region, so that STS (IRSA) or the
	// Pod Identity agent is only contacted when the cached temporary credentials are about to expire.
	codeCommitProviders sync.Map // region -> aws.CredentialsProvider

	// codeCommitNow is the clock used for signing. It is a variable so tests can freeze it.
	codeCommitNow = time.Now
)

var _ Creds = CodeCommitCreds{}

// CodeCommitCreds authenticates to AWS CodeCommit over HTTPS with the AWS identity of the Pod, from
// IRSA or EKS Pod Identity. For every Git operation it derives a short-lived Git password from a
// SigV4 signature, the same scheme used by git-remote-codecommit and the AWS CLI credential helper,
// so no static credential is ever stored.
type CodeCommitCreds struct {
	host   string
	path   string
	region string
	store  CredsStore
}

// NewCodeCommitCreds returns CodeCommit IAM credentials for repoURL. The second return value is false
// when the Pod has no IRSA or EKS Pod Identity role, or repoURL is not an HTTPS AWS CodeCommit URL, in
// which case the credentials must not be used.
//
// The preconditions are checked before anything else, cheapest first, so that Pods without a linked
// role never parse the URL, load AWS configuration or sign anything.
func NewCodeCommitCreds(repoURL string, store CredsStore) (CodeCommitCreds, bool) {
	if !hasPodIdentityEnv() {
		return CodeCommitCreds{}, false
	}
	host, path, region, ok := parseCodeCommitURL(repoURL)
	if !ok {
		return CodeCommitCreds{}, false
	}
	return CodeCommitCreds{host: host, path: path, region: region, store: store}, true
}

// hasPodIdentityEnv returns whether EKS linked an IAM role to this Pod's service account, through IRSA
// or EKS Pod Identity. It only reads environment variables.
func hasPodIdentityEnv() bool {
	irsa := os.Getenv(envAWSRoleARN) != "" && os.Getenv(envAWSWebIdentityTokenFile) != ""
	podIdentity := os.Getenv(envAWSContainerCredentialsFullURI) != "" && os.Getenv(envAWSContainerAuthorizationTokenFile) != ""
	return irsa || podIdentity
}

// parseCodeCommitURL returns the host, repository path and region of an HTTPS AWS CodeCommit URL.
// Credentials are only ever signed for, and sent to, a URL accepted by this function.
func parseCodeCommitURL(repoURL string) (host, path, region string, ok bool) {
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme != "https" {
		return "", "", "", false
	}
	host = strings.ToLower(u.Host)
	m := codeCommitHostRegexp.FindStringSubmatch(host)
	if m == nil {
		return "", "", "", false
	}
	path = strings.TrimSuffix(u.EscapedPath(), "/")
	if path == "" {
		return "", "", "", false
	}
	return host, path, m[1], true
}

// GetUserInfo returns empty values: the AWS identity carries no Git author information.
func (c CodeCommitCreds) GetUserInfo(_ context.Context) (string, string, error) {
	return "", "", nil
}

func (c CodeCommitCreds) Environ() (io.Closer, []string, error) {
	username, password, err := c.basicAuth()
	if err != nil {
		return NopCloser{}, nil, err
	}
	nonce := c.store.Add(username, password)
	env := c.store.Environ(nonce)
	return utilio.NewCloser(func() error {
		c.store.Remove(nonce)
		return nil
	}), env, nil
}

// basicAuth returns the username and short-lived password to use for HTTP basic authentication.
// The username is not URL-encoded: it is passed to Git through GIT_ASKPASS or go-git, not in a URL.
func (c CodeCommitCreds) basicAuth() (string, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), codeCommitRetrieveTimeout)
	defer cancel()

	provider, err := codeCommitCredentialsProvider(ctx, c.region)
	if err != nil {
		return "", "", err
	}
	awsCreds, err := provider.Retrieve(ctx)
	if err != nil {
		return "", "", fmt.Errorf("failed to retrieve AWS credentials for CodeCommit in region %q: %w", c.region, err)
	}

	username := awsCreds.AccessKeyID
	if awsCreds.SessionToken != "" {
		username += "%" + awsCreds.SessionToken
	}
	return username, codeCommitPassword(awsCreds, c.host, c.path, c.region, codeCommitNow()), nil
}

func codeCommitCredentialsProvider(ctx context.Context, region string) (aws.CredentialsProvider, error) {
	if p, ok := codeCommitProviders.Load(region); ok {
		return p.(aws.CredentialsProvider), nil
	}
	provider, err := podIdentityProvider(ctx, region)
	if err != nil {
		return nil, fmt.Errorf("failed to set up AWS credentials for CodeCommit in region %q: %w", region, err)
	}
	provider = timeoutProvider{provider: provider, timeout: codeCommitRefreshTimeout}
	p, _ := codeCommitProviders.LoadOrStore(region, aws.NewCredentialsCache(provider, func(o *aws.CredentialsCacheOptions) {
		o.ExpiryWindow = 5 * time.Minute
	}))
	return p.(aws.CredentialsProvider), nil
}

// podIdentityProvider returns a credentials provider for the IAM role EKS linked to this Pod's service
// account, built only from the environment variables EKS injects for it. IRSA is used when both
// IRSA and EKS Pod Identity are set, as in the AWS default chain. No other credential source, such
// as static keys, shared config files or the EC2 node role, is ever used.
func podIdentityProvider(ctx context.Context, region string) (aws.CredentialsProvider, error) {
	roleARN, tokenFile := os.Getenv(envAWSRoleARN), os.Getenv(envAWSWebIdentityTokenFile)
	if roleARN != "" && tokenFile != "" {
		// The default config is only used for the STS client settings, such as AWS_USE_FIPS_ENDPOINT.
		// Anonymous credentials skip the default credential chain, which prefers other sources, such
		// as static keys. AssumeRoleWithWebIdentity is unsigned.
		cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region), config.WithCredentialsProvider(aws.AnonymousCredentials{}))
		if err != nil {
			return nil, fmt.Errorf("failed to load AWS config for STS: %w", err)
		}
		return stscreds.NewWebIdentityRoleProvider(sts.NewFromConfig(cfg), roleARN, stscreds.IdentityTokenFile(tokenFile),
			func(o *stscreds.WebIdentityRoleOptions) {
				o.RoleSessionName = os.Getenv(envAWSRoleSessionName)
			}), nil
	}

	agentURL, authTokenFile := os.Getenv(envAWSContainerCredentialsFullURI), os.Getenv(envAWSContainerAuthorizationTokenFile)
	if agentURL != "" && authTokenFile != "" {
		if err := validatePodIdentityAgentURL(agentURL); err != nil {
			return nil, err
		}
		return endpointcreds.New(agentURL, func(o *endpointcreds.Options) {
			o.HTTPClient = podIdentityAgentHTTPClient()
			o.AuthorizationTokenProvider = endpointcreds.TokenProviderFunc(func() (string, error) {
				token, err := os.ReadFile(authTokenFile)
				if err != nil {
					return "", fmt.Errorf("failed to read EKS Pod Identity token from %q: %w", authTokenFile, err)
				}
				return strings.TrimSpace(string(token)), nil
			})
		}), nil
	}

	return nil, errors.New("no IRSA or EKS Pod Identity role is linked to the Pod's service account")
}

// validatePodIdentityAgentURL accepts only the http endpoint of the EKS Pod Identity agent on the node,
// so credentials never come from an endpoint that is not backed by an EKS Pod Identity association.
func validatePodIdentityAgentURL(agentURL string) error {
	u, err := url.Parse(agentURL)
	if err != nil || u.Scheme != "http" || u.Hostname() == "" {
		return fmt.Errorf("%s %q is not an http URL", envAWSContainerCredentialsFullURI, agentURL)
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !slices.ContainsFunc(eksPodIdentityAgentIPs, ip.Equal) {
		return fmt.Errorf("%s host %q is not the EKS Pod Identity agent", envAWSContainerCredentialsFullURI, u.Hostname())
	}
	return nil
}

// podIdentityAgentHTTPClient returns the HTTP client for the EKS Pod Identity agent. The agent is
// always on the node, so the request never goes through HTTP_PROXY: a proxy would receive the Pod
// Identity token over plain HTTP, and usually cannot reach the agent anyway.
func podIdentityAgentHTTPClient() *awshttp.BuildableClient {
	return awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
		tr.Proxy = nil
	})
}

// timeoutProvider gives every Retrieve call of the wrapped provider its own timeout.
type timeoutProvider struct {
	provider aws.CredentialsProvider
	timeout  time.Duration
}

func (p timeoutProvider) Retrieve(ctx context.Context) (aws.Credentials, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	return p.provider.Retrieve(ctx)
}

// codeCommitPassword computes the Git password AWS CodeCommit accepts for HTTPS access: the signing
// timestamp, "Z", and a SigV4 signature over a Git-specific canonical request. The AWS SDK signer
// cannot be used because it always signs extra X-Amz-* headers, which CodeCommit does not expect.
func codeCommitPassword(creds aws.Credentials, host, path, region string, t time.Time) string {
	ts := t.UTC().Format("20060102T150405")
	date := ts[:8]
	canonical := "GIT\n" + path + "\n\nhost:" + host + "\n\nhost\n"
	scope := date + "/" + region + "/codecommit/aws4_request"
	sum := sha256.Sum256([]byte(canonical))
	toSign := "AWS4-HMAC-SHA256\n" + ts + "\n" + scope + "\n" + hex.EncodeToString(sum[:])

	k := hmacSHA256([]byte("AWS4"+creds.SecretAccessKey), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, "codecommit")
	k = hmacSHA256(k, "aws4_request")
	return ts + "Z" + hex.EncodeToString(hmacSHA256(k, toSign))
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}
