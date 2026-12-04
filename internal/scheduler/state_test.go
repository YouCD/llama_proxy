package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"llama_proxy/internal/config"
)

// deadPID 返回一个确定已死的进程 PID（拉起短命进程后回收），
// 用于手工构造状态文件里的"保留进程已退出"快照。
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Kill()
	_, _ = cmd.Process.Wait()
	for pidAlive(pid) {
		time.Sleep(10 * time.Millisecond)
	}
	return pid
}

// writeStateFile 手工构造状态文件（精确控制 PID 快照，绕过 saveState 的实时解析）。
func writeStateFile(t *testing.T, path string, st *persistedState) {
	t.Helper()
	st.Version = stateVersion
	data, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write state file: %v", err)
	}
}

// fastSwitch 测试用切换时序：所有等待窗口压到最小。
func fastSwitch() config.SwitchConfig {
	return config.SwitchConfig{DrainTimeout: time.Millisecond, KillTimeout: 500 * time.Millisecond, StartupTimeout: 300 * time.Millisecond}
}

// TestRestartRestoresCodingState 回归（生产事故）：重启前处于 coding 态时，
// coding 实例与 background 副本共用端口与模型 ID（如 vLLM TP2 的 coding 实例与
// llama.cpp background 副本都在 8000 端口服务 qwen3.8-27b-coder390）。旧逻辑的
// tryAdopt 只按模型 ID 校验，会把存活的 coding 实例误当 background 副本接管，
// 随后拉起的同组 background 成员因显存被 coding 实例占满而 OOM 崩溃循环。
// 新逻辑：coding 态退出持久化状态，重启后接管 coding 进程直接恢复 coding 态，
// 不拉 background 组。
func TestRestartRestoresCodingState(t *testing.T) {
	baseCoding := modelsServer(t, "coder") // coding 实例（占端口的长驻服务）
	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"coder": {
				Mode:         config.ModeCoding,
				ReadinessURL: baseCoding + "/v1/models",
				Model:        "coder",
			},
			// background 副本与 coding 实例同端口、同模型 ID（生产布局）。
			"coder-8000": {
				Mode:         config.ModeBackground,
				ReadinessURL: baseCoding + "/v1/models",
				Model:        "coder",
				Autostart:    true,
			},
			// 同组另一个 background 成员：旧逻辑重启后会拉起它并 OOM（生产事故点）。
			"coder-8001": {
				Mode:         config.ModeBackground,
				Command:      sleepCommand,
				ReadinessURL: "http://127.0.0.1:1/v1/models", // 死端口：sleep 进程永不监听
				Autostart:    true,
			},
		},
	}
	sw := fastSwitch()
	stateFile := filepath.Join(t.TempDir(), "scheduler.state.json")
	ctx := context.Background()

	// 第一次运行：进入 coding 态后退出（保留进程）。
	s1 := New(cfg, time.Hour, sw, &http.Client{})
	s1.SetKeepOnShutdown(true)
	s1.SetStateFile(stateFile)
	if _, err := s1.switchTo(ctx, []string{"coder"}, config.ModeCoding); err != nil {
		t.Fatalf("first run switch to coding: %v", err)
	}
	s1.Shutdown()

	st := &persistedState{}
	data, err := os.ReadFile(stateFile)
	if err != nil {
		t.Fatalf("state file not persisted: %v", err)
	}
	if err := json.Unmarshal(data, st); err != nil || st.CodingModel != "coder" {
		t.Fatalf("state file coding model = %q, want coder: %v", st.CodingModel, err)
	}

	// 第二次运行：重启。
	s2 := New(cfg, time.Hour, sw, &http.Client{})
	s2.SetKeepOnShutdown(true)
	s2.SetStateFile(stateFile)
	if err := s2.Start(ctx); err != nil {
		t.Fatalf("restart after coding state: %v", err)
	}
	s2.mu.Lock()
	codingModel := s2.codingModel
	coderSlot := s2.procs["coder"]
	_, has8001 := s2.procs["coder-8001"]
	_, has8000 := s2.procs["coder-8000"]
	s2.mu.Unlock()
	if codingModel != "coder" {
		t.Fatalf("codingModel after restart = %q, want coder (coding state must be restored)", codingModel)
	}
	if coderSlot == nil || !coderSlot.readyOK || coderSlot.cmd != nil {
		t.Fatalf("coding slot not adopted from kept process: %+v", coderSlot)
	}
	if has8001 {
		t.Fatal("background group member coder-8001 was started after restart from coding state; it must stay stopped (pre-restart state)")
	}
	if has8000 {
		// background 副本在 coding 态本就不运行；即使幸存接管也不得把 coding 实例
		// 冒充为它（此断言由 codingModel + coder 槽位接管共同保证）。
		t.Log("note: coder-8000 slot present (surviving pure-CPU member), acceptable")
	}
	if _, err := os.Stat(stateFile); !os.IsNotExist(err) {
		t.Fatalf("state file must be consumed after successful restart, stat err=%v", err)
	}
}

// TestRestartRestoresBackgroundState 回归：重启前是 background 组态时，重启后保留的
// 成员按 PID 接管（不重新加载），不进入 coding 态。
func TestRestartRestoresBackgroundState(t *testing.T) {
	baseA := modelsServer(t, "model-a")
	baseB := modelsServer(t, "model-b")
	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"model-a-8000": {Mode: config.ModeBackground, ReadinessURL: baseA + "/v1/models", Model: "model-a", Autostart: true},
			"model-b-8001": {Mode: config.ModeBackground, ReadinessURL: baseB + "/v1/models", Model: "model-b", Autostart: true},
		},
	}
	sw := fastSwitch()
	stateFile := filepath.Join(t.TempDir(), "scheduler.state.json")
	ctx := context.Background()

	s1 := New(cfg, time.Hour, sw, &http.Client{})
	s1.SetKeepOnShutdown(true)
	s1.SetStateFile(stateFile)
	if err := s1.Start(ctx); err != nil {
		t.Fatalf("first run start: %v", err)
	}
	s1.Shutdown()

	s2 := New(cfg, time.Hour, sw, &http.Client{})
	s2.SetKeepOnShutdown(true)
	s2.SetStateFile(stateFile)
	if err := s2.Start(ctx); err != nil {
		t.Fatalf("restart after background state: %v", err)
	}
	s2.mu.Lock()
	codingModel := s2.codingModel
	var adopted int
	for _, id := range []string{"model-a-8000", "model-b-8001"} {
		sl := s2.procs[id]
		if sl == nil || sl.cmd != nil || !sl.readyOK {
			t.Fatalf("%s not adopted from kept process after restart: %+v", id, sl)
		}
		adopted++
	}
	s2.mu.Unlock()
	if codingModel != "" {
		t.Fatalf("codingModel after background-state restart = %q, want empty", codingModel)
	}
	if adopted != 2 {
		t.Fatalf("adopted %d members, want 2", adopted)
	}
	if _, err := os.Stat(stateFile); !os.IsNotExist(err) {
		t.Fatalf("state file must be consumed after successful restart, stat err=%v", err)
	}
}

// TestRestartCodingFallsBackWhenProcessDead 重启前是 coding 态但 coding 进程在代理
// 停止期间已死：回退到默认 background 组（与"coding 进程死亡即切回"的既有语义一致），
// 不恢复 coding 态。
func TestRestartCodingFallsBackWhenProcessDead(t *testing.T) {
	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"coder": {
				Mode:         config.ModeCoding,
				ReadinessURL: "http://127.0.0.1:1/v1/models", // 无服务：coding 进程已死
			},
			"bg-8000": {
				Mode:         config.ModeBackground,
				Command:      sleepCommand,
				ReadinessURL: "http://127.0.0.1:1/v1/models",
				Autostart:    true,
			},
		},
	}
	sw := fastSwitch()
	stateFile := filepath.Join(t.TempDir(), "scheduler.state.json")
	writeStateFile(t, stateFile, &persistedState{
		CodingModel: "coder",
		Slots: map[string]persistedSlot{
			"coder": {ServerPID: deadPID(t), Ready: true},
		},
	})
	ctx := context.Background()
	s := New(cfg, time.Hour, sw, &http.Client{})
	s.SetStateFile(stateFile)

	err := s.Start(ctx)
	if err == nil {
		// sleep 桩永不就绪：Start 应因初始组加载超时返回错误（证明走了 background 回退路径）。
		t.Fatal("Start succeeded; expected background-group start (sleep stub never becomes ready)")
	}
	s.mu.Lock()
	codingModel := s.codingModel
	bgSlot := s.procs["bg-8000"]
	s.mu.Unlock()
	if codingModel != "" {
		t.Fatalf("codingModel = %q, want empty after fallback", codingModel)
	}
	if bgSlot == nil || bgSlot.cmd == nil {
		t.Fatal("background member was not started on fallback")
	}
	// 清理拉起的 sleep 进程。
	_ = bgSlot.cmd.Process.Kill()
	_, _ = bgSlot.cmd.Process.Wait()
}

// TestRestartAdoptionRejectsStranger 回归（生产事故的第二道防线）：background 态退出后，
// 保留成员进程已死，端口被一个服务相同模型 ID 的陌生进程占用（如手动拉起的 vLLM）。
// 仅按模型 ID 校验的旧逻辑会误接管；严格清单按 PID 校验必须拒绝接管、改拉新进程。
func TestRestartAdoptionRejectsStranger(t *testing.T) {
	base := modelsServer(t, "coder") // 陌生服务：与期望模型 ID 相同，但 PID 不是保留进程
	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"coder-8000": {
				Mode:         config.ModeBackground,
				Command:      sleepCommand,
				ReadinessURL: base + "/v1/models",
				Model:        "coder",
				Autostart:    true,
			},
		},
	}
	sw := fastSwitch()
	stateFile := filepath.Join(t.TempDir(), "scheduler.state.json")
	writeStateFile(t, stateFile, &persistedState{
		Slots: map[string]persistedSlot{
			"coder-8000": {ServerPID: deadPID(t), Ready: true}, // 保留进程已死
		},
	})
	ctx := context.Background()
	s := New(cfg, time.Hour, sw, &http.Client{})
	s.SetStateFile(stateFile)

	st := s.loadState()
	if st == nil {
		t.Fatal("loadState returned nil")
	}
	if s.restoreState(ctx, st) {
		t.Fatal("restoreState reported coding restoration for a background-state snapshot")
	}
	slot := s.launchSlot(ctx, "coder-8000")
	s.mu.Lock()
	started := slot.cmd != nil
	adopted := slot.cmd == nil && slot.readyOK
	s.mu.Unlock()
	if !started {
		t.Fatalf("stranger server was adopted (ready=%v); want refusal + fresh start", adopted)
	}
	_ = slot.cmd.Process.Kill()
	_, _ = slot.cmd.Process.Wait()
}

// TestRestartRestoresSleepingMember 重启前处于休眠的成员恢复为休眠槽位：
// 不拉进程、不探活等待，由直接请求唤醒。
func TestRestartRestoresSleepingMember(t *testing.T) {
	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"sleeper": {
				Mode:         config.ModeBackground,
				Command:      sleepCommand,
				ReadinessURL: "http://127.0.0.1:1/v1/models",
				Autostart:    true,
			},
		},
	}
	sw := fastSwitch()
	stateFile := filepath.Join(t.TempDir(), "scheduler.state.json")
	writeStateFile(t, stateFile, &persistedState{
		Slots: map[string]persistedSlot{
			"sleeper": {Sleeping: true},
		},
	})
	ctx := context.Background()
	s := New(cfg, time.Hour, sw, &http.Client{})
	s.SetStateFile(stateFile)

	if err := s.Start(ctx); err != nil {
		t.Fatalf("restart with sleeping member: %v", err)
	}
	s.mu.Lock()
	sl := s.procs["sleeper"]
	s.mu.Unlock()
	if sl == nil || !sl.sleeping || sl.cmd != nil || sl.readyOK {
		t.Fatalf("sleeping member not restored as sleeping slot: %+v", sl)
	}
}

// TestSaveStateRoundTrip saveState 持久化当前状态，loadState 读回：模式、租约锚点、
// 槽位 PID 快照一致。
func TestSaveStateRoundTrip(t *testing.T) {
	base := modelsServer(t, "model-x")
	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"model-x": {
				Mode:         config.ModeBackground,
				ReadinessURL: base + "/v1/models",
				Model:        "model-x",
				Autostart:    true,
			},
		},
	}
	sw := fastSwitch()
	stateFile := filepath.Join(t.TempDir(), "sub", "scheduler.state.json")
	ctx := context.Background()

	s := New(cfg, time.Hour, sw, &http.Client{})
	s.SetStateFile(stateFile)
	if err := s.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	anchor := time.Now().Add(-time.Minute)
	s.mu.Lock()
	s.lastCodingAt = anchor
	s.mu.Unlock()
	s.SaveStateForTest()

	loaded := s.LoadStateForTest()
	if loaded == nil {
		t.Fatal("loadState returned nil after saveState")
	}
	if loaded.CodingModel != "" {
		t.Fatalf("codingModel = %q, want empty (background state)", loaded.CodingModel)
	}
	rec, ok := loaded.Slots["model-x"]
	if !ok || !rec.Ready {
		t.Fatalf("slot snapshot = %+v, want ready model-x entry", rec)
	}
	wantPID := os.Getpid() // 测试内 httptest 服务由本进程持有端口
	if rec.ServerPID != wantPID {
		t.Fatalf("serverPID = %d, want %d (test process holds the port)", rec.ServerPID, wantPID)
	}
	if !loaded.LastCodingAt.Equal(anchor) {
		t.Fatalf("lastCodingAt = %v, want %v", loaded.LastCodingAt, anchor)
	}
	// 版本不兼容时忽略。
	if err := os.WriteFile(stateFile, []byte(`{"version":999}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := s.LoadStateForTest(); got != nil {
		t.Fatalf("incompatible state file must be ignored, got %+v", got)
	}
}

// 测试访问器：避免在测试里重复 s.mu 锁与导出。
func (s *Scheduler) SaveStateForTest()                 { s.saveState() }
func (s *Scheduler) LoadStateForTest() *persistedState { return s.loadState() }
