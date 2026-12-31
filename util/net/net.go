// Package net provides helpers for formatting network addresses.
package net

import (
	"net"
	"strconv"
	"strings"
)

// JoinHostPort joins host and port into an address suitable for listeners such
// as net.Listen or http.ListenAndServe. A single surrounding pair of brackets
// is removed from host before calling net.JoinHostPort, so both bare ("::1")
// and bracketed ("[::1]") IPv6 literals produce "[::1]:port".
func JoinHostPort(host string, port int) string {
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}
