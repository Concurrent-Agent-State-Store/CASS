import contextlib
import io
import unittest

import config


def parse(*argv: str):
    return config.parse_args(["--strategy", "occ", *argv])


class ConfigTestCase(unittest.TestCase):
    def usage_error(self, *argv: str) -> str:
        err = io.StringIO()
        with contextlib.redirect_stderr(err), self.assertRaises(SystemExit) as cm:
            parse(*argv)
        self.assertEqual(cm.exception.code, 2)
        return err.getvalue()


class RunNameTest(ConfigTestCase):
    def test_default_is_llm_and_the_strategy(self):
        self.assertEqual(parse().run, "llm-occ")
        self.assertEqual(config.parse_args(["--strategy", "baseline"]).run, "llm-baseline")

    def test_custom_run_name(self):
        self.assertEqual(parse("--run", "e5.run_2-a").run, "e5.run_2-a")

    def test_names_that_are_unsafe_in_a_file_name_are_rejected(self):
        for bad in ("../x", "a/b", "a b", "", "x" * 65, "a\n"):
            with self.subTest(run=bad):
                self.usage_error("--run", bad)


class ValueChecksTest(ConfigTestCase):
    def test_non_http_llm_url_is_a_usage_error_not_a_traceback(self):
        self.assertIn("--llm-url", self.usage_error("--llm-url", "ftp://example.com"))

    def test_timeouts_must_be_positive_numbers(self):
        for flag in ("--llm-timeout", "--retry-timeout"):
            for bad in ("0", "-1", "nan", "inf", "abc"):
                with self.subTest(flag=flag, value=bad):
                    self.usage_error(flag, bad)

    def test_valid_timeouts_are_floats(self):
        args = parse("--llm-timeout", "2.5", "--retry-timeout", "1")
        self.assertEqual((args.llm_timeout, args.retry_timeout), (2.5, 1.0))


if __name__ == "__main__":
    unittest.main()
