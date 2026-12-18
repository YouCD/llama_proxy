package main

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/youcd/toolkit/log"
)

// TestAccessLogMonitorAPI 验证监控 API 访问日志中间件：
// /_proxy/* API 请求打印 "monitor api" 日志；静态资源 /_proxy/assets/* 与
// 代理转发路径（非 /_proxy，由 handleProxy 自行打印）不打印。
func TestAccessLogMonitorAPI(t *testing.T) {
	var buf bytes.Buffer
	log.InitBuffer(&buf)

	svc, _, cleanup := newTestServer(t, "http://127.0.0.1:1") // 死后端：代理路径快速失败
	defer cleanup()

	do := func(path string) int {
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		return rec.Code
	}

	if code := do("/_proxy/health"); code != 200 {
		t.Fatalf("health status = %d", code)
	}
	out := buf.String()
	if !strings.Contains(out, "monitor api") || !strings.Contains(out, "/_proxy/health") {
		t.Fatalf("monitor api access log missing: %s", out)
	}
	if !strings.Contains(out, `"status": 200`) {
		t.Fatalf("access log should carry status: %s", out)
	}

	buf.Reset()
	do("/_proxy/assets/nope.js") // 静态资源：不打印
	do("/v1/models")             // 代理转发：自身有日志，不走 monitor api
	if s := buf.String(); strings.Contains(s, "monitor api") {
		t.Fatalf("assets/proxy paths should not print monitor api log: %s", s)
	}
}
