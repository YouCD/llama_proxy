package scheduler

// scheduler_gpu.go per-GPU 独占仲裁：同卡已有非 resident 模型运行时，先优雅驱逐
// （排空在途请求、杀进程、等显存释放）再放行新模型加载。

import (
	"context"
	"fmt"
	"time"

	"github.com/youcd/toolkit/log"
)

// acquireGPU 在启动模型 id 前做 per-GPU 独占仲裁：id 声明了 gpu 且同卡上已有
// 另一个模型 O 在运行/加载中时，先把 O 优雅驱逐（排空其在途请求、杀进程、
// 等显存释放），O 的槽位置为休眠态（reconcile 不自动拉起，避免与新模型互相
// 复活的崩溃循环），随后调用方继续加载 id。O 为 resident 时拒绝换入——常驻
// 模型独占该卡显存，杀掉会破坏全程在线契约。未声明 gpu 的模型恒放行。
// 调用方须持有 switchMu（与整组切换/其他单模型拉起互斥）。
func (s *Scheduler) acquireGPU(ctx context.Context, id string) error {
	e := s.cfg.Entry(id)
	if e == nil || e.GPU == "" {
		return nil
	}
	s.mu.Lock()
	var owner string
	var ownerSlot *procSlot
	for oid, sl := range s.procs {
		if oid == id || sl == nil || !sl.running() {
			continue
		}
		if oe := s.cfg.Entry(oid); oe != nil && oe.GPU == e.GPU {
			owner, ownerSlot = oid, sl
			break
		}
	}
	s.mu.Unlock()
	if owner == "" {
		return nil
	}
	if oe := s.cfg.Entry(owner); oe.Resident {
		return fmt.Errorf("%w: gpu=%s resident=%s requested=%s", errGPULockedByResident, e.GPU, owner, id)
	}
	log.WithCtx(ctx).Infof("[scheduler] gpu %s busy with %s: evicting to load %s", e.GPU, owner, id)
	// 优雅排空 owner 的在途请求（上限 drain_timeout，超时强制停止，同整组切换语义）。
	if s.sw.DrainTimeout > 0 {
		deadline := time.Now().Add(s.sw.DrainTimeout)
		for {
			s.mu.Lock()
			n := s.inflight[owner]
			s.mu.Unlock()
			if n == 0 || time.Now().After(deadline) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	// 杀前读显存基线：驱动异步回收显存慢于进程退出，等释放完再启动新模型，
	// 否则大显存模型加载会 OOM 崩溃循环。
	gpuBaseline := gpuBaselineTotal(ctx)
	s.suspendSlot(ctx, owner, ownerSlot)
	s.waitForGPURelease(ctx, gpuBaseline, 60*time.Second)
	return nil
}
