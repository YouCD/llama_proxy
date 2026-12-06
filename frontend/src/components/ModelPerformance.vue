<template>
  <div v-if="hasData" class="mp-wrap">
    <div class="mp-title">{{ t('mpTitle') }}</div>
    <div class="mp-card">
      <div class="mp-head">
        <span class="mp-model mono">{{ data.model }}</span>
        <span class="mp-badge" :class="data.backend || 'unknown'">{{ backendLabel }}</span>
        <span v-if="data.base_url" class="mp-base mono" :title="data.base_url">{{ data.base_url }}</span>
      </div>
      <div class="mp-grid">
        <div v-for="m in shownMetrics" :key="m.key" class="mp-item">
          <span class="mp-label">{{ t(m.label) }}</span>
          <span class="mp-val mono">{{ m.value }}</span>
        </div>
      </div>
    </div>
  </div>
</template>

<script setup>
import { computed } from 'vue'
import { t } from '../i18n'
import { fmtNum } from '../utils'

const props = defineProps({
  // GPU 快照携带的 coding 模型性能数据（随 gpu SSE 事件同频推送）：
  // { model, base_url, backend, available, derived, error }
  data: { type: Object, default: null },
})

// 有可显示数据才展示整个面板：未活跃 coding 模型、进程未就绪、抓取失败
// 或无派生指标时完全隐藏（错误诊断详情见后端日志/调度面板）。
const hasData = computed(() => !!(props.data && props.data.available && shownMetrics.value.length))

const backendLabel = computed(() => {
  switch (props.data && props.data.backend) {
    case 'llamacpp':
      return 'llama.cpp'
    case 'vllm':
      return 'vLLM'
    default:
      return t('mpBackendUnknown')
  }
})

// 派生指标按固定顺序展示；字段不存在（引擎差异/进程未启用该特性）自动隐藏。
const METRIC_DEFS = [
  { key: 'cache_hit_pct', label: 'mpCacheHit', fmt: (v) => v.toFixed(1) + '%' },
  { key: 'decode_tok_per_sec', label: 'mpDecodeTps', fmt: (v) => v.toFixed(1) + ' tok/s' },
  { key: 'prompt_tok_per_sec', label: 'mpPromptTps', fmt: (v) => fmtNum(Math.round(v)) + ' tok/s' },
  { key: 'spec_accept_pct', label: 'mpSpecAccept', fmt: (v) => v.toFixed(1) + '%' },
  { key: 'avg_draft_len', label: 'mpAvgDraft', fmt: (v) => v.toFixed(1) },
  { key: 'accepted_per_round', label: 'mpAcceptedRound', fmt: (v) => v.toFixed(2) },
  { key: 'ttft_ms', label: 'mpTtft', fmt: (v) => fmtNum(Math.round(v)) + ' ms' },
  { key: 'kv_cache_usage_pct', label: 'mpKvCache', fmt: (v) => v.toFixed(1) + '%' },
  { key: 'max_seq_len', label: 'mpMaxSeq', fmt: (v) => fmtNum(v) },
  { key: 'running_requests', label: 'mpRunning', fmt: (v) => fmtNum(v) },
  { key: 'queued_requests', label: 'mpQueued', fmt: (v) => fmtNum(v) },
  { key: 'prompt_tokens', label: 'mpPromptTok', fmt: (v) => fmtNum(v) },
  { key: 'cached_tokens', label: 'mpCachedTok', fmt: (v) => fmtNum(v) },
  { key: 'generated_tokens', label: 'mpGenTok', fmt: (v) => fmtNum(v) },
]

const shownMetrics = computed(() => {
  const d = (props.data && props.data.derived) || {}
  const out = []
  for (const def of METRIC_DEFS) {
    const v = d[def.key]
    if (typeof v === 'number' && Number.isFinite(v)) {
      out.push({ key: def.key, label: def.label, value: def.fmt(v) })
    }
  }
  return out
})
</script>