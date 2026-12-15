package config

import (
	"strings"
	"testing"
)

// schedulingValidationCase 是单条调度配置校验用例：wantErr 非空时要求加载报错
// 且错误信息包含其中全部子串；wantErr 为空时要求加载成功。
type schedulingValidationCase struct {
	name    string
	content string
	wantErr []string
}

// TestLoadYAMLConfigSchedulingValidation 验证调度启动校验：缺 mode / 非法 mode /
// 缺 readiness_url 时报错；后端 name 与模型 ID（key）重复或与 llm_proxy
// 冲突时报错；autostart 配在 coding 条目上时报错；保留 key 用作模型 ID 时报错；
// gpu 仲裁（resident 独占、启动集内同卡）报错。
// schedulingValidationCases 是全部校验用例（包级变量：大表字面量放函数内会
// 推高 maintidx 的 Halstead 体积）。
var schedulingValidationCases = []schedulingValidationCase{
	{
		name: "缺 mode",
		content: `
scheduling:
  coding-model:
    command: "llama-server -m coding.gguf"
    readiness_url: "http://127.0.0.1:8080"
`,
		wantErr: []string{"mode"},
	},
	{
		name: "非法 mode",
		content: `
scheduling:
  coding-model:
    mode: "hybrid"
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
`,
		wantErr: []string{"mode"},
	},
	{
		name: "缺 readiness_url",
		content: `
scheduling:
  coding-model:
    mode: coding
    command: "llama-server -m coding.gguf"
`,
		wantErr: []string{"readiness_url"},
	},
	{
		// 后端 name 与 scheduling 条目 key 重复（两者都是客户端模型 ID）
		name: "后端 name 与调度 key 重复",
		content: `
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
`,
		wantErr: []string{"qwen3.8", "重复"},
	},
	{
		name: "后端 name 与代理占位 ID 冲突",
		content: `
backends:
  list:
    - name: "llm_proxy"
      url: "http://gpu:8080"
`,
		wantErr: []string{"llm_proxy"},
	},
	{
		name: "内联 name 重复",
		content: `
backends:
  list:
    - name: "dup"
      url: "http://a:8080"
    - name: "dup"
      url: "http://b:8080"
`,
		wantErr: []string{"dup", "重复"},
	},
	{
		// 多个后端声明同一 model（同供应商不同 API key）：合法
		name: "多后端同上游 model 合法",
		content: `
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
`,
	},
	{
		name: "模型 ID 与代理占位 ID 冲突",
		content: `
scheduling:
  llm_proxy:
    mode: coding
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
`,
		wantErr: []string{"llm_proxy"},
	},
	{
		// 两个 background 均未 autostart：合法（全部按需加载，启动时不拉起任何进程）
		name: "全按需 background 合法",
		content: `
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
  bg-b:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8081"
`,
	},
	{
		// 多个 background 列入 autostart 启动集：合法，且多个 coding 也合法。
		// background 成员并行常驻必须各自不同端口；coding 互斥运行，可共用同一端口，
		// 也可与 background 成员共用端口（coding 运行期间 background 组已停止）。
		name: "多 coding/background autostart 合法",
		content: `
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
`,
	},
	{
		// coding 条目与 backends.list 同 origin：报错（coding 运行时后端仍在服务）
		name: "coding 与后端端口冲突",
		content: `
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
`,
		wantErr: []string{"端口冲突"},
	},
	{
		// 非 autostart background 不在启动集：合法（按需加载，启动时不拉起）
		name: "非 autostart background 合法",
		content: `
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
`,
	},
	{
		name: "autostart 配在 coding 上报错",
		content: `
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
`,
		wantErr: []string{"autostart"},
	},
	{
		name: "保留 key 用作模型 ID 报错",
		content: `
scheduling:
  lease:
    mode: coding
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
`,
		wantErr: []string{"保留 key"},
	},
	{
		name: "sleep_timeout 配在 coding 上报错",
		content: `
scheduling:
  code-a:
    mode: coding
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    sleep_timeout: 1h
`,
		wantErr: []string{"sleep_timeout 仅支持 background"},
	},
	{
		// sleep_timeout 配在 background 但缺 no_pool：报错（池内成员闲置判定失真）
		name: "sleep_timeout 缺 no_pool 报错",
		content: `
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    sleep_timeout: 1h
    autostart: true
`,
		wantErr: []string{"no_pool"},
	},
	{
		// sleep_timeout 配在 no_pool background 上：合法（专用模型闲置休眠）
		name: "no_pool background 的 sleep_timeout 合法",
		content: `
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
`,
	},
	{
		name: "gpu 被 resident 独占时报错",
		content: `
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
`,
		wantErr: []string{"独占"},
	},
	{
		// 两个 resident 声明同一 gpu：报错（bg-b 在组外 = 按需常驻，同样受 resident 独占约束）
		name: "两 resident 同 gpu 报错",
		content: `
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
`,
		wantErr: []string{"独占"},
	},
	{
		// 启动集（autostart）内两个成员声明同一 gpu：报错（启动时并行加载会抢同一张卡）
		name: "启动集内同 gpu 报错",
		content: `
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
`,
		wantErr: []string{"同一张卡"},
	},
	{
		// autostart 成员与按需成员声明同一 gpu：合法（运行时互斥换入）
		name: "autostart 与按需成员共 gpu 合法",
		content: `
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
`,
	},
	{
		// 同 gpu 非 resident 模型共用端口：合法（运行时互斥，换入时先杀旧监听者）
		name: "同 gpu 非 resident 共端口合法",
		content: `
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
`,
	},
	// 同 gpu 但一方 resident：共存——该组合已被 validateScheduling 的 resident 独占
	// 规则提前拦截（gpu 独占校验先于端口校验），不会走到端口冲突分支。
	{
		name: "served_models 与其他条目 key 重复",
		content: `
scheduling:
  base:
    mode: background
    command: "vllm serve base"
    readiness_url: "http://127.0.0.1:8080"
    served_models: ["dup"]
  dup:
    mode: coding
    command: "vllm serve other"
    readiness_url: "http://127.0.0.1:8081"
`,
		wantErr: []string{"模型 ID 重复", "dup"},
	},
	{
		name: "served_models 与后端 name 重复",
		content: `
backends:
  list:
    - name: "dup"
      url: "http://remote:8080"
scheduling:
  base:
    mode: background
    command: "vllm serve base"
    readiness_url: "http://127.0.0.1:8080"
    served_models: ["dup"]
`,
		wantErr: []string{"模型 ID 重复"},
	},
	{
		name: "served_models 自身重复/空值不报错",
		content: `
scheduling:
  base:
    mode: background
    command: "vllm serve base"
    readiness_url: "http://127.0.0.1:8080"
    served_models: ["lora-a", "lora-a", ""]
`,
	},
	{
		name: "GPU 与无 GPU 模型共端口冲突报错",
		content: `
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
`,
		wantErr: []string{"端口冲突"},
	},
}

func TestLoadYAMLConfigSchedulingValidation(t *testing.T) {
	for _, tc := range schedulingValidationCases {
		t.Run(tc.name, func(t *testing.T) {
			err := LoadYAMLForTest(t, tc.content)
			if len(tc.wantErr) == 0 {
				if err != nil {
					t.Fatalf("期望加载成功, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("期望包含 %v 的错误, got nil", tc.wantErr)
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("错误 %q 不包含 %q", err.Error(), want)
				}
			}
		})
	}
}

// TestLoadYAMLConfigSchedulingSharedServedValidation 验证共享 served 模型 ID 的
// 校验规则：多个 coding 条目共享允许（互斥运行）；含 background 条目时拒绝（并行歧义）。
func TestLoadYAMLConfigSchedulingSharedServedValidation(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr bool
	}{
		{
			name: "两个 coding 条目共享 base 允许",
			content: `
scheduling:
  a-lora:
    mode: coding
    command: "vllm serve base"
    readiness_url: "http://127.0.0.1:8002"
    served_models: ["base"]
  b-lora:
    mode: coding
    command: "vllm serve base"
    readiness_url: "http://127.0.0.1:8002"
    served_models: ["base"]
`,
		},
		{
			name: "coding 与 background 共享 base 拒绝",
			content: `
scheduling:
  a-lora:
    mode: coding
    command: "vllm serve base"
    readiness_url: "http://127.0.0.1:8002"
    served_models: ["base"]
  bg:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    served_models: ["base"]
`,
			wantErr: true,
		},
		{
			name: "两个 background 条目共享 base 拒绝",
			content: `
scheduling:
  a:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8080"
    served_models: ["base"]
  b:
    mode: background
    command: "llama-server"
    readiness_url: "http://127.0.0.1:8081"
    served_models: ["base"]
`,
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := LoadYAMLForTest(t, tc.content)
			if tc.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected ok, got %v", err)
			}
		})
	}
}
