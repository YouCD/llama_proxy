package config

import (
	"strings"
	"testing"
)

// TestLoadYAMLConfigSchedulingValidation 验证调度启动校验：缺 mode / 非法 mode /
// 缺 readiness_url 时报错；后端 name 与模型 ID（key）重复或与 llama_proxy
// 冲突时报错；autostart 配在 coding 条目上时报错；保留 key 用作模型 ID 时报错；
// gpu 仲裁（resident 独占、启动集内同卡）报错。
func TestLoadYAMLConfigSchedulingValidation(t *testing.T) {
	writeAndLoad := func(content string) error {
		return LoadYAMLForTest(t, content)
	}

	// 缺 mode
	err := writeAndLoad(`
scheduling:
  coding-model:
    command: "llama-server -m coding.gguf"
    readiness_url: "http://127.0.0.1:8080"
`)
	if err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("expected missing-mode error, got %v", err)
	}

	// 非法 mode
	err = writeAndLoad(`
scheduling:
  coding-model:
    mode: "hybrid"
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
`)
	if err == nil || !strings.Contains(err.Error(), "mode") {
		t.Fatalf("expected invalid-mode error, got %v", err)
	}

	// 缺 readiness_url
	err = writeAndLoad(`
scheduling:
  coding-model:
    mode: coding
    command: "llama-server -m coding.gguf"
`)
	if err == nil || !strings.Contains(err.Error(), "readiness_url") {
		t.Fatalf("expected missing readiness_url error, got %v", err)
	}

	// 后端 name 与 scheduling 条目 key 重复（两者都是客户端模型 ID）
	err = writeAndLoad(`
backends:
  list:
    - name: "qwen3.8"
      url: "http://gpu:8080"
      model: "deepseek-ai/qwen3.8"
scheduling:
  qwen3.8:
    mode: coding
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
`)
	if err == nil || !strings.Contains(err.Error(), "qwen3.8") || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("expected duplicate client model id error, got %v", err)
	}

	// 后端 name 与代理占位 ID 冲突
	err = writeAndLoad(`
backends:
  list:
    - name: "llama_proxy"
      url: "http://gpu:8080"
`)
	if err == nil || !strings.Contains(err.Error(), "llama_proxy") {
		t.Fatalf("expected proxy-id conflict error for backend name, got %v", err)
	}

	// 内联 name 重复
	err = writeAndLoad(`
backends:
  list:
    - name: "dup"
      url: "http://a:8080"
    - name: "dup"
      url: "http://b:8080"
`)
	if err == nil || !strings.Contains(err.Error(), "dup") || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("expected duplicate backend name error, got %v", err)
	}

	// 多个后端声明同一 model（同供应商不同 API key）：合法
	if err := writeAndLoad(`
backends:
  list:
    - name: "ms-a"
      url: "https://api-inference.modelscope.cn/v1"
      model: "deepseek-ai/DeepSeek-V4-Pro-0813"
      api_key: "ms-a"
    - name: "ms-b"
      url: "https://api-inference.modelscope.cn/v1"
      model: "deepseek-ai/DeepSeek-V4-Pro-0813"
      api_key: "ms-b"
`); err != nil {
		t.Fatalf("duplicate upstream model id across backends should be allowed, got %v", err)
	}

	// 模型 ID（key）与代理占位 ID 冲突
	err = writeAndLoad(`
scheduling:
  llama_proxy:
    mode: coding
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
`)
	if err == nil || !strings.Contains(err.Error(), "llama_proxy") {
		t.Fatalf("expected proxy-id conflict error, got %v", err)
	}

	// 两个 background 均未 autostart：合法（全部按需加载，启动时不拉起任何进程）
	if err := writeAndLoad(`
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
  bg-b:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8081"
`); err != nil {
		t.Fatalf("all-on-demand background should load, got %v", err)
	}

	// 多个 background 列入 autostart 启动集：合法，且多个 coding 也合法。
	// background 成员并行常驻必须各自不同端口；coding 互斥运行，可共用同一端口，
	// 也可与 background 成员共用端口（coding 运行期间 background 组已停止）。
	content := `
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    autostart: true
  bg-b:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8081"
    autostart: true
  code-a:
    mode: coding
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
  code-b:
    mode: coding
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
`
	if err := writeAndLoad(content); err != nil {
		t.Fatalf("multi coding/background with autostart should load, got %v", err)
	}

	// coding 条目与 backends.list 同 origin：报错（coding 运行时后端仍在服务）
	err = writeAndLoad(`
backends:
  list:
    - name: "local"
      url: "http://127.0.0.1:8080/v1"
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8081"
    autostart: true
  code-a:
    mode: coding
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080/v1/models"
`)
	if err == nil || !strings.Contains(err.Error(), "端口冲突") {
		t.Fatalf("expected coding/backend port collision, got %v", err)
	}

	// 非 autostart background 不在启动集：合法（按需加载，启动时不拉起）
	if err := writeAndLoad(`
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    autostart: true
  bg-b:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8081"
`); err != nil {
		t.Fatalf("non-autostart background should load (on-demand), got %v", err)
	}

	// autostart 配在 coding 模型上：报错（coding 永远按需）
	err = writeAndLoad(`
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
  code-a:
    mode: coding
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    autostart: true
`)
	if err == nil || !strings.Contains(err.Error(), "autostart") {
		t.Fatalf("expected autostart-on-coding error, got %v", err)
	}

	// 保留 key 用作模型 ID
	err = writeAndLoad(`
scheduling:
  lease:
    mode: coding
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
`)
	if err == nil || !strings.Contains(err.Error(), "保留 key") {
		t.Fatalf("expected reserved-key error, got %v", err)
	}

	// sleep_timeout 配在 coding 模型上：报错（仅支持 background）
	err = writeAndLoad(`
scheduling:
  code-a:
    mode: coding
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    sleep_timeout: 1h
`)
	if err == nil || !strings.Contains(err.Error(), "sleep_timeout 仅支持 background") {
		t.Fatalf("expected sleep_timeout-on-coding error, got %v", err)
	}

	// sleep_timeout 配在 background 但缺 no_pool：报错（池内成员闲置判定失真）
	err = writeAndLoad(`
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    sleep_timeout: 1h
    autostart: true
`)
	if err == nil || !strings.Contains(err.Error(), "no_pool") {
		t.Fatalf("expected sleep_timeout-without-no_pool error, got %v", err)
	}

	// sleep_timeout 配在 no_pool background 上：合法（专用模型闲置休眠）
	if err := writeAndLoad(`
scheduling:
  trans:
    mode: background
    no_pool: true
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    sleep_timeout: 30m
    autostart: true
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8081"
    autostart: true
`); err != nil {
		t.Fatalf("sleep_timeout with no_pool background should load, got %v", err)
	}

	// gpu 被 resident 独占：其他模型声明同一 gpu 报错
	err = writeAndLoad(`
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    resident: true
    gpu: "CUDA0"
    autostart: true
  bg-b:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8081"
    gpu: "CUDA0"
`)
	if err == nil || !strings.Contains(err.Error(), "独占") {
		t.Fatalf("expected gpu-resident-pin error, got %v", err)
	}

	// 两个 resident 声明同一 gpu：报错（bg-b 在组外 = 按需常驻，同样受 resident 独占约束）
	err = writeAndLoad(`
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    resident: true
    gpu: "CUDA1"
  bg-b:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8081"
    resident: true
    gpu: "cuda1"
    autostart: true
`)
	if err == nil || !strings.Contains(err.Error(), "独占") {
		t.Fatalf("expected two-residents-same-gpu error, got %v", err)
	}

	// 启动集（autostart）内两个成员声明同一 gpu：报错（启动时并行加载会抢同一张卡）
	err = writeAndLoad(`
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    gpu: "CUDA1"
    autostart: true
  bg-b:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8081"
    gpu: "CUDA1"
    autostart: true
`)
	if err == nil || !strings.Contains(err.Error(), "同一张卡") {
		t.Fatalf("expected startup-same-gpu error, got %v", err)
	}

	// autostart 成员与按需成员声明同一 gpu：合法（运行时互斥换入）
	if err := writeAndLoad(`
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    gpu: "CUDA1"
    autostart: true
  bg-b:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8081"
    gpu: "CUDA1"
`); err != nil {
		t.Fatalf("autostart/on-demand gpu sharing should load (runtime swap), got %v", err)
	}

	// 同 gpu 非 resident 模型共用端口：合法（运行时互斥，换入时先杀旧监听者）
	if err := writeAndLoad(`
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    gpu: "CUDA1"
  bg-b:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    gpu: "CUDA1"
    autostart: true
`); err != nil {
		t.Fatalf("same-gpu non-resident port sharing should load, got %v", err)
	}

	// 同 gpu 但一方 resident：共存——该组合已被 validateScheduling 的 resident 独占
	// 规则提前拦截（gpu 独占校验先于端口校验），不会走到端口冲突分支。

	// GPU 模型与无 GPU 模型共用端口：共存，端口冲突
	err = writeAndLoad(`
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    gpu: "CUDA1"
    autostart: true
  bg-b:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
`)
	if err == nil || !strings.Contains(err.Error(), "端口冲突") {
		t.Fatalf("expected gpu/cpu port collision, got %v", err)
	}
}
