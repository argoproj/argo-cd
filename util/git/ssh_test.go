package git

import (
	"crypto/ed25519"
	"crypto/fips140"
	"crypto/rand"
	"net/url"
	"strings"
	"testing"

	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

func TestGetDefaultSSHCiphers(t *testing.T) {
	// FIPS 140-only mode: AES-CTR only, since x/crypto/ssh's AES-GCM is refused there.
	require.Equal(t, SupportedFIPSOnlySSHCiphers, getDefaultSSHCiphers(true))
	// Otherwise leave the choice to x/crypto/ssh's defaults.
	require.Nil(t, getDefaultSSHCiphers(false))
}

func TestPublicKeysWithOptionsClientConfigCiphers(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)

	auth := &PublicKeysWithOptions{PublicKeys: gitssh.PublicKeys{User: "git", Signer: signer}}
	auth.HostKeyCallback = ssh.InsecureIgnoreHostKey()
	config, err := auth.ClientConfig()
	require.NoError(t, err)
	require.Equal(t, getDefaultSSHCiphers(fips140.Enforced()), config.Ciphers)
}

func TestSSHProxyGitSSHCommandInjection(t *testing.T) {
	proxyURL := "socks5://evil'$(id>argocd-ssh-proxy-poc-id)'host:1080"
	parsed, err := url.Parse(proxyURL)
	require.NoError(t, err)
	require.Equal(t, "evil'$(id>argocd-ssh-proxy-poc-id)'host", parsed.Hostname())

	creds := NewSSHCreds("sshPrivateKey", "", false, proxyURL)
	// The malicious proxy must have been stripped at construction time.
	require.Empty(t, creds.proxy, "malicious proxy must not be stored on the creds struct")

	closer, env, err := creds.Environ()
	require.NoError(t, err)
	defer closer.Close()

	var gitSSHCommand string
	for _, entry := range env {
		if strings.HasPrefix(entry, "GIT_SSH_COMMAND=") {
			gitSSHCommand = entry
			break
		}
	}
	require.NotContains(t, gitSSHCommand, "ProxyCommand",
		"GIT_SSH_COMMAND must not contain a ProxyCommand built from a rejected proxy")
	require.NotContains(t, gitSSHCommand, "argocd-ssh-proxy-poc-id",
		"GIT_SSH_COMMAND must not echo any part of the malicious proxy string")
}
