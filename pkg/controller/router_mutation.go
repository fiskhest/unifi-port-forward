package controller

import (
	"context"
	"errors"
	"sync"
)

var errRouterMutationLockNotConfigured = errors.New("router mutation lock is not configured")

// RouterMutationLock serializes router mutations across controllers that share
// the same router connection. A transaction must contain only the router read,
// conflict check, write and any in-memory bookkeeping tied to that write. It
// must not contain Kubernetes API calls, events, retries or sleeps.
//
// A transaction must not call Do again; the lock is not reentrant.
type RouterMutationLock struct {
	sem chan struct{}

	// serviceLocks serializes a Service's read-through-write sequence between
	// the Service reconciler and periodic drift correction without holding the
	// router transaction across Kubernetes reads.
	serviceMu    sync.Mutex
	serviceLocks map[string]*serviceLockEntry // guarded by serviceMu
}

type serviceLockEntry struct {
	sem  chan struct{}
	refs int
}

// NewRouterMutationLock creates a lock for one router connection.
func NewRouterMutationLock() *RouterMutationLock {
	return &RouterMutationLock{
		sem:          make(chan struct{}, 1),
		serviceLocks: make(map[string]*serviceLockEntry),
	}
}

func (l *RouterMutationLock) validate() error {
	if l == nil || l.sem == nil {
		return errRouterMutationLockNotConfigured
	}
	return nil
}

// Do runs fn as one router mutation transaction.
func (l *RouterMutationLock) Do(ctx context.Context, fn func() error) error {
	if err := l.validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case l.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-l.sem
		return err
	}
	defer func() { <-l.sem }()
	return fn()
}

// lockService serializes work for one Service key across reconcilers. It waits
// for the lock or ctx cancellation and removes idle entries so churned Services
// do not grow the map forever.
func (l *RouterMutationLock) lockService(ctx context.Context, serviceKey string) (func(), error) {
	if err := l.validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	l.serviceMu.Lock()
	if l.serviceLocks == nil {
		l.serviceLocks = make(map[string]*serviceLockEntry)
	}
	entry := l.serviceLocks[serviceKey]
	if entry == nil {
		entry = &serviceLockEntry{sem: make(chan struct{}, 1)}
		entry.sem <- struct{}{}
		l.serviceLocks[serviceKey] = entry
	}
	entry.refs++
	l.serviceMu.Unlock()

	releaseRef := func() {
		l.serviceMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(l.serviceLocks, serviceKey)
		}
		l.serviceMu.Unlock()
	}

	select {
	case <-entry.sem:
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		entry.sem <- struct{}{}
		releaseRef()
		return nil, err
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			entry.sem <- struct{}{}
			releaseRef()
		})
	}, nil
}
