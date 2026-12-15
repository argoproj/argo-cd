package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	return strings.TrimSpace(string(out))
}

// newRemote creates a repository with two commits. v1.0.0 is an annotated tag on the first one.
func newRemote(t *testing.T, dir, format string) (first, head string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	gitOutput(t, dir, "init", "--object-format="+format, "-b", "main", ".")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("a"), 0o644))
	gitOutput(t, dir, "add", ".")
	gitOutput(t, dir, "commit", "-m", "first")
	gitOutput(t, dir, "tag", "-a", "v1.0.0", "-m", "release")
	first = gitOutput(t, dir, "rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.yaml"), []byte("b"), 0o644))
	gitOutput(t, dir, "add", ".")
	gitOutput(t, dir, "commit", "-m", "second")
	return first, gitOutput(t, dir, "rev-parse", "HEAD")
}

func Test_ObjectFormats(t *testing.T) {
	for format, length := range map[string]int{"sha1": 40, "sha256": 64} {
		t.Run(format, func(t *testing.T) {
			remote := t.TempDir()
			first, head := newRemote(t, remote, format)
			require.Len(t, head, length)

			root := filepath.Join(t.TempDir(), "clone")
			client, err := NewClientExt("file://"+remote, root, NopCreds{}, true, false, "", "")
			require.NoError(t, err)

			// Resolving must work without a local clone
			for revision, expected := range map[string]string{
				"": head, "HEAD": head, "main": head, "refs/heads/main": head, "v1.0.0": first, "1.*": first, head: head,
			} {
				sha, err := client.LsRemote(revision)
				require.NoError(t, err, revision)
				assert.Equal(t, expected, sha, revision)
			}
			refs, err := client.LsRefs()
			require.NoError(t, err)
			assert.Equal(t, []string{"main"}, refs.Branches)
			assert.Equal(t, []string{"v1.0.0"}, refs.Tags)

			// Fetch a specific commit first, as the repo server does
			require.NoError(t, client.Init())
			require.NoError(t, client.Fetch(head, 0))
			_, err = client.Checkout(head, false, true)
			require.NoError(t, err)
			sha, err := client.CommitSHA()
			require.NoError(t, err)
			assert.Equal(t, head, sha)
			assert.FileExists(t, filepath.Join(root, "b.yaml"))

			// Init must keep the existing clone
			require.NoError(t, client.Init())
			assert.True(t, client.IsRevisionPresent(head))
			require.NoError(t, client.Fetch("", 0))
			_, err = client.Checkout(first, false, true)
			require.NoError(t, err)
			assert.NoFileExists(t, filepath.Join(root, "b.yaml"))

			files, err := client.ChangedFiles(first, head)
			require.NoError(t, err)
			assert.Equal(t, []string{"b.yaml"}, files)
		})
	}
}

func Test_Fetch_RemoteObjectFormatChanged(t *testing.T) {
	remote := filepath.Join(t.TempDir(), "remote")
	root := filepath.Join(t.TempDir(), "clone")
	for _, format := range []string{"sha256", "sha1", "sha256"} {
		require.NoError(t, os.RemoveAll(remote))
		_, head := newRemote(t, remote, format)
		client, err := NewClientExt("file://"+remote, root, NopCreds{}, true, false, "", "")
		require.NoError(t, err)
		require.NoError(t, client.Init())
		require.NoError(t, client.Fetch(head, 1))
		_, err = client.Checkout(head, false, true)
		require.NoError(t, err)
	}
}

func Test_ReferenceStringsRoundTrip(t *testing.T) {
	// References are stored in the cache as strings
	for _, s := range [][2]string{
		{"refs/heads/main", strings.Repeat("a", 64)},
		{"refs/heads/main", strings.Repeat("b", 40)},
		{"HEAD", "ref: refs/heads/main"},
	} {
		assert.Equal(t, s, NewReferenceFromStrings(s[0], s[1]).Strings())
	}
}

func Test_IsCommitSHA_Lengths(t *testing.T) {
	for length, expected := range map[int]bool{39: false, 40: true, 41: false, 63: false, 64: true, 65: false} {
		assert.Equal(t, expected, IsCommitSHA(strings.Repeat("a", length)), length)
	}
}

func Test_Fetch_InvalidRevisionKeepsClone(t *testing.T) {
	for format, otherLength := range map[string]int{"sha1": 64, "sha256": 40} {
		t.Run(format, func(t *testing.T) {
			remote := t.TempDir()
			_, head := newRemote(t, remote, format)
			client, err := NewClientExt("file://"+remote, filepath.Join(t.TempDir(), "clone"), NopCreds{}, true, false, "", "")
			require.NoError(t, err)
			require.NoError(t, client.Init())
			require.NoError(t, client.Fetch("", 0))
			require.Error(t, client.Fetch(strings.Repeat("a", otherLength), 0))
			assert.True(t, client.IsRevisionPresent(head))
		})
	}
}

func Test_Fetch_SHA256_UnreadableParent(t *testing.T) {
	// The repo server removes the read permission from the directory that contains all clones
	remote := t.TempDir()
	_, head := newRemote(t, remote, "sha256")
	parent := t.TempDir()
	root := filepath.Join(parent, "clone")
	require.NoError(t, os.Mkdir(root, 0o700))
	client, err := NewClientExt("file://"+remote, root, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	require.NoError(t, os.Chmod(parent, 0o300))
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	require.NoError(t, client.Fetch(head, 1))
	assert.True(t, client.IsRevisionPresent(head))
}
