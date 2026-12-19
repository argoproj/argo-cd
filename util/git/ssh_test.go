package git

import (
	"crypto/ed25519"
	"crypto/fips140"
	"crypto/rand"
	"net"
	"net/url"
	"strings"
	"testing"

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

	auth := &PublicKeysWithOptions{User: "git", Signer: signer}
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

func TestSupportedSSHKeyExchangeAlgorithmsPostQuantum(t *testing.T) {
	require.Equal(t, ssh.KeyExchangeMLKEM768X25519, SupportedSSHKeyExchangeAlgorithms[0])
	require.NotContains(t, SupportedFIPSCompliantSSHKeyExchangeAlgorithms, ssh.KeyExchangeMLKEM768X25519)
	require.Equal(t, SupportedSSHKeyExchangeAlgorithms, getDefaultSSHKeyExchangeAlgorithms(false))
	require.Equal(t, SupportedFIPSCompliantSSHKeyExchangeAlgorithms, getDefaultSSHKeyExchangeAlgorithms(true))
}

// TestSSHHandshakeMLKEMOnlyServer verifies the client can complete a handshake with a server
// that accepts only the post-quantum hybrid key exchange.
func TestSSHHandshakeMLKEMOnlyServer(t *testing.T) {
	if fips140.Enforced() {
		t.Skip("mlkem768x25519-sha256 is not offered in FIPS mode")
	}
	_, hostKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	hostSigner, err := ssh.NewSignerFromKey(hostKey)
	require.NoError(t, err)
	_, clientKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	clientSigner, err := ssh.NewSignerFromKey(clientKey)
	require.NoError(t, err)

	serverConfig := &ssh.ServerConfig{NoClientAuth: true}
	serverConfig.KeyExchanges = []string{ssh.KeyExchangeMLKEM768X25519}
	serverConfig.AddHostKey(hostSigner)

	// net.Pipe is unbuffered and both sides write their version first, so use a real socket.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	serverErr := make(chan error, 1)
	go func() {
		serverConn, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer serverConn.Close()
		conn, chans, reqs, err := ssh.NewServerConn(serverConn, serverConfig)
		if err != nil {
			serverErr <- err
			return
		}
		go ssh.DiscardRequests(reqs)
		go func() {
			for c := range chans {
				_ = c.Reject(ssh.Prohibited, "no channels")
			}
		}()
		serverErr <- nil
		_ = conn.Wait()
	}()

	auth := &PublicKeysWithOptions{User: "git", Signer: clientSigner}
	auth.HostKeyCallback = ssh.InsecureIgnoreHostKey()
	config, err := auth.ClientConfig()
	require.NoError(t, err)

	clientConn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", listener.Addr().String())
	require.NoError(t, err)
	defer clientConn.Close()
	c, chans, reqs, err := ssh.NewClientConn(clientConn, "test", config)
	require.NoError(t, err)
	defer c.Close()
	go ssh.DiscardRequests(reqs)
	go func() {
		for range chans {
		}
	}()
	require.NoError(t, <-serverErr)
}
