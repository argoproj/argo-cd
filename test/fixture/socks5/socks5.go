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
	conns    map[net.Conn]struct{} // client and target connections that are open
	closed   bool
	wg       sync.WaitGroup // the accept loop and the connection handlers
}

// track registers conn so that the proxy closes it when it shuts down, and adds a goroutine to wg.
// It returns false, having closed conn, once the proxy is shutting down.
func (s *Server) track(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		_ = conn.Close()
		return false
	}
	s.conns[conn] = struct{}{}
	s.wg.Add(1)
	return true
}

// untrack closes conn and marks the end of the goroutine that track added.
func (s *Server) untrack(conn net.Conn) {
	_ = conn.Close()
	s.mu.Lock()
	delete(s.conns, conn)
	s.mu.Unlock()
	s.wg.Done()
}

// shutdown closes the listener and every open connection, and waits for all goroutines to end.
func (s *Server) shutdown(l net.Listener) {
	_ = l.Close()
	s.mu.Lock()
	s.closed = true
	for conn := range s.conns {
		_ = conn.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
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

	s := &Server{Addr: l.Addr().String(), ctx: tb.Context(), user: user, pass: pass, conns: map[net.Conn]struct{}{}}
	tb.Cleanup(func() { s.shutdown(l) })
	s.wg.Go(func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			if s.track(conn) {
				go s.serve(conn)
			}
		}
	})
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
	defer s.untrack(conn)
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
	if !s.track(target) {
		return
	}
	defer s.untrack(target)
	if _, err := conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	// The client finishing sending doesn't end the connection: the target may still send data. The
	// connection ends when the target closes it, or when the proxy shuts down and closes both ends.
	s.wg.Go(func() { _, _ = io.Copy(target, r) })
	_, _ = io.Copy(conn, target)
}
