package main

import (
	"fmt"
	"sort"
	"strconv"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
)

// attempt is everything the histories say about one requestId.
type attempt struct {
	req         string
	key         string
	txnID       string
	where       string // file:line of its first event
	firstSeq    int    // position of its first event, used for program order
	lastSeq     int    // position of its last commit_invoke or commit outcome
	readValue   *string
	readVersion *uint64
	proposed    *string
	gen         *uint64
	invoked     bool
	unknown     bool
	answers     []string // distinct results the agent was told, in order
	okVersions  []uint64 // committedVersion of every commit_ok
}

func (a *attempt) told(result string) bool {
	for _, r := range a.answers {
		if r == result {
			return true
		}
	}
	return false
}

type finalState struct {
	value   string
	version uint64
	where   string
	// atLeast is the highest version this file saw committed or read on the
	// key before this final_state. A lower final version means a write was lost.
	atLeast uint64
}

// write is one committed write in a key's chain.
type write struct {
	key     string
	version uint64
	value   string
	req     string
	gen     *uint64
	where   string
	guessed bool // fallback only: filled by an attempt with no logged outcome
}

// chain is a key's committed writes, writes[v-1] holding version v. A nil
// entry is a version nobody can account for.
type chain struct {
	key        string
	writes     []*write
	finalKnown bool   // the last version is known, so the final value can be judged
	whyUnknown string // why not, for the report
}

func (c *chain) at(v uint64) *write {
	if v == 0 || v > uint64(len(c.writes)) {
		return nil
	}
	return c.writes[v-1]
}

// valueAt is the key's value after version v, and false if unknown.
func (c *chain) valueAt(v uint64) (string, bool) {
	if v == 0 {
		return "", true
	}
	if w := c.at(v); w != nil {
		return w.value, true
	}
	return "", false
}

// put places w at its version, which must be at least 1. It returns the
// write already there, if any.
func (c *chain) put(w *write) *write {
	for uint64(len(c.writes)) < w.version {
		c.writes = append(c.writes, nil)
	}
	if old := c.writes[w.version-1]; old != nil {
		return old
	}
	c.writes[w.version-1] = w
	return nil
}

type checker struct {
	strategy      string
	attempts      map[string]*attempt
	finals        map[string][]finalState
	keys          map[string]bool
	dumps         []walDump
	ring          *shard.Ring // nil without --shards
	nodesWithDump map[string]bool
	chains        []*chain
	writeByReq    map[string]*write
	txnLastSeq    map[string]int    // txnId -> position of its last event
	highest       map[string]uint64 // file + key -> highest version seen so far

	formatCheck, wholeCheck, dupCheck, serialCheck, lostCheck, plusOneCheck *checkResult
	fencingCheck, truthCheck, finalCheck, ownerCheck                        *checkResult

	counts                                                   counts
	truncated, unlogged, unattributed, unknownYes, unknownNo *note
	fallbackKeys, noGeneration                               *note
}

func newChecker(strategy string, ring *shard.Ring, dumps []walDump) *checker {
	c := &checker{
		strategy:      strategy,
		attempts:      map[string]*attempt{},
		finals:        map[string][]finalState{},
		keys:          map[string]bool{},
		dumps:         dumps,
		ring:          ring,
		nodesWithDump: map[string]bool{},
		writeByReq:    map[string]*write{},
		txnLastSeq:    map[string]int{},
		highest:       map[string]uint64{},

		formatCheck:  &checkResult{ID: "format", Name: "input format"},
		wholeCheck:   &checkResult{ID: "whole", Name: "chain is whole"},
		dupCheck:     &checkResult{ID: "duplicates", Name: "no duplicate application"},
		serialCheck:  &checkResult{ID: "serial", Name: "serial order exists"},
		lostCheck:    &checkResult{ID: "lost", Name: "no lost updates"},
		plusOneCheck: &checkResult{ID: "plusOne", Name: "each write is +1"},
		fencingCheck: &checkResult{ID: "fencing", Name: "fencing never goes back"},
		truthCheck:   &checkResult{ID: "truth", Name: "agents saw the truth"},
		finalCheck:   &checkResult{ID: "final", Name: "final state agrees"},
		ownerCheck:   &checkResult{ID: "owner", Name: "writes belong to their node"},

		truncated:    &note{ID: "truncated", Name: "truncated lines skipped"},
		unlogged:     &note{ID: "unlogged", Name: "unlogged commits"},
		unattributed: &note{ID: "noHistory", Name: "writes with no history"},
		unknownYes:   &note{ID: "unknownCommitted", Name: "unknown resolved as committed"},
		unknownNo:    &note{ID: "unknownNotCommitted", Name: "unknown resolved as not committed"},
		fallbackKeys: &note{ID: "noDump", Name: "keys checked without a dump"},
		noGeneration: &note{ID: "noGeneration", Name: "locking writes with no fencing generation"},
	}
	for _, d := range dumps {
		c.nodesWithDump[d.node] = true
	}
	return c
}

// addEvent records one history event. Events arrive file by file, each file
// in its own order.
func (c *checker) addEvent(e event) {
	c.keys[e.Key] = true
	where := fmt.Sprintf("%s:%d", e.file, e.line)
	// docs/api.md sets wastedMs on attempts that end without committing. A
	// txn_done ends a transaction that committed, so its wastedMs is not new
	// waste: some agents repeat the transaction's total there, and adding it
	// would count the same think time twice.
	if e.Event.Event != api.EventTxnDone {
		c.counts.WastedMs += e.WastedMs
	}
	if e.TxnID != nil {
		c.txnLastSeq[*e.TxnID] = e.seq
	}
	fileKey := e.file + " " + e.Key
	switch e.Event.Event {
	case api.EventTxnDone:
		c.counts.Done++
		c.counts.WaitMs += e.WaitMs
		c.counts.UnavailableMs += e.UnavailableMs
	case api.EventTxnAbandoned:
		c.counts.Abandoned++
		c.counts.WaitMs += e.WaitMs
		c.counts.UnavailableMs += e.UnavailableMs
	case api.EventCommitConflict:
		c.counts.Conflicts++
	case api.EventCommitRejected:
		c.counts.Rejected++
	case api.EventReadOK:
		if e.ReadVersion != nil {
			c.highest[fileKey] = max(c.highest[fileKey], *e.ReadVersion)
		}
	case api.EventCommitOK:
		if e.CommittedVersion != nil {
			c.highest[fileKey] = max(c.highest[fileKey], *e.CommittedVersion)
		}
	case api.EventFinalState:
		if e.ReadValue != nil && e.ReadVersion != nil {
			c.finals[e.Key] = append(c.finals[e.Key], finalState{*e.ReadValue, *e.ReadVersion, where, c.highest[fileKey]})
		}
	}
	if e.RequestID == nil {
		return
	}
	a := c.attempts[*e.RequestID]
	if a == nil {
		a = &attempt{req: *e.RequestID, key: e.Key, where: where, firstSeq: e.seq}
		c.attempts[a.req] = a
	}
	if e.Event.Event == api.EventCommitInvoke || isOutcome(e.Event.Event) {
		a.lastSeq = e.seq
	}
	if a.txnID == "" && e.TxnID != nil {
		a.txnID = *e.TxnID
	}
	if a.readValue == nil {
		a.readValue = e.ReadValue
	}
	if a.readVersion == nil {
		a.readVersion = e.ReadVersion
	}
	if a.proposed == nil {
		a.proposed = e.ProposedValue
	}
	if a.gen == nil {
		a.gen = e.FencingGeneration
	}
	answer := ""
	switch e.Event.Event {
	case api.EventCommitInvoke:
		a.invoked = true
	case api.EventCommitUnknown:
		a.unknown = true
	case api.EventCommitOK:
		// A commit_ok without a version fails the format check; it says
		// nothing usable about the chain.
		if e.CommittedVersion != nil && *e.CommittedVersion > 0 {
			answer = api.ResultCommitted
			a.okVersions = append(a.okVersions, *e.CommittedVersion)
		}
	case api.EventCommitConflict:
		answer = api.ResultConflict
	case api.EventCommitRejected:
		answer = api.ResultRejected
	}
	if answer != "" && !a.told(answer) {
		a.answers = append(a.answers, answer)
	}
}

// run builds every key's chain and runs the checks.
func (c *checker) run() {
	// Group dump lines and attempts by key once, so building each chain does
	// not scan every line again.
	walByKey := map[string][]walLine{}
	for _, d := range c.dumps {
		for _, e := range d.entries {
			c.keys[e.Key] = true
			walByKey[e.Key] = append(walByKey[e.Key], e)
		}
	}
	reqsByKey := map[string][]string{}
	for r, a := range c.attempts {
		reqsByKey[a.key] = append(reqsByKey[a.key], r)
	}
	keys := make([]string, 0, len(c.keys))
	for k := range c.keys {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if c.hasDump(k) {
			c.chains = append(c.chains, c.chainFromWAL(k, walByKey[k]))
			continue
		}
		if len(c.dumps) > 0 {
			c.fallbackKeys.add("%s", k)
		}
		// Program order: the order the events were written.
		reqs := reqsByKey[k]
		sort.Slice(reqs, func(i, j int) bool { return c.attempts[reqs[i]].firstSeq < c.attempts[reqs[j]].firstSeq })
		c.chains = append(c.chains, c.chainFromHistory(k, reqs))
	}
	c.checkDuplicates()
	for _, ch := range c.chains {
		c.checkSerialAndPlusOne(ch)
		c.checkLost(ch)
		c.checkFencing(ch)
		c.checkFinalStates(ch)
	}
	c.checkTruth()
	c.countWrites()
	c.checkOwners()
}

// hasDump is true when the key's writes come from a dump. Without --shards
// every key does once any dump is given; with it, only keys whose owner's
// dump was passed.
func (c *checker) hasDump(key string) bool {
	if len(c.dumps) == 0 {
		return false
	}
	if c.ring == nil {
		return true
	}
	o := c.ring.OwnerNode(key)
	return o != nil && c.nodesWithDump[o.ID]
}

// chainFromWAL builds a key's chain from its dump lines, in dump order.
func (c *checker) chainFromWAL(key string, lines []walLine) *chain {
	ch := &chain{key: key, finalKnown: true}
	c.wholeCheck.judged()
	// N lines can hold at most versions 1..N. Capping here keeps a bad
	// version like 2^64-1 from growing the chain without bound.
	limit := uint64(len(lines))
	var next uint64 = 1
	firstDump := ""
	for _, e := range lines {
		where := fmt.Sprintf("%s:%d", e.path, e.line)
		if firstDump == "" {
			firstDump = e.path
		} else if e.path != firstDump && c.ring == nil {
			c.wholeCheck.fail("key %s is in two dumps: %s and %s", key, firstDump, where)
		}
		if e.Version != next {
			c.wholeCheck.fail("key %s: %s has version %d, expected %d", key, where, e.Version, next)
		}
		next = e.Version + 1
		if e.Version == 0 || e.Version > limit {
			continue
		}
		w := &write{key: key, version: e.Version, value: e.Value, req: e.RequestID, gen: e.FencingGeneration, where: where}
		if old := ch.put(w); old != nil {
			c.wholeCheck.fail("key %s: version %d written twice (%s and %s)", key, e.Version, old.where, where)
		}
	}
	for v, w := range ch.writes {
		if w == nil {
			c.wholeCheck.fail("key %s: version %d is missing from the dumps", key, v+1)
		}
	}
	return ch
}

// chainFromHistory builds a key's chain from commit_ok events when no dump
// covers it. Gaps are filled by attempts whose outcome was never logged, if
// one of them could have written that version. reqs is in program order.
func (c *checker) chainFromHistory(key string, reqs []string) *chain {
	ch := &chain{key: key}
	c.wholeCheck.judged()
	// Every version needs its own attempt, so the key cannot be past
	// len(reqs). Capping keeps a bad version from growing the chain.
	limit := uint64(len(reqs))
	var maxKnown uint64
	for _, r := range reqs {
		a := c.attempts[r]
		if len(a.okVersions) == 0 || a.proposed == nil {
			continue
		}
		v := a.okVersions[0]
		if v > limit {
			c.wholeCheck.fail("key %s: %s claims version %d, but only %d attempts touched the key", key, r, v, limit)
			continue
		}
		w := &write{key: key, version: v, value: *a.proposed, req: r, gen: a.gen, where: a.where}
		if old := ch.put(w); old != nil && old.req != r {
			c.wholeCheck.fail("key %s: %s and %s both claim version %d", key, old.req, r, v)
		}
		maxKnown = max(maxKnown, v)
	}

	var maxFinal uint64
	for _, f := range c.finals[key] {
		maxFinal = max(maxFinal, f.version)
	}
	switch {
	case len(c.finals[key]) == 0:
		ch.whyUnknown = "no dump and no final_state"
	case maxFinal < maxKnown:
		ch.whyUnknown = "no dump, and the last final_state came before the last commit"
	case maxFinal > limit:
		c.wholeCheck.fail("key %s: final_state says version %d, but only %d attempts touched the key", key, maxFinal, limit)
		maxFinal = limit
		ch.whyUnknown = "final_state is past every attempt"
	default:
		ch.finalKnown = true
	}
	for uint64(len(ch.writes)) < max(maxKnown, maxFinal) {
		ch.writes = append(ch.writes, nil)
	}
	c.fillGaps(ch, reqs)
	return ch
}

// fillGaps fills each missing version of a history-only chain with an
// attempt that has no logged outcome. Under OCC and locking only an attempt
// that read v-1 can write v. Under baseline any attempt can, but one that
// read v-1 is tried first. Among those, one whose value matches what the
// histories say version v holds is preferred.
func (c *checker) fillGaps(ch *chain, reqs []string) {
	used := map[string]bool{}
	var open []string
	byRead := map[uint64][]string{}
	for _, r := range reqs {
		a := c.attempts[r]
		// An attempt whose transaction went on without an answer was never
		// sent (see checkNoAnswer), so it cannot fill a gap.
		if !a.invoked || len(a.answers) > 0 || a.proposed == nil || (!a.unknown && c.movedOn(a)) {
			continue
		}
		open = append(open, r)
		if a.readVersion != nil {
			byRead[*a.readVersion] = append(byRead[*a.readVersion], r)
		}
	}
	expected := c.expectedValues(ch)
	// pick returns the first unused attempt in list that ok accepts.
	pick := func(list []string, ok func(a *attempt) bool) string {
		for _, r := range list {
			if !used[r] && ok(c.attempts[r]) {
				return r
			}
		}
		return ""
	}
	matches := func(v uint64) func(a *attempt) bool {
		want, known := expected[v]
		return func(a *attempt) bool { return known && *a.proposed == want }
	}
	anyAttempt := func(*attempt) bool { return true }
	baseline := c.strategy == string(api.Baseline)
	for i, w := range ch.writes {
		if w != nil {
			continue
		}
		v := uint64(i + 1)
		r := pick(byRead[v-1], matches(v))
		if r == "" {
			r = pick(byRead[v-1], anyAttempt)
		}
		if r == "" && baseline {
			r = pick(open, matches(v))
		}
		if r == "" && baseline {
			r = pick(open, anyAttempt)
		}
		if r == "" {
			c.wholeCheck.fail("key %s: version %d is missing and no dump or unresolved attempt explains it", ch.key, v)
			continue
		}
		used[r] = true
		a := c.attempts[r]
		ch.writes[i] = &write{key: ch.key, version: v, value: *a.proposed, req: r, gen: a.gen, where: a.where, guessed: true}
	}
}

// expectedValues lists what the histories say each version holds: a
// final_state at v, or the value read at v by the attempt that wrote v+1.
func (c *checker) expectedValues(ch *chain) map[uint64]string {
	expected := map[uint64]string{}
	for _, f := range c.finals[ch.key] {
		expected[f.version] = f.value
	}
	for _, w := range ch.writes {
		if w == nil {
			continue
		}
		if a := c.attempts[w.req]; a != nil && a.readVersion != nil && a.readValue != nil {
			expected[*a.readVersion] = *a.readValue
		}
	}
	return expected
}

// checkDuplicates indexes every write by requestId and fails any requestId
// applied twice.
func (c *checker) checkDuplicates() {
	for _, ch := range c.chains {
		for _, w := range ch.writes {
			if w == nil {
				continue
			}
			c.dupCheck.judged()
			if old, ok := c.writeByReq[w.req]; ok {
				c.dupCheck.fail("requestId %s applied twice: %s v%d (%s) and %s v%d (%s)",
					w.req, old.key, old.version, old.where, w.key, w.version, w.where)
				continue
			}
			c.writeByReq[w.req] = w
		}
	}
}

// counter reads a counter value. "" is 0; anything but a canonical
// non-negative decimal is not a counter.
func counter(s string) (int64, bool) {
	if s == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || strconv.FormatInt(n, 10) != s {
		return 0, false
	}
	return n, true
}

// checkSerialAndPlusOne checks each write against the attempt that made it:
// it read the version just before (serial order), and it wrote what it read
// plus one (counter workload).
func (c *checker) checkSerialAndPlusOne(ch *chain) {
	for i, w := range ch.writes {
		if w == nil {
			continue
		}
		v := uint64(i + 1)
		a := c.attempts[w.req]
		if a == nil || a.key != ch.key || a.readVersion == nil || a.readValue == nil || a.proposed == nil {
			continue // no history for it; reported by countWrites
		}
		c.serialCheck.judged()
		if *a.readVersion != v-1 {
			c.serialCheck.fail("key %s v%d: %s read version %d, not %d", ch.key, v, w.req, *a.readVersion, v-1)
		} else if prev, ok := ch.valueAt(v - 1); ok && *a.readValue != prev {
			c.serialCheck.fail("key %s v%d: %s read %q, but version %d holds %q", ch.key, v, w.req, *a.readValue, v-1, prev)
		}
		if *a.proposed != w.value {
			c.serialCheck.fail("key %s v%d: %s proposed %q, but %q was written", ch.key, v, w.req, *a.proposed, w.value)
		}

		c.plusOneCheck.judged()
		read, okRead := counter(*a.readValue)
		proposed, okProposed := counter(*a.proposed)
		if !okRead || !okProposed {
			c.plusOneCheck.fail("key %s v%d: %s read %q and proposed %q, not counter values", ch.key, v, w.req, *a.readValue, *a.proposed)
		} else if proposed != read+1 {
			c.plusOneCheck.fail("key %s v%d: %s read %d and proposed %d", ch.key, v, w.req, read, proposed)
		}
	}
}

// checkLost checks the counter's final value equals the number of commits.
func (c *checker) checkLost(ch *chain) {
	n := uint64(len(ch.writes))
	final, known := ch.valueAt(n)
	switch {
	case !ch.finalKnown:
		c.lostCheck.skip(ch.whyUnknown)
		return
	case !known:
		c.lostCheck.skip("the last version is missing")
		return
	}
	c.lostCheck.judged()
	got, ok := counter(final)
	switch {
	case !ok:
		c.lostCheck.fail("key %s: final value %q is not a counter", ch.key, final)
	case uint64(got) < n:
		c.lostCheck.fail("key %s: final value %d after %d commits (%d lost)", ch.key, got, n, n-uint64(got))
	case uint64(got) > n:
		c.lostCheck.fail("key %s: final value %d is above the %d commits", ch.key, got, n)
	}
}

// checkFencing fails a key whose fencing generation goes down along its
// chain. The dump's generation wins; the history's is the fallback.
func (c *checker) checkFencing(ch *chain) {
	if c.strategy != string(api.Locking) {
		c.fencingCheck.skip("strategy is not locking")
		return
	}
	var last, lastV uint64
	seenOne := false
	for i, w := range ch.writes {
		if w == nil {
			continue
		}
		v := uint64(i + 1)
		gen := w.gen
		if gen == nil {
			if a := c.attempts[w.req]; a != nil {
				gen = a.gen
			}
		}
		if gen == nil {
			c.noGeneration.add("key %s v%d (%s)", ch.key, v, w.req)
			continue
		}
		c.fencingCheck.judged()
		if seenOne && *gen < last {
			c.fencingCheck.fail("key %s: generation %d at v%d is below %d at v%d", ch.key, *gen, v, last, lastV)
		}
		last, lastV, seenOne = *gen, v, true
	}
}

// checkFinalStates compares every final_state of the key with the chain.
func (c *checker) checkFinalStates(ch *chain) {
	n := uint64(len(ch.writes))
	if len(c.finals[ch.key]) == 0 {
		c.finalCheck.skip("no final_state for the key")
	}
	for _, f := range c.finals[ch.key] {
		c.finalCheck.judged()
		if f.version < f.atLeast {
			c.finalCheck.fail("key %s: final_state at %s says version %d, but the same file saw version %d earlier", ch.key, f.where, f.version, f.atLeast)
			continue
		}
		if f.version > n {
			c.finalCheck.fail("key %s: final_state at %s says version %d, but only %d writes are known", ch.key, f.where, f.version, n)
			continue
		}
		if want, ok := ch.valueAt(f.version); ok && f.value != want {
			c.finalCheck.fail("key %s: final_state at %s says %q at version %d, but the chain has %q", ch.key, f.where, f.value, f.version, want)
		}
	}
}

// checkTruth compares what each agent was told with the chain.
func (c *checker) checkTruth() {
	reqs := make([]string, 0, len(c.attempts))
	for r := range c.attempts {
		reqs = append(reqs, r)
	}
	sort.Strings(reqs)
	for _, r := range reqs {
		a := c.attempts[r]
		if !a.invoked && len(a.answers) == 0 && !a.unknown {
			continue
		}
		c.truthCheck.judged()
		if a.unknown {
			c.counts.Unknown++
			if len(a.answers) > 0 {
				c.counts.UnknownAnswered++
			}
		}
		if len(a.answers) > 1 {
			c.truthCheck.fail("%s got different answers: %v", r, a.answers)
			continue
		}
		for i := 1; i < len(a.okVersions); i++ {
			if a.okVersions[i] != a.okVersions[0] {
				c.truthCheck.fail("%s was told committed at version %d and at version %d", r, a.okVersions[0], a.okVersions[i])
			}
		}
		w := c.writeByReq[r]
		if w != nil && w.key != a.key {
			c.truthCheck.fail("%s is on key %s in the histories but key %s in the chain", r, a.key, w.key)
			continue
		}
		switch {
		case a.told(api.ResultCommitted):
			c.checkToldCommitted(a, w)
		case len(a.answers) == 1:
			if w != nil {
				c.truthCheck.fail("%s was told %s, but it was applied at key %s v%d", r, a.answers[0], w.key, w.version)
			}
		default:
			c.checkNoAnswer(a, w)
		}
	}
}

func (c *checker) checkToldCommitted(a *attempt, w *write) {
	if w == nil {
		hint := ""
		if c.ring == nil && len(c.dumps) > 0 {
			hint = " (if the run had several nodes, pass every dump with --shards)"
		}
		c.truthCheck.fail("%s was told committed at version %d, but that write is missing%s", a.req, a.okVersions[0], hint)
		return
	}
	if w.version != a.okVersions[0] || a.proposed == nil || w.value != *a.proposed {
		c.truthCheck.fail("%s was told committed %s at version %d, but the chain has %q at version %d",
			a.req, str(a.proposed), a.okVersions[0], w.value, w.version)
	}
}

// movedOn is true when the attempt's transaction logged more events after
// the attempt's last commit event, so the agent did not crash there.
func (c *checker) movedOn(a *attempt) bool {
	return c.txnLastSeq[a.txnID] > a.lastSeq
}

// checkNoAnswer handles an attempt whose outcome was never logged. A write
// that landed is fine if the agent saw "unknown" or died. It is not fine if
// the transaction went on with no commit_unknown: an agent logs
// commit_unknown as soon as a send may have reached the node, so without
// it the commit was never sent.
func (c *checker) checkNoAnswer(a *attempt, w *write) {
	switch {
	case a.unknown && w != nil:
		c.unknownYes.add("%s at key %s v%d%s", a.req, w.key, w.version, guess(w))
	case a.unknown:
		c.unknownNo.add("%s on key %s", a.req, a.key)
	case w != nil && c.movedOn(a) && !w.guessed:
		c.truthCheck.fail("%s was applied at key %s v%d, but its transaction went on without an answer for it", a.req, w.key, w.version)
	case w != nil:
		c.unlogged.add("%s at key %s v%d%s", a.req, w.key, w.version, guess(w))
	}
}

func guess(w *write) string {
	if w.guessed {
		return " (no dump: assumed from the gap it fills)"
	}
	return ""
}

// countWrites counts the committed writes and reports those no history
// mentions.
func (c *checker) countWrites() {
	for _, ch := range c.chains {
		for _, w := range ch.writes {
			if w == nil {
				continue
			}
			c.counts.Committed++
			if c.attempts[w.req] == nil {
				c.unattributed.add("%s at key %s v%d (%s)", w.req, w.key, w.version, w.where)
			}
		}
	}
}

// checkOwners fails a dump line whose key belongs to another node.
func (c *checker) checkOwners() {
	if c.ring == nil {
		c.ownerCheck.skip("no --shards")
		return
	}
	for _, d := range c.dumps {
		for _, e := range d.entries {
			c.ownerCheck.judged()
			o := c.ring.OwnerNode(e.Key)
			if o == nil || o.ID != d.node {
				owner := "no node"
				if o != nil {
					owner = o.ID
				}
				c.ownerCheck.fail("%s:%d: key %s belongs to %s but is in the dump of %s", e.path, e.line, e.Key, owner, d.node)
			}
		}
	}
}

// finish turns the checks and notes into the report.
func (c *checker) finish(r *report) {
	r.Checks = []*checkResult{c.formatCheck, c.wholeCheck, c.dupCheck, c.serialCheck, c.lostCheck,
		c.plusOneCheck, c.fencingCheck, c.truthCheck, c.finalCheck, c.ownerCheck}
	r.Keys = len(c.keys)
	r.Counts = &c.counts
	r.Notes = []*note{c.truncated, c.unlogged, c.unattributed, c.unknownYes, c.unknownNo, c.fallbackKeys, c.noGeneration}
	r.settle()
}
