// Package shard loads the static shard map (see docs/api.md section 7.1) and
// resolves each key to one owning node. The same file is read by every node
// and every client, so routing is identical across the cluster.
package shard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"regexp"
	"sort"
	"strconv"
)

// defaultVNodes is the number of virtual placements per node on the ring.
// 128 keeps the spread tight enough that no node holds more than ~40% of
// 10,000 random keys (issue #3 acceptance), while the ring stays small enough
// that building it is instant.
const defaultVNodes = 128

// Node is one entry in the shard map file.
type Node struct {
	ID   string `json:"id"`
	Addr string `json:"addr"`
}

// Map is the parsed shard map file.
type Map struct {
	VNodes int    `json:"vnodes,omitempty"`
	Nodes  []Node `json:"nodes"`
}

// Load reads and validates a shard map file. The file is JSON of the form
// {"vnodes":128,"nodes":[{"id":"node-1","addr":"host:port"}, ...]}.
// vnodes defaults to defaultVNodes when missing or zero.
func Load(path string) (*Map, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m Map
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("shard map %s: %w", path, err)
	}
	if err := m.validate(); err != nil {
		return nil, fmt.Errorf("shard map %s: %w", path, err)
	}
	return &m, nil
}

var nodeIDRE = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,64}$`)

func (m *Map) validate() error {
	if m.VNodes == 0 {
		m.VNodes = defaultVNodes
	}
	if m.VNodes < 1 || m.VNodes > 4096 {
		return fmt.Errorf("vnodes %d out of range 1..4096", m.VNodes)
	}
	if len(m.Nodes) == 0 {
		return errors.New("nodes list is empty")
	}
	seenID := map[string]bool{}
	// seenAddr dedups by exact string, so localhost:8080 and 127.0.0.1:8080
	// (or an IPv6 literal written two different ways) are NOT caught. Doing
	// name resolution here would couple the shard map to DNS; the frozen
	// contract (docs/api.md section 7.1) says addresses are compared as strings.
	seenAddr := map[string]bool{}
	for i, n := range m.Nodes {
		if !nodeIDRE.MatchString(n.ID) {
			return fmt.Errorf("node %d: bad id %q", i, n.ID)
		}
		if seenID[n.ID] {
			return fmt.Errorf("node %d: duplicate id %q", i, n.ID)
		}
		seenID[n.ID] = true
		host, port, err := net.SplitHostPort(n.Addr)
		if err != nil || host == "" {
			return fmt.Errorf("node %q: bad addr %q", n.ID, n.Addr)
		}
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return fmt.Errorf("node %q: bad port in %q", n.ID, n.Addr)
		}
		if seenAddr[n.Addr] {
			return fmt.Errorf("node %q: duplicate addr %q", n.ID, n.Addr)
		}
		seenAddr[n.Addr] = true
	}
	// Sort the slice so hashing never depends on the file's node order. Two
	// maps with the same {id, addr} pairs always produce the same ring.
	sort.Slice(m.Nodes, func(i, j int) bool { return m.Nodes[i].ID < m.Nodes[j].ID })
	return nil
}

// ByID returns the node with the given id, or nil if none.
func (m *Map) ByID(id string) *Node {
	for i := range m.Nodes {
		if m.Nodes[i].ID == id {
			return &m.Nodes[i]
		}
	}
	return nil
}
