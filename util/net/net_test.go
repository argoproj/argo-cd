package net

import (
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJoinHostPort(t *testing.T) {
	tests := []struct {
		name string
		host string
		port int
		want string
	}{
		{name: "IPv4", host: "127.0.0.1", port: 8084, want: "127.0.0.1:8084"},
		{name: "IPv4 wildcard", host: "0.0.0.0", port: 8084, want: "0.0.0.0:8084"},
		{name: "hostname", host: "localhost", port: 8084, want: "localhost:8084"},
		{name: "empty host", host: "", port: 8084, want: ":8084"},
		{name: "bare IPv6 loopback", host: "::1", port: 8084, want: "[::1]:8084"},
		{name: "bracketed IPv6 loopback", host: "[::1]", port: 8084, want: "[::1]:8084"},
		{name: "bare IPv6 wildcard", host: "::", port: 8084, want: "[::]:8084"},
		{name: "bracketed IPv6 wildcard", host: "[::]", port: 8084, want: "[::]:8084"},
		{name: "bare IPv6 zone", host: "fe80::1%eth0", port: 8084, want: "[fe80::1%eth0]:8084"},
		{name: "bracketed IPv6 zone", host: "[fe80::1%eth0]", port: 8084, want: "[fe80::1%eth0]:8084"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, JoinHostPort(tc.host, tc.port))
		})
	}
}

func TestJoinHostPort_ParseableByNetSplitHostPort(t *testing.T) {
	tests := []struct {
		name     string
		host     string
		wantHost string
	}{
		{name: "IPv4", host: "127.0.0.1", wantHost: "127.0.0.1"},
		{name: "bare IPv6", host: "::1", wantHost: "::1"},
		{name: "bracketed IPv6", host: "[::1]", wantHost: "::1"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			addr := JoinHostPort(tc.host, 8084)
			host, port, err := net.SplitHostPort(addr)
			require.NoError(t, err)
			assert.Equal(t, tc.wantHost, host)
			assert.Equal(t, "8084", port)
		})
	}
}
