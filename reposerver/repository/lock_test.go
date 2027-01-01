package repository

import (
	"errors"
	"io"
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

func TestLockWithWaitObserverExcludesInitialization(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	holder, err := lock.Lock("myRepo", "1", true, numberOfInits(new(int)))
	require.NoError(t, err)

	waitStarted := make(chan struct{})
	waitFinished := make(chan struct{})
	initStarted := make(chan struct{})
	allowInit := make(chan struct{})
	acquired := make(chan io.Closer)
	go func() {
		closer, lockErr := lock.LockWithWaitObserver("myRepo", "2", true, func(_ bool) (io.Closer, error) {
			close(initStarted)
			<-allowInit
			return utilio.NopCloser, nil
		}, func() func() {
			close(waitStarted)
			return func() {
				close(waitFinished)
			}
		})
		assert.NoError(t, lockErr)
		acquired <- closer
	}()

	<-waitStarted
	utilio.Close(holder)
	<-initStarted
	select {
	case <-waitFinished:
	default:
		t.Fatal("lock wait did not finish before initialization")
	}
	close(allowInit)
	closer := <-acquired
	utilio.Close(closer)
}

func TestLockWithWaitObserverUncontended(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	observed := false
	closer, err := lock.LockWithWaitObserver("myRepo", "1", true, func(bool) (io.Closer, error) {
		return utilio.NopCloser, nil
	}, func() func() {
		observed = true
		return func() {}
	})
	require.NoError(t, err)
	defer utilio.Close(closer)
	assert.False(t, observed)
}

func TestLockWithWaitObserverDuringSharedInitialization(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	initStarted := make(chan struct{})
	allowInit := make(chan struct{})
	releaseInit := sync.OnceFunc(func() { close(allowInit) })
	defer releaseInit()

	type result struct {
		closer io.Closer
		err    error
	}
	first := make(chan result, 1)
	go func() {
		closer, err := lock.Lock("myRepo", "1", true, func(bool) (io.Closer, error) {
			close(initStarted)
			<-allowInit
			return utilio.NopCloser, nil
		})
		first <- result{closer: closer, err: err}
	}()
	<-initStarted

	waitStarted := make(chan struct{}, 1)
	waitFinished := make(chan struct{}, 1)
	secondInit := make(chan struct{}, 1)
	second := make(chan result, 1)
	go func() {
		closer, err := lock.LockWithWaitObserver("myRepo", "1", true, func(bool) (io.Closer, error) {
			secondInit <- struct{}{}
			return utilio.NopCloser, nil
		}, func() func() {
			waitStarted <- struct{}{}
			return func() { waitFinished <- struct{}{} }
		})
		second <- result{closer: closer, err: err}
	}()

	select {
	case <-waitStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("wait observer did not start while initialization held the mutex")
	}
	select {
	case <-waitFinished:
		t.Fatal("wait observer finished before initialization completed")
	default:
	}
	releaseInit()
	firstResult := <-first
	require.NoError(t, firstResult.err)
	defer utilio.Close(firstResult.closer)
	secondResult := <-second
	require.NoError(t, secondResult.err)
	defer utilio.Close(secondResult.closer)
	select {
	case <-waitFinished:
	default:
		t.Fatal("wait observer did not finish on shared admission")
	}
	select {
	case <-secondInit:
		t.Fatal("shared admission unexpectedly initialized the repository")
	default:
	}
}

func TestLockWithWaitObserverConcurrentSameRevision(t *testing.T) {
	t.Parallel()
	lock := NewRepositoryLock()
	holder, err := lock.Lock("myRepo", "1", false, func(bool) (io.Closer, error) {
		return utilio.NopCloser, nil
	})
	require.NoError(t, err)

	type result struct {
		closer io.Closer
		err    error
	}
	started := make(chan struct{}, 2)
	finished := make(chan struct{}, 2)
	acquired := make(chan result, 2)
	for range 2 {
		go func() {
			closer, err := lock.LockWithWaitObserver("myRepo", "2", true, func(bool) (io.Closer, error) {
				return utilio.NopCloser, nil
			}, func() func() {
				started <- struct{}{}
				return func() { finished <- struct{}{} }
			})
			acquired <- result{closer: closer, err: err}
		}()
	}

	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			utilio.Close(holder)
			t.Fatal("timed out waiting for lock contention")
		}
	}
	utilio.Close(holder)

	closers := make([]io.Closer, 0, 2)
	for range 2 {
		select {
		case res := <-acquired:
			require.NoError(t, res.err)
			closers = append(closers, res.closer)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out acquiring shared revision")
		}
	}
	for range 2 {
		select {
		case <-finished:
		default:
			t.Fatal("lock wait observer did not finish")
		}
	}
	for _, closer := range closers {
		utilio.Close(closer)
	}
}
