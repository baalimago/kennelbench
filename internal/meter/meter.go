// Package meter is the model proxy every agent talks to. It forwards
// requests to the real provider with the real API key (the agent only has a
// dummy), counts the tokens in every response, streaming or not, and stops
// forwarding once a token budget is spent.
//
// Counting is provider-agnostic: any JSON object named "usage" in a response
// body or SSE event is read, which covers Anthropic's Messages API and
// OpenAI's Chat Completions and Responses APIs, and Gemini's usageMetadata.
package meter

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Tokens is a token count, split the way providers bill.
type Tokens struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	CacheWrite int64 `json:"cache_write"`
	CacheRead  int64 `json:"cache_read"`
}

// Total is every token the provider processed.
func (t Tokens) Total() int64 { return t.Input + t.Output + t.CacheWrite + t.CacheRead }

func (t *Tokens) add(o Tokens) {
	t.Input += o.Input
	t.Output += o.Output
	t.CacheWrite += o.CacheWrite
	t.CacheRead += o.CacheRead
}

// ModelUsage is one model's metered tokens and provider-reported cost.
type ModelUsage struct {
	Tokens
	CostUSD   float64
	Calls     int64
	CostCalls int64
}

// ProviderCost returns the exact cost only when every call reported it.
func (u ModelUsage) ProviderCost() (float64, bool) {
	return u.CostUSD, u.Calls > 0 && u.Calls == u.CostCalls
}

// Config sets up a Meter.
type Config struct {
	Upstream  string // e.g. https://api.anthropic.com
	KeyHeader string // header carrying the key: x-api-key or Authorization
	Key       string // the real key; "Bearer " is added for Authorization
	MaxTokens int64  // 0 = no limit
	// OnLimit is called once, when the budget is spent.
	OnLimit func()
	// Log receives one JSON line per model call; may be nil.
	Log io.Writer
}

// Meter is a running proxy.
type Meter struct {
	cfg      Config
	srv      *http.Server
	ln       net.Listener
	mu       sync.Mutex
	total    Tokens
	byModel  map[string]ModelUsage
	calls    int64
	limitHit bool
	logMu    sync.Mutex
}

// Start listens on addr (host:port; port 0 picks one) and serves.
func Start(addr string, cfg Config) (*Meter, error) {
	up, err := url.Parse(cfg.Upstream)
	if err != nil || up.Scheme == "" || up.Host == "" {
		return nil, fmt.Errorf("meter: bad upstream %q", cfg.Upstream)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("meter: listen on %s: %w", addr, err)
	}
	m := &Meter{cfg: cfg, ln: ln, byModel: map[string]ModelUsage{}}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(up)
			r.Out.Host = up.Host
			r.Out.Header.Del("x-api-key")
			r.Out.Header.Del("Authorization")
			key := cfg.Key
			if strings.EqualFold(cfg.KeyHeader, "Authorization") {
				key = "Bearer " + key
			}
			r.Out.Header.Set(cfg.KeyHeader, key)
			// Plain bodies are easier to count than compressed ones.
			r.Out.Header.Del("Accept-Encoding")
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Body = m.counting(resp)
			return nil
		},
		FlushInterval: -1, // stream SSE through as it arrives
		// An unreachable provider is the agent's problem to report; keep it
		// off the terminal, where it would break the status line.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			m.finish(r.URL.Path, http.StatusBadGateway, "", ModelUsage{}, 0)
			http.Error(w, "psts meter: provider unreachable: "+err.Error(), http.StatusBadGateway)
		},
	}
	m.srv = &http.Server{ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m.LimitHit() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"type":"error","error":{"type":"rate_limit_error","message":"psts token budget spent; stop now"}}`)
			return
		}
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = m.srv.Serve(ln) }()
	return m, nil
}

// URL is the base URL agents use.
func (m *Meter) URL() string { return "http://" + m.ln.Addr().String() }

// Close stops the proxy.
func (m *Meter) Close() error { return m.srv.Close() }

// Total returns the tokens counted so far, and the number of model calls.
func (m *Meter) Total() (Tokens, int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.total, m.calls
}

// LimitHit reports whether the budget is spent.
func (m *Meter) LimitHit() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.limitHit
}

// record adds a delta from one response as soon as it is seen, so the budget
// is enforced while a long stream is still running.
func (m *Meter) record(delta Tokens) {
	m.mu.Lock()
	m.total.add(delta)
	fire := false
	if m.cfg.MaxTokens > 0 && !m.limitHit && m.total.Total() >= m.cfg.MaxTokens {
		m.limitHit, fire = true, true
	}
	m.mu.Unlock()
	if fire && m.cfg.OnLimit != nil {
		go m.cfg.OnLimit()
	}
}

func (m *Meter) finish(path string, status int, model string, usage ModelUsage, took time.Duration) {
	t := usage.Tokens
	m.mu.Lock()
	m.calls++
	if usage.Calls > 0 {
		bm := m.byModel[model]
		bm.Tokens.add(t)
		bm.Calls++
		bm.CostUSD += usage.CostUSD
		bm.CostCalls += usage.CostCalls
		m.byModel[model] = bm
	}
	m.mu.Unlock()
	if m.cfg.Log == nil {
		return
	}
	line, _ := json.Marshal(map[string]any{
		"at": time.Now().UTC().Format(time.RFC3339Nano), "path": path, "status": status,
		"model": model, "tokens": t, "ms": took.Milliseconds(),
		"cost_usd": usage.CostUSD, "cost_reported": usage.CostCalls > 0,
	})
	m.logMu.Lock()
	defer m.logMu.Unlock()
	fmt.Fprintf(m.cfg.Log, "%s\n", line)
}

// counting wraps a response body: SSE is counted event by event as it
// streams, anything else when the body ends.
func (m *Meter) counting(resp *http.Response) io.ReadCloser {
	start := time.Now()
	pr, pw := io.Pipe()
	body := resp.Body
	sse := strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
	path := resp.Request.URL.Path
	status := resp.StatusCode
	go func() {
		var counter usageCounter
		var buf bytes.Buffer
		tee := io.TeeReader(body, pw)
		if sse {
			sc := bufio.NewScanner(tee)
			sc.Buffer(make([]byte, 64<<10), 16<<20)
			for sc.Scan() {
				line := sc.Text()
				if data, ok := strings.CutPrefix(line, "data:"); ok {
					m.record(counter.observe([]byte(strings.TrimSpace(data))))
				}
			}
			_, _ = io.Copy(io.Discard, tee)
		} else {
			_, _ = io.Copy(&buf, io.LimitReader(tee, 64<<20))
			_, _ = io.Copy(io.Discard, tee)
			m.record(counter.observe(buf.Bytes()))
		}
		body.Close()
		pw.Close()
		m.finish(path, status, counter.model, counter.result(), time.Since(start))
	}()
	return pr
}

// usageCounter turns the usage objects of one response into deltas. Within
// a response, providers repeat or grow counts (Anthropic's message_start then
// message_delta), so each field is the maximum seen, and only growth counts.
type usageCounter struct {
	seen      Tokens
	model     string // the model that answered, from the first "model" seen
	usage     bool
	costUSD   float64
	costFound bool
}

func (c *usageCounter) result() ModelUsage {
	calls, costCalls := int64(0), int64(0)
	if c.usage {
		calls = 1
	}
	if c.costFound {
		costCalls = 1
	}
	return ModelUsage{Tokens: c.seen, CostUSD: c.costUSD, Calls: calls, CostCalls: costCalls}
}

func (c *usageCounter) observe(data []byte) Tokens {
	var v any
	if json.Unmarshal(data, &v) != nil {
		return Tokens{}
	}
	if c.model == "" {
		c.model = findModel(v, 0)
	}
	next := c.seen
	costFound := false
	var costUSD float64
	walkUsage(v, func(u map[string]any) {
		c.usage = true
		cacheRead := num(u, "cache_read_input_tokens") + nested(u, "prompt_tokens_details", "cached_tokens") + nested(u, "input_tokens_details", "cached_tokens")
		cacheWrite := num(u, "cache_creation_input_tokens") + nested(u, "prompt_tokens_details", "cache_write_tokens") + nested(u, "input_tokens_details", "cache_write_tokens")
		input := num(u, "input_tokens") + num(u, "prompt_tokens")
		if _, openai := u["prompt_tokens"]; openai {
			cached := cacheRead
			if cached == 0 {
				// Moonshot (Kimi) puts the cache hits next to prompt_tokens.
				cached = num(u, "cached_tokens")
				cacheRead += cached
			}
			input -= cached + cacheWrite // OpenAI's prompt count includes cache reads and writes
		} else if _, resp := u["input_tokens_details"]; resp {
			input -= nested(u, "input_tokens_details", "cached_tokens") + nested(u, "input_tokens_details", "cache_write_tokens")
		}
		if _, gemini := u["promptTokenCount"]; gemini {
			// Gemini's prompt count includes cached tokens; thinking is billed as output.
			cacheRead = num(u, "cachedContentTokenCount")
			input = num(u, "promptTokenCount") - cacheRead
		}
		t := Tokens{
			Input:      input,
			Output:     num(u, "output_tokens") + num(u, "completion_tokens") + num(u, "candidatesTokenCount") + num(u, "thoughtsTokenCount"),
			CacheWrite: cacheWrite,
			CacheRead:  cacheRead,
		}
		if _, gemini := u["promptTokenCount"]; gemini {
			// Every Gemini chunk carries the whole count so far, and the
			// cached share can show up only in a later one: take it as is.
			next = t
			return
		}
		next.Input = max(next.Input, t.Input)
		next.Output = max(next.Output, t.Output)
		next.CacheWrite = max(next.CacheWrite, t.CacheWrite)
		next.CacheRead = max(next.CacheRead, t.CacheRead)
		if cost, ok := u["cost"].(float64); ok {
			costUSD = max(costUSD, cost)
			costFound = true
		}
	})
	if costFound {
		c.costUSD = max(c.costUSD, costUSD)
		c.costFound = true
	}
	delta := Tokens{
		Input: next.Input - c.seen.Input, Output: next.Output - c.seen.Output,
		CacheWrite: next.CacheWrite - c.seen.CacheWrite, CacheRead: next.CacheRead - c.seen.CacheRead,
	}
	c.seen = next
	return delta
}

func walkUsage(v any, fn func(map[string]any)) {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			if u, ok := child.(map[string]any); ok && (k == "usage" || k == "usageMetadata") {
				fn(u)
				continue
			}
			walkUsage(child, fn)
		}
	case []any:
		for _, child := range x {
			walkUsage(child, fn)
		}
	}
}

func num(m map[string]any, key string) int64 {
	f, _ := m[key].(float64)
	return int64(f)
}

func nested(m map[string]any, obj, key string) int64 {
	inner, _ := m[obj].(map[string]any)
	return num(inner, key)
}

// ByModelUsage returns the tokens and provider cost counted per model that
// answered, as the responses name it ("" when a response named none).
func (m *Meter) ByModelUsage() map[string]ModelUsage {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]ModelUsage, len(m.byModel))
	for k, v := range m.byModel {
		out[k] = v
	}
	return out
}

// ByModel returns the tokens counted so far per model.
func (m *Meter) ByModel() map[string]Tokens {
	out := map[string]Tokens{}
	for model, usage := range m.ByModelUsage() {
		out[model] = usage.Tokens
	}
	return out
}

// findModel finds the "model" a response names: at the top of the body
// (OpenAI chat), or one level down (Anthropic's message_start.message,
// the Responses API's response).
func findModel(v any, depth int) string {
	x, ok := v.(map[string]any)
	if !ok || depth > 2 {
		return ""
	}
	for _, k := range []string{"model", "modelVersion"} {
		if s, ok := x[k].(string); ok && s != "" {
			return s
		}
	}
	for _, k := range []string{"message", "response"} {
		if s := findModel(x[k], depth+1); s != "" {
			return s
		}
	}
	return ""
}
