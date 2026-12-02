import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import test from 'node:test'
import { compileScript, parse } from '@vue/compiler-sfc'
import { createRenderer, effectScope, h, isReactive, nextTick, reactive, watch } from 'vue'
import { request } from '../src/api/http.js'
import { useCopy } from '../src/composables/useCopy.js'
import { startWebSocket, useWebSocket } from '../src/composables/useWebSocket.js'
import { AUTO_ROUTING_SETTINGS_KEY, emptyAutoDutyConfig } from '../src/utils/autoDutyConfig.js'

const stubComponent = 'data:text/javascript,export default { render() { return null } }'
const settle = () => new Promise(setImmediate)
const testCleanups = new WeakMap()

function cleanup(t, action) {
  if (!testCleanups.has(t)) {
    testCleanups.set(t, [])
    t.after(() => { for (const restore of testCleanups.get(t).reverse()) restore() })
  }
  testCleanups.get(t).push(action)
}

function deferred() {
  let resolve
  let reject
  const promise = new Promise((done, fail) => { resolve = done; reject = fail })
  return { promise, resolve, reject }
}

function node(tag) {
  let scroll = 0
  return {
    tag, children: [], clientHeight: 820, scrollHeight: 820,
    get scrollTop() { return scroll },
    set scrollTop(value) { scroll = Math.min(value, Math.max(0, this.scrollHeight - this.clientHeight)) },
  }
}

const renderer = createRenderer({
  createElement: node,
  createText: (text) => ({ text }),
  createComment: () => ({}),
  setText: (element, text) => { element.text = text },
  setElementText: (element, text) => { element.text = text },
  patchProp: (element, key, _, value) => { element[key] = value },
  parentNode: (element) => element.parent,
  nextSibling: (element) => element.parent?.children[element.parent.children.indexOf(element) + 1],
  remove(element) {
    const children = element.parent.children
    children.splice(children.indexOf(element), 1)
  },
  insert(element, parent, anchor) {
    const oldIndex = element.parent?.children.indexOf(element) ?? -1
    if (oldIndex >= 0) element.parent.children.splice(oldIndex, 1)
    const index = anchor ? parent.children.indexOf(anchor) : parent.children.length
    parent.children.splice(index, 0, element)
    element.parent = parent
  },
})

async function mount(t, path, props = null, withTemplate = false) {
  const file = new URL(`../src/${path}`, import.meta.url)
  const { descriptor } = parse(await readFile(file, 'utf8'), { filename: path })
  const source = compileScript(descriptor, { id: path, inlineTemplate: withTemplate }).content.replace(
    /from (['"])([^'"\n]+)\1/g,
    (_, _quote, specifier) => `from ${JSON.stringify(specifier.endsWith('.vue') ? stubComponent :
      specifier.startsWith('.') ? new URL(specifier, file).href : import.meta.resolve(specifier))}`,
  )
  const encoded = Buffer.from(`${source}\n//# sourceURL=${file.href}`).toString('base64')
  const { default: component } = await import(`data:text/javascript;base64,${encoded}`)
  if (!withTemplate) component.render = () => null
  const root = node('root')
  const app = renderer.createApp({ render: () => h(component, { ...props }) })
  const instance = app.mount(root).$.subTree.component
  let mounted = true
  function unmount() {
    if (!mounted) return
    mounted = false
    app.unmount()
  }
  cleanup(t, unmount)
  return { state: instance.setupState, root, unmount }
}

function findAll(element, predicate) {
  return [...(predicate(element) ? [element] : []), ...(element.children || []).flatMap((child) => findAll(child, predicate))]
}

function stubGlobals(t, values) {
  for (const [key, value] of Object.entries(values)) {
    const original = Object.getOwnPropertyDescriptor(globalThis, key)
    Object.defineProperty(globalThis, key, { configurable: true, writable: true, value })
    cleanup(t, () => {
      if (original) Object.defineProperty(globalThis, key, original)
      else delete globalThis[key]
    })
  }
}

test('Ctrl/Cmd+K focuses only the models view and hidden group polling pauses', async (t) => {
  let activeInterval
  let healthRequests = 0
  const window = new EventTarget()
  window.setInterval = (callback) => { activeInterval = callback; return 1 }
  window.clearInterval = () => { activeInterval = null }
  const document = new EventTarget()
  stubGlobals(t, { window, document, fetch: async (path) => {
    if (path === '/api/model-groups/status') healthRequests++
    return Response.json([])
  } })
  const { state, unmount } = await mount(t, 'views/Models.vue')
  await settle()
  let focuses = 0
  state.searchInput = { focus: () => { focuses++ } }
  for (const modifier of ['ctrlKey', 'metaKey']) {
    let prevented = false
    state.onGlobalKeydown({ [modifier]: true, key: 'K', preventDefault: () => { prevented = true } })
    assert.equal(prevented, true)
  }
  assert.equal(focuses, 2)
  state.activeView = 'groups'
  await settle()
  state.onGlobalKeydown({ ctrlKey: true, key: 'k', preventDefault: () => assert.fail('groups intercepted Ctrl+K') })
  assert.ok(healthRequests > 0)
  const before = healthRequests
  document.hidden = true
  activeInterval()
  await settle()
  assert.equal(healthRequests, before)
  document.hidden = false
  document.dispatchEvent(new Event('visibilitychange'))
  await settle()
  assert.equal(healthRequests, before + 1)
  unmount()
  assert.equal(activeInterval, null)
  document.dispatchEvent(new Event('visibilitychange'))
  assert.equal(healthRequests, before + 1)
})

test('LogList re-observes empty-to-populated transitions and keeps surviving selections', async (t) => {
  let observer
  class ResizeObserver {
    constructor(callback) { this.resize = callback; this.elements = new Set(); observer = this }
    observe(element) { this.elements.add(element) }
    unobserve(element) { this.elements.delete(element) }
    disconnect() { this.elements.clear() }
  }
  stubGlobals(t, { ResizeObserver })
  const props = reactive({ messages: [], filter: {} })
  const { root } = await mount(t, 'components/inspector/LogList.vue', props, true)
  assert.equal(observer.elements.size, 0)
  const logs = Array.from({ length: 70 }, (_, id) => ({ id: `${id}`, message: `log ${id}` }))
  props.messages = logs
  await settle()
  const rows = () => findAll(root, (element) => element.class?.includes('log-row'))
  const scrollbox = [...observer.elements][0]
  assert.ok(scrollbox)
  assert.equal(rows().length, 44)
  scrollbox.clientHeight = 1230
  observer.resize()
  await nextTick()
  assert.equal(rows().length, 54)
  rows()[0].children[0].onChange()
  rows()[1].children[0].onChange()
  props.messages = [...logs.slice(1), { id: '70', message: 'new log' }]
  await settle()
  assert.equal(findAll(root, (element) => element.text === '已选 1 条').length, 1)
  props.filter.search = 'no results'
  await settle()
  assert.equal(observer.elements.size, 0)
  props.filter.search = ''
  await settle()
  assert.equal(observer.elements.size, 1)
  assert.notEqual([...observer.elements][0], scrollbox)
  props.messages = []
  await settle()
  assert.equal(observer.elements.size, 0)
  props.messages = logs
  await settle()
  assert.equal(observer.elements.size, 1)
  assert.equal(findAll(root, (element) => element.text?.startsWith('已选')).length, 0)
})

test('WebSocket batches shallow snapshots in order and enforces both limits across flush and clear', (t) => {
  let socket
  let frame
  class WebSocket { constructor() { socket = this } }
  stubGlobals(t, {
    location: { protocol: 'http:', host: 'localhost' }, WebSocket,
    requestAnimationFrame: (callback) => { assert.equal(frame, undefined); frame = callback; return 1 },
    cancelAnimationFrame: () => { frame = undefined },
  })
  const { messages, clearMessages } = useWebSocket()
  startWebSocket()
  const send = (msg) => socket.onmessage({ data: JSON.stringify(msg) })
  const flush = () => { const callback = frame; frame = undefined; callback() }
  let publishes = 0
  t.after(watch(messages, () => { publishes++ }, { flush: 'sync' }))
  for (let id = 1; id <= 800; id++) send({ id, metadata: { nested: true } })
  assert.equal(messages.value.length, 0)
  flush()
  assert.equal(publishes, 1)
  assert.equal(isReactive(messages.value[0].metadata), false)
  assert.deepEqual(messages.value.map(({ id }) => id), Array.from({ length: 500 }, (_, i) => i + 301))
  const first = messages.value[1]
  send({ id: 801 })
  flush()
  assert.strictEqual(messages.value[0], first)
  const detail = 'x'.repeat(512 * 1024 + 1)
  for (let batch = 0; batch < 3; batch++) {
    for (let index = 0; index < 6; index++) send({ id: 900 + batch * 6 + index, detail })
    flush()
  }
  assert.equal(messages.value.length, 15)
  assert.equal(messages.value[0].id, 903)
  assert.match(messages.value.at(-1).detail, /已截断/)
  for (let id = 920; id < 938; id++) send({ id, detail })
  flush()
  assert.deepEqual(messages.value.map(({ id }) => id), Array.from({ length: 15 }, (_, i) => 923 + i))
  const multiByte = '界🙂'.repeat(75000)
  for (let id = 950; id < 968; id++) send({ id, detail: multiByte })
  flush()
  assert.deepEqual(messages.value.map(({ id }) => id), Array.from({ length: 15 }, (_, i) => 953 + i))
  const lastDetail = messages.value.at(-1).detail
  assert.match(lastDetail, /已截断/)
  const prefix = lastDetail.slice(0, lastDetail.indexOf('\n\n'))
  assert.ok(Buffer.byteLength(prefix) <= 512 * 1024)
  assert.ok(multiByte.startsWith(prefix))
  assert.ok(!/[\uD800-\uDBFF]$/.test(prefix), 'truncation keeps supplementary characters intact')
  assert.ok(messages.value.reduce((sum, item) => sum + Buffer.byteLength(item.detail), 0) <= 8 * 1024 * 1024)
  send({ id: 'discard' })
  clearMessages()
  assert.equal(frame, undefined)
  send({ id: 'after-clear' })
  flush()
  assert.deepEqual(messages.value, [{ id: 'after-clear' }])
})

test('request preserves caller cancellation and classifies internal timeout during fetch or body read', async (t) => {
  let readingBody = false
  stubGlobals(t, { fetch: async (_path, { signal }) => {
    const interrupted = new Promise((_, reject) => signal.addEventListener('abort', () => reject(signal.reason)))
    return readingBody ? { ok: true, json: () => interrupted } : interrupted
  } })
  const run = async () => {
    const controller = new AbortController()
    const pending = request('/test', { signal: controller.signal })
    controller.abort()
    await assert.rejects(pending, (error) => error === controller.signal.reason)
  }
  const keepAlive = setInterval(() => {}, 1000)
  t.after(() => clearInterval(keepAlive))
  await run()
  await assert.rejects(request('/test', { timeout: 1 }), /请求超时/)
  readingBody = true
  await run()
  await assert.rejects(request('/test', { timeout: 1 }), /请求超时/)
})

test('RequestUsage queues a scroll reset, cleans up timers, and falls back on clipboard denial', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout', 'setInterval'] })
  const requests = []
  const document = new EventTarget()
  const clipboard = []
  document.body = { appendChild() {}, removeChild() {} }
  document.createElement = () => ({ style: {}, setAttribute() {}, select() { clipboard.push(this.value) } })
  document.execCommand = () => true
  const writeText = async () => { throw new Error('denied') }
  stubGlobals(t, { document, window: { setTimeout }, navigator: { clipboard: { writeText } }, fetch: () => {
    const pending = deferred()
    requests.push(pending)
    return pending.promise
  } })
  const { state, unmount } = await mount(t, 'views/RequestUsage.vue')
  assert.equal(requests.length, 1)
  const scroll = { scrollTop: 500 }
  state.tableScrollRef = scroll
  void state.load(false, true)
  requests[0].resolve(Response.json({ items: [{ id: 1 }] }))
  await settle()
  assert.equal(requests.length, 2)
  requests[1].resolve(Response.json({ items: [{ id: 2 }] }))
  await settle()
  assert.equal(scroll.scrollTop, 0)
  await state.copyText(' text ', 'copied')
  assert.deepEqual(clipboard, ['text'])
  state.showTooltip('sample', {}, { clientX: 3, clientY: 4 })
  void state.load()
  unmount()
  requests[2].resolve(Response.json({ items: [{ id: 3 }] }))
  await settle()
  t.mock.timers.tick(700)
  assert.equal(state.tooltip, null)
  assert.equal(state.items[0].id, 2)
})

test('RequestUsage skips a polling tick while a request is running', async (t) => {
  const requests = []
  const document = new EventTarget()
  stubGlobals(t, { document, fetch: () => {
    const pending = deferred()
    requests.push(pending)
    return pending.promise
  } })
  const { state } = await mount(t, 'views/RequestUsage.vue')
  state.refreshTimerTick()
  document.hidden = true
  requests[0].resolve(Response.json({ items: [] }))
  await settle()
  assert.equal(requests.length, 1)
  assert.equal(state.loading, false)
  document.hidden = false
  document.dispatchEvent(new Event('visibilitychange'))
  assert.equal(requests.length, 2)
  requests[1].resolve(Response.json({ items: [] }))
  await settle()
})

test('Clipboard completion after its component scope closes skips the feedback timer', async (t) => {
  const write = deferred()
  stubGlobals(t, { navigator: { clipboard: { writeText: () => write.promise } } })
  const scope = effectScope()
  const { copy, copied } = scope.run(useCopy)
  const result = copy('text')
  scope.stop()
  write.resolve()
  assert.equal(await result, true)
  assert.equal(copied.value, false)
})

test('Inspector ignores clipboard failures that arrive after unmount', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  let toastTimers = 0
  const write = deferred()
  stubGlobals(t, {
    ResizeObserver: class { disconnect() {} },
    navigator: { clipboard: { writeText: () => write.promise } },
    window: { setTimeout: () => { toastTimers++ } },
  })
  const list = await mount(t, 'components/inspector/LogList.vue')
  const detail = await mount(t, 'components/inspector/LogDetail.vue', { entry: { detail: 'text' } })
  const copies = Promise.all([list.state.copySelected(), detail.state.copyDetail()])
  list.unmount()
  detail.unmount()
  write.reject(new Error('denied after leaving Inspector'))
  await copies
  assert.deepEqual({ toastTimers, detailFeedback: detail.state.copyFailed }, { toastTimers: 0, detailFeedback: '' })
})

test('Usage drops stale date logs when closed and when unmounted', async (t) => {
  const requests = []
  stubGlobals(t, { document: new EventTarget(), fetch: async (path) => {
    if (!path.startsWith('/api/logs?')) return Response.json({ daily: [] })
    const pending = deferred()
    requests.push(pending)
    return pending.promise
  } })
  const { state, unmount } = await mount(t, 'views/Usage.vue')
  await settle()
  const first = state.selectDate('2026-12-01')
  state.closeSelectedDate()
  assert.equal(state.logsLoading, false)
  requests[0].resolve(Response.json({ items: [{ id: 1 }] }))
  await first
  assert.deepEqual(state.selectedDateLogs, [])
  const last = state.selectDate('2026-12-01')
  unmount()
  requests[1].resolve(Response.json({ items: [{ id: 2 }] }))
  await last
  assert.deepEqual(state.selectedDateLogs, [])
})

test('Auto reuses model/group choices and preserves quick-rule validations and save payload', async (t) => {
  const models = [{ id: 'model', model_id: 'real-model', provider: 'openai', enabled: true }]
  const groups = [{ id: 'group', name: 'Group', enabled: true, members: [{ model_id: 'model', priority: 1 }] }]
  const initial = emptyAutoDutyConfig()
  initial.default_model_id = 'group'
  initial.duty_models.code_review = { model_id: 'model', reasoning_effort: '' }
  const identity = { definition_id: '', definition_revision: '', node_path: 'loop/review' }
  initial.node_bindings = [{ ...identity, duty: 'code_review' }]
  const settings = {
    [AUTO_ROUTING_SETTINGS_KEY]: JSON.stringify(initial),
    classifier_model_id: 'model',
  }
  const writes = []
  stubGlobals(t, { window: { setTimeout() {} }, fetch: async (path, init) => {
    if (init.method === 'PUT') {
      writes.push({ path, body: JSON.parse(init.body) })
      return Response.json({})
    }
    return Response.json({
      '/api/settings': settings,
      '/api/models': models,
      '/api/model-groups': groups,
      '/api/auto-routing/observations': [{ ...identity, selection_source: 'node_binding_path', selected_duty: 'code_review' }],
      '/api/auto-routing/history': { items: [] },
    }[path])
  } })
  const { state } = await mount(t, 'components/dashboard/AutoRoutingSettings.vue')
  await settle()
  const [card] = state.filteredCatalogCards
  assert.ok(card?.identityComplete)
  const options = state.optionsFor('model')
  assert.deepEqual(options.map((option) => option.id), ['model', 'group'])
  const unavailable = state.optionsFor('missing')
  assert.deepEqual(unavailable.map(({ id, disabled }) => [id, disabled]), [['missing', true], ['model', false], ['group', false]])
  assert.match(unavailable[0].label, /保留现有值/)
  for (const selection of ['target:missing', 'target:group']) {
    const expected = state.quickRuleValidationErrors(card.latestRoute, selection)
    assert.equal(expected.length === 0, selection === 'target:group')
    state.setQuickSelection(card, selection)
    assert.deepEqual(state.catalogRows[0].errors, expected)
    assert.strictEqual(state.catalogRows[0].errors, state.catalogRows[0].errors)
    state.applyQuickRule(card)
    if (expected.length) assert.deepEqual(state.config.node_overrides, [])
  }
  const expected = { ...initial, node_bindings: [], node_overrides: [{ ...identity, model_id: 'group', reasoning_effort: '' }] }
  await state.save()
  assert.deepEqual(writes, [{ path: '/api/settings', body: { [AUTO_ROUTING_SETTINGS_KEY]: JSON.stringify(expected) } }])
  assert.strictEqual(state.optionsFor('group'), options)
  assert.deepEqual(state.models, models)
  assert.deepEqual(state.groups, groups)
})
