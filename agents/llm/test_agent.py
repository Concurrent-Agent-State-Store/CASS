import contextlib
import io
import json
import os
import tempfile
import traceback
import unittest
from typing import List, Optional

import run
from agent import Agent, Shared
from budget import CallBudget
from cass_client import BadRequest, CassClient
from history import HistoryWriter
from ids import IdGen
from llm_client import LLMClient, LLMError
from retry import Backoff
from stubs import FakeCass, FakeLLM, MemoryCass
from think_times import ThinkTimes

THINK_DELAY_S = 0.02


def started(test, node):
    node.start()
    test.addCleanup(node.stop)
    return node


def run_case(test, cass, llm, strategy="occ", n_agents=1, txns=1, max_calls=200,
             keys=("k0",), api_key: Optional[str] = None, retry_timeout_s: float = 5.0):
    """Run agents against the stubs; return (events, agents, shared)."""
    tmp = tempfile.TemporaryDirectory()
    test.addCleanup(tmp.cleanup)
    path = os.path.join(tmp.name, "h.jsonl")
    writer = HistoryWriter(path)
    ids = IdGen()
    shared = Shared(
        strategy=strategy, keys=list(keys), history=writer,
        llm=LLMClient(llm.url, "test-model", api_key=api_key, timeout_s=5.0),
        budget=CallBudget(max_calls), think_times=ThinkTimes(), ids=ids, txns_per_agent=txns,
        retry_timeout_s=retry_timeout_s, backoff=Backoff(0.01, 0.02))
    agents = [Agent(ids.agent_id(i + 1), CassClient([cass.base], timeout_s=2.0), shared)
              for i in range(n_agents)]
    run.run_agents(agents, shared.stop)
    writer.close()
    with open(path, encoding="utf-8") as f:
        events = [json.loads(line) for line in f.read().splitlines()]
    return events, agents, shared


def kinds(events) -> List[str]:
    return [e["event"] for e in events]


class HappyPathTest(unittest.TestCase):
    def setUp(self):
        self.llm = started(self, FakeLLM(delay_s=THINK_DELAY_S))

    def test_baseline_txn_reads_thinks_then_puts(self):
        cass = started(self, MemoryCass("baseline"))
        events, agents, _ = run_case(self, cass, self.llm, strategy="baseline")
        self.assertEqual(kinds(events), ["read_invoke", "read_ok", "commit_invoke", "commit_ok", "txn_done"])
        method, path, body = cass.requests[-1]
        self.assertEqual((method, path), ("POST", "/kv/k0/put"))
        self.assertEqual(set(body), {"value", "requestId"})
        self.assertEqual(body["value"], "1")
        self.assertEqual(cass.value, "1")
        self.assertEqual(agents[0].stats.committed["k0"], 1)

    def test_occ_commit_carries_the_version_that_was_read(self):
        cass = started(self, MemoryCass("occ"))
        run_case(self, cass, self.llm, txns=2)
        commits = [(p, b) for m, p, b in cass.requests if m == "POST"]
        self.assertEqual([p for p, _ in commits], ["/kv/k0/commit-occ"] * 2)
        self.assertEqual([(b["expectedVersion"], b["value"]) for _, b in commits], [(0, "1"), (1, "2")])

    def test_event_fields_for_a_committed_attempt(self):
        cass = started(self, MemoryCass("occ"))
        events, _, shared = run_case(self, cass, self.llm)
        by_kind = {e["event"]: e for e in events}
        invoke, ok, done = by_kind["commit_invoke"], by_kind["commit_ok"], by_kind["txn_done"]
        self.assertEqual((invoke["readValue"], invoke["readVersion"], invoke["proposedValue"]), ("", 0, "1"))
        self.assertGreaterEqual(invoke["thinkMs"], 15)
        self.assertEqual(ok["committedVersion"], 1)
        self.assertEqual(ok["result"], "committed")
        self.assertEqual(ok["requestId"], invoke["requestId"])
        self.assertEqual((done["waitMs"], done["unavailableMs"]), (0, 0))
        self.assertEqual(shared.think_times.values(), [invoke["thinkMs"]])

    def test_ids_follow_the_contract_format(self):
        cass = started(self, MemoryCass("occ"))
        events, agents, shared = run_case(self, cass, self.llm, txns=2)
        cid = shared.ids.client_id
        self.assertRegex(cid, r"^[0-9a-f]{4,}$")
        for e in events:
            self.assertEqual(e["agentId"], cid + "-agent-1")
            self.assertRegex(e["txnId"], r"^%s-t\d+$" % cid)
            self.assertRegex(e["attemptId"], r"^%s-t\d+-a\d+$" % cid)
        for e in events:
            if e["event"].startswith("commit_") or e["event"] == "txn_done":
                self.assertEqual(e["requestId"], e["attemptId"] + "-c")
        self.assertEqual({e["txnId"] for e in events}, {cid + "-t1", cid + "-t2"})

    def test_every_event_line_carries_every_api_field(self):
        cass = started(self, MemoryCass("occ", faults=["conflict", "500"]))
        events, _, _ = run_case(self, cass, self.llm)
        self.assertGreater(len(events), 8)
        for e in events:
            self.assertEqual(len(e), 19)
            for name in ("ts", "event", "txnId", "attemptId", "agentId", "requestId", "strategy", "key",
                         "readValue", "readVersion", "proposedValue", "committedVersion", "leaseId",
                         "fencingGeneration", "result", "thinkMs", "wastedMs", "waitMs", "unavailableMs"):
                self.assertIn(name, e)
            self.assertIsNone(e["leaseId"])
            self.assertIsNone(e["fencingGeneration"])


class OccConflictTest(unittest.TestCase):
    def test_conflict_rereads_and_asks_the_model_again(self):
        llm = started(self, FakeLLM(delay_s=THINK_DELAY_S))
        cass = started(self, MemoryCass("occ", faults=["conflict"]))
        events, agents, _ = run_case(self, cass, llm)
        self.assertEqual(kinds(events), [
            "read_invoke", "read_ok", "commit_invoke", "commit_conflict",
            "read_invoke", "read_ok", "commit_invoke", "commit_ok", "txn_done"])
        conflict = events[3]
        self.assertEqual(conflict["result"], "conflict")
        self.assertEqual(conflict["wastedMs"], conflict["thinkMs"])
        self.assertGreater(conflict["wastedMs"], 0)
        self.assertEqual(events[3]["attemptId"].rsplit("-a", 1)[1], "1")
        self.assertEqual(events[7]["attemptId"].rsplit("-a", 1)[1], "2")
        self.assertNotEqual(events[3]["requestId"], events[7]["requestId"])
        self.assertEqual(llm.calls, 2)
        self.assertEqual(cass.value, "2")
        self.assertEqual(agents[0].stats.conflicts, 1)


class UnknownOutcomeTest(unittest.TestCase):
    def setUp(self):
        self.llm = started(self, FakeLLM(delay_s=THINK_DELAY_S))

    def test_5xx_is_unknown_then_retried_with_the_same_request_id(self):
        cass = started(self, MemoryCass("baseline", faults=["500"]))
        events, _, _ = run_case(self, cass, self.llm, strategy="baseline")
        self.assertEqual(kinds(events), [
            "read_invoke", "read_ok", "commit_invoke", "commit_unknown", "commit_ok", "txn_done"])
        ids = [b["requestId"] for b in cass.commit_bodies()]
        self.assertEqual(len(ids), 2)
        self.assertEqual(ids[0], ids[1])
        self.assertGreater(events[-1]["unavailableMs"], 0)
        self.assertEqual(self.llm.calls, 1)

    def test_lost_response_resolves_to_the_original_result_not_a_conflict(self):
        cass = started(self, MemoryCass("occ", faults=["drop"]))
        events, _, _ = run_case(self, cass, self.llm)
        self.assertEqual(kinds(events)[2:], ["commit_invoke", "commit_unknown", "commit_ok", "txn_done"])
        self.assertEqual((cass.value, cass.version), ("1", 1))
        self.assertEqual(len(cass.commit_bodies()), 2)

    def test_retry_timeout_abandons_the_txn(self):
        cass = started(self, MemoryCass("baseline", faults=["500"] * 1000))
        events, agents, _ = run_case(self, cass, self.llm, strategy="baseline", txns=1,
                                     retry_timeout_s=0.1)
        self.assertEqual(kinds(events)[-2:], ["commit_unknown", "txn_abandoned"])
        self.assertEqual(events[-1]["wastedMs"], 0)  # the commit may have applied
        self.assertGreater(events[-1]["unavailableMs"], 0)
        self.assertEqual(agents[0].stats.abandoned, 1)

    def test_400_on_commit_fails_loudly_and_stops_the_agent(self):
        cass = started(self, MemoryCass("occ", faults=["400"]))
        events, agents, _ = run_case(self, cass, self.llm, txns=3)
        self.assertIsInstance(agents[0].error, BadRequest)
        self.assertEqual(kinds(events)[-1], "txn_abandoned")
        self.assertEqual(len({e["txnId"] for e in events}), 1)


class CheckerCompatibilityTest(unittest.TestCase):
    BAD_ANSWERS = [
        "ANSWER: 7",
        "ANSWER: one",
        "ANSWER: 1.0",
        "ANSWER: 01",
        "I think it is 1",
        "",
    ]

    def test_an_answer_other_than_read_plus_one_is_abandoned_not_committed(self):
        for text in self.BAD_ANSWERS:
            with self.subTest(answer=text):
                llm = started(self, FakeLLM(answer_fn=lambda u, n, t=text: t, delay_s=THINK_DELAY_S))
                cass = started(self, MemoryCass("occ"))
                events, agents, shared = run_case(self, cass, llm, txns=2)
                self.assertEqual(kinds(events), ["read_invoke", "read_ok", "txn_abandoned"] * 2)
                self.assertEqual(cass.commit_bodies(), [])
                bad = events[2]
                self.assertEqual(bad["proposedValue"], text.split("ANSWER:")[-1].strip() or text.strip())
                self.assertEqual((bad["readValue"], bad["readVersion"]), ("", 0))
                self.assertIsNone(bad["result"])
                self.assertGreaterEqual(bad["thinkMs"], 15)
                self.assertEqual(bad["wastedMs"], bad["thinkMs"])
                self.assertEqual(len(shared.think_times.values()), 2)
                self.assertEqual(agents[0].stats.abandoned, 2)
                self.assertIsNone(agents[0].error)

    def test_a_correct_answer_after_a_bad_one_still_commits(self):
        def flaky(user, n):
            return "ANSWER: 99" if n == 1 else "ANSWER: 1"

        llm = started(self, FakeLLM(answer_fn=flaky))
        cass = started(self, MemoryCass("baseline"))
        events, _, _ = run_case(self, cass, llm, strategy="baseline", txns=2)
        self.assertEqual(kinds(events).count("txn_abandoned"), 1)
        self.assertEqual(kinds(events).count("txn_done"), 1)
        self.assertEqual(cass.value, "1")

    def test_logged_bad_answer_is_truncated(self):
        llm = started(self, FakeLLM(answer_fn=lambda u, n: "ANSWER: " + "9" * 5000))
        cass = started(self, MemoryCass("occ"))
        events, _, _ = run_case(self, cass, llm)
        self.assertEqual(len(events[-1]["proposedValue"]), 200)


class CallCapTest(unittest.TestCase):
    def test_cap_is_hard_for_one_agent(self):
        llm = started(self, FakeLLM())
        cass = started(self, MemoryCass("baseline"))
        events, agents, shared = run_case(self, cass, llm, strategy="baseline", txns=50, max_calls=3)
        self.assertEqual(llm.calls, 3)
        self.assertEqual(kinds(events).count("txn_done"), 3)
        self.assertIsNone(agents[0].error)
        self.assertEqual(shared.budget.used, 3)

    def test_cap_is_shared_across_agent_threads(self):
        llm = started(self, FakeLLM(delay_s=THINK_DELAY_S))
        cass = started(self, MemoryCass("baseline"))
        events, agents, _ = run_case(self, cass, llm, strategy="baseline", n_agents=3, txns=50, max_calls=7)
        self.assertEqual(llm.calls, 7)
        self.assertEqual(kinds(events).count("txn_done"), 7)
        self.assertTrue(all(a.error is None for a in agents))

    def test_txn_that_needs_another_call_after_the_cap_is_abandoned(self):
        llm = started(self, FakeLLM())
        cass = started(self, MemoryCass("occ", faults=["conflict"]))
        events, agents, _ = run_case(self, cass, llm, txns=1, max_calls=1)
        self.assertEqual(llm.calls, 1)
        self.assertEqual(len(cass.commit_bodies()), 1)
        last = events[-1]
        self.assertEqual(last["event"], "txn_abandoned")
        self.assertTrue(last["attemptId"].endswith("-a2"))
        self.assertEqual(last["readValue"], "1")
        self.assertIsNone(last["proposedValue"])
        self.assertEqual(agents[0].stats.abandoned, 1)


class LLMFailureTest(unittest.TestCase):
    def test_model_http_error_is_fatal_for_the_agent(self):
        llm = started(self, FakeLLM(status=500))
        cass = started(self, MemoryCass("occ"))
        events, agents, _ = run_case(self, cass, llm, txns=3, api_key="sk-secret-123")
        self.assertIsInstance(agents[0].error, LLMError)
        self.assertNotIn("sk-secret-123", str(agents[0].error))
        self.assertEqual(kinds(events)[-1], "txn_abandoned")
        self.assertEqual(cass.commit_bodies(), [])
        self.assertEqual(llm.calls, 1)


class ApiKeyTest(unittest.TestCase):
    def test_bearer_header_only_when_a_key_is_set(self):
        llm = started(self, FakeLLM())
        content = [{"role": "user", "content": "The counter holds the integer 1."}]
        LLMClient(llm.url, "m").complete(content)
        LLMClient(llm.url, "m", api_key="sk-abc").complete(content)
        self.assertEqual(llm.auth_headers, [None, "Bearer sk-abc"])
        self.assertEqual(llm.paths, ["/v1/chat/completions"] * 2)

    def test_key_is_not_in_repr(self):
        self.assertNotIn("sk-abc", repr(LLMClient("http://localhost:1/v1", "m", api_key="sk-abc")))

    def test_non_http_url_is_rejected(self):
        with self.assertRaises(ValueError):
            LLMClient("file:///etc/passwd", "m")

    def test_malformed_key_never_appears_in_the_error(self):
        llm = started(self, FakeLLM())
        client = LLMClient(llm.url, "m", api_key="sk-stray-cr\r")  # e.g. an env var read from a CRLF file
        with self.assertRaises(LLMError) as cm:
            client.complete([{"role": "user", "content": "x"}])
        err = cm.exception
        shown = "".join(traceback.format_exception(type(err), err, err.__traceback__))
        self.assertNotIn("sk-stray-cr", shown)
        self.assertEqual(llm.calls, 0)

    def test_redirect_is_not_followed_so_the_key_goes_nowhere_else(self):
        target = started(self, FakeLLM())
        redirector = started(self, FakeCass(
            lambda m, p, b: (302, {"Location": target.url + "/chat/completions"}, {})))
        client = LLMClient(redirector.base + "/v1", "m", api_key="sk-abc")
        with self.assertRaisesRegex(LLMError, "HTTP 302"):
            client.complete([{"role": "user", "content": "x"}])
        self.assertEqual((target.calls, target.auth_headers), (0, []))


class LLMResponseShapeTest(unittest.TestCase):
    def test_malformed_completion_is_an_llm_error(self):
        llm = started(self, FakeLLM(answer_fn=lambda u, n: None))  # content: null
        with self.assertRaises(LLMError):
            LLMClient(llm.url, "m").complete([{"role": "user", "content": "x"}])


class FinalStateFailureTest(unittest.TestCase):
    def test_think_times_survive_a_failed_final_read(self):
        llm = started(self, FakeLLM(delay_s=THINK_DELAY_S))
        cass = started(self, MemoryCass("baseline"))
        normal, gets = cass.handle, []

        def second_get_fails(method, path, body):
            if method == "GET":
                gets.append(path)
                if len(gets) > 1:  # the first GET is the transaction's read, the second is final_state
                    return 400, {}, {"error": "boom"}
            return normal(method, path, body)

        cass._handler = second_get_fails
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        err = io.StringIO()
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(err):
            code = run.main(["--nodes", cass.base, "--strategy", "baseline", "--agents", "1",
                             "--txns-per-agent", "1", "--llm-url", llm.url, "--out-dir", tmp.name])
        self.assertEqual(code, 1)
        self.assertIn("could not read the final state", err.getvalue())
        with open(os.path.join(tmp.name, "think-times.json"), encoding="utf-8") as f:
            self.assertEqual(len(json.load(f)), 1)


if __name__ == "__main__":
    unittest.main()
