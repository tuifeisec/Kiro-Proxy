import { computed, onUnmounted, readonly, ref, watch } from 'vue'
import { getStats, getDailyStats, clearStats as clearStatsApi } from '../api/stats.js'

// 模块级单例：所有调用方共享同一份状态与轮询，避免重复请求。
const stats = ref({
  total_requests: 0,
  total_errors: 0,
  total_tokens: 0,
  input_tokens: 0,
  output_tokens: 0,
  cache_read_tokens: 0,
  cache_write_tokens: 0,
  cost_usd: 0,
  today_cost_usd: 0,
  active_connections: 0,
  uptime_seconds: 0,
})
const fetching = ref(false)
const clearing = ref(false)
const loading = computed(() => fetching.value || clearing.value)
const error = ref(null)
const clearVersion = ref(0)
export const statsClearVersion = readonly(clearVersion)

let timer = null
let refCount = 0
let activeIntervalMs = 0

async function fetchStats() {
  if (document.hidden || fetching.value) return
  const version = clearVersion.value
  fetching.value = true
  try {
    const data = await getStats()
    if (version !== clearVersion.value) return
    stats.value = data
    error.value = null
  } catch (e) {
    if (version === clearVersion.value) error.value = e.message
  } finally {
    if (version === clearVersion.value) fetching.value = false
  }
}

async function clearStats() {
  clearing.value = true
  try {
    stats.value = await clearStatsApi()
    error.value = null
    fetching.value = false
    // 清空成功前发出的统计请求可能仍持有旧快照。
    clearVersion.value++
  } catch (e) {
    error.value = e.message
    throw e
  } finally {
    clearing.value = false
  }
}

// 多使用方要求不同间隔时以最快者为准；更快者卸载后不回退到更慢间隔。
function ensureTimer(intervalMs) {
  if (timer && activeIntervalMs <= intervalMs) return
  const nextIntervalMs = timer ? Math.min(activeIntervalMs, intervalMs) : intervalMs
  if (timer) clearInterval(timer)
  activeIntervalMs = nextIntervalMs
  fetchStats()
  timer = setInterval(fetchStats, nextIntervalMs)
}

function releaseTimer() {
  refCount--
  if (refCount <= 0) {
    clearInterval(timer)
    timer = null
    refCount = 0
    activeIntervalMs = 0
  }
}

export function useStats(intervalMs = 3000) {
  refCount++
  ensureTimer(intervalMs)

  // 组件卸载时释放引用；最后一个使用者卸载才真正停止轮询。
  onUnmounted(releaseTimer)

  return { stats, loading, error, refresh: fetchStats, clearStats }
}

// 按日期范围拉取按模型的明细统计
export function useDailyStats() {
  const rows = ref([])         // [{date, model_id, requests, input_tokens, ...}]
  const loading = ref(false)
  const error = ref(null)
  const range = ref({ start: '', end: '' })

  watch(statsClearVersion, () => {
    rows.value = []
    loading.value = false
    error.value = null
  })

  async function load(start, end) {
    const version = clearVersion.value
    loading.value = true
    try {
      const data = await getDailyStats(start, end)
      if (version !== clearVersion.value) return
      rows.value = data.daily || []
      range.value = { start: data.start, end: data.end }
      error.value = null
    } catch (e) {
      // 轮询中瞬时失败不清空已加载数据，避免界面闪"无数据"；错误由消费方横幅展示
      if (version === clearVersion.value) error.value = e.message
    } finally {
      if (version === clearVersion.value) loading.value = false
    }
  }

  return { rows, loading, error, range, load }
}
