package sitedb

import (
	"context"

	"golang.org/x/sync/semaphore"
)

const deliveryLockWeight = 1 << 30

type deliveryLock struct {
	gate *semaphore.Weighted
	refs int
}

// LockDelivery protects an outgoing attempt from publication and redaction.
// It consumes no database handle and does not block business transactions.
func (m *Manager) LockDelivery(ctx context.Context, siteID string) (func(), error) {
	return m.lockDelivery(ctx, siteID, 1)
}

// LockDeliveryChange drains active attempts before changing their destination
// or erasing their payload. Take it before any schema or database write lock.
func (m *Manager) LockDeliveryChange(ctx context.Context, siteID string) (func(), error) {
	return m.lockDelivery(ctx, siteID, deliveryLockWeight)
}

func (m *Manager) lockDelivery(ctx context.Context, siteID string, weight int64) (func(), error) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrClosed
	}
	lock := m.deliveryLocks[siteID]
	if lock == nil {
		lock = &deliveryLock{gate: semaphore.NewWeighted(deliveryLockWeight)}
		m.deliveryLocks[siteID] = lock
	}
	lock.refs++
	m.mu.Unlock()
	releaseRef := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		lock.refs--
		if lock.refs == 0 {
			delete(m.deliveryLocks, siteID)
		}
	}
	if err := lock.gate.Acquire(ctx, weight); err != nil {
		releaseRef()
		return nil, err
	}
	return func() {
		lock.gate.Release(weight)
		releaseRef()
	}, nil
}
