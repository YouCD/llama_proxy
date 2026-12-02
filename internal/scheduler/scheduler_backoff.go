package scheduler

// scheduler_backoff.go 休眠判定与启动失败退避：闲置检测（idleForSleep）、coding 租约
// 状态（codingLeaseActive 等）以及失败计数/退避窗口管理（*StartupFail*）。

import (
	"time"

	"llama_proxy/internal/config"
)

// idleForSleep 报告指定模型是否闲置到可休眠：无在途请求，且距最近一次请求（或
// 首次就绪）已超过 timeout。
func (s *Scheduler) idleForSleep(id string, timeout time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inflight[id] > 0 {
		return false
	}
	last := s.lastActiveAt[id]
	return !last.IsZero() && time.Since(last) > timeout
}

// codingSlotReadyLocked 报告当前 coding 模型槽位是否已就绪。调用方须持有 s.mu。
func (s *Scheduler) codingSlotReadyLocked() bool {
	if s.codingModel == "" {
		return false
	}
	sl := s.procs[s.codingModel]
	return sl != nil && sl.readyOK
}

// slotDeadLocked 报告槽位进程是否已确认退出：槽位被移除（切换已接管），或
// 包装命令与接管的真实服务都不在运行。调用方须持有 s.mu。
func (s *Scheduler) slotDeadLocked(id string) bool {
	sl := s.procs[id]
	return sl == nil || !sl.running()
}

// recordStartupFailLocked 记录一次进程退出（未就绪即退出或就绪后崩溃），
// 返回下次允许重启的时间：第 1 次允许立即重试，之后按 failBackoff 翻倍
// 退避、上限 maxStartupBackoff。调用方须持有 s.mu。
func (s *Scheduler) recordStartupFailLocked(id string) time.Time {
	s.failCount[id]++
	n := s.failCount[id]
	if n <= 1 {
		return time.Time{}
	}
	backoff := s.failBackoff
	for i := 1; i < n-1 && backoff < maxStartupBackoff; i++ {
		backoff *= 2
	}
	if backoff > maxStartupBackoff {
		backoff = maxStartupBackoff
	}
	nt := time.Now().Add(backoff)
	s.nextRestartAt[id] = nt
	return nt
}

// clearStartupFailLocked 模型就绪后清零失败计数与退避。调用方须持有 s.mu。
func (s *Scheduler) clearStartupFailLocked(id string) {
	delete(s.failCount, id)
	delete(s.nextRestartAt, id)
}

// backoffActiveLocked 报告指定模型是否仍处于启动失败退避窗口内。调用方须持有 s.mu。
func (s *Scheduler) backoffActiveLocked(id string) bool {
	nt, ok := s.nextRestartAt[id]
	return ok && time.Now().Before(nt)
}

// codingLeaseActive 报告 coding 租约当前是否活跃：coding 模式模型进程在运行，
// 且最后一次 coding 流量仍在租约窗口内（租约过期后允许切回 background 组）。
func (s *Scheduler) codingLeaseActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.codingProcRunningLocked() && s.lease > 0 &&
		!s.lastCodingAt.IsZero() && time.Since(s.lastCodingAt) < s.lease
}

// codingProcRunningLocked 报告是否有 coding 模式模型进程正在运行。
// 调用方须持有 s.mu。
func (s *Scheduler) codingProcRunningLocked() bool {
	for id, sl := range s.procs {
		if !sl.running() {
			continue
		}
		if e := s.cfg.Entry(id); e != nil && e.Mode == config.ModeCoding {
			return true
		}
	}
	return false
}

// apiBaseFromReadiness 从就绪探测地址推导 llama-server API 基址（scheme://host:port/v1）。
// readiness_url 可能带任意路径（如 /health、/v1/models），仅取其 origin 部分并拼上 /v1，
