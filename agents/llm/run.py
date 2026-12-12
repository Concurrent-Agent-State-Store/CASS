"""Entry point: python3 agents/llm/run.py --strategy occ --nodes http://localhost:8080"""
import os
import sys
import threading
from typing import List, Optional

import cass_client
import config
import think_times
from agent import Agent, Shared, Stats
from budget import CallBudget
from cass_client import CassClient
from history import HistoryWriter, make_event
from ids import IdGen
from llm_client import LLMClient
from retry import Backoff, RetryTimeout, retry_call


def run_agents(agents: List[Agent], stop: threading.Event) -> None:
    """Run every agent to completion. Ctrl-C asks them to stop after their current txn."""
    threads = [threading.Thread(target=a.run, name=a.agent_id) for a in agents]
    for t in threads:
        t.start()
    try:
        for t in threads:
            t.join()
    except KeyboardInterrupt:
        print("stopping: finishing in-flight transactions", file=sys.stderr)
        stop.set()
        for t in threads:
            t.join()


def write_final_states(shared: Shared, client: CassClient) -> List[dict]:
    """One final_state per key, from a GET after every transaction finished."""
    finals = []
    for key in shared.keys:
        got, _ = retry_call(lambda k=key: client.request("GET", cass_client.kv_path(k)),
                            shared.retry_timeout_s, shared.backoff, on_retry=client.rotate)
        shared.history.write(make_event("final_state", shared.strategy, key,
                                        readValue=got.get("value"), readVersion=got.get("version")))
        finals.append({"key": key, "value": got.get("value"), "version": got.get("version")})
    return finals


def format_summary(shared: Shared, agents: List[Agent], finals: List[dict]) -> str:
    stats = Stats()
    for a in agents:
        stats.committed.update(a.stats.committed)
        stats.conflicts += a.stats.conflicts
        stats.abandoned += a.stats.abandoned
    lines = ["committed txns: %d, conflicts: %d, abandoned: %d, model calls: %d of %d" % (
        sum(stats.committed.values()), stats.conflicts, stats.abandoned,
        shared.budget.used, shared.budget.max_calls)]
    for f in finals:
        lines.append("  %s: final value %s (version %s), committed txns %d" % (
            f["key"], f["value"] or "(empty)", f["version"], stats.committed[f["key"]]))
    return "\n".join(lines)


def main(argv: Optional[List[str]] = None) -> int:
    cfg = config.parse_args(argv)
    try:
        cass_client.check_nodes(cfg.nodes, cfg.strategy)
    except (cass_client.StrategyMismatch, cass_client.NotSent,
            cass_client.Unknown, cass_client.BadRequest) as exc:
        print("startup check failed: %s" % exc, file=sys.stderr)
        return 1

    os.makedirs(cfg.out_dir, exist_ok=True)
    ids = IdGen()
    history_path = os.path.join(cfg.out_dir, "history-%s-%s.jsonl" % (cfg.run, ids.client_id))
    think_path = os.path.join(cfg.out_dir, "think-times.json")
    writer = HistoryWriter(history_path)
    shared = Shared(
        strategy=cfg.strategy, keys=cfg.keys, history=writer,
        llm=LLMClient(cfg.llm_url, cfg.model, os.environ.get("LLM_API_KEY") or None, cfg.llm_timeout),
        budget=CallBudget(cfg.max_calls), think_times=think_times.ThinkTimes(), ids=ids,
        txns_per_agent=cfg.txns_per_agent, retry_timeout_s=cfg.retry_timeout, backoff=Backoff())
    agents = [Agent(ids.agent_id(i + 1), CassClient(cfg.nodes, start=i), shared) for i in range(cfg.agents)]

    try:
        run_agents(agents, shared.stop)
        think_times.write_json(think_path, shared.think_times.values())  # kept even if the final read fails
        finals = write_final_states(shared, CassClient(cfg.nodes))
    except (RetryTimeout, cass_client.BadRequest) as exc:
        print("could not read the final state: %s" % exc, file=sys.stderr)
        return 1
    finally:
        writer.close()

    print(format_summary(shared, agents, finals))
    print(think_times.format_stats(shared.think_times.values()))
    print("history: %s\nthink times: %s" % (history_path, think_path))

    failed = [a for a in agents if a.error is not None]
    for a in failed:
        print("agent %s stopped: %s: %s" % (a.agent_id, type(a.error).__name__, a.error), file=sys.stderr)
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
