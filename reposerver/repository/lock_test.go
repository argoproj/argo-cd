package repository

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	utilio "github.com/argoproj/argo-cd/v3/util/io"
)

// execute given action and return false if action have not completed within 1 second
func lockQuickly(action func() (io.Closer, error)) (io.Closer, bool) {
	done := make(chan io.Closer)
	go func() {
		closer, _ := action()
		done <- closer
	}()
	select {
	case <-time.After(1 * time.Second):
		return nil, false
	case closer := <-done:
		return closer, true
	}
}

// initSignalingRelease returns an init that closes released when the lock it initialized is released.
func initSignalingRelease(released chan struct{}) func(bool) (io.Closer, error) {
	var once sync.Once
	return func(_ bool) (io.Closer, error) {
		return utilio.NewCloser(func() error {
			once.Do(func() { close(released) })
			return nil
		}), nil
	}
}

// waitReleased fails the test if released is not closed within a second.
func waitReleased(t *testing.T, released chan struct{}, msg string) {
	t.Helper()
	select {
	case <-released:
	case <-time.After(1 * time.Second):
		t.Fatal(msg)
	}
}

func numberOfInits(initializedTimes *int) func(_ bool) (io.Closer, error) {
	return func(_ bool) (io.Closer, error) {
		*initializedTimes++
		return utilio.NopCloser, nil
	}
}

func TestLock_SameRevision(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	initializedTimes := 0
	init := numberOfInits(&initializedTimes)
	closer1, done := lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "1", true, init)
	})

	if !assert.True(t, done) {
		return
	}

	closer2, done := lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "1", true, init)
	})

	if !assert.True(t, done) {
		return
	}

	assert.Equal(t, 1, initializedTimes)

	utilio.Close(closer1)

	utilio.Close(closer2)
}

func TestLock_DifferentRevisions(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	initializedTimes := 0
	init := numberOfInits(&initializedTimes)

	closer1, done := lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "1", true, init)
	})

	if !assert.True(t, done) {
		return
	}

	_, done = lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "2", true, init)
	})

	if !assert.False(t, done) {
		return
	}

	utilio.Close(closer1)

	_, done = lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "2", true, init)
	})

	if !assert.True(t, done) {
		return
	}
}

func TestLock_NoConcurrentWithSameRevision(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	initializedTimes := 0
	init := numberOfInits(&initializedTimes)

	closer1, done := lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "1", false, init)
	})

	if !assert.True(t, done) {
		return
	}

	_, done = lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "1", false, init)
	})

	if !assert.False(t, done) {
		return
	}

	utilio.Close(closer1)
}

func TestLock_FailedInitialization(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()

	closer1, done := lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "1", true, func(_ bool) (io.Closer, error) {
			return utilio.NopCloser, errors.New("failed")
		})
	})

	if !assert.True(t, done) {
		return
	}

	assert.Nil(t, closer1)

	closer2, done := lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "1", true, func(_ bool) (io.Closer, error) {
			return utilio.NopCloser, nil
		})
	})

	if !assert.True(t, done) {
		return
	}

	utilio.Close(closer2)
}

func TestLock_SameRevisionFirstNotConcurrent(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	initializedTimes := 0
	init := numberOfInits(&initializedTimes)
	closer1, done := lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "1", false, init)
	})

	if !assert.True(t, done) {
		return
	}

	_, done = lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "1", true, init)
	})

	if !assert.False(t, done) {
		return
	}

	assert.Equal(t, 1, initializedTimes)

	utilio.Close(closer1)
}

func TestLock_CleanForNonConcurrent(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	initClean := false
	init := func(clean bool) (io.Closer, error) {
		initClean = clean
		return utilio.NopCloser, nil
	}
	closer, done := lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "1", true, init)
	})

	assert.True(t, done)
	// first time always clean because we cannot be sure about the state of repository
	assert.True(t, initClean)
	utilio.Close(closer)

	closer, done = lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "1", true, init)
	})

	assert.True(t, done)
	assert.False(t, initClean)
	utilio.Close(closer)
}

func TestLock_CleanOnRevisionChange(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	var cleanValues []bool
	init := func(clean bool) (io.Closer, error) {
		cleanValues = append(cleanValues, clean)
		return utilio.NopCloser, nil
	}

	// First op: revision "1", concurrent allowed.
	closer, done := lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "1", true, init)
	})
	assert.True(t, done)
	// First init is always clean (unknown initial state).
	assert.True(t, cleanValues[0])
	utilio.Close(closer)

	// Second op: revision "2" (different!), concurrent allowed.
	closer, done = lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "2", true, init)
	})
	assert.True(t, done)
	// Revision changed → must clean to remove untracked files from revision "1".
	assert.True(t, cleanValues[1])
	utilio.Close(closer)

	// Third op: same revision "2" again, concurrent allowed - no clean needed.
	closer, done = lockQuickly(func() (io.Closer, error) {
		return lock.Lock("myRepo", "2", true, init)
	})
	assert.True(t, done)
	assert.False(t, cleanValues[2])
	utilio.Close(closer)
}

// lockAllQuickly runs LockAll and returns false if it has not completed within 1 second.
func lockAllQuickly(lock *repositoryLock, requests ...lockRequest) (io.Closer, bool, error) {
	type result struct {
		closer io.Closer
		err    error
	}
	done := make(chan result, 1)
	go func() {
		closer, err := lock.LockAll(requests)
		done <- result{closer, err}
	}()
	select {
	case <-time.After(1 * time.Second):
		return nil, false, nil
	case res := <-done:
		return res.closer, true, res.err
	}
}

func nopInit(_ bool) (io.Closer, error) {
	return utilio.NopCloser, nil
}

// Regression test for https://github.com/argoproj/argo-cd/issues/24365: two multi-source operations whose sources
// $ref each other's repos at different revisions need the same two locks in opposite orders. Nesting Lock calls
// deadlocks when each operation gets its first lock; LockAll must always complete.
func TestLockAll_OppositeOrdersDoNotDeadlock(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	const rounds = 200
	var wg sync.WaitGroup
	for i := range rounds {
		wg.Go(func() {
			closer, err := lock.LockAll([]lockRequest{
				{path: "repoA", revision: fmt.Sprintf("a%d", i), allowConcurrent: true, init: nopInit},
				{path: "repoB", revision: "h1", allowConcurrent: true, init: nopInit},
			})
			if assert.NoError(t, err) {
				utilio.Close(closer)
			}
		})
		wg.Go(func() {
			closer, err := lock.LockAll([]lockRequest{
				{path: "repoB", revision: fmt.Sprintf("h%d", i+2), allowConcurrent: true, init: nopInit},
				{path: "repoA", revision: "a-ref", allowConcurrent: true, init: nopInit},
			})
			if assert.NoError(t, err) {
				utilio.Close(closer)
			}
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("LockAll deadlocked on repositories requested in opposite orders")
	}
}

func TestLockAll_AcquiresInPathOrder(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	var order []string
	initFor := func(path string) func(bool) (io.Closer, error) {
		return func(_ bool) (io.Closer, error) {
			order = append(order, path)
			return utilio.NopCloser, nil
		}
	}
	closer, done, err := lockAllQuickly(lock,
		lockRequest{path: "c", revision: "1", allowConcurrent: true, init: initFor("c")},
		lockRequest{path: "a", revision: "1", allowConcurrent: true, init: initFor("a")},
		lockRequest{path: "b", revision: "1", allowConcurrent: true, init: initFor("b")},
	)
	require.True(t, done)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "c"}, order)
	utilio.Close(closer)
}

func TestLockAll_CloserReleasesAllLocks(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	closer, done, err := lockAllQuickly(lock,
		lockRequest{path: "a", revision: "1", allowConcurrent: true, init: nopInit},
		lockRequest{path: "b", revision: "1", allowConcurrent: true, init: nopInit},
	)
	require.True(t, done)
	require.NoError(t, err)

	// Both repositories are held at revision 1, so locking either of them at revision 2 waits.
	waiters := make(chan io.Closer, 2)
	for _, path := range []string{"a", "b"} {
		go func() {
			c, _ := lock.Lock(path, "2", true, nopInit)
			waiters <- c
		}()
	}
	select {
	case <-waiters:
		t.Fatal("lock was acquired at another revision while LockAll held it")
	case <-time.After(200 * time.Millisecond):
	}

	utilio.Close(closer)

	for range 2 {
		select {
		case c := <-waiters:
			utilio.Close(c)
		case <-time.After(1 * time.Second):
			t.Fatal("lock was not released by the LockAll closer")
		}
	}
}

func TestLockAll_MergesRequestsForSameRevision(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	initializedTimes := 0
	closer, done, err := lockAllQuickly(lock,
		lockRequest{path: "a", revision: "1", allowConcurrent: true, init: numberOfInits(&initializedTimes)},
		lockRequest{path: "a", revision: "1", allowConcurrent: false, init: numberOfInits(&initializedTimes)},
	)
	require.True(t, done)
	require.NoError(t, err)
	assert.Equal(t, 1, initializedTimes)

	// One of the merged requests did not allow concurrent processing, so neither does the merged lock.
	probe, acquired, err := lock.state("a").tryLock("1", true, nopInit)
	require.NoError(t, err)
	if acquired {
		utilio.Close(probe)
	}
	assert.False(t, acquired, "the merged lock allowed concurrent processing")
	utilio.Close(closer)
}

func TestLockAll_RejectsSameRepositoryAtDifferentRevisions(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	initializedTimes := 0
	_, done, err := lockAllQuickly(lock,
		lockRequest{path: "a", revision: "1", allowConcurrent: true, init: numberOfInits(&initializedTimes)},
		lockRequest{path: "a", revision: "2", allowConcurrent: true, init: numberOfInits(&initializedTimes)},
	)
	require.True(t, done)
	require.ErrorContains(t, err, `cannot lock the same repository at revision "2" while also locking it at revision "1"`)
	assert.Equal(t, 0, initializedTimes)
}

func TestLockAll_ReleasesAcquiredLocksOnFailure(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	_, done, err := lockAllQuickly(lock,
		lockRequest{path: "a", revision: "1", allowConcurrent: true, init: nopInit},
		lockRequest{path: "b", revision: "1", allowConcurrent: true, init: func(_ bool) (io.Closer, error) {
			return nil, errors.New("checkout failed")
		}, errorContext: "failed to acquire lock for repo b"},
	)
	require.True(t, done)
	// The error names the request that failed.
	require.ErrorContains(t, err, "failed to acquire lock for repo b: failed to initialize repository resources: checkout failed")

	// "a" was released when locking "b" failed, so it can be locked at another revision.
	closer, done := lockQuickly(func() (io.Closer, error) { return lock.Lock("a", "2", true, nopInit) })
	assert.True(t, done)
	utilio.Close(closer)
}

func TestLockAll_NoRequests(t *testing.T) {
	t.Parallel()
	closer, done, err := lockAllQuickly(NewRepositoryLock())
	require.True(t, done)
	require.NoError(t, err)
	assert.NoError(t, closer.Close())
}

// Many operations locking random sets of repositories at random revisions must all complete.
func TestLockAll_RandomizedStress(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	paths := []string{"repoA", "repoB", "repoC"}
	var wg sync.WaitGroup
	for i := range 300 {
		wg.Go(func() {
			rnd := rand.New(rand.NewPCG(uint64(i), 0))
			var requests []lockRequest
			for _, p := range rnd.Perm(len(paths))[:1+rnd.IntN(len(paths))] {
				requests = append(requests, lockRequest{
					path:            paths[p],
					revision:        strconv.Itoa(rnd.IntN(3)),
					allowConcurrent: rnd.IntN(4) != 0,
					init:            nopInit,
				})
			}
			closer, err := lock.LockAll(requests)
			if assert.NoError(t, err) {
				time.Sleep(time.Duration(rnd.IntN(200)) * time.Microsecond)
				utilio.Close(closer)
			}
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("LockAll did not complete under concurrent use")
	}
}

// While LockAll waits for a lock, it holds none of the others.
func TestLockAll_DoesNotHoldLocksWhileWaiting(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	holdB, err := lock.Lock("b", "2", true, nopInit)
	require.NoError(t, err)

	type result struct {
		closer io.Closer
		err    error
	}
	releasedA := make(chan struct{})
	lockedAll := make(chan result, 1)
	go func() {
		closer, err := lock.LockAll([]lockRequest{
			{path: "a", revision: "1", allowConcurrent: true, init: initSignalingRelease(releasedA)},
			{path: "b", revision: "1", allowConcurrent: true, init: nopInit},
		})
		lockedAll <- result{closer, err}
	}()
	// LockAll takes "a", finds "b" taken, and releases "a" before waiting for "b".
	waitReleased(t, releasedA, "LockAll did not release \"a\" when it found \"b\" taken")

	// LockAll is waiting for "b", so "a" is free to lock at another revision.
	closer, done := lockQuickly(func() (io.Closer, error) { return lock.Lock("a", "2", true, nopInit) })
	require.True(t, done, "LockAll held a lock while waiting for another one")
	utilio.Close(closer)

	utilio.Close(holdB)
	select {
	case res := <-lockedAll:
		require.NoError(t, res.err)
		utilio.Close(res.closer)
	case <-time.After(2 * time.Second):
		t.Fatal("LockAll did not acquire the locks once they were released")
	}
}

// When the lock that LockAll waited for becomes available, LockAll takes it before trying the others again, so that
// it is not overtaken while it checks out the others.
func TestLockAll_TakesTheLockItWaitedForFirst(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	holdB, err := lock.Lock("b", "2", true, nopInit)
	require.NoError(t, err)

	var order []string
	releasedA := make(chan struct{})
	initA := initSignalingRelease(releasedA)
	initFor := func(path string) func(bool) (io.Closer, error) {
		return func(clean bool) (io.Closer, error) {
			order = append(order, path)
			if path != "a" {
				return utilio.NopCloser, nil
			}
			return initA(clean)
		}
	}
	type result struct {
		closer io.Closer
		err    error
	}
	lockedAll := make(chan result, 1)
	go func() {
		closer, err := lock.LockAll([]lockRequest{
			{path: "a", revision: "1", allowConcurrent: true, init: initFor("a")},
			{path: "b", revision: "1", allowConcurrent: true, init: initFor("b")},
		})
		lockedAll <- result{closer, err}
	}()
	// Release "b" only once the first attempt has taken "a", found "b" taken and released "a".
	waitReleased(t, releasedA, "LockAll did not release \"a\" when it found \"b\" taken")
	utilio.Close(holdB)

	select {
	case res := <-lockedAll:
		require.NoError(t, res.err)
		utilio.Close(res.closer)
	case <-time.After(2 * time.Second):
		t.Fatal("LockAll did not acquire the locks once they were released")
	}
	// The first attempt takes "a" and finds "b" taken; the second one takes "b" first.
	assert.Equal(t, []string{"a", "b", "a"}, order)
}

// If other operations keep taking the locks LockAll needs between its attempts, LockAll falls back to waiting for
// them one by one after lockAllAttempts attempts, instead of retrying (and repeating checkouts) indefinitely.
func TestLockAll_BoundsRetriesUnderContention(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	const (
		hold        = 100 * time.Millisecond
		maxBlockers = 10
	)
	var mu sync.Mutex
	inits := 0
	var blockers sync.WaitGroup
	// Every time LockAll takes a lock, another operation queues for that lock at another revision, gets it as soon
	// as LockAll releases it, and holds it for a while. So every all-or-none attempt finds the other lock taken.
	initFor := func(path string) func(bool) (io.Closer, error) {
		return func(_ bool) (io.Closer, error) {
			mu.Lock()
			inits++
			n := inits
			mu.Unlock()
			if n <= maxBlockers {
				blockers.Go(func() {
					closer, err := lock.Lock(path, fmt.Sprintf("other-%d", n), true, nopInit)
					if assert.NoError(t, err) {
						time.Sleep(hold)
						utilio.Close(closer)
					}
				})
			}
			return utilio.NopCloser, nil
		}
	}
	holdB, err := lock.Lock("b", "other-0", true, nopInit)
	require.NoError(t, err)
	// Release "b" half-way through the hold, so that the locks are released alternately, half a hold apart.
	time.AfterFunc(hold/2, func() { utilio.Close(holdB) })

	closer, err := lock.LockAll([]lockRequest{
		{path: "a", revision: "1", allowConcurrent: true, init: initFor("a")},
		{path: "b", revision: "1", allowConcurrent: true, init: initFor("b")},
	})
	require.NoError(t, err)
	mu.Lock()
	n := inits
	mu.Unlock()
	utilio.Close(closer)
	blockers.Wait()
	// lockAllAttempts failed attempts take one lock each, then the fall back takes both. (Fewer if an attempt wins a
	// race against the other operations, e.g. on a slow machine.)
	assert.LessOrEqual(t, n, lockAllAttempts+2, "LockAll kept retrying")
}

// If initializing a repository fails, what init set up is released: the lock is not taken, so nothing else would.
func TestLock_ReleasesInitOnFailure(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	released := make(chan struct{})
	_, err := lock.Lock("a", "1", true, func(_ bool) (io.Closer, error) {
		return utilio.NewCloser(func() error {
			close(released)
			return nil
		}), errors.New("checkout failed")
	})
	require.ErrorContains(t, err, "checkout failed")
	select {
	case <-released:
	default:
		t.Fatal("init was not released after it failed")
	}
}
