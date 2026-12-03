package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/lease"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	mockEpoch    uint32 = 1
	maxBodyBytes        = 1 << 20
)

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

	reg      *prometheus.Registry
	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec
	commits  *prometheus.CounterVec
	leaseOps *prometheus.CounterVec
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func NewServer(cfg Config) *Server {
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	s := &Server{
		cfg:    cfg,
		data:   map[string]entry{},
		dedup:  map[string]dedupRecord{},
		leases: map[string]*leaseRecord{},
		reg:    prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cass_requests_total", Help: "Requests by op, result and strategy.",
		}, []string{"op", "result", "strategy"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "cass_request_duration_seconds", Help: "Request latency by op and strategy.",
			Buckets: prometheus.DefBuckets,
		}, []string{"op", "strategy"}),
		commits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cass_commits_total", Help: "Commit outcomes by result and strategy.",
		}, []string{"result", "strategy"}),
		leaseOps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cass_leases_total", Help: "Lease outcomes by result.",
		}, []string{"result"}),
	}
	walFsync := prometheus.NewHistogram(prometheus.HistogramOpts{
		Name: "cass_wal_fsync_duration_seconds", Help: "WAL fsync latency. Always empty on the mock.",
	})
	s.reg.MustRegister(s.requests, s.duration, s.commits, s.leaseOps, walFsync)
	return s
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
	return mux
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
			s.requests.WithLabelValues(op, "bad_request", strategy).Inc()
			return
		}
		rep := h(r)
		writeJSON(w, rep)
		s.requests.WithLabelValues(op, rep.result, strategy).Inc()
		s.duration.WithLabelValues(op, strategy).Observe(time.Since(start).Seconds())
		if rep.status == http.StatusOK {
			switch op {
			case "put", "commit_occ", "commit_locked":
				if !rep.replay {
					s.commits.WithLabelValues(rep.result, strategy).Inc()
				}
			case "lease_acquire", "lease_renew", "lease_release":
				s.leaseOps.WithLabelValues(rep.result).Inc()
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, rep reply) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rep.status)
	_ = json.NewEncoder(w).Encode(rep.body)
}

// decode parses one JSON object strictly: no unknown fields, no trailing data,
// and every name in required present and not null. Go would otherwise zero a
// missing field, turning a client bug into a silent write. An empty body is
// allowed only when emptyOK.
func decode(r *http.Request, dst any, emptyOK bool, required ...string) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return err
	}
	if len(body) > maxBodyBytes {
		return errors.New("body too large")
	}
	if len(bytes.TrimSpace(body)) == 0 {
		if emptyOK {
			return nil
		}
		return errors.New("empty body")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		return errors.New("unexpected data after the JSON object")
	}
	if len(required) > 0 {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return err
		}
		for _, f := range required {
			if v, present := fields[f]; !present || string(v) == "null" {
				return fmt.Errorf("missing field %q", f)
			}
		}
	}
	return nil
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
	if err := decode(r, &req, false, "value", "requestId"); err != nil {
		return badRequest("bad body: %v", err)
	}
	return s.commit(api.Baseline, r.PathValue("key"), req.Value, req.RequestID, func(entry) bool { return true })
}

func (s *Server) handleCommitOCC(r *http.Request) reply {
	var req api.CommitOCCRequest
	if err := decode(r, &req, false, "expectedVersion", "value", "requestId"); err != nil {
		return badRequest("bad body: %v", err)
	}
	return s.commit(api.OCC, r.PathValue("key"), req.Value, req.RequestID, func(cur entry) bool {
		return cur.version == req.ExpectedVersion
	})
}

func (s *Server) handleCommitLocked(r *http.Request) reply {
	var req api.CommitLockedRequest
	if err := decode(r, &req, false, "leaseId", "fencingGeneration", "value", "requestId"); err != nil {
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
	var req api.LeaseRequest
	if err := decode(r, &req, true); err != nil {
		return 0, err
	}
	if req.TTLMs < 0 {
		return 0, errors.New("ttlMs must not be negative")
	}
	ttl := time.Duration(req.TTLMs) * time.Millisecond
	if ttl == 0 || ttl > s.cfg.LeaseTTL {
		ttl = s.cfg.LeaseTTL
	}
	return ttl, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (s *Server) handleAcquire(r *http.Request) reply {
	if s.cfg.Strategy != api.Locking {
		return ok(api.LeaseResponse{Result: api.ResultRejected}, api.ResultRejected)
	}
	ttl, err := s.ttlFrom(r)
	if err != nil {
		return badRequest("bad body: %v", err)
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
		expiresAt:  minTime(now.Add(ttl), now.Add(s.cfg.LeaseMaxLifetime)),
	}
	s.leases[key] = l
	return ok(api.LeaseResponse{Result: api.ResultAcquired, LeaseID: l.id, FencingGeneration: gen}, api.ResultAcquired)
}

func (s *Server) handleRenew(r *http.Request) reply {
	if s.cfg.Strategy != api.Locking {
		return ok(api.ResultResponse{Result: api.ResultRejected}, api.ResultRejected)
	}
	ttl, err := s.ttlFrom(r)
	if err != nil {
		return badRequest("bad body: %v", err)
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
