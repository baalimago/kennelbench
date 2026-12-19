# Harnesses

A harness is the agent under test. Each one is a self-contained folder,
`harnesses/<name>/`, that nothing else in psts knows the inside of:

```
harnesses/<name>/Dockerfile        installs the harness on the language image
harnesses/<name>/<name>.go         implements harness.Harness and registers it
harnesses/<name>/<name>_test.go    its Command and Parse, against real output
harnesses/<name>/README.md         auth, models, quirks
```

`harnesses/harnesses.go` imports every folder, one line each. Adding a
harness means a new folder and one import line, so several can be written
side by side without touching each other.

## The interface

`internal/harness`:

```go
type Harness interface {
	Spec() Spec                // name, Dockerfile, version command, auth, env, state folder
	Command(t Turn) []string   // argv for one turn: Turn{Prompt, Model, Resume, Auth}
	Parse(line string) []Event // one line of its output -> what happened
}
```

Register it from the package's `init`:

```go
//go:embed Dockerfile
var build embed.FS

func init() { harness.Register(myHarness{}) }
```

### Spec

| Field | Meaning |
|-------|---------|
| `Name` | what `psts grade <language> <name>` takes; the folder's name |
| `Build` | the docker build context, usually the embedded `Dockerfile`. It starts with `ARG BASE` / `FROM ${BASE}` (the language image, `psts-lang-<language>`) and installs the harness system-wide. The result is tagged `psts-<language>-<name>` |
| `BuildContexts` | named host directories passed to `docker build --build-context`. A Dockerfile can copy a local source checkout, including uncommitted changes |
| `Version` | argv printing the harness version, recorded in `run.json`; the leaderboard groups by it |
| `Auth` | ways to reach a provider. `-auth <name>` picks one, else the first whose `Env` is set on the host. See below |
| `Env` | extra env vars for the container |
| `StateDir` | where the harness keeps its sessions and memory in the container. psts mounts one folder there for the whole run (`agent-state/` in the results), so a turn with `Resume` can continue the last session. Empty for no state |

### Auth and the meter

The agent never holds a real credential. Each `Auth` says:

| Field | Meaning |
|-------|---------|
| `Name` | the `-auth` value, e.g. `api-key`, `subscription`, `openai` |
| `Env` | the host variable with the real credential; in the container it holds `psts-dummy-key` |
| `Header` | the header the meter sends the credential upstream in (`Bearer ` is added for `Authorization`) |
| `Upstream` | the provider's base URL, e.g. `https://api.openai.com` |
| `BaseURLEnv` | the variable the harness reads its base URL from; psts sets it to the meter |
| `BaseURLPath` | added to the meter URL in `BaseURLEnv`, for harnesses that expect `/v1` in it |
| `ProviderCost` | use the provider's exact `usage.cost`; a turn gets no cost when any model call omitted it |

The meter forwards every request to `Upstream`, counts the tokens of every
response (Anthropic Messages, OpenAI Chat Completions and Responses) and
notes which model answered. A harness whose provider is set in a config file
rather than an env var can write that file from `Command` (`sh -c`), reading
the meter URL from `BaseURLEnv`.

### Command

One turn, run to completion without asking anything, as root, in a fresh
container with the workspace at `/workspace` (the working directory). Put
the harness in its most autonomous mode: no approvals, no sandbox of its
own (the container is the sandbox). `Turn.Model` is `-model` (empty: the
harness's default); `Turn.Resume` means continue the last session in
`StateDir`.

### Parse

Turn one line of output (stdout and stderr merged) into events. Prefer the
harness's JSON event stream if it has one.

| Kind | Fields | Used for |
|------|--------|----------|
| `Start` | `Model` | the feed; models in `run.json` |
| `Say` | `Text` | the feed |
| `Tool` | `Tool` (its own name), `Detail` (what the feed shows after it: a path, a pattern), `Shell` (the command, for shell tools) | the feed; tool counts and the build/test/curl classification in `psts report` |
| `ToolError` | | tool error counts |
| `Done` | `CostUSD`, `Turns`, `Models` (cost per model), `Failed` | cost in `run.json` |
| `Info` | `Text` | the feed (`harness.Plain(line)`) |

If the harness reports no cost, leave `CostUSD` at 0: psts prices the
metered tokens at list price (`internal/pricing/<provider>.json`) and marks
`cost_source: list-price` in `run.json`. An auth with `ProviderCost` instead
uses exact provider cost and marks `cost_source: provider`. Add the provider's
models to the price file if they are missing; an incomplete cost gives no cost.

Test `Parse` against output captured from a real run of the harness.

## The harnesses

| Name | Status |
|------|--------|
| `claude-code` | done: API key or subscription (see below) |
| `codex` | done: OpenAI API key; priced at list price |
| `gemini` | done: Gemini API key; priced at list price |
| `pi` | done: Anthropic, OpenAI or DeepSeek API key; priced at list price |
| `deepseek` | done: DeepSeek API key; DeepSeek Harness (dsh), priced at list price |
| `clai` | done: Anthropic, OpenAI, DeepSeek or OpenRouter API key, psts system prompt, loop mode; OpenRouter uses provider cost, the others list price |
| `kimi` | done: Moonshot API key; Kimi Code CLI, priced at list price |
| `qwen-code` | done: Alibaba Model Studio (DashScope) API key; priced at list price |
| `opencode` | done: Anthropic or OpenAI API key; priced at list price |

## Claude Code: API key or subscription

```
ANTHROPIC_API_KEY=sk-ant-… psts grade go claude-code              # API billing
claude setup-token                                                # once, prints a token
CLAUDE_CODE_OAUTH_TOKEN=… psts grade go claude-code -auth subscription
```

Either way the credential stays on the host; the agent sees a dummy and talks
to the meter. Tokens are counted from the responses in both modes. A
subscription has usage windows, so a long run can stall on them.
