package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"llama_proxy/internal/balancer"
	"llama_proxy/internal/config"
	"llama_proxy/internal/model"
)

func TestHandleRawReturnsSavedPayload(t *testing.T) {
	svc, _, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	reqRaw, err := svc.store.SaveRawPayload("req2", "request", []byte(`{"hello":"world"}`))
	if err != nil {
		t.Fatalf("save raw: %v", err)
	}
	if err := svc.store.InsertRequest(model.RequestRecord{
		ID:             "req2",
		CreatedAt:      time.Now().UTC(),
		Method:         http.MethodPost,
		Path:           "/v1/chat/completions",
		RequestRawPath: reqRaw,
	}); err != nil {
		t.Fatalf("insert request: %v", err)
	}

	rr := httptest.NewRecorder()
	svc.handleRaw(rr, "/raw/req2/request")
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if got := strings.TrimSpace(rr.Body.String()); got != `{"hello":"world"}` {
		t.Fatalf("raw body=%q", got)
	}
}

func TestHandleModels(t *testing.T) {
	backends := []config.BackendConfig{
		{Name: "qwen", URL: "http://gpu-1:8080", Weight: 1, Model: "qwen3.8"},
		{Name: "llm_proxyy", URL: "http://proxy:8080", Weight: 1},
	}
	cfg := config.Config{}
	svc := &Server{
		cfg:      cfg,
		balancer: balancer.New(backends, "rr"),
		yamlCfg:  &config.YAMLConfig{Backends: config.BackendsConfig{List: backends}},
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
	svc.handleModels(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	var payload struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if payload.Object != "list" {
		t.Fatalf("object=%q", payload.Object)
	}
	// 返回占位模型 llm_proxy + 所有后端 name（客户端模型 ID）；model 字段不再出现。
	if len(payload.Data) != 3 || payload.Data[0].ID != "llm_proxy" || payload.Data[1].ID != "qwen" || payload.Data[2].ID != "llm_proxyy" {
		t.Fatalf("expected llm_proxy + qwen + llm_proxyy (backend names), got %+v", payload.Data)
	}
}

// TestMonitorModelsEndpointViaAPI 验证 /_proxy/models 经 gin 路由返回库中 distinct 模型。
func TestMonitorModelsEndpointViaAPI(t *testing.T) {
	svc, _, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	if err := seedRequest(t, svc, model.RequestRecord{
		ID:         "api-model",
		CreatedAt:  time.Now().UTC(),
		Method:     http.MethodPost,
		Path:       "/v1/chat/completions",
		Model:      "test-model",
		StatusCode: http.StatusOK,
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	proxy := httptest.NewServer(svc)
	defer proxy.Close()

	resp := getWithContext(t, proxy.Client(), proxy.URL+"/_proxy/models")
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var payload struct {
		Items []string `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Items) != 1 || payload.Items[0] != "test-model" {
		t.Fatalf("expected [test-model], got %v", payload.Items)
	}
}

func TestParseRequestFilterStatusClasses(t *testing.T) {
	cases := []struct {
		status    string
		wantCode  int
		wantClass string
	}{
		{"200", 200, ""},
		{"4xx", 0, "4xx"},
		{"5XX", 0, "5xx"},
		{"", 0, ""},
		{"garbage", 0, ""},
	}
	for _, tc := range cases {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/_proxy/requests?status="+tc.status, nil)
		f := parseRequestFilter(req)
		if f.StatusCode != tc.wantCode || f.StatusClass != tc.wantClass {
			t.Fatalf("status=%q: code=%d class=%q, want code=%d class=%q",
				tc.status, f.StatusCode, f.StatusClass, tc.wantCode, tc.wantClass)
		}
	}
}

func TestParseRequestFilterSearch(t *testing.T) {
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/_proxy/requests?q=%20abc%20", nil)
	f := parseRequestFilter(req)
	if f.Search != "abc" {
		t.Fatalf("search=%q, want %q", f.Search, "abc")
	}
}

// TestRequestsSearchFilter 验证 q 关键字搜索：普通子串、error_text 命中，
// 以及 % / _ / \\ 等 LIKE 元字符按字面量匹配（不放大为通配符）。
func TestRequestsSearchFilter(t *testing.T) {
	svc, _, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()

	now := time.Now().UTC()
	seeds := []model.RequestRecord{
		{ID: "plain-1", CreatedAt: now, Method: http.MethodPost, Path: "/v1/chat/completions", Model: "alpha"},
		{ID: "with_underscore", CreatedAt: now.Add(time.Second), Method: http.MethodPost, Path: "/v1/chat/completions", Model: "beta", ErrorText: "boom"},
		{ID: "50%", CreatedAt: now.Add(2 * time.Second), Method: http.MethodPost, Path: "/v1/completions", Model: "gamma"},
		{ID: "back\\slash", CreatedAt: now.Add(3 * time.Second), Method: http.MethodPost, Path: "/v1/embeddings", Model: "delta"},
	}
	for _, rec := range seeds {
		if err := seedRequest(t, svc, rec); err != nil {
			t.Fatalf("seed %s: %v", rec.ID, err)
		}
	}

	proxy := httptest.NewServer(svc)
	defer proxy.Close()

	search := func(t *testing.T, q string) []string {
		t.Helper()
		resp := getWithContext(t, proxy.Client(), proxy.URL+"/_proxy/requests?q="+url.QueryEscape(q))
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status=%d", resp.StatusCode)
		}
		var payload struct {
			Items []model.RequestRecord `json:"items"`
			Total int                   `json:"total"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if payload.Total != len(payload.Items) {
			t.Fatalf("total=%d items=%d", payload.Total, len(payload.Items))
		}
		ids := make([]string, 0, len(payload.Items))
		for _, it := range payload.Items {
			ids = append(ids, it.ID)
		}
		return ids
	}

	cases := []struct {
		q    string
		want []string
	}{
		{"plain", []string{"plain-1"}},
		{"_", []string{"with_underscore"}},
		{"%", []string{"50%"}},
		{"\\", []string{"back\\slash"}},
		{"boom", []string{"with_underscore"}},
		{"50%", []string{"50%"}},
		{"nomatch", nil},
		{"", []string{"back\\slash", "50%", "with_underscore", "plain-1"}}, // 空搜索：按 created_at 降序
	}
	for _, tc := range cases {
		got := search(t, tc.q)
		if len(got) != len(tc.want) {
			t.Fatalf("q=%q: got %v, want %v", tc.q, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("q=%q: got %v, want %v", tc.q, got, tc.want)
			}
		}
	}
}

// TestHandleModelsServedModels 验证 /v1/models 同时列出调度条目 key 与其
// served_models 别名（如 vLLM base + LoRA 的 adapter 名）。
func TestHandleModelsServedModels(t *testing.T) {
	svc := &Server{
		cfg:      config.Config{},
		balancer: balancer.New(nil, "rr"),
		yamlCfg: &config.YAMLConfig{
			Backends: config.BackendsConfig{List: []config.BackendConfig{{Name: "ext"}}},
			Scheduling: &config.SchedulingConfig{Models: map[string]config.ProcessConfig{
				"base-model": {Mode: config.ModeBackground, ServedModels: []string{"base-lora"}},
			}},
		},
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/models", nil)
	svc.handleModels(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	ids := map[string]bool{}
	for _, it := range payload.Data {
		ids[it.ID] = true
	}
	for _, want := range []string{ProxyModelID, "ext", "base-model", "base-lora"} {
		if !ids[want] {
			t.Fatalf("missing %q in %v", want, ids)
		}
	}
}
