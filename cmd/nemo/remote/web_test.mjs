import assert from 'node:assert/strict';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { createRequire } from 'node:module';

const require = createRequire(import.meta.url);
let playwright;
try {
  playwright = require('playwright');
} catch (_) {
  playwright = require('/usr/local/lib/node_modules/playwright/index.js');
}
const { chromium } = playwright;

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const webDir = path.join(__dirname, 'web');
const indexHTML = fs.readFileSync(path.join(webDir, 'index.html'), 'utf8');
const appJS = fs.readFileSync(path.join(webDir, 'app.js'), 'utf8');
const appCSS = fs.readFileSync(path.join(webDir, 'app.css'), 'utf8');

// Exact strict CSP header from cmd/nemo/remote/server.go.
const CSP_HEADER =
  "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'";

function sseFrame(id, event, payload) {
  return `id: ${id}\nevent: ${event}\ndata: ${JSON.stringify(payload)}\n\n`;
}

async function readBodyBuf(req) {
  const chunks = [];
  for await (const c of req) chunks.push(c);
  return Buffer.concat(chunks);
}

async function readBody(req) {
  return (await readBodyBuf(req)).toString('utf8');
}

function createMockServer(handlers) {
  const openStreams = new Set();
  const server = http.createServer(async (req, res) => {
    const url = new URL(req.url, 'http://127.0.0.1');
    if (req.method === 'GET' && url.pathname === '/') {
      res.writeHead(200, {
        'Content-Type': 'text/html; charset=utf-8',
        'Content-Security-Policy': CSP_HEADER,
        'X-Content-Type-Options': 'nosniff',
        'X-Frame-Options': 'DENY',
        'Referrer-Policy': 'no-referrer',
        'Cache-Control': 'no-cache',
      });
      res.end(indexHTML);
      return;
    }
    if (req.method === 'GET' && url.pathname === '/app.css') {
      res.writeHead(200, {
        'Content-Type': 'text/css; charset=utf-8',
        'Content-Security-Policy': CSP_HEADER,
        'X-Content-Type-Options': 'nosniff',
      });
      res.end(appCSS);
      return;
    }
    if (req.method === 'GET' && url.pathname === '/app.js') {
      res.writeHead(200, {
        'Content-Type': 'text/javascript; charset=utf-8',
        'Content-Security-Policy': CSP_HEADER,
        'X-Content-Type-Options': 'nosniff',
      });
      res.end(appJS);
      return;
    }
    if (req.method === 'GET' && url.pathname === '/events') {
      openStreams.add(res);
      res.on('close', () => openStreams.delete(res));
      if (handlers.onEvents) {
        await handlers.onEvents(req, res, url);
        return;
      }
      res.writeHead(200, { 'Content-Type': 'text/event-stream; charset=utf-8' });
      res.write(
        sseFrame('ep:0', 'snapshot', {
          version: 1,
          epoch: 'ep',
          cursor: 'ep:0',
          running: false,
          omitted: 0,
          first_turn: '',
          turns: [],
        })
      );
      return;
    }
    if (req.method === 'POST' && url.pathname === '/message') {
      const body = await readBody(req);
      if (handlers.onMessage) {
        await handlers.onMessage(req, res, body, url);
        return;
      }
      res.writeHead(202, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ turn: 'ep:t1' }));
      return;
    }
    if (req.method === 'POST' && url.pathname === '/cancel') {
      const body = await readBody(req);
      if (handlers.onCancel) {
        await handlers.onCancel(req, res, body, url);
        return;
      }
      res.writeHead(202, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ turn: 'ep:t1' }));
      return;
    }
    if (req.method === 'POST' && url.pathname === '/attachments') {
      const buf = await readBodyBuf(req);
      const ct = req.headers['content-type'] || '';
      const body = ct.startsWith('text/') ? buf.toString('utf8') : buf;
      if (handlers.onUploadAttachment) {
        await handlers.onUploadAttachment(req, res, body, url, buf);
        return;
      }
      res.writeHead(201, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify({
          id: 'att-default',
          kind: ct.startsWith('image/') ? 'image' : 'text',
          media_type: ct.split(';')[0] || 'text/plain',
          lines: ct.startsWith('text/') ? buf.toString('utf8').split('\n').length : 0,
          bytes: buf.length,
        })
      );
      return;
    }
    if (req.method === 'DELETE' && url.pathname.startsWith('/attachments/')) {
      const id = decodeURIComponent(url.pathname.slice('/attachments/'.length));
      if (handlers.onDeleteAttachment) {
        await handlers.onDeleteAttachment(req, res, id, url);
        return;
      }
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ id }));
      return;
    }
    res.writeHead(404, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({ error: 'not found' }));
  });

  return new Promise((resolve) => {
    server.listen(0, '127.0.0.1', () => {
      const { port } = server.address();
      resolve({
        url: `http://127.0.0.1:${port}`,
        close: () =>
          new Promise((done) => {
            for (const s of openStreams) {
              try {
                s.end();
              } catch (_) {}
            }
            openStreams.clear();
            server.close(() => done());
          }),
      });
    });
  });
}

async function openTrackedPage(browser, url) {
  const context = await browser.newContext();
  const page = await context.newPage();
  const consoleErrors = [];
  const pageErrors = [];
  const cspViolations = [];

  page.on('console', (msg) => {
    if (msg.type() === 'error') {
      consoleErrors.push(msg.text());
    }
  });
  page.on('pageerror', (err) => {
    pageErrors.push(err.message);
  });
  await page.addInitScript(() => {
    window.__cspViolations = [];
    document.addEventListener('securitypolicyviolation', (e) => {
      window.__cspViolations.push({
        directive: e.violatedDirective,
        blockedURI: e.blockedURI,
      });
    });
  });
  await page.goto(url, { waitUntil: 'domcontentloaded' });

  return {
    context,
    page,
    consoleErrors,
    pageErrors,
    async assertNoErrors({ allowHttpErrors = false, allowedHttpStatuses = null } = {}) {
      const violations = await page.evaluate(() => window.__cspViolations || []);
      assert.deepEqual(violations, [], `CSP violations detected: ${JSON.stringify(violations)}`);
      assert.deepEqual(pageErrors, [], `Page errors detected: ${JSON.stringify(pageErrors)}`);
      const filtered = consoleErrors.filter((m) => {
        if (!m.includes('Failed to load resource: the server responded with a status of')) {
          return true;
        }
        if (allowHttpErrors) return false;
        if (Array.isArray(allowedHttpStatuses)) {
          return !allowedHttpStatuses.some((code) => m.includes(`status of ${code}`));
        }
        return true;
      });
      assert.deepEqual(filtered, [], `Console errors detected: ${JSON.stringify(filtered)}`);
    },
    async close() {
      await context.close();
    },
  };
}

const tests = [];
function test(name, fn) {
  tests.push({ name, fn });
}

// 1. DOM & CSP contract
test('1. DOM & CSP contract: strict CSP, zero inline scripts/styles/handlers, all 12 IDs present', async (browser) => {
  // Verify raw index.html has no inline <script>, <style>, or on* handlers.
  assert.ok(!/<style[\s>]/i.test(indexHTML), 'index.html must not contain <style>');
  const scriptTags = [...indexHTML.matchAll(/<script\b([^>]*)>([\s\S]*?)<\/script>/gi)];
  assert.equal(scriptTags.length, 1, 'index.html should have exactly one <script> tag');
  assert.match(scriptTags[0][1], /\bsrc="\/app\.js"/, 'script tag must reference /app.js');
  assert.equal(scriptTags[0][2].trim(), '', 'script tag must not have inline JS');
  assert.ok(!/\son[a-z]+\s*=/i.test(indexHTML), 'index.html must not contain inline on* attributes');

  const srv = await createMockServer({});
  const sess = await openTrackedPage(browser, srv.url);
  try {
    await sess.page.waitForFunction(() => document.getElementById('status').textContent === 'connected');
    const expectedIDs = [
      'status',
      'auth-box',
      'auth-form',
      'token-input',
      'auth-msg',
      'banner',
      'transcript',
      'prompt-form',
      'prompt-input',
      'send-btn',
      'cancel-btn',
      'form-error',
    ];
    for (const id of expectedIDs) {
      const exists = await sess.page.locator(`#${id}`).count();
      assert.equal(exists, 1, `expected element #${id} to exist`);
    }
    const inlineChecks = await sess.page.evaluate(() => {
      const styles = document.querySelectorAll('style').length;
      const inlineScripts = [...document.querySelectorAll('script')].filter((s) => !s.src).length;
      let onAttrs = 0;
      for (const el of document.querySelectorAll('*')) {
        for (const attr of el.attributes) {
          if (attr.name.toLowerCase().startsWith('on')) onAttrs++;
        }
      }
      return { styles, inlineScripts, onAttrs };
    });
    assert.deepEqual(inlineChecks, { styles: 0, inlineScripts: 0, onAttrs: 0 });
    await sess.assertNoErrors();
  } finally {
    await sess.close();
    await srv.close();
  }
});

// 2. Custom SSE parser: chunk splits, CRLF, split UTF-8, multi-line data, keepalive, ?since reconnect, backoff, EOF flush
test('2. Custom SSE parser: chunk splits, CRLF, split UTF-8, multi-line data, keepalive, ?since= reconnect, EOF flush', async (browser) => {
  const seenEventsRequests = [];
  let connNum = 0;

  const srv = await createMockServer({
    onEvents(req, res, url) {
      connNum++;
      seenEventsRequests.push({
        since: url.searchParams.get('since'),
        time: Date.now(),
      });
      res.writeHead(200, { 'Content-Type': 'text/event-stream; charset=utf-8' });

      if (connNum === 1) {
        // Send snapshot with CRLF endings, split across tiny chunks.
        const snapRaw =
          'id: ep1:1\r\nevent: snapshot\r\ndata: ' +
          JSON.stringify({
            version: 1,
            epoch: 'ep1',
            cursor: 'ep1:1',
            running: true,
            omitted: 0,
            first_turn: 'ep1:t1',
            turns: [{ id: 'ep1:t1', prompt: 'hello', status: 'running', truncated: false, items: [] }],
          }) +
          '\r\n\r\n';
        res.write(snapRaw.slice(0, 17));
        setTimeout(() => {
          res.write(snapRaw.slice(17, 55));
        }, 15);
        setTimeout(() => {
          res.write(snapRaw.slice(55));
          // Keepalive comment.
          res.write(': keepalive\r\n\r\n');

          // Split multi-byte UTF-8 (4-byte 🚀 + 3-byte 中) right in the middle of bytes across chunks!
          const utf8Frame = Buffer.from(
            sseFrame('ep1:2', 'content', { turn: 'ep1:t1', item: 'i1', delta: 'hi 🚀中!', truncated: false }),
            'utf8'
          );
          const emojiByteIdx = utf8Frame.indexOf(Buffer.from('🚀', 'utf8'));
          assert.ok(emojiByteIdx > 0);
          res.write(utf8Frame.subarray(0, emojiByteIdx + 2)); // split 4-byte emoji 2+2
          setTimeout(() => {
            const cjkByteIdx = utf8Frame.indexOf(Buffer.from('中', 'utf8'));
            res.write(utf8Frame.subarray(emojiByteIdx + 2, cjkByteIdx + 1)); // split 3-byte CJK 1+2
            setTimeout(() => {
              res.write(utf8Frame.subarray(cjkByteIdx + 1));

              // Multi-line data: JSON split across two data: lines.
              res.write('id: ep1:3\nevent: content\ndata: {"turn":"ep1:t1",\ndata: "item":"i1","delta":" multiline","truncated":false}\n\n');

              // EOF flush: trailing event WITHOUT trailing \n\n (not even trailing \n!), then close connection!
              res.write('id: ep1:4\nevent: content\ndata: {"turn":"ep1:t1","item":"i1","delta":" EOF-FLUSH","truncated":false}');
              res.end();
            }, 15);
          }, 15);
        }, 30);
        return;
      }

      if (connNum === 2) {
        // After reconnect with ?since=ep1:4, send a trailing event with single \n (no blank line) and end.
        res.write('id: ep1:5\nevent: content\ndata: {"turn":"ep1:t1","item":"i1","delta":" EOF-NL","truncated":false}\n');
        res.end();
        return;
      }

      // Third connection stays open and completes the turn.
      res.write(': connected\n\n');
      res.write(
        sseFrame('ep1:6', 'turnEnd', {
          turn: 'ep1:t1',
          status: 'ok',
          in_context: true,
          usage: { prompt_tokens: 1, completion_tokens: 2, cached_tokens: 0, reasoning_tokens: 0, cost_usd: 0 },
          session_usage: { prompt_tokens: 1, completion_tokens: 2, cached_tokens: 0, reasoning_tokens: 0, cost_usd: 0 },
          truncated: false,
        })
      );
    },
  });

  const sess = await openTrackedPage(browser, srv.url);
  try {
    await sess.page.waitForFunction(() => {
      const badge = document.querySelector('.badge-ok');
      return badge && badge.textContent === 'ok';
    });
    const text = await sess.page.locator('.item-content .item-body').textContent();
    assert.equal(text, 'hi 🚀中! multiline EOF-FLUSH EOF-NL');
    assert.equal(seenEventsRequests.length, 3);
    assert.equal(seenEventsRequests[0].since, null);
    assert.equal(seenEventsRequests[1].since, 'ep1:4');
    assert.equal(seenEventsRequests[2].since, 'ep1:5');
    await sess.assertNoErrors();
  } finally {
    await sess.close();
    await srv.close();
  }
});

test('2b. SSE exponential backoff increases delay across consecutive failures', async (browser) => {
  const timestamps = [];
  const srv = await createMockServer({
    onEvents(req, res) {
      timestamps.push(Date.now());
      if (timestamps.length <= 2) {
        // Immediate 503 forces scheduleReconnect without resetting backoffMs.
        res.writeHead(503, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ error: 'unavailable' }));
        return;
      }
      res.writeHead(200, { 'Content-Type': 'text/event-stream; charset=utf-8' });
      res.write(
        sseFrame('ep:0', 'snapshot', {
          version: 1,
          epoch: 'ep',
          cursor: 'ep:0',
          running: false,
          omitted: 0,
          first_turn: '',
          turns: [],
        })
      );
    },
  });

  const sess = await openTrackedPage(browser, srv.url);
  try {
    await sess.page.waitForFunction(() => document.getElementById('status').textContent === 'connected', null, {
      timeout: 6000,
    });
    assert.equal(timestamps.length, 3);
    const gap1 = timestamps[1] - timestamps[0]; // ~500..750ms
    const gap2 = timestamps[2] - timestamps[1]; // ~1000..1250ms
    assert.ok(gap1 >= 450 && gap1 < 950, `first backoff gap=${gap1}ms out of expected ~500-750ms range`);
    assert.ok(gap2 >= 900, `second backoff gap=${gap2}ms should reflect doubled backoff (~1000-1250ms)`);
    assert.ok(gap2 > gap1, `expected exponential backoff gap2 (${gap2}ms) > gap1 (${gap1}ms)`);
    await sess.assertNoErrors({ allowHttpErrors: true });
  } finally {
    await sess.close();
    await srv.close();
  }
});

// 3. Protocol state machine: version mismatch, malformed JSON, trim, all event kinds, live vs snapshot truncated, in_context, formatUsage
test('3a. Protocol version mismatch locks UI, disables send, stops reconnecting', async (browser) => {
  let reqCount = 0;
  const srv = await createMockServer({
    onEvents(req, res) {
      reqCount++;
      res.writeHead(200, { 'Content-Type': 'text/event-stream; charset=utf-8' });
      res.write(
        sseFrame('ep:0', 'snapshot', {
          version: 99,
          epoch: 'ep',
          cursor: 'ep:0',
          running: false,
          omitted: 0,
          first_turn: '',
          turns: [],
        })
      );
      res.end();
    },
  });

  const sess = await openTrackedPage(browser, srv.url);
  try {
    await sess.page.waitForFunction(() =>
      document.getElementById('status').textContent.includes('unsupported protocol version: 99')
    );
    const disabled = await sess.page.locator('#send-btn').isDisabled();
    assert.equal(disabled, true, 'send button must be disabled on protocol mismatch');
    const formErr = await sess.page.locator('#form-error').textContent();
    assert.match(formErr, /99/);

    // Wait >1.2s to verify client does NOT reconnect after protocol error.
    await sess.page.waitForTimeout(1200);
    assert.equal(reqCount, 1, 'client must not reconnect after protocol version mismatch');
    await sess.assertNoErrors();
  } finally {
    await sess.close();
    await srv.close();
  }
});

test('3b. Protocol state machine: malformed JSON, trim singular/plural/clear, all item kinds, live == snapshot truncated, in_context=false, formatUsage', async (browser) => {
  let streamRes = null;
  let mode = 'live';
  const expectedSnapshotTurn = {
    id: 'ep:t3',
    prompt: 'full turn',
    status: 'failed',
    in_context: false,
    error: 'boom error',
    truncated: true,
    usage: {
      prompt_tokens: 100,
      completion_tokens: 50,
      cached_tokens: 42,
      reasoning_tokens: 17,
      cost_usd: 0.01234,
    },
    session_usage: {
      prompt_tokens: 300,
      completion_tokens: 150,
      cached_tokens: 84,
      reasoning_tokens: 34,
      cost_usd: 0.05678,
    },
    items: [
      { id: 'i1', kind: 'reasoning', text: 'think [truncated]', truncated: true },
      { id: 'i2', kind: 'system', text: 'sys trunc [truncated]', truncated: true },
      { id: 'i3', kind: 'display', text: 'disp trunc [truncated]', truncated: true },
      {
        id: 'i4',
        kind: 'tool',
        call_id: 'c1',
        name: 'big_args_tool',
        args: 'long [truncated]',
        status: 'ok',
        detail: 'ok detail',
        truncated: true,
      },
      {
        id: 'i5',
        kind: 'tool',
        call_id: 'c2',
        name: 'big_detail_tool',
        args: '{}',
        status: 'error',
        detail: 'err [truncated]',
        truncated: true,
      },
      { id: 'i6', kind: 'content', text: 'answer [truncated]', truncated: true },
    ],
  };

  const srv = await createMockServer({
    onEvents(req, res) {
      res.writeHead(200, { 'Content-Type': 'text/event-stream; charset=utf-8' });
      if (mode === 'snapshot') {
        res.write(
          sseFrame('ep:20', 'snapshot', {
            version: 1,
            epoch: 'ep',
            cursor: 'ep:20',
            running: false,
            omitted: 3,
            first_turn: 'ep:t3',
            turns: [expectedSnapshotTurn],
          })
        );
        return;
      }
      streamRes = res;
      res.write(
        sseFrame('ep:1', 'snapshot', {
          version: 1,
          epoch: 'ep',
          cursor: 'ep:1',
          running: false,
          omitted: 0,
          first_turn: 'ep:t1',
          turns: [
            { id: 'ep:t1', prompt: 'older1', status: 'ok', in_context: true, truncated: false, items: [] },
            { id: 'ep:t2', prompt: 'older2', status: 'ok', in_context: true, truncated: false, items: [] },
          ],
        })
      );
    },
  });

  const sess = await openTrackedPage(browser, srv.url);
  try {
    await sess.page.waitForFunction(() => document.querySelectorAll('.turn').length === 2);

    // Malformed JSON ignored safely.
    streamRes.write('id: ep:2\nevent: content\ndata: {not-valid-json\n\n');

    // Trim singular (1 older turn omitted).
    streamRes.write(sseFrame('ep:3', 'trim', { first_turn: 'ep:t2', omitted: 1 }));
    await sess.page.waitForFunction(
      () => document.getElementById('banner').textContent === '1 older turn omitted from view'
    );
    assert.equal(await sess.page.locator('.turn').count(), 1);

    // Trim with unknown first_turn clears turns & shows plural.
    streamRes.write(sseFrame('ep:4', 'trim', { first_turn: 'ep:t999', omitted: 3 }));
    await sess.page.waitForFunction(
      () => document.getElementById('banner').textContent === '3 older turns omitted from view'
    );
    assert.equal(await sess.page.locator('.turn').count(), 0);

    // Live full turn with every event kind and truncated flag!
    streamRes.write(sseFrame('ep:5', 'turnStart', { turn: 'ep:t3', prompt: 'full turn' }));
    streamRes.write(sseFrame('ep:6', 'reasoning', { turn: 'ep:t3', item: 'i1', delta: 'think', truncated: false }));
    streamRes.write(sseFrame('ep:7', 'reasoning', { turn: 'ep:t3', item: 'i1', delta: ' [truncated]', truncated: true }));
    streamRes.write(sseFrame('ep:8', 'system', { turn: 'ep:t3', item: 'i2', text: 'sys trunc [truncated]', truncated: true }));
    streamRes.write(sseFrame('ep:9', 'display', { turn: 'ep:t3', item: 'i3', text: 'disp trunc [truncated]', truncated: true }));
    streamRes.write(
      sseFrame('ep:10', 'toolStart', {
        turn: 'ep:t3',
        item: 'i4',
        call_id: 'c1',
        name: 'big_args_tool',
        args: 'long [truncated]',
        truncated: true,
      })
    );
    // toolEnd omits truncated (false) — JS must preserve truncated=true from toolStart!
    streamRes.write(
      sseFrame('ep:11', 'toolEnd', {
        turn: 'ep:t3',
        item: 'i4',
        call_id: 'c1',
        name: 'big_args_tool',
        status: 'ok',
        detail: 'ok detail',
      })
    );
    streamRes.write(
      sseFrame('ep:12', 'toolStart', {
        turn: 'ep:t3',
        item: 'i5',
        call_id: 'c2',
        name: 'big_detail_tool',
        args: '{}',
      })
    );
    // toolEnd sets truncated=true!
    streamRes.write(
      sseFrame('ep:13', 'toolEnd', {
        turn: 'ep:t3',
        item: 'i5',
        call_id: 'c2',
        name: 'big_detail_tool',
        status: 'error',
        detail: 'err [truncated]',
        truncated: true,
      })
    );
    streamRes.write(sseFrame('ep:14', 'content', { turn: 'ep:t3', item: 'i6', delta: 'answer [truncated]', truncated: true }));
    streamRes.write(
      sseFrame('ep:15', 'turnEnd', {
        turn: 'ep:t3',
        status: 'failed',
        error: 'boom error',
        in_context: false,
        usage: expectedSnapshotTurn.usage,
        session_usage: expectedSnapshotTurn.session_usage,
        truncated: true,
      })
    );

    await sess.page.waitForFunction(() => document.querySelector('.badge-failed') !== null);

    const captureTranscript = () =>
      sess.page.evaluate(() => ({
        banner: document.getElementById('banner').textContent,
        html: document.getElementById('transcript').innerHTML,
        labels: [...document.querySelectorAll('.item-label')].map((n) => n.textContent),
        badges: [...document.querySelectorAll('.badge')].map((n) => n.textContent),
        hasNotInCtxClass: document.querySelector('.turn').classList.contains('turn-not-in-context'),
        foot: document.querySelector('.turn-foot').textContent,
      }));

    const liveRendered = await captureTranscript();
    assert.equal(liveRendered.hasNotInCtxClass, true);
    assert.ok(liveRendered.badges.includes('failed'));
    assert.ok(liveRendered.badges.includes('not in context'));
    assert.ok(liveRendered.badges.includes('turn truncated'));
    assert.deepEqual(liveRendered.labels, [
      'reasoning (truncated)',
      'system (truncated)',
      'display (truncated)',
      'tool: c1 big_args_tool [ok] (truncated)',
      'tool: c2 big_detail_tool [error] (truncated)',
      'content (truncated)',
    ]);
    assert.match(liveRendered.foot, /error: boom error/);
    assert.match(liveRendered.foot, /100 in \/ 50 out \(42 cached\) \(17 reasoning\) \$0\.01234/);
    assert.match(liveRendered.foot, /300 in \/ 150 out \(84 cached\) \(34 reasoning\) \$0\.05678/);

    // Reload in snapshot mode and assert DOM matches live rendering 100%!
    mode = 'snapshot';
    await sess.page.reload({ waitUntil: 'domcontentloaded' });
    await sess.page.waitForFunction(() => document.querySelector('.badge-failed') !== null);
    const snapRendered = await captureTranscript();
    assert.deepEqual(liveRendered, snapRendered, 'live SSE rendering must match snapshot rendering exactly');
    await sess.assertNoErrors();
  } finally {
    await sess.close();
    await srv.close();
  }
});

// 4. Auth & token flow
test('4. Auth & token flow: 401 on /events, login + sessionStorage + Bearer header, 401 on /message preserves draft, 401 on /cancel, no-auth mode', async (browser) => {
  let validToken = 'secret-token-1';
  let forceMsg401 = false;
  let forceCancel401 = false;
  const seenAuthHeaders = [];
  const seenQueryTokens = [];
  let activeStream = null;

  const srv = await createMockServer({
    onEvents(req, res, url) {
      if (url.searchParams.has('token')) seenQueryTokens.push(url.searchParams.get('token'));
      const auth = req.headers['authorization'] || '';
      seenAuthHeaders.push({ path: '/events', auth });
      if (validToken && auth !== `Bearer ${validToken}`) {
        res.writeHead(401, { 'Content-Type': 'application/json', 'WWW-Authenticate': 'Bearer' });
        res.end(JSON.stringify({ error: 'unauthorized' }));
        return;
      }
      activeStream = res;
      res.writeHead(200, { 'Content-Type': 'text/event-stream; charset=utf-8' });
      res.write(
        sseFrame('ep:1', 'snapshot', {
          version: 1,
          epoch: 'ep',
          cursor: 'ep:1',
          running: false,
          omitted: 0,
          first_turn: 'ep:t1',
          turns: [{ id: 'ep:t1', prompt: 'existing', status: 'ok', in_context: true, truncated: false, items: [] }],
        })
      );
    },
    onMessage(req, res) {
      const auth = req.headers['authorization'] || '';
      seenAuthHeaders.push({ path: '/message', auth });
      if (forceMsg401 || (validToken && auth !== `Bearer ${validToken}`)) {
        res.writeHead(401, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ error: 'unauthorized' }));
        return;
      }
      res.writeHead(202, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ turn: 'ep:t2' }));
    },
    onCancel(req, res) {
      const auth = req.headers['authorization'] || '';
      seenAuthHeaders.push({ path: '/cancel', auth });
      if (forceCancel401 || (validToken && auth !== `Bearer ${validToken}`)) {
        res.writeHead(401, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ error: 'unauthorized' }));
        return;
      }
      res.writeHead(202, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ turn: 'ep:t2' }));
    },
  });

  const sess = await openTrackedPage(browser, srv.url);
  try {
    // Initial 401 shows #auth-box, clears transcript, disables send.
    await sess.page.waitForFunction(() => !document.getElementById('auth-box').classList.contains('hidden'));
    assert.equal(await sess.page.locator('#status').textContent(), 'auth required');
    assert.equal(await sess.page.locator('.turn').count(), 0);
    assert.equal(await sess.page.locator('#send-btn').isDisabled(), true);

    // Login via #auth-form stores token in sessionStorage, clears #token-input, sends Bearer header.
    await sess.page.fill('#token-input', validToken);
    await sess.page.click('#auth-form button[type="submit"]');
    await sess.page.waitForFunction(() => document.getElementById('status').textContent === 'connected');
    assert.equal(await sess.page.locator('#auth-box').evaluate((el) => el.classList.contains('hidden')), true);
    assert.equal(await sess.page.locator('#token-input').inputValue(), '');
    const stored = await sess.page.evaluate(() => sessionStorage.getItem('nemo_remote_token'));
    assert.equal(stored, validToken);
    assert.equal(await sess.page.locator('.turn').count(), 1);
    assert.equal(seenQueryTokens.length, 0, 'token must never be passed as query param');

    // 401 on POST /message prompts for token while PRESERVING draft in #prompt-input!
    forceMsg401 = true;
    await sess.page.fill('#prompt-input', 'precious unsent draft');
    await sess.page.click('#send-btn');
    await sess.page.waitForFunction(() => !document.getElementById('auth-box').classList.contains('hidden'));
    assert.equal(await sess.page.locator('#prompt-input').inputValue(), 'precious unsent draft');
    assert.equal(await sess.page.locator('.turn').count(), 0, 'transcript cleared on 401');
    assert.equal(await sess.page.evaluate(() => sessionStorage.getItem('nemo_remote_token')), null);

    // Re-authenticate with rotated token, start a running turn, trigger 401 on POST /cancel.
    forceMsg401 = false;
    validToken = 'secret-token-2';
    await sess.page.fill('#token-input', validToken);
    await sess.page.click('#auth-form button[type="submit"]');
    await sess.page.waitForFunction(() => document.getElementById('status').textContent === 'connected');

    activeStream.write(sseFrame('ep:2', 'turnStart', { turn: 'ep:t2', prompt: 'running' }));
    await sess.page.waitForFunction(() => !document.getElementById('cancel-btn').classList.contains('hidden'));

    forceCancel401 = true;
    await sess.page.click('#cancel-btn');
    await sess.page.waitForFunction(() => !document.getElementById('auth-box').classList.contains('hidden'));
    assert.equal(await sess.page.locator('.turn').count(), 0);

    // Verify Bearer header was used on /events, /message, /cancel.
    assert.ok(seenAuthHeaders.some((h) => h.path === '/events' && h.auth === 'Bearer secret-token-1'));
    assert.ok(seenAuthHeaders.some((h) => h.path === '/message' && h.auth === 'Bearer secret-token-1'));
    assert.ok(seenAuthHeaders.some((h) => h.path === '/cancel' && h.auth === 'Bearer secret-token-2'));

    // -no-auth mode: server requires no token; reload fresh context connects immediately.
    validToken = '';
    forceCancel401 = false;
    const noAuthSess = await openTrackedPage(browser, srv.url);
    try {
      await noAuthSess.page.waitForFunction(() => document.getElementById('status').textContent === 'connected');
      assert.equal(await noAuthSess.page.locator('#auth-box').evaluate((el) => el.classList.contains('hidden')), true);
      assert.equal(await noAuthSess.page.locator('#send-btn').isDisabled(), false);
      await noAuthSess.assertNoErrors();
    } finally {
      await noAuthSess.close();
    }

    await sess.assertNoErrors({ allowHttpErrors: true });
  } finally {
    await sess.close();
    await srv.close();
  }
});

// 5. Form UX & cancel
test('5. Form UX & cancel: blank ignored, 202 clears, 409/400/503 preserve draft, Enter/Shift+Enter/IME, cancel sends {turn} & handles errors', async (browser) => {
  const messages = [];
  const cancels = [];
  let nextMsgStatus = 202;
  let nextMsgErr = '';
  let nextCancelStatus = 202;
  let streamRes = null;

  const srv = await createMockServer({
    onEvents(req, res) {
      streamRes = res;
      res.writeHead(200, { 'Content-Type': 'text/event-stream; charset=utf-8' });
      res.write(
        sseFrame('ep:0', 'snapshot', {
          version: 1,
          epoch: 'ep',
          cursor: 'ep:0',
          running: false,
          omitted: 0,
          first_turn: '',
          turns: [],
        })
      );
    },
    onMessage(req, res, body) {
      messages.push(JSON.parse(body));
      if (nextMsgStatus !== 202) {
        res.writeHead(nextMsgStatus, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ error: nextMsgErr }));
        return;
      }
      res.writeHead(202, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ turn: 'ep:t1' }));
    },
    onCancel(req, res, body) {
      cancels.push(JSON.parse(body));
      if (nextCancelStatus !== 202) {
        res.writeHead(nextCancelStatus, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ error: 'turn is not active' }));
        return;
      }
      res.writeHead(202, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ turn: 'ep:t1' }));
    },
  });

  const sess = await openTrackedPage(browser, srv.url);
  try {
    await sess.page.waitForFunction(() => document.getElementById('status').textContent === 'connected');

    // Blank / whitespace submit ignored.
    await sess.page.fill('#prompt-input', '   \n\t  ');
    await sess.page.click('#send-btn');
    await sess.page.waitForTimeout(100);
    assert.equal(messages.length, 0);

    // 409, 400, 503 preserve draft and show error.
    for (const [status, msg] of [
      [409, 'a turn is already running'],
      [400, 'prompt is empty'],
      [503, 'server is shutting down'],
    ]) {
      nextMsgStatus = status;
      nextMsgErr = msg;
      await sess.page.fill('#prompt-input', `draft-${status}`);
      await sess.page.click('#send-btn');
      await sess.page.waitForFunction((m) => document.getElementById('form-error').textContent === m, msg);
      assert.equal(await sess.page.locator('#prompt-input').inputValue(), `draft-${status}`);
      assert.equal(await sess.page.locator('#send-btn').isDisabled(), false);
    }

    // Shift+Enter inserts newline without submitting.
    nextMsgStatus = 202;
    await sess.page.fill('#prompt-input', 'line1');
    await sess.page.focus('#prompt-input');
    await sess.page.keyboard.press('Shift+Enter');
    await sess.page.keyboard.type('line2');
    assert.equal(await sess.page.locator('#prompt-input').inputValue(), 'line1\nline2');
    assert.equal(messages.length, 3); // only the 3 error attempts so far

    // IME composition (isComposing: true) Enter does NOT submit.
    await sess.page.evaluate(() => {
      const ev = new KeyboardEvent('keydown', { key: 'Enter', isComposing: true, bubbles: true, cancelable: true });
      document.getElementById('prompt-input').dispatchEvent(ev);
    });
    await sess.page.waitForTimeout(80);
    assert.equal(messages.length, 3);

    // Plain Enter submits and clears input on 202.
    await sess.page.keyboard.press('Enter');
    await sess.page.waitForFunction(() => document.getElementById('prompt-input').value === '');
    assert.equal(messages.length, 4);
    assert.equal(messages[3].prompt, 'line1\nline2');

    // Emit running turn -> cancel button appears; click sends {turn}.
    streamRes.write(sseFrame('ep:1', 'turnStart', { turn: 'ep:t9', prompt: 'line1\nline2' }));
    await sess.page.waitForFunction(() => !document.getElementById('cancel-btn').classList.contains('hidden'));
    assert.equal(await sess.page.locator('#send-btn').isDisabled(), true);

    await sess.page.click('#cancel-btn');
    await sess.page.waitForTimeout(80);
    assert.deepEqual(cancels, [{ turn: 'ep:t9' }]);

    // Cancel error shows in #form-error.
    nextCancelStatus = 409;
    await sess.page.click('#cancel-btn');
    await sess.page.waitForFunction(
      () => document.getElementById('form-error').textContent === 'turn is not active'
    );

    await sess.assertNoErrors({ allowHttpErrors: true });
  } finally {
    await sess.close();
    await srv.close();
  }
});

// 6. XSS safety & layout (auto-scroll + growInput)
test('6. XSS safety across all fields, auto-scroll sticky/non-hijack, and growInput resize/reset', async (browser) => {
  const xss = '<script>window.__xss=1</script><img src=x onerror="window.__xss=2">';
  let streamRes = null;

  const srv = await createMockServer({
    onEvents(req, res) {
      streamRes = res;
      res.writeHead(200, { 'Content-Type': 'text/event-stream; charset=utf-8' });
      res.write(
        sseFrame('ep:0', 'snapshot', {
          version: 1,
          epoch: 'ep',
          cursor: 'ep:0',
          running: false,
          omitted: 0,
          first_turn: '',
          turns: [],
        })
      );
    },
    onMessage(req, res) {
      res.writeHead(202, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ turn: 'ep:t-ok' }));
    },
  });

  const sess = await openTrackedPage(browser, srv.url);
  try {
    await sess.page.waitForFunction(() => document.getElementById('status').textContent === 'connected');

    // Inject XSS payload into EVERY field of a turn!
    streamRes.write(sseFrame('ep:1', 'turnStart', { turn: 'ep:t1', prompt: 'P:' + xss }));
    streamRes.write(sseFrame('ep:2', 'reasoning', { turn: 'ep:t1', item: 'i1', delta: 'R:' + xss, truncated: false }));
    streamRes.write(sseFrame('ep:3', 'content', { turn: 'ep:t1', item: 'i2', delta: 'C:' + xss, truncated: false }));
    streamRes.write(sseFrame('ep:4', 'system', { turn: 'ep:t1', item: 'i3', text: 'S:' + xss }));
    streamRes.write(sseFrame('ep:5', 'display', { turn: 'ep:t1', item: 'i4', text: 'D:' + xss }));
    streamRes.write(
      sseFrame('ep:6', 'toolStart', {
        turn: 'ep:t1',
        item: 'i5',
        call_id: 'CID:' + xss,
        name: 'TNAME:' + xss,
        args: 'ARGS:' + xss,
      })
    );
    streamRes.write(
      sseFrame('ep:7', 'toolEnd', {
        turn: 'ep:t1',
        item: 'i5',
        call_id: 'CID:' + xss,
        name: 'TNAME:' + xss,
        status: 'error',
        detail: 'DETAIL:' + xss,
      })
    );
    streamRes.write(
      sseFrame('ep:8', 'turnEnd', {
        turn: 'ep:t1',
        status: 'failed',
        error: 'ERR:' + xss,
        in_context: false,
        usage: { prompt_tokens: 1, completion_tokens: 1, cached_tokens: 0, reasoning_tokens: 0, cost_usd: 0 },
        session_usage: { prompt_tokens: 1, completion_tokens: 1, cached_tokens: 0, reasoning_tokens: 0, cost_usd: 0 },
        truncated: false,
      })
    );

    await sess.page.waitForFunction(() => document.querySelector('.turn-error') !== null);

    const xssCheck = await sess.page.evaluate((payload) => {
      const tr = document.getElementById('transcript');
      return {
        xssGlobal: window.__xss,
        scriptCount: tr.querySelectorAll('script').length,
        imgCount: tr.querySelectorAll('img').length,
        text: tr.textContent,
        hasAll: ['P:', 'R:', 'C:', 'S:', 'D:', 'CID:', 'TNAME:', 'ARGS:', 'DETAIL:', 'ERR:'].every((p) =>
          tr.textContent.includes(p + payload)
        ),
      };
    }, xss);
    assert.equal(xssCheck.xssGlobal, undefined, 'XSS payload must not execute');
    assert.equal(xssCheck.scriptCount, 0, 'no <script> elements in transcript');
    assert.equal(xssCheck.imgCount, 0, 'no <img> elements in transcript');
    assert.equal(xssCheck.hasAll, true, 'all fields must render XSS payload verbatim as text');

    // Auto-scroll: flood enough turns to overflow transcript.
    for (let i = 2; i <= 15; i++) {
      streamRes.write(sseFrame(`ep:${10 + i}`, 'turnStart', { turn: `ep:t${i}`, prompt: `Turn ${i}\n\n\n\n` }));
      streamRes.write(
        sseFrame(`ep:${30 + i}`, 'turnEnd', {
          turn: `ep:t${i}`,
          status: 'ok',
          in_context: true,
          usage: { prompt_tokens: 1, completion_tokens: 1, cached_tokens: 0, reasoning_tokens: 0, cost_usd: 0 },
          session_usage: { prompt_tokens: i, completion_tokens: i, cached_tokens: 0, reasoning_tokens: 0, cost_usd: 0 },
          truncated: false,
        })
      );
    }
    await sess.page.waitForFunction(() => document.querySelectorAll('.turn').length === 15);

    // Near bottom -> sticks to bottom.
    const bottomScroll = await sess.page.evaluate(() => {
      const el = document.getElementById('transcript');
      return {
        overflowing: el.scrollHeight > el.clientHeight + 100,
        distFromBottom: el.scrollHeight - el.scrollTop - el.clientHeight,
      };
    });
    assert.equal(bottomScroll.overflowing, true, 'transcript should overflow for scroll test');
    assert.ok(bottomScroll.distFromBottom < 4, `expected sticky bottom, dist=${bottomScroll.distFromBottom}`);

    // Scroll up to top; emitting a new turn must NOT hijack scrollTop back to bottom!
    await sess.page.evaluate(() => {
      document.getElementById('transcript').scrollTop = 0;
    });
    streamRes.write(sseFrame('ep:99', 'turnStart', { turn: 'ep:t16', prompt: 'Turn 16' }));
    streamRes.write(
      sseFrame('ep:100', 'turnEnd', {
        turn: 'ep:t16',
        status: 'ok',
        in_context: true,
        usage: { prompt_tokens: 1, completion_tokens: 1, cached_tokens: 0, reasoning_tokens: 0, cost_usd: 0 },
        session_usage: { prompt_tokens: 16, completion_tokens: 16, cached_tokens: 0, reasoning_tokens: 0, cost_usd: 0 },
        truncated: false,
      })
    );
    await sess.page.waitForFunction(() => document.querySelectorAll('.turn').length === 16);
    const scrollAfterUpdate = await sess.page.evaluate(() => document.getElementById('transcript').scrollTop);
    assert.equal(scrollAfterUpdate, 0, 'scroll position must not be hijacked when user scrolled up');

    // growInput: grows on multi-line input and resets on submit (202).
    const initialHeight = await sess.page.locator('#prompt-input').evaluate((el) => el.getBoundingClientRect().height);
    await sess.page.fill('#prompt-input', 'a\nb\nc\nd\ne');
    const grownHeight = await sess.page.locator('#prompt-input').evaluate((el) => el.getBoundingClientRect().height);
    assert.ok(grownHeight > initialHeight + 20, `expected textarea to grow: ${initialHeight} -> ${grownHeight}`);

    await sess.page.click('#send-btn');
    await sess.page.waitForFunction(() => document.getElementById('prompt-input').value === '');
    const resetHeight = await sess.page.locator('#prompt-input').evaluate((el) => el.getBoundingClientRect().height);
    assert.ok(resetHeight <= initialHeight + 2, `expected textarea height to reset: ${resetHeight} vs ${initialHeight}`);

    await sess.assertNoErrors();
  } finally {
    await sess.close();
    await srv.close();
  }
});

// 7. Large paste attachments: inline threshold, upload/remove pills, send lock, retryable errors, 401/restart handling
test('7. Large paste attachments: threshold, upload/X remove, send lock, retry, 401/epoch preservation & restart clear', async (browser) => {
  const uploads = [];
  const deletes = [];
  const messages = [];
  let nextAttID = 0;
  let nextSeq = 0;
  let currentEpoch = 'ep1';
  let requiredToken = '';
  let nextUploadStatus = 201;
  let nextUploadError = '';
  let holdNextUpload = null;
  let nextMsgStatus = 202;
  let nextMsgErr = '';
  let streamRes = null;

  function emitTurnCycle(turnID, prompt) {
    streamRes.write(sseFrame(`${currentEpoch}:${++nextSeq}`, 'turnStart', { turn: turnID, prompt }));
    streamRes.write(
      sseFrame(`${currentEpoch}:${++nextSeq}`, 'turnEnd', {
        turn: turnID,
        status: 'ok',
        in_context: true,
        usage: { prompt_tokens: 1, completion_tokens: 1, cached_tokens: 0, reasoning_tokens: 0, cost_usd: 0 },
        session_usage: { prompt_tokens: 1, completion_tokens: 1, cached_tokens: 0, reasoning_tokens: 0, cost_usd: 0 },
        truncated: false,
      })
    );
  }

  const srv = await createMockServer({
    onEvents(req, res) {
      if (requiredToken && req.headers['authorization'] !== 'Bearer ' + requiredToken) {
        res.writeHead(401, { 'Content-Type': 'application/json', 'WWW-Authenticate': 'Bearer' });
        res.end(JSON.stringify({ error: 'unauthorized' }));
        return;
      }
      streamRes = res;
      res.writeHead(200, { 'Content-Type': 'text/event-stream; charset=utf-8' });
      res.write(
        sseFrame(`${currentEpoch}:${nextSeq}`, 'snapshot', {
          version: 1,
          epoch: currentEpoch,
          cursor: `${currentEpoch}:${nextSeq}`,
          running: false,
          omitted: 0,
          first_turn: '',
          turns: [],
        })
      );
    },
    async onUploadAttachment(req, res, body) {
      uploads.push({
        ct: req.headers['content-type'],
        body,
      });
      if (holdNextUpload) {
        const waiter = holdNextUpload;
        holdNextUpload = null;
        await waiter;
      }
      if (nextUploadStatus !== 201) {
        res.writeHead(nextUploadStatus, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ error: nextUploadError }));
        return;
      }
      const id = 'att-' + ++nextAttID;
      res.writeHead(201, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify({
          id,
          lines: body.split('\n').length,
          bytes: Buffer.byteLength(body, 'utf8'),
        })
      );
    },
    onDeleteAttachment(req, res, id) {
      deletes.push(id);
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ id }));
    },
    onMessage(req, res, body) {
      messages.push(JSON.parse(body));
      if (nextMsgStatus !== 202) {
        res.writeHead(nextMsgStatus, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ error: nextMsgErr }));
        return;
      }
      res.writeHead(202, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ turn: `${currentEpoch}:t${messages.length}` }));
    },
  });

  async function dispatchPaste(page, text) {
    return page.evaluate((pasteText) => {
      const el = document.getElementById('prompt-input');
      el.focus();
      const dt = new DataTransfer();
      dt.setData('text/plain', pasteText);
      const ev = new ClipboardEvent('paste', {
        clipboardData: dt,
        bubbles: true,
        cancelable: true,
      });
      const notCancelled = el.dispatchEvent(ev);
      if (notCancelled) {
        // Simulate browser default paste insertion when not preventDefault'd.
        el.value += pasteText;
        el.dispatchEvent(new Event('input', { bubbles: true }));
      }
      return { defaultPrevented: ev.defaultPrevented };
    }, text);
  }

  const sess = await openTrackedPage(browser, srv.url);
  try {
    await sess.page.waitForFunction(() => document.getElementById('status').textContent === 'connected');
    assert.equal(await sess.page.locator('#attachments').getAttribute('role'), 'list');

    // Exact boundary (512 lines, <= 64 KiB) pastes inline; no attachment created.
    const boundaryText = Array.from({ length: 512 }, (_, i) => 'l' + i).join('\n');
    const rInline = await dispatchPaste(sess.page, boundaryText);
    assert.equal(rInline.defaultPrevented, false, '512-line paste should stay inline');
    assert.equal(uploads.length, 0);
    assert.equal(await sess.page.locator('#attachments').evaluate((e) => e.classList.contains('hidden')), true);
    await sess.page.fill('#prompt-input', '');

    // Client-side > 16 MiB paste is rejected locally without hitting POST /attachments.
    const tooHuge = 'a'.repeat(16 * 1024 * 1024 + 10);
    const rTooHuge = await dispatchPaste(sess.page, tooHuge);
    assert.equal(rTooHuge.defaultPrevented, true, '>16 MiB paste must be intercepted');
    assert.equal(uploads.length, 0, '>16 MiB paste must not upload');
    assert.match(await sess.page.locator('#form-error').textContent(), /maximum attachment size/i);

    // > 512 lines (with CRLF) is intercepted, normalized to LF, NOT inserted inline, uploaded as attachment.
    const bigLinesCRLF = Array.from({ length: 513 }, (_, i) => 'row-' + i).join('\r\n');
    const rBigLines = await dispatchPaste(sess.page, bigLinesCRLF);
    assert.equal(rBigLines.defaultPrevented, true, '>512-line paste must be intercepted');
    assert.equal(await sess.page.locator('#prompt-input').inputValue(), '', 'textarea must stay empty');
    await sess.page.waitForFunction(() => document.querySelectorAll('#attachments .attachment:not(.attachment-uploading)').length === 1);
    assert.equal(await sess.page.locator('#attachments .attachment').first().getAttribute('role'), 'listitem');
    assert.equal(uploads.length, 1);
    assert.match(uploads[0].ct, /^text\/plain/);
    assert.equal(uploads[0].body.includes('\r'), false, 'CRLF must be normalized to LF');
    assert.equal(uploads[0].body.split('\n').length, 513);

    // > 64 KiB single line is also intercepted as a second attachment.
    const bigBytes = 'x'.repeat(64 * 1024 + 10);
    const rBigBytes = await dispatchPaste(sess.page, bigBytes);
    assert.equal(rBigBytes.defaultPrevented, true, '>64 KiB paste must be intercepted');
    await sess.page.waitForFunction(() => document.querySelectorAll('#attachments .attachment:not(.attachment-uploading)').length === 2);
    assert.equal(uploads.length, 2);

    // Clicking X on first attachment removes it from UI and sends DELETE /attachments/att-1.
    await sess.page.locator('#attachments .attachment').first().locator('.attachment-remove').click();
    await sess.page.waitForFunction(() => document.querySelectorAll('#attachments .attachment').length === 1);
    await sess.page.waitForTimeout(50);
    assert.deepEqual(deletes, ['att-1']);

    // 409 error on POST /message preserves both draft text and remaining attachment!
    nextMsgStatus = 409;
    nextMsgErr = 'a turn is already running';
    await sess.page.fill('#prompt-input', 'check this');
    await sess.page.click('#send-btn');
    await sess.page.waitForFunction(() => document.getElementById('form-error').textContent === 'a turn is already running');
    assert.equal(await sess.page.locator('#prompt-input').inputValue(), 'check this');
    assert.equal(await sess.page.locator('#attachments .attachment').count(), 1);

    // Successful submit sends prompt + remaining attachment ID, clears composer,
    // AND keeps Send disabled until SSE delivers turnStart/turnEnd!
    nextMsgStatus = 202;
    await sess.page.click('#send-btn');
    await sess.page.waitForFunction(
      () =>
        document.getElementById('prompt-input').value === '' &&
        document.getElementById('attachments').classList.contains('hidden')
    );
    assert.equal(await sess.page.locator('#send-btn').isDisabled(), true, 'Send must remain disabled after 202 until SSE turn completes');
    assert.deepEqual(messages[messages.length - 1], {
      prompt: 'check this',
      attachments: ['att-2'],
    });
    emitTurnCycle('ep1:t2', 'check this');
    await sess.page.waitForFunction(() => !document.getElementById('send-btn').disabled);

    // Attachment-only submit (empty textarea) works via Enter key.
    await dispatchPaste(sess.page, bigBytes);
    await sess.page.waitForFunction(() => document.querySelectorAll('#attachments .attachment:not(.attachment-uploading)').length === 1);
    await sess.page.focus('#prompt-input');
    await sess.page.keyboard.press('Enter');
    await sess.page.waitForFunction(() => document.getElementById('attachments').classList.contains('hidden'));
    assert.deepEqual(messages[messages.length - 1], {
      prompt: '',
      attachments: ['att-3'],
    });
    emitTurnCycle('ep1:t3', '[pasted]');
    await sess.page.waitForFunction(() => !document.getElementById('send-btn').disabled);

    // Server 413 drops pill permanently and shows server error.
    nextUploadStatus = 413;
    nextUploadError = 'attachment too large';
    await dispatchPaste(sess.page, bigBytes);
    await sess.page.waitForFunction(() => document.getElementById('form-error').textContent === 'attachment too large');
    assert.equal(await sess.page.locator('#attachments .attachment').count(), 0);

    // Retryable 429 keeps failed pill with retained text + Retry button, disabling Send until retried.
    nextUploadStatus = 429;
    nextUploadError = 'pending attachment limit reached';
    await dispatchPaste(sess.page, bigBytes);
    await sess.page.waitForFunction(() => document.querySelectorAll('#attachments .attachment-failed').length === 1);
    assert.equal(await sess.page.locator('#send-btn').isDisabled(), true, 'Send must be disabled while a failed attachment exists');
    nextUploadStatus = 201;
    await sess.page.locator('#attachments .attachment-retry').click();
    await sess.page.waitForFunction(() => document.querySelectorAll('#attachments .attachment:not(.attachment-uploading):not(.attachment-failed)').length === 1);
    assert.equal(await sess.page.locator('#send-btn').isDisabled(), false, 'Send must re-enable after retry succeeds');
    // Remove retried attachment to clean slate.
    await sess.page.locator('#attachments .attachment-remove').click();
    await sess.page.waitForFunction(() => document.querySelectorAll('#attachments .attachment').length === 0);

    // Removing an in-flight upload disables Send while uploading, aborts cleanly, and re-enables Send.
    let releaseUpload;
    holdNextUpload = new Promise((resolve) => {
      releaseUpload = resolve;
    });
    await dispatchPaste(sess.page, bigBytes);
    await sess.page.waitForFunction(() => document.querySelectorAll('#attachments .attachment-uploading').length === 1);
    assert.equal(await sess.page.locator('#send-btn').isDisabled(), true, 'Send must be disabled while uploading');
    await sess.page.locator('#attachments .attachment-remove').click();
    assert.equal(await sess.page.locator('#attachments .attachment').count(), 0);
    assert.equal(await sess.page.locator('#send-btn').isDisabled(), false, 'Send must re-enable after cancelling upload');
    releaseUpload();
    await sess.page.waitForTimeout(80);

    // 401 on POST /message preserves pending attachment on SAME server epoch across re-auth!
    await dispatchPaste(sess.page, bigBytes);
    await sess.page.waitForFunction(() => document.querySelectorAll('#attachments .attachment:not(.attachment-uploading)').length === 1);
    requiredToken = 'tok-same-epoch';
    nextMsgStatus = 401;
    await sess.page.fill('#prompt-input', 'keep me');
    await sess.page.click('#send-btn');
    await sess.page.waitForFunction(() => !document.getElementById('auth-box').classList.contains('hidden'));
    assert.equal(await sess.page.locator('#attachments .attachment').count(), 1, 'attachment must be preserved during 401 re-auth');
    await sess.page.fill('#token-input', 'tok-same-epoch');
    await sess.page.click('#auth-form button[type="submit"]');
    await sess.page.waitForFunction(() => document.getElementById('status').textContent === 'connected');
    assert.equal(await sess.page.locator('#attachments .attachment').count(), 1, 'attachment must survive same-epoch re-auth');
    assert.equal(await sess.page.locator('#prompt-input').inputValue(), 'keep me');
    nextMsgStatus = 202;

    // Server restart (snapshot with new epoch) clears stale pending attachments.
    currentEpoch = 'ep2';
    streamRes.write(
      sseFrame('ep2:0', 'snapshot', {
        version: 1,
        epoch: 'ep2',
        cursor: 'ep2:0',
        running: false,
        omitted: 0,
        first_turn: '',
        turns: [],
      })
    );
    await sess.page.waitForFunction(
      () =>
        document.getElementById('attachments').classList.contains('hidden') &&
        document.getElementById('form-error').textContent.includes('Server restarted')
    );

    await sess.assertNoErrors({ allowedHttpStatuses: [401, 409, 413, 429] });
  } finally {
    await sess.close();
    await srv.close();
  }
});

// 8. Image paste, drag & drop, file picker (PDF/XLSX/CSV/SVG/binary), and browser-side resize + WebP conversion
test('8. Image paste, drag & drop, file picker (PDF/XLSX/CSV/SVG), and browser resize to <=2000px WebP', async (browser) => {
  const uploads = [];
  const deletes = [];
  const messages = [];
  let nextAttID = 0;
  let nextSeq = 0;
  let streamRes = null;

  const srv = await createMockServer({
    onEvents(req, res) {
      streamRes = res;
      res.writeHead(200, { 'Content-Type': 'text/event-stream; charset=utf-8' });
      res.write(
        sseFrame('ep1:0', 'snapshot', {
          version: 1,
          epoch: 'ep1',
          cursor: 'ep1:0',
          running: false,
          omitted: 0,
          first_turn: '',
          turns: [],
        })
      );
    },
    onUploadAttachment(req, res, body, url, buf) {
      const ct = req.headers['content-type'] || '';
      const rawName = req.headers['x-filename'] || '';
      const name = rawName ? decodeURIComponent(rawName) : '';
      uploads.push({ ct, name, buf });
      const id = 'img-att-' + ++nextAttID;
      const isImage = ct.startsWith('image/');
      const isText = ct.startsWith('text/');
      res.writeHead(201, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify({
          id,
          kind: isImage ? 'image' : isText ? 'text' : 'file',
          media_type: ct.split(';')[0],
          name,
          lines: isText ? buf.toString('utf8').split('\n').length : 0,
          bytes: buf.length,
        })
      );
    },
    onDeleteAttachment(req, res, id) {
      deletes.push(id);
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ id }));
    },
    onMessage(req, res, body) {
      messages.push(JSON.parse(body));
      res.writeHead(202, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ turn: 'ep1:t1' }));
    },
  });

  const sess = await openTrackedPage(browser, srv.url);
  try {
    await sess.page.waitForFunction(() => document.getElementById('status').textContent === 'connected');
    assert.equal(await sess.page.locator('#attach-btn').count(), 1);
    assert.equal(await sess.page.locator('#attach-btn').isDisabled(), false);

    // 1) Paste an oversized 2400x1200 PNG -> browser resizes to 2000x1000 & converts to WebP!
    await sess.page.evaluate(async () => {
      const c = document.createElement('canvas');
      c.width = 2400;
      c.height = 1200;
      const ctx = c.getContext('2d');
      ctx.fillStyle = '#2277cc';
      ctx.fillRect(0, 0, 2400, 1200);
      const pngBlob = await new Promise((r) => c.toBlob(r, 'image/png'));
      const file = new File([pngBlob], 'big-shot.png', { type: 'image/png' });
      const dt = new DataTransfer();
      dt.items.add(file);
      const ev = new ClipboardEvent('paste', {
        clipboardData: dt,
        bubbles: true,
        cancelable: true,
      });
      document.getElementById('prompt-input').dispatchEvent(ev);
    });

    await sess.page.waitForFunction(
      () => document.querySelectorAll('#attachments .attachment:not(.attachment-uploading)').length === 1
    );
    assert.equal(uploads.length, 1);
    assert.equal(uploads[0].ct, 'image/webp', 'Chromium must encode image to image/webp');
    assert.equal(uploads[0].name, 'big-shot.webp', 'filename extension must update to .webp');
    assert.equal(uploads[0].buf.slice(0, 4).toString('ascii'), 'RIFF', 'WebP RIFF header');
    assert.equal(uploads[0].buf.slice(8, 12).toString('ascii'), 'WEBP', 'WebP signature');
    const pillText = await sess.page.locator('#attachments .attachment-label').first().textContent();
    assert.match(pillText, /big-shot\.webp/, 'pill shows converted filename');
    assert.match(pillText, /2000×1000/, 'pill shows resized dimensions 2000x1000');

    // 2) Drag & drop both a small text file (.log) AND a small PNG onto document.
    const dropState = await sess.page.evaluate(async () => {
      const c = document.createElement('canvas');
      c.width = 80;
      c.height = 40;
      const ctx = c.getContext('2d');
      ctx.fillStyle = '#cc4422';
      ctx.fillRect(0, 0, 80, 40);
      const pngBlob = await new Promise((r) => c.toBlob(r, 'image/png'));

      const dt = new DataTransfer();
      dt.items.add(new File(['line1\r\nline2\r\nline3'], 'app.log', { type: 'text/plain' }));
      dt.items.add(new File([pngBlob], 'tiny.png', { type: 'image/png' }));

      document.dispatchEvent(new DragEvent('dragenter', { dataTransfer: dt, bubbles: true, cancelable: true }));
      const hasDragClass = document.body.classList.contains('drag-over');
      document.dispatchEvent(new DragEvent('drop', { dataTransfer: dt, bubbles: true, cancelable: true }));
      const clearedDragClass = !document.body.classList.contains('drag-over');
      return { hasDragClass, clearedDragClass };
    });
    assert.equal(dropState.hasDragClass, true, 'dragenter must highlight drop zone');
    assert.equal(dropState.clearedDragClass, true, 'drop must clear drop zone highlight');

    await sess.page.waitForFunction(
      () => document.querySelectorAll('#attachments .attachment:not(.attachment-uploading)').length === 3
    );
    assert.equal(uploads.length, 3);
    const logUpload = uploads.find((u) => u.name === 'app.log');
    const tinyUpload = uploads.find((u) => u.name === 'tiny.webp');
    assert.ok(logUpload, 'dropped text file uploaded with X-Filename');
    assert.match(logUpload.ct, /^text\/plain/);
    assert.equal(logUpload.buf.toString('utf8'), 'line1\nline2\nline3');
    assert.ok(tinyUpload, 'dropped PNG converted to tiny.webp');
    assert.equal(tinyUpload.ct, 'image/webp');

    // 3) File picker (#file-input): SVG & CSV upload as text/plain; PDF & XLSX/binary upload verbatim as application/octet-stream!
    const pdfPayload = Buffer.from('%PDF-1.7\r\n1 0 obj\r\n<<>>\r\nendobj\r\n%%EOF\r\n', 'utf8');
    const xlsxPayload = Buffer.from([0x50, 0x4b, 0x03, 0x04, 0x00, 0x01, 0x02]);
    await sess.page.locator('#file-input').setInputFiles([
      {
        name: 'diagram.svg',
        mimeType: 'image/svg+xml',
        buffer: Buffer.from('<svg xmlns="http://www.w3.org/2000/svg"></svg>'),
      },
      {
        name: 'chat-article.pdf',
        mimeType: 'application/pdf',
        buffer: pdfPayload,
      },
      {
        name: 'report.xlsx',
        mimeType: 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
        buffer: xlsxPayload,
      },
      {
        name: 'data.csv',
        mimeType: 'text/csv',
        buffer: Buffer.from('a,b\r\n1,2\r\n'),
      },
    ]);
    await sess.page.waitForFunction(
      () => document.querySelectorAll('#attachments .attachment:not(.attachment-uploading)').length === 7
    );
    assert.equal(await sess.page.locator('#form-error').evaluate((e) => e.classList.contains('hidden')), true);

    const svgUpload = uploads.find((u) => u.name === 'diagram.svg');
    const pdfUpload = uploads.find((u) => u.name === 'chat-article.pdf');
    const xlsxUpload = uploads.find((u) => u.name === 'report.xlsx');
    const csvUpload = uploads.find((u) => u.name === 'data.csv');
    assert.ok(svgUpload && /^text\/plain/.test(svgUpload.ct), 'SVG should upload as text/plain');
    assert.ok(csvUpload && /^text\/plain/.test(csvUpload.ct), 'CSV should upload as text/plain');
    assert.ok(pdfUpload && pdfUpload.ct === 'application/octet-stream', 'PDF should upload as application/octet-stream');
    assert.equal(Buffer.compare(pdfUpload.buf, pdfPayload), 0, 'PDF CRLF bytes must be preserved verbatim');
    assert.ok(xlsxUpload && xlsxUpload.ct === 'application/octet-stream', 'XLSX should upload as application/octet-stream');
    assert.equal(Buffer.compare(xlsxUpload.buf, xlsxPayload), 0, 'XLSX binary bytes must be preserved verbatim');

    // 4) Remove first attachment via X -> calls DELETE; submit remaining 6 attachments.
    await sess.page.locator('#attachments .attachment').first().locator('.attachment-remove').click();
    await sess.page.waitForFunction(() => document.querySelectorAll('#attachments .attachment').length === 6);
    await sess.page.waitForTimeout(50);
    assert.deepEqual(deletes, ['img-att-1']);

    await sess.page.fill('#prompt-input', 'review these');
    await sess.page.click('#send-btn');
    await sess.page.waitForFunction(
      () =>
        document.getElementById('prompt-input').value === '' &&
        document.getElementById('attachments').classList.contains('hidden')
    );
    assert.equal(messages.length, 1);
    assert.equal(messages[0].prompt, 'review these');
    assert.equal(messages[0].attachments.length, 6);

    streamRes.write(sseFrame(`ep1:${++nextSeq}`, 'turnStart', { turn: 'ep1:t1', prompt: 'review these' }));
    streamRes.write(
      sseFrame(`ep1:${++nextSeq}`, 'turnEnd', {
        turn: 'ep1:t1',
        status: 'ok',
        in_context: true,
        usage: { prompt_tokens: 1, completion_tokens: 1, cached_tokens: 0, reasoning_tokens: 0, cost_usd: 0 },
        session_usage: { prompt_tokens: 1, completion_tokens: 1, cached_tokens: 0, reasoning_tokens: 0, cost_usd: 0 },
        truncated: false,
      })
    );
    await sess.page.waitForFunction(() => !document.getElementById('send-btn').disabled);

    // Strictly zero console/CSP errors across the entire image/canvas/drag-drop/picker flow!
    await sess.assertNoErrors();
  } finally {
    await sess.close();
    await srv.close();
  }
});

async function main() {
  const browser = await chromium.launch();
  let passed = 0;
  let failed = 0;
  try {
    for (const t of tests) {
      const start = Date.now();
      try {
        await t.fn(browser);
        passed++;
        console.log(`PASS (${Date.now() - start}ms): ${t.name}`);
      } catch (err) {
        failed++;
        console.error(`FAIL (${Date.now() - start}ms): ${t.name}`);
        console.error(err);
      }
    }
  } finally {
    await browser.close();
  }
  console.log(`\nSummary: ${passed} passed, ${failed} failed`);
  if (failed > 0) process.exit(1);
}

main();
