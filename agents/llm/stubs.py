"""Test doubles: an OpenAI-compatible LLM stub, an in-memory CASS node with
fault injection, and a launcher for the Go mock server."""
import json
import re
import shutil
import socket
import subprocess
import tempfile
import threading
import time
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Callable, Dict, List, Optional, Tuple

REPO_ROOT = Path(__file__).resolve().parents[2]


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


class _Quiet(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass


class _Stub:
    """Runs a ThreadingHTTPServer on an ephemeral port in a daemon thread."""

    def _serve(self, handler_cls) -> None:
        self._httpd = ThreadingHTTPServer(("127.0.0.1", 0), handler_cls)
        self._httpd.daemon_threads = True
        self.port = self._httpd.server_address[1]
        self._thread = threading.Thread(target=self._httpd.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True)

    def start(self):
        self._thread.start()
        return self

    def stop(self) -> None:
        self._httpd.shutdown()
        self._httpd.server_close()


def default_answer(user_text: str, call_no: int) -> str:
    current = int(re.search(r"holds the integer (-?\d+)", user_text).group(1))
    return "The counter is %d, so the next value is %d.\nANSWER: %d" % (current, current + 1, current + 1)


class FakeLLM(_Stub):
    """OpenAI-compatible /chat/completions. answer_fn(user_text, call_no) -> content."""

    def __init__(self, answer_fn: Optional[Callable[[str, int], str]] = None,
                 delay_s: float = 0.0, status: int = 200):
        self.answer_fn = answer_fn or default_answer
        self.delay_s = delay_s
        self.status = status
        self.calls = 0
        self.auth_headers: List[Optional[str]] = []
        self.paths: List[str] = []
        self._lock = threading.Lock()
        fake = self

        class Handler(_Quiet):
            def do_POST(self):
                length = int(self.headers.get("Content-Length", 0))
                payload = json.loads(self.rfile.read(length))
                with fake._lock:
                    fake.calls += 1
                    call_no = fake.calls
                    fake.auth_headers.append(self.headers.get("Authorization"))
                    fake.paths.append(self.path)
                time.sleep(fake.delay_s)
                if fake.status != 200:
                    self.send_response(fake.status)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                    return
                content = fake.answer_fn(payload["messages"][-1]["content"], call_no)
                body = json.dumps({"choices": [{"message": {"role": "assistant", "content": content}}]}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

        self._serve(Handler)

    @property
    def url(self) -> str:
        return "http://127.0.0.1:%d/v1" % self.port


Reply = Optional[Tuple[int, Dict[str, str], dict]]  # None drops the connection


class FakeCass(_Stub):
    """Scriptable CASS node. handler(method, path, body) -> (status, headers, json) or None."""

    def __init__(self, handler: Optional[Callable[[str, str, Optional[dict]], Reply]] = None,
                 strategy: str = "occ"):
        self.strategy = strategy
        self.requests: List[Tuple[str, str, Optional[dict]]] = []
        self._handler = handler or self.handle
        self._lock = threading.Lock()
        fake = self

        class Handler(_Quiet):
            def _serve_one(self):
                length = int(self.headers.get("Content-Length", 0))
                body = json.loads(self.rfile.read(length)) if length else None
                with fake._lock:
                    fake.requests.append((self.command, self.path, body))
                    if self.path == "/healthz":
                        reply = (200, {}, {"nodeId": "fake", "strategy": fake.strategy, "epoch": 1})
                    else:
                        reply = fake._handler(self.command, self.path, body)
                if reply is None:
                    self.close_connection = True
                    self.connection.shutdown(socket.SHUT_RDWR)
                    return
                status, headers, payload = reply
                data = json.dumps(payload).encode()
                self.send_response(status)
                for name, value in headers.items():
                    self.send_header(name, value)
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            do_GET = do_POST = do_DELETE = _serve_one

        self._serve(Handler)

    def handle(self, method: str, path: str, body: Optional[dict]) -> Reply:
        return 404, {}, {"error": "no handler"}

    @property
    def base(self) -> str:
        return "http://127.0.0.1:%d" % self.port

    def commit_bodies(self) -> List[dict]:
        return [b for m, p, b in self.requests if m == "POST" and b is not None]


class MemoryCass(FakeCass):
    """In-memory single-key baseline/OCC node with dedup and one-shot faults.

    Each commit pops one fault: "500" (not applied), "400", "drop" (applied, response
    lost), "conflict" (another writer bumps the counter first), or None (no fault).
    """

    def __init__(self, strategy: str = "occ", faults: Optional[List[Optional[str]]] = None):
        self.value, self.version = "", 0
        self.dedup: Dict[str, dict] = {}
        self.faults = list(faults or [])
        super().__init__(strategy=strategy)

    def handle(self, method: str, path: str, body: Optional[dict]) -> Reply:
        if method == "GET":
            return 200, {}, {"value": self.value, "version": self.version}
        fault = self.faults.pop(0) if self.faults else None
        if fault == "500":
            return 500, {}, {"error": "boom"}
        if fault == "400":
            return 400, {}, {"error": "bad request"}
        if fault == "conflict":
            self.value, self.version = str(int(self.value or 0) + 1), self.version + 1
        resp = self._apply(body)
        return None if fault == "drop" else (200, {}, resp)

    def _apply(self, body: dict) -> dict:
        if body["requestId"] in self.dedup:
            return self.dedup[body["requestId"]]
        if "expectedVersion" in body and body["expectedVersion"] != self.version:
            return {"result": "conflict", "version": self.version}
        self.value, self.version = body["value"], self.version + 1
        resp = {"result": "committed", "version": self.version}
        self.dedup[body["requestId"]] = resp
        return resp


class GoMock:
    """Builds and runs cmd/mockserver on an ephemeral port."""

    _tmpdir: Optional[str] = None
    _binary: Optional[str] = None

    @staticmethod
    def available() -> bool:
        return shutil.which("go") is not None

    @classmethod
    def build(cls) -> None:
        cls._tmpdir = tempfile.mkdtemp(prefix="cass-mock-")
        cls._binary = str(Path(cls._tmpdir) / "mockserver")
        subprocess.run(["go", "build", "-o", cls._binary, "./cmd/mockserver"],
                       cwd=str(REPO_ROOT), check=True, timeout=300)

    @classmethod
    def cleanup(cls) -> None:
        if cls._tmpdir:
            shutil.rmtree(cls._tmpdir, ignore_errors=True)

    def __init__(self, strategy: str):
        self.port = free_port()
        self.base = "http://127.0.0.1:%d" % self.port
        self._proc = subprocess.Popen(
            [self._binary, "--strategy", strategy, "--port", str(self.port)],
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    def wait_ready(self, timeout_s: float = 10.0) -> "GoMock":
        deadline = time.monotonic() + timeout_s
        while time.monotonic() < deadline:
            try:
                urllib.request.urlopen(self.base + "/healthz", timeout=1).read()
                return self
            except OSError:
                time.sleep(0.05)
        raise RuntimeError("mock server did not start")

    def stop(self) -> None:
        self._proc.terminate()
        self._proc.wait(timeout=10)
