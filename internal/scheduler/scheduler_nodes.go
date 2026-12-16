package scheduler

// scheduler_nodes.go 本地节点对代理池的可见性：就绪模型的转发基址、后端 API Key，
// 以及就绪 background 成员列表（LocalNodes）。

import (
	"net/url"
	"sort"
	"strings"

	"llama_proxy/internal/config"
)

// BaseURLFor 返回指定模型进程就绪时的转发基址（含 /v1 前缀）。
// 该模型进程未就绪（未运行/启动中/崩溃）时返回空串。
func (s *Scheduler) BaseURLFor(modelID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	sl := s.procs[modelID]
	if sl == nil || !sl.readyOK {
		return ""
	}
	if e := s.cfg.Entry(modelID); e != nil {
		return apiBaseFromReadiness(e.ReadinessURL)
	}
	return ""
}

// APIKeyFor 返回指定模型进程自身的 API Key，供代理转发时覆盖 Authorization，
// 使客户端 key 与后端 key 隔离。未配置或该模型进程未就绪时返回空串。
func (s *Scheduler) APIKeyFor(modelID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	sl := s.procs[modelID]
	if sl == nil || !sl.readyOK {
		return ""
	}
	if e := s.cfg.Entry(modelID); e != nil {
		return e.APIKey
	}
	return ""
}

// LocalNode 描述本地进程作为代理池动态节点的信息。
type LocalNode struct {
	BaseURL string
	ModelID string
	Weight  int
	Tags    []string
	APIKey  string
}

// LocalNodes 报告当前已就绪、可作为代理池后端节点的本地 background 成员列表：
// background 组态下每个就绪成员一个节点（并行参与负载均衡）；coding 态（本地节点
// 全部停止）或成员未就绪时无节点。返回切片按 ModelID 字典序排序：调用方以列表顺序
// 构造去重签名（如代理池的入池同步），map 迭代的随机顺序会导致签名每秒抖动、池被
// 无谓重建并反复打池日志。
func (s *Scheduler) LocalNodes() []LocalNode {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.codingModel != "" {
		return nil
	}
	var out []LocalNode
	for id, sl := range s.procs {
		if !sl.readyOK {
			continue
		}
		e := s.cfg.Entry(id)
		if e == nil || e.Mode != config.ModeBackground {
			continue
		}
		// no_pool 模型不加入代理池（仅按模型 ID 直连），不返回为池节点。
		if e.NoPool {
			continue
		}
		out = append(out, LocalNode{
			BaseURL: apiBaseFromReadiness(e.ReadinessURL),
			ModelID: id,
			Weight:  e.Weight,
			Tags:    e.Tags,
			APIKey:  e.APIKey,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ModelID < out[j].ModelID })
	return out
}

// apiBaseFromReadiness 从就绪探测地址推导服务 API 基址。
// TCP 地址取 readiness_url 的 origin 并拼上 /v1（readiness_url 可能带任意路径，
// 如 /health、/v1/models，仅取 origin 避免路径后缀污染转发地址）；unix:// 地址
// 本身就是 socket 位置（请求路径由转发层按客户端请求拼接），原样返回。
// 解析失败时返回空串。
func apiBaseFromReadiness(readinessURL string) string {
	u, err := url.Parse(strings.TrimRight(readinessURL, "/"))
	if err != nil || u.Scheme == "" {
		return ""
	}
	if u.Scheme == "unix" {
		if !strings.HasPrefix(u.Path, "/") {
			return ""
		}
		// 切分出 socket 路径（节点入池/直连均以就绪为前提，此刻 socket 文件
		// 必然存在，切分必然准确）：转发目标即 socket 路径本身，请求路径由
		// 转发层按客户端请求拼接，UnixTransport 在拨号时再次切分。
		return "unix://" + unixSocketPath(readinessURL)
	}
	if u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host + "/v1"
}
