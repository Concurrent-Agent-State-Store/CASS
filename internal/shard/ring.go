package shard

import (
	"crypto/sha1"
	"encoding/binary"
	"fmt"
	"sort"
)

// Ring picks the owner of each key by consistent hashing. For each node we
// place VNodes virtual points on the ring; a key goes to the next point
// clockwise. Removing or adding a node only moves a small slice of keys.
//
// The hash (see hash() below) depends only on node IDs and vnode count, so
// placement is identical across machines and restarts — which is what the
// shard map promises.
type Ring struct {
	nodes  map[uint64]string // point on the ring -> node id
	points []uint64          // sorted keys of nodes
	m      *Map
}

// NewRing builds the ring from a loaded map. A nil map, or one with no
// nodes, yields an empty ring: Owner returns "" and OwnerNode returns nil so
// callers can distinguish a misconfigured client from a 421. Load rejects
// both of these at parse time, so the only way to reach this branch is a
// caller constructing a *Map by hand (e.g. a test that forgot the nodes).
func NewRing(m *Map) *Ring {
	if m == nil || len(m.Nodes) == 0 {
		return &Ring{nodes: map[uint64]string{}, m: m}
	}
	r := &Ring{nodes: map[uint64]string{}, m: m}
	vnodes := m.VNodes
	if vnodes == 0 {
		vnodes = defaultVNodes
	}
	for _, n := range m.Nodes {
		for v := 0; v < vnodes; v++ {
			point := hash(fmt.Sprintf("%s#%d", n.ID, v))
			// Two IDs could in principle collide; keep the lower id so the
			// ring is still deterministic in that unlikely case.
			if existing, ok := r.nodes[point]; !ok || n.ID < existing {
				r.nodes[point] = n.ID
			}
		}
	}
	r.points = make([]uint64, 0, len(r.nodes))
	for p := range r.nodes {
		r.points = append(r.points, p)
	}
	sort.Slice(r.points, func(i, j int) bool { return r.points[i] < r.points[j] })
	return r
}

// Owner returns the node id that owns key, or "" if the ring is empty.
func (r *Ring) Owner(key string) string {
	if len(r.points) == 0 {
		return ""
	}
	h := hash(key)
	// Smallest point >= h; wrap to the first if there is none.
	i := sort.Search(len(r.points), func(i int) bool { return r.points[i] >= h })
	if i == len(r.points) {
		i = 0
	}
	return r.nodes[r.points[i]]
}

// OwnerNode returns the full Node entry for key's owner, or nil if the ring
// is empty or the map has no such id.
func (r *Ring) OwnerNode(key string) *Node {
	if r.m == nil {
		return nil
	}
	return r.m.ByID(r.Owner(key))
}

// ByID looks a node up by id in the ring's shard map.
func (r *Ring) ByID(id string) *Node {
	if r.m == nil {
		return nil
	}
	return r.m.ByID(id)
}

// Nodes returns the ring's full node list, for startup checks.
func (r *Ring) Nodes() []Node {
	if r.m == nil {
		return nil
	}
	return r.m.Nodes
}

// hash is the first 8 bytes of SHA-1, read big-endian. SHA-1 scatters short
// inputs like "node-1#0" uniformly, which FNV-1a does not: with FNV-1a over
// short strings the vnode points cluster and one node holds >40% of keys
// on the 3-node layout (confirmed on 10,000 random and sequential keys).
// SHA-1 is in the standard library, deterministic, and gives the acceptance
// spread with 128 vnodes. Not used for security.
func hash(s string) uint64 {
	sum := sha1.Sum([]byte(s))
	return binary.BigEndian.Uint64(sum[:8])
}
