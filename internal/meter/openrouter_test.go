package meter

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestOpenRouterUsageAndProviderCost(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"model\":\"openai/gpt-6-luna\",\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":10,\"cost\":0.01,\"prompt_tokens_details\":{\"cached_tokens\":400,\"cache_write_tokens\":100}}}\n\n")
		fmt.Fprint(w, "data: {\"model\":\"openai/gpt-6-luna\",\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":50,\"cost\":0.0125,\"prompt_tokens_details\":{\"cached_tokens\":400,\"cache_write_tokens\":100}}}\n\n")
	}))
	defer up.Close()
	var log lockedBuffer
	m, err := Start("127.0.0.1:0", Config{Upstream: up.URL, KeyHeader: "Authorization", Key: "fake", Log: &log})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	call(t, m.URL(), "/api/v1/chat/completions", "dummy")
	waitCalls(m, 1)
	got := m.ByModelUsage()["openai/gpt-6-luna"]
	if want := (Tokens{Input: 500, Output: 50, CacheWrite: 100, CacheRead: 400}); got.Tokens != want {
		t.Fatalf("tokens = %+v, want %+v", got.Tokens, want)
	}
	if cost, ok := got.ProviderCost(); !ok || cost != 0.0125 {
		t.Fatalf("ProviderCost = %v, %v; want 0.0125, true", cost, ok)
	}
	if got.Calls != 1 || got.CostCalls != 1 {
		t.Fatalf("calls = %d, cost calls = %d; want one response and one cost", got.Calls, got.CostCalls)
	}

	deadline := time.Now().Add(time.Second)
	for log.String() == "" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	var line struct {
		CostUSD      float64 `json:"cost_usd"`
		CostReported bool    `json:"cost_reported"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(log.String())), &line); err != nil {
		t.Fatalf("decode model-call log %q: %v", log.String(), err)
	}
	if line.CostUSD != 0.0125 || !line.CostReported {
		t.Fatalf("logged cost = %+v, want 0.0125 and reported", line)
	}
}

func TestProviderCostMustCoverEveryCall(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		usage := `"prompt_tokens":0,"completion_tokens":0`
		if calls.Add(1) == 1 {
			usage = `"prompt_tokens":100,"completion_tokens":5,"cost":0.01`
		}
		fmt.Fprintf(w, `{"model":"openai/gpt-6-luna","usage":{%s}}`, usage)
	}))
	defer up.Close()
	m, err := Start("127.0.0.1:0", Config{Upstream: up.URL, KeyHeader: "Authorization", Key: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	call(t, m.URL(), "/api/v1/chat/completions", "dummy")
	call(t, m.URL(), "/api/v1/chat/completions", "dummy")
	waitCalls(m, 2)
	got := m.ByModelUsage()["openai/gpt-6-luna"]
	if cost, ok := got.ProviderCost(); ok {
		t.Fatalf("ProviderCost = %v, true; one call has no provider cost", cost)
	}
	if got.Calls != 2 || got.CostCalls != 1 || got.CostUSD != 0.01 {
		t.Fatalf("usage = %+v, want 2 calls, 1 costed, cost 0.01", got)
	}
}

func TestExplicitZeroProviderCost(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"openai/gpt-6-luna","usage":{"prompt_tokens":0,"completion_tokens":0,"cost":0}}`)
	}))
	defer up.Close()
	m, err := Start("127.0.0.1:0", Config{Upstream: up.URL, KeyHeader: "Authorization", Key: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	call(t, m.URL(), "/api/v1/chat/completions", "dummy")
	waitCalls(m, 1)
	if cost, ok := m.ByModelUsage()["openai/gpt-6-luna"].ProviderCost(); !ok || cost != 0 {
		t.Fatalf("ProviderCost = %v, %v; want explicit zero", cost, ok)
	}
}
