package git

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argoproj/argo-cd/v3/test/fixture/socks5"
)

// listenTCP listens on a free port on the loopback interface for the duration of the test.
func listenTCP(t *testing.T) net.Listener {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return l
}

// startLineEchoServer starts a TCP server that reads one line, writes it back prefixed with
// "echo: " and closes the connection.
func startLineEchoServer(t *testing.T) (host, port string) {
	t.Helper()
	l := listenTCP(t)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				line, err := bufio.NewReader(conn).ReadString('\n')
				if err != nil {
					return
				}
				_, _ = fmt.Fprintf(conn, "echo: %s", line)
			}()
		}
	}()
	var err error
	host, port, err = net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	return host, port
}

func TestProxySSHConnection_RelaysThroughProxy(t *testing.T) {
	_, port := startLineEchoServer(t)

	for _, tc := range []struct {
		name       string
		scheme     string
		host       string
		domainName bool
	}{
		{"socks5 sends host names to the proxy", "socks5", "localhost", true},
		{"socks5h sends host names to the proxy", "socks5h", "localhost", true},
		{"IP addresses are sent as addresses", "socks5", "127.0.0.1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := socks5.Start(t, "", "")
			var out bytes.Buffer

			err := ProxySSHConnection(t.Context(), tc.scheme+"://"+proxy.Addr, tc.host, port, strings.NewReader("hello\n"), &out)
			require.NoError(t, err)
			assert.Equal(t, "echo: hello\n", out.String())

			require.Len(t, proxy.Requests(), 1)
			req := proxy.Requests()[0]
			assert.Equal(t, tc.domainName, req.DomainName)
			assert.Equal(t, tc.host, req.Host)
			assert.Equal(t, port, strconv.Itoa(req.Port))
		})
	}
}

func TestProxySSHConnection_UsernamePassword(t *testing.T) {
	host, port := startLineEchoServer(t)
	proxy := socks5.Start(t, "user", "p@ss:word")

	t.Run("valid credentials", func(t *testing.T) {
		var out bytes.Buffer
		err := ProxySSHConnection(t.Context(), "socks5://user:p%40ss%3Aword@"+proxy.Addr, host, port, strings.NewReader("hello\n"), &out)
		require.NoError(t, err)
		assert.Equal(t, "echo: hello\n", out.String())
	})

	t.Run("wrong credentials", func(t *testing.T) {
		var out bytes.Buffer
		err := ProxySSHConnection(t.Context(), "socks5://user:wrong@"+proxy.Addr, host, port, strings.NewReader("hello\n"), &out)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "wrong", "the proxy password must not appear in errors")
		assert.Empty(t, out.String())
	})
}

func TestProxySSHConnection_KeepsRelayingAfterInputEOF(t *testing.T) {
	// The server writes a banner and closes without reading anything, like an SSH server ending a
	// connection: what it sends must arrive even though there is no input at all.
	l := listenTCP(t)
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond) // after the client has seen EOF on its input
		_, _ = conn.Write([]byte("SSH-2.0-test\r\n"))
		_ = conn.Close()
	}()
	host, port, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	proxy := socks5.Start(t, "", "")

	var out bytes.Buffer
	err = ProxySSHConnection(t.Context(), "socks5://"+proxy.Addr, host, port, strings.NewReader(""), &out)
	require.NoError(t, err)
	assert.Equal(t, "SSH-2.0-test\r\n", out.String())
}

// failingReader is an input whose reads fail, so relaying to the server fails at once.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestProxySSHConnection_InputFailure(t *testing.T) {
	t.Run("relays what the server still sends", func(t *testing.T) {
		// The server sends its last message after relaying to it has already failed: that message
		// must still reach ssh, and as the server ended the connection cleanly, it's not an error.
		l := listenTCP(t)
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
			_, _ = conn.Write([]byte("disconnect: bye\r\n"))
			_ = conn.Close()
		}()
		host, port, err := net.SplitHostPort(l.Addr().String())
		require.NoError(t, err)
		proxy := socks5.Start(t, "", "")

		var out bytes.Buffer
		err = ProxySSHConnection(t.Context(), "socks5://"+proxy.Addr, host, port, failingReader{}, &out)
		require.NoError(t, err)
		assert.Equal(t, "disconnect: bye\r\n", out.String())
	})

	t.Run("reports the error when the server does not finish", func(t *testing.T) {
		drainTimeout := sshProxyDrainTimeout
		sshProxyDrainTimeout = 100 * time.Millisecond
		t.Cleanup(func() { sshProxyDrainTimeout = drainTimeout })

		// The server keeps the connection open without sending anything.
		l := listenTCP(t)
		t.Cleanup(func() { _ = l.Close() })
		accepted := make(chan net.Conn, 1)
		go func() {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			accepted <- conn
		}()
		t.Cleanup(func() {
			select {
			case conn := <-accepted:
				_ = conn.Close()
			default:
			}
		})
		host, port, err := net.SplitHostPort(l.Addr().String())
		require.NoError(t, err)
		proxy := socks5.Start(t, "", "")

		err = ProxySSHConnection(t.Context(), "socks5://"+proxy.Addr, host, port, failingReader{}, io.Discard)
		require.ErrorContains(t, err, "relaying to "+net.JoinHostPort(host, port))
		require.ErrorContains(t, err, "read failed")
	})
}

func TestProxySSHConnection_Errors(t *testing.T) {
	t.Run("unsafe proxy URL", func(t *testing.T) {
		err := ProxySSHConnection(t.Context(), "socks5://evil'$(id)'host:1080", "git.example.com", "22", strings.NewReader(""), io.Discard)
		require.ErrorContains(t, err, "unsafe proxy URL rejected")
	})

	t.Run("malformed proxy URL", func(t *testing.T) {
		for _, proxyURL := range []string{
			"socks5://user:secret@127.0.0.1:bad",     // invalid port
			"socks5://user:secret%zz@127.0.0.1:1080", // invalid escape in the password
		} {
			err := ProxySSHConnection(t.Context(), proxyURL, "git.example.com", "22", strings.NewReader(""), io.Discard)
			require.ErrorContains(t, err, "unsafe proxy URL rejected")
			assert.NotContains(t, err.Error(), "secret", "the proxy password must not appear in errors")
		}
	})

	t.Run("unsupported scheme", func(t *testing.T) {
		err := ProxySSHConnection(t.Context(), "http://127.0.0.1:1080", "git.example.com", "22", strings.NewReader(""), io.Discard)
		require.ErrorContains(t, err, "unsafe proxy URL rejected")
	})

	t.Run("proxy unreachable", func(t *testing.T) {
		l := listenTCP(t)
		addr := l.Addr().String()
		require.NoError(t, l.Close())

		err := ProxySSHConnection(t.Context(), "socks5://user:secret@"+addr, "git.example.com", "22", strings.NewReader(""), io.Discard)
		require.ErrorContains(t, err, "could not connect to git.example.com:22 through proxy")
		assert.NotContains(t, err.Error(), "secret", "the proxy password must not appear in errors")
	})

	t.Run("target unreachable", func(t *testing.T) {
		l := listenTCP(t)
		host, port, err := net.SplitHostPort(l.Addr().String())
		require.NoError(t, err)
		require.NoError(t, l.Close())
		proxy := socks5.Start(t, "", "")

		err = ProxySSHConnection(t.Context(), "socks5://"+proxy.Addr, host, port, strings.NewReader(""), io.Discard)
		require.ErrorContains(t, err, "could not connect to "+net.JoinHostPort(host, port))
	})
}
