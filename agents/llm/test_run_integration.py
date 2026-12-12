"""End-to-end: run.main against the real Go mock server and a stub model."""
import contextlib
import io
import json
import os
import tempfile
import unittest
from typing import List, Tuple

import run
from stubs import FakeLLM, GoMock

LLM_DELAY_S = 0.3  # far longer than a mock round trip, so agents overlap on purpose


def setUpModule():
    if not GoMock.available():
        raise unittest.SkipTest("go is not installed")
    GoMock.build()


def tearDownModule():
    GoMock.cleanup()


class RunTestCase(unittest.TestCase):
    def go(self, strategy: str, *extra: str, server: str = "") -> Tuple[int, str, str, str]:
        """Run the CLI; returns (exit code, stdout, stderr, out_dir)."""
        mock = GoMock(server or strategy)
        self.addCleanup(mock.stop)
        mock.wait_ready()
        self.llm = FakeLLM(delay_s=LLM_DELAY_S).start()
        self.addCleanup(self.llm.stop)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        argv = ["--nodes", mock.base, "--strategy", strategy, "--llm-url", self.llm.url,
                "--out-dir", tmp.name, *extra]
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            code = run.main(argv)
        self.out_dir = tmp.name
        self.history = self.read_history(tmp.name)
        return code, out.getvalue(), err.getvalue(), tmp.name

    @staticmethod
    def read_history(out_dir: str) -> List[dict]:
        events = []
        for name in sorted(os.listdir(out_dir)):
            if name.startswith("history-") and name.endswith(".jsonl"):
                with open(os.path.join(out_dir, name), encoding="utf-8") as f:
                    events += [json.loads(line) for line in f.read().splitlines()]
        return events

    def count(self, event: str) -> int:
        return sum(1 for e in self.history if e["event"] == event)

    def final_states(self) -> dict:
        return {e["key"]: e for e in self.history if e["event"] == "final_state"}


class BaselineRunTest(RunTestCase):
    def test_three_agents_on_one_key_lose_updates(self):
        code, out, _, _ = self.go("baseline", "--agents", "3", "--txns-per-agent", "1")
        self.assertEqual(code, 0)
        self.assertEqual(self.count("txn_done"), 3)
        final = self.final_states()["k0"]
        self.assertEqual(final["readValue"], "1")  # all three read "" and wrote "1"
        self.assertEqual(final["readVersion"], 3)  # three writes were applied
        self.assertIn("committed txns: 3", out)
        self.assertIn("k0: final value 1 (version 3), committed txns 3", out)


class OccRunTest(RunTestCase):
    def test_conflicts_are_caught_and_none_are_lost(self):
        code, out, _, _ = self.go("occ", "--agents", "3", "--txns-per-agent", "2")
        self.assertEqual(code, 0)
        self.assertGreaterEqual(self.count("commit_conflict"), 2)
        self.assertEqual(self.count("txn_done"), 6)
        final = self.final_states()["k0"]
        self.assertEqual(final["readValue"], "6")
        self.assertEqual(final["readVersion"], 6)
        self.assertIn("k0: final value 6 (version 6), committed txns 6", out)

    def test_final_state_comes_last_and_once_per_key(self):
        self.go("occ", "--agents", "3", "--txns-per-agent", "2", "--keys", "k0,k1")
        events = [e["event"] for e in self.history]
        first_final = events.index("final_state")
        self.assertTrue(all(e == "final_state" for e in events[first_final:]))
        self.assertEqual(sorted(self.final_states()), ["k0", "k1"])
        self.assertEqual(events.count("final_state"), 2)
        total = sum(int(e["readValue"] or 0) for e in self.final_states().values())
        self.assertEqual(total, self.count("txn_done"))

    def test_every_history_line_has_all_fields_and_one_client_id(self):
        self.go("occ", "--agents", "3", "--txns-per-agent", "1")
        self.assertTrue(self.history)
        for e in self.history:
            self.assertEqual(len(e), 19)
        client_ids = {e["txnId"].split("-")[0] for e in self.history if e["txnId"]}
        self.assertEqual(len(client_ids), 1)
        names = [n for n in os.listdir(self.out_dir) if n.startswith("history-")]
        self.assertEqual(names, ["history-llm-occ-%s.jsonl" % client_ids.pop()])  # docs/api.md section 5


class HistoryFileNameTest(RunTestCase):
    def test_run_name_is_part_of_the_file_name(self):
        self.go("baseline", "--agents", "1", "--txns-per-agent", "1", "--run", "e5.run_2-a")
        names = [n for n in os.listdir(self.out_dir) if n.startswith("history-")]
        self.assertEqual(len(names), 1)
        self.assertRegex(names[0], r"^history-e5\.run_2-a-[0-9a-f]{8}\.jsonl$")


class ThinkTimeOutputTest(RunTestCase):
    def test_think_times_json_and_stats(self):
        code, out, _, out_dir = self.go("occ", "--agents", "3", "--txns-per-agent", "1")
        with open(os.path.join(out_dir, "think-times.json"), encoding="utf-8") as f:
            times = json.load(f)
        self.assertEqual(len(times), self.llm.calls)
        self.assertTrue(all(isinstance(t, int) and t >= 250 for t in times))
        for label in ("min", "p50", "p95", "max"):
            self.assertRegex(out, r"%s\s+\d+ ms" % label)


class ApiKeyTest(RunTestCase):
    def test_key_is_sent_but_never_written_anywhere(self):
        os.environ["LLM_API_KEY"] = "sk-integration-secret"
        self.addCleanup(os.environ.pop, "LLM_API_KEY", None)
        code, out, err, out_dir = self.go("baseline", "--agents", "1", "--txns-per-agent", "1")
        self.assertEqual(self.llm.auth_headers, ["Bearer sk-integration-secret"])
        blob = out + err
        for name in os.listdir(out_dir):
            with open(os.path.join(out_dir, name), encoding="utf-8") as f:
                blob += f.read()
        self.assertNotIn("sk-integration-secret", blob)


class RefusalTest(RunTestCase):
    def test_strategy_mismatch_refuses_to_run(self):
        code, _, err, _ = self.go("occ", "--agents", "1", server="baseline")
        self.assertEqual(code, 1)
        self.assertIn("baseline", err)
        self.assertEqual(self.history, [])
        self.assertEqual(self.llm.calls, 0)


class ArgumentTest(unittest.TestCase):
    def parse_fails(self, *argv: str) -> str:
        err = io.StringIO()
        with contextlib.redirect_stderr(err), self.assertRaises(SystemExit) as cm:
            run.main(list(argv))
        self.assertEqual(cm.exception.code, 2)
        return err.getvalue()

    def test_locking_is_refused(self):
        self.assertIn("locking", self.parse_fails("--strategy", "locking"))

    def test_agent_count_is_limited_to_five(self):
        self.parse_fails("--strategy", "occ", "--agents", "6")

    def test_max_calls_must_be_positive(self):
        self.parse_fails("--strategy", "occ", "--max-calls", "0")

    def test_keys_are_validated(self):
        self.parse_fails("--strategy", "occ", "--keys", "k0,..")

    def test_strategy_is_required(self):
        self.parse_fails()


if __name__ == "__main__":
    unittest.main()
