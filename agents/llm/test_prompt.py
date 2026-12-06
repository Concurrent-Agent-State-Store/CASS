import unittest

import prompt


class CounterValueTest(unittest.TestCase):
    def test_missing_key_reads_as_zero(self):
        self.assertEqual(prompt.counter_value(""), 0)

    def test_decimal_string(self):
        self.assertEqual(prompt.counter_value("41"), 41)

    def test_non_integer_value_is_an_error(self):
        with self.assertRaises(ValueError):
            prompt.counter_value("hello")


class BuildMessagesTest(unittest.TestCase):
    def test_user_message_states_current_value_and_answer_format(self):
        msgs = prompt.build_messages(7)
        self.assertEqual(msgs[-1]["role"], "user")
        self.assertIn("holds the integer 7", msgs[-1]["content"])
        self.assertIn("ANSWER:", msgs[-1]["content"])


class ExtractAnswerTest(unittest.TestCase):
    def test_last_answer_line_wins(self):
        text = "ANSWER: 1\nOn reflection...\nANSWER: 6"
        self.assertEqual(prompt.extract_answer(text), "6")

    def test_case_insensitive_and_trimmed(self):
        self.assertEqual(prompt.extract_answer("so\n  answer :   6  \n"), "6")

    def test_answer_inline_at_end_of_a_line(self):
        self.assertEqual(prompt.extract_answer("Therefore ANSWER: 6"), "6")

    def test_without_answer_line_falls_back_to_last_nonempty_line(self):
        self.assertEqual(prompt.extract_answer("thinking\nit is 6\n\n"), "it is 6")

    def test_empty_text_gives_empty_answer(self):
        self.assertEqual(prompt.extract_answer(""), "")

    def test_long_answers_are_truncated(self):
        self.assertEqual(len(prompt.extract_answer("ANSWER: " + "9" * 5000)), prompt.MAX_LOGGED_ANSWER)


class IsExpectedTest(unittest.TestCase):
    def test_exact_decimal_match_only(self):
        self.assertTrue(prompt.is_expected("6", 6))
        for bad in ("7", "06", "+6", "6.0", "six", "", "6 ", " 6", "**6**", "-6"):
            self.assertFalse(prompt.is_expected(bad, 6), repr(bad))


if __name__ == "__main__":
    unittest.main()
