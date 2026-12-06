package helm

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	gocache "github.com/patrickmn/go-cache"
	log "github.com/sirupsen/logrus"

	argoutils "github.com/argoproj/argo-cd/v3/util"
	cryptoutil "github.com/argoproj/argo-cd/v3/util/crypto"
	"github.com/argoproj/argo-cd/v3/util/env"
	"github.com/argoproj/argo-cd/v3/util/proxy"
	"github.com/argoproj/argo-cd/v3/util/workloadidentity"
)

// In memory cache for storing Azure tokens
var azureTokenCache *gocache.Cache

func init() {
	azureTokenCache = gocache.New(gocache.NoExpiration, 0)
}

// StoreToken stores a token in the cache
func storeAzureToken(key, token string, expiration time.Duration) {
	azureTokenCache.Set(key, token, expiration)
}

type Creds interface {
	GetUsername() string
	GetPassword() (string, error)
	GetCAPath() string
	GetCertData() []byte
	GetKeyData() []byte
	GetInsecureSkipVerify() bool
}

var _ Creds = HelmCreds{}

type HelmCreds struct {
	Username           string
	Password           string
	CAPath             string
	CertData           []byte
	KeyData            []byte
	InsecureSkipVerify bool
}

func (creds HelmCreds) GetUsername() string {
	return creds.Username
}

func (creds HelmCreds) GetPassword() (string, error) {
	return creds.Password, nil
}

func (creds HelmCreds) GetCAPath() string {
	return creds.CAPath
}

func (creds HelmCreds) GetCertData() []byte {
	return creds.CertData
}

func (creds HelmCreds) GetKeyData() []byte {
	return creds.KeyData
}

func (creds HelmCreds) GetInsecureSkipVerify() bool {
	return creds.InsecureSkipVerify
}

var _ Creds = AzureWorkloadIdentityCreds{}

type AzureWorkloadIdentityCreds struct {
	repoURL            string
	CAPath             string
	CertData           []byte
	KeyData            []byte
	InsecureSkipVerify bool
	tokenProvider      workloadidentity.TokenProvider
}

func (creds AzureWorkloadIdentityCreds) GetUsername() string {
	return workloadidentity.EmptyGuid
}

func (creds AzureWorkloadIdentityCreds) GetPassword() (string, error) {
	return creds.GetAccessToken()
}

func (creds AzureWorkloadIdentityCreds) GetCAPath() string {
	return creds.CAPath
}

func (creds AzureWorkloadIdentityCreds) GetCertData() []byte {
	return creds.CertData
}

func (creds AzureWorkloadIdentityCreds) GetKeyData() []byte {
	return creds.KeyData
}

func (creds AzureWorkloadIdentityCreds) GetInsecureSkipVerify() bool {
	return creds.InsecureSkipVerify
}

func NewAzureWorkloadIdentityCreds(repoURL string, caPath string, certData []byte, keyData []byte, insecureSkipVerify bool, tokenProvider workloadidentity.TokenProvider) AzureWorkloadIdentityCreds {
	return AzureWorkloadIdentityCreds{
		repoURL:            repoURL,
		CAPath:             caPath,
		CertData:           certData,
		KeyData:            keyData,
		InsecureSkipVerify: insecureSkipVerify,
		tokenProvider:      tokenProvider,
	}
}

func (creds AzureWorkloadIdentityCreds) GetAccessToken() (string, error) {
	registryHost, _, _ := strings.Cut(creds.repoURL, "/")
	ctx := context.Background()

	// Compute hash as key for refresh token in the cache
	key, err := argoutils.GenerateCacheKey("accesstoken-%s", registryHost)
	if err != nil {
		return "", fmt.Errorf("failed to compute key for cache: %w", err)
	}

	// Check cache for GitHub transport which helps fetch an API token
	t, found := azureTokenCache.Get(key)
	if found {
		fmt.Println("access token found token in cache")
		return t.(string), nil
	}

	tokenParams, err := creds.challengeAzureContainerRegistry(ctx, registryHost)
	if err != nil {
		return "", fmt.Errorf("failed to challenge Azure Container Registry: %w", err)
	}

	token, err := creds.getAccessTokenAfterChallenge(ctx, tokenParams)
	if err != nil {
		return "", fmt.Errorf("failed to get Azure access token after challenge: %w", err)
	}

	tokenExpiry, err := getJWTExpiry(token)
	if err != nil {
		log.Warnf("failed to get token expiry from JWT: %v, using current time as fallback", err)
		tokenExpiry = time.Now()
	}

	cacheExpiry := workloadidentity.CalculateCacheExpiryBasedOnTokenExpiry(tokenExpiry)
	if cacheExpiry > 0 {
		storeAzureToken(key, token, cacheExpiry)
	}
	return token, nil
}

func getJWTExpiry(token string) (time.Time, error) {
	parser := jwt.NewParser()
	claims := jwt.MapClaims{}
	_, _, err := parser.ParseUnverified(token, claims)
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to parse JWT: %w", err)
	}
	exp, err := claims.GetExpirationTime()
	if err != nil {
		return time.Time{}, fmt.Errorf("'exp' claim not found or invalid in token: %w", err)
	}
	return time.UnixMilli(exp.UnixMilli()), nil
}

func (creds AzureWorkloadIdentityCreds) getAccessTokenAfterChallenge(ctx context.Context, tokenParams map[string]string) (string, error) {
	realm := tokenParams["realm"]
	service := tokenParams["service"]

	armTokenScope := env.StringFromEnv("AZURE_ARM_TOKEN_RESOURCE", "https://management.core.windows.net")
	armAccessToken, err := creds.tokenProvider.GetToken(armTokenScope + "/.default")
	if err != nil {
		return "", fmt.Errorf("failed to get Azure access token: %w", err)
	}

	parsedURL, _ := url.Parse(realm)
	parsedURL.Path = "/oauth2/exchange"
	refreshTokenURL := parsedURL.String()

	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: creds.azureRegistryHTTPTransport(),
	}

	formValues := url.Values{}
	formValues.Add("grant_type", "access_token")
	formValues.Add("service", service)
	formValues.Add("access_token", armAccessToken.AccessToken)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, refreshTokenURL, strings.NewReader(formValues.Encode()))
	if err != nil {
		return "", fmt.Errorf("failed to create request to get refresh token: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("unable to connect to registry '%w'", err)
	}

	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to get refresh token: %s", resp.Status)
	}

	if err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}

	type Response struct {
		RefreshToken string `json:"refresh_token"`
	}

	var res Response
	err = json.Unmarshal(body, &res)
	if err != nil {
		return "", fmt.Errorf("failed to unmarshal response body: %w", err)
	}

	return res.RefreshToken, nil
}

// azureRegistryHTTPTransport is used for ACR challenge and token exchange.
// An empty proxy URL makes GetCallback honor HTTP_PROXY / HTTPS_PROXY / NO_PROXY
// so workload-identity auth works when repo-server is behind an HTTP proxy.
func (creds AzureWorkloadIdentityCreds) azureRegistryHTTPTransport() *http.Transport {
	return &http.Transport{
		Proxy: proxy.GetCallback("", ""),
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: creds.GetInsecureSkipVerify(),
		},
	}
}

func (creds AzureWorkloadIdentityCreds) challengeAzureContainerRegistry(ctx context.Context, azureContainerRegistry string) (map[string]string, error) {
	requestURL := fmt.Sprintf("https://%s/v2/", azureContainerRegistry)

	client := &http.Client{
		Timeout:   10 * time.Second,
		Transport: creds.azureRegistryHTTPTransport(),
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, http.NoBody)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("unable to connect to registry '%w'", err)
	}

	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Www-Authenticate") == "" {
		return nil, fmt.Errorf("registry '%s' did not issue a challenge", azureContainerRegistry)
	}

	authenticate := resp.Header.Get("Www-Authenticate")
	tokens := strings.Split(authenticate, " ")

	if !strings.EqualFold(tokens[0], "bearer") {
		return nil, fmt.Errorf("registry does not allow 'Bearer' authentication, got '%s'", tokens[0])
	}

	tokenParams := make(map[string]string)

	for token := range strings.SplitSeq(tokens[1], ",") {
		kvPair := strings.Split(token, "=")
		tokenParams[kvPair[0]] = strings.Trim(kvPair[1], "\"")
	}

	if _, realmExists := tokenParams["realm"]; !realmExists {
		return nil, errors.New("realm parameter not found in challenge")
	}

	if _, serviceExists := tokenParams["service"]; !serviceExists {
		return nil, errors.New("service parameter not found in challenge")
	}

	return tokenParams, nil
}

// cacheKeyProvider is an optional interface that custom Helm Creds
// implementations can implement to provide a deterministic, non-empty identity
// component for cache scoping. Custom Creds that do not implement this
// interface are treated as uncacheable so credentials are never shared across
// project boundaries.
type cacheKeyProvider interface {
	CacheKey() string
}

func writeHelmCreds(b *cryptoutil.CacheScopeFingerprintBuilder, c HelmCreds) {
	b.WriteString("helm")
	b.WriteString(c.Username)
	b.WriteString(c.Password)
	b.WriteString(c.CAPath)
	b.WriteBytes(c.CertData)
	b.WriteBytes(c.KeyData)
	b.WriteBool(c.InsecureSkipVerify)
}

func writeAzureWorkloadIdentityCreds(b *cryptoutil.CacheScopeFingerprintBuilder, c AzureWorkloadIdentityCreds) {
	b.WriteString("azure-workload-identity")
	b.WriteString(c.repoURL)
	b.WriteString(c.CAPath)
	b.WriteBytes(c.CertData)
	b.WriteBytes(c.KeyData)
	b.WriteBool(c.InsecureSkipVerify)
}

func writeCredsFingerprint(b *cryptoutil.CacheScopeFingerprintBuilder, creds Creds) bool {
	switch c := creds.(type) {
	case nil:
		b.WriteString("nop")
	case HelmCreds:
		writeHelmCreds(b, c)
	case *HelmCreds:
		if c == nil {
			b.WriteString("nop")
		} else {
			writeHelmCreds(b, *c)
		}
	case AzureWorkloadIdentityCreds:
		writeAzureWorkloadIdentityCreds(b, c)
	case *AzureWorkloadIdentityCreds:
		if c == nil {
			b.WriteString("nop")
		} else {
			writeAzureWorkloadIdentityCreds(b, *c)
		}
	case cacheKeyProvider:
		if v := reflect.ValueOf(c); v.Kind() == reflect.Pointer && v.IsNil() {
			return false
		}
		key := c.CacheKey()
		if key == "" {
			return false
		}
		b.WriteString("custom")
		b.WriteString(key)
	default:
		return false
	}
	return true
}

func safeCacheURLPrefix(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	if strings.Contains(rawURL, "://") {
		if u, err := url.Parse(rawURL); err == nil && u.Scheme != "" && u.Opaque == "" {
			u.User = nil
			return u.String()
		}
		return "redacted-url"
	}
	if !strings.Contains(rawURL, "@") {
		if u, err := url.Parse("dummy://" + rawURL); err == nil && u.Opaque == "" {
			u.User = nil
			return strings.TrimPrefix(u.String(), "dummy://")
		}
	}
	return "redacted-url"
}

// AuthCacheScope returns a non-reversible PBKDF2-HMAC-SHA256 hex digest scoping
// cached Helm index, tags, and chart archives to the effective authentication
// and transport configuration. Returns ("", false) when creds cannot be safely
// fingerprinted.
func AuthCacheScope(repoURL string, creds Creds, enableOCI bool, plainHTTP bool, proxy string, noProxy string) (string, bool) {
	var b cryptoutil.CacheScopeFingerprintBuilder
	b.WriteString("helm-scope")
	if !writeCredsFingerprint(&b, creds) {
		return "", false
	}
	b.WriteString(repoURL)
	b.WriteBool(enableOCI)
	b.WriteBool(plainHTTP)
	b.WriteString(proxy)
	b.WriteString(noProxy)
	return b.Sum(), true
}

// IndexCacheKey returns the credential-scoped cache key for Helm index.yaml
// entries. Plaintext credentials and embedded URL userinfo are never included.
func IndexCacheKey(repoURL string, creds Creds, enableOCI bool, plainHTTP bool, proxy string, noProxy string) (string, bool) {
	scope, ok := AuthCacheScope(repoURL, creds, enableOCI, plainHTTP, proxy, noProxy)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%s|%s", safeCacheURLPrefix(repoURL), scope), true
}

// TagsCacheKey returns the credential-scoped cache key for Helm OCI tag
// listings. Plaintext credentials and embedded URL userinfo are never included.
func TagsCacheKey(repoURL string, chart string, creds Creds, enableOCI bool, plainHTTP bool, proxy string, noProxy string) (string, bool) {
	tagsURL := strings.Replace(fmt.Sprintf("%s/%s", repoURL, chart), "https://", "", 1)
	scope, ok := AuthCacheScope(tagsURL, creds, enableOCI, plainHTTP, proxy, noProxy)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%s|%s", safeCacheURLPrefix(tagsURL), scope), true
}
