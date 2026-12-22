package openai

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParamsMiddlewareInjectsUsageAndRestoresBody(t *testing.T) {
	var gotParams *InferenceParams
	var gotBody map[string]any

	mw := ParamsMiddleware(true, 64)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ok bool
		gotParams, ok = ParamsFrom(r.Context())
		if !ok {
			t.Fatal("expected params in context")
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Fatalf("unmarshal body: %v", err)
		}
		if r.GetBody == nil {
			t.Fatal("expected GetBody to be set for retry body replay")
		}
		for i := range 2 {
			replay, err := r.GetBody()
			if err != nil {
				t.Fatalf("GetBody[%d]: %v", i, err)
			}
			replayedRaw, err := io.ReadAll(replay)
			_ = replay.Close()
			if err != nil {
				t.Fatalf("read GetBody[%d]: %v", i, err)
			}
			if !bytes.Equal(replayedRaw, raw) {
				t.Fatalf("GetBody[%d] mismatch: got %q, want %q", i, replayedRaw, raw)
			}
		}
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"qwen","stream":true,"max_tokens":128,"messages":[{"role":"user","content":"hello"}]}`))
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if gotParams.Model != "qwen" || !gotParams.Stream || gotParams.MaxCompletionTokens != 128 || gotParams.AffinityKey == 0 {
		t.Fatalf("unexpected params: %+v", gotParams)
	}
	opts, _ := gotBody["stream_options"].(map[string]any)
	if opts == nil || opts["include_usage"] != true {
		t.Fatalf("expected stream_options.include_usage=true, got %v", gotBody["stream_options"])
	}
}

func TestParamsMiddlewareRejectsOversizedBody(t *testing.T) {
	mw := ParamsMiddleware(false, 64)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("oversized request reached next handler")
	}))

	oversized := bytes.Repeat([]byte("a"), int(MaxRequestBodyBytes)+1024)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(oversized))
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", rec.Code)
	}
}
