import json
import os
import tempfile
import threading
import unittest

import history

# Independent copy of the field list in docs/api.md section 5.1, in document order.
API_FIELDS = [
    "ts", "event", "txnId", "attemptId", "agentId", "requestId", "strategy", "key",
    "readValue", "readVersion", "proposedValue", "committedVersion", "leaseId",
    "fencingGeneration", "result", "thinkMs", "wastedMs", "waitMs", "unavailableMs",
]


class MakeEventTest(unittest.TestCase):
    def test_carries_every_api_field_in_order(self):
        ev = history.make_event("read_invoke", "occ", "k0")
        self.assertEqual(list(ev), API_FIELDS)

    def test_inapplicable_fields_are_null_and_durations_zero(self):
        ev = history.make_event("read_invoke", "occ", "k0")
        for name in ("txnId", "attemptId", "agentId", "requestId", "readValue", "readVersion",
                     "proposedValue", "committedVersion", "leaseId", "fencingGeneration", "result"):
            self.assertIsNone(ev[name], name)
        for name in ("thinkMs", "wastedMs", "waitMs", "unavailableMs"):
            self.assertEqual(ev[name], 0, name)

    def test_ts_is_integer_milliseconds(self):
        self.assertIsInstance(history.make_event("read_ok", "occ", "k0")["ts"], int)

    def test_unknown_field_is_rejected(self):
        with self.assertRaises(ValueError):
            history.make_event("read_ok", "occ", "k0", readvalue="1")


class HistoryWriterTest(unittest.TestCase):
    def test_concurrent_writes_stay_one_json_object_per_line(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "h.jsonl")
            writer = history.HistoryWriter(path)

            def work(n):
                for i in range(50):
                    writer.write(history.make_event("read_ok", "occ", "k0", txnId="t%d-%d" % (n, i)))

            threads = [threading.Thread(target=work, args=(n,)) for n in range(8)]
            for t in threads:
                t.start()
            for t in threads:
                t.join()
            writer.close()
            with open(path, encoding="utf-8") as f:
                lines = f.read().splitlines()
        self.assertEqual(len(lines), 400)
        for line in lines:
            self.assertEqual(list(json.loads(line)), API_FIELDS)


if __name__ == "__main__":
    unittest.main()
