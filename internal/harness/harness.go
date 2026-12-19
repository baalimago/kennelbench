// Package harness is the shared interface every agent harness implements,
// and the registry psts finds them in.
//
// A harness is one Go package under harnesses/<name>/ that registers itself
// with Register in an init function, next to the Dockerfile that installs
// it. It owns everything specific to that agent: how to install it, the
// command for one turn, and how to read what it prints. Nothing outside the
// harness's own folder knows about its flags or its output format, so
// harnesses can be added side by side without touching each other.
package harness

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// Harness is one agent harness.
type Harness interface {
	// Spec says how to install and set up the harness. It does not change
	// from turn to turn.
	Spec() Spec
	// Command is the argv that runs one turn to completion without asking
	// anything, in the container, with /workspace as the working directory.
	Command(t Turn) []string
	// Parse reads one line of the harness's output (stdout and stderr,
	// merged) and says what happened in it. Lines it doesn't understand
	// give nil, or Plain(line) to show them in the live feed as they are.
	Parse(line string) []Event
}

// Spec is the static part of a harness.
type Spec struct {
	// Name is what psts grade takes, e.g. "codex". The same as its folder.
	Name string
	// Build is the docker build context: a Dockerfile that starts with
	// "ARG BASE" and "FROM ${BASE}" (the language image) and installs the
	// harness system-wide, plus any files it copies.
	Build fs.FS
	// BuildContexts are additional named Docker build contexts. A path is
	// read from the host at build time; it can hold uncommitted source.
	BuildContexts map[string]string
	// Version is the argv that prints the harness's version, recorded in
	// run.json (the leaderboard groups by it).
	Version []string
	// Auth lists the ways to reach a model provider; -auth picks one by
	// name, else the first whose credential is set on the host.
	Auth []Auth
	// Env is added to the container's environment on every turn.
	Env map[string]string
	// StateDir is where the harness keeps its sessions and memory in the
	// container. psts mounts one folder there for the whole run, so a turn
	// can continue an earlier session (Turn.Resume). Empty: no state.
	StateDir string
}

// Auth is one way to authenticate to a model provider. The agent talks to
// the meter, never the provider: the real credential is read from Env on
// the host and sent upstream by the meter in Header ("Bearer " is added for
// Authorization), while inside the container Env holds a dummy and BaseURLEnv
// points at the meter.
type Auth struct {
	Name       string // -auth value, e.g. "api-key", "subscription", "openai"
	Env        string // host variable holding the credential; a dummy in the container
	Header     string // header the meter sends the credential in
	Upstream   string // the provider, e.g. https://api.openai.com/v1
	BaseURLEnv string // variable the harness reads its base URL from
	// BaseURLPath is added to the meter's URL for BaseURLEnv, for harnesses
	// that expect the version path in their base URL (".../v1").
	BaseURLPath string
	// ProviderCost says the provider reports the exact cost of every call.
	// psts uses usage.cost instead of list prices, and records no cost when
	// any model call in a turn omitted it.
	ProviderCost bool
}

// Turn is one run of the harness.
type Turn struct {
	Prompt string
	Model  string // -model; empty for the harness's default
	Resume bool   // continue the previous session instead of starting one
	Auth   Auth   // how this run reaches its provider
}

// Kind is what an Event is about.
type Kind string

const (
	Start     Kind = "start"      // a session started; Model, when known
	Say       Kind = "say"        // the agent said Text
	Tool      Kind = "tool"       // the agent called Tool
	ToolError Kind = "tool_error" // a tool call failed
	Done      Kind = "done"       // the turn ended; totals for the whole command
	Info      Kind = "info"       // anything else worth showing: Text
)

// Event is something that happened in a turn, in terms every harness
// shares. The live feed, cost, models and the report's tool statistics are
// all read from events.
type Event struct {
	Kind Kind   `json:"kind"`
	Text string `json:"text,omitempty"` // Say, Info

	// Tool: the harness's own name for the tool, what it was called on as
	// the feed shows it (a path, a pattern), and for tools that run a shell
	// command, the command.
	Tool   string `json:"tool,omitempty"`
	Detail string `json:"detail,omitempty"`
	Shell  string `json:"shell,omitempty"`

	// Start: the model the session runs on.
	Model string `json:"model,omitempty"`

	// Done: what the harness reports about the turn, when it does. Leave
	// CostUSD at 0 when the harness prints no cost; psts then prices the
	// metered tokens. Models is the cost per model, when known.
	CostUSD float64            `json:"cost_usd,omitempty"`
	Turns   int64              `json:"turns,omitempty"`
	Models  map[string]float64 `json:"models,omitempty"`
	Failed  bool               `json:"failed,omitempty"`
}

// Plain is a line shown in the feed as it is; nil for a blank line.
func Plain(line string) []Event {
	if line = strings.TrimSpace(line); line == "" {
		return nil
	}
	return []Event{{Kind: Info, Text: line}}
}

var (
	mu       sync.Mutex
	registry = map[string]Harness{}
)

// Register adds a harness; call it from the harness package's init.
func Register(h Harness) {
	mu.Lock()
	defer mu.Unlock()
	name := h.Spec().Name
	if _, dup := registry[name]; dup {
		panic("harness " + name + " registered twice")
	}
	registry[name] = h
}

// Get returns the harness called name, checked.
func Get(name string) (Harness, error) {
	mu.Lock()
	h, ok := registry[name]
	mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown harness %q; psts has %s", name, strings.Join(Names(), ", "))
	}
	if err := Check(h); err != nil {
		return nil, err
	}
	return h, nil
}

// Names lists the registered harnesses.
func Names() []string {
	mu.Lock()
	defer mu.Unlock()
	var out []string
	for n := range registry {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// Check reports what is missing from a harness's Spec.
func Check(h Harness) error {
	s := h.Spec()
	if s.Name == "" {
		return fmt.Errorf("a harness has no name")
	}
	if s.Build == nil {
		return fmt.Errorf("harness %s: no build context", s.Name)
	}
	if _, err := fs.Stat(s.Build, "Dockerfile"); err != nil {
		return fmt.Errorf("harness %s: no Dockerfile", s.Name)
	}
	if len(s.Auth) == 0 {
		return fmt.Errorf("harness %s: no auth modes", s.Name)
	}
	for _, a := range s.Auth {
		if a.Name == "" || a.Env == "" || a.Header == "" || a.Upstream == "" || a.BaseURLEnv == "" {
			return fmt.Errorf("harness %s: auth %q needs name, env, header, upstream and base URL env", s.Name, a.Name)
		}
	}
	return nil
}

// Image is the tag of the language+harness image.
func Image(h Harness, language string) string { return "psts-" + language + "-" + h.Spec().Name }

// BuildImage builds the harness layer on the language image base.
func BuildImage(ctx context.Context, h Harness, language, base string) error {
	dir, err := os.MkdirTemp("", "psts-harness-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.CopyFS(dir, h.Spec().Build); err != nil {
		return fmt.Errorf("harness %s: build context: %w", h.Spec().Name, err)
	}
	tag := Image(h, language)
	args := []string{"build", "-q", "--build-arg", "BASE=" + base, "-t", tag}
	names := make([]string, 0, len(h.Spec().BuildContexts))
	for name := range h.Spec().BuildContexts {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		source := h.Spec().BuildContexts[name]
		info, err := os.Stat(source)
		if err != nil {
			return fmt.Errorf("harness %s: build context %s: %w", h.Spec().Name, name, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("harness %s: build context %s is not a directory: %s", h.Spec().Name, name, source)
		}
		abs, err := filepath.Abs(source)
		if err != nil {
			return fmt.Errorf("harness %s: build context %s: %w", h.Spec().Name, name, err)
		}
		args = append(args, "--build-context", name+"="+abs)
	}
	args = append(args, filepath.Clean(dir))
	cmd := exec.CommandContext(ctx, "docker", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("build image %s: %w\n%s", tag, err, out)
	}
	return nil
}

// PickAuth returns the auth mode called name and its credential from the
// host environment. With an empty name, it is the first mode whose variable
// is set, so a run uses whatever credential the host has.
func PickAuth(h Harness, name string) (Auth, string, error) {
	s := h.Spec()
	var names []string
	for _, a := range s.Auth {
		names = append(names, a.Name+" ("+a.Env+")")
		if name != "" && a.Name != name {
			continue
		}
		if v := os.Getenv(a.Env); v != "" {
			return a, v, nil
		}
		if name != "" {
			return Auth{}, "", fmt.Errorf("-auth %s needs %s set on the host", name, a.Env)
		}
	}
	if name != "" {
		return Auth{}, "", fmt.Errorf("harness %s has no auth mode %q; it has %s", s.Name, name, strings.Join(names, ", "))
	}
	return Auth{}, "", fmt.Errorf("no credential for harness %s: set one of %s", s.Name, strings.Join(names, ", "))
}

// Result is what a turn's output says about the turn as a whole: the last
// Done event's cost and turns, and the models it named.
type Result struct {
	CostUSD  float64
	Turns    int64
	Reported bool // a Done event carried a cost
	Failed   bool
	Models   map[string]float64 // model -> cost, 0 when only named
}

// Read parses a turn's whole output.
func Read(h Harness, log string) Result {
	res := Result{Models: map[string]float64{}}
	for _, line := range strings.Split(log, "\n") {
		res.add(h.Parse(line))
	}
	return res
}

func (r *Result) add(evs []Event) {
	for _, e := range evs {
		switch e.Kind {
		case Start:
			if e.Model != "" {
				r.Models[e.Model] += 0
			}
		case Done:
			r.Turns, r.Failed = e.Turns, e.Failed
			if e.CostUSD > 0 {
				r.CostUSD, r.Reported = e.CostUSD, true
			}
			for m, c := range e.Models {
				r.Models[m] += c
			}
		}
	}
}
