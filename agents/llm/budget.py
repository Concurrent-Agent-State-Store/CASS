"""The hard cap on model calls, shared by all agent threads."""
import threading


class CallBudget:
    def __init__(self, max_calls: int):
        self._max = max_calls
        self._used = 0
        self._lock = threading.Lock()

    def try_acquire(self) -> bool:
        """Reserve one model call. False means the cap is reached."""
        with self._lock:
            if self._used >= self._max:
                return False
            self._used += 1
            return True

    def exhausted(self) -> bool:
        with self._lock:
            return self._used >= self._max

    @property
    def max_calls(self) -> int:
        return self._max

    @property
    def used(self) -> int:
        with self._lock:
            return self._used
