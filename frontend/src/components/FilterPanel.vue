<template>
  <div class="filter-panel">

    <div class="quick-tags">
      <button
        v-for="tag in tags"
        :key="tag.key"
        class="quick-tag"
        :class="{ active: isActive(tag.key) }"
        @click="applyQuick(tag.key)"
      >
        <span class="quick-dot" :class="tag.dot"></span>
        {{ tag.label }}
        <span class="quick-count">{{ tag.count }}</span>
      </button>
    </div>

    <div class="filter-bar">
      <el-input
        :model-value="f.q"
        :placeholder="t('filterSearch')"
        clearable
        class="search-input"
        @update:model-value="v => (f.q = v)"
      >
        <template #prefix><el-icon><Search /></el-icon></template>
      </el-input>
      <el-select :model-value="f.model" :placeholder="t('filterModel')" filterable clearable @update:model-value="v => (f.model = v)">
        <el-option v-for="m in models" :key="m" :label="m" :value="m" />
      </el-select>
      <el-select :model-value="f.backend" :placeholder="t('filterBackend')" filterable clearable @update:model-value="v => (f.backend = v)">
        <el-option v-for="b in backends" :key="b" :label="b" :value="b" />
      </el-select>
      <el-date-picker
        v-model="f.timeRange"
        type="datetimerange"
        single-panel
        class="time-range"
        range-separator="~"
        :start-placeholder="t('filterStartTime')"
        :end-placeholder="t('filterEndTime')"
        @change="onTimeRangeChange"
      />
      <div class="filter-tools">
        <el-button
          text
          :icon="Filter"
          class="adv-toggle"
          :class="{ active: showAdv }"
          @click="showAdv = !showAdv"
        >
          {{ t('filterAdvanced') }}
        </el-button>
        <el-button text :icon="RefreshLeft" class="adv-toggle" @click="reset">
          {{ t('filterReset') }}
        </el-button>
      </div>
    </div>

    <div v-show="showAdv" class="filter-bar adv-panel">
      <el-select :model-value="f.path" :placeholder="t('filterPath')" filterable clearable allow-create default-first-option @update:model-value="v => (f.path = v || '')" style="width: 180px">
        <el-option v-for="p in paths" :key="p" :label="p" :value="p" />
      </el-select>
      <el-select :model-value="f.client_ip" :placeholder="t('filterClient')" filterable clearable allow-create default-first-option @update:model-value="v => (f.client_ip = v || '')" style="width: 180px">
        <el-option v-for="ip in clientIps" :key="ip" :label="ip" :value="ip" />
      </el-select>
      <el-select :model-value="f.user_agent" :placeholder="t('filterUserAgent')" filterable clearable allow-create default-first-option @update:model-value="v => (f.user_agent = v || '')" style="width: 238px">
        <el-option v-for="ua in userAgents" :key="ua" :label="ua" :value="ua" />
      </el-select>
      <el-select :model-value="f.stream" :placeholder="t('filterStream')" clearable @update:model-value="v => (f.stream = v)" style="width: 110px">
        <el-option :label="t('streaming')" value="true" />
        <el-option :label="t('nonStreaming')" value="false" />
      </el-select>
    </div>
  </div>
</template>

<script setup>
import { ref, computed, reactive, watch, nextTick, onUnmounted } from 'vue'
import { Filter, RefreshLeft, Search } from '@element-plus/icons-vue'
import { t } from '../i18n'
import { todayRange } from '../utils'

const props = defineProps({
  models: { type: Array, default: () => [] },
  backends: { type: Array, default: () => [] },
  paths: { type: Array, default: () => [] },
  clientIps: { type: Array, default: () => [] },
  userAgents: { type: Array, default: () => [] },
  quickCounts: { type: Object, default: () => ({ ok: 0, err4xx: 0, err5xx: 0, stream: 0 }) },
})
const emit = defineEmits(['apply', 'reset'])

const f = reactive({
  q: '',
  path: '',
  client_ip: '',
  user_agent: '',
  model: '',
  backend: '',
  status: '',
  timeRange: todayRange(),
  stream: '',
})
const showAdv = ref(false)

// 用户是否手动调整过时间范围（含图表缩放同步）：仅此时按时间正序展示，
// 默认（今天）范围保持最新在前。
const timeTouched = ref(false)

function onTimeRangeChange() {
  timeTouched.value = true
}

let debounceTimer = null
// suppressWatch 仅在 quiet() 的程序化变更期间为 true，nextTick 后无条件复位。
// 注意不能用“watch 触发一次后消耗”的方式：若程序化赋值恰好未改变值，
// watcher 不触发，标志会残留，导致用户后续真实操作（如时间范围点确定）被误吞。
let suppressWatch = false

function quiet(mutate) {
  if (debounceTimer) clearTimeout(debounceTimer)
  suppressWatch = true
  mutate()
  nextTick(() => { suppressWatch = false })
}

const tags = computed(() => [
  { key: 'all', label: t('quickAll'), dot: 'dot-all', count: '' },
  { key: 'ok', label: t('quickSuccess'), dot: 'dot-ok', count: props.quickCounts.ok },
  { key: '4xx', label: t('quick4xx'), dot: 'dot-warn', count: props.quickCounts.err4xx },
  { key: '5xx', label: t('quick5xx'), dot: 'dot-bad', count: props.quickCounts.err5xx },
  { key: 'stream', label: t('quickStreaming'), dot: 'dot-cyan', count: props.quickCounts.stream },
])

watch(f, () => {
  if (suppressWatch) return
  if (debounceTimer) clearTimeout(debounceTimer)
  debounceTimer = setTimeout(apply, 300)
})

function collect() {
  const filters = {}
  if (f.q) filters.q = f.q.trim()
  if (f.path) filters.path = f.path.trim()
  if (f.client_ip) filters.client_ip = f.client_ip.trim()
  if (f.user_agent) filters.user_agent = f.user_agent.trim()
  if (f.model) filters.model = f.model
  if (f.backend) filters.backend = f.backend
  if (f.status) filters.status = f.status.trim()
  if (f.timeRange && f.timeRange.length === 2 && f.timeRange[0] && f.timeRange[1]) {
    filters.time_from = new Date(f.timeRange[0]).toISOString()
    filters.time_to = new Date(f.timeRange[1]).toISOString()
    // 用户手动筛选时间范围时正序（从最早开始），默认今天范围不传 → 后端倒序
    if (timeTouched.value) filters.sort_order = 'asc'
  }
  if (f.stream !== '') filters.stream = f.stream
  return filters
}

function apply() {
  emit('apply', collect())
}

function clearFilters() {
  f.q = ''
  f.path = ''
  f.client_ip = ''
  f.user_agent = ''
  f.model = ''
  f.backend = ''
  f.status = ''
  f.timeRange = todayRange()
  f.stream = ''
}

function reset() {
  quiet(() => {
    timeTouched.value = false
    clearFilters()
    // 与页面初始状态一致：保留默认时间范围（今天），而不是全历史空筛选
    emit('apply', collect())
    emit('reset')
  })
}

function applyQuick(kind) {
  if (kind === 'all') {
    quiet(() => {
      timeTouched.value = false
      clearFilters()
      // 同 reset：保留默认时间范围（今天）
      emit('apply', collect())
      emit('reset')
    })
  } else if (kind === 'ok') {
    f.status = '200'
    f.stream = ''
    emit('apply', collect())
  } else if (kind === '4xx' || kind === '5xx') {
    // 后端 status 参数支持状态码段过滤（4xx = 400–499，5xx = ≥500），
    // 直接写入 status，用户可见且可手动清除。
    f.status = kind
    f.stream = ''
    emit('apply', collect())
  } else if (kind === 'stream') {
    f.status = ''
    f.stream = 'true'
    emit('apply', collect())
  }
}

function isActive(kind) {
  if (kind === 'all') return !f.status && f.stream === ''
  if (kind === 'ok') return f.status === '200'
  if (kind === '4xx') return f.status === '4xx'
  if (kind === '5xx') return f.status === '5xx'
  if (kind === 'stream') return f.stream === 'true'
  return false
}

function setModel(model) {
  quiet(() => { f.model = model })
}

function setBackend(url) {
  quiet(() => { f.backend = url })
}

function setPath(path) {
  quiet(() => { f.path = path })
}

function setClientIP(ip) {
  quiet(() => { f.client_ip = ip })
}

function setUserAgent(ua) {
  quiet(() => { f.user_agent = ua })
}

// 图表缩放选中的时间区间同步到日期选择器（不触发自动 apply）；同样视为手动筛选，正序展示
function setTimeRange(fromIso, toIso) {
  quiet(() => {
    timeTouched.value = true
    f.timeRange = [new Date(fromIso), new Date(toIso)]
  })
}

// 从已应用的 filters 对象回填面板（刷新恢复用，不触发自动 apply）
function restore(filters) {
  if (!filters) return
  quiet(() => {
    timeTouched.value = filters.sort_order === 'asc'
    f.q = filters.q || ''
    f.path = filters.path || ''
    f.client_ip = filters.client_ip || ''
    f.user_agent = filters.user_agent || ''
    f.model = filters.model || ''
    f.backend = filters.backend || ''
    f.status = filters.status || ''
    f.stream = filters.stream !== undefined ? String(filters.stream) : ''
    if (filters.time_from && filters.time_to) {
      const a = new Date(filters.time_from)
      const b = new Date(filters.time_to)
      if (!Number.isNaN(a.getTime()) && !Number.isNaN(b.getTime())) f.timeRange = [a, b]
    }
  })
}

defineExpose({ collect, setModel, setBackend, setPath, setClientIP, setUserAgent, setTimeRange, restore })

onUnmounted(() => {
  if (debounceTimer) clearTimeout(debounceTimer)
})
</script>
