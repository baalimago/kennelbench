# clai

[clai](https://github.com/baalimago/clai), installed from `main` in a Go
build stage and copied onto the language image, with
`ripgrep tree jq file rsync` so all of its file tools load. clai is the
harness for running "vanilla" models: psts sets the system prompt, clai
supplies the tools and the agent loop. One turn is

```
clai -json query -qs -ro -prp=/opt/psts/clai-profile.json -t='*' -summarize=false -cm=<model> [-re] -- "<prompt>"
```

```
ANTHROPIC_API_KEY=sk-ant-… psts grade go clai                        # claude-sonnet-5-5
ANTHROPIC_API_KEY=sk-ant-… psts grade go clai -model claude-opus-5-5
OPENAI_API_KEY=sk-…        psts grade go clai -auth openai            # gpt-6-luna
DEEPSEEK_API_KEY=sk-…      psts grade go clai -auth deepseek          # deepseek-flash
OPENROUTER_API_KEY=sk-or-… psts grade go clai -auth openrouter        # or:openai/gpt-6-luna
```

- **Source.** By default, Docker installs `github.com/baalimago/clai@main`.
  Set `CLAI_VERSION` in the Dockerfile to select another released revision.
  For a pre-release checkout, set `PSTS_CLAI_SOURCE` to its host path. This
  selects `Dockerfile.local` and passes the checkout as the named `clai-src`
  build context, including uncommitted changes.
- **Auth.** `anthropic`, `openai`, `deepseek` or `openrouter`, whichever key
  is set, in that order. `-model` has to be that provider's model: clai picks
  the vendor from the model name. OpenRouter models take the `or:` prefix;
  the harness adds it when it is missing. Without `-model` it is clai's
  default for the provider.
- **System prompt.** [`profile.json`](profile.json), copied into the image
  and passed with `-prp`: a short, model-neutral "you work alone, decide for
  yourself, build and run what you write" prompt, plus every tool. Edit it
  to change what the models are told.
- **No loop.** A turn is one plain query, which ends when the model stops
  calling tools; anything but `done` in clai's run summary (`-qs`) marks it
  failed.
  `-l` is not used: Sonnet ended every turn with a summary and no
  `complete_task`, so clai restarted the finished work in a fresh session,
  a quarter to a third of all steps.
- **Output.** `-ro` keeps stdout for the replies: one `reply` record per
  step instead of a stream of deltas. Tool calls and results come on stderr,
  which psts merges.
- **Pointing clai at the meter.** clai has no base URL variable. Each model's
  URL is in `<config>/<vendor>_<family>_<model>.json`, written with defaults
  the first time a model is used. So every turn, a `sh -c` wrapper deletes
  the provider's model files, has clai write fresh ones in a run that can't
  reach anything (no key, a proxy that isn't there, stopped as soon as the
  file exists, since DeepSeek's key is optional), and swaps the provider's
  host in them for the meter. Then it prints `{"type":"psts_start","model":…}`,
  since clai's stream doesn't name the model.
- **State.** `CLAI_CONFIG_DIR` and `CLAI_CACHE_DIR` are in the state folder.
  A resumed turn is `-re`, a reply to the previous query, which continues its
  conversation.
- **Kept from clai.** Per-model request settings (Anthropic: temperature
  0.5), no tool-call or token limit. The one exception is Anthropic's
  `max_tokens`: the wrapper raises clai's 8192 to 32000 in the model file,
  since Sonnet's replies writing a whole Rust service were cut off at 8192
  in every iteration of the loop then in use. Conversation titles
  (`-summarize`) are off: they are extra model calls that aren't the agent's
  work.
- **Cost.** OpenRouter uses the exact `usage.cost` from every model response
  and records `cost_source: provider`. A repeated streaming cost is cumulative,
  so the meter keeps the latest maximum, not the sum. A turn with no calls or
  any call that omitted cost gets no cost. The other providers use the meter's
  tokens at list price (`internal/pricing/anthropic.json`, `openai.json`,
  `deepseek.json`), not clai's estimate.

## clai fixes this needs (baalimago/clai#194)

- The DeepSeek vendor ignored the model file's `url` and always called
  api.deepseek.com, so it couldn't go through the meter. Fixed in the PR.
  The local OpenRouter fix does the same for openrouter.ai.
  xai, mistral, gemini, berget and inception have the same
  pattern.
- The Anthropic vendor streamed a tool call's input JSON as reply text, so
  the `reply` before a `tool_call` ended in its arguments. Fixed in the PR;
  Parse still cuts them off for released clai.

Still open in clai: text the model writes before a tool call is left out of
the history sent back to it (only the `tool_use` is kept), and an
`ANTHROPIC_BASE_URL`-style variable would turn the wrapper into a plain
command.

`testdata/` is real `clai -json` output from the wrapper (clai v1.14.0 with
#194), against a scripted Anthropic Messages, OpenAI Responses and Chat
Completions server behind psts's meter.

The local OpenRouter fix also derives the price-catalog URL from the configured
chat endpoint. Chat completions, catalog requests and modality lookups use the
meter's rewritten host.

Run the scripted container test with a local source checkout. The test builds
`psts-go-clai`. It uses fake credentials and no paid inference.

```bash
PSTS_DOCKER_TESTS=1 PSTS_CLAI_SOURCE=/path/to/clai go test ./harnesses/clai -run TestOpenRouterDockerIntegration -v -count=1
```
