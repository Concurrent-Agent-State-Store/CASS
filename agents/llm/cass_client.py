"""Minimal HTTP client for the CASS API, following docs/api.md section 2.1.

One call is one attempt. The retry policy lives in retry.py, because only the
caller knows whether a failed request was a commit.
"""
import http.client
import json
import re
from typing import Any, Dict, List, Optional, Tuple
from urllib.parse import urlsplit

MAX_HOPS = 3
MAX_RESPONSE_BYTES = 1 << 20
_KEY_RE = re.compile(r"^[A-Za-z0-9_.:-]{1,128}$")


class NotSent(Exception):
    """The connection failed before the request went out, so nothing happened."""


class Unknown(Exception):
    """The request may have been processed: 5xx, timeout, or a dropped connection."""


class BadRequest(Exception):
    """400, another 4xx, or a protocol violation. A bug: do not retry."""


class StrategyMismatch(Exception):
    """A node runs a different strategy than this client."""


def valid_key(key: str) -> bool:
    return key not in (".", "..") and _KEY_RE.fullmatch(key) is not None  # not match: "$" also accepts a trailing newline


def kv_path(key: str, suffix: str = "") -> str:
    """Validate the key client-side: URL cleaning would rewrite '.' and '..'."""
    if not valid_key(key):
        raise ValueError("invalid key %r" % key)
    return "/kv/%s%s" % (key, suffix)


def _split_base(base: str) -> Tuple[str, int]:
    parts = urlsplit(base if "://" in base else "http://" + base)
    if parts.scheme != "http" or not parts.hostname:
        raise ValueError("node address must be http://host:port, got %r" % base)
    return parts.hostname, parts.port or 80


class CassClient:
    """Talks to one node at a time; rotate() moves on to the next one."""

    def __init__(self, bases: List[str], start: int = 0, timeout_s: float = 10.0):
        for base in bases:
            _split_base(base)
        self._bases = list(bases)
        self._index = start % len(self._bases)
        self._timeout_s = timeout_s

    def rotate(self) -> None:
        self._index = (self._index + 1) % len(self._bases)

    def request(self, method: str, path: str, body: Optional[dict] = None) -> Dict[str, Any]:
        """Send one request and return the 200 JSON body, following 421 redirects.

        Raises NotSent, Unknown or BadRequest.
        """
        base = self._bases[self._index]
        for _ in range(MAX_HOPS + 1):
            status, owner, payload = self._once(base, method, path, body)
            if status == 421:
                if not owner:
                    raise BadRequest("421 without an X-Owner header")
                base = owner
                _split_base(base)
                continue
            return self._interpret(status, payload)
        raise BadRequest("more than %d 421 redirects" % MAX_HOPS)

    def _once(self, base: str, method: str, path: str, body: Optional[dict]) -> Tuple[int, Optional[str], bytes]:
        host, port = _split_base(base)
        conn = http.client.HTTPConnection(host, port, timeout=self._timeout_s)
        try:
            try:
                conn.connect()
            except OSError as exc:
                raise NotSent("cannot connect to %s: %s" % (base, exc)) from exc
            data = None if body is None else json.dumps(body).encode()
            headers = {"Content-Type": "application/json"} if data is not None else {}
            try:
                conn.request(method, path, body=data, headers=headers)
                resp = conn.getresponse()
                payload = resp.read(MAX_RESPONSE_BYTES)
            except (OSError, http.client.HTTPException) as exc:
                raise Unknown("no response from %s: %s" % (base, exc)) from exc
            return resp.status, resp.getheader("X-Owner"), payload
        finally:
            conn.close()

    @staticmethod
    def _interpret(status: int, payload: bytes) -> Dict[str, Any]:
        if status >= 500:
            raise Unknown("server error %d" % status)
        if status != 200:
            raise BadRequest("HTTP %d: %s" % (status, _error_text(payload)))
        try:
            parsed = json.loads(payload)
        except ValueError as exc:
            raise Unknown("response is not JSON") from exc
        if not isinstance(parsed, dict):
            raise Unknown("response is not a JSON object")
        return parsed


def _error_text(payload: bytes) -> str:
    try:
        return str(json.loads(payload).get("error", ""))[:200]
    except (ValueError, AttributeError):
        return ""


def check_nodes(bases: List[str], strategy: str, timeout_s: float = 5.0) -> None:
    """Startup check (docs/api.md 2.2): every node must run this client's strategy."""
    for base in bases:
        health = CassClient([base], timeout_s=timeout_s).request("GET", "/healthz")
        if health.get("strategy") != strategy:
            raise StrategyMismatch("node %s runs strategy %r, this client runs %r"
                                   % (base, health.get("strategy"), strategy))
