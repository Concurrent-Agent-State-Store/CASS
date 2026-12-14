# Lessons Learned

Vaibhav Desai -- CS6650, CASS (Concurrent Agent State Store)

CASS is a sharded key-value store that compares three concurrency-control
strategies -- no control, optimistic concurrency control, and lease-based
locking -- under a workload of agents that read, *think* for a long time, and
then write. The thinking is the point: an LLM agent holds state across seconds
of inference, which is thousands of times longer than the database operations
around it. I wanted to know what that does to concurrency control.

What I did not expect was that almost everything I got wrong would be wrong in
the same way.

## The failure mode I did not know to look for

Six separate defects in this project produced **plausible numbers rather than
errors.** Not one crashed, raised an exception, or printed anything that
looked wrong. That is the single most important thing I learned, and I learned
it by nearly publishing wrong conclusions four times.

The clearest case: my throughput plot applied a 10% warm-up trim to the commit
count but measured the window from the *first* commit rather than the first
*counted* commit. Throughput came out about 10% low. It was never noticed
because 10% low still looks like throughput. It cancels in a ratio -- which is
how most of my comparisons were expressed -- and survives only in an absolute
rate, which is where I eventually caught it. A second bug in the same file
divided untrimmed wasted time by trimmed commits; a third scored fast runs as
exactly 0.000 instead of excluding them; a fourth counted N commits over N-1
intervals. Three of the four were found only because I had a second
implementation that disagreed, not because anything looked suspicious.

**What I would do differently:** I now believe that for measurement code,
agreement between two independent implementations is not a luxury check, it is
the *only* check that works. A test asserts what I already believed. A second
implementation written from the definition catches what I believed wrongly.

The sharpest instance was not a number but nearly a *finding*. Comparing two
runs of the same configuration an hour apart, I computed that optimistic
concurrency control differed by 66% between them, and was moments from writing
that OCC is unstable run-to-run. It was not. My analysis script had read a
history file that was still being written -- 26 commits instead of 69, and
line 538 unparseable. The real pipeline rejects such files because it requires
a `DONE` marker; my ad-hoc script did not. A partial file does not announce
itself. It produces a smaller, entirely plausible number. **A wrong number
invites checking. A wrong number with a mechanism attached to it does not.**

## Breaking something correct because I assumed it was wrong

Midway through, agents were abandoning transactions at 21.7%. I traced it to
the drain period -- the window after the workload stops issuing new
transactions -- and "fixed" it by shortening the formula. I was confident
enough to commit it.

It was not a bug. `drain = txn_timeout` is a deliberate, test-enforced
invariant. `stopNewTxns` is only checked *between* transactions, never inside
one, and there is no retry cap, so the transaction timeout is the *only* bound
on an in-flight transaction's remaining life. Setting drain below it hard-
cancels work that was still legitimately running. I had not broken a bug; I
had broken a correctness property, and my commit message confidently claimed
no collected data was affected when three configurations had in fact been run
under the wrong value.

The lesson is not "read the code first," which I would have claimed to be
doing. It is that **an invariant and a bug look identical from the outside.**
Both appear as a constraint that makes a number worse. The distinguishing
question -- *what breaks if this is relaxed?* -- is one I did not ask until
someone asked me whether I actually knew what the drain was supposed to do.
The honest answer at that moment was no.

What makes this the most useful mistake of the project is how it was
eventually resolved. The harness preserves a retried run rather than deleting
it, so both attempts survived: one under my broken drain, one under the
restored invariant. Abandonment *reason* could not separate them, because a
drain cancellation and a genuine timeout both arrive through the same
cancelled-context path and both record no reason -- which is precisely why the
bug was invisible. Transaction *lifetime* separated them completely. Under the
correct drain, all five abandoned transactions lived exactly their 1000s
timeout. Under the broken one, none approached its 3000s timeout and ten were
cut at exactly 680s together -- the signature of a single cancellation felling
everything in flight. So 21.7% was my artefact and the residual 7.25% was a
real result.

## Writing a prediction down before the data arrived

Late in the project a contention sweep showed OCC beating locking for the
first time anywhere, at 5 agents. It was tempting -- a crossover would have
been the most interesting result in the project. Instead of chasing it I
recorded the prediction and, explicitly, **what would falsify it**: if the
mechanism were right, OCC should also lead at 1000 keys, the other apparently
low-contention extreme.

It did not. Locking led there by the largest margin on the curve, and two
further predictions failed in the same direction.

The error was in my premise, not my mechanism. `pickKey` returns the *single*
key `k0` with probability `hot_p`. At `hot_p=0.5`, half of all accesses land
on one key no matter how many keys exist, so raising keys from 10 to 1000
dilutes only the uniform half -- which was never the bottleneck. Because the
sweep varies one factor at a time, keys and hot-key probability never moved
together, and **no configuration in that grid was genuinely low-contention
except the 5-agent one.** I had predicted behaviour from a property the
configuration did not have.

Writing the falsifier down first is the only reason I cannot now tell myself I
had expected locking to win all along. I would not have believed how strong
that pull was until I felt it.

## Course concepts, as they actually showed up

**Optimistic versus pessimistic concurrency control.** The textbook argument
for optimism is that conflicts are rare enough that avoiding lock overhead
wins. This workload breaks that argument in a specific and, in hindsight,
obvious way: a retried transaction re-runs the *whole reasoning step*, so OCC
pays for contention in units of think time while locking pays in units of lease
wait. Wasted reasoning per committed write rose from 0.00 to 0.24 to 4.98 to
38.02 seconds as the think step went from 0 to 5s. The headline result of my
project is really a statement about *what a retry costs*, which is not a
property of the concurrency protocol at all but of the work it protects.

The cleanest number separating the two strategies turned out not to be
throughput, where most margins sat inside run-to-run noise, but **commit
success rate**: locking records exactly zero conflicts and exactly 1.000
success at all seven contention points, because it never discards work -- it
waits.
OCC completes between 9.9% and 42.9% of what it starts. That number needs no
error bar, and I would reach for it first if I did this again.

**Leases and TTLs.** The most vivid thing I measured: at a 30-second think
step with a 20-second lease ceiling, a locking agent acquired 295 leases,
renewed them successfully **540,912 times**, and attempted **zero** commits.
Renewal was working perfectly and was completely irrelevant, because maximum
lifetime is capped from *acquisition*, not from last renewal. Zero commit
attempts is also what distinguishes "cannot hold a lease long enough to
finish" from "contended and losing the race" -- an abandonment percentage
alone cannot tell those apart, and I would have assumed the second.

**Timeouts and resource release.** I had to verify, not assume, that a timed-
out transaction actually releases its lease rather than stalling while holding
it. It does, through four independent layers, and the release path
deliberately uses a *fresh* context -- because releasing with the already-
cancelled one would be a no-op precisely when release matters most.

## What I would do differently

1. **Measure page counts, not word counts.** My report was 2730 words and I
   estimated five pages. Tables cost far more vertical space than prose; it
   rendered to four. Estimating a constrained quantity is just a slower way of
   being wrong about it.
2. **Cost long-running jobs from their cap, not their target.** I twice
   mis-estimated sweep time by assuming configurations finish when they hit
   their commit target. A configuration that can *never* commit does not
   finish early -- it burns the entire cap. The estimate was off by 3x.
3. **Never match a process by a substring of its command line.** A `pkill -f`
   pattern killed the wrong experiment because it matched the shell that was
   *carrying* the command. The same class of bug made a liveness check match a
   monitoring process that merely quoted the pattern. Monitoring commands are
   exactly the processes that talk about the thing being monitored.
4. **Archive, never delete.** The harness opened every run with an
   unconditional `rm -rf` of its output directory. The reason was sound -- a
   stale history file confuses the checker -- and it destroyed the only copy of
   each attempt. An abandonment figure is uninterpretable without the drain and
   timeout it ran under, which is exactly the comparison that later resolved my
   drain mistake, and it survived only by luck.
5. **Run the binary.** A code review I was satisfied with missed a ten-minute
   hang that running the thing surfaced in ten minutes.

## The thing I will actually carry forward

I came into this expecting distributed systems to fail loudly -- crashes,
timeouts, split brain. What this project taught me is that the failures worth
fearing are the quiet ones: a number that is 10% low, a file that is 60%
written, a lease that renews half a million times and still expires, an
invariant that looks like a bug. Every one of them was consistent with the
system working. None of them would have been caught by a test I thought to
write, because I only write tests for things I have already thought of.

What caught them was disagreement -- between two implementations, between a
prediction and its data, between what I asserted and what the event stream
said. I would design the next system to *generate* that disagreement
deliberately, rather than hoping to stumble into it with a deadline four hours
away.
