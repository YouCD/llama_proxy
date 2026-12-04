package scheduler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"llama_proxy/internal/config"
)

// fakeProbe 返回一个就绪探测函数：前 attempts 次失败，之后成功。

func TestEnsureBackground(t *testing.T) {
	s := newTestScheduler(t, time.Hour)
	ctx := context.Background()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	ready, err := s.EnsureModel(ctx, "bg-model")
	if err != nil {
		t.Fatalf("ensure background: %v", err)
	}
	select {
	case <-ready:
	case <-time.After(time.Second):
		t.Fatal("background ready channel not closed")
	}
	coding, readyMap := snapshotState(s)
	if coding != "" || !readyMap["bg-model"] || s.IsCodingActive() {
		t.Fatalf("expected background not-coding, got coding=%s ready=%v codingActive=%v", coding, readyMap, s.IsCodingActive())
	}
}

// TestLocalNodes 验证 LocalNodes 仅在 background 组态下返回就绪成员节点。
func TestLocalNodes(t *testing.T) {
	s := newTestScheduler(t, time.Hour)
	ctx := context.Background()

	// 启动前未就绪。
	if nodes := s.LocalNodes(); len(nodes) != 0 {
		t.Fatalf("LocalNodes before start = %d, want 0", len(nodes))
	}

	if err := s.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	nodes := s.LocalNodes()
	wantBase := apiBaseFromReadiness(s.cfg.Entry("bg-model").ReadinessURL)
	if len(nodes) != 1 || nodes[0].BaseURL != wantBase || nodes[0].ModelID != "bg-model" {
		t.Fatalf("LocalNodes after start = %+v, want bg-model on %s", nodes, wantBase)
	}

	// 切到 coding 后，本地节点出池。
	ready, _ := s.EnsureModel(ctx, "coding-model")
	<-ready
	if nodes := s.LocalNodes(); len(nodes) != 0 {
		t.Fatalf("LocalNodes while in coding mode = %d, want 0", len(nodes))
	}
}

func TestProcessLogFileCaptured(t *testing.T) {
	dir := t.TempDir()
	// 日志默认写到 <LogDir>/<模型ID>.log。
	logPath := filepath.Join(dir, "log-model.log")

	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"log-model": {
				Mode:         config.ModeBackground,
				Command:      "printf 'hello-stdout\\n' && printf 'hello-stderr\\n' >&2",
				ReadinessURL: readinessURLFor(freePort(t)),
				LogDir:       dir,
			},
		},
	}
	sw := config.SwitchConfig{DrainTimeout: time.Millisecond, KillTimeout: time.Millisecond, StartupTimeout: 500 * time.Millisecond}
	s := New(cfg, time.Hour, sw, &http.Client{})
	s.SetProbe(fakeProbe(0))
	ctx := context.Background()

	// 用真实命令写入 stdout/stderr，验证日志文件接管。
	_, err := s.EnsureModel(ctx, "log-model")
	if err != nil {
		t.Fatalf("EnsureModel: %v", err)
	}
	// 等待进程输出落盘。
	time.Sleep(200 * time.Millisecond)
	s.Shutdown()

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	out := string(data)
	if !strings.Contains(out, "hello-stdout") || !strings.Contains(out, "hello-stderr") {
		t.Fatalf("log file missing output: %q", out)
	}
}

func TestOpenProcessLogEmpty(t *testing.T) {
	f, err := openProcessLog("")
	if !errors.Is(err, errNoProcessLog) {
		t.Fatalf("open empty log: want errNoProcessLog, got %v", err)
	}
	if f != nil {
		t.Fatal("expected nil file for empty log path")
	}
}

// TestProcessLogPath 验证日志路径默认规则：<LogDir>/<模型ID>.log；LogDir 为空
//（含纯空白）时返回空串（按“无日志”处理）。
func TestProcessLogPath(t *testing.T) {
	if got := processLogPath("./data/logs", "inkling-2-mini"); got != filepath.Join("./data/logs", "inkling-2-mini.log") {
		t.Fatalf("processLogPath = %q", got)
	}
	if got := processLogPath("  ", "inkling-2-mini"); got != "" {
		t.Fatalf("blank log dir: want empty path, got %q", got)
	}
	if got := processLogPath("", "x"); got != "" {
		t.Fatalf("empty log dir: want empty path, got %q", got)
	}
}

// TestEntryLogDir 验证有效日志目录解析：条目级优先，回退全局，均空则无日志。
func TestEntryLogDir(t *testing.T) {
	if got := entryLogDir("./global", "./entry"); got != "./entry" {
		t.Fatalf("entry override: want ./entry, got %q", got)
	}
	if got := entryLogDir("./global", ""); got != "./global" {
		t.Fatalf("global fallback: want ./global, got %q", got)
	}
	if got := entryLogDir("./global", "  "); got != "./global" {
		t.Fatalf("blank entry fallback: want ./global, got %q", got)
	}
	if got := entryLogDir("", ""); got != "" {
		t.Fatalf("both empty: want empty, got %q", got)
	}
}

// TestReconcileReadyAfterStartupTimeout 验证启动超时后进程实际就绪时，
// reconcile 恢复就绪并放行等待者（readyCh 关闭、基址可用）。
func TestReconcileReadyAfterStartupTimeout(t *testing.T) {
	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"coding-model": {Mode: config.ModeCoding, Command: "sleep 30", ReadinessURL: readinessURLFor(freePort(t))},
		},
	}
	sw := config.SwitchConfig{DrainTimeout: time.Millisecond, KillTimeout: time.Millisecond, StartupTimeout: 300 * time.Millisecond}
	s := New(cfg, time.Hour, sw, &http.Client{})
	// 先让 probe 一直失败，触发启动超时。
	s.SetProbe(func(context.Context, string) bool { return false })
	ctx := context.Background()

	if _, err := s.EnsureModel(ctx, "coding-model"); err == nil {
		t.Fatal("expected startup timeout error")
	}
	s.mu.Lock()
	notReady := !s.procs["coding-model"].readyOK
	s.mu.Unlock()
	if !notReady {
		t.Fatal("expected not ready after startup timeout")
	}
	if s.BaseURLFor("coding-model") != "" {
		t.Fatal("expected empty BaseURLFor before ready")
	}

	// 进程实际就绪后，reconcile 应恢复就绪并放行等待者。
	s.SetProbe(func(context.Context, string) bool { return true })
	s.reconcile(ctx)

	s.mu.Lock()
	readyNow := s.procs["coding-model"].readyOK
	s.mu.Unlock()
	if !readyNow {
		t.Fatal("expected ready after reconcile")
	}
	if got := s.BaseURLFor("coding-model"); got != apiBaseFromReadiness(cfg.Entry("coding-model").ReadinessURL) {
		t.Fatalf("unexpected BaseURLFor: %q", got)
	}
	select {
	case <-s.procs["coding-model"].readyCh:
	default:
		t.Fatal("expected readyCh to be closed after reconcile")
	}
	s.Shutdown()
}

func TestWaitReadySendsAuthorization(t *testing.T) {
	var gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"coding-model": {Mode: config.ModeCoding, Command: "", ReadinessURL: server.URL},
		},
	}
	sw := config.SwitchConfig{DrainTimeout: time.Millisecond, KillTimeout: time.Millisecond, StartupTimeout: time.Second}
	s := New(cfg, time.Hour, sw, server.Client())

	if err := s.waitReady(context.Background(), "", server.URL, "secret-token", time.Second, false); err != nil {
		t.Fatalf("waitReady: %v", err)
	}
	if gotAuth != "Bearer secret-token" {
		t.Fatalf("expected Authorization header %q, got %q", "Bearer secret-token", gotAuth)
	}
}

func TestAPIBaseFromReadiness(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080/v1"},
		{"http://127.0.0.1:8080/", "http://127.0.0.1:8080/v1"},
		{"http://127.0.0.1:8080/health", "http://127.0.0.1:8080/v1"},
		{"http://127.0.0.1:8080/v1/models", "http://127.0.0.1:8080/v1"},
		{"https://example.com:8443/v1/chat/completions", "https://example.com:8443/v1"},
		{"", ""},
		{"not a url", ""},
	}
	for _, c := range cases {
		if got := apiBaseFromReadiness(c.in); got != c.want {
			t.Errorf("apiBaseFromReadiness(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestMarkSlotReadyConcurrent 验证并发对同一槽位调用 markSlotReady 不应 panic
// （double-close 防护）。
func TestMarkSlotReadyConcurrent(t *testing.T) {
	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"coding-model": {Mode: config.ModeCoding, Command: "sleep 30", ReadinessURL: readinessURLFor(freePort(t))},
		},
	}
	sw := config.SwitchConfig{DrainTimeout: time.Millisecond, KillTimeout: time.Millisecond, StartupTimeout: time.Second}
	s := New(cfg, time.Hour, sw, &http.Client{})

	ch := make(chan struct{})
	s.mu.Lock()
	s.procs = map[string]*procSlot{"coding-model": {readyCh: ch}}
	s.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.markSlotReady("coding-model")
		}()
	}
	wg.Wait()
	select {
	case <-ch:
	default:
		t.Fatal("expected channel to be closed")
	}
}

// TestMarkSlotReadyReusesRestartChannel 验证成员重启复用新 channel 时，关闭只作用于
// 当前 channel，旧 channel 不受影响。
func TestMarkSlotReadyReusesRestartChannel(t *testing.T) {
	s := newTestScheduler(t, time.Hour)
	stale := make(chan struct{})

	s.mu.Lock()
	s.procs = map[string]*procSlot{"bg-model": {readyCh: stale}}
	s.mu.Unlock()

	// 模拟 restartMember：换成新 channel 并重置关闭标志。
	cur := make(chan struct{})
	s.mu.Lock()
	s.procs["bg-model"].readyCh = cur
	s.procs["bg-model"].readyChClosed = false
	s.mu.Unlock()

	// 当前 channel 正常关闭，且重复调用安全；stale channel 不受影响。
	s.markSlotReady("bg-model")
	s.markSlotReady("bg-model")
	select {
	case <-cur:
	default:
		t.Fatal("current ready channel must be closed")
	}
	select {
	case <-stale:
		t.Fatal("stale channel must not be closed")
	default:
	}
}

// waitSwitchInflight 轮询等待在途切换登记的目标描述（background 组为 "group"，
// coding 为模型 ID）。

// TestLocalNodesStableOrder 回归：LocalNodes 内部按 ModelID 排序。历史上它直接
// 返回 map 迭代的随机顺序，池同步用「按序拼接的签名」判断入池成员是否变化——
// 两个就绪成员下签名每秒在两种顺序间抖动，触发 balancer 反复 Update 并打印池日志。
// 修复后反复调用必须返回同一稳定顺序。
func TestLocalNodesStableOrder(t *testing.T) {
	s := newResidentTestScheduler(t, time.Hour)
	ctx := context.Background()
	if err := s.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	// 等两个 background 成员都就绪。
	deadline := time.Now().Add(2 * time.Second)
	for {
		nodes := s.LocalNodes()
		if len(nodes) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("LocalNodes = %d, want 2 ready background nodes", len(nodes))
		}
		time.Sleep(10 * time.Millisecond)
	}
	first := s.LocalNodes()
	got := make([]string, 0, len(first))
	for _, n := range first {
		got = append(got, n.ModelID)
	}
	// 期望顺序：字典序 [bg-model, resident-model]。
	if len(got) != 2 || got[0] != "bg-model" || got[1] != "resident-model" {
		t.Fatalf("LocalNodes order = %v, want [bg-model resident-model]", got)
	}
	// 反复调用 200 次，顺序必须恒定（map 迭代随机顺序会在两种排列间抖动）。
	for i := 0; i < 200; i++ {
		nodes := s.LocalNodes()
		if len(nodes) != 2 || nodes[0].ModelID != "bg-model" || nodes[1].ModelID != "resident-model" {
			t.Fatalf("iteration %d: LocalNodes order unstable = %v", i, nodes)
		}
	}
}
