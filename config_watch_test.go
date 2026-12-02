package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"llama_proxy/internal/config"
	"llama_proxy/internal/events"
)

// TestWatchConfigIncludeHotReload 验证外部包含文件（backends.list_file）与主配置
// 一并被监视：修改包含文件即触发全量重载，新后端热生效。
func TestWatchConfigIncludeHotReload(t *testing.T) {
	dir := t.TempDir()
	includePath := filepath.Join(dir, "backends.yaml")
	if err := os.WriteFile(includePath, []byte("- name: \"b-1\"\n  url: \"http://b-1:8080\"\n"), 0o644); err != nil {
		t.Fatalf("write include: %v", err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("backends:\n  strategy: \"wrr\"\n  list_file:\n    - \"backends.yaml\"\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	yamlCfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	s := &Server{hub: events.New()}
	s.applyConfig(yamlCfg.ToLegacy(), yamlCfg, yamlCfg.Backends.List)
	if len(s.yamlCfg.Backends.List) != 1 {
		t.Fatalf("initial backends=%d, want 1", len(s.yamlCfg.Backends.List))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watchDone := make(chan struct{})
	go func() { watchConfig(ctx, s, cfgPath); close(watchDone) }()
	defer func() {
		cancel()
		select {
		case <-watchDone:
		case <-time.After(3 * time.Second):
			t.Fatal("watchConfig did not exit after cancel")
		}
	}()

	// 等监视器绑定（fsnotify.Add 同步完成，但给 goroutine 一点启动时间）。
	time.Sleep(100 * time.Millisecond)

	// 修改包含文件：新增一个后端。
	if err := os.WriteFile(includePath, []byte("- name: \"b-1\"\n  url: \"http://b-1:8080\"\n- name: \"b-2\"\n  url: \"http://b-2:8080\"\n"), 0o644); err != nil {
		t.Fatalf("rewrite include: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, yaml := s.snapshot(); len(yaml.Backends.List) == 2 {
			return // 热加载生效
		}
		time.Sleep(20 * time.Millisecond)
	}
	_, yaml := s.snapshot()
	t.Fatalf("include hot reload did not take effect, backends=%d, want 2", len(yaml.Backends.List))
}
