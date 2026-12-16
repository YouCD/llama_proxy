package scheduler

// switching.go 状态切换机制：switchTo 串行化执行"排空→停止全部→并行启动→等待就绪"，
// 并实现 coding > background 的在途切换抢占（preemptLowerPriority）与就绪登记。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"llama_proxy/internal/config"

	"github.com/youcd/toolkit/log"
)

// errSwitchPreempted 在途切换被更高优先级请求抢占。
var errSwitchPreempted = errors.New("switch preempted by higher-priority request")

// switchTo 把调度器切换到目标状态：停止当前全部进程，并行启动 ids 中的全部模型
// 进程，并等待各自就绪（共享一个可被抢占取消的 switchCtx）。
// 通过 switchMu 串行化整个切换过程（含 drain/停止旧进程/等待就绪），
// 防止并发切换互相覆盖进程槽位。返回每个模型的就绪 channel 与整体错误
// （任一成员启动超时/失败即报错，但各 channel 仍有效，可交由探活循环恢复）。
func (s *Scheduler) switchTo(ctx context.Context, ids []string, mode string) (map[string]chan struct{}, error) {
	// 执行切换前置步骤（排空在途请求、停止全部进程、等显存释放）。
	s.prepareSwitch(ctx)

	// 启动目标状态的全部模型进程。toWait 收集需要等待就绪的成员（启动中的与已在
	// 运行的）；休眠成员被跳过——组切换不打扰休眠，仅保留 expected 登记。
	chs := make(map[string]chan struct{}, len(ids))
	var toWait []string
	for _, id := range ids {
		if s.prepareSlotForSwitch(ctx, id, chs) {
			toWait = append(toWait, id)
		}
	}

	// 更新状态登记（expected 合并与 coding 态标记）并登记在途切换。等待就绪使用
	// switchCtx（调用方 ctx 的子 context）：更高优先级的切换可通过 switchCancel
	// 抢占本次切换，即使调用方本身仍在等待也能提前结束等待。
	switchCtx, switchCancel := s.registerSwitch(ctx, ids, mode)
	defer switchCancel()

	// 并行等待各成员就绪，记录结果。
	errID, firstErr := s.collectSwitchResults(switchCtx, toWait)
	s.logSwitchOutcome(ctx, switchCtx, mode, ids, firstErr, errID)
	return chs, firstErr
}

// prepareSwitch 执行切换前置步骤：优雅排空在途请求（被停止的进程可能仍有人在途
// 流量），杀掉 coding 模型前先记录显存基线（进程退出后驱动异步回收显存，期间启动
// 大显存模型会 OOM 崩溃循环），停止当前全部进程，再等被杀模型的显存释放完毕
// （无 GPU 时立即返回）。
func (s *Scheduler) prepareSwitch(ctx context.Context) {
	s.drain()
	gpuBaseline := gpuBaselineTotal(ctx)
	s.stopAll(ctx)
	s.waitForGPURelease(ctx, gpuBaseline, 60*time.Second)
}

// prepareSlotForSwitch 准备单个目标成员的槽位，返回是否需要等待其就绪：无配置
// 条目（测试桩）与已在运行的成员（coding 切换时保留的 resident 成员）复用原槽位
// 与就绪 channel，不重启、不清端口，避免误杀正在运行的常驻进程；休眠成员不唤醒、
// 不启动、不等待，仅保留 expected 登记（由直接请求经 ensureBackground→restartMember
// 唤醒）；其余成员启动新进程。
func (s *Scheduler) prepareSlotForSwitch(ctx context.Context, id string, chs map[string]chan struct{}) bool {
	entry := s.cfg.Entry(id)
	if entry == nil {
		chs[id] = make(chan struct{})
		return true
	}
	s.mu.Lock()
	existing := s.procs[id]
	running := existing != nil && existing.running()
	sleeping := existing != nil && existing.sleeping
	s.mu.Unlock()
	if running {
		chs[id] = existing.readyCh
		s.mu.Lock()
		s.expected[id] = true
		s.mu.Unlock()
		return true
	}
	if sleeping {
		s.mu.Lock()
		s.expected[id] = true
		s.mu.Unlock()
		return false
	}
	slot := s.launchSlot(ctx, id)
	chs[id] = slot.readyCh
	return true
}

// registerSwitch 更新状态登记并登记在途切换：expected 采用合并而非清空（stopAll
// 已保留 resident 成员的登记，这里只追加目标成员，不抹掉常驻模型）；coding 态标记
// 与最后一次 coding 流量时间；返回可被抢占取消的 switchCtx 与取消函数。
func (s *Scheduler) registerSwitch(ctx context.Context, ids []string, mode string) (context.Context, context.CancelFunc) {
	switchCtx, switchCancel := context.WithCancel(ctx)
	s.mu.Lock()
	for _, id := range ids {
		s.expected[id] = true
	}
	s.codingModel = ""
	if mode == config.ModeCoding {
		s.codingModel = ids[0]
		s.lastCodingAt = time.Now()
	}
	s.switchTarget = describeTarget(mode, ids)
	s.switchMode = mode
	s.switchCancel = switchCancel
	s.mu.Unlock()
	return switchCtx, switchCancel
}

// collectSwitchResults 并行等待各成员就绪（各自独立超时计时），返回第一个错误与
// 出错成员 ID。无真实命令（测试桩）的成员直接探测。
func (s *Scheduler) collectSwitchResults(switchCtx context.Context, toWait []string) (string, error) {
	type result struct {
		id  string
		err error
	}
	resCh := make(chan result, len(toWait))
	for _, id := range toWait {
		entry := s.cfg.Entry(id)
		if entry == nil || entry.Command == "" {
			resCh <- result{id, s.waitReady(switchCtx, "", entry.ReadinessURL, entry.APIKey, s.sw.StartupTimeout, false)}
			continue
		}
		go func(id string, e *config.ProcessConfig) {
			// 监控进程存活：成员启动失败（进程未就绪即退出）时快速返回，不空等
			// 整个 startup_timeout 占着 switchMu 阻塞后续切换。
			resCh <- result{id, s.waitReady(switchCtx, id, e.ReadinessURL, e.APIKey, s.sw.StartupTimeout, true)}
		}(id, entry)
	}
	var firstErr error
	var errID string
	for range toWait {
		r := <-resCh
		if r.err == nil {
			s.markSlotReady(r.id)
			continue
		}
		if firstErr != nil {
			continue
		}
		errID = r.id
		// 取消分类依据 s.preempted（在错误分类时读取，抢占可能发生在就绪等待
		// 期间）：被更高优先级切换真正抢占才叫“被抢占”；调用方 ctx 被取消
		// （如 Ctrl+C 优雅关停）时 waitReady 同样返回 context.Canceled，不能误报。
		s.mu.Lock()
		preempted := s.preempted
		s.mu.Unlock()
		if errors.Is(r.err, context.Canceled) && preempted {
			firstErr = fmt.Errorf("%s %w", r.id, errSwitchPreempted)
		} else {
			firstErr = fmt.Errorf("%s ready probe failed: %w", r.id, r.err)
		}
	}
	return errID, firstErr
}

// logSwitchOutcome 记录切换结果日志并清除在途切换登记。
func (s *Scheduler) logSwitchOutcome(ctx context.Context, switchCtx context.Context, mode string, ids []string, firstErr error, errID string) {
	s.mu.Lock()
	wasPreempted := s.preempted
	slotDead := errID != "" && s.slotDeadLocked(errID)
	s.clearSwitchInflightLocked()
	s.mu.Unlock()
	switch {
	case firstErr == nil:
		log.WithCtx(ctx).Infof("[scheduler] %s ready: %s", mode, strings.Join(ids, ","))
	case wasPreempted && errors.Is(switchCtx.Err(), context.Canceled):
		log.WithCtx(ctx).Infof("[scheduler] %s switch preempted by higher-priority request", strings.Join(ids, ","))
	case slotDead:
		log.WithCtx(ctx).Warnf("[scheduler] %s startup failed: process exited before ready (failure recorded, restart backoff applied)", strings.Join(ids, ","))
	default:
		log.WithCtx(ctx).Warnf("[scheduler] %s: %v (still running, will reconcile later)", strings.Join(ids, ","), firstErr)
	}
}

// freeOccupiedSocket 在启动新服务前清理监听端点（TCP 端口或 Unix socket）上的
// 残留监听进程（TERM 整树，超时 KILL），并确认监听释放。端点无法解析
// （port=0 且 unixPath 为空）或已空闲时直接返回。
func (s *Scheduler) freeOccupiedSocket(ctx context.Context, port int, unixPath string, timeout time.Duration) {
	if unixPath != "" {
		s.freeOccupiedUnixSocket(ctx, unixPath, timeout)
		return
	}
	if port <= 0 || portListenerGone(port) {
		return
	}
	deadline := time.Now().Add(timeout)
	for {
		pid, err := resolveServerPID(port)
		if err != nil {
			return
		}
		if pid == os.Getpid() {
			// 端口属主是本进程（如就绪地址误配到代理自身端口，或测试内嵌监听）：
			// 杀掉自己会让代理/测试直接死掉，只告警不清理。
			log.WithCtx(ctx).Warnf("[scheduler] port %d is held by this process (pid %d), skipping cleanup", port, pid)
			return
		}
		log.WithCtx(ctx).Warnf("[scheduler] port %d held by leftover pid %d, killing process tree before startup", port, pid)
		group, _ := procGroupID(pid)
		_ = killTree(pid, group, syscall.SIGTERM)
		for pidAlive(pid) && !portListenerGone(port) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if pidAlive(pid) {
			_ = killTree(pid, group, syscall.SIGKILL)
		}
		if portListenerGone(port) || time.Now().After(deadline) {
			return
		}
	}
}

// freeOccupiedUnixSocket 清理 Unix socket 上的残留监听进程并移除陈旧 socket 文件。
// 与 TCP 端口随进程退出立即释放不同，进程退出后 socket 文件仍残留在磁盘上；
// 部分服务端绑定前不会主动 unlink，残留文件可能导致新服务绑定失败，因此确认
// 监听释放后顺带尽力删除。
func (s *Scheduler) freeOccupiedUnixSocket(ctx context.Context, path string, timeout time.Duration) {
	if unixSocketGone(path) {
		_ = os.Remove(path) // 无监听者的残留 socket 文件
		return
	}
	deadline := time.Now().Add(timeout)
	for {
		pid, err := resolveServerPIDUnix(path)
		if err != nil {
			_ = os.Remove(path)
			return
		}
		if pid == os.Getpid() {
			// 属主是本进程（如测试内嵌监听）：杀掉自己会让测试/代理直接死掉，只告警。
			log.WithCtx(ctx).Warnf("[scheduler] unix socket %s is held by this process (pid %d), skipping cleanup", path, pid)
			return
		}
		log.WithCtx(ctx).Warnf("[scheduler] unix socket %s held by leftover pid %d, killing process tree before startup", path, pid)
		group, _ := procGroupID(pid)
		_ = killTree(pid, group, syscall.SIGTERM)
		for pidAlive(pid) && !unixSocketGone(path) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if pidAlive(pid) {
			_ = killTree(pid, group, syscall.SIGKILL)
		}
		if unixSocketGone(path) {
			_ = os.Remove(path) // 监听者退出后残留的 socket 文件
			return
		}
		if time.Now().After(deadline) {
			return
		}
	}
}

// describeTarget 生成在途切换登记的目标描述（coding 为模型 ID，background 组为 "group"）。
func describeTarget(mode string, ids []string) string {
	if mode == config.ModeCoding {
		return ids[0]
	}
	return "group"
}

// launchSlot 启动单个模型进程并登记槽位（procs/expected），返回槽位：打开日志、
// 创建槽位、清理端口残留监听者、启动包装命令并派生回收协程。调用方须持有
// switchMu（与整组切换互斥）；已在运行/休眠的槽位由调用方先行判断处理。
// 组内整组加载（switchTo）与 default 组外按需拉起（ensureOnDemandBackground）共用。
func (s *Scheduler) launchSlot(ctx context.Context, id string) *procSlot {
	e := s.cfg.Entry(id)
	slot := &procSlot{readyCh: make(chan struct{})}
	if e == nil {
		// 无配置条目（测试桩）：空槽位，直接交由探活探测。
		s.mu.Lock()
		s.procs[id] = slot
		s.expected[id] = true
		s.mu.Unlock()
		return slot
	}
	slot.port, slot.unixPath = readinessSocket(e)
	logPath := processLogPath(entryLogDir(s.cfg.LogDir, e.LogDir), id)
	f, err := openProcessLog(logPath)
	if err != nil && !errors.Is(err, errNoProcessLog) {
		log.WithCtx(ctx).Warnf("[scheduler] open log file %s failed: %v", logPath, err)
	}
	slot.logFile = f
	s.mu.Lock()
	s.procs[id] = slot
	s.expected[id] = true
	s.mu.Unlock()
	if e.Command != "" {
		// 接管：同一模型的服务已在 readiness_url 上监听（如上一次代理进程退出时
		// 保留的 background 服务）则直接接管，不重新加载模型。
		if s.tryAdopt(ctx, id, e) {
			return slot
		}
		// 启动前确认监听端点无残留监听者（TCP 端口或 Unix socket，如上一次代理
		// 进程遗留的 setsid 服务），否则新服务绑定会失败、启动超时卡死切换。
		// （见 freeOccupiedSocket）
		s.freeOccupiedSocket(ctx, slot.port, slot.unixPath, s.sw.KillTimeout)
		// 加载起点：面板据此展示“加载中 Ns”实时计时与加载完成后的总耗时。
		// loadStartedAt 由 s.mu 保护（与 Snapshot 的读取并发）。
		s.mu.Lock()
		slot.loadStartedAt = time.Now()
		s.mu.Unlock()
		// 注意：这里必须用 exec.Command 而非 exec.CommandContext——若绑定请求 ctx，
		// 请求结束 ctx 取消时 Go 的 exec 会通过 pidfd_send_signal 向子进程发 SIGKILL
		// （无日志、kill(2) 追踪不可见），导致模型进程"请求一完成就被杀"。
		// 进程生命周期由调度器显式管理（stopAll/reap/killTree），与请求解耦。
		cmd := exec.Command("/bin/sh", "-c", e.Command) //nolint:gosec // G204: e.Command 来自本地配置文件，属受信任输入
		if f != nil {
			cmd.Stdout = f
			cmd.Stderr = f
		}
		if err := cmd.Start(); err != nil {
			log.WithCtx(ctx).Warnf("[scheduler] start %s command failed: %v", id, err)
		} else {
			s.mu.Lock()
			slot.cmd = cmd // cmd 由 s.mu 保护（与 Snapshot/stopSlotProcess 的读取并发）
			s.mu.Unlock()
			log.WithCtx(ctx).Infof("[scheduler] %s process started pid=%d log=%v", id, cmd.Process.Pid, f != nil)
			go s.reap(ctx, id, cmd)
		}
	}
	return slot
}

// tryAdopt 检测配置模型是否已在 readiness_url 上服务（如上一次代理进程退出时
// 保留的 background 服务）：是则把槽位置为就绪并接管端口持有进程，返回 true；
// 否则返回 false，由调用方正常启动进程。
//
// 两种接管策略：
//   - 严格接管清单（s.adoption 非空，仅重启后初始加载期间）：只接管上次退出时
//     登记的保留进程本身（PID 校验，见 adoptKeptProcess）；保留进程仍在加载时
//     按加载态接管（探活循环完成就绪）；端口上的其他服务（coding 实例、手动
//     拉起的同名服务等）一律视为残留，放弃接管，由 freeOccupiedSocket 清理后重新加载。
//     这杜绝了 coding 态退出时把存活的 coding 实例误当 background 副本接管的
//     事故（同端口同模型 ID，仅凭身份无法区分，必须按 PID 区分）。
//   - 常规接管（无状态文件的全新启动）：按服务模型 ID 校验身份后接管。
func (s *Scheduler) tryAdopt(ctx context.Context, id string, e *config.ProcessConfig) bool {
	if e.ReadinessURL == "" {
		return false
	}
	s.mu.Lock()
	adoption := s.adoption
	s.mu.Unlock()
	if adoption != nil {
		rec, ok := adoption[id]
		if !ok {
			// 该成员上次退出时未运行：端口上若有服务必是外来者，不接管，
			// 交由 freeOccupiedSocket 清理后正常拉起。
			log.WithCtx(ctx).Infof("[scheduler] %s: not running at last shutdown, service on its port is a stranger, not adopting", id)
			return false
		}
		return s.adoptKeptProcess(ctx, id, rec)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	body, ok := s.fetchReadiness(probeCtx, e.ReadinessURL, e.APIKey)
	if !ok {
		return false
	}
	// 按该进程对外实际服务的模型 ID 校验身份（配置 model 字段，缺省回退条目 key）：
	// 多副本等场景 alias 与调度 key 不同，直接比对 key 会误判为“其他模型”而放弃接管，
	// 导致模型每次重启都被杀后重载。
	want := wantModel(e, id)
	if !servedModelMatches(body, want) {
		ids, _ := modelIDsFromJSON(body)
		log.WithCtx(ctx).Infof("[scheduler] %s: %s serves other models (%s), not adopting (want %s)", id, e.ReadinessURL, strings.Join(ids, ","), want)
		return false
	}
	s.markSlotReady(id)
	log.WithCtx(ctx).Infof("[scheduler] %s already running at %s, adopted (no restart)", id, e.ReadinessURL)
	return true
}

// fetchReadiness GET readiness_url 并返回响应体（上限 1MB），失败返回 false。
// unix:// 就绪地址推导为 socket 上的探测目标（GET /v1/models）。
func (s *Scheduler) fetchReadiness(ctx context.Context, url, apiKey string) ([]byte, bool) {
	url = unixProbeTarget(url)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 500 {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, false
	}
	return body, true
}

// modelIDsFromJSON 解析 OpenAI /v1/models 响应的模型 ID 列表；非该格式返回 parsed=false。
func modelIDsFromJSON(body []byte) ([]string, bool) {
	var m struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &m); err != nil || m.Data == nil {
		return nil, false
	}
	ids := make([]string, 0, len(m.Data))
	for _, d := range m.Data {
		if d.ID != "" {
			ids = append(ids, d.ID)
		}
	}
	return ids, true
}

// switchPriority 返回切换模式的抢占优先级：coding > background。
func switchPriority(mode string) int {
	switch mode {
	case config.ModeCoding:
		return 2
	case config.ModeBackground:
		return 1
	default:
		return 0
	}
}

// preemptLowerPriority 取消在途的更低优先级切换（switchTarget/switchMode/switchCancel）
// 的就绪等待。在获取 switchMu 之前调用：background 组加载期间 coding 请求到达时直接
// 插队，而不是排队等 background 加载完成。被抢占的切换会在 waitReady 中观察到
// 取消，重置状态并释放 switchMu，随后本次切换正常执行（其 stopAll 会杀掉
// 被抢占切换刚启动的进程）。
func (s *Scheduler) preemptLowerPriority(ctx context.Context, mode, target string) {
	s.mu.Lock()
	prev := s.switchMode
	prevTarget := s.switchTarget
	cancel := s.switchCancel
	initialLoad := s.initialLoad
	if cancel == nil {
		s.mu.Unlock()
		return
	}
	// 特例 1：coding 切 coding 且目标模型不同时，允许抢占正在加载/等待的同级
	// coding 切换（用户连点切换或改选另一个 coding 模型时，不必等旧模型加载完，
	// 也不必等旧模型启动失败的空等结束）。
	samePriorityDifferentTarget := mode == config.ModeCoding && prev == config.ModeCoding && target != "" && target != prevTarget
	// 特例 2：Start 的一次性初始加载允许被按需 background 请求抢占：手动切换
	// 模型不必等整个初始加载（上限 startup_timeout）完成。被取消的只是就绪等待，
	// 其余成员继续在后台加载、由探活循环接管；Start 对抢占豁免 FATAL。
	initialLoadPreempt := initialLoad && mode == config.ModeBackground && prev == config.ModeBackground
	if switchPriority(mode) <= switchPriority(prev) && !samePriorityDifferentTarget && !initialLoadPreempt {
		s.mu.Unlock()
		return
	}
	s.preempted = true
	s.mu.Unlock()
	log.WithCtx(ctx).Infof("[scheduler] preempting in-flight %s switch (%s) with %s request", prev, prevTarget, mode)
	cancel()
}

// clearSwitchInflightLocked 清除在途切换登记。调用方须持有 s.mu。
func (s *Scheduler) clearSwitchInflightLocked() {
	s.switchTarget = ""
	s.switchMode = ""
	s.switchCancel = nil
}

// wasPreempted 报告是否发生过抢占。唯一读者是 Start：用它判断
// "首次默认 background 组加载被 coding 请求抢占"这一非致命情况（main.go 对 Start
// 的任何错误都会 Fatalf）。
func (s *Scheduler) wasPreempted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.preempted
}

// markSlotReady 标记指定模型进程就绪并关闭其就绪 channel（保证只 close 一次）。
// 就绪探测成功即证明该模型的服务进程正在其端口上监听，顺势按端口解析并接管
// 真实服务进程 PID（如 setsid 派生、包装脚本已退出的 vLLM 服务）。
// 调用方自行记录日志（switchTo/reconcile 的上下文信息更完整）。
func (s *Scheduler) markSlotReady(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sl := s.procs[id]
	if sl == nil || sl.readyOK {
		return
	}
	// 加载耗时：进程启动（launchSlot/restartMember 记 loadStartedAt）到就绪探测通过。
	if !sl.loadStartedAt.IsZero() {
		sl.lastLoadDuration = time.Since(sl.loadStartedAt)
	}
	sl.readyOK = true
	s.clearStartupFailLocked(id)
	// 锚定闲置时钟：从未被直接请求过的成员，以其首次就绪时刻为闲置起点，避免
	// "刚就绪即因 lastActiveAt 为零值被误判"或"永远不睡"。
	if t := s.lastActiveAt[id]; t.IsZero() {
		s.lastActiveAt[id] = time.Now()
	}
	if sl.port > 0 || sl.unixPath != "" {
		// 监听者已启动：socket 文件此时必然存在，归一化槽位登记的路径
		// （launchSlot 登记时服务未启动、可能带着请求路径后缀）。
		if sl.unixPath != "" {
			sl.unixPath = splitSocketFile(sl.unixPath)
		}
		if pid, err := resolveSocketPID(sl.port, sl.unixPath); err == nil {
			sl.serverPID = pid
			// 就绪后监听端点持有者是唯一存活凭据，接管时登记的包装进程 PID 不再需要。
			sl.watchPID = 0
		}
	}
	if !sl.readyChClosed {
		sl.readyChClosed = true
		close(sl.readyCh)
	}
}
