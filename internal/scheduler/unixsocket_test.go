package scheduler

// unixsocket_test.go 验证 Unix socket 端点解析、监听者解析、就绪探测与
// launchSlot 接管全链路（真实 net.Listen("unix") 与 python3 子进程监听者）。

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"llama_proxy/internal/config"
	"llama_proxy/internal/httpx"
)

// unixTestSocketPath 返回测试用 socket 路径（t.TempDir 下，长度安全）。
func unixTestSocketPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "m.sock")
}

func TestUnixSocketPath(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"unix:///run/llama/qwen.sock", "/run/llama/qwen.sock"},
		{"unix:///run/llama/qwen.sock/", "/run/llama/qwen.sock"}, // 尾斜杠容忍
		{"http://127.0.0.1:8080/v1/models", ""},                  // TCP 不受影响
		{"unix://relative.sock", ""},                             // 非绝对路径
		{"unix:///", ""},                                         // 空路径
		{"", ""},
		{"not a url", ""},
	}
	for _, tc := range cases {
		if got := unixSocketPath(tc.in); got != tc.want {
			t.Errorf("unixSocketPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestReadinessSocket(t *testing.T) {
	// 服务未启动（socket 文件不存在）：完整路径作为 socket 路径（自愈前状态）。
	port, unixPath := readinessSocket(&config.ProcessConfig{ReadinessURL: "unix:///run/x.sock/v1/models"})
	if port != 0 || unixPath != "/run/x.sock/v1/models" {
		t.Fatalf("unix entry (no file) = (%d, %q), want (0, /run/x.sock/v1/models)", port, unixPath)
	}
	// socket 文件存在：按 socket 文件切分，请求路径被剥离。
	path := unixTestSocketPath(t)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	port, unixPath = readinessSocket(&config.ProcessConfig{ReadinessURL: "unix://" + path + "/v1/models"})
	if port != 0 || unixPath != path {
		t.Fatalf("unix entry = (%d, %q), want (0, %q)", port, unixPath, path)
	}
	port, unixPath = readinessSocket(&config.ProcessConfig{ReadinessURL: "http://127.0.0.1:8080/v1/models"})
	if port != 8080 || unixPath != "" {
		t.Fatalf("tcp entry = (%d, %q), want (8080, )", port, unixPath)
	}
	if port, unixPath = readinessSocket(nil); port != 0 || unixPath != "" {
		t.Fatalf("nil entry = (%d, %q), want (0, )", port, unixPath)
	}
}

func TestSplitSocketFile(t *testing.T) {
	path := unixTestSocketPath(t)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	// socket 路径前缀 + 请求路径 → 切分到 socket 文件。
	if got := splitSocketFile(path + "/v1/models"); got != path {
		t.Fatalf("split = %q, want %q", got, path)
	}
	// 幂等：已是 socket 路径 → 命中自身。
	if got := splitSocketFile(path); got != path {
		t.Fatalf("split(idempotent) = %q, want %q", got, path)
	}
	// 无 socket 文件 → 完整路径本身。
	missing := filepath.Join(t.TempDir(), "gone", "v1", "models")
	if got := splitSocketFile(missing); got != missing {
		t.Fatalf("split(missing) = %q, want %q", got, missing)
	}
}

func TestUnixProbeTarget(t *testing.T) {
	path := unixTestSocketPath(t)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	cases := [][2]string{
		{"unix://" + path, "unix://" + path + "/v1/models"},
		{"unix://" + path + "/", "unix://" + path + "/v1/models"},
		{"unix://" + path + "/v1/models", "unix://" + path + "/v1/models"}, // 幂等（socket 文件存在）
		{"http://127.0.0.1:8080/v1/models", "http://127.0.0.1:8080/v1/models"},
	}
	for _, tc := range cases {
		if got := unixProbeTarget(tc[0]); got != tc[1] {
			t.Errorf("unixProbeTarget(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}

func TestApiBaseFromReadinessUnix(t *testing.T) {
	path := unixTestSocketPath(t)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()
	// socket 文件存在（节点入池/直连均以就绪为前提）：切分到 socket 路径。
	unixCases := []struct{ in, want string }{
		{"unix://" + path, "unix://" + path},
		{"unix://" + path + "/", "unix://" + path},
		{"unix://" + path + "/v1/models", "unix://" + path},
	}
	for _, tc := range unixCases {
		if got := apiBaseFromReadiness(tc.in); got != tc.want {
			t.Errorf("apiBaseFromReadiness(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	tcpCases := []struct{ in, want string }{
		{"http://127.0.0.1:8080/v1/models", "http://127.0.0.1:8080/v1"},
		{"http://127.0.0.1:8080/health", "http://127.0.0.1:8080/v1"},
		{"unix://rel", ""},
		{"", ""},
	}
	for _, tc := range tcpCases {
		if got := apiBaseFromReadiness(tc.in); got != tc.want {
			t.Errorf("apiBaseFromReadiness(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseUnixLine(t *testing.T) {
	flags, st, inode, path, ok := parseUnixLine("     9: 00000002 00000000 00010000 0001 01             58476320 /tmp/m.sock")
	if !ok || flags != "00010000" || st != "01" || inode != "58476320" || path != "/tmp/m.sock" {
		t.Fatalf("parse = (%q, %q, %q, %q, %v)", flags, st, inode, path, ok)
	}
	// 路径含空格：取第 7 列之后的整行剩余。
	_, _, _, path, ok = parseUnixLine("    10: 00000003 00000000 00000000 0001 03             12345 /tmp/my socket.sock")
	if !ok || path != "/tmp/my socket.sock" {
		t.Fatalf("path = %q ok=%v", path, ok)
	}
	// 无路径列（无名 socket）。
	_, _, _, path, ok = parseUnixLine("    11: 00000003 00000000 00000000 0001 03             12345 ")
	if !ok || path != "" {
		t.Fatalf("path = %q ok=%v", path, ok)
	}
}

// startUnixHTTPServer 启动一个 Unix socket HTTP 服务：/v1/models 返回
// {"data":[{"id":"m1"}]}；可选要求 Authorization 头。返回 socket 路径。
func startUnixHTTPServer(t *testing.T, path, apiKey string) {
	t.Helper()
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen unix %s: %v", path, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if apiKey != "" && r.Header.Get("Authorization") != "Bearer "+apiKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]string{"id": "m1"}}})
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close(); _ = ln.Close() })
}

// TestResolveServerPIDUnixSelf 验证按 socket 路径解析监听持有进程：
// 本进程监听时解析到自身；存在已连接套接字（St=03）时仍正确命中监听者；
// 关闭监听后 unixSocketGone 为真。
func TestResolveServerPIDUnixSelf(t *testing.T) {
	path := unixTestSocketPath(t)
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	// 建立一条已连接套接字：/proc/net/unix 中监听者之外还会出现 St=03 的行，
	// 解析必须按 St=01 + Flags=00010000 命中监听者而非连接行。
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	pid, err := resolveServerPIDUnix(path)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if pid != os.Getpid() {
		t.Fatalf("resolve pid = %d, want %d", pid, os.Getpid())
	}
	if unixSocketGone(path) {
		t.Fatal("socket should not be gone while listening")
	}

	_ = ln.Close()
	if !unixSocketGone(path) {
		t.Fatal("socket should be gone after close")
	}
	if _, err := resolveServerPIDUnix(path); !errors.Is(err, errNoListeningSocket) {
		t.Fatalf("resolve after close err = %v, want errNoListeningSocket", err)
	}
}

// TestResolveServerPIDUnixSubprocess 验证解析外部进程的监听 socket，以及
// freeOccupiedUnixSocket 清理残留监听者并删除陈旧 socket 文件。
func TestResolveServerPIDUnixSubprocess(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 不可用，跳过子进程监听测试")
	}
	path := unixTestSocketPath(t)
	script := "import socket,sys,time\ns=socket.socket(socket.AF_UNIX)\ns.bind(sys.argv[1])\ns.listen(16)\ntime.sleep(3600)\n"
	cmd := exec.Command(python, "-c", script, path)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start python listener: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })

	deadline := time.Now().Add(5 * time.Second)
	for unixSocketGone(path) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if unixSocketGone(path) {
		t.Fatal("listener did not appear in /proc/net/unix")
	}
	pid, err := resolveServerPIDUnix(path)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if pid != cmd.Process.Pid {
		t.Fatalf("resolve pid = %d, want python pid %d", pid, cmd.Process.Pid)
	}

	s := New(&config.SchedulingConfig{}, time.Hour, config.SwitchConfig{KillTimeout: 3 * time.Second}, &http.Client{})
	s.freeOccupiedUnixSocket(context.Background(), path, 3*time.Second)

	// python 是测试进程的子进程：被杀后成为僵尸，须 Wait 回收后才能断言退出。
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	select {
	case <-reaped:
	case <-time.After(3 * time.Second):
		t.Fatal("python listener not reaped after cleanup")
	}
	if pidAlive(pid) {
		t.Fatal("python listener still alive after cleanup")
	}
	if !unixSocketGone(path) {
		t.Fatal("listener still registered after cleanup")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale socket file not removed: %v", err)
	}
}

// TestFreeOccupiedUnixSocketStaleFile 验证无监听者时残留的 socket 文件被删除。
func TestFreeOccupiedUnixSocketStaleFile(t *testing.T) {
	path := unixTestSocketPath(t)
	if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
		t.Fatalf("write stale file: %v", err)
	}
	s := New(&config.SchedulingConfig{}, time.Hour, config.SwitchConfig{}, &http.Client{})
	s.freeOccupiedUnixSocket(context.Background(), path, time.Second)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale file not removed: %v", err)
	}
}

// TestProbeReadyUnixRealServer 验证真实 unix 传输链路：probeReady /
// fetchReadiness 经 UnixTransport 拨号 socket，API key 头正确透传。
func TestProbeReadyUnixRealServer(t *testing.T) {
	path := unixTestSocketPath(t)
	startUnixHTTPServer(t, path, "secret")

	client := &http.Client{Transport: &httpx.UnixTransport{}}
	s := New(&config.SchedulingConfig{}, time.Hour, config.SwitchConfig{}, client) // 不设 probe：走真实探测

	ctx := context.Background()
	if !s.probeReady(ctx, "unix://"+path, "secret") {
		t.Fatal("probeReady should succeed on unix socket")
	}
	// 就绪地址带 /v1/models 后缀时推导幂等。
	if !s.probeReady(ctx, "unix://"+path+"/v1/models", "secret") {
		t.Fatal("probeReady with explicit /v1/models should succeed")
	}
	body, ok := s.fetchReadiness(ctx, "unix://"+path, "secret")
	if !ok {
		t.Fatal("fetchReadiness should succeed")
	}
	if !strings.Contains(string(body), "m1") {
		t.Fatalf("body = %s", body)
	}
	// API key 错误：/v1/models 返回 401。fetchReadiness 对 4xx 的语义是
	// "已响应即成功"（与 probeReady 一致：进程在服务，只是拒绝鉴权），
	// 接管时由 servedModelMatches 按响应体身份校验拦截。
	body, ok = s.fetchReadiness(ctx, "unix://"+path, "wrong")
	if !ok || !strings.Contains(string(body), "unauthorized") {
		t.Fatalf("fetchReadiness with wrong api key = (%q, %v), want unauthorized body", body, ok)
	}
	// socket 不存在：拨号失败。
	if s.probeReady(ctx, "unix:///tmp/no-such-socket-xyz.sock/v1/models", "") {
		t.Fatal("probeReady on missing socket should fail")
	}
}

// TestLaunchSlotUnixAdopt 验证 launchSlot 全链路：unix 就绪地址的服务已在监听
// 时 tryAdopt 接管（槽位置就绪、serverPID 解析为监听持有者），且槽位登记
// unixPath 而非端口。
func TestLaunchSlotUnixAdopt(t *testing.T) {
	path := unixTestSocketPath(t)
	startUnixHTTPServer(t, path, "")

	client := &http.Client{Transport: &httpx.UnixTransport{}}
	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"m1": {
				Mode:         config.ModeBackground,
				Command:      sleepCommand,
				ReadinessURL: "unix://" + path + "/v1/models",
				Autostart:    true,
			},
		},
	}
	s := New(cfg, time.Hour, config.SwitchConfig{
		DrainTimeout: time.Millisecond, KillTimeout: time.Millisecond, StartupTimeout: 2 * time.Second,
	}, client)

	ctx := context.Background()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer s.Shutdown()

	s.mu.Lock()
	sl := s.procs["m1"]
	if sl == nil {
		s.mu.Unlock()
		t.Fatal("slot m1 missing")
	}
	gotUnix, gotPort, gotReady, gotPID := sl.unixPath, sl.port, sl.readyOK, sl.serverPID
	s.mu.Unlock()
	if gotUnix != path {
		t.Fatalf("slot.unixPath = %q, want %q", gotUnix, path)
	}
	if gotPort != 0 {
		t.Fatalf("slot.port = %d, want 0", gotPort)
	}
	if !gotReady {
		t.Fatal("slot should be adopted-ready (service already listening)")
	}
	// 监听者是本进程内嵌的测试服务：serverPID 应解析为自身。
	if gotPID != os.Getpid() {
		t.Fatalf("slot.serverPID = %d, want %d", gotPID, os.Getpid())
	}
	// 就绪节点基址为 unix:// 形式。
	if got := s.BaseURLFor("m1"); got != "unix://"+path {
		t.Fatalf("BaseURLFor = %q, want unix://%s", got, path)
	}
	nodes := s.LocalNodes()
	if len(nodes) != 1 || nodes[0].BaseURL != "unix://"+path {
		t.Fatalf("LocalNodes = %+v", nodes)
	}
}

// TestSocketListenerGoneZero 验证零值端点的语义：端口与 socket 均为零值时
// listenerGone 恒真、resolve 返回 errNoListeningSocket。
func TestSocketListenerGoneZero(t *testing.T) {
	if !socketListenerGone(0, "") {
		t.Fatal("zero endpoint should be gone")
	}
	if _, err := resolveSocketPID(0, ""); !errors.Is(err, errNoListeningSocket) {
		t.Fatalf("resolve zero = %v", err)
	}
	if got := describeSocketEndpoint(8080, ""); got != "port 8080" {
		t.Fatalf("describe = %q", got)
	}
	if got := describeSocketEndpoint(0, "/x.sock"); got != "unix socket /x.sock" {
		t.Fatalf("describe = %q", got)
	}
}
