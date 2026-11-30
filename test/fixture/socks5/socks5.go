// Package socks5 provides a minimal SOCKS5 proxy for tests: CONNECT only (RFC 1928), with optional
// username/password authentication (RFC 1929). It records the target of every request so tests
// can check that, and how, a connection went through the proxy.
package socks5

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Request is the target of a CONNECT request the proxy received.
type Request struct {
	// DomainName is true when the client sent the target as a host name (ATYP 3), leaving its
	// resolution to the proxy, and false when it sent an IP address.
	DomainName bool
	Host       string
	Port       int
}

// Server is a running test proxy.
type Server struct {
	// Addr is the proxy's host:port, on the loopback interface.
	Addr string

	ctx        context.Context
	user, pass string

	mu       sync.Mutex
	requests []Request
	hosts    map[string]string
}

// MapHost makes the proxy connect to target whenever a client asks for host. With a host that
// doesn't resolve (such as one under .invalid), only connections through the proxy can reach the
// target, so a test can tell they went through it.
func (s *Server) MapHost(host, target string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hosts == nil {
		s.hosts = map[string]string{}
	}
	s.hosts[host] = target
}

// Start starts a proxy on a free loopback port for the duration of the test. When user is not
// empty, clients must authenticate with user and pass.
func Start(tb testing.TB, user, pass string) *Server {
	tb.Helper()
	l, err := (&net.ListenConfig{}).Listen(tb.Context(), "tcp", "127.0.0.1:0")
	require.NoError(tb, err)
	tb.Cleanup(func() { _ = l.Close() })

	s := &Server{Addr: l.Addr().String(), ctx: tb.Context(), user: user, pass: pass}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

// Requests returns the CONNECT requests the proxy has received so far, in order. A request is
// recorded before the proxy connects to its target.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

func (s *Server) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	readN := func(n int) ([]byte, error) {
		b := make([]byte, n)
		_, err := io.ReadFull(r, b)
		return b, err
	}

	// Method negotiation: VER NMETHODS METHODS
	head, err := readN(2)
	if err != nil || head[0] != 5 {
		return
	}
	methods, err := readN(int(head[1]))
	if err != nil {
		return
	}
	method := byte(0) // no authentication
	if s.user != "" {
		method = 2 // username/password
	}
	if !bytes.Contains(methods, []byte{method}) {
		_, _ = conn.Write([]byte{5, 0xff})
		return
	}
	if _, err := conn.Write([]byte{5, method}); err != nil {
		return
	}
	if s.user != "" {
		// RFC 1929: VER ULEN UNAME PLEN PASSWD
		b, err := readN(2)
		if err != nil {
			return
		}
		user, err := readN(int(b[1]))
		if err != nil {
			return
		}
		plen, err := readN(1)
		if err != nil {
			return
		}
		pass, err := readN(int(plen[0]))
		if err != nil {
			return
		}
		if string(user) != s.user || string(pass) != s.pass {
			_, _ = conn.Write([]byte{1, 1})
			return
		}
		if _, err := conn.Write([]byte{1, 0}); err != nil {
			return
		}
	}

	// Request: VER CMD RSV ATYP DST.ADDR DST.PORT
	req, err := readN(4)
	if err != nil || req[1] != 1 {
		return
	}
	var parsed Request
	switch req[3] {
	case 1:
		ip, err := readN(4)
		if err != nil {
			return
		}
		parsed.Host = net.IP(ip).String()
	case 3:
		l, err := readN(1)
		if err != nil {
			return
		}
		name, err := readN(int(l[0]))
		if err != nil {
			return
		}
		parsed.DomainName, parsed.Host = true, string(name)
	case 4:
		ip, err := readN(16)
		if err != nil {
			return
		}
		parsed.Host = net.IP(ip).String()
	default:
		return
	}
	port, err := readN(2)
	if err != nil {
		return
	}
	parsed.Port = int(binary.BigEndian.Uint16(port))
	s.mu.Lock()
	s.requests = append(s.requests, parsed)
	host := parsed.Host
	if mapped, ok := s.hosts[host]; ok {
		host = mapped
	}
	s.mu.Unlock()

	target, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(s.ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(parsed.Port)))
	if err != nil {
		_, _ = conn.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0}) // connection refused
		return
	}
	defer target.Close()
	if _, err := conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	go func() { _, _ = io.Copy(target, r) }()
	_, _ = io.Copy(conn, target)
}
