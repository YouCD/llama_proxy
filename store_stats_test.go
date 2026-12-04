package main

import (
	"net/http"
	"testing"
	"time"

	"llama_proxy/internal/model"
	"llama_proxy/internal/store"
)

func TestGetStatsAggregatesRollingAndLifetime(t *testing.T) {
	svc, _, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	now := time.Now().UTC()
	records := []model.RequestRecord{
		{
			ID:               "recent-ok",
			CreatedAt:        now.Add(-10 * time.Minute),
			Method:           http.MethodPost,
			Path:             "/completion",
			StatusCode:       http.StatusOK,
			RequestBytes:     100,
			ResponseBytes:    200,
			PromptTokens:     10,
			CompletionTokens: 20,
			TotalTokens:      30,
			PromptMs:         100,
			CompletionMs:     200,
			TotalMs:          400,
			FirstByteMs:      150,
			IsStreaming:      false,
		},
		{
			ID:               "recent-error",
			CreatedAt:        now.Add(-7 * time.Minute),
			Method:           http.MethodPost,
			Path:             "/completion",
			StatusCode:       http.StatusInternalServerError,
			RequestBytes:     25,
			ResponseBytes:    12,
			PromptTokens:     2,
			CompletionTokens: 0,
			TotalTokens:      2,
			ErrorText:        "backend exploded",
			IsStreaming:      false,
		},
		{
			ID:               "recent-live",
			CreatedAt:        now.Add(-5 * time.Minute),
			Method:           http.MethodPost,
			Path:             "/v1/chat/completions",
			StatusCode:       0,
			RequestBytes:     50,
			ResponseBytes:    0,
			PromptTokens:     0,
			CompletionTokens: 0,
			TotalTokens:      0,
			TotalMs:          0,
			FirstByteMs:      0,
			IsStreaming:      true,
		},
		{
			ID:               "old-ok",
			CreatedAt:        now.Add(-26 * time.Hour),
			Method:           http.MethodPost,
			Path:             "/completion",
			StatusCode:       http.StatusOK,
			RequestBytes:     70,
			ResponseBytes:    80,
			PromptTokens:     7,
			CompletionTokens: 8,
			TotalTokens:      15,
			PromptMs:         70,
			CompletionMs:     80,
			TotalMs:          170,
			FirstByteMs:      90,
			IsStreaming:      false,
		},
	}
	for _, rec := range records {
		if err := seedRequest(t, svc, rec); err != nil {
			t.Fatalf("seed request %s: %v", rec.ID, err)
		}
	}

	stats, err := svc.store.GetStats(model.RequestFilter{TimeFrom: now.Add(-24 * time.Hour), TimeTo: time.Now().UTC()})
	if err != nil {
		t.Fatalf("get stats: %v", err)
	}
	if mustInt(t, stats, "total_requests") != 3 {
		t.Fatalf("rolling total_requests=%v", stats["total_requests"])
	}
	if mustInt(t, stats, "lifetime_total_requests") != 4 {
		t.Fatalf("lifetime_total_requests=%v", stats["lifetime_total_requests"])
	}
	if mustInt(t, stats, "total_tokens") != 32 {
		t.Fatalf("rolling total_tokens=%v", stats["total_tokens"])
	}
	if mustInt(t, stats, "lifetime_total_tokens") != 47 {
		t.Fatalf("lifetime_total_tokens=%v", stats["lifetime_total_tokens"])
	}
	if mustFloat(t, stats, "prompt_tokens_per_second") <= 0 {
		t.Fatalf("prompt_tokens_per_second=%v", stats["prompt_tokens_per_second"])
	}
	if mustFloat(t, stats, "decode_tokens_per_second") <= 0 {
		t.Fatalf("decode_tokens_per_second=%v", stats["decode_tokens_per_second"])
	}
	if mustInt(t, stats, "errors_count") != 1 {
		t.Fatalf("errors_count=%v", stats["errors_count"])
	}
	if mustInt(t, stats, "streaming_requests") != 1 {
		t.Fatalf("streaming_requests=%v", stats["streaming_requests"])
	}
}

func TestGetStatsTokenBreakdown(t *testing.T) {
	svc, _, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	now := time.Now().UTC()
	records := []model.RequestRecord{
		{
			ID:                 "qwen-1",
			CreatedAt:          now.Add(-10 * time.Minute),
			Method:             http.MethodPost,
			Path:               "/v1/chat/completions",
			Model:              "qwen",
			StatusCode:         http.StatusOK,
			RequestBytes:       100,
			ResponseBytes:      200,
			PromptTokens:       100,
			CachedPromptTokens: 60,
			CompletionTokens:   40,
			TotalTokens:        140,
			IsStreaming:        false,
		},
		{
			ID:                 "deepseek-1",
			CreatedAt:          now.Add(-20 * time.Minute),
			Method:             http.MethodPost,
			Path:               "/v1/chat/completions",
			Model:              "deepseek",
			StatusCode:         http.StatusOK,
			RequestBytes:       100,
			ResponseBytes:      200,
			PromptTokens:       50,
			CachedPromptTokens: 10,
			CompletionTokens:   10,
			TotalTokens:        60,
			IsStreaming:        false,
		},
	}
	for _, rec := range records {
		if err := seedRequest(t, svc, rec); err != nil {
			t.Fatalf("seed request %s: %v", rec.ID, err)
		}
	}

	stats, err := svc.store.GetStats(model.RequestFilter{TimeFrom: now.Add(-24 * time.Hour), TimeTo: time.Now().UTC()})
	if err != nil {
		t.Fatalf("get stats: %v", err)
	}
	if mustInt(t, stats, "total_prompt_tokens") != 150 {
		t.Fatalf("total_prompt_tokens=%v", stats["total_prompt_tokens"])
	}
	if mustInt(t, stats, "total_cached_tokens") != 70 {
		t.Fatalf("total_cached_tokens=%v", stats["total_cached_tokens"])
	}
	if mustInt(t, stats, "total_input_tokens") != 80 {
		t.Fatalf("total_input_tokens=%v", stats["total_input_tokens"])
	}
	if got := mustFloat(t, stats, "cache_hit_pct"); got < 46 || got > 47 {
		t.Fatalf("cache_hit_pct=%v", got)
	}
	if mustInt(t, stats, "lifetime_cached_tokens") != 70 {
		t.Fatalf("lifetime_cached_tokens=%v", stats["lifetime_cached_tokens"])
	}

	byModel, ok := stats["token_by_model"].([]map[string]any)
	if !ok || len(byModel) != 2 {
		t.Fatalf("token_by_model=%v", stats["token_by_model"])
	}
	if mustString(t, byModel[0], "model") != "qwen" {
		t.Fatalf("first model=%v (expected qwen, largest by tokens)", byModel[0]["model"])
	}
	if mustInt(t, byModel[0], "input_tokens") != 40 || mustInt(t, byModel[0], "cached_tokens") != 60 {
		t.Fatalf("qwen breakdown=%v", byModel[0])
	}
	if got := mustFloat(t, byModel[0], "cache_hit_pct"); got < 60 || got > 60.01 {
		t.Fatalf("qwen cache_hit_pct=%v", got)
	}
}

func TestGetStatsIgnoresLiveRequestsInErrors(t *testing.T) {
	svc, _, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	now := time.Now().UTC()
	for _, rec := range []model.RequestRecord{
		{
			ID:          "live",
			CreatedAt:   now.Add(-2 * time.Minute),
			Method:      http.MethodPost,
			Path:        "/v1/chat/completions",
			StatusCode:  0,
			IsStreaming: true,
		},
		{
			ID:          "ok",
			CreatedAt:   now.Add(-1 * time.Minute),
			Method:      http.MethodPost,
			Path:        "/v1/chat/completions",
			StatusCode:  http.StatusOK,
			TotalTokens: 10,
		},
	} {
		if err := seedRequest(t, svc, rec); err != nil {
			t.Fatalf("seed request %s: %v", rec.ID, err)
		}
	}

	stats, err := svc.store.GetStats(model.RequestFilter{TimeFrom: now.Add(-24 * time.Hour), TimeTo: time.Now().UTC()})
	if err != nil {
		t.Fatalf("get stats: %v", err)
	}
	if mustInt(t, stats, "errors_count") != 0 {
		t.Fatalf("errors_count=%v", stats["errors_count"])
	}
}

func TestGetStatsRespectsFilters(t *testing.T) {
	svc, _, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	now := time.Now().UTC()
	for _, rec := range []model.RequestRecord{
		{
			ID:               "stream-with-tokens",
			CreatedAt:        now,
			Method:           http.MethodPost,
			Path:             "/v1/chat/completions",
			Model:            "m1",
			IsStreaming:      true,
			StatusCode:       http.StatusOK,
			PromptTokens:     20,
			CompletionTokens: 40,
			TotalTokens:      60,
		},
		{
			ID:          "plain-no-tokens",
			CreatedAt:   now,
			Method:      http.MethodPost,
			Path:        "/completion",
			Model:       "m2",
			IsStreaming: false,
			StatusCode:  http.StatusOK,
			TotalTokens: 0,
		},
	} {
		if err := seedRequest(t, svc, rec); err != nil {
			t.Fatalf("seed request %s: %v", rec.ID, err)
		}
	}

	streamTrue := true
	statsFilter := model.RequestFilter{Streaming: &streamTrue, WithTokens: true, Path: "/v1/chat/completions", TimeFrom: now.Add(-24 * time.Hour), TimeTo: time.Now().UTC()}
	stats, err := svc.store.GetStats(statsFilter)
	if err != nil {
		t.Fatalf("get stats: %v", err)
	}
	if mustInt(t, stats, "total_requests") != 1 {
		t.Fatalf("filtered total_requests=%v", stats["total_requests"])
	}
	if mustInt(t, stats, "matching_total_requests") != 1 {
		t.Fatalf("matching_total_requests=%v", stats["matching_total_requests"])
	}
	if mustInt(t, stats, "total_tokens") != 60 {
		t.Fatalf("filtered total_tokens=%v", stats["total_tokens"])
	}
	if mustInt(t, stats, "matching_total_tokens") != 60 {
		t.Fatalf("matching_total_tokens=%v", stats["matching_total_tokens"])
	}
	if mustInt(t, stats, "streaming_requests") != 1 {
		t.Fatalf("filtered streaming_requests=%v", stats["streaming_requests"])
	}
}

func TestCleanupDisabledWhenRetentionNonPositive(t *testing.T) {
	svc, database, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	// retentionDays 在 store 构造时确定，按生产路径以 retention=0 重建 store。
	svc.cfg.RetentionDays = 0
	svc.store = store.New(database, svc.cfg.DataDir, svc.cfg.RetentionDays)
	if err := seedRequest(t, svc, model.RequestRecord{
		ID:         "old-record",
		CreatedAt:  time.Now().UTC().AddDate(0, 0, -30),
		Method:     http.MethodPost,
		Path:       "/completion",
		StatusCode: http.StatusOK,
	}); err != nil {
		t.Fatalf("seed request: %v", err)
	}

	svc.store.Cleanup()

	if _, err := svc.store.GetRequestByID("old-record"); err != nil {
		t.Fatalf("expected old record to remain, got %v", err)
	}
}

func TestCleanupKeepsDBRecordsByDefault(t *testing.T) {
	svc, database, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	// 默认 cleanup_db_records=false：超过保留期的库记录永久保留，raw/ 目录才清理。
	svc.cfg.RetentionDays = 14
	svc.store = store.New(database, svc.cfg.DataDir, svc.cfg.RetentionDays)
	if err := seedRequest(t, svc, model.RequestRecord{
		ID:         "old-record",
		CreatedAt:  time.Now().UTC().AddDate(0, 0, -30),
		Method:     http.MethodPost,
		Path:       "/completion",
		StatusCode: http.StatusOK,
	}); err != nil {
		t.Fatalf("seed request: %v", err)
	}

	svc.store.Cleanup()

	if _, err := svc.store.GetRequestByID("old-record"); err != nil {
		t.Fatalf("expected old record to remain when cleanup_db_records is off, got %v", err)
	}

	// 打开 cleanup_db_records 后，超过保留期的记录应被删除。
	svc.store.SetCleanupDBRecords(true)
	svc.store.Cleanup()

	if _, err := svc.store.GetRequestByID("old-record"); err == nil {
		t.Fatalf("expected old record to be deleted when cleanup_db_records is on")
	}
}

func TestGetStatsStatusClassFilter(t *testing.T) {
	svc, _, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	now := time.Now().UTC()
	for _, rec := range []model.RequestRecord{
		{ID: "sc-ok", CreatedAt: now.Add(-30 * time.Minute), Method: http.MethodPost, Path: "/v1/chat/completions", StatusCode: http.StatusOK, PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20},
		{ID: "sc-404", CreatedAt: now.Add(-20 * time.Minute), Method: http.MethodPost, Path: "/v1/chat/completions", StatusCode: http.StatusNotFound, ErrorText: "not found"},
		{ID: "sc-500", CreatedAt: now.Add(-10 * time.Minute), Method: http.MethodPost, Path: "/v1/chat/completions", StatusCode: http.StatusInternalServerError, ErrorText: "boom"},
	} {
		if err := seedRequest(t, svc, rec); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	stats, err := svc.store.GetStats(model.RequestFilter{StatusClass: "5xx", TimeFrom: now.Add(-time.Hour), TimeTo: time.Now().UTC()})
	if err != nil {
		t.Fatalf("get stats: %v", err)
	}
	if mustInt(t, stats, "total_requests") != 1 {
		t.Fatalf("5xx total_requests=%v", stats["total_requests"])
	}
	if mustInt(t, stats, "errors_count") != 1 {
		t.Fatalf("5xx errors_count=%v", stats["errors_count"])
	}
}
