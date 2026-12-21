const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const appSource = fs.readFileSync(path.join(__dirname, '../web/static/app.js'), 'utf8');
const lightboxSource = fs.readFileSync(path.join(__dirname, '../web/static/lightbox.js'), 'utf8');

function loadFunction(context, source, name) {
  const match = source.match(new RegExp('^(?:async )?function ' + name + '\\([^]*?^}', 'm'));
  assert.ok(match, `missing function: ${name}`);
  vm.runInContext(match[0], context);
}

test('number keys switch tabs only outside the lightbox and without modifiers', () => {
  const calls = [];
  let lightboxOpen = false;
  const context = vm.createContext({
    state: { blockingInteraction: false },
    viewShortcutMap: () => ['timeline', 'favorites', 'random-album', 'albums', 'memories', 'trash', 'settings'],
    shouldIgnoreGlobalShortcut: () => false,
    $: selector => selector === '#lightbox' ? { classList: { contains: () => lightboxOpen } } : null,
    document: { querySelector: () => null },
    _ctxMenu: null,
    closeDrawer: () => calls.push('close-drawer'),
    switchView: view => calls.push(view),
  });
  loadFunction(context, appSource, 'handleViewNumberShortcut');

  const press = (key, extra = {}) => {
    const event = { key, code: `Digit${key}`, isComposing: false, altKey: false, ctrlKey: false, metaKey: false, shiftKey: false,
      preventDefault() { this.prevented = true; }, stopImmediatePropagation() {}, ...extra };
    return [context.handleViewNumberShortcut(event), event];
  };
  const [handled, event] = press('7');
  assert.equal(handled, true);
  assert.equal(event.prevented, true);
  assert.deepEqual(calls, ['close-drawer', 'settings']);
  assert.equal(press('2', { altKey: true })[0], false);
  lightboxOpen = true;
  assert.equal(press('3')[0], false);
});

test('library Return works with focus behind the dialog and yields to newer dialogs', () => {
  let switches = 0;
  const editor = { contains: () => false, _libraryEditorReturn: () => { switches++; } };
  const overlays = [editor];
  const context = vm.createContext({ $$: () => overlays, state: {}, _ctxMenu: null });
  loadFunction(context, appSource, 'handleLibraryEditorReturn');
  const press = (extra = {}) => context.handleLibraryEditorReturn({
    key: 'Enter', target: { tagName: 'BODY' }, preventDefault() {}, stopImmediatePropagation() {}, ...extra,
  });
  assert.equal(press(), true);
  assert.equal(press({ repeat: true }), true);
  overlays.push({});
  assert.equal(press(), false);
  assert.equal(switches, 1);
});

test('media history replays favorite levels and only media that reached Trash', async () => {
  const calls = [];
  const context = vm.createContext({
    state: { view: 'timeline', lightboxPhotos: [], serverSettings: {} },
    activeLibraryIdentity: () => 'library-A', currentUsername: () => 'viewer',
    api: {
      post: async url => { calls.push(url); if (url.includes('/12/')) throw Error('not in Trash'); },
      del: async url => calls.push(url),
    },
    setPhotoFavorite: async (...args) => calls.push(args),
    $: () => null, console: { error() {} }, copyText: key => key, showToast() {},
    updateFavoriteButtonsInDOM() {}, refreshFavoritesAfterChange() {}, invalidateRestoredMediaViewState() {},
    invalidateTrashViewState() {}, isPhotoWallView: () => false, removeDeletedPhotosFromUI() {},
  });
  vm.runInContext('let undoMediaEdit = null, redoMediaEdit = null, mediaEditPending = false;', context);
  for (const name of ['mediaEditScope', 'recordMediaEdit', 'replayMediaEdit']) loadFunction(context, appSource, name);
  await vm.runInContext(`(async () => {
    recordMediaEdit(mediaEditScope(), 'favorite', [{ id: 3, superFavorite: true }, { id: 5, superFavorite: false }]);
    await replayMediaEdit(undoMediaEdit, false);
    await replayMediaEdit(redoMediaEdit, true);
    recordMediaEdit(mediaEditScope(), 'trash', [{ id: 10 }, { id: 12 }]);
    await replayMediaEdit(undoMediaEdit, false);
    await replayMediaEdit(redoMediaEdit, true);
  })()`, context);
  assert.deepEqual(calls, [
    [3, true, true], [5, true, false], [3, false, false], [5, false, false],
    '/api/media/10/restore', '/api/media/12/restore', '/api/media/10',
  ]);
});

test('H is a direct lightbox UI toggle shortcut', () => {
  let toggles = 0;
  const context = vm.createContext({
    shouldIgnoreGlobalShortcut: () => false,
    window: { EchoGalleryLightbox: { isUIToggleShortcut: event => event.key.toLowerCase() === 'h' } },
    state: { lightboxPhotos: [], lightboxIndex: 0 }, _ctxMenu: null,
    isBookMedia: () => false, document: { querySelector: () => null },
    toggleLightboxUiFromShortcut: () => { toggles++; },
  });
  loadFunction(context, appSource, 'handleLightboxKeydown');
  const event = { key: 'h', repeat: false, preventDefault() {}, stopImmediatePropagation() {} };
  assert.equal(context.handleLightboxKeydown(event), true);
  assert.equal(toggles, 1);
});

test('format metadata prefers a filename extension and falls back to MIME', () => {
  const context = vm.createContext({});
  const match = lightboxSource.match(/function mediaFormatLabel\([^]*?^  }/m);
  assert.ok(match, 'missing function: mediaFormatLabel');
  vm.runInContext(match[0].replace(/^  /gm, ''), context);
  assert.equal(context.mediaFormatLabel('clip.mp4', 'video/quicktime'), 'MP4');
  assert.equal(context.mediaFormatLabel('clip', 'video/quicktime'), 'MOV');
  assert.equal(context.mediaFormatLabel('photo', 'image/jpeg'), 'JPEG');
  assert.equal(context.mediaFormatLabel('unknown', 'application/octet-stream'), '');
});
