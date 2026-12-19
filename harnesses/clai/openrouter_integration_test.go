package clai

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/baalimago/product-story-testsuite/internal/harness"
	"github.com/baalimago/product-story-testsuite/internal/meter"
	"github.com/baalimago/product-story-testsuite/internal/sandbox"
)

func TestOpenRouterDockerIntegration(t *testing.T) {
	if os.Getenv("PSTS_DOCKER_TESTS") == "" || os.Getenv(sourceEnv) == "" {
		t.Skip("set PSTS_DOCKER_TESTS=1 and PSTS_CLAI_SOURCE=<checkout> to run against Docker")
	}
	ctx := context.Background()
	if err := harness.BuildImage(ctx, clai{}, "go", "psts-lang-go"); err != nil {
		t.Fatal(err)
	}
	gateway, err := sandbox.Gateway(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var paths []string
	upLn, err := net.Listen("tcp", gateway+":0")
	if err != nil {
		t.Fatal(err)
	}
	up := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer fake-real-key" {
			t.Errorf("upstream authorization = %q", r.Header.Get("Authorization"))
		}
		switch r.URL.Path {
		case "/api/v1/models":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"openai/gpt-6-luna","pricing":{"prompt":"0.000001","completion":"0.000002","input_cache_read":"0.0000005"},"architecture":{"output_modalities":["text"]}}]}`)
		case "/api/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"model\":\"openai/gpt-6-luna\",\"choices\":[{\"delta\":{\"content\":\"Done\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"model\":\"openai/gpt-6-luna\",\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":50,\"cost\":0.0125,\"prompt_tokens_details\":{\"cached_tokens\":400,\"cache_write_tokens\":100}}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	})}
	go up.Serve(upLn)
	defer up.Close()

	m, err := meter.Start(gateway+":0", meter.Config{Upstream: "http://" + upLn.Addr().String(), KeyHeader: "Authorization", Key: "fake-real-key"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	// The Docker daemon must see the same path as this process. A checkout-
	// local directory also works when the test runs in a sandbox with a
	// private /tmp.
	state, err := os.MkdirTemp(".", ".openrouter-state-")
	if err != nil {
		t.Fatal(err)
	}
	state, err = filepath.Abs(state)
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(state)
	workspace := filepath.Join(state, "workspace")
	if err := os.Mkdir(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		baseURLEnv:           m.URL(),
		"OPENROUTER_API_KEY": "psts-dummy-key",
		"CLAI_CONFIG_DIR":    "/psts-state/config",
		"CLAI_CACHE_DIR":     "/psts-state/cache",
		"CLAI_MANPAGE":       "off",
		"NO_COLOR":           "1",
	}
	h := clai{}
	var auth harness.Auth
	for _, candidate := range h.Spec().Auth {
		if candidate.Name == "openrouter" {
			auth = candidate
		}
	}
	if auth.Env == "" {
		t.Fatal("openrouter auth is missing")
	}
	c, err := sandbox.Run(ctx, sandbox.RunOpts{Image: "psts-go-clai", Workspace: workspace, Mounts: map[string]string{state: "/psts-state"}, Cmd: h.Command(harness.Turn{Prompt: "Reply Done", Auth: auth}), Env: env})
	if err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	code, waitErr := c.Wait(waitCtx)
	cancel()
	logs := c.Logs(200)
	c.Remove()
	if err := sandbox.Chown(ctx, "psts-lang-go", state); err != nil {
		t.Fatal(err)
	}
	if waitErr != nil || code != 0 {
		t.Fatalf("clai exit %d, %v:\n%s", code, waitErr, logs)
	}
	if !strings.Contains(logs, "Done") {
		t.Fatalf("clai output does not contain the scripted reply:\n%s", logs)
	}
	config := filepath.Join(state, "config")
	modelFile, err := os.ReadFile(filepath.Join(config, "openrouter_chat_openai_gpt-6-luna.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(modelFile), m.URL()+"/api/v1/chat/completions") {
		t.Fatalf("model file was not rewritten to the meter: %s", modelFile)
	}
	for i := 0; i < 200; i++ {
		if usage := m.ByModelUsage()["openai/gpt-6-luna"]; usage.Calls == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	usage := m.ByModelUsage()["openai/gpt-6-luna"]
	if cost, ok := usage.ProviderCost(); !ok || cost != 0.0125 {
		t.Fatalf("provider cost = %v, %v; usage %+v", cost, ok, usage)
	}
	if want := (meter.Tokens{Input: 500, Output: 50, CacheWrite: 100, CacheRead: 400}); usage.Tokens != want {
		t.Fatalf("tokens = %+v, want %+v", usage.Tokens, want)
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(paths, "\n")
	if !strings.Contains(joined, "GET /api/v1/models") || !strings.Contains(joined, "POST /api/v1/chat/completions") {
		t.Fatalf("upstream paths:\n%s", joined)
	}
}
