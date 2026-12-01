import assert from 'node:assert/strict'
import { once } from 'node:events'
import { readFile } from 'node:fs/promises'
import { createServer } from 'node:http'
import test from 'node:test'
import { setImmediate } from 'node:timers/promises'
import { createRenderer, nextTick } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'

const componentURL = new URL('../src/components/dashboard/ServiceStatus.vue', import.meta.url)
const { descriptor, errors } = parse(await readFile(componentURL, 'utf8'))
assert.deepEqual(errors, [])
const { content } = compileScript(descriptor, {
  id: 'service-status', inlineTemplate: true, templateOptions: { compilerOptions: { hoistStatic: false } },
})
const script = content.replace(/ from ['"]([^'"]+)['"]/g, (_match, specifier) =>
  ` from ${JSON.stringify(specifier.startsWith('.') ? new URL(specifier, componentURL).href : import.meta.resolve(specifier))}`)
const { default: ServiceStatus } = await import(`data:text/javascript,${encodeURIComponent(script)}`)

function element(text = '') {
  return { text, children: [] }
}

function textOf(node) {
  return [node.text, ...node.children.map(textOf)].join(' ')
}

test('the service card reports proxy state across polling failures and recovery', async (t) => {
  let serviceBody = { proxy_running: true, running: false, ui_running: false, uptime_seconds: 65 }
  let serviceStatus = 200
  let statsStatus = 200
  const server = createServer((req, res) => {
    res.setHeader('Content-Type', 'application/json')
    const isService = req.url === '/api/service/status'
    const isStats = req.url === '/api/stats'
    res.statusCode = isService ? serviceStatus : isStats ? statsStatus : 404
    res.end(JSON.stringify(res.statusCode === 200
      ? (isService ? serviceBody : { uptime_seconds: 4321 })
      : { error: 'endpoint unavailable' }))
  })
  server.listen(0, '127.0.0.1')
  await once(server, 'listening')
  t.after(() => new Promise(resolve => server.close(resolve)))
  const endpoint = `http://127.0.0.1:${server.address().port}`
  const fetchHTTP = globalThis.fetch
  const pending = []
  t.mock.method(globalThis, 'fetch', (path, init) => {
    const request = fetchHTTP(new URL(path, endpoint), init).then(async response =>
      new Response(await response.text(), response))
    pending.push(request)
    return request
  })

  globalThis.document = new EventTarget()
  const root = element()
  const renderer = createRenderer({
    createElement: () => element(),
    createComment: () => element(),
    createText: element,
    insert(node, parent, anchor = null) {
      parent.children.splice(anchor ? parent.children.indexOf(anchor) : parent.children.length, 0, node)
      node.parent = parent
    },
    remove(node) { node.parent.children.splice(node.parent.children.indexOf(node), 1) },
    parentNode: node => node.parent,
    nextSibling: node => node.parent?.children[node.parent.children.indexOf(node) + 1] ?? null,
    patchProp() {},
    setText: (node, text) => { node.text = text },
    setElementText: (node, text) => { node.text = text },
  })
  const app = renderer.createApp(ServiceStatus)
  app.mount(root)
  t.after(() => {
    app.unmount()
    delete globalThis.document
  })

  async function settle() {
    while (pending.length) {
      await Promise.allSettled(pending.splice(0))
      await setImmediate()
    }
    await nextTick()
  }

  async function poll() {
    document.dispatchEvent(new Event('visibilitychange'))
    await settle()
  }

  await t.test('initially checks, then reports an online proxy independently of the UI', async () => {
    assert.match(textOf(root), /检测中/)
    await settle()
    assert.match(textOf(root), /运行中/)
    assert.match(textOf(root), /1m 5s/)
  })

  await t.test('reports a stopped proxy while the UI is online', async () => {
    serviceBody = { proxy_running: false, running: false, ui_running: true }
    await poll()
    assert.match(textOf(root), /已停止/)
  })

  await t.test('readable statistics cannot supply the proxy state or uptime', async () => {
    serviceStatus = 503
    assert.equal((await fetchHTTP(`${endpoint}/api/stats`).then(response => response.json())).uptime_seconds, 4321)
    await poll()
    assert.match(textOf(root), /状态未知/)
    assert.match(textOf(root), /运行时长\s+—/)
  })

  await t.test('stays unknown when both endpoints fail and recovers on the next successful poll', async () => {
    statsStatus = 503
    await poll()
    const unavailable = textOf(root)
    serviceStatus = 200
    serviceBody = { proxy_running: true, running: true, ui_running: true, uptime_seconds: 9 }
    await poll()
    assert.match(unavailable, /状态未知/)
    assert.match(textOf(root), /运行中/)
    assert.match(textOf(root), /9s/)
  })

  await t.test('reports an unknown state when the response lacks the proxy flag', async () => {
    serviceBody = { running: true, ui_running: true }
    await poll()
    assert.match(textOf(root), /状态未知/)
  })
})
