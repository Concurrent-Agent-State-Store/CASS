package workload

import (
	"github.com/prometheus/client_golang/prometheus"
)

// AgentMetrics implements the agent-side metrics frozen in docs/api.md
// section 4. One instance per workload process; the Prometheus HTTP handler
// in cmd/workload exposes them on /metrics. Durations are counted in
// seconds (float64) so they add up across the Prometheus text exposition
// format without unit conversion in the dashboard.
type AgentMetrics struct {
	Wasted      *prometheus.CounterVec   // strategy, reason
	Wait        *prometheus.CounterVec   // strategy
	Unavailable *prometheus.CounterVec   // strategy
	Txns        *prometheus.CounterVec   // strategy, outcome
	Duration    *prometheus.HistogramVec // strategy
}

// Buckets cover a single transaction lifetime: a reject-and-retry loop that
// never commits spends most of its life in backoff, so the upper tail
// matters more than sub-millisecond resolution.
var AgentDurationBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 300, 600,
}

func NewAgentMetrics(reg prometheus.Registerer) *AgentMetrics {
	m := &AgentMetrics{
		Wasted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cass_agent_wasted_seconds_total",
			Help: "Think time discarded on attempts that did not commit, by strategy and reason.",
		}, []string{"strategy", "reason"}),
		Wait: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cass_agent_wait_seconds_total",
			Help: "Time spent waiting on held leases and retry backoff, by strategy.",
		}, []string{"strategy"}),
		Unavailable: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cass_agent_unavailable_seconds_total",
			Help: "Time spent retrying because a node was unreachable, by strategy.",
		}, []string{"strategy"}),
		Txns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "cass_agent_txns_total",
			Help: "Transactions by strategy and outcome (done or abandoned).",
		}, []string{"strategy", "outcome"}),
		Duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "cass_agent_txn_duration_seconds",
			Help:    "End-to-end transaction latency by strategy.",
			Buckets: AgentDurationBuckets,
		}, []string{"strategy"}),
	}
	reg.MustRegister(m.Wasted, m.Wait, m.Unavailable, m.Txns, m.Duration)
	return m
}
