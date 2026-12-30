(function () {
  'use strict';

  const PROTOCOL_VERSION = 1;
  const TOKEN_KEY = 'nemo_remote_token';
  const SILENCE_TIMEOUT_MS = 45000;
  const PASTE_FILE_LINES = 512;
  const PASTE_FILE_BYTES = 64 * 1024;
  const MAX_ATTACHMENT_BYTES = 16 * 1024 * 1024;
  const utf8Encoder = new TextEncoder();

  const statusEl = document.getElementById('status');
  const authBox = document.getElementById('auth-box');
  const authForm = document.getElementById('auth-form');
  const tokenInput = document.getElementById('token-input');
  const authMsg = document.getElementById('auth-msg');
  const bannerEl = document.getElementById('banner');
  const transcriptEl = document.getElementById('transcript');
  const promptForm = document.getElementById('prompt-form');
  const attachmentsEl = document.getElementById('attachments');
  const promptInput = document.getElementById('prompt-input');
  const sendBtn = document.getElementById('send-btn');
  const cancelBtn = document.getElementById('cancel-btn');
  const formErrorEl = document.getElementById('form-error');

  let token = '';
  try {
    token = sessionStorage.getItem(TOKEN_KEY) || '';
  } catch (_) {}

  let epoch = '';
  let cursor = '';
  let omitted = 0;
  let running = false;
  let awaitingTurnStart = false;
  let turns = [];
  let streamAbort = null;
  let reconnectTimer = null;
  let backoffMs = 500;
  let protocolError = false;
  let attachments = [];
  let nextAttachmentNum = 0;
  const coarsePointer = window.matchMedia('(pointer: coarse)');

  function countLines(s) {
    let n = 1;
    let idx = -1;
    while ((idx = s.indexOf('\n', idx + 1)) !== -1) n++;
    return n;
  }

  function utf8ByteLength(s) {
    return utf8Encoder.encode(s).length;
  }

  function humanBytes(n) {
    if (n < 1000) return n + ' B';
    if (n < 999950) return (n / 1000).toFixed(1) + ' KB';
    return (n / 1000000).toFixed(1) + ' MB';
  }

  function hasBlockingAttachments() {
    return attachments.some((a) => a.status === 'uploading' || a.status === 'failed');
  }

  function growInput() {
    promptInput.style.height = 'auto';
    if (!promptInput.value) return;
    const border = promptInput.offsetHeight - promptInput.clientHeight;
    promptInput.style.height = (promptInput.scrollHeight + border) + 'px';
  }

  function setStatus(text) {
    statusEl.textContent = text;
  }

  function showFormError(msg) {
    if (!msg) {
      formErrorEl.classList.add('hidden');
      formErrorEl.textContent = '';
      return;
    }
    formErrorEl.textContent = msg;
    formErrorEl.classList.remove('hidden');
  }

  function clearView() {
    epoch = '';
    cursor = '';
    omitted = 0;
    running = false;
    awaitingTurnStart = false;
    turns = [];
    render();
  }

  function promptForToken(msg) {
    token = '';
    try {
      sessionStorage.removeItem(TOKEN_KEY);
    } catch (_) {}
    stopStream();
    authMsg.textContent = msg || 'Authentication required.';
    authBox.classList.remove('hidden');
    clearView();
    setStatus('auth required');
    tokenInput.focus();
  }

  function authHeaders(extra) {
    const h = Object.assign({}, extra || {});
    if (token) {
      h['Authorization'] = 'Bearer ' + token;
    }
    return h;
  }

  function stopStream() {
    if (reconnectTimer) {
      clearTimeout(reconnectTimer);
      reconnectTimer = null;
    }
    if (streamAbort) {
      streamAbort.abort();
      streamAbort = null;
    }
  }

  function scheduleReconnect() {
    if (protocolError || !authBox.classList.contains('hidden')) {
      return;
    }
    if (reconnectTimer) {
      return;
    }
    const jitter = Math.floor(Math.random() * 250);
    const delay = backoffMs + jitter;
    backoffMs = Math.min(backoffMs * 2, 10000);
    setStatus('reconnecting…');
    reconnectTimer = setTimeout(() => {
      reconnectTimer = null;
      connect();
    }, delay);
  }

  function formatUsage(u) {
    if (!u) return '';
    let s = u.prompt_tokens + ' in / ' + u.completion_tokens + ' out';
    if (u.cached_tokens > 0) s += ' (' + u.cached_tokens + ' cached)';
    if (u.reasoning_tokens > 0) s += ' (' + u.reasoning_tokens + ' reasoning)';
    if (u.cost_usd > 0) s += ' $' + u.cost_usd.toFixed(5);
    return s;
  }

  function el(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined && text !== null) node.textContent = String(text);
    return node;
  }

  function activeTurn() {
    for (let i = turns.length - 1; i >= 0; i--) {
      if (turns[i].status === 'running') return turns[i];
    }
    return null;
  }

  function render() {
    const atBottom = transcriptEl.scrollHeight - transcriptEl.scrollTop - transcriptEl.clientHeight < 48;

    if (omitted > 0) {
      bannerEl.textContent = omitted + ' older turn' + (omitted === 1 ? '' : 's') + ' omitted from view';
      bannerEl.classList.remove('hidden');
    } else {
      bannerEl.classList.add('hidden');
      bannerEl.textContent = '';
    }

    const frag = document.createDocumentFragment();
    for (const t of turns) {
      const card = el('article', 'turn' + (t.in_context === false ? ' turn-not-in-context' : ''));

      const head = el('div', 'turn-head');
      head.appendChild(el('span', '', t.id));
      const badges = el('div', 'badges');
      badges.appendChild(el('span', 'badge badge-' + t.status, t.status));
      if (t.in_context === false) {
        badges.appendChild(el('span', 'badge badge-warn', 'not in context'));
      }
      if (t.truncated) {
        badges.appendChild(el('span', 'badge badge-warn', 'turn truncated'));
      }
      head.appendChild(badges);
      card.appendChild(head);

      card.appendChild(el('pre', 'prompt-text', t.prompt));

      for (const item of t.items) {
        const box = el('div', 'item item-' + item.kind);
        let label = item.kind;
        if (item.kind === 'tool') {
          label = 'tool: ' + (item.call_id ? item.call_id + ' ' : '') + item.name + ' [' + item.status + ']';
        }
        if (item.truncated) {
          label += ' (truncated)';
        }
        box.appendChild(el('div', 'item-label', label));

        if (item.kind === 'tool') {
          let body = 'args: ' + (item.args || '');
          if (item.status !== 'running' && item.detail) {
            body += '\n' + item.status + ':\n' + item.detail;
          }
          box.appendChild(el('pre', 'item-body', body));
        } else {
          box.appendChild(el('pre', 'item-body', item.text || ''));
        }
        card.appendChild(box);
      }

      if (t.status !== 'running') {
        const foot = el('div', 'turn-foot');
        if (t.error) {
          foot.appendChild(el('div', 'turn-error', 'error: ' + t.error));
        }
        if (t.usage || t.session_usage) {
          foot.appendChild(el('div', '', 'usage: turn ' + formatUsage(t.usage) + ' | session ' + formatUsage(t.session_usage)));
        }
        if (foot.childNodes.length > 0) {
          card.appendChild(foot);
        }
      }

      frag.appendChild(card);
    }

    transcriptEl.replaceChildren(frag);
    if (atBottom) {
      transcriptEl.scrollTop = transcriptEl.scrollHeight;
    }

    updateControls();
  }

  function updateControls() {
    const act = activeTurn();
    running = !!act;
    sendBtn.disabled =
      running ||
      awaitingTurnStart ||
      protocolError ||
      !authBox.classList.contains('hidden') ||
      hasBlockingAttachments();
    if (act) {
      cancelBtn.classList.remove('hidden');
    } else {
      cancelBtn.classList.add('hidden');
    }
  }

  function deleteAttachmentOnServer(id) {
    if (!id) return;
    fetch('/attachments/' + encodeURIComponent(id), {
      method: 'DELETE',
      headers: authHeaders(),
    }).catch(() => {});
  }

  function removeAttachment(att) {
    const idx = attachments.indexOf(att);
    if (idx === -1) return;
    att.removed = true;
    att.text = null;
    attachments.splice(idx, 1);
    if (att.abort) {
      att.abort.abort();
      att.abort = null;
    }
    if (att.id) {
      deleteAttachmentOnServer(att.id);
    }
    showFormError('');
    renderAttachments();
  }

  function renderAttachments() {
    if (attachments.length === 0) {
      attachmentsEl.classList.add('hidden');
      attachmentsEl.replaceChildren();
      updateControls();
      return;
    }
    const frag = document.createDocumentFragment();
    for (const att of attachments) {
      let cls = 'attachment';
      if (att.status === 'uploading') cls += ' attachment-uploading';
      else if (att.status === 'failed') cls += ' attachment-failed';
      const pill = el('span', cls);
      pill.setAttribute('role', 'listitem');
      pill.dataset.localId = String(att.localId);
      if (att.id) pill.dataset.id = att.id;

      let text =
        'paste #' + att.localId + ' · ' + att.lines + ' lines, ' + humanBytes(att.bytes);
      if (att.status === 'uploading') text += ' (uploading…)';
      else if (att.status === 'failed') text += ' (failed)';
      pill.appendChild(el('span', 'attachment-label', text));

      if (att.status === 'failed' && att.text !== null) {
        const retryBtn = el('button', 'attachment-retry', 'Retry');
        retryBtn.type = 'button';
        retryBtn.setAttribute('aria-label', 'Retry uploading paste #' + att.localId);
        retryBtn.addEventListener('click', () => startAttachmentUpload(att));
        pill.appendChild(retryBtn);
      }

      const btn = el('button', 'attachment-remove', '×');
      btn.type = 'button';
      btn.setAttribute('aria-label', 'Remove paste #' + att.localId);
      btn.title = 'Remove attachment';
      btn.addEventListener('click', () => removeAttachment(att));
      pill.appendChild(btn);

      frag.appendChild(pill);
    }
    attachmentsEl.replaceChildren(frag);
    attachmentsEl.classList.remove('hidden');
    updateControls();
  }

  async function startAttachmentUpload(att) {
    if (att.removed || att.text === null) return;
    showFormError('');
    const ctrl = new AbortController();
    att.status = 'uploading';
    att.abort = ctrl;
    const uploadEpoch = epoch;
    renderAttachments();

    try {
      const resp = await fetch('/attachments', {
        method: 'POST',
        headers: authHeaders({ 'Content-Type': 'text/plain; charset=utf-8' }),
        body: att.text,
        signal: ctrl.signal,
      });
      att.abort = null;

      if (resp.status === 401) {
        if (!att.removed) {
          att.status = 'failed';
          renderAttachments();
        }
        promptForToken('Token rejected or server restarted. Enter the current token.');
        return;
      }

      if (!resp.ok) {
        let msg = 'upload failed (' + resp.status + ')';
        try {
          const j = await resp.json();
          if (j && j.error) msg = j.error;
        } catch (_) {}
        if (!att.removed) {
          if (resp.status === 413) {
            // Permanently too large for server; drop pill and report error.
            att.text = null;
            const idx = attachments.indexOf(att);
            if (idx !== -1) attachments.splice(idx, 1);
          } else {
            att.status = 'failed';
          }
          renderAttachments();
          showFormError(msg);
        }
        return;
      }

      const data = await resp.json();
      if (att.removed) {
        if (data && data.id) deleteAttachmentOnServer(data.id);
        return;
      }
      att.id = data.id;
      att.lines = data.lines;
      att.bytes = data.bytes;
      att.epoch = epoch || uploadEpoch;
      att.text = null;
      att.status = 'ready';
      renderAttachments();
    } catch (err) {
      att.abort = null;
      if (att.removed || (err && err.name === 'AbortError')) return;
      att.status = 'failed';
      renderAttachments();
      showFormError('upload error: ' + err.message);
    }
  }

  function queuePasteAttachment(text, lines, bytes) {
    if (bytes > MAX_ATTACHMENT_BYTES) {
      showFormError(
        'paste too large (' +
          humanBytes(bytes) +
          '); maximum attachment size is ' +
          humanBytes(MAX_ATTACHMENT_BYTES)
      );
      return;
    }
    const att = {
      localId: ++nextAttachmentNum,
      id: null,
      epoch: '',
      text,
      lines,
      bytes,
      status: 'uploading',
      removed: false,
      abort: null,
    };
    attachments.push(att);
    startAttachmentUpload(att);
  }

  function findTurn(id) {
    for (let i = turns.length - 1; i >= 0; i--) {
      if (turns[i].id === id) return turns[i];
    }
    return null;
  }

  function findItem(turn, itemID) {
    for (let i = turn.items.length - 1; i >= 0; i--) {
      if (turn.items[i].id === itemID) return turn.items[i];
    }
    return null;
  }

  function handleEvent(eventType, id, rawData) {
    let data;
    try {
      data = JSON.parse(rawData);
    } catch (_) {
      return;
    }

    if (eventType === 'snapshot') {
      if (data.version !== PROTOCOL_VERSION) {
        protocolError = true;
        stopStream();
        setStatus('unsupported protocol version: ' + data.version);
        showFormError('Unsupported server protocol version: ' + data.version);
        render();
        return;
      }
      epoch = data.epoch || '';
      cursor = data.cursor || id || '';
      omitted = data.omitted || 0;
      running = !!data.running;
      awaitingTurnStart = false;
      turns = Array.isArray(data.turns) ? data.turns : [];
      if (epoch && attachments.length > 0) {
        const before = attachments.length;
        attachments = attachments.filter(
          (a) => !(a.status === 'ready' && a.epoch && a.epoch !== epoch)
        );
        if (attachments.length !== before) {
          renderAttachments();
          showFormError('Server restarted; pending attachments were cleared.');
        }
      }
      backoffMs = 500;
      setStatus('connected');
      render();
      return;
    }

    if (id) {
      cursor = id;
    }
    backoffMs = 500;
    setStatus('connected');

    if (eventType === 'trim') {
      omitted = data.omitted || omitted;
      const idx = turns.findIndex((t) => t.id === data.first_turn);
      if (idx > 0) {
        turns = turns.slice(idx);
      } else if (idx === -1 && data.first_turn) {
        turns = [];
      }
      render();
      return;
    }

    if (eventType === 'turnStart') {
      awaitingTurnStart = false;
      turns.push({
        id: data.turn,
        prompt: data.prompt || '',
        status: 'running',
        truncated: false,
        items: [],
      });
      render();
      return;
    }

    const turn = findTurn(data.turn);
    if (!turn) return;

    if (eventType === 'reasoning' || eventType === 'content') {
      let item = findItem(turn, data.item);
      if (!item) {
        item = { id: data.item, kind: eventType, text: '', truncated: false };
        turn.items.push(item);
      }
      item.text += data.delta || '';
      if (data.truncated) item.truncated = true;
      render();
      return;
    }

    if (eventType === 'system' || eventType === 'display') {
      turn.items.push({
        id: data.item,
        kind: eventType,
        text: data.text || '',
        truncated: Boolean(data.truncated),
      });
      render();
      return;
    }

    if (eventType === 'toolStart') {
      turn.items.push({
        id: data.item,
        kind: 'tool',
        call_id: data.call_id || '',
        name: data.name || '',
        args: data.args || '',
        status: 'running',
        detail: '',
        truncated: Boolean(data.truncated),
      });
      render();
      return;
    }

    if (eventType === 'toolEnd') {
      const item = findItem(turn, data.item);
      if (item) {
        item.status = data.status || 'error';
        item.detail = data.detail || '';
        item.truncated = Boolean(item.truncated || data.truncated);
      }
      render();
      return;
    }

    if (eventType === 'turnEnd') {
      awaitingTurnStart = false;
      turn.status = data.status || 'failed';
      turn.error = data.error || '';
      turn.in_context = !!data.in_context;
      turn.usage = data.usage;
      turn.session_usage = data.session_usage;
      turn.truncated = !!data.truncated;
      render();
    }
  }

  async function connect() {
    if (protocolError) return;
    stopStream();
    const ctrl = new AbortController();
    streamAbort = ctrl;

    const url = cursor ? '/events?since=' + encodeURIComponent(cursor) : '/events';
    setStatus(cursor ? 'reconnecting…' : 'connecting…');

    let silenceTimer = null;
    const resetSilence = () => {
      if (silenceTimer) clearTimeout(silenceTimer);
      silenceTimer = setTimeout(() => {
        ctrl.abort();
      }, SILENCE_TIMEOUT_MS);
    };

    try {
      resetSilence();
      const resp = await fetch(url, {
        method: 'GET',
        headers: authHeaders({ Accept: 'text/event-stream' }),
        signal: ctrl.signal,
        cache: 'no-store',
      });

      if (resp.status === 401) {
        clearTimeout(silenceTimer);
        promptForToken('Enter the bearer token printed by nemo.');
        return;
      }
      if (!resp.ok || !resp.body) {
        clearTimeout(silenceTimer);
        setStatus('server error (' + resp.status + ')');
        scheduleReconnect();
        return;
      }

      authBox.classList.add('hidden');
      authMsg.textContent = '';
      setStatus('connected');
      render();

      const reader = resp.body.getReader();
      const decoder = new TextDecoder();
      let buf = '';
      let evType = 'message';
      let evId = '';
      let evData = [];

      const dispatch = () => {
        if (evData.length > 0) {
          handleEvent(evType, evId, evData.join('\n'));
        }
        evType = 'message';
        evId = '';
        evData = [];
      };

      const processLine = (line) => {
        if (line.endsWith('\r')) line = line.slice(0, -1);

        if (line === '') {
          dispatch();
          return;
        }
        if (line.startsWith(':')) {
          return;
        }
        const colon = line.indexOf(':');
        const field = colon === -1 ? line : line.slice(0, colon);
        let val = colon === -1 ? '' : line.slice(colon + 1);
        if (val.startsWith(' ')) val = val.slice(1);

        if (field === 'event') evType = val;
        else if (field === 'id') evId = val;
        else if (field === 'data') evData.push(val);
      };

      while (true) {
        const { value, done } = await reader.read();
        if (done) {
          buf += decoder.decode();
          break;
        }
        resetSilence();
        buf += decoder.decode(value, { stream: true });

        let nl;
        while ((nl = buf.indexOf('\n')) !== -1) {
          const line = buf.slice(0, nl);
          buf = buf.slice(nl + 1);
          processLine(line);
        }
      }
      if (buf.length > 0) {
        processLine(buf);
        buf = '';
      }
      if (evData.length > 0) {
        dispatch();
      }
      clearTimeout(silenceTimer);
      scheduleReconnect();
    } catch (_) {
      if (silenceTimer) clearTimeout(silenceTimer);
      if (streamAbort === ctrl) {
        scheduleReconnect();
      }
    }
  }

  authForm.addEventListener('submit', (e) => {
    e.preventDefault();
    const val = tokenInput.value.trim();
    if (!val) return;
    token = val;
    tokenInput.value = '';
    try {
      sessionStorage.setItem(TOKEN_KEY, token);
    } catch (_) {}
    authBox.classList.add('hidden');
    authMsg.textContent = '';
    cursor = '';
    backoffMs = 500;
    connect();
    promptInput.focus();
  });

  async function submitPrompt() {
    const text = promptInput.value;
    if (awaitingTurnStart || hasBlockingAttachments()) return;
    const readyIds = attachments.filter((a) => a.status === 'ready' && a.id).map((a) => a.id);
    if (!text.trim() && readyIds.length === 0) return;
    showFormError('');
    awaitingTurnStart = true;
    updateControls();
    try {
      const payload =
        readyIds.length > 0 ? { prompt: text, attachments: readyIds } : { prompt: text };
      const resp = await fetch('/message', {
        method: 'POST',
        headers: authHeaders({ 'Content-Type': 'application/json' }),
        body: JSON.stringify(payload),
      });
      if (resp.status === 401) {
        awaitingTurnStart = false;
        // Preserve unsent draft prompt and pending attachments while re-authenticating.
        promptForToken('Token rejected or server restarted. Enter the current token.');
        return;
      }
      if (!resp.ok) {
        awaitingTurnStart = false;
        let msg = 'request failed (' + resp.status + ')';
        try {
          const j = await resp.json();
          if (j && j.error) msg = j.error;
        } catch (_) {}
        showFormError(msg);
        render();
        return;
      }
      promptInput.value = '';
      promptInput.style.height = 'auto';
      const sentSet = new Set(readyIds);
      attachments = attachments.filter((a) => !sentSet.has(a.id));
      // Keep awaitingTurnStart=true until SSE delivers turnStart/turnEnd/snapshot.
      renderAttachments();
    } catch (err) {
      awaitingTurnStart = false;
      showFormError('network error: ' + err.message);
      render();
    }
  }

  promptForm.addEventListener('submit', (e) => {
    e.preventDefault();
    submitPrompt();
  });

  // Enter submits on desktop keyboards; Shift+Enter inserts a new row.
  // On coarse-pointer (touch) devices, Enter inserts a newline and the
  // Send button submits (evaluated live per keypress).
  promptInput.addEventListener('keydown', (e) => {
    if (e.key === 'Enter' && !e.shiftKey && !e.isComposing && !coarsePointer.matches) {
      e.preventDefault();
      if (!sendBtn.disabled) submitPrompt();
    }
  });

  promptInput.addEventListener('input', growInput);

  promptInput.addEventListener('paste', (e) => {
    const cd = e.clipboardData;
    if (!cd) return;
    const raw = cd.getData('text/plain');
    if (!raw) return;
    const text = raw.replace(/\r\n?/g, '\n');
    const lines = countLines(text);
    const bytes = utf8ByteLength(text);
    if (lines <= PASTE_FILE_LINES && bytes <= PASTE_FILE_BYTES) {
      return;
    }
    e.preventDefault();
    queuePasteAttachment(text, lines, bytes);
  });

  // Mobile visualViewport pinning: keep shell height synced to visible
  // viewport (including on-screen keyboard) and regrow the textarea on resize.
  function setAppHeight() {
    if (window.visualViewport.scale > 1) return;
    document.documentElement.style.setProperty(
      '--app-height',
      window.visualViewport.height + 'px'
    );
    growInput();
    if (window.visualViewport.offsetTop > 0 || window.scrollY !== 0) {
      window.scrollTo(0, 0);
    }
  }
  if (window.visualViewport) {
    setAppHeight();
    window.visualViewport.addEventListener('resize', setAppHeight);
    let pinScheduled = false;
    window.visualViewport.addEventListener('scroll', () => {
      if (pinScheduled) return;
      pinScheduled = true;
      requestAnimationFrame(() => {
        pinScheduled = false;
        setAppHeight();
      });
    });
  }

  cancelBtn.addEventListener('click', async () => {
    const act = activeTurn();
    if (!act) return;
    showFormError('');
    try {
      const resp = await fetch('/cancel', {
        method: 'POST',
        headers: authHeaders({ 'Content-Type': 'application/json' }),
        body: JSON.stringify({ turn: act.id }),
      });
      if (resp.status === 401) {
        promptForToken('Token rejected or server restarted. Enter the current token.');
        return;
      }
      if (!resp.ok) {
        let msg = 'cancel failed (' + resp.status + ')';
        try {
          const j = await resp.json();
          if (j && j.error) msg = j.error;
        } catch (_) {}
        showFormError(msg);
      }
    } catch (err) {
      showFormError('network error: ' + err.message);
    }
  });

  connect();
})();
