// browser_test.mjs — real Chromium Playwright test for wasm/index.html + nemo.js + nemo.wasm.
//
// Serves /work/wasm/ both at root `/` and under `/sub/` (to exercise scriptDir()),
// runs a mock OpenAI SSE endpoint with CORS headers, and drives index.html in
// headless Chromium via Playwright.
//
// Run:
//
//	./wasm/build.sh && node wasm/browser_test.mjs
import { createServer } from "node:http";
import { readFile } from "node:fs/promises";
import { extname, join, normalize } from "node:path";
import { fileURLToPath } from "node:url";
import playwright from "/usr/local/lib/node_modules/playwright/index.js";

const wasmDir = fileURLToPath(new URL(".", import.meta.url));

const MIME = {
	".html": "text/html; charset=utf-8",
	".js": "application/javascript; charset=utf-8",
	".wasm": "application/wasm",
	".css": "text/css; charset=utf-8",
	".md": "text/markdown; charset=utf-8",
};

// --- static file server serving /work/wasm/ at `/` AND `/sub/` ----------
const staticRequests = [];
const staticServer = createServer(async (req, res) => {
	const urlPath = new URL(req.url, "http://127.0.0.1").pathname;
	staticRequests.push(urlPath);

	// Special page for subdir scriptDir() test: loads /sub/nemo.js from root /page.html.
	if (urlPath === "/page.html") {
		res.writeHead(200, { "Content-Type": "text/html; charset=utf-8" });
		res.end(`<!doctype html><html><head><meta charset="utf-8"></head><body>
			<div id="out">pending</div>
			<script src="/sub/nemo.js"></script>
			<script>
				Nemo.load().then(api => {
					document.getElementById("out").textContent = typeof api.run === "function" ? "subdir-ready" : "bad-api";
				}).catch(err => {
					document.getElementById("out").textContent = "err:" + err.message;
				});
			</script>
		</body></html>`);
		return;
	}

	let rel = urlPath;
	if (rel.startsWith("/sub/")) rel = rel.slice(4); // "/sub/nemo.js" -> "/nemo.js"
	if (rel === "/") rel = "/index.html";
	const safeRel = normalize(rel).replace(/^(\.\.(\/|\\|$))+/, "");
	const filePath = join(wasmDir, safeRel);
	try {
		const data = await readFile(filePath);
		res.writeHead(200, { "Content-Type": MIME[extname(filePath)] || "application/octet-stream" });
		res.end(data);
	} catch {
		res.writeHead(404).end("not found");
	}
});

// --- mock OpenAI SSE endpoint with CORS headers -------------------------
const openSockets = new Set();
let lastGeoToolResult = "";
let lastNavToolResult = "";
const llmServer = createServer((req, res) => {
	const cors = {
		"Access-Control-Allow-Origin": "*",
		"Access-Control-Allow-Methods": "POST, OPTIONS",
		"Access-Control-Allow-Headers": "Content-Type, Authorization",
	};
	if (req.method === "OPTIONS") {
		res.writeHead(204, cors);
		res.end();
		return;
	}

	let body = "";
	req.on("data", c => body += c);
	req.on("end", () => {
		const sse = chunks => {
			res.writeHead(200, { ...cors, "Content-Type": "text/event-stream" });
			for (const c of chunks) res.write("data: " + JSON.stringify(c) + "\n\n");
			res.write("data: [DONE]\n\n");
			res.end();
		};

		const parsed = JSON.parse(body || "{}");
		const msgs = parsed.messages || [];

		// /reasoning: multiple reasoning deltas + multiple content deltas.
		if (req.url.startsWith("/reasoning")) {
			sse([
				{ choices: [{ delta: { reasoning_content: "first " } }] },
				{ choices: [{ delta: { reasoning_content: "second " } }] },
				{ choices: [{ delta: { reasoning_content: "third" } }] },
				{ choices: [{ delta: { content: "Answer " } }] },
				{ choices: [{ delta: { content: "complete." } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 10, completion_tokens: 5 } },
			]);
			return;
		}

		// /compact-ep: normal replies when tools present, summary when no tools.
		if (req.url.startsWith("/compact-ep")) {
			if (!parsed.tools) {
				sse([
					{ choices: [{ delta: { content: "## Goal\nBrowser compacted summary" } }] },
					{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 8, completion_tokens: 4 } },
				]);
				return;
			}
			sse([
				{ choices: [{ delta: { content: "turn reply" } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 5, completion_tokens: 2 } },
			]);
			return;
		}

		// /geo: invokes browser's geo tool, then answers with coordinates.
		if (req.url.startsWith("/geo")) {
			const toolMsg = msgs.find(m => m.role === "tool");
			if (!toolMsg) {
				sse([
					{ choices: [{ delta: { tool_calls: [{
						index: 0, id: "geo_1", type: "function",
						function: { name: "geo", arguments: "{}" },
					}] } }] },
					{ choices: [{ delta: {}, finish_reason: "tool_calls" }] },
				]);
				return;
			}
			lastGeoToolResult = toolMsg.content;
			sse([
				{ choices: [{ delta: { content: "Located: " + toolMsg.content } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 6, completion_tokens: 4 } },
			]);
			return;
		}

		// /nav-bad: asks navigate to open javascript:alert(1).
		if (req.url.startsWith("/nav-bad")) {
			const toolMsg = msgs.find(m => m.role === "tool");
			if (!toolMsg) {
				sse([
					{ choices: [{ delta: { tool_calls: [{
						index: 0, id: "nav_1", type: "function",
						function: { name: "navigate", arguments: JSON.stringify({ url: "javascript:alert(1)" }) },
					}] } }] },
					{ choices: [{ delta: {}, finish_reason: "tool_calls" }] },
				]);
				return;
			}
			lastNavToolResult = toolMsg.content;
			sse([
				{ choices: [{ delta: { content: "Blocked nav." } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 6, completion_tokens: 2 } },
			]);
			return;
		}

		// /long-tool: calls custom "bigout" tool returning >2000 bytes.
		if (req.url.startsWith("/long-tool")) {
			const toolMsg = msgs.find(m => m.role === "tool");
			if (!toolMsg) {
				sse([
					{ choices: [{ delta: { tool_calls: [{
						index: 0, id: "big_1", type: "function",
						function: { name: "bigout", arguments: "{}" },
					}] } }] },
					{ choices: [{ delta: {}, finish_reason: "tool_calls" }] },
				]);
				return;
			}
			sse([
				{ choices: [{ delta: { content: "big output received" } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 6, completion_tokens: 3 } },
			]);
			return;
		}

		// /hanging: holds socket open until aborted.
		if (req.url.startsWith("/hanging")) {
			res.writeHead(200, { ...cors, "Content-Type": "text/event-stream" });
			res.write(": keepalive\n\n");
			openSockets.add(res);
			res.on("close", () => openSockets.delete(res));
			return;
		}

		// /echo-user: echoes last user message.
		if (req.url.startsWith("/echo-user")) {
			const lastUser = [...msgs].reverse().find(m => m.role === "user");
			sse([
				{ choices: [{ delta: { content: "echo:" + (lastUser ? lastUser.content : "") } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 4, completion_tokens: 2 } },
			]);
			return;
		}

		res.writeHead(404, cors).end("not found");
	});
});

await new Promise(r => staticServer.listen(0, "127.0.0.1", r));
await new Promise(r => llmServer.listen(0, "127.0.0.1", r));
const appBase = `http://127.0.0.1:${staticServer.address().port}`;
const llmBase = `http://127.0.0.1:${llmServer.address().port}`;
console.log(`app=${appBase} llm=${llmBase}`);

let failures = 0;
function check(name, cond, detail = "") {
	console.log((cond ? "ok   " : "FAIL ") + name + (!cond && detail ? ` (${detail})` : ""));
	if (!cond) failures++;
}

const browser = await playwright.chromium.launch({ headless: true });
try {
	// --- Test A: subdir scriptDir() loading from /page.html -> /sub/nemo.js ---
	{
		staticRequests.length = 0;
		const ctx = await browser.newContext();
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", e => errs.push(e.message));
		page.on("console", m => { if (m.type() === "error") errs.push(m.text()); });

		await page.goto(`${appBase}/page.html`);
		await page.waitForFunction(() => document.getElementById("out").textContent !== "pending", { timeout: 15000 });
		const out = await page.textContent("#out");
		check("subdir scriptDir(): loaded wasm from /sub/", out === "subdir-ready", out);
		check("subdir scriptDir(): fetched /sub/wasm_exec.js and /sub/nemo.wasm",
			staticRequests.includes("/sub/wasm_exec.js") && staticRequests.includes("/sub/nemo.wasm"),
			JSON.stringify(staticRequests));
		check("subdir scriptDir(): zero console/page errors", errs.length === 0, JSON.stringify(errs));
		await ctx.close();
	}

	// --- Test B: index.html load, reasoning single bubble, /compact, Enter vs Shift+Enter ---
	{
		const ctx = await browser.newContext();
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", e => errs.push(e.message));
		page.on("console", m => { if (m.type() === "error") errs.push(m.text()); });

		await page.goto(`${appBase}/`);
		await page.waitForFunction(() => /ready/.test(document.getElementById("status").textContent), { timeout: 15000 });
		const statusText = await page.textContent("#status");
		check("index.html: status becomes ready", statusText === "3 tools ready", statusText);

		// Invalid JSON highlights #cfg with .err and emits system message.
		await page.fill("#cfg", "{bad json");
		await page.fill("#prompt", "hello");
		await page.click("#send");
		const hasErrClass = await page.evaluate(() => document.getElementById("cfg").classList.contains("err"));
		const sysTextInvalid = await page.locator(".msg.system").last().textContent();
		check("config: invalid JSON adds .err class & system notice",
			hasErrClass && /invalid JSON/i.test(sysTextInvalid), sysTextInvalid);

		// Valid config persists to localStorage["nemo.cfg"] across reload.
		const reasonCfg = JSON.stringify({ endpoint: llmBase + "/reasoning", model: "m", api_key: "k" });
		await page.fill("#cfg", reasonCfg);

		// Enter vs Shift+Enter: Shift+Enter inserts newline without submitting; Enter submits!
		await page.click("#prompt");
		await page.keyboard.type("line1");
		await page.keyboard.press("Shift+Enter");
		await page.keyboard.type("line2");
		const valBeforeEnter = await page.inputValue("#prompt");
		const userCountBefore = await page.locator(".msg.user").count();
		check("Shift+Enter inserts newline without submitting",
			valBeforeEnter === "line1\nline2", JSON.stringify(valBeforeEnter));

		await page.keyboard.press("Enter");
		await page.waitForFunction(() => !document.getElementById("send").disabled &&
			document.querySelectorAll(".msg.system").length >= 2, { timeout: 15000 });

		const userCountAfter = await page.locator(".msg.user").count();
		const lastUserText = await page.locator(".msg.user").last().textContent();
		check("Enter submits multiline prompt",
			userCountAfter === userCountBefore + 1 && lastUserText === "line1\nline2", lastUserText);

		// Streaming multiple reasoning deltas -> EXACTLY 1 .msg.reasoning bubble with concatenated text!
		const reasoningBubbles = await page.locator(".msg.reasoning").count();
		const reasoningText = await page.locator(".msg.reasoning").first().textContent();
		check("reasoning: accumulated into single bubble (not N bubbles)",
			reasoningBubbles === 1 && reasoningText.includes("first second third"),
			`count=${reasoningBubbles} text=${JSON.stringify(reasoningText)}`);

		const assistantBubbles = await page.locator(".msg:not(.user):not(.reasoning):not(.system):not(.tool):not(.diff)").allTextContents();
		check("content: accumulated into assistant bubble",
			assistantBubbles.length === 1 && assistantBubbles[0] === "Answer complete.",
			JSON.stringify(assistantBubbles));

		// Reload page -> localStorage["nemo.cfg"] restored!
		const stored = await page.evaluate(() => localStorage.getItem("nemo.cfg"));
		check("localStorage: nemo.cfg persisted", stored === reasonCfg);
		await page.reload();
		await page.waitForFunction(() => /ready/.test(document.getElementById("status").textContent), { timeout: 15000 });
		const restoredCfg = await page.inputValue("#cfg");
		check("localStorage: nemo.cfg restored on reload", restoredCfg === reasonCfg);

		// /compact command -> .msg.system renders compaction notice!
		const compactCfg = JSON.stringify({ endpoint: llmBase + "/compact-ep", model: "m", api_key: "k" });
		await page.fill("#cfg", compactCfg);
		await page.fill("#prompt", "turn 1");
		await page.click("#send");
		await page.waitForFunction(() => !document.getElementById("send").disabled &&
			Array.from(document.querySelectorAll(".msg")).some(el => el.textContent.includes("turn reply")), { timeout: 15000 });

		await page.fill("#prompt", "/compact keep summary");
		await page.click("#send");
		await page.waitForFunction(() => !document.getElementById("send").disabled &&
			Array.from(document.querySelectorAll(".msg.system")).some(el => /compacted/i.test(el.textContent)), { timeout: 15000 });
		const sysMsgs = await page.locator(".msg.system").allTextContents();
		check("/compact: .msg.system renders compaction notice",
			sysMsgs.some(t => /compacted \d+ messages/i.test(t)), JSON.stringify(sysMsgs));

		// cleanErr unit checks in browser page context
		const cleanResults = await page.evaluate(() => ({
			html: cleanErr("<style>body{color:red}</style><div>Hello <b>world</b></div>"),
			cors: cleanErr("net/http: fetch() failed: TypeError: Failed to fetch"),
			static501: cleanErr("<head><title>Error response</title></head><body>Error code: 501 Unsupported method ('POST') http.server</body>"),
			trunc: cleanErr("x".repeat(400)),
		}));
		check("cleanErr: strips HTML and <style>", cleanResults.html === "Hello world", cleanResults.html);
		check("cleanErr: adds CORS hint on Failed to fetch", /CORS headers/.test(cleanResults.cors), cleanResults.cors);
		check("cleanErr: adds static server hint on 501", /static file server/.test(cleanResults.static501), cleanResults.static501);
		check("cleanErr: truncates >300 chars with ellipsis",
			cleanResults.trunc.length === 301 && cleanResults.trunc.endsWith("…"), String(cleanResults.trunc.length));

		check("index.html: zero console/page errors", errs.length === 0, JSON.stringify(errs));
		await ctx.close();
	}

	// --- Test C: geo tool with Playwright geolocation permission ------------
	{
		const ctx = await browser.newContext({
			permissions: ["geolocation"],
			geolocation: { latitude: 37.7749, longitude: -122.4194 },
		});
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", e => errs.push(e.message));
		page.on("console", m => { if (m.type() === "error") errs.push(m.text()); });

		await page.goto(`${appBase}/`);
		await page.waitForFunction(() => /ready/.test(document.getElementById("status").textContent), { timeout: 15000 });
		await page.fill("#cfg", JSON.stringify({ endpoint: llmBase + "/geo", model: "m", api_key: "k" }));
		await page.fill("#prompt", "where am I?");
		await page.click("#send");
		await page.waitForFunction(() => !document.getElementById("send").disabled &&
			Array.from(document.querySelectorAll(".msg")).some(el => el.textContent.includes("Located:")), { timeout: 15000 });

		const toolTexts = await page.locator(".msg.tool").allTextContents();
		check("geo tool: returns real latitude & longitude (not {})",
			lastGeoToolResult.includes("37.7749") && lastGeoToolResult.includes("-122.4194") && lastGeoToolResult !== "{}",
			lastGeoToolResult);
		check("geo tool: UI shows coordinates",
			toolTexts.some(t => t.includes("37.7749") && t.includes("-122.4194")), JSON.stringify(toolTexts));
		check("geo tool: zero console/page errors", errs.length === 0, JSON.stringify(errs));
		await ctx.close();
	}

	// --- Test D: navigate rejects javascript:alert(1) -----------------------
	{
		const ctx = await browser.newContext();
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", e => errs.push(e.message));
		page.on("console", m => { if (m.type() === "error") errs.push(m.text()); });

		await page.goto(`${appBase}/`);
		await page.waitForFunction(() => /ready/.test(document.getElementById("status").textContent), { timeout: 15000 });
		await page.evaluate(() => {
			window.__openedURLs = [];
			window.open = url => { window.__openedURLs.push(url); return null; };
		});

		await page.fill("#cfg", JSON.stringify({ endpoint: llmBase + "/nav-bad", model: "m", api_key: "k" }));
		await page.fill("#prompt", "open bad link");
		await page.click("#send");
		await page.waitForFunction(() => !document.getElementById("send").disabled &&
			Array.from(document.querySelectorAll(".msg")).some(el => el.textContent.includes("Blocked nav.")), { timeout: 15000 });

		const opened = await page.evaluate(() => window.__openedURLs);
		const toolTexts = await page.locator(".msg.tool").allTextContents();
		check("navigate: rejects javascript:alert(1) without calling window.open",
			opened.length === 0 && /unsupported URL scheme/i.test(lastNavToolResult),
			`opened=${JSON.stringify(opened)} result=${lastNavToolResult}`);
		check("navigate: UI shows failed tool card",
			toolTexts.some(t => /navigate — failed/.test(t) && /unsupported URL scheme/i.test(t)),
			JSON.stringify(toolTexts));
		check("navigate: zero console/page errors", errs.length === 0, JSON.stringify(errs));
		await ctx.close();
	}

	// --- Test E: Stop button cancels a hanging turn -------------------------
	{
		const ctx = await browser.newContext();
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", e => errs.push(e.message));
		page.on("console", m => { if (m.type() === "error") errs.push(m.text()); });

		await page.goto(`${appBase}/`);
		await page.waitForFunction(() => /ready/.test(document.getElementById("status").textContent), { timeout: 15000 });
		await page.fill("#cfg", JSON.stringify({ endpoint: llmBase + "/hanging", model: "m", api_key: "k" }));
		await page.fill("#prompt", "hang forever");
		await page.click("#send");

		await page.waitForFunction(() => !document.getElementById("stop").hidden && document.getElementById("send").disabled, { timeout: 5000 });
		await new Promise(r => setTimeout(r, 150));
		await page.click("#stop");

		await page.waitForFunction(() => document.getElementById("stop").hidden && !document.getElementById("send").disabled, { timeout: 10000 });
		const sysMsgs = await page.locator(".msg.system").allTextContents();
		check("stop button: cancels hanging turn and re-enables UI",
			sysMsgs.some(t => /context canceled/i.test(t)), JSON.stringify(sysMsgs));
		check("stop button: zero console/page errors", errs.length === 0, JSON.stringify(errs));
		await ctx.close();
	}

	// --- Test F: long tool output [show all ...] toggle ---------------------
	{
		const ctx = await browser.newContext();
		const page = await ctx.newPage();
		const errs = [];
		page.on("pageerror", e => errs.push(e.message));
		page.on("console", m => { if (m.type() === "error") errs.push(m.text()); });

		await page.goto(`${appBase}/`);
		await page.waitForFunction(() => /ready/.test(document.getElementById("status").textContent), { timeout: 15000 });
		await page.evaluate(() => {
			nemo.registerTool({
				name: "bigout",
				description: "returns 2500 chars",
				parameters: { type: "object", properties: {} },
				run: () => "A".repeat(2490) + "TAILMARKER",
			});
		});
		await page.fill("#cfg", JSON.stringify({ endpoint: llmBase + "/long-tool", model: "m", api_key: "k" }));
		await page.fill("#prompt", "run bigout");
		await page.click("#send");
		await page.waitForFunction(() => !document.getElementById("send").disabled &&
			Array.from(document.querySelectorAll(".msg")).some(el => el.textContent.includes("big output received")), { timeout: 15000 });

		const link = page.locator(".msg.tool a");
		const linkCount = await link.count();
		const linkText = linkCount ? await link.textContent() : "";
		check("long tool output: truncated with [show all 2500 bytes] link",
			linkCount === 1 && /show all 2500 bytes/.test(linkText), linkText);

		await link.click();
		const expandedText = await page.locator(".msg.tool").last().textContent();
		check("long tool output: clicking [show all] reveals full text",
			expandedText.includes("TAILMARKER") && (await link.count()) === 0);
		check("long tool output: zero console/page errors", errs.length === 0, JSON.stringify(errs));
		await ctx.close();
	}
} finally {
	await browser.close();
	for (const r of openSockets) r.destroy();
	staticServer.close();
	llmServer.close();
}

console.log(`\n${failures === 0 ? "PASS" : failures + " FAILURES"}`);
process.exit(failures === 0 ? 0 : 1);
