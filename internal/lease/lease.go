// Package lease defines the lease manager contract frozen in docs/api.md.
// The implementation, NewManager(epoch uint32, clock Clock, maxLifetime time.Duration), lands in issue #6.
package lease

import "time"

// Clock must return times carrying a monotonic reading, as time.Now does.
type Clock interface {
	Now() time.Time
}

type Manager interface {
	Acquire(key string, ttl time.Duration) (leaseID string, gen uint64, ok bool)
	Renew(key, leaseID string, ttl time.Duration) bool
	Validate(key, leaseID string, gen uint64) bool // used inside the commit critical section
	Release(key, leaseID string) bool
}

func Generation(epoch uint32, counter uint32) uint64 {
	return uint64(epoch)<<32 | uint64(counter)
}
