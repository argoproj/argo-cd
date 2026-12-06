package git

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kballard/go-shellquote"
	gocache "github.com/patrickmn/go-cache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	argoio "github.com/argoproj/argo-cd/gitops-engine/v3/pkg/utils/io"

	"github.com/argoproj/argo-cd/v3/util/cert"
	utilio "github.com/argoproj/argo-cd/v3/util/io"
	"github.com/argoproj/argo-cd/v3/util/workloadidentity"
	"github.com/argoproj/argo-cd/v3/util/workloadidentity/mocks"
)

type cred struct {
	username string
	password string
}

type memoryCredsStore struct {
	creds map[string]cred
}

func (s *memoryCredsStore) Add(username string, password string) string {
	id := uuid.New().String()
	s.creds[id] = cred{
		username: username,
		password: password,
	}
	return id
}

func (s *memoryCredsStore) Remove(id string) {
	delete(s.creds, id)
}

func (s *memoryCredsStore) Environ(_ string) []string {
	return nil
}

func TestHTTPSCreds_Environ_no_cert_cleanup(t *testing.T) {
	store := &memoryCredsStore{creds: make(map[string]cred)}
	creds := NewHTTPSCreds("", "", "", "", "", true, store, false)
	closer, _, err := creds.Environ()
	require.NoError(t, err)
	credsLenBefore := len(store.creds)
	utilio.Close(closer)
	assert.Len(t, store.creds, credsLenBefore-1)
}

func TestHTTPSCreds_Environ_insecure_true(t *testing.T) {
	creds := NewHTTPSCreds("", "", "", "", "", true, &NoopCredsStore{}, false)
	closer, env, err := creds.Environ()
	t.Cleanup(func() {
		utilio.Close(closer)
	})
	require.NoError(t, err)
	found := slices.Contains(env, "GIT_SSL_NO_VERIFY=true")
	assert.True(t, found)
}

func TestHTTPSCreds_Environ_insecure_false(t *testing.T) {
	creds := NewHTTPSCreds("", "", "", "", "", false, &NoopCredsStore{}, false)
	closer, env, err := creds.Environ()
	t.Cleanup(func() {
		utilio.Close(closer)
	})
	require.NoError(t, err)
	found := slices.Contains(env, "GIT_SSL_NO_VERIFY=true")
	assert.False(t, found)
}

func TestHTTPSCreds_Environ_forceBasicAuth(t *testing.T) {
	t.Run("Enabled and credentials set", func(t *testing.T) {
		store := &memoryCredsStore{creds: make(map[string]cred)}
		creds := NewHTTPSCreds("username", "password", "", "", "", false, store, true)
		closer, env, err := creds.Environ()
		require.NoError(t, err)
		defer closer.Close()
		var header string
		for _, envVar := range env {
			if strings.HasPrefix(envVar, forceBasicAuthHeaderEnv+"=") {
				header = envVar[len(forceBasicAuthHeaderEnv)+1:]
			}
			if header != "" {
				break
			}
		}
		b64enc := base64.StdEncoding.EncodeToString([]byte("username:password"))
		assert.Equal(t, "Authorization: Basic "+b64enc, header)
	})
	t.Run("Enabled but credentials not set", func(t *testing.T) {
		store := &memoryCredsStore{creds: make(map[string]cred)}
		creds := NewHTTPSCreds("", "", "", "", "", false, store, true)
		closer, env, err := creds.Environ()
		require.NoError(t, err)
		defer closer.Close()
		var header string
		for _, envVar := range env {
			if strings.HasPrefix(envVar, forceBasicAuthHeaderEnv+"=") {
				header = envVar[len(forceBasicAuthHeaderEnv)+1:]
			}
			if header != "" {
				break
			}
		}
		assert.Empty(t, header)
	})
	t.Run("Disabled with credentials set", func(t *testing.T) {
		store := &memoryCredsStore{creds: make(map[string]cred)}
		creds := NewHTTPSCreds("username", "password", "", "", "", false, store, false)
		closer, env, err := creds.Environ()
		require.NoError(t, err)
		defer closer.Close()
		var header string
		for _, envVar := range env {
			if strings.HasPrefix(envVar, forceBasicAuthHeaderEnv+"=") {
				header = envVar[len(forceBasicAuthHeaderEnv)+1:]
			}
			if header != "" {
				break
			}
		}
		assert.Empty(t, header)
	})

	t.Run("Disabled with credentials not set", func(t *testing.T) {
		store := &memoryCredsStore{creds: make(map[string]cred)}
		creds := NewHTTPSCreds("", "", "", "", "", false, store, false)
		closer, env, err := creds.Environ()
		require.NoError(t, err)
		defer closer.Close()
		var header string
		for _, envVar := range env {
			if strings.HasPrefix(envVar, forceBasicAuthHeaderEnv+"=") {
				header = envVar[len(forceBasicAuthHeaderEnv)+1:]
			}
			if header != "" {
				break
			}
		}
		assert.Empty(t, header)
	})
}

func TestHTTPSCreds_Environ_bearerTokenAuth(t *testing.T) {
	t.Run("Enabled and credentials set", func(t *testing.T) {
		store := &memoryCredsStore{creds: make(map[string]cred)}
		creds := NewHTTPSCreds("", "", "token", "", "", false, store, false)
		closer, env, err := creds.Environ()
		require.NoError(t, err)
		defer closer.Close()
		var header string
		for _, envVar := range env {
			if strings.HasPrefix(envVar, bearerAuthHeaderEnv+"=") {
				header = envVar[len(bearerAuthHeaderEnv)+1:]
			}
			if header != "" {
				break
			}
		}
		assert.Equal(t, "Authorization: Bearer token", header)
	})
}

func TestHTTPSCreds_Environ_clientCert(t *testing.T) {
	store := &memoryCredsStore{creds: make(map[string]cred)}
	creds := NewHTTPSCreds("", "", "", "clientCertData", "clientCertKey", false, store, false)
	closer, env, err := creds.Environ()
	require.NoError(t, err)
	var cert, key string
	for _, envVar := range env {
		if strings.HasPrefix(envVar, "GIT_SSL_CERT=") {
			cert = envVar[13:]
		} else if strings.HasPrefix(envVar, "GIT_SSL_KEY=") {
			key = envVar[12:]
		}
		if cert != "" && key != "" {
			break
		}
	}
	assert.NotEmpty(t, cert)
	assert.NotEmpty(t, key)

	certBytes, err := os.ReadFile(cert)
	require.NoError(t, err)
	assert.Equal(t, "clientCertData", string(certBytes))
	keyBytes, err := os.ReadFile(key)
	assert.Equal(t, "clientCertKey", string(keyBytes))
	require.NoError(t, err)

	utilio.Close(closer)

	_, err = os.Stat(cert)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(key)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func Test_SSHCreds_Environ(t *testing.T) {
	for _, insecureIgnoreHostKey := range []bool{false, true} {
		tempDir := t.TempDir()
		caFile := path.Join(tempDir, "caFile")
		err := os.WriteFile(caFile, []byte(""), os.FileMode(0o600))
		require.NoError(t, err)
		creds := NewSSHCreds("sshPrivateKey", caFile, insecureIgnoreHostKey, "")
		closer, env, err := creds.Environ()
		require.NoError(t, err)
		require.Len(t, env, 2)

		assert.Equal(t, fmt.Sprintf("GIT_SSL_CAINFO=%s/caFile", tempDir), env[0], "CAINFO env var must be set")

		assert.True(t, strings.HasPrefix(env[1], "GIT_SSH_COMMAND="))

		if insecureIgnoreHostKey {
			assert.Contains(t, env[1], "-o StrictHostKeyChecking=no")
			assert.Contains(t, env[1], "-o UserKnownHostsFile=/dev/null")
		} else {
			assert.Contains(t, env[1], "-o StrictHostKeyChecking=yes")
			hostsPath := cert.GetSSHKnownHostsDataPath()
			assert.Contains(t, env[1], "-o UserKnownHostsFile="+hostsPath)
		}

		envRegex := regexp.MustCompile("-i ([^ ]+)")
		assert.Regexp(t, envRegex, env[1])
		privateKeyFile := envRegex.FindStringSubmatch(env[1])[1]
		assert.FileExists(t, privateKeyFile)
		utilio.Close(closer)
		assert.NoFileExists(t, privateKeyFile)
	}
}

func Test_SSHCreds_Environ_WithProxy(t *testing.T) {
	for _, insecureIgnoreHostKey := range []bool{false, true} {
		tempDir := t.TempDir()
		caFile := path.Join(tempDir, "caFile")
		err := os.WriteFile(caFile, []byte(""), os.FileMode(0o600))
		require.NoError(t, err)
		creds := NewSSHCreds("sshPrivateKey", caFile, insecureIgnoreHostKey, "socks5://127.0.0.1:1080")
		closer, env, err := creds.Environ()
		require.NoError(t, err)
		require.Len(t, env, 2)

		assert.Equal(t, fmt.Sprintf("GIT_SSL_CAINFO=%s/caFile", tempDir), env[0], "CAINFO env var must be set")

		assert.True(t, strings.HasPrefix(env[1], "GIT_SSH_COMMAND="))

		if insecureIgnoreHostKey {
			assert.Contains(t, env[1], "-o StrictHostKeyChecking=no")
			assert.Contains(t, env[1], "-o UserKnownHostsFile=/dev/null")
		} else {
			assert.Contains(t, env[1], "-o StrictHostKeyChecking=yes")
			hostsPath := cert.GetSSHKnownHostsDataPath()
			assert.Contains(t, env[1], "-o UserKnownHostsFile="+hostsPath)
		}

		proxyScript := proxyScriptFromSSHCommand(t, env[1])
		assert.FileExists(t, proxyScript)

		scriptBytes, err := os.ReadFile(proxyScript)
		require.NoError(t, err)
		assert.Contains(t, string(scriptBytes), "127.0.0.1:1080")
		assert.Contains(t, string(scriptBytes), "connect-proxy")

		envRegex := regexp.MustCompile("-i ([^ ]+)")
		assert.Regexp(t, envRegex, env[1])
		privateKeyFile := envRegex.FindStringSubmatch(env[1])[1]
		assert.FileExists(t, privateKeyFile)

		utilio.Close(closer)
		assert.NoFileExists(t, privateKeyFile)
		assert.NoFileExists(t, proxyScript)
	}
}

func proxyScriptFromSSHCommand(t *testing.T, gitSSHCommandEnv string) string {
	t.Helper()
	args, err := shellquote.Split(strings.TrimPrefix(gitSSHCommandEnv, "GIT_SSH_COMMAND="))
	require.NoError(t, err)
	for _, arg := range args {
		proxyCommand, ok := strings.CutPrefix(arg, "ProxyCommand=")
		if !ok {
			continue
		}
		fields, err := shellquote.Split(proxyCommand)
		require.NoError(t, err)
		require.Len(t, fields, 4, "ProxyCommand must be a single argument")
		assert.Equal(t, "/bin/sh", fields[0])
		assert.Equal(t, []string{"%h", "%p"}, fields[2:])
		return fields[1]
	}
	require.FailNow(t, "GIT_SSH_COMMAND has no ProxyCommand", gitSSHCommandEnv)
	return ""
}

func Test_SSHCreds_Environ_WithProxyUserNamePassword(t *testing.T) {
	for _, insecureIgnoreHostKey := range []bool{false, true} {
		tempDir := t.TempDir()
		caFile := path.Join(tempDir, "caFile")
		err := os.WriteFile(caFile, []byte(""), os.FileMode(0o600))
		require.NoError(t, err)
		creds := NewSSHCreds("sshPrivateKey", caFile, insecureIgnoreHostKey, "socks5://user:password@127.0.0.1:1080")
		closer, env, err := creds.Environ()
		require.NoError(t, err)
		require.Len(t, env, 4)

		assert.Equal(t, fmt.Sprintf("GIT_SSL_CAINFO=%s/caFile", tempDir), env[0], "CAINFO env var must be set")

		assert.True(t, strings.HasPrefix(env[1], "GIT_SSH_COMMAND="))
		assert.Equal(t, "SOCKS5_USER=user", env[2], "SOCKS5 user env var must be set")
		assert.Equal(t, "SOCKS5_PASSWD=password", env[3], "SOCKS5 password env var must be set")

		proxyScript := proxyScriptFromSSHCommand(t, env[1])
		assert.FileExists(t, proxyScript)

		scriptBytes, err := os.ReadFile(proxyScript)
		require.NoError(t, err)
		assert.Contains(t, string(scriptBytes), "127.0.0.1:1080")

		envRegex := regexp.MustCompile("-i ([^ ]+)")
		assert.Regexp(t, envRegex, env[1])
		privateKeyFile := envRegex.FindStringSubmatch(env[1])[1]
		assert.FileExists(t, privateKeyFile)

		utilio.Close(closer)
		assert.NoFileExists(t, privateKeyFile)
		assert.NoFileExists(t, proxyScript)
	}
}

func Test_SSHCreds_Environ_ProxyCommandPassesTargetToConnectProxy(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh is not installed")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	binDir := t.TempDir()
	argsFile := path.Join(t.TempDir(), "connect-proxy-args")
	fakeConnectProxy := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$CONNECT_PROXY_ARGS_FILE\"\nexit 1\n"
	require.NoError(t, os.WriteFile(path.Join(binDir, "connect-proxy"), []byte(fakeConnectProxy), 0o755))

	closer, env, err := NewSSHCreds("sshPrivateKey", "", true, "socks5://127.0.0.1:1080").Environ()
	require.NoError(t, err)
	defer utilio.Close(closer)

	proxyScript := proxyScriptFromSSHCommand(t, env[0])
	info, err := os.Stat(proxyScript)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "the proxy script must run without the exec bit, /dev/shm is often mounted noexec")

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "ls-remote", "ssh://git@git.example.com:2222/org/repo.git")
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = append(os.Environ(), env...)
	cmd.Env = append(cmd.Env,
		"PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CONNECT_PROXY_ARGS_FILE="+argsFile,
		"GIT_TERMINAL_PROMPT=0",
	)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "the fake connect-proxy always fails")

	args, readErr := os.ReadFile(argsFile)
	require.NoError(t, readErr, "connect-proxy was never invoked: %s", out)
	assert.Equal(t, []string{"-5", "-S", "127.0.0.1:1080", "git.example.com", "2222"}, strings.Fields(string(args)))
}

func Test_SSHCreds_Environ_TempFileCleanupOnInvalidProxyURL(t *testing.T) {
	// Previously, if the proxy URL was invalid, a temporary file would be left in /dev/shm. This ensures the file is cleaned up in this case.

	origArgoioTempDir := argoio.TempDir
	t.Cleanup(func() { argoio.TempDir = origArgoioTempDir })

	// Redirect argoio.TempDir to a test-private directory. Production uses /dev/shm
	// or the OS temp dir, which other processes (and parallel tests) can modify,
	// so counting entries there before/after creds.Environ() would be flaky.
	argoio.TempDir = t.TempDir()

	// countFilesInArgoioTempDir returns the number of files in the argoio.TempDir
	countFilesInArgoioTempDir := func() int {
		entries, err := os.ReadDir(argoio.TempDir)
		require.NoError(t, err)

		return len(entries)
	}

	for _, insecureIgnoreHostKey := range []bool{false, true} {
		tempDir := t.TempDir()
		caFile := path.Join(tempDir, "caFile")
		err := os.WriteFile(caFile, []byte(""), os.FileMode(0o600))
		require.NoError(t, err)
		creds := NewSSHCreds("sshPrivateKey", caFile, insecureIgnoreHostKey, ":invalid-proxy-url")
		require.Empty(t, creds.proxy, "invalid proxy must not be stored on the creds struct")

		filesBeforeWithEmptyProxy := countFilesInArgoioTempDir()

		closer, env, err := creds.Environ()
		require.NoError(t, err)
		if closer != nil {
			require.NoError(t, closer.Close())
		}
		for _, e := range env {
			require.NotContains(t, e, "ProxyCommand", "no ProxyCommand must be set for a rejected proxy")
		}

		filesAfterWithEmptyProxy := countFilesInArgoioTempDir()

		assert.Equal(t, filesBeforeWithEmptyProxy, filesAfterWithEmptyProxy, "no temporary files should leak if the proxy url is empty")

		// NewSSHCreds clears invalid proxies, override so Environ() hits the validation path
		creds.proxy = ":invalid-proxy-url"

		filesBeforeWithInvalidProxy := countFilesInArgoioTempDir()

		_, _, err = creds.Environ()
		require.Error(t, err)
		require.ErrorContains(t, err, "unsafe proxy URL rejected")

		filesAfterWithInvalidProxy := countFilesInArgoioTempDir()
		assert.Equal(t, filesBeforeWithInvalidProxy, filesAfterWithInvalidProxy, "no temporary files should leak if the proxy url is invalid")
	}
}

func TestValidateProxyURL_RejectsUnsafeHostnames(t *testing.T) {
	t.Parallel()
	malicious := []struct {
		name string
		url  string
	}{
		{"single quote and command substitution", "socks5://evil'$(id>/tmp/x)'host:1080"},
		{"semicolon", "socks5://host;id:1080"},
		{"pipe", "socks5://host|id:1080"},
		{"ampersand", "socks5://host&id:1080"},
		{"dollar sign", "socks5://host$(x):1080"},
		{"backtick", "socks5://host`x`:1080"},
		{"redirect gt", "socks5://host>x:1080"},
		{"redirect lt", "socks5://host<x:1080"},
		{"whitespace in host", "socks5://ho st:1080"},
		{"newline in port", "socks5://host:\n1080"},
		{"port zero", "socks5://host:0"},
		{"port too high", "socks5://host:65536"},
		{"empty host", "socks5://:1080"},
		{"wrong scheme http", "http://host:1080"},
		{"wrong scheme https", "https://host:1080"},
		{"wrong scheme socks4", "socks4://host:1080"},
	}
	for _, tc := range malicious {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateProxyURL(tc.url)
			require.Error(t, err, "expected rejection of: %s", tc.url)
		})
	}
}

func TestValidateProxyURL_AcceptsValidURLs(t *testing.T) {
	t.Parallel()
	valid := []struct {
		name string
		url  string
	}{
		{"IPv4", "socks5://127.0.0.1:1080"},
		{"hostname", "socks5://proxy.example.com:1080"},
		{"IPv6 bracketed", "socks5://[::1]:1080"},
		{"IPv6 full address", "socks5h://proxy.internal:9050"},
		{"port 1", "socks5://proxy.example.com:1"},
		{"port 65535", "socks5://proxy.example.com:65535"},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := validateProxyURL(tc.url)
			require.NoError(t, err)
		})
	}
}

func TestSSHCreds_Environ_RejectsMaliciousProxyURL(t *testing.T) {
	t.Parallel()
	// Verify that the malicious PoC proxy URL from the advisory is rejected
	// at construction time (NewSSHCreds), so it never flows into Environ(),
	// GIT_SSH_COMMAND, or any persisted creds state.
	creds := NewSSHCreds("sshPrivateKey", "", false,
		"socks5://evil'$(id>/tmp/PWNED)'host:1080")
	require.Empty(t, creds.proxy, "malicious proxy must not be stored on the creds struct")

	closer, env, err := creds.Environ()
	require.NoError(t, err)
	if closer != nil {
		defer closer.Close()
	}
	for _, e := range env {
		assert.NotContains(t, e, "ProxyCommand", "no ProxyCommand must be set for a rejected proxy")
		assert.NotContains(t, e, "PWNED", "no part of the malicious proxy must leak into the environment")
	}
}

const gcpServiceAccountKeyJSON = `{
  "type": "service_account",
  "project_id": "my-google-project",
  "private_key_id": "REDACTED",
  "private_key": "-----BEGIN PRIVATE KEY-----\nREDACTED\n-----END PRIVATE KEY-----\n",
  "client_email": "argocd-service-account@my-google-project.iam.gserviceaccount.com",
  "client_id": "REDACTED",
  "auth_uri": "https://accounts.google.com/o/oauth2/auth",
  "token_uri": "https://oauth2.googleapis.com/token",
  "auth_provider_x509_cert_url": "https://www.googleapis.com/oauth2/v1/certs",
  "client_x509_cert_url": "https://www.googleapis.com/robot/v1/metadata/x509/argocd-service-account%40my-google-project.iam.gserviceaccount.com"
}`

const invalidJSON = `{
  "type": "service_account",
  "project_id": "my-google-project",
`

func TestNewGoogleCloudCreds(t *testing.T) {
	store := &memoryCredsStore{creds: make(map[string]cred)}
	googleCloudCreds := NewGoogleCloudCreds(gcpServiceAccountKeyJSON, store)
	assert.NotNil(t, googleCloudCreds)
}

func TestNewGoogleCloudCreds_invalidJSON(t *testing.T) {
	store := &memoryCredsStore{creds: make(map[string]cred)}
	googleCloudCreds := NewGoogleCloudCreds(invalidJSON, store)
	assert.Nil(t, googleCloudCreds.creds)

	token, err := googleCloudCreds.getAccessToken()
	assert.Empty(t, token)
	require.Error(t, err)

	username, err := googleCloudCreds.getUsername()
	assert.Empty(t, username)
	require.Error(t, err)

	closer, envStringSlice, err := googleCloudCreds.Environ()
	assert.Equal(t, NopCloser{}, closer)
	assert.Equal(t, []string(nil), envStringSlice)
	require.Error(t, err)
}

func TestGoogleCloudCreds_Environ_cleanup(t *testing.T) {
	store := &memoryCredsStore{creds: make(map[string]cred)}
	staticToken := &oauth2.Token{AccessToken: "token"}
	googleCloudCreds := GoogleCloudCreds{
		creds: &google.Credentials{
			ProjectID:   "my-google-project",
			TokenSource: oauth2.StaticTokenSource(staticToken),
			JSON:        []byte(gcpServiceAccountKeyJSON),
		},
		store: store,
	}

	closer, _, err := googleCloudCreds.Environ()
	require.NoError(t, err)
	credsLenBefore := len(store.creds)
	utilio.Close(closer)
	assert.Len(t, store.creds, credsLenBefore-1)
}

func TestAzureWorkloadIdentityCreds_Environ(t *testing.T) {
	resetAzureTokenCache()
	store := &memoryCredsStore{creds: make(map[string]cred)}
	workloadIdentityMock := &mocks.TokenProvider{}
	workloadIdentityMock.EXPECT().GetToken(azureDevopsEntraResourceId).Return(&workloadidentity.Token{AccessToken: "accessToken", ExpiresOn: time.Now().Add(time.Minute)}, nil).Maybe()
	creds := AzureWorkloadIdentityCreds{store, workloadIdentityMock}
	_, env, err := creds.Environ()
	require.NoError(t, err)
	assert.Len(t, store.creds, 1)

	for _, value := range store.creds {
		assert.Empty(t, value.username)
		assert.Equal(t, "accessToken", value.password)
	}

	require.Len(t, env, 1)
	assert.Equal(t, "ARGOCD_GIT_BEARER_AUTH_HEADER=Authorization: Bearer accessToken", env[0], "ARGOCD_GIT_BEARER_AUTH_HEADER env var must be set")
}

func TestAzureWorkloadIdentityCreds_Environ_cleanup(t *testing.T) {
	resetAzureTokenCache()
	store := &memoryCredsStore{creds: make(map[string]cred)}
	workloadIdentityMock := &mocks.TokenProvider{}
	workloadIdentityMock.EXPECT().GetToken(azureDevopsEntraResourceId).Return(&workloadidentity.Token{AccessToken: "accessToken", ExpiresOn: time.Now().Add(time.Minute)}, nil).Maybe()
	creds := AzureWorkloadIdentityCreds{store, workloadIdentityMock}
	closer, _, err := creds.Environ()
	require.NoError(t, err)
	credsLenBefore := len(store.creds)
	utilio.Close(closer)
	assert.Len(t, store.creds, credsLenBefore-1)
}

func TestAzureWorkloadIdentityCreds_GetUserInfo(t *testing.T) {
	resetAzureTokenCache()
	store := &memoryCredsStore{creds: make(map[string]cred)}
	workloadIdentityMock := &mocks.TokenProvider{}
	workloadIdentityMock.EXPECT().GetToken(azureDevopsEntraResourceId).Return(&workloadidentity.Token{AccessToken: "accessToken", ExpiresOn: time.Now().Add(time.Minute)}, nil).Maybe()
	creds := AzureWorkloadIdentityCreds{store, workloadIdentityMock}

	user, email, err := creds.GetUserInfo(t.Context())
	require.NoError(t, err)
	assert.Equal(t, workloadidentity.EmptyGuid, user)
	assert.Empty(t, email)
}

func TestGetHelmCredsShouldReturnHelmCredsIfAzureWorkloadIdentityNotSpecified(t *testing.T) {
	var creds Creds = NewAzureWorkloadIdentityCreds(NoopCredsStore{}, new(mocks.TokenProvider))

	_, ok := creds.(AzureWorkloadIdentityCreds)
	require.Truef(t, ok, "expected HelmCreds but got %T", creds)
}

func TestAzureWorkloadIdentityCreds_FetchNewTokenIfExistingIsExpired(t *testing.T) {
	resetAzureTokenCache()
	store := &memoryCredsStore{creds: make(map[string]cred)}
	workloadIdentityMock := &mocks.TokenProvider{}
	workloadIdentityMock.EXPECT().GetToken(azureDevopsEntraResourceId).
		Return(&workloadidentity.Token{AccessToken: "firstToken", ExpiresOn: time.Now().Add(time.Minute)}, nil).Once()
	workloadIdentityMock.EXPECT().GetToken(azureDevopsEntraResourceId).
		Return(&workloadidentity.Token{AccessToken: "secondToken"}, nil).Once()
	creds := AzureWorkloadIdentityCreds{store, workloadIdentityMock}
	token, err := creds.GetAzureDevOpsAccessToken()
	require.NoError(t, err)

	assert.Equal(t, "firstToken", token)
	time.Sleep(5 * time.Second)
	token, err = creds.GetAzureDevOpsAccessToken()
	require.NoError(t, err)
	assert.Equal(t, "secondToken", token)
}

func TestAzureWorkloadIdentityCreds_ReuseTokenIfExistingIsNotExpired(t *testing.T) {
	resetAzureTokenCache()
	store := &memoryCredsStore{creds: make(map[string]cred)}
	workloadIdentityMock := &mocks.TokenProvider{}
	firstToken := &workloadidentity.Token{AccessToken: "firstToken", ExpiresOn: time.Now().Add(6 * time.Minute)}
	secondToken := &workloadidentity.Token{AccessToken: "secondToken"}
	workloadIdentityMock.EXPECT().GetToken(azureDevopsEntraResourceId).Return(firstToken, nil).Once()
	workloadIdentityMock.EXPECT().GetToken(azureDevopsEntraResourceId).Return(secondToken, nil).Once()
	creds := AzureWorkloadIdentityCreds{store, workloadIdentityMock}
	token, err := creds.GetAzureDevOpsAccessToken()
	require.NoError(t, err)

	assert.Equal(t, "firstToken", token)
	time.Sleep(5 * time.Second)
	token, err = creds.GetAzureDevOpsAccessToken()
	require.NoError(t, err)
	assert.Equal(t, "firstToken", token)
}

func resetAzureTokenCache() {
	azureTokenCache = gocache.New(gocache.NoExpiration, 0)
}

const fakeGitHubAppPrivateKey = `-----BEGIN RSA PRIVATE KEY-----
MIIEogIBAAKCAQEA2KHkp2fe0ReHqAt9BimWEec2ryWZIyg9jvB3BdP3mzFf0bOt
WlHm1FAETFxH4h5jYASUaaWEwRNNyGlT1GhTp+jOMC4xhOSb5/SnI2dt2EITkudQ
FKsSFUdJAndqOzkjrP2pL4fi4b7JWhuLDO36ufAP4l2m3tnAseGSSTIccWvzLFFU
s3wsHOHxOcJGCP1Z7rizxl6mTKYL/Z+GHqN17OJslDf901uPXsUeDCYL2iigGPhD
Ao6k8POsfbpqLG7poCDTK50FLnS5qEocjxt+J4ZjBEWTU/DOFXWYstzfbhm8OZPQ
pSSEiBCxpg+zjtkQfCyZxXB5RQ84CY78fXOI9QIDAQABAoIBAG8jL0FLIp62qZvm
uO9ualUo/37/lP7aaCpq50UQJ9lwjS3yNh8+IWQO4QWj2iUBXg4mi1Vf2ymKk78b
eixgkXp1D0Lcj/8ToYBwnUami04FKDGXhhf0Y8SS27vuM4vKlqjrQd7modkangYi
V0X82UKHDD8fuLpfkGIxzXDLypfMzjMuVpSntnWaf2YX3VR/0/66yEp9GejftF2k
wqhGoWM6r68pN5XuCqWd5PRluSoDy/o4BAFMhYCSfp9PjgZE8aoeWHgYzlZ3gUyn
r+HaDDNWbibhobXk/9h8lwAJ6KCZ5RZ+HFfh0HuwIxmocT9OCFgy/S0g1p+o3m9K
VNd5AMkCgYEA5fbS5UK7FBzuLoLgr1hktmbLJhpt8y8IPHNABHcUdE+O4/1xTQNf
pMUwkKjGG1MtrGjLOIoMGURKKn8lR1GMZueOTSKY0+mAWUGvSzl6vwtJwvJruT8M
otEO03o0tPnRKGxbFjqxkp2b6iqJ8MxCRZ3lSidc4mdi7PHzv9lwgvsCgYEA8Siq
7weCri9N6y+tIdORAXgRzcW54BmJyqB147c72RvbMacb6rN28KXpM3qnRXyp3Llb
yh81TW3FH10GqrjATws7BK8lP9kkAw0Z/7kNiS1NgH3pUbO+5H2kAa/6QW35nzRe
Jw2lyfYGWqYO4hYXH14ML1kjgS1hgd3XHOQ64M8CgYAKcjDYSzS2UC4dnMJaFLjW
dErsGy09a7iDDnUs/r/GHMsP3jZkWi/hCzgOiiwdl6SufUAl/FdaWnjH/2iRGco3
7nLPXC/3CFdVNp+g2iaSQRADtAFis9N+HeL/hkCYq/RtUqa8lsP0NgacF3yWnKCy
Ct8chDc67ZlXzBHXeCgdOwKBgHHGFPbWXUHeUW1+vbiyvrupsQSanznp8oclMtkv
Dk48hSokw9fzuU6Jh77gw9/Vk7HtxS9Tj+squZA1bDrJFPl1u+9WzkUUJZhG6xgp
bwhj1iejv5rrKUlVOTYOlwudXeJNa4oTNz9UEeVcaLMjZt9GmIsSC90a0uDZD26z
AlAjAoGAEoqm2DcNN7SrH6aVFzj1EVOrNsHYiXj/yefspeiEmf27PSAslP+uF820
SDpz4h+Bov5qTKkzcxuu1QWtA4M0K8Iy6IYLwb83DZEm1OsAf4i0pODz21PY/I+O
VHzjB10oYgaInHZgMUdyb6F571UdiYSB6a/IlZ3ngj5touy3VIM=
-----END RSA PRIVATE KEY-----`

func TestDiscoverGitHubAppInstallationID(t *testing.T) {
	t.Run("returns cached installation ID", func(t *testing.T) {
		// Setup: prepopulate cache
		org := "test-org"
		appId := int64(12345)
		domain := "github.com"
		expectedId := int64(98765)

		// Clean up at both start and end to ensure test isolation
		cacheKey := fmt.Sprintf("%s:%s:%d", strings.ToLower(org), domain, appId)

		githubInstallationIdCache.Set(cacheKey, expectedId, gocache.NoExpiration)

		// Ensure cleanup even if test fails
		t.Cleanup(func() {
			githubInstallationIdCache.Delete(cacheKey)
		})

		// Execute
		ctx := t.Context()
		actualId, err := DiscoverGitHubAppInstallationID(ctx, appId, "fake-key", "", org)

		// Assert
		require.NoError(t, err)
		assert.Equal(t, expectedId, actualId)
	})

	t.Run("discovers installation ID from GitHub API", func(t *testing.T) {
		// Setup: mock GitHub API server
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// GitHub Enterprise expects paths like /api/v3/orgs/test-org/installation
			// go-github's WithEnterpriseURLs adds this prefix automatically
			if strings.HasSuffix(r.URL.Path, "/orgs/test-org/installation") {
				w.WriteHeader(http.StatusOK)
				//nolint:errcheck
				json.NewEncoder(w).Encode(map[string]any{
					"id": 98765, "account": map[string]any{"login": "test-org"},
				})
				return
			}
			// Return 404 for any other path
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		// Clean up cache entry for this test on completion
		t.Cleanup(func() {
			// Extract domain from server URL for proper cache key
			domain, _ := domainFromBaseURL(server.URL)
			cacheKey := fmt.Sprintf("%s:%s:%d", strings.ToLower("test-org"), domain, 12345)
			githubInstallationIdCache.Delete(cacheKey)
		})

		// Execute & Assert
		ctx := t.Context()
		// Pass the mock server URL as the enterpriseBaseURL so the GitHub client uses it
		// Note: The mock server will have a different domain (e.g., 127.0.0.1) than the first test (github.com),
		// so there's no cache collision between the two subtests.
		actualId, err := DiscoverGitHubAppInstallationID(ctx, 12345, fakeGitHubAppPrivateKey, server.URL, "test-org")
		require.NoError(t, err)
		assert.Equal(t, int64(98765), actualId)
	})

	t.Run("returns correct installation ID when app is installed on multiple orgs", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for org, id := range map[string]int{"org-alpha": 11111, "target-org": 22222, "org-gamma": 33333} {
				if strings.HasSuffix(r.URL.Path, "/orgs/"+org+"/installation") {
					w.WriteHeader(http.StatusOK)
					//nolint:errcheck
					json.NewEncoder(w).Encode(map[string]any{"id": id, "account": map[string]any{"login": org}})
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		t.Cleanup(func() {
			domain, _ := domainFromBaseURL(server.URL)
			for _, org := range []string{"org-alpha", "target-org", "org-gamma"} {
				githubInstallationIdCache.Delete(fmt.Sprintf("%s:%s:%d", org, domain, 12345))
			}
		})

		ctx := t.Context()
		actualId, err := DiscoverGitHubAppInstallationID(ctx, 12345, fakeGitHubAppPrivateKey, server.URL, "target-org")
		require.NoError(t, err)
		assert.Equal(t, int64(22222), actualId, "should return the installation ID for the requested org, not the last one in the list")
	})

	t.Run("falls back to the user installation when the owner is not an org", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/users/test-user/installation") {
				w.WriteHeader(http.StatusOK)
				//nolint:errcheck
				json.NewEncoder(w).Encode(map[string]any{"id": 44444, "account": map[string]any{"login": "test-user"}})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()
		t.Cleanup(func() {
			domain, _ := domainFromBaseURL(server.URL)
			githubInstallationIdCache.Delete(fmt.Sprintf("%s:%s:%d", "test-user", domain, 12345))
		})

		actualId, err := DiscoverGitHubAppInstallationID(t.Context(), 12345, fakeGitHubAppPrivateKey, server.URL, "test-user")
		require.NoError(t, err)
		assert.Equal(t, int64(44444), actualId)
	})

	t.Run("returns not found when installed on neither an org nor a user", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		_, err := DiscoverGitHubAppInstallationID(t.Context(), 12345, fakeGitHubAppPrivateKey, server.URL, "missing-org")
		require.ErrorContains(t, err, "installation not found for org: missing-org")
	})

	t.Run("does not fall back to the user installation on other errors", func(t *testing.T) {
		var mu sync.Mutex
		var paths []string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
		}))
		defer server.Close()

		_, err := DiscoverGitHubAppInstallationID(t.Context(), 12345, fakeGitHubAppPrivateKey, server.URL, "test-org")
		require.ErrorContains(t, err, "403")
		mu.Lock()
		defer mu.Unlock()
		assert.Equal(t, []string{"/api/v3/orgs/test-org/installation"}, paths)
	})
}

func TestDiscoverGitHubAppInstallationID_Locking(t *testing.T) {
	newServer := func(started chan<- struct{}, block <-chan struct{}) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/orgs/test-org/installation") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if started != nil {
				close(started)
			}
			<-block
			w.WriteHeader(http.StatusOK)
			//nolint:errcheck
			json.NewEncoder(w).Encode(map[string]any{
				"id": 98765, "account": map[string]any{"login": "test-org"},
			})
		}))
		t.Cleanup(server.Close)
		return server
	}
	// Both servers listen on 127.0.0.1, so lookups against either one share a host in the lock key.
	started := make(chan struct{})
	release := make(chan struct{})
	blockedServer := newServer(started, release)
	unblocked := make(chan struct{})
	close(unblocked)
	server := newServer(nil, unblocked)
	t.Cleanup(func() {
		close(release)
		domain, _ := domainFromBaseURL(server.URL)
		githubInstallationIdCache.Delete(fmt.Sprintf("%s:%s:%d", "test-org", domain, 20001))
		githubInstallationIdCache.Delete(fmt.Sprintf("%s:%s:%d", "test-org", domain, 20002))
	})

	// Hold the lock for app 20001 until the test ends.
	go func() {
		_, _ = DiscoverGitHubAppInstallationID(t.Context(), 20001, fakeGitHubAppPrivateKey, blockedServer.URL, "test-org")
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked lookup did not start")
	}

	discover := func(t *testing.T, ctx context.Context, appID int64) error {
		t.Helper()
		done := make(chan error, 1)
		go func() {
			_, err := DiscoverGitHubAppInstallationID(ctx, appID, fakeGitHubAppPrivateKey, server.URL, "test-org")
			done <- err
		}()
		select {
		case err := <-done:
			return err
		case <-time.After(2 * time.Second):
			t.Fatal("lookup did not return")
			return nil
		}
	}

	t.Run("lookup for another app is not blocked", func(t *testing.T) {
		require.NoError(t, discover(t, t.Context(), 20002))
	})

	t.Run("lookup waiting for the same app gives up when its context ends", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, discover(t, ctx, 20001), context.DeadlineExceeded)
	})
}

func TestDiscoverGitHubAppInstallationID_SharesConcurrentLookups(t *testing.T) {
	// newServer returns a server that counts installation lookups and answers each with status after delay.
	newServer := func(t *testing.T, status int, delay time.Duration) (*httptest.Server, *atomic.Int32) {
		t.Helper()
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/orgs/test-org/installation") {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			requests.Add(1)
			time.Sleep(delay)
			w.WriteHeader(status)
			//nolint:errcheck
			json.NewEncoder(w).Encode(map[string]any{"id": 98765, "account": map[string]any{"login": "test-org"}})
		}))
		t.Cleanup(server.Close)
		return server, &requests
	}
	discoverConcurrently := func(t *testing.T, appID int64, serverURL string) []error {
		t.Helper()
		t.Cleanup(func() {
			domain, _ := domainFromBaseURL(serverURL)
			githubInstallationIdCache.Delete(fmt.Sprintf("%s:%s:%d", "test-org", domain, appID))
		})
		errs := make([]error, 10)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() {
				_, errs[i] = DiscoverGitHubAppInstallationID(t.Context(), appID, fakeGitHubAppPrivateKey, serverURL, "test-org")
			})
		}
		wg.Wait()
		return errs
	}

	t.Run("concurrent lookups share one request", func(t *testing.T) {
		server, requests := newServer(t, http.StatusOK, 200*time.Millisecond)
		for _, err := range discoverConcurrently(t, 30001, server.URL) {
			require.NoError(t, err)
		}
		assert.Equal(t, int32(1), requests.Load())
	})

	t.Run("concurrent lookups share one failed request", func(t *testing.T) {
		server, requests := newServer(t, http.StatusForbidden, 200*time.Millisecond)
		for _, err := range discoverConcurrently(t, 30002, server.URL) {
			require.ErrorContains(t, err, "403")
		}
		assert.Equal(t, int32(1), requests.Load())
	})

	t.Run("a waiter retries when the shared request fails on the starting caller's deadline", func(t *testing.T) {
		server, requests := newServer(t, http.StatusOK, 300*time.Millisecond)
		t.Cleanup(func() {
			domain, _ := domainFromBaseURL(server.URL)
			githubInstallationIdCache.Delete(fmt.Sprintf("%s:%s:%d", "test-org", domain, 30003))
		})

		leaderErr := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			_, err := DiscoverGitHubAppInstallationID(ctx, 30003, fakeGitHubAppPrivateKey, server.URL, "test-org")
			leaderErr <- err
		}()
		require.Eventually(t, func() bool { return requests.Load() == 1 }, time.Second, 5*time.Millisecond)

		id, err := DiscoverGitHubAppInstallationID(t.Context(), 30003, fakeGitHubAppPrivateKey, server.URL, "test-org")
		require.NoError(t, err)
		assert.Equal(t, int64(98765), id)
		require.ErrorIs(t, <-leaderErr, context.DeadlineExceeded)
	})

	t.Run("does not retry a deadline error while the starting caller's context is live", func(t *testing.T) {
		// A dial timeout matches context.DeadlineExceeded even though no context ended.
		var requests atomic.Int32
		client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			requests.Add(1)
			return nil, fmt.Errorf("dial tcp: i/o timeout: %w", context.DeadlineExceeded)
		})}

		done := make(chan error, 1)
		go func() {
			_, err := DiscoverGitHubAppInstallationID(t.Context(), 30004, fakeGitHubAppPrivateKey, "https://github.example.com", "test-org", client)
			done <- err
		}()
		select {
		case err := <-done:
			require.ErrorIs(t, err, context.DeadlineExceeded)
		case <-time.After(2 * time.Second):
			t.Fatal("lookup kept retrying")
		}
		assert.Equal(t, int32(1), requests.Load())
	})

	t.Run("lookups with different private keys do not share results", func(t *testing.T) {
		otherKey, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)
		otherPrivateKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(otherKey)}))

		// Requests made with the rejected key block until released, then fail.
		started := make(chan struct{})
		release := make(chan struct{})
		releaseOnce := sync.OnceFunc(func() { close(release) })
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Test-Key") == "rejected" {
				close(started)
				<-release
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			//nolint:errcheck
			json.NewEncoder(w).Encode(map[string]any{"id": 98765, "account": map[string]any{"login": "test-org"}})
		}))
		defer server.Close()
		defer releaseOnce()
		t.Cleanup(func() {
			domain, _ := domainFromBaseURL(server.URL)
			githubInstallationIdCache.Delete(fmt.Sprintf("%s:%s:%d", "test-org", domain, 30005))
		})
		rejectedClient := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			r.Header.Set("X-Test-Key", "rejected")
			return http.DefaultTransport.RoundTrip(r)
		})}

		rejectedErr := make(chan error, 1)
		go func() {
			_, err := DiscoverGitHubAppInstallationID(t.Context(), 30005, fakeGitHubAppPrivateKey, server.URL, "test-org", rejectedClient)
			rejectedErr <- err
		}()
		<-started

		validErr := make(chan error, 1)
		go func() {
			_, err := DiscoverGitHubAppInstallationID(t.Context(), 30005, otherPrivateKey, server.URL, "test-org")
			validErr <- err
		}()
		select {
		case err := <-validErr:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("lookup with a valid key waited for the lookup with the rejected key")
		}
		releaseOnce()
		require.ErrorContains(t, <-rejectedErr, "401")
	})
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestExtractOrgFromRepoURL(t *testing.T) {
	tests := []struct {
		name        string
		repoURL     string
		expected    string
		expectError bool
	}{
		{"HTTPS URL", "https://github.com/argoproj/argo-cd", "argoproj", false},
		{"HTTPS URL with .git", "https://github.com/argoproj/argo-cd.git", "argoproj", false},
		{"HTTPS URL with port", "https://github.com:443/argoproj/argo-cd.git", "argoproj", false},
		{"SSH URL", "git@github.com:argoproj/argo-cd.git", "argoproj", false},
		{"SSH URL without .git", "git@github.com:argoproj/argo-cd", "argoproj", false},
		{"SSH URL with ssh:// prefix", "ssh://git@github.com:argoproj/argo-cd.git", "argoproj", false},
		{"SSH URL with port", "ssh://git@github.com:22/argoproj/argo-cd.git", "argoproj", false},
		{"GitHub Enterprise HTTPS", "https://github.example.com/myorg/myrepo.git", "myorg", false},
		{"GitHub Enterprise SSH", "git@github.example.com:myorg/myrepo.git", "myorg", false},
		{"Case insensitive", "https://github.com/ArgoPROJ/argo-cd", "argoproj", false}, // Test case sensitivity
		{"Invalid URL", "not-a-url", "", true},
		{"Empty string", "", "", true},
		{"URL without org/repo", "https://github.com", "", true},
		{"URL with only org", "https://github.com/argoproj", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual, err := ExtractOrgFromRepoURL(tt.repoURL)
			if tt.expectError {
				require.Error(t, err)
				assert.Empty(t, actual)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.expected, actual)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// GitHub App based authentication
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// 1. TLS Errors
// ---------------------------------------------------------------------------
func TestGitHubAppGetAccessToken_TLSErrors(t *testing.T) {
	t.Run("self-signed certificate rejected when insecure=false", func(t *testing.T) {
		t.Cleanup(func() {
			githubAppTokenCache.Flush()
		})
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, githubTokenResponse("ghs_tls"))
		}))
		defer server.Close()

		creds := newTestGitHubAppCreds(12345, 67890, fakeGitHubAppPrivateKey, server.URL,
			func(c *GitHubAppCreds) { c.insecure = false })
		token, err := creds.getAccessToken()

		require.Error(t, err)
		require.Empty(t, token)
		errLower := strings.ToLower(err.Error())
		require.True(t,
			strings.Contains(errLower, "failed to verify certificate") &&
				strings.Contains(errLower, "certificate signed by unknown authority") &&
				strings.Contains(errLower, "x509"),
			"error should indicate TLS/certificate verification failure, got: %s", err.Error())
	})

	t.Run("TLS handshake timeout - server never completes handshake", func(t *testing.T) {
		if testing.Short() {
			t.Skip("skipping slow TLS handshake timeout test (~15s)")
		}
		t.Cleanup(func() {
			githubAppTokenCache.Flush()
		})

		// Create a TCP listener that accepts but never sends TLS handshake data.
		lcfg := &net.ListenConfig{}
		ln, err := lcfg.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer ln.Close()

		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				// Hold the connection open; never respond with TLS ServerHello.
				go func(c net.Conn) {
					defer c.Close()
					buf := make([]byte, 1024)
					for {
						if _, err := c.Read(buf); err != nil {
							return
						}
					}
				}(conn)
			}
		}()

		creds := newTestGitHubAppCreds(12345, 67890, fakeGitHubAppPrivateKey,
			"https://"+ln.Addr().String(),
			func(c *GitHubAppCreds) { c.insecure = true })

		start := time.Now()
		token, tokenErr := creds.getAccessToken()
		elapsed := time.Since(start)

		require.Error(t, tokenErr)
		require.Empty(t, token)
		errLower := strings.ToLower(tokenErr.Error())
		require.True(t,
			strings.Contains(errLower, "timeout") ||
				strings.Contains(errLower, "tls handshake"),
			"error should indicate timeout during TLS handshake, got: %s", tokenErr.Error())
		require.Less(t, elapsed, 20*time.Second,
			"should not hang indefinitely")
	})
}

// ---------------------------------------------------------------------------
// 2. Invalid Private key
// ---------------------------------------------------------------------------
func TestGitHubAppGetAccessToken_InvalidPrivateKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		privateKey      string
		wantErrContains []string
	}{
		{
			name:            "empty private key",
			privateKey:      "",
			wantErrContains: []string{"private key"},
		},
		{
			name:            "random garbage as private key",
			privateKey:      "this-is-not-a-valid-key",
			wantErrContains: []string{"private key"},
		},
		{
			name:            "truncated PEM block",
			privateKey:      "-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY-----",
			wantErrContains: []string{"private key"},
		},
		{
			name:            "PEM with wrong type marker",
			privateKey:      "-----BEGIN CERTIFICATE-----\nMIIE\n-----END CERTIFICATE-----",
			wantErrContains: []string{"private key"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, githubTokenResponse("ghs_unused"))
			}))
			defer server.Close()

			creds := newTestGitHubAppCreds(12345, 67890, tt.privateKey, server.URL)
			token, err := creds.getAccessToken()

			require.Error(t, err, "should fail with invalid private key")
			require.Empty(t, token)
			for _, want := range tt.wantErrContains {
				require.Contains(t, strings.ToLower(err.Error()), strings.ToLower(want),
					"error should contain %q for diagnostics", want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 3. TCP Connection Errors
// ---------------------------------------------------------------------------

func TestGitHubAppGetAccessToken_TCPConnectionErrors(t *testing.T) {
	t.Parallel()
	t.Cleanup(func() {
		githubAppTokenCache.Flush()
	})
	t.Run("connection refused - no server listening", func(t *testing.T) {
		t.Parallel()
		// Grab a port then close it so nothing is listening.
		lcfg := &net.ListenConfig{}
		ln, err := lcfg.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := ln.Addr().String()
		ln.Close()

		creds := newTestGitHubAppCreds(12345, 67890, fakeGitHubAppPrivateKey, "http://"+addr)
		token, tokenErr := creds.getAccessToken()

		require.Error(t, tokenErr)
		require.Empty(t, token)
		require.Contains(t, strings.ToLower(tokenErr.Error()), "connection refused",
			"error should clearly indicate the connection was refused")
	})

	t.Run("connection reset by peer", func(t *testing.T) {
		t.Parallel()
		// Accept then immediately RST-close the connection.
		lcfg := &net.ListenConfig{}
		ln, err := lcfg.Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer ln.Close()

		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				if tcp, ok := conn.(*net.TCPConn); ok {
					err := tcp.SetLinger(0) // trigger RST
					require.NoError(t, err)
				}
				conn.Close()
			}
		}()

		creds := newTestGitHubAppCreds(12345, 67890, fakeGitHubAppPrivateKey, "http://"+ln.Addr().String())
		token, tokenErr := creds.getAccessToken()

		require.Error(t, tokenErr)
		require.Empty(t, token)
		errLower := strings.ToLower(tokenErr.Error())
		require.True(t,
			strings.Contains(errLower, "connection reset") ||
				strings.Contains(errLower, "eof") ||
				strings.Contains(errLower, "broken pipe"),
			"error should indicate connection reset, got: %s", tokenErr.Error())
	})

	t.Run("DNS resolution failure", func(t *testing.T) {
		t.Parallel()
		if testing.Short() {
			t.Skip("skipping DNS failure test (~15s due to hardcoded context timeout)")
		}
		creds := newTestGitHubAppCreds(12345, 67890, fakeGitHubAppPrivateKey,
			"http://this-host-does-not-exist-anywhere.invalid:8080")
		token, err := creds.getAccessToken()

		require.Error(t, err)
		require.Empty(t, token)
		errLower := strings.ToLower(err.Error())
		require.True(t,
			strings.Contains(errLower, "no such host") ||
				strings.Contains(errLower, "dns") ||
				strings.Contains(errLower, "lookup"),
			"error should indicate DNS resolution failure, got: %s", err.Error())
	})
}

// ---------------------------------------------------------------------------
// 4. Timeout and Latency
// ---------------------------------------------------------------------------

func TestGitHubAppGetAccessToken_CustomTimeout(t *testing.T) {
	// These tests mutate gitClientTimeout so they must NOT run in parallel
	// with each other.
	// Initialize the cache key
	org := "test-org"
	domain := "github.com"
	appID := int64(12345)
	cacheKey := fmt.Sprintf("%s:%s:%d", strings.ToLower(org), domain, appID)
	githubInstallationIdCache.Delete(cacheKey)
	t.Cleanup(func() {
		githubInstallationIdCache.Delete(cacheKey)
		// Reset gitClientTimeout back to default value
		gitClientTimeout = 15 * time.Second
	})

	t.Run("gitClientTimeout must be honoured for token requests as well", func(t *testing.T) {
		gitClientTimeout = 1 * time.Second // Very short — should cause timeout but won't

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/access_tokens") {
				time.Sleep(3 * time.Second) // 3× the gitClientTimeout
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, githubTokenResponse("ghs_despite_timeout"))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		creds := newTestGitHubAppCreds(12345, 67890, fakeGitHubAppPrivateKey, server.URL)
		token, err := creds.getAccessToken()

		// This SHOULD fail with a timeout error
		require.Error(t, err,
			"gitClientTimeout (1s) should cause timeout for a 3s response, but "+
				"it does not because only the transport is passed to ghinstallation")
		if err == nil {
			require.Equal(t, "ghs_despite_timeout", token,
				"token was returned despite delay exceeding gitClientTimeout")
		}
	})

	t.Run("slow response within timeout succeeds", func(t *testing.T) {
		githubInstallationIdCache.Delete(cacheKey)
		gitClientTimeout = 5 * time.Second

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/access_tokens") {
				time.Sleep(1 * time.Second) // within 5s timeout
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, githubTokenResponse("ghs_slow_ok"))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		creds := newTestGitHubAppCreds(12345, 67890, fakeGitHubAppPrivateKey, server.URL)
		token, err := creds.getAccessToken()

		require.NoError(t, err, "should succeed when response arrives within timeout")
		require.Equal(t, "ghs_slow_ok", token)
	})

	t.Run("zero gitClientTimeout means no timeout for token requests", func(t *testing.T) {
		gitClientTimeout = 0

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/access_tokens") {
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, githubTokenResponse("ghs_no_timeout"))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		creds := newTestGitHubAppCreds(12345, 67890, fakeGitHubAppPrivateKey, server.URL)
		token, err := creds.getAccessToken()

		require.NoError(t, err, "a zero timeout should mean no timeout, not an already-expired context")
		require.Equal(t, "ghs_no_timeout", token)
	})
}

func TestGitHubAppGetInstallationTransport_DiscoveryHonorsGitClientTimeout(t *testing.T) {
	// These tests mutate gitClientTimeout so they must NOT run in parallel
	// with each other.
	previousTimeout := gitClientTimeout
	t.Cleanup(func() {
		gitClientTimeout = previousTimeout
	})

	newSlowDiscoveryServer := func(t *testing.T, delay time.Duration) *httptest.Server {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/orgs/test-org/installation") {
				time.Sleep(delay)
				w.WriteHeader(http.StatusOK)
				//nolint:errcheck
				json.NewEncoder(w).Encode(map[string]any{
					"id": 98765, "account": map[string]any{"login": "test-org"},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(server.Close)
		t.Cleanup(func() {
			domain, _ := domainFromBaseURL(server.URL)
			githubInstallationIdCache.Delete(fmt.Sprintf("%s:%s:%d", "test-org", domain, 12345))
		})
		return server
	}

	t.Run("discovery times out after gitClientTimeout", func(t *testing.T) {
		gitClientTimeout = 100 * time.Millisecond
		server := newSlowDiscoveryServer(t, 1*time.Second)

		creds := newTestGitHubAppCreds(12345, 0, fakeGitHubAppPrivateKey, server.URL)
		_, err := creds.getInstallationTransport()

		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("discovery within gitClientTimeout succeeds", func(t *testing.T) {
		gitClientTimeout = 5 * time.Second
		server := newSlowDiscoveryServer(t, 300*time.Millisecond)

		creds := newTestGitHubAppCreds(12345, 0, fakeGitHubAppPrivateKey, server.URL)
		itr, err := creds.getInstallationTransport()

		require.NoError(t, err)
		require.NotNil(t, itr)
	})

	t.Run("zero gitClientTimeout means no timeout", func(t *testing.T) {
		gitClientTimeout = 0
		server := newSlowDiscoveryServer(t, 100*time.Millisecond)

		creds := newTestGitHubAppCreds(12345, 0, fakeGitHubAppPrivateKey, server.URL)
		itr, err := creds.getInstallationTransport()

		require.NoError(t, err)
		require.NotNil(t, itr)
	})
}

// ---------------------------------------------------------------------------
// 5. Dialer Default Timeout (30 seconds)
// ---------------------------------------------------------------------------

func TestGitHubAppGetAccessToken_DialerDefaultTimeout(t *testing.T) {
	t.Run("dialer 30s timeout governs when connecting to unreachable host", func(t *testing.T) {
		if testing.Short() {
			t.Skip("skipping slow dialer timeout test (~30s)")
		}

		githubAppTokenCache.Flush()
		t.Cleanup(func() {
			githubAppTokenCache.Flush()
			gitClientTimeout = 15 * time.Second
		})
		// Set a timeout value higher than the default dial context timeout 30s
		gitClientTimeout = 35 * time.Second
		// Use the transport directly (as ghinstallation does internally)
		// without any context deadline, isolating the dialer's 30s timeout.
		const unreachableAddr = "192.0.2.1:12345"

		creds := newTestGitHubAppCreds(12345, 67890, fakeGitHubAppPrivateKey, "http://"+unreachableAddr)
		token, err := creds.getAccessToken()
		require.Empty(t, token)
		require.Error(t, err)
		require.Contains(t, err.Error(), fmt.Sprintf("dial tcp %s: i/o timeout", unreachableAddr))
	})

	t.Run("successful connection completes well within dialer 30s timeout", func(t *testing.T) {
		githubAppTokenCache.Flush()
		t.Cleanup(func() {
			githubAppTokenCache.Flush()
			gitClientTimeout = 15 * time.Second
		})

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/access_tokens") {
				w.WriteHeader(http.StatusCreated)
				fmt.Fprint(w, githubTokenResponse("ghs_dialer_ok"))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer server.Close()

		creds := newTestGitHubAppCreds(12345, 67890, fakeGitHubAppPrivateKey, server.URL)

		start := time.Now()
		token, err := creds.getAccessToken()
		elapsed := time.Since(start)

		require.NoError(t, err)
		require.Equal(t, "ghs_dialer_ok", token)
		require.Less(t, elapsed, 5*time.Second,
			"reachable server should connect well within dialer's 30s timeout")
	})
}

// newTestGitHubAppCreds creates GitHubAppCreds pointed at a test server.
// By default insecure=true so plain-HTTP test servers work without TLS issues.
func newTestGitHubAppCreds(appID, installID int64, privateKey, baseURL string, opts ...func(*GitHubAppCreds)) GitHubAppCreds {
	creds := GitHubAppCreds{
		appID:        appID,
		appInstallId: installID,
		privateKey:   privateKey,
		baseURL:      baseURL,
		insecure:     true,
		store:        &NoopCredsStore{},
		repoURL:      "https://github.com/test-org/test-repo.git",
	}
	for _, opt := range opts {
		opt(&creds)
	}
	return creds
}

// githubTokenResponse returns a JSON body that ghinstallation accepts as a
// valid access-token response.
func githubTokenResponse(token string) string {
	b, _ := json.Marshal(map[string]string{
		"token":      token,
		"expires_at": time.Now().Add(1 * time.Hour).Format(time.RFC3339),
	})
	return string(b)
}

//go:embed testdata/gcpExternalAccountKey.json
var gcpExternalAccountKeyJSON string

//go:embed testdata/gcpImpersonatedServiceAccountKey.json
var gcpImpersonatedServiceAccountKeyJSON string

//go:embed testdata/gcpAuthorizedUser.json
var gcpAuthorizedUserJSON string

func TestCredentialTypeFromJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		input    string
		expected google.CredentialsType
	}{
		{
			name:     "service_account maps to google.ServiceAccount",
			input:    gcpServiceAccountKeyJSON,
			expected: google.ServiceAccount,
		},
		{
			name:     "external_account maps to google.ExternalAccount",
			input:    gcpExternalAccountKeyJSON,
			expected: google.ExternalAccount,
		},
		{
			name:     "impersonated_service_account maps to google.ImpersonatedServiceAccount",
			input:    gcpImpersonatedServiceAccountKeyJSON,
			expected: google.ImpersonatedServiceAccount,
		},
		{
			name:     "authorized_user maps to google.UserCredentials",
			input:    gcpAuthorizedUserJSON,
			expected: google.AuthorizedUser,
		},
		{
			name:     "unknown type defaults to google.ServiceAccount",
			input:    `{"type": "some_future_unknown_type"}`,
			expected: google.ServiceAccount,
		},
		{
			name:     "missing type field defaults to google.ServiceAccount",
			input:    `{"project_id": "my-project"}`,
			expected: google.ServiceAccount,
		},
		{
			name:     "invalid JSON defaults to google.ServiceAccount",
			input:    `{not valid json`,
			expected: google.ServiceAccount,
		},
		{
			name:     "empty string defaults to google.ServiceAccount",
			input:    ``,
			expected: google.ServiceAccount,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			actual := credentialTypeFromJSON([]byte(tt.input))
			assert.Equal(t, tt.expected, actual)
		})
	}
}

func Test_SSHCreds_Environ_ClosesProxyScriptOnWriteError(t *testing.T) {
	var f *os.File
	orig := createTemp
	t.Cleanup(func() { createTemp = orig })
	// A read-only file makes the proxy script write fail.
	createTemp = func(_, _ string) (*os.File, error) {
		p := path.Join(t.TempDir(), "ro")
		require.NoError(t, os.WriteFile(p, nil, 0o600))
		var err error
		f, err = os.Open(p)
		return f, err
	}

	_, _, err := NewSSHCreds("sshPrivateKey", "", false, "socks5://127.0.0.1:1080").Environ()
	require.ErrorContains(t, err, "failed to write proxy command script")
	require.ErrorIs(t, f.Close(), os.ErrClosed)
}

type testCustomCacheKeyCreds struct {
	key string
}

func (c testCustomCacheKeyCreds) Environ() (io.Closer, []string, error) {
	return NopCloser{}, nil, nil
}

func (c testCustomCacheKeyCreds) GetUserInfo(_ context.Context) (string, string, error) {
	return "", "", nil
}

func (c testCustomCacheKeyCreds) CacheKey() string {
	return c.key
}

type testUnknownCreds struct{}

func (c testUnknownCreds) Environ() (io.Closer, []string, error) {
	return NopCloser{}, nil, nil
}

func (c testUnknownCreds) GetUserInfo(_ context.Context) (string, string, error) {
	return "", "", nil
}

func TestAuthCacheScopeAndKeys(t *testing.T) {
	t.Parallel()
	const repoURL = "https://git.example.com/org/private-repo.git"
	store := NoopCredsStore{}

	nopScope, ok := AuthCacheScope(repoURL, NopCreds{}, false, "", "")
	require.True(t, ok)
	nilScope, ok := AuthCacheScope(repoURL, nil, false, "", "")
	require.True(t, ok)
	assert.Equal(t, nopScope, nilScope, "nil creds and NopCreds must share the anonymous scope")

	httpsA := NewHTTPSCreds("user-a", "super-secret-pass-a", "", "cert-data-a", "cert-key-a", false, store, false)
	httpsASame := NewHTTPSCreds("user-a", "super-secret-pass-a", "", "cert-data-a", "cert-key-a", false, store, false)
	httpsB := NewHTTPSCreds("user-a", "super-secret-pass-b", "", "cert-data-a", "cert-key-a", false, store, false)
	httpsBearer := NewHTTPSCreds("", "", "bearer-secret-token", "", "", false, store, false)
	sshA := NewSSHCreds("-----BEGIN PRIVATE KEY-----\nssh-secret-a\n-----END PRIVATE KEY-----", "", false, "")
	sshB := NewSSHCreds("-----BEGIN PRIVATE KEY-----\nssh-secret-b\n-----END PRIVATE KEY-----", "", false, "")
	ghAppA := NewGitHubAppCreds(1001, 2001, "gh-app-private-key-a", "https://ghe.example.com/api/v3", "", "", false, "", "", store, repoURL)
	ghAppB := NewGitHubAppCreds(1001, 2002, "gh-app-private-key-a", "https://ghe.example.com/api/v3", "", "", false, "", "", store, repoURL)
	gcpA := NewGoogleCloudCreds(`{"type":"service_account","client_email":"a@example.iam.gserviceaccount.com","private_key":"gcp-secret-a"}`, store)
	gcpB := NewGoogleCloudCreds(`{"type":"service_account","client_email":"b@example.iam.gserviceaccount.com","private_key":"gcp-secret-b"}`, store)
	azureWI := NewAzureWorkloadIdentityCreds(store, nil)
	azureSPA := NewAzureServicePrincipalCreds("tenant-1", "client-1", "azure-secret-a", store)
	azureSPB := NewAzureServicePrincipalCreds("tenant-1", "client-1", "azure-secret-b", store)
	customA := testCustomCacheKeyCreds{key: "custom-a"}
	customB := testCustomCacheKeyCreds{key: "custom-b"}

	scopeA1, ok := AuthCacheScope(repoURL, httpsA, false, "", "")
	require.True(t, ok)
	scopeA2, ok := AuthCacheScope(repoURL, httpsASame, false, "", "")
	require.True(t, ok)
	assert.Equal(t, scopeA1, scopeA2, "identical credentials must share the same cache scope")

	allCreds := []struct {
		name  string
		creds Creds
	}{
		{"nop", NopCreds{}},
		{"httpsA", httpsA},
		{"httpsB", httpsB},
		{"httpsBearer", httpsBearer},
		{"sshA", sshA},
		{"sshB", sshB},
		{"ghAppA", ghAppA},
		{"ghAppB", ghAppB},
		{"gcpA", gcpA},
		{"gcpB", gcpB},
		{"azureWI", azureWI},
		{"azureSPA", azureSPA},
		{"azureSPB", azureSPB},
		{"customA", customA},
		{"customB", customB},
	}
	seenScopes := make(map[string]string, len(allCreds))
	for _, tc := range allCreds {
		scope, ok := AuthCacheScope(repoURL, tc.creds, false, "", "")
		require.True(t, ok, "expected scope for %s", tc.name)
		if prev, exists := seenScopes[scope]; exists {
			t.Fatalf("scope collision between %s and %s", prev, tc.name)
		}
		seenScopes[scope] = tc.name
	}

	// Transport/URL auth variations must produce distinct scopes.
	scopeInsecure, ok := AuthCacheScope(repoURL, httpsA, true, "", "")
	require.True(t, ok)
	assert.NotEqual(t, scopeA1, scopeInsecure)

	scopeProxy, ok := AuthCacheScope(repoURL, httpsA, false, "http://proxyuser:proxypass@proxy.local:8080", "")
	require.True(t, ok)
	assert.NotEqual(t, scopeA1, scopeProxy)

	scopeEmbeddedURL, ok := AuthCacheScope("https://urluser:urlsecret@git.example.com/org/private-repo.git", NopCreds{}, false, "", "")
	require.True(t, ok)
	assert.NotEqual(t, nopScope, scopeEmbeddedURL)

	// Unknown custom Creds, empty/typed-nil cacheKeyProvider, and zero-value
	// GoogleCloudCreds must fail closed (uncacheable).
	_, ok = AuthCacheScope(repoURL, testUnknownCreds{}, false, "", "")
	assert.False(t, ok, "unknown custom Creds must not be cacheable")
	_, ok = GitRefsCacheKey(repoURL, testUnknownCreds{}, false, "", "")
	assert.False(t, ok)
	_, ok = OptimizedLsRemoteCacheKey(repoURL, testUnknownCreds{}, false, "", "")
	assert.False(t, ok)

	_, ok = AuthCacheScope(repoURL, testCustomCacheKeyCreds{key: ""}, false, "", "")
	assert.False(t, ok, "cacheKeyProvider returning empty string must fail closed")

	var typedNilCustom *testCustomCacheKeyCreds
	_, ok = AuthCacheScope(repoURL, typedNilCustom, false, "", "")
	assert.False(t, ok, "typed-nil cacheKeyProvider must fail closed without panicking")

	_, ok = AuthCacheScope(repoURL, GoogleCloudCreds{}, false, "", "")
	assert.False(t, ok, "uninitialized GoogleCloudCreds must fail closed")

	// Unparseable URLs with embedded credentials (e.g. unescaped '%' in password)
	// must redact the URL prefix instead of leaking plaintext userinfo into keys.
	malformedA := "https://user:p%ssA@git.example.com/org/private-repo.git"
	malformedB := "https://user:p%ssB@git.example.com/org/private-repo.git"
	malformedRefsA, ok := GitRefsCacheKey(malformedA, NopCreds{}, false, "", "")
	require.True(t, ok)
	malformedRefsB, ok := GitRefsCacheKey(malformedB, NopCreds{}, false, "", "")
	require.True(t, ok)
	malformedOptA, ok := OptimizedLsRemoteCacheKey(malformedA, NopCreds{}, false, "", "")
	require.True(t, ok)
	assert.NotEqual(t, malformedRefsA, malformedRefsB, "distinct malformed URLs must still have distinct scopes")
	for _, k := range []string{malformedRefsA, malformedRefsB, malformedOptA} {
		assert.NotContains(t, k, "p%ssA")
		assert.NotContains(t, k, "p%ssB")
		assert.NotContains(t, k, "user:")
		assert.Contains(t, k, "redacted-url")
	}

	// SCP-style SSH URLs must strip userinfo cleanly, while opaque user:pass@host
	// forms without a scheme must be redacted.
	assert.Equal(t, "ssh://github.com/org/repo.git", SafeCacheURLPrefix("git@github.com:org/repo.git"))
	assert.Equal(t, "redacted-url", SafeCacheURLPrefix("user:p%ss@git.example.com/org/private-repo.git"))

	// Verify no plaintext secret or credential ever leaks into cache keys.
	secrets := []string{
		"super-secret-pass-a",
		"bearer-secret-token",
		"cert-key-a",
		"ssh-secret-a",
		"gh-app-private-key-a",
		"gcp-secret-a",
		"azure-secret-a",
		"proxypass",
		"urlsecret",
	}
	keysToCheck := make([]string, 0, 12)
	for _, c := range []Creds{httpsA, httpsBearer, sshA, ghAppA, gcpA, azureSPA} {
		k1, ok := GitRefsCacheKey("https://urluser:urlsecret@git.example.com/org/private-repo.git", c, false, "http://proxyuser:proxypass@proxy.local:8080", "")
		require.True(t, ok)
		k2, ok := OptimizedLsRemoteCacheKey("https://urluser:urlsecret@git.example.com/org/private-repo.git", c, false, "http://proxyuser:proxypass@proxy.local:8080", "")
		require.True(t, ok)
		keysToCheck = append(keysToCheck, k1, k2)
	}
	for _, key := range keysToCheck {
		for _, secret := range secrets {
			assert.NotContains(t, key, secret, "cache key must never contain plaintext secret %q", secret)
		}
	}
}
