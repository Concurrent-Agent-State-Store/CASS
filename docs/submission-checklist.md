# Final project submission checklist

Source: Canvas CS6650 BSDS Online Fall 2026, assignments 3563957 (group, 25
marks) and 3563960 (individual, 10 marks). Both due **2026-12-14 17:00 UTC**.
Transcribed from the assignment text, not from memory.

Submit **both** a GitHub repository link and a ZIP on Canvas with the same
materials. If the repo is private, grant access to every member of the
teaching team. **Label each graded component in both** -- the assignment
states that a component the teaching team cannot locate may score zero for
the whole team.

## Group, 25 marks

| component | marks | state |
|---|---|---|
| Code: repo + README, commit history showing per-member contribution | 5 | exists |
| Project Management: design to final state, breakdown, who did what, problems hit | 5 | `docs/project-management.pdf`, 3 pages |
| Experiments: PDF, **max 5 pages**, purpose / results / analysis per experiment | 10 | `docs/experiments.pdf`, 5 pages |
| Community Engagement: Piazza post, see below | 5 | posted: https://piazza.com/class/mtjky38bxxi60o/post/1202 |
| Presentation Slides: submit as PDF | - | `docs/slides.pdf`, 18 pages, of which 12 carry content |

Experiments must state, for each experiment: the purpose and the tradeoff
explored and the limitations of what was done; the results in detail with
charts; and an analysis saying what evidence the results give about those
tradeoffs, what the conclusions are, and what limits the analysis.

The code used for the experiments must be in the repository referenced under
"Code!".

## Which experiment harness is the submission

The repo contains two, from parallel work on issue #12. **The harness of
record is `scripts/experiments/`**: `sweep.sh`, `run_experiment.sh`,
`gen_configs.py`, and the expanded `e1.json` / `e2.json`. Every number in
`docs/experiments.md` was produced by it, and `gen_configs.py` regenerates
those configs byte-identically.

`config/experiments/*.json` (declarative `base`/`vary`) and `tools/sweep/`
are the parallel implementation. They define the **same grids** -- 6 think
values x 3 strategies x 3 repeats for E1, 7 contention points for E2 -- so the
experiment definitions agree; no results in this submission came from them.
They are left in the tree rather than deleted, since removing a teammate's
work is a team decision, but the graded Experiments component is sourced
entirely from `scripts/experiments/`.

## Community Engagement has a dependency, not just a deadline

The requirement is to post the Experiments report under the **`project`
folder on Piazza**, and in that posting **link to 3 other Final Project
postings**, pointing out similarities, differences, and what was learned from
the other projects.

There is no separate deadline -- it is part of the 2026-12-14 17:00 UTC
submission. But it **cannot be completed until three other teams have
posted**. If everyone posts near the deadline, the component is
unsatisfiable for everyone. So its effective deadline is set by other teams,
not by the clock, and the post should go up as early as possible: posting
early also gives other teams something to link, which is the mechanism the
component exists to create.

## Individual, 10 marks

| component | marks | state |
|---|---|---|
| Presentation: 10 min, during Dec 14-18 at the regular mock interview session | 5 | nothing to hand in |
| Lessons Learned: PDF, **max 5 pages** | 5 | `docs/lessons-learned.pdf`, 3 pages |

Lessons Learned is individual, not a team effort. It should cover what went
wrong, why it went wrong, and how it would be handled next time, and should
tie back to specific course concepts. Journal-entry tone is explicitly fine.
The presentation covers the whole team's work, including parts not worked on
directly.
