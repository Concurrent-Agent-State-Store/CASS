"""What we ask the model, and how its (untrusted) answer is checked."""
import re
from typing import Dict, List

MAX_LOGGED_ANSWER = 200

_SYSTEM = "You are a careful assistant that works on a shared counter. Be brief."
_USER = (
    "The shared counter currently holds the integer {current}. "
    "In one or two short sentences, work out the next value of the counter, "
    "which is the current value plus one. "
    "Then write the next value as an integer on a final line in exactly this form:\n"
    "ANSWER: <integer>"
)
_ANSWER_RE = re.compile(r"answer\s*:\s*(.*)$", re.IGNORECASE)


def counter_value(read_value: str) -> int:
    """A missing key reads as the empty string, which the counter treats as 0."""
    return 0 if read_value == "" else int(read_value)


def build_messages(current: int) -> List[Dict[str, str]]:
    return [
        {"role": "system", "content": _SYSTEM},
        {"role": "user", "content": _USER.format(current=current)},
    ]


def extract_answer(text: str) -> str:
    """The text after the last 'ANSWER:' marker, else the last non-empty line.

    The result is trimmed and cut to MAX_LOGGED_ANSWER characters because it is
    written to the history file as-is when it turns out to be wrong.
    """
    lines = [line.strip() for line in text.splitlines() if line.strip()]
    for line in reversed(lines):
        match = _ANSWER_RE.search(line)
        if match:
            return match.group(1).strip()[:MAX_LOGGED_ANSWER]
    return lines[-1][:MAX_LOGGED_ANSWER] if lines else ""


def is_expected(answer: str, expected: int) -> bool:
    """True only when the answer is exactly the decimal string of expected."""
    return answer == str(expected)
