// Package scheduler 管理本地模型进程的生命周期：按需启动与就绪探测、coding/background
// 整组切换、启动失败退避、闲置休眠与崩溃恢复、per-GPU 独占仲裁，并向代理池上报
// 就绪的本地节点（LocalNodes）。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"

	"llama_proxy/internal/config"

	"github.com/youcd/toolkit/log"
)

// procSlot 是单个模型进程的运行时状态。readyCh 在该模型进程就绪时关闭一次。
// cmd 是包装命令进程（/bin/sh -c 启动脚本）；serverPID 是 readiness_url 端口上
// 实际监听服务进程的真实 PID——启动脚本可能以 setsid 派生独立会话的服务后自行
// 退出（如 vLLM launcher），此时 cmd 退出而 serverPID 仍存活，槽位继续视为运行中；
// watchPID 是重启接管时登记的包装进程 PID：接管时端口尚未监听（模型仍在加载）
// 且本进程不是其父进程（无法 Wait/探活），以 PID 存活作为运行凭据，就绪后清除。
type procSlot struct {
	cmd           *exec.Cmd
	port          int    // readiness_url 解析出的监听端口（0 表示无法解析；与 unixPath 互斥）
	unixPath      string // readiness_url 解析出的 Unix socket 路径（非空表示监听在 Unix socket 上）
	serverPID     int    // 真实服务进程 PID（端口/ socket 持有者）；0 表示未知/已退出
	watchPID      int    // 重启接管的包装进程 PID（加载态存活凭据）；就绪后清除
	logFile       *os.File
	readyOK       bool
	readyCh       chan struct{}
	readyChClosed bool
	// sleeping 标记主动休眠：成员因闲置被调度器停进程，等待直接请求经
	// ensureBackground→restartMember 唤醒。区别于崩溃：reap 观察到 sleeping 不记
	// 失败、不退避，reconcile 不自动拉起，组切换（switchTo）也不打扰它。
	sleeping bool
	// loadStartedAt 本次加载开始时刻（进程启动），用于监控面板展示加载耗时；
	// lastLoadDuration 最近一次成功加载的完整耗时（启动→就绪探测通过）。
	// 均由 s.mu 保护。
	loadStartedAt    time.Time
	lastLoadDuration time.Duration
}

// running 报告槽位是否仍有进程在运行：包装命令存活，或已接管到仍存活的真实服务，
// 或重启接管的包装进程（watchPID，加载态）仍存活。
func (sl *procSlot) running() bool {
	if sl.cmd != nil {
		return true
	}
	if sl.serverPID != 0 && pidAlive(sl.serverPID) {
		return true
	}
	return sl.watchPID != 0 && pidAlive(sl.watchPID)
}

// Scheduler 负责按请求的模型 ID 管理本地模型进程组：
// background 组成员并行常驻（独立端口），coding 模型按需独占（抢占 background 组），
// coding 空闲租约到期切回 background 组。仅在配置了 scheduling 时由 main 装配启用。
type Scheduler struct {
	cfg    *config.SchedulingConfig
	lease  time.Duration
	sw     config.SwitchConfig
	client *http.Client

	// activeCount 返回当前在途请求数，用于切换时的优雅排空。
	activeCount func() int64
	// probeInterval 就绪探活周期（测试可缩短）。
	probeInterval time.Duration
	probe         func(ctx context.Context, url string) bool
	// keepOnShutdown 退出时保留全部模型进程（不杀），下次启动经 tryAdopt 接管。
	keepOnShutdown bool
	// stateFile 是重启状态文件路径（saveState/loadState，见 state.go）；空串禁用。
	stateFile string
	// adoption 是重启严格接管清单（上次退出时登记的保留进程快照）：仅初始加载
	// 期间由 tryAdopt/adoptKeptProcess 读取，按 PID 精确接管保留进程；初始加载
	// 结束（Start 返回）即清空，后续切换恢复按模型身份接管的旧行为。s.mu 保护。
	adoption map[string]persistedSlot

	mu sync.Mutex
	// switchMu 串行化整个状态切换过程（switchTo），防止并发切换互相覆盖进程槽位。
	switchMu sync.Mutex

	// 在途切换跟踪：switchTarget/switchMode/switchCancel 标识当前持有 switchMu 的
	// 切换，使更高优先级（coding > background）的请求可以抢占它（取消其就绪等待）
	// 而不是排在其后等待。被抢占的切换会在 waitReady 中观察到取消并释放 switchMu，
	// 随后新切换的 stopAll 会杀掉被抢占切换刚启动的进程。
	// preempted 为单调标志：一旦发生过抢占就保持为 true（唯一读者是 Start，
	// 用它判断"首次默认 background 组加载被 coding 请求抢占"这一非致命情况）。
	// 均由 s.mu 保护。
	switchTarget string // coding 切换为模型 ID；background 组切换为 "group"
	switchMode   string
	switchCancel context.CancelFunc
	preempted    bool
	// initialLoad 标记 Start 的一次性默认组初始加载正在进行：期间按需
	// background 请求可抢占它（preemptLowerPriority 特例），使手动切换不必等
	// 整个初始加载（上限 startup_timeout）完成。仅 Start 写入，s.mu 保护。
	initialLoad bool

	procs        map[string]*procSlot // 已启动/在运行的模型进程槽位（按模型 ID）
	expected     map[string]bool      // 当前状态下应运行的模型 ID 集合
	codingModel  string               // coding 态下运行的模型 ID；background 组态为空
	lastCodingAt time.Time
	started      bool

	// failCount/nextRestartAt 跟踪"启动失败退避"：模型进程在未就绪前退出
	// （启动失败/崩溃）时累加计数，退避窗口内不重复拉起同一模型，防止必然失败
	// 的启动（如 vLLM 因 vm.overcommit_memory 取消启动）被请求风暴反复触发。
	// 模型就绪后清零。failBackoff 为基础退避时长（翻倍递增，上限 5min）。
	failCount     map[string]int
	nextRestartAt map[string]time.Time
	failBackoff   time.Duration

	// lastActiveAt 记录每个本地调度模型最近一次被请求（或首次就绪，由 markSlotReady
	// 锚定）的时间，用于休眠判定。inflight 记录每个本地调度模型当前在途请求数，由
	// 代理层 ModelEnter/ModelLeave 维护，休眠前要求为 0，避免停掉仍有人使用的进程。
	// no_pool 休眠模型的全部流量都是按模型 ID 的直连请求，经 TouchModel/ModelEnter
	// 完整观测，故闲置判定不失真。均由 s.mu 保护。
	lastActiveAt map[string]time.Time
	inflight     map[string]int
}

// maxStartupBackoff 是启动失败退避的上限。
const maxStartupBackoff = 5 * time.Minute

// 静态错误：动态上下文（模型 ID、重试时刻、GPU 占用方）经 %w 包装附加，
// 错误身份稳定，调用方可用 errors.Is 判别。
var (
	errModelNotConfigured  = errors.New("model is not configured in scheduling")
	errStartupBackoff      = errors.New("model failed to start repeatedly")
	errNotWokenBySwitch    = errors.New("model not woken by group switch")
	errGPULockedByResident = errors.New("gpu 被常驻模型独占（全程在线不可抢占），模型无法加载")
)

// New 基于调度配置创建一个调度器。日志走全局 log（[scheduler] 前缀）。
func New(cfg *config.SchedulingConfig, lease time.Duration, sw config.SwitchConfig, client *http.Client) *Scheduler {
	return &Scheduler{
		cfg:           cfg,
		lease:         lease,
		sw:            sw,
		client:        client,
		probeInterval: 5 * time.Second,
		procs:         make(map[string]*procSlot),
		expected:      make(map[string]bool),
		failCount:     make(map[string]int),
		nextRestartAt: make(map[string]time.Time),
		failBackoff:   30 * time.Second,
		lastActiveAt:  make(map[string]time.Time),
		inflight:      make(map[string]int),
	}
}

// SetProbe 覆盖就绪探测函数（主要用于测试）。
func (s *Scheduler) SetProbe(f func(ctx context.Context, url string) bool) *Scheduler {
	s.probe = f
	return s
}

// SetKeepOnShutdown 设置退出时是否保留全部模型进程（不随代理退出而杀，
// coding 与 background 一视同仁）；保留的进程在下次启动时由 launchSlot 的
// 接管逻辑（tryAdopt）检测并复用，不重新加载模型。与 SetStateFile 搭配时，
// 退出状态（模式 + 进程 PID）持久化到状态文件，下次启动按状态恢复：
// 重启前是 coding 态则恢复 coding 态（接管存活的 coding 进程，不拉 background 组），
// 重启前是 background 态则按 PID 接管保留的 background 成员。
func (s *Scheduler) SetKeepOnShutdown(v bool) *Scheduler {
	s.keepOnShutdown = v
	return s
}

// SetTimings 热更新 lease 与 switch 时序参数（Loop 每轮重读 lease，下一 tick 生效）。
func (s *Scheduler) SetTimings(lease time.Duration, sw config.SwitchConfig) {
	s.mu.Lock()
	s.lease = lease
	s.sw = sw
	s.mu.Unlock()
}

// SetActiveCount 注入在途请求计数函数，用于切换时优雅排空。
func (s *Scheduler) SetActiveCount(f func() int64) *Scheduler {
	s.activeCount = f
	return s
}

// Start 启动调度器：并行加载常驻默认 background 组并等待全部就绪。未配置默认组
// （无 background 条目）时不启动本地进程，留待首个模型请求触发切换。
func (s *Scheduler) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return nil
	}
	s.started = true
	s.mu.Unlock()
	// 严格接管清单仅在初始加载期间有效：无论本方法从哪条路径返回（成功/抢占
	// 豁免/错误），加载完成后都清空，后续切换恢复按模型身份接管的常规行为。
	defer func() {
		s.mu.Lock()
		s.adoption = nil
		s.mu.Unlock()
	}()
	// 重启状态恢复（keepOnShutdown + 状态文件）：重启前是什么样，重启后还是
	// 什么样。coding 态退出且 coding 进程存活：接管后直接回到 coding 态，跳过
	// 初始 background 组加载；background 态退出：保留成员由初始组加载按 PID 接管。
	// 状态文件在初始加载成功后才消费；加载失败退出时保留文件，下次启动仍可恢复。
	if st := s.loadState(); st != nil {
		if s.restoreState(ctx, st) {
			s.clearStateFile()
			return nil
		}
	}
	group := s.cfg.DefaultBackgroundGroup()
	if len(group) == 0 {
		log.WithCtx(ctx).Infof("[scheduler] no default background model; local processes stay idle until first model request")
		return nil
	}
	// 与其余 switchTo 调用方（ensureCoding/ensureBackground/ensureOnDemandBackground）
	// 一致：持 switchMu 串行化初始加载。否则初始加载等待期间，按需拉起的 GPU 驱逐
	// （acquireGPU）会杀掉组内仍在加载的成员，waitReady 将其误判为"启动失败"，
	// Start 对该错误 FATAL（抢占豁免不覆盖此路径）。
	// initialLoad 标记期间，按需 background 请求可抢占本次加载（见
	// preemptLowerPriority）：被取消的只是就绪等待，其余成员继续在后台加载并由
	// 探活循环接管，手动切换不必等整个初始加载完成。
	s.mu.Lock()
	s.initialLoad = true
	s.mu.Unlock()
	s.switchMu.Lock()
	_, err := s.switchTo(ctx, group, config.ModeBackground)
	s.switchMu.Unlock()
	s.mu.Lock()
	s.initialLoad = false
	s.mu.Unlock()
	if err != nil {
		// 调用方 ctx 已取消（Ctrl+C 优雅关停）：Shutdown 会杀掉正在加载的成员，
		// 首次加载被打断不是错误——main.go 对 Start 的任何错误都会 Fatalf，必须放行。
		if ctx.Err() != nil {
			log.WithCtx(ctx).Infof("[scheduler] initial background start interrupted by shutdown: %v", err)
			return nil
		}
		// 若首次默认 background 组加载期间有更高优先级请求（coding，或按需
		// background）到达并抢占了它，则这不是致命错误：抢占方已在接管，
		// 而 main.go 对 Start 的任何错误都会 Fatalf。
		if s.wasPreempted() {
			log.WithCtx(ctx).Infof("[scheduler] initial background start preempted by higher-priority request; continuing")
			return nil
		}
		return fmt.Errorf("initial background start: %w", err)
	}
	// 初始加载成功：消费状态文件（保留进程已全部接管/清理，陈旧快照不再需要）。
	s.clearStateFile()
	return nil
}

// Shutdown 优雅退出时调用。keepOnShutdown 开启时不杀任何模型进程（coding 与
// background 均保留），下次启动由 tryAdopt 检测并接管，模型不随代理重启而
// 重新加载；否则按端口接管真实服务进程并整树终止，确保 setsid 派生的推理
// 服务不会残留占用端口/显存。
func (s *Scheduler) Shutdown() {
	s.mu.Lock()
	var slots []*procSlot
	for _, sl := range s.procs {
		if s.keepOnShutdown {
			continue
		}
		slots = append(slots, sl)
		// 清空槽位进程引用：主动关停不是启动失败，迟到的 reap 不应记录失败。
		sl.cmd = nil
		sl.serverPID = 0
	}
	s.mu.Unlock()
	deadline := time.Now().Add(s.sw.KillTimeout)
	for _, sl := range slots {
		s.stopSlotProcess(sl, deadline)
		if sl.logFile != nil {
			_ = sl.logFile.Close()
		}
	}
	if s.keepOnShutdown {
		// 持久化当前状态（模式 + 租约锚点 + 各槽位进程 PID）：下次启动按状态恢复——
		// coding 态退出恢复 coding 态（接管存活的 coding 进程，不拉 background 组），
		// background 态退出按 PID 接管保留的成员。写入失败不阻塞退出。
		s.saveState()
		s.mu.Lock()
		n := len(s.procs)
		s.mu.Unlock()
		if n > 0 {
			log.WithCtx(context.Background()).Infof("[scheduler] %d model process(es) kept running (state persisted, will be restored on next startup)", n)
		}
	} else {
		// 全部进程被杀：没有可接管的保留进程，删除陈旧状态文件。
		s.clearStateFile()
	}
}

// EnsureModel 确保指定模型 ID 的进程已就绪。
//   - background 模型：background 组态下返回其就绪 channel（未就绪则等待，成员
//     进程意外退出时由探活循环自动重启该成员）；coding 态下受租约保护。
//   - coding 模型：触发 coding 态切换（停止 background 组、独占运行），返回就绪 channel。
//
// 返回的 channel 关闭即代表该模型进程可用，调用方等待该 channel。
func (s *Scheduler) EnsureModel(ctx context.Context, modelID string) (chan struct{}, error) {
	entry := s.cfg.Entry(modelID)
	if entry == nil {
		return nil, fmt.Errorf("%w: %q", errModelNotConfigured, modelID)
	}
	if entry.Mode == config.ModeCoding {
		return s.ensureCoding(ctx, modelID)
	}
	return s.ensureBackground(ctx, modelID)
}

// TouchCoding 刷新开发租约时间。每次收到 coding 模式模型流量都应调用。
func (s *Scheduler) TouchCoding() {
	s.mu.Lock()
	s.lastCodingAt = time.Now()
	s.mu.Unlock()
}

// TouchModel 刷新指定模型最近一次被请求的时间。代理层在命中本地 background 调度
// 模型时调用，用于休眠判定（距最近一次请求超过 sleep_timeout 且无在途请求才睡）。
func (s *Scheduler) TouchModel(modelID string) {
	s.mu.Lock()
	s.lastActiveAt[modelID] = time.Now()
	s.mu.Unlock()
}

// ModelEnter 把指定模型的在途请求计数 +1。代理层转发到本地调度模型前调用。
func (s *Scheduler) ModelEnter(modelID string) {
	s.mu.Lock()
	s.inflight[modelID]++
	s.mu.Unlock()
}

// ModelLeave 把指定模型的在途请求计数 -1（下限 0）。代理层请求结束时调用。
func (s *Scheduler) ModelLeave(modelID string) {
	s.mu.Lock()
	if s.inflight[modelID] > 0 {
		s.inflight[modelID]--
	}
	s.mu.Unlock()
}

// CodingModel 返回当前 coding 态下运行的模型条目 key（background 组态为空串）。
// 供代理层在多个条目共享同一 served 模型 ID 时优先命中正在运行的 coding 条目。
func (s *Scheduler) CodingModel() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.codingModel
}

// IsCodingActive 报告当前是否处于开发状态：coding 模式模型进程正在运行
// （服务中或加载中）。进程已退出时返回 false——死亡的 coding 进程不占用
// background 模型，也不应让 background 请求在租约窗口内持续被 503 拒绝；
// 租约到期后的自动切回由 Loop 的租约分支负责。
func (s *Scheduler) IsCodingActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.codingProcRunningLocked()
}
