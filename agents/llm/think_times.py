"""Measured think times: collection, the think-times.json file, and summary statistics."""
import json
import math
import threading
from typing import Dict, List


class ThinkTimes:
    def __init__(self):
        self._ms: List[int] = []
        self._lock = threading.Lock()

    def add(self, ms: int) -> None:
        with self._lock:
            self._ms.append(ms)

    def values(self) -> List[int]:
        with self._lock:
            return list(self._ms)


def percentile(sorted_ms: List[int], p: float) -> int:
    """Nearest-rank percentile of a non-empty ascending list."""
    rank = max(1, math.ceil(p / 100 * len(sorted_ms)))
    return sorted_ms[rank - 1]


def summarize(ms: List[int]) -> Dict[str, int]:
    ordered = sorted(ms)
    return {"min": ordered[0], "p50": percentile(ordered, 50),
            "p95": percentile(ordered, 95), "max": ordered[-1]}


def format_stats(ms: List[int]) -> str:
    if not ms:
        return "think time: no model calls completed"
    stats = summarize(ms)
    rows = "\n".join("  %-3s %6d ms" % (name, stats[name]) for name in ("min", "p50", "p95", "max"))
    return "think time over %d model calls:\n%s" % (len(ms), rows)


def write_json(path: str, ms: List[int]) -> None:
    """A JSON list of milliseconds, the format --think-file loads."""
    with open(path, "w", encoding="utf-8") as f:
        json.dump(ms, f)
        f.write("\n")
