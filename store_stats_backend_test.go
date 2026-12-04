package main

import (
	"net/http"
	"testing"
	"time"

	"llama_proxy/internal/model"
)

func TestGetModelsReturnsDistinctSortedValues(t *testing.T) {
	svc, _, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	now := time.Now().UTC()
	for _, rec := range []model.RequestRecord{
		{
			ID:         "m1",
			CreatedAt:  now,
			Method:     http.MethodPost,
			Path:       "/v1/chat/completions",
			Model:      "qwen-3",
			StatusCode: http.StatusOK,
		},
		{
			ID:         "m2",
			CreatedAt:  now.Add(-time.Minute),
			Method:     http.MethodPost,
			Path:       "/v1/chat/completions",
			Model:      "Gemma-4",
			StatusCode: http.StatusOK,
		},
		{
			ID:         "m3",
			CreatedAt:  now.Add(-2 * time.Minute),
			Method:     http.MethodPost,
			Path:       "/v1/chat/completions",
			Model:      "qwen-3",
			StatusCode: http.StatusOK,
		},
		{
			ID:         "m4",
			CreatedAt:  now.Add(-3 * time.Minute),
			Method:     http.MethodPost,
			Path:       "/v1/chat/completions",
			Model:      "",
			StatusCode: http.StatusOK,
		},
	} {
		if err := seedRequest(t, svc, rec); err != nil {
			t.Fatalf("seed request %s: %v", rec.ID, err)
		}
	}

	items, err := svc.store.GetModels()
	if err != nil {
		t.Fatalf("get models: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 models, got %d (%v)", len(items), items)
	}
	if items[0] != "Gemma-4" || items[1] != "qwen-3" {
		t.Fatalf("unexpected models: %v", items)
	}
}

func TestGetBackendsDistinct(t *testing.T) {
	svc, _, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	now := time.Now().UTC()
	for _, rec := range []model.RequestRecord{
		{ID: "b1-a", CreatedAt: now, Method: http.MethodPost, Path: "/v1/chat/completions", BackendURL: "http://gpu-1:8080", StatusCode: http.StatusOK},
		{ID: "b1-b", CreatedAt: now, Method: http.MethodPost, Path: "/v1/chat/completions", BackendURL: "http://gpu-1:8080", StatusCode: http.StatusOK},
		{ID: "b2", CreatedAt: now, Method: http.MethodPost, Path: "/v1/chat/completions", BackendURL: "http://gpu-2:8080", StatusCode: http.StatusOK},
		{ID: "empty", CreatedAt: now, Method: http.MethodPost, Path: "/v1/chat/completions", BackendURL: "", StatusCode: http.StatusOK},
	} {
		if err := seedRequest(t, svc, rec); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	backends, err := svc.store.GetBackends()
	if err != nil {
		t.Fatalf("getBackends: %v", err)
	}
	if len(backends) != 2 {
		t.Fatalf("expected 2 distinct backends, got %v", backends)
	}
	for _, b := range backends {
		if b == "" {
			t.Fatal("empty backend_url should be excluded")
		}
	}
}

func TestGetStatsByBackend(t *testing.T) {
	svc, _, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	now := time.Now().UTC()
	for _, rec := range []model.RequestRecord{
		{
			ID: "s1", CreatedAt: now, Method: http.MethodPost, Path: "/v1/chat/completions",
			BackendURL: "http://gpu-1:8080", StatusCode: http.StatusOK,
			PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150, FirstByteMs: 10, TotalMs: 100, IsStreaming: true,
		},
		{
			ID: "s2", CreatedAt: now, Method: http.MethodPost, Path: "/v1/chat/completions",
			BackendURL: "http://gpu-1:8080", StatusCode: http.StatusBadGateway,
			ErrorText: "boom", PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15, FirstByteMs: 20, TotalMs: 200, IsStreaming: false,
		},
		{
			ID: "s3", CreatedAt: now, Method: http.MethodPost, Path: "/v1/chat/completions",
			BackendURL: "http://gpu-2:8080", StatusCode: http.StatusOK,
			PromptTokens: 7, CompletionTokens: 3, TotalTokens: 10, FirstByteMs: 30, TotalMs: 300, IsStreaming: true,
		},
	} {
		if err := seedRequest(t, svc, rec); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	items, err := svc.store.GetStatsByBackend(model.RequestFilter{TimeFrom: now.Add(-24 * time.Hour), TimeTo: time.Now().UTC()})
	if err != nil {
		t.Fatalf("getStatsByBackend: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 backend groups, got %d: %v", len(items), items)
	}

	var gpu1, gpu2 map[string]any
	for _, it := range items {
		switch it["backend_url"] {
		case "http://gpu-1:8080":
			gpu1 = it
		case "http://gpu-2:8080":
			gpu2 = it
		}
	}
	if gpu1 == nil || gpu2 == nil {
		t.Fatalf("missing group: %v", items)
	}

	if mustInt(t, gpu1, "requests") != 2 {
		t.Fatalf("gpu1 requests=%v", gpu1["requests"])
	}
	if mustInt(t, gpu1, "errors_count") != 1 {
		t.Fatalf("gpu1 errors=%v", gpu1["errors_count"])
	}
	if mustInt(t, gpu1, "total_tokens") != 165 {
		t.Fatalf("gpu1 total_tokens=%v", gpu1["total_tokens"])
	}
	if mustInt(t, gpu1, "streaming_requests") != 1 {
		t.Fatalf("gpu1 streaming=%v", gpu1["streaming_requests"])
	}

	if mustInt(t, gpu2, "requests") != 1 {
		t.Fatalf("gpu2 requests=%v", gpu2["requests"])
	}
	if mustInt(t, gpu2, "errors_count") != 0 {
		t.Fatalf("gpu2 errors=%v", gpu2["errors_count"])
	}
	if mustInt(t, gpu2, "total_tokens") != 10 {
		t.Fatalf("gpu2 total_tokens=%v", gpu2["total_tokens"])
	}
}
