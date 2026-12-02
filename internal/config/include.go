package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/mitchellh/mapstructure"
	"gopkg.in/yaml.v3"
)

// 本文件实现外部包含文件：backends.list_file 与 scheduling.models_file 均支持
// 多个文件，把后端列表 / 调度模型条目拆到独立文件维护（相对路径相对主配置文件
// 所在目录解析）。包含文件在主解码之后、默认值填充与校验之前合并，外部条目与
// 内联条目走完全相同的默认值、校验与热更新路径。

// 静态错误：动态上下文（路径、下标、模型 ID）经 %w 包装附加。
var (
	errBackendNameDuplicate  = errors.New("后端 name 重复")
	errModelsFileReservedKey = errors.New("是保留 key，不能用作模型 ID（全局配置应写在主配置的 scheduling 下）")
	errModelsFileNotAMap     = errors.New("必须是进程条目映射")
	errModelIDDuplicate      = errors.New("模型 ID 重复")
)

// resolveIncludePath 解析外部包含文件路径：绝对路径原样使用，相对路径相对主
// 配置文件所在目录解析。
func resolveIncludePath(baseDir, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(baseDir, p)
}

// newEntryDecoder 构造单条配置条目的 mapstructure 解码器（钩子与主解码一致）。
func newEntryDecoder(result any) (*mapstructure.Decoder, error) {
	dec, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		TagName:          "mapstructure",
		WeaklyTypedInput: true,
		Result:           result,
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			mapstructure.StringToTimeDurationHookFunc(),
			mapstructure.StringToSliceHookFunc(","),
		),
	})
	if err != nil {
		return nil, fmt.Errorf("init entry decoder: %w", err)
	}
	return dec, nil
}

// loadIncludes 加载外部包含文件并合并进主配置，同时登记解析后的绝对路径
// （ExternalFiles 供配置监视器热加载）。
func loadIncludes(cfg *YAMLConfig, baseDir string) error {
	if err := loadBackendIncludes(cfg, baseDir); err != nil {
		return err
	}
	if cfg.Scheduling == nil {
		return nil
	}
	return loadSchedulingIncludes(cfg, baseDir)
}

// loadBackendIncludes 合并 backends.list_file（一个或多个 YAML 文件，每个文件内容为
// 后端条目列表，条目结构与 backends.list 项完全相同）：按文件顺序依次追加到
// Backends.List，内联 list 条目在前；后端 name 重复（内联间、跨文件）直接拒绝。
// 每个文件内部条目顺序继承 url/api_key（未设置时取上一条的有效值，不跨文件）。
// 文件缺失 / YAML 非法 / 条目解码失败均报错，不产生部分合并。
func loadBackendIncludes(cfg *YAMLConfig, baseDir string) error {
	for _, rel := range cfg.Backends.ListFile {
		if rel = strings.TrimSpace(rel); rel == "" {
			continue
		}
		path := resolveIncludePath(baseDir, rel)
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("backends.list_file: %w", err)
		}
		var items []map[string]any
		if err := yaml.Unmarshal(data, &items); err != nil {
			return fmt.Errorf("backends.list_file %s: %w（文件内容必须是后端条目列表）", path, err)
		}
		cfg.externalFiles = append(cfg.externalFiles, path)
		decoded := make([]BackendConfig, 0, len(items))
		for i, item := range items {
			var b BackendConfig
			dec, err := newEntryDecoder(&b)
			if err != nil {
				return fmt.Errorf("init decoder for backends.list_file %s[%d]: %w", path, i, err)
			}
			if err := dec.Decode(item); err != nil {
				return fmt.Errorf("decode backends.list_file %s[%d]: %w", path, i, err)
			}
			if b.Name != "" {
				for _, prev := range cfg.Backends.List {
					if prev.Name == b.Name {
						return fmt.Errorf("%w: %q（同时配置在 backends.list[%s] 与 list_file %s[%d]）", errBackendNameDuplicate, b.Name, prev.Name, path, i)
					}
				}
			}
			decoded = append(decoded, b)
		}
		// 文件内部前向填充 url/api_key（不跨文件继承）。
		inheritBackendFields(decoded)
		cfg.Backends.List = append(cfg.Backends.List, decoded...)
	}
	return nil
}

// schedulingIncludeReservedKeys 是外部调度包含文件中不得用作模型 ID 的保留 key
// （全局时序配置只能写在主配置的 scheduling 下）。
var schedulingIncludeReservedKeys = map[string]bool{
	"lease":       true,
	"switch":      true,
	"models_file": true,
	"state_file":  true,
}

// loadSchedulingIncludes 合并 scheduling.models_file（一个或多个 YAML 文件，每个文件
// 内容为「模型 ID → 进程条目」映射，条目结构与 scheduling 内联条目完全相同）：按文件
// 顺序并入 Scheduling.Models；模型 ID 重复（内联 vs 包含文件、跨包含文件）直接拒绝。
// 条目 key 统一小写化，与内联条目（viper 将 key 统一小写化）保持一致。
func loadSchedulingIncludes(cfg *YAMLConfig, baseDir string) error {
	sc := cfg.Scheduling
	for _, rel := range sc.ModelsFile {
		if rel = strings.TrimSpace(rel); rel == "" {
			continue
		}
		path := resolveIncludePath(baseDir, rel)
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("scheduling.models_file: %w", err)
		}
		var raw map[string]any
		if err := yaml.Unmarshal(data, &raw); err != nil {
			return fmt.Errorf("scheduling.models_file %s: %w（文件内容必须是模型 ID 到进程条目的映射）", path, err)
		}
		cfg.externalFiles = append(cfg.externalFiles, path)
		for key, val := range raw {
			id := strings.ToLower(strings.TrimSpace(key))
			if schedulingIncludeReservedKeys[id] {
				return fmt.Errorf("scheduling.models_file %s: key %q: %w", path, key, errModelsFileReservedKey)
			}
			m, ok := val.(map[string]any)
			if !ok {
				return fmt.Errorf("scheduling.models_file %s: key %q: %w", path, key, errModelsFileNotAMap)
			}
			if _, dup := sc.Models[id]; dup {
				return fmt.Errorf("%w: %q（同时配置在 scheduling 与 models_file %s）", errModelIDDuplicate, id, path)
			}
			var pc ProcessConfig
			dec, err := newEntryDecoder(&pc)
			if err != nil {
				return fmt.Errorf("init decoder for scheduling.models_file %s.%s: %w", path, id, err)
			}
			if err := dec.Decode(m); err != nil {
				return fmt.Errorf("decode scheduling.models_file %s.%s: %w", path, id, err)
			}
			pc.GPU = strings.ToUpper(strings.TrimSpace(pc.GPU))
			sc.Models[id] = pc
		}
	}
	return nil
}
