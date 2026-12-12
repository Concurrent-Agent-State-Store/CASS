"""Identifiers from docs/api.md section 3. The random clientId prefixes every ID."""
import secrets
import threading
from typing import Optional


class IdGen:
    def __init__(self, client_id: Optional[str] = None):
        self.client_id = client_id or secrets.token_hex(4)
        self._lock = threading.Lock()
        self._txn_count = 0

    def agent_id(self, n: int) -> str:
        return "%s-agent-%d" % (self.client_id, n)

    def next_txn_id(self) -> str:
        with self._lock:
            self._txn_count += 1
            return "%s-t%d" % (self.client_id, self._txn_count)


def attempt_id(txn_id: str, n: int) -> str:
    return "%s-a%d" % (txn_id, n)


def request_id(attempt: str) -> str:
    """The single commit of an attempt; a retry of an unknown commit reuses it."""
    return attempt + "-c"
