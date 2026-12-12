import json
import os
import tempfile
import unittest

import think_times


class SummarizeTest(unittest.TestCase):
    def test_nearest_rank_percentiles(self):
        self.assertEqual(think_times.summarize(list(range(1, 101))),
                         {"min": 1, "p50": 50, "p95": 95, "max": 100})

    def test_input_order_does_not_matter(self):
        self.assertEqual(think_times.summarize([300, 100, 200]),
                         {"min": 100, "p50": 200, "p95": 300, "max": 300})

    def test_single_value(self):
        self.assertEqual(think_times.summarize([42]), {"min": 42, "p50": 42, "p95": 42, "max": 42})


class FormatTest(unittest.TestCase):
    def test_prints_min_p50_p95_max(self):
        text = think_times.format_stats([120, 180, 240])
        self.assertIn("3 model calls", text)
        for label, value in (("min", 120), ("p50", 180), ("p95", 240), ("max", 240)):
            self.assertRegex(text, r"%s\s+%d ms" % (label, value))

    def test_no_calls_is_not_an_error(self):
        self.assertIn("no model calls", think_times.format_stats([]))


class WriteJsonTest(unittest.TestCase):
    def test_file_is_a_json_list_of_ints_in_call_order(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "think-times.json")
            think_times.write_json(path, [210, 150, 180])
            with open(path, encoding="utf-8") as f:
                self.assertEqual(json.load(f), [210, 150, 180])


if __name__ == "__main__":
    unittest.main()
