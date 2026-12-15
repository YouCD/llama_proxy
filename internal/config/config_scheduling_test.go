package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadYAMLConfigScheduling(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `
server:
  listen_addr: ":9091"
database:
  type: "sqlite"
  sqlite:
    path: "proxy.db"
backends:
  list:
    - name: "ext"
      url: "http://ext:8080"
      enabled: true
proxy: {}
scheduling:
  qwen3.8:
    mode: coding
    command: "llama-server -m coding.gguf --port 8080"
    readiness_url: "http://127.0.0.1:8080"
  qwen3.6:
    mode: background
    command: "llama-server -m bg.gguf --port 8080"
    readiness_url: "http://127.0.0.1:8080"
    autostart: true
    weight: 3
    tags: ["tool_call"]
  lease:
    coding_idle_timeout: 45m
  switch:
    drain_timeout: 15s
    kill_timeout: 20s
    startup_timeout: 200s
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load yaml config: %v", err)
	}

	if !cfg.HasScheduling() {
		t.Fatal("hasScheduling should be true")
	}
	coding := cfg.Scheduling.Entry("qwen3.8")
	if coding == nil || coding.Mode != ModeCoding || coding.Command != "llama-server -m coding.gguf --port 8080" {
		t.Fatalf("coding entry=%+v", coding)
	}
	bg := cfg.Scheduling.Entry("qwen3.6")
	if bg == nil || bg.Mode != ModeBackground || bg.ReadinessURL != "http://127.0.0.1:8080" || bg.Weight != 3 || !bg.EffectiveTags()["tool_call"] {
		t.Fatalf("background entry=%+v", bg)
	}
	group := cfg.Scheduling.DefaultBackgroundGroup()
	if len(group) != 1 || group[0] != "qwen3.6" {
		t.Fatalf("autostart group=%v, want [qwen3.6]", group)
	}
	if cfg.Scheduling.Lease.CodingIdleTimeout != 45*time.Minute {
		t.Fatalf("idle timeout=%v", cfg.Scheduling.Lease.CodingIdleTimeout)
	}
	if cfg.Scheduling.Switch.DrainTimeout != 15*time.Second || cfg.Scheduling.Switch.KillTimeout != 20*time.Second || cfg.Scheduling.Switch.StartupTimeout != 200*time.Second {
		t.Fatalf("switch=%+v", cfg.Scheduling.Switch)
	}
}

func TestLoadYAMLConfigNoSchedulingDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := "server: {}\ndatabase: {}\nbackends: {}\nproxy: {}\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load yaml config: %v", err)
	}
	if cfg.HasScheduling() {
		t.Fatal("hasScheduling should be false without scheduling config")
	}
	if cfg.Scheduling != nil {
		t.Fatal("scheduling should be nil without scheduling config")
	}
}

func TestLoadYAMLConfigSchedulingDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	content := `
server: {}
database: {}
backends: {}
proxy: {}
scheduling:
  coding-model:
    mode: coding
    command: "llama-server -m coding.gguf"
    readiness_url: "http://127.0.0.1:8080"
  bg-model:
    mode: background
    command: "llama-server -m bg.gguf"
    readiness_url: "http://127.0.0.1:8080"
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load yaml config: %v", err)
	}
	if !cfg.HasScheduling() {
		t.Fatal("hasScheduling should be true")
	}
	if cfg.Scheduling.Entry("coding-model") == nil || cfg.Scheduling.Entry("bg-model") == nil {
		t.Fatalf("entries=%v", cfg.Scheduling.Models)
	}
	if e := cfg.Scheduling.Entry("bg-model"); e.Weight != 1 {
		t.Fatalf("default weight=%d, want 1", e.Weight)
	}
	if cfg.Scheduling.Lease.CodingIdleTimeout != 30*time.Minute {
		t.Fatalf("default idle timeout=%v", cfg.Scheduling.Lease.CodingIdleTimeout)
	}
	if cfg.Scheduling.Switch.DrainTimeout != 10*time.Second || cfg.Scheduling.Switch.KillTimeout != 10*time.Second || cfg.Scheduling.Switch.StartupTimeout != 120*time.Second {
		t.Fatalf("default switch=%+v", cfg.Scheduling.Switch)
	}
}

// TestLoadYAMLConfigSchedulingIncludes 验证 scheduling.models_file 多文件包含：
// 与内联条目合并、条目 key 小写化、GPU 归一化、保留 key 拒绝。
func TestLoadYAMLConfigSchedulingIncludes(t *testing.T) {
	dir := t.TempDir()
	writeInclude(t, dir, "models/coding.yaml", `Qwen3.8-Test:
  mode: coding
  command: "/bin/llama-server -m /x.gguf"
  readiness_url: "http://127.0.0.1:8080/v1/models"
`)
	writeInclude(t, dir, "models/background.yaml", `bg-model:
  mode: background
  command: "/bin/llama-server -m /y.gguf"
  readiness_url: "http://127.0.0.1:8081/v1/models"
  autostart: true
  gpu: cuda1
`)
	path := writeInline(t, dir, `scheduling:
  inline-model:
    mode: background
    command: "/bin/llama-server -m /z.gguf"
    readiness_url: "http://127.0.0.1:8082/v1/models"
  models_file:
    - "models/coding.yaml"
    - "models/background.yaml"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Scheduling.Models) != 3 {
		t.Fatalf("models=%d, want 3", len(cfg.Scheduling.Models))
	}
	// 包含文件条目 key 小写化（与内联条目一致）。
	c, ok := cfg.Scheduling.Models["qwen3.8-test"]
	if !ok || c.Mode != "coding" {
		t.Fatalf("qwen3.8-test missing or mode=%v", c.Mode)
	}
	// GPU 声明归一化为大写。
	bg := cfg.Scheduling.Models["bg-model"]
	if bg.GPU != "CUDA1" || !bg.Autostart {
		t.Fatalf("bg-model=%+v", bg)
	}
	if !cfg.HasScheduling() {
		t.Fatal("HasScheduling should be true")
	}
	// 启动集只含内联之外的 autostart 成员。
	group := cfg.Scheduling.DefaultBackgroundGroup()
	if len(group) != 1 || group[0] != "bg-model" {
		t.Fatalf("default group=%v", group)
	}
	// 包含文件登记。
	ext := cfg.ExternalFiles()
	if len(ext) != 2 || ext[0] != filepath.Join(dir, "models/coding.yaml") || ext[1] != filepath.Join(dir, "models/background.yaml") {
		t.Fatalf("external files=%v", ext)
	}
}

func TestLoadYAMLConfigSchedulingIncludeErrors(t *testing.T) {
	dir := t.TempDir()
	valid := `  mode: background
  command: "/bin/llama-server -m /x.gguf"
  readiness_url: "http://127.0.0.1:8080/v1/models"
`
	// 文件缺失。
	if _, err := Load(writeInline(t, dir, "scheduling:\n  models_file:\n    - \"missing.yaml\"\n")); err == nil {
		t.Fatal("expected error for missing include file")
	}
	// 文件内容不是映射。
	writeInclude(t, dir, "notmap.yaml", "- a\n- b\n")
	if _, err := Load(writeInline(t, dir, "scheduling:\n  models_file:\n    - \"notmap.yaml\"\n")); err == nil {
		t.Fatal("expected error for non-map include file")
	}
	// 保留 key 误用。
	writeInclude(t, dir, "reserved.yaml", "lease:\n"+valid)
	if _, err := Load(writeInline(t, dir, "scheduling:\n  models_file:\n    - \"reserved.yaml\"\n")); err == nil {
		t.Fatal("expected error for reserved key in include file")
	}
	// 与内联条目模型 ID 重复（大小写不敏感）。
	writeInclude(t, dir, "dupid.yaml", "Inline-Model:\n"+valid)
	if _, err := Load(writeInline(t, dir, "scheduling:\n  inline-model:\n"+valid+"\n  models_file:\n    - \"dupid.yaml\"\n")); err == nil {
		t.Fatal("expected error for duplicate model id (case-insensitive)")
	}
}

// TestLoadYAMLConfigStateFile 回归：scheduling.state_file 是保留 key，
// 配置后不得被误当作模型条目解码。
func TestLoadYAMLConfigStateFile(t *testing.T) {
	dir := t.TempDir()
	path := writeInline(t, dir, `scheduling:
  m1:
    mode: background
    command: "/bin/llama-server -m /x.gguf"
    readiness_url: "http://127.0.0.1:8080/v1/models"
  state_file: "./data/scheduler.state.json"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Scheduling.StateFile != "./data/scheduler.state.json" {
		t.Fatalf("state_file=%q", cfg.Scheduling.StateFile)
	}
	if len(cfg.Scheduling.Models) != 1 {
		t.Fatalf("models=%d, want 1", len(cfg.Scheduling.Models))
	}
}

func TestLoadYAMLConfigGlobalLogDir(t *testing.T) {
	dir := t.TempDir()
	path := writeInline(t, dir, `scheduling:
  m1:
    mode: background
    command: "/bin/llama-server -m /x.gguf"
    readiness_url: "http://127.0.0.1:8080/v1/models"
  log_dir: "./data/logs"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Scheduling.LogDir != "./data/logs" {
		t.Fatalf("log_dir=%q", cfg.Scheduling.LogDir)
	}
	if len(cfg.Scheduling.Models) != 1 {
		t.Fatalf("models=%d, want 1（log_dir 是保留 key，不得被当作模型条目）", len(cfg.Scheduling.Models))
	}
	if _, ok := cfg.Scheduling.Models["log_dir"]; ok {
		t.Fatal("log_dir should not appear as a model entry")
	}
}

// TestLoadYAMLConfigSchedulingServedModels 验证 served_models 的解码/归一化与解析：
// 一个进程可额外服务多个模型 ID（vLLM base + LoRA），key 优先命中，别名走 served_models。
func TestLoadYAMLConfigSchedulingServedModels(t *testing.T) {
	dir := t.TempDir()
	path := writeInline(t, dir, `scheduling:
  qwen3-base:
    mode: background
    command: "vllm serve base.gguf --lora-modules qwen-lora=/x"
    readiness_url: "http://127.0.0.1:8080/v1/models"
    served_models: [" qwen-lora ", "qwen-lora", ""]
  other:
    mode: coding
    command: "vllm serve other"
    readiness_url: "http://127.0.0.1:8081"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	e := cfg.Scheduling.Models["qwen3-base"]
	if len(e.ServedModels) != 1 || e.ServedModels[0] != "qwen-lora" {
		t.Fatalf("served_models=%v, want [qwen-lora]（trim + 去重 + 去空）", e.ServedModels)
	}
	if key, entry, ok := cfg.Scheduling.ResolveModel("qwen-lora"); !ok || key != "qwen3-base" || entry == nil {
		t.Fatalf("resolve lora: key=%q entry=%v ok=%v", key, entry, ok)
	}
	if key, _, ok := cfg.Scheduling.ResolveModel(" qwen3-base "); !ok || key != "qwen3-base" {
		t.Fatalf("resolve key: key=%q ok=%v", key, ok)
	}
	if _, _, ok := cfg.Scheduling.ResolveModel("nope"); ok {
		t.Fatal("unknown model should not resolve")
	}
}

// TestLoadYAMLConfigSchedulingSharedBaseCoding 验证两个 coding 条目共享同一 base
// served 模型 ID（vLLM LoRA 场景）：互斥运行故允许，ResolveModels 返回全部候选。
func TestLoadYAMLConfigSchedulingSharedBaseCoding(t *testing.T) {
	dir := t.TempDir()
	path := writeInline(t, dir, `scheduling:
  qwen4-35b-a3b-dealignai:
    mode: coding
    command: "vllm serve base --lora-modules qwen4-35b-a3b-dealignai=/x"
    readiness_url: "http://127.0.0.1:8002/v1/models"
    served_models: ["qwen4-35b-a3b"]
  qwen4-35b-a3b-omp:
    mode: coding
    command: "vllm serve base --lora-modules qwen4-35b-a3b-omp=/y"
    readiness_url: "http://127.0.0.1:8002/v1/models"
    served_models: ["qwen4-35b-a3b"]
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	keys := cfg.Scheduling.ResolveModels("qwen4-35b-a3b")
	if len(keys) != 2 || keys[0] != "qwen4-35b-a3b-dealignai" || keys[1] != "qwen4-35b-a3b-omp" {
		t.Fatalf("ResolveModels=%v, want both coding entries sorted", keys)
	}
	if k, _, ok := cfg.Scheduling.ResolveModel("qwen4-35b-a3b"); !ok || k != "qwen4-35b-a3b-dealignai" {
		t.Fatalf("ResolveModel=%q ok=%v, want first sorted", k, ok)
	}
	if k, _, ok := cfg.Scheduling.ResolveModel("qwen4-35b-a3b-omp"); !ok || k != "qwen4-35b-a3b-omp" {
		t.Fatalf("ResolveModel(omp)=%q ok=%v", k, ok)
	}
}
