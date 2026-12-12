// Package node serves the docs/api.md HTTP API for one storage node on top of
// internal/store. It runs baseline, OCC or locking. Under locking the lease
// endpoints and commit-locked use internal/lease.
package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/lease"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/metrics"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/store"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/wal"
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

	// WAL is the write-ahead log + dedup manager. Nil means the store runs
	// in-memory only (no durability, no dedup) — used by tests and the
	// single-node bash demo. When non-nil, the server also reads Epoch from
	// the manager instead of Config.Epoch.
	WAL *wal.Manager

	// Store is an optional pre-built store. cmd/storage builds one, replays
	// WAL records into it, and passes it here so node.New uses that one
	// (instead of creating a fresh empty store) when serving.
	Store *store.Store

	// Locking only. LeaseTTL is the default and maximum lease TTL (0 means 5s).
	// LeaseMaxLifetime caps a lease from acquisition (0 means 120s). Clock is
	// the authority on lease expiry; nil means the real clock.
	LeaseTTL         time.Duration
	LeaseMaxLifetime time.Duration
	Clock            lease.Clock

	// DropResponse is the lost-response fault for issue #9. It is called
	// after a commit endpoint answers 200, when the write is already done.
	// If it returns true the node closes the connection without replying.
	// Nil means never drop.
	DropResponse func() bool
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
	st := cfg.Store
	if st == nil {
		st = store.NewWithWAL(cfg.WAL)
	} else if cfg.WAL != nil {
		st.AttachWAL(cfg.WAL)
	}
	s := &Server{cfg: cfg, store: st, log: log, reg: reg, m: metrics.NewServer(reg)}
	if cfg.Shards != nil {
		s.ring = shard.NewRing(cfg.Shards)
	}
	if cfg.WAL != nil {
		// Wire the fsync-duration metric observer through the manager so
		// wal has no prometheus dep. See docs/api.md section 4.
		cfg.WAL.SetFsyncMetricObserver(func(sec float64) { s.m.WALFsync.Observe(sec) })
		// Report the real post-bump epoch, not the hardcoded 1 from Config.
		s.cfg.Epoch = cfg.WAL.Epoch()
	}
	// A new manager holds no leases. It uses s.cfg.Epoch, which comes from
	// the WAL when there is one. The WAL bumps the epoch on every restart,
	// so every lease from before a crash fails Validate.
	if cfg.Strategy == api.Locking {
		s.leases = lease.NewManager(s.cfg.Epoch, cfg.Clock, cfg.LeaseMaxLifetime)
	}
	return s
}

// Store exposes the internal store so cmd/storage can replay WAL records
// into the in-memory map before serving.
func (s *Server) Store() *store.Store { return s.store }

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
	// deduped is true when a 200 came from the dedup table rather than a
	// fresh evaluation; docs/api.md §4 says those must not re-increment
	// cass_commits_total.
	deduped bool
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
		// Lost-response fault: only a commit that answered 200, so the write
		// (or the dedup answer) already happened and a retry with the same
		// requestId gets the recorded result.
		dropped := false
		if s.cfg.DropResponse != nil && isCommit(op) && rep.status == http.StatusOK && s.cfg.DropResponse() {
			dropped = closeWithoutReply(w)
		}
		if !dropped {
			for k, v := range rep.headers {
				w.Header().Set(k, v)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(rep.status)
			_ = json.NewEncoder(w).Encode(rep.body)
		}

		// The metrics still count a dropped commit: the write happened.
		latency := time.Since(start)
		s.m.Requests.WithLabelValues(op, rep.result, strategy).Inc()
		s.m.Duration.WithLabelValues(op, strategy).Observe(latency.Seconds())
		if rep.status == http.StatusOK && !rep.deduped && isCommit(op) {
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
		if dropped {
			attrs = append(attrs, slog.Bool("dropped", true))
		}
		s.log.LogAttrs(r.Context(), slog.LevelInfo, "request", attrs...)
	}
}

// isCommit is true for the three endpoints that write a key.
func isCommit(op string) bool {
	return op == "put" || op == "commit_occ" || op == "commit_locked"
}

// closeWithoutReply takes over the connection and closes it before any
// response bytes are sent, so the client sees the connection drop after its
// request went out. It returns false if the connection cannot be taken over
// (not HTTP/1.1); the caller then replies normally.
func closeWithoutReply(w http.ResponseWriter) bool {
	hj, ok := w.(http.Hijacker)
	if !ok {
		return false
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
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
	out, err := s.store.Commit(key, req.Value, req.RequestID, store.Always)
	if err != nil {
		return s.commitError(err, req.RequestID)
	}
	return walCommitReply(out, req.RequestID)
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
	out, err := s.store.Commit(key, req.Value, req.RequestID, store.AtVersion(req.ExpectedVersion))
	if err != nil {
		return s.commitError(err, req.RequestID)
	}
	return walCommitReply(out, req.RequestID)
}

// commitError maps wal errors to the HTTP status docs/api.md section 1.1
// and section 2.1 require: ErrReusedRequest -> 400, anything else -> 503.
func (s *Server) commitError(err error, requestID string) reply {
	if errors.Is(err, wal.ErrReusedRequest) {
		return reply{
			status:    http.StatusBadRequest,
			body:      api.ErrorResponse{Error: "requestId reused with a different request"},
			result:    "bad_request",
			requestID: requestID,
		}
	}
	return reply{
		status:    http.StatusServiceUnavailable,
		body:      api.ErrorResponse{Error: fmt.Sprintf("wal: %v", err)},
		result:    "unavailable",
		requestID: requestID,
	}
}

// walCommitReply converts a wal.Outcome into the HTTP 200 reply. Dedup hits
// surface with the same result the original commit recorded; rejects carry
// whatever result the strategy's check returned (conflict/rejected). The
// Deduped flag rides on reply so route() can suppress a second
// cass_commits_total increment (docs/api.md §4).
func walCommitReply(out wal.Outcome, requestID string) reply {
	e := store.Entry{Value: out.Entry.Value, Version: out.Entry.Version}
	r := commitReply(out.Result, e, requestID)
	r.deduped = out.Deduped
	return r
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
	// With a WAL, a retry of a requestId that already committed is answered
	// from the dedup table before this check runs, so it still gets committed
	// even if the lease has expired since.
	out, err := s.store.Commit(key, req.Value, req.RequestID, func(wal.Entry) string {
		if s.leases.Validate(key, req.LeaseID, req.FencingGeneration) {
			return api.ResultCommitted
		}
		return api.ResultRejected
	})
	if err != nil {
		return s.commitError(err, req.RequestID)
	}
	return walCommitReply(out, req.RequestID)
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
