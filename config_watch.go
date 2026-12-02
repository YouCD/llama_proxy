package main

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"llama_proxy/internal/balancer"
	"llama_proxy/internal/config"

	"github.com/fsnotify/fsnotify"
	"github.com/youcd/toolkit/log"
)

// configReloadDebounce 是文件变更事件的去抖时长：编辑器/保存工具常一次保存触发
// 多个写事件（含临时文件 rename），聚合后只重载一次。
const configReloadDebounce = 200 * time.Millisecond

// watchConfig 监视配置文件并热加载合法变更，ctx 结束（进程退出）时返回。
// 用 fsnotify 监视配置文件，变更去抖后重新 config.Load（全量解码 + 校验）：
//   - 校验失败（含模型 ID 冲突等跨段校验）：保留旧配置并打错误日志，绝不 crash；
//   - 可热更新项（proxy 限制/白名单/超时、GPU 采样间隔、log_level、ui_allowed_hosts、retention_days、
//     backends 池、routing 规则、scheduling 的 lease/switch 时序）立即生效；
//   - 无法热更新的项（listen_addr、data_dir、database、轮询参数、
//     scheduling 进程启动参数 command/model/readiness_url）保留旧值并提示重启。
//
// 外部包含文件（backends.list_file / scheduling.models_file）与主配置一并监视：
// 任一包含文件变更同样触发全量重载；重载成功后按新配置同步包含文件监视集
// （新增的包含文件纳入监视，不再引用的移除）。包含文件列表本身变化后，
// 首次编辑新文件才会被监视到——先改主配置引用、重载成功，后续编辑即生效。
func watchConfig(ctx context.Context, s *Server, path string) {
	fsw, watched := startConfigWatcher(ctx, s, path)
	defer func() { _ = fsw.Close() }()

	// 常驻 timer（初始已 Stop）：select 直接引用 timer.C，避免 nil 指针。
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-fsw.Events:
			if !ok {
				return
			}
			if !handleConfigEvent(fsw, ev) {
				continue
			}
			rearmDebounce(timer)
		case err, ok := <-fsw.Errors:
			if !ok {
				return
			}
			log.WithCtx(ctx).Infof("config watcher error: %v", err)
		case <-timer.C:
			if s.reloadConfigFrom(ctx, path) {
				syncIncludeWatches(fsw, watched, path, s.yamlCfg.ExternalFiles())
			}
		}
	}
}

// startConfigWatcher 创建 fsnotify 监视器并绑定主配置与包含文件，返回已绑定路径集合。
func startConfigWatcher(ctx context.Context, s *Server, path string) (*fsnotify.Watcher, map[string]bool) {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		log.WithCtx(ctx).Fatalf("watch config: %v", err)
	}
	if err := fsw.Add(path); err != nil {
		log.WithCtx(ctx).Fatalf("watch config %s: %v", path, err)
	}
	// watched 记录已绑定的监视路径（主配置 + 包含文件），用于重载后同步。
	watched := map[string]bool{path: true}
	for _, ext := range s.yamlCfg.ExternalFiles() {
		if err := fsw.Add(ext); err != nil {
			log.WithCtx(ctx).Infof("watch include %s: %v", ext, err)
		}
		watched[ext] = true
	}
	log.WithCtx(ctx).Infof("config watcher started on %s (hot reload enabled)", path)
	return fsw, watched
}

// handleConfigEvent 处理单个 fsnotify 事件：需要重载的事件重新绑定新 inode（编辑器
// 先删后建的 Create、sed -i 的 rename 都会换 inode）并返回 true；其余事件忽略。
func handleConfigEvent(fsw *fsnotify.Watcher, ev fsnotify.Event) bool {
	switch {
	case ev.Has(fsnotify.Write) || ev.Has(fsnotify.Create):
		// 部分编辑器先删后建（Create 事件），确保监视器重新绑定新 inode。
		if ev.Has(fsnotify.Create) {
			_ = fsw.Add(ev.Name)
		}
		return true
	case ev.Has(fsnotify.Rename) || ev.Has(fsnotify.Remove):
		// sed -i 等工具经 rename(MOVE_SELF) 替换文件，旧 inode 监视失效：
		// 重新绑定新 inode 并触发重载。
		_ = fsw.Add(ev.Name)
		return true
	default:
		return false
	}
}

// rearmDebounce 重置去抖定时器（Stop 失败说明旧定时器未触发，需先排空再重置）。
func rearmDebounce(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(configReloadDebounce)
}

// syncIncludeWatches 把监视器的外部包含文件集合与新配置对齐：新引用的包含文件
// 纳入监视，不再引用的移出（主配置 path 始终保留）。fsw.Add 对已在监视的路径幂等。
func syncIncludeWatches(fsw *fsnotify.Watcher, watched map[string]bool, path string, external []string) {
	current := make(map[string]bool, len(external)+1)
	current[path] = true
	for _, ext := range external {
		current[ext] = true
		if !watched[ext] {
			_ = fsw.Add(ext)
			watched[ext] = true
		}
	}
	for p := range watched {
		if !current[p] {
			_ = fsw.Remove(p)
			delete(watched, p)
		}
	}
}

// reloadConfigFrom 重新读取并校验配置文件，通过后应用新配置。
// 返回是否重载成功（false 表示校验失败、已保留旧配置）。
func (s *Server) reloadConfigFrom(ctx context.Context, path string) bool {
	newYaml, err := config.Load(path)
	if err != nil {
		log.WithCtx(ctx).Errorf("reload config %s failed, keeping current config: %v", path, err)
		return false
	}
	s.reloadConfig(ctx, newYaml.ToLegacy(), newYaml)
	return true
}

// schedulingLaunch 提取与进程启动相关的调度字段，用于热更新差异检测：
// 模型条目（ID/mode/command/readiness_url）与 default 组任何变化都需重启；
// lease/switch 时序可热更新（SetTimings）。
type schedulingLaunch struct {
	Default string   // default 组成员按字典序逗号连接
	Entries []string // 排序后的 "modelID|mode|command|readiness_url"
}

func processLaunch(sc *config.SchedulingConfig) schedulingLaunch {
	if sc == nil {
		return schedulingLaunch{}
	}
	group := sc.DefaultBackgroundGroup()
	sort.Strings(group)
	out := schedulingLaunch{Default: strings.Join(group, ",")}
	for id, e := range sc.Models {
		out.Entries = append(out.Entries, fmt.Sprintf("%s|%s|%s|%s", id, e.Mode, e.Command, e.ReadinessURL))
	}
	sort.Strings(out.Entries)
	return out
}

// reloadConfig 应用新配置：热更新可动态项，保留并告警不可热更新项。
// 新配置已通过 config.Load 的全量校验（含模型 ID 全局唯一性），
// 因此不存在"新后端 model 撞上在服调度进程 ID"的部分生效场景——冲突即整体拒绝。
func (s *Server) reloadConfig(ctx context.Context, newLegacy config.Config, newYaml *config.YAMLConfig) {
	oldLegacy, oldYaml := s.snapshot()

	// 1) 检测无法热更新的项：保留旧值并记日志。
	var restart []string
	if newLegacy.ListenAddr != oldLegacy.ListenAddr {
		restart = append(restart, "server.listen_addr")
	}
	if newLegacy.DataDir != oldLegacy.DataDir {
		restart = append(restart, "server.data_dir")
	}
	if !sameDatabase(oldYaml, newYaml) {
		restart = append(restart, "database")
	}
	if newLegacy.PollBackendMetrics != oldLegacy.PollBackendMetrics {
		restart = append(restart, "proxy.poll_backend_metrics")
	}
	if newLegacy.PollInterval != oldLegacy.PollInterval {
		restart = append(restart, "proxy.poll_interval_seconds")
	}
	if !sameSchedulingLaunch(processLaunch(oldYaml.Scheduling), processLaunch(newYaml.Scheduling)) {
		restart = append(restart, "scheduling (model entries/mode/command/readiness_url/default)")
	}

	// 2) 发布并应用可热更新部分。
	s.applyConfig(newLegacy, newYaml, newYaml.Backends.List)
	log.SetLogLevel(newLegacy.LogLevel)
	// 代理请求整体超时：写 atomic，handleProxy 经请求 ctx 生效。
	// 不改共享 http.Client.Timeout（与在途 client.Do 并发读写是 data race）。
	s.requestTimeout.Store(int64(newLegacy.RequestTimeout))
	if s.store != nil {
		s.store.SetRetentionDays(newLegacy.RetentionDays)
		s.store.SetCleanupDBRecords(newLegacy.CleanupDBRecords)
	}
	switch {
	case s.balancer != nil:
		s.balancer.Update(newYaml.Backends.List)
	case len(newYaml.Backends.List) > 0:
		// 启动时是纯调度模式（无静态后端池），新配置加入了 backends：现场建池。
		s.balancer = balancer.New(newYaml.Backends.List, newYaml.Backends.Strategy)
		s.balancer.SetLogger(func(format string, args ...any) {
			log.WithCtx(ctx).Infof(format, args...)
		})
		s.balancer.LogPools()
	}
	if s.scheduler != nil && newYaml.Scheduling != nil {
		s.scheduler.SetTimings(newYaml.Scheduling.Lease.CodingIdleTimeout, newYaml.Scheduling.Switch)
	}
	// GPU 采样间隔：热更新（下一次轮询生效）。
	if s.gpu != nil && newYaml.Proxy.GPUSampleInterval != oldYaml.Proxy.GPUSampleInterval {
		s.gpu.SetInterval(time.Duration(newYaml.Proxy.GPUSampleInterval) * time.Second)
		log.WithCtx(ctx).Infof("gpu sample interval updated to %ds", newYaml.Proxy.GPUSampleInterval)
	}

	// 3) 广播重载结果（前端面板可感知）。
	s.hub.BroadcastWithType("config", map[string]any{
		"reloaded_at":      time.Now().UTC().Format(time.RFC3339),
		"restart_required": restart,
	})
	if len(restart) == 0 {
		log.WithCtx(ctx).Infof("config reloaded")
	} else {
		for _, k := range restart {
			log.WithCtx(ctx).Warnf("config %s changed but cannot be hot-reloaded, restart required (old value kept)", k)
		}
		log.WithCtx(ctx).Infof("config reloaded (%d restart-required change(s))", len(restart))
	}
}

// sameSchedulingLaunch 判断新旧调度进程启动参数是否一致（含切片字段，不能直接 ==）。
func sameSchedulingLaunch(a, b schedulingLaunch) bool {
	if a.Default != b.Default || len(a.Entries) != len(b.Entries) {
		return false
	}
	for i := range a.Entries {
		if a.Entries[i] != b.Entries[i] {
			return false
		}
	}
	return true
}

// sameDatabase 判断新旧数据库配置是否一致（值结构体直接比较）。
func sameDatabase(old, next *config.YAMLConfig) bool {
	if old == nil || next == nil {
		return old == next
	}
	return old.Database == next.Database
}
