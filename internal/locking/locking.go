// Package locking serves the locking strategy (the lease endpoints and
// commit-locked) on top of internal/lease. Data lives in memory for now. The
// storage engine from #2 and the WAL and epoch file from #4 replace it later.
package locking

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/lease"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const maxBodyBytes = 1 << 20

// ErrReusedRequest means a requestId came back with a different key or value.
var ErrReusedRequest = errors.New("requestId reused with a different request")

type entry struct {
	value   string
	version uint64
}

type dedupRecord struct {
	key, value string
	resp       api.CommitResponse
}

type Node struct {
	nodeID      string
	epoch       uint32
	ttl         time.Duration // default and maximum lease TTL
	maxLifetime time.Duration
	clock       lease.Clock

	// One mutex covers data, dedup and every lease call, so the lease check
	// and the write in CommitLocked cannot be split by another request.
	mu     sync.Mutex
	data   map[string]entry
	dedup  map[string]dedupRecord
	leases lease.Manager

	reg      *prometheus.Registry
	leaseOps *prometheus.CounterVec
	commits  *prometheus.CounterVec
}

func NewNode(nodeID string, epoch uint32, clock lease.Clock, ttl, maxLifetime time.Duration) *Node {
	if clock == nil {
		clock = lease.RealClock{}
	}
	n := &Node{
		nodeID:      nodeID,
		epoch:       epoch,
		ttl:         ttl,
		maxLifetime: maxLifetime,
		clock:       clock,
		data:        map[string]entry{},
		dedup:       map[string]dedupRecord{},
		leases:      lease.NewManager(epoch, clock, maxLifetime),
		reg:         prometheus.NewRegistry(),
		leaseOps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cass_leases_total", Help: "Lease outcomes by result.",
		}, []string{"result"}),
		commits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cass_commits_total", Help: "Commit outcomes by result and strategy.",
		}, []string{"result", "strategy"}),
	}
	n.reg.MustRegister(n.leaseOps, n.commits)
	return n
}

func (n *Node) Epoch() uint32 { return n.epoch }

// Restart stands in for a process restart until #4 lands. The real node first
// replays its WAL. Here the data is lost, but the epoch goes up, which is what
// makes every old lease fail.
func (n *Node) Restart() *Node {
	return NewNode(n.nodeID, n.epoch+1, n.clock, n.ttl, n.maxLifetime)
}

// capTTL applies the ttlMs rule: 0 means the default, and never above it.
func (n *Node) capTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 || ttl > n.ttl {
		return n.ttl
	}
	return ttl
}

func (n *Node) Get(key string) api.GetResponse {
	n.mu.Lock()
	defer n.mu.Unlock()
	e := n.data[key]
	return api.GetResponse{Value: e.value, Version: e.version}
}

func (n *Node) Acquire(key string, ttl time.Duration) api.LeaseResponse {
	n.mu.Lock()
	defer n.mu.Unlock()

	id, gen, ok := n.leases.Acquire(key, n.capTTL(ttl))
	if !ok {
		n.leaseOps.WithLabelValues(api.ResultHeld).Inc()
		return api.LeaseResponse{Result: api.ResultHeld}
	}
	n.leaseOps.WithLabelValues(api.ResultAcquired).Inc()
	return api.LeaseResponse{Result: api.ResultAcquired, LeaseID: id, FencingGeneration: gen}
}

func (n *Node) Renew(key, leaseID string, ttl time.Duration) api.ResultResponse {
	n.mu.Lock()
	defer n.mu.Unlock()

	if !n.leases.Renew(key, leaseID, n.capTTL(ttl)) {
		n.leaseOps.WithLabelValues(api.ResultExpired).Inc()
		return api.ResultResponse{Result: api.ResultExpired}
	}
	n.leaseOps.WithLabelValues(api.ResultRenewed).Inc()
	return api.ResultResponse{Result: api.ResultRenewed}
}

func (n *Node) Release(key, leaseID string) api.ResultResponse {
	n.mu.Lock()
	defer n.mu.Unlock()

	if !n.leases.Release(key, leaseID) {
		n.leaseOps.WithLabelValues(api.ResultExpired).Inc()
		return api.ResultResponse{Result: api.ResultExpired}
	}
	n.leaseOps.WithLabelValues(api.ResultReleased).Inc()
	return api.ResultResponse{Result: api.ResultReleased}
}

func (n *Node) CommitLocked(key, leaseID string, gen uint64, value, requestID string) (api.CommitResponse, error) {
	if requestID == "" {
		return api.CommitResponse{}, errors.New("requestId is required")
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	cur := n.data[key]

	// Dedup comes before the lease check, so retrying a commit that already
	// went through gets its first answer instead of rejected.
	if rec, seen := n.dedup[requestID]; seen {
		if rec.key != key || rec.value != value {
			return api.CommitResponse{}, ErrReusedRequest
		}
		return rec.resp, nil // not counted again in cass_commits_total
	}

	if !n.leases.Validate(key, leaseID, gen) {
		n.commits.WithLabelValues(api.ResultRejected, string(api.Locking)).Inc()
		return api.CommitResponse{Result: api.ResultRejected, Version: cur.version}, nil
	}

	next := entry{value: value, version: cur.version + 1}
	n.data[key] = next
	resp := api.CommitResponse{Result: api.ResultCommitted, Version: next.version}
	n.dedup[requestID] = dedupRecord{key: key, value: value, resp: resp}
	n.commits.WithLabelValues(api.ResultCommitted, string(api.Locking)).Inc()
	return resp, nil
}

// Handler serves only the locking endpoints. The node from #2 will mount them
// next to its baseline and OCC endpoints.
func (n *Node) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /kv/{key}", n.keyed(n.handleGet))
	mux.HandleFunc("POST /kv/{key}/lease", n.keyed(n.handleAcquire))
	mux.HandleFunc("POST /kv/{key}/lease/{leaseId}/renew", n.keyed(n.handleRenew))
	mux.HandleFunc("DELETE /kv/{key}/lease/{leaseId}", n.keyed(n.handleRelease))
	mux.HandleFunc("POST /kv/{key}/commit-locked", n.keyed(n.handleCommitLocked))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, api.HealthResponse{NodeID: n.nodeID, Strategy: api.Locking, Epoch: n.epoch})
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(n.reg, promhttp.HandlerOpts{}))
	return mux
}

// keyed answers 400 for a bad key before the handler runs.
func (n *Node) keyed(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !api.ValidKey(r.PathValue("key")) {
			writeJSON(w, http.StatusBadRequest, api.ErrorResponse{Error: fmt.Sprintf("invalid key %q", r.PathValue("key"))})
			return
		}
		h(w, r)
	}
}

func (n *Node) handleGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, n.Get(r.PathValue("key")))
}

func (n *Node) handleAcquire(w http.ResponseWriter, r *http.Request) {
	ttl, err := n.requestTTL(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, api.ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, n.Acquire(r.PathValue("key"), ttl))
}

func (n *Node) handleRenew(w http.ResponseWriter, r *http.Request) {
	ttl, err := n.requestTTL(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, api.ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, n.Renew(r.PathValue("key"), r.PathValue("leaseId"), ttl))
}

func (n *Node) handleRelease(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, n.Release(r.PathValue("key"), r.PathValue("leaseId")))
}

func (n *Node) handleCommitLocked(w http.ResponseWriter, r *http.Request) {
	var req api.CommitLockedRequest
	if err := decodeBody(r, &req, []string{"leaseId", "fencingGeneration", "value", "requestId"}, true); err != nil {
		writeJSON(w, http.StatusBadRequest, api.ErrorResponse{Error: fmt.Sprintf("bad body: %v", err)})
		return
	}
	resp, err := n.CommitLocked(r.PathValue("key"), req.LeaseID, req.FencingGeneration, req.Value, req.RequestID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, api.ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// requestTTL reads the optional ttlMs. It compares in milliseconds before
// converting, because a huge ttlMs would overflow time.Duration.
func (n *Node) requestTTL(r *http.Request) (time.Duration, error) {
	var req api.LeaseRequest
	if err := decodeBody(r, &req, []string{"ttlMs"}, false); err != nil {
		return 0, err
	}
	if req.TTLMs < 0 {
		return 0, errors.New("ttlMs must not be negative")
	}
	if req.TTLMs == 0 || req.TTLMs > n.ttl.Milliseconds() {
		return n.ttl, nil
	}
	return time.Duration(req.TTLMs) * time.Millisecond, nil
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// decodeBody accepts one JSON object whose keys all come from fields, spelled
// exactly. Go's decoder matches names without case, so "VALUE" would fill
// Value. That is why the names are checked by hand here. When required is
// true, every field must be present and not null, and an empty body fails.
func decodeBody(r *http.Request, dst any, fields []string, required bool) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return err
	}
	if len(body) > maxBodyBytes {
		return errors.New("body too large")
	}
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		if required {
			return errors.New("empty body")
		}
		return nil
	}
	if body[0] != '{' {
		return errors.New("body must be a JSON object")
	}

	// json.Unmarshal also fails if anything follows the object.
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return err
	}
	for name := range raw {
		if !slices.Contains(fields, name) {
			return fmt.Errorf("unknown field %q", name)
		}
	}
	if required {
		for _, f := range fields {
			if v, present := raw[f]; !present || string(v) == "null" {
				return fmt.Errorf("missing field %q", f)
			}
		}
	}
	return json.Unmarshal(body, dst)
}
