import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import test from 'node:test'
import { setImmediate } from 'node:timers/promises'
import { createRenderer, h, nextTick } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { useDailyStats } from '../src/composables/useStats.js'

const realComponents = new Set(['Dashboard.vue', 'StatsCard.vue', 'StatusBar.vue', 'UsageBreakdown.vue'])

async function compileComponent(url) {
  // This renderer has no CSS animations; keep the real dialog and handlers.
  const source = (await readFile(url, 'utf8')).replaceAll('<Transition ', '<Transition :css="false" ')
  const { descriptor, errors } = parse(source, { filename: url.pathname })
  assert.deepEqual(errors, [])
  const { content } = compileScript(descriptor, {
    id: url.pathname, inlineTemplate: true, templateOptions: { compilerOptions: { hoistStatic: false } },
  })
  const imports = new Map()
  for (const [, specifier] of content.matchAll(/ from ['"]([^'"]+)['"]/g)) {
    if (specifier.endsWith('.vue')) {
      imports.set(specifier, realComponents.has(specifier.split('/').at(-1))
        ? await compileComponent(new URL(specifier, url))
        : 'data:text/javascript,export default { render() { return null } }')
    } else {
      imports.set(specifier, specifier.startsWith('.') ? new URL(specifier, url).href : import.meta.resolve(specifier))
    }
  }
  const code = content.replace(/ from ['"]([^'"]+)['"]/g, (_, specifier) => ` from ${JSON.stringify(imports.get(specifier))}`)
  return `data:text/javascript,${encodeURIComponent(code)}`
}

const { default: Dashboard } = await import(await compileComponent(new URL('../src/views/Dashboard.vue', import.meta.url)))
const { default: StatusBar } = await import(await compileComponent(new URL('../src/components/layout/StatusBar.vue', import.meta.url)))

function element(tag, text = '') {
  return {
    tag, text, children: [], props: {},
    addEventListener() {},
    getRootNode: () => document,
    focus() {},
    querySelectorAll: () => [],
  }
}

function remove(node) {
  if (!node.parent) return
  node.parent.children.splice(node.parent.children.indexOf(node), 1)
  node.parent = null
}

const descendants = node => node.children.flatMap(child => [child, ...descendants(child)])
const textOf = node => [node.text, ...node.children.map(textOf)].join('').trim()

function mountDashboard(t) {
  const root = element('root')
  const body = element('body')
  class Document {
    addEventListener() {}
    removeEventListener() {}
  }
  globalThis.Document = Document
  globalThis.document = new Document()
  globalThis.window = { matchMedia: () => ({ matches: true }), setTimeout() {} }
  t.mock.timers.enable({ apis: ['Date'], now: new Date(2026, 10, 20, 12) })
  const totals = []
  const daily = []
  const deletes = []
  const timers = []
  t.mock.method(globalThis, 'setInterval', (callback, delay) => {
    const timer = { callback, delay }
    timers.push(timer)
    return timer
  })
  t.mock.method(globalThis, 'clearInterval', () => {})
  t.mock.method(globalThis, 'fetch', async (path, { method } = {}) => {
    const url = new URL(path, 'http://stats.test')
    const ok = data => ({ ok: true, json: async () => ({ data }) })
    if (path === '/api/service/status') return ok({ running: true })
    if (path === '/api/proxy-access-mode') return ok({ mode: 'local', host: '127.0.0.1' })
    assert.equal(url.pathname, '/api/stats')
    return new Promise(resolve => {
      const fail = error => resolve({ ok: false, status: 500, json: async () => ({ error }) })
      if (method === 'DELETE') {
        deletes.push({ succeed: () => resolve(ok({ total_requests: 0 })), fail })
      } else if (url.searchParams.get('type') === 'daily') {
        const start = url.searchParams.get('start')
        const end = url.searchParams.get('end')
        daily.push({ start, end, fail, succeed: (model_id, requests) => resolve(ok({ start, end, daily: [{
          model_id, requests, errors: 0, input_tokens: 10, output_tokens: 5,
        }] })) })
      } else {
        totals.push({ succeed: total_requests => resolve(ok({ total_requests })), fail })
      }
    })
  })
  const renderer = createRenderer({
    createElement: tag => element(tag),
    createComment: () => element('#comment'),
    createText: text => element('#text', text),
    insert(node, parent, anchor = null) {
      remove(node)
      parent.children.splice(anchor ? parent.children.indexOf(anchor) : parent.children.length, 0, node)
      node.parent = parent
    },
    remove,
    parentNode: node => node.parent,
    nextSibling: node => node.parent?.children[node.parent.children.indexOf(node) + 1] ?? null,
    patchProp(node, key, _old, value) { node.props[key] = value },
    setText(node, value) { node.text = value },
    setElementText(node, value) { node.text = value; node.children = [] },
    querySelector: selector => selector === 'body' ? body : null,
  })
  let usage
  const app = renderer.createApp({
    setup() {
      usage = useDailyStats()
      return () => h('main', [h(Dashboard), h(StatusBar)])
    },
  })
  app.mount(root)
  t.after(async () => {
    app.unmount()
    for (const query of [...totals, ...daily, ...deletes]) query.fail('test ended')
    await setImmediate()
    delete globalThis.Document
    delete globalThis.document
    delete globalThis.window
  })
  const buttons = node => descendants(node).filter(child => child.tag === 'button')
  return {
    totals, daily, deletes, usage,
    poll: delay => timers.findLast(timer => timer.delay === delay).callback(),
    text: () => textOf(root),
    modalText: () => textOf(body),
    totalCard: () => textOf(descendants(root).find(node => node.props.class?.startsWith('stats-card '))),
    async select(label) {
      buttons(root).find(node => node.props['aria-haspopup'] === 'menu' && !node.props['aria-label']).props.onClick()
      await nextTick()
      buttons(root).find(node => node.props.role === 'menuitem' && textOf(node) === label).props.onClick()
      await nextTick()
    },
    async openClear() {
      buttons(root).find(node => textOf(node) === '清空统计').props.onClick()
      await nextTick()
    },
    confirmClear: () => buttons(body).find(node => textOf(node) === '确认清空').props.onClick(),
  }
}

async function prime(dashboard, preset) {
  dashboard.totals[0].succeed(17)
  dashboard.daily[0].succeed('baseline-model', 13)
  await setImmediate()
  if (preset === '全部') {
    await dashboard.select(preset)
    dashboard.daily[1].succeed('baseline-model', 13)
    await setImmediate()
  }
}

for (const [preset, oldFirst] of [['今天', true], ['全部', false]]) {
  test(`clear succeeds for ${preset} when the old polls return ${oldFirst ? 'before' : 'after'} new polls`, async (t) => {
    const dashboard = mountDashboard(t)
    await prime(dashboard, preset)
    assert.match(dashboard.totalCard(), new RegExp(`总请求数${preset === '全部' ? 17 : 13}错误 0 · ${preset}`))
    assert.match(dashboard.text(), /总请求: 17/)
    assert.match(dashboard.text(), /baseline-model/)

    const baselineUsage = dashboard.usage.load('2026-11-01', '2026-11-02')
    dashboard.daily.at(-1).succeed('baseline-usage', 12)
    await baselineUsage
    await dashboard.openClear()
    const clearing = dashboard.confirmClear()
    dashboard.poll(3000)
    dashboard.poll(5000)
    const oldTotal = dashboard.totals.at(-1)
    const oldDaily = dashboard.daily.at(-1)
    const oldUsage = dashboard.usage.load('2026-11-01', '2026-11-02')
    const oldUsageQuery = dashboard.daily.at(-1)
    dashboard.deletes[0].succeed()
    await setImmediate()

    assert.match(dashboard.totalCard(), new RegExp(`总请求数0错误 0 · ${preset}`))
    assert.match(dashboard.text(), /总请求: 0/)
    assert.doesNotMatch(dashboard.text(), /baseline-model/)
    assert.deepEqual(dashboard.usage.rows.value, [])
    const newTotal = dashboard.totals.at(-1)
    const newDaily = dashboard.daily.at(-1)
    assert.notEqual(newTotal, oldTotal, 'a new total query starts while the old query is still in flight')
    assert.notEqual(newDaily, oldUsageQuery, 'a new daily query starts while the old query is still in flight')
    assert.deepEqual([newDaily.start, newDaily.end], [oldDaily.start, oldDaily.end])
    const newUsage = dashboard.usage.load('2026-11-01', '2026-11-02')
    const newUsageQuery = dashboard.daily.at(-1)

    let newPreset = preset
    if (oldFirst) {
      oldTotal.succeed(97)
      oldDaily.succeed('stale-model', 93)
      oldUsageQuery.succeed('stale-usage', 92)
      await oldUsage
      await setImmediate()
      assert.match(dashboard.text(), /总请求: 0/)
      assert.doesNotMatch(dashboard.text(), /stale-model/)
      assert.match(dashboard.totalCard(), /总请求数0/)
      assert.deepEqual(dashboard.usage.rows.value, [])
      assert.equal(dashboard.usage.loading.value, true)
      const totalCount = dashboard.totals.length
      const dailyCount = dashboard.daily.length
      dashboard.poll(3000)
      dashboard.poll(5000)
      assert.equal(dashboard.totals.length, totalCount)
      assert.equal(dashboard.daily.length, dailyCount)
      newPreset = '最近 7 天'
      await dashboard.select(newPreset)
      newDaily.succeed('previous-date-model', 26)
      await setImmediate()
      assert.doesNotMatch(dashboard.text(), /previous-date-model/)
      assert.deepEqual([dashboard.daily.at(-1).start, dashboard.daily.at(-1).end], ['2026-11-14', '2026-11-20'])
    }

    newTotal.succeed(23)
    if (oldFirst) dashboard.daily.at(-1).succeed('new-model', 21)
    else newDaily.succeed('new-model', 21)
    newUsageQuery.succeed('new-usage', 22)
    await Promise.all([newUsage, clearing])
    if (!oldFirst) {
      oldTotal.succeed(97)
      oldDaily.succeed('stale-model', 93)
      oldUsageQuery.fail('旧明细查询失败')
      await oldUsage
    }
    await setImmediate()
    assert.match(dashboard.totalCard(), new RegExp(`总请求数${newPreset === '全部' ? 23 : 21}错误 0 · ${newPreset}`))
    assert.match(dashboard.text(), /总请求: 23/)
    assert.match(dashboard.text(), /new-model/)
    assert.doesNotMatch(dashboard.text(), /stale-model|previous-date-model/)
    assert.equal(dashboard.usage.rows.value[0].model_id, 'new-usage')
    assert.equal(dashboard.usage.error.value, null)
  })
}

test('a failed clear retains totals and daily data and accepts polls already in flight', async (t) => {
  const dashboard = mountDashboard(t)
  await prime(dashboard, '今天')
  await dashboard.openClear()
  const clearing = dashboard.confirmClear()
  dashboard.poll(3000)
  dashboard.poll(5000)
  const [oldTotal, oldDaily] = [dashboard.totals.at(-1), dashboard.daily.at(-1)]
  dashboard.deletes[0].fail('保存失败')
  await clearing
  await setImmediate()
  assert.match(dashboard.modalText(), /保存失败/)
  assert.match(dashboard.totalCard(), /总请求数13/)
  assert.match(dashboard.text(), /总请求: 17/)
  assert.match(dashboard.text(), /baseline-model/)
  assert.equal(dashboard.totals.length, 2)
  assert.equal(dashboard.daily.length, 2)
  oldTotal.succeed(28)
  oldDaily.succeed('valid-model', 24)
  await setImmediate()
  assert.match(dashboard.totalCard(), /总请求数24/)
  assert.match(dashboard.text(), /总请求: 28/)
  assert.match(dashboard.text(), /valid-model/)
})
