package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// A 100 µs request must land above the lowest bucket, or p50 and p99 cannot
// tell strategies apart.
func TestRequestBucketsResolveSubMillisecondLatency(t *testing.T) {
	for i := 1; i < len(RequestBuckets); i++ {
		if RequestBuckets[i] <= RequestBuckets[i-1] {
			t.Fatalf("buckets not increasing at %d: %v", i, RequestBuckets)
		}
	}
	reg := prometheus.NewRegistry()
	m := NewServer(reg)
	m.Duration.WithLabelValues("get", "occ").Observe(0.0001)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "cass_request_duration_seconds" {
			continue
		}
		buckets := mf.GetMetric()[0].GetHistogram().GetBucket()
		if len(buckets) != len(RequestBuckets) {
			t.Fatalf("registered %d buckets, want %d", len(buckets), len(RequestBuckets))
		}
		if buckets[0].GetCumulativeCount() != 0 {
			t.Fatalf("a 100 µs request fell in the lowest bucket (le=%v)", buckets[0].GetUpperBound())
		}
		return
	}
	t.Fatal("cass_request_duration_seconds not registered")
}
