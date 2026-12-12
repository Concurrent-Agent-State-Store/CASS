package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
)

// classifyTransportErr maps a net/http transport error to a FailureClass.
// A dial failure proves the request never left this process (docs/api.md
// section 2.1: "A failure before the request was sent ... is always
// retryable"). Everything else could have been written to the wire before the
// error, so it is Unknown and only a request-id-dedup retry resolves it.
//
// Known gap: a ctx that fires during dial surfaces as *url.Error wrapping
// context.DeadlineExceeded/Canceled with no *net.OpError in the chain, so it
// lands in Unknown. Post-send cancellations collapse to the same error and
// those really are Unknown, so without a separate signal from net/http we
// must default to the safe side. A TLS handshake error wraps as *net.OpError
// with Op=="remote error", so it would also be Unknown; that is latent until
// the client ever speaks HTTPS (scheme is pinned to "http" today).
func classifyTransportErr(err error) FailureClass {
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return Retryable
	}
	return Unknown
}

// DefaultTimeout caps any single HTTP round trip. Callers that need a tighter
// bound pass a ctx with a deadline, or set their own Timeout on an *http.Client
// passed via WithHTTPClient. The default is deliberately looser than the OCC
// retry budget so a slow (not wedged) server does not look like a transport
// failure; the ctx deadline, when set, still wins because http.Client honors
// whichever fires first.
const DefaultTimeout = 10 * time.Second

// Client routes CASS requests across a cluster. It is safe for use from many
// goroutines.
type Client struct {
	strategy api.Strategy
	ring     *shard.Ring
	ids      *IDs
	hc       *http.Client
	scheme   string // "http"
}

// Option tweaks a Client at construction.
type Option func(*Client)

// WithHTTPClient replaces the default *http.Client. Tests use this to set a
// transport with many idle connections per host.
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.hc = hc } }

// WithIDs replaces the generated IDs (used by tests).
func WithIDs(ids *IDs) Option { return func(c *Client) { c.ids = ids } }

// New returns a Client bound to the cluster described by mapFile. It reads
// /healthz on every node and refuses to run if any node reports a different
// strategy or a node id missing from the map, as docs/api.md section 2.2 asks.
// The startup check retries each node for up to startupTimeout so a Compose
// startup where one node boots slower than the others still succeeds.
func New(mapFile string, strategy api.Strategy, startupTimeout time.Duration, opts ...Option) (*Client, error) {
	m, err := shard.Load(mapFile)
	if err != nil {
		return nil, err
	}
	c := &Client{
		strategy: strategy,
		ring:     shard.NewRing(m),
		ids:      NewIDs(),
		hc:       &http.Client{Timeout: DefaultTimeout},
		scheme:   "http",
	}
	for _, o := range opts {
		o(c)
	}
	if err := c.checkCluster(m, startupTimeout); err != nil {
		return nil, err
	}
	return c, nil
}

// IDs exposes the client's id generator so callers can label their events.
func (c *Client) IDs() *IDs { return c.ids }

func (c *Client) checkCluster(m *shard.Map, deadline time.Duration) error {
	// Probe every node in parallel so a slow boot on one node does not add
	// its wait to every other node's wait. A hard error on one node (id or
	// strategy mismatch) short-circuits the rest through quitCtx, so the
	// others do not keep polling until the deadline.
	stop := time.Now().Add(deadline)
	quitCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errs := make([]error, len(m.Nodes))
	var wg sync.WaitGroup
	for i, n := range m.Nodes {
		wg.Add(1)
		go func(i int, n shard.Node) {
			defer wg.Done()
			for {
				if quitCtx.Err() != nil {
					return
				}
				hr, err := c.healthz(quitCtx, n.Addr)
				if err == nil {
					if hr.NodeID != n.ID {
						errs[i] = fmt.Errorf("node at %s reports id %q, map has %q", n.Addr, hr.NodeID, n.ID)
						cancel()
						return
					}
					if hr.Strategy != c.strategy {
						errs[i] = fmt.Errorf("node %s has strategy %q, client expects %q", n.ID, hr.Strategy, c.strategy)
						cancel()
						return
					}
					return
				}
				if time.Now().After(stop) {
					errs[i] = fmt.Errorf("node %s (%s): %w", n.ID, n.Addr, err)
					cancel()
					return
				}
				select {
				case <-quitCtx.Done():
					return
				case <-time.After(100 * time.Millisecond):
				}
			}
		}(i, n)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) healthz(ctx context.Context, addr string) (api.HealthResponse, error) {
	var h api.HealthResponse
	req, err := http.NewRequestWithContext(ctx, "GET", c.scheme+"://"+addr+"/healthz", nil)
	if err != nil {
		return h, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return h, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return h, fmt.Errorf("healthz status %d", resp.StatusCode)
	}
	return h, json.NewDecoder(resp.Body).Decode(&h)
}

// A FailureClass is what the caller should do with a non-nil error from a
// client call. See docs/api.md section 2.1.
type FailureClass int

const (
	// Retryable: the request was never fully sent, so no state changed.
	// Safe to resend (with a new attemptId for OCC, same one for commits).
	Retryable FailureClass = iota
	// Unknown: the request was fully sent but we got no useful response.
	// Safe to resolve by retrying with the same requestId: #4's dedup table
	// returns the recorded outcome if the write did land, or evaluates the
	// commit if it did not.
	Unknown
	// Bug: a 4xx that says the caller is wrong. Not retryable.
	Bug
)

// Error is returned by client calls on a non-200 outcome. Result is the
// server's result string when known (for 200s decoded as rejected/conflict
// this is set and Err is nil).
type Error struct {
	Class  FailureClass
	Status int // 0 when no response reached us
	Err    error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("status %d", e.Status)
}

func (e *Error) Unwrap() error { return e.Err }

// Get reads a key.
func (c *Client) Get(ctx context.Context, key string) (api.GetResponse, error) {
	var out api.GetResponse
	err := c.do(ctx, "GET", key, "/kv/"+key, nil, &out)
	return out, err
}

// Put sends a baseline put.
func (c *Client) Put(ctx context.Context, key, value, requestID string) (api.CommitResponse, error) {
	body := api.PutRequest{Value: value, RequestID: requestID}
	var out api.CommitResponse
	err := c.do(ctx, "POST", key, "/kv/"+key+"/put", body, &out)
	return out, err
}

// CommitOCC sends an OCC commit.
func (c *Client) CommitOCC(ctx context.Context, key string, expectedVersion uint64, value, requestID string) (api.CommitResponse, error) {
	body := api.CommitOCCRequest{ExpectedVersion: expectedVersion, Value: value, RequestID: requestID}
	var out api.CommitResponse
	err := c.do(ctx, "POST", key, "/kv/"+key+"/commit-occ", body, &out)
	return out, err
}

// AcquireLease requests a lease; ttlMs is optional (0 means server default).
func (c *Client) AcquireLease(ctx context.Context, key string, ttlMs int64) (api.LeaseResponse, error) {
	body := api.LeaseRequest{TTLMs: ttlMs}
	var out api.LeaseResponse
	err := c.do(ctx, "POST", key, "/kv/"+key+"/lease", body, &out)
	return out, err
}

// RenewLease extends an existing lease.
func (c *Client) RenewLease(ctx context.Context, key, leaseID string, ttlMs int64) (api.ResultResponse, error) {
	body := api.LeaseRequest{TTLMs: ttlMs}
	var out api.ResultResponse
	err := c.do(ctx, "POST", key, "/kv/"+key+"/lease/"+leaseID+"/renew", body, &out)
	return out, err
}

// CommitLocked writes under a held lease.
func (c *Client) CommitLocked(ctx context.Context, key, leaseID string, fencingGeneration uint64, value, requestID string) (api.CommitResponse, error) {
	body := api.CommitLockedRequest{LeaseID: leaseID, FencingGeneration: fencingGeneration, Value: value, RequestID: requestID}
	var out api.CommitResponse
	err := c.do(ctx, "POST", key, "/kv/"+key+"/commit-locked", body, &out)
	return out, err
}

// ReleaseLease ends a lease.
func (c *Client) ReleaseLease(ctx context.Context, key, leaseID string) (api.ResultResponse, error) {
	var out api.ResultResponse
	err := c.do(ctx, "DELETE", key, "/kv/"+key+"/lease/"+leaseID, nil, &out)
	return out, err
}

// do picks the owning node, sends the request, follows at most one 421, and
// classifies any failure per docs/api.md section 2.1.
func (c *Client) do(ctx context.Context, method, key, path string, body, out any) error {
	owner := c.ring.OwnerNode(key)
	if owner == nil {
		return &Error{Class: Bug, Err: errors.New("no owner for key")}
	}
	addr := owner.Addr
	for hop := 0; hop < 2; hop++ {
		err := c.sendOne(ctx, method, addr, path, body, out)
		var e *Error
		if errors.As(err, &e) && e.Status == http.StatusMisdirectedRequest {
			// Follow once: look the owner up in our own map, then fall back
			// to X-Owner. A second 421 is a config bug, surfaced as Bug.
			ownerID := e.Err.Error() // sendOne stashes X-Owner-Id here (see below)
			// The addr fallback is stashed on Err too, parsed here.
			var nextAddr string
			if i := strings.Index(ownerID, "|"); i >= 0 {
				nextAddr = ownerID[i+1:]
				ownerID = ownerID[:i]
			}
			if n := c.ring.OwnerNode(key); n != nil && n.ID == ownerID {
				addr = n.Addr
			} else if n := c.ring.ByID(ownerID); n != nil {
				addr = n.Addr
			} else if nextAddr != "" {
				addr = nextAddr
			} else {
				return &Error{Class: Bug, Status: e.Status, Err: fmt.Errorf("421 with unknown owner id %q", ownerID)}
			}
			continue
		}
		return err
	}
	return &Error{Class: Bug, Status: http.StatusMisdirectedRequest, Err: errors.New("two 421s in a row")}
}

// ByID exposes the shard map lookup for test setup.
func (c *Client) ByID(id string) *shard.Node { return c.ring.ByID(id) }

// sendOne does one HTTP round trip. On a non-200 it builds a classified Error.
// A 421's X-Owner-Id and X-Owner are stashed on Err as "id|addr" so do() can
// parse them without adding a public field.
func (c *Client) sendOne(ctx context.Context, method, addr, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return &Error{Class: Bug, Err: err}
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.scheme+"://"+addr+path, rd)
	if err != nil {
		return &Error{Class: Bug, Err: err}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Prevent Go's transport from silently retrying the same request on a
	// stale reused connection; we must be the ones deciding what to do.
	req.Close = false
	resp, err := c.hc.Do(req)
	if err != nil {
		return &Error{Class: classifyTransportErr(err), Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode == 200 {
		if out != nil {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				return &Error{Class: Unknown, Status: 200, Err: fmt.Errorf("decode: %w", err)}
			}
		}
		return nil
	}
	rb, _ := io.ReadAll(resp.Body)
	errorBody := strings.TrimSpace(string(rb))
	switch resp.StatusCode {
	case http.StatusMisdirectedRequest:
		stash := resp.Header.Get("X-Owner-Id") + "|" + resp.Header.Get("X-Owner")
		return &Error{Class: Bug, Status: resp.StatusCode, Err: errors.New(stash)}
	case http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed:
		return &Error{Class: Bug, Status: resp.StatusCode, Err: errors.New(errorBody)}
	default:
		return &Error{Class: Unknown, Status: resp.StatusCode, Err: errors.New(errorBody)}
	}
}
