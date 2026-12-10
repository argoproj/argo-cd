package git

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test vectors from aws/git-remote-codecommit (test/git_url_test.py, commit 80bad9b).
var (
	codeCommitTestTime  = time.Date(2017, 12, 24, 11, 53, 20, 0, time.UTC)
	codeCommitTestCreds = aws.Credentials{AccessKeyID: "access", SecretAccessKey: "secret"}
)

const codeCommitTestPassword = "20171224T115320Zb6df2d758a8023b2f000a546417007b65494f3ce8ad0300fd45fcfa173f1959a"

func TestCodeCommitPassword(t *testing.T) {
	tests := []struct {
		name  string
		creds aws.Credentials
		host  string
		time  time.Time
		want  string
	}{
		{
			name:  "upstream test_sign",
			creds: codeCommitTestCreds,
			host:  "git-codecommit.us-west-2.amazonaws.com",
			time:  codeCommitTestTime,
			want:  codeCommitTestPassword,
		},
		{
			name:  "upstream test_git_url_with_override",
			creds: codeCommitTestCreds,
			host:  "land.called.honahlee",
			time:  codeCommitTestTime,
			want:  "20171224T115320Za14a37a53035bbceb6e1748247b143124fe7326cdffd3d418236a592ce6158a0",
		},
		{
			name:  "session token is not part of the signature",
			creds: aws.Credentials{AccessKeyID: "access", SecretAccessKey: "secret", SessionToken: "token"},
			host:  "git-codecommit.us-west-2.amazonaws.com",
			time:  codeCommitTestTime,
			want:  codeCommitTestPassword,
		},
		{
			name:  "non-UTC time is signed in UTC",
			creds: codeCommitTestCreds,
			host:  "git-codecommit.us-west-2.amazonaws.com",
			time:  codeCommitTestTime.In(time.FixedZone("UTC-3", -3*3600)),
			want:  codeCommitTestPassword,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, codeCommitPassword(tt.creds, tt.host, "/v1/repos/test_repo", "us-west-2", tt.time))
		})
	}
}

func TestParseCodeCommitURL(t *testing.T) {
	tests := []struct {
		url        string
		ok         bool
		wantHost   string
		wantPath   string
		wantRegion string
	}{
		{url: "https://git-codecommit.us-east-2.amazonaws.com/v1/repos/config", ok: true, wantHost: "git-codecommit.us-east-2.amazonaws.com", wantPath: "/v1/repos/config", wantRegion: "us-east-2"},
		{url: "https://git-codecommit.us-east-2.amazonaws.com/v1/repos/config/", ok: true, wantHost: "git-codecommit.us-east-2.amazonaws.com", wantPath: "/v1/repos/config", wantRegion: "us-east-2"},
		{url: "https://GIT-CODECOMMIT.US-EAST-2.AMAZONAWS.COM/v1/repos/config", ok: true, wantHost: "git-codecommit.us-east-2.amazonaws.com", wantPath: "/v1/repos/config", wantRegion: "us-east-2"},
		{url: "https://git-codecommit-fips.us-gov-west-1.amazonaws.com/v1/repos/config", ok: true, wantHost: "git-codecommit-fips.us-gov-west-1.amazonaws.com", wantPath: "/v1/repos/config", wantRegion: "us-gov-west-1"},
		{url: "https://git-codecommit.cn-north-1.amazonaws.com.cn/v1/repos/config", ok: true, wantHost: "git-codecommit.cn-north-1.amazonaws.com.cn", wantPath: "/v1/repos/config", wantRegion: "cn-north-1"},
		{url: "https://git-codecommit.eusc-de-east-1.amazonaws.eu/v1/repos/config", ok: true, wantHost: "git-codecommit.eusc-de-east-1.amazonaws.eu", wantPath: "/v1/repos/config", wantRegion: "eusc-de-east-1"},
		{url: "http://git-codecommit.us-east-2.amazonaws.com/v1/repos/config"},
		{url: "ssh://git-codecommit.us-east-2.amazonaws.com/v1/repos/config"},
		{url: "git-codecommit.us-east-2.amazonaws.com:v1/repos/config"},
		{url: "https://git-codecommit.us-east-2.amazonaws.com"},
		{url: "https://git-codecommit.us-east-2.amazonaws.com:8443/v1/repos/config"},
		{url: "https://git-codecommit.us-east-1.amazonaws.com.example.com/v1/repos/config"},
		{url: "https://evil-git-codecommit.us-east-1.amazonaws.com/v1/repos/config"},
		{url: "https://github.com/argoproj/argo-cd"},
		{url: "https://user:pass@example.com/v1/repos/config"},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			host, path, region, ok := parseCodeCommitURL(tt.url)
			require.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.wantHost, host)
			assert.Equal(t, tt.wantPath, path)
			assert.Equal(t, tt.wantRegion, region)
		})
	}
}

// useIRSAEnv sets the environment variables EKS injects for IRSA.
func useIRSAEnv(t *testing.T) {
	t.Helper()
	isolateAWSConfig(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("token"), 0o600))
	t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::123456789012:role/argocd-repo-server")
	t.Setenv("AWS_WEB_IDENTITY_TOKEN_FILE", tokenFile)
}

// usePodIdentityEnv sets the environment variables EKS injects for EKS Pod Identity, pointing at agentURL.
func usePodIdentityEnv(t *testing.T, agentURL string) {
	t.Helper()
	isolateAWSConfig(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("token"), 0o600))
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", agentURL)
	t.Setenv("AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE", tokenFile)
}

func TestNewCodeCommitCreds(t *testing.T) {
	const repoURL = "https://git-codecommit.us-east-2.amazonaws.com/v1/repos/config"
	want := CodeCommitCreds{host: "git-codecommit.us-east-2.amazonaws.com", path: "/v1/repos/config", region: "us-east-2", store: NoopCredsStore{}}

	t.Run("IRSA", func(t *testing.T) {
		useIRSAEnv(t)
		creds, ok := NewCodeCommitCreds(repoURL, NoopCredsStore{})
		require.True(t, ok)
		assert.Equal(t, want, creds)
	})
	t.Run("EKS Pod Identity", func(t *testing.T) {
		usePodIdentityEnv(t, "http://169.254.170.23/v1/credentials")
		creds, ok := NewCodeCommitCreds(repoURL, NoopCredsStore{})
		require.True(t, ok)
		assert.Equal(t, want, creds)
	})
	t.Run("no linked role", func(t *testing.T) {
		isolateAWSConfig(t)
		_, ok := NewCodeCommitCreds(repoURL, NoopCredsStore{})
		assert.False(t, ok)
	})
	t.Run("static keys are not a linked role", func(t *testing.T) {
		isolateAWSConfig(t)
		t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
		_, ok := NewCodeCommitCreds(repoURL, NoopCredsStore{})
		assert.False(t, ok)
	})
	t.Run("incomplete IRSA environment", func(t *testing.T) {
		isolateAWSConfig(t)
		t.Setenv("AWS_ROLE_ARN", "arn:aws:iam::123456789012:role/argocd-repo-server")
		_, ok := NewCodeCommitCreds(repoURL, NoopCredsStore{})
		assert.False(t, ok)
	})
	t.Run("incomplete EKS Pod Identity environment", func(t *testing.T) {
		isolateAWSConfig(t)
		t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", "http://169.254.170.23/v1/credentials")
		_, ok := NewCodeCommitCreds(repoURL, NoopCredsStore{})
		assert.False(t, ok)
	})
	t.Run("non-CodeCommit URL", func(t *testing.T) {
		useIRSAEnv(t)
		_, ok := NewCodeCommitCreds("https://github.com/argoproj/argo-cd", NoopCredsStore{})
		assert.False(t, ok)
	})
}

// useCodeCommitTestProvider makes CodeCommitCreds in region use provider and the fixed test clock.
func useCodeCommitTestProvider(t *testing.T, region string, provider aws.CredentialsProvider) {
	t.Helper()
	codeCommitProviders.Store(region, provider)
	codeCommitNow = func() time.Time { return codeCommitTestTime }
	t.Cleanup(func() {
		codeCommitProviders.Delete(region)
		codeCommitNow = time.Now
	})
}

func staticProvider(creds aws.Credentials) aws.CredentialsProvider {
	return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) { return creds, nil })
}

type recordingCredsStore struct {
	username, password string
	removed            bool
}

func (s *recordingCredsStore) Add(username string, password string) string {
	s.username, s.password = username, password
	return "nonce"
}

func (s *recordingCredsStore) Remove(id string) {
	s.removed = id == "nonce"
}

func (s *recordingCredsStore) Environ(id string) []string {
	return []string{"NONCE=" + id}
}

func TestCodeCommitCreds_Environ(t *testing.T) {
	useCodeCommitTestProvider(t, "us-west-2", staticProvider(aws.Credentials{AccessKeyID: "access", SecretAccessKey: "secret", SessionToken: "token"}))
	store := &recordingCredsStore{}
	creds := CodeCommitCreds{host: "git-codecommit.us-west-2.amazonaws.com", path: "/v1/repos/test_repo", region: "us-west-2", store: store}

	closer, env, err := creds.Environ()
	require.NoError(t, err)
	assert.Equal(t, []string{"NONCE=nonce"}, env)
	// The username must not be URL-encoded: it reaches Git through GIT_ASKPASS, not a URL.
	assert.Equal(t, "access%token", store.username)
	assert.Equal(t, codeCommitTestPassword, store.password)

	require.NoError(t, closer.Close())
	assert.True(t, store.removed)
}

// A FIPS URL must be signed for the FIPS host itself, so Git requests stay on the FIPS endpoint.
func TestCodeCommitCreds_FIPSHostIsSigned(t *testing.T) {
	useIRSAEnv(t)
	useCodeCommitTestProvider(t, "us-west-2", staticProvider(codeCommitTestCreds))
	store := &recordingCredsStore{}

	creds, ok := NewCodeCommitCreds("https://git-codecommit-fips.us-west-2.amazonaws.com/v1/repos/test_repo", store)
	require.True(t, ok)
	closer, _, err := creds.Environ()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closer.Close()) })

	fipsHost := "git-codecommit-fips.us-west-2.amazonaws.com"
	assert.Equal(t, codeCommitPassword(codeCommitTestCreds, fipsHost, "/v1/repos/test_repo", "us-west-2", codeCommitTestTime), store.password)
	assert.NotEqual(t, codeCommitTestPassword, store.password, "password must not be signed for the non-FIPS host")
}

func TestCodeCommitCreds_EnvironProviderError(t *testing.T) {
	useCodeCommitTestProvider(t, "us-west-2", aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{}, errors.New("no identity")
	}))
	store := &recordingCredsStore{}
	creds := CodeCommitCreds{host: "git-codecommit.us-west-2.amazonaws.com", path: "/v1/repos/test_repo", region: "us-west-2", store: store}

	_, _, err := creds.Environ()
	require.ErrorContains(t, err, "no identity")
	assert.Empty(t, store.username)
}

func TestCodeCommitCreds_GetUserInfo(t *testing.T) {
	username, email, err := CodeCommitCreds{}.GetUserInfo(t.Context())
	require.NoError(t, err)
	assert.Empty(t, username)
	assert.Empty(t, email)
}

func TestNewAuth_CodeCommit(t *testing.T) {
	useCodeCommitTestProvider(t, "us-west-2", staticProvider(codeCommitTestCreds))
	creds := CodeCommitCreds{host: "git-codecommit.us-west-2.amazonaws.com", path: "/v1/repos/test_repo", region: "us-west-2", store: NoopCredsStore{}}

	auth, err := newAuth("https://git-codecommit.us-west-2.amazonaws.com/v1/repos/test_repo", creds)
	require.NoError(t, err)
	assert.Equal(t, &githttp.BasicAuth{Username: "access", Password: codeCommitTestPassword}, auth)
}

// isolateAWSConfig keeps the AWS default credential chain away from any real AWS identity, files or
// instance metadata on the machine running the tests.
func isolateAWSConfig(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_PROFILE",
		"AWS_ROLE_ARN", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_ROLE_SESSION_NAME", "AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_STS",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("AWS_CONFIG_FILE", "/dev/null")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
}

// podIdentityAgent serves credentials the way the EKS Pod Identity agent does, and records the
// Authorization header of the last request.
func podIdentityAgent(t *testing.T, gotAuth *string) *httptest.Server {
	t.Helper()
	return podIdentityAgentFunc(t, func(w http.ResponseWriter, r *http.Request) {
		*gotAuth = r.Header.Get("Authorization")
		writePodIdentityCreds(w)
	})
}

func writePodIdentityCreds(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"AccessKeyId":     "ASIAPODIDENTITY",
		"SecretAccessKey": "secret",
		"Token":           "token",
		"Expiration":      time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	})
}

// podIdentityAgentFunc starts a fake EKS Pod Identity agent and allows its loopback address as an
// agent address for the duration of the test.
func podIdentityAgentFunc(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	allowed := eksPodIdentityAgentIPs
	eksPodIdentityAgentIPs = append(slices.Clone(allowed), net.ParseIP("127.0.0.1"))
	t.Cleanup(func() { eksPodIdentityAgentIPs = allowed })
	return srv
}

// fakeSTS answers AssumeRoleWithWebIdentity the way AWS STS does, and records the web identity token
// it receives. AWS_ENDPOINT_URL_STS points the SDK at it.
func fakeSTS(t *testing.T, gotToken *string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		*gotToken = r.Form.Get("WebIdentityToken")
		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<AssumeRoleWithWebIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleWithWebIdentityResult>
    <Credentials>
      <AccessKeyId>ASIAIRSA</AccessKeyId>
      <SecretAccessKey>secret</SecretAccessKey>
      <SessionToken>token</SessionToken>
      <Expiration>` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `</Expiration>
    </Credentials>
  </AssumeRoleWithWebIdentityResult>
</AssumeRoleWithWebIdentityResponse>`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL_STS", srv.URL)
}

func TestCodeCommitCredentialsProvider_PodIdentity(t *testing.T) {
	const region = "test-pod-identity-1"
	t.Cleanup(func() { codeCommitProviders.Delete(region) })
	var gotAuth string
	usePodIdentityEnv(t, podIdentityAgent(t, &gotAuth).URL)

	p1, err := codeCommitCredentialsProvider(t.Context(), region)
	require.NoError(t, err)
	p2, err := codeCommitCredentialsProvider(t.Context(), region)
	require.NoError(t, err)
	assert.Same(t, p1, p2, "the provider must be cached per region")

	creds, err := p1.Retrieve(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "ASIAPODIDENTITY", creds.AccessKeyID)
	assert.Equal(t, "token", gotAuth, "the Pod Identity token must be sent to the agent")
}

func TestCodeCommitCredentialsProvider_IRSA(t *testing.T) {
	const region = "test-irsa-1"
	t.Cleanup(func() { codeCommitProviders.Delete(region) })
	useIRSAEnv(t)
	var gotToken string
	fakeSTS(t, &gotToken)

	p, err := codeCommitCredentialsProvider(t.Context(), region)
	require.NoError(t, err)
	creds, err := p.Retrieve(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "ASIAIRSA", creds.AccessKeyID)
	assert.Equal(t, "token", gotToken, "the service account token must be exchanged with STS")
}

// A shared config profile Argo CD does not use must not prevent EKS Pod Identity from working.
func TestCodeCommitCredentialsProvider_PodIdentityIgnoresMissingProfile(t *testing.T) {
	const region = "test-pod-identity-profile-1"
	t.Cleanup(func() { codeCommitProviders.Delete(region) })
	var gotAuth string
	usePodIdentityEnv(t, podIdentityAgent(t, &gotAuth).URL)
	t.Setenv("AWS_PROFILE", "does-not-exist")

	p, err := codeCommitCredentialsProvider(t.Context(), region)
	require.NoError(t, err)
	creds, err := p.Retrieve(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "ASIAPODIDENTITY", creds.AccessKeyID)
}

// A request that never gets a response must time out, so that later Git operations retry instead of
// waiting on the same shared refresh.
func TestCodeCommitCredentialsProvider_HungRefreshTimesOut(t *testing.T) {
	const region = "test-pod-identity-hang-1"
	t.Cleanup(func() { codeCommitProviders.Delete(region) })
	refreshTimeout := codeCommitRefreshTimeout
	codeCommitRefreshTimeout = 200 * time.Millisecond
	t.Cleanup(func() { codeCommitRefreshTimeout = refreshTimeout })

	var hang atomic.Bool
	hang.Store(true)
	srv := podIdentityAgentFunc(t, func(w http.ResponseWriter, r *http.Request) {
		if hang.Load() {
			<-r.Context().Done()
			return
		}
		writePodIdentityCreds(w)
	})
	usePodIdentityEnv(t, srv.URL)

	p, err := codeCommitCredentialsProvider(t.Context(), region)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err = p.Retrieve(ctx)
	require.Error(t, err)
	require.NoError(t, ctx.Err(), "the refresh must time out on its own, before the caller gives up")

	hang.Store(false)
	creds, err := p.Retrieve(t.Context())
	require.NoError(t, err, "the next operation must retry the refresh")
	assert.Equal(t, "ASIAPODIDENTITY", creds.AccessKeyID)
}

// Static keys come first in the AWS default chain. They must neither be used nor block IRSA.
func TestCodeCommitCredentialsProvider_IRSAWinsOverStaticKeys(t *testing.T) {
	const region = "test-irsa-static-1"
	t.Cleanup(func() { codeCommitProviders.Delete(region) })
	useIRSAEnv(t)
	var gotToken string
	fakeSTS(t, &gotToken)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDSTATIC")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")

	p, err := codeCommitCredentialsProvider(t.Context(), region)
	require.NoError(t, err)
	creds, err := p.Retrieve(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "ASIAIRSA", creds.AccessKeyID)
}

func TestCodeCommitCredentialsProvider_RejectsOtherSources(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{
			name:    "static keys",
			env:     map[string]string{"AWS_ACCESS_KEY_ID": "AKIDEXAMPLE", "AWS_SECRET_ACCESS_KEY": "secret"},
			wantErr: "no IRSA or EKS Pod Identity role is linked",
		},
		{
			name:    "nothing configured, so the node role would be next",
			wantErr: "no IRSA or EKS Pod Identity role is linked",
		},
		{
			name:    "container endpoint without a Pod Identity token",
			env:     map[string]string{"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "/v2/credentials/example"},
			wantErr: "no IRSA or EKS Pod Identity role is linked",
		},
		{
			name: "container endpoint on another http host",
			env: map[string]string{
				"AWS_CONTAINER_CREDENTIALS_FULL_URI":     "http://credentials.example.com/v1/credentials",
				"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": "/var/run/secrets/pods.eks.amazonaws.com/serviceaccount/eks-pod-identity-token",
			},
			wantErr: "is not the EKS Pod Identity agent",
		},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			region := fmt.Sprintf("test-reject-%d", i)
			t.Cleanup(func() { codeCommitProviders.Delete(region) })
			isolateAWSConfig(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}

			_, err := codeCommitCredentialsProvider(t.Context(), region)
			require.ErrorContains(t, err, tt.wantErr)
			_, cached := codeCommitProviders.Load(region)
			assert.False(t, cached, "a rejected provider must not be cached")
		})
	}
}

// The EKS Pod Identity agent is on the node, so its token must never be sent to an HTTP proxy.
func TestPodIdentityAgentHTTPClient_NoProxy(t *testing.T) {
	assert.Nil(t, podIdentityAgentHTTPClient().GetTransport().Proxy, "requests to the EKS Pod Identity agent must not use a proxy")
}

func TestValidatePodIdentityAgentURL(t *testing.T) {
	for _, u := range []string{
		"http://169.254.170.23/v1/credentials",
		"http://[fd00:ec2::23]/v1/credentials",
	} {
		require.NoErrorf(t, validatePodIdentityAgentURL(u), "%s should be accepted", u)
	}
	for _, u := range []string{
		"http://credentials.example.com/v1/credentials",
		"https://credentials.example.com/v1/credentials",
		"https://169.254.170.23/v1/credentials",
		"http://127.0.0.1:2703/v1/credentials",
		"http://[::1]/v1/credentials",
		"http://169.254.169.254/latest/meta-data/iam/security-credentials/",
		"ftp://169.254.170.23/v1/credentials",
		"not a url",
	} {
		require.Errorf(t, validatePodIdentityAgentURL(u), "%s should be rejected", u)
	}
}
