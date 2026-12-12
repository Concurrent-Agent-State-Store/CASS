// Package metrics defines the server metrics frozen in docs/api.md section 4,
// so every server registers identical names and labels.
package metrics

import (
	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/prometheus/client_golang/prometheus"
)

// RequestBuckets covers 50 µs to 2.5 s. A local request takes tens to hundreds
// of microseconds, so the default buckets (5 ms and up) would put every request
// in the first bucket and hide the difference between strategies.
var RequestBuckets = []float64{
	0.00005, 0.0001, 0.00025, 0.0005,
	0.001, 0.0025, 0.005, 0.01, 0.025, 0.05,
	0.1, 0.25, 0.5, 1, 2.5,
}

type Server struct {
	Requests *prometheus.CounterVec   // op, result, strategy
	Duration *prometheus.HistogramVec // op, strategy
	Commits  *prometheus.CounterVec   // result, strategy
	Leases   *prometheus.CounterVec   // result
	WALFsync prometheus.Histogram
}

func NewServer(reg prometheus.Registerer) *Server {
	m := &Server{
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cass_requests_total", Help: "Requests by op, result and strategy.",
		}, []string{"op", "result", "strategy"}),
		Duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "cass_request_duration_seconds", Help: "Request latency by op and strategy.",
			Buckets: RequestBuckets,
		}, []string{"op", "strategy"}),
		Commits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cass_commits_total", Help: "Commit outcomes by result and strategy.",
		}, []string{"result", "strategy"}),
		Leases: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cass_leases_total", Help: "Lease outcomes by result.",
		}, []string{"result"}),
		WALFsync: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "cass_wal_fsync_duration_seconds", Help: "WAL fsync latency.",
		}),
	}
	// Pre-create the lease series so they read 0 rather than absent before the first lease call.
	for _, r := range []string{api.ResultAcquired, api.ResultHeld, api.ResultRenewed, api.ResultExpired, api.ResultReleased} {
		m.Leases.WithLabelValues(r)
	}
	reg.MustRegister(m.Requests, m.Duration, m.Commits, m.Leases, m.WALFsync)
	return m
}
