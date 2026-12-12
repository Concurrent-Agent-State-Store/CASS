package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/lease"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/metrics"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const mockEpoch uint32 = 1

type Config struct {
	Strategy         api.Strategy
	NodeID           string
	LeaseTTL         time.Duration
	LeaseMaxLifetime time.Duration
	Clock            lease.Clock
}

type entry struct {
	value   string
	version uint64
}

type dedupRecord struct {
	key, value string
	resp       api.CommitResponse
}

type leaseRecord struct {
	id         string
	gen        uint64
	acquiredAt time.Time
	expiresAt  time.Time
}

// Server is a single-process, in-memory implementation of docs/api.md.
// One mutex guards all state, so every check-then-write is atomic.
type Server struct {
	cfg Config

	mu      sync.Mutex
	data    map[string]entry
	dedup   map[string]dedupRecord
	leases  map[string]*leaseRecord
	counter uint32

	reg *prometheus.Registry
	m   *metrics.Server
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func NewServer(cfg Config) *Server {
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	reg := prometheus.NewRegistry()
	return &Server{
		cfg:    cfg,
		data:   map[string]entry{},
		dedup:  map[string]dedupRecord{},
		leases: map[string]*leaseRecord{},
		reg:    reg,
		m:      metrics.NewServer(reg),
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /kv/{key}", s.route("get", s.handleGet))
	mux.HandleFunc("POST /kv/{key}/put", s.route("put", s.handlePut))
	mux.HandleFunc("POST /kv/{key}/commit-occ", s.route("commit_occ", s.handleCommitOCC))
	mux.HandleFunc("POST /kv/{key}/lease", s.route("lease_acquire", s.handleAcquire))
	mux.HandleFunc("POST /kv/{key}/lease/{leaseId}/renew", s.route("lease_renew", s.handleRenew))
	mux.HandleFunc("POST /kv/{key}/commit-locked", s.route("commit_locked", s.handleCommitLocked))
	mux.HandleFunc("DELETE /kv/{key}/lease/{leaseId}", s.route("lease_release", s.handleRelease))
	mux.HandleFunc("GET /healthz", s.route("healthz", s.handleHealthz))
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.reg, promhttp.HandlerOpts{}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// See api.CanonicalPath: a redirect would send the client to another key.
		if !api.CanonicalPath(r.URL.Path) {
			writeJSON(w, badRequest("non-canonical path %q", r.URL.Path))
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// reply is what every handler returns; route writes it and records metrics.
type reply struct {
	status int
	body   any
	result string
	replay bool // a dedup hit; already counted in cass_commits_total
}

func badRequest(format string, args ...any) reply {
	return reply{status: http.StatusBadRequest, body: api.ErrorResponse{Error: fmt.Sprintf(format, args...)}, result: "bad_request"}
}

func ok(body any, result string) reply {
	return reply{status: http.StatusOK, body: body, result: result}
}

func (s *Server) route(op string, h func(*http.Request) reply) http.HandlerFunc {
	strategy := string(s.cfg.Strategy)
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		if key := r.PathValue("key"); op != "healthz" && !api.ValidKey(key) {
			writeJSON(w, badRequest("invalid key %q", key))
			s.m.Requests.WithLabelValues(op, "bad_request", strategy).Inc()
			s.m.Duration.WithLabelValues(op, strategy).Observe(time.Since(start).Seconds())
			return
		}
		rep := h(r)
		writeJSON(w, rep)
		s.m.Requests.WithLabelValues(op, rep.result, strategy).Inc()
		s.m.Duration.WithLabelValues(op, strategy).Observe(time.Since(start).Seconds())
		if rep.status == http.StatusOK {
			switch op {
			case "put", "commit_occ", "commit_locked":
				if !rep.replay {
					s.m.Commits.WithLabelValues(rep.result, strategy).Inc()
				}
			case "lease_acquire", "lease_renew", "lease_release":
				// "rejected" is not a cass_leases_total result in docs/api.md §4.
				if rep.result != api.ResultRejected {
					s.m.Leases.WithLabelValues(rep.result).Inc()
				}
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, rep reply) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rep.status)
	_ = json.NewEncoder(w).Encode(rep.body)
}

func (s *Server) handleGet(r *http.Request) reply {
	s.mu.Lock()
	e := s.data[r.PathValue("key")]
	s.mu.Unlock()
	return ok(api.GetResponse{Value: e.value, Version: e.version}, "ok")
}

func (s *Server) handleHealthz(*http.Request) reply {
	return ok(api.HealthResponse{NodeID: s.cfg.NodeID, Strategy: s.cfg.Strategy, Epoch: mockEpoch}, "ok")
}

// commit runs the shared commit path: strategy gate, dedup, then the
// strategy-specific check, then the write. Caller must not hold s.mu.
func (s *Server) commit(owner api.Strategy, key, value, requestID string, check func(cur entry) bool) reply {
	if requestID == "" {
		return badRequest("requestId is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.data[key]
	if s.cfg.Strategy != owner {
		return ok(api.CommitResponse{Result: api.ResultRejected, Version: cur.version}, api.ResultRejected)
	}
	if rec, seen := s.dedup[requestID]; seen {
		if rec.key != key || rec.value != value {
			return badRequest("requestId reused with a different request")
		}
		rep := ok(rec.resp, rec.resp.Result)
		rep.replay = true
		return rep
	}
	if !check(cur) {
		fail := api.ResultRejected
		if owner == api.OCC {
			fail = api.ResultConflict
		}
		return ok(api.CommitResponse{Result: fail, Version: cur.version}, fail)
	}
	next := entry{value: value, version: cur.version + 1}
	s.data[key] = next
	resp := api.CommitResponse{Result: api.ResultCommitted, Version: next.version}
	s.dedup[requestID] = dedupRecord{key: key, value: value, resp: resp}
	return ok(resp, api.ResultCommitted)
}

func (s *Server) handlePut(r *http.Request) reply {
	var req api.PutRequest
	if err := api.DecodeBody(r.Body, &req, false, "value", "requestId"); err != nil {
		return badRequest("bad body: %v", err)
	}
	return s.commit(api.Baseline, r.PathValue("key"), req.Value, req.RequestID, func(entry) bool { return true })
}

func (s *Server) handleCommitOCC(r *http.Request) reply {
	var req api.CommitOCCRequest
	if err := api.DecodeBody(r.Body, &req, false, "expectedVersion", "value", "requestId"); err != nil {
		return badRequest("bad body: %v", err)
	}
	return s.commit(api.OCC, r.PathValue("key"), req.Value, req.RequestID, func(cur entry) bool {
		return cur.version == req.ExpectedVersion
	})
}

func (s *Server) handleCommitLocked(r *http.Request) reply {
	var req api.CommitLockedRequest
	if err := api.DecodeBody(r.Body, &req, false, "leaseId", "fencingGeneration", "value", "requestId"); err != nil {
		return badRequest("bad body: %v", err)
	}
	key := r.PathValue("key")
	return s.commit(api.Locking, key, req.Value, req.RequestID, func(entry) bool {
		return s.validLocked(key, req.LeaseID, req.FencingGeneration)
	})
}

// validLocked reports whether leaseID is key's current, unexpired lease with
// generation gen. Caller holds s.mu.
func (s *Server) validLocked(key, leaseID string, gen uint64) bool {
	l := s.leases[key]
	return l != nil && l.id == leaseID && l.gen == gen && s.cfg.Clock.Now().Before(l.expiresAt)
}

// ttlFrom applies the ttlMs rules: missing or 0 means the default, larger
// values are capped at the default, negative values are a client bug.
func (s *Server) ttlFrom(r *http.Request) (time.Duration, error) {
	req, err := api.DecodeLeaseBody(r.Body)
	if err != nil {
		return 0, err
	}
	// Compare in milliseconds first: converting a huge ttlMs to a Duration overflows.
	if req.TTLMs == 0 || req.TTLMs > s.cfg.LeaseTTL.Milliseconds() {
		return s.cfg.LeaseTTL, nil
	}
	return time.Duration(req.TTLMs) * time.Millisecond, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// Acquire and renew validate the body before the strategy gate, like the
// commit endpoints, so a malformed body is a 400 under every strategy.
func (s *Server) handleAcquire(r *http.Request) reply {
	ttl, err := s.ttlFrom(r)
	if err != nil {
		return badRequest("bad body: %v", err)
	}
	if s.cfg.Strategy != api.Locking {
		return ok(api.LeaseResponse{Result: api.ResultRejected}, api.ResultRejected)
	}
	key := r.PathValue("key")
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Clock.Now()
	if l := s.leases[key]; l != nil && now.Before(l.expiresAt) {
		return ok(api.LeaseResponse{Result: api.ResultHeld}, api.ResultHeld)
	}
	s.counter++
	gen := lease.Generation(mockEpoch, s.counter)
	l := &leaseRecord{
		id:         fmt.Sprintf("l%x", gen),
		gen:        gen,
		acquiredAt: now,
		// docs/api.md §1.1: acquire sets expiresAt = now + ttl. ttlFrom already
		// caps ttl at --lease-ttl; the --lease-max-lifetime cap applies only on renew.
		expiresAt: now.Add(ttl),
	}
	s.leases[key] = l
	return ok(api.LeaseResponse{Result: api.ResultAcquired, LeaseID: l.id, FencingGeneration: gen}, api.ResultAcquired)
}

func (s *Server) handleRenew(r *http.Request) reply {
	ttl, err := s.ttlFrom(r)
	if err != nil {
		return badRequest("bad body: %v", err)
	}
	if s.cfg.Strategy != api.Locking {
		return ok(api.ResultResponse{Result: api.ResultRejected}, api.ResultRejected)
	}
	key, id := r.PathValue("key"), r.PathValue("leaseId")
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Clock.Now()
	l := s.leases[key]
	// expiresAt never passes acquiredAt+maxLifetime, so this check also ends
	// leases that reached their max lifetime.
	if l == nil || l.id != id || !now.Before(l.expiresAt) {
		return ok(api.ResultResponse{Result: api.ResultExpired}, api.ResultExpired)
	}
	l.expiresAt = minTime(now.Add(ttl), l.acquiredAt.Add(s.cfg.LeaseMaxLifetime))
	return ok(api.ResultResponse{Result: api.ResultRenewed}, api.ResultRenewed)
}

func (s *Server) handleRelease(r *http.Request) reply {
	if s.cfg.Strategy != api.Locking {
		return ok(api.ResultResponse{Result: api.ResultRejected}, api.ResultRejected)
	}
	key, id := r.PathValue("key"), r.PathValue("leaseId")
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.leases[key]
	if l == nil || l.id != id || !s.cfg.Clock.Now().Before(l.expiresAt) {
		return ok(api.ResultResponse{Result: api.ResultExpired}, api.ResultExpired)
	}
	delete(s.leases, key)
	return ok(api.ResultResponse{Result: api.ResultReleased}, api.ResultReleased)
}
