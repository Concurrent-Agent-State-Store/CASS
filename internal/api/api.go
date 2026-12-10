// Package api holds the wire types frozen in docs/api.md.
package api

import (
	"path"
	"regexp"
)

type Strategy string

const (
	Baseline Strategy = "baseline"
	OCC      Strategy = "occ"
	Locking  Strategy = "locking"
)

func ParseStrategy(s string) (Strategy, bool) {
	switch Strategy(s) {
	case Baseline, OCC, Locking:
		return Strategy(s), true
	}
	return "", false
}

const (
	ResultCommitted = "committed"
	ResultConflict  = "conflict"
	ResultRejected  = "rejected"
	ResultAcquired  = "acquired"
	ResultHeld      = "held"
	ResultRenewed   = "renewed"
	ResultExpired   = "expired"
	ResultReleased  = "released"
)

var keyRE = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// ValidKey rejects "." and ".." because URL path cleaning would rewrite them.
func ValidKey(k string) bool { return k != "." && k != ".." && keyRE.MatchString(k) }

// CanonicalPath reports whether p is already in clean form. http.ServeMux
// answers an unclean path (/kv//a/commit-occ, /kv/./a) with a redirect to the
// clean one, so a client that follows it would act on a key it never named.
// Servers answer such paths with 400 instead.
func CanonicalPath(p string) bool { return p == path.Clean(p) }

type GetResponse struct {
	Value   string `json:"value"`
	Version uint64 `json:"version"`
}

type PutRequest struct {
	Value     string `json:"value"`
	RequestID string `json:"requestId"`
}

type CommitOCCRequest struct {
	ExpectedVersion uint64 `json:"expectedVersion"`
	Value           string `json:"value"`
	RequestID       string `json:"requestId"`
}

type CommitLockedRequest struct {
	LeaseID           string `json:"leaseId"`
	FencingGeneration uint64 `json:"fencingGeneration"`
	Value             string `json:"value"`
	RequestID         string `json:"requestId"`
}

type CommitResponse struct {
	Result  string `json:"result"`
	Version uint64 `json:"version"`
}

type LeaseRequest struct {
	TTLMs int64 `json:"ttlMs,omitempty"`
}

type LeaseResponse struct {
	Result            string `json:"result"`
	LeaseID           string `json:"leaseId,omitempty"`
	FencingGeneration uint64 `json:"fencingGeneration,omitempty"`
}

type ResultResponse struct {
	Result string `json:"result"`
}

type HealthResponse struct {
	NodeID   string   `json:"nodeId"`
	Strategy Strategy `json:"strategy"`
	Epoch    uint32   `json:"epoch"`
}

type ErrorResponse struct {
	Error string `json:"error"`
}

const (
	EventReadInvoke     = "read_invoke"
	EventReadOK         = "read_ok"
	EventCommitInvoke   = "commit_invoke"
	EventCommitOK       = "commit_ok"
	EventCommitConflict = "commit_conflict"
	EventCommitRejected = "commit_rejected"
	EventCommitUnknown  = "commit_unknown"
	EventLeaseAcquired  = "lease_acquired"
	EventLeaseHeld      = "lease_held"
	EventLeaseExpired   = "lease_expired"
	EventTxnDone        = "txn_done"
	EventTxnAbandoned   = "txn_abandoned"
	EventFinalState     = "final_state"
)

// Event is one history line. Pointer fields serialize as null when unset.
type Event struct {
	TS                int64   `json:"ts"`
	Event             string  `json:"event"`
	TxnID             *string `json:"txnId"`
	AttemptID         *string `json:"attemptId"`
	AgentID           *string `json:"agentId"`
	RequestID         *string `json:"requestId"`
	Strategy          string  `json:"strategy"`
	Key               string  `json:"key"`
	ReadValue         *string `json:"readValue"`
	ReadVersion       *uint64 `json:"readVersion"`
	ProposedValue     *string `json:"proposedValue"`
	CommittedVersion  *uint64 `json:"committedVersion"`
	LeaseID           *string `json:"leaseId"`
	FencingGeneration *uint64 `json:"fencingGeneration"`
	Result            *string `json:"result"`
	ThinkMs           int64   `json:"thinkMs"`
	WastedMs          int64   `json:"wastedMs"`
	WaitMs            int64   `json:"waitMs"`
	UnavailableMs     int64   `json:"unavailableMs"`
}

// WALEntry is one line of tools/waldump output.
type WALEntry struct {
	Key               string  `json:"key"`
	Value             string  `json:"value"`
	Version           uint64  `json:"version"`
	RequestID         string  `json:"requestId"`
	Result            string  `json:"result"`
	FencingGeneration *uint64 `json:"fencingGeneration"`
}
