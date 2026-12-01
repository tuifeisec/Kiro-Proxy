import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import test from 'node:test'
import { createRenderer, h, nextTick, ref } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'

const formURL = new URL('../src/components/models/ModelForm.vue', import.meta.url)
const { descriptor, errors } = parse(await readFile(formURL, 'utf8'))
assert.deepEqual(errors, [])
const { content } = compileScript(descriptor, { id: 'model-form-upstream-models' })
// Run the form setup with real Vue props and watchers, without its visual components.
const script = content.replace(/ from ['"]([^'"]+)['"]/g, (_match, specifier) => {
  if (specifier.endsWith('.vue')) return ' from "data:text/javascript,export default {}"'
  const resolved = specifier.startsWith('.') ? new URL(specifier, formURL).href : import.meta.resolve(specifier)
  return ` from ${JSON.stringify(resolved)}`
})
const { default: ModelForm } = await import(`data:text/javascript,${encodeURIComponent(script)}`)

const connection = {
  provider: 'openai',
  base_url: 'https://upstream.example.invalid/v1',
  api_key: 'sk-a****1234',
  proxy_url: 'http://proxy.example.invalid:8080',
}
const modelA = { ...connection, id: 'a', name: 'Model A', model_id: 'previous-a' }
const modelB = { ...connection, id: 'b', name: 'Model B', model_id: 'previous-b' }

function mountForm(t) {
  const requests = []
  const saves = []
  globalThis.document = { addEventListener() {}, removeEventListener() {} }
  t.mock.method(globalThis, 'fetch', (path, options) => {
    assert.equal(path, '/api/upstream-models')
    assert.equal(options.method, 'POST')
    return new Promise((resolve) => {
      requests.push({
        payload: JSON.parse(options.body),
        respond: (body, status = 200) => resolve(Response.json(body, { status })),
      })
    })
  })

  const visible = ref(false)
  const model = ref(null)
  let form
  const FormHarness = {
    ...ModelForm,
    setup(props, context) {
      form = ModelForm.setup(props, context)
      return () => null
    },
  }
  const root = {}
  const renderer = createRenderer({
    insert() {},
    remove() {},
    createComment: () => ({}),
    parentNode: () => root,
    nextSibling: () => null,
  })
  const app = renderer.createApp({
    setup() {
      return () => h(FormHarness, {
        visible: visible.value,
        model: model.value,
        onSave: (payload) => saves.push(payload),
        onCancel: () => { visible.value = false },
      })
    },
  })
  app.mount(root)
  t.after(() => {
    app.unmount()
    delete globalThis.document
  })

  return {
    form, requests, saves,
    async open(currentModel) {
      model.value = currentModel
      visible.value = true
      await nextTick()
    },
  }
}

test('a late list cannot open the picker for a different model with the same masked settings', async (t) => {
  const { form, requests, open } = mountForm(t)
  await open(modelA)
  const syncA = form.handleSyncUpstreamModels()
  await open(modelB)

  requests[0].respond({ models: ['upstream-a'] })
  await syncA

  assert.equal(form.upstreamModelsDialogVisible.value, false)
  assert.deepEqual(form.filteredUpstreamModels.value, [])
  assert.equal(form.form.value.model_id, 'previous-b')
})

test('model B can sync during model A’s request and choose from B’s results', async (t) => {
  const { form, requests, saves, open } = mountForm(t)
  await open(modelA)
  const syncA = form.handleSyncUpstreamModels()
  await open(modelB)
  assert.equal(form.syncingUpstreamModels.value, false)
  const syncB = form.handleSyncUpstreamModels()
  assert.deepEqual(requests.map(({ payload }) => payload), [
    { ...connection, source_id: 'a' },
    { ...connection, source_id: 'b' },
  ])

  requests[0].respond({ models: ['upstream-a'] })
  await syncA
  assert.equal(form.syncingUpstreamModels.value, true)
  assert.equal(form.upstreamModelsDialogVisible.value, false)
  assert.deepEqual(form.filteredUpstreamModels.value, [])

  requests[1].respond({ models: ['upstream-b'] })
  await syncB
  assert.equal(form.syncingUpstreamModels.value, false)
  assert.equal(form.upstreamModelsDialogVisible.value, true)
  assert.deepEqual(form.filteredUpstreamModels.value, ['upstream-b'])
  form.selectUpstreamModel(form.filteredUpstreamModels.value[0])
  assert.equal(form.upstreamModelsDialogVisible.value, false)
  form.handleSave()
  assert.equal(saves[0].id, 'b')
  assert.equal(saves[0].model_id, 'upstream-b')
  assert.equal(saves[0].name, 'Model B')
})

test('a late error after reopening the same model leaves the new picker usable', async (t) => {
  const { form, requests, open } = mountForm(t)
  await open(modelA)
  const oldSync = form.handleSyncUpstreamModels()
  form.requestCancel()
  await nextTick()
  await open(modelA)
  const currentSync = form.handleSyncUpstreamModels()
  assert.equal(requests.length, 2)

  requests[1].respond({ models: ['current-model'] })
  await currentSync
  requests[0].respond({ error: 'previous request failed' }, 502)
  await oldSync

  assert.equal(form.upstreamModelsError.value, '')
  assert.equal(form.upstreamModelsDialogVisible.value, true)
  assert.deepEqual(form.filteredUpstreamModels.value, ['current-model'])
  assert.equal(form.syncingUpstreamModels.value, false)
})

test('a late error from model A cannot replace model B’s error', async (t) => {
  const { form, requests, open } = mountForm(t)
  await open(modelA)
  const syncA = form.handleSyncUpstreamModels()
  await open(modelB)
  const syncB = form.handleSyncUpstreamModels()
  assert.equal(requests.length, 2)

  requests[1].respond({ error: 'model B request failed' }, 502)
  await syncB
  requests[0].respond({ error: 'model A request failed' }, 502)
  await syncA

  assert.equal(form.upstreamModelsError.value, 'model B request failed')
  assert.equal(form.syncingUpstreamModels.value, false)
})
