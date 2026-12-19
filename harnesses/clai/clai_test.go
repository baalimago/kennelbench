package clai

import (
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/baalimago/product-story-testsuite/internal/harness"
)

// The testdata is real clai -json output (v1.14.0 plus the vendor fixes in
// baalimago/clai#194) from Command's script, against a scripted Anthropic
// Messages / OpenAI Responses / Chat Completions server behind psts's
// meter: a first turn, a resumed turn (-re), an OpenAI and a DeepSeek turn,
// each a loop that ends with complete_task.
func feed(t *testing.T, file string) []string {
	t.Helper()
	b, err := os.ReadFile("testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		out = append(out, harness.FeedLines(clai{}, line)...)
	}
	return out
}

func TestFeedAnthropic(t *testing.T) {
	want := []string{
		"session started · claude-sonnet-5-5",
		`"Writing the server. …"`,
		"write_file main.go  +3",
		"cmd   cat main.go && go version",
		"cat   /nope/missing.txt",
		"↳ tool error",
		`"All builds."`,
		"complete_task",
		`"Done: the server builds."`,
		"done",
	}
	if got := feed(t, "anthropic.jsonl"); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	want = []string{"session started · claude-sonnet-5-5", `"All builds."`, "complete_task", `"Done: the server builds."`, "done"}
	if got := feed(t, "anthropic-resume.jsonl"); !reflect.DeepEqual(got, want) {
		t.Errorf("resume: got  %q\nwant %q", got, want)
	}
}

func TestFeedOpenAI(t *testing.T) {
	want := []string{
		"session started · gpt-5.5",
		"cmd   go build ./... && echo ok",
		"↳ tool error",
		"complete_task",
		`"Built and checked."`,
		"done",
	}
	if got := feed(t, "openai.jsonl"); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestFeedDeepSeek(t *testing.T) {
	want := []string{
		"session started · deepseek-flash",
		`"Checking the build."`,
		"cmd   go vet ./...",
		"↳ tool error",
		"complete_task",
		`"Vet is clean."`,
		"done",
	}
	if got := feed(t, "deepseek.jsonl"); !reflect.DeepEqual(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func TestResult(t *testing.T) {
	b, err := os.ReadFile("testdata/anthropic.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	r := harness.Read(clai{}, string(b))
	if r.Reported || r.Failed || len(r.Models) != 1 {
		t.Fatalf("%+v", r)
	}
	if _, ok := r.Models["claude-sonnet-5-5"]; !ok {
		t.Fatalf("models %v", r.Models)
	}
}

// Lines clai printed when a run failed (an unreachable provider, a stream
// with nothing in it, a loop that ran out of iterations), and a v1.14.0
// Anthropic reply carrying tool arguments.
func TestFailures(t *testing.T) {
	for line, want := range map[string][]string{
		`{"type":"progress","title":"retry","row":"deepseek-chat","state":"update","detail":"attempt 1/4 in 1s: connection failed: Forbidden"}`:                            {"retry: attempt 1/4 in 1s: connection failed: Forbidden"},
		`{"type":"diagnostic","name":"clai.run_summary","subsystem":"clai","level":"info","message":"query stopped in 0s","facts":{"outcome":"stopped","tokens_in":1000}}`: {"stopped with an error · done"},
		`{"type":"error","message":"unexpected provider response, status: 200, body: the provider returned no completion","causes":[]}`:                                    {"clai: unexpected provider response, status: 200, body: the provider returned no completion", "stopped with an error · done"},
		`psts: clai wrote no anthropic model file in /psts-state/config, so it can't be pointed at the meter`:                                                              {"psts: clai wrote no anthropic model file in /psts-state/config, so it can't be pointed at the meter"},
		`{"type":"chat","id":"01a2365a"}`: nil,
		`{"type":"diagnostic","name":"clai.run_summary","subsystem":"clai","level":"info","message":"loop exhausted after 10/10 iterations in 0s","facts":{"end":"exhausted","iterations":10,"max_iterations":10}}`: {"stopped with an error · done"},
		`{"type":"error","message":"loop reached the -max-iterations limit (10) without completing the goal","causes":[]}`:                                                                                          {"clai: loop reached the -max-iterations limit (10) without completing the goal", "stopped with an error · done"},
		`{"type":"reply","text":"Writing the server.\nThen testing.{\"content\":\"package main\\n\",\"file_path\":\"main.go\"}"}`:                                                                                   {`"Writing the server. …"`},
	} {
		if got := harness.FeedLines(clai{}, line); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\ngot  %q\nwant %q", line, got, want)
		}
	}
	r := harness.Read(clai{}, `{"type":"error","message":"boom"}`)
	if !r.Failed {
		t.Fatal("an error record should fail the turn")
	}
}

func TestToolArgsCutFromReply(t *testing.T) {
	for in, want := range map[string]string{
		`Writing it.{"file_path":"a.go","content":"x {\"y\": 1}"}`: "Writing it.",
		`{"command":"ls"}{"file":"b"}`:                             "",
		`Use {"a": 1} here.`:                                       `Use {"a": 1} here.`,
		`Plain answer.`:                                            "Plain answer.",
		`Ends in a brace }`:                                        "Ends in a brace }",
	} {
		if got := withoutToolArgs(in); got != want {
			t.Errorf("%s: got %q, want %q", in, got, want)
		}
	}
}

func TestTools(t *testing.T) {
	for _, c := range []struct {
		name, in, detail, shell string
	}{
		{"go", `{"command":"test","args":"./..."}`, "go test ./...", "go test ./..."},
		{"async_cmd", `{"command":"./server","args":["-port","8080"]}`, "./server -port 8080", "./server -port 8080"},
		{"apply_patch", `{"patch":"*** Begin Patch\n*** Update File: /workspace/main.go\n@@\n-a\n+b\n+c\n*** Add File: x.go\n+package x\n*** End Patch"}`, "main.go  +2 −1, x.go  +1 −0", ""},
		{"sed", `{"file_path":"/workspace/a.go","pattern":"foo","repl":"bar"}`, "a.go  s/foo/bar/", ""},
		{"rows_between", `{"file_path":"a.go","start_line":3,"end_line":9}`, "a.go  3-9", ""},
		{"rg", `{"pattern":"TODO","path":"/workspace/internal"}`, "TODO internal", ""},
		{"write_file", `{"file_path":"/workspace/log","content":"a\nb","append":true}`, "log  append +2", ""},
	} {
		e := tool(c.name, []byte(c.in))
		if e.Detail != c.detail || e.Shell != c.shell {
			t.Errorf("%s: detail %q shell %q, want %q %q", c.name, e.Detail, e.Shell, c.detail, c.shell)
		}
	}
}

func TestCommand(t *testing.T) {
	h := clai{}
	if err := harness.Check(h); err != nil {
		t.Fatal(err)
	}
	auth := func(name string) harness.Auth {
		for _, a := range h.Spec().Auth {
			if a.Name == name {
				return a
			}
		}
		t.Fatalf("no auth %s", name)
		return harness.Auth{}
	}
	got := h.Command(harness.Turn{Prompt: "do it", Resume: true, Auth: auth("anthropic")})
	if got[0] != "sh" || got[1] != "-c" || !reflect.DeepEqual(got[3:], []string{"clai", "do it", "claude-sonnet-5-5", "anthropic", "ANTHROPIC_API_KEY", `https://api\.anthropic\.com`, "1"}) {
		t.Fatalf("%q", got)
	}
	got = h.Command(harness.Turn{Prompt: "p", Model: "gpt-5.5", Auth: auth("openai")})
	if !reflect.DeepEqual(got[3:], []string{"clai", "p", "gpt-5.5", "openai", "OPENAI_API_KEY", `https://api\.openai\.com`, ""}) {
		t.Fatalf("%q", got)
	}
	if got := h.Command(harness.Turn{Prompt: "p", Auth: auth("openai")}); got[5] != "gpt-6-luna" {
		t.Fatalf("openai default model: %q", got[5])
	}
	if got := h.Command(harness.Turn{Prompt: "p", Auth: auth("deepseek")}); !reflect.DeepEqual(got[5:9], []string{"deepseek-flash", "deepseek", "DEEPSEEK_API_KEY", `https://api\.deepseek\.com`}) {
		t.Fatalf("deepseek: %q", got[5:9])
	}
	for _, model := range []string{"", "openai/gpt-6-luna", "or:openai/gpt-6-luna"} {
		got := h.Command(harness.Turn{Prompt: "p", Model: model, Auth: auth("openrouter")})
		if !reflect.DeepEqual(got[5:9], []string{"or:openai/gpt-6-luna", "openrouter", "OPENROUTER_API_KEY", `https://openrouter\.ai`}) {
			t.Errorf("openrouter model %q: %q", model, got[5:9])
		}
	}
	if _, err := build.ReadFile("profile.json"); err != nil {
		t.Fatalf("profile.json is not in the build context: %v", err)
	}
	dockerfile, err := build.ReadFile("Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dockerfile), "go install github.com/baalimago/clai@${CLAI_VERSION}") || strings.Contains(string(dockerfile), "clai-src") {
		t.Fatalf("default Dockerfile does not install clai@main:\n%s", dockerfile)
	}
}

func TestClaiBuildSource(t *testing.T) {
	t.Setenv(sourceEnv, "")
	if spec := (clai{}).Spec(); len(spec.BuildContexts) != 0 {
		t.Fatalf("default build has local contexts: %v", spec.BuildContexts)
	}
	t.Setenv(sourceEnv, "/tmp/other-clai")
	spec := (clai{}).Spec()
	if got := spec.BuildContexts["clai-src"]; got != "/tmp/other-clai" {
		t.Fatalf("source override = %q", got)
	}
	dockerfile, err := fs.ReadFile(spec.Build, "Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dockerfile), "COPY --from=clai-src") {
		t.Fatalf("local Dockerfile does not use the source context:\n%s", dockerfile)
	}
}
