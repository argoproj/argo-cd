package apiclient

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/golang-jwt/jwt/v5"
	"github.com/golang/protobuf/ptypes/empty"
	grpc_retry "github.com/grpc-ecosystem/go-grpc-middleware/v2/interceptors/retry"
	"github.com/hashicorp/go-retryablehttp"
	log "github.com/sirupsen/logrus"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"golang.org/x/oauth2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/argoproj/argo-cd/v3/common"
	accountpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/account"
	applicationpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/application"
	applicationsetpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/applicationset"
	certificatepkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/certificate"
	clusterpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/cluster"
	gpgkeypkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/gpgkey"
	notificationpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/notification"
	projectpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/project"
	repocredspkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/repocreds"
	repositorypkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/repository"
	sessionpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/session"
	settingspkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/settings"
	versionpkg "github.com/argoproj/argo-cd/v3/pkg/apiclient/version"
	"github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/argoproj/argo-cd/v3/util/argo"
	"github.com/argoproj/argo-cd/v3/util/env"
	grpc_util "github.com/argoproj/argo-cd/v3/util/grpc"
	http_util "github.com/argoproj/argo-cd/v3/util/http"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	"github.com/argoproj/argo-cd/v3/util/kube"
	"github.com/argoproj/argo-cd/v3/util/localconfig"
	oidcutil "github.com/argoproj/argo-cd/v3/util/oidc"
	tls_util "github.com/argoproj/argo-cd/v3/util/tls"
)

const (
	MetaDataTokenKey = "token"
	// EnvArgoCDServer is the environment variable to look for an Argo CD server address
	EnvArgoCDServer = "ARGOCD_SERVER"
	// EnvArgoCDAuthToken is the environment variable to look for an Argo CD auth token
	EnvArgoCDAuthToken = "ARGOCD_AUTH_TOKEN"
)

// MaxGRPCMessageSize contains max grpc message size
var MaxGRPCMessageSize = env.ParseNumFromEnv(common.EnvGRPCMaxSizeMB, 200, 0, math.MaxInt32) * 1024 * 1024

// Client defines an interface for interaction with an Argo CD server.
type Client interface {
	ClientOptions() ClientOptions
	HTTPClient() (*http.Client, error)
	OIDCConfig(context.Context, *settingspkg.Settings) (*oauth2.Config, *oidc.Provider, error)
	NewRepoClient() (io.Closer, repositorypkg.RepositoryServiceClient, error)
	NewRepoClientWithContext(ctx context.Context) (io.Closer, repositorypkg.RepositoryServiceClient, error)
	NewRepoClientOrDie() (io.Closer, repositorypkg.RepositoryServiceClient)
	NewRepoClientOrDieWithContext(ctx context.Context) (io.Closer, repositorypkg.RepositoryServiceClient)
	NewRepoCredsClient() (io.Closer, repocredspkg.RepoCredsServiceClient, error)
	NewRepoCredsClientWithContext(ctx context.Context) (io.Closer, repocredspkg.RepoCredsServiceClient, error)
	NewRepoCredsClientOrDie() (io.Closer, repocredspkg.RepoCredsServiceClient)
	NewRepoCredsClientOrDieWithContext(ctx context.Context) (io.Closer, repocredspkg.RepoCredsServiceClient)
	NewCertClient() (io.Closer, certificatepkg.CertificateServiceClient, error)
	NewCertClientWithContext(ctx context.Context) (io.Closer, certificatepkg.CertificateServiceClient, error)
	NewCertClientOrDie() (io.Closer, certificatepkg.CertificateServiceClient)
	NewCertClientOrDieWithContext(ctx context.Context) (io.Closer, certificatepkg.CertificateServiceClient)
	NewClusterClient() (io.Closer, clusterpkg.ClusterServiceClient, error)
	NewClusterClientWithContext(ctx context.Context) (io.Closer, clusterpkg.ClusterServiceClient, error)
	NewClusterClientOrDie() (io.Closer, clusterpkg.ClusterServiceClient)
	NewClusterClientOrDieWithContext(ctx context.Context) (io.Closer, clusterpkg.ClusterServiceClient)
	NewGPGKeyClient() (io.Closer, gpgkeypkg.GPGKeyServiceClient, error)
	NewGPGKeyClientWithContext(ctx context.Context) (io.Closer, gpgkeypkg.GPGKeyServiceClient, error)
	NewGPGKeyClientOrDie() (io.Closer, gpgkeypkg.GPGKeyServiceClient)
	NewGPGKeyClientOrDieWithContext(ctx context.Context) (io.Closer, gpgkeypkg.GPGKeyServiceClient)
	NewApplicationClient() (io.Closer, applicationpkg.ApplicationServiceClient, error)
	NewApplicationClientWithContext(ctx context.Context) (io.Closer, applicationpkg.ApplicationServiceClient, error)
	NewApplicationSetClient() (io.Closer, applicationsetpkg.ApplicationSetServiceClient, error)
	NewApplicationSetClientWithContext(ctx context.Context) (io.Closer, applicationsetpkg.ApplicationSetServiceClient, error)
	NewApplicationClientOrDie() (io.Closer, applicationpkg.ApplicationServiceClient)
	NewApplicationClientOrDieWithContext(ctx context.Context) (io.Closer, applicationpkg.ApplicationServiceClient)
	NewApplicationSetClientOrDie() (io.Closer, applicationsetpkg.ApplicationSetServiceClient)
	NewApplicationSetClientOrDieWithContext(ctx context.Context) (io.Closer, applicationsetpkg.ApplicationSetServiceClient)
	NewNotificationClient() (io.Closer, notificationpkg.NotificationServiceClient, error)
	NewNotificationClientWithContext(ctx context.Context) (io.Closer, notificationpkg.NotificationServiceClient, error)
	NewNotificationClientOrDie() (io.Closer, notificationpkg.NotificationServiceClient)
	NewNotificationClientOrDieWithContext(ctx context.Context) (io.Closer, notificationpkg.NotificationServiceClient)
	NewSessionClient() (io.Closer, sessionpkg.SessionServiceClient, error)
	NewSessionClientWithContext(ctx context.Context) (io.Closer, sessionpkg.SessionServiceClient, error)
	NewSessionClientOrDie() (io.Closer, sessionpkg.SessionServiceClient)
	NewSessionClientOrDieWithContext(ctx context.Context) (io.Closer, sessionpkg.SessionServiceClient)
	NewSettingsClient() (io.Closer, settingspkg.SettingsServiceClient, error)
	NewSettingsClientWithContext(ctx context.Context) (io.Closer, settingspkg.SettingsServiceClient, error)
	NewSettingsClientOrDie() (io.Closer, settingspkg.SettingsServiceClient)
	NewSettingsClientOrDieWithContext(ctx context.Context) (io.Closer, settingspkg.SettingsServiceClient)
	NewVersionClient() (io.Closer, versionpkg.VersionServiceClient, error)
	NewVersionClientWithContext(ctx context.Context) (io.Closer, versionpkg.VersionServiceClient, error)
	NewVersionClientOrDie() (io.Closer, versionpkg.VersionServiceClient)
	NewVersionClientOrDieWithContext(ctx context.Context) (io.Closer, versionpkg.VersionServiceClient)
	NewProjectClient() (io.Closer, projectpkg.ProjectServiceClient, error)
	NewProjectClientWithContext(ctx context.Context) (io.Closer, projectpkg.ProjectServiceClient, error)
	NewProjectClientOrDie() (io.Closer, projectpkg.ProjectServiceClient)
	NewProjectClientOrDieWithContext(ctx context.Context) (io.Closer, projectpkg.ProjectServiceClient)
	NewAccountClient() (io.Closer, accountpkg.AccountServiceClient, error)
	NewAccountClientWithContext(ctx context.Context) (io.Closer, accountpkg.AccountServiceClient, error)
	NewAccountClientOrDie() (io.Closer, accountpkg.AccountServiceClient)
	NewAccountClientOrDieWithContext(ctx context.Context) (io.Closer, accountpkg.AccountServiceClient)
	WatchApplicationWithRetry(ctx context.Context, appName string, revision string) chan *v1alpha1.ApplicationWatchEvent
	WatchApplicationSetWithRetry(ctx context.Context, appSetName, revision string) chan *v1alpha1.ApplicationSetWatchEvent
}

// ClientOptions hold address, security, and other settings for the API client.
type ClientOptions struct {
	ServerAddr        string
	PlainText         bool
	Insecure          bool
	CertFile          string
	ClientCertFile    string
	ClientCertKeyFile string
	// ClientCertData and ClientCertKeyData hold a PEM encoded client certificate and its private key.
	// They are used when the certificate is not available as a file, e.g. when it is inlined in the local config.
	ClientCertData       []byte
	ClientCertKeyData    []byte
	AuthToken            string
	ConfigPath           string
	Context              string
	UserAgent            string
	GRPCWeb              bool
	GRPCWebRootPath      string
	Core                 bool
	PortForward          bool
	PortForwardNamespace string
	CoreNamespace        string
	Headers              []string
	HttpRetryMax         int //nolint:revive //FIXME(var-naming)
	KubeOverrides        *clientcmd.ConfigOverrides
	AppControllerName    string
	ServerName           string
	RedisHaProxyName     string
	RedisName            string
	RedisCompression     string
	RepoServerName       string
	PromptsEnabled       bool
	// AuthRefreshTimeout bounds the exchange of an expired auth token for a
	// new one. Zero means DefaultAuthRefreshTimeout.
	AuthRefreshTimeout time.Duration
}

type client struct {
	ServerAddr      string
	PlainText       bool
	Insecure        bool
	CertPEMData     []byte
	ClientCert      *tls.Certificate
	AuthToken       string
	RefreshToken    string
	UserAgent       string
	GRPCWeb         bool
	GRPCWebRootPath string
	Headers         []string

	proxyMutex      *sync.Mutex
	proxyListener   net.Listener
	proxyServer     *grpc.Server
	proxyUsersCount int
	httpClient      *http.Client
	// tlsTransport is the underlying *http.Transport used for non-plaintext
	// connections. When HttpRetryMax > 0, httpClient wraps a retryablehttp
	// RoundTripper (which does not implement CloseIdleConnections), so we keep
	// a direct reference to close idle connections in the grpc-web proxy.
	tlsTransport *http.Transport
	// authRefreshTimeout bounds refreshAuthToken. Zero means
	// DefaultAuthRefreshTimeout.
	authRefreshTimeout time.Duration
}

// retryWaitMax bounds the per-attempt backoff for the retryable HTTP client so
// retries cannot stack unbounded latency ahead of command-level timeouts.
const retryWaitMax = 10 * time.Second

// DefaultAuthRefreshTimeout bounds the exchange of an expired auth token for a
// new one (the settings lookup, OIDC discovery and the token request together)
// when ClientOptions.AuthRefreshTimeout is not set.
const DefaultAuthRefreshTimeout = 30 * time.Second

// retryWithStatusError wraps ErrorPropagatedRetryPolicy so that an exhausted
// retry against a persistent 429 still surfaces the status in the returned
// error. ErrorPropagatedRetryPolicy reports 5xx with a status-bearing error but
// reports 429 with a nil error, which would otherwise strip the status from the
// final "giving up after N attempt(s)" message.
func retryWithStatusError(ctx context.Context, resp *http.Response, err error) (bool, error) {
	shouldRetry, policyErr := retryablehttp.ErrorPropagatedRetryPolicy(ctx, resp, err)
	if shouldRetry && policyErr == nil && resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		return shouldRetry, fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}
	return shouldRetry, policyErr
}

// cappedBackoff wraps DefaultBackoff to enforce retryWaitMax even when the
// server supplies a Retry-After header, which DefaultBackoff would otherwise
// honor verbatim.
func cappedBackoff(minWait, maxWait time.Duration, attemptNum int, resp *http.Response) time.Duration {
	wait := retryablehttp.DefaultBackoff(minWait, maxWait, attemptNum, resp)
	if wait > maxWait {
		return maxWait
	}
	return wait
}

// CheckServerAddr returns an error if the server address has a URL scheme such as "https://".
// The address is HOST[:PORT]. With a scheme the dial would only fail with errors like "too many
// colons in address" or "unknown port", which do not say what to do.
func CheckServerAddr(addr string) error {
	scheme, _, found := strings.Cut(addr, "://")
	if !found {
		return nil
	}
	return fmt.Errorf("invalid server address %q: remove the %q scheme and use HOST[:PORT] (use --plaintext if the server does not use TLS, and --grpc-web-root-path for a path)", addr, scheme+"://")
}

// NewClient creates a new API client from a set of config options.
func NewClient(opts *ClientOptions) (Client, error) {
	return NewClientWithContext(context.Background(), opts)
}

// NewClientWithContext creates a new API client from a set of config options.
func NewClientWithContext(ctx context.Context, opts *ClientOptions) (Client, error) {
	var c client
	localCfg, err := localconfig.ReadLocalConfig(opts.ConfigPath)
	if err != nil {
		return nil, err
	}
	c.proxyMutex = &sync.Mutex{}
	var ctxName string
	if localCfg != nil {
		configCtx, err := localCfg.ResolveContext(opts.Context)
		if err != nil {
			return nil, err
		}
		if configCtx != nil {
			c.ServerAddr = configCtx.Server.Server
			if configCtx.Server.CACertificateAuthorityData != "" {
				c.CertPEMData, err = base64.StdEncoding.DecodeString(configCtx.Server.CACertificateAuthorityData)
				if err != nil {
					return nil, err
				}
			}
			c.ClientCert, err = clientCertFromContext(&configCtx.Server)
			if err != nil {
				return nil, err
			}
			c.PlainText = configCtx.Server.PlainText
			c.Insecure = configCtx.Server.Insecure
			c.GRPCWeb = configCtx.Server.GRPCWeb
			c.GRPCWebRootPath = configCtx.Server.GRPCWebRootPath
			c.AuthToken = configCtx.User.AuthToken
			c.RefreshToken = configCtx.User.RefreshToken
			ctxName = configCtx.Name
		}
	}
	if opts.UserAgent != "" {
		c.UserAgent = opts.UserAgent
	} else {
		c.UserAgent = fmt.Sprintf("%s/%s", common.ArgoCDUserAgentName, common.GetVersion().Version)
	}
	// Override server address if specified in env or CLI flag
	c.ServerAddr = env.StringFromEnv(EnvArgoCDServer, c.ServerAddr)
	if opts.PortForward || opts.PortForwardNamespace != "" {
		if opts.KubeOverrides == nil {
			opts.KubeOverrides = &clientcmd.ConfigOverrides{}
		}
		serverPodLabelSelector := common.LabelKeyAppName + "=" + opts.ServerName
		port, err := kube.PortForward(8080, opts.PortForwardNamespace, opts.KubeOverrides, serverPodLabelSelector)
		if err != nil {
			return nil, err
		}
		opts.ServerAddr = fmt.Sprintf("127.0.0.1:%d", port)
		opts.Insecure = true
	}
	if opts.ServerAddr != "" {
		c.ServerAddr = opts.ServerAddr
	}
	// Make sure we got the server address and auth token from somewhere
	if c.ServerAddr == "" {
		//nolint:staticcheck // First letter of error is intentionally capitalized.
		return nil, errors.New("Argo CD server address unspecified")
	}
	if err := CheckServerAddr(c.ServerAddr); err != nil {
		return nil, err
	}
	// Override auth-token if specified in env variable or CLI flag
	c.AuthToken = env.StringFromEnv(EnvArgoCDAuthToken, c.AuthToken)
	if opts.AuthToken != "" {
		c.AuthToken = strings.TrimSpace(opts.AuthToken)
	}
	// Override certificate data if specified from CLI flag
	if opts.CertFile != "" {
		b, err := os.ReadFile(opts.CertFile)
		if err != nil {
			return nil, err
		}
		c.CertPEMData = b
	}
	// Override client certificate data if specified from CLI flag
	switch {
	case opts.ClientCertFile != "" && opts.ClientCertKeyFile != "":
		clientCert, err := tls.LoadX509KeyPair(opts.ClientCertFile, opts.ClientCertKeyFile)
		if err != nil {
			return nil, err
		}
		c.ClientCert = &clientCert
	case opts.ClientCertFile != "" || opts.ClientCertKeyFile != "":
		return nil, errors.New("--client-crt and --client-crt-key must always be specified together")
	case len(opts.ClientCertData) > 0 && len(opts.ClientCertKeyData) > 0:
		clientCert, err := tls.X509KeyPair(opts.ClientCertData, opts.ClientCertKeyData)
		if err != nil {
			return nil, err
		}
		c.ClientCert = &clientCert
	case len(opts.ClientCertData) > 0 || len(opts.ClientCertKeyData) > 0:
		return nil, errors.New("ClientCertData and ClientCertKeyData must always be specified together")
	}
	// Override insecure/plaintext options if specified from CLI
	if opts.PlainText {
		c.PlainText = true
	}
	if opts.Insecure {
		c.Insecure = true
	}
	if opts.GRPCWeb {
		c.GRPCWeb = true
	}
	if opts.GRPCWebRootPath != "" {
		c.GRPCWebRootPath = opts.GRPCWebRootPath
	}
	if _, err := parseHeaders(opts.Headers); err != nil {
		return nil, err
	}
	c.Headers = opts.Headers
	if opts.AuthRefreshTimeout < 0 {
		return nil, fmt.Errorf("--auth-refresh-timeout must not be negative, got %s", opts.AuthRefreshTimeout)
	}
	c.authRefreshTimeout = opts.AuthRefreshTimeout

	// Keep a typed reference to the TLS transport (not http.RoundTripper) so the
	// grpc-web proxy can close idle connections on it directly: when retries are
	// enabled, httpClient wraps a retryablehttp RoundTripper that does not
	// implement CloseIdleConnections.
	if !c.PlainText {
		tlsConfig, err := c.tlsConfig()
		if err != nil {
			return nil, err
		}
		c.tlsTransport = &http.Transport{
			TLSClientConfig: tlsConfig,
			// Honor HTTP_PROXY/HTTPS_PROXY/NO_PROXY, like http.DefaultTransport
			// (which is used in the --plaintext case) and HTTPClient() already do.
			Proxy: http.ProxyFromEnvironment,
		}
	}

	if opts.HttpRetryMax > 0 {
		retryClient := retryablehttp.NewClient()
		retryClient.RetryMax = opts.HttpRetryMax
		// retryablehttp.NewClient() installs a default logger that writes a line
		// to stderr for every request, even successful non-retried ones. The
		// plain http.Client path below is silent, so disable the logger to keep
		// behavior consistent and avoid per-request noise on the CLI.
		retryClient.Logger = nil
		// Propagate the final status when retries are exhausted so the error still
		// carries the underlying cause (e.g. "unexpected HTTP status 502"). The
		// default policy discards it, turning a persistent 5xx into a bare
		// "giving up after N attempt(s)". ErrorPropagatedRetryPolicy covers 5xx but
		// not 429 (which it reports with a nil error), so wrap it to attach the
		// status for 429 too.
		retryClient.CheckRetry = retryWithStatusError
		// Cap the backoff so retries can't stack unbounded latency ahead of
		// command-level timeouts (e.g. app sync/wait). DefaultBackoff honors a
		// server Retry-After header verbatim, bypassing RetryWaitMax, so wrap it
		// to enforce the cap regardless of Retry-After.
		retryClient.RetryWaitMax = retryWaitMax
		retryClient.Backoff = cappedBackoff
		// Apply the TLS transport to the retryable client's inner HTTP client
		// before wrapping it. StandardClient() returns an *http.Client whose
		// Transport is the retry RoundTripper, so overwriting Transport after
		// the fact (as the non-plaintext branch used to do) would silently
		// discard the retry behavior on TLS connections.
		if c.tlsTransport != nil {
			retryClient.HTTPClient.Transport = c.tlsTransport
		}
		c.httpClient = retryClient.StandardClient()
	} else {
		c.httpClient = &http.Client{}
		if c.tlsTransport != nil {
			c.httpClient.Transport = c.tlsTransport
		}
	}
	if !c.GRPCWeb {
		if parts := strings.Split(c.ServerAddr, ":"); len(parts) == 1 {
			// If port is unspecified, assume the most likely port
			c.ServerAddr += ":443"
		}
		// test if we need to set it to true
		// if a call to grpc failed, then try again with GRPCWeb
		conn, versionIf, err := c.NewVersionClientWithContext(ctx)
		if err == nil {
			defer utilio.Close(conn)
			_, err = versionIf.Version(ctx, &empty.Empty{})
		}
		if err != nil {
			c.GRPCWeb = true
			conn, versionIf := c.NewVersionClientOrDieWithContext(ctx)
			defer utilio.Close(conn)

			_, err := versionIf.Version(ctx, &empty.Empty{})
			if err == nil {
				log.Warnf("Failed to invoke grpc call. Use flag --grpc-web in grpc calls to suppress this warning message.")
			} else {
				c.GRPCWeb = false
			}
		}
	}
	if localCfg != nil {
		err = c.refreshAuthToken(ctx, localCfg, ctxName, opts.ConfigPath)
		if err != nil {
			return nil, err
		}
	}

	return &c, nil
}

// clientCertFromContext returns the client certificate configured for a local config context, or nil
// if none is configured.
func clientCertFromContext(server *localconfig.Server) (*tls.Certificate, error) {
	certPEM, keyPEM, err := server.ClientCertPEM()
	if err != nil || certPEM == nil {
		return nil, err
	}
	clientCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	return &clientCert, nil
}

// OIDCConfig returns OAuth2 client config and a OpenID Provider based on Argo CD settings
// ctx can hold an appropriate http.Client to use for the exchange
func (c *client) OIDCConfig(ctx context.Context, set *settingspkg.Settings) (*oauth2.Config, *oidc.Provider, error) {
	var clientID string
	var issuerURL string
	var scopes []string
	switch {
	case set.OIDCConfig != nil && set.OIDCConfig.Issuer != "":
		if set.OIDCConfig.CLIClientID != "" {
			clientID = set.OIDCConfig.CLIClientID
		} else {
			clientID = set.OIDCConfig.ClientID
		}
		issuerURL = set.OIDCConfig.Issuer
		scopes = oidcutil.GetScopesOrDefault(set.OIDCConfig.Scopes)
	case set.DexConfig != nil && len(set.DexConfig.Connectors) > 0:
		clientID = common.ArgoCDCLIClientAppID
		scopes = append(oidcutil.GetScopesOrDefault(nil), common.DexFederatedScope)
		issuerURL = fmt.Sprintf("%s%s", set.URL, common.DexAPIEndpoint)
	default:
		return nil, nil, fmt.Errorf("%s is not configured with SSO", c.ServerAddr)
	}
	provider, err := oidc.NewProvider(ctx, issuerURL)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to query provider %q: %w", issuerURL, err)
	}
	oidcConf, err := oidcutil.ParseConfig(provider)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to parse provider config: %w", err)
	}
	if oidcutil.OfflineAccess(oidcConf.ScopesSupported) {
		scopes = append(scopes, oidc.ScopeOfflineAccess)
	}
	oauth2conf := oauth2.Config{
		ClientID: clientID,
		Scopes:   scopes,
		Endpoint: provider.Endpoint(),
	}
	return &oauth2conf, provider, nil
}

// HTTPClient returns a HTTPClient appropriate for performing OAuth, based on TLS settings
func (c *client) HTTPClient() (*http.Client, error) {
	tlsConfig, err := c.tlsConfig()
	if err != nil {
		return nil, err
	}

	headers, err := parseHeaders(c.Headers)
	if err != nil {
		return nil, err
	}

	if c.UserAgent != "" {
		headers.Set("User-Agent", c.UserAgent)
	}

	d := &net.Dialer{
		Timeout:   30 * time.Second,
		KeepAlive: 30 * time.Second,
	}

	return &http.Client{
		Transport: &http_util.TransportWithHeader{
			RoundTripper: &http.Transport{
				TLSClientConfig:       tlsConfig,
				Proxy:                 http.ProxyFromEnvironment,
				DialContext:           d.DialContext,
				TLSHandshakeTimeout:   10 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
			},
			Header: headers,
		},
	}, nil
}

// refreshAuthToken refreshes a JWT auth token if it is invalid (e.g. expired)
func (c *client) refreshAuthToken(ctx context.Context, localCfg *localconfig.LocalConfig, ctxName, configPath string) error {
	if c.RefreshToken == "" {
		// If we have no refresh token, there's no point in doing anything
		return nil
	}
	configCtx, err := localCfg.ResolveContext(ctxName)
	if err != nil {
		return err
	}
	parser := jwt.NewParser(jwt.WithoutClaimsValidation())
	var claims jwt.RegisteredClaims
	_, _, err = parser.ParseUnverified(configCtx.User.AuthToken, &claims)
	if err != nil {
		return err
	}
	validator := jwt.NewValidator()
	if validator.Validate(claims) == nil {
		// token is still valid
		return nil
	}

	log.Debug("Auth token no longer valid. Refreshing")
	// Bound the whole exchange. HTTPClient() caps only the dial and the TLS
	// handshake, so an OIDC provider (or Dex behind the API server) that
	// accepts the connection and never answers would otherwise block every
	// command until the user interrupts it.
	timeout := c.authRefreshTimeout
	if timeout <= 0 {
		timeout = DefaultAuthRefreshTimeout
	}
	refreshCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	rawIDToken, refreshToken, err := c.redeemRefreshToken(refreshCtx)
	if err != nil {
		if ctx.Err() == nil && errors.Is(refreshCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("timed out after %s refreshing the auth token (set --auth-refresh-timeout to change this): %w", timeout, err)
		}
		return err
	}
	c.AuthToken = rawIDToken
	// When the oidc provider returns an empty refresh token, use the existing refresh token
	if refreshToken != "" {
		c.RefreshToken = refreshToken
	}

	localCfg.UpsertUser(localconfig.User{
		Name:         ctxName,
		AuthToken:    c.AuthToken,
		RefreshToken: c.RefreshToken,
	})
	err = localconfig.WriteLocalConfig(*localCfg, configPath)
	if err != nil {
		return err
	}
	return nil
}

// redeemRefreshToken performs the exchange of a refresh_token for a new id_token and refresh_token
func (c *client) redeemRefreshToken(ctx context.Context) (string, string, error) {
	setConn, setIf, err := c.NewSettingsClientWithContext(ctx)
	if err != nil {
		return "", "", err
	}
	defer func() { _ = setConn.Close() }()
	httpClient, err := c.HTTPClient()
	if err != nil {
		return "", "", err
	}
	ctx = oidc.ClientContext(ctx, httpClient)
	acdSet, err := setIf.Get(ctx, &settingspkg.SettingsQuery{})
	if err != nil {
		return "", "", err
	}
	oauth2conf, _, err := c.OIDCConfig(ctx, acdSet)
	if err != nil {
		return "", "", err
	}
	t := &oauth2.Token{
		RefreshToken: c.RefreshToken,
	}
	token, err := oauth2conf.TokenSource(ctx, t).Token()
	if err != nil {
		return "", "", err
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok {
		return "", "", errors.New("no id_token in token response")
	}
	refreshToken, _ := token.Extra("refresh_token").(string)
	return rawIDToken, refreshToken, nil
}

// NewClientOrDie creates a new API client from a set of config options, or fails fatally if the new client creation fails.
func NewClientOrDie(opts *ClientOptions) Client {
	return NewClientOrDieWithContext(context.Background(), opts)
}

// NewClientOrDieWithContext is NewClientWithContext, failing fatally if the new client creation fails.
func NewClientOrDieWithContext(ctx context.Context, opts *ClientOptions) Client {
	client, err := NewClientWithContext(ctx, opts)
	if err != nil {
		log.Fatal(err)
	}
	return client
}

// JwtCredentials implements the gRPC credentials.Credentials interface which we is used to do
// grpc.WithPerRPCCredentials(), for authentication
type jwtCredentials struct {
	Token string
}

func (c jwtCredentials) RequireTransportSecurity() bool {
	return false
}

func (c jwtCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{
		MetaDataTokenKey: c.Token,
	}, nil
}

func (c *client) newConn(ctx context.Context) (*grpc.ClientConn, io.Closer, error) {
	closers := make([]io.Closer, 0)
	serverAddr := c.ServerAddr
	network := "tcp"
	if c.GRPCWeb || c.GRPCWebRootPath != "" {
		// start local grpc server which proxies requests using grpc-web protocol
		addr, closer, err := c.useGRPCProxy(ctx)
		if err != nil {
			return nil, nil, err
		}
		network = addr.Network()
		serverAddr = addr.String()
		closers = append(closers, closer)
	}

	var creds credentials.TransportCredentials
	if !c.PlainText && !c.GRPCWeb && c.GRPCWebRootPath == "" {
		tlsConfig, err := c.tlsConfig()
		if err != nil {
			return nil, nil, err
		}
		creds = credentials.NewTLS(tlsConfig)
	}
	endpointCredentials := jwtCredentials{
		Token: c.AuthToken,
	}
	retryOpts := []grpc_retry.CallOption{
		grpc_retry.WithMax(3),
		grpc_retry.WithBackoff(grpc_retry.BackoffLinear(1000 * time.Millisecond)),
	}
	var dialOpts []grpc.DialOption
	dialOpts = append(dialOpts, grpc.WithPerRPCCredentials(endpointCredentials))
	dialOpts = append(dialOpts, grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(MaxGRPCMessageSize), grpc.MaxCallSendMsgSize(MaxGRPCMessageSize)))
	dialOpts = append(dialOpts, grpc.WithStreamInterceptor(grpc_util.RetryOnlyForServerStreamInterceptor(retryOpts...)))
	dialOpts = append(dialOpts, grpc.WithUnaryInterceptor(grpc_retry.UnaryClientInterceptor(retryOpts...)))
	dialOpts = append(dialOpts, grpc.WithStatsHandler(otelgrpc.NewClientHandler()))

	headers, err := parseHeaders(c.Headers)
	if err != nil {
		return nil, nil, err
	}
	for k, vs := range headers {
		for _, v := range vs {
			ctx = metadata.AppendToOutgoingContext(ctx, k, v)
		}
	}

	if c.UserAgent != "" {
		dialOpts = append(dialOpts, grpc.WithUserAgent(c.UserAgent))
	}
	conn, e := grpc_util.BlockingNewClient(ctx, network, serverAddr, creds, dialOpts...)
	closers = append(closers, conn)
	return conn, utilio.NewCloser(func() error {
		var firstErr error
		for i := range closers {
			err := closers[i].Close()
			if err != nil {
				firstErr = err
			}
		}
		return firstErr
	}), e
}

func (c *client) tlsConfig() (*tls.Config, error) {
	var tlsConfig tls.Config
	if len(c.CertPEMData) > 0 {
		cp := tls_util.BestEffortSystemCertPool()
		if !cp.AppendCertsFromPEM(c.CertPEMData) {
			return nil, errors.New("credentials: failed to append certificates")
		}
		tlsConfig.RootCAs = cp
	}
	if c.ClientCert != nil {
		tlsConfig.Certificates = append(tlsConfig.Certificates, *c.ClientCert)
	}
	if c.Insecure {
		tlsConfig.InsecureSkipVerify = true
	}
	return &tlsConfig, nil
}

func (c *client) ClientOptions() ClientOptions {
	return ClientOptions{
		ServerAddr: c.ServerAddr,
		PlainText:  c.PlainText,
		Insecure:   c.Insecure,
		AuthToken:  c.AuthToken,
	}
}

func (c *client) NewRepoClientWithContext(ctx context.Context) (io.Closer, repositorypkg.RepositoryServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	repoIf := repositorypkg.NewRepositoryServiceClient(conn)
	return closer, repoIf, nil
}

func (c *client) NewRepoClientOrDieWithContext(ctx context.Context) (io.Closer, repositorypkg.RepositoryServiceClient) {
	conn, repoIf, err := c.NewRepoClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, repoIf
}

func (c *client) NewRepoCredsClientWithContext(ctx context.Context) (io.Closer, repocredspkg.RepoCredsServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	repoIf := repocredspkg.NewRepoCredsServiceClient(conn)
	return closer, repoIf, nil
}

func (c *client) NewRepoCredsClientOrDieWithContext(ctx context.Context) (io.Closer, repocredspkg.RepoCredsServiceClient) {
	conn, repoIf, err := c.NewRepoCredsClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, repoIf
}

func (c *client) NewCertClientWithContext(ctx context.Context) (io.Closer, certificatepkg.CertificateServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	certIf := certificatepkg.NewCertificateServiceClient(conn)
	return closer, certIf, nil
}

func (c *client) NewCertClientOrDieWithContext(ctx context.Context) (io.Closer, certificatepkg.CertificateServiceClient) {
	conn, certIf, err := c.NewCertClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, certIf
}

func (c *client) NewClusterClientWithContext(ctx context.Context) (io.Closer, clusterpkg.ClusterServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	clusterIf := clusterpkg.NewClusterServiceClient(conn)
	return closer, clusterIf, nil
}

func (c *client) NewClusterClientOrDieWithContext(ctx context.Context) (io.Closer, clusterpkg.ClusterServiceClient) {
	conn, clusterIf, err := c.NewClusterClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, clusterIf
}

func (c *client) NewGPGKeyClientWithContext(ctx context.Context) (io.Closer, gpgkeypkg.GPGKeyServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	gpgkeyIf := gpgkeypkg.NewGPGKeyServiceClient(conn)
	return closer, gpgkeyIf, nil
}

func (c *client) NewGPGKeyClientOrDieWithContext(ctx context.Context) (io.Closer, gpgkeypkg.GPGKeyServiceClient) {
	conn, gpgkeyIf, err := c.NewGPGKeyClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, gpgkeyIf
}

func (c *client) NewApplicationClientWithContext(ctx context.Context) (io.Closer, applicationpkg.ApplicationServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	appIf := applicationpkg.NewApplicationServiceClient(conn)
	return closer, appIf, nil
}

func (c *client) NewApplicationSetClientWithContext(ctx context.Context) (io.Closer, applicationsetpkg.ApplicationSetServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	appIf := applicationsetpkg.NewApplicationSetServiceClient(conn)
	return closer, appIf, nil
}

func (c *client) NewApplicationClientOrDieWithContext(ctx context.Context) (io.Closer, applicationpkg.ApplicationServiceClient) {
	conn, appIf, err := c.NewApplicationClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, appIf
}

func (c *client) NewNotificationClientWithContext(ctx context.Context) (io.Closer, notificationpkg.NotificationServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	notifIf := notificationpkg.NewNotificationServiceClient(conn)
	return closer, notifIf, nil
}

func (c *client) NewNotificationClientOrDieWithContext(ctx context.Context) (io.Closer, notificationpkg.NotificationServiceClient) {
	conn, notifIf, err := c.NewNotificationClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, notifIf
}

func (c *client) NewApplicationSetClientOrDieWithContext(ctx context.Context) (io.Closer, applicationsetpkg.ApplicationSetServiceClient) {
	conn, repoIf, err := c.NewApplicationSetClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, repoIf
}

func (c *client) NewSessionClientWithContext(ctx context.Context) (io.Closer, sessionpkg.SessionServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	sessionIf := sessionpkg.NewSessionServiceClient(conn)
	return closer, sessionIf, nil
}

func (c *client) NewSessionClientOrDieWithContext(ctx context.Context) (io.Closer, sessionpkg.SessionServiceClient) {
	conn, sessionIf, err := c.NewSessionClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, sessionIf
}

func (c *client) NewSettingsClientWithContext(ctx context.Context) (io.Closer, settingspkg.SettingsServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	setIf := settingspkg.NewSettingsServiceClient(conn)
	return closer, setIf, nil
}

func (c *client) NewSettingsClientOrDieWithContext(ctx context.Context) (io.Closer, settingspkg.SettingsServiceClient) {
	conn, setIf, err := c.NewSettingsClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, setIf
}

func (c *client) NewVersionClientWithContext(ctx context.Context) (io.Closer, versionpkg.VersionServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	versionIf := versionpkg.NewVersionServiceClient(conn)
	return closer, versionIf, nil
}

func (c *client) NewVersionClientOrDieWithContext(ctx context.Context) (io.Closer, versionpkg.VersionServiceClient) {
	conn, versionIf, err := c.NewVersionClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, versionIf
}

func (c *client) NewProjectClientWithContext(ctx context.Context) (io.Closer, projectpkg.ProjectServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	projIf := projectpkg.NewProjectServiceClient(conn)
	return closer, projIf, nil
}

func (c *client) NewProjectClientOrDieWithContext(ctx context.Context) (io.Closer, projectpkg.ProjectServiceClient) {
	conn, projIf, err := c.NewProjectClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, projIf
}

func (c *client) NewAccountClientWithContext(ctx context.Context) (io.Closer, accountpkg.AccountServiceClient, error) {
	conn, closer, err := c.newConn(ctx)
	if err != nil {
		return nil, nil, err
	}
	usrIf := accountpkg.NewAccountServiceClient(conn)
	return closer, usrIf, nil
}

func (c *client) NewAccountClientOrDieWithContext(ctx context.Context) (io.Closer, accountpkg.AccountServiceClient) {
	conn, usrIf, err := c.NewAccountClientWithContext(ctx)
	if err != nil {
		log.Fatalf("Failed to establish connection to %s: %v", c.ServerAddr, err)
	}
	return conn, usrIf
}

func (c *client) NewRepoClient() (io.Closer, repositorypkg.RepositoryServiceClient, error) {
	return c.NewRepoClientWithContext(context.Background())
}

func (c *client) NewRepoClientOrDie() (io.Closer, repositorypkg.RepositoryServiceClient) {
	return c.NewRepoClientOrDieWithContext(context.Background())
}

func (c *client) NewRepoCredsClient() (io.Closer, repocredspkg.RepoCredsServiceClient, error) {
	return c.NewRepoCredsClientWithContext(context.Background())
}

func (c *client) NewRepoCredsClientOrDie() (io.Closer, repocredspkg.RepoCredsServiceClient) {
	return c.NewRepoCredsClientOrDieWithContext(context.Background())
}

func (c *client) NewCertClient() (io.Closer, certificatepkg.CertificateServiceClient, error) {
	return c.NewCertClientWithContext(context.Background())
}

func (c *client) NewCertClientOrDie() (io.Closer, certificatepkg.CertificateServiceClient) {
	return c.NewCertClientOrDieWithContext(context.Background())
}

func (c *client) NewClusterClient() (io.Closer, clusterpkg.ClusterServiceClient, error) {
	return c.NewClusterClientWithContext(context.Background())
}

func (c *client) NewClusterClientOrDie() (io.Closer, clusterpkg.ClusterServiceClient) {
	return c.NewClusterClientOrDieWithContext(context.Background())
}

func (c *client) NewGPGKeyClient() (io.Closer, gpgkeypkg.GPGKeyServiceClient, error) {
	return c.NewGPGKeyClientWithContext(context.Background())
}

func (c *client) NewGPGKeyClientOrDie() (io.Closer, gpgkeypkg.GPGKeyServiceClient) {
	return c.NewGPGKeyClientOrDieWithContext(context.Background())
}

func (c *client) NewApplicationClient() (io.Closer, applicationpkg.ApplicationServiceClient, error) {
	return c.NewApplicationClientWithContext(context.Background())
}

func (c *client) NewApplicationClientOrDie() (io.Closer, applicationpkg.ApplicationServiceClient) {
	return c.NewApplicationClientOrDieWithContext(context.Background())
}

func (c *client) NewApplicationSetClient() (io.Closer, applicationsetpkg.ApplicationSetServiceClient, error) {
	return c.NewApplicationSetClientWithContext(context.Background())
}

func (c *client) NewApplicationSetClientOrDie() (io.Closer, applicationsetpkg.ApplicationSetServiceClient) {
	return c.NewApplicationSetClientOrDieWithContext(context.Background())
}

func (c *client) NewNotificationClient() (io.Closer, notificationpkg.NotificationServiceClient, error) {
	return c.NewNotificationClientWithContext(context.Background())
}

func (c *client) NewNotificationClientOrDie() (io.Closer, notificationpkg.NotificationServiceClient) {
	return c.NewNotificationClientOrDieWithContext(context.Background())
}

func (c *client) NewSessionClient() (io.Closer, sessionpkg.SessionServiceClient, error) {
	return c.NewSessionClientWithContext(context.Background())
}

func (c *client) NewSessionClientOrDie() (io.Closer, sessionpkg.SessionServiceClient) {
	return c.NewSessionClientOrDieWithContext(context.Background())
}

func (c *client) NewSettingsClient() (io.Closer, settingspkg.SettingsServiceClient, error) {
	return c.NewSettingsClientWithContext(context.Background())
}

func (c *client) NewSettingsClientOrDie() (io.Closer, settingspkg.SettingsServiceClient) {
	return c.NewSettingsClientOrDieWithContext(context.Background())
}

func (c *client) NewVersionClient() (io.Closer, versionpkg.VersionServiceClient, error) {
	return c.NewVersionClientWithContext(context.Background())
}

func (c *client) NewVersionClientOrDie() (io.Closer, versionpkg.VersionServiceClient) {
	return c.NewVersionClientOrDieWithContext(context.Background())
}

func (c *client) NewProjectClient() (io.Closer, projectpkg.ProjectServiceClient, error) {
	return c.NewProjectClientWithContext(context.Background())
}

func (c *client) NewProjectClientOrDie() (io.Closer, projectpkg.ProjectServiceClient) {
	return c.NewProjectClientOrDieWithContext(context.Background())
}

func (c *client) NewAccountClient() (io.Closer, accountpkg.AccountServiceClient, error) {
	return c.NewAccountClientWithContext(context.Background())
}

func (c *client) NewAccountClientOrDie() (io.Closer, accountpkg.AccountServiceClient) {
	return c.NewAccountClientOrDieWithContext(context.Background())
}

func (c *client) WatchApplicationSetWithRetry(ctx context.Context, appSetName, _ string) chan *v1alpha1.ApplicationSetWatchEvent {
	appSetEventCh := make(chan *v1alpha1.ApplicationSetWatchEvent)
	cancelled := false
	appSetName, appSetNs := argo.ParseFromQualifiedName(appSetName, "")
	go func() {
		defer close(appSetEventCh)
		for !cancelled {
			conn, appsetIf, err := c.NewApplicationSetClientWithContext(ctx)
			if err == nil {
				var wc applicationsetpkg.ApplicationSetService_WatchClient
				wc, err = appsetIf.Watch(ctx, &applicationsetpkg.ApplicationSetWatchQuery{
					Name:            appSetName,
					AppSetNamespace: appSetNs,
				})
				if err == nil {
					for {
						var appSetEvent *v1alpha1.ApplicationSetWatchEvent
						appSetEvent, err = wc.Recv()
						if err != nil {
							break
						}
						appSetEventCh <- appSetEvent
					}
				}
			}
			if err != nil {
				if isCanceledContextErr(err) {
					cancelled = true
				} else {
					time.Sleep(1 * time.Second)
				}
			}
			if conn != nil {
				_ = conn.Close()
			}
		}
	}()

	return appSetEventCh
}

// WatchApplicationWithRetry returns a channel of watch events for an application, retrying the
// watch upon errors. Closes the returned channel when the context is cancelled.
func (c *client) WatchApplicationWithRetry(ctx context.Context, appName string, revision string) chan *v1alpha1.ApplicationWatchEvent {
	appEventsCh := make(chan *v1alpha1.ApplicationWatchEvent)
	cancelled := false
	appName, appNs := argo.ParseFromQualifiedName(appName, "")
	go func() {
		defer close(appEventsCh)
		for !cancelled {
			conn, appIf, err := c.NewApplicationClientWithContext(ctx)
			if err == nil {
				var wc applicationpkg.ApplicationService_WatchClient
				wc, err = appIf.Watch(ctx, &applicationpkg.ApplicationQuery{
					Name:            &appName,
					AppNamespace:    &appNs,
					ResourceVersion: &revision,
				})
				if err == nil {
					for {
						var appEvent *v1alpha1.ApplicationWatchEvent
						appEvent, err = wc.Recv()
						if err != nil {
							break
						}
						revision = appEvent.Application.ResourceVersion
						appEventsCh <- appEvent
					}
				}
			}
			if err != nil {
				if isCanceledContextErr(err) {
					cancelled = true
				} else {
					time.Sleep(1 * time.Second)
				}
			}
			if conn != nil {
				_ = conn.Close()
			}
		}
	}()
	return appEventsCh
}

func isCanceledContextErr(err error) bool {
	if err != nil && errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if stat, ok := status.FromError(err); ok {
		if stat.Code() == codes.Canceled || stat.Code() == codes.DeadlineExceeded {
			return true
		}
	}
	return false
}

func parseHeaders(headerStrings []string) (http.Header, error) {
	headers := http.Header{}
	for _, kv := range headerStrings {
		i := strings.IndexByte(kv, ':')
		// zero means meaningless empty header name
		if i <= 0 {
			return nil, fmt.Errorf("additional headers must be colon(:)-separated: %s", kv)
		}
		headers.Add(kv[0:i], kv[i+1:])
	}
	return headers, nil
}
