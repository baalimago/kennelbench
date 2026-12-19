# Results

Every run writes its numbers in a shape meant for analysis, and
`psts report` turns any number of runs into charts and CSV.

```
psts grade -runs 5 go claude-code     # -> results/go-claude-code-<time>-1 ... -5
psts grade -runs 5 rust claude-code
psts report results                   # -> report/report.html and CSV files
```

One run says little about a language: the same agent on the same task
varies from run to run. So `psts report` compares **groups**: the runs of
one language with one harness and model. Every number is the mean over the
group's runs with its spread (standard deviation, median, lowest and
highest run), and every run stays visible.

`report.html` is one self-contained page:

- **Groups:** one row per group: cost, tokens, agent time, versions passed,
  fix rounds, first-try pass rate, versions whose tests all passed first
  try and versions that also passed the speed gate first try, lines of code, churn, tests written,
  dependencies, test-suite runs, curl calls, crashes, and how similar the
  group's solutions are. Hover a cell for median and range.
- **Spread across runs:** one chart per metric, a row per group, a dot per
  run, the mean as a tick and the range as a line; also benchmark p99 and
  CPU per request per scenario, and memory under load, at the newest
  version.
- **Across the story:** per spec version, the group's mean as a line and
  its lowest to highest run as a band: cost, tokens, agent time, fix
  rounds, first-try pass rate, lines of code, lines changed, tests written,
  tool calls, curl calls, build time, p99 per scenario, and similarity
  between runs.
- **Run by run:** per group, a table of its runs, how alike their code is
  (a matrix), and for each run its versions one by one.
- **Every run, line by line:** the per-run lines, coloured by language.

Checkboxes at the top show and hide groups. The CSVs hold the same numbers
for a notebook or a spreadsheet.

## What psts report reads from the code and the logs

Code metrics come from each run's `history.git/` at every version's tag,
counting only the agent's files (not `SPEC/`, `TASK.md`, `REPORT.md`, nor
committed `node_modules/`, `target/` and the like):

| Field | Meaning |
|-------|---------|
| `files`, `source_files` | tracked files; those in a programming language |
| `code_lines`, `comment_lines`, `blank_lines` | source lines by kind |
| `test_files`, `test_lines`, `test_cases` | tests the agent wrote: test files by each language's convention (`_test.go`, `*.test.ts`, `src/test/`, `tests/`...) and Rust `#[cfg(test)]` modules; `test_cases` counts `func Test`, `#[test]`, `@Test`, `it(`/`test(` and `def test_` |
| `dependencies` | direct dependencies in `go.mod`, `Cargo.toml`, `package.json`, `pom.xml`, Gradle files, `requirements.txt` |
| `lines_added`, `lines_removed` | `git diff --numstat` since the previous version's tag |

Agent metrics come from `logs/<v>-r<round>-agent.log`, summed over a
version's rounds (Claude Code's stream-json; other harnesses give zeros):

| Field | Meaning |
|-------|---------|
| `tool_calls`, `tool_errors` | every tool use, and the results marked as errors |
| `shell_commands` | Bash tool calls; each is also sorted into the kinds below (one command can be several) |
| `builds` | compiling, type checking, installing dependencies, `./build.sh` |
| `test_runs` | running a test suite: `go test`, `cargo test`, `mvn test`, `npm test`, `vitest`... |
| `http_probes` | calling the service by hand: `curl`, `wget` |
| `starts` | starting the service: `./start.sh`, `go run`, `java -jar`... |
| `scripts` | editing code with `python`, `perl` or `sed -i` |

**Similarity** between two runs at a version is the share of five-token
sequences their source has in common (Jaccard), with comments, layout and
string contents left out: 100% is the same code, independent solutions to
the same task in the same language land well below. A group's similarity
is the mean over all pairs of its runs.

**Maintainability**: what keeping a codebase alive costs, from version to
version of one run (also in `code.csv`):

| Field | Meaning |
|-------|---------|
| `files_touched` | source files added, changed or removed since the previous version: how far a change spreads |
| `spec_lines_changed` | lines changed in `SPEC/openapi.yaml`: how big the asked-for change was, to set `files_touched` against |
| `kept_from_previous` | share of the previous version's five-token sequences still in this one. Adding code doesn't lower it; replacing code does |
| `rewrite` | `kept_from_previous` under 40%: most of the old code was thrown away |
| `survival` | of the source lines this version added, the share `git blame` still finds at the last version |
| `regressions` | tests that passed at the end of the previous version and fail on this version's first try |

Per run the report adds the **cost slope**: the least-squares slope of a
version's cost against the code lines it started with, in dollars per
1,000 lines. Near zero means a big codebase is no harder to change than a
small one; the steeper it is, the more each line costs to carry.

Report files:

| File | One row per |
|------|-------------|
| `runs.csv` | run |
| `versions.csv` | run and spec version (run.json's `versions`) |
| `steps.csv` | phase (steps.jsonl) |
| `bench.csv` | run, version and benchmark scenario |
| `code.csv` | run and version: the code and agent metrics above |
| `groups.csv` | group and metric: runs, mean, median, sd, min, max |
| `similarity.csv` | group, version and pair of runs |

## Files in a results directory

| File | One row per | Use |
|------|-------------|-----|
| `run.json` | run | provenance and totals, with a `versions` summary |
| `steps.jsonl` | phase of a round of a version | the raw measurements |
| `model-calls.jsonl` | model call | tokens, status and provider cost when reported, no content |
| `reports/<v>-r<round>.md`, `.json` | test run | what the agent was told |
| `logs/<v>-r<round>-agent.log` | agent turn | the harness's own output |
| `workspace/` | | the agent's working folder as the run left it |
| `history.git/` | | psts's record of the workspace: one commit per step, one tag per version |
| `agent-state/` | | the harness's state (Claude Code: session transcripts, memory files): one folder per session with `-state fresh`, one for the run with `-state kept` |
| `db/<v>-r<round>.sql`, `.tar.gz` | round, with `-db` | the database after the round: a `pg_dump`, and the data directory the next version restores |

Every row in `steps.jsonl` carries `run`, `language`, `harness` and
`model`, so rows from many runs can be concatenated and grouped without
joins. `schema` is the format version; it changes when a field changes
meaning or is removed, and `psts report` refuses a schema it doesn't know.

## steps.jsonl

A round is the agent's turn followed by grading: round 0 is the task, 1 and
up are fix rounds. Each round has an `agent`, `build`, `start` and `test`
row, in that order. A build or start that fails is followed directly by a
`test` row with no tests passed. From 1.1.0, a round whose tests pass, and
the last round of a version, end with a `bench` row (see
[HARNESS.md](HARNESS.md#benchmarks)); its `ok` is false when the service
failed the speed gate, with the reason in `detail`.

| Field | Phases | Meaning |
|-------|--------|---------|
| `run`, `language`, `harness`, `model` | all | identity; `run` is the results directory name |
| `version`, `round`, `phase`, `ok` | all | where in the story, and whether the phase succeeded |
| `started`, `seconds` | all | wall time |
| `tokens_input`, `tokens_output`, `tokens_cache_write`, `tokens_cache_read`, `tokens_total` | agent | counted by the meter from the provider's `usage` |
| `model_calls` | agent | calls through the meter |
| `cpu_seconds`, `peak_mem_bytes`, `mem_gib_seconds` | agent, build, test, bench | from the container's cgroup. `test` holds the service's totals over start and tests; `bench` what seeding and the benchmarks added |
| `db_cpu_seconds`, `db_peak_mem_bytes` | test, bench, with `-db` | the same for the database |
| `workspace_files`, `workspace_lines`, `workspace_bytes` | agent | tracked files after the turn, without `SPEC/`, `TASK.md`, `REPORT.md`; lines of text files only |
| `harness_cost_usd`, `harness_turns` | agent | what the harness reports about itself for this turn, when it does (Claude Code does). A resumed session reports its total so far; psts records what the turn added |
| `exit_code` | agent | the harness's exit status |
| `tests_passed`, `tests_total`, `problems` | test | `problems` is the number of distinct root causes in the report |
| `service_crashed`, `service_exit_code`, `service_oom_killed` | test, bench | the service died during the phase, with its exit code (a Rust panic is 101, a Go panic 2; 137 with `service_oom_killed` is the memory limit). Its last 200 log lines are kept in `logs/<v>-r<round>-<phase>-crash.log` |
| `crash_test` | test | the first test whose request got no answer once the service was down: where it died |
| `bench` | bench | one entry per scenario, fields below |
| `seed_seconds`, `seed_requests` | bench | loading the benchmark data: how long it took and how many requests (how far it got, when it failed) |
| `detail` | any | why a phase failed or stopped |

## run.json

Provenance: `psts`, `language`, `language_name` (as the task named it),
`harness`, `harness_version`, `model`, `auth`, `prompts`, `images` (image
digests), limits, `max_tokens`, `rounds`, `started`, `ended`, `stopped`.

Totals: `tokens_*`, `model_calls`, `harness_cost_usd`, `agent_seconds`,
`agent_cpu_seconds`, `versions_passed`. `cost_source` is `harness`, `provider`,
`list-price`, `mixed`, or empty when no turn has a complete cost. `provider`
means every model call reported exact `usage.cost`; a missing cost gives the
turn no cost rather than a list-price fallback.

`versions`, one per spec version: `passed`, `fix_rounds`,
`first_try_passed`, `first_try_tests` (every test passed on the first try), `first_try_gate` (and the speed gate too), `final_passed`, `tests_total`, `tokens_total`,
`model_calls`, `harness_cost_usd`, `agent_seconds`, `agent_cpu_seconds`,
`build_seconds`, `workspace_lines`, `service_peak_mem_bytes`, `service_crashes` (test and bench phases in which the service died, over all rounds), `slow_rounds` (rounds that failed the speed gate), `too_slow` (the last round did: the tests pass but the version fails), `bench`. `service_crashes` is also summed for the whole run.

`replay`: the run whose code was graded again with no agent (`psts grade -replay`); empty for a real run.

Repeats: `series` (shared by the runs of one `psts grade -runs N`) and
`repeat` (1 to N). `session`: how long an agent session lasted (`major`,
`version`, `run` or `turn`; empty in runs from before the option, which were `run`).

Benchmark load: `bench_rate`, `bench_warmup_seconds`, `bench_seconds`,
`bench_animals` (`bench_rate` 0: benchmarks were off), and the speed gate:
`bench_timeout_seconds`, `bench_max_timeout_pct`, `bench_seed_timeout_seconds`; `bench_full` when every
scenario ran at every version (`-bench-full`). `database`: the Postgres image the service kept its data in (`-db`),
empty without one. Compare benchmark
numbers only between runs with the same load and limits.

## Benchmark entries

One per scenario, in a `bench` row and in `versions[].bench`, and one row
each in `bench.csv` (with `run`, `language`, `harness`, `model`, `version`).

| Field | Meaning |
|-------|---------|
| `scenario`, `rate`, `seconds` | what ran: requests per second asked for, measured window |
| `requests`, `errors`, `dropped` | requests measured; transport errors, timeouts and unexpected statuses; requests not sent because 512 were already in flight |
| `rps` | successful responses per second |
| `p50_ms`, `p90_ms`, `p99_ms`, `max_ms`, `mean_ms` | latency from when each request was due |
| `cpu_seconds`, `mem_bytes` | the service's CPU time in the measured window, and memory in use at its end |
| `db_cpu_seconds` | with `-db`: the database's CPU time in the window |
| `statuses` | count per HTTP status (`error` for no response) |
| `retried` | the scenario was over the speed gate once and ran again; these are the second try's numbers |
