package main

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestHealthAndModels(t *testing.T) {
	s := newServer(config{servedModelName: "qwen2-5-7b", maxNumSeqs: 4})
	h := s.routes()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("/health status = %d, want 200", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"qwen2-5-7b"`) {
		t.Fatalf("/v1/models unexpected: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestStreamWithIncludeUsageAndStop(t *testing.T) {
	s := newServer(config{servedModelName: "qwen2-5-7b", maxNumSeqs: 4})
	h := s.routes()

	body := `{"model":"qwen2-5-7b","messages":[{"role":"user","content":"只回复一个字：好"}],"max_tokens":100,"stop":["\n"],"stream":true,"stream_options":{"include_usage":true}}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	var chunks int
	var gotUsage *usage
	var sawDone bool
	sc := bufio.NewScanner(rec.Body)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			sawDone = true
			continue
		}
		var env struct {
			Choices []any  `json:"choices"`
			Usage   *usage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &env); err != nil {
			t.Fatalf("unmarshal chunk %q: %v", data, err)
		}
		if len(env.Choices) > 0 {
			chunks++
		}
		if env.Usage != nil {
			gotUsage = env.Usage
		}
	}
	if !sawDone || chunks != 4 || gotUsage == nil || gotUsage.CompletionTokens != 4 {
		t.Fatalf("unexpected SSE stream: done=%v chunks=%d usage=%+v", sawDone, chunks, gotUsage)
	}
}

func TestIgnoreEOSExactCompletionTokensAndMetrics(t *testing.T) {
	s := newServer(config{servedModelName: "qwen2-5-7b", maxNumSeqs: 4})
	h := s.routes()

	body := `{"model":"qwen2-5-7b","messages":[{"role":"user","content":"写个长故事"}],"max_tokens":300,"ignore_eos":true}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var resp struct {
		Usage usage `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if resp.Usage.CompletionTokens != 300 || resp.Usage.TotalTokens != resp.Usage.PromptTokens+300 {
		t.Fatalf("unexpected usage: %+v", resp.Usage)
	}

	mrec := httptest.NewRecorder()
	h.ServeHTTP(mrec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	metricsBody := mrec.Body.String()
	for _, want := range []string{
		`vllm:num_requests_running{model_name="qwen2-5-7b"} 0`,
		`vllm:num_requests_waiting{model_name="qwen2-5-7b"} 0`,
		`vllm:generation_tokens_total{model_name="qwen2-5-7b"} 300`,
	} {
		if !strings.Contains(metricsBody, want) {
			t.Fatalf("metrics missing %q:\n%s", want, metricsBody)
		}
	}
}

func TestQueueingMetricsUnderConcurrency(t *testing.T) {
	s := newServer(config{
		servedModelName: "qwen2-5-7b",
		maxNumSeqs:      1,
		ttft:            60 * time.Millisecond,
	})
	h := s.routes()

	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
				strings.NewReader(`{"model":"qwen2-5-7b","messages":[{"role":"user","content":"hi"}],"max_tokens":1}`)))
		}()
	}

	time.Sleep(20 * time.Millisecond)
	if s.running.Load() != 1 || s.waiting.Load() != 1 {
		t.Fatalf("expected running=1 waiting=1 while saturated, got running=%d waiting=%d",
			s.running.Load(), s.waiting.Load())
	}
	wg.Wait()
}
