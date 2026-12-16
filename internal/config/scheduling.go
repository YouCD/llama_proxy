package config

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/mitchellh/mapstructure"
	"github.com/spf13/viper"
)

// 进程模式：coding 为按需模型（收到流量才切换，空闲超时后按租约切回默认 background）；
// background 为并行模型（autostart 成员启动时加载、常驻并行；非 autostart 者
// 不随启动加载，收到其模型 ID 请求时才单独拉起，与运行中的成员并行）。
const (
	ModeCoding     = "coding"
	ModeBackground = "background"
)

// SchedulingConfig 描述进程调度子系统的配置。为 nil 时整个调度子系统禁用，
// 代理退化为纯转发模式（转发到 backends.list 外部后端）。
//
// Models 以模型 ID 为 key 描述本地模型进程表（key 即模型 ID，不再单独配置 model
// 字段；viper 将 key 统一小写化）。调度器在两种互斥状态间切换：
//   - background 组态：autostart 的全部 background 模型并行运行（启动集，各自独立
//     端口，可各自绑定一张 GPU），就绪后都作为动态节点入代理池；非 autostart 的
//     background 不在启动时加载，收到其模型 ID 请求时单独拉起（按需，并行运行）；
//   - coding 态：仅运行被请求的 coding 模型进程（可双卡张量并行），background 组
//     被停止释放显存；空闲租约到期后自动切回 background 组态。
//
// coding 条目可多个（按需切换）；background 条目可多个，autostart: true 的成员
// 构成启动集（可为 background 的真子集，其余按需）。
// lease/switch 为保留子 key，不得用作模型 ID。
//
// background 条目可附加三个可选标记：
//   - autostart：启动时即拉起并常驻（加入启动集）；缺省按需加载；
//   - resident：常驻模型，coding 态切换时不停止，与 coding 模型并行运行（共享
//     显存），用于翻译/Embedding 等需全程在线的专用服务（纯 CPU 模型天然幸存，
//     无此必要）；
//   - no_pool：不加入代理池（不被 llm_proxy 轮询命中），仅按模型 ID 直连。
type SchedulingConfig struct {
	Models map[string]ProcessConfig `mapstructure:"models" validate:"dive"`
	Lease  LeaseConfig              `mapstructure:"lease"`
	Switch SwitchConfig             `mapstructure:"switch"`
	// StateFile 是重启状态文件路径：保留进程退出（keepOnShutdown）时调度器把
	// 当前模式（coding/background）、租约锚点与各槽位进程 PID 持久化到这里，
	// 下次启动按状态恢复——重启前是 coding 态则恢复 coding 态（接管存活的
	// coding 进程，不拉 background 组），background 态则按 PID 接管保留成员。
	// 留空时由 main 取配置文件同目录下的 scheduler.state.json。
	StateFile string `mapstructure:"state_file"`
	// ModelsFile 是外部模型条目包含文件列表（支持多个；单个字符串亦可，按逗号拆分）。
	// 相对路径相对主配置文件所在目录解析。每个文件内容为「模型 ID → 进程条目」映射
	// （与 scheduling 内联条目结构相同），按文件顺序并入 Models，模型 ID 重复即报错。
	ModelsFile []string `mapstructure:"models_file"`
	// LogDir 是全部模型进程日志的全局默认目录：日志文件写到 <LogDir>/<模型ID>.log，
	// 条目级 ProcessConfig.LogDir 非空时覆盖此全局值。留空则日志输出丢弃。
	LogDir string `mapstructure:"log_dir"`
}

// ProcessConfig 描述一个本地模型进程的启动配置。
// 条目在 scheduling 下的 key 即该进程对外服务的模型 ID：客户端请求该模型 ID 时，
// 调度器据此启动（或切换到）对应进程；模型 ID 唯一性由 key 天然保证。
type ProcessConfig struct {
	Command string `mapstructure:"command"`
	// Mode 进程模式：coding（按需，空闲租约到期切回默认 background）或
	// background（常驻，就绪后作为动态节点加入代理池参与负载均衡）。
	Mode string `mapstructure:"mode" validate:"omitempty,oneof=coding background"`
	// ReadinessURL 就绪探测地址：http://host:port/path（TCP）或 unix:///abs/path.sock
	// （本地 Unix Domain Socket，vLLM --uds / llama-server --host *.sock）。调度器
	// 据此解析监听端点、探测就绪并反查服务进程；转发基址由 origin（或 socket
	// 路径）推导，路径后缀（/v1/models、/health 等）不影响转发。
	ReadinessURL string `mapstructure:"readiness_url"`
	// Model 是该进程对外实际服务的模型 ID（llama-server 的 --alias / vLLM 的
	// SERVED_NAME），即后端 /v1/models 返回的 ID。调度条目 key 是代理内部名，可能与
	// 后端服务 ID 不一致（如多副本 qwen3.8-27b-coder390-8000/-8001 共享同一 alias
	// qwen3.8-27b-coder390）。用途：重启接管（tryAdopt）时按真实服务 ID 校验端口上的
	// 模型身份，避免 alias 与 key 不同导致接管失败、模型被杀后重载。未配置时回退为
	// 条目 key（alias 与 key 相同的场景无需配置）。
	Model string `mapstructure:"model"`
	// ServedModels 是该进程额外对外服务的模型 ID（客户端可直接请求）：一个进程
	// 服务多个模型 ID 的场景，如 vLLM 挂载 LoRA（--lora-modules name=path，base 与
	// 各 LoRA 同时在线）、llama-server 多 alias、供应商网关多模型端点等。条目 key
	// 与 model 字段之外的可路由 ID 在此声明；请求任一 ID 都路由到该进程，请求体
	// model 字段原样透传（由进程按 ID 解析 base/LoRA）。
	// 值必须全局唯一：不得与其他条目 key、其他条目的 served_models 或后端 name
	// 重复（启动时校验）；与自身 key/model 相同的条目在解码时去重丢弃。
	ServedModels []string `mapstructure:"served_models"`
	// APIKey 是模型进程自身的 API Key（对应 llama-server 的 --api-key）。
	// 非空时：就绪探测与代理转发均使用 Authorization: Bearer <key>，客户端 key 与后端 key 隔离。
	APIKey string `mapstructure:"api_key"`
	// LogDir 是该模型进程 stdout/stderr 日志的存放目录（覆盖全局 scheduling.log_dir）：
	// 日志文件写到 <LogDir>/<模型ID>.log（模型 ID 即条目 key）。留空时回退全局
	// scheduling.log_dir；两者都为空则进程输出丢弃。
	LogDir string `mapstructure:"log_dir"`
	// Weight 仅对 background 生效：该模型作为后端节点加入代理池（与 backends.list
	// 一起负载均衡）时的权重，未配置按 1 处理。
	Weight int `mapstructure:"weight" validate:"gte=1"`
	// Tags 仅对 background 生效：该节点入池后携带的路由标签，routing 规则的 pool
	// 可与之对应（含 "tool_call" 标签即加入 tool_call 子池）。
	Tags []string `mapstructure:"tags"`
	// Autostart 仅对 background 生效：启动时即拉起并常驻（加入启动集）。缺省（false）
	// 表示按需加载：不随代理启动加载，收到其模型 ID 请求时才单独拉起，与运行中的
	// 成员并行。coding 条目忽略此标记（coding 永远按需）。
	Autostart bool `mapstructure:"autostart"`
	// Resident 仅对 background 生效：常驻模型，coding 态切换时不停止，与 coding
	// 模型并行运行（共享显存）。主要用于 GPU 模型显式声明“与 coding 共存”（并因此
	// 钉死该卡，acquireGPU 不驱逐它）。未声明 gpu 的纯 CPU 模型不占显存，coding
	// 切换天然不停它，无需此标记。用于翻译/Embedding 等专用服务，使其在开发期间保持在线。
	// GPU 模型要求显存同时装得下 coding 模型与全部常驻模型，否则 coding 模型加载会 OOM。
	Resident bool `mapstructure:"resident"`
	// NoPool 仅对 background 生效：该模型不加入代理池（不被 llm_proxy 轮询命中），
	// 仅当请求使用其模型 ID 时直连。适合翻译/Embedding 等不应混入通用均衡流量的专用模型。
	NoPool bool `mapstructure:"no_pool"`
	// SleepTimeout 仅对 background 生效：该成员无在途请求、且距最近一次请求（或首次
	// 就绪）超过该时长后，调度器主动停止其进程释放显存（休眠）；下次请求该模型 ID 时
	// 按需重新加载唤醒。0 表示禁用休眠（默认，成员就绪后永久常驻）。与 resident 正交：
	// resident 决定 coding 切换时是否保留，SleepTimeout 决定闲置时是否停进程。
	// 要求 NoPool：休眠判定依赖"全部流量都是按模型 ID 的直连请求"（可被 TouchModel
	// 完整观测）；池内成员还会被 llm_proxy 轮询命中（不经过 TouchModel），闲置判定会
	// 失真，故禁止对池内成员配置休眠。
	SleepTimeout time.Duration `mapstructure:"sleep_timeout"`
	// GPU 声明该模型进程占用的 GPU（如 "CUDA1"，对应 llama-server 的 --device）。
	// 显存是唯一不可超卖的硬件资源，调度器按此做 per-GPU 独占仲裁：
	//   - resident 模型的 GPU 被它独占（常驻在线、永久占卡），配置时即拒绝其他
	//     模型声明同一 GPU；
	//   - 两个非 resident 模型可声明同一 GPU，运行时互斥换入：请求其中一方时，
	//     先把同卡上正在运行的另一方形优雅停止（排空在途、等显存释放）再加载；
	//   - 空串 = 未声明 GPU（纯 CPU 模型或不确定），不参与仲裁。
	// 大小写不敏感（cuda1 与 CUDA1 等价）。
	GPU string `mapstructure:"gpu"`
}

// Entry 返回指定模型 ID 的调度条目（未配置时返回 nil）。
func (c *SchedulingConfig) Entry(modelID string) *ProcessConfig {
	if c == nil {
		return nil
	}
	e, ok := c.Models[strings.TrimSpace(modelID)]
	if !ok {
		return nil
	}
	return &e
}

// ResolveModels 返回所有可服务该模型 ID 的条目 key（字典序、去重）。命中来源：
// 条目 key 本身，或条目 served_models 中的别名。coding 条目互斥运行，允许多个
// coding 条目声明同一 served ID（如共享 base 模型），调用方可据此结合当前运行
// 状态（如正在运行的 coding 条目）选择目标。
func (c *SchedulingConfig) ResolveModels(modelID string) []string {
	if c == nil {
		return nil
	}
	id := strings.TrimSpace(modelID)
	if id == "" {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	if _, ok := c.Models[id]; ok {
		seen[id] = true
		out = append(out, id)
	}
	ids := make([]string, 0, len(c.Models))
	for key := range c.Models {
		ids = append(ids, key)
	}
	sort.Strings(ids)
	for _, key := range ids {
		if seen[key] {
			continue
		}
		if slices.Contains(c.Models[key].ServedModels, id) {
			seen[key] = true
			out = append(out, key)
		}
	}
	return out
}

// ResolveModel 按客户端模型 ID 解析调度条目：优先条目 key，其次 served_models。
// 命中多个条目时取字典序首个（需结合运行状态选择时改用 ResolveModels）。
// 未配置时返回 ok=false。
func (c *SchedulingConfig) ResolveModel(modelID string) (string, *ProcessConfig, bool) {
	keys := c.ResolveModels(modelID)
	if len(keys) == 0 {
		return "", nil, false
	}
	key := keys[0]
	return key, c.Entry(key), true
}

// BackgroundModels 返回所有 background 模式条目（按模型 ID 字典序排序，保证确定性）。
func (c *SchedulingConfig) BackgroundModels() []*ProcessConfig {
	if c == nil {
		return nil
	}
	ids := make([]string, 0, len(c.Models))
	for id, e := range c.Models {
		if e.Mode == ModeBackground {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	out := make([]*ProcessConfig, 0, len(ids))
	for _, id := range ids {
		e := c.Models[id]
		out = append(out, &e)
	}
	return out
}

// DefaultBackgroundGroup 返回启动集（全部 autostart 的 background 模型）的模型 ID
// 列表（字典序，确定性）。非 autostart 的 background 条目按需加载（收到其模型 ID
// 请求时才拉起）。
func (c *SchedulingConfig) DefaultBackgroundGroup() []string {
	if c == nil {
		return nil
	}
	var out []string
	for id, e := range c.Models {
		if e.Mode == ModeBackground && e.Autostart {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// EffectiveTags 返回本地 background 节点的有效标签集（语义同 BackendConfig.EffectiveTags）。
func (p *ProcessConfig) EffectiveTags() map[string]bool {
	tags := make(map[string]bool, len(p.Tags))
	for _, t := range p.Tags {
		if t = strings.TrimSpace(t); t != "" {
			tags[t] = true
		}
	}
	return tags
}

// LeaseConfig 描述开发租约相关配置。
type LeaseConfig struct {
	// CodingIdleTimeout 距最后一次 coding 流量超过该时长即切回 background。
	CodingIdleTimeout time.Duration `mapstructure:"coding_idle_timeout"`
}

// SwitchConfig 描述模型切换时的时序参数。
type SwitchConfig struct {
	DrainTimeout   time.Duration `mapstructure:"drain_timeout"`
	KillTimeout    time.Duration `mapstructure:"kill_timeout"`
	StartupTimeout time.Duration `mapstructure:"startup_timeout"`
}

// schedulingReservedKeys 是 scheduling 下的保留子 key（全局时序配置、全局日志目录与
// 外部包含文件声明），不得用作模型 ID。state_file/log_dir 同理：它们不是模型条目，
// 若不保留会被当作模型条目解码而报错。
var schedulingReservedKeys = map[string]bool{"lease": true, "switch": true, "models_file": true, "state_file": true, "log_dir": true}

// 静态错误：动态上下文（模型 ID、gpu、当前值）经 %w 包装附加，错误身份稳定。
var (
	errSchedulingNotMap       = errors.New("scheduling: 必须是映射结构")
	errReservedKeyAsModel     = errors.New("保留 key，不能用作模型 ID")
	errEntryNotMap            = errors.New("必须是进程条目映射")
	errMissingMode            = errors.New("必须指定 mode（coding 或 background）")
	errInvalidMode            = errors.New("mode 仅支持 coding 或 background")
	errMissingReadinessURL    = errors.New("配置了 command 时必须指定 readiness_url（就绪探测地址）")
	errAutostartNotBackground = errors.New("autostart 仅支持 background 模式（coding 永远按需加载）")
	errResidentNotBackground  = errors.New("resident 仅支持 background 模式")
	errNoPoolNotBackground    = errors.New("no_pool 仅支持 background 模式")
	errSleepTimeoutOnlyBk     = errors.New("sleep_timeout 仅支持 background 模式")
	errSleepTimeoutNeedsNoP   = errors.New("配置 sleep_timeout 时必须同时设置 no_pool（池内成员会被轮询命中，闲置判定失真）")
	errStartupGroupGPUSame    = errors.New("启动时并行加载会抢同一张卡")
	errGPUSingleResident      = errors.New("一张卡只能容纳一个 resident 模型")
	errGPUPinnedByResident    = errors.New("模型将永远无法加载")
)

// decodeSchedulingModels 将 scheduling 子 map 中除保留 key 外的所有 key 解码为模型条目
// （key 即模型 ID）。注意 viper 会将所有 key 统一小写化，模型 ID 按小写形式生效。
// 直接用 vp.Get 取原始 map：Sub().AllSettings() 会按 keyDelim（.）拆 key，
// 形如 qwen3.8 的模型 ID 会被拆成嵌套 map。
func decodeSchedulingModels(vp *viper.Viper, sc *SchedulingConfig) error {
	rawVal := vp.Get("scheduling")
	if rawVal == nil {
		return nil
	}
	raw, ok := rawVal.(map[string]any)
	if !ok {
		return errSchedulingNotMap
	}
	// 保留 key 形态检查：内容含进程条目字段（command/mode）说明模型误用了保留名。
	for key := range schedulingReservedKeys {
		if m, ok := raw[key].(map[string]any); ok {
			if _, has := m["command"]; has {
				return fmt.Errorf("scheduling.%s: %w", key, errReservedKeyAsModel)
			}
		}
	}
	models := make(map[string]ProcessConfig, len(raw))
	for key, val := range raw {
		if schedulingReservedKeys[key] {
			continue
		}
		m, ok := val.(map[string]any)
		if !ok {
			return fmt.Errorf("scheduling.%s: %w", key, errEntryNotMap)
		}
		var pc ProcessConfig
		dec, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
			TagName:          "mapstructure",
			WeaklyTypedInput: true,
			Result:           &pc,
			DecodeHook: mapstructure.ComposeDecodeHookFunc(
				mapstructure.StringToTimeDurationHookFunc(),
				mapstructure.StringToSliceHookFunc(","),
			),
		})
		if err != nil {
			return fmt.Errorf("init decoder for scheduling.%s: %w", key, err)
		}
		if err := dec.Decode(m); err != nil {
			return fmt.Errorf("decode scheduling.%s: %w", key, err)
		}
		// GPU 声明归一化：trim + 大写（cuda1 与 CUDA1 等价，避免大小写拼写差异绕过仲裁）。
		pc.GPU = strings.ToUpper(strings.TrimSpace(pc.GPU))
		pc.ServedModels = normalizeServedModels(pc.ServedModels, key, pc.Model)
		models[key] = pc
	}
	sc.Models = models
	return nil
}

// normalizeServedModels 清洗 served_models：trim、去空、去重；与条目 key 或 model
// 相同的 ID（本就可路由）直接丢弃，避免重复声明。
func normalizeServedModels(list []string, key, model string) []string {
	if len(list) == 0 {
		return nil
	}
	seen := map[string]bool{key: true}
	if model != "" {
		seen[model] = true
	}
	out := make([]string, 0, len(list))
	for _, sm := range list {
		sm = strings.TrimSpace(sm)
		if sm == "" || seen[sm] {
			continue
		}
		seen[sm] = true
		out = append(out, sm)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// validateScheduling 校验调度配置：
//   - 每个条目 mode 必填（coding 或 background）；配置了 command 时必须指定 readiness_url；
//   - coding 条目可多个；background 条目可多个，autostart 者构成启动集（启动时加载、
//     常驻并行），非 autostart 者收到请求才按需拉起；
//   - gpu 仲裁：resident 模型的 gpu 全局独占（常驻占卡，同卡其他模型配置即报错）；
//     启动集内两个成员不能声明同一 gpu（启动时并行加载会抢同一张卡）；
//     非 resident 模型间可共享 gpu（运行时互斥换入）。
func validateScheduling(sc *SchedulingConfig) error {
	if sc == nil {
		return nil
	}
	for id, e := range sc.Models {
		if err := validateSchedulingEntry("scheduling."+id, e); err != nil {
			return err
		}
	}
	if err := checkStartupGroupGPUs(sc); err != nil {
		return err
	}
	return checkGPUResidentExclusivity(sc)
}

// validateSchedulingEntry 校验单个调度条目：mode 必填且合法；command 必须配
// readiness_url；autostart/resident/no_pool/sleep_timeout 仅 background 可用，
// sleep_timeout 必须与 no_pool 同时出现。
func validateSchedulingEntry(where string, e ProcessConfig) error {
	if strings.TrimSpace(e.Mode) == "" {
		return fmt.Errorf("%s: %w", where, errMissingMode)
	}
	if e.Mode != ModeCoding && e.Mode != ModeBackground {
		return fmt.Errorf("%s: %w，当前为 %q", where, errInvalidMode, e.Mode)
	}
	if e.Command != "" && strings.TrimSpace(e.ReadinessURL) == "" {
		return fmt.Errorf("%s: %w", where, errMissingReadinessURL)
	}
	// unix:// 就绪地址必须是绝对 socket 路径（如 unix:///run/llama.sock）；
	// 路径非绝对时调度器无法解析监听端点，退化为仅跟踪包装进程。
	if u, err := url.Parse(strings.TrimSpace(e.ReadinessURL)); err == nil && u.Scheme == "unix" && !strings.HasPrefix(u.Path, "/") {
		return fmt.Errorf("%s: unix readiness_url 必须是绝对 socket 路径（如 unix:///run/llama.sock），当前为 %q", where, e.ReadinessURL)
	}
	if e.Autostart && e.Mode != ModeBackground {
		return fmt.Errorf("%s: %w", where, errAutostartNotBackground)
	}
	if e.Resident && e.Mode != ModeBackground {
		return fmt.Errorf("%s: %w", where, errResidentNotBackground)
	}
	if e.NoPool && e.Mode != ModeBackground {
		return fmt.Errorf("%s: %w", where, errNoPoolNotBackground)
	}
	if e.SleepTimeout > 0 {
		if e.Mode != ModeBackground {
			return fmt.Errorf("%s: %w", where, errSleepTimeoutOnlyBk)
		}
		if !e.NoPool {
			return fmt.Errorf("%s: %w", where, errSleepTimeoutNeedsNoP)
		}
	}
	return nil
}

// checkStartupGroupGPUs 校验启动集（autostart 成员）无同 gpu 冲突：启动集启动时
// 并行加载，同 gpu 的两个成员会抢同一张卡，配置时即拦截（非 resident 间的运行时
// 互斥换入只发生在“启动 vs 按需”之间）。
func checkStartupGroupGPUs(sc *SchedulingConfig) error {
	groupGPU := make(map[string]string) // gpu -> 启动集内占用者
	for _, d := range sc.DefaultBackgroundGroup() {
		e := sc.Models[d]
		if e.GPU == "" {
			continue
		}
		if prev, ok := groupGPU[e.GPU]; ok {
			return fmt.Errorf("scheduling.%s: gpu %s 与启动集成员 %s 相同: %w", d, e.GPU, prev, errStartupGroupGPUSame)
		}
		groupGPU[e.GPU] = d
	}
	return nil
}

// checkGPUResidentExclusivity 校验 gpu 独占仲裁：resident 的卡不可被任何其他模型
// 声明（常驻在线、永久占卡显存，同卡其他模型永远装不下，配置时即拦截而非运行时
// 报 OOM）；两张卡也不能各被不同 resident 占用。组外 background 条目合法：不随
// 启动加载，收到其模型 ID 请求时按需拉起（scheduler.ensureOnDemandBackground），
// 与组内成员并行运行；同 gpu 的非 resident 模型间由调度器运行时互斥换入
// （acquireGPU）。
func checkGPUResidentExclusivity(sc *SchedulingConfig) error {
	gpuResident := make(map[string]string) // gpu -> 占用它的 resident 模型 ID
	for id, e := range sc.Models {
		if e.GPU == "" || !e.Resident {
			continue
		}
		if prev, ok := gpuResident[e.GPU]; ok {
			return fmt.Errorf("scheduling.%s: gpu %s 已被 resident 模型 %s 独占: %w", id, e.GPU, prev, errGPUSingleResident)
		}
		gpuResident[e.GPU] = id
	}
	for id, e := range sc.Models {
		if e.GPU == "" {
			continue
		}
		if r, pinned := gpuResident[e.GPU]; pinned && r != id {
			return fmt.Errorf("scheduling.%s: gpu %s 已被 resident 模型 %s 独占，模型 %s %w", id, e.GPU, r, id, errGPUPinnedByResident)
		}
	}
	return nil
}
