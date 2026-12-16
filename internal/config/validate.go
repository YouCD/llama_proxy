package config

import (
	"fmt"
	"net/url"
	"strings"
)

// ValidateModelIDs 校验客户端模型 ID 的唯一性：后端 name 是客户端模型 ID（唯一），
// scheduling 条目 key 是本地进程模型 ID，两者互不重复，且不与代理占位 ID llm_proxy
// 冲突（请求该 ID 走轮询负载均衡）。model 字段是纯上游细节（发给供应商的实际模型
// ID，转发时自动改写），多个后端可声明同一 model（同供应商不同 API key），不校验唯一。
// served_models 是同一进程额外可路由的模型 ID（如 vLLM base 与 LoRA），规则见
// validateServedModels。
func (c *YAMLConfig) ValidateModelIDs() error {
	const proxyID = ProxyModelID
	seen := make(map[string]string)
	locate := func(modelID, where string) error {
		if modelID == proxyID {
			return fmt.Errorf("%s: 模型 ID %q: %w", where, modelID, errProxyIDCollision)
		}
		if prev, dup := seen[modelID]; dup {
			return fmt.Errorf("%w: %q（同时配置在 %s 与 %s）", errModelIDDup, modelID, prev, where)
		}
		seen[modelID] = where
		return nil
	}
	for i := range c.Backends.List {
		b := &c.Backends.List[i]
		if b.Name != "" {
			if err := locate(b.Name, "backends.list name="+b.Name); err != nil {
				return err
			}
		}
	}
	if c.Scheduling != nil {
		for id := range c.Scheduling.Models {
			if err := locate(id, "scheduling."+id); err != nil {
				return err
			}
		}
	}
	return c.validateServedModels()
}

// validateServedModels 校验 served_models 别名（如 vLLM base 与 LoRA）：
//   - 别名 = 占位 ID → 报错；
//   - 别名 = 后端 name → 报错（后端始终在线，与 coding 进程歧义）；
//   - 候选服务端（声明该别名的条目 + 以该 ID 为条目 key 的条目，若存在）多于一个时，
//     必须全部为 coding（互斥运行，如共享 base 模型的多 LoRA）；含 background 则
//     并行歧义，报错。仅一个候选时无歧义，任意 mode 均合法（单进程声明自己的别名）。
func (c *YAMLConfig) validateServedModels() error {
	if c.Scheduling == nil {
		return nil
	}
	const proxyID = ProxyModelID
	backendNames := make(map[string]bool)
	for i := range c.Backends.List {
		if b := &c.Backends.List[i]; b.Name != "" {
			backendNames[b.Name] = true
		}
	}
	owners := make(map[string][]string)
	for id, e := range c.Scheduling.Models {
		for _, sm := range e.ServedModels {
			sm = strings.TrimSpace(sm)
			if sm == "" || sm == id || sm == e.Model {
				continue
			}
			owners[sm] = append(owners[sm], id)
		}
	}
	for sm, ids := range owners {
		where := "scheduling." + ids[0] + " served_models=" + sm
		if sm == proxyID {
			return fmt.Errorf("%s: 模型 ID %q: %w", where, sm, errProxyIDCollision)
		}
		if backendNames[sm] {
			return fmt.Errorf("%w: %q（同时配置在 backends.list name=%s 与 %s）", errModelIDDup, sm, sm, where)
		}
		// 候选服务端：声明该别名的条目；若该 ID 同时是某条目 key，也计入。
		candidates := append([]string(nil), ids...)
		if _, ok := c.Scheduling.Models[sm]; ok {
			candidates = append(candidates, sm)
		}
		// 仅一个候选：无歧义，任意 mode 均合法（单进程声明自己的别名）。
		if len(candidates) <= 1 {
			continue
		}
		// 多个候选：必须全部 coding（互斥运行），否则并行歧义。
		if !allCoding(c.Scheduling, candidates) {
			return fmt.Errorf("%w: %q（同时配置在 %v，仅 coding 条目可共享同一模型 ID）", errModelIDDup, sm, candidates)
		}
	}
	return nil
}

// allCoding 报告给定条目是否全部为 coding 模式（互斥运行，可安全共享模型 ID）。
func allCoding(sc *SchedulingConfig, ids []string) bool {
	for _, id := range ids {
		if sc.Models[id].Mode != ModeCoding {
			return false
		}
	}
	return true
}

// ValidatePortCollisions 校验本地监听端点不冲突（从 readiness_url 推导 origin；
// unix:// 地址以 socket 路径为 origin，同一路径的占用关系与同端口等价）。
// 冲突判定只约束“同时运行”的进程：
//   - background 组成员并行常驻：成员之间、与 backends.list 之间不得同 origin；
//   - 同 gpu 的非 resident 模型运行时互斥换入（acquireGPU 保证同卡永不并行）：
//     可共用同一端口（换入时先杀旧监听者，即换入流程本身）；但任一方为 resident
//     时两者共存，仍不得同 origin；
//   - coding 模型互斥运行（同一时刻只有一个 coding 进程，且 background 组已停止）：
//     coding 条目之间可共用同一端口（如多个 coding 模型都监听 8000），但任一
//     coding 条目不得与 backends.list 同 origin（coding 运行时后端仍在服务）；
//   - coding 条目与 background 成员可共用端口（如 coding 复用某 background 成员
//     的端口做双卡张量并行）。
func (c *YAMLConfig) ValidatePortCollisions() error {
	if c.Scheduling == nil {
		return nil
	}
	originOf := func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme == "" {
			return ""
		}
		// unix:// 地址无 host，以 socket 路径作为 origin（非绝对路径视为不可解析）。
		if u.Scheme == "unix" {
			if !strings.HasPrefix(u.Path, "/") {
				return ""
			}
			return "unix://" + u.Path
		}
		if u.Host == "" {
			return ""
		}
		return u.Scheme + "://" + u.Host
	}
	// origin 占用状态：gpu 非空表示该端口由该 GPU 上的互斥换入组占用（同卡非
	// resident 模型可共用）；resident 为真表示占用者含常驻模型（与任何同端口
	// 模型共存，后续同 origin 一律冲突）。
	type originClaim struct {
		gpu      string
		resident bool
		where    string
	}
	bgSeen := make(map[string]originClaim)
	codeOrigins := make(map[string]string) // origin -> 首个使用该 origin 的 coding 条目
	for id, e := range c.Scheduling.Models {
		origin := originOf(e.ReadinessURL)
		where := "scheduling." + id
		if e.Mode == ModeCoding {
			if origin != "" {
				if _, dup := codeOrigins[origin]; !dup {
					codeOrigins[origin] = where
				}
			}
			continue
		}
		if origin == "" {
			continue
		}
		claim, taken := bgSeen[origin]
		if !taken {
			bgSeen[origin] = originClaim{gpu: e.GPU, resident: e.Resident, where: where}
			continue
		}
		if e.GPU != "" && e.GPU == claim.gpu && !claim.resident && !e.Resident {
			// 同卡互斥换入组：运行时永不并行，可共用端口。
			continue
		}
		return fmt.Errorf("%w: %s 与 %s 都使用 %s", errPortConflict, claim.where, where, origin)
	}
	for i := range c.Backends.List {
		b := &c.Backends.List[i]
		origin := originOf(b.URL)
		where := "backends.list[" + b.Name + "]"
		if origin != "" {
			if claim, dup := bgSeen[origin]; dup {
				return fmt.Errorf("%w: %s 与 %s 都使用 %s", errPortConflict, claim.where, where, origin)
			}
		}
		if prev, dup := codeOrigins[origin]; dup {
			return fmt.Errorf("%w: %s 与 %s 都使用 %s（coding 模型与 backends.list 后端同时运行）", errPortConflict, prev, where, origin)
		}
	}
	return nil
}
