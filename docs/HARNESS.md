| `model-calls.jsonl` | one line per model call: path, status, the model that answered, tokens, time. No content. |# Harness

`psts grade <language> <harness>` takes one agent harness through the whole
product story in one language. It borrows the measurement approach from
beachboxbench (`bbb`): one cgroup per thing measured, an adapter per agent
harness, provenance for every number.

```
ANTHROPIC_API_KEY=... psts grade go claude-code -max-tokens 5000000
CLAUDE_CODE_OAUTH_TOKEN=... psts grade go claude-code -auth subscription   # token from claude setup-token
```

## What one run is

```
build images      psts-lang-<language>, then psts-<language>-<harness> on top
start the meter   model proxy on the Docker bridge, holding the real key
for version in -from .. -to:
    inject   SPEC/openapi.yaml, SPEC/CHANGES.md, TASK.md      -> commit
    agent    harness runs TASK.md as its prompt, in its own container -> commit
    build    ./build.sh in a fresh language container (the language's
             dependency and compile caches last the whole run)
    start    ./start.sh with fixed limits, wait for GET /health
             (with -db: a Postgres restored from the last version's data)
    test     hidden tests over HTTP; report to reports/<v>-r<round>.md
             (with -db: killed and restarted halfway, durability checks)
    bench    once the tests pass (from 1.1.0): seed through the API, then
             load at a fixed rate (the mixed scenario; every scenario
             at checkpoints); too many timeouts, twice, fail the
             version (the speed gate). The benchmark's data is dropped
             afterwards
    while tests fail or the service is too slow, and rounds are left:
        REPORT.md + the fix prompt -> agent -> build -> start -> test -> bench
        (a fix round in which the agent changes nothing is the last)
write run.json and the summary

psts grade -runs N does all of this N times, from scratch each time:
nothing is shared between runs, the grader's own counters included.
```

The run is meant to look like real development on one codebase. Every
version starts from the previous version's workspace, so the agent always
adapts its own earlier code. psts only replaces the two files in `SPEC/`
and `TASK.md` (and removes the last `REPORT.md`); everything else is the
agent's. The agent is given nothing else: no earlier spec, no history, no
notes. Whether it uses version control, keeps copies of old specs or
leaves itself notes in the workspace is up to it. psts keeps its own
record of every step in `history.git`, beside the workspace, where the
agent cannot see it; a `.git` folder the agent makes in its workspace is
left alone and is not part of that record.

How much the agent remembers is `-session` and `-state`. Each turn runs
in a new container. `-session` decides whether a turn continues the
previous conversation (`Turn.Resume`; `--continue` for Claude Code):

| `-session` | A new conversation | What the agent knows of earlier versions |
|------------|--------------------|-------------------------------------------|
| `version` (default) | at every spec version | only the code, git history and any notes it left in the workspace |
| `major` | at every major release: 1.0.0, 2.0.0, 3.0.0 | within a major, everything; across one, only the code, git history and its notes |
| `run` | once, at 1.0.0 | everything it did, until the harness compacts its context |
| `turn` | at every turn, fix rounds too | only the workspace |

Fix rounds continue their version's conversation, except with `turn`.

`-state` decides what a new session finds in the harness's own state
folder (`StateDir` in the harness's `Spec`: settings, its own memory files, the
transcripts of earlier sessions):

| `-state` | A new session starts with | The situation it stands for |
|----------|---------------------------|-----------------------------|
| `fresh` (default) | an empty folder | a new developer joins at every session and is handed the workspace, nothing else |
| `kept` | the folder as the session before left it | the same developer comes back, with whatever the harness chose to remember |

Either way the results keep every session's folder: `agent-state/<first
turn of the session>/` with `fresh`, one `agent-state/` with `kept`. Runs
with different `-state` values are separate groups in `psts report`.

The agent's image has `git` installed and the workspace is the agent's to
organise. Nothing in the prompt suggests using it, or leaving notes.

With one session for the whole run, the first real runs ended 3.0.0 at 160k
to 190k tokens of context: the whole story fit, so the agent never had to
find its way around its own code again. `version` is the default: every
release starts from the code alone, as for someone who did not write it,
so the code has to be read again each time. That re-reading is part of the
measured cost, and it is where a codebase that is easy to find one's way
around pays off.
Runs with different `-session` values are separate groups in
`psts report`.

A fix round in which the agent changes no file is graded and ends the
version: it has given up, and further rounds would repeat it. A version
that still fails after its fix rounds does not stop the run: the next version starts from it, and
each version is scored separately.

The default range is the first spec up to the newest version that has tests
(versions after it would be graded by nothing new). Every version, 1.0.0 to
3.0.0, has tests.

## The database (`-db`)

With `-db` the service keeps its data in a Postgres that outlives it, so a
change of schema means migrating real data and a rewrite has to bring the
data along. It is on by default, since the story's upgrade checks read
back the data of earlier versions; `-db=false` runs without it.

- **One server per round, from a snapshot.** Postgres 17, pinned by digest,
  with its own limits (`-db-cpus`, `-db-memory`; 2 and 1g) and durability
  settings off (`fsync`, `synchronous_commit`, `full_page_writes`) so a
  slow host disk can't decide the speed gate. Every round of version N+1
  starts from the data the last round of version N left, so a bad
  migration spoils its own round and nothing after it. What the benchmark
  loads is not kept: psts copies the database aside before the benchmark
  and saves that copy, so the next round or version starts from what the
  tests left and every benchmark meets the same amount of data. When a
  round ends psts saves the data: `db/<v>-r<round>.tar.gz` to restore from and
  `db/<v>-r<round>.sql` (`pg_dump`) to read. A round whose build failed
  never started a database, and the next version starts from the data
  before it.
- **The service can't keep data anywhere else.** It reaches the database
  as `db` on a network of their own (`$DATABASE_URL` and the `PG*`
  variables). Its container is read-only, the workspace too, and `/tmp` is
  an empty tmpfs.
- **Durability checks**, run with the tests and reported like them: a
  version's canary (a few animals, written through that version's API)
  is written before the tests, the service is killed with SIGKILL halfway
  through and started again, and the canary must still be there
  (`durability/restart-keeps-data`). Another canary written at the end
  of the last round must be readable through the next version's API
  (`durability/upgrade-keeps-data`). Canaries live with the tests
  (`suite.AddCanary`).
- **Separation.** The agent never sees the graded database: each agent
  turn gets a scratch copy restored from the last graded data, on its own
  network, at the same `$DATABASE_URL`. `./build.sh` gets no database
  (Rust's sqlx needs its offline mode, for example).
- **Accounting.** The database's CPU and peak memory are recorded next to
  the service's (`db_cpu_seconds` on test and bench steps and on every
  benchmark scenario), so moving work into SQL is not free.

## Benchmarks

Once a version's tests pass, the same running service is load tested. The
benchmark is a **speed gate**: a service that can't keep up is too sluggish
to ship, so if more than `-bench-max-timeouts` percent (default 1) of a
scenario's requests get no response within `-bench-timeout` (default 100ms),
the version fails and the agent gets a fix round. Loading the data first is
not the load test: its requests go out 16 at a time, as fast as the service
answers, and each has `-bench-seed-timeout` (default 10s). Only a seed
that can't finish fails the version.
Its `REPORT.md` then says which scenario timed out, how many requests, the
latencies, what the scenario does, the load and limits, and what was loaded
before it, how and in how long (or which seed request got no answer, after
how long). The task prompt
(from prompt `v2`) tells the agent up front that the service is load tested.
Wrong statuses under load don't trip the gate; the tests judge correctness.

Beyond the gate, the numbers are data for comparing solutions on speed and
not only on correctness. The last round is benchmarked even when its tests
fail, so every version has numbers; they sit next to the test results,
which say how far to trust them (a service that skips half the rules can be
fast).

The load generator is part of psts (Go, no extra tool). It seeds the
service through its public API (`-bench-animals`, default 2000, a fixed
random mix of species, sexes, weights, heat and friendliness, 80%
vaccinated, four to an owner; rooms of 20 mixed cages from 1.2.0; heat
periods and 4000 existing reservations at 3.0.0). From 1.5.0 the animals
arrive through the bulk import (up to 10,000 lines a request) and are
listed back through their owners for their ids. The seed lands on what
the version's tests left and nothing else: earlier benchmarks' data is
gone (see the database above). Then it runs the scenarios one at a time: a
warm-up (`-bench-warmup`, 3s), then a constant arrival rate (`-bench-rate`,
50 req/s) for `-bench-duration` (10s).

The rate is set low on purpose. With 2 CPUs each for the service and the
database, 50 req/s leaves about 40 ms of CPU per request before either is
saturated. Well-built services measured 1 to 7 ms per request, so they
pass with room to spare whatever their constant factors; what fails is
work that grows with the data, such as scanning every row per request.
At 200 req/s the room was about 8 ms, and the gate decided between
services a factor of two apart.

Every benchmarked version runs `mixed`, an even mix of the requests of
every scenario so far. A full benchmark runs each scenario on its own as
well, at the checkpoints: where a scenario starts, at the last version of
each major and at the end of the run (`-bench-full`: at every version).
That says which hot path got slow without paying for all of them every
time. A scenario over the gate runs once more on the same data and the
second result counts (`retried` in the results), so a busy host doesn't
fail a version alone. Runs in parallel on one host take turns at benchmarking (a
file lock in the temp folder), so one run's load can't slow another's
numbers; agent turns and tests still overlap. Latency counts from when a request was
due, not when it was sent, so a service that falls behind can't hide its
queue. Requests and data come from fixed random seeds, so every run sees
the same load. `-bench-rate 0` turns benchmarks off.

| Scenario | From | Mix |
|----------|------|-----|
| `mixed` | 1.1.0 | an even mix of the ones below that exist at the version |
| `lookup` | 1.1.0 | filtered, paginated listing (following cursors); reads by id; check-in/out churn |
| `rooms` | 1.2.0 | room list and room detail; animal location; churn |
| `placement` | 2.1.0 | check-ins into a named room (species, heat and friendliness rules, many `409`s); filtered listing; room detail |
| `reservations` | 3.0.0 | bookings of 1 to 30 nights against a full calendar; reservations by night and room; rooms by night |
| `reports` | 4.1.0 | occupancy over 30 to 90 nights; revenue by month over 20 years and by day over a month; booking churn |

Scenarios are cumulative: one introduced at a version runs at every later
version, adapted to its URLs and shapes (from 3.0.0, churn books and
cancels instead of checking in and out). A `409` for a rule is an answer,
not an error; errors are transport failures, timeouts (100ms) and statuses the
request should never get. Per scenario psts records p50, p90, p99, max and
mean latency, successful responses per second, errors, and the CPU time the
service spent, which gives CPU per request: the cost side of speed.

## Replaying a run (`-replay`)

```
psts grade -replay results/go-claude-code-r1 go claude-code
```

grades the code of an earlier run again: each version's code as tagged in
that run's `workspace/`, built, started, tested and benchmarked `-rounds`+1
times, with no agent, no credential and no tokens. It checks the suite and
the grader, not an agent. The same code must get the same result on every
grading; a version that doesn't is reported as `UNSTABLE` and the command
exits 1. Run one after changing tests, the benchmark or the grader, before
spending a night of agent runs on them. Results go to `replays/`, in the
usual layout (`harness_cost_usd` and tokens are zero, `replay` in
`run.json` names the source).

## Output

What each file holds, field by field, and how to chart runs against each
other: [`docs/RESULTS.md`](RESULTS.md).

On a terminal the run is a dashboard, redrawn in place:

```
┌ psts · go × claude-code · default model ─────────────────────────── elapsed 50s ┐
│ tokens 394,934 / 1,000,000  ██████▍░░░░░░░░░ 39%  ~$0.84                        │
│   in 13.2k · out 51.7k · cache 330k read / 0 write · 11 calls                   │
│ agent cpu     ▁▁▁▁   0% · mem 1Mi / 4Gi · agent cpu total 0.3s                  │
├ plan ───────────────────────────────────────────────────────────────────────────┤
│ ✓ setup     images built · meter up · auth subscription                       1.4s │
│ ✓ 1.0.0     35/35 first try · 141.7k tok                                    21s │
│ ⠹ 1.1.0     17/62 · fix 1 of 2                                              28s │
│     ✓ agent   143.1k tok · 4 calls · cpu 0.1s                              8.2s │
│     ✓ build   cpu 36s · peak mem 350Mi                                      13s │
│     ✓ start   healthy                                                      0.2s │
│     ✗ test    17/62 passed, 11 problems                                    0.2s │
│     ⠹ agent   fix 1 · 110.1k tok · 3 calls                                 5.9s │
│     ○ build (fix 1)  ○ start  ○ test                                            │
│ ○ summary                                                                       │
├ agent ──────────────────────────────────────────────────────────────────────────┤
│ 08:45:54  Write main.go  +4                                                     │
│ 08:45:55  Edit  handlers.go  +6 −3                                              │
│ 08:45:56  Bash  go build ./... && go vet ./...                                  │
│ 08:45:57  ↳ tool error                                                          │
│ 08:45:57  "Fixing the vet warning, then the scripts."                           │
└─────────────────────────────────────────────────────────────────────────────────┘

```

- **Top:** tokens for the whole run against `-max-tokens`, what the run
  cost so far, and the CPU (with a short history) and memory of the
  container running now, plus the agent's CPU over the whole run.
- **Plan:** every spec version from the start. The one in progress opens
  into its phases (agent, build, start, test, and the same again per fix
  round), each ticked with its time and result; tests count up live.
  Finished versions fold to one line.
- **Agent:** what the agent is doing, read from the harness's output
  (the harness's `Parse`): files read and edited, commands run, what it
  says. psts's own steps are marked `psts`, failing tests `✗`.

Colours follow the meaning (green passed, red failed, yellow fix rounds and
edits); `NO_COLOR=1` turns them off. Without a terminal, such as in CI or
through a pipe, only one line per finished phase is printed.

Results go to `results/<language>-<harness>-<time>/` (`-out`):

| File | What |
|------|------|
| `run.json` | provenance (psts version, prompt version, image digests, harness version, model, limits) and per-version results |
| `steps.jsonl` | one row per phase (agent, build, start, test) of every round: tokens, wall time, CPU, memory, workspace size, test results |
| `model-calls.jsonl` | one line per model call: path, status, tokens, time. No content. |
| `reports/<v>-r<round>.md`, `.json` | every test report the agent got, and the full summary |
| `logs/<v>-r<round>-agent.log` | the harness's output |
| `workspace/` | the agent's working folder as the run left it |
| `history.git/` | psts's record of the workspace as a git repository: one commit per step and a tag per version (the code as it stood when that version was done). Read it with `git --git-dir=history.git log`. Runs made before 2026-12-03 have it inside `workspace/` instead |
| `agent-state/` | the harness's own state: for Claude Code, the session transcripts, memory files and settings. One folder per session with `-state fresh`, one for the run with `-state kept` |

To read the code a run produced:

```
cd results/<run>/workspace
git log --oneline              # every step: spec, agent turn, report, fix
git checkout 1.1.1             # the code at the end of a version
git diff 1.0.0 1.1.0 --stat    # what a spec update cost in code
```

## Prompts

What the agent is told lives in `prompts/v<N>/` (`task.md`, `fix.md`), as
templates. Released versions are never edited: a change is a new `v<N+1>`,
and `run.json` records which one a run used. See `prompts/README.md`.

## Languages and harnesses

```
languages/<name>/Dockerfile     toolchain image, tagged psts-lang-<name>;
                                LABEL psts.language="Go 1.27" names it in the task
harnesses/<name>/Dockerfile     FROM the language image, adds the harness
harnesses/<name>/<name>.go      how to run it and read its output; see harnesses/README.md
```

A language is only an environment: the toolchain image the agent works in
and the service is built and run on. The task says which language to write
in and nothing else; libraries, frameworks and tools are the agent's choice.

A harness is usable if it can run a prompt to completion non-interactively,
use a shell, and take its model base URL from an environment variable.

## Cost

`harness_cost_usd` in `run.json` and `steps.jsonl` is what the agent's turns
cost. Harnesses that report their own cost (Claude Code does, also on a
subscription, as the API price) are taken at their word. For the others,
psts prices the tokens the meter counted, per model that answered (the
meter reads the `model` of every response), at the list prices in
`internal/pricing/<provider>.json`. An auth can instead select the provider's
exact `usage.cost`. `cost_source` says which: `harness`, `provider`,
`list-price`, or `mixed`. A turn with an unpriced model, no model calls, or a
call that omitted provider cost gets no cost at all rather than a partial one:
add the model to the price file or fix the provider response.
`models` in `run.json` is the cost per model either way.

## Keeping the agent from peeking

| Leak | Mitigation |
| --- | --- |
| The suite (tests, future specs) | Only `workspace/` and the run's own `agent-state/` are mounted into the agent's container. |
| Other runs | One workspace per run; nothing is shared between containers. |
| The grader | Grading runs in separate containers after the agent has stopped, on a copy of the workspace without any `.git`. |
| Credentials | The agent gets a dummy. The real API key or subscription token (`-auth`) is read from the host environment by the meter only. |
| The internet | Not yet restricted: the agent container has normal egress (it needs package registries). An allowlisting egress proxy is open work. |

## Measuring

**Tokens.** All model traffic goes through the meter, which listens on the
Docker bridge gateway (never on all interfaces). It forwards to the
harness's `upstream` with the real key and counts every `usage` object in
responses, streamed or not, which covers Anthropic's and OpenAI's APIs.

**Stop-loss.** With `-max-tokens`, the meter answers `429` once the budget
is spent, the agent's container is killed, and the run ends with
`"stopped": "token budget spent"` in `run.json`. Tokens are counted as
responses arrive, so a run overshoots by at most the calls in flight.

**CPU and memory.** Every container gets its own cgroup; a sampler reads it
every second: CPU time, memory now, peak memory, and memory-time (GiB·s).
cgroup v2 (systemd or cgroupfs driver) and v1 are supported.

**Limits.** Every container has a CPU and memory cap (Docker `--cpus`,
`--memory` with no swap), the same for every language, and the caps are in
`run.json`. The agent: `-agent-cpus 4 -agent-memory 4g -agent-timeout 1h`.
`./build.sh`: `-build-cpus 4 -build-memory 4g -build-timeout 10m`. The
graded service: `-cpus 2 -memory 1g`. Containers run as root, so the agent
and `build.sh` can install anything; psts hands the files back to the host
user afterwards.

## Open

- Egress allowlist for the agent container.
- Disk use: workspace size and the agent container's writable layer.
- `runsc` (gVisor) as an option for a stronger boundary.
- Reporting rounds-to-green and tokens per version across runs.
