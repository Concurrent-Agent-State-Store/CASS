"""Command-line arguments for run.py."""
import argparse
import math
import re
from typing import Callable, List, Optional

from cass_client import CassClient, valid_key
from llm_client import LLMClient

MAX_AGENTS = 5
_RUN_RE = re.compile(r"[A-Za-z0-9_.-]{1,64}")


def _int_between(lo: int, hi: Optional[int] = None) -> Callable[[str], int]:
    def parse(text: str) -> int:
        value = int(text)
        if value < lo or (hi is not None and value > hi):
            raise argparse.ArgumentTypeError(
                "must be %s" % ("between %d and %d" % (lo, hi) if hi is not None else "at least %d" % lo))
        return value
    return parse


def _positive_float(text: str) -> float:
    value = float(text)
    if not 0 < value < math.inf:
        raise argparse.ArgumentTypeError("must be a number greater than 0")
    return value


def _run_name(text: str) -> str:
    """The <run> part of the history file name, so it must be safe in a path."""
    if not _RUN_RE.fullmatch(text):
        raise argparse.ArgumentTypeError("must be 1 to 64 letters, digits, '.', '_' or '-'")
    return text


def _build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="run.py",
        description="LLM agents that increment a shared CASS counter and record real think times. "
                    "The API key, if any, is read from the LLM_API_KEY environment variable.")
    p.add_argument("--strategy", required=True, help="baseline or occ (locking is not supported)")
    p.add_argument("--nodes", default="http://localhost:8080",
                   help="comma-separated node addresses; any node works, 421 redirects are followed")
    p.add_argument("--agents", type=_int_between(1, MAX_AGENTS), default=3, help="number of agents (1 to 5)")
    p.add_argument("--keys", default="k0", help="comma-separated keys; each transaction picks one at random")
    p.add_argument("--txns-per-agent", type=_int_between(1), default=20)
    p.add_argument("--max-calls", type=_int_between(1), default=200, help="hard cap on model calls for the whole run")
    p.add_argument("--llm-url", default="http://localhost:11434/v1", help="OpenAI-compatible base URL")
    p.add_argument("--model", default="qwen2.5:1.5b")
    p.add_argument("--run", type=_run_name, default=None,
                   help="run name in the history file name history-<run>-<clientId>.jsonl (default: llm-<strategy>)")
    p.add_argument("--out-dir", default="llm-out", help="where the history file and think-times.json go")
    p.add_argument("--retry-timeout", type=_positive_float, default=60.0,
                   help="seconds to keep retrying an unreachable node or an unknown commit before giving up the txn")
    p.add_argument("--llm-timeout", type=_positive_float, default=120.0, help="seconds to wait for one model call")
    return p


def parse_args(argv: Optional[List[str]] = None) -> argparse.Namespace:
    parser = _build_parser()
    args = parser.parse_args(argv)
    if args.strategy == "locking":
        parser.error("--strategy locking is not supported by the LLM agent; use baseline or occ")
    if args.strategy not in ("baseline", "occ"):
        parser.error("--strategy must be baseline or occ")
    if args.run is None:
        args.run = "llm-" + args.strategy
    args.nodes = [n.strip() for n in args.nodes.split(",") if n.strip()]
    args.keys = [k.strip() for k in args.keys.split(",") if k.strip()]
    if not args.nodes or not args.keys:
        parser.error("--nodes and --keys must not be empty")
    for key in args.keys:
        if not valid_key(key):
            parser.error("invalid key %r (see docs/api.md section 1)" % key)
    try:
        CassClient(args.nodes)
        LLMClient(args.llm_url, args.model)
    except ValueError as exc:
        parser.error(str(exc))
    return args
