// Package client is the CASS Go client library (issue #3). It routes each
// call to the owning node, follows a 421 once, and classifies failures per
// docs/api.md section 2.1 so a committed write is never reported as failed.
package client

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"sync/atomic"
)

// clientIDPattern is the character set allowed in a clientId. The server's
// request-id dedup (issue #4) splits on "-", so ids with "-" would be parsed
// as separate fields.
var clientIDPattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,32}$`)

// IDs generates the nested ids from docs/api.md section 3. One IDs per process
// keeps a stable clientId; each call to NextTxn / NextAttempt bumps a counter.
// Without the per-process clientId, two machines could produce the same
// requestId and the server's dedup would confuse them (issue #4).
type IDs struct {
	ClientID string
	txn      atomic.Uint64
}

// NewIDs builds an IDs with a random 8-character hex clientId.
func NewIDs() *IDs {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Only reachable if the OS RNG is broken; panic is acceptable at startup.
		panic(err)
	}
	return &IDs{ClientID: hex.EncodeToString(b[:])}
}

// NewIDsWith lets a test pin the clientId. Panics on an id that would break
// nested-id parsing.
func NewIDsWith(clientID string) *IDs {
	if !clientIDPattern.MatchString(clientID) {
		panic(fmt.Sprintf("client: invalid clientId %q (must match %s)", clientID, clientIDPattern))
	}
	return &IDs{ClientID: clientID}
}

// AgentID returns "<clientId>-agent-<n>".
func (i *IDs) AgentID(n int) string { return fmt.Sprintf("%s-agent-%d", i.ClientID, n) }

// NewTxn returns a Txn with a fresh "<clientId>-t<N>" id.
func (i *IDs) NewTxn() *Txn {
	return &Txn{id: fmt.Sprintf("%s-t%d", i.ClientID, i.txn.Add(1))}
}

// Txn tracks one logical transaction and its attempt counter.
type Txn struct {
	id      string
	attempt atomic.Uint64
}

// ID returns the txnId.
func (t *Txn) ID() string { return t.id }

// NextAttempt returns ("<txnId>-a<N>", "<txnId>-a<N>-c"). The second string
// is the requestId for this attempt's commit, per docs/api.md section 3.
func (t *Txn) NextAttempt() (attemptID, requestID string) {
	attemptID = fmt.Sprintf("%s-a%d", t.id, t.attempt.Add(1))
	return attemptID, attemptID + "-c"
}
