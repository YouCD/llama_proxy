package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"llama_proxy/internal/config"
)

// newSwitchTestServer 装配带两个调度模型（background + coding）的测试 Server。
func newSwitchTestServer(t *testing.T) *Server {
	t.Helper()
	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"bg-model": {
				Mode:         config.ModeBackground,
				Command:      "sleep 3600",
				ReadinessURL: "http://127.0.0.1:1/v1/models",
				Autostart:    true,
			},
			"coding-m": {
				Mode:         config.ModeCoding,
				Command:      "sleep 3600",
				ReadinessURL: "http://127.0.0.1:2/v1/models",
			},
		},
		Lease:  config.LeaseConfig{CodingIdleTimeout: time.Hour},
		Switch: config.SwitchConfig{DrainTimeout: time.Millisecond, KillTimeout: time.Millisecond, StartupTimeout: 2 * time.Second},
	}
	return newPoolTestServer(t, cfg, nil, "wrr")
}

func doSwitch(t *testing.T, proxyURL, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, proxyURL+"/_proxy/scheduler/switch", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("switch request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("decode switch response: %v", err)
	}
	return resp.StatusCode, out
}

func TestSchedulerSwitchDisabled(t *testing.T) {
	svc, _, cleanup := newTestServer(t, "http://example.invalid")
	defer cleanup()
	proxy := httptest.NewServer(svc)
	defer proxy.Close()

	code, _ := doSwitch(t, proxy.URL, `{"model":"x"}`)
	if code != http.StatusNotFound {
		t.Fatalf("disabled scheduler switch = %d, want 404", code)
	}
}

func TestSchedulerSwitchValidation(t *testing.T) {
	svc := newSwitchTestServer(t)
	proxy := httptest.NewServer(svc)
	defer proxy.Close()

	if code, _ := doSwitch(t, proxy.URL, `{"model":"unknown-model"}`); code != http.StatusBadRequest {
		t.Fatalf("unknown model = %d, want 400", code)
	}
	if code, _ := doSwitch(t, proxy.URL, `{}`); code != http.StatusBadRequest {
		t.Fatalf("empty body = %d, want 400", code)
	}
}

func TestSchedulerSwitchStatusList(t *testing.T) {
	svc := newSwitchTestServer(t)
	proxy := httptest.NewServer(svc)
	defer proxy.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, proxy.URL+"/_proxy/scheduler", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get scheduler: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var status map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
		t.Fatalf("decode scheduler: %v", err)
	}
	models, _ := status["models"].([]any)
	if len(models) != 2 {
		t.Fatalf("models = %v, want 2 entries", status["models"])
	}
}

func TestSchedulerSwitchToCoding(t *testing.T) {
	svc := newSwitchTestServer(t)
	proxy := httptest.NewServer(svc)
	defer proxy.Close()

	code, out := doSwitch(t, proxy.URL, `{"model":"coding-m"}`)
	if code != http.StatusAccepted {
		t.Fatalf("coding switch = %d (%v), want 202", code, out)
	}
	if out["status"] != "switching" {
		t.Fatalf("status = %v, want switching", out["status"])
	}
	// 假 probe 立即就绪：轮询等待调度器加载完成。
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap := svc.scheduler.Snapshot()
		ready := false
		for _, m := range snap.Models {
			if m.ID == "coding-m" {
				ready = m.Ready
			}
		}
		if snap.CodingModel == "coding-m" {
			if !ready {
				t.Fatalf("coding-m switched but not ready")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for coding-m, coding_model=%q", snap.CodingModel)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestSchedulerSwitchBackgroundSkippedWhenCodingLeaseActive(t *testing.T) {
	svc := newSwitchTestServer(t)
	proxy := httptest.NewServer(svc)
	defer proxy.Close()

	// 先切到 coding 模型（进程运行中），再续期 coding 租约：租约内的
	// background 切换不得打断正在使用的 coding 进程。coding 进程已退出时
	// 租约不再保护（无进程可保护），background 切换照常执行（恢复路径）。
	code, out := doSwitch(t, proxy.URL, `{"model":"coding-m"}`)
	if code != http.StatusAccepted {
		t.Fatalf("coding switch = %d (%v), want 202", code, out)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap := svc.scheduler.Snapshot()
		if snap.CodingModel == "coding-m" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for coding-m, coding_model=%q", snap.CodingModel)
		}
		time.Sleep(20 * time.Millisecond)
	}
	svc.scheduler.TouchCoding()
	code, out = doSwitch(t, proxy.URL, `{"model":"bg-model"}`)
	if code != http.StatusOK {
		t.Fatalf("background switch with active lease = %d, want 200", code)
	}
	if out["status"] != "skipped" {
		t.Fatalf("status = %v, want skipped", out["status"])
	}
}

// 校验 EnsureModel 对未配置模型返回错误（经端点外路径的防御性检查）。
func TestSchedulerSwitchUnknownModelError(t *testing.T) {
	svc := newSwitchTestServer(t)
	if _, err := svc.scheduler.EnsureModel(context.Background(), "nope"); err == nil {
		t.Fatal("EnsureModel(unknown) = nil error, want error")
	}
}

// TestSchedulerStatusIgnoresEvictedSleepingMember 验证：常驻组成员被同卡换入的其他
// 模型驱逐（计划内休眠）后，background 整体就绪不应永久停在 false（面板会一直显示
// “加载中”），且被驱逐成员不再携带进行中的加载计时（load_started_at）。
func TestSchedulerStatusIgnoresEvictedSleepingMember(t *testing.T) {
	cfg := &config.SchedulingConfig{
		Models: map[string]config.ProcessConfig{
			"bg-a": {
				Mode:         config.ModeBackground,
				Command:      "sleep 3600",
				ReadinessURL: "http://127.0.0.1:1/v1/models",
				Autostart:    true,
				GPU:          "CUDA1",
			},
			"bg-ondemand": {
				Mode:         config.ModeBackground,
				Command:      "sleep 3600",
				ReadinessURL: "http://127.0.0.1:2/v1/models",
				GPU:          "CUDA1",
			},
		},
		Lease:  config.LeaseConfig{CodingIdleTimeout: time.Hour},
		Switch: config.SwitchConfig{DrainTimeout: time.Millisecond, KillTimeout: time.Millisecond, StartupTimeout: 2 * time.Second},
	}
	svc := newPoolTestServer(t, cfg, nil, "wrr")
	if ready := svc.schedulerStatus()["ready"]; ready != true {
		t.Fatalf("ready = %v after initial group load, want true", ready)
	}

	// 同卡按需模型换入：bg-a 被驱逐（计划内休眠）。
	ctx := context.Background()
	ch, err := svc.scheduler.EnsureModel(ctx, "bg-ondemand")
	if err != nil {
		t.Fatalf("ensure on-demand: %v", err)
	}
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("on-demand model did not become ready")
	}

	status := svc.schedulerStatus()
	if ready := status["ready"]; ready != true {
		t.Fatalf("ready = %v after in-group member evicted, want true (计划内换出不是加载中)", ready)
	}
	models, ok := status["models"].([]map[string]any)
	if !ok {
		t.Fatalf("models = %v, want []map[string]any", status["models"])
	}
	for _, raw := range models {
		if raw["id"] != "bg-a" {
			continue
		}
		if raw["sleeping"] != true {
			t.Fatalf("bg-a sleeping = %v, want true after eviction", raw["sleeping"])
		}
		if raw["load_started_at"] != nil {
			t.Fatalf("bg-a load_started_at = %v, want nil (被驱逐不是加载中)", raw["load_started_at"])
		}
	}
}
