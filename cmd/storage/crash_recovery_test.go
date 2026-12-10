package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A storage node restarted with the same --data-dir after a SIGKILL must
// return the last committed value for every key. The test:
//   - builds the binary once,
//   - starts the node with --data-dir=<tmp>,
//   - commits one key via OCC,
//   - kills -9 the process (skipping graceful shutdown),
//   - restarts with the same data-dir,
//   - reads the key back and checks value + version survive.
//
// This proves fsync-before-ack: the commit was durable even though the
// process never got to write anything on shutdown.
func TestCrashRecoveryEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skip in -short")
	}
	bin := buildStorageBinary(t)
	dir := t.TempDir()
	port := freePort(t)

	// First boot.
	proc := startStorage(t, bin, dir, port)
	waitHealthy(t, port)
	// Create key via OCC expected=0, then update expected=1.
	post(t, port, "occ", "crash-key", map[string]any{
		"expectedVersion": 0, "value": "first", "requestId": "r1",
	})
	post(t, port, "occ", "crash-key", map[string]any{
		"expectedVersion": 1, "value": "second", "requestId": "r2",
	})

	// Hard kill (no graceful shutdown path). flock releases on process death.
	if err := proc.Process.Kill(); err != nil {
		t.Fatalf("kill: %v", err)
	}
	_, _ = proc.Process.Wait()

	// Second boot, same data-dir.
	proc2 := startStorage(t, bin, dir, port)
	t.Cleanup(func() { _ = proc2.Process.Kill() })
	waitHealthy(t, port)

	// Read back: version 2, value "second".
	val, ver := get(t, port, "crash-key")
	if val != "second" || ver != 2 {
		t.Fatalf("after crash+restart: value=%q version=%d, want second/2", val, ver)
	}
}

// Dedup table also survives the crash: replaying the same requestId after
// restart returns the recorded outcome, not a stale read.
func TestDedupSurvivesCrash(t *testing.T) {
	if testing.Short() {
		t.Skip("skip in -short")
	}
	bin := buildStorageBinary(t)
	dir := t.TempDir()
	port := freePort(t)

	proc := startStorageStrategy(t, bin, dir, port, "baseline")
	waitHealthy(t, port)
	post(t, port, "baseline", "dedup-key", map[string]any{"value": "A", "requestId": "same-id"})

	_ = proc.Process.Kill()
	_, _ = proc.Process.Wait()

	proc2 := startStorageStrategy(t, bin, dir, port, "baseline")
	t.Cleanup(func() { _ = proc2.Process.Kill() })
	waitHealthy(t, port)

	// Retry with the same requestId: must be deduped. We can't observe the
	// Deduped flag from the HTTP body (it's not in the response), but the
	// version must not advance.
	post(t, port, "baseline", "dedup-key", map[string]any{"value": "A", "requestId": "same-id"})
	val, ver := get(t, port, "dedup-key")
	if val != "A" || ver != 1 {
		t.Fatalf("dedup replay: value=%q version=%d, want A/1", val, ver)
	}
}

// 1000 OCC commits land, node is SIGKILL'd, restart replays them all with
// correct per-key version monotonicity. Plan test #4.
func TestCrashRecoveryManyWrites(t *testing.T) {
	if testing.Short() {
		t.Skip("skip in -short")
	}
	bin := buildStorageBinary(t)
	dir := t.TempDir()
	port := freePort(t)

	proc := startStorage(t, bin, dir, port)
	waitHealthy(t, port)

	const writes = 1000
	// 25 keys, each bumped 40 times → 1000 total writes with interleaved keys,
	// so replay must track per-key versions, not a single global counter.
	keys := make([]string, 25)
	for i := range keys {
		keys[i] = fmt.Sprintf("k%02d", i)
	}
	perKeyVersion := make(map[string]int, len(keys))
	for i := 0; i < writes; i++ {
		k := keys[i%len(keys)]
		perKeyVersion[k]++
		post(t, port, "occ", k, map[string]any{
			"expectedVersion": perKeyVersion[k] - 1,
			"value":           fmt.Sprintf("v-%d", perKeyVersion[k]),
			"requestId":       fmt.Sprintf("%s-r%d", k, perKeyVersion[k]),
		})
	}

	_ = proc.Process.Kill()
	_, _ = proc.Process.Wait()

	proc2 := startStorage(t, bin, dir, port)
	t.Cleanup(func() { _ = proc2.Process.Kill() })
	waitHealthy(t, port)

	for k, wantVer := range perKeyVersion {
		val, ver := get(t, port, k)
		if ver != uint64(wantVer) || val != fmt.Sprintf("v-%d", wantVer) {
			t.Errorf("%s after replay: value=%q version=%d, want v-%d / %d", k, val, ver, wantVer, wantVer)
		}
	}
}

// docs/api.md §1.1: a requestId reused on a commit with a different (key,
// value) must be rejected with HTTP 400. End-to-end test against the live
// node so we exercise the handler's commitError mapping.
func TestReusedRequestIdDifferentPayloadReturns400(t *testing.T) {
	if testing.Short() {
		t.Skip("skip in -short")
	}
	bin := buildStorageBinary(t)
	dir := t.TempDir()
	port := freePort(t)

	proc := startStorageStrategy(t, bin, dir, port, "baseline")
	t.Cleanup(func() { _ = proc.Process.Kill() })
	waitHealthy(t, port)

	// First commit records (k=x, value=A, requestId=same).
	post(t, port, "baseline", "x", map[string]any{"value": "A", "requestId": "same"})

	// Second commit, same requestId, DIFFERENT value → must be 400.
	body, _ := json.Marshal(map[string]any{"value": "B", "requestId": "same"})
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/kv/x/put", port), "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d, want 400", resp.StatusCode)
	}
	raw, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(raw, []byte("requestId reused with a different request")) {
		t.Errorf("body %q missing §1.1 error string", raw)
	}
	// And the original value is unchanged.
	val, ver := get(t, port, "x")
	if val != "A" || ver != 1 {
		t.Errorf("after rejected retry: value=%q version=%d, want A/1", val, ver)
	}
}

// Shared infrastructure.

func buildStorageBinary(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "storage")
	cmd := exec.Command("go", "build", "-race", "-o", out, "./cmd/storage")
	cmd.Dir = repoRoot(t)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, b)
	}
	return out
}

func startStorage(t *testing.T, bin, dir string, port int) *exec.Cmd {
	t.Helper()
	return startStorageStrategy(t, bin, dir, port, "occ")
}

func startStorageStrategy(t *testing.T, bin, dir string, port int, strategy string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(bin,
		"--strategy", strategy,
		"--node-id", "node-1",
		"--port", fmt.Sprint(port),
		"--data-dir", dir,
	)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	return cmd
}

func waitHealthy(t *testing.T, port int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", port))
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("storage never healthy on :%d", port)
}

func post(t *testing.T, port int, strategy, key string, body map[string]any) {
	t.Helper()
	var path string
	switch strategy {
	case "baseline":
		path = "/kv/" + key + "/put"
	case "occ":
		path = "/kv/" + key + "/commit-occ"
	default:
		t.Fatalf("bad strategy %q", strategy)
	}
	b, _ := json.Marshal(body)
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d%s", port, path), "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("post %s %s: status %d body %s", strategy, key, resp.StatusCode, out)
	}
}

func get(t *testing.T, port int, key string) (string, uint64) {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/kv/%s", port, key))
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Value   string `json:"value"`
		Version uint64 `json:"version"`
	}
	b, _ := io.ReadAll(resp.Body)
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("decode get body %q: %v", b, err)
	}
	return out.Value, out.Version
}

func freePort(t *testing.T) int {
	t.Helper()
	// Classic trick: ask the OS for a free port and close the listener. A
	// race window exists, but these tests run one at a time.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func repoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "env", "GOMOD").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSuffix(strings.TrimSpace(string(out)), "/go.mod")
}
