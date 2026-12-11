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

  function cancelActiveRenderTasks() {
    for (const task of activeRenderTasks) {
      try { task.cancel(); } catch (_) {}
    }
    activeRenderTasks.clear();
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
    return window.matchMedia('(orientation: landscape)').matches;
  }

  function ensureHost(host) {
    if (!host) return null;
    if (host.dataset.pdfReaderReady === '1') return host;
    host.dataset.pdfReaderReady = '1';
    host.innerHTML = '<div class="pdf-reader-spread" aria-live="off"></div><button class="pdf-reader-edge pdf-reader-edge-prev" type="button"></button><button class="pdf-reader-edge pdf-reader-edge-next" type="button"></button><span class="pdf-reader-page-count" aria-live="polite"></span>';
    host.querySelector('.pdf-reader-edge-prev').addEventListener('click', () => { void turn(-1); });
    host.querySelector('.pdf-reader-edge-next').addEventListener('click', () => { void turn(1); });
    return host;
  }

  async function load(host, url, options = {}) {
    cancelActiveRenderTasks();
    const token = ++renderToken;
    clearSpread(currentHost);
    currentHost = ensureHost(host);
    if (!currentHost) throw new Error('PDF reader host is unavailable');
    currentHost.classList.remove('hidden');
    currentHost.querySelector('.pdf-reader-edge-prev')?.setAttribute('aria-label', options.previousLabel || '');
    currentHost.querySelector('.pdf-reader-edge-next')?.setAttribute('aria-label', options.nextLabel || '');
    if (resizeObserver) resizeObserver.disconnect();
    if (documentURL !== url) {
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
    const count = currentHost.querySelector('.pdf-reader-page-count');
    if (count) count.textContent = `${pageRangeLabel(pageNumber, documentProxy.numPages)} / ${documentProxy.numPages}`;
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

  async function renderSpread(direction, animate) {
    const token = renderToken;
    const requestID = ++spreadRenderID;
    cancelActiveRenderTasks();
    const doc = documentProxy;
    const host = currentHost;
    if (!doc || !host) return;
    const spread = host.querySelector('.pdf-reader-spread');
    if (!spread) return;
    const wantsTwo = twoPageMode();
    const numbers = [pageNumber];
    if (wantsTwo && pageNumber < doc.numPages) numbers.push(pageNumber + 1);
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
    const scale = Math.max(0.1, Math.min(availableWidth / combinedWidth, availableHeight / maxHeight));
    const dpr = Math.min(1.5, Math.max(1, window.devicePixelRatio || 1));
    const next = document.createElement('div');
    next.className = 'pdf-reader-spread-frame';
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
    spread.replaceChildren(next);
    spread.style.transform = `scale(${zoomScale})`;
    const count = host.querySelector('.pdf-reader-page-count');
    if (count) count.textContent = `${pageRangeLabel(pageNumber, doc.numPages)} / ${doc.numPages}`;
  }

  function reportRenderError(error) {
    console.warn('PDF reader could not render the page', error);
  }

  async function turn(direction) {
    if (!documentProxy || !currentHost) return false;
    const increment = twoPageMode() ? 2 : 1;
    const next = Math.max(1, Math.min(documentProxy.numPages, pageNumber + (direction < 0 ? -increment : increment)));
    if (next === pageNumber) return false;
    pageNumber = next;
    cancelActiveRenderTasks();
    await renderSpread(direction, false).catch(reportRenderError);
    return true;
  }

  function hide() {
    cancelActiveRenderTasks();
    renderToken += 1;
    spreadRenderID += 1;
    if (resizeObserver) resizeObserver.disconnect();
    resizeObserver = null;
    clearSpread(currentHost);
    currentHost?.classList.add('hidden');
    currentHost = null;
    releaseDocument();
    documentURL = '';
    pageNumber = 1;
    zoomScale = 1;
  }

  function setZoom(scale) {
    zoomScale = Math.max(1, Math.min(5, Number(scale) || 1));
    const spread = currentHost?.querySelector('.pdf-reader-spread');
    if (spread) spread.style.transform = `scale(${zoomScale})`;
  }

  window.EchoGalleryPDFReader = { load, turn, hide, suspend, setZoom, getCurrentPage: () => pageNumber, isOpen: () => !!documentProxy };
})();
