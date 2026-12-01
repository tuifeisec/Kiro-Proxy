import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import test from 'node:test'
import { setImmediate } from 'node:timers/promises'
import { createRenderer, nextTick } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'

async function compileComponent(path, components = {}) {
  const url = new URL(path, import.meta.url)
  const { descriptor, errors } = parse(await readFile(url, 'utf8'), { filename: path })
  assert.deepEqual(errors, [])
  const { content } = compileScript(descriptor, {
    id: path, inlineTemplate: true, templateOptions: { compilerOptions: { hoistStatic: false } },
  })
  const script = content.replace(/ from ['"]([^'"]+)['"]/g, (_match, specifier) => {
    const resolved = specifier.endsWith('.vue')
      ? components[specifier] ?? 'data:text/javascript,export default { render() { return null } }'
      : specifier.startsWith('.') ? new URL(specifier, url).href : import.meta.resolve(specifier)
    return ` from ${JSON.stringify(resolved)}`
  })
  return `data:text/javascript,${encodeURIComponent(script)}`
}

const { default: Dashboard } = await import(await compileComponent('../src/views/Dashboard.vue', {
  '../components/dashboard/UsageBreakdown.vue': await compileComponent('../src/components/dashboard/UsageBreakdown.vue'),
}))

function element(tag, text = '') {
  const listeners = {}
  return {
    tag, tagName: tag.toUpperCase(), text, children: [], props: {}, listeners,
    addEventListener(name, callback) { listeners[name] = callback },
    getRootNode: () => document,
    focus() {},
    querySelectorAll(selector) { return descendants(this).filter(node => node.tag === selector) },
  }
}

function descendants(node) {
  return node.children.flatMap(child => [child, ...descendants(child)])
}

function textOf(node) {
  return [node.text, ...node.children.map(textOf)].join('').trim()
}

function remove(node) {
  if (!node.parent) return
  node.parent.children.splice(node.parent.children.indexOf(node), 1)
  node.parent = null
}

function mountDashboard(t, proxyAccess = {}) {
  const root = element('root')
  const body = element('body')
  class Document {
    addEventListener() {}
    removeEventListener() {}
  }
  const timers = new Map()
  const queries = []
  let servicePoll
  let service = {}
  globalThis.Document = Document
  globalThis.document = new Document()
  globalThis.window = { matchMedia: () => ({ matches: true }) }
  t.mock.timers.enable({ apis: ['Date'], now: new Date(2026, 10, 20, 12) })
  t.mock.method(globalThis, 'setInterval', (callback, delay) => {
    if (delay === 5000 && !servicePoll) servicePoll = callback
    timers.set(delay, callback)
    return delay
  })
  t.mock.method(globalThis, 'clearInterval', (id) => timers.delete(id))
  t.mock.method(globalThis, 'fetch', async (path) => {
    const url = new URL(path, 'http://dashboard.test')
    if (url.searchParams.get('type') === 'daily') {
      const start = url.searchParams.get('start')
      const end = url.searchParams.get('end')
      return new Promise((resolve, reject) => {
        queries.push({ start, end, reject, resolve: (model) => resolve({
          ok: true,
          json: async () => ({ start, end, daily: [{ model_id: model, requests: 1, errors: 0, input_tokens: 10, output_tokens: 5 }] }),
        }) })
      })
    }
    if (path === '/api/service/status') return { ok: true, json: async () => service }
    assert.ok(['/api/stats', '/api/proxy-access-mode'].includes(path), path)
    return { ok: true, json: async () => path === '/api/proxy-access-mode' ? proxyAccess : {} }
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
    patchProp(node, key, _old, value) {
      node.props[key] = value
      node[key] = value
    },
    setText(node, value) { node.text = value },
    setElementText(node, value) { node.text = value; node.children = [] },
    querySelector: selector => selector === 'body' ? body : null,
  })
  const app = renderer.createApp(Dashboard)
  app.mount(root)
  t.after(() => {
    app.unmount()
    delete globalThis.Document
    delete globalThis.document
    delete globalThis.window
  })

  const find = predicate => descendants(root).find(predicate)
  const rangeButton = () => find(node => node.props['aria-haspopup'] === 'menu')
  const dateInputs = () => descendants(root).filter(node => node.tag === 'input' && node.type === 'date')
  return {
    queries,
    dates: () => dateInputs().map(input => input.value),
    label: () => textOf(rangeButton()),
    text: () => textOf(root),
    ranges: () => queries.map(({ start, end }) => [start, end]),
    async select(label) {
      rangeButton().props.onClick()
      await nextTick()
      find(node => node.props.role === 'menuitem' && textOf(node) === label).props.onClick()
      await nextTick()
    },
    async enterDates(start, end) {
      dateInputs().forEach((input, index) => {
        input.value = [start, end][index]
        input.listeners.input({ target: input })
      })
      await nextTick()
    },
    refreshUsage: () => descendants(root).filter(node => node.tag === 'button' && textOf(node) === '刷新').at(-1).props.onClick(),
    poll: () => timers.get(5000)(),
    rebind(access_mode, host) {
      service = { access_mode, host }
      servicePoll()
    },
  }
}

const today = ['2026-11-20', '2026-11-20']
const week = ['2026-11-14', '2026-11-20']

test('a late today result does not replace the selected week or queue another today query', async (t) => {
  const dashboard = mountDashboard(t)
  assert.deepEqual(dashboard.ranges(), [today])
  await dashboard.select('最近 7 天')
  assert.deepEqual(dashboard.dates(), week)
  dashboard.queries[0].resolve('stale-today')
  await setImmediate()

  assert.deepEqual({ label: dashboard.label(), dates: dashboard.dates(), queries: dashboard.ranges() }, {
    label: '最近 7 天', dates: week, queries: [today, week],
  })
  assert.doesNotMatch(dashboard.text(), /stale-today/)
  dashboard.queries[1].resolve('current-week')
  await setImmediate()
  assert.match(dashboard.text(), /current-week/)
  assert.deepEqual(dashboard.ranges(), [today, week])
})

test('switching through multiple presets keeps only the last choice queued', async (t) => {
  const dashboard = mountDashboard(t)
  await dashboard.select('最近 7 天')
  await dashboard.select('今天')
  dashboard.queries[0].reject(new Error('过期请求失败'))
  await setImmediate()

  assert.equal(dashboard.label(), '今天')
  assert.deepEqual(dashboard.dates(), today)
  assert.doesNotMatch(dashboard.text(), /过期请求失败/)
  assert.deepEqual(dashboard.ranges(), [today, today])
  dashboard.queries[1].resolve('latest-today')
  await setImmediate()
  assert.match(dashboard.text(), /latest-today/)
})

test('the proxy mode badge keeps the current mode while a restart is pending', async (t) => {
  for (const [mode, active_mode, host, active, pending] of [
    ['lan', 'local', '127.0.0.1', '本地代理', '局域网代理'],
    ['local', 'lan', '192.168.1.20', '局域网代理', '本地代理'],
  ]) {
    await t.test(`${active_mode} to ${mode}`, async (t) => {
      const dashboard = mountDashboard(t, { mode, active_mode, host, restart_required: true })
      await setImmediate()
      assert.ok(dashboard.text().includes(`${active} · ${host}`), dashboard.text())
      assert.ok(dashboard.text().includes(`重启后切换为${pending}`), dashboard.text())

      const newHost = mode === 'lan' ? '192.168.1.20' : '127.0.0.1'
      dashboard.rebind(mode, newHost)
      await setImmediate()
      assert.ok(dashboard.text().includes(`${pending} · ${newHost}`), dashboard.text())
      assert.doesNotMatch(dashboard.text(), /重启后切换为/)
    })
  }
})

test('a successful custom query keeps its dates through a polling error and recovery', async (t) => {
  const dashboard = mountDashboard(t)
  dashboard.queries[0].resolve('current-today')
  await setImmediate()
  assert.equal(dashboard.label(), '今天')
  assert.match(dashboard.text(), /current-today/)

  const custom = ['2026-11-01', '2026-11-03']
  await dashboard.enterDates(...custom)
  dashboard.refreshUsage()
  dashboard.queries[1].resolve('current-custom')
  await setImmediate()
  assert.equal(dashboard.label(), '自定义')

  dashboard.poll()
  dashboard.queries[2].reject(new Error('轮询失败'))
  await setImmediate()
  assert.match(dashboard.text(), /轮询失败/)
  assert.match(dashboard.text(), /current-custom/)

  dashboard.poll()
  dashboard.queries[3].resolve('recovered-custom')
  await setImmediate()
  assert.doesNotMatch(dashboard.text(), /轮询失败/)
  assert.match(dashboard.text(), /recovered-custom/)
  assert.equal(dashboard.label(), '自定义')
  assert.deepEqual(dashboard.dates(), custom)
  assert.deepEqual(dashboard.ranges(), [today, custom, custom, custom])

  await dashboard.select('今天')
  assert.equal(dashboard.label(), '今天')
  assert.deepEqual(dashboard.dates(), today)
  assert.deepEqual(dashboard.ranges(), [today, custom, custom, custom, today])
  dashboard.queries[4].resolve('back-to-today')
  await setImmediate()
  assert.match(dashboard.text(), /back-to-today/)
})
