package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"llama_proxy/internal/balancer"
	"llama_proxy/internal/config"
	"llama_proxy/internal/db"
	"llama_proxy/internal/events"
	"llama_proxy/internal/model"
	"llama_proxy/internal/store"
)

// newTestServer 装配一个最小可用的 Server：sqlite 存储 + 单后端 wrr 池。
// 返回 (Server, Database, cleanup)。
func newTestServer(t *testing.T, backendURL string) (*Server, db.Database, func()) {
	t.Helper()

	dataDir := t.TempDir()
	sqlCfg := config.DatabaseConfig{
		Type: "sqlite",
		SQLite: config.SQLiteConfig{
			Path: "proxy.db",
		},
	}
	database, err := db.NewDatabase(sqlCfg, dataDir, "debug")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.InitDB(database, "sqlite"); err != nil {
		t.Fatalf("init db: %v", err)
	}
	st := store.New(database, dataDir, 14)
	if err := st.Normalize(); err != nil {
		t.Fatalf("normalize db: %v", err)
	}

	backends := []config.BackendConfig{
		{Name: "test-backend", URL: backendURL, Weight: 1},
	}
	svc := &Server{
		cfg: config.Config{
			ListenAddr:      ":0",
			DataDir:         dataDir,
			RetentionDays:   14,
			MaxRequestBytes: 2 << 20,
			MaxCaptureBytes: 2 << 20,
			RequestTimeout:  15 * time.Second,
			RecordPaths:     []string{"/v1/chat/completions", "/v1/completions", "/v1/embeddings"},
		},
		store:    st,
		balancer: balancer.New(backends, "wrr"),
		client:   &http.Client{Timeout: 15 * time.Second},
		hub:      events.New(),
		inflight: make(map[string]*inflightInfo),
	}
	st.Active = func() int64 { return svc.active.Load() }

	cleanup := func() {
		_ = db.CloseDatabase(database)
	}
	return svc, database, cleanup
}

// getWithContext 经 client 发起带上下文的 GET 请求（noctx：测试统一用
// NewRequestWithContext + Do，避免无上下文的 Client.Get/Post），失败即 Fatalf。
func getWithContext(t *testing.T, client *http.Client, url string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatalf("new request %s: %v", url, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("get %s: %v", url, err)
	}
	return resp
}

// postJSONWithContext 经 client 发起带上下文的 POST JSON 请求，失败即 Fatalf。
func postJSONWithContext(t *testing.T, client *http.Client, url, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request %s: %v", url, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", url, err)
	}
	return resp
}

// mustInt/mustFloat/mustString 从统计 map 中取出断言类型的值，断言失败立即
// Fatalf（替代不检查的裸类型断言，forcetypeassert）。
func mustInt(t *testing.T, m map[string]any, key string) int64 {
	t.Helper()
	v, ok := m[key].(int64)
	if !ok {
		t.Fatalf("stats[%q] = %#v, want int64", key, m[key])
	}
	return v
}

func mustFloat(t *testing.T, m map[string]any, key string) float64 {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("stats[%q] = %#v, want float64", key, m[key])
	}
	return v
}

func mustString(t *testing.T, m map[string]any, key string) string {
	t.Helper()
	v, ok := m[key].(string)
	if !ok {
		t.Fatalf("stats[%q] = %#v, want string", key, m[key])
	}
	return v
}

// seedRequest 插入并收尾一条请求记录（等价于一次完整的代理请求落库）。
func seedRequest(t *testing.T, svc *Server, rec model.RequestRecord) error {
	t.Helper()
	if err := svc.store.InsertRequest(model.RequestRecord{
		ID:             rec.ID,
		CreatedAt:      rec.CreatedAt,
		Method:         rec.Method,
		Path:           rec.Path,
		Query:          rec.Query,
		ClientIP:       rec.ClientIP,
		BackendURL:     rec.BackendURL,
		Model:          rec.Model,
		IsStreaming:    rec.IsStreaming,
		RequestBytes:   rec.RequestBytes,
		RequestRawPath: rec.RequestRawPath,
		UserAgent:      rec.UserAgent,
	}); err != nil {
		return fmt.Errorf("insert request: %w", err)
	}
	if err := svc.store.FinishRequest(rec.ID, rec); err != nil {
		return fmt.Errorf("finish request %s: %w", rec.ID, err)
	}
	return nil
}
