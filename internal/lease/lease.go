// Package lease implements the lease manager from docs/api.md section 6.
package lease

import (
	"fmt"
	"sync"
	"time"
)

// Clock must return times carrying a monotonic reading, as time.Now does.
type Clock interface {
	Now() time.Time
}

// RealClock uses time.Now. Tests pass a fake clock so they never sleep.
type RealClock struct{}

func (RealClock) Now() time.Time { return time.Now() }

type Manager interface {
	Acquire(key string, ttl time.Duration) (leaseID string, gen uint64, ok bool)
	Renew(key, leaseID string, ttl time.Duration) bool
	Validate(key, leaseID string, gen uint64) bool // used inside the commit critical section
	Release(key, leaseID string) bool
}

// Generation puts the epoch in the high 32 bits, so every lease issued after a
// restart outranks every lease issued before it.
func Generation(epoch uint32, counter uint32) uint64 {
	return uint64(epoch)<<32 | uint64(counter)
}

type leaseRecord struct {
	id         string
	gen        uint64
	acquiredAt time.Time
	expiresAt  time.Time
}

type manager struct {
	epoch       uint32
	clock       Clock
	maxLifetime time.Duration

	mu      sync.Mutex
	leases  map[string]*leaseRecord
	counter uint32
}

// NewManager starts with no leases, so after a restart every old lease fails
// Validate without any disk write.
func NewManager(epoch uint32, clock Clock, maxLifetime time.Duration) Manager {
	if clock == nil {
		clock = RealClock{}
	}
	return &manager{
		epoch:       epoch,
		clock:       clock,
		maxLifetime: maxLifetime,
		leases:      map[string]*leaseRecord{},
	}
}

// expiry returns now+ttl but never later than acquiredAt+maxLifetime.
func (m *manager) expiry(acquiredAt, now time.Time, ttl time.Duration) time.Time {
	exp := now.Add(ttl)
	limit := acquiredAt.Add(m.maxLifetime)
	if limit.Before(exp) {
		return limit
	}
	return exp
}

// live returns the key's lease only if the id matches and it has not expired.
func (m *manager) live(key, leaseID string, now time.Time) *leaseRecord {
	l := m.leases[key]
	if l == nil || l.id != leaseID || !now.Before(l.expiresAt) {
		return nil
	}
	return l
}

func (m *manager) Acquire(key string, ttl time.Duration) (string, uint64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock.Now()

	// Fail fast if someone holds an unexpired lease on this key.
	if l := m.leases[key]; l != nil && now.Before(l.expiresAt) {
		return "", 0, false
	}

	// The uint32 counter would wrap after 2^32 acquires in one epoch. No
	// experiment gets near that, so there is no check for it.
	m.counter++
	gen := Generation(m.epoch, m.counter)
	l := &leaseRecord{
		id:         fmt.Sprintf("l%x", gen),
		gen:        gen,
		acquiredAt: now,
		expiresAt:  m.expiry(now, now, ttl),
	}
	m.leases[key] = l
	return l.id, gen, true
}

// Renew fails once the lease has expired. That also covers the max lifetime,
// because expiresAt is never set past it.
func (m *manager) Renew(key, leaseID string, ttl time.Duration) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock.Now()

	l := m.live(key, leaseID, now)
	if l == nil {
		return false
	}
	l.expiresAt = m.expiry(l.acquiredAt, now, ttl)
	return true
}

func (m *manager) Validate(key, leaseID string, gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	l := m.live(key, leaseID, m.clock.Now())
	return l != nil && l.gen == gen
}

// Release with a wrong or expired id does nothing, so it can never drop
// another agent's lease.
func (m *manager) Release(key, leaseID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.live(key, leaseID, m.clock.Now()) == nil {
		return false
	}
	delete(m.leases, key)
	return true
}
