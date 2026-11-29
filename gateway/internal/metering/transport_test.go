package metering

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mini-maas/gateway/internal/auth"
	"github.com/mini-maas/gateway/internal/openai"
	"github.com/mini-maas/gateway/internal/ratelimit"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTransportRefundsTPMOnUpstreamError(t *testing.T) {
	// TPM=500，单次预估扣 ~404；若失败不退款，紧接着第二次相同请求必定 429
	id := &auth.Identity{
		Key:    "sk-test",
		Tenant: "tenant-test",
		Models: []string{"m1"},
		Quota:  auth.Quota{QPS: 100, QPSBurst: 100, TPM: 500},
	}
	reg := ratelimit.NewRegistry(map[string]*auth.Identity{id.Key: id})

	for _, tc := range []struct {
		name string
		rt   http.RoundTripper
		want int
	}{
		{
			name: "dial error refunds full estimate",
			rt:   roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") }),
			want: http.StatusBadGateway,
		},
		{
			name: "upstream 500 refunds full estimate",
			rt: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"boom"}`)),
				}, nil
			}),
			want: http.StatusInternalServerError,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := WrapTransport(tc.rt, true)
			mw := ratelimit.NewMiddleware(reg, 100)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				upReq, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://upstream/v1/chat/completions", nil)
				resp, err := wrapped.RoundTrip(upReq)
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				defer resp.Body.Close()
				_, _ = io.ReadAll(resp.Body)
				w.WriteHeader(resp.StatusCode)
			}))

			// 连续打 3 次每次预估 ~404（总计 >1200 远超 TPM=500）：只有每次全额退款才能全部不被 429
			for i := range 3 {
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m1"}`))
				ctx := openai.WithParams(auth.WithIdentity(req.Context(), id), &openai.InferenceParams{
					Model:               "m1",
					Stream:              true,
					MaxCompletionTokens: 400,
				})
				rec := httptest.NewRecorder()
				mw.ServeHTTP(rec, req.WithContext(ctx))
				if rec.Code != tc.want {
					t.Fatalf("attempt %d: status = %d, want %d", i, rec.Code, tc.want)
				}
			}
		})
	}
}

func TestTransportSettlesUsageOnSSE(t *testing.T) {
	sseBody := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n" +
		"data: [DONE]\n\n"
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sseBody)),
		}, nil
	})

	// TPM=500，请求 1 预估扣 ~404，实际 15，退 ~389 → 余额 ~485
	id := &auth.Identity{
		Key:    "sk-sse",
		Tenant: "tenant-sse",
		Models: []string{"m1"},
		Quota:  auth.Quota{QPS: 100, QPSBurst: 100, TPM: 500},
	}
	reg := ratelimit.NewRegistry(map[string]*auth.Identity{id.Key: id})
	wrapped := WrapTransport(rt, true)
	mw := ratelimit.NewMiddleware(reg, 100)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upReq, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://upstream/v1/chat/completions", nil)
		resp, err := wrapped.RoundTrip(upReq)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		_, _ = io.ReadAll(resp.Body)
		w.WriteHeader(resp.StatusCode)
	}))

	send := func() int {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m1"}`))
		ctx := openai.WithParams(auth.WithIdentity(req.Context(), id), &openai.InferenceParams{
			Model:               "m1",
			Stream:              true,
			MaxCompletionTokens: 400,
		})
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req.WithContext(ctx))
		return rec.Code
	}

	if code := send(); code != http.StatusOK {
		t.Fatalf("req1 status = %d, want 200", code)
	}
	// 等待旁路 goroutine 完成结算
	time.Sleep(50 * time.Millisecond)
	if code := send(); code != http.StatusOK {
		t.Fatalf("req2 after settlement refund status = %d, want 200", code)
	}
}
