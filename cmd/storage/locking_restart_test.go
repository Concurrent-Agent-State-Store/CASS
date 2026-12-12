package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"testing"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
)

// Issue #7: agent A holds a lease, the node is killed and restarted. A's
// commit must be rejected, and a new acquire must get a higher generation
// than before the crash.
//
// The lease TTL is 1 minute, so A's lease has not expired when A commits
// after the restart. It is rejected because the restarted node's lease
// manager starts empty. The epoch is what makes the next generation higher:
// generations start at epoch<<32, and the WAL bumps the epoch on every start.
// Without that, B would get the same generation A had before the crash.
func TestLockingLeaseRejectedAfterRestart(t *testing.T) {
	if testing.Short() {
		t.Skip("skip in -short")
	}
	bin := buildStorageBinary(t)
	dir := t.TempDir()
	port := freePort(t)

	proc := startLocking(t, bin, dir, port)
	waitHealthy(t, port)
	if e := epoch(t, port); e != 1 {
		t.Fatalf("first start: epoch %d, want 1", e)
	}

	// A acquires and commits once, so there is a value to survive the crash.
	a := acquire(t, port, "k")
	if a.Result != api.ResultAcquired {
		t.Fatalf("first acquire: %+v", a)
	}
	if r := commitLocked(t, port, "k", a, "1", "a-1"); r.Result != api.ResultCommitted || r.Version != 1 {
		t.Fatalf("commit before the crash: %+v", r)
	}

	// Hard kill, so nothing is written on the way down.
	if err := proc.Process.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	_, _ = proc.Process.Wait()

	proc2 := startLocking(t, bin, dir, port)
	t.Cleanup(func() { _ = proc2.Process.Kill() })
	waitHealthy(t, port)
	if e := epoch(t, port); e != 2 {
		t.Fatalf("after restart: epoch %d, want 2", e)
	}

	// A's lease is still inside its TTL, but the new node never handed it out.
	if r := commitLocked(t, port, "k", a, "2", "a-2"); r.Result != api.ResultRejected || r.Version != 1 {
		t.Fatalf("old lease after restart: %+v, want rejected at version 1", r)
	}

	// A retry of the commit that landed before the crash still gets its
	// first answer, from the dedup table in the WAL.
	if r := commitLocked(t, port, "k", a, "1", "a-1"); r.Result != api.ResultCommitted || r.Version != 1 {
		t.Fatalf("retry of the pre-crash commit: %+v, want committed at version 1", r)
	}

	// The new node holds no leases, so B gets one right away, with a higher
	// generation, and B's commit lands on top of the value from before the crash.
	b := acquire(t, port, "k")
	if b.Result != api.ResultAcquired {
		t.Fatalf("acquire after restart: %+v", b)
	}
	if b.FencingGeneration <= a.FencingGeneration {
		t.Fatalf("generation after restart %d, want above %d", b.FencingGeneration, a.FencingGeneration)
	}
	if r := commitLocked(t, port, "k", b, "2", "b-1"); r.Result != api.ResultCommitted || r.Version != 2 {
		t.Fatalf("commit with the new lease: %+v, want committed at version 2", r)
	}
	if val, ver := get(t, port, "k"); val != "2" || ver != 2 {
		t.Fatalf("final value %q at version %d, want 2 at version 2", val, ver)
	}
}

func startLocking(t *testing.T, bin, dir string, port int) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(bin,
		"--strategy", "locking",
		"--node-id", "node-1",
		"--port", fmt.Sprint(port),
		"--data-dir", dir,
		"--lease-ttl", "1m",
		"--lease-max-lifetime", "2m",
	)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	return cmd
}

// postJSON sends body and decodes a 200 answer into out.
func postJSON(t *testing.T, port int, path string, body, out any) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d%s", port, path), "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("post %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post %s: status %d body %s", path, resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("post %s: decode %q: %v", path, raw, err)
	}
}

func acquire(t *testing.T, port int, key string) api.LeaseResponse {
	t.Helper()
	var out api.LeaseResponse
	postJSON(t, port, "/kv/"+key+"/lease", api.LeaseRequest{}, &out)
	return out
}

func commitLocked(t *testing.T, port int, key string, l api.LeaseResponse, value, requestID string) api.CommitResponse {
	t.Helper()
	var out api.CommitResponse
	req := api.CommitLockedRequest{LeaseID: l.LeaseID, FencingGeneration: l.FencingGeneration, Value: value, RequestID: requestID}
	postJSON(t, port, "/kv/"+key+"/commit-locked", req, &out)
	return out
}

func epoch(t *testing.T, port int) uint32 {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	defer resp.Body.Close()
	var h api.HealthResponse
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		t.Fatalf("healthz: %v", err)
	}
	return h.Epoch
}
