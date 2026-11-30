const assert = require('node:assert/strict');
const fs = require('node:fs');
const test = require('node:test');
const vm = require('node:vm');
const source = fs.readFileSync(require('node:path').join(__dirname, '../web/static/app.js'), 'utf8');
test('startup discards all legacy memories without touching preferences or server history', () => {
  const saved = new Map([
    ['echogallery_memories_v1', '[{"id":1}]'],
    ['echogallery_memories_v1:alice:a', '[{"id":2}]'],
    ['echogallery_memories_v1:bob:b', '[{"id":3}]'],
    ['echogallery_memories_scoped_migrated_v1', '1'],
    ['echogallery_theme', 'dark'],
  ]);
  const startup = source.slice(source.indexOf('function clearLegacyMemoriesStorage()'), source.indexOf('let memoryWriteQueue ='));
  const context = vm.createContext({ localStorage: {
    get length() { return saved.size; },
    key: index => [...saved.keys()][index],
    removeItem: key => saved.delete(key),
  } });
  vm.runInContext(startup, context);
  vm.runInContext(startup, context);
  assert.deepEqual([...saved], [['echogallery_theme', 'dark']]);
  assert.doesNotThrow(() => vm.runInNewContext(startup, {
    get localStorage() { throw new Error('Storage unavailable'); },
  }));
});
function harness() {
  const requests = [], toasts = [], rendered = [], nodes = new Map();
  const context = vm.createContext({
    state: { serverSettings: { current_username: 'alice', active_library_id: 'a' },
      memoryPhotos: [], memoriesLoaded: false, view: 'memories' },
    activeLibraryIdentity: settings => settings.active_library_id,
    api: Object.fromEntries(['get', 'post', 'del'].map(method => [method, (url, data) =>
      new Promise((resolve, reject) => requests.push({ method, url, data, resolve, reject }))])),
    localStorage: { getItem() { throw new Error('Device history must not be read'); } },
    $: selector => { if (!nodes.has(selector)) nodes.set(selector, { addEventListener(type, fn) { this[type] = fn; } }); return nodes.get(selector); },
    copyText: key => key, showToast: message => toasts.push(message), appConfirm: async () => true,
    icons: {}, renderTopbarLeadingGroup: () => '', renderTopbarGlassButton: () => '',
    renderMediaKindFilterControl: () => '', bindMediaKindFilterControl() {},
  });
  vm.runInContext(source.slice(source.indexOf('let memoryWriteQueue ='), source.indexOf('\nfunction renderMemoryGroups()')), context);
  context.renderMemoryGroups = () => rendered.push(context.state.memoryPhotos.map(photo => photo.uuid));
  return { context, requests, toasts, rendered, nodes };
}
const turn = () => new Promise(resolve => setImmediate(resolve));
test('fresh memories read server only; viewing deduplicates and survives a new client', async () => {
  const h = harness();
  const load = h.context.renderMemories(); await turn();
  assert.equal(h.requests.length, 1);
  h.requests[0].resolve({ photos: [] }); await load;
  assert.equal(h.context.state.memoryPhotos.length, 0);
  h.context.rememberPhoto({ id: 1, uuid: 'viewed' });
  h.context.rememberPhoto({ id: 1, uuid: 'viewed' });
  await turn();
  assert.equal(h.requests.length, 2);
  assert.equal(h.requests[1].method, 'post');
  assert.equal(h.requests[1].data.uuid, 'viewed');
  h.requests[1].resolve({ ok: true }); await turn();
  const second = harness(); const reload = second.context.renderMemories(); await turn();
  second.requests[0].resolve({ photos: [{ id: 1, uuid: 'viewed' }] }); await reload;
  assert.equal(second.context.state.memoryPhotos[0].uuid, 'viewed');
});
test('viewing trash skips history writes and a restored item can be remembered', async () => {
  const h = harness();
  const photo = { id: 1, uuid: 'viewed' };
  h.context.state.memoriesLoaded = true;
  h.context.state.view = 'trash';
  h.context.rememberPhoto(photo);
  h.context.state.view = 'timeline';
  h.context.rememberPhoto({ ...photo, deleted_at: '2026-11-27T00:00:00Z' });
  await turn();
  assert.equal(h.requests.length, 0);
  assert.equal(h.context.state.memoryPhotos.length, 0);
  assert.deepEqual(h.toasts, []);
  h.context.rememberPhoto(photo);
  await turn();
  assert.equal(h.requests.length, 1);
  assert.equal(h.requests[0].data.uuid, photo.uuid);
  h.requests[0].resolve({ ok: true });
  await turn();
});
test('late reads and queued writes never leak into another library', async () => {
  const h = harness();
  const load = h.context.renderMemories(); await turn();
  h.context.state.serverSettings.active_library_id = 'b';
  h.requests[0].resolve({ photos: [{ id: 1, uuid: 'old' }] }); await load;
  assert.equal(h.context.state.memoryPhotos.length, 0);
  h.context.rememberPhoto({ id: 2, uuid: 'queued' });
  h.context.state.serverSettings.active_library_id = 'c'; await turn();
  assert.equal(h.requests.length, 1);
});
test('clear waits for recording, persists remotely and cannot be undone by an older read', async () => {
  const h = harness();
  const load = h.context.renderMemories(); await turn();
  h.context.rememberPhoto({ id: 1, uuid: 'viewed' }); await turn();
  const clear = h.nodes.get('#clear-memories-btn').click(); await turn();
  assert.equal(h.requests.length, 2);
  h.requests[1].resolve({ ok: true }); await turn();
  assert.equal(h.requests[2].method, 'del');
  h.requests[2].resolve({ ok: true }); await clear;
  h.requests[0].resolve({ photos: [{ id: 1, uuid: 'old' }] }); await turn();
  // The stale read must revalidate after the clear rather than restore old rows.
  assert.equal(h.context.state.memoryPhotos.length, 0);
  h.requests[3].resolve({ photos: [] }); await load;
  assert.equal(h.context.state.memoryPhotos.length, 0);
});
test('sync failures report localized feedback and allow another write', async () => {
  const h = harness();
  h.context.rememberPhoto({ id: 1, uuid: 'first' }); await turn();
  h.requests[0].reject(new Error('offline')); await turn();
  assert.deepEqual(h.toasts, ['app.interface.runtime.memoriesSyncFailed']);
  h.context.rememberPhoto({ id: 2, uuid: 'second' }); await turn();
  assert.equal(h.requests[1].data.uuid, 'second');
  h.requests[1].resolve({ ok: true }); await turn();
});
