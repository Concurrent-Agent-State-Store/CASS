#!/usr/bin/env python3
"""Measure client-to-storage HTTP round-trip time (issue #12, part E).

Run it ON the machine doing the measuring, against a node that is otherwise
idle. The point is to compare the same node over loopback and over the VPC:

  # on the storage instance
  python3 -I measure_rtt.py 127.0.0.1 8081 --n 2000
  # on the workload instance, same node
  python3 -I measure_rtt.py <storage private ip> 8081 --n 2000

Method matters more than it looks. With --method httpclient (Python's
http.client) the client's own per-request overhead is about 0.16 ms, which is
larger than the loopback-to-VPC difference being measured and hides it almost
completely: it reported 0.235 ms loopback against 0.240 ms over the VPC, a
difference of 2%. The default --method socket reuses one connection, sends
pre-encoded request bytes and sets TCP_NODELAY, leaving syscall, wire and
server handler time. That reported 0.073 ms against 0.161 ms for the same
pair, a ratio of 2.1x, repeatable to within 0.01 ms over three repeats.

Both are kept because the gap between them is the lesson: a measurement whose
own overhead exceeds the effect will report no effect.
"""
import argparse
import socket
import sys
import time


def bench_socket(host, port, n, warmup):
    req = b"GET /healthz HTTP/1.1\r\nHost: h\r\nConnection: keep-alive\r\n\r\n"
    s = socket.create_connection((host, port), timeout=5)
    s.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)

    def one():
        s.sendall(req)
        buf = b""
        while b"\r\n\r\n" not in buf:
            chunk = s.recv(4096)
            if not chunk:
                raise ConnectionError("node closed the connection")
            buf += chunk
        head, _, rest = buf.partition(b"\r\n\r\n")
        length = 0
        for line in head.split(b"\r\n"):
            if line.lower().startswith(b"content-length:"):
                length = int(line.split(b":")[1])
        while len(rest) < length:
            rest += s.recv(4096)

    for _ in range(warmup):
        one()
    out = []
    for _ in range(n):
        t = time.perf_counter_ns()
        one()
        out.append((time.perf_counter_ns() - t) / 1e6)
    s.close()
    return out


def bench_httpclient(host, port, n, warmup):
    import http.client
    c = http.client.HTTPConnection(host, port, timeout=5)
    for _ in range(warmup):
        c.request("GET", "/healthz")
        c.getresponse().read()
    out = []
    for _ in range(n):
        t = time.perf_counter_ns()
        c.request("GET", "/healthz")
        c.getresponse().read()
        out.append((time.perf_counter_ns() - t) / 1e6)
    c.close()
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("host")
    ap.add_argument("port", type=int)
    ap.add_argument("--n", type=int, default=2000)
    ap.add_argument("--warmup", type=int, default=50)
    ap.add_argument("--method", choices=("socket", "httpclient"), default="socket")
    ap.add_argument("--repeats", type=int, default=1)
    a = ap.parse_args()
    fn = bench_socket if a.method == "socket" else bench_httpclient
    for r in range(a.repeats):
        v = sorted(fn(a.host, a.port, a.n, a.warmup))
        print(f"{a.method:11} {a.host}:{a.port}  n={len(v)} "
              f"min={v[0]:.4f} p50={v[len(v)//2]:.4f} p99={v[int(len(v)*0.99)]:.4f} "
              f"max={v[-1]:.4f} mean={sum(v)/len(v):.4f} ms")
    return 0


if __name__ == "__main__":
    sys.exit(main())
