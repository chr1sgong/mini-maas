package main

import (
	"bufio"
	"encoding/json"
	"net"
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

func TestDrainingHealthReturns503WhileServingRequests(t *testing.T) {
	s := newServer(config{servedModelName: "qwen2-5-7b", maxNumSeqs: 4})
	h := s.routes()

	s.startDraining()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/health while draining status = %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "draining") {
		t.Fatalf("/health while draining body = %q, want draining", rec.Body.String())
	}

	// Racing inference request arriving during drainDelay should still succeed.
	body := `{"model":"qwen2-5-7b","messages":[{"role":"user","content":"hi"}],"max_tokens":4,"stream":true}`
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Fatalf("chat completions while draining failed: code=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGracefulShutdownDrainsInFlightStream(t *testing.T) {
	s := newServer(config{
		servedModelName: "qwen2-5-7b",
		maxNumSeqs:      4,
		ttft:            20 * time.Millisecond,
		tpot:            15 * time.Millisecond,
	})
	srv := &http.Server{Handler: s.routes()}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(ln)
	}()

	baseURL := "http://" + ln.Addr().String()
	client := &http.Client{Timeout: 5 * time.Second}

	// Start a long-running streaming request (~20ms + 11*15ms ≈ 185ms).
	streamDone := make(chan error, 1)
	streamBody := make(chan string, 1)
	go func() {
		reqBody := `{"model":"qwen2-5-7b","messages":[{"role":"user","content":"drain test"}],"max_tokens":12,"ignore_eos":true,"stream":true}`
		resp, err := client.Post(baseURL+"/v1/chat/completions", "application/json", strings.NewReader(reqBody))
		if err != nil {
			streamDone <- err
			return
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			streamDone <- http.ErrHandlerTimeout
			return
		}
		var sb strings.Builder
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			sb.WriteString(sc.Text())
			sb.WriteByte('\n')
		}
		streamBody <- sb.String()
		streamDone <- sc.Err()
	}()

	// Wait until the stream is actively running inside fake-vllm.
	deadline := time.Now().Add(2 * time.Second)
	for s.running.Load() < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for stream request to start running")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Trigger graceful shutdown with a short drainDelay and generous shutdownTimeout.
	shutdownErr := make(chan error, 1)
	go func() {
		shutdownErr <- gracefulShutdown(srv, s, 40*time.Millisecond, 5*time.Second)
	}()

	// During drainDelay, /health should immediately report 503.
	time.Sleep(10 * time.Millisecond)
	healthResp, err := client.Get(baseURL + "/health")
	if err != nil {
		t.Fatalf("GET /health during drainDelay failed: %v", err)
	}
	_ = healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET /health during drainDelay = %d, want 503", healthResp.StatusCode)
	}

	// The in-flight SSE stream must finish completely with [DONE].
	if err := <-streamDone; err != nil {
		t.Fatalf("in-flight stream failed during graceful shutdown: %v", err)
	}
	gotStream := <-streamBody
	if !strings.Contains(gotStream, "data: [DONE]") {
		t.Fatalf("in-flight stream missing [DONE]: %s", gotStream)
	}
	if err := <-shutdownErr; err != nil {
		t.Fatalf("gracefulShutdown returned error: %v", err)
	}
	if err := <-serveErr; err != nil && err != http.ErrServerClosed {
		t.Fatalf("srv.Serve returned unexpected error: %v", err)
	}
}

func TestFaultInjectionErrorDelayAndHealth(t *testing.T) {
	s := newServer(config{servedModelName: "qwen2-5-7b", maxNumSeqs: 4})
	h := s.routes()

	// Configure 503 grey failure (affect_health=false keeps /health returning 200).
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mock/fault",
		strings.NewReader(`{"mode":"error","status_code":503,"affect_health":false}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /_mock/fault status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}

	healthRec := httptest.NewRecorder()
	h.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if healthRec.Code != http.StatusOK {
		t.Fatalf("/health with affect_health=false status = %d, want 200", healthRec.Code)
	}

	chatBody := `{"model":"qwen2-5-7b","messages":[{"role":"user","content":"hi"}],"max_tokens":4}`
	chatRec := httptest.NewRecorder()
	h.ServeHTTP(chatRec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(chatBody)))
	if chatRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("chat under error fault status = %d, want 503", chatRec.Code)
	}

	// Check counters via GET /_mock/fault.
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/_mock/fault", nil))
	var st faultStatusResponse
	if err := json.Unmarshal(getRec.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode fault status: %v", err)
	}
	if st.Mode != faultModeError || st.RequestsReceivedTotal != 1 || st.InjectedTotal != 1 {
		t.Fatalf("unexpected fault status: %+v", st)
	}

	// affect_health=true makes /health return 503.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/_mock/fault",
		strings.NewReader(`{"mode":"delay","delay_ms":30,"affect_health":true}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST delay fault status = %d, want 200", rec.Code)
	}
	healthRec = httptest.NewRecorder()
	h.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if healthRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/health with affect_health=true status = %d, want 503", healthRec.Code)
	}

	start := time.Now()
	chatRec = httptest.NewRecorder()
	h.ServeHTTP(chatRec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(chatBody)))
	if chatRec.Code != http.StatusOK || time.Since(start) < 25*time.Millisecond {
		t.Fatalf("delay fault unexpected: code=%d elapsed=%s", chatRec.Code, time.Since(start))
	}

	// DELETE /_mock/fault clears fault and restores /health.
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, httptest.NewRequest(http.MethodDelete, "/_mock/fault", nil))
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE /_mock/fault status = %d, want 200", delRec.Code)
	}
	healthRec = httptest.NewRecorder()
	h.ServeHTTP(healthRec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if healthRec.Code != http.StatusOK {
		t.Fatalf("/health after reset status = %d, want 200", healthRec.Code)
	}

	// Invalid mode rejected with 400.
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, httptest.NewRequest(http.MethodPost, "/_mock/fault", strings.NewReader(`{"mode":"bogus"}`)))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid fault mode status = %d, want 400", badRec.Code)
	}
}

func TestFaultInjectionAbortAndAbortAfterHeadersOverTCP(t *testing.T) {
	s := newServer(config{servedModelName: "qwen2-5-7b", maxNumSeqs: 4})
	srv := httptest.NewServer(s.routes())
	defer srv.Close()

	client := srv.Client()
	chatBody := `{"model":"qwen2-5-7b","messages":[{"role":"user","content":"hi"}],"stream":true}`

	// 1. abort: closes TCP connection before response headers.
	resp, err := client.Post(srv.URL+"/_mock/fault", "application/json", strings.NewReader(`{"mode":"abort"}`))
	if err != nil {
		t.Fatalf("set abort fault: %v", err)
	}
	_ = resp.Body.Close()

	if _, err := client.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(chatBody)); err == nil {
		t.Fatal("expected transport error on mode=abort, got nil")
	}

	// 2. abort_after_headers: sends 200 OK headers then drops TCP before first byte.
	resp, err = client.Post(srv.URL+"/_mock/fault", "application/json", strings.NewReader(`{"mode":"abort_after_headers"}`))
	if err != nil {
		t.Fatalf("set abort_after_headers fault: %v", err)
	}
	_ = resp.Body.Close()

	chatResp, err := client.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(chatBody))
	if err != nil {
		t.Fatalf("expected 200 headers before abort_after_headers drop, got err=%v", err)
	}
	defer func() { _ = chatResp.Body.Close() }()
	if chatResp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", chatResp.StatusCode)
	}
	buf := make([]byte, 256)
	n, readErr := chatResp.Body.Read(buf)
	if n != 0 || readErr == nil {
		t.Fatalf("expected 0 bytes + read error on abort_after_headers, got n=%d err=%v", n, readErr)
	}
}
