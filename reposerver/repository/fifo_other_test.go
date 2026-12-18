//go:build !unix

package repository

import "testing"

// serveFileOnce needs named pipes, which are only available on Unix.
func serveFileOnce(t *testing.T, _ string, _ []byte, _ func()) <-chan struct{} {
	t.Helper()
	t.Skip("named pipes are not supported on this platform")
	return nil
}
