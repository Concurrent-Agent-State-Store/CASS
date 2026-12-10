// Package node serves the docs/api.md HTTP API for one storage node on top of
// internal/store. It runs baseline, OCC or locking. Under locking the lease
// endpoints and commit-locked use internal/lease.
package node

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/lease"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/metrics"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/store"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type Config struct {
	Strategy api.Strategy
	NodeID   string
	Epoch    uint32
	Logger   *slog.Logger // one JSON line per request; nil discards

	// Shards is the cluster's shard map. Nil means the node owns every key
	// (single-node mode, used by tests and the single-node demo).
	Shards *shard.Map

	// Locking only. LeaseTTL is the default and maximum lease TTL (0 means 5s).
	// LeaseMaxLifetime caps a lease from acquisition (0 means 120s). Clock is
	// the authority on lease expiry; nil means the real clock.
	LeaseTTL         time.Duration
	LeaseMaxLifetime time.Duration
	Clock            lease.Clock
}

type Server struct {
	cfg    Config
	store  *store.Store
	log    *slog.Logger
	reg    *prometheus.Registry
	m      *metrics.Server
	ring   *shard.Ring   // nil when Shards is nil
	leases lease.Manager // nil unless the strategy is locking
}

func New(cfg Config) *Server {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if cfg.LeaseTTL == 0 {
		cfg.LeaseTTL = 5 * time.Second
	}
	if cfg.LeaseMaxLifetime == 0 {
		cfg.LeaseMaxLifetime = 120 * time.Second
	}
	reg := prometheus.NewRegistry()
	s := &Server{cfg: cfg, store: store.New(), log: log, reg: reg, m: metrics.NewServer(reg)}
	if cfg.Shards != nil {
		s.ring = shard.NewRing(cfg.Shards)
	}
	// A new manager holds no leases. With the epoch from #4 bumped on every
	// restart, every lease from before a crash fails Validate.
	if cfg.Strategy == api.Locking {
		s.leases = lease.NewManager(cfg.Epoch, cfg.Clock, cfg.LeaseMaxLifetime)
	}
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /kv/{key}", s.route("get", s.handleGet))
	mux.HandleFunc("POST /kv/{key}/put", s.route("put", s.handlePut))
	mux.HandleFunc("POST /kv/{key}/commit-occ", s.route("commit_occ", s.handleCommitOCC))
	mux.HandleFunc("POST /kv/{key}/commit-locked", s.route("commit_locked", s.handleCommitLocked))
	mux.HandleFunc("POST /kv/{key}/lease", s.route("lease_acquire", s.handleAcquire))
	mux.HandleFunc("POST /kv/{key}/lease/{leaseId}/renew", s.route("lease_renew", s.handleRenew))
	mux.HandleFunc("DELETE /kv/{key}/lease/{leaseId}", s.route("lease_release", s.handleRelease))
	mux.HandleFunc("GET /healthz", s.route("healthz", s.handleHealthz))
	mux.Handle("GET /metrics", promhttp.HandlerFor(s.reg, promhttp.HandlerOpts{}))
	// Requests that never reach route() (unclean paths, 404, 405) are logged
	// here so a client calling a wrong path shows up. No metric: the op label set is frozen.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !api.CanonicalPath(r.URL.Path) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(api.ErrorResponse{Error: fmt.Sprintf("non-canonical path %q", r.URL.Path)})
			s.logUnmatched(r, http.StatusBadRequest)
			return
		}
		if _, pattern := mux.Handler(r); pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		mux.ServeHTTP(rec, r)
		s.logUnmatched(r, rec.status)
	})
}

func (s *Server) logUnmatched(r *http.Request, status int) {
	s.log.LogAttrs(r.Context(), slog.LevelWarn, "request",
		slog.String("op", "unmatched"),
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.Int("status", status),
	)
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// reply is what every handler returns; route writes it, logs it and records metrics.
type reply struct {
	status    int
	body      any
	result    string
	version   *uint64
	requestID string
	// headers added to the response, used for X-Owner / X-Owner-Id on 421.
	headers map[string]string
}

func badRequest(format string, args ...any) reply {
	return reply{status: http.StatusBadRequest, body: api.ErrorResponse{Error: fmt.Sprintf(format, args...)}, result: "bad_request"}
}

// misrouted builds the 421 response for a key this node does not own.
// It includes both X-Owner-Id (the owner's node id, meaningful everywhere)
// and X-Owner (the owner's address as this node sees it, only reachable from
// the same environment). See docs/api.md §2.1 for the full rules.
func (s *Server) misrouted(owner *shard.Node) reply {
	return reply{
		status: http.StatusMisdirectedRequest,
		body:   api.ErrorResponse{Error: fmt.Sprintf("key owned by %s", owner.ID)},
		result: "misrouted",
		headers: map[string]string{
			"X-Owner-Id": owner.ID,
			"X-Owner":    owner.Addr,
		},
	}
}

func commitReply(result string, e store.Entry, requestID string) reply {
	v := e.Version
	return reply{
		status:    http.StatusOK,
		body:      api.CommitResponse{Result: result, Version: e.Version},
		result:    result,
		version:   &v,
		requestID: requestID,
	}
}

func (s *Server) route(op string, h func(*http.Request) reply) http.HandlerFunc {
	strategy := string(s.cfg.Strategy)
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		key := r.PathValue("key")
		var rep reply
		switch {
		case op == "healthz":
			rep = h(r)
		case !api.ValidKey(key):
			rep = badRequest("invalid key %q", key)
		case s.ring != nil:
			// Ownership is checked before the body so a misrouted request is
			// cheap and the node never writes under a key it doesn't own.
			if owner := s.ring.OwnerNode(key); owner != nil && owner.ID != s.cfg.NodeID {
				rep = s.misrouted(owner)
			} else {
				rep = h(r)
			}
		default:
			rep = h(r)
		}
		for k, v := range rep.headers {
			w.Header().Set(k, v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(rep.status)
		_ = json.NewEncoder(w).Encode(rep.body)

		latency := time.Since(start)
		s.m.Requests.WithLabelValues(op, rep.result, strategy).Inc()
		s.m.Duration.WithLabelValues(op, strategy).Observe(latency.Seconds())
		if rep.status == http.StatusOK && (op == "put" || op == "commit_occ" || op == "commit_locked") {
			s.m.Commits.WithLabelValues(rep.result, strategy).Inc()
		}
		// Only a locking node has lease results. Elsewhere lease calls answer
		// rejected, which is not a cass_leases_total label.
		isLeaseOp := op == "lease_acquire" || op == "lease_renew" || op == "lease_release"
		if rep.status == http.StatusOK && isLeaseOp && s.leases != nil {
			s.m.Leases.WithLabelValues(rep.result).Inc()
		}

		attrs := []slog.Attr{
			slog.String("op", op),
			slog.String("key", key),
			slog.String("result", rep.result),
			slog.Int("status", rep.status),
			slog.String("requestId", rep.requestID),
			slog.Float64("latencyMs", float64(latency.Microseconds())/1000),
		}
		if rep.version != nil {
			attrs = append(attrs, slog.Uint64("version", *rep.version))
		}
		s.log.LogAttrs(r.Context(), slog.LevelInfo, "request", attrs...)
	}
}

func (s *Server) handleGet(r *http.Request) reply {
	e := s.store.Get(r.PathValue("key"))
	v := e.Version
	return reply{status: http.StatusOK, body: api.GetResponse{Value: e.Value, Version: e.Version}, result: "ok", version: &v}
}

func (s *Server) handleHealthz(*http.Request) reply {
	return reply{
		status: http.StatusOK,
		body:   api.HealthResponse{NodeID: s.cfg.NodeID, Strategy: s.cfg.Strategy, Epoch: s.cfg.Epoch},
		result: "ok",
	}
}

func (s *Server) handlePut(r *http.Request) reply {
	var req api.PutRequest
	if err := api.DecodeBody(r.Body, &req, false, "value", "requestId"); err != nil {
		return badRequest("bad body: %v", err)
	}
	if req.RequestID == "" {
		return badRequest("requestId is required")
	}
	key := r.PathValue("key")
	if s.cfg.Strategy != api.Baseline {
		return commitReply(api.ResultRejected, s.store.Get(key), req.RequestID)
	}
	e, _ := s.store.Commit(key, req.Value, store.Always)
	return commitReply(api.ResultCommitted, e, req.RequestID)
}

func (s *Server) handleCommitOCC(r *http.Request) reply {
	var req api.CommitOCCRequest
	if err := api.DecodeBody(r.Body, &req, false, "expectedVersion", "value", "requestId"); err != nil {
		return badRequest("bad body: %v", err)
	}
	if req.RequestID == "" {
		return badRequest("requestId is required")
	}
	key := r.PathValue("key")
	if s.cfg.Strategy != api.OCC {
		return commitReply(api.ResultRejected, s.store.Get(key), req.RequestID)
	}
	e, ok := s.store.Commit(key, req.Value, store.AtVersion(req.ExpectedVersion))
	if !ok {
		return commitReply(api.ResultConflict, e, req.RequestID)
	}
	return commitReply(api.ResultCommitted, e, req.RequestID)
}

func (s *Server) handleCommitLocked(r *http.Request) reply {
	var req api.CommitLockedRequest
	if err := api.DecodeBody(r.Body, &req, false, "leaseId", "fencingGeneration", "value", "requestId"); err != nil {
		return badRequest("bad body: %v", err)
	}
	if req.RequestID == "" {
		return badRequest("requestId is required")
	}
	key := r.PathValue("key")
	if s.leases == nil {
		return commitReply(api.ResultRejected, s.store.Get(key), req.RequestID)
	}
	// Validate runs inside Commit, under the key's store lock. No read or write
	// of this key can land between the lease check and the write. An agent
	// reads only after it acquires, so even if the lease expires right after
	// Validate, the next holder's read waits for this write.
	e, ok := s.store.Commit(key, req.Value, func(store.Entry) bool {
		return s.leases.Validate(key, req.LeaseID, req.FencingGeneration)
	})
	if !ok {
		return commitReply(api.ResultRejected, e, req.RequestID)
	}
	return commitReply(api.ResultCommitted, e, req.RequestID)
}

func (s *Server) handleAcquire(r *http.Request) reply {
	req, err := api.DecodeLeaseBody(r.Body)
	if err != nil {
		return badRequest("bad body: %v", err)
	}
	if s.leases == nil {
		return leaseResult(api.ResultRejected)
	}
	id, gen, ok := s.leases.Acquire(r.PathValue("key"), s.leaseTTL(req.TTLMs))
	if !ok {
		return reply{status: http.StatusOK, body: api.LeaseResponse{Result: api.ResultHeld}, result: api.ResultHeld}
	}
	body := api.LeaseResponse{Result: api.ResultAcquired, LeaseID: id, FencingGeneration: gen}
	return reply{status: http.StatusOK, body: body, result: api.ResultAcquired}
}

func (s *Server) handleRenew(r *http.Request) reply {
	req, err := api.DecodeLeaseBody(r.Body)
	if err != nil {
		return badRequest("bad body: %v", err)
	}
	if s.leases == nil {
		return leaseResult(api.ResultRejected)
	}
	if !s.leases.Renew(r.PathValue("key"), r.PathValue("leaseId"), s.leaseTTL(req.TTLMs)) {
		return leaseResult(api.ResultExpired)
	}
	return leaseResult(api.ResultRenewed)
}

func (s *Server) handleRelease(r *http.Request) reply {
	if s.leases == nil {
		return leaseResult(api.ResultRejected)
	}
	if !s.leases.Release(r.PathValue("key"), r.PathValue("leaseId")) {
		return leaseResult(api.ResultExpired)
	}
	return leaseResult(api.ResultReleased)
}

// leaseTTL applies the ttlMs rule: 0 or anything above --lease-ttl means
// --lease-ttl. It compares in milliseconds first, because converting a huge
// ttlMs to a Duration would overflow.
func (s *Server) leaseTTL(ttlMs int64) time.Duration {
	if ttlMs == 0 || ttlMs > s.cfg.LeaseTTL.Milliseconds() {
		return s.cfg.LeaseTTL
	}
	return time.Duration(ttlMs) * time.Millisecond
}

// leaseResult answers a lease call whose body is just a result string.
func leaseResult(result string) reply {
	return reply{status: http.StatusOK, body: api.ResultResponse{Result: result}, result: result}
}
