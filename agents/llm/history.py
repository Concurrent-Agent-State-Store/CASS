"""History events in the format of docs/api.md section 5."""
import json
import threading
import time
from typing import Any, Dict

# Fields a caller may set. Everything else on an event is fixed by make_event.
SETTABLE = frozenset((
    "txnId", "attemptId", "agentId", "requestId", "readValue", "readVersion", "proposedValue",
    "committedVersion", "leaseId", "fencingGeneration", "result",
    "thinkMs", "wastedMs", "waitMs", "unavailableMs",
))


def now_ms() -> int:
    return int(time.time() * 1000)


def make_event(event: str, strategy: str, key: str, **fields: Any) -> Dict[str, Any]:
    """Build one history line in docs/api.md section 5.1 order.

    Every field is present: not-applicable fields are null, the four duration
    fields are 0. A field name that is not in the contract raises.
    """
    unknown = set(fields) - SETTABLE
    if unknown:
        raise ValueError("unknown history fields: %s" % ", ".join(sorted(unknown)))
    get = fields.get
    return {
        "ts": now_ms(), "event": event,
        "txnId": get("txnId"), "attemptId": get("attemptId"),
        "agentId": get("agentId"), "requestId": get("requestId"),
        "strategy": strategy, "key": key,
        "readValue": get("readValue"), "readVersion": get("readVersion"),
        "proposedValue": get("proposedValue"), "committedVersion": get("committedVersion"),
        "leaseId": get("leaseId"), "fencingGeneration": get("fencingGeneration"),
        "result": get("result"),
        "thinkMs": get("thinkMs", 0), "wastedMs": get("wastedMs", 0),
        "waitMs": get("waitMs", 0), "unavailableMs": get("unavailableMs", 0),
    }


class HistoryWriter:
    """Appends one JSON object per line; safe to share between agent threads."""

    def __init__(self, path: str):
        self._file = open(path, "w", encoding="utf-8")
        self._lock = threading.Lock()

    def write(self, event: Dict[str, Any]) -> None:
        line = json.dumps(event, separators=(",", ":"))
        with self._lock:
            self._file.write(line + "\n")
            self._file.flush()

    def close(self) -> None:
        with self._lock:
            self._file.close()
