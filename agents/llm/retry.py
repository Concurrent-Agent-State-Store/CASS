"""Retry loop for requests that failed because a node was unreachable or unsure."""
import time
from dataclasses import dataclass
from typing import Callable, Optional, Tuple, TypeVar

from cass_client import NotSent, Unknown

T = TypeVar("T")


class RetryTimeout(Exception):
    """The node stayed unreachable for the whole retry window."""

    def __init__(self, message: str, unavailable_ms: int):
        super().__init__(message)
        self.unavailable_ms = unavailable_ms


@dataclass(frozen=True)
class Backoff:
    base_s: float = 0.1
    cap_s: float = 2.0


def retry_call(fn: Callable[[], T], timeout_s: float, backoff: Backoff,
               on_unknown: Optional[Callable[[], None]] = None,
               on_retry: Optional[Callable[[], None]] = None) -> Tuple[T, int]:
    """Call fn until it returns, retrying on NotSent and Unknown with backoff.

    Returns (result, unavailable_ms): the time from the first failure to the
    success, 0 if the first call worked. on_unknown fires on every Unknown
    failure (the caller decides whether to log it once); on_retry fires before
    each new try (used to rotate to another node). Raises RetryTimeout once the
    failures have lasted timeout_s; the exception carries the time spent.
    """
    first_failure: Optional[float] = None
    delay = backoff.base_s
    while True:
        try:
            result = fn()
        except (NotSent, Unknown) as exc:
            now = time.monotonic()
            if first_failure is None:
                first_failure = now
            if isinstance(exc, Unknown) and on_unknown:
                on_unknown()
            if now - first_failure >= timeout_s:
                raise RetryTimeout(str(exc), int((now - first_failure) * 1000)) from exc
            time.sleep(delay)
            delay = min(delay * 2, backoff.cap_s)
            if on_retry:
                on_retry()
            continue
        elapsed = 0 if first_failure is None else int((time.monotonic() - first_failure) * 1000)
        return result, elapsed
