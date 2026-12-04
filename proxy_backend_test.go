package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"llama_proxy/internal/balancer"
	"llama_proxy/internal/config"
)

func TestSelectBackendWithBalancer(t *testing.T) {
	backends := []config.BackendConfig{
		{Name: "lb-1", URL: "http://lb1.example:8080", Weight: 1},
		{Name: "lb-2", URL: "http://lb2.example:8080", Weight: 1},
	}

	cfg := config.Config{}

	svc := &Server{
		cfg:      cfg,
		balancer: balancer.New(backends, "rr"),
	}

	seen := map[string]bool{}
	for range 20 {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		cand, _, _, err := svc.selectBackend(context.Background(), nil, req, "")
		if err != nil {
			t.Fatalf("selectBackend: %v", err)
		}
		seen[cand.url] = true
	}

	if len(seen) != 2 {
		t.Fatalf("expected both backends to be selected, got %v", seen)
	}
}

func TestSelectBackendWithBalancerNoDefault(t *testing.T) {
	// No default_url, only load balancer - must still work.
	backends := []config.BackendConfig{
		{Name: "a", URL: "http://a.example:8080", Weight: 1},
		{Name: "b", URL: "http://b.example:8080", Weight: 1},
	}

	svc := &Server{
		cfg:      config.Config{},
		balancer: balancer.New(backends, "rr"),
	}

	for range 10 {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		cand, _, _, err := svc.selectBackend(context.Background(), nil, req, "")
		if err != nil {
			t.Fatalf("selectBackend: %v", err)
		}
		if cand.cfg == nil || cand.url == "" {
			t.Fatalf("expected balancer backend, got backend=%q cfg=%v", cand.url, cand.cfg)
		}
	}
}

func TestSelectBackendNoBackendConfigured(t *testing.T) {
	// No balancer -> error.
	svc := &Server{}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
	if _, _, _, err := svc.selectBackend(context.Background(), nil, req, ""); err == nil {
		t.Fatal("expected error when no backend available")
	}
}

func TestSelectBackendBalancerReturnsConfig(t *testing.T) {
	backends := []config.BackendConfig{
		{Name: "qwen", URL: "http://gpu-server-1:8080", Weight: 50, Model: "qwen", APIKey: "key-1"},
		{Name: "deepseek", URL: "http://gpu-server-2:8080", Weight: 50, Model: "deepseek", APIKey: "key-2"},
	}

	// Use weighted random so each backend can be hit many times and we can
	// verify config is attached to the right URL.
	svc := &Server{
		cfg:      config.Config{},
		balancer: balancer.New(backends, "random"),
	}

	found := map[string]*config.BackendConfig{}
	for range 200 {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
		cand, _, _, err := svc.selectBackend(context.Background(), nil, req, "")
		if err != nil {
			t.Fatalf("selectBackend: %v", err)
		}
		if cand.cfg == nil {
			t.Fatal("expected non-nil backend config from balancer")
		}
		bc := cand.cfg
		if strings.TrimRight(bc.URL, "/") != cand.url {
			t.Fatalf("backend url mismatch: bc=%q sel=%q", bc.URL, cand.url)
		}
		found[bc.Name] = bc
	}

	if len(found) != 2 {
		t.Fatalf("expected both backends, got %v", found)
	}
	if found["qwen"].Model != "qwen" || found["qwen"].APIKey != "key-1" {
		t.Fatalf("qwen config wrong: %+v", found["qwen"])
	}
	if found["deepseek"].Model != "deepseek" || found["deepseek"].APIKey != "key-2" {
		t.Fatalf("deepseek config wrong: %+v", found["deepseek"])
	}
}

// TestSelectBackendByName 验证客户端模型 ID 走后端 name 反查（name 唯一），
// 以及 model 字段的兼容路径仍然可用。
func TestSelectBackendByName(t *testing.T) {
	backends := []config.BackendConfig{
		{Name: "ms-a", URL: "http://a.example:8080", Weight: 1, Model: "deepseek-ai/V4", APIKey: "key-a"},
		{Name: "ms-b", URL: "http://b.example:8080", Weight: 1, Model: "deepseek-ai/V4", APIKey: "key-b"},
	}
	svc := &Server{
		cfg:      config.Config{},
		balancer: balancer.New(backends, "rr"),
	}

	// name 直连：两个后端声明同一 model，name 各自唯一，路由无歧义。
	for _, name := range []string{"ms-a", "ms-b"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/chat/completions", nil)
		cand, _, _, err := svc.selectBackend(context.Background(), nil, req, name)
		if err != nil {
			t.Fatalf("selectBackend(%q): %v", name, err)
		}
		if cand.cfg == nil || cand.cfg.Name != name {
			t.Fatalf("selectBackend(%q) = %+v, want that backend", name, cand.cfg)
		}
	}

	// 兼容路径：model 字段值仍可路由（此处两个后端同 model，last-wins 落到 ms-b）。
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/chat/completions", nil)
	cand, _, _, err := svc.selectBackend(context.Background(), nil, req, "deepseek-ai/V4")
	if err != nil {
		t.Fatalf("selectBackend(model): %v", err)
	}
	if cand.cfg == nil || cand.cfg.Name != "ms-b" {
		t.Fatalf("selectBackend(model) = %+v, want ms-b (compat last-wins)", cand.cfg)
	}

	// 未知模型 ID。
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/chat/completions", nil)
	if _, _, _, err := svc.selectBackend(context.Background(), nil, req, "nope"); err == nil {
		t.Fatal("expected error for unknown model id")
	}
}
