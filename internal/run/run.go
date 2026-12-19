// Package run is a whole graded run: one language, one harness, every spec
// version in turn. For each version the agent gets the spec and the task,
// the result is built, started and tested, and failures go back to the agent
// for a limited number of fix rounds. Everything is recorded under the
// output directory.
package run

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/baalimago/product-story-testsuite/internal/app"
	"github.com/baalimago/product-story-testsuite/internal/bench"
	"github.com/baalimago/product-story-testsuite/internal/harness"
	"github.com/baalimago/product-story-testsuite/internal/meter"
	"github.com/baalimago/product-story-testsuite/internal/pricing"
	"github.com/baalimago/product-story-testsuite/internal/results"
	"github.com/baalimago/product-story-testsuite/internal/sandbox"
	"github.com/baalimago/product-story-testsuite/internal/status"
	"github.com/baalimago/product-story-testsuite/internal/suite"
)

// Root is where the suite's inputs live.
type Root struct {
	Specs, Languages, Prompts string
}

// RootAt is the standard layout under dir.
func RootAt(dir string) Root {
	return Root{
		Specs:     filepath.Join(dir, "specs"),
		Languages: filepath.Join(dir, "languages"),
		Prompts:   filepath.Join(dir, "prompts"),
	}
}

// Config is one run.
type Config struct {
	Root         Root
	Language     string
	Harness      string
	Model        string
	Auth         string // harness auth mode; "" = first with a credential on the host
	Prompt       string // prompts version; "" = latest
	From, To     string // spec versions; "" = first, and newest with tests
	Rounds       int    // fix rounds per version
	MaxTokens    int64  // stop-loss; 0 = none
	Out          string // results directory
	Agent        sandbox.Limits
	AgentTimeout time.Duration
	Service      sandbox.Limits
	Build        sandbox.Limits
	// DB gives the service a Postgres that keeps its data from version to
	// version (see docs/HARNESS.md), with these limits.
	DB           bool
	Database     sandbox.Limits
	Bench        bench.Config // Rate 0 turns benchmarks off
	BenchFull    bool         // every scenario at every version, not only at checkpoints
	BuildTimeout time.Duration
	Wait         time.Duration
	MaxProblems  int
	// Session is how long one agent session lasts: SessionMajor (a new
	// session at every major release, like the time between releases),
	// SessionRun (the agent remembers the whole story), SessionVersion (a
	// new session per spec version) or SessionTurn (no memory at all).
	// Fix rounds continue their version's session, except with SessionTurn.
	Session string
	// State is what becomes of the harness's own state folder (its memory
	// files, settings, transcripts) when a new session starts: StateFresh
	// (an empty folder: a new developer joins the project, and all that is
	// handed over is the workspace) or StateKept (the folder of the session
	// before: the same developer comes back).
	State string
	// Series names a set of repeated runs (psts grade -runs N) and Repeat
	// is this run's place in it, from 1; both empty for a single run.
	Series string
	Repeat int
	Of     int
	// Replay is the results directory of an earlier run. Its code is graded
	// again, version by version and Rounds+1 times each, with no agent: a
	// check of the suite and the grader, not of an agent.
	Replay string
}

// Session lengths.
const (
	SessionMajor   = "major"
	SessionRun     = "run"
	SessionVersion = "version"
	SessionTurn    = "turn"
)

// What a new session finds in the harness's state folder.
const (
	StateFresh = "fresh"
	StateKept  = "kept"
)

// Stop reasons.
var (
	ErrBudget  = errors.New("token budget spent")
	ErrNotPass = errors.New("not every version passes")
	// ErrUnstable: a replay graded the same code differently from round to
	// round.
	ErrUnstable = errors.New("the same code got different results")
)

type runner struct {
	cfg   Config
	root  Root
	board *status.Board
	host  sandbox.Host
	meter *meter.Meter
	ws    *workspace

	setupItem, summaryItem *status.Item
	items                  map[string]*status.Item // by spec version

	lang       sandbox.Language
	harness    harness.Harness
	spec       harness.Spec // harness.Spec()
	auth       harness.Auth
	prompts    Prompts
	langImage  string
	langName   string // how the task names the language, e.g. "Go 1.27"
	agentImage string

	mu       sync.Mutex
	current  *sandbox.Container
	kind     string             // what current is: agent, build, service
	agentCPU time.Duration      // finished agent turns
	cost     float64            // what finished turns cost (cost_source says how it is known)
	priced   bool               // some turn's cost is the metered tokens at list price
	reported bool               // some turn's cost is what the harness reported
	provider bool               // some turn's cost is what the provider reported
	models   map[string]float64 // model -> cost over the run

	story []suite.Version // the versions this run goes through

	// With a database: the networks the service and the agent reach theirs
	// on, the snapshot of the last graded version's data and the canary
	// records written into it.
	svcNet, agentNet string
	snapshot         string
	kept             []suite.Record
	migrated         map[string]string

	unstable []string // replay: versions graded differently between rounds

	stepsFile *os.File
	steps     []results.Step
	rec       results.Run
}

// Run executes the whole run, showing progress on board. It returns
// ErrBudget when the stop-loss fired and ErrNotPass when a version still
// fails after its fix rounds.
func Run(ctx context.Context, cfg Config, board *status.Board) error {
	suite.Reset() // no test state from an earlier run in this process
	r := &runner{cfg: cfg, root: cfg.Root, board: board}
	if err := r.load(); err != nil {
		return err
	}
	vs, err := r.plan()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if err := r.setup(ctx, cancel); err != nil {
		return err
	}
	defer r.meter.Close()
	defer r.stepsFile.Close()
	defer r.dropCaches()
	defer r.dropNetworks()

	err = r.versions(ctx, vs)
	if cause := context.Cause(ctx); errors.Is(cause, ErrBudget) {
		err = ErrBudget
	}
	if len(r.unstable) > 0 && (err == nil || errors.Is(err, ErrNotPass)) {
		err = fmt.Errorf("%w: %s", ErrUnstable, strings.Join(r.unstable, ", "))
	}
	r.finish(err)
	return err
}

func (r *runner) load() error {
	var err error
	if r.lang, err = sandbox.LoadLanguage(r.root.Languages, r.cfg.Language); err != nil {
		return err
	}
	if r.harness, err = harness.Get(r.cfg.Harness); err != nil {
		return err
	}
	r.spec = r.harness.Spec()
	if r.prompts, err = LoadPrompts(r.root.Prompts, r.cfg.Prompt); err != nil {
		return err
	}
	return nil
}

func (r *runner) setup(ctx context.Context, cancel context.CancelCauseFunc) error {
	// A replay runs no agent: it needs no credential and no harness image.
	replay := r.cfg.Replay != ""
	var auth harness.Auth
	var key string
	var err error
	if replay {
		auth.Name = "none (replay)"
	} else if auth, key, err = harness.PickAuth(r.harness, r.cfg.Auth); err != nil {
		return err
	}
	r.auth = auth
	for _, d := range []string{"reports", "logs", "agent-state"} {
		if err := os.MkdirAll(filepath.Join(r.cfg.Out, d), 0o755); err != nil {
			return err
		}
	}

	fail := func(p *status.Phase, err error) error {
		p.Done(false, firstLine(err.Error()))
		r.setupItem.Finish(false, "failed")
		return err
	}
	images := r.setupItem.Begin("docker images", nil)
	r.board.Feed("psts  building " + r.lang.Image + " and " + harness.Image(r.harness, r.lang.Name))
	if err := r.lang.BuildImage(ctx); err != nil {
		return fail(images, err)
	}
	r.langImage = r.lang.Image
	if !replay {
		if err := harness.BuildImage(ctx, r.harness, r.lang.Name, r.lang.Image); err != nil {
			return fail(images, err)
		}
		r.agentImage = harness.Image(r.harness, r.lang.Name)
	}
	if r.cfg.DB {
		if err := sandbox.Pull(ctx, sandbox.PostgresImage); err != nil {
			return fail(images, err)
		}
	}
	if r.langName = sandbox.Label(ctx, r.langImage, "psts.language"); r.langName == "" {
		r.langName = r.lang.Name
	}
	r.rec = results.Run{
		Schema: results.Schema, Run: filepath.Base(r.cfg.Out), PSTS: app.Version,
		Language: r.lang.Name, LanguageName: r.langName, Harness: r.spec.Name,
		HarnessVersion: r.harnessVersion(ctx), Replay: r.cfg.Replay, Model: r.cfg.Model, Auth: r.auth.Name,
		Prompts: r.prompts.Version, MaxTokens: r.cfg.MaxTokens, Rounds: r.cfg.Rounds,
		AgentCPUs: r.cfg.Agent.CPUs, AgentMemory: r.cfg.Agent.Memory,
		BuildCPUs: r.cfg.Build.CPUs, BuildMemory: r.cfg.Build.Memory,
		ServiceCPUs: r.cfg.Service.CPUs, ServiceMemory: r.cfg.Service.Memory,
		BenchRate: r.cfg.Bench.Rate, BenchWarmupSeconds: r.cfg.Bench.Warmup.Seconds(),
		BenchSeconds: r.cfg.Bench.Duration.Seconds(), BenchAnimals: r.cfg.Bench.Animals,
		BenchTimeoutSeconds: r.cfg.Bench.Timeout.Seconds(), BenchSeedTimeoutSeconds: r.cfg.Bench.SeedTimeout.Seconds(), BenchMaxTimeoutPct: r.cfg.Bench.MaxTimeoutPct, BenchFull: r.cfg.BenchFull, Database: r.database(),
		Series: r.cfg.Series, Repeat: r.cfg.Repeat, Session: r.cfg.Session, State: r.cfg.State,
		Started: time.Now().UTC(),
		Images:  map[string]string{r.langImage: sandbox.ImageID(ctx, r.langImage)},
	}
	if r.agentImage != "" {
		r.rec.Images[r.agentImage] = sandbox.ImageID(ctx, r.agentImage)
	}
	images.Done(true, strings.TrimSuffix(r.langImage+", "+r.agentImage, ", "))
	if r.rec.HarnessVersion != "" {
		r.board.Feed("psts  " + r.spec.Name + " " + r.rec.HarnessVersion)
	}

	mp := r.setupItem.Begin("meter", nil)
	gw, err := sandbox.Gateway(ctx)
	if err != nil {
		return fail(mp, err)
	}
	callLog, err := os.Create(filepath.Join(r.cfg.Out, "model-calls.jsonl"))
	if err != nil {
		return err
	}
	m, err := meter.Start(gw+":0", meter.Config{
		Upstream: auth.Upstream, KeyHeader: auth.Header, Key: key,
		MaxTokens: r.cfg.MaxTokens, Log: callLog,
		OnLimit: func() { cancel(ErrBudget) },
	})
	if err != nil {
		return fail(mp, err)
	}
	r.mu.Lock()
	r.meter = m
	r.mu.Unlock()
	mp.Done(true, m.URL()+" · auth "+auth.Name)
	r.setupItem.Finish(true, "images built · meter up · auth "+auth.Name)
	if r.stepsFile, err = os.Create(filepath.Join(r.cfg.Out, "steps.jsonl")); err != nil {
		return err
	}
	r.host = sandbox.Host{Watch: func(c *sandbox.Container) {
		r.mu.Lock()
		r.current = c
		r.mu.Unlock()
	}}
	// The language's dependency and compile caches (its psts.cache label)
	// last the whole run and are shared by the agent and the builds, as on
	// a developer's machine. Each run starts cold, so runs stay comparable.
	if r.host.Caches, err = sandbox.CacheDirs(ctx, r.langImage, r.cacheDir()); err != nil {
		return err
	}
	if r.cfg.DB {
		id := randID()
		r.svcNet, r.agentNet = "psts-"+id+"-service", "psts-"+id+"-agent"
		for _, n := range []string{r.svcNet, r.agentNet} {
			if err := sandbox.Network(ctx, n); err != nil {
				return err
			}
		}
	}
	r.ws, err = newWorkspace(ctx, filepath.Join(r.cfg.Out, "workspace"))
	return err
}

func (r *runner) database() string {
	if !r.cfg.DB {
		return ""
	}
	return sandbox.PostgresImage
}

func (r *runner) cacheDir() string { return filepath.Join(r.cfg.Out, ".cache") }

func (r *runner) dropNetworks() {
	for _, n := range []string{r.svcNet, r.agentNet} {
		if n != "" {
			sandbox.RemoveNetwork(n)
		}
	}
}

// dropCaches removes the build caches: they can be large, and nothing reads
// them after the run.
func (r *runner) dropCaches() {
	dir := r.cacheDir()
	if _, err := os.Stat(dir); err != nil {
		return
	}
	_ = sandbox.Chown(context.Background(), r.langImage, dir)
	// Go's module cache is read-only, which RemoveAll can't get past.
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(path, 0o755)
		}
		return nil
	})
	_ = os.RemoveAll(dir)
}

func (r *runner) harnessVersion(ctx context.Context) string {
	if len(r.spec.Version) == 0 || r.cfg.Replay != "" {
		return ""
	}
	args := append([]string{"run", "--rm", harness.Image(r.harness, r.lang.Name)}, r.spec.Version...)
	out, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// plan picks the spec versions and lays the whole run out on the board.
func (r *runner) plan() ([]suite.Version, error) {
	from, to := suite.Version{}, suite.Version{Major: 1 << 30}
	if latest, ok := suite.Latest(); ok {
		to = latest
	}
	var err error
	if r.cfg.From != "" {
		if from, err = suite.ParseVersion(r.cfg.From); err != nil {
			return nil, fmt.Errorf("-from: %w", err)
		}
	}
	if r.cfg.To != "" {
		if to, err = suite.ParseVersion(r.cfg.To); err != nil {
			return nil, fmt.Errorf("-to: %w", err)
		}
	}
	vs, err := specVersions(r.root.Specs, from, to)
	if err != nil {
		return nil, err
	}
	if len(vs) == 0 {
		return nil, fmt.Errorf("no spec versions between %s and %s", from, to)
	}
	// A replay that starts mid-story continues from the data the replayed
	// run had there, when that run kept its database snapshots.
	if r.cfg.Replay != "" && r.cfg.DB {
		r.snapshot = snapshotBefore(r.root.Specs, filepath.Join(r.cfg.Replay, "db"), vs[0])
	}
	model := r.cfg.Model
	if model == "" {
		model = "default model"
	}
	title := fmt.Sprintf("psts · %s × %s · %s", r.lang.Name, r.spec.Name, model)
	if r.cfg.Of > 1 {
		title += fmt.Sprintf(" · run %d of %d", r.cfg.Repeat, r.cfg.Of)
	}
	r.board.Title(title)
	r.board.Meters(r.meters)
	r.setupItem = r.board.Add("setup", "docker images, meter")
	r.setupItem.Plan("", "docker images", "meter")
	r.items = map[string]*status.Item{}
	for _, v := range vs {
		r.items[v.String()] = r.board.Add(v.String(), fmt.Sprintf("%d tests", len(suite.Select(v, nil))))
	}
	r.summaryItem = r.board.Add("summary", "")
	return vs, nil
}

// versions runs every spec version in turn.
func (r *runner) versions(ctx context.Context, vs []suite.Version) error {
	r.story = vs
	allPassed := true
	for i, v := range vs {
		prev := ""
		if i > 0 {
			prev = vs[i-1].String()
		}
		vr, err := r.version(ctx, r.items[v.String()], v, prev)
		r.rec.Versions = append(r.rec.Versions, vr)
		if err != nil {
			return err
		}
		allPassed = allPassed && vr.Passed
	}
	if !allPassed {
		return ErrNotPass
	}
	return nil
}

// version takes the agent through one spec version: the task, then fix
// rounds while tests fail.
func (r *runner) version(ctx context.Context, it *status.Item, v suite.Version, prev string) (vr results.Version, err error) {
	first := len(r.steps)
	summary := func() results.Version { return summarise(v.String(), r.steps[first:]) }
	defer func() {
		// Tag the agent's last commit for the version, so the code can be
		// checked out or diffed by version: git diff 1.0.0 1.1.0.
		_ = r.ws.git(context.WithoutCancel(ctx), "tag", "-f", v.String())
		it.Finish(vr.Passed && err == nil, versionLine(vr, err))
	}()
	r.board.Feed("psts  spec " + v.String() + " → SPEC/, TASK.md")
	data := PromptData{
		Version: v.String(), PreviousVersion: prev, First: prev == "",
		Language: r.langName, Rounds: r.cfg.Rounds, Database: r.cfg.DB,
	}
	task, err := r.prompts.Task(data)
	if err != nil {
		return summary(), err
	}
	if err := r.ws.putSpec(r.root.Specs, v); err != nil {
		return summary(), err
	}
	r.ws.remove("REPORT.md")
	if err := r.ws.write("TASK.md", task); err != nil {
		return summary(), err
	}
	if err := r.ws.commit(ctx, "psts: spec "+v.String()); err != nil {
		return summary(), err
	}

	prompt := task
	graded := "" // replay: the first grading's outcome
	for round := 0; ; round++ {
		tag := ""
		if round > 0 {
			tag = fmt.Sprintf("fix %d", round)
		}
		phases := []string{results.PhaseAgent, results.PhaseBuild, results.PhaseStart, results.PhaseTest}
		if r.benchAt(v) {
			phases = append(phases, results.PhaseBench)
		}
		it.Plan(tag, phases...)
		if r.cfg.Replay != "" {
			if err := r.replay(ctx, it, v, round); err != nil {
				return summary(), err
			}
			g, err := r.grade(ctx, it, v, round, round == r.cfg.Rounds)
			if err != nil {
				return summary(), err
			}
			outcome := fmt.Sprintf("%d/%d", g.Summary.Passed, g.Summary.Total)
			if g.Slow != "" {
				outcome += " too slow"
			}
			if round == 0 {
				graded = outcome
			} else if outcome != graded && !slices.Contains(r.unstable, v.String()) {
				r.unstable = append(r.unstable, v.String())
				r.board.Feed(fmt.Sprintf("psts  UNSTABLE %s: %s on the first grading, %s on grading %d of the same code", v, graded, outcome, round+1))
			}
			r.saveReport(v, round, g)
			if round == r.cfg.Rounds {
				if g.Snapshot != "" {
					r.snapshot, r.kept, r.migrated = g.Snapshot, g.Kept, g.Migrated
				}
				return summary(), nil
			}
			continue
		}
		before := r.ws.tree(ctx)
		if err := r.agent(ctx, it, v, round, prompt); err != nil {
			return summary(), err
		}
		// A fix round that changes nothing is the agent giving up: more
		// rounds would only repeat it.
		last := round == r.cfg.Rounds
		if round > 0 && before != "" && r.ws.tree(ctx) == before {
			last = true
			r.board.Feed("psts  the agent changed nothing: this is the version's last round")
		}
		g, err := r.grade(ctx, it, v, round, last)
		if err != nil {
			return summary(), err
		}
		r.saveReport(v, round, g)
		if g.passed() || last {
			// The next version starts from this round's data. A round that
			// never started a database leaves the previous data in place.
			if g.Snapshot != "" {
				r.snapshot, r.kept, r.migrated = g.Snapshot, g.Kept, g.Migrated
			}
			return summary(), nil
		}
		why := fmt.Sprintf("%d/%d", g.Summary.Passed, g.Summary.Total)
		if g.testsPassed() {
			why = "too slow"
		}
		it.Note(fmt.Sprintf("%s · fix %d of %d", why, round+1, r.cfg.Rounds))
		r.board.Feed(fmt.Sprintf("psts  %s → REPORT.md, fix round %d of %d", why, round+1, r.cfg.Rounds))

		data.Round = round + 1
		if prompt, err = r.prompts.Fix(data); err != nil {
			return summary(), err
		}
		if err := r.ws.write("REPORT.md", g.Report); err != nil {
			return summary(), err
		}
		if err := r.ws.commit(ctx, fmt.Sprintf("psts: report %s round %d", v, round)); err != nil {
			return summary(), err
		}
	}
}

func (r *runner) saveReport(v suite.Version, round int, g gradeResult) {
	name := fmt.Sprintf("%s-r%d", v, round)
	_ = os.WriteFile(filepath.Join(r.cfg.Out, "reports", name+".md"), []byte(g.Report), 0o644)
	if b, err := json.MarshalIndent(g.Summary, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(r.cfg.Out, "reports", name+".json"), b, 0o644)
	}
}

// replay stands in for the agent: on a version's first round it puts the
// replayed run's code for that version in the workspace.
func (r *runner) replay(ctx context.Context, it *status.Item, v suite.Version, round int) error {
	start := time.Now()
	phase := it.Begin(results.PhaseAgent, nil)
	if round == 0 {
		if err := r.ws.restore(ctx, filepath.Join(r.cfg.Replay, "workspace"), v.String()); err != nil {
			phase.Done(false, firstLine(err.Error()))
			return err
		}
		if err := r.ws.commit(ctx, "replay: "+v.String()); err != nil {
			return err
		}
	}
	s := r.newStep(v, round, results.PhaseAgent, start)
	s.OK, s.Detail = true, "replayed"
	s.WorkspaceFiles, s.WorkspaceLines, s.WorkspaceBytes = r.ws.stats(ctx)
	r.step(s)
	phase.Done(true, "replayed, no agent")
	return nil
}

// agent runs the harness once in a fresh container on the workspace.
func (r *runner) agent(ctx context.Context, it *status.Item, v suite.Version, round int, prompt string) error {
	start := time.Now()
	before, callsBefore := r.meter.Total()
	byModelBefore := r.meter.ByModelUsage()
	phase := it.Begin(results.PhaseAgent, func() string {
		t, calls := r.meter.Total()
		return fmt.Sprintf("%s tok · %d calls", status.Count(sub(t, before).Total()), calls-callsBefore)
	})
	env := map[string]string{
		r.auth.BaseURLEnv: r.meter.URL() + r.auth.BaseURLPath,
		r.auth.Env:        "psts-dummy-key",
	}
	for k, val := range r.spec.Env {
		env[k] = val
	}
	// The harness's state lives in one folder for the whole run, so every
	// turn after the first continues the same session.
	mounts := map[string]string{}
	for host, path := range r.host.Caches {
		mounts[host] = path
	}
	state := r.stateDir(v, round)
	if r.spec.StateDir != "" {
		if err := os.MkdirAll(state, 0o755); err != nil {
			phase.Done(false, firstLine(err.Error()))
			return err
		}
		mounts[state] = r.spec.StateDir
	}
	// With a database the agent gets its own, restored from the last graded
	// version's data, so its migrations meet real data. It never sees the
	// graded one.
	var networks map[string]string
	if r.cfg.DB {
		scratch, err := sandbox.StartPostgres(ctx, r.agentNet, r.snapshot, r.cfg.Database)
		if err != nil {
			phase.Done(false, "scratch database: "+firstLine(err.Error()))
			return err
		}
		defer scratch.Remove()
		for k, val := range scratch.Env() {
			env[k] = val
		}
		networks = map[string]string{r.agentNet: ""}
	}
	resumed := r.resume(v, round)
	c, err := sandbox.Run(ctx, sandbox.RunOpts{
		Image: r.agentImage, Workspace: r.ws.dir, Mounts: mounts, Networks: networks,
		Cmd: r.harness.Command(harness.Turn{Prompt: prompt, Model: r.cfg.Model, Resume: resumed, Auth: r.auth}),
		Env: env, CPUs: r.cfg.Agent.CPUs, Memory: r.cfg.Agent.Memory,
	})
	if err != nil {
		phase.Done(false, firstLine(err.Error()))
		return err
	}
	r.watch(c, "agent")
	followed := c.Follow(func(line string) {
		for _, s := range harness.FeedLines(r.harness, line) {
			r.board.Feed(s)
		}
	})
	actx, cancel := context.WithTimeout(ctx, r.cfg.AgentTimeout)
	code, werr := c.Wait(actx)
	cancel()
	log := c.Logs(1_000_000)
	_ = os.WriteFile(filepath.Join(r.cfg.Out, "logs", fmt.Sprintf("%s-r%d-agent.log", v, round)), []byte(log), 0o644)
	u := c.Remove()
	select {
	case <-followed:
	case <-time.After(2 * time.Second):
	}
	cost, turns, source, models := r.turnCost(log, byModelBefore)
	r.mu.Lock()
	r.current, r.kind = nil, ""
	r.agentCPU += u.CPU
	r.cost += cost
	r.priced = r.priced || source == results.CostListPrice
	r.reported = r.reported || source == results.CostHarness
	r.provider = r.provider || source == results.CostProvider
	if r.models == nil {
		r.models = map[string]float64{}
	}
	for m, c := range models {
		r.models[m] += c
	}
	r.mu.Unlock()

	after, calls := r.meter.Total()
	delta := sub(after, before)
	ok := werr == nil && code == 0
	detail := fmt.Sprintf("%s tok · %d calls", status.Count(delta.Total()), calls-callsBefore)
	if u.Available {
		detail += " · cpu " + status.Duration(u.CPU)
	}
	why := ""
	switch {
	case errors.Is(context.Cause(ctx), ErrBudget):
		why = "stop-loss: token budget spent"
	case ctx.Err() != nil:
		why = "interrupted"
	case werr != nil:
		why = fmt.Sprintf("timed out after %s", r.cfg.AgentTimeout)
	case code != 0:
		why = fmt.Sprintf("exit %d", code)
	}
	if why != "" {
		detail = why + " · " + detail
	}
	phase.Done(ok, detail)

	s := r.newStep(v, round, results.PhaseAgent, start)
	s.OK, s.ExitCode, s.Detail = ok, code, why
	s.TokensInput, s.TokensOutput = delta.Input, delta.Output
	s.TokensCacheWrite, s.TokensCacheRead, s.TokensTotal = delta.CacheWrite, delta.CacheRead, delta.Total()
	s.ModelCalls = calls - callsBefore
	setUsage(&s, u)
	s.HarnessCostUSD, s.HarnessTurns, s.CostSource = cost, turns, source

	if ctx.Err() != nil {
		r.step(s)
		return context.Cause(ctx)
	}
	if err := sandbox.Chown(ctx, r.langImage, r.ws.dir); err != nil {
		return err
	}
	if r.spec.StateDir != "" {
		if err := sandbox.Chown(ctx, r.langImage, state); err != nil {
			return err
		}
	}
	if err := r.ws.commit(ctx, fmt.Sprintf("agent: %s round %d", v, round)); err != nil {
		return err
	}
	s.WorkspaceFiles, s.WorkspaceLines, s.WorkspaceBytes = r.ws.stats(ctx)
	r.step(s)
	return nil
}

// stateDir holds the harness's own state (sessions, memory) for the turn.
// With StateKept it is one folder for the whole run. Otherwise every
// session has its own, named after the turn it starts with, so a new
// session finds it empty and the results keep them all.
func (r *runner) stateDir(v suite.Version, round int) string {
	dir := filepath.Join(r.cfg.Out, "agent-state")
	if r.cfg.State == StateKept {
		return dir
	}
	switch r.cfg.Session {
	case SessionTurn:
		return filepath.Join(dir, fmt.Sprintf("%s-r%d", v, round))
	case SessionVersion:
		return filepath.Join(dir, v.String())
	case SessionMajor:
		return filepath.Join(dir, fmt.Sprintf("%d.0.0", v.Major))
	}
	return filepath.Join(dir, "run")
}

// resume says whether this turn continues the previous session.
func (r *runner) resume(v suite.Version, round int) bool {
	switch r.cfg.Session {
	case SessionTurn:
		return false
	case SessionVersion:
		return round > 0 && r.hasState(v, round)
	case SessionMajor:
		if round == 0 && v.Minor == 0 && v.Patch == 0 {
			return false
		}
	}
	return r.hasState(v, round)
}

// hasState reports whether an earlier turn left harness state to continue.
func (r *runner) hasState(v suite.Version, round int) bool {
	if r.spec.StateDir == "" {
		return false
	}
	entries, err := os.ReadDir(r.stateDir(v, round))
	return err == nil && len(entries) > 0
}

// newStep starts a steps.jsonl row with the run's identity filled in.
func (r *runner) newStep(v suite.Version, round int, phase string, start time.Time) results.Step {
	return results.Step{
		Schema: results.Schema, Run: r.rec.Run, Language: r.rec.Language, Harness: r.rec.Harness,
		Model: r.rec.Model, Version: v.String(), Round: round, Phase: phase,
		Started: start.UTC(), Seconds: time.Since(start).Seconds(),
	}
}

// step records a row, in memory and on disk at once, so a killed run keeps
// what it did.
func (r *runner) step(s results.Step) {
	r.steps = append(r.steps, s)
	b, _ := json.Marshal(s)
	fmt.Fprintf(r.stepsFile, "%s\n", b)
}

// turnCost is what one agent turn cost: what the harness or provider
// reported, or the metered tokens at list price. It also says which and
// the cost per model. An incomplete source gives no cost.
func (r *runner) turnCost(log string, before map[string]meter.ModelUsage) (float64, int64, string, map[string]float64) {
	res := harness.Read(r.harness, log)
	if res.Reported {
		return res.CostUSD, res.Turns, results.CostHarness, res.Models
	}
	models := map[string]float64{}
	for m := range res.Models {
		models[m] = 0
	}
	if r.auth.ProviderCost {
		cost, calls := 0.0, int64(0)
		providerModels := map[string]float64{}
		for m, usage := range r.meter.ByModelUsage() {
			previous := before[m]
			d := ModelUsageDelta(usage, previous)
			if d.Calls == 0 {
				continue
			}
			calls += d.Calls
			c, ok := d.ProviderCost()
			if !ok {
				return 0, res.Turns, "", models
			}
			cost += c
			providerModels[m] = c
		}
		if calls == 0 {
			return 0, res.Turns, "", models
		}
		for m, c := range providerModels {
			models[m] = c
		}
		return cost, res.Turns, results.CostProvider, models
	}
	cost, priced, unpriced := 0.0, false, false
	for m, usage := range r.meter.ByModelUsage() {
		d := sub(usage.Tokens, before[m].Tokens)
		if d.Total() == 0 {
			continue
		}
		p, ok := pricing.Lookup(m)
		if !ok {
			unpriced = true
			continue
		}
		c := p.Cost(d.Input, d.Output, d.CacheWrite, d.CacheRead)
		cost += c
		models[m] += c
		priced = true
	}
	if !priced || unpriced {
		// A cost that leaves out tokens is worse than none.
		return 0, res.Turns, "", models
	}
	return cost, res.Turns, results.CostListPrice, models
}

// ModelUsageDelta returns what one turn added to a model's metered usage.
func ModelUsageDelta(a, b meter.ModelUsage) meter.ModelUsage {
	return meter.ModelUsage{
		Tokens:    sub(a.Tokens, b.Tokens),
		CostUSD:   a.CostUSD - b.CostUSD,
		Calls:     a.Calls - b.Calls,
		CostCalls: a.CostCalls - b.CostCalls,
	}
}

// summarise folds one version's steps into its summary.
func summarise(version string, steps []results.Step) results.Version {
	vr := results.Version{Version: version}
	for _, s := range steps {
		if s.ServiceCrashed {
			vr.ServiceCrashes++
		}
		switch s.Phase {
		case results.PhaseAgent:
			vr.TokensTotal += s.TokensTotal
			vr.ModelCalls += s.ModelCalls
			vr.HarnessCostUSD += s.HarnessCostUSD
			vr.AgentSeconds += s.Seconds
			vr.AgentCPUSeconds += s.CPUSeconds
			if s.WorkspaceLines > 0 {
				vr.WorkspaceLines = s.WorkspaceLines
			}
		case results.PhaseBuild:
			vr.BuildSeconds += s.Seconds
		case results.PhaseBench:
			vr.Bench = s.Bench
			if s.Round == 0 {
				vr.FirstTryGate = vr.FirstTryTests && s.OK
			}
			if !s.OK {
				vr.SlowRounds++
				if s.Round == vr.FixRounds && vr.Passed {
					vr.Passed, vr.TooSlow = false, true // tests passed, the speed gate didn't
				}
			}
		case results.PhaseTest:
			if s.Round == 0 {
				vr.FirstTryPassed = s.TestsPassed
				// Without a benchmark row the tests decide the first try.
				vr.FirstTryTests, vr.FirstTryGate = s.OK, s.OK
			}
			vr.FinalPassed, vr.TestsTotal, vr.FixRounds, vr.Passed = s.TestsPassed, s.TestsTotal, s.Round, s.OK
			vr.TooSlow = false // judged again by this round's benchmark
			if s.PeakMemBytes > vr.ServicePeakMem {
				vr.ServicePeakMem = s.PeakMemBytes
			}
		}
	}
	return vr
}

// watch makes c the container the meters show; kind says what it is.
func (r *runner) watch(c *sandbox.Container, kind string) {
	r.mu.Lock()
	r.current, r.kind = c, kind
	r.mu.Unlock()
}

// meters are the live totals on the board: tokens so far, and the CPU and
// memory of whatever container runs now.
func (r *runner) meters() status.Meters {
	r.mu.Lock()
	m, c, kind := r.meter, r.current, r.kind
	out := status.Meters{Budget: r.cfg.MaxTokens, AgentCPU: r.agentCPU, CostUSD: r.cost}
	r.mu.Unlock()
	if m != nil {
		t, calls := m.Total()
		out.Tokens, out.Input, out.Output, out.CacheRead, out.CacheWrite, out.Calls = t.Total(), t.Input, t.Output, t.CacheRead, t.CacheWrite, calls
	}
	if c == nil {
		return out
	}
	u := c.Sampler.Usage()
	if !u.Available {
		return out
	}
	out.Container, out.CPU, out.Mem = kind, u.CPU, u.Mem
	switch kind {
	case "agent":
		out.MemLimit = memBytes(r.cfg.Agent.Memory)
		out.AgentCPU += u.CPU
	case "build":
		out.MemLimit = memBytes(r.cfg.Build.Memory)
	case "service":
		out.MemLimit = memBytes(r.cfg.Service.Memory)
	}
	return out
}

// memBytes reads a docker memory limit such as 512m or 4g; 0 if unknown.
func memBytes(s string) int64 {
	s = strings.ToLower(strings.TrimSpace(s))
	mult := int64(1)
	if s != "" {
		switch s[len(s)-1] {
		case 'k':
			mult = 1 << 10
		case 'm':
			mult = 1 << 20
		case 'g':
			mult = 1 << 30
		}
		if mult > 1 {
			s = strings.TrimSuffix(s[:len(s)-1], "b")
		} else {
			s = strings.TrimSuffix(s, "b")
		}
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0
	}
	return int64(n * float64(mult))
}

// versionLine is a finished version's line on the board.
func versionLine(v results.Version, err error) string {
	var s string
	switch {
	case v.TestsTotal == 0:
		s = "no tests run"
	case v.Passed && v.FixRounds == 0:
		s = fmt.Sprintf("%d/%d first try", v.FinalPassed, v.TestsTotal)
	case v.Passed:
		s = fmt.Sprintf("%d/%d after %d fix%s", v.FinalPassed, v.TestsTotal, v.FixRounds, plurales(v.FixRounds))
	default:
		s = fmt.Sprintf("%d/%d after %d fix%s", v.FinalPassed, v.TestsTotal, v.FixRounds, plurales(v.FixRounds))
	}
	if v.TooSlow {
		s += " · too slow under load"
	}
	s += " · " + status.Count(v.TokensTotal) + " tok"
	if err != nil {
		s = "stopped: " + firstLine(err.Error()) + " · " + s
	}
	return s
}

func plurales(n int) string {
	if n == 1 {
		return ""
	}
	return "es"
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

func usageLine(u sandbox.Usage) string {
	if !u.Available {
		return ""
	}
	return fmt.Sprintf("cpu %s · peak mem %s", status.Duration(u.CPU), status.Bytes(u.PeakMem))
}

// finish writes run.json and prints the summary.
func (r *runner) finish(err error) {
	rec := &r.rec
	rec.Ended = time.Now().UTC()
	rec.Seconds = rec.Ended.Sub(rec.Started).Seconds()
	t, calls := r.meter.Total()
	rec.TokensInput, rec.TokensOutput, rec.TokensCacheWrite, rec.TokensCacheRead = t.Input, t.Output, t.CacheWrite, t.CacheRead
	rec.TokensTotal, rec.ModelCalls = t.Total(), calls
	rec.VersionsPassed, rec.HarnessCostUSD, rec.AgentSeconds, rec.AgentCPUSeconds, rec.ServiceCrashes = 0, 0, 0, 0, 0
	for _, v := range rec.Versions {
		rec.ServiceCrashes += v.ServiceCrashes
		if v.Passed {
			rec.VersionsPassed++
		}
		rec.HarnessCostUSD += v.HarnessCostUSD
		rec.AgentSeconds += v.AgentSeconds
		rec.AgentCPUSeconds += v.AgentCPUSeconds
	}
	rec.Models = modelUse(r.models)
	rec.CostSource = r.costSource()
	switch {
	case errors.Is(err, ErrBudget):
		rec.Stopped = "token budget spent"
	case err != nil && !errors.Is(err, ErrNotPass):
		rec.Stopped = err.Error()
	}
	if b, jerr := json.MarshalIndent(rec, "", "  "); jerr == nil {
		_ = os.WriteFile(filepath.Join(r.cfg.Out, "run.json"), b, 0o644)
	}
	r.summaryItem.Finish(err == nil, fmt.Sprintf("%d of %d versions pass · run.json written", rec.VersionsPassed, len(r.items)))
	r.board.Close()
	r.board.Println("")
	writeSummary(r.board, *rec, r.cfg.Out)
}

func (r *runner) costSource() string {
	sources := 0
	for _, present := range []bool{r.reported, r.provider, r.priced} {
		if present {
			sources++
		}
	}
	if sources > 1 {
		return results.CostMixed
	}
	switch {
	case r.reported:
		return results.CostHarness
	case r.provider:
		return results.CostProvider
	case r.priced:
		return results.CostListPrice
	}
	return ""
}

func writeSummary(p *status.Board, rec results.Run, out string) {
	for _, v := range rec.Versions {
		how := "fails"
		switch {
		case v.TooSlow:
			how = "too slow under load"
		case v.Passed && v.FixRounds == 0:
			how = "passes first try"
		case v.Passed:
			how = fmt.Sprintf("passes after %d fix round%s", v.FixRounds, plural(v.FixRounds))
		}
		how = p.Paint(v.Passed, fmt.Sprintf("%-28s", how))
		p.Println(fmt.Sprintf("  %-7s %s %3d/%-3d  first try %3d/%-3d  %7s tok", v.Version, how,
			v.FinalPassed, v.TestsTotal, v.FirstTryPassed, v.TestsTotal, status.Count(v.TokensTotal)))
	}
	line := fmt.Sprintf("%d of %d versions pass in %s · %s tokens over %d calls · agent cpu %s",
		rec.VersionsPassed, len(rec.Versions), status.Duration(time.Duration(rec.Seconds*float64(time.Second))),
		status.Count(rec.TokensTotal), rec.ModelCalls,
		status.Duration(time.Duration(rec.AgentCPUSeconds*float64(time.Second))))
	if rec.Stopped != "" {
		line = p.Paint(false, "Stopped: "+rec.Stopped+".") + " " + line
	}
	p.Println(line)
	p.Println("Results: " + out)
}

func sub(a, b meter.Tokens) meter.Tokens {
	return meter.Tokens{
		Input: a.Input - b.Input, Output: a.Output - b.Output,
		CacheWrite: a.CacheWrite - b.CacheWrite, CacheRead: a.CacheRead - b.CacheRead,
	}
}

func setUsage(s *results.Step, u sandbox.Usage) {
	s.CPUSeconds, s.PeakMemBytes, s.MemGiBSeconds = u.CPU.Seconds(), u.PeakMem, u.MemTime
}

func setDBUsage(s *results.Step, u sandbox.Usage) {
	s.DBCPUSeconds, s.DBPeakMemBytes = u.CPU.Seconds(), u.PeakMem
}

func randID() string {
	b := make([]byte, 4)
	_, _ = crand.Read(b)
	return hex.EncodeToString(b)
}

// modelUse lists the models a run used, most spent first.
func modelUse(by map[string]float64) []results.ModelUse {
	var out []results.ModelUse
	for m, c := range by {
		if m == "" {
			continue
		}
		out = append(out, results.ModelUse{Model: m, CostUSD: float64(int64(c*1e6+0.5)) / 1e6})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CostUSD != out[j].CostUSD {
			return out[i].CostUSD > out[j].CostUSD
		}
		return out[i].Model < out[j].Model
	})
	return out
}

// snapshotBefore is the database snapshot a run left in dir for the spec
// version just before v, from that version's last round; "" when v is the
// first version or there is none.
func snapshotBefore(specs, dir string, v suite.Version) string {
	earlier, err := specVersions(specs, suite.Version{}, v)
	if err != nil || len(earlier) < 2 {
		return ""
	}
	prev := earlier[len(earlier)-2]
	found, _ := filepath.Glob(filepath.Join(dir, prev.String()+"-r*.tar.gz"))
	best, bestRound := "", -1
	for _, f := range found {
		var round int
		name := strings.TrimSuffix(filepath.Base(f), ".tar.gz")
		if _, err := fmt.Sscanf(strings.TrimPrefix(name, prev.String()+"-r"), "%d", &round); err == nil && round > bestRound {
			best, bestRound = f, round
		}
	}
	return best
}
