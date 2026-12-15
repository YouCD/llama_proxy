package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"llama_proxy/internal/config"
	"llama_proxy/internal/httpx"
	"llama_proxy/internal/scheduler"
)

func (s *Server) apiScheduler(c *gin.Context) {
	if s.scheduler == nil {
		httpx.WriteJSON(c.Writer, http.StatusNotFound, map[string]any{"error": "scheduler disabled"})
		return
	}
	httpx.WriteJSON(c.Writer, http.StatusOK, s.schedulerStatus())
}

// apiSchedulerSwitch 处理 POST /_proxy/scheduler/switch：面板手动触发调度器切换到指定模型。
// 校验通过后在后台执行切换（模型加载最长 startup_timeout，不能阻塞 HTTP 响应），
// 立即返回 202；完成后广播调度事件，面板经 SSE 自动刷新状态。
//
//	body: {"model": "<scheduling 中配置的模型 ID>"}
func (s *Server) apiSchedulerSwitch(c *gin.Context) {
	if s.scheduler == nil {
		httpx.WriteJSON(c.Writer, http.StatusNotFound, map[string]any{"error": "scheduler disabled"})
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Model) == "" {
		httpx.WriteJSON(c.Writer, http.StatusBadRequest, map[string]any{"error": `body must be {"model": "<model id>"}`})
		return
	}
	modelID := strings.TrimSpace(req.Model)
	// 面板可能传条目 key，也可能传条目 served_models 中的别名（如 vLLM LoRA 名）；
	// 统一解析到规范条目 key 再执行切换。
	modelID, entry, ok := s.resolveSchedulingEntry(modelID)
	if !ok || entry == nil {
		httpx.WriteJSON(c.Writer, http.StatusBadRequest,
			map[string]any{"error": fmt.Sprintf("model %q is not configured in scheduling", modelID)})
		return
	}
	// 目标为 background 且 coding 租约仍活跃（非常驻）：ensureModel 会保护正在使用的
	// coding 进程跳过切换，此处提前给出明确提示。常驻模型始终在线，不受此限制。
	if entry.Mode == config.ModeBackground && !entry.Resident && s.scheduler.IsCodingActive() {
		httpx.WriteJSON(c.Writer, http.StatusOK, map[string]any{
			"status":  "skipped",
			"model":   modelID,
			"message": "coding lease active, background switch skipped",
		})
		return
	}
	// coding 模式手动切换同样续期开发租约，与流量驱动切换行为一致。
	if entry.Mode == config.ModeCoding {
		s.scheduler.TouchCoding()
	}
	s.pushSchedEvent("manual_switch", map[string]any{"model": modelID})
	// 用 Background ctx：切换是进程级动作，与本次 HTTP 请求生命周期解耦，
	// 客户端断开（关浏览器）不中断模型加载。
	go func() {
		_, err := s.scheduler.EnsureModel(context.Background(), modelID)
		if err != nil {
			s.pushSchedEvent("manual_switch_failed", map[string]any{"model": modelID, "error": err.Error()})
			return
		}
		if entry.Mode == config.ModeCoding {
			s.scheduler.TouchCoding()
		}
		s.pushSchedEvent("manual_switch_ready", map[string]any{"model": modelID})
	}()
	httpx.WriteJSON(c.Writer, http.StatusAccepted, map[string]any{"status": "switching", "model": modelID})
}

// schedulerReadiness 计算整体运行模式与就绪状态：coding 态下要求当前 coding 进程
// 就绪；background 组态下要求组内全部成员就绪。
//
// 只要求常驻组内参与代理池的成员就绪：
//   - no_pool 专用模型（含计划内休眠）不参与代理池流量；
//   - sleeping 成员是被调度器停掉的（闲置休眠，或被同卡换入的其他模型驱逐），
//     属计划内状态、不是加载中。两者若计入，面板会永久停在“加载中”。
func schedulerReadiness(snap scheduler.Snapshot) (string, bool) {
	for _, st := range snap.Models {
		if st.Running && st.Mode == "coding" {
			return "coding", st.ID == snap.CodingModel && st.Ready
		}
	}
	if len(snap.Group) > 0 {
		for _, st := range snap.Models {
			if st.InGroup && !st.NoPool && !st.Sleeping && !st.Ready {
				return "background", false
			}
		}
		return "background", true
	}
	return "", false
}

// schedulerModelItems 把调度快照的模型条目转为面板列表项。
// active 表示当前已就绪且可直连——coding 进程须为当前 coding 模型；background 须
// 处于可服务状态：coding 态下幸存的模型（resident 或纯 CPU，后者不占显存、切换
// 不停）仍在线，声明了 gpu 的非 resident 成员在 coding 态全部停止（含按需加载的
// 成员）。
func schedulerModelItems(snap scheduler.Snapshot) []map[string]any {
	models := make([]map[string]any, 0, len(snap.Models))
	for _, st := range snap.Models {
		active := st.Ready && ((st.Mode == "coding" && snap.CodingModel == st.ID) ||
			(st.Mode == "background" && (st.Resident || st.GPU == "" || snap.CodingModel == "")))
		m := map[string]any{
			"id":       st.ID,
			"mode":     st.Mode,
			"running":  st.Running,
			"ready":    st.Ready,
			"in_group": st.InGroup,
			"resident": st.Resident,
			"gpu":      st.GPU,
			"no_pool":  st.NoPool,
			"sleeping": st.Sleeping,
			"pid":      nil,
			"active":   active,
		}
		if st.PID != 0 {
			m["pid"] = st.PID
		}
		if st.FailCount > 0 {
			m["fail_count"] = st.FailCount
			if st.NextRetry != nil {
				m["next_retry"] = st.NextRetry.UTC().Format(time.RFC3339)
			}
		}
		if st.LoadStartedAt != nil {
			m["load_started_at"] = st.LoadStartedAt.UTC().Format(time.RFC3339)
		}
		if st.LoadDuration > 0 {
			m["load_ms"] = st.LoadDuration.Milliseconds()
		}
		models = append(models, m)
	}
	return models
}

// apiRequest 处理 GET（详情）/ DELETE（删除）/_proxy/request/{id}，方法分派与旧版一致。
func (s *Server) schedulerStatus() map[string]any {
	if s.scheduler == nil {
		return map[string]any{"enabled": false}
	}
	snap := s.scheduler.Snapshot()
	mode, allReady := schedulerReadiness(snap)

	status := map[string]any{
		"enabled":        true,
		"mode":           mode,
		"ready":          allReady,
		"coding_active":  s.scheduler.IsCodingActive(),
		"coding_model":   snap.CodingModel,
		"group":          snap.Group,
		"last_coding_at": nil,
	}
	if snap.SwitchTarget != "" {
		status["switch_target"] = snap.SwitchTarget
	}
	if !snap.LastCodingAt.IsZero() {
		status["last_coding_at"] = snap.LastCodingAt.UTC()
		status["lease_seconds"] = int(snap.Lease.Seconds())
		idleSeconds := int(time.Since(snap.LastCodingAt).Seconds())
		status["idle_seconds"] = idleSeconds
		remaining := snap.Lease - time.Since(snap.LastCodingAt)
		if remaining > 0 {
			status["lease_remaining_seconds"] = int(remaining.Seconds())
		} else {
			status["lease_remaining_seconds"] = 0
		}
	}

	// 面板模型列表：Snapshot 已按字典序列出全部 scheduling 条目及运行时状态。
	status["models"] = schedulerModelItems(snap)

	s.schedMu.RLock()
	events := append([]map[string]any(nil), s.schedEvents...)
	s.schedMu.RUnlock()
	status["events"] = events
	return status
}

// handleModels 让路由器自身应答 OpenAI 兼容的 GET /v1/models。
// 返回占位模型 llm_proxy（轮询模型列表）、所有后端的 name（客户端模型 ID）与本地
// 调度模型条目 key / served_models：请求 llm_proxy 走负载均衡，请求后端 name 直连该后端
// （model 字段自动改写为上游模型 ID），请求调度条目 key 或 served_models 别名（如
// vLLM base + LoRA）直连对应本地调度进程。不转发到后端，也不记录。
