// Package clai is clai (github.com/baalimago/clai), run as
// clai -json query -t='*' with its JSON record stream.
package clai

import (
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing/fstest"

	"github.com/baalimago/product-story-testsuite/internal/harness"
)

//go:embed Dockerfile profile.json
var build embed.FS

//go:embed Dockerfile.local profile.json
var localBuild embed.FS

func init() { harness.Register(clai{}) }

type clai struct{}

// baseURLEnv is where psts puts the meter's URL. clai has no base URL
// variable of its own: each model's URL is in its config file, which
// Command rewrites to the meter.
const baseURLEnv = "PSTS_CLAI_BASE_URL"

// vendor is what Command needs to know about each auth mode: clai's config
// file prefix for the provider, and the model when -model is empty: clai's
// default for that provider (v1.14.0). The model is always passed, since
// clai's overall default depends on which API keys a fresh config saw.
var vendor = map[string]struct{ prefix, model string }{
	"anthropic":  {prefix: "anthropic", model: "claude-sonnet-5-5"},     // anthropic.Default
	"openai":     {prefix: "openai", model: "gpt-6-luna"},               // openai.GptDefault
	"deepseek":   {prefix: "deepseek", model: "deepseek-flash"},         // deepseek.Default
	"openrouter": {prefix: "openrouter", model: "or:openai/gpt-6-luna"}, // openrouter.Default
}

// sourceEnv selects a local clai checkout for a pre-release Docker build.
// Empty installs clai@main and needs no sibling checkout.
const sourceEnv = "PSTS_CLAI_SOURCE"

func (clai) Spec() harness.Spec {
	spec := harness.Spec{
		Name:    "clai",
		Build:   build,
		Version: []string{"sh", "-c", `clai version | sed -n 's/^version: //p'`},
		Auth: []harness.Auth{
			{Name: "anthropic", Env: "ANTHROPIC_API_KEY", Header: "x-api-key", Upstream: "https://api.anthropic.com", BaseURLEnv: baseURLEnv},
			{Name: "openai", Env: "OPENAI_API_KEY", Header: "Authorization", Upstream: "https://api.openai.com", BaseURLEnv: baseURLEnv},
			{Name: "deepseek", Env: "DEEPSEEK_API_KEY", Header: "Authorization", Upstream: "https://api.deepseek.com", BaseURLEnv: baseURLEnv},
			{Name: "openrouter", Env: "OPENROUTER_API_KEY", Header: "Authorization", Upstream: "https://openrouter.ai", BaseURLEnv: baseURLEnv, ProviderCost: true},
		},
		StateDir: "/psts-state",
		Env: map[string]string{
			// Config, model files, conversations and the previous-query
			// record that -re continues all live in the state folder.
			"CLAI_CONFIG_DIR": "/psts-state/config",
			"CLAI_CACHE_DIR":  "/psts-state/cache",
			"CLAI_MANPAGE":    "off",
			"NO_COLOR":        "1",
		},
	}
	if source := os.Getenv(sourceEnv); source != "" {
		dockerfile, err := localBuild.ReadFile("Dockerfile.local")
		if err != nil {
			panic(err)
		}
		profile, err := localBuild.ReadFile("profile.json")
		if err != nil {
			panic(err)
		}
		spec.Build = fstest.MapFS{
			"Dockerfile":   {Data: dockerfile},
			"profile.json": {Data: profile},
		}
		spec.BuildContexts = map[string]string{"clai-src": source}
	}
	return spec
}

// script points clai at the meter, then runs the turn. clai keeps each
// model's URL in <config>/<vendor>_<family>_<model>.json, written with
// defaults the first time the model is used. So the wrapper deletes the
// provider's model files, lets clai write fresh ones in a run that can't
// reach anything (no API key, a proxy that isn't there; DeepSeek's key is
// optional, so that run is stopped as soon as the file is written), and
// swaps the provider's host for the meter in them. Fresh files every turn, since the meter's URL changes
// between turns. It then prints the model the files name, as a record of
// its own, because clai's stream doesn't say.
//
// $1 prompt, $2 model, $3 config prefix, $4 key variable,
// $5 upstream as a sed pattern, $6 non-empty to continue the last query.
const script = `d="$CLAI_CONFIG_DIR"
mkdir -p "$d"
rm -f "$d/$3"_*.json
HTTPS_PROXY=http://127.0.0.1:9 HTTP_PROXY=http://127.0.0.1:9 https_proxy= http_proxy= NO_PROXY= no_proxy= \
  env -u "$4" clai -json query -cm="$2" -ephemeral -summarize=false psts </dev/null >/dev/null 2>&1 &
p=$!
i=0
while [ $i -lt 100 ] && kill -0 $p 2>/dev/null && ! ls "$d/$3"_*.json >/dev/null 2>&1; do
  sleep 0.1
  i=$((i+1))
done
kill $p 2>/dev/null || true
wait $p 2>/dev/null || true
m=""
for f in "$d/$3"_*.json; do
  if [ ! -e "$f" ]; then
    echo "psts: clai wrote no $3 model file in $d, so it can't be pointed at the meter" >&2
    exit 1
  fi
  sed -i "s#$5#$` + baseURLEnv + `#g" "$f"
  sed -i 's/"max_tokens": *[0-9][0-9]*/"max_tokens":32000/' "$f"
  m="$(sed -n 's/.*"model": *"\([^"]*\)".*/\1/p' "$f")"
done
printf '{"type":"psts_start","model":"%s"}\n' "$m"
re=""
[ -z "$6" ] || re="-re"
exec clai -json query -qs -ro -prp=/opt/psts/clai-profile.json -t='*' -summarize=false -cm="$2" $re -- "$1" </dev/null`

// Command runs one plain query: the turn ends when the model stops calling
// tools. The system prompt is psts's profile.json (-prp), with every tool clai has
// (-t='*'). -ro keeps stdout for the replies, one record per step instead of
// a stream of deltas. -re replies to the previous query, which continues its
// conversation. Conversation titles (-summarize) are off: they are extra
// model calls that aren't the agent's work. The run summary (-qs) ends the
// turn in the stream.
func (clai) Command(t harness.Turn) []string {
	v, ok := vendor[t.Auth.Name]
	if !ok {
		v = vendor["anthropic"]
	}
	model := t.Model
	if model == "" {
		model = v.model
	}
	if t.Auth.Name == "openrouter" && !strings.HasPrefix(model, "or:") {
		model = "or:" + model
	}
	resume := ""
	if t.Resume {
		resume = "1"
	}
	upstream := regexp.QuoteMeta(t.Auth.Upstream)
	if upstream == "" {
		upstream = `https://api\.anthropic\.com`
	}
	return []string{"sh", "-c", script, "clai", t.Prompt, model, v.prefix, t.Auth.Env, upstream, resume}
}

// record is one line of clai -json: every line on stdout and stderr is one
// object with a string type.
type record struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Model   string          `json:"model"`
	Name    string          `json:"name"`
	Inputs  json.RawMessage `json:"inputs"`
	OK      *bool           `json:"ok"`
	Message string          `json:"message"`
	Level   string          `json:"level"`
	Title   string          `json:"title"`
	Detail  string          `json:"detail"`
	Facts   struct {
		Outcome string `json:"outcome"` // a plain query: done, stopped
		End     string `json:"end"`     // a loop: achieved, blocked, exhausted, stopped
	} `json:"facts"`
}

// Parse reads clai's -json records. Replies are shown whole (reply), not as
// deltas; a tool call is its tool_call record and a failed one its
// tool_result with ok false; the run summary ends the turn.
func (clai) Parse(line string) []harness.Event {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "{") {
		return harness.Plain(line)
	}
	var r record
	if json.Unmarshal([]byte(line), &r) != nil {
		return harness.Plain(line)
	}
	switch r.Type {
	case "psts_start":
		return []harness.Event{{Kind: harness.Start, Model: r.Model}}
	case "reply":
		if t := strings.TrimSpace(withoutToolArgs(r.Text)); t != "" {
			return []harness.Event{{Kind: harness.Say, Text: t}}
		}
	case "tool_call":
		return []harness.Event{tool(r.Name, r.Inputs)}
	case "tool_result":
		if r.OK != nil && !*r.OK {
			return []harness.Event{{Kind: harness.ToolError}}
		}
	case "diagnostic":
		if r.Name == "clai.run_summary" {
			// Cost is left to psts: clai's estimate is incomplete. The meter
			// supplies provider cost or tokens at list price.
			return []harness.Event{{Kind: harness.Done, Failed: r.Facts.Outcome != "done" && r.Facts.End != "achieved"}}
		}
		if r.Level == "warn" || r.Level == "error" {
			return harness.Plain(r.Message)
		}
	case "progress":
		if r.Title == "retry" {
			return harness.Plain("retry: " + r.Detail)
		}
	case "error":
		return []harness.Event{{Kind: harness.Info, Text: "clai: " + harness.FirstLine(r.Message)}, {Kind: harness.Done, Failed: true}}
	case "output", "child_output":
		return harness.Plain(r.Text)
	}
	return nil
}

// withoutToolArgs drops tool arguments from the end of a reply. clai's
// Anthropic vendor streams a tool call's input JSON as reply text (v1.14.0),
// so the reply before a tool call ends in its arguments. They are cut as
// long as the text ends in a JSON object starting with `{"`.
func withoutToolArgs(text string) string {
	for {
		t := strings.TrimRight(text, " \n")
		if !strings.HasSuffix(t, "}") {
			return text
		}
		cut := -1
		for i := strings.Index(t, `{"`); i >= 0; {
			if json.Valid([]byte(t[i:])) {
				cut = i
				break
			}
			next := strings.Index(t[i+1:], `{"`)
			if next < 0 {
				break
			}
			i += 1 + next
		}
		if cut < 0 {
			return text
		}
		text = t[:cut]
	}
}

// tool maps one of clai's built-in tools to the feed: what it worked on, and
// for the tools that run commands, the command line.
func tool(name string, raw json.RawMessage) harness.Event {
	var in map[string]any
	_ = json.Unmarshal(raw, &in)
	str := func(k string) string {
		switch v := in[k].(type) {
		case string:
			return v
		case float64:
			return fmt.Sprint(v)
		case []any:
			var parts []string
			for _, p := range v {
				parts = append(parts, fmt.Sprint(p))
			}
			return strings.Join(parts, " ")
		}
		return ""
	}
	join := func(parts ...string) string {
		var out []string
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return strings.Join(out, " ")
	}
	e := harness.Event{Kind: harness.Tool, Tool: name}
	switch name {
	case "cmd", "freetext_command":
		e.Shell = str("command")
		e.Detail = e.Shell
	case "async_cmd", "async_cmd_run":
		e.Shell = join(str("command"), str("args"))
		e.Detail = e.Shell
	case "go":
		e.Shell = join("go", str("command"), str("args"))
		e.Detail = e.Shell
	case "write_file":
		verb := "+"
		if in["append"] == true {
			verb = "append +"
		}
		e.Detail = harness.Workspace(str("file_path")) + fmt.Sprintf("  %s%d", verb, harness.Lines(str("content")))
	case "apply_patch":
		e.Detail = patchSummary(str("patch"))
	case "sed":
		e.Detail = harness.Workspace(str("file_path")) + "  s/" + str("pattern") + "/" + str("repl") + "/"
	case "rows_between":
		e.Detail = harness.Workspace(str("file_path")) + fmt.Sprintf("  %s-%s", str("start_line"), str("end_line"))
	case "cat", "head", "tail":
		e.Detail = harness.Workspace(str("file"))
	case "jq":
		e.Detail = join(str("filter"), harness.Workspace(str("file")))
	case "line_count", "file_type":
		e.Detail = harness.Workspace(str("file_path"))
	case "ls", "mkdir", "file_tree":
		e.Detail = harness.Workspace(str("directory"))
	case "find":
		e.Detail = join(harness.Workspace(str("directory")), str("name"))
	case "rg":
		e.Detail = join(str("pattern"), harness.Workspace(str("path")))
	case "cp", "rsync":
		e.Detail = join(harness.Workspace(str("source")), "→", harness.Workspace(str("destination")))
	case "git":
		e.Detail = join(str("operation"), str("file"))
	case "website_text":
		e.Detail = str("url")
	}
	return e
}

// patchSummary is "path +added −removed" per file of an apply_patch patch.
func patchSummary(patch string) string {
	type file struct {
		path      string
		add, drop int
	}
	var files []*file
	var cur *file
	for _, l := range strings.Split(patch, "\n") {
		for _, h := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: "} {
			if p, ok := strings.CutPrefix(l, h); ok {
				cur = &file{path: harness.Workspace(strings.TrimSpace(p))}
				files = append(files, cur)
			}
		}
		if cur == nil || strings.HasPrefix(l, "***") {
			continue
		}
		switch {
		case strings.HasPrefix(l, "+"):
			cur.add++
		case strings.HasPrefix(l, "-"):
			cur.drop++
		}
	}
	var out []string
	for _, f := range files {
		out = append(out, fmt.Sprintf("%s  +%d −%d", f.path, f.add, f.drop))
	}
	return strings.Join(out, ", ")
}
