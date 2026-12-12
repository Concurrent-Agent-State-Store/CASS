"""One LLM agent: read the counter, ask the model for the next value, commit it.

Follows docs/api.md: IDs from section 3, status handling from 2.1, events from 5.
"""
import itertools
import random
import threading
import time
from collections import Counter
from dataclasses import dataclass, field
from typing import Any, Callable, Dict, List, Optional

import ids
from budget import CallBudget
from cass_client import BadRequest, CassClient, kv_path
from history import HistoryWriter, make_event
from ids import IdGen
from llm_client import LLMClient
from prompt import build_messages, counter_value, extract_answer, is_expected
from retry import Backoff, RetryTimeout, retry_call
from think_times import ThinkTimes

COMMIT_SUFFIX = {"baseline": "/put", "occ": "/commit-occ"}


@dataclass
class Shared:
    """Everything the agent threads of one run share."""
    strategy: str
    keys: List[str]
    history: HistoryWriter
    llm: LLMClient
    budget: CallBudget
    think_times: ThinkTimes
    ids: IdGen
    txns_per_agent: int
    stop: threading.Event = field(default_factory=threading.Event)
    retry_timeout_s: float = 60.0
    backoff: Backoff = field(default_factory=Backoff)


@dataclass
class Stats:
    committed: Counter = field(default_factory=Counter)
    conflicts: int = 0
    abandoned: int = 0


@dataclass
class Attempt:
    attempt_id: str
    request_id: str
    read_value: Optional[str] = None
    read_version: Optional[int] = None
    proposed: Optional[str] = None
    think_ms: int = 0
    commit_sent: bool = False  # the requestId is only reported once a commit exists


@dataclass
class Txn:
    txn_id: str
    key: str
    unavailable_ms: int = 0
    attempt: Optional[Attempt] = None


class _Abandon(Exception):
    """This transaction gives up; the agent carries on with the next one."""


class Agent:
    def __init__(self, agent_id: str, client: CassClient, shared: Shared):
        self.agent_id = agent_id
        self.client = client
        self.sh = shared
        self.stats = Stats()
        self.error: Optional[Exception] = None

    def run(self) -> None:
        """Run the loop. A fatal error stops this agent and is kept in self.error."""
        rng = random.Random()
        try:
            for _ in range(self.sh.txns_per_agent):
                if self.sh.stop.is_set() or self.sh.budget.exhausted():
                    break
                self._txn(rng.choice(self.sh.keys))
        except Exception as exc:
            self.error = exc

    def _txn(self, key: str) -> None:
        txn = Txn(self.sh.ids.next_txn_id(), key)
        try:
            self._attempts(txn)
        except _Abandon:
            self._abandon(txn)
            return
        except Exception:
            self._abandon(txn)
            raise
        self.stats.committed[key] += 1
        self._emit("txn_done", txn, unavailableMs=txn.unavailable_ms)

    def _attempts(self, txn: Txn) -> None:
        """Repeat read, think, commit until a commit lands. Conflicts start over."""
        for n in itertools.count(1):
            attempt = ids.attempt_id(txn.txn_id, n)
            txn.attempt = Attempt(attempt, ids.request_id(attempt))
            self._read(txn, txn.attempt)
            self._think(txn.attempt)
            if self._commit(txn, txn.attempt) == "committed":
                return

    def _read(self, txn: Txn, att: Attempt) -> None:
        self._emit("read_invoke", txn)
        got = self._call(txn, lambda: self.client.request("GET", kv_path(txn.key)))
        value, version = got.get("value"), got.get("version")
        if not isinstance(value, str) or not isinstance(version, int):
            raise BadRequest("malformed GET response")
        att.read_value, att.read_version = value, version
        self._emit("read_ok", txn)

    def _think(self, att: Attempt) -> None:
        """Ask the model. Anything but exactly readValue + 1 abandons the txn."""
        current = counter_value(att.read_value or "")
        if not self.sh.budget.try_acquire():
            raise _Abandon("model call cap reached")
        started = time.monotonic()
        text = self.sh.llm.complete(build_messages(current))
        att.think_ms = int((time.monotonic() - started) * 1000)
        self.sh.think_times.add(att.think_ms)
        att.proposed = extract_answer(text)
        if not is_expected(att.proposed, current + 1):
            raise _Abandon("model answered something other than readValue + 1")

    def _commit(self, txn: Txn, att: Attempt) -> str:
        att.commit_sent = True
        self._emit("commit_invoke", txn)
        path = kv_path(txn.key, COMMIT_SUFFIX[self.sh.strategy])
        body: Dict[str, Any] = {"value": att.proposed, "requestId": att.request_id}
        if self.sh.strategy == "occ":
            body["expectedVersion"] = att.read_version
        unknown_logged = False

        def on_unknown() -> None:
            nonlocal unknown_logged
            if not unknown_logged:
                unknown_logged = True
                self._emit("commit_unknown", txn)

        resp = self._call(txn, lambda: self.client.request("POST", path, body), on_unknown)
        return self._record_outcome(txn, att, resp)

    def _record_outcome(self, txn: Txn, att: Attempt, resp: Dict[str, Any]) -> str:
        result, version = resp.get("result"), resp.get("version")
        if result == "committed" and isinstance(version, int):
            self._emit("commit_ok", txn, result=result, committedVersion=version)
        elif result == "conflict" and self.sh.strategy == "occ":
            self.stats.conflicts += 1
            self._emit("commit_conflict", txn, result=result, wastedMs=att.think_ms)
        elif result == "rejected":
            self._emit("commit_rejected", txn, result=result, wastedMs=att.think_ms)
            raise BadRequest("commit rejected: does the node run another strategy?")
        else:
            raise BadRequest("unexpected commit response %.100r" % (resp,))
        return result

    def _call(self, txn: Txn, fn: Callable[[], Dict[str, Any]],
              on_unknown: Optional[Callable[[], None]] = None) -> Dict[str, Any]:
        """Run one request with retries; the retry time counts as unavailableMs."""
        try:
            result, unavailable_ms = retry_call(
                fn, self.sh.retry_timeout_s, self.sh.backoff, on_unknown, self.client.rotate)
        except RetryTimeout as exc:
            txn.unavailable_ms += exc.unavailable_ms
            raise _Abandon("node unreachable for %d ms" % exc.unavailable_ms) from exc
        txn.unavailable_ms += unavailable_ms
        return result

    def _abandon(self, txn: Txn) -> None:
        att = txn.attempt
        thrown_away = 0 if att is None or att.commit_sent else att.think_ms
        self.stats.abandoned += 1
        self._emit("txn_abandoned", txn, wastedMs=thrown_away, unavailableMs=txn.unavailable_ms)

    def _emit(self, event: str, txn: Txn, **extra: Any) -> None:
        fields: Dict[str, Any] = {"txnId": txn.txn_id, "agentId": self.agent_id}
        att = txn.attempt
        if att is not None:
            fields.update(
                attemptId=att.attempt_id, readValue=att.read_value, readVersion=att.read_version,
                proposedValue=att.proposed, thinkMs=att.think_ms,
                requestId=att.request_id if att.commit_sent else None)
        fields.update(extra)
        self.sh.history.write(make_event(event, self.sh.strategy, txn.key, **fields))
