package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"llama_proxy/internal/httpx"
	"llama_proxy/internal/meta"
)

// model_metrics.go 当前 coding 模型的性能指标采集：作为 GPU 轮询循环的 sidecar
// 运行（见 gpustats.Poller.SetSidecar），与 GPU 状态共用 gpu_sample_interval_seconds
// 采样频率，结果挂在 GPU 快照的 model 字段上随 SSE 一起推送（不入库）。
//
// 支持两种引擎，按指标名前缀识别：llama.cpp（llamacpp:*）与 vLLM（vllm:*）。
// 引擎缺失的指标在派生结果中省略，前端按字段有无渲染。

// collectCodingModelMetrics GPU 采样 sidecar：采集当前活跃 coding 模型的 /metrics
// 并计算引擎自适应的派生指标。无活跃 coding 模型时返回 nil（快照中省略 model 字段）。
func (s *Server) collectCodingModelMetrics(ctx context.Context) json.RawMessage {
	if s.scheduler == nil {
		return nil
	}
	id := s.scheduler.Snapshot().CodingModel
	if id == "" {
		return nil
	}
	out := map[string]any{"model": id}
	baseURL := s.scheduler.BaseURLFor(id)
	if baseURL == "" {
		out["available"] = false
		out["error"] = "not_ready" // 机器可读错误码：前端按语言映射本地化文案
	} else {
		out["base_url"] = baseURL
		derived, backend, err := s.fetchCodingModelMetrics(ctx, baseURL, s.scheduler.APIKeyFor(id))
		if err != nil {
			out["available"] = false
			out["error"] = "fetch_failed"
			out["detail"] = err.Error() // 诊断详情，前端仅作 title 提示
		} else {
			out["available"] = true
			out["backend"] = backend
			out["derived"] = derived
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return b
}

// apiModelMetrics 返回最新缓存的 coding 模型性能指标（随 GPU 采样循环采集，
// 共用 gpu_sample_interval_seconds 参数；尚未采集到时 available=false）。
func (s *Server) apiModelMetrics(c *gin.Context) {
	resp := map[string]any{"model": "", "available": false}
	if s.gpu != nil {
		if snap := s.gpu.Latest(); snap != nil && len(snap.Model) > 0 {
			var m map[string]any
			if json.Unmarshal(snap.Model, &m) == nil {
				resp = m
			}
		}
	}
	httpx.WriteJSON(c.Writer, http.StatusOK, resp)
}

// fetchCodingModelMetrics 抓取单个模型进程的 /metrics 并计算派生指标。
// 短超时（2s）：作为 GPU 采样循环的同步 sidecar，挂死的端点不应拖慢采样节奏。
func (s *Server) fetchCodingModelMetrics(ctx context.Context, baseURL, apiKey string) (map[string]any, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	u := metricsRoot(baseURL) + "/metrics"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, "", err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("metrics endpoint returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, "", err
	}
	m := meta.ParsePrometheusText(string(body))
	backend := detectMetricsBackend(m)
	return deriveMetrics(backend, m), backend, nil
}

// metricsRoot 由后端接入地址（通常带 /v1 前缀）推导 Prometheus 指标根地址：
// llama-server 与 vLLM 的 /metrics 均挂在根路径。
func metricsRoot(baseURL string) string {
	u := strings.TrimRight(baseURL, "/")
	return strings.TrimSuffix(u, "/v1")
}

// detectMetricsBackend 按指标名前缀识别引擎类型。
func detectMetricsBackend(m map[string]float64) string {
	for k := range m {
		switch {
		case strings.HasPrefix(k, "llamacpp:"):
			return "llamacpp"
		case strings.HasPrefix(k, "vllm:"):
			return "vllm"
		}
	}
	return "unknown"
}

// deriveMetrics 按引擎类型分派派生计算；未知引擎返回空表。
func deriveMetrics(backend string, m map[string]float64) map[string]any {
	switch backend {
	case "llamacpp":
		return deriveLlamaCpp(m)
	case "vllm":
		return deriveVllm(m)
	}
	return map[string]any{}
}

// deriveLlamaCpp 从 llama.cpp 指标计算派生值：
//   - 缓存命中率 = cached / (cached + prompt)
//   - prompt/decode 速度 = 对应 counter / 对应耗时 counter（启动以来均值）
//   - 投机解码接受率 = accepted / draft；平均草稿长度 = draft / drafts
func deriveLlamaCpp(m map[string]float64) map[string]any {
	g := func(name string) float64 { return m["llamacpp:"+name] }
	prompt := g("prompt_tokens_total")
	cached := g("prompt_tokens_cached_total")
	promptSec := g("prompt_seconds_total")
	pred := g("tokens_predicted_total")
	predSec := g("tokens_predicted_seconds_total")
	draft := g("spec_decode_num_draft_tokens_total")
	accepted := g("spec_decode_num_accepted_tokens_total")
	drafts := g("spec_decode_num_drafts_total")

	d := map[string]any{
		"prompt_tokens":    prompt,
		"cached_tokens":    cached,
		"generated_tokens": pred,
	}
	if sum := cached + prompt; sum > 0 {
		d["cache_hit_pct"] = cached / sum * 100
	}
	if promptSec > 0 {
		d["prompt_tok_per_sec"] = prompt / promptSec
	}
	if predSec > 0 {
		d["decode_tok_per_sec"] = pred / predSec
	}
	if draft > 0 {
		d["spec_accept_pct"] = accepted / draft * 100
	}
	if drafts > 0 {
		d["avg_draft_len"] = draft / drafts
		d["accepted_per_round"] = accepted / drafts
	}
	if v := g("requests_processing"); v > 0 {
		d["running_requests"] = v
	}
	if v := g("requests_deferred"); v > 0 {
		d["queued_requests"] = v
	}
	if v := g("n_tokens_max"); v > 0 {
		d["max_seq_len"] = v
	}
	return d
}

// deriveVllm 从 vLLM 指标计算派生值。vLLM 各版本指标名有差异，
// 所有字段均按"存在才算"处理，缺失即省略：
//   - 缓存命中率 = prefix cache 命中比（较新版本提供）
//   - decode 速度 = 1 / 平均 TPOT（time_per_output_token 直方图；单流口径，
//     并发批处理下实际吞吐更高）
//   - 首 Token 延迟 = time_to_first_token 直方图均值
//   - KV cache 占用 = gpu_cache_usage_perc
func deriveVllm(m map[string]float64) map[string]any {
	g := func(name string) (float64, bool) {
		v, ok := m["vllm:"+name]
		return v, ok
	}
	d := map[string]any{}
	if prompt, ok := g("prompt_tokens_total"); ok {
		d["prompt_tokens"] = prompt
	}
	if gen, ok := g("generation_tokens_total"); ok {
		d["generated_tokens"] = gen
	}
	if queries, ok := g("prefix_cache_queries_total"); ok && queries > 0 {
		hits, _ := g("prefix_cache_hits_total")
		d["cache_hit_pct"] = hits / queries * 100
	}
	if sum, ok := g("time_per_output_token_seconds_sum"); ok && sum > 0 {
		if count, ok2 := g("time_per_output_token_seconds_count"); ok2 && count > 0 {
			d["decode_tok_per_sec"] = count / sum
		}
	}
	if sum, ok := g("time_to_first_token_seconds_sum"); ok {
		if count, ok2 := g("time_to_first_token_seconds_count"); ok2 && count > 0 {
			d["ttft_ms"] = sum / count * 1000
		}
	}
	if v, ok := g("gpu_cache_usage_perc"); ok {
		d["kv_cache_usage_pct"] = v * 100
	}
	if v, ok := g("num_requests_running"); ok {
		d["running_requests"] = v
	}
	if v, ok := g("num_requests_waiting"); ok {
		d["queued_requests"] = v
	}
	// 投机解码：优先直读的接受率 gauge；否则按 draft/accepted counter 计算。
	// 不同版本指标名有差异，逐一尝试候选名。
	if v, ok := g("spec_decode_draft_acceptance_rate"); ok {
		d["spec_accept_pct"] = v * 100
	} else {
		accepted, okA := gAny(m, "vllm:spec_decode_num_accept_tokens_total", "vllm:spec_decode_num_accept_tokens")
		draft, okD := gAny(m, "vllm:spec_decode_num_draft_tokens_total", "vllm:spec_decode_num_draft_tokens")
		drafts, okR := gAny(m, "vllm:spec_decode_num_drafts_total", "vllm:spec_decode_num_drafts")
		if okA && okD && draft > 0 {
			d["spec_accept_pct"] = accepted / draft * 100
			if okR && drafts > 0 {
				d["accepted_per_round"] = accepted / drafts
				d["avg_draft_len"] = draft / drafts
			}
		}
	}
	return d
}

// gAny 按顺序尝试多个指标名，返回第一个存在的值。
func gAny(m map[string]float64, names ...string) (float64, bool) {
	for _, n := range names {
		if v, ok := m[n]; ok {
			return v, true
		}
	}
	return 0, false
}
