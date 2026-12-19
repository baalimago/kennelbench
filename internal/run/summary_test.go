package run

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/baalimago/product-story-testsuite/internal/harness"
	"github.com/baalimago/product-story-testsuite/internal/meter"
	"github.com/baalimago/product-story-testsuite/internal/results"
	"github.com/baalimago/product-story-testsuite/internal/suite"
)

func TestSummariseFoldsRounds(t *testing.T) {
	steps := []results.Step{
		{Phase: results.PhaseAgent, Round: 0, TokensTotal: 100, Seconds: 10, WorkspaceLines: 50},
		{Phase: results.PhaseBuild, Round: 0, Seconds: 2},
		{Phase: results.PhaseTest, Round: 0, TestsPassed: 3, TestsTotal: 10, PeakMemBytes: 5, ServiceCrashed: true, ServiceExitCode: 101},
		{Phase: results.PhaseAgent, Round: 1, TokensTotal: 40, Seconds: 4, WorkspaceLines: 60},
		{Phase: results.PhaseBuild, Round: 1, Seconds: 1},
		{Phase: results.PhaseTest, Round: 1, OK: true, TestsPassed: 10, TestsTotal: 10, PeakMemBytes: 7},
		{Phase: results.PhaseBench, Round: 1, OK: true, Bench: []results.Bench{{Scenario: "lookup", P99Ms: 4}}},
	}
	got := summarise("1.0.0", steps)
	want := results.Version{
		Version: "1.0.0", Passed: true, FixRounds: 1, FirstTryPassed: 3, FinalPassed: 10, TestsTotal: 10,
		TokensTotal: 140, AgentSeconds: 14, BuildSeconds: 3, WorkspaceLines: 60, ServicePeakMem: 7,
		ServiceCrashes: 1, Bench: []results.Bench{{Scenario: "lookup", P99Ms: 4}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

// fakeHarness reports a cost only when its log says "cost".
type fakeHarness struct{}

func (fakeHarness) Spec() harness.Spec            { return harness.Spec{Name: "fake"} }
func (fakeHarness) Command(harness.Turn) []string { return nil }
func (fakeHarness) Parse(line string) []harness.Event {
	switch line {
	case "cost":
		return []harness.Event{{Kind: harness.Done, CostUSD: 1.25, Turns: 42}}
	case "start":
		return []harness.Event{{Kind: harness.Start, Model: "claude-sonnet-5-5"}}
	}
	return nil
}

func TestTurnCost(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"claude-sonnet-5-5","usage":{"input_tokens":1000000,"output_tokens":100000}}`)
	}))
	defer up.Close()
	m, err := meter.Start("127.0.0.1:0", meter.Config{Upstream: up.URL, KeyHeader: "x-api-key", Key: "k"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	r := &runner{harness: fakeHarness{}, meter: m}

	if cost, turns, src, _ := r.turnCost("output\ncost\n", nil); cost != 1.25 || turns != 42 || src != results.CostHarness {
		t.Fatalf("reported: %v %v %q", cost, turns, src)
	}
	before := m.ByModelUsage()
	resp, err := http.Post(m.URL()+"/v1/messages", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	for i := 0; i < 200; i++ {
		if _, c := m.Total(); c >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cost, _, src, models := r.turnCost("start", before)
	if src != results.CostListPrice || cost != 3 || models["claude-sonnet-5-5"] != 3 {
		t.Fatalf("priced: %v %q %v", cost, src, models)
	}
	if cost, _, src, _ := r.turnCost("", m.ByModelUsage()); cost != 0 || src != "" {
		t.Fatalf("no tokens in the turn: %v %q", cost, src)
	}
}

func TestTurnCostUsesCompleteProviderCost(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"openai/gpt-6-luna","usage":{"prompt_tokens":1000,"completion_tokens":50,"cost":0.0125,"prompt_tokens_details":{"cached_tokens":400,"cache_write_tokens":100}}}`)
	}))
	defer up.Close()
	m, err := meter.Start("127.0.0.1:0", meter.Config{Upstream: up.URL, KeyHeader: "Authorization", Key: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	r := &runner{harness: fakeHarness{}, meter: m, auth: harness.Auth{ProviderCost: true}}

	before := m.ByModelUsage()
	resp, err := http.Post(m.URL()+"/api/v1/chat/completions", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	for i := 0; i < 200; i++ {
		if _, c := m.Total(); c >= 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cost, _, src, models := r.turnCost("", before)
	if src != results.CostProvider || cost != 0.0125 || models["openai/gpt-6-luna"] != 0.0125 {
		t.Fatalf("provider cost: %v %q %v", cost, src, models)
	}
}

func TestTurnCostRejectsIncompleteProviderCost(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/costed" {
			fmt.Fprint(w, `{"model":"openai/gpt-6-luna","usage":{"prompt_tokens":100,"completion_tokens":5,"cost":0.01}}`)
			return
		}
		fmt.Fprint(w, `{"model":"anthropic/claude-sonnet-5-5","usage":{"prompt_tokens":1000000,"completion_tokens":0}}`)
	}))
	defer up.Close()
	m, err := meter.Start("127.0.0.1:0", meter.Config{Upstream: up.URL, KeyHeader: "Authorization", Key: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	r := &runner{harness: fakeHarness{}, meter: m, auth: harness.Auth{ProviderCost: true}}

	before := m.ByModelUsage()
	for _, path := range []string{"/costed", "/missing"} {
		resp, err := http.Post(m.URL()+path, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		io.ReadAll(resp.Body)
		resp.Body.Close()
	}
	for i := 0; i < 200; i++ {
		if _, c := m.Total(); c >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if cost, _, src, models := r.turnCost("", before); cost != 0 || src != "" || models["openai/gpt-6-luna"] != 0 {
		t.Fatalf("incomplete provider cost gave %v %q %v", cost, src, models)
	}
}

func TestTurnCostProviderWithoutCallsHasNoSource(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer up.Close()
	m, err := meter.Start("127.0.0.1:0", meter.Config{Upstream: up.URL, KeyHeader: "Authorization", Key: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	r := &runner{harness: fakeHarness{}, meter: m, auth: harness.Auth{ProviderCost: true}}
	if cost, _, src, _ := r.turnCost("", nil); cost != 0 || src != "" {
		t.Fatalf("turn without calls gave %v %q", cost, src)
	}
}

func TestCostSource(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		reported, priced, provider bool
		want                       string
	}{
		{name: "none"},
		{name: "harness", reported: true, want: results.CostHarness},
		{name: "list price", priced: true, want: results.CostListPrice},
		{name: "provider", provider: true, want: results.CostProvider},
		{name: "mixed", reported: true, provider: true, want: results.CostMixed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &runner{reported: tc.reported, priced: tc.priced, provider: tc.provider}
			if got := r.costSource(); got != tc.want {
				t.Fatalf("costSource = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSlowServiceFailsVersion(t *testing.T) {
	slow := []results.Step{
		{Phase: results.PhaseTest, Round: 0, OK: true, TestsPassed: 10, TestsTotal: 10},
		{Phase: results.PhaseBench, Round: 0, OK: false},
	}
	if v := summarise("1.1.0", slow); v.Passed || !v.TooSlow || v.SlowRounds != 1 {
		t.Fatalf("a failed speed gate should fail the version: %+v", v)
	}
	fixed := append(slow,
		results.Step{Phase: results.PhaseTest, Round: 1, OK: true, TestsPassed: 10, TestsTotal: 10},
		results.Step{Phase: results.PhaseBench, Round: 1, OK: true},
	)
	if v := summarise("1.1.0", fixed); !v.Passed || v.TooSlow || v.SlowRounds != 1 || v.FixRounds != 1 {
		t.Fatalf("a fix round that is fast enough should pass: %+v", v)
	}
}

func TestResumeBySession(t *testing.T) {
	out := t.TempDir()
	os.MkdirAll(filepath.Join(out, "agent-state"), 0o755)
	os.WriteFile(filepath.Join(out, "agent-state", "session"), []byte("x"), 0o644)
	for _, c := range []struct {
		session string
		version string
		round   int
		want    bool
	}{
		{SessionRun, "2.0.0", 0, true},
		{SessionRun, "1.1.0", 2, true},
		{SessionMajor, "2.0.0", 0, false},
		{SessionMajor, "2.0.0", 1, true},
		{SessionMajor, "2.1.0", 0, true},
		{SessionMajor, "1.1.1", 0, true},
		{SessionVersion, "1.1.0", 0, false},
		{SessionVersion, "1.1.0", 1, true},
		{SessionTurn, "1.1.0", 0, false},
		{SessionTurn, "1.1.0", 1, false},
	} {
		r := &runner{cfg: Config{Out: out, Session: c.session, State: StateKept}}
		r.spec.StateDir = "/psts-state"
		if got := r.resume(suite.MustVersion(c.version), c.round); got != c.want {
			t.Errorf("%s %s round %d: resume %v, want %v", c.session, c.version, c.round, got, c.want)
		}
	}
	empty := &runner{cfg: Config{Out: t.TempDir(), Session: SessionRun}}
	empty.spec.StateDir = "/psts-state"
	if empty.resume(suite.MustVersion("1.1.0"), 1) {
		t.Error("nothing to resume before the first turn")
	}
}

// With fresh state every session has its own folder, so a new session
// starts with nothing and a fix round finds its version's session.
func TestStateDirBySession(t *testing.T) {
	out := t.TempDir()
	dir := func(state, session, version string, round int) string {
		r := &runner{cfg: Config{Out: out, Session: session, State: state}}
		rel, _ := filepath.Rel(out, r.stateDir(suite.MustVersion(version), round))
		return rel
	}
	for _, c := range []struct {
		state, session, version string
		round                   int
		want                    string
	}{
		{StateKept, SessionVersion, "2.1.0", 1, "agent-state"},
		{StateFresh, SessionVersion, "2.1.0", 0, "agent-state/2.1.0"},
		{StateFresh, SessionVersion, "2.1.0", 2, "agent-state/2.1.0"},
		{StateFresh, SessionMajor, "2.1.0", 0, "agent-state/2.0.0"},
		{StateFresh, SessionRun, "2.1.0", 0, "agent-state/run"},
		{StateFresh, SessionTurn, "2.1.0", 1, "agent-state/2.1.0-r1"},
	} {
		if got := dir(c.state, c.session, c.version, c.round); got != c.want {
			t.Errorf("%s %s %s round %d: %s, want %s", c.state, c.session, c.version, c.round, got, c.want)
		}
	}
	r := &runner{cfg: Config{Out: out, Session: SessionVersion, State: StateFresh}}
	r.spec.StateDir = "/psts-state"
	os.MkdirAll(filepath.Join(out, "agent-state", "1.0.0"), 0o755)
	os.WriteFile(filepath.Join(out, "agent-state", "1.0.0", "session"), []byte("x"), 0o644)
	if r.resume(suite.MustVersion("1.1.0"), 0) || r.resume(suite.MustVersion("1.1.0"), 1) {
		t.Error("1.1.0 must not continue 1.0.0's session, nor a session it never had")
	}
	if !r.resume(suite.MustVersion("1.0.0"), 1) {
		t.Error("a fix round at 1.0.0 continues 1.0.0's session")
	}
}

func TestFullBenchAtCheckpoints(t *testing.T) {
	var story []suite.Version
	for _, v := range []string{"1.0.0", "1.1.0", "1.2.0", "1.3.0", "1.4.0", "2.0.0", "2.1.0", "2.2.0", "2.3.0", "3.0.0", "3.1.0"} {
		story = append(story, suite.MustVersion(v))
	}
	r := &runner{story: story}
	var full []string
	for _, v := range story {
		if r.fullBench(v) {
			full = append(full, v.String())
		}
	}
	// Scenarios start at 1.1.0, 1.2.0, 2.1.0 and 3.0.0; 1.4.0 and 2.3.0 end
	// a major; 3.1.0 ends the run.
	want := "1.1.0 1.2.0 1.4.0 2.1.0 2.3.0 3.0.0 3.1.0"
	if got := strings.Join(full, " "); got != want {
		t.Fatalf("full benchmarks at %s, want %s", got, want)
	}
	r.cfg.BenchFull = true
	if !r.fullBench(story[3]) {
		t.Fatal("-bench-full runs everything everywhere")
	}
}
