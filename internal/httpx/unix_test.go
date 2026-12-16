package httpx

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// startUnixServer 在指定路径启动一个 Unix socket HTTP 服务，返回 socket 路径。
// 服务把收到的请求路径与 Host 头记录到共享结构，供断言。
func startUnixServer(t *testing.T, path string) *struct {
	path chan string
} {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix %s: %v", path, err)
	}
	got := make(chan string, 8)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.URL.Path + "|" + r.Host
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]string{"id": "m1"}}})
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })
	return &struct{ path chan string }{path: got}
}

// TestUnixTransportRoundTrip 验证 unix:// 请求被路由到 Unix socket：
// 服务端收到的请求路径为切分后的 API 路径，Host 头为占位 localhost。
func TestUnixTransportRoundTrip(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "m.sock")
	rec := startUnixServer(t, sockPath)

	c := &http.Client{Transport: &UnixTransport{}}
	resp, err := c.Get("unix://" + sockPath + "/v1/models")
	if err != nil {
		t.Fatalf("get via unix: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
	var out struct {
		Data []struct{ ID string } `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Data) != 1 || out.Data[0].ID != "m1" {
		t.Fatalf("body = %s", body)
	}
	select {
	case seen := <-rec.path:
		if seen != "/v1/models|localhost" {
			t.Fatalf("server saw %q, want %q", seen, "/v1/models|localhost")
		}
	default:
		t.Fatal("server saw no request")
	}
}

// TestUnixTransportMultiplePaths 验证同一 socket 上不同请求路径的切分：
// /metrics、自定义路径等都能正确分离 socket 路径与 API 路径。
func TestUnixTransportMultiplePaths(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "m.sock")
	rec := startUnixServer(t, sockPath)

	c := &http.Client{Transport: &UnixTransport{}}
	for _, apiPath := range []string{"/metrics", "/v1/chat/completions", "/health"} {
		resp, err := c.Get("unix://" + sockPath + apiPath)
		if err != nil {
			t.Fatalf("get %s: %v", apiPath, err)
		}
		_ = resp.Body.Close()
		seen := <-rec.path
		if seen != apiPath+"|localhost" {
			t.Fatalf("server saw %q, want %q", seen, apiPath+"|localhost")
		}
	}
}

// TestUnixTransportPassesThrough 验证非 unix scheme 委托给 Base transport。
func TestUnixTransportPassesThrough(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("tcp-ok"))
	}))
	defer ts.Close()

	c := &http.Client{Transport: &UnixTransport{Base: ts.Client().Transport}}
	resp, err := c.Get(ts.URL + "/v1/models")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "tcp-ok" {
		t.Fatalf("body = %q", body)
	}
}

// TestUnixTransportMissingSocket 验证 socket 文件不存在时拨号报错（错误可见，
// 不缓存失败结果）。
func TestUnixTransportMissingSocket(t *testing.T) {
	c := &http.Client{Transport: &UnixTransport{}}
	_, err := c.Get("unix:///tmp/definitely-not-here-" + strings.Repeat("x", 8) + ".sock/v1/models")
	if err == nil {
		t.Fatal("expected dial error for missing socket")
	}
	if !strings.Contains(err.Error(), "no such file or directory") {
		t.Fatalf("err = %v", err)
	}
}

// TestUnixTransportResolve 验证 socket 路径切分逻辑：存在 socket 文件时按
// socket 文件切分；不存在时把完整路径当作 socket 路径。
func TestUnixTransportResolve(t *testing.T) {
	dir := t.TempDir()
	sockPath := filepath.Join(dir, "m.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	tr := &UnixTransport{}
	tgt := tr.resolve(sockPath + "/v1/models")
	if tgt.socketPath != sockPath || tgt.apiPath != "/v1/models" {
		t.Fatalf("resolve = %+v, want socket %s api /v1/models", tgt, sockPath)
	}
	// socket 路径本身（无 API 路径后缀）→ apiPath 为空时回退 "/"。
	tgt = tr.resolve(sockPath)
	if tgt.socketPath != sockPath || tgt.apiPath != "/" {
		t.Fatalf("resolve(sock) = %+v", tgt)
	}
	// 不存在的 socket 文件：完整路径作为 socket 路径。
	tgt = tr.resolve(filepath.Join(dir, "gone.sock", "v1", "models"))
	if tgt.socketPath != filepath.Join(dir, "gone.sock", "v1", "models") || tgt.apiPath != "/" {
		t.Fatalf("resolve(missing) = %+v", tgt)
	}
	// 缓存生效：删除 socket 文件后仍返回已缓存的切分结果。
	_ = os.Remove(sockPath)
	tgt = tr.resolve(sockPath + "/v1/models")
	if tgt.socketPath != sockPath {
		t.Fatalf("cached resolve = %+v", tgt)
	}
}

// TestUnixTransportDialerReuse 验证同一 socket 的拨号 transport 按路径复用
// （连接池不随请求重建）。
func TestUnixTransportDialerReuse(t *testing.T) {
	tr := &UnixTransport{}
	a := tr.dialer("/x.sock")
	b := tr.dialer("/x.sock")
	if a != b {
		t.Fatal("dialer not reused for same socket path")
	}
	if c := tr.dialer("/y.sock"); c == a {
		t.Fatal("different sockets share dialer")
	}
}
