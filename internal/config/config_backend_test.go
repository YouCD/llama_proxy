package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadYAMLConfigBackendIncludes 验证 backends.list_file 多文件包含：
// 按文件顺序并入内联 list（内联在前）、相对路径解析、ExternalFiles 登记。
func TestLoadYAMLConfigBackendIncludes(t *testing.T) {
	dir := t.TempDir()
	writeInclude(t, dir, "backends/gpu-a.yaml", `- name: "a-1"
  url: "http://a-1:8080"
  weight: 3
  model: "model-a"
  tags: ["tool_call"]
- name: "a-2"
  url: "http://a-2:8080"
`)
	writeInclude(t, dir, "backends/gpu-b.yaml", `- name: "b-1"
  url: "http://b-1:8080"
  weight: 2
  api_key: "key-b"
`)
	path := filepath.Join(dir, "config.yaml")
	content := `backends:
  strategy: "wrr"
  list:
    - name: "inline-1"
      url: "http://inline-1:8080"
  list_file:
    - "backends/gpu-a.yaml"
    - "backends/gpu-b.yaml"
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Backends.List) != 4 {
		t.Fatalf("backends=%d, want 4 (1 inline + 3 from includes)", len(cfg.Backends.List))
	}
	names := make([]string, 0, len(cfg.Backends.List))
	for _, b := range cfg.Backends.List {
		names = append(names, b.Name)
	}
	want := []string{"inline-1", "a-1", "a-2", "b-1"}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("order=%v, want %v", names, want)
		}
	}
	// 外部条目字段完整解码（model/tags/api_key/weight 默认值）。
	if cfg.Backends.List[1].Model != "model-a" || cfg.Backends.List[1].Weight != 3 {
		t.Fatalf("a-1 = %+v", cfg.Backends.List[1])
	}
	if !cfg.Backends.List[1].EffectiveTags()["tool_call"] {
		t.Fatalf("a-1 tags=%v", cfg.Backends.List[1].Tags)
	}
	if cfg.Backends.List[2].Weight != 1 {
		t.Fatalf("a-2 weight default=%d, want 1", cfg.Backends.List[2].Weight)
	}
	if cfg.Backends.List[3].APIKey != "key-b" {
		t.Fatalf("b-1 api_key=%q", cfg.Backends.List[3].APIKey)
	}
	// ExternalFiles 登记解析后的绝对路径。
	ext := cfg.ExternalFiles()
	if len(ext) != 2 || ext[0] != filepath.Join(dir, "backends/gpu-a.yaml") || ext[1] != filepath.Join(dir, "backends/gpu-b.yaml") {
		t.Fatalf("external files=%v", ext)
	}
}

// TestLoadYAMLConfigBackendIncludeSingleString 验证 list_file 单文件字符串形式
// （经 StringToSlice 钩子转为单元素列表）。
func TestLoadYAMLConfigBackendIncludeSingleString(t *testing.T) {
	dir := t.TempDir()
	writeInclude(t, dir, "only.yaml", `- name: "only-1"
  url: "http://only-1:8080"
`)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("backends:\n  strategy: \"rr\"\n  list_file: \"only.yaml\"\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Backends.List) != 1 || cfg.Backends.List[0].Name != "only-1" {
		t.Fatalf("backends=%+v", cfg.Backends.List)
	}
}

func TestLoadYAMLConfigBackendIncludeErrors(t *testing.T) {
	dir := t.TempDir()
	base := `backends:
  strategy: "wrr"
  list:
    - name: "dup"
      url: "http://dup:8080"
`
	// 文件缺失。
	if _, err := Load(writeInline(t, dir, base+"  list_file:\n    - \"missing.yaml\"\n")); err == nil {
		t.Fatal("expected error for missing include file")
	}
	// 文件内容不是列表。
	writeInclude(t, dir, "notlist.yaml", "name: \"x\"\n")
	if _, err := Load(writeInline(t, dir, base+"  list_file:\n    - \"notlist.yaml\"\n")); err == nil {
		t.Fatal("expected error for non-list include file")
	}
	// 与内联 name 重复。
	writeInclude(t, dir, "dupname.yaml", `- name: "dup"
  url: "http://dup2:8080"
`)
	if _, err := Load(writeInline(t, dir, base+"  list_file:\n    - \"dupname.yaml\"\n")); err == nil {
		t.Fatal("expected error for duplicate backend name")
	}
	// 跨文件重复。
	writeInclude(t, dir, "inc1.yaml", `- name: "x"
  url: "http://x1:8080"
`)
	writeInclude(t, dir, "inc2.yaml", `- name: "x"
  url: "http://x2:8080"
`)
	if _, err := Load(writeInline(t, dir, base+"  list_file:\n    - \"inc1.yaml\"\n    - \"inc2.yaml\"\n")); err == nil {
		t.Fatal("expected error for duplicate backend name across include files")
	}
}

// TestLoadYAMLConfigBackendInheritance 验证列表顺序继承：条目未显式设置的
// url/api_key 继承上一条目的有效值；name/model 不继承；第一条缺 url 报错。
func TestLoadYAMLConfigBackendInheritance(t *testing.T) {
	dir := t.TempDir()
	path := writeInline(t, dir, `backends:
  strategy: "wrr"
  list:
    - name: "A"
      url: "http://u1:8080"
      model: "M1"
      api_key: "K1"
    - name: "B"
      model: "M2"
    - name: "C"
      model: "M3"
      api_key: "K2"
    - name: "D"
      model: "M4"
    - name: "E"
      model: "M5"
      url: "http://u2:8080"
    - name: "F"
      model: "M6"
    - name: "G"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Backends.List) != 7 {
		t.Fatalf("backends=%d, want 7", len(cfg.Backends.List))
	}
	b := cfg.Backends.List
	// B 继承 A 的 url+key；C 换 key 仍继承 url；D 继承 C 的新 key。
	if b[1].URL != "http://u1:8080" || b[1].APIKey != "K1" {
		t.Fatalf("B = %+v, want url=u1 key=K1", b[1])
	}
	if b[2].URL != "http://u1:8080" || b[2].APIKey != "K2" {
		t.Fatalf("C = %+v, want url=u1 key=K2", b[2])
	}
	if b[3].URL != "http://u1:8080" || b[3].APIKey != "K2" {
		t.Fatalf("D = %+v, want url=u1 key=K2", b[3])
	}
	// E 换 url，key 仍继承；F 继承 E 的新 url。
	if b[4].URL != "http://u2:8080" || b[4].APIKey != "K2" {
		t.Fatalf("E = %+v, want url=u2 key=K2", b[4])
	}
	if b[5].URL != "http://u2:8080" || b[5].APIKey != "K2" {
		t.Fatalf("F = %+v, want url=u2 key=K2", b[5])
	}
	// G 只有 name：url/key 继承，model 不继承（保持空，请求原样透传）。
	if b[6].URL != "http://u2:8080" || b[6].APIKey != "K2" || b[6].Model != "" {
		t.Fatalf("G = %+v, want url=u2 key=K2 model empty", b[6])
	}
}

// TestLoadYAMLConfigBackendInheritanceFirstEntryRequiresURL 第一条条目无继承来源，
// url 缺省时由必填校验拒绝。
func TestLoadYAMLConfigBackendInheritanceFirstEntryRequiresURL(t *testing.T) {
	dir := t.TempDir()
	path := writeInline(t, dir, `backends:
  strategy: "wrr"
  list:
    - name: "A"
      model: "M1"
`)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "URL") {
		t.Fatalf("want url-required error for first entry, got %v", err)
	}
}

// TestLoadYAMLConfigBackendIncludeInheritance 包含文件内部前向填充 url/api_key，
// 且不跨文件继承：文件第一条无 url 时报错（即使内联列表有 url）。
func TestLoadYAMLConfigBackendIncludeInheritance(t *testing.T) {
	dir := t.TempDir()
	// 文件内继承：第二条继承第一条的 url/key。
	writeInclude(t, dir, "inher.yaml", `- name: "i-1"
  url: "http://i1:8080"
  model: "M1"
  api_key: "K1"
- name: "i-2"
  model: "M2"
`)
	path := writeInline(t, dir, `backends:
  strategy: "wrr"
  list_file: "inher.yaml"
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(cfg.Backends.List) != 2 {
		t.Fatalf("backends=%d, want 2", len(cfg.Backends.List))
	}
	if cfg.Backends.List[1].URL != "http://i1:8080" || cfg.Backends.List[1].APIKey != "K1" {
		t.Fatalf("i-2 = %+v, want url=i1 key=K1 (inherited within file)", cfg.Backends.List[1])
	}

	// 跨文件不继承：文件第一条缺 url，即使内联列表有 url 也报错。
	writeInclude(t, dir, "nourl.yaml", `- name: "n-1"
  model: "M1"
`)
	path = writeInline(t, dir, `backends:
  strategy: "wrr"
  list:
    - name: "inline-1"
      url: "http://inline:8080"
  list_file: "nourl.yaml"
`)
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "URL") {
		t.Fatalf("want url-required error (no cross-file inheritance), got %v", err)
	}
}
