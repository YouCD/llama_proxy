package main

import (
	"testing"
	"time"

	"llama_proxy/internal/model"
)

// 验证：带 sort_order=asc 时列表按时间正序；默认倒序。
func TestGetRequestsSortOrder(t *testing.T) {
	srv, _, cleanup := newTestServer(t, "http://127.0.0.1:9999")
	defer cleanup()

	base := time.Now().UTC().Add(-10 * time.Minute)
	for i := 0; i < 3; i++ {
		rec := model.RequestRecord{
			ID:        time.Now().UTC().Format("20060102150405.000000") + string(rune('a'+i)),
			CreatedAt: base.Add(time.Duration(i) * time.Minute),
			Method:    "POST",
			Path:      "/v1/chat/completions",
		}
		if err := srv.store.InsertRequest(rec); err != nil {
			t.Fatalf("insert: %v", err)
		}
		if err := srv.store.FinishRequest(rec.ID, model.RequestRecord{StatusCode: 200, TotalMs: 100}); err != nil {
			t.Fatalf("finish: %v", err)
		}
	}

	// 默认：倒序
	recs, err := srv.store.GetRequests(10, 0, model.RequestFilter{})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if len(recs) != 3 {
		t.Fatalf("want 3, got %d", len(recs))
	}
	if !recs[0].CreatedAt.After(recs[2].CreatedAt) {
		t.Fatalf("default order should be DESC: %v %v %v", recs[0].CreatedAt, recs[1].CreatedAt, recs[2].CreatedAt)
	}

	// sort_order=asc：正序
	recs, err = srv.store.GetRequests(10, 0, model.RequestFilter{SortOrder: "asc"})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !recs[0].CreatedAt.Before(recs[2].CreatedAt) {
		t.Fatalf("asc order expected: %v %v %v", recs[0].CreatedAt, recs[1].CreatedAt, recs[2].CreatedAt)
	}
}
