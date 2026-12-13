(function () {
  const PDFJS_URL = '/static/pdfjs/pdf.min.mjs';
  const PDFJS_ROOT = '/static/pdfjs/';
  let pdfjsPromise = null;
  let loadingTask = null;
  let documentProxy = null;
  let documentURL = '';
  let pageNumber = 1;
  let renderToken = 0;
  let spreadRenderID = 0;
  let resizeObserver = null;
  let currentHost = null;
  let activeRenderTasks = new Set();
  let transitionTimer = 0;
  let zoomScale = 1;
  let displayMode = 'auto';
  let pageHintTimer = 0;
  let baseSpreadWidth = 0;
  let baseSpreadHeight = 0;
  let warmupTasks = new Set();
  let warmedPages = new Set();
  let swipeTurnID = 0;

  function cancelActiveRenderTasks() {
    for (const task of activeRenderTasks) {
      try { task.cancel(); } catch (_) {}
    }
    activeRenderTasks.clear();
  }

  function cancelWarmupTasks() {
    for (const task of warmupTasks) {
      try { task.cancel(); } catch (_) {}
    }
    warmupTasks.clear();
    warmedPages.clear();
  }

  // Render the neighboring PDF page(s) at thumbnail resolution so PDF.js has
  // parsed their page objects and resources before the reader turns to them.
  function scheduleAdjacentPageWarmup() {
    const doc = documentProxy;
    if (!doc) return;
    const step = twoPageMode() ? 2 : 1;
    const targets = [pageNumber - step, pageNumber + step];
    if (step === 2) targets.push(pageNumber - step + 1, pageNumber + step + 1);
    targets.filter(number => number >= 1 && number <= doc.numPages && !warmedPages.has(number))
      .forEach(number => {
        warmedPages.add(number);
        void doc.getPage(number).then(page => {
          if (doc !== documentProxy) return;
          const original = page.getViewport({ scale: 1 });
          const viewport = page.getViewport({ scale: Math.min(1, 180 / original.width, 180 / original.height) });
          const canvas = document.createElement('canvas');
          canvas.width = Math.max(1, Math.ceil(viewport.width));
          canvas.height = Math.max(1, Math.ceil(viewport.height));
          const context = canvas.getContext('2d', { alpha: false });
          if (!context) return;
          const task = page.render({ canvasContext: context, viewport, background: '#fff' });
          warmupTasks.add(task);
          return task.promise.catch(error => {
            if (error?.name !== 'RenderingCancelledException') throw error;
          }).finally(() => {
            warmupTasks.delete(task);
            canvas.width = 0;
            canvas.height = 0;
          });
        }).catch(() => {});
      });
  }

  function clearSpread(host = currentHost) {
    if (transitionTimer) window.clearTimeout(transitionTimer);
    transitionTimer = 0;
    const spread = host?.querySelector('.pdf-reader-spread');
    spread?.replaceChildren();
  }

  function suspend() {
    cancelActiveRenderTasks();
    spreadRenderID += 1;
    if (transitionTimer) window.clearTimeout(transitionTimer);
    transitionTimer = 0;
    const spread = currentHost?.querySelector('.pdf-reader-spread');
    const latest = spread?.lastElementChild;
    if (latest) {
      for (const frame of Array.from(spread.children)) if (frame !== latest) frame.remove();
      latest.classList.remove('pdf-reader-enter', 'is-visible', 'pdf-reader-leave', 'is-leaving');
    }
  }

  function getPDFJS() {
    if (!pdfjsPromise) {
      pdfjsPromise = import(PDFJS_URL).then(pdfjs => {
        pdfjs.GlobalWorkerOptions.workerSrc = `${PDFJS_ROOT}pdf.worker.min.mjs`;
        return pdfjs;
      });
    }
    return pdfjsPromise;
  }

  function releaseDocument() {
    const task = loadingTask;
    loadingTask = null;
    documentProxy = null;
    if (task) void task.destroy().catch(() => {});
  }

  function twoPageMode() {
    if (!window.matchMedia('(min-width: 700px)').matches) return false;
    return displayMode === 'auto' ? window.matchMedia('(orientation: landscape)').matches : displayMode === 'two';
  }

  function updatePageCount(reveal = false) {
    const count = currentHost?.querySelector('.pdf-reader-page-count');
    if (!count || !documentProxy) return;
    const end = twoPageMode() ? Math.min(documentProxy.numPages, pageNumber + 1) : pageNumber;
    count.textContent = `${pageNumber === end ? pageNumber : `${pageNumber}–${end}`} / ${documentProxy.numPages}`;
    if (reveal) {
      count.classList.add('is-visible');
      window.clearTimeout(pageHintTimer);
      pageHintTimer = window.setTimeout(() => count.classList.remove('is-visible'), 1000);
    }
  }

  function setDisplayMode(mode) {
    displayMode = mode === 'one' ? 'one' : 'two';
    if (currentHost) currentHost.scrollTop = 0;
    updatePageCount();
    void renderSpread(0, false).catch(reportRenderError);
    return displayMode;
  }

  function toggleDisplayMode() {
    if (!window.matchMedia('(min-width: 700px)').matches) return displayMode;
    return setDisplayMode(twoPageMode() ? 'one' : 'two');
  }

  function applyZoomLayout() {
    const host = currentHost;
    const spread = host?.querySelector('.pdf-reader-spread');
    const frame = spread?.lastElementChild;
    if (!host || !spread || !frame) return;
    const scale = Math.max(1, zoomScale);
    spread.style.width = `${Math.max(host.clientWidth, Math.ceil(baseSpreadWidth * scale))}px`;
    spread.style.height = `${Math.max(host.clientHeight, Math.ceil(baseSpreadHeight * scale))}px`;
    frame.style.position = 'absolute';
    frame.style.inset = 'auto';
    frame.style.top = '0';
    frame.style.left = '0';
    frame.style.width = `${baseSpreadWidth}px`;
    frame.style.height = `${baseSpreadHeight}px`;
    frame.style.minHeight = '0';
    frame.style.transform = `scale(${scale})`;
    frame.style.transformOrigin = 'top left';
  }

  function ensureHost(host) {
    if (!host) return null;
    if (host.dataset.pdfReaderReady === '1') return host;
    host.dataset.pdfReaderReady = '1';
    host.innerHTML = '<div class="pdf-reader-spread" aria-live="off"></div><span class="pdf-reader-page-count" aria-live="polite"></span>';
    return host;
  }

  async function load(host, url, options = {}) {
    swipeTurnID += 1;
    cancelActiveRenderTasks();
    const token = ++renderToken;
    clearSpread(currentHost);
    currentHost = ensureHost(host);
    if (!currentHost) throw new Error('PDF reader host is unavailable');
    currentHost.classList.remove('hidden');
    currentHost.scrollTop = 0;
    currentHost.scrollLeft = 0;
    displayMode = window.matchMedia('(min-width: 700px)').matches ? (options.defaultTwoPage === false ? 'one' : 'two') : 'one';
    if (resizeObserver) resizeObserver.disconnect();
    if (documentURL !== url) {
      cancelWarmupTasks();
      releaseDocument();
      documentURL = url;
      pageNumber = 1;
    }
    if (!documentProxy) {
      try {
        const pdfjs = await getPDFJS();
        if (token !== renderToken) return;
        loadingTask ??= pdfjs.getDocument({
          url,
          withCredentials: true,
          cMapUrl: `${PDFJS_ROOT}cmaps/`,
          cMapPacked: true,
          standardFontDataUrl: `${PDFJS_ROOT}standard_fonts/`,
          wasmUrl: `${PDFJS_ROOT}wasm/`,
          rangeChunkSize: 65536,
          disableAutoFetch: true,
        });
        const doc = await loadingTask.promise;
        if (token !== renderToken) return;
        documentProxy = doc;
      } catch (error) {
        if (token !== renderToken) return;
        releaseDocument();
        throw error;
      }
    }
    const doc = documentProxy;
    pageNumber = Math.min(Math.max(1, Number(options.pageNumber) || pageNumber), documentProxy.numPages);
    updatePageCount();
    let width = currentHost.clientWidth;
    let height = currentHost.clientHeight;
    resizeObserver = new ResizeObserver(() => {
      if (!currentHost || currentHost.clientWidth === width && currentHost.clientHeight === height) return;
      width = currentHost.clientWidth;
      height = currentHost.clientHeight;
      void renderSpread(0, false).catch(reportRenderError);
    });
    resizeObserver.observe(currentHost);
    await renderSpread(0, false);
    return token === renderToken ? doc.numPages : undefined;
  }

  function pageRangeLabel(start, total) {
    const end = twoPageMode() ? Math.min(total, start + 1) : start;
    return start === end ? String(start) : `${start}–${end}`;
  }

  async function renderSpread(direction, animate, requestedPage = pageNumber, detached = false) {
    const token = renderToken;
    const requestID = ++spreadRenderID;
    cancelActiveRenderTasks();
    const doc = documentProxy;
    const host = currentHost;
    if (!doc || !host) return;
    const spread = host.querySelector('.pdf-reader-spread');
    if (!spread) return;
    const wantsTwo = twoPageMode();
    const numbers = [requestedPage];
    if (wantsTwo && requestedPage < doc.numPages) numbers.push(requestedPage + 1);
    let pages;
    try {
      pages = await Promise.all(numbers.map(number => doc.getPage(number)));
    } catch (error) {
      if (token !== renderToken || requestID !== spreadRenderID) return;
      throw error;
    }
    if (token !== renderToken || requestID !== spreadRenderID) return;
    const availableWidth = Math.max(1, host.clientWidth);
    const availableHeight = Math.max(1, host.clientHeight);
    const baseViewports = pages.map(page => page.getViewport({ scale: 1 }));
    const combinedWidth = baseViewports.reduce((sum, page) => sum + page.width, 0);
    const maxHeight = Math.max(...baseViewports.map(page => page.height));
    const singleLongPage = !wantsTwo && baseViewports[0].height / baseViewports[0].width > availableHeight / availableWidth;
    const scale = Math.max(0.1, singleLongPage
      ? availableWidth / combinedWidth
      : Math.min(availableWidth / combinedWidth, availableHeight / maxHeight));
    const dpr = Math.min(1.5, Math.max(1, window.devicePixelRatio || 1));
    const next = document.createElement('div');
    next.className = 'pdf-reader-spread-frame';
    if (singleLongPage) next.classList.add('is-single-long-page');
    for (const page of pages) {
      const viewport = page.getViewport({ scale });
      const canvas = document.createElement('canvas');
      canvas.className = 'pdf-reader-page';
      canvas.width = Math.ceil(viewport.width * dpr);
      canvas.height = Math.ceil(viewport.height * dpr);
      canvas.style.width = `${viewport.width}px`;
      canvas.style.height = `${viewport.height}px`;
      const context = canvas.getContext('2d', { alpha: false });
      context.setTransform(dpr, 0, 0, dpr, 0, 0);
      const task = page.render({ canvasContext: context, viewport, background: '#fff' });
      activeRenderTasks.add(task);
      try {
        await task.promise;
      } catch (error) {
        if (token !== renderToken || requestID !== spreadRenderID || error?.name === 'RenderingCancelledException') return;
        throw error;
      } finally {
        activeRenderTasks.delete(task);
      }
      if (token !== renderToken || requestID !== spreadRenderID) return;
      next.appendChild(canvas);
    }
    if (detached) return next;
    spread.replaceChildren(next);
    baseSpreadWidth = Math.max(host.clientWidth, next.scrollWidth);
    baseSpreadHeight = Math.max(host.clientHeight, next.scrollHeight);
    applyZoomLayout();
    updatePageCount();
    scheduleAdjacentPageWarmup();
  }

  function reportRenderError(error) {
    console.warn('PDF reader could not render the page', error);
  }

  async function turn(direction, options = {}) {
    if (!documentProxy || !currentHost) return false;
    const increment = twoPageMode() ? 2 : 1;
    const next = Math.max(1, Math.min(documentProxy.numPages, pageNumber + (direction < 0 ? -increment : increment)));
    if (next === pageNumber) return false;
    pageNumber = next;
    cancelActiveRenderTasks();
    await renderSpread(direction, options.animate !== false).catch(reportRenderError);
    if (currentHost) {
      currentHost.scrollTop = 0;
      currentHost.scrollLeft = 0;
    }
    updatePageCount(true);
    return true;
  }

  async function swipeTurn(direction, width, duration) {
    if (!documentProxy || !currentHost) return false;
    const spread = currentHost.querySelector('.pdf-reader-spread');
    // A new swipe can interrupt the previous transition. Keep its destination
    // as the visible page and normalize it before starting the next turn.
    if (spread?.children.length > 1) {
      const visible = spread.lastElementChild;
      spread.replaceChildren(visible);
      visible.classList.remove('pdf-reader-transition-frame', 'pdf-reader-page-swipe-animating');
      visible.style.translate = '';
    }
    const increment = twoPageMode() ? 2 : 1;
    const next = Math.max(1, Math.min(documentProxy.numPages, pageNumber + (direction < 0 ? -increment : increment)));
    if (next === pageNumber) return false;
    const requestID = ++swipeTurnID;
    const token = renderToken;
    const oldFrame = spread?.lastElementChild;
    if (!spread || !oldFrame) return turn(direction, { animate: false });
    // Render the destination while the current page stays visible, then slide
    // both completed spreads together. This avoids exposing the black reader
    // background while PDF.js paints the new page.
    setSwipeOffset(0, true);
    const nextFrame = await renderSpread(direction, false, next, true);
    if (!nextFrame || requestID !== swipeTurnID || token !== renderToken) return true;
    pageNumber = next;
    const travel = Math.max(1, Number(width) || currentHost.clientWidth || 1);
    const sign = direction > 0 ? -1 : 1;
    nextFrame.classList.add('pdf-reader-transition-frame');
    nextFrame.style.translate = `${-sign * travel}px 0`;
    spread.appendChild(nextFrame);
    baseSpreadWidth = Math.max(currentHost.clientWidth, nextFrame.scrollWidth);
    baseSpreadHeight = Math.max(currentHost.clientHeight, nextFrame.scrollHeight);
    applyZoomLayout();
    void nextFrame.offsetWidth;
    const ms = Math.max(0, Number(duration) || 0);
    oldFrame.classList.add('pdf-reader-page-swipe-animating');
    nextFrame.classList.add('pdf-reader-page-swipe-animating');
    oldFrame.style.translate = `${sign * travel}px 0`;
    nextFrame.style.translate = '0px 0';
    await new Promise(resolve => window.setTimeout(resolve, ms));
    if (requestID !== swipeTurnID || token !== renderToken) return true;
    spread.replaceChildren(nextFrame);
    nextFrame.classList.remove('pdf-reader-transition-frame', 'pdf-reader-page-swipe-animating');
    nextFrame.style.translate = '';
    baseSpreadWidth = Math.max(currentHost.clientWidth, nextFrame.scrollWidth);
    baseSpreadHeight = Math.max(currentHost.clientHeight, nextFrame.scrollHeight);
    applyZoomLayout();
    currentHost.scrollTop = currentHost.scrollLeft = 0;
    updatePageCount(true);
    scheduleAdjacentPageWarmup();
    return true;
  }

  function hide() {
    swipeTurnID += 1;
    cancelActiveRenderTasks();
    cancelWarmupTasks();
    renderToken += 1;
    spreadRenderID += 1;
    if (resizeObserver) resizeObserver.disconnect();
    resizeObserver = null;
    clearSpread(currentHost);
    window.clearTimeout(pageHintTimer);
    currentHost?.querySelector('.pdf-reader-page-count')?.classList.remove('is-visible');
    currentHost?.classList.add('hidden');
    currentHost = null;
    releaseDocument();
    documentURL = '';
    pageNumber = 1;
    zoomScale = 1;
    baseSpreadWidth = 0;
    baseSpreadHeight = 0;
    window.clearTimeout(pageHintTimer);
    pageHintTimer = 0;
  }

  function setZoom(scale) {
    const previousScale = zoomScale;
    const host = currentHost;
    zoomScale = Math.max(1, Math.min(5, Number(scale) || 1));
    applyZoomLayout();
    if (host && previousScale > 0 && zoomScale !== previousScale) {
      const ratio = zoomScale / previousScale;
      host.scrollLeft = Math.max(0, (host.scrollLeft + host.clientWidth / 2) * ratio - host.clientWidth / 2);
      host.scrollTop = Math.max(0, (host.scrollTop + host.clientHeight / 2) * ratio - host.clientHeight / 2);
    }
  }

  function setSwipeOffset(offset, animate = false) {
    const frame = currentHost?.querySelector('.pdf-reader-spread')?.lastElementChild;
    if (!frame) return;
    frame.classList.toggle('pdf-reader-page-swipe-animating', !!animate);
    frame.style.translate = `${Math.round(Number(offset) || 0)}px 0`;
  }

  window.EchoGalleryPDFReader = { load, turn, swipeTurn, hide, suspend, setZoom, setSwipeOffset, toggleDisplayMode, getCurrentPage: () => pageNumber, isOpen: () => !!documentProxy, isAtTop: () => !currentHost || currentHost.scrollTop <= 1 };
})();
