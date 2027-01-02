//go:build unix

package repository

import (
	"errors"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serveFileOnce replaces the file at path with a named pipe, so that whoever reads it next blocks until it is served.
// Once a reader has opened it, whileOpened is called, and then content is written to the reader. The pipe is then
// replaced by a regular file with the same content, for later readers. The returned channel is closed once the file
// has been served.
func serveFileOnce(t *testing.T, path string, content []byte, whileOpened func()) <-chan struct{} {
	t.Helper()
	require.NoError(t, os.Remove(path))
	require.NoError(t, syscall.Mkfifo(path, 0o644))
	served := make(chan struct{})
	go func() {
		defer close(served)
		// Opening the pipe for writing blocks until a reader opens it.
		w, err := os.OpenFile(path, os.O_WRONLY, 0)
		if !assert.NoError(t, err) {
			return
		}
		whileOpened()
		_, err = w.Write(content)
		if err != nil && !errors.Is(err, syscall.EPIPE) {
			assert.NoError(t, err)
		}
		assert.NoError(t, w.Close())
		assert.NoError(t, os.Remove(path))
		assert.NoError(t, os.WriteFile(path, content, 0o644))
	}()
	t.Cleanup(func() {
		select {
		case <-served:
		default:
			// Nothing read the file: open it for reading, so that the writer does not block forever.
			r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
			if err != nil {
				t.Logf("failed to unblock the writer of %s, which stays blocked: %v", path, err)
				return
			}
			<-served
			_ = r.Close()
		}
	})
	return served
}
