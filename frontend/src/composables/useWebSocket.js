// useWebSocket.js
// 全局单例 WebSocket：日志在模块级共享，切换路由不丢失

import { markRaw, ref, shallowRef } from 'vue'

const messages = shallowRef([])
const connected = ref(false)
const MAX_MESSAGES = 500
const MAX_PENDING_MESSAGES = 500
const MAX_TOTAL_DETAIL_BYTES = 8 * 1024 * 1024
const MAX_MESSAGE_DETAIL_BYTES = 512 * 1024
const TRUNCATED_DETAIL_SUFFIX = '\n\n... 已截断，原始详情过大。'
const detailEncoder = new TextEncoder()
const truncationBytes = detailEncoder.encode(TRUNCATED_DETAIL_SUFFIX).length
const detailSizes = new WeakMap()
let detailScratch
let messageSequence = 0

function detailBytes(msg) {
  return detailSizes.get(msg) ?? 0
}

function normalizeMessage(msg) {
  if (!msg || typeof msg !== 'object') return msg
  const detail = msg.detail
  const normalized = msg.id ? msg : { ...msg, id: `ws-${Date.now()}-${messageSequence++}` }
  if (typeof detail === 'string' && detail.length) {
    detailScratch ??= new Uint8Array(MAX_MESSAGE_DETAIL_BYTES)
    const { read, written } = detailEncoder.encodeInto(detail, detailScratch)
    if (read < detail.length) {
      normalized.detail = detail.slice(0, read) + TRUNCATED_DETAIL_SUFFIX
      detailSizes.set(normalized, written + truncationBytes)
    } else {
      detailSizes.set(normalized, written)
    }
  }
  return markRaw(normalized)
}

// rAF 暂停时环形缓冲仍逐条执行容量限制，淘汰只移动下标并释放旧引用。
const pendingMessages = new Array(MAX_PENDING_MESSAGES)
let pendingHead = 0
let pendingCount = 0
let pendingDetailBytes = 0
let messagesDetailBytes = 0
let flushHandle = 0

function flushMessages() {
  flushHandle = 0
  if (!pendingCount) return
  const previous = messages.value
  let first = 0
  messagesDetailBytes += pendingDetailBytes
  while (previous.length - first + pendingCount > MAX_MESSAGES || messagesDetailBytes > MAX_TOTAL_DETAIL_BYTES) {
    messagesDetailBytes -= detailBytes(previous[first++])
  }
  const next = previous.slice(first)
  for (let i = 0; i < pendingCount; i++) {
    const index = (pendingHead + i) % MAX_PENDING_MESSAGES
    next.push(pendingMessages[index])
    pendingMessages[index] = undefined
  }
  pendingHead = 0
  pendingCount = 0
  pendingDetailBytes = 0
  messages.value = next
}

function enqueueMessage(msg) {
  const normalized = normalizeMessage(msg)
  const bytes = detailBytes(normalized)
  while (pendingCount === MAX_PENDING_MESSAGES || pendingDetailBytes + bytes > MAX_TOTAL_DETAIL_BYTES) {
    pendingDetailBytes -= detailBytes(pendingMessages[pendingHead])
    pendingMessages[pendingHead] = undefined
    pendingHead = (pendingHead + 1) % MAX_PENDING_MESSAGES
    pendingCount--
  }
  pendingMessages[(pendingHead + pendingCount) % MAX_PENDING_MESSAGES] = normalized
  pendingCount++
  pendingDetailBytes += bytes
  if (!flushHandle) {
    flushHandle = requestAnimationFrame(flushMessages)
  }
}

function cancelPendingFlush() {
  if (flushHandle) {
    cancelAnimationFrame(flushHandle)
    flushHandle = 0
  }
  pendingMessages.fill(undefined)
  pendingHead = 0
  pendingCount = 0
  pendingDetailBytes = 0
}

const RECONNECT_BASE_DELAY_MS = 2000
const RECONNECT_MAX_DELAY_MS = 60000

let ws = null
let reconnectTimer = null
let reconnectDelay = RECONNECT_BASE_DELAY_MS
let started = false

function clearReconnectTimer() {
  if (reconnectTimer) {
    clearTimeout(reconnectTimer)
    reconnectTimer = null
  }
}

// 指数退避：初始 2s，每次失败翻倍，上限 60s；连接成功（onopen）时复位
function scheduleReconnect() {
  clearReconnectTimer()
  reconnectTimer = setTimeout(() => {
    reconnectTimer = null
    connect()
  }, reconnectDelay)
  reconnectDelay = Math.min(reconnectDelay * 2, RECONNECT_MAX_DELAY_MS)
}

function connect() {
  // 已有连接或已排定重连时防止重复连接
  if (ws || reconnectTimer) return

  const protocol = location.protocol === 'https:' ? 'wss:' : 'ws:'
  const url = `${protocol}//${location.host}/ws`

  const socket = new WebSocket(url)
  ws = socket

  socket.onopen = () => {
    if (ws !== socket) return
    connected.value = true
    reconnectDelay = RECONNECT_BASE_DELAY_MS
  }

  socket.onmessage = (event) => {
    if (ws !== socket) return
    try {
      enqueueMessage(JSON.parse(event.data))
    } catch {
      // ignore
    }
  }

  socket.onclose = () => {
    if (ws !== socket) return
    connected.value = false
    ws = null
    scheduleReconnect()
  }

  socket.onerror = () => {
    if (ws === socket) socket.close()
  }
}

function clearMessages() {
  cancelPendingFlush()
  detailScratch?.fill(0)
  messagesDetailBytes = 0
  messages.value = []
}

// 全局启动一次（应用初始化时调用）
export function startWebSocket() {
  if (started) return
  started = true
  connect()
}

export function useWebSocket() {
  return { messages, connected, clearMessages }
}
