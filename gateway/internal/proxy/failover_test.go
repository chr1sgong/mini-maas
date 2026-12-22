package proxy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mini-maas/gateway/internal/auth"
	"github.com/mini-maas/gateway/internal/metering"
	"github.com/mini-maas/gateway/internal/middleware"
	"github.com/mini-maas/gateway/internal/openai"
	"github.com/mini-maas/gateway/internal/proxy"
	"github.com/mini-maas/gateway/internal/ratelimit"
	"github.com/mini-maas/gateway/internal/routetable"
)

type testStack struct {
	handler  http.Handler
	table    *routetable.Table
	tracker  *proxy.InflightTracker
	breaker  *proxy.CircuitBreaker
	identity *auth.Identity
}

func newTestStack(t *testing.T, endpoints []string, policy proxy.RetryPolicy, cb *proxy.CircuitBreaker, tpm float64) *testStack {
	t.Helper()
	table := routetable.NewTable()
	table.Replace(map[string][]string{"m1": endpoints})
	tracker := proxy.NewInflightTracker()
	picker, err := proxy.NewPicker("round_robin", tracker, 8)
	if err != nil {
		t.Fatalf("NewPicker: %v", err)
	}
	ft := &proxy.FailoverTransport{
		Base:     proxy.NewTransport(),
		Table:    table,
		Picker:   picker,
		Breaker:  cb,
		Strategy: "round_robin",
		Policy:   policy,
	}
	wrapped := metering.WrapTransport(ft, true)
	h := &proxy.Handler{
		Table: table,
		Proxy: proxy.NewReverseProxy(wrapped),
	}

	id := &auth.Identity{
		Key:    "sk-test",
		Tenant: "tenant-test",
		Models: []string{"m1"},
		Quota:  auth.Quota{QPS: 1000, QPSBurst: 1000, TPM: tpm},
	}
	store := auth.NewStaticKeyStore(map[string]*auth.Identity{id.Key: id})
	reg := ratelimit.NewRegistry(map[string]*auth.Identity{id.Key: id})

	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", h.ChatCompletions)

	chain := middleware.Chain(mux,
		ratelimit.NewMiddleware(reg, 100),
		auth.NewMiddleware(store),
		openai.ParamsMiddleware(true, 64),
	)
	return &testStack{
		handler:  chain,
		table:    table,
		tracker:  tracker,
		breaker:  cb,
		identity: id,
	}
}

func (s *testStack) doChat(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	return s.doChatWithContext(t, context.Background(), body)
}

func (s *testStack) doChatWithContext(t *testing.T, ctx context.Context, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+s.identity.Key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, req)
	return rec
}

func sseOKHandler(reply string, usageTotal int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\""+reply+"\"}}]}\n\n")
		fl.Flush()
		_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":"+
			jsonInt(usageTotal-5)+",\"total_tokens\":"+jsonInt(usageTotal)+"}}\n\n")
		fl.Flush()
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	}
}

func jsonInt(v int) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestFailoverOn503ReplaysBodyAndSettlesTPMOnce(t *testing.T) {
	var badHits atomic.Int32
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"overloaded"}`)
	}))
	defer badSrv.Close()

	var goodBody []byte
	var mu sync.Mutex
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		goodBody = raw
		mu.Unlock()
		sseOKHandler("healthy-ok", 20)(w, r)
	}))
	defer goodSrv.Close()

	badEp := strings.TrimPrefix(badSrv.URL, "http://")
	goodEp := strings.TrimPrefix(goodSrv.URL, "http://")

	// TPM=500, single request estimates ~420 tokens.
	// If attempt 1 (503) wrongly triggered full refund via sync.Once, attempt 2's usage (20) would be ignored;
	// instead, attempt 2 settles 20 tokens (refunding ~400), leaving ~480 -> request 2 with max_tokens=400 succeeds!
	cb := proxy.NewCircuitBreaker(proxy.CircuitBreakerConfig{
		Enabled:             true,
		ConsecutiveFailures: 2,
		OpenTimeout:         10 * time.Second,
		HalfOpenMaxProbes:   1,
		HalfOpenSuccesses:   1,
	})
	stack := newTestStack(t, []string{badEp, goodEp}, proxy.DefaultRetryPolicy(), cb, 500)

	payload := `{"model":"m1","stream":true,"max_tokens":400,"messages":[{"role":"user","content":"hello failover"}]}`
	rec := stack.doChat(t, payload)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "healthy-ok") || !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Fatalf("unexpected SSE body: %s", rec.Body.String())
	}
	if got := rec.Header().Get("X-Maas-Endpoint"); got != goodEp {
		t.Fatalf("X-Maas-Endpoint = %q, want %q", got, goodEp)
	}
	if got := rec.Header().Get("X-Maas-Attempts"); got != "2" {
		t.Fatalf("X-Maas-Attempts = %q, want 2", got)
	}
	if badHits.Load() != 1 {
		t.Fatalf("badHits = %d, want 1", badHits.Load())
	}

	// Verify replayed request body on goodSrv preserved original payload + injected include_usage.
	mu.Lock()
	var parsed map[string]any
	if err := json.Unmarshal(goodBody, &parsed); err != nil {
		mu.Unlock()
		t.Fatalf("replayed body invalid json %q: %v", string(goodBody), err)
	}
	mu.Unlock()
	if parsed["model"] != "m1" {
		t.Fatalf("replayed model = %v, want m1", parsed["model"])
	}

	// Wait for metering sidecar goroutine to settle attempt 2's usage (20 tokens), then send a second large request.
	time.Sleep(50 * time.Millisecond)
	rec2 := stack.doChat(t, payload)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second request after settlement status = %d, want 200 (body=%s)", rec2.Code, rec2.Body.String())
	}
	// Verify inflight counters returned to 0 for both endpoints.
	for ep, n := range stack.tracker.Snapshot() {
		if n != 0 {
			t.Fatalf("inflight leak on %s: %d", ep, n)
		}
	}
}

func TestFailoverOnConnectionRefused(t *testing.T) {
	// Allocate and immediately close a local listener to get a guaranteed refused port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	deadEp := ln.Addr().String()
	_ = ln.Close()

	goodSrv := httptest.NewServer(sseOKHandler("from-good", 10))
	defer goodSrv.Close()
	goodEp := strings.TrimPrefix(goodSrv.URL, "http://")

	cb := proxy.NewCircuitBreaker(proxy.DefaultCircuitBreakerConfig())
	stack := newTestStack(t, []string{deadEp, goodEp}, proxy.DefaultRetryPolicy(), cb, 10000)

	rec := stack.doChat(t, `{"model":"m1","stream":true,"messages":[{"role":"user","content":"dial fail"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Maas-Endpoint") != goodEp || rec.Header().Get("X-Maas-Attempts") != "2" {
		t.Fatalf("unexpected headers: ep=%q attempts=%q", rec.Header().Get("X-Maas-Endpoint"), rec.Header().Get("X-Maas-Attempts"))
	}
}

func TestFailoverOnAbortAfterHeadersBeforeFirstByte(t *testing.T) {
	abortSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer abortSrv.Close()

	goodSrv := httptest.NewServer(sseOKHandler("recovered-stream", 12))
	defer goodSrv.Close()

	abortEp := strings.TrimPrefix(abortSrv.URL, "http://")
	goodEp := strings.TrimPrefix(goodSrv.URL, "http://")

	cb := proxy.NewCircuitBreaker(proxy.DefaultCircuitBreakerConfig())
	stack := newTestStack(t, []string{abortEp, goodEp}, proxy.DefaultRetryPolicy(), cb, 10000)

	rec := stack.doChat(t, `{"model":"m1","stream":true,"messages":[{"role":"user","content":"abort headers"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "recovered-stream") {
		t.Fatalf("missing recovered body: %s", rec.Body.String())
	}
	if rec.Header().Get("X-Maas-Endpoint") != goodEp || rec.Header().Get("X-Maas-Attempts") != "2" {
		t.Fatalf("unexpected headers: ep=%q attempts=%q", rec.Header().Get("X-Maas-Endpoint"), rec.Header().Get("X-Maas-Attempts"))
	}
}

func TestFailoverOnFirstByteTimeoutDoesNotKillLongSSEStream(t *testing.T) {
	// Hung upstream drains request body so HTTP/1.1 server detects client cancel cleanly, then blocks past FirstByteTimeout.
	hungRelease := make(chan struct{})
	hungSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		select {
		case <-hungRelease:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(hungRelease)
		hungSrv.Close()
	}()

	// Healthy upstream sends chunk 1 quickly (15ms), then streams chunk 2 after 200ms (> 120ms FirstByteTimeout!).
	// Verifies FirstByteTimeout is disarmed once byte 1 arrives and NEVER kills an active SSE stream.
	slowStreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		time.Sleep(15 * time.Millisecond)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"chunk1 \"}}]}\n\n")
		fl.Flush()
		time.Sleep(200 * time.Millisecond)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"chunk2\"}}]}\n\n")
		fl.Flush()
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		fl.Flush()
	}))
	defer slowStreamSrv.Close()

	hungEp := strings.TrimPrefix(hungSrv.URL, "http://")
	goodEp := strings.TrimPrefix(slowStreamSrv.URL, "http://")

	policy := proxy.DefaultRetryPolicy()
	policy.FirstByteTimeout = 120 * time.Millisecond
	cb := proxy.NewCircuitBreaker(proxy.DefaultCircuitBreakerConfig())
	stack := newTestStack(t, []string{hungEp, goodEp}, policy, cb, 10000)

	rec := stack.doChat(t, `{"model":"m1","stream":true,"messages":[{"role":"user","content":"timeout test"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "chunk1") || !strings.Contains(body, "chunk2") || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("long SSE stream was truncated after first-byte timeout: %s", body)
	}
	if rec.Header().Get("X-Maas-Endpoint") != goodEp || rec.Header().Get("X-Maas-Attempts") != "2" {
		t.Fatalf("unexpected headers: ep=%q attempts=%q", rec.Header().Get("X-Maas-Endpoint"), rec.Header().Get("X-Maas-Attempts"))
	}
}

func Test4xxNotRetriedAndDoesNotTripCircuitBreaker(t *testing.T) {
	var hits atomic.Int32
	srv400 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"prompt too long","type":"invalid_request_error"}}`)
	}))
	defer srv400.Close()

	goodSrv := httptest.NewServer(sseOKHandler("unused", 10))
	defer goodSrv.Close()

	ep400 := strings.TrimPrefix(srv400.URL, "http://")
	goodEp := strings.TrimPrefix(goodSrv.URL, "http://")

	cb := proxy.NewCircuitBreaker(proxy.CircuitBreakerConfig{
		Enabled:             true,
		ConsecutiveFailures: 1,
		OpenTimeout:         10 * time.Second,
		HalfOpenMaxProbes:   1,
		HalfOpenSuccesses:   1,
	})
	stack := newTestStack(t, []string{ep400, goodEp}, proxy.DefaultRetryPolicy(), cb, 10000)

	rec := stack.doChat(t, `{"model":"m1","stream":false,"messages":[{"role":"user","content":"bad"}]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if rec.Header().Get("X-Maas-Attempts") != "1" {
		t.Fatalf("4xx must not retry, got attempts=%q", rec.Header().Get("X-Maas-Attempts"))
	}
	if cb.State(ep400) != proxy.StateClosed {
		t.Fatalf("4xx must not trip breaker, state=%s", cb.State(ep400))
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}
}

func TestClientCancelDoesNotRetryOrTripBreaker(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer func() {
		close(release)
		slowSrv.Close()
	}()

	var secondHits atomic.Int32
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits.Add(1)
		sseOKHandler("ok", 10)(w, r)
	}))
	defer otherSrv.Close()

	slowEp := strings.TrimPrefix(slowSrv.URL, "http://")
	otherEp := strings.TrimPrefix(otherSrv.URL, "http://")

	cb := proxy.NewCircuitBreaker(proxy.CircuitBreakerConfig{
		Enabled:             true,
		ConsecutiveFailures: 1,
		OpenTimeout:         10 * time.Second,
		HalfOpenMaxProbes:   1,
		HalfOpenSuccesses:   1,
	})
	stack := newTestStack(t, []string{slowEp, otherEp}, proxy.DefaultRetryPolicy(), cb, 10000)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	_ = stack.doChatWithContext(t, ctx, `{"model":"m1","stream":true,"messages":[{"role":"user","content":"cancel me"}]}`)

	if secondHits.Load() != 0 {
		t.Fatalf("client cancel must not trigger failover, secondHits=%d", secondHits.Load())
	}
	if cb.State(slowEp) != proxy.StateClosed {
		t.Fatalf("client cancel must not trip breaker, state=%s", cb.State(slowEp))
	}
}

func TestAllEndpointsCircuitOpenFailFast503AndRefundTPM(t *testing.T) {
	var hits atomic.Int32
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"down"}`)
	}))
	defer badSrv.Close()

	badEp := strings.TrimPrefix(badSrv.URL, "http://")

	now := time.Unix(3000, 0)
	cb := proxy.NewCircuitBreakerWithClock(proxy.CircuitBreakerConfig{
		Enabled:             true,
		ConsecutiveFailures: 2,
		OpenTimeout:         10 * time.Second,
		HalfOpenMaxProbes:   1,
		HalfOpenSuccesses:   1,
	}, func() time.Time { return now })

	// TPM=500, each request estimates ~420 -> only full refund allows 4 back-to-back calls without 429!
	stack := newTestStack(t, []string{badEp}, proxy.DefaultRetryPolicy(), cb, 500)
	payload := `{"model":"m1","stream":false,"max_tokens":400,"messages":[{"role":"user","content":"trip"}]}`

	// First 2 requests hit badSrv (503) and trip breaker Open.
	for i := range 2 {
		rec := stack.doChat(t, payload)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("req %d status = %d, want 503", i, rec.Code)
		}
	}
	if cb.State(badEp) != proxy.StateOpen {
		t.Fatalf("expected Open after 2 failures, got %s", cb.State(badEp))
	}

	// Requests 3 & 4 must fail fast with 503 circuit-open, ZERO upstream hits, and NO 429 (TPM refunded).
	for i := range 2 {
		rec := stack.doChat(t, payload)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("fail-fast req %d status = %d, want 503 (body=%s)", i, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("X-Maas-Route-Reason") != proxy.ReasonCircuitOpen {
			t.Fatalf("fail-fast req %d reason = %q, want %q", i, rec.Header().Get("X-Maas-Route-Reason"), proxy.ReasonCircuitOpen)
		}
	}
	if hits.Load() != 2 {
		t.Fatalf("upstream hits = %d, want 2 (0 during Open)", hits.Load())
	}
}

func TestFailedHalfOpenProbeFailsOverToHealthySibling(t *testing.T) {
	var badHits atomic.Int32
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer badSrv.Close()

	goodSrv := httptest.NewServer(sseOKHandler("sibling-ok", 10))
	defer goodSrv.Close()

	badEp := strings.TrimPrefix(badSrv.URL, "http://")
	goodEp := strings.TrimPrefix(goodSrv.URL, "http://")

	now := time.Unix(4000, 0)
	cb := proxy.NewCircuitBreakerWithClock(proxy.CircuitBreakerConfig{
		Enabled:             true,
		ConsecutiveFailures: 1,
		OpenTimeout:         5 * time.Second,
		HalfOpenMaxProbes:   1,
		HalfOpenSuccesses:   1,
	}, func() time.Time { return now })

	stack := newTestStack(t, []string{badEp, goodEp}, proxy.DefaultRetryPolicy(), cb, 10000)
	payload := `{"model":"m1","stream":true,"messages":[{"role":"user","content":"probe"}]}`

	// Req 1: picks badEp -> 503 (trips Open) -> fails over to goodEp -> 200 OK.
	rec1 := stack.doChat(t, payload)
	if rec1.Code != http.StatusOK || cb.State(badEp) != proxy.StateOpen {
		t.Fatalf("req1 code=%d state=%s", rec1.Code, cb.State(badEp))
	}

	// Req 2 (during Open): bypasses badEp completely -> 1 attempt to goodEp.
	rec2 := stack.doChat(t, payload)
	if rec2.Code != http.StatusOK || rec2.Header().Get("X-Maas-Attempts") != "1" || badHits.Load() != 1 {
		t.Fatalf("req2 should bypass open badEp: code=%d attempts=%q badHits=%d",
			rec2.Code, rec2.Header().Get("X-Maas-Attempts"), badHits.Load())
	}

	// Advance past OpenTimeout: next request probes badEp (HalfOpen -> fails -> re-Opens) and transparently fails over to goodEp!
	now = now.Add(5 * time.Second)
	rec3 := stack.doChat(t, payload)
	if rec3.Code != http.StatusOK {
		t.Fatalf("req3 during failed half-open probe must still return 200, got %d", rec3.Code)
	}
	if rec3.Header().Get("X-Maas-Endpoint") != goodEp || rec3.Header().Get("X-Maas-Attempts") != "2" {
		t.Fatalf("req3 headers ep=%q attempts=%q", rec3.Header().Get("X-Maas-Endpoint"), rec3.Header().Get("X-Maas-Attempts"))
	}
	if badHits.Load() != 2 || cb.State(badEp) != proxy.StateOpen {
		t.Fatalf("expected failed half-open probe to re-open badEp: badHits=%d state=%s", badHits.Load(), cb.State(badEp))
	}
}

func TestMidStreamAbortRecordsBreakerFailureWithoutRetry(t *testing.T) {
	midAbortSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"first\"}}]}\n\n")
		fl.Flush()
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	defer midAbortSrv.Close()

	var otherHits atomic.Int32
	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHits.Add(1)
		sseOKHandler("other", 10)(w, r)
	}))
	defer otherSrv.Close()

	midEp := strings.TrimPrefix(midAbortSrv.URL, "http://")
	otherEp := strings.TrimPrefix(otherSrv.URL, "http://")

	cb := proxy.NewCircuitBreaker(proxy.CircuitBreakerConfig{
		Enabled:             true,
		ConsecutiveFailures: 1,
		OpenTimeout:         10 * time.Second,
		HalfOpenMaxProbes:   1,
		HalfOpenSuccesses:   1,
	})
	stack := newTestStack(t, []string{midEp, otherEp}, proxy.DefaultRetryPolicy(), cb, 10000)

	// Run through a real HTTP server because ReverseProxy panics with http.ErrAbortHandler on mid-stream copy error,
	// which net/http.Server catches cleanly.
	gw := httptest.NewServer(stack.handler)
	defer gw.Close()

	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions",
		bytes.NewReader([]byte(`{"model":"m1","stream":true,"messages":[{"role":"user","content":"mid"}]}`)))
	req.Header.Set("Authorization", "Bearer "+stack.identity.Key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := gw.Client().Do(req)
	if err == nil {
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
	}

	if otherHits.Load() != 0 {
		t.Fatalf("mid-stream abort after first chunk must not retry, otherHits=%d", otherHits.Load())
	}
	if cb.State(midEp) != proxy.StateOpen {
		t.Fatalf("mid-stream abort should record breaker failure and trip Open, state=%s", cb.State(midEp))
	}
	for ep, n := range stack.tracker.Snapshot() {
		if n != 0 {
			t.Fatalf("inflight leak after mid-stream abort on %s: %d", ep, n)
		}
	}
}

func TestNoEndpointsReturns404AndRefundsTPM(t *testing.T) {
	cb := proxy.NewCircuitBreaker(proxy.DefaultCircuitBreakerConfig())
	stack := newTestStack(t, nil, proxy.DefaultRetryPolicy(), cb, 500)
	payload := `{"model":"m1","stream":false,"max_tokens":400,"messages":[{"role":"user","content":"missing"}]}`

	// 3 consecutive 404s each estimating ~420 (> 500 TPM) prove full refund occurs on 404.
	for i := range 3 {
		rec := stack.doChat(t, payload)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("req %d status = %d, want 404 (body=%s)", i, rec.Code, rec.Body.String())
		}
	}
}

func TestRetriesExhaustedPassesThrough503AndRefundsTPM(t *testing.T) {
	s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"s1 down"}`)
	}))
	defer s1.Close()
	s2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"s2 down"}`)
	}))
	defer s2.Close()

	ep1 := strings.TrimPrefix(s1.URL, "http://")
	ep2 := strings.TrimPrefix(s2.URL, "http://")

	cb := proxy.NewCircuitBreaker(proxy.CircuitBreakerConfig{
		Enabled:             true,
		ConsecutiveFailures: 5,
		OpenTimeout:         10 * time.Second,
		HalfOpenMaxProbes:   1,
		HalfOpenSuccesses:   1,
	})
	stack := newTestStack(t, []string{ep1, ep2}, proxy.DefaultRetryPolicy(), cb, 500)
	payload := `{"model":"m1","stream":false,"max_tokens":400,"messages":[{"role":"user","content":"all503"}]}`

	// Two calls estimating ~420 each (TPM=500) prove exhausted 503 refunds TPM cleanly.
	for i := range 2 {
		rec := stack.doChat(t, payload)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("req %d status = %d, want 503 (body=%s)", i, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("X-Maas-Attempts") != "2" {
			t.Fatalf("req %d attempts = %q, want 2", i, rec.Header().Get("X-Maas-Attempts"))
		}
	}
}

func TestPrefixAffinityFailoverReroutesDeterministically(t *testing.T) {
	s1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer s1.Close()
	s2 := httptest.NewServer(sseOKHandler("affinity-fallback-ok", 10))
	defer s2.Close()

	ep1 := strings.TrimPrefix(s1.URL, "http://")
	ep2 := strings.TrimPrefix(s2.URL, "http://")

	table := routetable.NewTable()
	table.Replace(map[string][]string{"m1": {ep1, ep2}})
	tracker := proxy.NewInflightTracker()
	picker, err := proxy.NewPicker("prefix_affinity", tracker, 8)
	if err != nil {
		t.Fatalf("NewPicker: %v", err)
	}
	cb := proxy.NewCircuitBreaker(proxy.CircuitBreakerConfig{
		Enabled:             true,
		ConsecutiveFailures: 1,
		OpenTimeout:         10 * time.Second,
		HalfOpenMaxProbes:   1,
		HalfOpenSuccesses:   1,
	})
	ft := &proxy.FailoverTransport{
		Base:     proxy.NewTransport(),
		Table:    table,
		Picker:   picker,
		Breaker:  cb,
		Strategy: "prefix_affinity",
		Policy:   proxy.DefaultRetryPolicy(),
	}
	h := &proxy.Handler{Table: table, Proxy: proxy.NewReverseProxy(metering.WrapTransport(ft, true))}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", h.ChatCompletions)
	chain := middleware.Chain(mux, openai.ParamsMiddleware(true, 256))

	for i := range 10 {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"m1","stream":true,"messages":[{"role":"system","content":"prefix-`+jsonInt(i)+`"},{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		chain.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("X-Maas-Endpoint") != ep2 {
			t.Fatalf("req %d: status=%d ep=%q want 200 on %s", i, rec.Code, rec.Header().Get("X-Maas-Endpoint"), ep2)
		}
	}
	if cb.State(ep1) != proxy.StateOpen {
		t.Fatalf("expected broken prefix_affinity endpoint %s to trip Open, got %s", ep1, cb.State(ep1))
	}
}
