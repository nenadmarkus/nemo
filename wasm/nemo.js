// nemo.js — browser glue for nemo.wasm.
//
// The wasm module (wasm/main.go) exports a low-level API on
// globalThis.nemo; this file wraps it in a promise/event front end:
//
//   const nemo = await Nemo.load();             // instantiate (idempotent)
//   nemo.registerTool({                         // tools run in the page
//     name: "get_time",
//     description: "current time in the browser",
//     parameters: {type: "object", properties: {}},
//     run: async () => new Date().toISOString(),
//   });
//   const run = nemo.run(config, "prompt");     // starts a conversation
//   run.onContent(d => ...); run.onReasoning(d => ...);
//   await run.done;                             // resolves with the done event
//   await run.send("follow-up");                // same conversation
//   await run.compact("focus on auth");         // compact older history
//   run.cancel();                               // abort mid-stream
//
// config = {endpoint, api_key, model, temperature?, max_tokens?,
// context_window?, compaction?, system_prompt?, max_tool_iterations?,
// tools? (array of tool names), extra? (any other request-body keys,
// e.g. {reasoning:{effort:"xhigh"}})}.
//
// The browser talks to the LLM endpoint directly (the wasm module uses
// fetch), so the endpoint must send CORS headers allowing your origin.
// API keys stay in the browser: serve over HTTPS and prefer a
// spend-limited key.
(function (global) {
	"use strict";

	// Capture this script's directory synchronously at evaluation time,
	// while document.currentScript is still populated.
	const SCRIPT_DIR = (() => {
		const el = typeof document !== "undefined" ? document.currentScript : null;
		return el && el.src ? el.src.replace(/[^/]*$/, "") : "";
	})();

	let api = null;
	let loading = null;

	// load(instantiate?) returns the wasm-backed API, instantiating the
	// module on the first call (deduplicating concurrent calls, and
	// allowing retry after failure); instantiate defaults to a loader that
	// fetches ./wasm_exec.js and ./nemo.wasm relative to this file.
	function load(instantiate) {
		if (api) return Promise.resolve(api);
		if (loading) return loading;
		loading = (async () => {
			try {
				await (instantiate || defaultInstantiate)();
				if (!global.nemo || typeof global.nemo.startRun !== "function") {
					throw new Error("nemo.wasm did not install globalThis.nemo");
				}
				api = new NemoApi(global.nemo);
				return api;
			} catch (err) {
				loading = null;
				throw err;
			}
		})();
		return loading;
	}

	async function defaultInstantiate() {
		await loadScript(SCRIPT_DIR + "wasm_exec.js");
		// ArrayBuffer + instantiate (not instantiateStreaming): works
		// regardless of the server's wasm Content-Type.
		const resp = await fetch(SCRIPT_DIR + "nemo.wasm");
		if (!resp.ok) {
			throw new Error(`failed to fetch nemo.wasm: HTTP ${resp.status} ${resp.statusText}`);
		}
		const bytes = await resp.arrayBuffer();
		const go = new global.Go();
		const { instance } = await WebAssembly.instantiate(bytes, go.importObject);
		go.run(instance); // no await: wasm main parks forever by design
	}

	function loadScript(src) {
		return new Promise((resolve, reject) => {
			const s = document.createElement("script");
			s.src = src;
			s.onload = resolve;
			s.onerror = () => reject(new Error("failed to load " + src));
			document.head.appendChild(s);
		});
	}

	global.Nemo = { load };

	// NemoApi wraps one instantiated wasm module.
	class NemoApi {
		constructor(raw) {
			this.raw = raw;
			this._runs = new Map();
			this.ondone = null; // optional: every done event, all runs
			raw.setEvents({
				reasoning: ev => this._dispatch("reasoning", JSON.parse(ev)),
				content: ev => this._dispatch("content", JSON.parse(ev)),
				system: ev => this._dispatch("system", JSON.parse(ev)),
				toolStart: ev => this._dispatch("toolStart", JSON.parse(ev)),
				toolEnd: ev => this._dispatch("toolEnd", JSON.parse(ev)),
				display: ev => this._dispatch("display", JSON.parse(ev)),
				done: ev => this._finish(JSON.parse(ev)),
			});
		}

		// registerTool(spec) adds or replaces a tool. spec = {name, description,
		// parameters (JSON-schema object, optional), mutating (bool),
		// run(args) -> string | {result} | {error} | plain object/array, possibly async}.
		registerTool(spec) {
			if (!spec || typeof spec.name !== "string" || !spec.name.trim() || typeof spec.run !== "function") {
				throw new Error("tool spec needs non-empty name and run(args)");
			}
			const err = this.raw.registerTool(
				spec.name,
				spec.description || "",
				JSON.stringify(spec.parameters || { type: "object", properties: {} }),
				!!spec.mutating,
				argsJSON => Promise.resolve()
					.then(() => spec.run(JSON.parse(argsJSON)))
					.then(
						out => {
							if (out && typeof out === "object") {
								if (!Array.isArray(out) && (
									Object.prototype.hasOwnProperty.call(out, "result") ||
									Object.prototype.hasOwnProperty.call(out, "error")
								)) {
									return out;
								}
								return { result: JSON.stringify(out) };
							}
							return { result: String(out) };
						},
						err => ({ error: errMessage(err) })
					)
			);
			if (err) throw new Error(err);
			return this;
		}

		unregisterTool(name) {
			this.raw.unregisterTool(name);
		}

		// run(config, prompt) starts a conversation and returns its handle.
		run(config, prompt) {
			const cfg = config || {};
			this._lastRejection = "";
			const id = this.raw.startRun(JSON.stringify(cfg), prompt || "");
			if (id < 0) throw new Error(this._lastRejection || "startRun rejected the config");
			const handle = new RunHandle(this, id, cfg);
			this._runs.set(id, handle);
			return handle;
		}

		_dispatch(kind, ev) {
			const run = this._runs.get(ev.run);
			if (run) run._emit(kind, ev);
		}

		_finish(ev) {
			if (ev.run === -1 && ev.error) this._lastRejection = ev.error;
			const run = this._runs.get(ev.run);
			if (run) run._done(ev);
			if (this.ondone) this.ondone(ev);
		}
	}

	// RunHandle is one conversation.
	class RunHandle {
		constructor(api, id, config) {
			this.id = id;
			this.api = api;
			this._config = config;
			this._listeners = {};
			this._donePending = false;
			this._resolveDone = null;
			this._newDone();
		}

		// on(kind, fn) subscribes; kind = reasoning | content | system |
		// toolStart | toolEnd | display. Returns this for chaining.
		on(kind, fn) {
			(this._listeners[kind] || (this._listeners[kind] = [])).push(fn);
			return this;
		}
		onReasoning(fn) { return this.on("reasoning", fn); }
		onContent(fn) { return this.on("content", fn); }
		onSystem(fn) { return this.on("system", fn); }
		onToolStart(fn) { return this.on("toolStart", fn); }
		onToolEnd(fn) { return this.on("toolEnd", fn); }
		onDisplay(fn) { return this.on("display", fn); }

		// send(message, config?) appends a follow-up turn on the same
		// conversation. config defaults to the one this run started with.
		// If a prior turn is still in flight, its done promise resolves
		// cleanly with {run, error: "superseded", superseded: true}.
		// Returns the new done promise.
		send(message, config) {
			const cfg = config || this._config;
			const done = this._newDone();
			const id = this.api.raw.send(this.id, JSON.stringify(cfg), message);
			if (id >= 0) this._config = cfg;
			return done;
		}

		// compact(instructions?, config?) compacts older session history.
		// config defaults to the one this run started with.
		// If a prior turn is still in flight, its done promise resolves
		// cleanly with {run, error: "superseded", superseded: true}.
		// Returns the new done promise.
		compact(instructions, config) {
			const cfg = config || this._config;
			const done = this._newDone();
			const id = this.api.raw.compact(this.id, JSON.stringify(cfg), instructions || "");
			if (id >= 0) this._config = cfg;
			return done;
		}

		// cancel aborts the running turn; done then resolves with the
		// cancellation error.
		cancel() { this.api.raw.cancel(this.id); }

		// history() returns the session's messages.
		history() { return JSON.parse(this.api.raw.sessionMessages(this.id) || "[]"); }

		// usage() returns the session's cumulative token/cost accounting.
		usage() { return JSON.parse(this.api.raw.usage(this.id) || "{}"); }

		_newDone() {
			if (this._donePending && this._resolveDone) {
				const prev = this._resolveDone;
				this._donePending = false;
				this._resolveDone = null;
				prev({ run: this.id, error: "superseded", superseded: true });
			}
			this._donePending = true;
			this.done = new Promise(resolve => { this._resolveDone = resolve; });
			return this.done;
		}

		_emit(kind, ev) {
			const l = this._listeners[kind];
			if (l) for (const fn of l) fn(ev);
		}
		_done(ev) {
			if (this._donePending && this._resolveDone) {
				const resolve = this._resolveDone;
				this._donePending = false;
				this._resolveDone = null;
				resolve(ev);
			}
		}
	}

	function errMessage(err) {
		if (err && typeof err === "object" && typeof err.message === "string") return err.message;
		return String(err);
	}
})(globalThis);
