<script setup>
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { getRequestUsage } from '../api/requestUsage.js'
import IconClose from '../components/icons/IconClose.vue'
import IconSearch from '../components/icons/IconSearch.vue'
import IconCopy from '../components/icons/IconCopy.vue'
import { useCopy } from '../composables/useCopy.js'
import { useToast } from '../composables/useToast.js'
import { statsDaysAgo } from '../utils/date.js'
import { formatNum, formatTokenRate, formatUsd } from '../utils/format.js'
import { requestAverageTokenRate, tokenSpeedExplanation } from '../utils/tokenSpeed.js'

const items = ref([])
const summary = ref({})
const loading = ref(false)
const error = ref('')
const startDate = ref('')
const endDate = ref('')
let lastAutoStart = ''
let lastAutoEnd = ''
const keyword = ref('')
const provider = ref('')
const status = ref('')
const currentPage = ref(1)
const pageSize = ref(25)
const total = ref(0)
const totalPages = ref(0)
const tooltip = ref(null)
const selectedItem = ref(null)
const tableScrollRef = ref(null)
const detailRef = ref(null)
const detailCloseRef = ref(null)
const { showToast } = useToast()
const { copy } = useCopy()
let detailLastFocused = null
let refreshInFlight = false
let pendingRefresh = null
let refreshTimer = null
let disposed = false

watch(selectedItem, async (item, oldItem) => {
  if (item) {
    // 轮询重绑定同一记录（同 id 新引用）时不重置焦点，避免周期性打断用户在详情内的交互
    if (oldItem && oldItem.id === item.id) return
    detailLastFocused = document.activeElement
    await nextTick()
    detailCloseRef.value?.focus()
  } else {
    detailLastFocused?.focus?.()
    detailLastFocused = null
  }
})

const activeFilterCount = computed(() => [keyword.value, provider.value, status.value].filter((value) => String(value).trim()).length)

const displayItems = computed(() => [...items.value].sort((left, right) => {
  const leftTime = Date.parse(left.created_at || '')
  const rightTime = Date.parse(right.created_at || '')
  const timeDiff = (Number.isFinite(rightTime) ? rightTime : 0) - (Number.isFinite(leftTime) ? leftTime : 0)
  return timeDiff || Number(right.id || 0) - Number(left.id || 0)
}))

// 数据明细 tooltip：700ms dwell 后显示——鼠标扫过一行不闪现，停住阅读才出现。
// 坐标始终记录最新值，延迟期间移动鼠标后显示位置仍正确。
const TOOLTIP_DELAY_MS = 700
let tooltipShowTimer = 0

function showTooltip(type, item, event) {
  tooltipNextX = event.clientX
  tooltipNextY = event.clientY
  clearTimeout(tooltipShowTimer)
  tooltipShowTimer = setTimeout(() => {
    tooltip.value = { type, item, x: tooltipNextX, y: tooltipNextY }
  }, TOOLTIP_DELAY_MS)
}

// mousemove 高频触发：rAF 合帧，mousemove 只记录最新坐标并排队，每帧最多写一次
// tooltip ref（触发一次响应式更新）；组件卸载 / tooltip 隐藏时取消未执行的帧。
let tooltipRafId = 0
let tooltipNextX = 0
let tooltipNextY = 0

function moveTooltip(event) {
  tooltipNextX = event.clientX
  tooltipNextY = event.clientY
  if (!tooltip.value || tooltipRafId) return
  tooltipRafId = requestAnimationFrame(() => {
    tooltipRafId = 0
    if (!tooltip.value) return
    tooltip.value = { ...tooltip.value, x: tooltipNextX, y: tooltipNextY }
  })
}

function cancelTooltipRaf() {
  if (tooltipRafId) {
    cancelAnimationFrame(tooltipRafId)
    tooltipRafId = 0
  }
}

function hideTooltip() {
  clearTimeout(tooltipShowTimer)
  cancelTooltipRaf()
  tooltip.value = null
}

const tooltipStyle = computed(() => {
  if (!tooltip.value) return {}
  const width = 272
  const height = tooltip.value.type === 'total' ? 390 : tooltip.value.type === 'timing' ? 360 : tooltip.value.type === 'tokens' ? 260 : 230
  const left = Math.min(tooltip.value.x + 14, window.innerWidth - width - 12)
  const preferredTop = tooltip.value.y + 14
  const top = preferredTop + height > window.innerHeight ? tooltip.value.y - height - 10 : preferredTop
  // 定位走合成器友好的 transform（元素本身固定在 left/top 0），边界翻转与钳制逻辑保持不变。
  return { transform: `translate(${Math.max(12, left)}px, ${Math.max(12, top)}px)`, width: `${width}px` }
})

function formatTime(value) {
  if (!value) return '—'
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString()
}

function formatDuration(value) {
  const ms = Number(value || 0)
  if (!ms) return '—'
  return ms >= 1000 ? `${(ms / 1000).toFixed(2)} s` : `${ms} ms`
}

function formatMeasuredDuration(value, measured) {
  if (!measured) return '未测量'
  const ms = Number(value)
  if (!Number.isFinite(ms) || ms < 0) return '—'
  return ms >= 1000 ? `${(ms / 1000).toFixed(2)} s` : `${ms} ms`
}

function streamingDuration(item) {
  return Math.max(0, Number(item.duration_ms || 0) - Number(item.first_byte_ms || 0))
}

function totalCostUsd(item) {
  return Number(item.input_cost || 0)
    + Number(item.output_cost || 0)
    + Number(item.cache_read_cost || 0)
    + Number(item.cache_write_cost || 0)
}

function totalTokens(item) {
  return totalInputTokens(item) + Number(item.output_tokens || 0)
}

function totalInputTokens(item) {
  const input = Number(item.input_tokens || 0)
  const cached = cacheTokens(item)
  // 修复前的 Anthropic 记录保存的是未缓存输入，可由不可能的 input < cached 识别。
  return input < cached ? input + cached : input
}

function regularInputTokens(item) {
  const input = Number(item.input_tokens || 0)
  const cached = cacheTokens(item)
  // 新记录的 input_tokens 是总输入；旧 Anthropic 记录保存的是未缓存输入。
  return input < cached ? input : Math.max(0, input - cached)
}

function cacheTokens(item) {
  return Number(item.cache_read_tokens || 0) + Number(item.cache_write_tokens || 0)
}

async function load(resetPage = false, resetScroll = resetPage) {
  if (disposed) return
  if (refreshInFlight) {
    pendingRefresh ??= { resetPage: false, resetScroll: false }
    pendingRefresh.resetPage ||= resetPage
    pendingRefresh.resetScroll ||= resetScroll
    return
  }
  if (resetPage) currentPage.value = 1
  if (startDate.value && endDate.value && startDate.value > endDate.value) {
    error.value = '开始日期不能晚于结束日期'
    return
  }
  refreshInFlight = true
  loading.value = true
  error.value = ''
  try {
    const data = await getRequestUsage(startDate.value, endDate.value, {
      page: currentPage.value,
      pageSize: pageSize.value,
      q: keyword.value.trim(),
      provider: provider.value.trim(),
      status: status.value,
    })
    if (disposed) return
    items.value = data.items || []
    // 轮询等静默刷新（resetPage=false）后同步详情：记录仍在列表则指向最新对象，已被清理或翻出当前筛选则关闭详情。
    if (!resetPage && selectedItem.value) {
      const selectedId = selectedItem.value.id
      selectedItem.value = items.value.find((item) => item.id === selectedId) || null
    }
    summary.value = data.summary || {}
    currentPage.value = Number(data.page || currentPage.value)
    pageSize.value = Number(data.page_size || pageSize.value)
    total.value = Number(data.total || 0)
    totalPages.value = Number(data.total_pages || 0)
    if (resetScroll) {
      await nextTick()
      if (!disposed && tableScrollRef.value) tableScrollRef.value.scrollTop = 0
    }
  } catch (e) {
    // 轮询瞬时失败保留已加载数据避免界面闪空（与 useDailyStats 同策略），错误由横幅展示。
    if (!disposed) error.value = e.message || String(e)
  } finally {
    refreshInFlight = false
    if (!disposed) loading.value = false
    if (!disposed && pendingRefresh) {
      const pending = pendingRefresh
      pendingRefresh = null
      void load(pending.resetPage, pending.resetScroll)
    }
  }
}

function clearFilters() {
  keyword.value = ''
  provider.value = ''
  status.value = ''
  load(true)
}

function changePage(nextPage) {
  if (loading.value || nextPage < 1 || nextPage > totalPages.value) return
  currentPage.value = nextPage
  // 翻页属于用户主动操作，需要回到表格顶部；但不能传 resetPage=true，否则页码会被重置为 1。
  load(false, true)
}

function openDetail(item) {
  selectedItem.value = item
  hideTooltip()
}

function closeDetail() {
  selectedItem.value = null
}

function trapDetailFocus(event) {
  if (event.key !== 'Tab' || !detailRef.value) return
  const focusables = Array.from(detailRef.value.querySelectorAll(
    'button:not(:disabled), [href], input:not(:disabled), select:not(:disabled), textarea:not(:disabled), [tabindex]:not([tabindex="-1"])'
  )).filter((element) => element.offsetParent !== null)
  if (!focusables.length) return
  const first = focusables[0]
  const last = focusables[focusables.length - 1]
  if (event.shiftKey && document.activeElement === first) {
    event.preventDefault()
    last.focus()
  } else if (!event.shiftKey && document.activeElement === last) {
    event.preventDefault()
    first.focus()
  }
}

function handleKeydown(event) {
  if (!selectedItem.value) return
  if (event.key === 'Escape') closeDetail()
  else trapDetailFocus(event)
}

async function copyText(value, successMessage) {
  const text = String(value || '').trim()
  if (!text) return
  const copied = await copy(text)
  if (disposed) return
  if (copied) {
    showToast(successMessage)
  } else {
    showToast('复制失败', { tone: 'error' })
  }
}

const summaryInputTokens = computed(() => {
  const input = Number(summary.value.input_tokens || 0)
  const cached = Number(summary.value.cache_read_tokens || 0) + Number(summary.value.cache_write_tokens || 0)
  return Math.max(0, input - cached)
})

const cards = computed(() => [
  { label: '请求数', value: formatNum(summary.value.requests), sub: `异常 ${formatNum(summary.value.errors)}`, tone: 'blue' },
  { label: '输入 Token', value: formatNum(summaryInputTokens.value), sub: `不含缓存 · 缓存读取 ${formatNum(summary.value.cache_read_tokens)}`, tone: 'cyan' },
  { label: '输出 Token', value: formatNum(summary.value.output_tokens), sub: `缓存写入 ${formatNum(summary.value.cache_write_tokens)}`, tone: 'violet' },
  { label: '费用（USD）', value: formatUsd(summary.value.cost_usd), sub: `首字 ${formatDuration(summary.value.average_first_byte_ms)} · 首内容 ${formatMeasuredDuration(summary.value.average_first_content_ms, Number(summary.value.content_samples || 0) > 0)} · 耗时 ${formatDuration(summary.value.average_duration_ms)}`, tone: 'amber' },
])

function contentMeasurementStatus(item) {
  if (!item?.content_measurement_complete) return '未知或未完整'
  if (!item.content_measured) return '未识别内容'
  return item.first_content_type || '已识别'
}

function applyAutoRange() {
  startDate.value = statsDaysAgo(6)
  endDate.value = statsDaysAgo(0)
  lastAutoStart = startDate.value
  lastAutoEnd = endDate.value
}

applyAutoRange()

function refreshTimerTick() {
  if (document.hidden || refreshInFlight) return
  // 跨自然日后自动跟进新统计范围；用户手动改过范围则不覆盖。
  const nextStart = statsDaysAgo(6)
  const nextEnd = statsDaysAgo(0)
  if (startDate.value === lastAutoStart && endDate.value === lastAutoEnd) {
    startDate.value = nextStart
    endDate.value = nextEnd
    lastAutoStart = nextStart
    lastAutoEnd = nextEnd
  }
  load()
}

function handleVisibilityChange() {
  if (!document.hidden) refreshTimerTick()
}

onMounted(() => {
  load()
  refreshTimer = setInterval(refreshTimerTick, 5000)
  document.addEventListener('visibilitychange', handleVisibilityChange)
  document.addEventListener('keydown', handleKeydown)
})

onBeforeUnmount(() => {
  disposed = true
  pendingRefresh = null
  hideTooltip()
  if (refreshTimer) clearInterval(refreshTimer)
  refreshTimer = null
  document.removeEventListener('visibilitychange', handleVisibilityChange)
  document.removeEventListener('keydown', handleKeydown)
})
</script>

<template>
  <div class="ui-page-shell h-full overflow-y-auto">
    <div class="ui-page-inner space-y-3">
      <header class="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h1 class="text-[22px] font-semibold tracking-tight text-ink">请求统计</h1>
          <p class="mt-0.5 text-[12px] text-ink-3">按请求记录和渠道配置单价计算费用（USD），并记录各请求指标；不保存请求内容和返回内容。</p>
        </div>
        <div class="flex flex-wrap items-center gap-2 ui-card p-1.5">
          <span class="px-1 text-[11px] font-medium text-ink-3">时间范围</span>
          <input v-model="startDate" type="date" aria-label="开始日期" class="ui-control-h ui-control px-2 text-[12px]" />
          <span class="text-[12px] text-ink-4">至</span>
          <input v-model="endDate" type="date" aria-label="结束日期" class="ui-control-h ui-control px-2 text-[12px]" />
          <button class="ui-control-h ui-primary-button px-3 text-[12px] font-medium disabled:opacity-60" :disabled="loading" @click="load(true)">
            <IconSearch class="mr-1 inline-block h-3.5 w-3.5 align-[-2px]" />
            {{ loading ? '加载中' : '查询' }}
          </button>
        </div>
      </header>

      <div class="flex flex-wrap items-center gap-2 ui-card p-2">
        <div class="flex shrink-0 items-center gap-1.5 px-1 text-[12px] font-semibold text-ink-2">
          <IconSearch class="h-3.5 w-3.5 text-ink-3" />
          <span>筛选</span>
          <span class="rounded-full bg-hover px-1.5 py-0.5 text-[10px] font-medium text-ink-3">{{ activeFilterCount }}</span>
        </div>
        <label class="relative min-w-[220px] flex-1">
          <span class="sr-only">关键词</span>
          <IconSearch class="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-ink-4" />
          <input v-model="keyword" aria-label="关键词" class="ui-control-h ui-control w-full pl-8 pr-2 text-[12px] text-ink" placeholder="模型、端点、路径或错误信息" @keyup.enter="load(true)" />
        </label>
        <label class="w-[160px]">
          <span class="sr-only">提供商</span>
          <input v-model="provider" aria-label="提供商" class="ui-control-h ui-control w-full px-2 text-[12px] text-ink" placeholder="提供商" @keyup.enter="load(true)" />
        </label>
        <label class="w-[120px]">
          <span class="sr-only">状态</span>
          <select v-model="status" aria-label="状态" class="ui-control-h ui-control w-full px-2 text-[12px] text-ink" @change="load(true)">
            <option value="">全部</option>
            <option value="success">成功</option>
            <option value="error">异常</option>
          </select>
        </label>
        <button class="inline-flex ui-control-h ui-control shrink-0 items-center gap-1.5 px-2.5 text-[11px] text-ink-3 hover:bg-hover disabled:opacity-40" :disabled="loading || activeFilterCount === 0" @click="clearFilters">
          <IconClose class="h-3 w-3" />
          清空
        </button>
      </div>

      <p v-if="error" class="ui-status-danger ui-card flex items-center gap-2 px-3 py-2 text-[12px]" role="alert">{{ error }}</p>

      <section class="grid grid-cols-2 gap-2.5 lg:grid-cols-4">
        <div v-for="card in cards" :key="card.label" class="ui-card border-t-2 px-4 py-3" :class="{
          'border-t-primary': card.tone === 'blue',
          'border-t-chart-cyan': card.tone === 'cyan',
          'border-t-accent': card.tone === 'violet',
          'border-t-warning': card.tone === 'amber',
        }">
          <div class="text-[11px] font-medium text-ink-3">{{ card.label }}</div>
          <div class="mt-1 text-[22px] font-semibold tabular-nums text-ink">{{ card.value }}</div>
          <div class="mt-1 text-[11px] text-ink-3">{{ card.sub }}</div>
        </div>
      </section>

      <section class="overflow-hidden ui-card">
        <div class="flex flex-wrap items-center justify-between gap-2 border-b border-line-2 bg-surface-2 px-3 py-2.5">
          <div>
            <h2 class="text-[14px] font-semibold text-ink">请求记录</h2>
            <p class="mt-0.5 text-[11px] text-ink-3">按创建时间倒序显示，筛选结果共 {{ formatNum(total) }} 条</p>
          </div>
          <span class="rounded-full bg-surface px-2 py-0.5 text-[11px] text-ink-3 ring-1 ring-hover-strong">{{ items.length }} 条</span>
        </div>
        <div v-if="!loading && displayItems.length === 0" class="motion-appear py-12 text-center text-[12px] text-ink-3">暂无请求统计</div>
        <div v-else ref="tableScrollRef" class="relative max-h-[calc(100vh-260px)] overflow-auto">
          <div v-if="loading" class="pointer-events-none absolute inset-x-0 top-0 z-20 h-0.5 overflow-hidden bg-primary-ring" aria-hidden="true">
            <div class="h-full w-1/3 bg-primary ui-progress-indeterminate"></div>
          </div>
          <table class="request-table w-full table-auto text-[12px]">
            <colgroup>
              <col style="width: 10%" />
              <col style="width: 12%" />
              <col style="width: 8%" />
              <col style="width: 6%" />
              <col style="width: 18%" />
              <col style="width: 8%" />
              <col style="width: 7%" />
              <col style="width: 7%" />
              <col style="width: 8%" />
              <col style="width: 6%" />
              <col style="width: 6%" />
              <col style="width: 4%" />
            </colgroup>
            <thead class="sticky top-0 z-10 bg-surface">
              <tr class="border-b border-line-2 text-left text-ink-3">
                <th class="font-medium">时间</th>
                <th class="font-medium">模型</th>
                <th class="font-medium">端点</th>
                <th class="fit-column font-medium">状态</th>
                <th class="fit-column text-right font-medium">Tokens</th>
                <th class="fit-column text-right font-medium">费用（USD）</th>
                <th class="fit-column text-right font-medium">首字</th>
                <th class="fit-column text-right font-medium">总耗时</th>
                <th class="fit-column text-right font-medium" title="输出速度按内容增量计时。标为「请求均速」的数值按总输出和请求总耗时计算。">输出 tok/s</th>
                <th class="fit-column font-medium">推理</th>
                <th class="fit-column font-medium">档位</th>
                <th class="font-medium">异常</th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="item in displayItems"
                :key="item.id"
                class="cursor-pointer border-b border-line-2 outline-none last:border-0 hover:bg-hover focus-visible:bg-primary-tint"
                tabindex="0"
                :aria-label="`查看 ${item.model_id || 'unknown'} 请求详情`"
                @click="openDetail(item)"
                @keydown.enter.prevent="openDetail(item)"
                @keydown.space.prevent="openDetail(item)"
              >
                <td class="whitespace-nowrap font-mono text-[11px] text-ink-2" :title="formatTime(item.created_at)">{{ formatTime(item.created_at) }}</td>
                <td class="max-w-0" :title="item.model_id || 'unknown'">
                  <div class="truncate font-medium text-ink">{{ item.model_id || 'unknown' }}</div>
                </td>
                <td class="max-w-0 font-mono text-[10px] text-ink-3" :title="item.endpoint || item.request_path || '—'"><div class="truncate">{{ item.endpoint || item.request_path || '—' }}</div></td>
                <td class="fit-column"><span class="inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[11px] font-medium" :class="item.success ? 'bg-success-tint text-success-fg' : 'bg-danger-tint text-danger-fg'" :aria-label="item.success ? '请求成功' : '请求异常'"><span class="h-1.5 w-1.5 rounded-full" :class="item.success ? 'bg-brand' : 'bg-danger'" aria-hidden="true"></span>{{ item.status_code || 'ERR' }}</span></td>
                <td class="fit-column text-right tabular-nums">
                  <span class="inline-flex cursor-help items-center gap-1 whitespace-nowrap" @mouseenter="showTooltip('tokens', item, $event)" @mousemove="moveTooltip" @mouseleave="hideTooltip"><span class="text-primary-fg">↓{{ formatNum(regularInputTokens(item)) }}</span><span class="text-accent">↑{{ formatNum(item.output_tokens) }}</span><span class="text-success">缓存{{ formatNum(cacheTokens(item)) }}</span></span>
                </td>
                <td class="fit-column text-right tabular-nums text-warning">
                  <span class="cursor-help whitespace-nowrap" @mouseenter="showTooltip('cost', item, $event)" @mousemove="moveTooltip" @mouseleave="hideTooltip">{{ formatUsd(totalCostUsd(item)) }}</span>
                </td>
                <td class="fit-column text-right tabular-nums"><span class="cursor-help whitespace-nowrap" @mouseenter="showTooltip('timing', item, $event)" @mousemove="moveTooltip" @mouseleave="hideTooltip">{{ formatDuration(item.first_byte_ms) }}</span></td>
                <td class="fit-column text-right tabular-nums"><span class="cursor-help whitespace-nowrap" @mouseenter="showTooltip('total', item, $event)" @mousemove="moveTooltip" @mouseleave="hideTooltip">{{ formatDuration(item.duration_ms) }}</span></td>
                <td class="fit-column whitespace-nowrap text-right font-mono tabular-nums text-ink-2" :title="tokenSpeedExplanation(item)">
                  {{ formatTokenRate(item.tokens_per_second ?? requestAverageTokenRate(item)) }}
                  <span v-if="requestAverageTokenRate(item) != null" class="ml-0.5 font-sans text-[10px] text-ink-3">请求均速</span>
                </td>
                <td class="fit-column whitespace-nowrap" :title="item.reasoning_effort || 'Default'">{{ item.reasoning_effort || 'Default' }}</td>
                <td class="fit-column whitespace-nowrap" :title="item.service_tier || 'Standard'">{{ item.service_tier || 'Standard' }}</td>
                <td class="max-w-0 text-[11px] text-danger" :title="item.error_message"><div class="truncate">{{ item.error_message || '—' }}</div></td>
              </tr>
            </tbody>
          </table>
        </div>
        <div class="flex flex-wrap items-center justify-between gap-2 border-t border-line-2 px-3 py-2 text-[12px] text-ink-3">
          <span v-if="!totalPages">共 {{ formatNum(total) }} 条</span>
          <span v-else>第 {{ currentPage }} / {{ totalPages }} 页</span>
          <div class="flex items-center gap-2">
            <label class="flex items-center gap-1">
              每页
              <select v-model.number="pageSize" class="ui-table-control-h ui-control px-1.5 text-[12px]" :disabled="loading" @change="load(true)">
                <option :value="25">25</option>
                <option :value="50">50</option>
                <option :value="100">100</option>
                <option :value="200">200</option>
              </select>
              条
            </label>
            <button class="ui-table-control-h ui-control px-2.5 disabled:cursor-not-allowed disabled:opacity-40" :disabled="loading || currentPage <= 1" @click="changePage(currentPage - 1)">上一页</button>
            <button class="ui-table-control-h ui-control px-2.5 disabled:cursor-not-allowed disabled:opacity-40" :disabled="loading || !totalPages || currentPage >= totalPages" @click="changePage(currentPage + 1)">下一页</button>
          </div>
        </div>
      </section>
    </div>

    <Teleport to="body">
      <Transition name="req-tip">
        <div v-if="tooltip" class="pointer-events-none fixed left-0 top-0 z-[var(--z-tooltip)]" :style="tooltipStyle">
          <div class="req-tip-body ui-popover border border-[#334155] bg-[#0f172a] dark:bg-surface p-3 text-left text-[12px] text-white">
        <template v-if="tooltip.type === 'tokens'">
          <div class="mb-2 text-[14px] font-semibold">Token 明细</div>
          <div class="space-y-1.5 text-[#cbd5e1]">
            <div class="flex justify-between"><span>总输入 Token</span><span class="font-medium text-white">{{ formatNum(totalInputTokens(tooltip.item)) }}</span></div>
            <div class="flex justify-between"><span>输入 Token（不含缓存）</span><span class="font-medium text-white">{{ formatNum(regularInputTokens(tooltip.item)) }}</span></div>
            <div class="flex justify-between"><span>输出 Token</span><span class="font-medium text-white">{{ formatNum(tooltip.item.output_tokens) }}</span></div>
            <div class="flex justify-between"><span>缓存读取 Token</span><span class="font-medium text-white">{{ formatNum(tooltip.item.cache_read_tokens) }}</span></div>
            <div class="flex justify-between"><span>缓存写入 Token</span><span class="font-medium text-white">{{ formatNum(tooltip.item.cache_write_tokens) }}</span></div>
          </div>
          <div class="mt-2 flex justify-between border-t border-[#334155] pt-2"><span>总 Token</span><span class="font-semibold text-[#22d3ee]">{{ formatNum(totalTokens(tooltip.item)) }}</span></div>
        </template>
        <template v-else-if="tooltip.type === 'cost'">
          <div class="mb-2 text-[14px] font-semibold">费用明细（USD）</div>
          <div class="space-y-1.5 text-[#cbd5e1]">
            <div class="flex justify-between"><span>输入费用（USD）</span><span class="font-medium text-white">{{ formatUsd(tooltip.item.input_cost) }}</span></div>
            <div class="flex justify-between"><span>输出费用（USD）</span><span class="font-medium text-white">{{ formatUsd(tooltip.item.output_cost) }}</span></div>
            <div class="flex justify-between"><span>缓存读取费用（USD）</span><span class="font-medium text-white">{{ formatUsd(tooltip.item.cache_read_cost) }}</span></div>
            <div class="flex justify-between"><span>缓存写入费用（USD）</span><span class="font-medium text-white">{{ formatUsd(tooltip.item.cache_write_cost) }}</span></div>
          </div>
          <div class="mt-2 flex justify-between border-t border-[#334155] pt-2"><span>费用合计（USD）</span><span class="font-semibold text-[#22d3ee]">{{ formatUsd(totalCostUsd(tooltip.item)) }}</span></div>
        </template>
        <template v-else>
          <div class="mb-2 text-[14px] font-semibold">{{ tooltip.type === 'total' ? '总耗时明细' : '首字耗时明细' }}</div>
          <div class="space-y-1.5 text-[#cbd5e1]">
            <div class="flex justify-between"><span>请求转换</span><span class="font-medium text-white">{{ formatDuration(tooltip.item.conversion_ms) }}</span></div>
            <div class="flex justify-between"><span>鉴权检查/刷新</span><span class="font-medium text-white">{{ formatDuration(tooltip.item.auth_ms) }}</span></div>
            <div class="flex justify-between"><span>DNS</span><span class="font-medium text-white">{{ formatDuration(tooltip.item.dns_ms) }}</span></div>
            <div class="flex justify-between"><span>连接代理/上游</span><span class="font-medium text-white">{{ formatDuration(tooltip.item.connect_ms) }}</span></div>
            <div class="flex justify-between"><span>TLS 握手</span><span class="font-medium text-white">{{ formatDuration(tooltip.item.tls_ms) }}</span></div>
            <div class="flex justify-between"><span>发送请求体</span><span class="font-medium text-white">{{ formatDuration(tooltip.item.request_send_ms) }}</span></div>
            <div class="flex justify-between"><span>上游等待响应</span><span class="font-medium text-white">{{ formatDuration(tooltip.item.upstream_wait_ms) }}</span></div>
            <div class="flex justify-between"><span>收到响应头总耗时</span><span class="font-medium text-white">{{ formatDuration(tooltip.item.response_header_ms) }}</span></div>
            <div class="flex justify-between"><span>响应头到首段流</span><span class="font-medium text-white">{{ formatDuration(tooltip.item.stream_wait_ms) }}</span></div>
            <div v-if="tooltip.type === 'total'" class="flex justify-between"><span>首字后流式阶段</span><span class="font-medium text-white">{{ formatDuration(streamingDuration(tooltip.item)) }}</span></div>
            <div class="flex justify-between"><span>连接复用</span><span class="font-medium text-white">{{ tooltip.item.reused_connection ? '是' : '否' }}</span></div>
            <div class="flex justify-between"><span>重试次数</span><span class="font-medium" :class="tooltip.item.retry_count ? 'text-[#fbbf24]' : 'text-white'">{{ tooltip.item.retry_count || 0 }}</span></div>
          </div>
          <div class="mt-2 flex justify-between border-t border-[#334155] pt-2"><span>{{ tooltip.type === 'total' ? '总耗时' : '总首字' }}</span><span class="font-semibold text-[#22d3ee]">{{ formatDuration(tooltip.type === 'total' ? tooltip.item.duration_ms : tooltip.item.first_byte_ms) }}</span></div>
        </template>
          </div>
        </div>
      </Transition>
    </Teleport>

    <Teleport to="body">
      <Transition name="motion-drawer" appear>
      <div v-if="selectedItem" class="fixed inset-0 z-[var(--z-drawer)] bg-black/15" @click.self="closeDetail">
        <aside ref="detailRef" class="motion-drawer-panel ml-auto flex h-full w-full max-w-[440px] flex-col border-l border-line bg-surface shadow-[-12px_0_32px_rgba(15,23,42,0.12)]" role="dialog" aria-modal="true" aria-labelledby="request-detail-title">
          <header class="flex shrink-0 items-start justify-between gap-3 border-b border-line px-4 py-3.5">
            <div class="min-w-0">
              <h2 id="request-detail-title" class="text-[16px] font-semibold text-ink">请求详情</h2>
              <p class="mt-1 truncate font-mono text-[11px] text-ink-3">#{{ selectedItem.id || '—' }} · {{ formatTime(selectedItem.created_at) }}</p>
            </div>
            <button ref="detailCloseRef" type="button" class="flex h-8 w-8 shrink-0 items-center justify-center ui-control text-ink-3 hover:bg-hover" aria-label="关闭请求详情" @click="closeDetail">
              <IconClose class="h-4 w-4" />
            </button>
          </header>

          <div class="min-h-0 flex-1 overflow-y-auto">
            <section class="border-b border-line-2 px-4 py-4">
              <div class="mb-3 flex items-center justify-between gap-3">
                <div class="min-w-0">
                  <div class="truncate text-[14px] font-semibold text-ink">{{ selectedItem.model_id || 'unknown' }}</div>
                  <div class="mt-1 text-[11px] text-ink-3">{{ selectedItem.provider || '—' }} · {{ selectedItem.endpoint || selectedItem.request_path || '—' }}</div>
                </div>
                <span class="inline-flex shrink-0 items-center gap-1.5 rounded-full px-2 py-1 text-[11px] font-medium" :class="selectedItem.success ? 'bg-success-tint text-success-fg' : 'bg-danger-tint text-danger-fg'">
                  <span class="h-1.5 w-1.5 rounded-full" :class="selectedItem.success ? 'bg-brand' : 'bg-danger'"></span>
                  {{ selectedItem.status_code || 'ERR' }}
                </span>
              </div>
              <dl class="grid grid-cols-2 gap-x-4 gap-y-2 text-[12px]">
                <div><dt class="text-ink-4">下发档位</dt><dd class="mt-0.5 font-medium" :class="selectedItem.requested_reasoning_effort && selectedItem.requested_reasoning_effort !== selectedItem.reasoning_effort ? 'text-warning' : 'text-ink-2'">{{ selectedItem.reasoning_effort || '未发送' }}</dd></div>
                <div><dt class="text-ink-4">请求档位 / 来源</dt><dd class="mt-0.5 font-medium text-ink-2">{{ selectedItem.requested_reasoning_effort || '-' }} / {{ selectedItem.reasoning_effort_source || '-' }}</dd></div>
                <div><dt class="text-ink-4">服务档位</dt><dd class="mt-0.5 font-medium text-ink-2">{{ selectedItem.service_tier || 'Standard' }}</dd></div>
                <div><dt class="text-ink-4">连接复用</dt><dd class="mt-0.5 font-medium text-ink-2">{{ selectedItem.reused_connection ? '是' : '否' }}</dd></div>
                <div><dt class="text-ink-4">同候选重试</dt><dd class="mt-0.5 font-medium" :class="selectedItem.retry_count ? 'text-warning' : 'text-ink-2'">{{ selectedItem.retry_count || 0 }}</dd></div>
                <div><dt class="text-ink-4">请求入口</dt><dd class="mt-0.5 truncate font-medium text-ink-2" :title="selectedItem.requested_model || '-'">{{ selectedItem.requested_model || '-' }}</dd></div>
                <div><dt class="text-ink-4">候选切换</dt><dd class="mt-0.5 font-medium" :class="selectedItem.failover_count ? 'text-warning' : 'text-ink-2'">{{ selectedItem.failover_count || 0 }}</dd></div>
                <div><dt class="text-ink-4">调度选择</dt><dd class="mt-0.5 font-medium text-ink-2">{{ selectedItem.dispatch_reason || 'direct' }}</dd></div>
                <div><dt class="text-ink-4">最后切换原因</dt><dd class="mt-0.5 font-medium" :class="selectedItem.failover_reason ? 'text-warning' : 'text-ink-2'">{{ selectedItem.failover_reason || '-' }}</dd></div>
                <div v-if="selectedItem.route_group_id"><dt class="text-ink-4">路由分组 ID</dt><dd class="mt-0.5 truncate font-mono text-[11px] text-ink-2" :title="selectedItem.route_group_id">{{ selectedItem.route_group_id }}</dd></div>
                <div v-if="selectedItem.selected_model_config_id"><dt class="text-ink-4">最终模型配置 ID</dt><dd class="mt-0.5 truncate font-mono text-[11px] text-ink-2" :title="selectedItem.selected_model_config_id">{{ selectedItem.selected_model_config_id }}</dd></div>
              </dl>
            </section>

            <section class="border-b border-line-2 px-4 py-4">
              <h3 class="mb-3 text-[13px] font-semibold text-ink">Token 与费用（USD）</h3>
              <dl class="grid grid-cols-2 gap-x-5 gap-y-2.5 text-[12px]">
                <div><dt class="text-ink-4">普通输入</dt><dd class="mt-0.5 font-medium tabular-nums text-primary-fg">{{ formatNum(regularInputTokens(selectedItem)) }}</dd></div>
                <div><dt class="text-ink-4">输出</dt><dd class="mt-0.5 font-medium tabular-nums text-accent">{{ formatNum(selectedItem.output_tokens) }}</dd></div>
                <div><dt class="text-ink-4">缓存读取</dt><dd class="mt-0.5 font-medium tabular-nums text-success">{{ formatNum(selectedItem.cache_read_tokens) }}</dd></div>
                <div><dt class="text-ink-4">缓存写入</dt><dd class="mt-0.5 font-medium tabular-nums text-success">{{ formatNum(selectedItem.cache_write_tokens) }}</dd></div>
                <div><dt class="text-ink-4">总 Token</dt><dd class="mt-0.5 font-semibold tabular-nums text-ink">{{ formatNum(totalTokens(selectedItem)) }}</dd></div>
                <div><dt class="text-ink-4">费用（USD）</dt><dd class="mt-0.5 font-semibold tabular-nums text-warning">{{ formatUsd(totalCostUsd(selectedItem)) }}</dd></div>
                <div>
                  <dt class="text-ink-4">{{ requestAverageTokenRate(selectedItem) != null ? '请求均速' : '输出速度' }}</dt>
                  <dd class="mt-0.5 font-semibold tabular-nums text-ink">{{ formatTokenRate(selectedItem.tokens_per_second ?? requestAverageTokenRate(selectedItem)) }} tok/s</dd>
                </div>
              </dl>
              <p class="mt-2 text-[11px] leading-4 text-ink-4">{{ tokenSpeedExplanation(selectedItem) }}</p>
            </section>

            <section class="border-b border-line-2 px-4 py-4">
              <h3 class="mb-3 text-[13px] font-semibold text-ink">耗时分解</h3>
              <dl class="grid grid-cols-[1fr_auto] gap-x-4 gap-y-2 text-[12px]">
                <dt class="text-ink-3">请求转换</dt><dd class="tabular-nums text-ink-2">{{ formatDuration(selectedItem.conversion_ms) }}</dd>
                <dt class="text-ink-3">前缀审计</dt><dd class="tabular-nums text-ink-2">{{ formatDuration(selectedItem.audit_ms) }}</dd>
                <dt class="text-ink-3">会话状态</dt><dd class="tabular-nums text-ink-2">{{ formatDuration(selectedItem.session_read_ms) }}</dd>
                <dt class="text-ink-3">DNS</dt><dd class="tabular-nums text-ink-2">{{ formatDuration(selectedItem.dns_ms) }}</dd>
                <dt class="text-ink-3">连接上游</dt><dd class="tabular-nums text-ink-2">{{ formatDuration(selectedItem.connect_ms) }}</dd>
                <dt class="text-ink-3">TLS 握手</dt><dd class="tabular-nums text-ink-2">{{ formatDuration(selectedItem.tls_ms) }}</dd>
                <dt class="text-ink-3">上游等待响应</dt><dd class="tabular-nums text-ink-2">{{ formatDuration(selectedItem.upstream_wait_ms) }}</dd>
                <dt class="text-ink-3">亲和容量等待</dt><dd class="tabular-nums text-ink-2">{{ formatDuration(selectedItem.capacity_wait_ms) }}</dd>
                <dt class="text-ink-3">首字耗时</dt><dd class="font-medium tabular-nums text-primary-fg">{{ formatDuration(selectedItem.first_byte_ms) }}</dd>
                <dt class="text-ink-3">首事件耗时</dt><dd class="tabular-nums text-ink-2">{{ formatDuration(selectedItem.first_event_ms) }}</dd>
                <dt class="text-ink-3">首内容耗时</dt><dd class="tabular-nums text-ink-2">{{ formatMeasuredDuration(selectedItem.first_content_ms, selectedItem.content_measured) }}</dd>
                <dt class="text-ink-3">末次内容耗时</dt><dd class="tabular-nums text-ink-2">{{ formatMeasuredDuration(selectedItem.last_content_ms, selectedItem.content_measured && Number(selectedItem.last_content_ms) > 0) }}</dd>
                <dt class="text-ink-3">内容类型</dt><dd class="text-ink-2">{{ contentMeasurementStatus(selectedItem) }}</dd>
                <dt class="text-ink-3">最大内容间隔</dt><dd class="tabular-nums text-ink-2">{{ formatMeasuredDuration(selectedItem.max_content_gap_ms, selectedItem.content_measured) }}</dd>
                <dt class="text-ink-3">底层尝试</dt><dd class="tabular-nums text-ink-2">{{ selectedItem.wire_attempt_count ? selectedItem.wire_attempt_count : '—' }}<span v-if="selectedItem.transport_fallback_count" class="text-warning"> · 回退 {{ selectedItem.transport_fallback_count }}</span></dd>
                <dt class="text-ink-3">总耗时</dt><dd class="font-medium tabular-nums text-ink">{{ formatDuration(selectedItem.duration_ms) }}</dd>
              </dl>
            </section>

            <section v-if="selectedItem.error_message" class="px-4 py-4">
              <div class="mb-2 flex items-center justify-between gap-3">
                <h3 class="text-[13px] font-semibold text-danger">异常信息</h3>
                <button type="button" class="inline-flex h-7 items-center gap-1 ui-control px-2 text-[11px] text-ink-3 hover:bg-hover" @click="copyText(selectedItem.error_message, '错误信息已复制')">
                  <IconCopy class="h-3 w-3" />
                  复制
                </button>
              </div>
              <pre class="whitespace-pre-wrap break-words rounded-lg border border-danger-tint-line bg-danger-tint p-3 font-mono text-[11px] leading-5 text-danger">{{ selectedItem.error_message }}</pre>
            </section>
          </div>
        </aside>
      </div>
      </Transition>
    </Teleport>
  </div>
</template>

<style scoped>
.request-table th,
.request-table td {
  padding: 6px 4px;
}

.request-table .fit-column {
  white-space: nowrap;
}

.request-table th {
  white-space: nowrap;
}

.request-table th:first-child,
.request-table td:first-child {
  padding-left: 12px;
  padding-right: 8px;
}

.request-table th:last-child,
.request-table td:last-child {
  padding-right: 12px;
}

/* tooltip 出入场：根元素淡入淡出（Transition 据此识别时长），内层负责轻微位移；
   两者属性均不与内联 transform 定位冲突，时长与缓动已对齐全局令牌
   （--dur-fast + --ease-out-quart / --ease-in-quart）。 */
.req-tip-body {
  transition: transform var(--dur-fast) var(--ease-out-quart);
}

.req-tip-enter-active {
  transition: opacity var(--dur-fast) var(--ease-out-quart);
}

.req-tip-leave-active {
  transition: opacity var(--dur-fast) var(--ease-in-quart);
}

.req-tip-enter-from,
.req-tip-leave-to {
  opacity: 0;
}

.req-tip-enter-from .req-tip-body {
  transform: translateY(4px);
}

@media (prefers-reduced-motion: reduce) {
  .req-tip-enter-active,
  .req-tip-leave-active,
  .req-tip-body {
    transition: none;
  }
}
</style>
