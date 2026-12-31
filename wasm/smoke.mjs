// smoke.mjs — comprehensive end-to-end test for nemo.wasm & nemo.js under Node 18+.
//
// Loads the module (plain WebAssembly.instantiate + go.run), registers
// JS tools, and drives conversations against a fake OpenAI-compatible
// endpoint (node:http): streaming SSE, reasoning, tool calls (sync, async,
// sync throw, failing, unknown, malformed, mutating serialization vs
// parallel async, duplicate replacement, resolveTools filtering, plain
// object/primitive returns), multi-turn send(), cancel(), late Promise
// settlement after cancel, supersede (mid-stream, mid-tool, wrapper done
// resolution), compaction (send /compact, raw compact, instructions,
// error, cancel), HTTP 500 retry, concurrent multi-run multiplexing,
// defensive arg checks, usage, and history.
//
// Run:
//
//	./wasm/build.sh && node wasm/smoke.mjs
import { createServer } from "node:http";
import { readFile } from "node:fs/promises";

// --- fake OpenAI-compatible endpoint ------------------------------------
const events = [];
const byRun = new Map();
let served = 0;
let lastEcho = null;
let lastAuth = "";
let lastHeaders = {};
let lastReqURL = "";
let flakyAttempts = 0;
let compactReqBodies = [];
let compactReqHeaders = [];

function sse(res, chunks) {
	res.writeHead(200, { "Content-Type": "text/event-stream" });
	for (const c of chunks) res.write("data: " + JSON.stringify(c) + "\n\n");
	res.write("data: [DONE]\n\n");
	res.end();
}

const openSockets = new Set();
const server = createServer((req, res) => {
	let body = "";
	req.on("data", c => body += c);
	req.on("end", () => {
		served++;
		lastReqURL = req.url;
		lastAuth = req.headers["authorization"] || "";
		lastHeaders = req.headers;
		const parsed = JSON.parse(body);
		const msgs = parsed.messages;

		// /toolcall: first POST demands a clock tool call, later ones answer.
		if (req.url.startsWith("/toolcall")) {
			if (!msgs.some(m => m.role === "tool")) {
				sse(res, [
					{ choices: [{ delta: { content: "Let me check. " } }] },
					{ choices: [{ delta: { tool_calls: [{
						index: 0, id: "call_1", type: "function",
						function: { name: "clock", arguments: "{}" },
					}] } }] },
					{ choices: [{ delta: {}, finish_reason: "tool_calls" }], usage: { prompt_tokens: 11, completion_tokens: 2 } },
				]);
				return;
			}
			const toolMsg = msgs.find(m => m.role === "tool");
			sse(res, [
				{ choices: [{ delta: { content: "It is " } }] },
				{ choices: [{ delta: { content: (toolMsg ? toolMsg.content : "2026") + "." } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 12, completion_tokens: 3 } },
			]);
			return;
		}

		// /greedy: answer immediately, no tools.
		if (req.url.startsWith("/greedy")) {
			sse(res, [
				{ choices: [{ delta: { content: "hello" } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 5, completion_tokens: 1 } },
			]);
			return;
		}

		// /tag-reply: echoes the last user message prefixed with "reply:".
		if (req.url.startsWith("/tag-reply")) {
			const lastUser = [...msgs].reverse().find(m => m.role === "user");
			const text = lastUser ? lastUser.content : "";
			setTimeout(() => {
				sse(res, [
					{ choices: [{ delta: { content: "reply:" } }] },
					{ choices: [{ delta: { content: text } }] },
					{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 4, completion_tokens: 2 } },
				]);
			}, 40);
			return;
		}

		// /reasoning: streams multiple reasoning deltas then content.
		if (req.url.startsWith("/reasoning")) {
			sse(res, [
				{ choices: [{ delta: { reasoning_content: "step 1. " } }] },
				{ choices: [{ delta: { reasoning_content: "step 2." } }] },
				{ choices: [{ delta: { content: "final answer" } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 6, completion_tokens: 4 } },
			]);
			return;
		}

		// /evil: first POST demands async-fail, sync-throw, unknown, and malformed calls.
		if (req.url.startsWith("/evil")) {
			if (!msgs.some(m => m.role === "tool")) {
				sse(res, [
					{ choices: [{ delta: { tool_calls: [
						{ index: 0, id: "a", type: "function", function: { name: "boom", arguments: "{}" } },
						{ index: 1, id: "b", type: "function", function: { name: "ghost", arguments: "{}" } },
						{ index: 2, id: "c" }, // malformed: no function object
						{ index: 3, id: "d", type: "function", function: { name: "sync_boom", arguments: "{}" } },
					] } }] },
					{ choices: [{ delta: {}, finish_reason: "tool_calls" }] },
				]);
				return;
			}
			sse(res, [
				{ choices: [{ delta: { content: "recovered" } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 9, completion_tokens: 4 } },
			]);
			return;
		}

		// /call-one/<toolName>: calls a single named tool. If the user prompt
		// starts with "{", it is used as the JSON tool arguments; otherwise "{}".
		if (req.url.startsWith("/call-one/")) {
			const u = new URL(req.url, "http://127.0.0.1");
			const parts = u.pathname.split("/").filter(Boolean); // ["call-one", toolName, ...]
			const toolName = parts[1];
			const lastUser = [...msgs].reverse().find(m => m.role === "user");
			const toolArgs = (lastUser && typeof lastUser.content === "string" && lastUser.content.trim().startsWith("{"))
				? lastUser.content.trim()
				: "{}";
			if (!msgs.some(m => m.role === "tool")) {
				sse(res, [
					{ choices: [{ delta: { tool_calls: [{
						index: 0, id: "one_1", type: "function",
						function: { name: toolName, arguments: toolArgs },
					}] } }] },
					{ choices: [{ delta: {}, finish_reason: "tool_calls" }] },
				]);
				return;
			}
			const toolMsg = msgs.find(m => m.role === "tool");
			sse(res, [
				{ choices: [{ delta: { content: "got:" + (toolMsg ? toolMsg.content : "") } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 5, completion_tokens: 2 } },
			]);
			return;
		}

		// /batch-tools/<toolName>: calls the same tool twice in one batch with {n:1} and {n:2}.
		if (req.url.startsWith("/batch-tools/")) {
			const u = new URL(req.url, "http://127.0.0.1");
			const toolName = u.pathname.split("/").filter(Boolean)[1];
			if (!msgs.some(m => m.role === "tool")) {
				sse(res, [
					{ choices: [{ delta: { tool_calls: [
						{ index: 0, id: "b1", type: "function", function: { name: toolName, arguments: JSON.stringify({ n: 1 }) } },
						{ index: 1, id: "b2", type: "function", function: { name: toolName, arguments: JSON.stringify({ n: 2 }) } },
					] } }] },
					{ choices: [{ delta: {}, finish_reason: "tool_calls" }] },
				]);
				return;
			}
			sse(res, [
				{ choices: [{ delta: { content: "batch done" } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 7, completion_tokens: 2 } },
			]);
			return;
		}

		// /infinite-tool: keeps requesting tool "clock" on every turn (tests max_tool_iterations).
		if (req.url.startsWith("/infinite-tool")) {
			const count = msgs.filter(m => m.role === "tool").length;
			sse(res, [
				{ choices: [{ delta: { tool_calls: [{
					index: 0, id: "inf_" + count, type: "function",
					function: { name: "clock", arguments: "{}" },
				}] } }] },
				{ choices: [{ delta: {}, finish_reason: "tool_calls" }] },
			]);
			return;
		}

		// /flaky: fails with HTTP 500 + Retry-After: 0 on attempt 1, succeeds on attempt 2.
		if (req.url.startsWith("/flaky")) {
			flakyAttempts++;
			if (flakyAttempts === 1) {
				res.writeHead(500, { "Content-Type": "text/plain", "Retry-After": "0" });
				res.end("temporary upstream failure");
				return;
			}
			sse(res, [
				{ choices: [{ delta: { content: "retried ok" } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 3, completion_tokens: 2 } },
			]);
			return;
		}

		// /fail-500: always returns HTTP 500 (Retry-After: 0).
		if (req.url.startsWith("/fail-500")) {
			res.writeHead(500, { "Content-Type": "text/plain", "Retry-After": "0" });
			res.end("permanent failure");
			return;
		}

		// /hanging: accept the request, never respond; used for cancel() & supersede.
		if (req.url.startsWith("/hanging")) {
			res.writeHead(200, { "Content-Type": "text/event-stream" });
			res.write(": keepalive\n\n");
			openSockets.add(res);
			res.on("close", () => openSockets.delete(res));
			return;
		}

		// /echo: records full request body + url + auth header.
		if (req.url.startsWith("/echo")) {
			lastEcho = parsed;
			sse(res, [
				{ choices: [{ delta: { content: "ok" } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 1, completion_tokens: 1 } },
			]);
			return;
		}

		// /compact-ep: answers normal turns with "reply", summarization with structured summary.
		if (req.url.startsWith("/compact-ep")) {
			if (!parsed.tools) {
				compactReqBodies.push(parsed);
				compactReqHeaders.push(req.headers);
				sse(res, [
					{ choices: [{ delta: { content: "## Goal\nCompacted in wasm" } }] },
					{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 8, completion_tokens: 4 } },
				]);
				return;
			}
			sse(res, [
				{ choices: [{ delta: { content: "reply" } }] },
				{ choices: [{ delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 5, completion_tokens: 2 } },
			]);
			return;
		}

		res.writeHead(404).end();
	});
});
await new Promise(r => server.listen(0, "127.0.0.1", r));
const base = `http://127.0.0.1:${server.address().port}`;
console.log("fake endpoint at", base);

// --- load the module -----------------------------------------------------
// Mask process.argv0 before go.run(instance) so Go's net/http/roundtrip_js.go
// sees a non-"node" argv0 during package init and keeps jsFetchDisabled=false
// regardless of whether Node was invoked as `node` or `/usr/bin/node`.
await import(new URL("wasm_exec.js", import.meta.url).href); // defines global Go
const go = new Go();
const wasmBytes = await readFile(new URL("nemo.wasm", import.meta.url));
const { instance } = await WebAssembly.instantiate(wasmBytes, go.importObject);

const realProcess = globalThis.process;
const maskedProcess = new Proxy({}, {
	get(_, prop) {
		if (prop === "argv0") return "nemo-wasm";
		const v = Reflect.get(realProcess, prop, realProcess);
		return typeof v === "function" ? v.bind(realProcess) : v;
	},
	has(_, prop) { return prop in realProcess; },
	ownKeys() { return Reflect.ownKeys(realProcess); },
	getOwnPropertyDescriptor(_, prop) {
		if (prop === "argv0") return { value: "nemo-wasm", writable: true, enumerable: true, configurable: true };
		return Object.getOwnPropertyDescriptor(realProcess, prop);
	},
});
Object.defineProperty(globalThis, "process", { value: maskedProcess, configurable: true, writable: true });
go.run(instance); // executes Go package init + main up to first sleep synchronously
Object.defineProperty(globalThis, "process", { value: realProcess, configurable: true, writable: true });

const api = globalThis.nemo;
if (typeof api?.startRun !== "function") throw new Error("no globalThis.nemo");

api.setEvents({
	reasoning: s => push("reasoning", s),
	content: s => push("content", s),
	system: s => push("system", s),
	toolStart: s => push("toolStart", s),
	toolEnd: s => push("toolEnd", s),
	display: s => push("display", s),
	done: s => push("done", s),
});
function push(kind, json) {
	const ev = JSON.parse(json);
	ev.kind = kind;
	events.push(ev);
	const list = byRun.get(ev.run) || [];
	list.push(ev);
	byRun.set(ev.run, list);
}
const runEvents = id => byRun.get(id) || [];
const content = id => runEvents(id).filter(e => e.kind === "content").map(e => e.delta).join("");
const reasoning = id => runEvents(id).filter(e => e.kind === "reasoning").map(e => e.delta).join("");

// Track registered tools so every test starts from a clean slate.
const registeredToolNames = new Set();
function regTool(name, desc, params, mutating, fn) {
	registeredToolNames.add(name);
	return api.registerTool(name, desc, typeof params === "string" ? params : JSON.stringify(params), mutating, fn);
}
function resetTools() {
	for (const name of registeredToolNames) api.unregisterTool(name);
	registeredToolNames.clear();
}

// Per-test timeout so hung tests always fail fast instead of hanging forever.
const TEST_TIMEOUT_MS = 10_000;
function doneEvent(id, doneCount = 1, timeoutMs = TEST_TIMEOUT_MS) {
	return new Promise((resolve, reject) => {
		const deadline = Date.now() + timeoutMs;
		const t = setInterval(() => {
			const dones = runEvents(id).filter(e => e.kind === "done");
			if (dones.length >= doneCount) {
				clearInterval(t);
				resolve(dones[dones.length - 1]);
			} else if (Date.now() > deadline) {
				clearInterval(t);
				reject(new Error(`timed out waiting for done #${doneCount} on run ${id} (got ${dones.length})`));
			}
		}, 15);
	});
}
function turn(cfg, prompt, doneCount = 1) {
	const id = api.startRun(JSON.stringify(cfg), prompt);
	return doneEvent(id, doneCount).then(de => ({ id, doneEvent: de }));
}
function withTimeout(promise, label, timeoutMs = TEST_TIMEOUT_MS) {
	return Promise.race([
		promise,
		new Promise((_, reject) => setTimeout(() => reject(new Error(`timeout: ${label}`)), timeoutMs)),
	]);
}
const sleep = ms => new Promise(r => setTimeout(r, ms));

// --- assertions ----------------------------------------------------------
let failures = 0;
function check(name, cond, detail = "") {
	console.log((cond ? "ok   " : "FAIL ") + name + (!cond && detail ? ` (${detail})` : ""));
	if (!cond) failures++;
}

// --- test 1: greedy answer, no tools -------------------------------------
resetTools();
{
	const { id, doneEvent: de } = await turn({ endpoint: base + "/greedy", model: "m", api_key: "k" }, "hi");
	check("greedy: content streamed", content(id) === "hello");
	check("greedy: done ok", de.error === "");
	check("greedy: usage", de.usage.includes("5 in / 1 out"));
}

// --- test 2: sync tool-call round trip -----------------------------------
resetTools();
{
	regTool("clock", "current time", { type: "object", properties: {} }, false, () => "2026");
	const { id, doneEvent: de } = await turn({ endpoint: base + "/toolcall", model: "m", api_key: "k" }, "what time");
	const start = runEvents(id).find(e => e.kind === "toolStart");
	const end = runEvents(id).find(e => e.kind === "toolEnd");
	check("tools: toolStart has id/name/args", start && start.name === "clock" && start.args !== undefined);
	check("tools: toolEnd ok with result", end && end.ok === true && end.result === "2026");
	check("tools: streamed text plus final answer", content(id) === "Let me check. It is 2026.");
	check("tools: usage accumulated over both calls", de.usage.includes("23 in / 5 out"));
}

// --- test 3: async throw, sync throw, unknown tool, malformed call -------
resetTools();
{
	let asyncCalls = 0, syncCalls = 0;
	regTool("boom", "always rejects", { type: "object", properties: {} }, false, async () => {
		asyncCalls++;
		throw new Error("kaput");
	});
	regTool("sync_boom", "throws synchronously", { type: "object", properties: {} }, false, () => {
		syncCalls++;
		throw new Error("sync-kaput");
	});
	const { id, doneEvent: de } = await turn({ endpoint: base + "/evil", model: "m", api_key: "k" }, "try tools");
	const ends = runEvents(id).filter(e => e.kind === "toolEnd");
	const boom = ends.find(e => e.id === "a");
	const ghost = ends.find(e => e.id === "b");
	const junk = ends.find(e => e.id === "c");
	const syncBoom = ends.find(e => e.id === "d");
	check("evil: async throw -> error result", boom && boom.ok === false && /kaput/.test(boom.error));
	check("evil: sync JS throw -> ok:false with message", syncBoom && syncBoom.ok === false && /sync-kaput/.test(syncBoom.error), JSON.stringify(syncBoom));
	check("evil: unknown tool reported to model", ghost && ghost.ok === true && /unknown tool/.test(ghost.result));
	check("evil: malformed call reported", junk && junk.ok === true && /invalid tool call/.test(junk.result));
	check("evil: model recovered and answered", de.error === "" && content(id) === "recovered");
	check("evil: handlers ran exactly once", asyncCalls === 1 && syncCalls === 1);
}

// --- test 3b: async tool cancel + late Promise resolve & reject ----------
resetTools();
{
	let resolveLate, rejectLate;
	regTool("late_resolve", "hangs then resolves late", { type: "object", properties: {} }, false,
		() => new Promise(resolve => { resolveLate = resolve; }));
	regTool("late_reject", "hangs then rejects late", { type: "object", properties: {} }, false,
		() => new Promise((_, reject) => { rejectLate = reject; }));

	const id1 = api.startRun(JSON.stringify({ endpoint: base + "/call-one/late_resolve", model: "m", api_key: "k" }), "go");
	for (let i = 0; i < 50 && !resolveLate; i++) await sleep(20);
	check("late-settle: late_resolve handler entered", typeof resolveLate === "function");
	api.cancel(id1);
	const d1 = await doneEvent(id1);
	check("late-settle: cancelled while tool pending", /context canceled/.test(d1.error));
	// Settle AFTER cancel — must NOT crash with syscall/js: call of released function!
	resolveLate("too late");
	await sleep(50);

	const id2 = api.startRun(JSON.stringify({ endpoint: base + "/call-one/late_reject", model: "m", api_key: "k" }), "go");
	for (let i = 0; i < 50 && !rejectLate; i++) await sleep(20);
	check("late-settle: late_reject handler entered", typeof rejectLate === "function");
	api.cancel(id2);
	const d2 = await doneEvent(id2);
	check("late-settle: cancelled before late reject", /context canceled/.test(d2.error));
	rejectLate(new Error("late failure"));
	await sleep(50);

	// Verify wasm runtime is completely healthy afterwards.
	const { doneEvent: health } = await turn({ endpoint: base + "/greedy", model: "m", api_key: "k" }, "still alive?");
	check("late-settle: wasm still healthy after late resolve+reject", health.error === "");
}

// --- test 3c: tool args, return shapes ({result}, {error}, object, array, primitive) ---
resetTools();
{
	let receivedArgs = null;
	regTool("shaped", "returns various shapes", { type: "object", properties: { mode: { type: "string" }, x: { type: "number" } } }, false, argsJSON => {
		const a = JSON.parse(argsJSON);
		receivedArgs = a;
		if (a.mode === "result_obj") return { result: "explicit-" + a.x };
		if (a.mode === "error_obj") return { error: "custom-err-" + a.x };
		if (a.mode === "plain_obj") return { foo: a.x, nested: true };
		if (a.mode === "array") return [1, a.x, 3];
		if (a.mode === "primitive") return 42;
		return "default";
	});

	for (const [mode, wantOk, pattern] of [
		["result_obj", true, /^explicit-7$/],
		["error_obj", false, /custom-err-7/],
		["plain_obj", true, /\{"foo":7,"nested":true\}/],
		["array", true, /^\[1,7,3\]$/],
		["primitive", true, /^42$/],
	]) {
		const args = JSON.stringify({ mode, x: 7 });
		const { id, doneEvent: de } = await turn({ endpoint: base + "/call-one/shaped", model: "m", api_key: "k" }, args);
		const end = runEvents(id).find(e => e.kind === "toolEnd");
		check(`raw return shape ${mode}: ok=${wantOk}`, de.error === "" && end && end.ok === wantOk &&
			pattern.test(wantOk ? end.result : end.error), JSON.stringify(end));
	}
	check("raw tool received non-empty args", receivedArgs && receivedArgs.x === 7);
}

// --- test 3d: duplicate registerTool replacement + unregisterTool --------
resetTools();
{
	regTool("dup", "v1", { type: "object", properties: {} }, false, () => "v1");
	regTool("dup", "v2", { type: "object", properties: {} }, false, () => "v2");
	lastEcho = null;
	await turn({ endpoint: base + "/echo", model: "m", api_key: "k" }, "check dup");
	const dupSpecs = (lastEcho.tools || []).filter(t => t.function.name === "dup");
	check("dup registerTool: only 1 spec sent to LLM", dupSpecs.length === 1 && dupSpecs[0].function.description === "v2");

	const { id } = await turn({ endpoint: base + "/call-one/dup", model: "m", api_key: "k" }, "call dup");
	const end = runEvents(id).find(e => e.kind === "toolEnd");
	check("dup registerTool: invokes replacement handler", end && end.ok && end.result === "v2");

	api.unregisterTool("dup");
	lastEcho = null;
	await turn({ endpoint: base + "/echo", model: "m", api_key: "k" }, "after unreg");
	check("dup registerTool: single unregisterTool removes it completely",
		!(lastEcho.tools || []).some(t => t.function.name === "dup"));
}

// --- test 3e: resolveTools filtering (["a"], [], ["unknown"], omitted) ---
resetTools();
{
	regTool("alpha", "a", { type: "object", properties: {} }, false, () => "a");
	regTool("beta", "b", { type: "object", properties: {} }, false, () => "b");

	lastEcho = null;
	await turn({ endpoint: base + "/echo", model: "m", api_key: "k", tools: ["alpha"] }, "sub");
	check("resolveTools: ['alpha'] sends only alpha",
		(lastEcho.tools || []).map(t => t.function.name).join(",") === "alpha");

	lastEcho = null;
	await turn({ endpoint: base + "/echo", model: "m", api_key: "k", tools: [] }, "none");
	check("resolveTools: [] sends no tools", !lastEcho.tools || lastEcho.tools.length === 0);

	lastEcho = null;
	await turn({ endpoint: base + "/echo", model: "m", api_key: "k", tools: ["unknown"] }, "unk");
	check("resolveTools: ['unknown'] sends no tools", !lastEcho.tools || lastEcho.tools.length === 0);

	lastEcho = null;
	await turn({ endpoint: base + "/echo", model: "m", api_key: "k" }, "all");
	check("resolveTools: omitted sends all tools",
		(lastEcho.tools || []).map(t => t.function.name).sort().join(",") === "alpha,beta");
}

// --- test 3f: mutating:true serialized vs mutating:false parallel --------
resetTools();
{
	let mutActive = 0, mutMaxActive = 0;
	regTool("mut_tool", "mutating", { type: "object", properties: { n: { type: "number" } } }, true, async () => {
		mutActive++;
		if (mutActive > mutMaxActive) mutMaxActive = mutActive;
		await sleep(60);
		mutActive--;
		return "m";
	});
	const { doneEvent: dm } = await turn({ endpoint: base + "/batch-tools/mut_tool", model: "m", api_key: "k" }, "mut");
	check("mutating:true runs calls serially", dm.error === "" && mutMaxActive === 1, `maxActive=${mutMaxActive}`);

	let parActive = 0, parMaxActive = 0;
	regTool("par_tool", "non-mutating", { type: "object", properties: { n: { type: "number" } } }, false, async () => {
		parActive++;
		if (parActive > parMaxActive) parMaxActive = parActive;
		await sleep(80);
		parActive--;
		return "p";
	});
	const { doneEvent: dp } = await turn({ endpoint: base + "/batch-tools/par_tool", model: "m", api_key: "k" }, "par");
	check("mutating:false runs async calls in parallel", dp.error === "" && parMaxActive === 2, `maxActive=${parMaxActive}`);
}

// --- test 4: send() continues the conversation ---------------------------
resetTools();
{
	const cfg = { endpoint: base + "/greedy", model: "m", api_key: "k" };
	const { id } = await turn(cfg, "one");
	api.send(id, JSON.stringify(cfg), "two");
	await doneEvent(id, 2);
	const hist = JSON.parse(api.sessionMessages(id));
	check("send: two user turns in history", hist.filter(m => m.role === "user").length === 2);
	check("send: system prompt seeded first", hist[0].role === "system");
	check("send: usage accumulated across turns", JSON.parse(api.usage(id)).prompt_tokens === 10);
}

// --- test 5: cancel -------------------------------------------------------
resetTools();
{
	const id = api.startRun(JSON.stringify({ endpoint: base + "/hanging", model: "m", api_key: "k" }), "hang");
	await sleep(150);
	api.cancel(id);
	const done = await doneEvent(id);
	check("cancel: done with cancellation error", /context canceled/.test(done.error));
}

// --- test 6: config errors & normalize() variations ----------------------
resetTools();
{
	const prevMinus1 = runEvents(-1).filter(e => e.kind === "done").length;
	const id = api.startRun("{ not json", "hi");
	const dBad = await doneEvent(-1, prevMinus1 + 1);
	check("bad config: rejected id and error event", id === -1 && /bad config/.test(dBad.error));

	// TUI-style config (base_url, no endpoint): posts to base_url + /chat/completions.
	lastReqURL = "";
	const { id: id2, doneEvent: d2 } = await turn({ base_url: base + "/echo", model: "m", api_key: "k" }, "hi");
	check("normalize: base_url appends /chat/completions", id2 > 0 && d2.error === "" && lastReqURL === "/echo/chat/completions", lastReqURL);

	// Trailing slash on base_url
	lastReqURL = "";
	await turn({ base_url: base + "/echo/", model: "m", api_key: "k" }, "hi");
	check("normalize: trailing slash stripped before /chat/completions", lastReqURL === "/echo/chat/completions", lastReqURL);

	// Full /chat/completions unchanged
	lastReqURL = "";
	await turn({ endpoint: base + "/echo/chat/completions", model: "m", api_key: "k" }, "hi");
	check("normalize: /chat/completions preserved", lastReqURL === "/echo/chat/completions", lastReqURL);

	// /completions preserved
	lastReqURL = "";
	await turn({ endpoint: base + "/echo/completions", model: "m", api_key: "k" }, "hi");
	check("normalize: /completions preserved", lastReqURL === "/echo/completions", lastReqURL);

	// endpoint takes precedence over base_url
	lastReqURL = "";
	await turn({ endpoint: base + "/echo/primary/chat/completions", base_url: base + "/echo/fallback", model: "m", api_key: "k" }, "hi");
	check("normalize: endpoint takes precedence over base_url", lastReqURL === "/echo/primary/chat/completions", lastReqURL);

	// neither endpoint nor base_url: rejected up front, no request sent (AND check latest -1 done!)
	const servedBefore = served;
	const beforeMissing = runEvents(-1).filter(e => e.kind === "done").length;
	const id3 = api.startRun(JSON.stringify({ model: "m", api_key: "k" }), "hi");
	const d3 = await doneEvent(-1, beforeMissing + 1);
	check("missing endpoint rejected", id3 === -1 && /endpoint/.test(d3.error), JSON.stringify(d3));
	check("missing endpoint made no request", served === servedBefore);
}

// --- test 6b: extra keys, api_key, temperature:0, max_tokens, max_tool_iterations ---
resetTools();
{
	lastEcho = null;
	lastAuth = "";
	const cfg = {
		endpoint: base + "/echo",
		model: "m",
		api_key: "secret-key-123",
		temperature: 0,
		max_tokens: 256,
		extra: { reasoning: { effort: "xhigh" }, provider: { order: ["Google"] } },
		headers: { "X-Custom-Header": "nemo-test" },
	};
	const { id, doneEvent: de } = await turn(cfg, "hi");
	const echo = lastEcho || {};
	check("extra: turn ok", de.error === "" && content(id) === "ok");
	check("api_key: Authorization Bearer header sent", lastAuth === "Bearer secret-key-123", lastAuth);
	check("headers: custom header sent", lastHeaders["x-custom-header"] === "nemo-test", JSON.stringify(lastHeaders));
	check("temperature: 0 preserved (not omitted)", echo.temperature === 0, JSON.stringify(echo.temperature));
	check("max_tokens: forwarded", echo.max_tokens === 256, JSON.stringify(echo.max_tokens));
	check("extra: reasoning merged verbatim", JSON.stringify(echo.reasoning) === JSON.stringify({ effort: "xhigh" }));
	check("extra: provider merged verbatim", JSON.stringify(echo.provider) === JSON.stringify({ order: ["Google"] }));
	check("extra: owned keys intact", echo.model === "m" && echo.stream === true);

	// Reserved key rejected up front.
	const servedBefore = served;
	const beforeRes = runEvents(-1).filter(e => e.kind === "done").length;
	const bad = api.startRun(JSON.stringify({ endpoint: base + "/greedy", model: "m", api_key: "k",
		extra: { max_tokens: 99, stream: false } }), "hi");
	const dBad = await doneEvent(-1, beforeRes + 1);
	check("extra: reserved key rejected", bad === -1 && /max_tokens/.test(dBad.error) && /stream/.test(dBad.error));
	check("extra: reserved key made no request", served === servedBefore);

	// Reserved header rejected up front.
	const beforeHdr = runEvents(-1).filter(e => e.kind === "done").length;
	const badHdr = api.startRun(JSON.stringify({ endpoint: base + "/greedy", model: "m", api_key: "k",
		headers: { Authorization: "Bearer nope" } }), "hi");
	const dBadHdr = await doneEvent(-1, beforeHdr + 1);
	check("headers: reserved header rejected", badHdr === -1 && /Authorization/.test(dBadHdr.error), JSON.stringify(dBadHdr));
	check("headers: reserved header made no request", served === servedBefore);

	// no extra: only nemo's owned keys are sent.
	lastEcho = null;
	await turn({ endpoint: base + "/echo", model: "m", api_key: "k" }, "hi");
	const keys = Object.keys(lastEcho || {}).sort().join(",");
	check("no extra: request has only nemo's keys",
		keys === ["messages", "model", "stream", "stream_options", "tool_choice", "tools"].sort().join(","), keys);

	// max_tool_iterations limit hit
	regTool("clock", "time", { type: "object", properties: {} }, false, () => "now");
	const { id: infId, doneEvent: dInf } = await turn({
		endpoint: base + "/infinite-tool", model: "m", api_key: "k", max_tool_iterations: 2,
	}, "loop");
	check("max_tool_iterations: stops after limit", /iteration|max/i.test(dInf.error), JSON.stringify(dInf));
	check("max_tool_iterations: ran at most 2 tool calls",
		runEvents(infId).filter(e => e.kind === "toolEnd").length === 2);
}

// --- test 6c: reasoning streaming & HTTP 500 retry + system notice -------
resetTools();
{
	const { id, doneEvent: de } = await turn({ endpoint: base + "/reasoning", model: "m", api_key: "k" }, "think");
	check("reasoning: deltas streamed", reasoning(id) === "step 1. step 2.", reasoning(id));
	check("reasoning: content streamed after reasoning", content(id) === "final answer" && de.error === "");

	flakyAttempts = 0;
	const { id: fid, doneEvent: fde } = await turn({ endpoint: base + "/flaky", model: "m", api_key: "k" }, "retry me");
	const fsys = runEvents(fid).filter(e => e.kind === "system").map(e => e.message).join("\n");
	check("retry: recovered after HTTP 500", fde.error === "" && content(fid) === "retried ok" && flakyAttempts === 2);
	check("retry: system notice emitted", /attempt 1|upstream|500/i.test(fsys), fsys);
}

// --- test 6d: defensive missing / wrong-type args on ALL exported funcs --
resetTools();
{
	let crashed = false;
	try {
		const r1 = api.setEvents();
		const r2 = api.setEvents("not-an-obj");
		const r3 = api.setEvents(null);
		const r4 = api.registerTool();
		const r5 = api.registerTool("   ", "", "", false, () => "x");
		const r6 = api.registerTool("badfn", "", "", false, "not-a-fn");
		const r7 = api.registerTool("badjson", "", "{bad", false, () => "x");
		api.unregisterTool();
		api.unregisterTool(123);
		const r8 = api.startRun();
		const r9 = api.send();
		const r10 = api.send("not-a-number", JSON.stringify({ endpoint: base + "/greedy" }), "hi");
		const r11 = api.send(NaN, JSON.stringify({ endpoint: base + "/greedy" }), "hi");
		const r12 = api.compact();
		const r13 = api.compact("nope", JSON.stringify({ endpoint: base + "/greedy" }), "");
		api.cancel();
		api.cancel("nope");
		const r14 = api.sessionMessages();
		const r15 = api.sessionMessages("nope");
		const r16 = api.usage();
		const r17 = api.usage("nope");

		check("defensive: setEvents rejects missing/non-object",
			typeof r1 === "string" && typeof r2 === "string" && typeof r3 === "string");
		check("defensive: registerTool validates missing/blank/fn/json",
			/name/.test(r4) && /name/.test(r5) && /function/.test(r6) && /JSON/.test(r7));
		check("defensive: startRun/send/compact return -1 on missing/bad args",
			r8 === -1 && r9 === -1 && r10 === -1 && r11 === -1 && r12 === -1 && r13 === -1);
		check("defensive: sessionMessages/usage return empty on missing/bad args",
			r14 === "" && r15 === "" && r16 === "" && r17 === "");
	} catch (err) {
		crashed = true;
		check("defensive: no panics on bad args", false, String(err));
	}
	if (!crashed) check("defensive: zero panics across all exported functions", true);
}

// --- test 7: supersede mid-streaming & mid-tool --------------------------
resetTools();
{
	// Mid-streaming supersede
	const id = api.startRun(JSON.stringify({ endpoint: base + "/hanging", model: "m", api_key: "k" }), "hang");
	await sleep(150);
	api.send(id, JSON.stringify({ endpoint: base + "/greedy", model: "m", api_key: "k" }), "go on");
	const done = await doneEvent(id);
	check("supersede mid-stream: follow-up answered", done.error === "" && content(id) === "hello");
	check("supersede mid-stream: exactly one done event", runEvents(id).filter(e => e.kind === "done").length === 1);
	check("supersede mid-stream: retired turn went quiet", runEvents(id).filter(e => e.kind === "done").every(e => e.usage));

	// Mid-tool supersede (slow async tool superseded by follow-up send)
	let resolveSlowTool;
	regTool("slow_sup", "slow", { type: "object", properties: {} }, false,
		() => new Promise(r => { resolveSlowTool = r; }));
	const sid = api.startRun(JSON.stringify({ endpoint: base + "/call-one/slow_sup", model: "m", api_key: "k" }), "start slow");
	for (let i = 0; i < 50 && !resolveSlowTool; i++) await sleep(20);
	check("supersede mid-tool: slow tool started", typeof resolveSlowTool === "function");
	api.send(sid, JSON.stringify({ endpoint: base + "/greedy", model: "m", api_key: "k" }), "supersede now");
	const sdone = await doneEvent(sid);
	resolveSlowTool("stale tool result");
	await sleep(50);
	check("supersede mid-tool: follow-up succeeded cleanly", sdone.error === "" && content(sid) === "hello");
	check("supersede mid-tool: exactly one done event", runEvents(sid).filter(e => e.kind === "done").length === 1);
}

// --- test 7b: concurrent multi-run multiplexing --------------------------
resetTools();
{
	const cfg = { endpoint: base + "/tag-reply", model: "m", api_key: "k" };
	const idA = api.startRun(JSON.stringify(cfg), "ALPHA");
	const idB = api.startRun(JSON.stringify(cfg), "BETA");
	const [dA, dB] = await Promise.all([doneEvent(idA), doneEvent(idB)]);
	check("multi-run: distinct run ids", idA !== idB && idA > 0 && idB > 0);
	check("multi-run: isolated content streams", dA.error === "" && dB.error === "" &&
		content(idA) === "reply:ALPHA" && content(idB) === "reply:BETA");
	const histA = JSON.parse(api.sessionMessages(idA));
	const histB = JSON.parse(api.sessionMessages(idB));
	check("multi-run: isolated histories",
		histA.some(m => m.content === "ALPHA") && !histA.some(m => m.content === "BETA") &&
		histB.some(m => m.content === "BETA") && !histB.some(m => m.content === "ALPHA"));
}

// --- test 7c: compaction via send("/compact") and raw api.compact() ------
resetTools();
{
	compactReqBodies = [];
	const ccfg = { endpoint: base + "/compact-ep", model: "m", api_key: "k" };
	// Register a dummy tool so /compact-ep distinguishes normal turns (parsed.tools present) from summarization (no tools).
	regTool("dummy", "d", { type: "object", properties: {} }, false, () => "d");

	const { id: cid } = await turn(ccfg, "turn one");
	api.send(cid, JSON.stringify(ccfg), "/compact focus on wasm");
	const cd = await doneEvent(cid, 2);
	const csys = runEvents(cid).filter(e => e.kind === "system").map(e => e.message).join("\n");
	const chist = JSON.parse(api.sessionMessages(cid));
	check("compact via send(/compact): done ok", cd.error === "");
	check("compact via send(/compact): system notice emitted", /compacted/.test(csys));
	check("compact via send(/compact): summary stored in history",
		chist.some(m => m.role === "user" && /Compacted in wasm/.test(m.content)));

	// Raw api.compact() immediately after with no new messages -> skipped.
	api.compact(cid, JSON.stringify(ccfg), "");
	const cd2 = await doneEvent(cid, 3);
	check("raw compact() twice: skipped", cd2.error === "" && cd2.skipped === true);

	// Raw api.compact() non-skipped with instructions and custom headers!
	compactReqBodies = [];
	compactReqHeaders = [];
	const ccfgHdr = { ...ccfg, headers: { "X-Compact-Hdr": "wasm-compact" } };
	const { id: cid2 } = await turn(ccfgHdr, "raw compact turn");
	api.compact(cid2, JSON.stringify(ccfgHdr), "preserve auth tokens");
	const cd3 = await doneEvent(cid2, 2);
	const sumPrompt = compactReqBodies.length ? JSON.stringify(compactReqBodies[0].messages) : "";
	check("raw compact() non-skipped: done ok & skipped=false", cd3.error === "" && cd3.skipped === false);
	check("raw compact() non-skipped: instructions forwarded", /preserve auth tokens/.test(sumPrompt), sumPrompt);
	check("raw compact() non-skipped: custom headers sent",
		compactReqHeaders.length > 0 && compactReqHeaders[0]["x-compact-hdr"] === "wasm-compact",
		JSON.stringify(compactReqHeaders));

	// Raw api.compact() error handling (upstream 500)
	const { id: cid3 } = await turn(ccfg, "turn before fail compact");
	api.compact(cid3, JSON.stringify({ endpoint: base + "/fail-500", model: "m", api_key: "k" }), "");
	const cd4 = await doneEvent(cid3, 2);
	check("raw compact() error surfaced", cd4.error !== "" && /500|permanent failure/i.test(cd4.error), JSON.stringify(cd4));

	// Raw api.compact() cancel mid-flight
	const { id: cid4 } = await turn(ccfg, "turn before cancel compact");
	api.compact(cid4, JSON.stringify({ endpoint: base + "/hanging", model: "m", api_key: "k" }), "");
	await sleep(150);
	api.cancel(cid4);
	const cd5 = await doneEvent(cid4, 2);
	check("raw compact() cancel surfaced", /context canceled/.test(cd5.error), JSON.stringify(cd5));
}

// --- test 8: nemo.js promise wrapper (the browser front end) -------------
resetTools();
{
	await import("./nemo.js");

	// Test Nemo.load() failure retry + concurrent idempotency!
	let failRejected = false;
	try {
		await globalThis.Nemo.load(async () => { throw new Error("transient load fail"); });
	} catch (e) {
		failRejected = /transient load fail/.test(e.message);
	}
	check("wrapper: Nemo.load() propagates failure and resets for retry", failRejected);

	let initCount = 0;
	const slowInst = async () => {
		initCount++;
		await sleep(40);
	};
	const [nemo1, nemo2] = await Promise.all([
		globalThis.Nemo.load(slowInst),
		globalThis.Nemo.load(slowInst),
	]);
	const nemo = await globalThis.Nemo.load(async () => { initCount++; });
	check("wrapper: Nemo.load() deduplicates concurrent calls and caches",
		initCount === 1 && nemo1 === nemo2 && nemo1 === nemo, `initCount=${initCount}`);

	// Tool spec validation: missing name, empty/whitespace name, Go error propagation.
	let specErr1 = "", specErr2 = "";
	try { nemo.registerTool({ run: () => "" }); } catch (e) { specErr1 = e.message; }
	try { nemo.registerTool({ name: "   ", run: () => "" }); } catch (e) { specErr2 = e.message; }
	check("wrapper: tool spec rejects missing/whitespace name", /name/.test(specErr1) && /name/.test(specErr2));

	// Plain object & array returns through wrapper (not "<object>"!).
	nemo.registerTool({
		name: "obj_tool",
		description: "returns plain object",
		run: async args => ({ echoed: args.v, arr: [1, 2] }),
	});
	nemo.registerTool({
		name: "arr_tool",
		description: "returns array",
		run: () => [10, 20],
	});
	const objRun = nemo.run({ endpoint: base + "/call-one/obj_tool", model: "m", api_key: "k" }, '{"v":"hi"}');
	const objEnds = [];
	objRun.onToolEnd(ev => objEnds.push(ev));
	await withTimeout(objRun.done, "obj_tool");
	check("wrapper: plain object return JSON-stringified",
		objEnds.length === 1 && objEnds[0].ok && objEnds[0].result === '{"echoed":"hi","arr":[1,2]}', JSON.stringify(objEnds));

	const arrRun = nemo.run({ endpoint: base + "/call-one/arr_tool", model: "m", api_key: "k" }, "arr");
	const arrEnds = [];
	arrRun.onToolEnd(ev => arrEnds.push(ev));
	await withTimeout(arrRun.done, "arr_tool");
	check("wrapper: array return JSON-stringified",
		arrEnds.length === 1 && arrEnds[0].ok && arrEnds[0].result === "[10,20]", JSON.stringify(arrEnds));

	nemo.unregisterTool("obj_tool");
	nemo.unregisterTool("arr_tool");
	lastEcho = null;
	await withTimeout(nemo.run({ endpoint: base + "/echo", model: "m", api_key: "k" }, "check unreg").done, "unreg echo");
	check("wrapper: unregisterTool removes tools", !lastEcho.tools || lastEcho.tools.length === 0);

	// Async tool + onToolStart + onToolEnd + onContent + onReasoning + onDisplay
	nemo.registerTool({
		name: "clock",
		description: "current time",
		parameters: { type: "object", properties: {} },
		run: async () => "2026-10-27",
	});

	const seen = { content: "", reasoning: "", toolStarts: [], toolEnds: [], displays: [] };
	const run = nemo.run({ endpoint: base + "/toolcall", model: "m", api_key: "k" }, "what time");
	run
		.onContent(ev => seen.content += ev.delta)
		.onReasoning(ev => seen.reasoning += ev.delta)
		.onToolStart(ev => seen.toolStarts.push(ev))
		.onToolEnd(ev => seen.toolEnds.push(ev))
		.onDisplay(ev => seen.displays.push(ev));
	const done1 = await withTimeout(run.done, "wrapper toolcall");
	check("wrapper: done resolved with usage", done1.error === "" && done1.usage.includes("23 in / 5 out"));
	check("wrapper: content events", seen.content === "Let me check. It is 2026-10-27.");
	check("wrapper: onToolStart fired", seen.toolStarts.length === 1 && seen.toolStarts[0].name === "clock");
	check("wrapper: tool ran through wrapper", seen.toolEnds.length === 1 && seen.toolEnds[0].result === "2026-10-27");
	check("wrapper: history()", run.history().some(m => m.role === "tool"));
	check("wrapper: usage()", run.usage().prompt_tokens === 23);

	// Verify onReasoning through wrapper
	await withTimeout(run.send("think", { endpoint: base + "/reasoning", model: "m", api_key: "k" }), "wrapper reasoning");
	check("wrapper: onReasoning fired", seen.reasoning === "step 1. step 2.", seen.reasoning);

	// Verify onDisplay listener dispatch plumbing
	nemo._dispatch("display", { run: run.id, text: "--- a\n+++ b" });
	check("wrapper: onDisplay fired", seen.displays.length === 1 && seen.displays[0].text === "--- a\n+++ b");

	const d2 = await withTimeout(run.send("again", { endpoint: base + "/greedy", model: "m", api_key: "k" }), "wrapper send");
	check("wrapper: send() resolves new done", d2.error === "");
	check("wrapper: usage accumulated", run.usage().prompt_tokens === 34);

	// Wrapper supersede: prior run.done resolves cleanly with superseded instead of hanging!
	const supRun = nemo.run({ endpoint: base + "/hanging", model: "m", api_key: "k" }, "hang1");
	const firstDone = supRun.done;
	await sleep(120);
	const secondDone = supRun.send("override", { endpoint: base + "/greedy", model: "m", api_key: "k" });
	const [rFirst, rSecond] = await withTimeout(Promise.all([firstDone, secondDone]), "wrapper supersede send");
	check("wrapper: supersede send() resolves prior done cleanly",
		rFirst.superseded === true && rFirst.error === "superseded", JSON.stringify(rFirst));
	check("wrapper: supersede send() resolves new done ok", rSecond.error === "", JSON.stringify(rSecond));

	// Wrapper compact supersede: prior run.done resolves cleanly!
	const supCompactRun = nemo.run({ endpoint: base + "/compact-ep", model: "m", api_key: "k" }, "seed");
	await withTimeout(supCompactRun.done, "seed compact supersede");
	const hangingTurn = supCompactRun.send("hang2", { endpoint: base + "/hanging", model: "m", api_key: "k" });
	await sleep(120);
	const compactTurn = supCompactRun.compact("focus", { endpoint: base + "/compact-ep", model: "m", api_key: "k" });
	const [rHang, rComp] = await withTimeout(Promise.all([hangingTurn, compactTurn]), "wrapper supersede compact");
	check("wrapper: supersede compact() resolves prior done cleanly",
		rHang.superseded === true && rHang.error === "superseded", JSON.stringify(rHang));
	check("wrapper: supersede compact() completes", rComp.error === "", JSON.stringify(rComp));

	// cancel through the wrapper
	let ondoneSeen = null;
	nemo.ondone = ev => ondoneSeen = ev;
	const h = nemo.run({ endpoint: base + "/hanging", model: "m", api_key: "k" }, "hang");
	await sleep(150);
	h.cancel();
	const d3 = await withTimeout(h.done, "wrapper cancel");
	check("wrapper: cancel resolves done", /context canceled/.test(d3.error));
	check("wrapper: global ondone fired", ondoneSeen !== null);

	// wrapper config validation: run() throws real reason; send() & compact() preserve prior valid config.
	let runErr = "";
	try {
		nemo.run({ endpoint: base + "/greedy", model: "m", api_key: "k", extra: { stream: false } }, "hi");
	} catch (e) { runErr = e.message; }
	check("wrapper: run() throws real rejection reason", /stream/.test(runErr));

	const badSend = await withTimeout(run.send("again", { endpoint: base + "/greedy", model: "m", api_key: "k", extra: { max_tokens: 1 } }), "bad send");
	check("wrapper: send() resolves done on rejected config", /max_tokens/.test(badSend.error));
	const afterBad = await withTimeout(run.send("still works"), "after bad send");
	check("wrapper: send() preserves prior config after rejection", afterBad.error === "");

	// Wrapper run.compact() bad config preservation + normal compact + second skip.
	const ccfg = { endpoint: base + "/compact-ep", model: "m", api_key: "k" };
	const wrun = nemo.run(ccfg, "wrapper turn");
	const wsys = [];
	wrun.onSystem(ev => wsys.push(ev.message));
	await withTimeout(wrun.done, "wrun turn");

	const badCompact = await withTimeout(wrun.compact("x", { endpoint: base + "/compact-ep", extra: { stream: false } }), "bad compact");
	check("wrapper: run.compact() resolves done on rejected config", /stream/.test(badCompact.error));

	const wd = await withTimeout(wrun.compact("keep everything"), "wrun compact after bad");
	check("wrapper: run.compact() preserves prior config after rejection", wd.error === "" && wd.skipped === false);
	check("wrapper: run.compact() emits system notice", wsys.some(m => /compacted/.test(m)));
	check("wrapper: run.compact() updated history",
		wrun.history().some(m => m.role === "user" && /Compacted in wasm/.test(m.content)));
	const wd2 = await withTimeout(wrun.compact(""), "wrun compact skip");
	check("wrapper: run.compact() twice skips", wd2.error === "" && wd2.skipped === true);
}

// --- wrap up --------------------------------------------------------------
console.log(`\n${failures === 0 ? "PASS" : failures + " FAILURES"} (${events.length} events, ${served} LLM POSTs)`);
for (const r of openSockets) r.destroy();
server.close();
process.exit(failures === 0 ? 0 : 1);
