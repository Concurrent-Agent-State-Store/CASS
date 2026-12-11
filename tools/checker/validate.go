package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
)

var (
	txnIDPattern   = regexp.MustCompile(`^([0-9a-fA-F]{4,})-t[0-9]+$`)
	agentIDPattern = regexp.MustCompile(`^([0-9a-fA-F]{4,})-agent-[0-9]+$`)
	attemptSuffix  = regexp.MustCompile(`^-a[0-9]+$`)
)

var eventNames = []string{
	api.EventReadInvoke, api.EventReadOK, api.EventCommitInvoke, api.EventCommitOK,
	api.EventCommitConflict, api.EventCommitRejected, api.EventCommitUnknown,
	api.EventLeaseAcquired, api.EventLeaseHeld, api.EventLeaseExpired,
	api.EventTxnDone, api.EventTxnAbandoned, api.EventFinalState,
}

// maxDurationMs is about 35 years. A larger duration is a bug, and capping it
// keeps the totals from overflowing.
const maxDurationMs = 1 << 40

// isOutcome is true for the events that answer a commit_invoke.
func isOutcome(name string) bool {
	switch name {
	case api.EventCommitOK, api.EventCommitConflict, api.EventCommitRejected, api.EventCommitUnknown:
		return true
	}
	return false
}

// noResult is true for the events that never carry a server result:
// docs/api.md section 5.1 sets result only on *_ok, commit_* and lease events.
func noResult(name string) bool {
	switch name {
	case api.EventReadInvoke, api.EventTxnDone, api.EventTxnAbandoned, api.EventFinalState:
		return true
	}
	return false
}

// fileReq names one requestId inside one file.
type fileReq struct {
	file, req string
}

// seenValue is the first non-null value of a field for a requestId, and where it was.
type seenValue struct {
	value string
	where string
}

// validator applies the format rules of docs/plan-8-checker.md to each event
// in file order. It never uses timestamps.
type validator struct {
	errs     []string
	strategy string
	invoked  map[fileReq]bool
	fields   map[string]map[string]seenValue // requestId -> field name -> first value
}

func newValidator() *validator {
	return &validator{invoked: map[fileReq]bool{}, fields: map[string]map[string]seenValue{}}
}

func (v *validator) errorf(e event, format string, args ...any) {
	v.errs = append(v.errs, fmt.Sprintf("%s:%d: %s", e.file, e.line, fmt.Sprintf(format, args...)))
}

func (v *validator) check(e event) {
	if !slices.Contains(eventNames, e.Event.Event) {
		v.errorf(e, "unknown event %q", e.Event.Event)
		return
	}
	if _, ok := api.ParseStrategy(e.Strategy); !ok {
		v.errorf(e, "unknown strategy %q", e.Strategy)
	} else if v.strategy == "" {
		v.strategy = e.Strategy
	} else if e.Strategy != v.strategy {
		v.errorf(e, "strategy %q, but the run uses %q", e.Strategy, v.strategy)
	}
	if !api.ValidKey(e.Key) {
		v.errorf(e, "invalid key %q", e.Key)
	}
	v.checkDurations(e)
	v.checkIDs(e)
	v.checkRequired(e)
	v.checkNotApplicable(e)
	v.checkOrder(e)
	v.checkSameAttempt(e)
}

func (v *validator) checkDurations(e event) {
	for _, d := range []int64{e.ThinkMs, e.WastedMs, e.WaitMs, e.UnavailableMs} {
		if d < 0 || d > maxDurationMs {
			v.errorf(e, "duration %d ms is negative or too large", d)
		}
	}
	end := e.Event.Event == api.EventTxnDone || e.Event.Event == api.EventTxnAbandoned
	if !end && (e.WaitMs != 0 || e.UnavailableMs != 0) {
		v.errorf(e, "waitMs and unavailableMs are only set on txn_done and txn_abandoned")
	}
}

func (v *validator) checkIDs(e event) {
	if e.Event.Event != api.EventFinalState && (e.TxnID == nil || e.AgentID == nil) {
		v.errorf(e, "%s needs txnId and agentId", e.Event.Event)
	}
	if e.TxnID != nil {
		m := txnIDPattern.FindStringSubmatch(*e.TxnID)
		if m == nil {
			v.errorf(e, "txnId %q is not <clientId>-t<n>", *e.TxnID)
		} else if m[1] != e.clientID {
			v.errorf(e, "txnId %q does not start with the file's clientId %q", *e.TxnID, e.clientID)
		}
	}
	if e.AgentID != nil {
		m := agentIDPattern.FindStringSubmatch(*e.AgentID)
		if m == nil {
			v.errorf(e, "agentId %q is not <clientId>-agent-<n>", *e.AgentID)
		} else if m[1] != e.clientID {
			v.errorf(e, "agentId %q does not start with the file's clientId %q", *e.AgentID, e.clientID)
		}
	}
	if e.AttemptID != nil {
		if e.TxnID == nil || !strings.HasPrefix(*e.AttemptID, *e.TxnID) ||
			!attemptSuffix.MatchString(strings.TrimPrefix(*e.AttemptID, *e.TxnID)) {
			v.errorf(e, "attemptId %s is not <txnId>-a<n>", str(e.AttemptID))
		}
	}
	if e.RequestID != nil && (e.AttemptID == nil || *e.RequestID != *e.AttemptID+"-c") {
		v.errorf(e, "requestId %q is not <attemptId>-c", *e.RequestID)
	}
}

// checkRequired checks the fields each event must set.
func (v *validator) checkRequired(e event) {
	need := func(name string, set bool) {
		if !set {
			v.errorf(e, "%s needs %s", e.Event.Event, name)
		}
	}
	result := func(want string) {
		if e.Result == nil || *e.Result != want {
			v.errorf(e, "%s needs result %q, got %s", e.Event.Event, want, str(e.Result))
		}
	}
	only := func(strategy api.Strategy) {
		if e.Strategy != string(strategy) {
			v.errorf(e, "%s only happens under %s", e.Event.Event, strategy)
		}
	}
	read := func() {
		need("readValue", e.ReadValue != nil)
		need("readVersion", e.ReadVersion != nil)
		// A missing key reads as "" at version 0, so version 0 with a value is impossible.
		if e.ReadVersion != nil && *e.ReadVersion == 0 && e.ReadValue != nil && *e.ReadValue != "" {
			v.errorf(e, "read %q at version 0", *e.ReadValue)
		}
	}
	// A locking commit always carries its lease, so the fencing check never lacks a generation.
	lease := func() {
		if e.Strategy == string(api.Locking) {
			need("leaseId", e.LeaseID != nil)
			need("fencingGeneration", e.FencingGeneration != nil)
		}
	}
	switch e.Event.Event {
	case api.EventReadOK, api.EventFinalState:
		read()
	case api.EventCommitInvoke, api.EventCommitUnknown, api.EventCommitOK:
		read()
		need("attemptId", e.AttemptID != nil)
		need("requestId", e.RequestID != nil)
		need("proposedValue", e.ProposedValue != nil)
		if e.Event.Event != api.EventCommitUnknown {
			lease()
		}
		if e.Event.Event == api.EventCommitOK {
			need("committedVersion", e.CommittedVersion != nil && *e.CommittedVersion > 0)
			result(api.ResultCommitted)
		}
	case api.EventCommitConflict:
		need("requestId", e.RequestID != nil)
		result(api.ResultConflict)
		only(api.OCC)
	case api.EventCommitRejected:
		need("requestId", e.RequestID != nil)
		result(api.ResultRejected)
	case api.EventLeaseAcquired:
		only(api.Locking)
		need("leaseId", e.LeaseID != nil)
		need("fencingGeneration", e.FencingGeneration != nil)
		result(api.ResultAcquired)
	case api.EventLeaseHeld:
		only(api.Locking)
		result(api.ResultHeld)
	case api.EventLeaseExpired:
		only(api.Locking)
		result(api.ResultExpired)
	}
}

// checkNotApplicable checks that fields which do not apply are null
// (docs/api.md section 5).
func (v *validator) checkNotApplicable(e event) {
	name := e.Event.Event
	if e.CommittedVersion != nil && name != api.EventCommitOK {
		v.errorf(e, "committedVersion is only set on commit_ok")
	}
	if e.Result != nil && noResult(name) {
		v.errorf(e, "%s never carries a result", name)
	}
	if e.Strategy != string(api.Locking) && (e.LeaseID != nil || e.FencingGeneration != nil) {
		v.errorf(e, "leaseId and fencingGeneration are only set under locking")
	}
}

// checkOrder checks that a commit outcome follows its commit_invoke in the
// same file. File order is safe here: one agent writes its events in order.
func (v *validator) checkOrder(e event) {
	if e.RequestID == nil {
		return
	}
	key := fileReq{e.file, *e.RequestID}
	if e.Event.Event == api.EventCommitInvoke {
		v.invoked[key] = true
	} else if isOutcome(e.Event.Event) && !v.invoked[key] {
		v.errorf(e, "%s for %s comes before its commit_invoke", e.Event.Event, *e.RequestID)
	}
}

// checkSameAttempt checks that every event with a requestId describes the
// same attempt: each field, once set, keeps its first value.
func (v *validator) checkSameAttempt(e event) {
	if e.RequestID == nil {
		return
	}
	seen := v.fields[*e.RequestID]
	if seen == nil {
		seen = map[string]seenValue{}
		v.fields[*e.RequestID] = seen
	}
	where := fmt.Sprintf("%s:%d", e.file, e.line)
	compare := func(name string, value *string) {
		if value == nil {
			return
		}
		first, ok := seen[name]
		if !ok {
			seen[name] = seenValue{*value, where}
		} else if first.value != *value {
			v.errorf(e, "requestId %s has %s %q here but %q at %s", *e.RequestID, name, *value, first.value, first.where)
		}
	}
	compare("txnId", e.TxnID)
	compare("attemptId", e.AttemptID)
	compare("agentId", e.AgentID)
	compare("key", &e.Key)
	compare("readValue", e.ReadValue)
	compare("proposedValue", e.ProposedValue)
	compare("leaseId", e.LeaseID)
	if e.ReadVersion != nil {
		s := fmt.Sprint(*e.ReadVersion)
		compare("readVersion", &s)
	}
	if e.FencingGeneration != nil {
		s := fmt.Sprint(*e.FencingGeneration)
		compare("fencingGeneration", &s)
	}
}

// str prints a nullable string for messages.
func str(s *string) string {
	if s == nil {
		return "null"
	}
	return fmt.Sprintf("%q", *s)
}
