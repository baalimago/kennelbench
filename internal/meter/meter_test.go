package meter

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const anthropicSSE = `event: message_start
data: {"type":"message_start","message":{"model":"claude-x","usage":{"input_tokens":10,"cache_creation_input_tokens":100,"cache_read_input_tokens":1000,"output_tokens":1}}}

event: content_block_delta
data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}

event: message_delta
data: {"type":"message_delta","usage":{"output_tokens":42}}

event: message_stop
data: {"type":"message_stop"}

`

const geminiSSE = `data: {"candidates":[{"content":{"parts":[{"text":"hi"}]}}],"usageMetadata":{"promptTokenCount":100,"totalTokenCount":100},"modelVersion":"gemini-x-001"}

data: {"candidates":[{"content":{"parts":[{"text":"!"}]}}],"usageMetadata":{"promptTokenCount":100,"cachedContentTokenCount":60,"candidatesTokenCount":8,"thoughtsTokenCount":4,"totalTokenCount":112},"modelVersion":"gemini-x-001"}

`

const responsesSSE = `event: response.created
data: {"type":"response.created","response":{"model":"gpt-r","usage":null}}

event: response.completed
data: {"type":"response.completed","response":{"model":"gpt-r","usage":{"input_tokens":35,"input_tokens_details":{"cached_tokens":10,"cache_write_tokens":5},"output_tokens":5}}}

`

func upstream(t *testing.T, gotKey *atomic.Value) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey.Store(r.Header.Get("x-api-key") + "|" + r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/v1/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, anthropicSSE)
		case "/v1/responses":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, responsesSSE)
		case "/v1beta/models/gemini-x:streamGenerateContent":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, geminiSSE)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"model":"gpt-x","choices":[],"usage":{"prompt_tokens":50,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":20}}}`)
		}
	}))
}

func call(t *testing.T, base, path, key string) (int, string) {
	req, _ := http.NewRequest("POST", base+path, strings.NewReader(`{}`))
	req.Header.Set("x-api-key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func waitCalls(m *Meter, n int64) {
	for i := 0; i < 200; i++ {
		if _, c := m.Total(); c >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCountsAnthropicStreamAndOpenAIJSON(t *testing.T) {
	var key atomic.Value
	up := upstream(t, &key)
	defer up.Close()
	m, err := Start("127.0.0.1:0", Config{Upstream: up.URL, KeyHeader: "x-api-key", Key: "real"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	status, body := call(t, m.URL(), "/v1/messages", "dummy")
	if status != 200 || !strings.Contains(body, "message_stop") {
		t.Fatalf("stream not passed through: %d %q", status, body)
	}
	if got := key.Load().(string); got != "real|" {
		t.Fatalf("upstream saw key %q, want the real one only", got)
	}
	call(t, m.URL(), "/v1/chat/completions", "dummy")
	waitCalls(m, 2)

	got, calls := m.Total()
	want := Tokens{Input: 10 + 30, Output: 42 + 7, CacheWrite: 100, CacheRead: 1000 + 20}
	if got != want || calls != 2 {
		t.Fatalf("got %+v over %d calls, want %+v over 2", got, calls, want)
	}
}

func TestStopsAtBudget(t *testing.T) {
	var key atomic.Value
	up := upstream(t, &key)
	defer up.Close()
	var fired atomic.Int32
	m, err := Start("127.0.0.1:0", Config{
		Upstream: up.URL, KeyHeader: "x-api-key", Key: "real", MaxTokens: 1000,
		OnLimit: func() { fired.Add(1) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	call(t, m.URL(), "/v1/messages", "dummy") // 1153 tokens: over budget
	waitCalls(m, 1)
	if !m.LimitHit() {
		t.Fatal("limit not hit after 1153 of 1000 tokens")
	}
	if status, _ := call(t, m.URL(), "/v1/messages", "dummy"); status != http.StatusTooManyRequests {
		t.Fatalf("call after the budget got %d, want 429", status)
	}
	time.Sleep(20 * time.Millisecond)
	if fired.Load() != 1 {
		t.Fatalf("OnLimit fired %d times, want 1", fired.Load())
	}
}

func TestTokensByModel(t *testing.T) {
	var key atomic.Value
	up := upstream(t, &key)
	defer up.Close()
	m, err := Start("127.0.0.1:0", Config{Upstream: up.URL, KeyHeader: "x-api-key", Key: "real"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	call(t, m.URL(), "/v1/messages", "dummy")
	call(t, m.URL(), "/v1/chat/completions", "dummy")
	call(t, m.URL(), "/v1/responses", "dummy")
	call(t, m.URL(), "/v1beta/models/gemini-x:streamGenerateContent", "dummy")
	waitCalls(m, 4)
	got := m.ByModel()
	want := map[string]Tokens{
		"claude-x":     {Input: 10, Output: 42, CacheWrite: 100, CacheRead: 1000},
		"gpt-x":        {Input: 30, Output: 7, CacheRead: 20},
		"gpt-r":        {Input: 20, Output: 5, CacheWrite: 5, CacheRead: 10},
		"gemini-x-001": {Input: 40, Output: 12, CacheRead: 60},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %+v, want %+v", k, got[k], v)
		}
	}
}
