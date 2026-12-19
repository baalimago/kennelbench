// Package results is the recorded output of a run, in a shape meant for
// analysis: every row in steps.jsonl carries the run's identity (run,
// language, harness, model), so rows from any number of runs can be
// concatenated and grouped without joins. docs/RESULTS.md describes the
// fields; Schema changes when a field changes meaning or goes away.
package results

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Schema is the version of this format.
const Schema = 1

// Phases, in the order they happen within one round.
const (
	PhaseAgent = "agent"
	PhaseBuild = "build"
	PhaseStart = "start"
	PhaseTest  = "test"
	PhaseBench = "bench"
)

// Step is one line of steps.jsonl: one phase of one round of one version.
type Step struct {
	Schema   int    `json:"schema"`
	Run      string `json:"run"`
	Language string `json:"language"`
	Harness  string `json:"harness"`
	Model    string `json:"model"`
	Version  string `json:"version"`
	Round    int    `json:"round"` // 0 = the task, 1.. = fix rounds
	Phase    string `json:"phase"`
	OK       bool   `json:"ok"`

	Started time.Time `json:"started"`
	Seconds float64   `json:"seconds"`

	// Model use during the phase (agent phases only).
	TokensInput      int64 `json:"tokens_input"`
	TokensOutput     int64 `json:"tokens_output"`
	TokensCacheWrite int64 `json:"tokens_cache_write"`
	TokensCacheRead  int64 `json:"tokens_cache_read"`
	TokensTotal      int64 `json:"tokens_total"`
	ModelCalls       int64 `json:"model_calls"`

	// The container the phase ran in: the agent's, the build's, or the
	// service's (start and test share it, so test holds the service's
	// totals).
	CPUSeconds    float64 `json:"cpu_seconds"`
	PeakMemBytes  int64   `json:"peak_mem_bytes"`
	MemGiBSeconds float64 `json:"mem_gib_seconds"`
	// The database's share, for test and bench phases of runs with one.
	DBCPUSeconds   float64 `json:"db_cpu_seconds,omitempty"`
	DBPeakMemBytes int64   `json:"db_peak_mem_bytes,omitempty"`

	// After an agent phase: the workspace as committed (tracked files).
	WorkspaceFiles int64 `json:"workspace_files,omitempty"`
	WorkspaceLines int64 `json:"workspace_lines,omitempty"`
	WorkspaceBytes int64 `json:"workspace_bytes,omitempty"`

	// What the turn cost: the harness, provider, or metered tokens at list
	// price. CostSource says which; empty when no complete cost is known.
	HarnessCostUSD float64 `json:"harness_cost_usd,omitempty"`
	CostSource     string  `json:"cost_source,omitempty"`
	HarnessTurns   int64   `json:"harness_turns,omitempty"`
	ExitCode       int     `json:"exit_code"`

	// Test phases.
	TestsPassed int `json:"tests_passed"`
	TestsTotal  int `json:"tests_total"`
	Problems    int `json:"problems"` // distinct root causes in the report

	// Test and bench phases: whether the service died during the phase,
	// how (exit code; out of memory), and, for tests, the test it died on:
	// the one whose request got no answer first.
	ServiceCrashed   bool   `json:"service_crashed,omitempty"`
	ServiceExitCode  int    `json:"service_exit_code,omitempty"`
	ServiceOOMKilled bool   `json:"service_oom_killed,omitempty"`
	CrashTest        string `json:"crash_test,omitempty"`

	// Bench phases: one entry per scenario, and what loading the data took.
	Bench        []Bench `json:"bench,omitempty"`
	SeedSeconds  float64 `json:"seed_seconds,omitempty"`
	SeedRequests int64   `json:"seed_requests,omitempty"`

	Detail string `json:"detail,omitempty"`
}

// Run is run.json.
type Run struct {
	Schema         int               `json:"schema"`
	Run            string            `json:"run"`
	PSTS           string            `json:"psts"`
	Language       string            `json:"language"`
	LanguageName   string            `json:"language_name"`
	Harness        string            `json:"harness"`
	HarnessVersion string            `json:"harness_version"`
	Model          string            `json:"model"`
	Auth           string            `json:"auth"`
	Prompts        string            `json:"prompts"`
	Images         map[string]string `json:"images"`
	MaxTokens      int64             `json:"max_tokens"`
	Rounds         int               `json:"rounds"`
	AgentCPUs      string            `json:"agent_cpus"`
	AgentMemory    string            `json:"agent_memory"`
	BuildCPUs      string            `json:"build_cpus"`
	BuildMemory    string            `json:"build_memory"`
	ServiceCPUs    string            `json:"service_cpus"`
	ServiceMemory  string            `json:"service_memory"`
	// The benchmark load; BenchRate 0 means benchmarks were off.
	BenchRate          int     `json:"bench_rate"`
	BenchWarmupSeconds float64 `json:"bench_warmup_seconds"`
	BenchSeconds       float64 `json:"bench_seconds"`
	BenchAnimals       int     `json:"bench_animals"`
	// The speed gate: a request slower than BenchTimeoutSeconds has timed
	// out, and a scenario may have at most BenchMaxTimeoutPct of them.
	BenchTimeoutSeconds float64 `json:"bench_timeout_seconds,omitempty"`
	BenchMaxTimeoutPct  float64 `json:"bench_max_timeout_pct,omitempty"`
	// BenchSeedTimeoutSeconds is how long one request may take while the
	// benchmark data is loaded.
	BenchSeedTimeoutSeconds float64 `json:"bench_seed_timeout_seconds,omitempty"`
	BenchFull               bool    `json:"bench_full,omitempty"` // every scenario at every version
	// Database is the Postgres image the service kept its data in; empty
	// when it ran without one.
	Database string `json:"database,omitempty"`
	// Replay is the run whose code was graded again, with no agent (psts
	// grade -replay); empty for a real run.
	Replay string `json:"replay,omitempty"`
	// Series is shared by runs started together with psts grade -runs N;
	// Repeat is the run's place in it, from 1.
	Series string `json:"series,omitempty"`
	// Session is how long an agent session lasted: "major" (one per major
	// release), "run" (the whole story), "version" (one per spec version)
	// or "turn". Empty in runs
	// from before the option, which were "run".
	Session string `json:"session,omitempty"`
	// State is what a new session found in the harness's own state folder:
	// "fresh" (nothing) or "kept" (what the session before left). Empty in
	// runs from before the option, which were "kept".
	State   string    `json:"state,omitempty"`
	Repeat  int       `json:"repeat,omitempty"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	Seconds float64   `json:"seconds"`
	Stopped string    `json:"stopped,omitempty"`

	TokensInput      int64   `json:"tokens_input"`
	TokensOutput     int64   `json:"tokens_output"`
	TokensCacheWrite int64   `json:"tokens_cache_write"`
	TokensCacheRead  int64   `json:"tokens_cache_read"`
	TokensTotal      int64   `json:"tokens_total"`
	ModelCalls       int64   `json:"model_calls"`
	HarnessCostUSD   float64 `json:"harness_cost_usd"`
	// CostSource says where HarnessCostUSD comes from: CostHarness,
	// CostProvider, CostListPrice, or CostMixed when turns differ. Empty in
	// runs from before it was recorded, which were all CostHarness.
	CostSource      string  `json:"cost_source,omitempty"`
	AgentSeconds    float64 `json:"agent_seconds"`
	AgentCPUSeconds float64 `json:"agent_cpu_seconds"`

	VersionsPassed int       `json:"versions_passed"`
	ServiceCrashes int       `json:"service_crashes"`
	Versions       []Version `json:"versions"`

	// Models are the models the harness reports having used, most spent
	// first: what actually answered, whatever Model asked for.
	Models []ModelUse `json:"models,omitempty"`
}

// ModelUse is one model's share of a run, as the harness reported it.
type ModelUse struct {
	Model   string  `json:"model"`
	CostUSD float64 `json:"cost_usd"`
}

// MainModel is the model that did most of the work: the one most spent
// on, else the one asked for, else "".
func (r Run) MainModel() string {
	if len(r.Models) > 0 {
		return r.Models[0].Model
	}
	return r.Model
}

// Version is how one spec version went, summed over its rounds.
type Version struct {
	Version        string `json:"version"`
	Passed         bool   `json:"passed"`
	FixRounds      int    `json:"fix_rounds"`
	FirstTryPassed int    `json:"first_try_passed"`
	// FirstTryTests: every test passed on the first try. FirstTryGate: the
	// first try also passed the speed gate (or the version has none).
	FirstTryTests   bool    `json:"first_try_tests"`
	FirstTryGate    bool    `json:"first_try_gate"`
	FinalPassed     int     `json:"final_passed"`
	TestsTotal      int     `json:"tests_total"`
	TokensTotal     int64   `json:"tokens_total"`
	ModelCalls      int64   `json:"model_calls"`
	HarnessCostUSD  float64 `json:"harness_cost_usd"`
	AgentSeconds    float64 `json:"agent_seconds"`
	AgentCPUSeconds float64 `json:"agent_cpu_seconds"`
	BuildSeconds    float64 `json:"build_seconds"`
	WorkspaceLines  int64   `json:"workspace_lines"`
	ServicePeakMem  int64   `json:"service_peak_mem_bytes"`
	// ServiceCrashes counts the test and bench phases in which the service
	// died, over all rounds.
	ServiceCrashes int `json:"service_crashes"`
	// SlowRounds counts the rounds whose benchmark failed the speed gate;
	// TooSlow is set when the last one did, which fails the version even
	// though its tests passed.
	SlowRounds int  `json:"slow_rounds,omitempty"`
	TooSlow    bool `json:"too_slow,omitempty"`
	// Bench is the load benchmark of the version's last benchmarked round.
	Bench []Bench `json:"bench,omitempty"`
}

// Bench is one benchmark scenario against the service: a constant arrival
// rate for a fixed time, after a warm-up. Latency counts from when a
// request was due, so a service that falls behind shows it.
type Bench struct {
	Scenario     string           `json:"scenario"`
	Rate         int              `json:"rate"`    // requests per second asked for
	Seconds      float64          `json:"seconds"` // measured window
	Requests     int64            `json:"requests"`
	Errors       int64            `json:"errors"`  // transport errors, timeouts and unexpected statuses
	Dropped      int64            `json:"dropped"` // not sent: too many requests already in flight
	RPS          float64          `json:"rps"`     // successful responses per second
	P50Ms        float64          `json:"p50_ms"`
	P90Ms        float64          `json:"p90_ms"`
	P99Ms        float64          `json:"p99_ms"`
	MaxMs        float64          `json:"max_ms"`
	MeanMs       float64          `json:"mean_ms"`
	CPUSeconds   float64          `json:"cpu_seconds"`              // the service's CPU time during the measured window
	MemBytes     int64            `json:"mem_bytes"`                // the service's memory in use at the end
	DBCPUSeconds float64          `json:"db_cpu_seconds,omitempty"` // the database's CPU time in the window
	Statuses     map[string]int64 `json:"statuses,omitempty"`
	Retried      bool             `json:"retried,omitempty"` // over the gate once; this is the second try
}

// Load reads run.json and steps.jsonl from a results directory.
func Load(dir string) (Run, []Step, error) {
	var run Run
	b, err := os.ReadFile(filepath.Join(dir, "run.json"))
	if err != nil {
		return run, nil, err
	}
	if err := json.Unmarshal(b, &run); err != nil {
		return run, nil, fmt.Errorf("%s/run.json: %w", dir, err)
	}
	if run.Schema != Schema {
		return run, nil, fmt.Errorf("%s: results schema %d, this psts reads %d", dir, run.Schema, Schema)
	}
	f, err := os.Open(filepath.Join(dir, "steps.jsonl"))
	if err != nil {
		return run, nil, err
	}
	defer f.Close()
	var steps []Step
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for n := 1; sc.Scan(); n++ {
		var s Step
		if err := json.Unmarshal(sc.Bytes(), &s); err != nil {
			return run, nil, fmt.Errorf("%s/steps.jsonl:%d: %w", dir, n, err)
		}
		steps = append(steps, s)
	}
	return run, steps, sc.Err()
}

// Where a cost comes from.
const (
	CostHarness   = "harness"    // the harness reported it
	CostProvider  = "provider"   // the provider reported exact usage.cost through the meter
	CostListPrice = "list-price" // the meter's tokens at list price (internal/pricing)
	CostMixed     = "mixed"      // some turns one way, some the other
)
