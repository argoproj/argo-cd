package repository

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	utilio "github.com/argoproj/argo-cd/v3/util/io"
)

func NewRepositoryLock() *repositoryLock {
	return &repositoryLock{stateByKey: map[string]*repositoryState{}}
}

type repositoryLock struct {
	lock       sync.Mutex
	stateByKey map[string]*repositoryState
}

// Lock acquires lock unless lock is already acquired with the same commit and allowConcurrent is set to true
// The init callback receives `clean` parameter which indicates if repo state must be cleaned after running non-concurrent operation.
// The first init always runs with `clean` set to true because we cannot be sure about initial repo state.
// clean is also set to true when revision being checked out differs from the last completed revision so that
// untracked files left by the previous run are removed before the new revision is processed.
func (r *repositoryLock) Lock(path string, revision string, allowConcurrent bool, init func(clean bool) (io.Closer, error)) (io.Closer, error) {
	return r.state(path).lock(revision, allowConcurrent, init)
}

type repositoryState struct {
	cond            *sync.Cond
	revision        string
	lastRevision    string
	initCloser      io.Closer
	processCount    int
	allowConcurrent bool
}

// state returns the lock state of the repository at path, creating it if needed.
func (r *repositoryLock) state(path string) *repositoryState {
	r.lock.Lock()
	defer r.lock.Unlock()
	state, ok := r.stateByKey[path]
	if !ok {
		state = &repositoryState{cond: &sync.Cond{L: &sync.Mutex{}}}
		r.stateByKey[path] = state
	}
	return state
}

// available reports whether a lock at revision could be acquired now. The caller must hold state.cond.L.
func (state *repositoryState) available(revision string, allowConcurrent bool) bool {
	// no in progress operation for that repo, or same revision already processing and concurrent processing allowed.
	return state.revision == "" || (state.revision == revision && state.allowConcurrent && allowConcurrent)
}

// tryLock acquires the lock if it is available, without waiting. acquired is false if it is not available.
func (state *repositoryState) tryLock(revision string, allowConcurrent bool, init func(clean bool) (io.Closer, error)) (closer io.Closer, acquired bool, err error) {
	state.cond.L.Lock()
	defer state.cond.L.Unlock()
	if !state.available(revision, allowConcurrent) {
		return nil, false, nil
	}
	if state.revision == "" {
		// no in progress operation for that repo. Go ahead.
		// clean is required when:
		//   - the previous operation was non-concurrent (it may have left exclusive state), OR
		//   - the revision has changed since the last operation (untracked files from the previous
		//     revision, e.g. vendored Helm charts and the .argocd-helm-dep-up marker, must be removed).
		revisionChanged := state.lastRevision != revision
		needsClean := !state.allowConcurrent || revisionChanged
		initCloser, err := init(needsClean)
		if err != nil {
			// The lock is not taken, so nothing else will release what init set up before it failed.
			if initCloser != nil {
				err = errors.Join(err, initCloser.Close())
			}
			return nil, false, fmt.Errorf("failed to initialize repository resources: %w", err)
		}
		state.initCloser = initCloser
		state.revision = revision
		state.processCount = 1
		state.allowConcurrent = allowConcurrent
	} else {
		// same revision already processing and concurrent processing allowed. Increment process count and go ahead.
		state.processCount++
	}
	return utilio.NewCloser(state.unlock), true, nil
}

// lock acquires the lock, waiting until it is available.
func (state *repositoryState) lock(revision string, allowConcurrent bool, init func(clean bool) (io.Closer, error)) (io.Closer, error) {
	for {
		closer, acquired, err := state.tryLock(revision, allowConcurrent, init)
		if err != nil || acquired {
			return closer, err
		}
		// wait when all in-flight processes of this revision complete and try again
		state.waitAvailable(revision, allowConcurrent)
	}
}

// waitAvailable blocks until a lock at revision could be acquired. It does not acquire it, so the caller must try
// again and may find it taken by someone else.
func (state *repositoryState) waitAvailable(revision string, allowConcurrent bool) {
	state.cond.L.Lock()
	defer state.cond.L.Unlock()
	for !state.available(revision, allowConcurrent) {
		state.cond.Wait()
	}
}

// unlock releases one acquisition of the lock.
func (state *repositoryState) unlock() error {
	state.cond.L.Lock()
	notify := false
	state.processCount--
	var err error
	if state.processCount == 0 {
		notify = true
		state.lastRevision = state.revision
		state.revision = ""
		err = state.initCloser.Close()
	}

	state.cond.L.Unlock()
	if notify {
		state.cond.Broadcast()
	}
	if err != nil {
		return fmt.Errorf("init closer failed: %w", err)
	}
	return nil
}

// lockRequest describes one repository lock acquired by LockAll. The fields have the same meaning as the
// arguments of Lock.
type lockRequest struct {
	path            string
	revision        string
	allowConcurrent bool
	init            func(clean bool) (io.Closer, error)
	// errorContext, if set, prefixes the error returned when this lock cannot be acquired, so that the caller can
	// tell which of the requested repositories failed.
	errorContext string
}

// lockAllAttempts is the number of times LockAll tries to acquire all of its locks without holding any of them while
// waiting, before it falls back to waiting for them one by one in path order.
const lockAllAttempts = 3

// LockAll acquires the locks of several repositories for one operation.
//
// Operations that need more than one repository (e.g. multi-source applications whose sources $ref other
// repositories) must take all of their locks through LockAll instead of nesting Lock calls, so that two operations
// that need overlapping sets of repositories at different revisions cannot each hold a lock the other one is waiting
// for.
//
// LockAll first tries to acquire the locks all or none: it takes every lock that is available without waiting, and if
// one of them is taken at another revision, it releases the locks it already acquired and waits until that lock is
// available. It then takes that lock first, before trying the others again, so that it is not overtaken while it
// checks out the others. While doing so it never waits for a lock while holding another one, so an operation waiting
// for one repository does not block others from using the repositories it also needs. (Trying a lock still waits for
// another operation that is checking out that repository, as the checkout runs while the repository's state is
// locked, just as Lock does.)
//
// If it still cannot acquire all locks after lockAllAttempts attempts, because other operations keep taking them, it
// falls back to acquiring them one by one in path order, waiting for each one while holding the ones before it. This
// bounds the number of retries (each of which may repeat a checkout) and guarantees progress. It cannot deadlock:
// operations wait for a repository lock while holding another one only in that fall back, always in the same order,
// and every other caller takes a single repository lock at a time. (Waiting for another operation's checkout, as
// described above, cannot close a cycle either, because a checkout never waits for a repository lock.)
//
// Requests for the same path and revision are merged into one lock, which allows concurrent processing only
// if every merged request allows it. Requests for the same path at different revisions are an error, as one
// operation cannot have a repository checked out at two revisions at once.
//
// If a lock fails to initialize, the locks already acquired are released and the error is returned. The returned
// closer releases all locks, in reverse order of acquisition.
func (r *repositoryLock) LockAll(requests []lockRequest) (io.Closer, error) {
	merged := make([]lockRequest, 0, len(requests))
	byPath := make(map[string]int, len(requests))
	for _, req := range requests {
		i, ok := byPath[req.path]
		if !ok {
			byPath[req.path] = len(merged)
			merged = append(merged, req)
			continue
		}
		if merged[i].revision != req.revision {
			return nil, fmt.Errorf("cannot lock the same repository at revision %q while also locking it at revision %q", req.revision, merged[i].revision)
		}
		merged[i].allowConcurrent = merged[i].allowConcurrent && req.allowConcurrent
	}
	slices.SortFunc(merged, func(a, b lockRequest) int {
		return strings.Compare(a.path, b.path)
	})
	states := make([]*repositoryState, len(merged))
	for i, req := range merged {
		states[i] = r.state(req.path)
	}

	// first is the lock that the previous attempt waited for, which is tried before the others.
	first := -1
	for attempt := 1; ; attempt++ {
		held := &heldLocks{}
		order := make([]int, 0, len(merged))
		if first >= 0 {
			order = append(order, first)
		}
		for i := range merged {
			if i != first {
				order = append(order, i)
			}
		}
		if attempt > lockAllAttempts {
			// Fall back to waiting for each lock in path order while holding the previous ones.
			for i, req := range merged {
				closer, err := states[i].lock(req.revision, req.allowConcurrent, req.init)
				if err != nil {
					return nil, held.fail(req, err)
				}
				held.add(closer)
			}
			return utilio.NewCloser(held.release), nil
		}
		blocked := -1
		for _, i := range order {
			req := merged[i]
			closer, acquired, err := states[i].tryLock(req.revision, req.allowConcurrent, req.init)
			if err != nil {
				return nil, held.fail(req, err)
			}
			if !acquired {
				blocked = i
				break
			}
			held.add(closer)
		}
		if blocked < 0 {
			return utilio.NewCloser(held.release), nil
		}
		if err := held.release(); err != nil {
			return nil, err
		}
		states[blocked].waitAvailable(merged[blocked].revision, merged[blocked].allowConcurrent)
		first = blocked
	}
}

// heldLocks are the locks acquired so far by one LockAll attempt.
type heldLocks struct {
	closers []io.Closer
}

func (h *heldLocks) add(closer io.Closer) {
	h.closers = append(h.closers, closer)
}

// release releases the held locks in reverse order of acquisition.
func (h *heldLocks) release() error {
	var errs []error
	for _, closer := range slices.Backward(h.closers) {
		if err := closer.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	h.closers = nil
	return errors.Join(errs...)
}

// fail releases the held locks after req could not be acquired, and returns err with req's error context.
func (h *heldLocks) fail(req lockRequest, err error) error {
	if req.errorContext != "" {
		err = fmt.Errorf("%s: %w", req.errorContext, err)
	}
	if releaseErr := h.release(); releaseErr != nil {
		err = errors.Join(err, releaseErr)
	}
	return err
}
