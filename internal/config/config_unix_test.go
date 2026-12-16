package config

// config_unix_test.go 验证 unix:// 就绪地址与后端 URL 的校验：
// readiness_url 支持 unix:///abs/path.sock（vLLM --uds / llama-server --host *.sock）；
// 冲突校验以 socket 路径为 origin（与端口等价）；后端 URL 允许 unix:// 形式。

import (
	"strings"
	"testing"
)

func TestValidateBackendURLUnix(t *testing.T) {
	cases := []struct {
		in    string
		wantE string // 期望错误子串；空表示合法
	}{
		{"unix:///run/llama.sock", ""},
		{"unix:///run/llama.sock ", ""}, // 首尾空白容忍
		{"http://127.0.0.1:8080/v1", ""},
		{"https://api.example.com/v1", ""},
		{"", errBackendURLEmpty.Error()},
		{"ftp://x", errBackendURLScheme.Error()},
		{"unix://relative.sock", "absolute socket path"}, // 非绝对路径
		{"unix:///", "absolute socket path"},             // 空路径
	}
	for _, tc := range cases {
		err := ValidateBackendURL(tc.in)
		if tc.wantE == "" {
			if err != nil {
				t.Errorf("ValidateBackendURL(%q) = %v, want nil", tc.in, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.wantE) {
			t.Errorf("ValidateBackendURL(%q) = %v, want containing %q", tc.in, err, tc.wantE)
		}
	}
}

// unixValidationCases 是 unix 就绪地址的加载校验用例（走完整 Load 流程：
// 条目校验 + 冲突校验）。
var unixValidationCases = []schedulingValidationCase{
	{
		// vLLM --uds / llama-server --host *.sock 的标准形态：合法。
		name: "unix readiness 合法",
		content: `
scheduling:
  bg-a:
    mode: background
    command: "llama-server -m a.gguf --host /run/llama/a.sock --port 8080"
    readiness_url: "unix:///run/llama/a.sock/v1/models"
    autostart: true
  code-a:
    mode: coding
    command: "vllm serve m --uds /run/llama/c.sock"
    readiness_url: "unix:///run/llama/c.sock"
`,
	},
	{
		// 非绝对路径：条目校验报错。
		name: "unix readiness 非绝对路径报错",
		content: `
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "unix://relative.sock"
    autostart: true
`,
		wantErr: []string{"绝对 socket 路径"},
	},
	{
		// 两个 background 成员（不同 GPU）共用同一 socket 路径：与同端口冲突等价，报错。
		name: "两 background 同 unix 路径不同卡冲突",
		content: `
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "unix:///run/llama/shared.sock"
    gpu: "CUDA0"
    autostart: true
  bg-b:
    mode: background
    command: "llama-server"
    readiness_url: "unix:///run/llama/shared.sock"
    gpu: "CUDA1"
    autostart: true
`,
		wantErr: []string{"端口冲突"},
	},
	{
		// 同卡非 resident 互斥换入组：可共用同一 socket 路径（与同端口语义一致）。
		name: "同卡非 resident 共用 unix 路径合法",
		content: `
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "unix:///run/llama/shared.sock"
    gpu: "CUDA0"
    autostart: true
  bg-b:
    mode: background
    command: "llama-server"
    readiness_url: "unix:///run/llama/shared.sock"
    gpu: "CUDA0"
`,
	},
	{
		// coding 与 background 共用 socket 路径：互斥运行，合法（与同端口语义一致）。
		name: "coding 与 background 共用 unix 路径合法",
		content: `
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "unix:///run/llama/shared.sock"
    autostart: true
  code-a:
    mode: coding
    command: "vllm serve m"
    readiness_url: "unix:///run/llama/shared.sock/v1/models"
`,
	},
	{
		// unix 就绪地址与 http 后端不冲突（origin 不同）。
		name: "unix 与 http 后端不冲突",
		content: `
backends:
  list:
    - name: "local"
      url: "http://127.0.0.1:8080/v1"
scheduling:
  bg-a:
    mode: background
    command: "llama-server"
    readiness_url: "unix:///run/llama/a.sock"
    autostart: true
`,
	},
}

func TestLoadYAMLConfigUnixValidation(t *testing.T) {
	for _, tc := range unixValidationCases {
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
