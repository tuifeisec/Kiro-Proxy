import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import test from 'node:test'
import { setImmediate } from 'node:timers/promises'
import { createRenderer, h, nextTick } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'

async function loadSetup(path) {
  const url = new URL(path, import.meta.url)
  const { descriptor, errors } = parse(await readFile(url, 'utf8'), { filename: path })
  assert.deepEqual(errors, [])
  const { content } = compileScript(descriptor, { id: path })
  // Run the actual setup scripts without rendering the template or importing visual components.
  const script = content.replace(/ from ['"]([^'"]+)['"]/g, (_match, specifier) => {
    if (specifier.endsWith('.vue')) return ' from "data:text/javascript,export default {}"'
    const resolved = specifier.startsWith('.') ? new URL(specifier, url).href : import.meta.resolve(specifier)
    return ` from ${JSON.stringify(resolved)}`
  })
  const { default: component } = await import(`data:text/javascript,${encodeURIComponent(script)}`)
  return component
}

const ModelForm = await loadSetup('../src/components/models/ModelForm.vue')
const Models = await loadSetup('../src/views/Models.vue')
const modelA = { id: 'a', name: 'Model A', provider: 'codex', refresh_token: 'fixture-a' }
const modelB = { id: 'b', name: 'Model B', provider: 'codex', refresh_token: 'fixture-b' }
const authURL = 'https://oauth.example.invalid/authorize'
const oauthResult = { access_token: 'fixture-access', refresh_token: 'fixture-refresh', expires_at: 'fixture-expiry' }

async function mountModels(t) {
  const oauthRequests = []
  const saves = []
  const popups = []
  const events = { addEventListener() {}, removeEventListener() {} }
  globalThis.document = events
  globalThis.window = { ...events, open: (url) => popups.push(url), setTimeout() {} }
  t.mock.method(globalThis, 'fetch', async (path, options) => {
    if (path.startsWith('/api/codex-oauth/')) {
      let resolve
      const promise = new Promise((fulfill) => { resolve = fulfill })
      oauthRequests.push({ path, resolve })
      return { ok: true, json: () => promise }
    }
    if (options.method === 'PUT') {
      saves.push({ path, form: JSON.parse(options.body) })
      return { ok: true, json: async () => ({}) }
    }
    assert.ok(['/api/models', '/api/model-groups', '/api/model-groups/status'].includes(path), path)
    return { ok: true, json: async () => [] }
  })

  let form
  let models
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
    setup(props, context) {
      models = Models.setup(props, context)
      return () => h(FormHarness, {
        visible: models.showForm.value,
        model: models.editingModel.value,
        saving: models.saving.value,
        error: models.errorMessage.value,
        onSave: models.handleSave,
        onCancel: () => { models.showForm.value = false },
      })
    },
  })
  app.mount(root)
  t.after(() => {
    app.unmount()
    delete globalThis.window
    delete globalThis.document
  })
  await setImmediate()
  return { form, models, oauthRequests, saves, popups }
}

test('an exchange started for model A cannot enter model B’s save payload', async (t) => {
  const { form, models, oauthRequests, saves } = await mountModels(t)
  models.openEdit(modelA)
  await nextTick()
  form.oauthCallbackUrl.value = 'https://oauth.example.invalid/callback?code=fixture'
  const oldExchange = form.handleExchangeOAuth()
  assert.equal(oauthRequests[0].path, '/api/codex-oauth/exchange')

  form.requestCancel()
  await nextTick()
  models.openEdit(modelB)
  await nextTick()
  oauthRequests[0].resolve(oauthResult)
  await oldExchange
  form.handleSave()
  await setImmediate()

  assert.equal(saves[0].path, '/api/models/b')
  assert.equal(saves[0].form.refresh_token, 'fixture-b')
})

test('reopening the same model isolates stale errors and permits a fresh authorization and save', async (t) => {
  const { form, models, oauthRequests, saves, popups } = await mountModels(t)
  models.openEdit(modelA)
  await nextTick()
  const oldStart = form.handleStartOAuth()

  form.requestCancel()
  await nextTick()
  models.openEdit(modelA)
  await nextTick()
  const currentStart = form.handleStartOAuth()
  assert.equal(oauthRequests.length, 2)
  oauthRequests[0].resolve({ error: 'stale start error' })
  await oldStart
  assert.equal(form.oauthError.value, '')
  assert.equal(form.oauthLoading.value, true)

  oauthRequests[1].resolve({ auth_url: authURL })
  await currentStart
  assert.deepEqual(popups, [authURL])
  assert.equal(form.oauthAuthUrl.value, authURL)
  assert.equal(form.oauthLoading.value, false)

  form.oauthCallbackUrl.value = 'https://oauth.example.invalid/callback?code=fixture'
  const currentExchange = form.handleExchangeOAuth()
  oauthRequests[2].resolve(oauthResult)
  await currentExchange
  assert.equal(form.oauthCallbackUrl.value, '')
  form.handleSave()
  await setImmediate()
  assert.equal(saves[0].path, '/api/models/a')
  assert.deepEqual(JSON.parse(saves[0].form.refresh_token), oauthResult)
})

test('switching the visible form ignores the prior model’s link and retains the current error', async (t) => {
  const { form, models, oauthRequests, popups } = await mountModels(t)
  models.openEdit(modelA)
  await nextTick()
  const oldStart = form.handleStartOAuth()

  models.openEdit(modelB)
  await nextTick()
  assert.equal(form.form.value.name, modelB.name)
  const currentStart = form.handleStartOAuth()
  oauthRequests[1].resolve({ error: 'current start error' })
  await currentStart
  oauthRequests[0].resolve({ auth_url: authURL })
  await oldStart

  assert.deepEqual(popups, [])
  assert.equal(form.oauthAuthUrl.value, '')
  assert.equal(form.oauthError.value, 'current start error')
  assert.equal(form.oauthLoading.value, false)
})
