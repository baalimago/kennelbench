package harness

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

type buildHarness struct{ spec Spec }

func (h buildHarness) Spec() Spec          { return h.spec }
func (buildHarness) Command(Turn) []string { return nil }
func (buildHarness) Parse(string) []Event  { return nil }

func TestBuildImagePassesNamedSourceContext(t *testing.T) {
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "go.mod"), []byte("module fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$DOCKER_ARGS\"\nprintf 'image-id\\n'\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("DOCKER_ARGS", argsFile)

	h := buildHarness{spec: Spec{
		Name:          "fixture",
		Build:         fstest.MapFS{"Dockerfile": {Data: []byte("FROM scratch\n")}},
		BuildContexts: map[string]string{"clai-src": source},
	}}
	if err := BuildImage(context.Background(), h, "go", "base"); err != nil {
		t.Fatalf("BuildImage: %v", err)
	}
	b, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(b)), "\n")
	want := "clai-src=" + source
	found := false
	for i, arg := range args {
		if arg == "--build-context" && i+1 < len(args) && args[i+1] == want {
			found = true
		}
	}
	if !found {
		t.Fatalf("docker args %q do not contain --build-context %q", args, want)
	}
}

func TestBuildImageRejectsMissingSourceContext(t *testing.T) {
	h := buildHarness{spec: Spec{
		Name:          "fixture",
		Build:         fstest.MapFS{"Dockerfile": {Data: []byte("FROM scratch\n")}},
		BuildContexts: map[string]string{"clai-src": filepath.Join(t.TempDir(), "missing")},
	}}
	if err := BuildImage(context.Background(), h, "go", "base"); err == nil {
		t.Fatal("BuildImage accepted a missing named source context")
	}
}
