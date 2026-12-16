package scheduler

// state.go 重启状态持久化与恢复：keepOnShutdown 退出时把当前模式（coding/
// background）、租约锚点与每个槽位进程的真实 PID 写入状态文件；下次启动按状态
// 恢复——重启前是什么样，重启后还是什么样：
//   - coding 态退出且 coding 进程存活：接管该进程直接回到 coding 态（含租约时钟），
//     不拉 background 组，也不误把 coding 实例当成 background 副本；
//   - background 态退出：保留的 background 成员按严格清单（PID 校验）接管，
//     休眠成员重建为休眠槽位（组切换不打扰）；端口上的陌生服务（手动拉起的
//     同名服务等）一律按残留清理后重新加载。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"time"

	"llama_proxy/internal/config"

	"github.com/youcd/toolkit/log"
)

// stateVersion 状态文件格式版本；不兼容时按全新启动处理。
const stateVersion = 1

// persistedSlot 是单个模型进程在退出时刻的快照，供下次启动按 PID 精确接管。
type persistedSlot struct {
	// ServerPID 是退出时 readiness_url 端口上的真实服务进程 PID（0 表示当时
	// 尚未监听，如仍在加载）。接管校验以它为准：端口持有者必须是同一进程。
	ServerPID int `json:"server_pid,omitempty"`
	// CmdPID 是包装命令进程（/bin/sh -c 启动脚本）PID。退出时端口尚未监听
	// （模型仍在加载）时，它是"保留进程仍存活"的唯一凭据。
	CmdPID int `json:"cmd_pid,omitempty"`
	// Ready 退出时是否已就绪（接管后直接标记就绪，不必再等探测）。
	Ready bool `json:"ready,omitempty"`
	// Sleeping 退出时处于休眠态（计划内停进程释放显存）：恢复为休眠槽位，
	// 组切换不打扰，由直接请求唤醒。
	Sleeping bool `json:"sleeping,omitempty"`
}

// persistedState 是调度器退出时刻的完整状态。
type persistedState struct {
	Version int `json:"version"`
	// CodingModel 是 coding 态下运行的模型 ID；空串 = background 组态。
	CodingModel string `json:"coding_model,omitempty"`
	// LastCodingAt 是最后一次 coding 流量时刻（租约锚点）：原样恢复，使
	// "重启前租约将到期"的语义跨重启保持——到期即按原逻辑切回 background。
	LastCodingAt time.Time `json:"last_coding_at"`
	// Slots 按条目 key 记录全部在槽位中的模型进程（含休眠槽位）。
	Slots map[string]persistedSlot `json:"slots,omitempty"`
}

// SetStateFile 设置状态文件路径（空串禁用持久化，行为与无此特性时完全一致）。
func (s *Scheduler) SetStateFile(path string) *Scheduler {
	s.mu.Lock()
	s.stateFile = path
	s.mu.Unlock()
	return s
}

// saveState 把当前调度状态原子写入状态文件。keepOnShutdown 退出时调用；
// 写入失败只告警不阻塞退出（状态恢复是尽力而为的优化，不是正确性依赖）。
func (s *Scheduler) saveState() {
	s.mu.Lock()
	path := s.stateFile
	if path == "" {
		s.mu.Unlock()
		return
	}
	st := &persistedState{
		Version:      stateVersion,
		CodingModel:  s.codingModel,
		LastCodingAt: s.lastCodingAt,
		Slots:        make(map[string]persistedSlot, len(s.procs)),
	}
	for id, sl := range s.procs {
		rec := persistedSlot{Ready: sl.readyOK, Sleeping: sl.sleeping}
		if sl.serverPID > 0 {
			rec.ServerPID = sl.serverPID
		} else if sl.port > 0 || sl.unixPath != "" {
			// 槽位未登记服务 PID（如 setsid 派生、包装脚本已退出的场景）：
			// 退出前按端口/socket 重新解析，保证接管校验有凭据。
			if pid, err := resolveSocketPID(sl.port, sl.unixPath); err == nil {
				rec.ServerPID = pid
			}
		}
		if sl.cmd != nil && sl.cmd.Process != nil {
			rec.CmdPID = sl.cmd.Process.Pid
		}
		st.Slots[id] = rec
	}
	s.mu.Unlock()

	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		log.WithCtx(context.Background()).Warnf("[scheduler] persist state: marshal failed: %v", err)
		return
	}
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			log.WithCtx(context.Background()).Warnf("[scheduler] persist state: mkdir %s failed: %v", dir, err)
			return
		}
	}
	// 原子写：先写临时文件再 rename，避免半截状态文件被下次启动误读。
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		log.WithCtx(context.Background()).Warnf("[scheduler] persist state: write %s failed: %v", tmp, err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.WithCtx(context.Background()).Warnf("[scheduler] persist state: rename %s -> %s failed: %v", tmp, path, err)
		_ = os.Remove(tmp)
		return
	}
	log.WithCtx(context.Background()).Infof("[scheduler] state persisted to %s (mode=%s, slots=%d)", path, stateModeName(st.CodingModel), len(st.Slots))
}

// stateModeName 生成日志用的模式描述。
func stateModeName(codingModel string) string {
	if codingModel == "" {
		return "background"
	}
	return "coding:" + codingModel
}

// loadState 读取上次退出持久化的状态。文件不存在、损坏或版本不兼容时返回 nil
// （按全新启动处理）；文件保留在磁盘上，由调用方决定何时消费（clearStateFile）。
func (s *Scheduler) loadState() *persistedState {
	s.mu.Lock()
	path := s.stateFile
	s.mu.Unlock()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var st persistedState
	if err := json.Unmarshal(data, &st); err != nil || st.Version != stateVersion {
		log.WithCtx(context.Background()).Warnf("[scheduler] state file %s unreadable or incompatible (version=%d, want %d), ignoring: %v",
			path, st.Version, stateVersion, err)
		return nil
	}
	if st.Slots == nil {
		st.Slots = map[string]persistedSlot{}
	}
	return &st
}

// clearStateFile 删除状态文件（本次启动已消费；初始加载成功后或进程被全杀
// 退出时调用，避免陈旧状态误导下次启动）。
func (s *Scheduler) clearStateFile() {
	s.mu.Lock()
	path := s.stateFile
	s.mu.Unlock()
	if path == "" {
		return
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.WithCtx(context.Background()).Warnf("[scheduler] remove state file %s failed: %v", path, err)
	}
}

// restoreState 按持久化状态恢复调度器，返回 true 表示 coding 态接管成功、
// 调用方应跳过初始 background 组加载（重启前处于 coding 态，background 组
// 本就不该运行）。background 态返回 false，由调用方照常执行初始组加载
// （严格清单已就绪，tryAdopt 按 PID 接管保留进程）。
func (s *Scheduler) restoreState(ctx context.Context, st *persistedState) bool {
	// 重建休眠成员槽位（无进程；组切换不打扰休眠，直接请求才唤醒）。
	for id, rec := range st.Slots {
		if !rec.Sleeping {
			continue
		}
		e := s.cfg.Entry(id)
		if e == nil {
			continue
		}
		s.mu.Lock()
		if _, exists := s.procs[id]; !exists {
			p, up := readinessSocket(e)
			s.procs[id] = &procSlot{readyCh: make(chan struct{}), port: p, unixPath: up, sleeping: true}
			s.expected[id] = true
		}
		s.mu.Unlock()
	}
	// 严格接管清单：仅接管退出时登记的保留进程本身（PID 校验）。
	s.mu.Lock()
	s.adoption = st.Slots
	s.mu.Unlock()

	if st.CodingModel == "" {
		return false // background 组态：走常规初始组加载。
	}
	id := st.CodingModel
	e := s.cfg.Entry(id)
	if e == nil || e.Mode != config.ModeCoding {
		log.WithCtx(ctx).Warnf("[scheduler] persisted coding model %q no longer a coding entry, falling back to default background group", id)
		return false
	}
	// 持 switchMu 串行化整个 coding 态恢复（与 restartMember/switchTo 互斥），
	// 避免探活循环在恢复中途对已死成员的槽位并发重启。
	s.switchMu.Lock()
	defer s.switchMu.Unlock()
	// 创建 coding 槽位并接管保留进程；失败（进程已死/身份不符）回退 background 组。
	s.mu.Lock()
	p, up := readinessSocket(e)
	s.procs[id] = &procSlot{readyCh: make(chan struct{}), port: p, unixPath: up}
	s.expected[id] = true
	s.mu.Unlock()
	if !s.adoptKeptProcess(ctx, id, st.Slots[id]) {
		s.mu.Lock()
		delete(s.procs, id)
		delete(s.expected, id)
		s.mu.Unlock()
		log.WithCtx(ctx).Infof("[scheduler] coding model %s not adoptable after restart (process gone or identity mismatch), falling back to default background group", id)
		return false
	}
	// 逐一接管幸存成员（coding 切换时保留的 resident / 纯 CPU 成员）：其保留进程
	// 已死时不阻塞 coding 态恢复，后续按需拉起。
	for mid, mrec := range st.Slots {
		if mid == id || mrec.Sleeping {
			continue
		}
		me := s.cfg.Entry(mid)
		if me == nil {
			continue
		}
		s.mu.Lock()
		p, up := readinessSocket(me)
		s.procs[mid] = &procSlot{readyCh: make(chan struct{}), port: p, unixPath: up}
		s.expected[mid] = true
		s.mu.Unlock()
		if !s.adoptKeptProcess(ctx, mid, mrec) {
			s.mu.Lock()
			delete(s.procs, mid)
			delete(s.expected, mid)
			s.mu.Unlock()
			log.WithCtx(ctx).Infof("[scheduler] %s: kept process gone after restart, will be started on demand", mid)
		}
	}
	s.mu.Lock()
	s.codingModel = id
	if !st.LastCodingAt.IsZero() {
		s.lastCodingAt = st.LastCodingAt
	} else {
		s.lastCodingAt = time.Now()
	}
	s.mu.Unlock()
	log.WithCtx(ctx).Infof("[scheduler] restored pre-shutdown state: coding model %s (kept process, lease anchored %s)",
		id, s.lastCodingAt.Format(time.RFC3339))
	return true
}

// adoptKeptProcess 按退出快照接管条目 id 的保留进程，槽位须已存在于 procs。
// 保留进程存活且身份（服务模型 ID）相符时接管：已响应则标记就绪，仍在加载则
// 保持加载态（探活循环完成就绪）；否则返回 false，由调用方清理并重新加载。
func (s *Scheduler) adoptKeptProcess(ctx context.Context, id string, rec persistedSlot) bool {
	e := s.cfg.Entry(id)
	if e == nil {
		return false
	}
	port, unixPath := readinessSocket(e)
	holder := 0
	if port > 0 || unixPath != "" {
		if pid, err := resolveSocketPID(port, unixPath); err == nil {
			holder = pid
		}
	}
	// 退出时有监听持有者：接管要求它仍是同一进程（PID 复用/异常换人时拒绝）。
	// 端点暂空但保留进程仍存活 = 仍在加载（监听未起），同样接管。
	if rec.ServerPID > 0 {
		if holder != rec.ServerPID && (holder != 0 || !pidAlive(rec.ServerPID)) {
			log.WithCtx(ctx).Infof("[scheduler] %s: kept server pid %d no longer holds %s (holder %d), not adopting", id, rec.ServerPID, describeSocketEndpoint(port, unixPath), holder)
			return false
		}
		if body, ok := s.fetchReadinessCtx(ctx, e); ok && servedModelMatches(body, wantModel(e, id)) {
			s.markSlotReady(id)
			log.WithCtx(ctx).Infof("[scheduler] %s already running at %s, adopted (no restart)", id, e.ReadinessURL)
			return true
		}
		s.mu.Lock()
		if sl := s.procs[id]; sl != nil {
			sl.serverPID = rec.ServerPID
		}
		s.mu.Unlock()
		log.WithCtx(ctx).Infof("[scheduler] %s kept process still loading (pid %d), adopted (reconcile will mark ready)", id, rec.ServerPID)
		return true
	}
	// 退出时端口未监听：仅凭存活的包装进程接管（仍在加载，探活循环完成就绪）。
	if rec.CmdPID > 0 && pidAlive(rec.CmdPID) {
		s.mu.Lock()
		if sl := s.procs[id]; sl != nil {
			sl.watchPID = rec.CmdPID
		}
		s.mu.Unlock()
		log.WithCtx(ctx).Infof("[scheduler] %s kept wrapper still loading (pid %d), adopted (reconcile will mark ready)", id, rec.CmdPID)
		return true
	}
	log.WithCtx(ctx).Infof("[scheduler] %s: kept process gone after restart (serverPID=%d cmdPID=%d), not adopting", id, rec.ServerPID, rec.CmdPID)
	return false
}

// fetchReadinessCtx 以 3s 超时探测就绪地址并返回响应体；失败返回 false。
func (s *Scheduler) fetchReadinessCtx(ctx context.Context, e *config.ProcessConfig) ([]byte, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return s.fetchReadiness(probeCtx, e.ReadinessURL, e.APIKey)
}

// wantModel 返回条目对外服务的期望模型 ID（model 字段，缺省回退条目 key）。
func wantModel(e *config.ProcessConfig, id string) string {
	if e.Model != "" {
		return e.Model
	}
	return id
}

// servedModelMatches 校验 OpenAI models 响应包含期望服务 ID；响应非该格式时
// 返回 true（无法校验，维持旧行为）。
func servedModelMatches(body []byte, want string) bool {
	ids, parsed := modelIDsFromJSON(body)
	if !parsed {
		return true
	}
	return slices.Contains(ids, want)
}
