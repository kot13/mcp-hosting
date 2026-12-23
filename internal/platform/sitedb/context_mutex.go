package sitedb

import (
	"context"

	"golang.org/x/sync/semaphore"
)

// contextMutex also satisfies sync.Locker for existing synchronous callers.
type contextMutex struct {
	gate *semaphore.Weighted
}

func newContextMutex() *contextMutex {
	return &contextMutex{gate: semaphore.NewWeighted(1)}
}

func (m *contextMutex) Lock() {
	_ = m.LockContext(context.Background())
}

func (m *contextMutex) LockContext(ctx context.Context) error {
	return m.gate.Acquire(ctx, 1)
}

func (m *contextMutex) Unlock() {
	m.gate.Release(1)
}
