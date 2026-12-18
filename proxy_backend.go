package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"llama_proxy/internal/config"

	"github.com/youcd/toolkit/log"
)

// 静态错误：动态上下文（模型 ID、规则名）经 %w 包装附加。
var (
	errRoutingPoolEmpty  = errors.New("routing rule matched but pool has no available backend")
	errNoBackend         = errors.New("no backend selected: configure backends.list")
	errUnknownModel      = errors.New("unknown model: use \"llm_proxy\" for load-balanced routing or one of the configured model ids (backend name or model)")
	errModelReadyTimeout = errors.New("timed out waiting for model ready")
	errModelNotReady     = errors.New("model not ready")
)

func (s *Server) selectBackend(ctx context.Context, _ http.ResponseWriter, r *http.Request, reqModel string) (*backendCandidate, string, func(map[string]bool) *backendCandidate, error) {
	// 具体模型 ID：直连对应后端/本地进程（不使用 routing 规则）。
	if reqModel != "" && reqModel != ProxyModelID {
		cand, err := s.selectSpecificBackend(ctx, reqModel)
		if err != nil {
			return nil, r.URL.RawQuery, nil, err
		}
		return cand, r.URL.RawQuery, noFailover, nil
	}

	first, nextFn, err := s.selectPooledBackend(r)
	if err != nil {
		return nil, "", nil, err
	}

	if err := config.ValidateBackendURL(first.url); err != nil {
		return nil, "", nil, fmt.Errorf("invalid backend URL: %w", err)
	}
	return first, r.URL.RawQuery, nextFn, nil
}

// selectPooledBackend 从路由规则子池或全量池选取首个转发目标与故障转移函数：
// 命中 routing 规则时只从 pool 标签子池选点（请求失败自动转移到子池内下一个未
// 尝试的后端）；未命中时从全量池选点。无可用后端时返回错误。
func (s *Server) selectPooledBackend(r *http.Request) (*backendCandidate, func(map[string]bool) *backendCandidate, error) {
	if rule := s.matchRoutingRule(r); rule != nil {
		return s.selectFromRoutingRule(rule)
	}
	if s.balancer != nil {
		if b := s.balancer.Select(); b != nil {
			return candidateOf(b), s.nextBalancerCandidate, nil
		}
	}
	if s.balancer == nil {
		return nil, nil, errNoBackend
	}
	return nil, nil, errNoBackend
}

// selectFromRoutingRule 从命中路由规则的 pool 标签子池选点：请求失败时自动转移到
// 子池内下一个未尝试的后端；子池无可用后端时返回错误。
func (s *Server) selectFromRoutingRule(rule *routeRule) (*backendCandidate, func(map[string]bool) *backendCandidate, error) {
	if s.balancer != nil {
		if b := s.balancer.SelectFromTag(rule.pool); b != nil {
			pool := rule.pool
			nextFn := func(exclude map[string]bool) *backendCandidate {
				if b := s.balancer.SelectFromTagExcluding(pool, exclude); b != nil {
					return candidateOf(b)
				}
				return nil
			}
			return candidateOf(b), nextFn, nil
		}
	}
	return nil, nil, fmt.Errorf("%w: rule %q pool %q", errRoutingPoolEmpty, rule.name, rule.pool)
}

// selectSpecificBackend 按具体模型 ID 直连部署该模型的目标：
//  1. 本地调度进程（scheduling 模型条目，请求该模型 ID 时启动/切换并等待就绪，
//     coding 模式同时续期开发租约；background 条目在 coding 租约仍活跃时进程被
//     占用，返回 503）。条目 key 之外，条目 served_models 声明的 ID（如 vLLM
//     base + LoRA 的 adapter 名）也命中同一进程，请求体 model 字段原样透传；
//  2. 代理池内 name 等于该模型 ID 的后端（name 是客户端模型 ID，唯一）：
//     转发时 model 字段自动改写为该后端声明的上游模型 ID，API key 自动注入；
//  3. 兼容路径：代理池内 model 字段等于该模型 ID 的后端（旧配置以 model 作为模型 ID）。
func (s *Server) selectSpecificBackend(ctx context.Context, reqModel string) (*backendCandidate, error) {
	sc := s.schedulingConfig()
	if sc != nil && s.scheduler != nil {
		if key, entry, ok := s.resolveSchedulingEntry(reqModel); ok {
			// 调度器内部统一按条目 key 追踪进程（EnsureModel/BaseURLFor/TouchModel），
			// served_models 只是同一进程的额外别名。
			return s.selectScheduledModel(ctx, key, entry)
		}
	}
	if s.balancer != nil {
		if b := s.balancer.GetBackendByName(reqModel); b != nil {
			return candidateOf(b), nil
		}
		if b := s.balancer.GetBackendByModel(reqModel); b != nil {
			return candidateOf(b), nil
		}
	}
	return nil, fmt.Errorf("%w: %q", errUnknownModel, reqModel)
}

// resolveSchedulingEntry 按客户端模型 ID 解析本地调度条目。命中多个条目（同一
// served ID 被多个 coding 条目声明，如共享 base 模型）时，优先当前正在运行的
// coding 条目；否则取字典序首个（确定性）。未命中返回 ok=false。
func (s *Server) resolveSchedulingEntry(reqModel string) (string, *config.ProcessConfig, bool) {
	sc := s.schedulingConfig()
	if sc == nil {
		return "", nil, false
	}
	keys := sc.ResolveModels(reqModel)
	if len(keys) == 0 {
		return "", nil, false
	}
	key := keys[0]
	if len(keys) > 1 && s.scheduler != nil {
		if cm := s.scheduler.CodingModel(); cm != "" {
			for _, k := range keys {
				if k == cm {
					key = k
					break
				}
			}
		}
	}
	return key, sc.Entry(key), true
}

// selectScheduledModel 把请求路由到指定模型的本地调度进程：未就绪则触发切换并等待；
// coding 模式流量续期开发租约并广播事件；background 模式请求在 coding 租约仍活跃时，
// 仅当该模型声明了 gpu（切换时被停止让显存）才拒（503）；纯 CPU 模型（未声明 gpu）
// 不占显存、coding 切换不停它，coding 态下照常服务。
func (s *Server) selectScheduledModel(ctx context.Context, modelID string, entry *config.ProcessConfig) (*backendCandidate, error) {
	if entry.Mode == config.ModeCoding {
		s.scheduler.TouchCoding()
		s.pushSchedEvent("coding_request", map[string]any{"model": modelID})
	}
	if entry.Mode == config.ModeBackground {
		// 刷新该模型的最近请求时间，供休眠判定（距最近请求超过 sleep_timeout
		// 且无在途请求时，reconcile 会停其进程释放显存）。
		s.scheduler.TouchModel(modelID)
	}
	if entry.Mode == config.ModeBackground && !entry.Resident && entry.GPU != "" && s.scheduler.IsCodingActive() {
		return nil, statusErrf(http.StatusServiceUnavailable,
			"model %q not ready: coding model is active (lease), retry later", modelID)
	}
	// 等待本地模型就绪（可能耗时较久：拉起进程/切模型），单独打印便于追溯切换耗时。
	readyStart := time.Now()
	log.WithCtx(ctx).Infow("waiting model ready", "model", modelID)
	ready, rerr := s.scheduler.EnsureModel(ctx, modelID)
	if rerr != nil {
		return nil, fmt.Errorf("ensure model %s: %w", modelID, rerr)
	}
	select {
	case <-ready:
		log.WithCtx(ctx).Infow("model ready",
			"model", modelID, "wait_ms", time.Since(readyStart).Milliseconds())
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %s", errModelReadyTimeout, modelID)
	}
	base := s.scheduler.BaseURLFor(modelID)
	if base == "" {
		return nil, fmt.Errorf("%w: %s", errModelNotReady, modelID)
	}
	if entry.Mode == config.ModeCoding {
		s.scheduler.TouchCoding()
	}
	return &backendCandidate{url: strings.TrimRight(base, "/"), cfg: s.schedulerForwardBCFor(modelID), schedModel: modelID}, nil
}

// schedulingConfig 返回调度配置（未启用调度时为 nil）。
func (s *Server) schedulingConfig() *config.SchedulingConfig {
	_, yamlCfg := s.snapshot()
	if yamlCfg == nil || yamlCfg.Scheduling == nil {
		return nil
	}
	return yamlCfg.Scheduling
}

// unixRecordURL 是 unix socket 后端在数据库与面板中记录的提供商地址：
// unix socket 没有 host:port，requests.backend_url 记 unix://路径 对外部工具
// 不直观、也与 TCP 后端的 http 形式不一致；而模型维度已由 model 列区分、
// socket 路径只是物理细节（见调度配置），故统一记为 http://127.0.0.1。
const unixRecordURL = "http://127.0.0.1"

// recordURLFor 返回数据库/面板应记录的提供商地址：unix 后端记为
// unixRecordURL，其余 scheme 原样返回。
func recordURLFor(backendURL string) string {
	if strings.HasPrefix(backendURL, "unix://") {
		return unixRecordURL
	}
	return backendURL
}

// recordURL 返回该候选应记录到数据库/面板的提供商地址（unix 后端记为
// http://127.0.0.1）；实际转发目标仍用 url（UnixTransport 靠 unix:// 拨号）。
func (c *backendCandidate) recordURL() string { return recordURLFor(c.url) }

// backendCandidate 是单个转发目标（后端地址及其配置；动态指定后端时 cfg 为 nil）。
type backendCandidate struct {
	url string
	cfg *config.BackendConfig
	// schedModel 是本地调度模型 ID（直连本地调度进程时非空）：代理层据此按模型
	// 维护在途计数（ModelEnter/ModelLeave），供休眠判定"无在途请求才停进程"。
	schedModel string
}

// backendAttempt 记录单个后端的请求结果，用于所有后端失败时把完整的故障转移过程
// 按后端分组返回给客户端。
type backendAttempt struct {
	Name       string `json:"name,omitempty"`
	URL        string `json:"url"`
	StatusCode int    `json:"status_code,omitempty"`
	Body       string `json:"body,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	Error      string `json:"error,omitempty"`
}

// noFailover 表示没有故障转移目标（单后端或动态指定的后端）。
var noFailover = func(map[string]bool) *backendCandidate { return nil }

// candidateKey 返回故障转移时标记“已尝试”的键：池内后端用后端名（与 balancer 的
// SelectExcluding 按名排除一致），动态指定的后端用地址（其不参与故障转移）。
func candidateKey(c *backendCandidate) string {
	if c.cfg != nil {
		return c.cfg.Name
	}
	return c.url
}

// candidateName 返回后端名；动态指定的后端没有名字，返回空串。
func candidateName(c *backendCandidate) string {
	if c.cfg != nil {
		return c.cfg.Name
	}
	return ""
}

// maxFailReportBytes 是“所有后端失败”报告中每个后端响应体捕获的字节上限。
const maxFailReportBytes = 8 * 1024

// readLimited 从 body 读取至多 cap 字节并返回截断标志（不关闭 body）。

func candidateOf(b *config.BackendConfig) *backendCandidate {
	return &backendCandidate{url: strings.TrimRight(b.URL, "/"), cfg: b}
}

// nodeOf 返回候选对应的均衡器节点名：池内后端（含本地 local-<模型 ID> 节点）用其
// Name；无 cfg 的动态候选返回空串（Enter/Leave 对空串忽略，不参与负载计数）。
func nodeOf(c *backendCandidate) string {
	if c == nil || c.cfg == nil {
		return ""
	}
	return c.cfg.Name
}

// enterNode 把候选节点在途计数 +1；无均衡器或空节点名时忽略。
func (s *Server) enterNode(name string) {
	if s.balancer != nil {
		s.balancer.Enter(name)
	}
}

// leaveNode 把候选节点在途计数 -1（下限 0）；无均衡器或空节点名时忽略。
func (s *Server) leaveNode(name string) {
	if s.balancer != nil {
		s.balancer.Leave(name)
	}
}

// nextBalancerCandidate 从全量池返回下一个未尝试过的后端（请求失败后的自动故障转移）。
func (s *Server) nextBalancerCandidate(exclude map[string]bool) *backendCandidate {
	if s.balancer == nil {
		return nil
	}
	if b := s.balancer.SelectExcluding(exclude); b != nil {
		return candidateOf(b)
	}
	return nil
}

// isStreamingResponse 判定响应是否按流式回传（请求声明 stream 或响应为 SSE）。
