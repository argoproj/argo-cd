package repository

import (
	"fmt"
	"io"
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
	return r.LockWithWaitObserver(path, revision, allowConcurrent, init, nil)
}

// LockWithWaitObserver acquires the repository lock and reports actual lock waiting separately from initialization.
func (r *repositoryLock) LockWithWaitObserver(path string, revision string, allowConcurrent bool, init func(clean bool) (io.Closer, error), observeWait func() func()) (io.Closer, error) {
	r.lock.Lock()
	state, ok := r.stateByKey[path]
	if !ok {
		state = &repositoryState{}
		state.cond = sync.NewCond(&state.mutex)
		r.stateByKey[path] = state
	}
	r.lock.Unlock()

	closer := utilio.NewCloser(func() error {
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
	})

	var finishWait func()
	for {
		if observeWait == nil {
			state.mutex.Lock()
		} else if !state.mutex.TryLock() {
			if finishWait == nil {
				finishWait = observeWait()
			}
			state.mutex.Lock()
		}
		if state.revision == "" {
			if finishWait != nil {
				finishWait()
			}
			// no in progress operation for that repo. Go ahead.
			// clean is required when:
			//   - the previous operation was non-concurrent (it may have left exclusive state), OR
			//   - the revision has changed since the last operation (untracked files from the previous
			//     revision, e.g. vendored Helm charts and the .argocd-helm-dep-up marker, must be removed).
			revisionChanged := state.lastRevision != revision
			needsClean := !state.allowConcurrent || revisionChanged
			initCloser, err := init(needsClean)
			if err != nil {
				state.cond.L.Unlock()
				return nil, fmt.Errorf("failed to initialize repository resources: %w", err)
			}
			state.initCloser = initCloser
			state.revision = revision
			state.processCount = 1
			state.allowConcurrent = allowConcurrent
			state.cond.L.Unlock()
			return closer, nil
		} else if state.revision == revision && state.allowConcurrent && allowConcurrent {
			if finishWait != nil {
				finishWait()
			}
			// same revision already processing and concurrent processing allowed. Increment process count and go ahead.
			state.processCount++
			state.cond.L.Unlock()
			return closer, nil
		}
		if finishWait == nil && observeWait != nil {
			finishWait = observeWait()
		}
		state.cond.Wait()
		// wait when all in-flight processes of this revision complete and try again
		state.cond.L.Unlock()
	}
}

type repositoryState struct {
	mutex           sync.Mutex
	cond            *sync.Cond
	revision        string
	lastRevision    string
	initCloser      io.Closer
	processCount    int
	allowConcurrent bool
}
