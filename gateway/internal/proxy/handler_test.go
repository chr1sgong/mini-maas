package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/mini-maas/gateway/internal/auth"
	"github.com/mini-maas/gateway/internal/openai"
	"github.com/mini-maas/gateway/internal/routetable"
)

func TestModelsFilteredByTenant(t *testing.T) {
	table := routetable.NewTable()
	table.Replace(map[string][]string{
		"model-a": {"10.0.0.1:8000"},
		"model-b": {"10.0.0.2:8000"},
		"model-c": {"10.0.0.3:8000"},
	})
	h := &Handler{Table: table}

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req = req.WithContext(auth.WithIdentity(req.Context(), &auth.Identity{
		Key:    "sk-a",
		Tenant: "tenant-a",
		Models: []string{"model-a", "model-c"},
	}))
	rec := httptest.NewRecorder()
	h.Models(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}

	var list openai.ModelList
	if err := json.NewDecoder(rec.Body).Decode(&list); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	got := make([]string, 0, len(list.Data))
	for _, m := range list.Data {
		got = append(got, m.ID)
	}
	want := []string{"model-a", "model-c"}
	if !slices.Equal(got, want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
}

func TestInflightTrackerPruneRemovesStaleEndpoints(t *testing.T) {
	tracker := NewInflightTracker()

	relA := tracker.Acquire("ep-a")
	relB := tracker.Acquire("ep-b")
	relA() // ep-a 归零，ep-b 仍有在途请求

	// 路由表更新为仅保留 ep-c：ep-a 应立即回收，ep-b 因在途暂留
	tracker.Prune(map[string]struct{}{"ep-c": {}})
	snap := tracker.Snapshot()
	if _, exists := snap["ep-a"]; exists {
		t.Fatalf("stale zero endpoint ep-a should be pruned, got %v", snap)
	}
	if snap["ep-b"] != 1 {
		t.Fatalf("busy endpoint ep-b should remain with count 1, got %v", snap)
	}

	// ep-b 请求结束后，下次 Snapshot 应回收 ep-b
	relB()
	snap = tracker.Snapshot()
	if _, exists := snap["ep-b"]; exists {
		t.Fatalf("released stale endpoint ep-b should be pruned on Snapshot, got %v", snap)
	}
}
