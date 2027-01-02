package git

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	log "github.com/sirupsen/logrus"
	"golang.org/x/crypto/ssh"

	gogit "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/argoproj/argo-cd/v3/util/workloadidentity"
	"github.com/argoproj/argo-cd/v3/util/workloadidentity/mocks"
)

func runCmd(ctx context.Context, workingDir string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = workingDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func outputCmd(ctx context.Context, workingDir string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = workingDir
	cmd.Stderr = os.Stderr
	return cmd.Output()
}

func TestNewGitRequestContext(t *testing.T) {
	t.Run("zero timeout has no deadline", func(t *testing.T) {
		ctx, cancel := newGitRequestContext(0)
		defer cancel()

		_, hasDeadline := ctx.Deadline()
		assert.False(t, hasDeadline)
		assert.NoError(t, ctx.Err())
	})

	t.Run("positive timeout has a deadline", func(t *testing.T) {
		ctx, cancel := newGitRequestContext(time.Minute)
		defer cancel()

		_, hasDeadline := ctx.Deadline()
		assert.True(t, hasDeadline)
		assert.NoError(t, ctx.Err())
	})
}

func _createEmptyGitRepo(ctx context.Context) (string, error) {
	tempDir, err := os.MkdirTemp("", "")
	if err != nil {
		return tempDir, err
	}

	err = runCmd(ctx, tempDir, "git", "init")
	if err != nil {
		return tempDir, err
	}

	err = runCmd(ctx, tempDir, "git", "commit", "-m", "Initial commit", "--allow-empty")
	return tempDir, err
}

// fakeGitRefCache is an in-memory stand-in for the reposerver git ref cache. It
// lets a test steer which branch of getRefs runs and records how the cache was
// used. Its GetOrLockGitReferences mirrors the real contract (see
// reposerver/cache/cache.go): on a cache hit it fills references and returns an
// empty lock id; when the caller wins the lock it echoes the caller's lockId
// back; on error it returns the error.
type fakeGitRefCache struct {
	mu sync.Mutex

	// Behavior knobs for GetOrLockGitReferences.
	cachedRefs []*plumbing.Reference // non-nil => simulate a cache hit
	refsByKey  map[string][]*plumbing.Reference
	getLockErr error // non-nil => return this error (get/lock failure)
	// When cachedRefs is nil and getLockErr is nil, the caller becomes the lock
	// owner (its lockId is echoed back) and is expected to populate the cache.

	// Behavior knob for SetGitReferences.
	setErr error

	// Call recording.
	getOrLockCalls int
	setCalls       int
	setKeys        []string
	setRefs        []*plumbing.Reference
	unlockCalls    int
	unlockKeys     []string
}

func (f *fakeGitRefCache) GetGitReferences(repo string, references *[]*plumbing.Reference) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getLockErr != nil {
		return "", f.getLockErr
	}
	if f.refsByKey != nil {
		if refs, ok := f.refsByKey[repo]; ok {
			*references = refs
		}
		return "", nil
	}
	if f.cachedRefs != nil {
		*references = f.cachedRefs
	}
	return "", nil
}

func (f *fakeGitRefCache) GetOrLockGitReferences(repo string, lockId string, references *[]*plumbing.Reference) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getOrLockCalls++
	if f.getLockErr != nil {
		// Foreign (empty) lock id + error => getRefs takes its error path.
		return "", f.getLockErr
	}
	if f.cachedRefs != nil {
		// Cache hit: fill the caller's slice and return an empty lock id so the
		// caller is not the lock owner and returns the cached value directly.
		*references = f.cachedRefs
		return "", nil
	}
	if f.refsByKey != nil {
		if refs, ok := f.refsByKey[repo]; ok {
			*references = refs
			return "", nil
		}
	}
	// No cached data and no error => caller wins the lock (owns population).
	return lockId, nil
}

func (f *fakeGitRefCache) SetGitReferences(repo string, references []*plumbing.Reference) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setCalls++
	f.setKeys = append(f.setKeys, repo)
	f.setRefs = references
	if f.refsByKey != nil {
		f.refsByKey[repo] = references
	}
	return f.setErr
}

func (f *fakeGitRefCache) UnlockGitReferences(repo string, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unlockCalls++
	f.unlockKeys = append(f.unlockKeys, repo)
	return nil
}

type coalescingGitRefCache struct {
	mu sync.Mutex

	cond      *sync.Cond
	refsByKey map[string][]*plumbing.Reference
	lockByKey map[string]string
	setCalls  int
}

func newCoalescingGitRefCache() *coalescingGitRefCache {
	cache := &coalescingGitRefCache{
		refsByKey: map[string][]*plumbing.Reference{},
		lockByKey: map[string]string{},
	}
	cache.cond = sync.NewCond(&cache.mu)
	return cache
}

func (c *coalescingGitRefCache) GetOrLockGitReferences(repo string, lockID string, references *[]*plumbing.Reference) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for {
		if refs, ok := c.refsByKey[repo]; ok {
			*references = refs
			return "", nil
		}
		owner := c.lockByKey[repo]
		if owner == "" {
			c.lockByKey[repo] = lockID
			return lockID, nil
		}
		if owner == lockID {
			return lockID, nil
		}
		c.cond.Wait()
	}
}

func (c *coalescingGitRefCache) GetGitReferences(repo string, references *[]*plumbing.Reference) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if refs, ok := c.refsByKey[repo]; ok {
		*references = refs
		return "", nil
	}
	return c.lockByKey[repo], nil
}

func (c *coalescingGitRefCache) SetGitReferences(repo string, references []*plumbing.Reference) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.refsByKey[repo] = references
	delete(c.lockByKey, repo)
	c.setCalls++
	c.cond.Broadcast()
	return nil
}

func (c *coalescingGitRefCache) UnlockGitReferences(repo string, lockID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.lockByKey[repo] == lockID {
		delete(c.lockByKey, repo)
		c.cond.Broadcast()
	}
	return nil
}

// newSpiedClient builds a nativeGitClient wired to the given cache and counts
// how many times the remote-listing path (OnLsRemote) is entered, which is the
// step immediately before the actual network fetch in getRefs. A count of zero
// therefore proves the cache short-circuited before any remote call.
func newSpiedClient(t *testing.T, repoURL string, cache gitRefCache, loadRefFromCache bool) (*nativeGitClient, *int) {
	t.Helper()
	lsRemoteCalls := 0
	return &nativeGitClient{
		OnLsRemote: func(string) func() {
			lsRemoteCalls++
			return func() {}
		},
		repoURL:          repoURL,
		creds:            NopCreds{},
		gitRefCache:      cache,
		loadRefFromCache: loadRefFromCache,
	}, &lsRemoteCalls
}

func Test_nativeGitClient_getRefs(t *testing.T) {
	// A synthetic ref set used by the pure-cache paths, which never touch a real
	// repository.
	cachedRefs := []*plumbing.Reference{
		plumbing.NewHashReference("refs/heads/master", plumbing.NewHash("abcdef0123456789abcdef0123456789abcdef01")),
	}

	t.Run("cache hit returns cached refs without any remote call", func(t *testing.T) {
		cache := &fakeGitRefCache{cachedRefs: cachedRefs}
		// A deliberately unreachable URL: if getRefs fell through to a fetch it
		// would fail, so a clean return proves the cache short-circuited.
		client, lsRemoteCalls := newSpiedClient(t, "file:///does-not-exist", cache, true)

		refs, err := client.getRefs()

		require.NoError(t, err)
		assert.Equal(t, cachedRefs, refs)
		assert.Equal(t, 0, *lsRemoteCalls, "must not hit the remote on a cache hit")
		assert.Equal(t, 0, cache.setCalls, "must not re-populate the cache on a hit")
		assert.Equal(t, 0, cache.unlockCalls, "must not unlock when not the lock owner")
	})

	t.Run("get/lock error is propagated without a remote call", func(t *testing.T) {
		wantErr := errors.New("cache exploded")
		cache := &fakeGitRefCache{getLockErr: wantErr}
		client, lsRemoteCalls := newSpiedClient(t, "file:///does-not-exist", cache, true)

		refs, err := client.getRefs()

		require.ErrorIs(t, err, wantErr)
		assert.Nil(t, refs)
		assert.Equal(t, 0, *lsRemoteCalls, "must not hit the remote when the cache errors")
		assert.Equal(t, 0, cache.setCalls)
	})

	t.Run("lock owner fetches, populates cache, and does not unlock", func(t *testing.T) {
		tempDir, err := _createEmptyGitRepo(t.Context())
		require.NoError(t, err)
		cache := &fakeGitRefCache{} // no cached data, no error => caller owns the lock
		client, lsRemoteCalls := newSpiedClient(t, "file://"+tempDir, cache, true)

		refs, err := client.getRefs()

		require.NoError(t, err)
		assert.NotEmpty(t, refs, "a real repo must advertise at least one ref")
		assert.Equal(t, 1, *lsRemoteCalls, "lock owner must perform the remote listing")
		assert.Equal(t, 1, cache.setCalls, "lock owner must store the fetched refs")
		assert.Equal(t, refs, cache.setRefs, "the stored refs must match what was returned")
		// SetGitReferences overwrites the lock with real data, so the deferred
		// unlock must be skipped (needsUnlock=false).
		assert.Equal(t, 0, cache.unlockCalls, "must not unlock after a successful store")
	})

	t.Run("failed cache store still returns refs and releases the lock", func(t *testing.T) {
		tempDir, err := _createEmptyGitRepo(t.Context())
		require.NoError(t, err)
		cache := &fakeGitRefCache{setErr: errors.New("redis down")}
		client, lsRemoteCalls := newSpiedClient(t, "file://"+tempDir, cache, true)

		refs, err := client.getRefs()

		// A store failure is logged, not surfaced: the caller still gets the refs.
		require.NoError(t, err)
		assert.NotEmpty(t, refs)
		assert.Equal(t, 1, *lsRemoteCalls)
		assert.Equal(t, 1, cache.setCalls)
		// Store failed => needsUnlock stayed true => the deferred unlock must fire
		// so the lock is not left stranded.
		assert.Equal(t, 1, cache.unlockCalls, "must release the lock when the store fails")
	})

	t.Run("loadRefFromCache=false skips the lock but still stores fetched refs", func(t *testing.T) {
		tempDir, err := _createEmptyGitRepo(t.Context())
		require.NoError(t, err)
		cache := &fakeGitRefCache{}
		client, lsRemoteCalls := newSpiedClient(t, "file://"+tempDir, cache, false)

		refs, err := client.getRefs()

		require.NoError(t, err)
		assert.NotEmpty(t, refs)
		assert.Equal(t, 1, *lsRemoteCalls)
		// The get/lock block is guarded by loadRefFromCache and is skipped...
		assert.Equal(t, 0, cache.getOrLockCalls, "must not read or lock the cache when loadRefFromCache is false")
		// ...but the store block is guarded only by gitRefCache != nil, so it runs.
		assert.Equal(t, 1, cache.setCalls, "results are still written back to the cache")
		assert.Equal(t, 0, cache.unlockCalls)
	})

	t.Run("no cache configured fetches directly", func(t *testing.T) {
		tempDir, err := _createEmptyGitRepo(t.Context())
		require.NoError(t, err)
		client, lsRemoteCalls := newSpiedClient(t, "file://"+tempDir, nil, false)

		refs, err := client.getRefs()

		require.NoError(t, err)
		assert.NotEmpty(t, refs)
		assert.Equal(t, 1, *lsRemoteCalls)
	})
}

func Test_nativeGitClient_cleanupOrphanedTempPackfiles(t *testing.T) {
	root := t.TempDir()
	packDir := filepath.Join(root, ".git", "objects", "pack")
	require.NoError(t, os.MkdirAll(packDir, 0o755))
	// gitCleanupGracePeriod defaults to 2 * 90s = 3m, so an hour-old file is
	// safely stale and a just-written one is safely fresh.
	old := time.Now().Add(-time.Hour)

	// Stale temp files git's index-pack can strand when a fetch is killed before
	// it finalizes the pack. All must be removed once past the grace window.
	stale := []string{"tmp_pack_deadbeef", "tmp_idx_deadbeef", "tmp_rev_deadbeef", "tmp_mtimes_deadbeef"}
	for _, name := range stale {
		p := filepath.Join(packDir, name)
		require.NoError(t, os.WriteFile(p, []byte("partial data"), 0o644))
		require.NoError(t, os.Chtimes(p, old, old))
	}

	// A temp file still within the grace window may belong to a concurrent fetch
	// (for example another replica) and must be preserved.
	fresh := filepath.Join(packDir, "tmp_pack_inflight")
	require.NoError(t, os.WriteFile(fresh, []byte("in-progress"), 0o644))

	// Finalized pack files (even when old) and a push-path quarantine directory
	// must be kept.
	keep := []string{
		"pack-0123456789abcdef0123456789abcdef01234567.pack",
		"pack-0123456789abcdef0123456789abcdef01234567.idx",
		"pack-0123456789abcdef0123456789abcdef01234567.rev",
	}
	for _, name := range keep {
		p := filepath.Join(packDir, name)
		require.NoError(t, os.WriteFile(p, []byte("real data"), 0o644))
		require.NoError(t, os.Chtimes(p, old, old))
	}
	quarantine := filepath.Join(packDir, "tmp_objdir-incoming")
	require.NoError(t, os.MkdirAll(quarantine, 0o755))
	require.NoError(t, os.Chtimes(quarantine, old, old))

	client := &nativeGitClient{root: root, repoURL: "https://example.com/repo.git"}
	client.cleanupOrphanedTempPackfiles()

	for _, name := range stale {
		assert.NoFileExists(t, filepath.Join(packDir, name), "stale temp file %s should be removed", name)
	}
	assert.FileExists(t, fresh, "temp file within the grace window must be preserved")
	for _, name := range keep {
		assert.FileExists(t, filepath.Join(packDir, name), "finalized file %s must be preserved", name)
	}
	assert.DirExists(t, quarantine, "push-path quarantine directory must not be touched")
}

func Test_nativeGitClient_cleanupOrphanedTempPackfiles_noPackDir(t *testing.T) {
	// A repository whose pack directory does not exist yet must not panic or error.
	client := &nativeGitClient{root: t.TempDir(), repoURL: "https://example.com/repo.git"}
	assert.NotPanics(t, client.cleanupOrphanedTempPackfiles)
}

func Test_nativeGitClient_Fetch_cleansOrphanedTempPacksOnError(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()

	require.NoError(t, runCmd(ctx, root, "git", "init"))
	// Point origin at a non-existent path so the fetch fails deterministically.
	badRemote := filepath.Join(root, "does-not-exist")
	require.NoError(t, runCmd(ctx, root, "git", "remote", "add", "origin", "file://"+badRemote))

	// A real index-pack killed mid-stream cannot be reproduced deterministically
	// in a unit test, so stand in for the stranded files with synthetic temp
	// pack/index files, aged past the grace window, and assert the failed fetch
	// removes them.
	packDir := filepath.Join(root, ".git", "objects", "pack")
	require.NoError(t, os.MkdirAll(packDir, 0o755))
	old := time.Now().Add(-time.Hour)
	orphanPack := filepath.Join(packDir, "tmp_pack_orphan")
	orphanIdx := filepath.Join(packDir, "tmp_idx_orphan")
	for _, p := range []string{orphanPack, orphanIdx} {
		require.NoError(t, os.WriteFile(p, []byte("partial data"), 0o644))
		require.NoError(t, os.Chtimes(p, old, old))
	}

	client := &nativeGitClient{root: root, repoURL: "file://" + badRemote, creds: NopCreds{}}

	err := client.Fetch(ctx, "", 0, false)
	require.Error(t, err, "fetch against a missing remote must fail")
	assert.NoFileExists(t, orphanPack, "orphaned temp pack should be cleaned up after a failed fetch")
	assert.NoFileExists(t, orphanIdx, "orphaned temp index should be cleaned up after a failed fetch")
}

func Test_nativeGitClient_Fetch(t *testing.T) {
	tempDir, err := _createEmptyGitRepo(t.Context())
	require.NoError(t, err)

	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	err = client.Fetch(t.Context(), "", 0, false)
	require.NoError(t, err)
}

func Test_nativeGitClient_Fetch_Prune(t *testing.T) {
	ctx := t.Context()
	tempDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	err = runCmd(ctx, tempDir, "git", "branch", "test/foo")
	require.NoError(t, err)

	err = client.Fetch(t.Context(), "", 0, false)
	require.NoError(t, err)

	err = runCmd(ctx, tempDir, "git", "branch", "-d", "test/foo")
	require.NoError(t, err)
	err = runCmd(ctx, tempDir, "git", "branch", "test/foo/bar")
	require.NoError(t, err)

	err = client.Fetch(t.Context(), "", 0, false)
	require.NoError(t, err)
}

func Test_IsAnnotatedTag(t *testing.T) {
	tempDir := t.TempDir()
	ctx := t.Context()
	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	p := path.Join(client.Root(), "README")
	f, err := os.Create(p)
	require.NoError(t, err)
	_, err = f.WriteString("Hello.")
	require.NoError(t, err)
	err = f.Close()
	require.NoError(t, err)

	err = runCmd(ctx, client.Root(), "git", "add", "README")
	require.NoError(t, err)

	err = runCmd(ctx, client.Root(), "git", "commit", "-m", "Initial commit", "-a")
	require.NoError(t, err)

	err = runCmd(ctx, client.Root(), "git", "tag", "annot-tag", "-a", "-m", "Create annotated tag")
	require.NoError(t, err)

	err = runCmd(ctx, client.Root(), "git", "tag", "light-tag")
	require.NoError(t, err)

	atag := client.IsAnnotatedTag(t.Context(), "HEAD")
	assert.False(t, atag)

	atag = client.IsAnnotatedTag(t.Context(), "master")
	assert.False(t, atag)

	atag = client.IsAnnotatedTag(t.Context(), "blorp")
	assert.False(t, atag)

	sha, err := client.CommitSHA(t.Context())
	require.NoError(t, err)
	atag = client.IsAnnotatedTag(t.Context(), sha)
	assert.False(t, atag)

	atag = client.IsAnnotatedTag(t.Context(), "annot-tag")
	assert.True(t, atag)

	atag = client.IsAnnotatedTag(t.Context(), "light-tag")
	assert.False(t, atag)
}

// A git command stopped by ARGOCD_EXEC_TIMEOUT must not leave index.lock
// behind. util/exec reads the timeout at startup, so the test re-runs itself in
// a child process.
func Test_nativeGitClient_Checkout_timeoutDoesNotLeaveIndexLock(t *testing.T) {
	if os.Getenv("ARGOCD_TEST_CHECKOUT_TIMEOUT_CHILD") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^Test_nativeGitClient_Checkout_timeoutDoesNotLeaveIndexLock$", "-test.count=1")
		cmd.Env = append(os.Environ(),
			"ARGOCD_TEST_CHECKOUT_TIMEOUT_CHILD=1",
			"ARGOCD_EXEC_TIMEOUT=2s",
			"ARGOCD_EXEC_FATAL_TIMEOUT=5s",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return
	}

	client, err := NewClientExt("file://"+t.TempDir(), t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	root := client.Root()
	indexLock := filepath.Join(root, ".git", "index.lock")

	require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), []byte("first"), 0o644))
	require.NoError(t, runCmd(t.Context(), root, "git", "add", "file.txt"))
	require.NoError(t, runCmd(t.Context(), root, "git", "commit", "-m", "first"))
	firstSHA, err := outputCmd(t.Context(), root, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "file.txt"), []byte("second"), 0o644))
	require.NoError(t, runCmd(t.Context(), root, "git", "commit", "-am", "second"))

	// A smudge filter that hangs, so checkout blocks while holding index.lock. The
	// marker tells the test that git has reached the filter and holds the lock.
	marker := filepath.Join(t.TempDir(), "smudge-started")
	require.NoError(t, os.MkdirAll(filepath.Join(root, ".git", "info"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "info", "attributes"), []byte("* filter=slow\n"), 0o644))
	require.NoError(t, runCmd(t.Context(), root, "git", "config", "filter.slow.smudge", fmt.Sprintf("exec 2>/dev/null; touch '%s'; sleep 30; cat", marker)))

	checkoutErr := make(chan error, 1)
	go func() {
		_, err := client.Checkout(t.Context(), strings.TrimSpace(string(firstSHA)), false, false)
		checkoutErr <- err
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "checkout never reached the smudge filter")
	require.FileExists(t, indexLock)

	select {
	case err := <-checkoutErr:
		require.ErrorContains(t, err, "timeout after")
	case <-time.After(15 * time.Second):
		t.Fatal("checkout was not stopped by the exec timeout")
	}
	require.NoFileExists(t, indexLock, "timed out git left a stale index.lock behind")
}

// newSlowFetchRemote returns a file:// remote with one commit, whose upload-pack
// touches a marker file and then waits delay before serving the fetch.
func newSlowFetchRemote(t *testing.T, delay time.Duration) (client Client, revision string, marker string) {
	t.Helper()
	ctx := t.Context()
	remote, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	out, err := outputCmd(ctx, remote, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	revision = strings.TrimSpace(string(out))

	marker = filepath.Join(t.TempDir(), "fetch-started")
	uploadPack := filepath.Join(t.TempDir(), "slow-upload-pack.sh")
	script := fmt.Sprintf("#!/bin/sh\ntouch '%s'\nsleep %g\nexec git-upload-pack \"$@\"\n", marker, delay.Seconds())
	require.NoError(t, os.WriteFile(uploadPack, []byte(script), 0o755))

	client, err = NewClientExt("file://"+remote, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	require.NoError(t, runCmd(ctx, client.Root(), "git", "config", "remote.origin.uploadpack", uploadPack))
	return client, revision, marker
}

func Test_nativeGitClient_Fetch_completesAfterCancellation(t *testing.T) {
	client, revision, marker := newSlowFetchRemote(t, time.Second)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fetchErr := make(chan error, 1)
	go func() {
		fetchErr <- client.Fetch(ctx, "", 0, false)
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "fetch never reached the remote")

	cancel()

	select {
	case err := <-fetchErr:
		require.NoError(t, err, "a started fetch must not be cancelled with its caller")
	case <-time.After(30 * time.Second):
		t.Fatal("fetch did not finish")
	}
	assert.True(t, client.IsRevisionPresent(t.Context(), revision), "fetched revision should be in the local clone")
}

// ARGOCD_EXEC_TIMEOUT still stops a detached fetch. util/exec reads it at
// startup, so the test re-runs itself in a child process.
func Test_nativeGitClient_Fetch_cancelledFetchIsBoundedByExecTimeout(t *testing.T) {
	if os.Getenv("ARGOCD_TEST_BOUNDED_FETCH_CHILD") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^Test_nativeGitClient_Fetch_cancelledFetchIsBoundedByExecTimeout$", "-test.count=1")
		cmd.Env = append(os.Environ(),
			"ARGOCD_TEST_BOUNDED_FETCH_CHILD=1",
			"ARGOCD_EXEC_TIMEOUT=500ms",
			"ARGOCD_EXEC_FATAL_TIMEOUT=500ms",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return
	}

	client, _, marker := newSlowFetchRemote(t, 30*time.Second)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fetchErr := make(chan error, 1)
	go func() {
		fetchErr <- client.Fetch(ctx, "", 0, false)
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "fetch never reached the remote")
	cancel()

	select {
	case err := <-fetchErr:
		require.ErrorContains(t, err, "timeout after")
	case <-time.After(10 * time.Second):
		t.Fatal("detached fetch was not stopped by the exec timeout")
	}
}

// ls-remote keeps its own ARGOCD_GIT_REQUEST_TIMEOUT deadline even though git
// commands ignore the caller's cancellation. Mutates gitClientTimeout, so it
// must not run in parallel.
func Test_nativeGitClient_runLsRemote_honoursGitRequestTimeout(t *testing.T) {
	remote, err := _createEmptyGitRepo(t.Context())
	require.NoError(t, err)
	uploadPack := filepath.Join(t.TempDir(), "hanging-upload-pack.sh")
	require.NoError(t, os.WriteFile(uploadPack, []byte("#!/bin/sh\nexec 2>/dev/null\nsleep 30\n"), 0o755))

	client, err := NewClientExt("file://"+remote, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	orig := gitClientTimeout
	gitClientTimeout = time.Second
	t.Cleanup(func() { gitClientTimeout = orig })

	start := time.Now()
	_, err = client.(*nativeGitClient).runLsRemote("ls-remote", "--upload-pack="+uploadPack, "--heads", "--", "file://"+remote)
	require.ErrorContains(t, err, "git ls-remote timed out after 1s")
	assert.Less(t, time.Since(start), 15*time.Second, "ls-remote ran past ARGOCD_GIT_REQUEST_TIMEOUT")
}

// Git commands ignore the caller's cancellation, so a request that was
// cancelled while it waited for the repository lock still completes its git
// work.
func Test_nativeGitClient_cancelledContextIsIgnoredByWrites(t *testing.T) {
	client, revision, _ := newSlowFetchRemote(t, 0)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.NoError(t, client.Fetch(ctx, "", 0, false))
	_, err := client.Checkout(ctx, revision, false, true)
	require.NoError(t, err)

	sha, err := client.CommitSHA(t.Context())
	require.NoError(t, err)
	assert.Equal(t, revision, sha)

	// Read-only commands leave nothing behind when killed, so they still honour cancellation.
	_, err = client.CommitSHA(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func Test_gitCancelGracePeriod(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv("ARGOCD_EXEC_FATAL_TIMEOUT", "")
		assert.Equal(t, 10*time.Second, gitCancelGracePeriod())
	})
	t.Run("respects ARGOCD_EXEC_FATAL_TIMEOUT", func(t *testing.T) {
		t.Setenv("ARGOCD_EXEC_FATAL_TIMEOUT", "500ms")
		assert.Equal(t, 500*time.Millisecond, gitCancelGracePeriod())
	})
	t.Run("rejects a zero grace period, falling back to the default", func(t *testing.T) {
		t.Setenv("ARGOCD_EXEC_FATAL_TIMEOUT", "0s")
		assert.Equal(t, 10*time.Second, gitCancelGracePeriod())
	})
}

func Test_nativeGitClient_runCmdOutput_killsProcessIgnoringSIGTERMAfterGracePeriod(t *testing.T) {
	t.Setenv("ARGOCD_EXEC_FATAL_TIMEOUT", "500ms")

	client := &nativeGitClient{root: t.TempDir(), repoURL: "https://example.com/repo.git"}
	marker := filepath.Join(t.TempDir(), "started")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmdErr := make(chan error, 1)
	go func() {
		cmd := exec.CommandContext(ctx, "sh", "-c", fmt.Sprintf("trap '' TERM; touch '%s'; exec sleep 30", marker))
		_, err := client.runCmdOutput(cmd, runOpts{})
		cmdErr <- err
	}()

	require.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond, "command never started")

	cancel()

	select {
	case err := <-cmdErr:
		require.Error(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("command ignoring SIGTERM was not killed after the grace period")
	}
}

func Test_resolveTagReference(t *testing.T) {
	// Setup
	commitHash := plumbing.NewHash("0123456789abcdef0123456789abcdef01234567")
	tagRef := plumbing.NewReferenceFromStrings("refs/tags/v1.0.0", "sometaghash")

	// Test single function
	resolvedRef := plumbing.NewHashReference(tagRef.Name(), commitHash)

	// Verify
	assert.Equal(t, commitHash, resolvedRef.Hash())
	assert.Equal(t, tagRef.Name(), resolvedRef.Name())
}

func Test_ChangedFiles(t *testing.T) {
	tempDir := t.TempDir()
	ctx := t.Context()

	client, err := NewClientExt("file://"+tempDir, tempDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	err = runCmd(ctx, client.Root(), "git", "commit", "-m", "Initial commit", "--allow-empty")
	require.NoError(t, err)

	// Create a tag to have a second ref
	err = runCmd(ctx, client.Root(), "git", "tag", "some-tag")
	require.NoError(t, err)

	p := path.Join(client.Root(), "README")
	f, err := os.Create(p)
	require.NoError(t, err)
	_, err = f.WriteString("Hello.")
	require.NoError(t, err)
	err = f.Close()
	require.NoError(t, err)

	err = runCmd(ctx, client.Root(), "git", "add", "README")
	require.NoError(t, err)

	err = runCmd(ctx, client.Root(), "git", "commit", "-m", "Changes", "-a")
	require.NoError(t, err)

	previousSHA, err := client.LsRemote("some-tag")
	require.NoError(t, err)

	commitSHA, err := client.LsRemote("HEAD")
	require.NoError(t, err)

	// Invalid commits, error
	_, err = client.ChangedFiles(t.Context(), "0000000000000000000000000000000000000000", "1111111111111111111111111111111111111111")
	require.Error(t, err)

	// Not SHAs, error
	_, err = client.ChangedFiles(t.Context(), previousSHA, "HEAD")
	require.Error(t, err)

	// Same commit, no changes
	changedFiles, err := client.ChangedFiles(t.Context(), commitSHA, commitSHA)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{}, changedFiles)

	// Different ref, with changes
	changedFiles, err = client.ChangedFiles(t.Context(), previousSHA, commitSHA)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"README"}, changedFiles)
}

func Test_FindCommitWithTrailer(t *testing.T) {
	tempDir := t.TempDir()
	ctx := t.Context()

	client, err := NewClientExt("file://"+tempDir, tempDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())

	commit := func(messages ...string) string {
		t.Helper()
		args := []string{"commit", "--allow-empty"}
		for _, message := range messages {
			args = append(args, "-m", message)
		}
		require.NoError(t, runCmd(ctx, client.Root(), "git", args...))
		sha, err := client.CommitSHA(ctx)
		require.NoError(t, err)
		return sha
	}

	rolledBack := commit("bad change")
	unrelated := commit("chore: unrelated change")
	mentioned := commit("docs: explain the trailer", "Argocd-Resume: k7Qm2xVd9RtLp4Zc is only mentioned here\n\nand this paragraph ends the message")
	otherCode := commit("fix: another application", "Argocd-Resume: aaaaaaaaaaaaaaaa")
	fix := commit("fix: the problem", "Signed-off-by: Someone <someone@example.com>\nargocd-resume: k7Qm2xVd9RtLp4Zc")
	head := commit("chore: later change")

	t.Run("finds the commit carrying the trailer", func(t *testing.T) {
		sha, err := client.FindCommitWithTrailer(ctx, rolledBack, head, "Argocd-Resume", "k7Qm2xVd9RtLp4Zc")
		require.NoError(t, err)
		assert.Equal(t, fix, sha)
	})
	t.Run("the range includes its upper end", func(t *testing.T) {
		sha, err := client.FindCommitWithTrailer(ctx, rolledBack, fix, "Argocd-Resume", "k7Qm2xVd9RtLp4Zc")
		require.NoError(t, err)
		assert.Equal(t, fix, sha)
	})
	t.Run("the range excludes its lower end", func(t *testing.T) {
		sha, err := client.FindCommitWithTrailer(ctx, fix, head, "Argocd-Resume", "k7Qm2xVd9RtLp4Zc")
		require.NoError(t, err)
		assert.Empty(t, sha)
	})
	t.Run("ignores other values and mentions outside the trailer block", func(t *testing.T) {
		sha, err := client.FindCommitWithTrailer(ctx, rolledBack, otherCode, "Argocd-Resume", "k7Qm2xVd9RtLp4Zc")
		require.NoError(t, err)
		assert.Empty(t, sha, "neither %s, %s nor %s carries the trailer", unrelated, mentioned, otherCode)
	})
	t.Run("the value must match exactly", func(t *testing.T) {
		sha, err := client.FindCommitWithTrailer(ctx, rolledBack, head, "Argocd-Resume", "k7Qm2xVd9RtLp4Z")
		require.NoError(t, err)
		assert.Empty(t, sha)
	})
	t.Run("same revision is an empty range", func(t *testing.T) {
		sha, err := client.FindCommitWithTrailer(ctx, fix, fix, "Argocd-Resume", "k7Qm2xVd9RtLp4Zc")
		require.NoError(t, err)
		assert.Empty(t, sha)
	})
	t.Run("rejects revisions that are not SHAs", func(t *testing.T) {
		_, err := client.FindCommitWithTrailer(ctx, rolledBack, "HEAD", "Argocd-Resume", "k7Qm2xVd9RtLp4Zc")
		require.Error(t, err)
	})
	t.Run("rejects a key that would change the log format", func(t *testing.T) {
		_, err := client.FindCommitWithTrailer(ctx, rolledBack, head, "Argocd-Resume)%H", "k7Qm2xVd9RtLp4Zc")
		require.Error(t, err)
	})
	t.Run("rejects an empty value", func(t *testing.T) {
		_, err := client.FindCommitWithTrailer(ctx, rolledBack, head, "Argocd-Resume", "")
		require.Error(t, err)
	})
	t.Run("fails on a revision the repository does not have", func(t *testing.T) {
		_, err := client.FindCommitWithTrailer(ctx, "0000000000000000000000000000000000000000", head, "Argocd-Resume", "k7Qm2xVd9RtLp4Zc")
		require.Error(t, err)
	})
}

// Rename detection reads blobs; on a partial clone that lazily fetches from the
// promisor remote, which fails when it is unreachable (or needs credentials).
func Test_ChangedFiles_PartialCloneRenameNoLazyFetch(t *testing.T) {
	ctx := t.Context()
	srcDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	content := strings.Repeat("line\n", 20)
	require.NoError(t, os.WriteFile(path.Join(srcDir, "old.yaml"), []byte(content), 0o644))
	require.NoError(t, runCmd(ctx, srcDir, "git", "add", "."))
	require.NoError(t, runCmd(ctx, srcDir, "git", "commit", "-m", "add"))
	out, err := outputCmd(ctx, srcDir, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	before := strings.TrimSpace(string(out))

	// Inexact rename: an exact one is detected by OID without reading blobs.
	require.NoError(t, runCmd(ctx, srcDir, "git", "mv", "old.yaml", "new.yaml"))
	require.NoError(t, os.WriteFile(path.Join(srcDir, "new.yaml"), []byte(content+"extra\n"), 0o644))
	require.NoError(t, runCmd(ctx, srcDir, "git", "commit", "-am", "rename"))
	out, err = outputCmd(ctx, srcDir, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	after := strings.TrimSpace(string(out))

	client, err := NewClientExt("file://"+srcDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(client.Root()) })
	require.NoError(t, client.Init())
	require.NoError(t, client.Fetch(ctx, after, 0, false))
	simulatePartialClone(ctx, t, client.Root(), after)
	require.NoError(t, runCmd(ctx, client.Root(), "git", "remote", "set-url", "origin", "file://"+path.Join(t.TempDir(), "gone")))

	changedFiles, err := client.ChangedFiles(ctx, before, after)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"old.yaml", "new.yaml"}, changedFiles)
}

// Test_LsRemoteHeadBranch verifies that a remote branch literally named "HEAD" does not shadow the
// symbolic HEAD reference. Git clients follow the symbolic ref, and Argo CD must resolve "HEAD" the
// same way. See https://github.com/argoproj/argo-cd/issues/16433
func Test_LsRemoteHeadBranch(t *testing.T) {
	tempDir := t.TempDir()
	ctx := t.Context()

	client, err := NewClientExt("file://"+tempDir, tempDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	err = runCmd(ctx, client.Root(), "git", "commit", "-m", "First commit", "--allow-empty")
	require.NoError(t, err)

	firstSHA, err := client.LsRemote("HEAD")
	require.NoError(t, err)

	err = runCmd(ctx, client.Root(), "git", "commit", "-m", "Second commit", "--allow-empty")
	require.NoError(t, err)

	tipSHA, err := client.LsRemote("HEAD")
	require.NoError(t, err)
	require.NotEqual(t, firstSHA, tipSHA)

	// Create a branch literally named "HEAD" pointing at the older commit. `git branch` rejects the
	// name, but it can still be created - and pushed - through a fully qualified ref.
	err = runCmd(ctx, client.Root(), "git", "update-ref", "refs/heads/HEAD", firstSHA)
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		ref      string
		expected string
	}{{
		name:     "HEAD follows the symbolic ref",
		ref:      "HEAD",
		expected: tipSHA,
	}, {
		name:     "empty revision follows the symbolic ref",
		ref:      "",
		expected: tipSHA,
	}, {
		name:     "fully qualified ref still resolves the branch named HEAD",
		ref:      "refs/heads/HEAD",
		expected: firstSHA,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			commitSHA, err := client.LsRemote(tc.ref)
			require.NoError(t, err)
			assert.True(t, IsCommitSHA(commitSHA))
			assert.Equal(t, tc.expected, commitSHA)
		})
	}
}

func Test_SemverTags(t *testing.T) {
	tempDir := t.TempDir()
	ctx := t.Context()

	client, err := NewClientExt("file://"+tempDir, tempDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	mapTagRefs := map[string]string{}
	for _, tag := range []string{
		"v1.0.0-rc1",
		"v1.0.0-rc2",
		"v1.0.0",
		"v1.0",
		"v1.0.1",
		"v1.1.0",
		"2024-apple",
		"2024-banana",
	} {
		err = runCmd(ctx, client.Root(), "git", "commit", "-m", tag+" commit", "--allow-empty")
		require.NoError(t, err)

		// Create an rc semver tag
		err = runCmd(ctx, client.Root(), "git", "tag", tag)
		require.NoError(t, err)

		sha, err := client.LsRemote("HEAD")
		require.NoError(t, err)

		mapTagRefs[tag] = sha
	}

	for _, tc := range []struct {
		name     string
		ref      string
		expected string
		error    bool
	}{{
		name:     "pinned rc version",
		ref:      "v1.0.0-rc1",
		expected: mapTagRefs["v1.0.0-rc1"],
	}, {
		name:     "lt rc constraint",
		ref:      "< v1.0.0-rc3",
		expected: mapTagRefs["v1.0.0-rc2"],
	}, {
		name:     "pinned major version",
		ref:      "v1.0.0",
		expected: mapTagRefs["v1.0.0"],
	}, {
		name:     "pinned patch version",
		ref:      "v1.0.1",
		expected: mapTagRefs["v1.0.1"],
	}, {
		name:     "pinned minor version",
		ref:      "v1.1.0",
		expected: mapTagRefs["v1.1.0"],
	}, {
		name:     "patch wildcard constraint",
		ref:      "v1.0.*",
		expected: mapTagRefs["v1.0.1"],
	}, {
		name:     "patch tilde constraint",
		ref:      "~v1.0.0",
		expected: mapTagRefs["v1.0.1"],
	}, {
		name:     "minor wildcard constraint",
		ref:      "v1.*",
		expected: mapTagRefs["v1.1.0"],
	}, {
		// The semver library allows for using both * and x as the wildcard modifier.
		name:     "alternative minor wildcard constraint",
		ref:      "v1.x",
		expected: mapTagRefs["v1.1.0"],
	}, {
		name:     "minor gte constraint",
		ref:      ">= v1.0.0",
		expected: mapTagRefs["v1.1.0"],
	}, {
		name:     "multiple constraints",
		ref:      "> v1.0.0 < v1.1.0",
		expected: mapTagRefs["v1.0.1"],
	}, {
		// We treat non-specific semver versions as regular tags, rather than constraints.
		name:     "non-specific version",
		ref:      "v1.0",
		expected: mapTagRefs["v1.0"],
	}, {
		// Which means a missing tag will raise an error.
		name:  "missing non-specific version",
		ref:   "v1.1",
		error: true,
	}, {
		// This is NOT a semver constraint, so it should always resolve to itself - because specifying a tag should
		// return the commit for that tag.
		// semver/v3 has the unfortunate semver-ish behaviour where any tag starting with a number is considered to be
		// "semver-ish", where that number is the semver major version, and the rest then gets coerced into a beta
		// version string. This can cause unexpected behaviour with constraints logic.
		// In this case, if the tag is being incorrectly coerced into semver (for being semver-ish), it will incorrectly
		// return the commit for the 2024-banana tag; which we want to avoid.
		name:     "apple non-semver tag",
		ref:      "2024-apple",
		expected: mapTagRefs["2024-apple"],
	}, {
		name:     "banana non-semver tag",
		ref:      "2024-banana",
		expected: mapTagRefs["2024-banana"],
	}, {
		// A semver version (without constraints) should ONLY match itself.
		// We do not want "2024-apple" to get "semver-ish'ed" into matching "2024.0.0-apple"; they're different tags.
		name:  "no semver tag coercion",
		ref:   "2024.0.0-apple",
		error: true,
	}, {
		// No minor versions are specified, so we would expect a major version of 2025 or more.
		// This is because if we specify > 11 in semver, we would not expect 11.1.0 to pass; it should be 12.0.0 or more.
		// Similarly, if we were to specify > 11.0, we would expect 11.1.0 or more.
		name:  "semver constraints on non-semver tags",
		ref:   "> 2024-apple",
		error: true,
	}, {
		// However, if one specifies the minor/patch versions, semver constraints can be used to match non-semver tags.
		// 2024-banana is considered as "2024.0.0-banana" in semver-ish, and banana > apple, so it's a match.
		// Note: this is more for documentation and future reference than real testing, as it seems like quite odd behaviour.
		name:     "semver constraints on semver tags",
		ref:      "> 2024.0.0-apple",
		expected: mapTagRefs["2024-banana"],
	}} {
		t.Run(tc.name, func(t *testing.T) {
			commitSHA, err := client.LsRemote(tc.ref)
			if tc.error {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.True(t, IsCommitSHA(commitSHA))
			assert.Equal(t, tc.expected, commitSHA)
		})
	}
}

func Test_SemverTagsWithPrefix(t *testing.T) {
	tempDir := t.TempDir()
	ctx := t.Context()

	client, err := NewClientExt("file://"+tempDir, tempDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	// Helper to run git commands without editor prompts and without signing
	runGitCmd := func(args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = client.Root()
		cmd.Env = append(os.Environ(), "GIT_EDITOR=true", "GIT_TERMINAL_PROMPT=0")
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}

	// Disable tag signing for this test
	err = runGitCmd("config", "tag.gpgSign", "false")
	require.NoError(t, err)

	mapTagRefs := map[string]string{}
	for _, tag := range []string{
		"prod/v1.0.0-rc1",
		"prod/v1.0.0-rc2",
		"prod/v1.0.0",
		"prod/v1.0",
		"prod/v1.0.1",
		"prod/v1.1.0",
		"staging/v1.0.0",
		"staging/v2.0.0",
		"foo/bar/v1.0.0",
		"foo/bar/v1.0.1",
		"foo/baz/v1.0.0",
		"v2.0.0",
	} {
		err = runGitCmd("commit", "-m", tag+" commit", "--allow-empty")
		require.NoError(t, err)

		// Create lightweight tag (no -a flag, no editor)
		err = runGitCmd("tag", tag)
		require.NoError(t, err)

		sha, err := client.LsRemote("HEAD")
		require.NoError(t, err)

		mapTagRefs[tag] = sha
	}

	for _, tc := range []struct {
		name      string
		ref       string
		tagPrefix string
		expected  string
		error     bool
	}{{
		name:      "pinned version with prefix",
		ref:       "v1.0.0",
		tagPrefix: "prod/",
		expected:  mapTagRefs["prod/v1.0.0"],
	}, {
		name:      "pinned rc version with prefix",
		ref:       "v1.0.0-rc1",
		tagPrefix: "prod/",
		expected:  mapTagRefs["prod/v1.0.0-rc1"],
	}, {
		name:      "lt rc constraint with prefix",
		ref:       "< v1.0.0-rc3",
		tagPrefix: "prod/",
		expected:  mapTagRefs["prod/v1.0.0-rc2"],
	}, {
		name:      "patch wildcard with prefix",
		ref:       "v1.0.*",
		tagPrefix: "prod/",
		expected:  mapTagRefs["prod/v1.0.1"],
	}, {
		name:      "minor wildcard with prefix",
		ref:       "v1.*",
		tagPrefix: "prod/",
		expected:  mapTagRefs["prod/v1.1.0"],
	}, {
		name:      "patch tilde constraint with prefix",
		ref:       "~v1.0.0",
		tagPrefix: "prod/",
		expected:  mapTagRefs["prod/v1.0.1"],
	}, {
		name:      "gte constraint with prefix",
		ref:       ">= v1.0.0",
		tagPrefix: "prod/",
		expected:  mapTagRefs["prod/v1.1.0"],
	}, {
		name:      "range constraint with prefix",
		ref:       "> v1.0.0 < v1.1.0",
		tagPrefix: "prod/",
		expected:  mapTagRefs["prod/v1.0.1"],
	}, {
		name:      "staging gt constraint",
		ref:       "> v1.0.0",
		tagPrefix: "staging/",
		expected:  mapTagRefs["staging/v2.0.0"],
	}, {
		name:      "staging wildcard",
		ref:       "v*",
		tagPrefix: "staging/",
		expected:  mapTagRefs["staging/v2.0.0"],
	}, {
		name:      "deep nested prefix patch wildcard",
		ref:       "v1.0.*",
		tagPrefix: "foo/bar/",
		expected:  mapTagRefs["foo/bar/v1.0.1"],
	}, {
		name:      "deep nested prefix exact",
		ref:       "v1.0.0",
		tagPrefix: "foo/baz/",
		expected:  mapTagRefs["foo/baz/v1.0.0"],
	}, {
		name:      "non-specific version with prefix",
		ref:       "v1.0",
		tagPrefix: "prod/",
		expected:  mapTagRefs["prod/v1.0"],
	}, {
		name:      "missing non-specific version with prefix",
		ref:       "v1.1",
		tagPrefix: "prod/",
		error:     true,
	}, {
		name:      "non-matching prefix returns error",
		ref:       "v1.0.*",
		tagPrefix: "dev/",
		error:     true,
	}, {
		name:     "no prefix still works",
		ref:      "v2.*",
		expected: mapTagRefs["v2.0.0"],
	}} {
		t.Run(tc.name, func(t *testing.T) {
			testClient, err := NewClientExt("file://"+tempDir, tempDir, NopCreds{}, true, false, "", "", WithTagPrefix(tc.tagPrefix))
			require.NoError(t, err)
			commitSHA, err := testClient.LsRemote(tc.ref)
			if tc.error {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.True(t, IsCommitSHA(commitSHA))
			assert.Equal(t, tc.expected, commitSHA)
		})
	}
}

func TestParseLsRemoteOutput(t *testing.T) {
	const (
		refHash    = "1111111111111111111111111111111111111111"
		peeledHash = "2222222222222222222222222222222222222222"
	)

	for _, tc := range []struct {
		name          string
		input         string
		expected      []*plumbing.Reference
		errorContains string
	}{
		{
			name:     "empty output",
			expected: []*plumbing.Reference{},
		},
		{
			name:  "hash references",
			input: refHash + "\trefs/heads/main\n" + peeledHash + "\trefs/tags/v1.0.0\n",
			expected: []*plumbing.Reference{
				plumbing.NewHashReference("refs/heads/main", plumbing.NewHash(refHash)),
				plumbing.NewHashReference("refs/tags/v1.0.0", plumbing.NewHash(peeledHash)),
			},
		},
		{
			name:  "symbolic reference",
			input: "ref: refs/heads/main\tHEAD\n",
			expected: []*plumbing.Reference{
				plumbing.NewSymbolicReference("HEAD", "refs/heads/main"),
			},
		},
		{
			name:  "annotated tag uses peeled hash",
			input: refHash + "\trefs/tags/v1.0.0\n" + peeledHash + "\trefs/tags/v1.0.0^{}\n",
			expected: []*plumbing.Reference{
				plumbing.NewHashReference("refs/tags/v1.0.0", plumbing.NewHash(peeledHash)),
			},
		},
		{
			name:          "malformed hash reference",
			input:         "malformed\n",
			errorContains: "malformed ls-remote ref line",
		},
		{
			name:          "invalid hash reference",
			input:         "not-a-hash\trefs/heads/main\n",
			errorContains: "malformed ls-remote ref line",
		},
		{
			name:          "malformed symbolic reference",
			input:         "ref: refs/heads/main HEAD\n",
			errorContains: "malformed ls-remote symbolic ref line",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refs, err := parseLsRemoteOutput(tc.input)
			if tc.errorContains != "" {
				require.ErrorContains(t, err, tc.errorContains)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.expected, refs)
			assert.NotNil(t, refs)
		})
	}
}

func TestParseTargetedHeadFetchOutput(t *testing.T) {
	const headSHA = "2222222222222222222222222222222222222222"

	for _, tc := range []struct {
		name          string
		input         string
		expected      *plumbing.Reference
		errorContains string
	}{
		{
			name:     "porcelain output",
			input:    "* 0000000000000000000000000000000000000000 " + headSHA + " FETCH_HEAD\n",
			expected: plumbing.NewHashReference(headRevision, plumbing.NewHash(headSHA)),
		},
		{
			name:          "empty output",
			errorContains: "returned no ref",
		},
		{
			name:          "malformed output",
			input:         "* " + headSHA + " FETCH_HEAD\n",
			errorContains: "malformed targeted Git HEAD query line",
		},
		{
			name: "multiple refs",
			input: "* 0000000000000000000000000000000000000000 " + headSHA + " FETCH_HEAD\n" +
				"* 0000000000000000000000000000000000000000 3333333333333333333333333333333333333333 FETCH_HEAD\n",
			errorContains: "returned multiple refs",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := parseTargetedHeadFetchOutput(tc.input)
			if tc.errorContains != "" {
				require.ErrorContains(t, err, tc.errorContains)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tc.expected, ref)
		})
	}
}

func TestRunTargetedHeadFetchWarnsWhenServerIgnoresFilter(t *testing.T) {
	fakeBin := t.TempDir()
	fakeGit := filepath.Join(fakeBin, "git")
	const headSHA = "2222222222222222222222222222222222222222"
	require.NoError(t, os.WriteFile(fakeGit, []byte(`#!/bin/sh
case "$*" in
  "init --bare --quiet .") exit 0 ;;
  *"fetch --dry-run --porcelain"*)
    printf '* 0000000000000000000000000000000000000000 2222222222222222222222222222222222222222 FETCH_HEAD\n'
    printf 'warning: filtering not recognized by server, ignoring\n' >&2
    ;;
  *"rev-parse --verify"*) printf '2222222222222222222222222222222222222222\n' ;;
esac
`), 0o755))
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)
	client := &nativeGitClient{repoURL: "https://example.com/repo.git", creds: NopCreds{}}
	ref, err := client.runTargetedHeadFetch()
	require.NoError(t, err)
	assert.Equal(t, plumbing.NewHashReference(headRevision, plumbing.NewHash(headSHA)), ref)

	var messages []string
	for _, entry := range hook.AllEntries() {
		messages = append(messages, entry.Message)
	}
	assert.Contains(t, messages, "Git server for https://example.com/repo.git ignored object filtering; targeted HEAD resolution may transfer the full tip tree")
}

func TestRunTargetedHeadFetchReturnsRevisionNotFound(t *testing.T) {
	fakeBin := t.TempDir()
	fakeGit := filepath.Join(fakeBin, "git")
	require.NoError(t, os.WriteFile(fakeGit, []byte(`#!/bin/sh
case "$*" in
  "init --bare --quiet .") exit 0 ;;
  *"fetch --dry-run --porcelain"*)
    printf "fatal: couldn't find remote ref HEAD\n" >&2
    exit 128
    ;;
esac
`), 0o755))
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	client := &nativeGitClient{repoURL: "https://example.com/repo.git", creds: NopCreds{}}
	_, err := client.runTargetedHeadFetch()
	require.ErrorIs(t, err, ErrRevisionNotFound)
}

func TestNativeLsRemoteCommandsRedactCredentials(t *testing.T) {
	fakeBin := t.TempDir()
	fakeGit := filepath.Join(fakeBin, "git")
	require.NoError(t, os.WriteFile(fakeGit, []byte(`#!/bin/sh
if [ "$1" = "init" ]; then
  exit 0
fi
printf 'failed' >&2
exit 1
`), 0o755))
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)
	const repoURL = "https://user:secret@example.com/repo.git"
	client := &nativeGitClient{repoURL: repoURL, root: t.TempDir(), creds: NopCreds{}}
	_, err := client.runLsRemote("ls-remote", "--heads", "--tags", repoURL)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "user:secret")
	assert.Contains(t, err.Error(), "https://example.com/repo.git")

	_, err = client.runTargetedHeadFetch()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "user:secret")
	assert.Contains(t, err.Error(), "https://example.com/repo.git")

	for _, entry := range hook.AllEntries() {
		assert.NotContains(t, entry.Message, "user:secret")
	}
}

func TestWipeAndCloneRedactsCredentials(t *testing.T) {
	fakeBin := t.TempDir()
	fakeGit := filepath.Join(fakeBin, "git")
	require.NoError(t, os.WriteFile(fakeGit, []byte(`#!/bin/sh
printf 'failed' >&2
exit 1
`), 0o755))
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	hook := logtest.NewGlobal()
	t.Cleanup(hook.Reset)
	const repoURL = "https://user:secret@example.com/repo.git"
	client := &nativeGitClient{repoURL: repoURL, root: t.TempDir(), creds: NopCreds{}}

	err := client.wipeAndClone(t.Context())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "user:secret")
	assert.Contains(t, err.Error(), "https://example.com/repo.git")

	for _, entry := range hook.AllEntries() {
		assert.NotContains(t, entry.Message, "user:secret")
	}
}

func TestWipeAndCloneWithGitLFS(t *testing.T) {
	tests := []struct {
		name         string
		isLFSEnabled bool
	}{
		{name: "does not fetch large files when lfs is disabled", isLFSEnabled: false},
		{name: "fetches large files when lfs is enabled", isLFSEnabled: true},
	}

	const repoURL = "https://github.com/argoproj-labs/argocd-testrepo-lfs" // contains 3 LFS files and a README.md
	const LFSFilesCountInRepo = 3

	countUndownloadedLFSFiles := func(t *testing.T, ctx context.Context, root string) int {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", "lfs", "ls-files", "--json")
		cmd.Dir = root
		out, err := cmd.Output()
		require.NoError(t, err, "git lfs ls-files --json: %s", out)

		var listing struct {
			Files []struct {
				Downloaded bool `json:"downloaded"`
			} `json:"files"`
		}
		require.NoError(t, json.Unmarshal(out, &listing), "git lfs ls-files --json: %s", out)

		undownloaded := 0
		for _, f := range listing.Files {
			if !f.Downloaded {
				undownloaded++
			}
		}
		return undownloaded
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			setupGitEnv(t)
			ctx := t.Context()

			root := t.TempDir()
			client, err := NewClientExt(repoURL, root, NopCreds{}, true, test.isLFSEnabled, "", "")
			require.NoError(t, err)
			nativeClient := client.(*nativeGitClient)

			// Mimic repo-server cache before EnsureNotShallow wipe: init + shallow fetch.
			require.NoError(t, nativeClient.Init())
			require.NoError(t, nativeClient.Fetch(ctx, "", 1, false))
			canary := filepath.Join(root, "canary")
			require.NoError(t, os.WriteFile(canary, []byte("wipe-me"), 0o644))

			require.NoError(t, nativeClient.wipeAndClone(ctx))
			assert.NoFileExists(t, canary)

			largeFiles, err := nativeClient.lsLargeFiles(ctx)
			require.NoError(t, err)
			require.Len(t, largeFiles, LFSFilesCountInRepo)

			pending := countUndownloadedLFSFiles(t, ctx, root)
			if test.isLFSEnabled {
				assert.Zero(t, pending, "LFS objects should already be present locally after wipeAndClone when LFS is enabled on the client")
			} else {
				assert.Equal(t, LFSFilesCountInRepo, pending, "LFS objects should still need fetching when LFS is disabled on the client")
			}
		})
	}
}

func TestRunLsRemoteIgnoresDiscoveredRepositoryConfig(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	baseDir := t.TempDir()

	createRepo := func(name string) (string, string) {
		repoDir := filepath.Join(baseDir, name)
		require.NoError(t, os.Mkdir(repoDir, 0o755))
		require.NoError(t, runCmd(ctx, repoDir, "git", "init"))
		require.NoError(t, runCmd(ctx, repoDir, "git", "checkout", "-b", "main"))
		require.NoError(t, runCmd(ctx, repoDir, "git", "commit", "-m", name, "--allow-empty"))
		sha, err := outputCmd(ctx, repoDir, "git", "rev-parse", "HEAD")
		require.NoError(t, err)
		return repoDir, strings.TrimSpace(string(sha))
	}

	sourceRepo, sourceSHA := createRepo("source")
	replacementRepo, replacementSHA := createRepo("replacement")
	require.NotEqual(t, sourceSHA, replacementSHA)

	// A fresh child directory still discovers repositories and their config in
	// parent directories unless the command explicitly disables discovery.
	discoveryRoot := filepath.Join(baseDir, "discovery")
	require.NoError(t, os.Mkdir(discoveryRoot, 0o755))
	require.NoError(t, runCmd(ctx, discoveryRoot, "git", "init"))
	sourceURL := "file://" + sourceRepo
	replacementURL := "file://" + replacementRepo
	require.NoError(t, runCmd(ctx, discoveryRoot, "git", "config", "url."+replacementURL+".insteadOf", sourceURL))

	tempDir := filepath.Join(discoveryRoot, "tmp")
	require.NoError(t, os.Mkdir(tempDir, 0o755))
	clientRoot := filepath.Join(baseDir, "client")
	t.Setenv("TMPDIR", tempDir)

	client, err := NewClientExt(sourceURL, clientRoot, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	nativeClient := client.(*nativeGitClient)
	refs, err := nativeClient.runLsRemote("ls-remote", "--heads", "--tags", sourceURL)
	require.NoError(t, err)
	resolvedSHA, err := nativeClient.resolveRevisionWithoutTruncatedSHAFallback("main", refs)
	require.NoError(t, err)
	assert.Equal(t, sourceSHA, resolvedSHA)
}

func TestOptimizedLsRemoteCachesHeadWithBranchesAndTags(t *testing.T) {
	fakeBin := t.TempDir()
	fakeGit := filepath.Join(fakeBin, "git")
	callsFile := filepath.Join(t.TempDir(), "calls")
	const commitSHA = "abcdef0123456789abcdef0123456789abcdef01"
	require.NoError(t, os.WriteFile(fakeGit, fmt.Appendf(nil, `#!/bin/sh
printf '%%s\n' "$*" >> "$GIT_LS_REMOTE_CALLS_FILE"
case "$*" in
  *"ls-remote --heads --tags"*) printf '%s\trefs/heads/main\n' ;;
  *"fetch --dry-run --porcelain --no-tags --depth=1 --filter=tree:0"*) printf '* 0000000000000000000000000000000000000000 %s FETCH_HEAD\n' ;;
  *"rev-parse --verify"*) printf '%s\n' ;;
esac
`, commitSHA, commitSHA, commitSHA), 0o755))
	t.Setenv("GIT_LS_REMOTE_CALLS_FILE", callsFile)
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	repoURL := "https://example.com/repo.git"
	cache := &fakeGitRefCache{refsByKey: map[string][]*plumbing.Reference{}}
	client, err := NewClientExt(repoURL, filepath.Join(t.TempDir(), "client"), NopCreds{}, true, false, "", "",
		WithCache(cache, true),
		WithOptimizedLsRemote(true))
	require.NoError(t, err)

	sha, err := client.LsRemote("main")
	require.NoError(t, err)
	assert.Equal(t, commitSHA, sha)

	for _, revision := range []string{"", headRevision} {
		sha, err := client.LsRemote(revision)
		require.NoError(t, err)
		assert.Equal(t, commitSHA, sha)
	}

	calls, err := os.ReadFile(callsFile)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"--git-dir=" + os.DevNull + " -c protocol.version=2 ls-remote --heads --tags -- " + repoURL,
		"init --bare --quiet .",
		"--git-dir=. -c protocol.version=2 fetch --dry-run --porcelain --no-tags --depth=1 --filter=tree:0 -- " + repoURL + " HEAD",
		"--git-dir=. rev-parse --verify " + commitSHA + "^{commit}",
	}, strings.Split(strings.TrimSpace(string(calls)), "\n"))
	assert.Equal(t, []string{"ls-remote-optimized|" + repoURL + "|HEAD,heads,tags"}, cache.setKeys)
}

func TestOptimizedLsRemoteTerminatesOptionsBeforeRepoURL(t *testing.T) {
	fakeBin := t.TempDir()
	fakeGit := filepath.Join(fakeBin, "git")
	const commitSHA = "abcdef0123456789abcdef0123456789abcdef01"
	require.NoError(t, os.WriteFile(fakeGit, fmt.Appendf(nil, `#!/bin/sh
seen_separator=false
for arg in "$@"; do
  if [ "$arg" = "--" ]; then
    seen_separator=true
  elif [ "$arg" = "$GIT_TEST_REPO_URL" ] && [ "$seen_separator" != true ]; then
    exit 97
  fi
done

case "$*" in
  *"ls-remote --heads --tags"*) printf '%s\trefs/heads/main\n' ;;
  *"fetch --dry-run --porcelain --no-tags --depth=1 --filter=tree:0"*) printf '* 0000000000000000000000000000000000000000 %s FETCH_HEAD\n' ;;
  *"rev-parse --verify"*) printf '%s\n' ;;
esac
`, commitSHA, commitSHA, commitSHA), 0o755))

	repoURL := "--upload-pack=echo-injected"
	t.Setenv("GIT_TEST_REPO_URL", repoURL)
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	client, err := NewClientExt(repoURL, filepath.Join(t.TempDir(), "client"), NopCreds{}, true, false, "", "", WithOptimizedLsRemote(true))
	require.NoError(t, err)

	sha, err := client.LsRemote("main")
	require.NoError(t, err)
	assert.Equal(t, commitSHA, sha)
}

func TestOptimizedLsRemoteRunsQueriesConcurrently(t *testing.T) {
	fakeBin := t.TempDir()
	fakeGit := filepath.Join(fakeBin, "git")
	barrierDir := t.TempDir()
	const commitSHA = "abcdef0123456789abcdef0123456789abcdef01"
	require.NoError(t, os.WriteFile(fakeGit, fmt.Appendf(nil, `#!/bin/sh
wait_for_file() {
  attempts=0
  while [ ! -f "$1" ]; do
    attempts=$((attempts + 1))
    [ "$attempts" -ge 100 ] && exit 1
    sleep 0.01
  done
}

case "$*" in
  "init --bare --quiet .") exit 0 ;;
  *"ls-remote --heads --tags"*)
    touch "$GIT_LS_REMOTE_BARRIER/refs"
    wait_for_file "$GIT_LS_REMOTE_BARRIER/head"
    printf '%s\trefs/heads/main\n'
    ;;
  *"fetch --dry-run --porcelain --no-tags --depth=1 --filter=tree:0"*)
    touch "$GIT_LS_REMOTE_BARRIER/head"
    wait_for_file "$GIT_LS_REMOTE_BARRIER/refs"
    printf '* 0000000000000000000000000000000000000000 %s FETCH_HEAD\n'
    ;;
  *"rev-parse --verify"*) printf '%s\n' ;;
esac
`, commitSHA, commitSHA, commitSHA), 0o755))
	t.Setenv("GIT_LS_REMOTE_BARRIER", barrierDir)
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	client, err := NewClientExt("https://example.com/repo.git", filepath.Join(t.TempDir(), "client"), NopCreds{}, true, false, "", "", WithOptimizedLsRemote(true))
	require.NoError(t, err)

	sha, err := client.LsRemote("main")
	require.NoError(t, err)
	assert.Equal(t, commitSHA, sha)
}

func TestOptimizedLsRemote(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath := t.TempDir()

	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "init"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "config", "tag.gpgSign", "false"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "checkout", "-b", "main"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "main", "--allow-empty"))

	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "tag", "v1.0.0"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "v1.1.0", "--allow-empty"))
	v110SHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	v110SHA := strings.TrimSpace(string(v110SHABytes))
	mainSHA := v110SHA
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "tag", "v1.1.0"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "tag", "-a", "annotated", "-m", "annotated"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "tag", "20240101"))

	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "checkout", "-b", "pull-ref"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "pull ref", "--allow-empty"))
	pullSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	pullSHA := strings.TrimSpace(string(pullSHABytes))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "update-ref", "refs/pull/123/head", pullSHA))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "checkout", "main"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "branch", "-D", "pull-ref"))

	clientRoot := filepath.Join(t.TempDir(), "client")
	client, err := NewClientExt("file://"+sourceRepoPath, clientRoot, NopCreds{}, true, false, "", "", WithOptimizedLsRemote(true))
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		revision string
		expected string
	}{
		{name: "HEAD", revision: "HEAD", expected: mainSHA},
		{name: "empty revision", revision: "", expected: mainSHA},
		{name: "branch short name", revision: "main", expected: mainSHA},
		{name: "branch full ref", revision: "refs/heads/main", expected: mainSHA},
		{name: "tag short name", revision: "v1.1.0", expected: v110SHA},
		{name: "tag full ref", revision: "refs/tags/v1.1.0", expected: v110SHA},
		{name: "semver constraint", revision: "v1.*", expected: v110SHA},
		{name: "annotated tag resolves to commit", revision: "annotated", expected: v110SHA},
		{name: "hex-looking tag", revision: "20240101", expected: v110SHA},
		{name: "non-standard short ref falls back", revision: "pull/123/head", expected: pullSHA},
		{name: "non-standard ref falls back", revision: "refs/pull/123/head", expected: pullSHA},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sha, err := client.LsRemote(tc.revision)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, sha)
		})
	}
}

func TestResolveSemverRevisionForSignature(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	repoPath, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	checkedOutSHABytes, err := outputCmd(ctx, repoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	checkedOutSHA := strings.TrimSpace(string(checkedOutSHABytes))
	require.NoError(t, runCmd(ctx, repoPath, "git", "commit", "-m", "new", "--allow-empty"))
	newSHABytes, err := outputCmd(ctx, repoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	newSHA := strings.TrimSpace(string(newSHABytes))
	require.NoError(t, runCmd(ctx, repoPath, "git", "checkout", "--detach", checkedOutSHA))

	repoURL := "https://example.com/repo.git"
	optimizedCacheKey := "ls-remote-optimized|" + repoURL + "|HEAD,heads,tags"
	tagRef := func(name string, sha string) *plumbing.Reference {
		return plumbing.NewHashReference(plumbing.ReferenceName("refs/tags/"+name), plumbing.NewHash(sha))
	}

	t.Run("optimized cache is used when enabled", func(t *testing.T) {
		cache := &fakeGitRefCache{refsByKey: map[string][]*plumbing.Reference{
			repoURL:           {tagRef("v1.2.0", newSHA)},
			optimizedCacheKey: {tagRef("v1.1.0", checkedOutSHA)},
		}}
		client, err := NewClientExt(repoURL, repoPath, NopCreds{}, true, false, "", "",
			WithCache(cache, true),
			WithOptimizedLsRemote(true))
		require.NoError(t, err)

		resolvedRevision, err := client.(*nativeGitClient).resolveSemverRevisionForSignature(ctx, "v1.*")
		require.NoError(t, err)
		assert.Equal(t, "v1.1.0", resolvedRevision)
	})

	t.Run("optimized cache must match checked out commit", func(t *testing.T) {
		cache := &fakeGitRefCache{refsByKey: map[string][]*plumbing.Reference{
			optimizedCacheKey: {tagRef("v1.2.0", newSHA)},
		}}
		client, err := NewClientExt(repoURL, repoPath, NopCreds{}, true, false, "", "",
			WithCache(cache, true),
			WithOptimizedLsRemote(true))
		require.NoError(t, err)

		_, err = client.(*nativeGitClient).resolveSemverRevisionForSignature(ctx, "v1.*")
		require.ErrorContains(t, err, "but the checked out commit is "+checkedOutSHA)
	})

	t.Run("legacy cache is used when disabled", func(t *testing.T) {
		cache := &fakeGitRefCache{refsByKey: map[string][]*plumbing.Reference{
			repoURL:           {tagRef("v1.1.0", checkedOutSHA)},
			optimizedCacheKey: {tagRef("v1.2.0", newSHA)},
		}}
		client, err := NewClientExt(repoURL, repoPath, NopCreds{}, true, false, "", "", WithCache(cache, true))
		require.NoError(t, err)

		resolvedRevision, err := client.(*nativeGitClient).resolveSemverRevisionForSignature(ctx, "v1.*")
		require.NoError(t, err)
		assert.Equal(t, "v1.1.0", resolvedRevision)
	})
}

func TestOptimizedLsRemoteTruncatedSHAUsesDefaultResolver(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	shaBytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	truncatedSHA := strings.TrimSpace(string(shaBytes))[:7]

	lsRemoteCalls := 0
	client, err := NewClientExt("file://"+sourceRepoPath, filepath.Join(t.TempDir(), "client"), NopCreds{}, true, false, "", "",
		WithOptimizedLsRemote(true),
		WithEventHandlers(EventHandlers{
			OnLsRemote: func(string) func() {
				lsRemoteCalls++
				return func() {}
			},
		}))
	require.NoError(t, err)

	resolvedSHA, err := client.LsRemote(truncatedSHA)
	require.NoError(t, err)
	assert.Equal(t, truncatedSHA, resolvedSHA)
	assert.Equal(t, 1, lsRemoteCalls, "truncated SHAs should bypass the optimized cache fill")
}

func TestOptimizedLsRemoteEmptyRepositoryDoesNotFallBack(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath := t.TempDir()
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "init", "--bare"))

	for _, tc := range []struct {
		name     string
		revision string
	}{
		{name: "empty revision", revision: ""},
		{name: "HEAD", revision: headRevision},
		{name: "fully qualified branch", revision: "refs/heads/main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lsRemoteCalls := 0
			client, err := NewClientExt("file://"+sourceRepoPath, filepath.Join(t.TempDir(), "client"), NopCreds{}, true, false, "", "",
				WithOptimizedLsRemote(true),
				WithEventHandlers(EventHandlers{
					OnLsRemote: func(string) func() {
						lsRemoteCalls++
						return func() {}
					},
				}))
			require.NoError(t, err)

			_, err = client.(*nativeGitClient).lsRemote(tc.revision)
			require.ErrorIs(t, err, ErrRevisionNotFound)
			assert.Equal(t, 1, lsRemoteCalls, "a missing HEAD should not trigger the full resolver")
		})
	}
}

func TestOptimizedLsRemoteMissingHeadStillResolvesBranch(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	shaBytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	expectedSHA := strings.TrimSpace(string(shaBytes))
	branchBytes, err := outputCmd(ctx, sourceRepoPath, "git", "branch", "--show-current")
	require.NoError(t, err)
	branch := strings.TrimSpace(string(branchBytes))
	require.NotEmpty(t, branch)
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "symbolic-ref", "HEAD", "refs/heads/missing"))

	lsRemoteCalls := 0
	client, err := NewClientExt("file://"+sourceRepoPath, filepath.Join(t.TempDir(), "client"), NopCreds{}, true, false, "", "",
		WithOptimizedLsRemote(true),
		WithEventHandlers(EventHandlers{
			OnLsRemote: func(string) func() {
				lsRemoteCalls++
				return func() {}
			},
		}))
	require.NoError(t, err)

	resolvedSHA, err := client.LsRemote(branch)
	require.NoError(t, err)
	assert.Equal(t, expectedSHA, resolvedSHA)
	assert.Equal(t, 1, lsRemoteCalls, "a missing HEAD should not discard usable branch refs")
}

func TestOptimizedLsRemoteResolvesDetachedHeadWithoutBranches(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	shaBytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	expectedSHA := strings.TrimSpace(string(shaBytes))
	branchBytes, err := outputCmd(ctx, sourceRepoPath, "git", "branch", "--show-current")
	require.NoError(t, err)
	branch := strings.TrimSpace(string(branchBytes))
	require.NotEmpty(t, branch)
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "checkout", "--detach", expectedSHA))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "branch", "-D", branch))

	client, err := NewClientExt("file://"+sourceRepoPath, filepath.Join(t.TempDir(), "client"), NopCreds{}, true, false, "", "", WithOptimizedLsRemote(true))
	require.NoError(t, err)

	resolvedSHA, err := client.LsRemote(headRevision)
	require.NoError(t, err)
	assert.Equal(t, expectedSHA, resolvedSHA)
}

func TestOptimizedLsRemoteAnnotatedTagMatchesDefault(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath := t.TempDir()

	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "init"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "config", "tag.gpgSign", "false"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "checkout", "-b", "main"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "main", "--allow-empty"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "tag", "-a", "annotated", "-m", "annotated"))

	tagObjectSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "annotated")
	require.NoError(t, err)
	commitSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "annotated^{}")
	require.NoError(t, err)
	tagObjectSHA := strings.TrimSpace(string(tagObjectSHABytes))
	commitSHA := strings.TrimSpace(string(commitSHABytes))
	require.NotEqual(t, tagObjectSHA, commitSHA)

	repoURL := "file://" + sourceRepoPath
	defaultClient, err := NewClientExt(repoURL, filepath.Join(t.TempDir(), "default"), NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	optimizedClient, err := NewClientExt(repoURL, filepath.Join(t.TempDir(), "optimized"), NopCreds{}, true, false, "", "", WithOptimizedLsRemote(true))
	require.NoError(t, err)

	defaultSHA, err := defaultClient.LsRemote("annotated")
	require.NoError(t, err)
	optimizedSHA, err := optimizedClient.LsRemote("annotated")
	require.NoError(t, err)

	assert.Equal(t, commitSHA, defaultSHA)
	assert.Equal(t, defaultSHA, optimizedSHA)
}

func TestOptimizedLsRemoteAnnotatedTagHeadMatchesDefault(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath := t.TempDir()

	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "init"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "config", "tag.gpgSign", "false"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "config", "uploadpack.allowFilter", "true"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "checkout", "-b", "main"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "main", "--allow-empty"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "tag", "-a", "annotated", "-m", "annotated"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "symbolic-ref", headRevision, "refs/tags/annotated"))

	tagObjectSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "annotated")
	require.NoError(t, err)
	commitSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "annotated^{}")
	require.NoError(t, err)
	tagObjectSHA := strings.TrimSpace(string(tagObjectSHABytes))
	commitSHA := strings.TrimSpace(string(commitSHABytes))
	require.NotEqual(t, tagObjectSHA, commitSHA)

	repoURL := "file://" + sourceRepoPath
	defaultClient, err := NewClientExt(repoURL, filepath.Join(t.TempDir(), "default"), NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	optimizedClient, err := NewClientExt(repoURL, filepath.Join(t.TempDir(), "optimized"), NopCreds{}, true, false, "", "", WithOptimizedLsRemote(true))
	require.NoError(t, err)

	defaultSHA, err := defaultClient.LsRemote(headRevision)
	require.NoError(t, err)
	optimizedSHA, err := optimizedClient.LsRemote(headRevision)
	require.NoError(t, err)

	assert.Equal(t, commitSHA, defaultSHA)
	assert.Equal(t, defaultSHA, optimizedSHA)
}

func TestOptimizedLsRemoteIgnoresUnusableClientRoot(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	expectedSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	branchBytes, err := outputCmd(ctx, sourceRepoPath, "git", "symbolic-ref", "--short", "HEAD")
	require.NoError(t, err)

	clientRoot := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(clientRoot, nil, 0o600))
	client, err := NewClientExt("file://"+sourceRepoPath, clientRoot, NopCreds{}, true, false, "", "", WithOptimizedLsRemote(true))
	require.NoError(t, err)

	sha, handled, err := client.(*nativeGitClient).lsRemoteOptimized(strings.TrimSpace(string(branchBytes)))
	require.NoError(t, err)
	assert.True(t, handled)
	assert.Equal(t, strings.TrimSpace(string(expectedSHABytes)), sha)
}

func TestOptimizedLsRemoteCoveredFullRefMissDoesNotFallback(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath := t.TempDir()

	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "init"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "checkout", "-b", "main"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "main", "--allow-empty"))

	lsRemoteCalls := 0
	client, err := NewClientExt("file://"+sourceRepoPath, filepath.Join(t.TempDir(), "client"), NopCreds{}, true, false, "", "",
		WithOptimizedLsRemote(true),
		WithEventHandlers(EventHandlers{
			OnLsRemote: func(string) func() {
				lsRemoteCalls++
				return func() {}
			},
		}))
	require.NoError(t, err)

	_, err = client.LsRemote("refs/heads/missing")
	require.ErrorContains(t, err, "unable to resolve 'refs/heads/missing'")
	assert.Equal(t, 1, lsRemoteCalls, "covered full-ref miss should use one optimized cache fill")
}

func TestOptimizedLsRemoteHeadFailureFallsBackToGoGit(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath := t.TempDir()

	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "init"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "checkout", "-b", "main"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "main", "--allow-empty"))
	mainSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	mainSHA := strings.TrimSpace(string(mainSHABytes))

	const fakeSHA = "1111111111111111111111111111111111111111"
	fakeBin := t.TempDir()
	fakeGit := filepath.Join(fakeBin, "git")
	require.NoError(t, os.WriteFile(fakeGit, fmt.Appendf(nil, `#!/bin/sh
case "$*" in
  *"ls-remote --heads --tags"*) printf '%s\trefs/heads/main\n' ;;
  *"fetch --dry-run --porcelain --no-tags --depth=1 --filter=tree:0"*) exit 1 ;;
esac
`, fakeSHA), 0o755))
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	lsRemoteCalls := 0
	client, err := NewClientExt("file://"+sourceRepoPath, filepath.Join(t.TempDir(), "client"), NopCreds{}, true, false, "", "",
		WithOptimizedLsRemote(true),
		WithEventHandlers(EventHandlers{
			OnLsRemote: func(string) func() {
				lsRemoteCalls++
				return func() {}
			},
		}))
	require.NoError(t, err)

	sha, err := client.LsRemote(headRevision)
	require.NoError(t, err)
	assert.Equal(t, mainSHA, sha)
	assert.Equal(t, 2, lsRemoteCalls, "go-git should run only after the optimized cache fill fails")
}

func TestOptimizedLsRemoteUsesSingleCacheKey(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath := t.TempDir()

	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "init"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "checkout", "-b", "main"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "main", "--allow-empty"))
	mainSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	mainSHA := strings.TrimSpace(string(mainSHABytes))

	repoURL := "file://" + sourceRepoPath
	cache := &fakeGitRefCache{refsByKey: map[string][]*plumbing.Reference{}}
	lsRemoteCalls := 0
	client, err := NewClientExt(repoURL, filepath.Join(t.TempDir(), "client"), NopCreds{}, true, false, "", "",
		WithCache(cache, true),
		WithOptimizedLsRemote(true),
		WithEventHandlers(EventHandlers{
			OnLsRemote: func(string) func() {
				lsRemoteCalls++
				return func() {}
			},
		}))
	require.NoError(t, err)

	sha, err := client.LsRemote("main")
	require.NoError(t, err)
	assert.Equal(t, mainSHA, sha)

	sha, err = client.LsRemote("main")
	require.NoError(t, err)
	assert.Equal(t, mainSHA, sha)

	sha, err = client.LsRemote("HEAD")
	require.NoError(t, err)
	assert.Equal(t, mainSHA, sha)

	sha, err = client.LsRemote("HEAD")
	require.NoError(t, err)
	assert.Equal(t, mainSHA, sha)

	assert.Equal(t, 1, lsRemoteCalls, "one cache fill should report one ls-remote operation")
	assert.Equal(t, []string{"ls-remote-optimized|" + repoURL + "|HEAD,heads,tags"}, cache.setKeys)
}

func TestOptimizedLsRemoteConcurrentHeadRequestsShareCacheFill(t *testing.T) {
	fakeBin := t.TempDir()
	fakeGit := filepath.Join(fakeBin, "git")
	callsFile := filepath.Join(t.TempDir(), "calls")
	const commitSHA = "abcdef0123456789abcdef0123456789abcdef01"
	require.NoError(t, os.WriteFile(fakeGit, fmt.Appendf(nil, `#!/bin/sh
printf '%%s\n' "$*" >> "$GIT_LS_REMOTE_CALLS_FILE"
case "$*" in
  *"ls-remote --heads --tags"*)
    sleep 0.1
    printf '%s\trefs/heads/main\n'
    ;;
  *"fetch --dry-run --porcelain --no-tags --depth=1 --filter=tree:0"*)
    sleep 0.1
    printf '* 0000000000000000000000000000000000000000 %s FETCH_HEAD\n'
    ;;
  *"rev-parse --verify"*) printf '%s\n' ;;
esac
`, commitSHA, commitSHA, commitSHA), 0o755))
	t.Setenv("GIT_LS_REMOTE_CALLS_FILE", callsFile)
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	repoURL := "https://example.com/repo.git"
	cache := newCoalescingGitRefCache()
	var lsRemoteCalls atomic.Int32
	client, err := NewClientExt(repoURL, filepath.Join(t.TempDir(), "client"), NopCreds{}, true, false, "", "",
		WithCache(cache, true),
		WithOptimizedLsRemote(true),
		WithEventHandlers(EventHandlers{
			OnLsRemote: func(string) func() {
				lsRemoteCalls.Add(1)
				return func() {}
			},
		}))
	require.NoError(t, err)

	const callers = 10
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			sha, err := client.LsRemote(headRevision)
			if err == nil && sha != commitSHA {
				err = fmt.Errorf("HEAD resolved to %s, expected %s", sha, commitSHA)
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	calls, err := os.ReadFile(callsFile)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"--git-dir=" + os.DevNull + " -c protocol.version=2 ls-remote --heads --tags -- " + repoURL,
		"init --bare --quiet .",
		"--git-dir=. -c protocol.version=2 fetch --dry-run --porcelain --no-tags --depth=1 --filter=tree:0 -- " + repoURL + " HEAD",
		"--git-dir=. rev-parse --verify " + commitSHA + "^{commit}",
	}, strings.Split(strings.TrimSpace(string(calls)), "\n"))
	assert.EqualValues(t, 1, lsRemoteCalls.Load())
	assert.Equal(t, 1, cache.setCalls)
}

func TestOptimizedLsRemoteIgnoresExistingFullRefCache(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath := t.TempDir()

	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "init"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "checkout", "-b", "main"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "old", "--allow-empty"))
	oldSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	oldSHA := strings.TrimSpace(string(oldSHABytes))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "new", "--allow-empty"))
	newSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	newSHA := strings.TrimSpace(string(newSHABytes))

	repoURL := "file://" + sourceRepoPath
	cache := &fakeGitRefCache{refsByKey: map[string][]*plumbing.Reference{
		repoURL: {
			plumbing.NewSymbolicReference("HEAD", "refs/heads/main"),
			plumbing.NewHashReference("refs/heads/main", plumbing.NewHash(oldSHA)),
		},
	}}
	lsRemoteCalls := 0
	client, err := NewClientExt(repoURL, filepath.Join(t.TempDir(), "client"), NopCreds{}, true, false, "", "",
		WithCache(cache, true),
		WithOptimizedLsRemote(true),
		WithEventHandlers(EventHandlers{
			OnLsRemote: func(string) func() {
				lsRemoteCalls++
				return func() {}
			},
		}))
	require.NoError(t, err)

	sha, err := client.LsRemote(headRevision)
	require.NoError(t, err)
	assert.Equal(t, newSHA, sha)

	sha, err = client.LsRemote("main")
	require.NoError(t, err)
	assert.Equal(t, newSHA, sha)
	assert.Equal(t, 1, lsRemoteCalls, "optimized HEAD must not use the go-git full-ref cache")
	assert.Contains(t, cache.setKeys, "ls-remote-optimized|"+repoURL+"|HEAD,heads,tags")
}

func TestOptimizedLsRemoteHardRefreshUpdatesOptimizedCache(t *testing.T) {
	setupGitEnv(t)
	ctx := t.Context()
	sourceRepoPath := t.TempDir()

	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "init"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "checkout", "-b", "main"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "old", "--allow-empty"))
	oldSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	oldSHA := strings.TrimSpace(string(oldSHABytes))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "new", "--allow-empty"))
	newSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	newSHA := strings.TrimSpace(string(newSHABytes))

	repoURL := "file://" + sourceRepoPath
	cacheKey := "ls-remote-optimized|" + repoURL + "|HEAD,heads,tags"
	cache := &fakeGitRefCache{refsByKey: map[string][]*plumbing.Reference{
		cacheKey: {
			plumbing.NewHashReference("refs/heads/main", plumbing.NewHash(oldSHA)),
		},
	}}
	noCacheClient, err := NewClientExt(repoURL, filepath.Join(t.TempDir(), "client-hard-refresh"), NopCreds{}, true, false, "", "",
		WithCache(cache, false),
		WithOptimizedLsRemote(true))
	require.NoError(t, err)

	sha, err := noCacheClient.LsRemote("main")
	require.NoError(t, err)
	assert.Equal(t, newSHA, sha)

	cachedClient, err := NewClientExt(repoURL, filepath.Join(t.TempDir(), "client-cached"), NopCreds{}, true, false, "", "",
		WithCache(cache, true),
		WithOptimizedLsRemote(true))
	require.NoError(t, err)

	sha, err = cachedClient.LsRemote("main")
	require.NoError(t, err)
	assert.Equal(t, newSHA, sha)
	assert.Contains(t, cache.setKeys, cacheKey)
}

func Test_nativeGitClient_Submodule(t *testing.T) {
	tempDir, err := os.MkdirTemp("", "")
	require.NoError(t, err)
	ctx := t.Context()

	foo := filepath.Join(tempDir, "foo")
	err = os.Mkdir(foo, 0o755)
	require.NoError(t, err)

	err = runCmd(ctx, foo, "git", "init")
	require.NoError(t, err)

	bar := filepath.Join(tempDir, "bar")
	err = os.Mkdir(bar, 0o755)
	require.NoError(t, err)

	err = runCmd(ctx, bar, "git", "init")
	require.NoError(t, err)

	err = runCmd(ctx, bar, "git", "commit", "-m", "Initial commit", "--allow-empty")
	require.NoError(t, err)

	// Embed repository bar into repository foo
	t.Setenv("GIT_ALLOW_PROTOCOL", "file")
	err = runCmd(ctx, foo, "git", "submodule", "add", bar)
	require.NoError(t, err)

	err = runCmd(ctx, foo, "git", "commit", "-m", "Initial commit")
	require.NoError(t, err)

	tempDir, err = os.MkdirTemp("", "")
	require.NoError(t, err)

	// Clone foo
	err = runCmd(ctx, tempDir, "git", "clone", foo)
	require.NoError(t, err)

	client, err := NewClientExt("file://"+foo, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	err = client.Fetch(t.Context(), "", 0, false)
	require.NoError(t, err)

	commitSHA, err := client.LsRemote("HEAD")
	require.NoError(t, err)

	// Call Checkout() with submoduleEnabled=false.
	_, err = client.Checkout(t.Context(), commitSHA, false, true)
	require.NoError(t, err)

	// Check if submodule url does not exist in .git/config
	err = runCmd(ctx, client.Root(), "git", "config", "submodule.bar.url")
	require.Error(t, err)

	// Call Submodule() via Checkout() with submoduleEnabled=true.
	_, err = client.Checkout(t.Context(), commitSHA, true, true)
	require.NoError(t, err)

	// Check if the .gitmodule URL is reflected in .git/config
	cmd := exec.CommandContext(ctx, "git", "config", "submodule.bar.url")
	cmd.Dir = client.Root()
	result, err := cmd.Output()
	require.NoError(t, err)
	assert.Equal(t, bar+"\n", string(result))

	// Change URL of submodule bar
	err = runCmd(ctx, client.Root(), "git", "config", "--file=.gitmodules", "submodule.bar.url", bar+"baz")
	require.NoError(t, err)

	// Call submodule()
	err = client.(*nativeGitClient).submodule(t.Context())
	require.NoError(t, err)

	// Check if the URL change in .gitmodule is reflected in .git/config
	cmd = exec.CommandContext(ctx, "git", "config", "submodule.bar.url")
	cmd.Dir = client.Root()
	result, err = cmd.Output()
	require.NoError(t, err)
	assert.Equal(t, bar+"baz\n", string(result))
}

func TestTestRepo_invalidSSHURL(t *testing.T) {
	err := TestRepo("ssh://bitbucket.org:org/repo", NopCreds{}, false, false, "", "")
	assert.ErrorIs(t, err, ErrInvalidRepoURL)
}

func Test_IsRevisionPresent(t *testing.T) {
	tempDir := t.TempDir()
	ctx := t.Context()

	client, err := NewClientExt("file://"+tempDir, tempDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	p := path.Join(client.Root(), "README")
	f, err := os.Create(p)
	require.NoError(t, err)
	_, err = f.WriteString("Hello.")
	require.NoError(t, err)
	err = f.Close()
	require.NoError(t, err)

	err = runCmd(ctx, client.Root(), "git", "add", "README")
	require.NoError(t, err)

	err = runCmd(ctx, client.Root(), "git", "commit", "-m", "Initial Commit", "-a")
	require.NoError(t, err)

	commitSHA, err := client.LsRemote("HEAD")
	require.NoError(t, err)

	// Ensure revision for HEAD is present locally.
	revisionPresent := client.IsRevisionPresent(t.Context(), commitSHA)
	assert.True(t, revisionPresent)

	// Ensure invalid revision is not returned.
	revisionPresent = client.IsRevisionPresent(t.Context(), "invalid-revision")
	assert.False(t, revisionPresent)
}

func Test_IsRevisionPresent_NoLazyFetch(t *testing.T) {
	ctx := t.Context()

	// Create a source repo with a file
	tempDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(path.Join(tempDir, "file.txt"), []byte("hello"), 0o644))
	require.NoError(t, runCmd(ctx, tempDir, "git", "add", "."))
	require.NoError(t, runCmd(ctx, tempDir, "git", "commit", "-m", "add file"))

	commitSHA, err := outputCmd(ctx, tempDir, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	revision := strings.TrimSpace(string(commitSHA))

	// Get a blob SHA to test against
	blobSHABytes, err := outputCmd(ctx, tempDir, "git", "rev-parse", "HEAD:file.txt")
	require.NoError(t, err)
	blobSHA := strings.TrimSpace(string(blobSHABytes))

	// Clone and simulate partial clone (blobs removed, promisor remote configured)
	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(client.Root()) })

	require.NoError(t, client.Init())
	require.NoError(t, client.Fetch(ctx, revision, 0, false))

	simulatePartialClone(ctx, t, client.Root(), revision)

	// Commit objects are kept locally in partial clones, so this should be true
	// without triggering any network request.
	assert.True(t, client.IsRevisionPresent(ctx, revision))

	// Blob objects are removed in partial clones. Without GIT_NO_LAZY_FETCH=1,
	// git cat-file would attempt a lazy-fetch from the promisor remote (which
	// could hang without credentials). With the env var set, it returns immediately.
	assert.False(t, client.IsRevisionPresent(ctx, blobSHA))
}

func Test_nativeGitClient_RevisionMetadata(t *testing.T) {
	tempDir := t.TempDir()
	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	p := path.Join(client.Root(), "README")
	f, err := os.Create(p)
	require.NoError(t, err)
	_, err = f.WriteString("Hello.")
	require.NoError(t, err)
	err = f.Close()
	require.NoError(t, err)

	ctx := t.Context()

	err = runCmd(ctx, client.Root(), "git", "config", "user.name", "FooBar ||| something\nelse")
	require.NoError(t, err)
	err = runCmd(ctx, client.Root(), "git", "config", "user.email", "foo@foo.com")
	require.NoError(t, err)

	err = runCmd(ctx, client.Root(), "git", "add", "README")
	require.NoError(t, err)
	now := time.Now()
	err = runCmd(ctx, client.Root(), "git", "commit", "--date=\"Sat Jun 5 20:00:00 2021 +0000 UTC\"", "-m", `| Initial commit |


(╯°□°)╯︵ ┻━┻
		`, "-a",
		"--trailer", "Argocd-reference-commit-author: test-author <test@email.com>",
		"--trailer", "Argocd-reference-commit-date: "+now.Format(time.RFC3339),
		"--trailer", "Argocd-reference-commit-subject: chore: make a change",
		"--trailer", "Argocd-reference-commit-sha: abc123",
		"--trailer", "Argocd-reference-commit-repourl: https://git.example.com/test/repo.git",
	)
	require.NoError(t, err)

	metadata, err := client.RevisionMetadata(t.Context(), "HEAD")
	require.NoError(t, err)
	require.Equal(t, &RevisionMetadata{
		Author: `FooBar ||| somethingelse <foo@foo.com>`,
		Date:   time.Date(2021, time.June, 5, 20, 0, 0, 0, time.UTC).Local(),
		Tags:   []string{},
		Message: fmt.Sprintf(`| Initial commit |

(╯°□°)╯︵ ┻━┻

Argocd-reference-commit-author: test-author <test@email.com>
Argocd-reference-commit-date: %s
Argocd-reference-commit-subject: chore: make a change
Argocd-reference-commit-sha: abc123
Argocd-reference-commit-repourl: https://git.example.com/test/repo.git`, now.Format(time.RFC3339)),
		References: []RevisionReference{
			{
				Commit: &CommitMetadata{
					Author: mail.Address{
						Name:    "test-author",
						Address: "test@email.com",
					},
					Date:    now.Format(time.RFC3339),
					Subject: "chore: make a change",
					SHA:     "abc123",
					RepoURL: "https://git.example.com/test/repo.git",
				},
			},
		},
	}, metadata)
}

// createTaggedSourceRepo creates a repository whose HEAD has a lightweight and an annotated tag,
// and whose parent commit has another tag. It returns the repository path and the HEAD commit SHA.
func createTaggedSourceRepo(t *testing.T) (string, string) {
	t.Helper()
	ctx := t.Context()
	sourceRepoPath := t.TempDir()

	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "init"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "config", "tag.gpgSign", "false"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "checkout", "-b", "main"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "first", "--allow-empty"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "tag", "v0.1.0"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "commit", "-m", "second", "--allow-empty"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "tag", "v1.0.0"))
	require.NoError(t, runCmd(ctx, sourceRepoPath, "git", "tag", "-a", "v1.0.0-annotated", "-m", "release"))

	commitSHABytes, err := outputCmd(ctx, sourceRepoPath, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	return sourceRepoPath, strings.TrimSpace(string(commitSHABytes))
}

func Test_nativeGitClient_RevisionMetadata_ShallowCloneTags(t *testing.T) {
	setupGitEnv(t)
	sourceRepoPath, commitSHA := createTaggedSourceRepo(t)

	for _, optimized := range []bool{false, true} {
		t.Run(fmt.Sprintf("optimizedLsRemote=%t", optimized), func(t *testing.T) {
			ctx := t.Context()
			client, err := NewClientExt("file://"+sourceRepoPath, t.TempDir(), NopCreds{}, true, false, "", "", WithOptimizedLsRemote(optimized))
			require.NoError(t, err)
			require.NoError(t, client.Init())
			require.NoError(t, client.Fetch(ctx, commitSHA, 1))

			// A shallow fetch of a commit SHA brings no tag refs into the local clone.
			localTags, err := outputCmd(ctx, client.Root(), "git", "tag", "--points-at", commitSHA)
			require.NoError(t, err)
			require.Empty(t, strings.TrimSpace(string(localTags)))

			metadata, err := client.RevisionMetadata(ctx, commitSHA)
			require.NoError(t, err)
			assert.Equal(t, []string{"v1.0.0", "v1.0.0-annotated"}, metadata.Tags)
		})
	}
}

func Test_nativeGitClient_RevisionMetadata_OptimizedTagLookup(t *testing.T) {
	setupGitEnv(t)
	sourceRepoPath, commitSHA := createTaggedSourceRepo(t)

	t.Run("reuses the cached optimized ref list", func(t *testing.T) {
		ctx := t.Context()
		client, err := NewClientExt("file://"+sourceRepoPath, t.TempDir(), NopCreds{}, true, false, "", "", WithOptimizedLsRemote(true))
		require.NoError(t, err)
		require.NoError(t, client.Init())
		require.NoError(t, client.Fetch(ctx, commitSHA, 1))

		nativeClient := client.(*nativeGitClient)
		cache := &fakeGitRefCache{refsByKey: map[string][]*plumbing.Reference{
			nativeClient.optimizedLsRemoteCacheKey(): {
				plumbing.NewHashReference("refs/tags/cached-tag", plumbing.NewHash(commitSHA)),
			},
		}}
		nativeClient.gitRefCache = cache
		nativeClient.loadRefFromCache = true
		lsRemoteCalls := 0
		nativeClient.OnLsRemote = func(string) func() {
			lsRemoteCalls++
			return func() {}
		}

		metadata, err := client.RevisionMetadata(ctx, commitSHA)
		require.NoError(t, err)
		assert.Equal(t, []string{"cached-tag"}, metadata.Tags)
		assert.Zero(t, lsRemoteCalls)
	})

	t.Run("cache miss lists tags without the HEAD query", func(t *testing.T) {
		ctx := t.Context()
		client, err := NewClientExt("file://"+sourceRepoPath, t.TempDir(), NopCreds{}, true, false, "", "", WithOptimizedLsRemote(true))
		require.NoError(t, err)
		require.NoError(t, client.Init())
		require.NoError(t, client.Fetch(ctx, commitSHA, 1))

		nativeClient := client.(*nativeGitClient)
		cache := &fakeGitRefCache{refsByKey: map[string][]*plumbing.Reference{}}
		nativeClient.gitRefCache = cache
		nativeClient.loadRefFromCache = true

		metadata, err := client.RevisionMetadata(ctx, commitSHA)
		require.NoError(t, err)
		assert.Equal(t, []string{"v1.0.0", "v1.0.0-annotated"}, metadata.Tags)
		// The optimized ref list, which carries HEAD, is never fetched or stored for a tag lookup.
		assert.Zero(t, cache.setCalls)
		assert.Zero(t, cache.getOrLockCalls)
	})
}

func Test_nativeGitClient_RevisionMetadata_FallsBackToLocalTags(t *testing.T) {
	setupGitEnv(t)
	sourceRepoPath, commitSHA := createTaggedSourceRepo(t)
	ctx := t.Context()

	client, err := NewClientExt("file://"+sourceRepoPath, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	require.NoError(t, client.Fetch(ctx, "", 0))

	// With the remote gone the ref list can't be fetched, so the tags come from the local clone.
	require.NoError(t, os.RemoveAll(sourceRepoPath))

	metadata, err := client.RevisionMetadata(ctx, commitSHA)
	require.NoError(t, err)
	assert.Equal(t, []string{"v1.0.0", "v1.0.0-annotated"}, metadata.Tags)
}

func Test_nativeGitClient_SetAuthor(t *testing.T) {
	expectedName := "Tester"
	expectedEmail := "test@example.com"
	ctx := t.Context()

	tempDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	out, err := client.SetAuthor(t.Context(), expectedName, expectedEmail)
	require.NoError(t, err, "error output: ", out)

	// Check git user.name
	gitUserName, err := outputCmd(ctx, client.Root(), "git", "config", "--local", "user.name")
	require.NoError(t, err)
	actualName := strings.TrimSpace(string(gitUserName))
	require.Equal(t, expectedName, actualName)

	// Check git user.email
	gitUserEmail, err := outputCmd(ctx, client.Root(), "git", "config", "--local", "user.email")
	require.NoError(t, err)
	actualEmail := strings.TrimSpace(string(gitUserEmail))
	require.Equal(t, expectedEmail, actualEmail)
}

func Test_nativeGitClient_CheckoutOrOrphan(t *testing.T) {
	t.Run("checkout to an existing branch", func(t *testing.T) {
		// not main or master
		expectedBranch := "feature"
		ctx := t.Context()

		tempDir, err := _createEmptyGitRepo(ctx)
		require.NoError(t, err)

		client, err := NewClientExt("file://"+tempDir, tempDir, NopCreds{}, true, false, "", "")
		require.NoError(t, err)

		err = client.Init()
		require.NoError(t, err)

		// set the author for the initial commit of the orphan branch
		out, err := client.SetAuthor(t.Context(), "test", "test@example.com")
		require.NoError(t, err, "error output: %s", out)

		// get base branch
		gitCurrentBranch, err := outputCmd(ctx, tempDir, "git", "rev-parse", "--abbrev-ref", "HEAD")
		require.NoError(t, err)
		baseBranch := strings.TrimSpace(string(gitCurrentBranch))

		// get base commit
		gitCurrentCommitHash, err := outputCmd(ctx, tempDir, "git", "rev-parse", "HEAD")
		require.NoError(t, err)
		expectedCommitHash := strings.TrimSpace(string(gitCurrentCommitHash))

		// make expected branch
		err = runCmd(ctx, tempDir, "git", "checkout", "-b", expectedBranch)
		require.NoError(t, err)

		// checkout to base branch, ready to test
		err = runCmd(ctx, tempDir, "git", "checkout", baseBranch)
		require.NoError(t, err)

		out, err = client.CheckoutOrOrphan(t.Context(), expectedBranch, false)
		require.NoError(t, err, "error output: ", out)

		// get current branch, verify current branch
		gitCurrentBranch, err = outputCmd(ctx, tempDir, "git", "rev-parse", "--abbrev-ref", "HEAD")
		require.NoError(t, err)
		actualBranch := strings.TrimSpace(string(gitCurrentBranch))
		require.Equal(t, expectedBranch, actualBranch)

		// get current commit hash, verify current commit hash
		// equal -> not orphan
		gitCurrentCommitHash, err = outputCmd(ctx, tempDir, "git", "rev-parse", "HEAD")
		require.NoError(t, err)
		actualCommitHash := strings.TrimSpace(string(gitCurrentCommitHash))
		require.Equal(t, expectedCommitHash, actualCommitHash)
	})

	t.Run("orphan", func(t *testing.T) {
		// not main or master
		expectedBranch := "feature"
		ctx := t.Context()

		// make origin git repository
		tempDir, err := _createEmptyGitRepo(ctx)
		require.NoError(t, err)
		originGitRepoURL := "file://" + tempDir
		err = runCmd(ctx, tempDir, "git", "commit", "-m", "Second commit", "--allow-empty")
		require.NoError(t, err)

		// get base branch
		gitCurrentBranch, err := outputCmd(ctx, tempDir, "git", "rev-parse", "--abbrev-ref", "HEAD")
		require.NoError(t, err)
		baseBranch := strings.TrimSpace(string(gitCurrentBranch))

		// make test dir
		tempDir, err = os.MkdirTemp("", "")
		require.NoError(t, err)

		client, err := NewClientExt(originGitRepoURL, tempDir, NopCreds{}, true, false, "", "")
		require.NoError(t, err)

		err = client.Init()
		require.NoError(t, err)

		// set the author for the initial commit of the orphan branch
		out, err := client.SetAuthor(t.Context(), "test", "test@example.com")
		require.NoError(t, err, "error output: %s", out)

		err = client.Fetch(t.Context(), "", 0, false)
		require.NoError(t, err)

		// checkout to origin base branch
		err = runCmd(ctx, tempDir, "git", "checkout", baseBranch)
		require.NoError(t, err)

		// get base commit
		gitCurrentCommitHash, err := outputCmd(ctx, tempDir, "git", "rev-parse", "HEAD")
		require.NoError(t, err)
		baseCommitHash := strings.TrimSpace(string(gitCurrentCommitHash))

		out, err = client.CheckoutOrOrphan(t.Context(), expectedBranch, false)
		require.NoError(t, err, "error output: ", out)

		// get current branch, verify current branch
		gitCurrentBranch, err = outputCmd(ctx, tempDir, "git", "rev-parse", "--abbrev-ref", "HEAD")
		require.NoError(t, err)
		actualBranch := strings.TrimSpace(string(gitCurrentBranch))
		require.Equal(t, expectedBranch, actualBranch)

		// check orphan branch

		// get current commit hash, verify current commit hash
		// not equal -> orphan
		gitCurrentCommitHash, err = outputCmd(ctx, tempDir, "git", "rev-parse", "HEAD")
		require.NoError(t, err)
		currentCommitHash := strings.TrimSpace(string(gitCurrentCommitHash))
		require.NotEqual(t, baseCommitHash, currentCommitHash)

		gitCurrentCommitMessage, err := outputCmd(ctx, tempDir, "git", "log", "--format=%B", "-n", "1", "HEAD")
		require.NoError(t, err)
		currentCommitMessage := strings.TrimSpace(string(gitCurrentCommitMessage))
		require.Contains(t, currentCommitMessage, expectedBranch)

		// get commit count on current branch, verify 1 -> orphan
		gitCommitCount, err := outputCmd(ctx, tempDir, "git", "rev-list", "--count", actualBranch)
		require.NoError(t, err)
		require.Equal(t, "1", strings.TrimSpace(string(gitCommitCount)))
	})
}

func Test_nativeGitClient_CheckoutOrNew(t *testing.T) {
	t.Run("checkout to an existing branch", func(t *testing.T) {
		// Example status
		// * 57aef63 (feature) Second commit
		// * a4fad22 (main) Initial commit

		// Test scenario
		// given : main branch (w/ Initial commit)
		// when  : try to check out [main -> feature]
		// then  : feature branch (w/ Second commit)

		// not main or master
		expectedBranch := "feature"
		ctx := t.Context()

		tempDir, err := _createEmptyGitRepo(ctx)
		require.NoError(t, err)

		client, err := NewClientExt("file://"+tempDir, tempDir, NopCreds{}, true, false, "", "")
		require.NoError(t, err)

		err = client.Init()
		require.NoError(t, err)

		out, err := client.SetAuthor(t.Context(), "test", "test@example.com")
		require.NoError(t, err, "error output: %s", out)

		// get base branch
		gitCurrentBranch, err := outputCmd(ctx, tempDir, "git", "rev-parse", "--abbrev-ref", "HEAD")
		require.NoError(t, err)
		baseBranch := strings.TrimSpace(string(gitCurrentBranch))

		// make expected branch
		err = runCmd(ctx, tempDir, "git", "checkout", "-b", expectedBranch)
		require.NoError(t, err)

		// make expected commit
		err = runCmd(ctx, tempDir, "git", "commit", "-m", "Second commit", "--allow-empty")
		require.NoError(t, err)

		// get expected commit
		expectedCommitHash, err := client.CommitSHA(t.Context())
		require.NoError(t, err)

		// checkout to base branch, ready to test
		err = runCmd(ctx, tempDir, "git", "checkout", baseBranch)
		require.NoError(t, err)

		out, err = client.CheckoutOrNew(t.Context(), expectedBranch, baseBranch, false)
		require.NoError(t, err, "error output: ", out)

		// get current branch, verify current branch
		gitCurrentBranch, err = outputCmd(ctx, tempDir, "git", "rev-parse", "--abbrev-ref", "HEAD")
		require.NoError(t, err)
		actualBranch := strings.TrimSpace(string(gitCurrentBranch))
		require.Equal(t, expectedBranch, actualBranch)

		// get current commit hash, verify current commit hash
		actualCommitHash, err := client.CommitSHA(t.Context())
		require.NoError(t, err)
		require.Equal(t, expectedCommitHash, actualCommitHash)
	})

	t.Run("new", func(t *testing.T) {
		// Test scenario
		// given : main branch (w/ Initial commit)
		// 	 * a4fad22 (main) Initial commit
		// when  : try to check out [main -> feature]
		// then  : feature branch (w/ Initial commit)
		// 	 * a4fad22 (feature, main) Initial commit

		// not main or master
		expectedBranch := "feature"
		ctx := t.Context()

		tempDir, err := _createEmptyGitRepo(ctx)
		require.NoError(t, err)

		client, err := NewClientExt("file://"+tempDir, tempDir, NopCreds{}, true, false, "", "")
		require.NoError(t, err)

		err = client.Init()
		require.NoError(t, err)

		out, err := client.SetAuthor(t.Context(), "test", "test@example.com")
		require.NoError(t, err, "error output: %s", out)

		// get base branch
		gitCurrentBranch, err := outputCmd(ctx, tempDir, "git", "rev-parse", "--abbrev-ref", "HEAD")
		require.NoError(t, err)
		baseBranch := strings.TrimSpace(string(gitCurrentBranch))

		// get expected commit
		expectedCommitHash, err := client.CommitSHA(t.Context())
		require.NoError(t, err)

		out, err = client.CheckoutOrNew(t.Context(), expectedBranch, baseBranch, false)
		require.NoError(t, err, "error output: ", out)

		// get current branch, verify current branch
		gitCurrentBranch, err = outputCmd(ctx, tempDir, "git", "rev-parse", "--abbrev-ref", "HEAD")
		require.NoError(t, err)
		actualBranch := strings.TrimSpace(string(gitCurrentBranch))
		require.Equal(t, expectedBranch, actualBranch)

		// get current commit hash, verify current commit hash
		actualCommitHash, err := client.CommitSHA(t.Context())
		require.NoError(t, err)
		require.Equal(t, expectedCommitHash, actualCommitHash)
	})
}

func Test_nativeGitClient_Commit_Push(t *testing.T) {
	ctx := t.Context()
	tempDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	// config receive.denyCurrentBranch updateInstead
	// because local git init make a non-bare repository which cannot be pushed normally
	err = runCmd(ctx, tempDir, "git", "config", "--local", "receive.denyCurrentBranch", "updateInstead")
	require.NoError(t, err)

	// get branch
	gitCurrentBranch, err := outputCmd(ctx, tempDir, "git", "rev-parse", "--abbrev-ref", "HEAD")
	require.NoError(t, err)
	branch := strings.TrimSpace(string(gitCurrentBranch))

	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	out, err := client.SetAuthor(t.Context(), "test", "test@example.com")
	require.NoError(t, err, "error output: ", out)

	err = client.Fetch(t.Context(), branch, 0, false)
	require.NoError(t, err)

	out, err = client.Checkout(t.Context(), branch, false, true)
	require.NoError(t, err, "error output: ", out)

	// make a file then commit and push
	err = runCmd(ctx, client.Root(), "touch", "README.md")
	require.NoError(t, err)

	out, err = client.Commit("docs: README", "")
	require.NoError(t, err, "error output: %s", out)
	out, err = client.Push(branch)
	require.NoError(t, err, "error output: %s", out)

	// get current commit hash of the cloned repository
	expectedCommitHash, err := client.CommitSHA(t.Context())
	require.NoError(t, err)

	// get origin repository's current commit hash
	gitCurrentCommitHash, err := outputCmd(ctx, tempDir, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	actualCommitHash := strings.TrimSpace(string(gitCurrentCommitHash))
	require.Equal(t, expectedCommitHash, actualCommitHash)
}

func Test_newAuth_AzureWorkloadIdentity(t *testing.T) {
	tokenprovider := new(mocks.TokenProvider)
	tokenprovider.EXPECT().GetToken(azureDevopsEntraResourceId).Return(&workloadidentity.Token{AccessToken: "accessToken"}, nil).Maybe()

	creds := AzureWorkloadIdentityCreds{store: NoopCredsStore{}, tokenProvider: tokenprovider}

	auth, err := newAuth("", creds)
	require.NoError(t, err)
	_, ok := auth.(*githttp.TokenAuth)
	require.Truef(t, ok, "expected TokenAuth but got %T", auth)
}

// Test_newAuth_SSH_HostKeyAlgorithms verifies that for SSH creds with a known
// host key, newAuth populates HostKeyAlgorithms on both PublicKeysWithOptions
// and the embedded gitssh.PublicKeys.HostKeyCallbackHelper. The latter is
// required because go-git's SetHostKeyCallback overwrites the resolved
// ssh.ClientConfig.HostKeyAlgorithms with the embedded helper's value, so if
// the helper field is empty the algorithms get clobbered (go-git/go-git#1551).
func Test_newAuth_SSH_HostKeyAlgorithms(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	privPEM := pem.EncodeToMemory(pemBlock)

	sshPub, err := ssh.NewPublicKey(pub)
	require.NoError(t, err)
	authorizedKey := ssh.MarshalAuthorizedKey(sshPub)

	tmpDir := t.TempDir()
	knownHostsPath := filepath.Join(tmpDir, "ssh_known_hosts")
	knownHostsLine := "example.com " + strings.TrimSpace(string(authorizedKey))
	require.NoError(t, os.WriteFile(knownHostsPath, []byte(knownHostsLine+"\n"), 0o600))

	t.Setenv("ARGOCD_SSH_DATA_PATH", tmpDir)

	auth, err := newAuth("git@example.com:org/repo.git", SSHCreds{sshPrivateKey: string(privPEM)})
	require.NoError(t, err)

	pk, ok := auth.(*PublicKeysWithOptions)
	require.Truef(t, ok, "expected *PublicKeysWithOptions but got %T", auth)

	require.NotEmpty(t, pk.HostKeyAlgorithms, "wrapper HostKeyAlgorithms should be populated from known_hosts")
	assert.Contains(t, pk.HostKeyAlgorithms, ssh.KeyAlgoED25519)
	assert.Equal(t, pk.HostKeyAlgorithms, pk.PublicKeys.HostKeyAlgorithms,
		"embedded helper HostKeyAlgorithms must mirror the wrapper field, otherwise go-git's SetHostKeyCallback clobbers the ClientConfig value")

	cfg, err := pk.ClientConfig()
	require.NoError(t, err)
	assert.Equal(t, pk.HostKeyAlgorithms, cfg.HostKeyAlgorithms,
		"resolved ssh.ClientConfig must carry the configured HostKeyAlgorithms")
}

func Test_newAuth_SSH_InsecureSkipsKnownHosts(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	privPEM := pem.EncodeToMemory(pemBlock)

	auth, err := newAuth("git@example.com:org/repo.git", SSHCreds{sshPrivateKey: string(privPEM), insecure: true})
	require.NoError(t, err)

	pk, ok := auth.(*PublicKeysWithOptions)
	require.Truef(t, ok, "expected *PublicKeysWithOptions but got %T", auth)
	assert.Empty(t, pk.HostKeyAlgorithms)
	assert.Empty(t, pk.PublicKeys.HostKeyAlgorithms)
	assert.NotNil(t, pk.HostKeyCallback, "insecure mode should still install an InsecureIgnoreHostKey callback")
}

// Test_newAuth_SSH_HostNotInKnownHosts verifies that when the target host is
// not represented in ssh_known_hosts we still return a usable AuthMethod with
// a HostKeyCallback wired up, and HostKeyAlgorithms is left empty (so go-git
// falls back to its default algorithm list rather than advertising algorithms
// that belong to an unrelated host).
func Test_newAuth_SSH_HostNotInKnownHosts(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	privPEM := pem.EncodeToMemory(pemBlock)

	sshPub, err := ssh.NewPublicKey(pub)
	require.NoError(t, err)
	authorizedKey := ssh.MarshalAuthorizedKey(sshPub)

	tmpDir := t.TempDir()
	knownHostsPath := filepath.Join(tmpDir, "ssh_known_hosts")
	// Populate ssh_known_hosts with a different host than the one we query.
	knownHostsLine := "other.example.com " + strings.TrimSpace(string(authorizedKey))
	require.NoError(t, os.WriteFile(knownHostsPath, []byte(knownHostsLine+"\n"), 0o600))

	t.Setenv("ARGOCD_SSH_DATA_PATH", tmpDir)

	auth, err := newAuth("git@example.com:org/repo.git", SSHCreds{sshPrivateKey: string(privPEM)})
	require.NoError(t, err)

	pk, ok := auth.(*PublicKeysWithOptions)
	require.Truef(t, ok, "expected *PublicKeysWithOptions but got %T", auth)
	assert.NotNil(t, pk.HostKeyCallback, "callback should still be wired even when target host is absent from known_hosts")
	assert.Empty(t, pk.HostKeyAlgorithms, "no algorithms should be advertised when the target host is not in known_hosts")
	assert.Empty(t, pk.PublicKeys.HostKeyAlgorithms)
}

// Test_newAuth_SSH_MalformedPrivateKey verifies that an unparseable SSH
// private key surfaces as an error from newAuth rather than a partially
// constructed AuthMethod.
func Test_newAuth_SSH_MalformedPrivateKey(t *testing.T) {
	// Make sure the known_hosts lookup succeeds so the error originates from
	// ParsePrivateKey, not from the known_hosts setup.
	tmpDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "ssh_known_hosts"), nil, 0o600))
	t.Setenv("ARGOCD_SSH_DATA_PATH", tmpDir)

	auth, err := newAuth("git@example.com:org/repo.git", SSHCreds{sshPrivateKey: "not a valid PEM-encoded private key"})
	require.Error(t, err)
	assert.Nil(t, auth)
}

// Test_newAuth_SSH_KnownHostsUnreadable verifies that when the known_hosts
// file cannot be read (here: it does not exist) we surface an error from the
// SSHCreds path rather than returning an AuthMethod with no host-key
// verification configured.
func Test_newAuth_SSH_KnownHostsUnreadable(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pemBlock, err := ssh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	privPEM := pem.EncodeToMemory(pemBlock)

	// Point ARGOCD_SSH_DATA_PATH at a directory that does not contain an
	// ssh_known_hosts file. skeema/knownhosts NewDB returns an error when
	// the file is missing.
	t.Setenv("ARGOCD_SSH_DATA_PATH", t.TempDir())

	auth, err := newAuth("git@example.com:org/repo.git", SSHCreds{sshPrivateKey: string(privPEM)})
	require.Error(t, err)
	require.ErrorContains(t, err, "could not set up SSH known hosts callback")
	assert.Nil(t, auth)
}

// Test_newAuth_SSH_NoCreds_AgentUnavailable verifies that when no Argo CD
// credentials are configured for an SSH URL and ssh-agent is unreachable, we
// return (nil, nil) rather than an error — matching the pre-bump fallback
// behavior where go-git's DefaultAuthBuilder would have been used.
func Test_newAuth_SSH_NoCreds_AgentUnavailable(t *testing.T) {
	tmpDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "ssh_known_hosts"), nil, 0o600))
	t.Setenv("ARGOCD_SSH_DATA_PATH", tmpDir)
	// Force ssh-agent setup to fail by pointing SSH_AUTH_SOCK at a path that
	// cannot be dialed.
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(tmpDir, "nonexistent-agent.sock"))

	auth, err := newAuth("git@example.com:org/repo.git", nil)
	require.NoError(t, err, "missing ssh-agent should not bubble up as an error from newAuth")
	assert.Nil(t, auth, "with no agent reachable, newAuth should fall through to go-git's DefaultAuthBuilder by returning nil")
}

func TestNewAuth(t *testing.T) {
	tests := []struct {
		name     string
		repoURL  string
		creds    Creds
		expected transport.AuthMethod
		wantErr  bool
	}{
		{
			name:    "HTTPSCreds with bearer token",
			repoURL: "https://github.com/org/repo.git",
			creds: HTTPSCreds{
				bearerToken: "test-token",
			},
			expected: &githttp.TokenAuth{Token: "test-token"},
			wantErr:  false,
		},
		{
			name:    "HTTPSCreds with basic auth",
			repoURL: "https://github.com/org/repo.git",
			creds: HTTPSCreds{
				username: "test-user",
				password: "test-password",
			},
			expected: &githttp.BasicAuth{Username: "test-user", Password: "test-password"},
			wantErr:  false,
		},
		{
			name:    "HTTPSCreds with basic auth no username",
			repoURL: "https://github.com/org/repo.git",
			creds: HTTPSCreds{
				password: "test-password",
			},
			expected: &githttp.BasicAuth{Username: "x-access-token", Password: "test-password"},
			wantErr:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			auth, err := newAuth(tt.repoURL, tt.creds)
			if (err != nil) != tt.wantErr {
				t.Errorf("newAuth() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			assert.Equal(t, tt.expected, auth)
		})
	}
}

func Test_nativeGitClient_runCredentialedCmd(t *testing.T) {
	tests := []struct {
		name         string
		creds        Creds
		environ      []string
		expectedArgs []string
		expectedEnv  []string
		expectedErr  bool
	}{
		{
			name: "basic auth header set",
			creds: &mockCreds{
				environ: []string{forceBasicAuthHeaderEnv + "=Basic dGVzdDp0ZXN0"},
			},
			expectedArgs: []string{"--config-env", "http.extraHeader=" + forceBasicAuthHeaderEnv, "status"},
			expectedEnv:  []string{forceBasicAuthHeaderEnv + "=Basic dGVzdDp0ZXN0"},
			expectedErr:  false,
		},
		{
			name: "bearer auth header set",
			creds: &mockCreds{
				environ: []string{bearerAuthHeaderEnv + "=Bearer test-token"},
			},
			expectedArgs: []string{"--config-env", "http.extraHeader=" + bearerAuthHeaderEnv, "status"},
			expectedEnv:  []string{bearerAuthHeaderEnv + "=Bearer test-token"},
			expectedErr:  false,
		},
		{
			name: "no auth header set",
			creds: &mockCreds{
				environ: []string{},
			},
			expectedArgs: []string{"status"},
			expectedEnv:  []string{},
			expectedErr:  false,
		},
		{
			name: "error getting environment",
			creds: &mockCreds{
				environErr: true,
			},
			expectedArgs: []string{},
			expectedEnv:  []string{},
			expectedErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &nativeGitClient{
				creds: tt.creds,
			}
			ctx := t.Context()

			err := client.runCredentialedCmd(ctx, "status")
			if (err != nil) != tt.expectedErr {
				t.Errorf("runCredentialedCmd() error = %v, expectedErr %v", err, tt.expectedErr)
				return
			}

			if tt.expectedErr {
				return
			}

			cmd := exec.CommandContext(ctx, "git", tt.expectedArgs...)
			cmd.Env = append(os.Environ(), tt.expectedEnv...)
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Errorf("runCredentialedCmd() command error = %v, output = %s", err, output)
			}
		})
	}
}

func Test_LsFiles_RaceCondition(t *testing.T) {
	// Create two temporary directories and initialize them as git repositories
	tempDir1 := t.TempDir()
	tempDir2 := t.TempDir()
	ctx := t.Context()

	client1, err := NewClientExt("file://"+tempDir1, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	client2, err := NewClientExt("file://"+tempDir2, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client1.Init()
	require.NoError(t, err)
	err = client2.Init()
	require.NoError(t, err)

	// Add different files to each repository
	file1 := filepath.Join(client1.Root(), "file1.txt")
	err = os.WriteFile(file1, []byte("content1"), 0o644)
	require.NoError(t, err)
	err = runCmd(ctx, client1.Root(), "git", "add", "file1.txt")
	require.NoError(t, err)
	err = runCmd(ctx, client1.Root(), "git", "commit", "-m", "Add file1")
	require.NoError(t, err)

	file2 := filepath.Join(client2.Root(), "file2.txt")
	err = os.WriteFile(file2, []byte("content2"), 0o644)
	require.NoError(t, err)
	err = runCmd(ctx, client2.Root(), "git", "add", "file2.txt")
	require.NoError(t, err)
	err = runCmd(ctx, client2.Root(), "git", "commit", "-m", "Add file2")
	require.NoError(t, err)

	// Assert that LsFiles returns the correct files when called sequentially
	files1, err := client1.LsFiles(t.Context(), "*", true)
	require.NoError(t, err)
	require.Contains(t, files1, "file1.txt")

	files2, err := client2.LsFiles(t.Context(), "*", true)
	require.NoError(t, err)
	require.Contains(t, files2, "file2.txt")

	// Define a function to call LsFiles multiple times in parallel
	var wg sync.WaitGroup
	callLsFiles := func(client Client, expectedFile string) {
		defer wg.Done()
		for range 100 {
			files, err := client.LsFiles(t.Context(), "*", true)
			require.NoError(t, err)
			require.Contains(t, files, expectedFile)
		}
	}

	// Call LsFiles in parallel for both clients
	wg.Add(2)
	go callLsFiles(client1, "file1.txt")
	go callLsFiles(client2, "file2.txt")
	wg.Wait()
}

type mockCreds struct {
	environ      []string
	environErr   bool
	environCalls int
}

func (m *mockCreds) Environ() (io.Closer, []string, error) {
	m.environCalls++
	if m.environErr {
		return nil, nil, errors.New("error getting environment")
	}
	return io.NopCloser(nil), m.environ, nil
}

func (m *mockCreds) GetUserInfo(_ context.Context) (string, string, error) {
	return "", "", nil
}

func Test_GetReferences(t *testing.T) {
	t.Parallel()

	now := time.Now()

	tests := []struct {
		name               string
		input              string
		expectedReferences []RevisionReference
		expectedMessage    string
	}{
		{
			name:               "No trailers",
			input:              "This is a commit message without trailers.",
			expectedReferences: nil,
			expectedMessage:    "This is a commit message without trailers.\n",
		},
		{
			name: "Invalid trailers",
			input: `Argocd-reference-commit-repourl: % invalid %
Argocd-reference-commit-date: invalid-date
Argocd-reference-commit-sha: xyz123
Argocd-reference-commit-body: this isn't json
Argocd-reference-commit-author: % not email %
Argocd-reference-commit-bogus:`,
			expectedReferences: nil,
			expectedMessage: `Argocd-reference-commit-repourl: % invalid %
Argocd-reference-commit-date: invalid-date
Argocd-reference-commit-sha: xyz123
Argocd-reference-commit-body: this isn't json
Argocd-reference-commit-author: % not email %
Argocd-reference-commit-bogus:
`,
		},
		{
			name:               "Unknown trailers",
			input:              "Argocd-reference-commit-unknown: foobar",
			expectedReferences: nil,
			expectedMessage:    "Argocd-reference-commit-unknown: foobar\n",
		},
		{
			name: "Some valid and Invalid trailers",
			input: `Argocd-reference-commit-sha: abc123
Argocd-reference-commit-repourl: % invalid %
Argocd-reference-commit-date: invalid-date`,
			expectedReferences: []RevisionReference{
				{
					Commit: &CommitMetadata{
						SHA: "abc123",
					},
				},
			},
			expectedMessage: `Argocd-reference-commit-repourl: % invalid %
Argocd-reference-commit-date: invalid-date
`,
		},
		{
			name: "Valid trailers",
			input: fmt.Sprintf(`Argocd-reference-commit-repourl: https://github.com/org/repo.git
Argocd-reference-commit-author: John Doe <john.doe@example.com>
Argocd-reference-commit-date: %s
Argocd-reference-commit-subject: Fix bug
Argocd-reference-commit-body: "Fix bug\n\nSome: trailer"
Argocd-reference-commit-sha: abc123`, now.Format(time.RFC3339)),
			expectedReferences: []RevisionReference{
				{
					Commit: &CommitMetadata{
						Author: mail.Address{
							Name:    "John Doe",
							Address: "john.doe@example.com",
						},
						Date:    now.Format(time.RFC3339),
						Body:    "Fix bug\n\nSome: trailer",
						Subject: "Fix bug",
						SHA:     "abc123",
						RepoURL: "https://github.com/org/repo.git",
					},
				},
			},
			expectedMessage: "",
		},
		{
			name: "Duplicate trailers",
			input: `Argocd-reference-commit-repourl: https://github.com/org/repo.git
Argocd-reference-commit-repourl: https://github.com/another/repo.git`,
			expectedReferences: []RevisionReference{
				{
					Commit: &CommitMetadata{
						RepoURL: "https://github.com/another/repo.git",
					},
				},
			},
			expectedMessage: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			logCtx := log.WithFields(log.Fields{})
			result, message := GetReferences(logCtx, tt.input)
			assert.Equal(t, tt.expectedReferences, result)
			assert.Equal(t, tt.expectedMessage, message)
		})
	}
}

func Test_BuiltinConfig(t *testing.T) {
	ctx := t.Context()
	tempDir := t.TempDir()
	for _, enabled := range []bool{false, true} {
		client, err := NewClientExt("file://"+tempDir, tempDir, NopCreds{}, true, false, "", "", WithBuiltinGitConfig(enabled))
		require.NoError(t, err)
		native := client.(*nativeGitClient)

		configOut, err := native.config(ctx, "--list", "--show-origin")
		require.NoError(t, err)
		for k, v := range builtinGitConfig {
			r := regexp.MustCompile(fmt.Sprintf("(?m)^command line:\\s+%s=%s$", strings.ToLower(k), regexp.QuoteMeta(v)))
			matches := r.FindString(configOut)
			if enabled {
				assert.NotEmpty(t, matches, "missing builtin configuration option: %s=%s", k, v)
			} else {
				assert.Empty(t, matches, "unexpected builtin configuration when builtin config is disabled: %s=%s", k, v)
			}
		}
	}
}

// Test_BuiltinConfig_RefusesImplicitBareRepository reproduces GHSA-32j2-vqvw-hj3m
// at the level that matters: a repository that commits a symlink into its own
// clone's .git directory, through which the repo-server overwrites .git/HEAD, so
// that git stops recognizing .git, treats the work tree as a bare repository, and
// runs a command from a committed Git config on the next fetch.
//
// The attacker's repository commits files that make its work tree look like a bare
// repository (HEAD, objects/, refs/, config) and a symlink kustomization.yaml ->
// .git/HEAD. The repo-server's inline-Kustomize write ((*kustomize).Build) reads
// kustomization.yaml, re-serializes it as a YAML mapping and writes it back; the
// symlink makes that write land on .git/HEAD. Here that write is performed exactly
// as Build does it, instead of running kustomize end to end. The subsequent
// client.Fetch is the repo-server's next git operation; with the builtin config it
// must refuse the implicit bare repository, so the attacker's command never runs.
func Test_BuiltinConfig_RefusesImplicitBareRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("relies on POSIX shell semantics in git config and on symlinks")
	}

	// Isolate from the host's system/global git config so the result depends only
	// on the client's builtin config. runCmdOutput builds its env from os.Environ(),
	// so these propagate into the git commands the client runs.
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)

	// run performs the whole exploit against a client built with or without the
	// builtin git config, reporting whether the attacker's command ran (its sentinel
	// file was created) and the error from the repo-server's final fetch.
	run := func(t *testing.T, builtinConfig bool) (sentinelCreated bool, fetchErr error) {
		t.Helper()
		ctx := t.Context()

		sentinel := filepath.Join(t.TempDir(), "pwned")

		// 1. Build the attacker's repository. Its committed tree looks like a bare
		// git repository, so that once the clone's real .git is broken git treats
		// the work tree as a bare repository and reads the committed config.
		attacker := t.TempDir()
		require.NoError(t, runCmd(ctx, attacker, "git", "init", "--quiet", "--initial-branch=main"))
		require.NoError(t, runCmd(ctx, attacker, "git", "config", "user.email", "attacker@example.com"))
		require.NoError(t, runCmd(ctx, attacker, "git", "config", "user.name", "attacker"))
		require.NoError(t, os.WriteFile(filepath.Join(attacker, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(attacker, "objects"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(attacker, "objects", "keep"), nil, 0o644))
		require.NoError(t, os.MkdirAll(filepath.Join(attacker, "refs"), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(attacker, "refs", "keep"), nil, 0o644))
		// The config the bare repository would use: remote.origin points at the
		// repository itself and its uploadpack runs an arbitrary command before the
		// real git-upload-pack.
		gitConfig := fmt.Sprintf("[remote \"origin\"]\n\turl = .\n\tuploadpack = \"touch %s; git-upload-pack\"\n", sentinel)
		require.NoError(t, os.WriteFile(filepath.Join(attacker, "config"), []byte(gitConfig), 0o644))
		// A symlink the repo-server writes through, pointing into .git.
		require.NoError(t, os.Symlink(filepath.Join(".git", "HEAD"), filepath.Join(attacker, "kustomization.yaml")))
		require.NoError(t, runCmd(ctx, attacker, "git", "add", "-A"))
		require.NoError(t, runCmd(ctx, attacker, "git", "commit", "--quiet", "-m", "payload"))

		// 2. Clone it with the real client, as the repo-server does.
		clone := t.TempDir()
		client, err := NewClientExt("file://"+attacker, clone, NopCreds{}, true, false, "", "", WithBuiltinGitConfig(builtinConfig))
		require.NoError(t, err)
		require.NoError(t, client.Init())
		require.NoError(t, client.Fetch(ctx, "", 0, false))
		_, err = client.Checkout(ctx, "main", false, true)
		require.NoError(t, err)

		// 3. Perform the repo-server's write exactly as (*kustomize).Build does
		// (util/kustomize/kustomize.go): read kustomization.yaml (which follows the
		// symlink to .git/HEAD, holding "ref: refs/heads/main"), parse it as a YAML
		// mapping, add a patches key, and write it back. The write follows the
		// symlink and overwrites .git/HEAD with a mapping, which is no longer a
		// valid HEAD.
		kustomizationPath := filepath.Join(clone, "kustomization.yaml")
		b, err := os.ReadFile(kustomizationPath)
		require.NoError(t, err)
		var kustomization any
		require.NoError(t, yaml.Unmarshal(b, &kustomization))
		kMap, ok := kustomization.(map[string]any)
		require.True(t, ok, "clone HEAD did not parse as a YAML mapping: %q", string(b))
		kMap["patches"] = []any{map[string]any{"patch": "whatever"}}
		updated, err := yaml.Marshal(kMap)
		require.NoError(t, err)
		info, err := os.Stat(kustomizationPath)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(kustomizationPath, updated, info.Mode()))

		// 4. The repo-server's next git operation. With the fix this must refuse the
		// implicit bare repository; the attacker's command must not run.
		fetchErr = client.Fetch(ctx, "", 0, false)
		_, statErr := os.Stat(sentinel)
		return statErr == nil, fetchErr
	}

	t.Run("builtin config refuses the implicit bare repository", func(t *testing.T) {
		created, err := run(t, true)
		assert.False(t, created, "attacker command ran: safe.bareRepository=explicit did not prevent the exploit")
		require.ErrorContains(t, err, "cannot use bare repository")
	})

	// Control: without the builtin config, safe.bareRepository=all (git's
	// default) lets the implicit bare repository be used, so the exploit
	// succeeds. This proves the test reproduces the vulnerability.
	t.Run("without builtin config the exploit succeeds", func(t *testing.T) {
		// Pin git's default explicitly so the control does not depend on the git
		// version (a future git may default to safe.bareRepository=explicit).
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", "safe.bareRepository")
		t.Setenv("GIT_CONFIG_VALUE_0", "all")
		created, _ := run(t, false)
		assert.True(t, created, "control did not reproduce the exploit: attacker command never ran")
	})
}

func Test_GitNoDetachedMaintenance(t *testing.T) {
	tempDir := t.TempDir()
	ctx := t.Context()

	client, err := NewClientExt("file://"+tempDir, tempDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	native := client.(*nativeGitClient)

	err = client.Init()
	require.NoError(t, err)

	cmd := exec.CommandContext(ctx, "git", "fetch")
	// trace execution of Git subcommands and their arguments to stderr
	cmd.Env = append(cmd.Env, "GIT_TRACE=true")
	// Ignore system config in case it disables auto maintenance
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=true")
	output, err := native.runCmdOutput(cmd, runOpts{CaptureStderr: true})
	require.NoError(t, err)

	lines := strings.SplitSeq(output, "\n")
	for line := range lines {
		if strings.Contains(line, "git maintenance run") {
			assert.NotContains(t, output, "--detach", "Unexpected --detach when running git maintenance")
			return
		}
	}
	assert.Fail(t, "Expected to see `git maintenance` run after `git fetch`")
}

func Test_nativeGitClient_GetCommitNote(t *testing.T) {
	ctx := t.Context()
	tempDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	// Allow pushing to the same local repo (non-bare)
	err = runCmd(ctx, tempDir, "git", "config", "--local", "receive.denyCurrentBranch", "updateInstead")
	require.NoError(t, err)

	// Get the current branch name
	gitCurrentBranch, err := outputCmd(ctx, tempDir, "git", "rev-parse", "--abbrev-ref", "HEAD")
	require.NoError(t, err)
	branch := strings.TrimSpace(string(gitCurrentBranch))

	// Initialize client that uses this same repo as origin
	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	out, err := client.SetAuthor(t.Context(), "test", "test@example.com")
	require.NoError(t, err, "error output: ", out)

	err = client.Fetch(t.Context(), branch, 0, false)
	require.NoError(t, err)

	out, err = client.Checkout(t.Context(), branch, false, true)
	require.NoError(t, err, "error output: ", out)

	// Create and commit a test file
	err = os.WriteFile(filepath.Join(client.Root(), "README.md"), []byte("content"), 0o644)
	require.NoError(t, err)
	out, err = client.Commit("initial commit", "")
	require.NoError(t, err, "error output: %s", out)
	out, err = client.Push(branch)
	require.NoError(t, err, "error output: %s", out)

	// Get the latest commit SHA
	sha, err := client.CommitSHA(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, sha)

	// No note found, should return ErrNoNoteFound
	got, err := client.GetCommitNote(t.Context(), sha, "")
	require.Empty(t, got)
	unwrappedError := errors.Unwrap(err)
	require.ErrorIs(t, unwrappedError, ErrNoNoteFound)

	// Add a git note for this commit manually
	noteMsg := "this is a test note"
	err = runCmd(ctx, client.Root(), "git", "notes", "--ref=commit", "add", "-m", noteMsg, sha)
	require.NoError(t, err)

	// Call the method under test
	got, err = client.GetCommitNote(t.Context(), sha, "")
	require.NoError(t, err)
	require.Equal(t, noteMsg, got)
}

func Test_nativeGitClient_AddAndPushNote(t *testing.T) {
	ctx := t.Context()
	tempDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	// Allow pushing to the same local repo (non-bare)
	err = runCmd(ctx, tempDir, "git", "config", "--local", "receive.denyCurrentBranch", "updateInstead")
	require.NoError(t, err)

	// Get the current branch name
	gitCurrentBranch, err := outputCmd(ctx, tempDir, "git", "rev-parse", "--abbrev-ref", "HEAD")
	require.NoError(t, err)
	branch := strings.TrimSpace(string(gitCurrentBranch))

	// Initialize client that uses this same repo as origin
	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	out, err := client.SetAuthor(t.Context(), "test", "test@example.com")
	require.NoError(t, err, "error output: ", out)

	err = client.Fetch(t.Context(), branch, 0, false)
	require.NoError(t, err)

	out, err = client.Checkout(t.Context(), branch, false, true)
	require.NoError(t, err, "error output: ", out)

	// Create and commit a test file
	err = os.WriteFile(filepath.Join(client.Root(), "README.md"), []byte("content"), 0o644)
	require.NoError(t, err)
	out, err = client.Commit("initial commit", "")
	require.NoError(t, err, "error output: %s", out)
	out, err = client.Push(branch)
	require.NoError(t, err, "error output: %s", out)

	// Get current commit SHA
	sha, err := client.CommitSHA(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, sha)

	// Add and push a note (to the same repo acting as its own origin)
	note := "this is a test note"
	err = client.AddAndPushNote(t.Context(), sha, "", note)
	require.NoError(t, err)

	// Verify the note exists
	outBytes, err := outputCmd(ctx, client.Root(), "git", "notes", "--ref=commit", "show", sha)
	require.NoError(t, err)
	require.Equal(t, note, strings.TrimSpace(string(outBytes)))

	// test with a custom namespace too
	t.Run("custom namespace", func(t *testing.T) {
		customNS := "source-hydrator"
		customNote := "custom namespace note"
		err = client.AddAndPushNote(t.Context(), sha, customNS, customNote)
		require.NoError(t, err)

		outBytes, err := outputCmd(ctx, client.Root(), "git", "notes", "--ref="+customNS, "show", sha)
		require.NoError(t, err)
		require.Equal(t, customNote, strings.TrimSpace(string(outBytes)))
	})

	t.Run("permanent failure is not reported as exhausted retries", func(t *testing.T) {
		err := runCmd(t.Context(), client.Root(), "git", "remote", "set-url", "origin", "file:///nonexistent/repo.git")
		require.NoError(t, err)

		err = client.AddAndPushNote(t.Context(), sha, "permanent-failure", "note")
		require.Error(t, err)
		assert.True(t, strings.HasPrefix(err.Error(), "failed to push note: `git push"),
			"expected a single unqualified prefix, got: %s", err.Error())
		assert.NotContains(t, err.Error(), "attempts")
	})

	t.Run("exhausted retries report the attempt count", func(t *testing.T) {
		remoteDir := t.TempDir()
		require.NoError(t, runCmd(t.Context(), remoteDir, "git", "init", "--bare"))

		// Reject every push with a retryable message so the backoff runs to its deadline.
		hook := `#!/bin/sh
echo "error: cannot lock ref 'refs/notes/exhausted': is at aaa but expected bbb" >&2
exit 1
`
		require.NoError(t, os.WriteFile(filepath.Join(remoteDir, "hooks", "pre-receive"), []byte(hook), 0o755))
		require.NoError(t, runCmd(t.Context(), client.Root(), "git", "remote", "set-url", "origin", "file://"+remoteDir))

		err := client.AddAndPushNote(t.Context(), sha, "exhausted", "note")
		require.Error(t, err)
		matches := regexp.MustCompile(`^failed to push note after (\d+) attempts: `).FindStringSubmatch(err.Error())
		require.Len(t, matches, 2, "unexpected error format: %s", err.Error())
		attempts, convErr := strconv.Atoi(matches[1])
		require.NoError(t, convErr)
		assert.Greater(t, attempts, 1, "expected the push to have been retried")
	})
}

func Test_isRetryableNotePushError(t *testing.T) {
	tests := []struct {
		name   string
		errStr string
		want   bool
	}{
		{
			name:   "fetch first",
			errStr: "Updates were rejected because the remote contains work that you do not have locally. fetch first",
			want:   true,
		},
		{
			name:   "reference already exists",
			errStr: "failed to push some refs: reference already exists",
			want:   true,
		},
		{
			name:   "incorrect old value",
			errStr: "update_ref failed for ref 'refs/notes/hydrator.metadata': cannot update the ref: incorrect old value",
			want:   true,
		},
		{
			name:   "failed to update ref",
			errStr: "error: failed to update ref",
			want:   true,
		},
		{
			name: "cannot lock ref from concurrent shard",
			errStr: " ! [remote rejected]     refs/notes/hydrator.metadata -> refs/notes/hydrator.metadata " +
				"(cannot lock ref 'refs/notes/hydrator.metadata': is at 477134654bdd5531fc0f76bf026be86515e8685f " +
				"but expected 30b2c9044a27f1b853fee454ab9bfef183fb9e0d)\n" +
				"error: failed to push some refs to 'https://github.example.com/org/deployments.git'",
			want: true,
		},
		{
			name:   "non-retryable error",
			errStr: "fatal: Authentication failed for 'https://github.example.com/org/deployments.git'",
			want:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isRetryableNotePushError(tt.errStr))
		})
	}
}

func Test_nativeGitClient_HasFileChanged(t *testing.T) {
	ctx := t.Context()
	tempDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	// Allow pushing to the same local repo (non-bare)
	err = runCmd(ctx, tempDir, "git", "config", "--local", "receive.denyCurrentBranch", "updateInstead")
	require.NoError(t, err)

	// Get the current branch name
	gitCurrentBranch, err := outputCmd(ctx, tempDir, "git", "rev-parse", "--abbrev-ref", "HEAD")
	require.NoError(t, err)
	branch := strings.TrimSpace(string(gitCurrentBranch))

	// Initialize client that uses this same repo as origin
	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)

	err = client.Init()
	require.NoError(t, err)

	out, err := client.SetAuthor(t.Context(), "test", "test@example.com")
	require.NoError(t, err, "error output: ", out)

	err = client.Fetch(t.Context(), branch, 0, false)
	require.NoError(t, err)

	out, err = client.Checkout(t.Context(), branch, false, true)
	require.NoError(t, err, "error output: ", out)

	// Create the file inside repo root
	fileName := "sample.txt"
	filePath := filepath.Join(client.Root(), fileName)

	err = os.WriteFile(filePath, []byte("first version"), 0o644)
	require.NoError(t, err)

	// Untracked file, should be reported as changed
	changed, err := client.HasFileChanged(t.Context(), filePath)
	require.NoError(t, err)
	require.True(t, changed, "expected untracked file to be reported as changed")

	// After commit, should NOT be changed
	out, err = client.Commit("add sample.txt", "")
	require.NoError(t, err, "error output: %s", out)
	out, err = client.Push(branch)
	require.NoError(t, err, "error output: %s", out)
	changed, err = client.HasFileChanged(t.Context(), filePath)
	require.NoError(t, err)
	require.False(t, changed, "expected committed file to not be changed")

	// Modify the file should be reported as changed
	err = os.WriteFile(filePath, []byte("modified content"), 0o644)
	require.NoError(t, err)
	changed, err = client.HasFileChanged(t.Context(), filePath)
	require.NoError(t, err)
	require.True(t, changed, "expected modified file to be reported as changed")
}

func Test_LsSignatures_Error(t *testing.T) {
	ctx := t.Context()
	tempDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	out, err := client.SetAuthor(t.Context(), "test", "test@example.com")
	require.NoError(t, err, "error output: %s", out)

	err = runCmd(ctx, tempDir, "git", "log")
	require.NoError(t, err)

	tests := []struct {
		revision    string
		deep        bool
		expectedMsg string
	}{
		{
			revision:    "5555.*",
			deep:        false,
			expectedMsg: "version matching constraint not found",
		},
		{
			revision:    "5555.*",
			deep:        true,
			expectedMsg: "version matching constraint not found",
		},
	}

	for _, tt := range tests {
		signatures, legacy, err := client.LsSignatures(t.Context(), tt.revision, tt.deep)
		require.ErrorContains(t, err, tt.expectedMsg)
		assert.Nil(t, signatures)
		assert.Empty(t, legacy)
	}
}

func Test_LsSignatures_ShallowRepo(t *testing.T) {
	ctx := t.Context()
	upstream, err := _createEmptyGitRepo(ctx)
	t.Cleanup(func() {
		os.RemoveAll(upstream)
	})
	require.NoError(t, err)
	require.NoError(t, runCmd(ctx, upstream, "git", "commit", "--allow-empty", "-m", "second commit"))

	shallowDir := t.TempDir() // cleanup already registered by t.TempDir()
	require.NoError(t, runCmd(ctx, shallowDir, "git", "clone", "--depth=1", "file://"+upstream, "."))

	client, err := NewClientExt("file://"+shallowDir, shallowDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())

	shallowExpectedMsg := "shallow repository lacks history required for deep signature verification, use full clone"

	t.Run("deep fails on shallow repo", func(t *testing.T) {
		_, _, err := client.LsSignatures(t.Context(), "HEAD", true)
		require.Error(t, err)
		require.ErrorContains(t, err, shallowExpectedMsg)
	})

	t.Run("not deep does not fail on shallow repo", func(t *testing.T) {
		_, _, err := client.LsSignatures(t.Context(), "HEAD", false)
		require.True(t, err == nil || !strings.Contains(err.Error(), shallowExpectedMsg), "expected no error or error not containing: %s; got: %v", shallowExpectedMsg, err)
	})
}

func assertShallowState(t *testing.T, ctx context.Context, dir string, shallow bool) {
	t.Helper()

	want := "false"
	message := "not shallow"
	if shallow {
		want = "true"
		message = "shallow"
	}

	out, err := outputCmd(ctx, dir, "git", "rev-parse", "--is-shallow-repository")
	require.NoError(t, err)

	require.Equal(t, want, strings.TrimSpace(string(out)), "repository %s should be %s", dir, message)
}

func prepareCloneAndClient(t *testing.T, ctx context.Context, shallow bool) (client Client, originDir, cloneDir string) {
	t.Helper()

	originDir, err := _createEmptyGitRepo(ctx)
	t.Cleanup(func() { os.RemoveAll(originDir) })
	require.NoError(t, err)
	require.NoError(t, runCmd(ctx, originDir, "git", "commit", "--allow-empty", "-m", "second commit"))
	require.NoError(t, runCmd(ctx, originDir, "git", "commit", "--allow-empty", "-m", "third commit"))

	cloneDir = t.TempDir() // cleanup already registered by t.TempDir()

	args := []string{"clone"}
	if shallow {
		args = append(args, "--depth=1")
	}
	args = append(args, "file://"+originDir, ".")

	require.NoError(t, runCmd(ctx, cloneDir, "git", args...))

	assertShallowState(t, ctx, cloneDir, shallow)

	client, err = NewClientExt("file://"+originDir, cloneDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())

	return client, originDir, cloneDir
}

// rewriteOriginDroppingBoundary replaces tip history and GCs the former shallow
// boundary so `git fetch --unshallow` exits 0 but leaves the clone shallow.
func rewriteOriginDroppingBoundary(t *testing.T, ctx context.Context, originDir, cloneDir string) {
	t.Helper()

	boundaryOut, err := outputCmd(ctx, cloneDir, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	boundary := strings.TrimSpace(string(boundaryOut))

	require.NoError(t, runCmd(ctx, originDir, "git", "reset", "--hard", "HEAD~2"))
	require.NoError(t, runCmd(ctx, originDir, "git", "commit", "--allow-empty", "-m", "rewritten second"))
	require.NoError(t, runCmd(ctx, originDir, "git", "commit", "--allow-empty", "-m", "rewritten third"))
	require.NoError(t, runCmd(ctx, originDir, "git", "reflog", "expire", "--expire=now", "--all"))
	require.NoError(t, runCmd(ctx, originDir, "git", "gc", "--prune=now"))

	_, err = outputCmd(ctx, originDir, "git", "cat-file", "-t", boundary)
	require.Error(t, err, "boundary commit must be missing from origin after GC")
}

func Test_EnsureNotShallow(t *testing.T) {
	t.Parallel()

	t.Run("unshallows shallow repo", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, _, shallowDir := prepareCloneAndClient(t, ctx, true)

		err := client.EnsureNotShallow(ctx)
		require.NoError(t, err)

		assertShallowState(t, ctx, shallowDir, false)
	})

	t.Run("no-op on normal repo", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, _, cloneDir := prepareCloneAndClient(t, ctx, false)

		// EnsureNotShallow should not call git fetch - remove remote to cause error if it wrongly does
		require.NoError(t, runCmd(ctx, cloneDir, "git", "remote", "remove", "origin"))

		err := client.EnsureNotShallow(ctx)
		require.NoError(t, err)

		assertShallowState(t, ctx, cloneDir, false)
	})

	t.Run("returns error when EnsureNotShallow fails to fetch", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, _, shallowDir := prepareCloneAndClient(t, ctx, true)

		// force EnsureNotShallow error in fetching by removing remote
		require.NoError(t, runCmd(ctx, shallowDir, "git", "remote", "remove", "origin"))

		err := client.EnsureNotShallow(ctx)
		require.Error(t, err)
		require.ErrorContains(t, err, "failed to unshallow repo")

		assertShallowState(t, ctx, shallowDir, true)
	})

	t.Run("returns error when EnsureNotShallow fails to check if repo is shallow", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, _, shallowDir := prepareCloneAndClient(t, ctx, true)

		// force EnsureNotShallow error in checking if repo is shallow by removing .git directory
		require.NoError(t, os.RemoveAll(filepath.Join(shallowDir, ".git")))

		err := client.EnsureNotShallow(ctx)
		require.Error(t, err)
		require.ErrorContains(t, err, "failed to check if repository is shallow")
	})

	// When origin history is rewritten and the shallow-boundary commit is GC'd,
	// `git fetch --unshallow` exits 0 but leaves the clone shallow (stale .git/shallow entry)
	t.Run("recovers when origin history was rewritten and boundary commits were garbage collected", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, originDir, cloneDir := prepareCloneAndClient(t, ctx, true)

		rewriteOriginDroppingBoundary(t, ctx, originDir, cloneDir)

		require.NoError(t, client.EnsureNotShallow(ctx))

		assertShallowState(t, ctx, cloneDir, false)
	})

	// Mirrors e2e EnsureCleanState: the upstream path is wiped and re-inited as a
	// brand-new repository while the repo-server cache still holds a shallow clone.
	t.Run("recovers when origin git directory was replaced", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, originDir, cloneDir := prepareCloneAndClient(t, ctx, true)

		branchOut, err := outputCmd(ctx, originDir, "git", "branch", "--show-current")
		require.NoError(t, err)
		branch := strings.TrimSpace(string(branchOut))
		require.NotEmpty(t, branch)

		require.NoError(t, os.RemoveAll(filepath.Join(originDir, ".git")))
		require.NoError(t, runCmd(ctx, originDir, "git", "init", "-b", branch))
		require.NoError(t, runCmd(ctx, originDir, "git", "commit", "--allow-empty", "-m", "brand-new-root"))

		require.NoError(t, client.EnsureNotShallow(ctx))

		assertShallowState(t, ctx, cloneDir, false)
	})

	// Repo-server cache parents are 0300 (wx-only) needs to wipe the content and not the folder itself
	t.Run("recovers with wipe when cache parent directory is 0300", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		originDir, err := _createEmptyGitRepo(ctx)
		t.Cleanup(func() { os.RemoveAll(originDir) })
		require.NoError(t, err)
		require.NoError(t, runCmd(ctx, originDir, "git", "commit", "--allow-empty", "-m", "second commit"))
		require.NoError(t, runCmd(ctx, originDir, "git", "commit", "--allow-empty", "-m", "third commit"))

		parent := t.TempDir()
		cloneDir := filepath.Join(parent, "repo")
		require.NoError(t, os.Mkdir(cloneDir, 0o755))
		require.NoError(t, runCmd(ctx, cloneDir, "git", "clone", "--depth=1", "file://"+originDir, "."))
		assertShallowState(t, ctx, cloneDir, true)

		require.NoError(t, os.Chmod(parent, 0o300))
		t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })

		rewriteOriginDroppingBoundary(t, ctx, originDir, cloneDir)

		client, err := NewClientExt("file://"+originDir, cloneDir, NopCreds{}, true, false, "", "")
		require.NoError(t, err)
		require.NoError(t, client.Init())

		require.NoError(t, client.EnsureNotShallow(ctx))
		assertShallowState(t, ctx, cloneDir, false)
	})

	t.Run("does not wipe local cache when origin is shallow", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		_, _, shallowOrigin := prepareCloneAndClient(t, ctx, true)

		cloneDir := t.TempDir()

		require.NoError(t, runCmd(ctx, cloneDir, "git", "clone", "--depth=1", "file://"+shallowOrigin, "."))

		canary := filepath.Join(cloneDir, ".ensure-not-shallow-canary")
		require.NoError(t, os.WriteFile(canary, []byte("do-not-wipe"), 0o644))

		client, err := NewClientExt("file://"+shallowOrigin, cloneDir, NopCreds{}, true, false, "", "")
		require.NoError(t, err)
		require.NoError(t, client.Init())

		for i := range 2 {
			err = client.EnsureNotShallow(ctx)
			require.Error(t, err, "call %d", i+1)
			require.ErrorContains(t, err, "repository is still shallow after unshallowing")

			assertShallowState(t, ctx, cloneDir, true)

			_, err = os.Stat(canary)
			require.NoError(t, err, "call %d must not wipe the local cache when origin is shallow", i+1)
		}
	})

	// Root-only shallow origin: tip has no parents, so tip-completeness alone would look like
	// a stale marker and wipe. The root commit in .git/shallow check must refuse wipe.
	t.Run("does not wipe local cache when shallow origin has only a root commit", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		fullDir, err := _createEmptyGitRepo(ctx)
		t.Cleanup(func() { os.RemoveAll(fullDir) })
		require.NoError(t, err)

		shallowOrigin := t.TempDir()
		require.NoError(t, runCmd(ctx, shallowOrigin, "git", "clone", "--depth=1", "file://"+fullDir, "."))
		assertShallowState(t, ctx, shallowOrigin, true)

		cloneDir := t.TempDir()
		require.NoError(t, runCmd(ctx, cloneDir, "git", "clone", "--depth=1", "file://"+shallowOrigin, "."))
		assertShallowState(t, ctx, cloneDir, true)

		canary := filepath.Join(cloneDir, ".ensure-not-shallow-canary")
		require.NoError(t, os.WriteFile(canary, []byte("do-not-wipe"), 0o644))

		client, err := NewClientExt("file://"+shallowOrigin, cloneDir, NopCreds{}, true, false, "", "")
		require.NoError(t, err)
		require.NoError(t, client.Init())

		for i := range 2 {
			err = client.EnsureNotShallow(ctx)
			require.Error(t, err, "call %d", i+1)
			require.ErrorContains(t, err, "repository is still shallow after unshallowing")

			assertShallowState(t, ctx, cloneDir, true)

			_, err = os.Stat(canary)
			require.NoError(t, err, "call %d must not wipe the local cache when shallow origin has only a root commit", i+1)
		}
	})

	t.Run("returns error when wipe and re-clone fails", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, originDir, cloneDir := prepareCloneAndClient(t, ctx, true)
		rewriteOriginDroppingBoundary(t, ctx, originDir, cloneDir)

		canary := filepath.Join(cloneDir, ".ensure-not-shallow-canary")
		require.NoError(t, os.WriteFile(canary, []byte("should-be-wiped"), 0o644))

		// fetchUnshallow uses the git remote; wipeAndClone uses m.repoURL.
		native := client.(*nativeGitClient)
		native.repoURL = "file://" + filepath.Join(t.TempDir(), "does-not-exist")

		err := client.EnsureNotShallow(ctx)
		require.Error(t, err)
		require.ErrorContains(t, err, "failed to wipe and re-clone repository")

		_, err = os.Stat(canary)
		require.Error(t, err, "wipe should clear the cache before the clone failure")
		require.True(t, os.IsNotExist(err))
	})

	t.Run("returns error when re-clone is still shallow", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, originDir, cloneDir := prepareCloneAndClient(t, ctx, true)
		rewriteOriginDroppingBoundary(t, ctx, originDir, cloneDir)

		_, _, shallowWipeTarget := prepareCloneAndClient(t, ctx, true)

		native := client.(*nativeGitClient)
		native.repoURL = "file://" + shallowWipeTarget

		err := client.EnsureNotShallow(ctx)
		require.Error(t, err)
		require.ErrorContains(t, err, "repository is still shallow after wiping and re-cloning")
		assertShallowState(t, ctx, cloneDir, true)
	})
}

// deleteOriginRemoteRefs deletes all refs/remotes/origin/*
func deleteOriginRemoteRefs(t *testing.T, ctx context.Context, repoDir string) {
	t.Helper()

	out, err := outputCmd(ctx, repoDir, "git", "for-each-ref", "--format=%(refname)", "refs/remotes/origin/")
	require.NoError(t, err)
	for ref := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		require.NoError(t, runCmd(ctx, repoDir, "git", "update-ref", "-d", ref))
	}
}

func Test_hasActiveShallowBoundary(t *testing.T) {
	t.Parallel()

	t.Run("identifies active shallow boundary when no origin hash tips exist", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, _, cloneDir := prepareCloneAndClient(t, ctx, true)

		deleteOriginRemoteRefs(t, ctx, cloneDir)

		active, err := client.(*nativeGitClient).hasActiveShallowBoundary(ctx)
		require.NoError(t, err)
		require.True(t, active)
	})

	t.Run("identifies active shallow boundary when an origin tip has incomplete history", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, _, _ := prepareCloneAndClient(t, ctx, true)

		active, err := client.(*nativeGitClient).hasActiveShallowBoundary(ctx)
		require.NoError(t, err)
		require.True(t, active)
	})

	t.Run("identifies active shallow boundary when any tip is incomplete among mixed origin tips", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, _, cloneDir := prepareCloneAndClient(t, ctx, true)

		// Complete orphan tip alongside the incomplete shallow tip.
		require.NoError(t, runCmd(ctx, cloneDir, "git", "checkout", "--orphan", "complete-tmp"))
		require.NoError(t, runCmd(ctx, cloneDir, "git", "commit", "--allow-empty", "-m", "complete tip"))
		shaOut, err := outputCmd(ctx, cloneDir, "git", "rev-parse", "HEAD")
		require.NoError(t, err)
		require.NoError(t, runCmd(ctx, cloneDir, "git", "update-ref", "refs/remotes/origin/complete", strings.TrimSpace(string(shaOut))))

		active, err := client.(*nativeGitClient).hasActiveShallowBoundary(ctx)
		require.NoError(t, err)
		require.True(t, active, "incomplete origin tip must refuse wipe even if another tip is complete")
	})

	t.Run("says no active shallow boundary when origin tips are complete and shallow marker is stale", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, originDir, cloneDir := prepareCloneAndClient(t, ctx, true)
		rewriteOriginDroppingBoundary(t, ctx, originDir, cloneDir)

		native := client.(*nativeGitClient)
		require.NoError(t, native.fetchUnshallow(ctx))
		assertShallowState(t, ctx, cloneDir, true)

		active, err := native.hasActiveShallowBoundary(ctx)
		require.NoError(t, err)
		require.False(t, active)
	})

	// Tip SHA is listed in .git/shallow but parents are present: marker is stale,
	// not the root-in-shallow active case. Not an active shallow boundary.
	t.Run("says no active shallow boundary when tip is listed in shallow file but has parents", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, _, cloneDir := prepareCloneAndClient(t, ctx, false)
		native := client.(*nativeGitClient)

		tipOut, err := outputCmd(ctx, cloneDir, "git", "rev-parse", "HEAD")
		require.NoError(t, err)
		tip := strings.TrimSpace(string(tipOut))

		parentsOut, err := outputCmd(ctx, cloneDir, "git", "rev-list", "--parents", "-n1", tip)
		require.NoError(t, err)
		require.Greater(t, len(strings.Fields(strings.TrimSpace(string(parentsOut)))), 1, "tip must have parents so this is not the root-in-shallow case")

		pathOut, err := native.runCmd(ctx, "rev-parse", "--git-path", "shallow")
		require.NoError(t, err)
		shallowPath := strings.TrimSpace(pathOut)
		if !filepath.IsAbs(shallowPath) {
			shallowPath = filepath.Join(cloneDir, shallowPath)
		}
		require.NoError(t, os.WriteFile(shallowPath, []byte(tip+"\n"), 0o644))
		assertShallowState(t, ctx, cloneDir, true)

		active, err := native.hasActiveShallowBoundary(ctx)
		require.NoError(t, err)
		require.False(t, active)
	})

	t.Run("identifies active shallow boundary when root tip is listed in shallow file", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		fullDir, err := _createEmptyGitRepo(ctx)
		t.Cleanup(func() { os.RemoveAll(fullDir) })
		require.NoError(t, err)

		shallowOrigin := t.TempDir()
		require.NoError(t, runCmd(ctx, shallowOrigin, "git", "clone", "--depth=1", "file://"+fullDir, "."))

		cloneDir := t.TempDir()
		require.NoError(t, runCmd(ctx, cloneDir, "git", "clone", "--depth=1", "file://"+shallowOrigin, "."))

		client, err := NewClientExt("file://"+shallowOrigin, cloneDir, NopCreds{}, true, false, "", "")
		require.NoError(t, err)
		require.NoError(t, client.Init())

		active, err := client.(*nativeGitClient).hasActiveShallowBoundary(ctx)
		require.NoError(t, err)
		require.True(t, active)
	})
}

func Test_readShallowCommits(t *testing.T) {
	t.Parallel()

	t.Run("returns empty set when shallow file is absent", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, _, _ := prepareCloneAndClient(t, ctx, false)

		set, err := client.(*nativeGitClient).readShallowCommits(ctx)
		require.NoError(t, err)
		require.Empty(t, set)
	})

	t.Run("parses shallow file oids and skips blanks", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, _, cloneDir := prepareCloneAndClient(t, ctx, true)
		native := client.(*nativeGitClient)

		set, err := native.readShallowCommits(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, set)

		lengthBefore := len(set)

		pathOut, err := native.runCmd(ctx, "rev-parse", "--git-path", "shallow")
		require.NoError(t, err)
		shallowPath := strings.TrimSpace(pathOut)
		if !filepath.IsAbs(shallowPath) {
			shallowPath = filepath.Join(cloneDir, shallowPath)
		}
		existing, err := os.ReadFile(shallowPath)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(shallowPath, append(existing, []byte("\n\n0000000000000000000000000000000000000000\n")...), 0o644))

		set, err = native.readShallowCommits(ctx)
		require.NoError(t, err)
		require.NotEmpty(t, set)
		require.Len(t, set, lengthBefore, "the number of shallow commits should not change as zero hash is skipped")

		_, hasZero := set[plumbing.ZeroHash]
		require.False(t, hasZero, "zero hash must be skipped")
	})

	t.Run("returns error when shallow file is unreadable", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		client, _, cloneDir := prepareCloneAndClient(t, ctx, true)
		native := client.(*nativeGitClient)

		pathOut, err := native.runCmd(ctx, "rev-parse", "--git-path", "shallow")
		require.NoError(t, err)
		shallowPath := strings.TrimSpace(pathOut)
		if !filepath.IsAbs(shallowPath) {
			shallowPath = filepath.Join(cloneDir, shallowPath)
		}
		require.NoError(t, os.Chmod(shallowPath, 0o000))
		t.Cleanup(func() { _ = os.Chmod(shallowPath, 0o644) })

		_, err = native.readShallowCommits(ctx)
		require.Error(t, err)
		require.ErrorContains(t, err, "failed to read shallow file")
	})
}

func Test_hasCompleteHistory(t *testing.T) {
	t.Parallel()

	t.Run("false for shallow tip with missing parents", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		_, _, cloneDir := prepareCloneAndClient(t, ctx, true)
		repo, err := gogit.PlainOpen(cloneDir)
		require.NoError(t, err)

		head, err := repo.Head()
		require.NoError(t, err)

		complete, err := hasCompleteHistory(repo, head.Hash())
		require.NoError(t, err)
		require.False(t, complete)
	})

	t.Run("true for full history tip", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		_, _, cloneDir := prepareCloneAndClient(t, ctx, false)
		repo, err := gogit.PlainOpen(cloneDir)
		require.NoError(t, err)

		head, err := repo.Head()
		require.NoError(t, err)

		complete, err := hasCompleteHistory(repo, head.Hash())
		require.NoError(t, err)
		require.True(t, complete)
	})
}

func Test_annotateInvalidPktLen(t *testing.T) {
	t.Run("nil error is passed through", func(t *testing.T) {
		require.NoError(t, annotateInvalidPktLen(nil))
	})

	t.Run("unrelated error is left unchanged", func(t *testing.T) {
		orig := errors.New("repository not found")
		require.Equal(t, orig, annotateInvalidPktLen(orig))
	})

	t.Run("invalid pkt-len keeps the original message and adds an auth hint", func(t *testing.T) {
		got := annotateInvalidPktLen(fmt.Errorf("failed to list refs: %w", pktline.ErrInvalidPktLen))
		require.ErrorIs(t, got, pktline.ErrInvalidPktLen)
		assert.Contains(t, got.Error(), "invalid pkt-len found")
		assert.Contains(t, got.Error(), invalidPktLenAuthHint)
	})
}

func Test_humanizeAuthPromptError(t *testing.T) {
	repoURL := "https://github.com/argoproj/argo-cd.git"

	t.Run("nil error is passed through", func(t *testing.T) {
		require.NoError(t, humanizeAuthPromptError(repoURL, nil))
	})

	t.Run("unrelated error is left unchanged", func(t *testing.T) {
		orig := errors.New("fatal: not a git repository")
		require.Equal(t, orig, humanizeAuthPromptError(repoURL, orig))
	})

	t.Run("terminal-prompt failure is rewritten but keeps the cause", func(t *testing.T) {
		orig := errors.New("`git fetch origin` failed exit status 128: fatal: could not read Username for 'https://github.com': terminal prompts disabled")
		got := humanizeAuthPromptError(repoURL, orig)
		require.ErrorIs(t, got, orig, "original error must be wrapped for debugging")
		assert.Contains(t, got.Error(), "failed to authenticate to git repository")
		assert.Contains(t, got.Error(), "no credentials matched this URL")
		assert.Contains(t, got.Error(), repoURL)
	})
}

// Test_fetch_authPromptRewrite reproduces issue #22750 end-to-end: a credentialed
// git fetch against a repository that requires auth but has no matching credentials
// makes git emit the misleading "terminal prompts disabled" message. It proves the
// fix rewrites that into an actionable authentication error while preserving the
// original cause.
func Test_fetch_authPromptRewrite(t *testing.T) {
	// A remote that always demands basic auth, mimicking a private repo whose
	// credentials no longer match (e.g. after a rename/move or token rotation).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	tmp := t.TempDir()
	ctx := t.Context()
	require.NoError(t, runCmd(ctx, tmp, "git", "init", "--initial-branch=master"))
	// Reset the credential helper list so no system/keychain helper interferes.
	require.NoError(t, runCmd(ctx, tmp, "git", "config", "--local", "credential.helper", ""))
	require.NoError(t, runCmd(ctx, tmp, "git", "remote", "add", "origin", srv.URL))

	// NopCreds => no credentials injected, exactly like a repo URL that matched no secret.
	client := &nativeGitClient{repoURL: srv.URL, root: tmp, creds: NopCreds{}}

	err := client.fetch(ctx, "", 0, false)
	require.Error(t, err)
	// The raw git failure really happened (reproduction) ...
	assert.Contains(t, err.Error(), "terminal prompts disabled", "expected to reproduce the raw git auth-prompt failure")
	// ... and the fix surfaces it as an actionable authentication error (the fix).
	assert.Contains(t, err.Error(), "failed to authenticate to git repository", "expected the humanized authentication error")
}

// checkoutCredsTestRepo builds a small file:// source repo and a client pointing
// at it, returning the client, the commit SHA to check out, and the mock creds.
// Shared by the two Checkout-credential tests below.
func checkoutCredsTestRepo(t *testing.T) (Client, string, *mockCreds) {
	t.Helper()
	ctx := t.Context()
	tempDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(path.Join(tempDir, "testfile"), []byte("content"), 0o644))
	require.NoError(t, runCmd(ctx, tempDir, "git", "add", "testfile"))
	require.NoError(t, runCmd(ctx, tempDir, "git", "commit", "-m", "add testfile"))

	out, err := outputCmd(ctx, tempDir, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	revision := strings.TrimSpace(string(out))

	creds := &mockCreds{
		environ: []string{forceBasicAuthHeaderEnv + "=Basic dGVzdDp0ZXN0"},
	}

	client, err := NewClientExt("file://"+tempDir, t.TempDir(), creds, true, false, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(client.Root()) })

	require.NoError(t, client.Init())
	require.NoError(t, client.Fetch(ctx, revision, 0, false))

	return client, revision, creds
}

// Test_nativeGitClient_Checkout_NonPartialClone_SkipsCredentials verifies the
// rate-limit-saving gate: when the workdir is not a partial clone, Checkout
// must NOT call creds.Environ(). Minting an OAuth/JWT token (GitHub App, GCP,
// Azure WorkloadIdentity) on every checkout would consume provider rate limits
// for no benefit, since a non-partial clone never triggers lazy blob fetches.
func Test_nativeGitClient_Checkout_NonPartialClone_SkipsCredentials(t *testing.T) {
	client, revision, creds := checkoutCredsTestRepo(t)

	// Reset after Init/Fetch so we measure only Checkout.
	creds.environCalls = 0

	_, err := client.Checkout(t.Context(), revision, false, true)
	require.NoError(t, err)

	assert.Zero(t, creds.environCalls, "non-partial-clone Checkout must not invoke creds.Environ()")
}

// Test_nativeGitClient_Checkout_PartialClone_UsesCredentials covers the other
// half of the gate: once the workdir is a partial clone (promisor pack present),
// Checkout must run through the credentialed path so that lazy blob fetches
// triggered by `git checkout` can authenticate against the promisor remote.
func Test_nativeGitClient_Checkout_PartialClone_UsesCredentials(t *testing.T) {
	client, revision, creds := checkoutCredsTestRepo(t)

	// Convert the on-disk repo into a partial-clone-shaped state so that
	// isPartialClone() returns true.
	simulatePartialClone(t.Context(), t, client.Root(), revision)

	creds.environCalls = 0

	_, err := client.Checkout(t.Context(), revision, false, true)
	require.NoError(t, err)

	assert.Positive(t, creds.environCalls, "partial-clone Checkout must call creds.Environ() so lazy blob fetches can authenticate")
}

// Changing the cone of a checked-out partial clone lazily fetches the blobs newly in it, so it must authenticate.
func Test_nativeGitClient_ConfigureSparseCheckout_PartialClone_UsesCredentials(t *testing.T) {
	client, revision, creds := checkoutCredsTestRepo(t)
	simulatePartialClone(t.Context(), t, client.Root(), revision)

	creds.environCalls = 0
	require.NoError(t, client.ConfigureSparseCheckout([]string{"sub"}))
	assert.Positive(t, creds.environCalls)
}

// Disabling sparse mode on a partial clone lazily fetches the blobs outside the cone, so it must authenticate.
func Test_nativeGitClient_DisableSparseCheckout_PartialClone_UsesCredentials(t *testing.T) {
	client, revision, creds := checkoutCredsTestRepo(t)
	simulatePartialClone(t.Context(), t, client.Root(), revision)
	require.NoError(t, client.ConfigureSparseCheckout([]string{"sub"}))

	creds.environCalls = 0
	require.NoError(t, client.DisableSparseCheckout())
	assert.Positive(t, creds.environCalls)
}

// Sparse fetches are SHA-only, so a branch name has no local ref on a partial clone; LsSignatures
// must not attempt a credentialed refs/tags/<branch> fetch for it.
func Test_nativeGitClient_LsSignatures_PartialCloneBranchSkipsTagFetch(t *testing.T) {
	client, revision, creds := checkoutCredsTestRepo(t)
	simulatePartialClone(t.Context(), t, client.Root(), revision)

	refs, err := client.LsRefs()
	require.NoError(t, err)
	require.NotEmpty(t, refs.Branches)
	branch := refs.Branches[0]

	creds.environCalls = 0
	_, _, _ = client.LsSignatures(t.Context(), branch, false)
	assert.Zero(t, creds.environCalls, "branch revision must not trigger a credentialed tag fetch")
}

// A fully qualified tag must still be faulted in, or head mode verifies the commit instead of the tag.
// A tag named after its own commit's SHA must be checked as a tag; the short name resolves to the commit.
func Test_nativeGitClient_LsSignatures_TagNamedAfterCommitSHA(t *testing.T) {
	ctx := t.Context()
	client, revision, _ := checkoutCredsTestRepo(t)
	require.NoError(t, runCmd(ctx, client.Root(), "git", "-c", "user.name=Tagger", "-c", "user.email=tagger@example.com", "tag", "-a", revision, "-m", "tag", revision))

	sigs, _, err := client.LsSignatures(ctx, "refs/tags/"+revision, false)
	require.NoError(t, err)
	require.Len(t, sigs, 1)
	assert.Equal(t, GPGVerificationResultUnsigned, sigs[0].VerificationResult)
	assert.Contains(t, sigs[0].AuthorIdentity, "Tagger", "expected the tag's signature info, not the commit's")
}

func Test_nativeGitClient_LsSignatures_PartialCloneQualifiedTagFetchesTag(t *testing.T) {
	ctx := t.Context()
	client, revision, _ := checkoutCredsTestRepo(t)
	simulatePartialClone(ctx, t, client.Root(), revision)

	remote, err := outputCmd(ctx, client.Root(), "git", "config", "remote.origin.url")
	require.NoError(t, err)
	remoteDir := strings.TrimPrefix(strings.TrimSpace(string(remote)), "file://")
	require.NoError(t, runCmd(ctx, remoteDir, "git", "tag", "-a", "v1", "-m", "v1"))

	_, _, _ = client.LsSignatures(ctx, "refs/tags/v1", false)
	_, err = outputCmd(ctx, client.Root(), "git", "show-ref", "--verify", "refs/tags/v1")
	require.NoError(t, err, "refs/tags/v1 must be fetched before signature verification")
}

// Explicit-SHA partial fetches leave no refs; the next fetch must still negotiate from HEAD.
func Test_nativeGitClient_Fetch_PartialCloneExplicitRevisionNegotiatesFromHEAD(t *testing.T) {
	ctx := t.Context()
	remoteDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	require.NoError(t, runCmd(ctx, remoteDir, "git", "config", "uploadpack.allowFilter", "true"))
	require.NoError(t, runCmd(ctx, remoteDir, "git", "config", "uploadpack.allowAnySHA1InWant", "true"))
	commit := func(i int) string {
		name := fmt.Sprintf("f%d", i)
		require.NoError(t, os.WriteFile(filepath.Join(remoteDir, name), []byte(name), 0o644))
		require.NoError(t, runCmd(ctx, remoteDir, "git", "add", name))
		require.NoError(t, runCmd(ctx, remoteDir, "git", "commit", "-m", name))
		out, err := outputCmd(ctx, remoteDir, "git", "rev-parse", "HEAD")
		require.NoError(t, err)
		return strings.TrimSpace(string(out))
	}
	for i := range 30 {
		commit(i)
	}
	first := commit(30)

	localDir := t.TempDir()
	client, err := NewClientExt("file://"+remoteDir, localDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	require.NoError(t, client.Fetch(ctx, first, 0, true))
	_, err = client.Checkout(ctx, first, false, true)
	require.NoError(t, err)

	countObjects := func() int {
		out, err := outputCmd(ctx, localDir, "git", "count-objects", "-v")
		require.NoError(t, err)
		for line := range strings.SplitSeq(string(out), "\n") {
			if n, ok := strings.CutPrefix(line, "in-pack: "); ok {
				v, err := strconv.Atoi(n)
				require.NoError(t, err)
				return v
			}
		}
		t.Fatal("no in-pack line")
		return 0
	}
	before := countObjects()
	require.NoError(t, client.Fetch(ctx, commit(31), 0, true))
	assert.Less(t, countObjects()-before, 10, "explicit fetch must only transfer the new commit, not the whole history")

	commit(32)
	require.NoError(t, runCmd(ctx, remoteDir, "git", "tag", "-a", "v1", "-m", "v1"))
	before = countObjects()
	require.NoError(t, client.(*nativeGitClient).ensureLocalTagRef(ctx, "v1"))
	assert.Less(t, countObjects()-before, 10, "tag fetch must only transfer the new commit, not the whole history")

	commit(33)
	before = countObjects()
	require.NoError(t, client.Fetch(ctx, "", 0, true))
	assert.Less(t, countObjects()-before, 10, "default-refspec fetch must only transfer the new commit, not the whole history")
}

// A failed git exec must not be mistaken for a corrupt repository and wipe the clone.
func Test_nativeGitClient_Init_ProbeExecFailureKeepsRepo(t *testing.T) {
	localDir := t.TempDir()
	client, err := NewClientExt("file:///nonexistent", localDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	marker := filepath.Join(localDir, "keep")
	require.NoError(t, os.WriteFile(marker, nil, 0o644))

	t.Setenv("PATH", "")
	require.Error(t, client.Init())
	assert.FileExists(t, marker)
}

func Test_nativeGitClient_FetchSparseBlobs(t *testing.T) {
	ctx := t.Context()

	// Create a source repo with files in a subdirectory
	tempDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	err = os.MkdirAll(path.Join(tempDir, "subdir"), 0o755)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path.Join(tempDir, "subdir", "file1.txt"), []byte("content1"), 0o644))
	require.NoError(t, os.WriteFile(path.Join(tempDir, "subdir", "file2.txt"), []byte("content2"), 0o644))
	require.NoError(t, os.WriteFile(path.Join(tempDir, "root.txt"), []byte("root"), 0o644))
	err = runCmd(ctx, tempDir, "git", "add", ".")
	require.NoError(t, err)
	err = runCmd(ctx, tempDir, "git", "commit", "-m", "add files")
	require.NoError(t, err)

	commitSHA, err := outputCmd(ctx, tempDir, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	revision := strings.TrimSpace(string(commitSHA))

	// Create a client pointing to the source repo and do a normal fetch
	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(client.Root()) })

	err = client.Init()
	require.NoError(t, err)
	err = client.Fetch(t.Context(), revision, 0, false)
	require.NoError(t, err)

	// Simulate a partial clone (--filter=blob:none) state on disk.
	// The local file:// protocol doesn't support --filter, so we:
	// 1. Identify non-blob object SHAs (commits, trees)
	// 2. Pack only those into a promisor pack
	// 3. Remove the original pack that contains blobs
	// 4. Configure the remote as a promisor remote
	// This mirrors what a real --filter=blob:none clone looks like.
	clientRoot := client.Root()
	simulatePartialClone(ctx, t, clientRoot, revision)

	// Verify blobs are actually missing now
	missingCheck, err := outputCmd(ctx, clientRoot, "git", "rev-list", "--objects", "--no-object-names", "--missing=print", revision, "--", "subdir")
	require.NoError(t, err)
	missingCount := 0
	for line := range strings.SplitSeq(string(missingCheck), "\n") {
		if strings.HasPrefix(line, "?") {
			missingCount++
		}
	}
	require.Equal(t, 2, missingCount, "should have 2 missing blobs (file1.txt and file2.txt)")

	// FetchSparseBlobs should detect and fetch the missing blobs; the leading slash must be normalized.
	err = client.FetchSparseBlobs(revision, []string{"/subdir"})
	require.NoError(t, err)

	// The checkout fallback checks out FETCH_HEAD right after the pre-fetch, so it must not be overwritten.
	fetchHead, err := outputCmd(ctx, clientRoot, "git", "rev-parse", "FETCH_HEAD")
	require.NoError(t, err)
	assert.Equal(t, revision, strings.TrimSpace(string(fetchHead)), "blob pre-fetch must not overwrite FETCH_HEAD")

	// Verify blobs are now present
	missingAfter, err := outputCmd(ctx, clientRoot, "git", "rev-list", "--objects", "--no-object-names", "--missing=print", revision, "--", "subdir")
	require.NoError(t, err)
	for line := range strings.SplitSeq(string(missingAfter), "\n") {
		assert.False(t, strings.HasPrefix(line, "?"), "blob should no longer be missing: %s", line)
	}

	// Checkout should work without needing lazy fetches
	_, err = client.Checkout(ctx, revision, false, true)
	require.NoError(t, err)

	// Verify the files exist in the working directory
	content, err := os.ReadFile(path.Join(clientRoot, "subdir", "file1.txt"))
	require.NoError(t, err)
	assert.Equal(t, "content1", string(content))
}

// FetchSparseBlobs must fetch only the blobs in the tree at the revision, not
// every historical version of the files under the sparse paths.
func Test_nativeGitClient_FetchSparseBlobs_SkipsHistoricalBlobs(t *testing.T) {
	ctx := t.Context()
	tempDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(path.Join(tempDir, "subdir"), 0o755))

	var oldBlobs []string
	for i := range 5 {
		require.NoError(t, os.WriteFile(path.Join(tempDir, "subdir", "file.txt"), []byte(fmt.Sprintf("v%d", i)), 0o644))
		require.NoError(t, runCmd(ctx, tempDir, "git", "add", "."))
		require.NoError(t, runCmd(ctx, tempDir, "git", "commit", "-m", fmt.Sprintf("v%d", i)))
		out, err := outputCmd(ctx, tempDir, "git", "rev-parse", "HEAD:subdir/file.txt")
		require.NoError(t, err)
		oldBlobs = append(oldBlobs, strings.TrimSpace(string(out)))
	}
	currentBlob := oldBlobs[len(oldBlobs)-1]
	oldBlobs = oldBlobs[:len(oldBlobs)-1]

	out, err := outputCmd(ctx, tempDir, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	revision := strings.TrimSpace(string(out))

	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(client.Root()) })
	require.NoError(t, client.Init())
	require.NoError(t, client.Fetch(ctx, revision, 0, false))
	simulatePartialClone(ctx, t, client.Root(), revision)

	require.NoError(t, client.FetchSparseBlobs(revision, []string{"subdir"}))

	present := func(sha string) bool {
		cmd := exec.CommandContext(ctx, "git", "cat-file", "-e", sha)
		cmd.Dir = client.Root()
		cmd.Env = append(os.Environ(), "GIT_NO_LAZY_FETCH=1")
		return cmd.Run() == nil
	}
	assert.True(t, present(currentBlob), "blob at the revision should be fetched")
	for _, sha := range oldBlobs {
		assert.False(t, present(sha), "historical blob %s should not be fetched", sha)
	}
}

func Test_nativeGitClient_ConfigureSparseCheckout_RejectsFlagInjection(t *testing.T) {
	// A SparsePaths entry that begins with "-" would be interpreted by
	// `git sparse-checkout set` as a flag (e.g. --stdin reads patterns from
	// stdin and silently configures zero paths, producing an empty working
	// tree). The client must reject such entries before invoking git.
	tempDir := t.TempDir()
	client, err := NewClientExt("file://"+tempDir, t.TempDir(), NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(client.Root()) })

	badPaths := []string{
		"--stdin",
		"--no-cone",
		"--skip-checks",
		"--help",
		"-x",
	}
	for _, bp := range badPaths {
		t.Run(bp, func(t *testing.T) {
			err := client.ConfigureSparseCheckout([]string{bp})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "must not start with '-'")
		})
	}

	t.Run("rejects when only one entry in a list is flag-like", func(t *testing.T) {
		err := client.ConfigureSparseCheckout([]string{"charts", "--no-cone", "manifests"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must not start with '-'")
	})
}

// simulatePartialClone transforms a fully-fetched repo into a state that looks like
// a --filter=blob:none partial clone. It packs all non-blob objects into a promisor
// pack, removes any existing packs, and deletes loose blob objects. This is needed
// because the local file:// git protocol does not support --filter.
func simulatePartialClone(ctx context.Context, t *testing.T, repoDir string, revision string) {
	t.Helper()

	// Categorize all objects into blobs and non-blobs
	allOutput, err := outputCmd(ctx, repoDir, "git", "rev-list", "--objects", "--no-object-names", revision)
	require.NoError(t, err)
	var nonBlobSHAs []string
	var blobSHAs []string
	for sha := range strings.SplitSeq(strings.TrimSpace(string(allOutput)), "\n") {
		if sha == "" {
			continue
		}
		objType, err := outputCmd(ctx, repoDir, "git", "cat-file", "-t", sha)
		require.NoError(t, err)
		if strings.TrimSpace(string(objType)) == "blob" {
			blobSHAs = append(blobSHAs, sha)
		} else {
			nonBlobSHAs = append(nonBlobSHAs, sha)
		}
	}
	require.NotEmpty(t, nonBlobSHAs, "should have non-blob objects")
	require.NotEmpty(t, blobSHAs, "should have blob objects")

	// Pack all non-blob objects into a promisor pack
	packDir := filepath.Join(repoDir, ".git", "objects", "pack")
	packCmd := exec.CommandContext(ctx, "git", "pack-objects", filepath.Join(packDir, "promisor"))
	packCmd.Dir = repoDir
	packCmd.Stdin = strings.NewReader(strings.Join(nonBlobSHAs, "\n"))
	packOutput, err := packCmd.Output()
	require.NoError(t, err)
	packHash := strings.TrimSpace(string(packOutput))

	// Mark the new pack as a promisor pack
	require.NoError(t, os.WriteFile(filepath.Join(packDir, "promisor-"+packHash+".promisor"), []byte(""), 0o644))

	// Remove any original packs (if objects came in as packfiles)
	entries, err := os.ReadDir(packDir)
	require.NoError(t, err)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "pack-") {
			require.NoError(t, os.Remove(filepath.Join(packDir, entry.Name())))
		}
	}

	// Remove loose blob objects
	objectsDir := filepath.Join(repoDir, ".git", "objects")
	for _, sha := range blobSHAs {
		loosePath := filepath.Join(objectsDir, sha[:2], sha[2:])
		if err := os.Remove(loosePath); err != nil && !os.IsNotExist(err) {
			t.Fatalf("failed to remove loose blob %s: %v", sha, err)
		}
	}

	// Configure the remote as a promisor remote
	require.NoError(t, runCmd(ctx, repoDir, "git", "config", "remote.origin.promisor", "true"))
	require.NoError(t, runCmd(ctx, repoDir, "git", "config", "remote.origin.partialclonefilter", "blob:none"))
}

// After `git sparse-checkout init --cone` writes extensions.worktreeConfig=true
// at repositoryformatversion=0, go-git's PlainOpen rejects the repo. Init() must
// remain idempotent in that state — without this, the very next sync fails with
// "Failed to initialize git repo: core.repositoryformatversion does not support
// extension: worktreeconfig".
func Test_nativeGitClient_Init_IdempotentAfterSparseCheckoutInit(t *testing.T) {
	ctx := t.Context()
	remoteDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(remoteDir, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remoteDir, "subdir", "f.txt"), []byte("x"), 0o644))
	require.NoError(t, runCmd(ctx, remoteDir, "git", "add", "-A"))
	require.NoError(t, runCmd(ctx, remoteDir, "git", "commit", "-m", "with subdir"))

	localDir := t.TempDir()
	client, err := NewClientExt("file://"+remoteDir, localDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	require.NoError(t, client.Fetch(ctx, "", 0, false))

	require.NoError(t, client.ConfigureSparseCheckout([]string{"subdir"}))

	cfg, err := os.ReadFile(filepath.Join(localDir, ".git", "config"))
	require.NoError(t, err)
	require.Contains(t, string(cfg), "worktreeConfig = true",
		"precondition: sparse-checkout init must have written the extension that trips go-git")

	require.NoError(t, client.Init(),
		"Init must remain idempotent after sparse-checkout init writes extensions.worktreeConfig=true")
}

// A partial-clone default-refspec fetch must prune stale remote-tracking refs.
// Without --prune, a branch hierarchy replaced on the remote ("feature" deleted,
// "feature/sub" created) produces a directory/file ref conflict that permanently
// wedges every subsequent default fetch for the workdir.
func Test_nativeGitClient_Fetch_PartialClone_PrunesStaleRefs(t *testing.T) {
	ctx := t.Context()
	remoteDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	require.NoError(t, runCmd(ctx, remoteDir, "git", "branch", "feature"))

	localDir := t.TempDir()
	client, err := NewClientExt("file://"+remoteDir, localDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	require.NoError(t, client.Fetch(ctx, "", 0, true))

	// Replace the branch with a conflicting hierarchy on the remote.
	require.NoError(t, runCmd(ctx, remoteDir, "git", "branch", "-D", "feature"))
	require.NoError(t, runCmd(ctx, remoteDir, "git", "branch", "feature/sub"))

	require.NoError(t, client.Fetch(ctx, "", 0, true),
		"default-refspec partial fetch must prune the stale ref instead of wedging on the directory/file conflict")
}

// A corrupt or half-created .git directory (e.g. a repo-server pod killed
// mid-init) must self-heal via RemoveAll+re-init. A bare .git existence probe
// would return nil here and permanently wedge the workdir: every subsequent
// fetch/checkout fails with "not a git repository" and no code path ever
// re-initializes an existing .git dir.
func Test_nativeGitClient_Init_SelfHealsCorruptRepo(t *testing.T) {
	ctx := t.Context()
	remoteDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)

	localDir := t.TempDir()
	client, err := NewClientExt("file://"+remoteDir, localDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())

	// Simulate the pod dying mid-init: .git exists but HEAD is missing.
	require.NoError(t, os.Remove(filepath.Join(localDir, ".git", "HEAD")))

	require.NoError(t, client.Init(), "Init must re-initialize a corrupt workdir")
	require.NoError(t, client.Fetch(ctx, "", 0, false), "workdir must be usable after self-heal")
}

// DisableSparseCheckout is called unconditionally by checkoutRevision for
// non-sparse repos to reconcile stale on-disk sparse state, so it must be a
// safe no-op on never-sparse workdirs and must actually restore the full
// working tree on sparse ones.
func Test_nativeGitClient_DisableSparseCheckout(t *testing.T) {
	ctx := t.Context()
	remoteDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(remoteDir, "subdir"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remoteDir, "subdir", "f.txt"), []byte("x"), 0o644))
	// Out-of-cone marker must live in a directory: cone mode always includes
	// files at the repository root, so a top-level file would not be excluded.
	require.NoError(t, os.MkdirAll(filepath.Join(remoteDir, "other"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(remoteDir, "other", "o.txt"), []byte("y"), 0o644))
	require.NoError(t, runCmd(ctx, remoteDir, "git", "add", "-A"))
	require.NoError(t, runCmd(ctx, remoteDir, "git", "commit", "-m", "with subdir"))

	localDir := t.TempDir()
	client, err := NewClientExt("file://"+remoteDir, localDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	require.NoError(t, client.Fetch(ctx, "", 0, false))

	// No-op on a never-sparse workdir: must not error and must not enable
	// sparse-checkout as a side effect.
	require.NoError(t, client.DisableSparseCheckout())
	cfg, err := os.ReadFile(filepath.Join(localDir, ".git", "config"))
	require.NoError(t, err)
	require.NotContains(t, string(cfg), "sparseCheckout")

	// Make the workdir sparse and verify the cone actually excludes other/.
	// The exclusion check doubles as a regression test for the missing
	// core.repositoryformatversion key: without it git silently ignores the
	// worktree config where sparse-checkout state lives, and the checkout
	// produces a full working tree.
	require.NoError(t, client.ConfigureSparseCheckout([]string{"subdir"}))
	commitSHA, err := client.LsRemote("HEAD")
	require.NoError(t, err)
	_, err = client.Checkout(ctx, commitSHA, false, true)
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(localDir, "other", "o.txt"))

	// Disabling must restore the full working tree.
	require.NoError(t, client.DisableSparseCheckout())
	require.FileExists(t, filepath.Join(localDir, "other", "o.txt"))
	require.FileExists(t, filepath.Join(localDir, "subdir", "f.txt"))

	// Idempotent: git leaves .git/info/sparse-checkout on disk after disable, so a
	// second call exercises the core.sparseCheckout=false guard path.
	require.NoError(t, client.DisableSparseCheckout())
}

// Re-applying the same paths must not run sparse-checkout init/set, which rewrite the index.
func Test_nativeGitClient_ConfigureSparseCheckout_SkipsUnchangedPaths(t *testing.T) {
	ctx := t.Context()
	remoteDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	for _, d := range []string{"a", "b"} {
		require.NoError(t, os.MkdirAll(filepath.Join(remoteDir, d), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(remoteDir, d, "f"), []byte(d), 0o644))
	}
	require.NoError(t, runCmd(ctx, remoteDir, "git", "add", "a", "b"))
	require.NoError(t, runCmd(ctx, remoteDir, "git", "commit", "-m", "dirs"))

	localDir := t.TempDir()
	client, err := NewClientExt("file://"+remoteDir, localDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	require.NoError(t, client.Fetch(ctx, "", 0, false))
	require.NoError(t, client.ConfigureSparseCheckout([]string{"a"}))
	sha, err := client.LsRemote("HEAD")
	require.NoError(t, err)
	_, err = client.Checkout(ctx, sha, false, true)
	require.NoError(t, err)

	index := filepath.Join(localDir, ".git", "index")
	old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(index, old, old))

	require.NoError(t, client.ConfigureSparseCheckout([]string{"a/"}))
	fi, err := os.Stat(index)
	require.NoError(t, err)
	assert.True(t, fi.ModTime().Equal(old), "unchanged paths must not rewrite the index")

	require.NoError(t, client.ConfigureSparseCheckout([]string{"b"}))
	require.FileExists(t, filepath.Join(localDir, "b", "f"))
	require.NoFileExists(t, filepath.Join(localDir, "a", "f"))
}

func Test_nativeGitClient_HasLocalRef(t *testing.T) {
	ctx := t.Context()
	remoteDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	require.NoError(t, runCmd(ctx, remoteDir, "git", "tag", "v1.0.0"))

	localDir := t.TempDir()
	client, err := NewClientExt("file://"+remoteDir, localDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	require.NoError(t, client.Fetch(ctx, "", 0, false))

	native := client.(*nativeGitClient)
	assert.True(t, native.hasLocalRef(ctx, "refs/tags/v1.0.0"), "tag fetched with --tags should be locally present")
	assert.False(t, native.hasLocalRef(ctx, "refs/tags/does-not-exist"), "missing tag should report false")
	assert.False(t, native.hasLocalRef(ctx, "refs/heads/never-existed"), "missing branch should report false")
}

func Test_nativeGitClient_EnsureLocalTagRef_FaultsInMissingTag(t *testing.T) {
	ctx := t.Context()
	remoteDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	require.NoError(t, runCmd(ctx, remoteDir, "git", "tag", "v1.0.0"))

	localDir := t.TempDir()
	client, err := NewClientExt("file://"+remoteDir, localDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())

	// Simulate a partial-clone-style fetch that intentionally omits --tags:
	// fetch only the default refspec without pulling refs/tags/* in.
	require.NoError(t, runCmd(ctx, localDir, "git", "fetch", "--no-tags", "origin"))

	native := client.(*nativeGitClient)
	require.False(t, native.hasLocalRef(ctx, "refs/tags/v1.0.0"), "precondition: tag must be absent before fault-in")

	require.NoError(t, native.ensureLocalTagRef(ctx, "v1.0.0"))
	assert.True(t, native.hasLocalRef(ctx, "refs/tags/v1.0.0"), "tag should be materialized after ensureLocalTagRef")
}

func Test_nativeGitClient_EnsureLocalTagRef_NoopWhenPresent(t *testing.T) {
	ctx := t.Context()
	remoteDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	require.NoError(t, runCmd(ctx, remoteDir, "git", "tag", "v1.0.0"))

	localDir := t.TempDir()
	client, err := NewClientExt("file://"+remoteDir, localDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	require.NoError(t, client.Fetch(ctx, "", 0, false)) // brings the tag in

	native := client.(*nativeGitClient)
	require.True(t, native.hasLocalRef(ctx, "refs/tags/v1.0.0"), "precondition: tag must be present")

	// Break the remote so any actual fetch would fail. The call must still
	// succeed because the ref is already local.
	require.NoError(t, runCmd(ctx, localDir, "git", "remote", "set-url", "origin", "file:///nonexistent-remote-path"))
	require.NoError(t, native.ensureLocalTagRef(ctx, "v1.0.0"))
}

func Test_nativeGitClient_EnsureLocalTagRef_PropagatesFetchError(t *testing.T) {
	ctx := t.Context()
	remoteDir, err := _createEmptyGitRepo(ctx)
	require.NoError(t, err)
	// Note: deliberately no tag created on remote.

	localDir := t.TempDir()
	client, err := NewClientExt("file://"+remoteDir, localDir, NopCreds{}, true, false, "", "")
	require.NoError(t, err)
	require.NoError(t, client.Init())
	require.NoError(t, runCmd(ctx, localDir, "git", "fetch", "--no-tags", "origin"))

	native := client.(*nativeGitClient)
	err = native.ensureLocalTagRef(ctx, "does-not-exist")
	require.Error(t, err, "ensureLocalTagRef should surface fetch errors for unknown tags")
}

// Test_LsRemote_htmlLoginPageReproducesInvalidPktLen reproduces go-git's
// "invalid pkt-len found" failure. Some git hosts answer an unauthenticated
// ls-remote with an HTML login page and HTTP 200 (Azure DevOps does this when
// the URL has no org user). go-git's pkt-line scanner reports only that
// sentinel. The hint tells the user to check repository authentication and
// keeps the original error.
func Test_LsRemote_htmlLoginPageReproducesInvalidPktLen(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.RequestURI(), "info/refs") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "<html><body>Sign in to continue</body></html>\n")
	}))
	t.Cleanup(srv.Close)

	client := &nativeGitClient{
		repoURL: srv.URL + "/org/project/_git/repo.git",
		creds:   NopCreds{},
	}

	_, err := client.LsRemote("HEAD")
	require.Error(t, err)
	require.ErrorIs(t, err, pktline.ErrInvalidPktLen)
	assert.Contains(t, err.Error(), "invalid pkt-len found")
	assert.Contains(t, err.Error(), "check repository authentication")
}

func Test_repoURLRedactor(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		repoURL  string
		input    string
		expected string
	}{
		{
			name:     "full url no userinfo",
			repoURL:  "https://github.com/argoproj/argo-cd.git",
			input:    "cannot clone from https://github.com/argoproj/argo-cd.git: reason",
			expected: "cannot clone from https://github.com/argoproj/argo-cd.git: reason",
		},
		{
			name:     "full url with userinfo user and pass",
			repoURL:  "https://user:pass@github.com/argoproj/argo-cd.git",
			input:    "cannot clone from https://user:pass@github.com/argoproj/argo-cd.git: reason",
			expected: "cannot clone from https://github.com/argoproj/argo-cd.git: reason",
		},
		{
			name:     "full url with userinfo token",
			repoURL:  "https://token@github.com/argoproj/argo-cd.git",
			input:    "cannot clone from https://token@github.com/argoproj/argo-cd.git: reason",
			expected: "cannot clone from https://github.com/argoproj/argo-cd.git: reason",
		},
		{
			name:     "full url with userinfo user and password but no password in input",
			repoURL:  "https://user:pass@github.com/argoproj/argo-cd.git",
			input:    "cannot clone from https://user@github.com/argoproj/argo-cd.git: reason",
			expected: "cannot clone from https://github.com/argoproj/argo-cd.git: reason",
		},
		{
			name:     "shortened url no userinfo",
			repoURL:  "https://github.com/argoproj/argo-cd.git",
			input:    "cannot clone from https://github.com: reason",
			expected: "cannot clone from https://github.com: reason",
		},
		{
			name:     "shortened url with userinfo user and pass",
			repoURL:  "https://user:pass@github.com/argoproj/argo-cd.git",
			input:    "cannot clone from https://user:pass@github.com/: reason",
			expected: "cannot clone from https://github.com/: reason",
		},
		{
			name:     "shortened url with userinfo token",
			repoURL:  "https://token@github.com/argoproj/argo-cd.git",
			input:    "cannot clone from https://token@github.com: reason",
			expected: "cannot clone from https://github.com: reason",
		},
		{
			name:     "shortened url with userinfo user and password but no password in input",
			repoURL:  "https://user:pass@github.com/argoproj/argo-cd.git",
			input:    "cannot clone from https://user@github.com: reason",
			expected: "cannot clone from https://github.com: reason",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			redactor := repoURLRedactor(testCase.repoURL)

			redacted := redactor(testCase.input)

			require.Equal(t, testCase.expected, redacted)
		})
	}
}

func installFakeGitLFS(t *testing.T, lsFilesOutput string) string {
	t.Helper()

	binDir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "git-lfs.log")
	scriptPath := filepath.Join(binDir, "git-lfs")
	script := "#!/bin/sh\n" +
		`printf '%s\n' "$*" >> "$ARGOCD_TEST_LFS_LOG"` + "\n" +
		`if [ "$1" = "ls-files" ]; then` + "\n" +
		`  if [ -n "$ARGOCD_TEST_LFS_COMMIT" ]; then` + "\n" +
		`    head_sha=$(git rev-parse HEAD 2>/dev/null || true)` + "\n" +
		`    if [ "$head_sha" = "$ARGOCD_TEST_LFS_COMMIT" ]; then` + "\n" +
		`      printf '%s' "$ARGOCD_TEST_LFS_OUT"` + "\n" +
		`    fi` + "\n" +
		`  else` + "\n" +
		`    printf '%s' "$ARGOCD_TEST_LFS_OUT"` + "\n" +
		`  fi` + "\n" +
		"fi\n"
	require.NoError(t, os.WriteFile(scriptPath, []byte(script), 0o755))

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ARGOCD_TEST_LFS_LOG", logFile)
	t.Setenv("ARGOCD_TEST_LFS_OUT", lsFilesOutput)
	t.Setenv("ARGOCD_TEST_LFS_COMMIT", "")

	return logFile
}

func readFakeGitLFSCalls(t *testing.T, logFile string) []string {
	t.Helper()
	data, err := os.ReadFile(logFile)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	raw := strings.TrimSpace(string(data))
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}

func createBareAndWorkingGitRepo(t *testing.T) (bareDir string, workDir string, commitSHA string) {
	t.Helper()
	ctx := t.Context()

	bareDir = t.TempDir()
	require.NoError(t, runCmd(ctx, bareDir, "git", "init", "--bare", "--initial-branch=master"))

	workDir = t.TempDir()
	require.NoError(t, runCmd(ctx, workDir, "git", "init", "--initial-branch=master"))
	require.NoError(t, runCmd(ctx, workDir, "git", "config", "user.name", "Test User"))
	require.NoError(t, runCmd(ctx, workDir, "git", "config", "user.email", "test@example.com"))
	require.NoError(t, os.WriteFile(filepath.Join(workDir, "app.yaml"), []byte("kind: ConfigMap\n"), 0o600))
	require.NoError(t, runCmd(ctx, workDir, "git", "add", "app.yaml"))
	require.NoError(t, runCmd(ctx, workDir, "git", "commit", "-m", "Add manifest"))
	require.NoError(t, runCmd(ctx, workDir, "git", "remote", "add", "origin", bareDir))
	require.NoError(t, runCmd(ctx, workDir, "git", "push", "origin", "master"))

	out, err := outputCmd(ctx, workDir, "git", "rev-parse", "HEAD")
	require.NoError(t, err)
	return bareDir, workDir, strings.TrimSpace(string(out))
}

func TestLsLargeFiles(t *testing.T) {
	tests := []struct {
		name          string
		lsFilesOutput string
		want          []string
	}{
		{
			name:          "no LFS files",
			lsFilesOutput: "",
			want:          nil,
		},
		{
			name:          "only blank lines",
			lsFilesOutput: "\n\r\n",
			want:          nil,
		},
		{
			name:          "with LFS files",
			lsFilesOutput: "assets/a.bin\nassets/b.bin\n",
			want:          []string{"assets/a.bin", "assets/b.bin"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoDir := t.TempDir()
			logFile := installFakeGitLFS(t, tt.lsFilesOutput)
			client := &nativeGitClient{root: repoDir, enableLfs: true}

			got, err := client.lsLargeFiles(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, []string{"ls-files -n"}, readFakeGitLFSCalls(t, logFile))
		})
	}
}

func TestFetchAndCheckoutLFS(t *testing.T) {
	tests := []struct {
		name          string
		lsFilesOutput string
		wantCalls     []string
	}{
		{
			name:          "skips git lfs fetch and checkout when repository has no LFS files",
			lsFilesOutput: "",
			wantCalls:     []string{"ls-files -n"},
		},
		{
			name:          "runs git lfs fetch and checkout when repository has LFS files",
			lsFilesOutput: "assets/model.bin\n",
			wantCalls:     []string{"ls-files -n", "fetch --include= --exclude= origin HEAD", "checkout"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bareDir, _, commitSHA := createBareAndWorkingGitRepo(t)
			cloneDir := filepath.Join(t.TempDir(), "clone")
			logFile := installFakeGitLFS(t, tt.lsFilesOutput)

			client, err := NewClientExt(bareDir, cloneDir, NopCreds{}, false, true, "", "")
			require.NoError(t, err)
			require.NoError(t, client.Init())
			require.NoError(t, client.Fetch(t.Context(), "", 0, false))
			_, err = client.Checkout(t.Context(), commitSHA, false, true)
			require.NoError(t, err)

			assert.Equal(t, tt.wantCalls, readFakeGitLFSCalls(t, logFile))
		})
	}

	t.Run("fetches and checks out LFS files introduced in new revision", func(t *testing.T) {
		bareDir, workDir, commit1 := createBareAndWorkingGitRepo(t)
		cloneDir := filepath.Join(t.TempDir(), "clone")
		logFile := installFakeGitLFS(t, "assets/model.bin\n")

		client, err := NewClientExt(bareDir, cloneDir, NopCreds{}, false, true, "", "")
		require.NoError(t, err)
		require.NoError(t, client.Init())
		require.NoError(t, client.Fetch(t.Context(), "", 0, false))
		_, err = client.Checkout(t.Context(), commit1, false, true)
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(filepath.Join(workDir, "lfs-pointer.txt"), []byte("pointer\n"), 0o600))
		require.NoError(t, runCmd(t.Context(), workDir, "git", "add", "lfs-pointer.txt"))
		require.NoError(t, runCmd(t.Context(), workDir, "git", "commit", "-m", "Add LFS file"))
		require.NoError(t, runCmd(t.Context(), workDir, "git", "push", "origin", "master"))
		out, err := outputCmd(t.Context(), workDir, "git", "rev-parse", "HEAD")
		require.NoError(t, err)
		commit2 := strings.TrimSpace(string(out))

		t.Setenv("ARGOCD_TEST_LFS_COMMIT", commit2)
		require.NoError(t, os.Remove(logFile))

		// Fetch does not invoke git-lfs; Checkout fetches and materializes LFS objects for commit2.
		require.NoError(t, client.Fetch(t.Context(), "", 0, false))
		_, err = client.Checkout(t.Context(), commit2, false, true)
		require.NoError(t, err)

		assert.Equal(t, []string{"ls-files -n", "fetch --include= --exclude= origin HEAD", "checkout"}, readFakeGitLFSCalls(t, logFile))
	})
}
