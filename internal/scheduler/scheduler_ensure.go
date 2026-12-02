package scheduler

// scheduler_ensure.go 请求驱动的“确保就绪”路径：coding 模型独占切换（ensureCoding）、
// background 组成员的常驻/按需就绪（ensureBackground / ensureOnDemandBackground）。

import (
	"context"
	"errors"
	"fmt"
	"time"

	"llama_proxy/internal/config"

	"github.com/youcd/toolkit/log"
)

// ensureCoding 确保 coding 模型进程已就绪：已就绪直接返回；进程在运行但未就绪
// （启动超时后等待探活）时返回其就绪 channel；进程缺失/已退出时触发 coding 态切换。
func (s *Scheduler) ensureCoding(ctx context.Context, modelID string) (chan struct{}, error) {
	s.mu.Lock()
	sl := s.procs[modelID]
	if sl != nil && sl.running() {
		ch := sl.readyCh
		s.mu.Unlock()
		return ch, nil
	}
	// 启动失败退避：模型刚因启动失败/崩溃退出且退避窗口未过时，不重复拉起
	// （避免必然失败的启动被请求风暴反复触发），直接返回明确错误。
	if s.backoffActiveLocked(modelID) {
		nt := s.nextRestartAt[modelID]
		n := s.failCount[modelID]
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: %q (%d time(s) in a row; retrying at %s)",
			errStartupBackoff, modelID, n, nt.Format(time.RFC3339))
	}
	s.mu.Unlock()

	// 高优先级请求抢占在途的更低优先级切换（background 组加载；或切换到其他
	// coding 模型时抢占正在加载的同级 coding 切换），先于获取 switchMu。
	s.preemptLowerPriority(ctx, config.ModeCoding, modelID)

	s.switchMu.Lock()
	defer s.switchMu.Unlock()

	// 二次检查：被抢占的 background 切换完成后，本模型可能已就绪或在途。
	s.mu.Lock()
	sl = s.procs[modelID]
	if sl != nil && sl.running() {
		ch := sl.readyCh
		s.mu.Unlock()
		return ch, nil
	}
	s.mu.Unlock()

	chs, err := s.switchTo(ctx, []string{modelID}, config.ModeCoding)
	ch := chs[modelID]
	return ch, err
}

// ensureBackground 确保 background 模型进程已就绪：default 组成员走常驻路径
// （background 组态下成员缺失触发整组切换、成员已退出立即重启该成员（只重启该
// 成员）；coding 态下租约活跃时跳过切换，防御性保留：代理层已对此场景返回 503）；
// default 组之外的成员走按需路径：不随启动加载，收到请求才单独拉起，与其余运行中
// 成员并行，不做整组切换。
func (s *Scheduler) ensureBackground(ctx context.Context, modelID string) (chan struct{}, error) {
	group := s.cfg.DefaultBackgroundGroup()
	isMember := false
	for _, id := range group {
		if id != modelID {
			continue
		}
		isMember = true
		e := s.cfg.Entry(modelID)
		s.mu.Lock()
		coding := s.codingModel != ""
		sl := s.procs[modelID]
		sleeping := sl != nil && sl.sleeping
		s.mu.Unlock()
		// 常驻模型：coding 态下同样常驻。在运行→直接返回就绪 channel；已退出→
		// 原地重启（同 background 组态），不按 coding 租约跳过切换。
		if e != nil && e.Resident && sl != nil {
			if !sl.running() {
				s.restartMember(ctx, modelID)
			}
			ch := sl.readyCh
			return ch, nil
		}
		// 成员在运行（background 组态，或 coding 态下幸存的纯 CPU 成员——不占显存、
		// 切换不停）：直接等待其就绪 channel。
		if sl != nil && sl.running() {
			ch := sl.readyCh
			return ch, nil
		}
		// 休眠成员（闲置被停）：直接请求即唤醒路径——原地重启并等新进程就绪。
		// 组切换不打扰休眠，但按其模型 ID 直连必须唤醒。
		if sleeping {
			s.restartMember(ctx, modelID)
			ch := sl.readyCh
			return ch, nil
		}
		// background 组态：成员确认退出时立即重启该成员，其余成员不受影响。
		if !coding && sl != nil {
			s.restartMember(ctx, modelID)
			ch := sl.readyCh
			return ch, nil
		}
		// coding 态且租约仍活跃（成员未运行，如声明了 gpu 被停让显存的成员）：
		// 跳过切换，避免杀掉正在使用的 coding 进程。代理层已对此场景返回 503，
		// 此处防御性保留。
		if coding && s.codingLeaseActive() {
			log.WithCtx(ctx).Infof("[scheduler] skip %s switch: coding lease still active", modelID)
			ch := make(chan struct{})
			return ch, nil
		}
		break
	}
	if !isMember {
		// default 组之外的 background：不随启动加载，收到请求才单独拉起。
		return s.ensureOnDemandBackground(ctx, modelID)
	}

	s.switchMu.Lock()
	defer s.switchMu.Unlock()

	// 二次检查：等待 switchMu 期间状态可能已变化（如 coding 切换完成又空闲切回）。
	s.mu.Lock()
	coding := s.codingModel != ""
	sl := s.procs[modelID]
	s.mu.Unlock()
	if !coding && sl != nil && sl.running() {
		return sl.readyCh, nil
	}

	chs, err := s.switchTo(ctx, group, config.ModeBackground)
	ch := chs[modelID]
	if ch == nil {
		// 防御：switchTo 对休眠成员不返回就绪 channel（组切换不打扰休眠）。上方首段
		// 检查本应已唤醒休眠成员；若仍走到这里，返回显式错误而非 nil channel
		// （nil channel 会让代理层永久阻塞）。
		return nil, fmt.Errorf("%w: %s", errNotWokenBySwitch, modelID)
	}
	return ch, err
}

// ensureOnDemandBackground 确保 default 组之外的 background 模型进程已就绪：
// 未启动则单独拉起（与其余运行中成员并行，不做整组切换、不停其他进程）；已启动
// 直接返回其就绪 channel。拉起期间登记为在途 background 切换，可被更高优先级的
// coding 请求抢占（抢占后 coding 切换的 stopAll 会杀掉刚启动的进程，本次等待收到
// 取消错误返回）。启动失败退避策略与组内成员一致。
func (s *Scheduler) ensureOnDemandBackground(ctx context.Context, modelID string) (chan struct{}, error) {
	e := s.cfg.Entry(modelID)
	s.mu.Lock()
	sl := s.procs[modelID]
	if sl != nil && sl.running() {
		ch := sl.readyCh
		s.mu.Unlock()
		return ch, nil
	}
	// 启动失败退避：模型刚因启动失败/崩溃退出且退避窗口未过时，不重复拉起
	// （避免必然失败的启动被请求风暴反复触发），直接返回明确错误。
	if s.backoffActiveLocked(modelID) {
		nt := s.nextRestartAt[modelID]
		n := s.failCount[modelID]
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: %q (%d time(s) in a row; retrying at %s)",
			errStartupBackoff, modelID, n, nt.Format(time.RFC3339))
	}
	s.mu.Unlock()

	// coding 请求可在拉起期间抢占本次加载（background 优先级低于 coding）。
	s.preemptLowerPriority(ctx, config.ModeBackground, modelID)

	s.switchMu.Lock()
	defer s.switchMu.Unlock()

	// 二次检查：等待 switchMu 期间状态可能已变化（如另一请求已拉起本模型）。
	s.mu.Lock()
	sl = s.procs[modelID]
	running := sl != nil && sl.running()
	s.mu.Unlock()
	if running {
		return sl.readyCh, nil
	}

	// per-GPU 独占仲裁：同卡已有非 resident 模型在跑时先将其优雅驱逐。
	if err := s.acquireGPU(ctx, modelID); err != nil {
		return nil, err
	}

	slot := s.launchSlot(ctx, modelID)

	// 登记在途切换（可被 coding 抢占），等待就绪。
	switchCtx, switchCancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.switchTarget = modelID
	s.switchMode = config.ModeBackground
	s.switchCancel = switchCancel
	s.mu.Unlock()
	defer func() {
		switchCancel()
		s.mu.Lock()
		s.clearSwitchInflightLocked()
		s.mu.Unlock()
	}()

	if err := s.waitReady(switchCtx, modelID, e.ReadinessURL, e.APIKey, s.sw.StartupTimeout, true); err != nil {
		s.mu.Lock()
		preempted := s.preempted
		s.mu.Unlock()
		switch {
		case errors.Is(err, context.Canceled) && preempted:
			log.WithCtx(ctx).Infof("[scheduler] on-demand start of %s preempted by higher-priority request", modelID)
		case errors.Is(err, context.Canceled):
			// 调用方 ctx 取消（优雅关停）：与抢占区分，避免日志误报。
			log.WithCtx(ctx).Infof("[scheduler] on-demand start of %s canceled (shutdown in progress)", modelID)
		default:
			// 进程可能仍在加载（如启动超时）：槽位仍在 procs/expected 中，
			// reconcile 探活循环就绪后会接管并关闭 readyCh。
			log.WithCtx(ctx).Warnf("[scheduler] on-demand start of %s failed: %v", modelID, err)
		}
		return slot.readyCh, err
	}
	s.markSlotReady(modelID)
	log.WithCtx(ctx).Infof("[scheduler] %s ready (on-demand, outside default group)", modelID)
	return slot.readyCh, nil
}
