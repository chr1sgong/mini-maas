package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	faultModeNone              = "none"
	faultModeError             = "error"
	faultModeAbort             = "abort"
	faultModeAbortAfterHeaders = "abort_after_headers"
	faultModeDelay             = "delay"
)

type faultConfig struct {
	Mode         string  `json:"mode"`
	StatusCode   int     `json:"status_code"`
	DelayMs      int     `json:"delay_ms"`
	Rate         float64 `json:"rate"`
	AffectHealth bool    `json:"affect_health"`
}

type faultUpdateRequest struct {
	Mode         string   `json:"mode"`
	StatusCode   int      `json:"status_code"`
	DelayMs      int      `json:"delay_ms"`
	Rate         *float64 `json:"rate"`
	AffectHealth bool     `json:"affect_health"`
}

type faultStatusResponse struct {
	faultConfig
	RequestsReceivedTotal int64 `json:"requests_received_total"`
	InjectedTotal         int64 `json:"injected_total"`
}

type config struct {
	listen          string
	servedModelName string
	maxNumSeqs      int
	ttft            time.Duration
	tpot            time.Duration
	drainDelay      time.Duration
	shutdownTimeout time.Duration
}

type chatRequest struct {
	Model               string          `json:"model"`
	Messages            []chatMessage   `json:"messages"`
	Stream              bool            `json:"stream"`
	MaxTokens           int             `json:"max_tokens"`
	MaxCompletionTokens int             `json:"max_completion_tokens"`
	IgnoreEOS           bool            `json:"ignore_eos"`
	Stop                json.RawMessage `json:"stop"`
	StreamOptions       *streamOptions  `json:"stream_options"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type server struct {
	cfg              config
	slots            chan struct{}
	draining         atomic.Bool
	running          atomic.Int64
	waiting          atomic.Int64
	success          atomic.Int64
	prompt           atomic.Int64
	gen              atomic.Int64
	reqSeq           atomic.Uint64
	requestsReceived atomic.Int64
	faultsInjected   atomic.Int64

	faultMu sync.RWMutex
	fault   faultConfig
}

func newServer(cfg config) *server {
	if cfg.maxNumSeqs <= 0 {
		cfg.maxNumSeqs = 64
	}
	return &server{
		cfg:   cfg,
		slots: make(chan struct{}, cfg.maxNumSeqs),
		fault: faultConfig{Mode: faultModeNone},
	}
}

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)
	mux.HandleFunc("GET /_mock/fault", s.handleGetFault)
	mux.HandleFunc("POST /_mock/fault", s.handleSetFault)
	mux.HandleFunc("DELETE /_mock/fault", s.handleResetFault)
	return mux
}

func (s *server) getFault() faultConfig {
	s.faultMu.RLock()
	f := s.fault
	s.faultMu.RUnlock()
	return f
}

func (s *server) setFault(f faultConfig) {
	s.faultMu.Lock()
	s.fault = f
	s.faultMu.Unlock()
}

func (s *server) writeFaultStatus(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(faultStatusResponse{
		faultConfig:           s.getFault(),
		RequestsReceivedTotal: s.requestsReceived.Load(),
		InjectedTotal:         s.faultsInjected.Load(),
	})
}

func (s *server) handleGetFault(w http.ResponseWriter, _ *http.Request) {
	s.writeFaultStatus(w)
}

func (s *server) handleResetFault(w http.ResponseWriter, _ *http.Request) {
	s.setFault(faultConfig{Mode: faultModeNone})
	log.Printf("fake-vllm fault cleared")
	s.writeFaultStatus(w)
}

func (s *server) handleSetFault(w http.ResponseWriter, r *http.Request) {
	var req faultUpdateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"invalid fault json"}`, http.StatusBadRequest)
		return
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = faultModeNone
	}
	switch mode {
	case faultModeNone, faultModeError, faultModeAbort, faultModeAbortAfterHeaders, faultModeDelay:
	default:
		http.Error(w, fmt.Sprintf(`{"error":"unsupported fault mode %q"}`, mode), http.StatusBadRequest)
		return
	}
	if req.DelayMs < 0 {
		http.Error(w, `{"error":"delay_ms must be >= 0"}`, http.StatusBadRequest)
		return
	}
	statusCode := req.StatusCode
	if mode == faultModeError {
		if statusCode == 0 {
			statusCode = http.StatusServiceUnavailable
		}
		if statusCode < 400 || statusCode > 599 {
			http.Error(w, `{"error":"status_code must be between 400 and 599"}`, http.StatusBadRequest)
			return
		}
	}
	rate := 1.0
	if mode == faultModeNone {
		rate = 0
	}
	if req.Rate != nil {
		if *req.Rate < 0 || *req.Rate > 1 {
			http.Error(w, `{"error":"rate must be between 0 and 1"}`, http.StatusBadRequest)
			return
		}
		rate = *req.Rate
	}

	next := faultConfig{
		Mode:         mode,
		StatusCode:   statusCode,
		DelayMs:      req.DelayMs,
		Rate:         rate,
		AffectHealth: req.AffectHealth,
	}
	s.setFault(next)
	log.Printf("fake-vllm fault updated mode=%s status=%d delay_ms=%d rate=%.2f affect_health=%v",
		next.Mode, next.StatusCode, next.DelayMs, next.Rate, next.AffectHealth)
	s.writeFaultStatus(w)
}

func (s *server) shouldTriggerFault(f faultConfig) bool {
	if f.Mode == faultModeNone || f.Rate <= 0 {
		return false
	}
	if f.Rate >= 1.0 {
		return true
	}
	return rand.Float64() < f.Rate
}

func abortConnection(w http.ResponseWriter) {
	if hj, ok := w.(http.Hijacker); ok {
		if conn, _, err := hj.Hijack(); err == nil {
			_ = conn.Close()
			return
		}
	}
	// 非真实网络 ResponseWriter（如 httptest.ResponseRecorder）降级为 500
	http.Error(w, `{"error":"hijack unsupported"}`, http.StatusInternalServerError)
}

func (s *server) startDraining() {
	s.draining.Store(true)
}

func (s *server) isDraining() bool {
	return s.draining.Load()
}

func (s *server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	if s.isDraining() {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("draining\n"))
		return
	}
	if f := s.getFault(); f.Mode != faultModeNone && f.AffectHealth {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("fault-injected\n"))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func (s *server) handleModels(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data": []map[string]any{
			{
				"id":       s.cfg.servedModelName,
				"object":   "model",
				"created":  time.Now().Unix(),
				"owned_by": "mock",
			},
		},
	})
}

func (s *server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	running := s.running.Load()
	waiting := s.waiting.Load()
	kvPerc := float64(running) / float64(s.cfg.maxNumSeqs)
	if kvPerc > 1.0 {
		kvPerc = 1.0
	}
	m := s.cfg.servedModelName
	fmt.Fprintf(w, "# TYPE vllm:num_requests_running gauge\n")
	fmt.Fprintf(w, "vllm:num_requests_running{model_name=%q} %d\n", m, running)
	fmt.Fprintf(w, "# TYPE vllm:num_requests_waiting gauge\n")
	fmt.Fprintf(w, "vllm:num_requests_waiting{model_name=%q} %d\n", m, waiting)
	fmt.Fprintf(w, "# TYPE vllm:kv_cache_usage_perc gauge\n")
	fmt.Fprintf(w, "vllm:kv_cache_usage_perc{model_name=%q} %.4f\n", m, kvPerc)
	fmt.Fprintf(w, "# TYPE vllm:request_success_total counter\n")
	fmt.Fprintf(w, "vllm:request_success_total{finished_reason=\"stop\",model_name=%q} %d\n", m, s.success.Load())
	fmt.Fprintf(w, "# TYPE vllm:prompt_tokens_total counter\n")
	fmt.Fprintf(w, "vllm:prompt_tokens_total{model_name=%q} %d\n", m, s.prompt.Load())
	fmt.Fprintf(w, "# TYPE vllm:generation_tokens_total counter\n")
	fmt.Fprintf(w, "vllm:generation_tokens_total{model_name=%q} %d\n", m, s.gen.Load())
}

func (s *server) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	s.requestsReceived.Add(1)

	if f := s.getFault(); s.shouldTriggerFault(f) {
		if f.DelayMs > 0 {
			if !sleepCtx(r.Context(), time.Duration(f.DelayMs)*time.Millisecond) {
				s.faultsInjected.Add(1)
				return
			}
		}
		switch f.Mode {
		case faultModeDelay:
			s.faultsInjected.Add(1)
		case faultModeError:
			s.faultsInjected.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(f.StatusCode)
			_, _ = fmt.Fprintf(w, `{"error":{"message":"injected fault (status %d)","type":"server_error","code":"injected_fault"}}`, f.StatusCode)
			return
		case faultModeAbort:
			s.faultsInjected.Add(1)
			abortConnection(w)
			return
		case faultModeAbortAfterHeaders:
			s.faultsInjected.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			abortConnection(w)
			return
		}
	}

	var req chatRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":{"message":"invalid json","type":"invalid_request_error"}}`, http.StatusBadRequest)
		return
	}

	// 进入等待队列直到拿到执行槽位，用于真实模拟并发排队与 Prometheus waiting 指标
	s.waiting.Add(1)
	select {
	case s.slots <- struct{}{}:
		s.waiting.Add(-1)
	case <-r.Context().Done():
		s.waiting.Add(-1)
		return
	}
	s.running.Add(1)
	defer func() {
		s.running.Add(-1)
		<-s.slots
	}()

	modelName := req.Model
	if modelName == "" {
		modelName = s.cfg.servedModelName
	}

	promptTokens := estimatePromptTokens(req.Messages)
	genTokens := decideGenTokens(req)
	id := fmt.Sprintf("chatcmpl-mock-%d", s.reqSeq.Add(1))
	created := time.Now().Unix()

	if !sleepCtx(r.Context(), s.cfg.ttft) {
		return
	}

	if req.Stream {
		s.writeStream(w, r, id, created, modelName, promptTokens, genTokens, req.StreamOptions != nil && req.StreamOptions.IncludeUsage)
		return
	}

	// 非流式模式：等待生成耗时后一次性返回
	if genTokens > 1 {
		if !sleepCtx(r.Context(), time.Duration(genTokens-1)*s.cfg.tpot) {
			return
		}
	}

	u := usage{
		PromptTokens:     promptTokens,
		CompletionTokens: genTokens,
		TotalTokens:      promptTokens + genTokens,
	}
	s.recordDone(u)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      id,
		"object":  "chat.completion",
		"created": created,
		"model":   modelName,
		"choices": []map[string]any{
			{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": buildMockText(genTokens),
				},
				"finish_reason": "stop",
			},
		},
		"usage": u,
	})
}

func (s *server) writeStream(w http.ResponseWriter, r *http.Request, id string, created int64, modelName string, promptTokens, genTokens int, includeUsage bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	generated := 0
	for i := range genTokens {
		if i > 0 && !sleepCtx(r.Context(), s.cfg.tpot) {
			return
		}
		delta := map[string]any{"content": mockToken(i)}
		if i == 0 {
			delta["role"] = "assistant"
		}
		var finishReason any
		if i == genTokens-1 {
			finishReason = "stop"
		}
		chunk := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   modelName,
			"choices": []map[string]any{
				{
					"index":         0,
					"delta":         delta,
					"finish_reason": finishReason,
				},
			},
		}
		b, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
		generated++
	}

	u := usage{
		PromptTokens:     promptTokens,
		CompletionTokens: generated,
		TotalTokens:      promptTokens + generated,
	}
	if includeUsage {
		usageChunk := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   modelName,
			"choices": []any{},
			"usage":   u,
		}
		b, _ := json.Marshal(usageChunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
	s.recordDone(u)
}

func (s *server) recordDone(u usage) {
	s.success.Add(1)
	s.prompt.Add(int64(u.PromptTokens))
	s.gen.Add(int64(u.CompletionTokens))
}

func estimatePromptTokens(msgs []chatMessage) int {
	bytesLen := 0
	for _, m := range msgs {
		bytesLen += len(m.Role)
		if s, ok := m.Content.(string); ok {
			bytesLen += len(s)
		}
	}
	return max(1, bytesLen/4+4)
}

func hasStop(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null" && s != "[]" && s != `""`
}

func decideGenTokens(req chatRequest) int {
	limit := req.MaxCompletionTokens
	if limit <= 0 {
		limit = req.MaxTokens
	}
	switch {
	case req.IgnoreEOS && limit > 0:
		return min(limit, 2048)
	case hasStop(req.Stop):
		if limit > 0 {
			return min(limit, 4)
		}
		return 4
	case limit > 0:
		// 上限收口到 256 token，既能让并发长请求（如 max_tokens=800）产生足够驻留时间，又不拖慢 CI
		return min(limit, 256)
	default:
		return 8
	}
}

func mockToken(i int) string {
	words := []string{"mock ", "token ", "stream ", "ok ", "maas ", "vllm ", "cache ", "reply "}
	return words[i%len(words)]
}

func buildMockText(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(mockToken(i))
	}
	return strings.TrimSpace(b.String())
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func gracefulShutdown(srv *http.Server, s *server, drainDelay, shutdownTimeout time.Duration) error {
	s.startDraining()
	log.Printf("fake-vllm entering drain state drain_delay=%s shutdown_timeout=%s running=%d waiting=%d",
		drainDelay, shutdownTimeout, s.running.Load(), s.waiting.Load())
	if drainDelay > 0 {
		time.Sleep(drainDelay)
	}
	if shutdownTimeout <= 0 {
		shutdownTimeout = 5 * time.Second
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

func main() {
	var (
		listen          = flag.String("listen", ":8000", "HTTP listen address")
		modelName       = flag.String("served-model-name", "mock-model", "served model name exposed in metrics and responses")
		maxNumSeqs      = flag.Int("max-num-seqs", 64, "max concurrent running requests before queueing")
		ttftMs          = flag.Int("ttft-ms", 15, "simulated TTFT in milliseconds")
		tpotMs          = flag.Int("tpot-ms", 2, "simulated TPOT in milliseconds")
		drainDelay      = flag.Duration("drain-delay", time.Second, "duration to keep serving after SIGTERM while /health returns 503")
		shutdownTimeout = flag.Duration("shutdown-timeout", 20*time.Second, "max duration to wait for in-flight requests during graceful shutdown")
	)
	flag.Parse()

	s := newServer(config{
		listen:          *listen,
		servedModelName: *modelName,
		maxNumSeqs:      *maxNumSeqs,
		ttft:            time.Duration(*ttftMs) * time.Millisecond,
		tpot:            time.Duration(*tpotMs) * time.Millisecond,
		drainDelay:      *drainDelay,
		shutdownTimeout: *shutdownTimeout,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Addr:              *listen,
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		if err := gracefulShutdown(srv, s, s.cfg.drainDelay, s.cfg.shutdownTimeout); err != nil {
			log.Printf("fake-vllm graceful shutdown error: %v", err)
		}
	}()

	log.Printf("fake-vllm listening on %s model=%s max_num_seqs=%d ttft=%dms tpot=%dms drain_delay=%s shutdown_timeout=%s",
		*listen, *modelName, *maxNumSeqs, *ttftMs, *tpotMs, *drainDelay, *shutdownTimeout)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("fake-vllm failed: %v", err)
	}
	if ctx.Err() != nil {
		<-shutdownDone
	}
}
