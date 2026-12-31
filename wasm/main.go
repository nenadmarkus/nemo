//go:build js && wasm

// Command nemo-wasm is the nemo agent library compiled to WebAssembly
// (GOOS=js GOARCH=wasm) for the browser: the same streaming tool-use loop
// as the terminal client, with tools supplied from JavaScript at runtime.
//
// Tools are registered from JS (async handlers supported via Promises) and
// every Run callback is forwarded across the bridge as one JSON event.
// LLM traffic goes through Go's net/http, which maps onto the browser
// fetch() API — so the wasm module talks to any OpenAI-compatible
// endpoint directly from the page, subject to the endpoint's CORS policy.
//
// Note for Node.js hosts (such as smoke.mjs): net/http/roundtrip_js.go
// decides jsFetchDisabled during net/http package initialization (before
// main.init) by checking whether globalThis.process.argv0 starts with
// "node". Browsers have no process.argv0; Node hosts must mask
// globalThis.process.argv0 before calling go.run(instance) so net/http
// stays on the fetch() path.
//
// Build (see build.sh):
//
//	GOOS=js GOARCH=wasm go build -o nemo.wasm ./wasm
//
// and load wasm_exec.js + nemo.wasm next to index.html.
//
// JS surface, exported under globalThis.nemo by main():
//
//	nemo.registerTool(name, desc, paramsJSON, mutating, fn)
//	    fn(argsJSON: string) -> string | Promise<string> | {result} | {error}
//	nemo.unregisterTool(name)
//	nemo.setEvents({reasoning, content, system, toolStart, toolEnd,
//	                display, done})     each optional, receives one object
//	nemo.startRun(configJSON, prompt) -> run id (exchange runs async)
//	nemo.send(runID, configJSON, message) -> run id (follow-up turn)
//	nemo.compact(runID, configJSON, instructions) -> run id (compact session)
//	nemo.cancel(runID)
//	nemo.sessionMessages(runID)       -> JSON string of the history
//	nemo.usage(runID)                 -> JSON string of token/cost usage
//
// configJSON accepts both {"endpoint": "<full chat-completions URL>"} and
// the terminal client's schema {"base_url": "<API root>"} (…/chat/completions
// is appended automatically), so one config works in both front ends.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"syscall/js"
	"time"

	"nemo"
)

// ---------------------------------------------------------------------------
// Mid-stream cancellation for js/wasm fetch() responses.
// ---------------------------------------------------------------------------
//
// Go's net/http/roundtrip_js.go wires AbortController only until fetch()
// returns response headers; once RoundTrip returns a streaming body
// (streamReader), cancelling req.Context() does not cancel an in-flight
// reader.read(). Wrapping http.DefaultTransport closes resp.Body (which
// calls ReadableStreamDefaultReader.cancel()) on ctx.Done(), so clicking
// Stop or superseding a turn cancels mid-SSE-stream promptly too.

func init() {
	if base := http.DefaultTransport; base != nil {
		http.DefaultTransport = &cancellableTransport{base: base}
	}
}

type cancellableTransport struct {
	base http.RoundTripper
}

func (t *cancellableTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	ctx := req.Context()
	if ctx.Done() == nil {
		return resp, nil
	}
	body := &cancellableBody{
		rc:   resp.Body,
		ctx:  ctx,
		done: make(chan struct{}),
	}
	go func() {
		select {
		case <-ctx.Done():
			body.closeUnderlying()
		case <-body.done:
		}
	}()
	resp.Body = body
	return resp, nil
}

type cancellableBody struct {
	rc        io.ReadCloser
	ctx       context.Context
	done      chan struct{}
	doneOnce  sync.Once
	closeOnce sync.Once
	closeErr  error
}

func (b *cancellableBody) closeUnderlying() error {
	b.closeOnce.Do(func() {
		b.closeErr = b.rc.Close()
	})
	return b.closeErr
}

func (b *cancellableBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if err != nil && b.ctx.Err() != nil {
		return n, b.ctx.Err()
	}
	return n, err
}

func (b *cancellableBody) Close() error {
	b.doneOnce.Do(func() { close(b.done) })
	return b.closeUnderlying()
}

// ---------------------------------------------------------------------------
// Event bridge: Go -> JS.
// ---------------------------------------------------------------------------

// eventNames are the sink keys setEvents accepts; every callback receives
// one plain JS object (decoded from one JSON string per call).
var eventNames = []string{"reasoning", "content", "system", "toolStart", "toolEnd", "display", "done"}

var (
	eventsMu sync.RWMutex
	events   = map[string]js.Value{}
)

// emitEvent forwards one event payload to its JS sink as JSON. Handlers run on
// arbitrary goroutines (streaming callbacks, parallel tools); a JS-side
// throw must not take the module down, so panics are recovered.
func emitEvent(event string, payload any) {
	eventsMu.RLock()
	fn, ok := events[event]
	eventsMu.RUnlock()
	if !ok || fn.Type() != js.TypeFunction {
		return
	}
	data, err := json.Marshal(payload)
	if err != nil {
		data = []byte(fmt.Sprintf(`{"error":%q}`, err.Error()))
	}
	defer func() { _ = recover() }() // a throwing sink must not kill the run
	fn.Invoke(string(data))
}

// setEvents(eventsObj) installs any subset of the sinks; see eventNames.
func setEventsJS() js.Func {
	return js.FuncOf(func(this js.Value, args []js.Value) any {
		obj := jsArg(args, 0)
		if obj.Type() != js.TypeObject {
			return fmt.Sprintf("setEvents: expected an object, got %s", obj.Type())
		}
		eventsMu.Lock()
		defer eventsMu.Unlock()
		for _, name := range eventNames {
			if v := obj.Get(name); v.Type() == js.TypeFunction {
				events[name] = v
			}
		}
		return nil
	})
}

// ---------------------------------------------------------------------------
// Tool bridge: JS -> Go.
// ---------------------------------------------------------------------------

var (
	toolsMu sync.RWMutex
	jsTools []nemo.Tool
)

// registerTool(name, description, paramsJSON, mutating, fn) adds or replaces
// a tool whose handler is the JS function fn. fn receives the call arguments
// as a JSON string and returns the result as a string, a Promise resolving
// to one, an object {result: "..."} / {error: "..."}, or a JSON-serializable
// object/array.
func registerToolJS() js.Func {
	return js.FuncOf(func(this js.Value, args []js.Value) any {
		name := jsString(args, 0)
		desc := jsString(args, 1)
		paramsJSON := jsString(args, 2)
		mutating := jsArg(args, 3).Truthy()
		fn := jsArg(args, 4)

		if strings.TrimSpace(name) == "" {
			return "registerTool: name is required"
		}
		if fn.Type() != js.TypeFunction {
			return fmt.Sprintf("registerTool %s: handler must be a function", name)
		}

		var params map[string]any
		if paramsJSON != "" {
			if err := json.Unmarshal([]byte(paramsJSON), &params); err != nil {
				return fmt.Sprintf("registerTool %s: bad params JSON: %v", name, err)
			}
		}

		handler := js.ValueOf(fn) // own reference, independent of registry state
		toolsMu.Lock()
		jsTools = upsertTool(jsTools, nemo.Tool{
			Name:        name,
			Description: desc,
			Parameters:  params,
			Mutating:    mutating,
			Handler: func(ctx context.Context, callArgs map[string]any) (string, error) {
				argsJSON, err := json.Marshal(callArgs)
				if err != nil {
					return "", err
				}
				return callJS(ctx, handler, string(argsJSON))
			},
		})
		toolsMu.Unlock()
		return nil
	})
}

// unregisterTool(name) drops a previously registered tool; unknown names
// are ignored. Safe while a run is active (running calls keep their own
// handler references).
func unregisterToolJS() js.Func {
	return js.FuncOf(func(this js.Value, args []js.Value) any {
		name := jsString(args, 0)
		toolsMu.Lock()
		jsTools = removeTool(jsTools, name)
		toolsMu.Unlock()
		return nil
	})
}

// jsString returns args[i] as a string when it is one, "" otherwise (a
// missing or non-string argument must not panic the bridge).
func jsString(args []js.Value, i int) string {
	if v := jsArg(args, i); v.Type() == js.TypeString {
		return v.String()
	}
	return ""
}

// jsArg returns args[i], or js.Undefined() when absent — Go's js.Value
// indexing panics on out-of-range, a missing argument must not.
func jsArg(args []js.Value, i int) js.Value {
	if i < len(args) {
		return args[i]
	}
	return js.Undefined()
}

// optionalInt reads args[i] as an integer, -1 when absent, non-numeric, or
// non-finite.
func optionalInt(args []js.Value, i int) int {
	v := jsArg(args, i)
	if v.Type() != js.TypeNumber {
		return -1
	}
	f := v.Float()
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return -1
	}
	return v.Int()
}

// callJS invokes a JS tool handler and waits — without spinning the event
// loop — for a synchronous return value or a Promise/thenable to settle.
// Synchronous JS throws are surfaced as errors. For thenables, the JS
// callback wrappers are released via sync.Once only when the Promise
// actually settles (not on ctx.Done), preventing use-after-Release panics
// if a cancelled Promise resolves or rejects later.
func callJS(ctx context.Context, fn js.Value, argsJSON string) (string, error) {
	// Invoke the JS handler synchronously, capturing any synchronous JS throw.
	var (
		ret     js.Value
		callErr error
	)
	func() {
		defer func() {
			if r := recover(); r != nil {
				callErr = recoverError(r)
			}
		}()
		ret = fn.Invoke(argsJSON)
	}()
	if callErr != nil {
		return "", callErr
	}

	// Only allocate Promise callbacks when ret is actually a thenable.
	isThenable := (ret.Type() == js.TypeObject || ret.Type() == js.TypeFunction) &&
		ret.Get("then").Type() == js.TypeFunction
	if !isThenable {
		return parseJSOutcome(ret, false)
	}

	type outcome struct {
		val string
		err error
	}
	res := make(chan outcome, 1)

	var (
		releaseOnce sync.Once
		then, catch js.Func
	)
	release := func() {
		releaseOnce.Do(func() {
			then.Release()
			catch.Release()
		})
	}

	then = js.FuncOf(func(this js.Value, a []js.Value) any {
		release()
		val, err := parseJSOutcome(jsArg(a, 0), false)
		select {
		case res <- outcome{val: val, err: err}:
		default:
		}
		return nil
	})
	catch = js.FuncOf(func(this js.Value, a []js.Value) any {
		release()
		val, err := parseJSOutcome(jsArg(a, 0), true)
		select {
		case res <- outcome{val: val, err: err}:
		default:
		}
		return nil
	})

	// Attach via two-argument then(onFulfilled, onRejected) so both native
	// Promises and custom thenables settle cleanly without an unhandled
	// rejection. Release immediately if attaching throws synchronously.
	var attachErr error
	func() {
		defer func() {
			if r := recover(); r != nil {
				release()
				attachErr = recoverError(r)
			}
		}()
		ret.Call("then", then, catch)
	}()
	if attachErr != nil {
		return "", attachErr
	}

	select {
	case o := <-res:
		return o.val, o.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// parseJSOutcome converts a JS return value or rejection into (val, err).
// Panics from hostile getters are recovered into errors.
func parseJSOutcome(v js.Value, isErr bool) (val string, err error) {
	defer func() {
		if r := recover(); r != nil {
			val = ""
			err = fmt.Errorf("tool handler panicked: %v", r)
		}
	}()
	if isErr {
		return "", errors.New(errMessage(v))
	}
	if v.Type() == js.TypeObject || v.Type() == js.TypeFunction {
		if e := v.Get("error"); e.Type() == js.TypeString {
			return "", errors.New(e.String())
		} else if !e.IsUndefined() && !e.IsNull() {
			return "", errors.New(errMessage(e))
		}
		if r := v.Get("result"); r.Type() == js.TypeString {
			return r.String(), nil
		} else if !r.IsUndefined() {
			return jsValueToString(r), nil
		}
	}
	return jsValueToString(v), nil
}

// jsValueToString formats a JS value for tool output: strings verbatim,
// plain objects/arrays as JSON, and primitives via JS String(v) (avoiding
// Go's "<number: ...>" / "<object>" formatting).
func jsValueToString(v js.Value) string {
	switch v.Type() {
	case js.TypeString:
		return v.String()
	case js.TypeObject:
		if s := jsJSONStringify(v); s != "" {
			return s
		}
		return js.Global().Call("String", v).String()
	default:
		return js.Global().Call("String", v).String()
	}
}

// jsJSONStringify calls JSON.stringify(v), returning "" if serialization
// fails or produces undefined.
func jsJSONStringify(v js.Value) (out string) {
	defer func() { _ = recover() }()
	s := js.Global().Get("JSON").Call("stringify", v)
	if s.Type() == js.TypeString {
		return s.String()
	}
	return ""
}

// recoverError converts a recovered panic value (including js.Error) into an error.
func recoverError(r any) error {
	if je, ok := r.(js.Error); ok {
		return errors.New(errMessage(je.Value))
	}
	if e, ok := r.(error); ok {
		return e
	}
	return fmt.Errorf("%v", r)
}

// errMessage extracts a readable message from a rejected/thrown JS value:
// Error objects (.message), strings, or String(v) otherwise.
func errMessage(v js.Value) string {
	if v.Type() == js.TypeObject || v.Type() == js.TypeFunction {
		if m := v.Get("message"); m.Type() == js.TypeString {
			return m.String()
		}
	}
	if v.Type() == js.TypeString {
		return v.String()
	}
	return js.Global().Call("String", v).String()
}

// ---------------------------------------------------------------------------
// Runs: config + prompt in, events out.
// ---------------------------------------------------------------------------

// run is one conversation: a session plus its cancellation and turn lifecycle.
// session is exclusively accessed by the currently executing turn goroutine
// (each superseding turn waits on prevDone before touching session).
// messagesJSON and usageSnap mirror the latest completed session state under
// mu so sessionMessages() and usage() never race with an active turn and never
// block on outbound HTTP calls.
type run struct {
	mu           sync.Mutex
	session      *nemo.Session
	cancel       context.CancelFunc
	done         chan struct{} // closed when the current turn goroutine exits
	gen          int           // turn generation owning event emission
	messagesJSON string
	usageSnap    nemo.Usage
}

func (r *run) snapshotSession() {
	b, err := json.Marshal(r.session.Messages)
	u := r.session.Usage
	r.mu.Lock()
	if err == nil {
		r.messagesJSON = string(b)
	}
	r.usageSnap = u
	r.mu.Unlock()
}

func (r *run) usageString() string {
	r.mu.Lock()
	u := r.usageSnap
	r.mu.Unlock()
	return u.String()
}

var (
	runMu  sync.Mutex
	runCtr int
	runMap = map[int]*run{}
)

// resolveTools picks the run's tool set: all JS-registered tools by
// default, or the named subset when config.tools is an array of names.
func resolveTools(cfgTools json.RawMessage) []nemo.Tool {
	toolsMu.RLock()
	defer toolsMu.RUnlock()
	return filterTools(jsTools, cfgTools)
}

// newRun registers a run and starts its goroutine.
func newRun(cfg runConfig, tools []nemo.Tool, prompt string) int {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	r := &run{
		session:      nemo.NewSession(),
		cancel:       cancel,
		done:         done,
		messagesJSON: "[]",
	}

	runMu.Lock()
	runCtr++
	id := runCtr
	runMap[id] = r
	runMu.Unlock()

	go driveRun(id, ctx, nil, done, 0, r, cfg, tools, prompt)
	return id
}

// driveRun executes one exchange, forwarding every callback across the
// bridge as a JSON event and finishing with a done event. All events
// carry the run id so a UI can multiplex several runs. Emission stops
// the moment the run's generation advances (a send()/compact() on the
// same id superseded this turn), so a slow retiring turn emits nothing
// that would collide with the successor's events.
func driveRun(id int, ctx context.Context, prevDone <-chan struct{}, done chan struct{}, genSnapshot int, r *run, cfg runConfig, tools []nemo.Tool, prompt string) {
	defer close(done)

	// alive reports whether this turn still owns the run's events.
	alive := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.gen == genSnapshot
	}

	// emit forwards one event unless the turn was superseded.
	emit := func(event string, payload map[string]any) {
		if !alive() {
			return
		}
		payload["run"] = id
		emitEvent(event, payload)
	}

	// Wait for any superseded predecessor to finish before touching r.session.
	if prevDone != nil {
		select {
		case <-prevDone:
			if ctx.Err() != nil {
				emit("done", map[string]any{"error": errString(ctx.Err()), "usage": r.usageString()})
				return
			}
		case <-ctx.Done():
			emit("done", map[string]any{"error": errString(ctx.Err()), "usage": r.usageString()})
			<-prevDone // ensure predecessor releases r.session before our done closes
			return
		}
	}

	// A panic must not kill the module; snapshot session state and report it
	// as this turn's done event — unless already superseded.
	snapped := false
	defer func() {
		if !snapped {
			r.snapshotSession()
		}
		if rec := recover(); rec != nil {
			emit("done", map[string]any{"error": fmt.Sprintf("panic: %v", rec)})
		}
	}()

	ag := &nemo.Agent{
		Endpoint:          cfg.Endpoint,
		APIKey:            cfg.APIKey,
		Model:             cfg.Model,
		Extra:             cfg.Extra,
		Headers:           cfg.Headers,
		Temperature:       cfg.Temperature,
		MaxTokens:         cfg.MaxTokens,
		MaxToolIterations: cfg.MaxIter,
		ContextWindow:     cfg.ContextWindow,
		Compaction:        cfg.Compaction,
		SystemPrompt:      nemo.ResolveSystemPrompt(cfg.SystemPrompt),
		Tools:             tools,
	}

	// Diff previews from write/edit ride along as display events.
	ctx = nemo.WithDisplay(ctx, func(s string) { emit("display", map[string]any{"text": s}) })

	err := ag.Run(ctx, r.session, prompt,
		func(s string) { emit("reasoning", map[string]any{"delta": s}) },
		func(s string) { emit("content", map[string]any{"delta": s}) },
		func(s string) { emit("system", map[string]any{"message": s}) },
		func(callID, name, a string) {
			emit("toolStart", map[string]any{"id": callID, "name": name, "args": json.RawMessage(orObject(a))})
		},
		func(callID, name, a string, ok bool, detail string) {
			evt := map[string]any{"id": callID, "name": name,
				"args": json.RawMessage(orObject(a)), "ok": ok}
			if ok {
				evt["result"] = detail
			} else {
				evt["error"] = detail
			}
			emit("toolEnd", evt)
		},
	)

	r.snapshotSession()
	snapped = true
	emit("done", map[string]any{"error": errString(err), "usage": r.usageString()})
}

// send(runID, configJSON, message) continues a conversation on its
// existing session. A still-running exchange is superseded: its context
// is cancelled and its events stop (generation advanced), and the new
// turn waits for it to unwind before owning the session. Unknown ids or
// bad configs fail with a done event.
func sendJS() js.Func {
	return js.FuncOf(func(this js.Value, args []js.Value) any {
		id := optionalInt(args, 0)
		cfgJSON, message := jsString(args, 1), jsString(args, 2)

		var cfg runConfig
		if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
			emitEvent("done", map[string]any{"run": id, "error": fmt.Sprintf("bad config: %v", err)})
			return -1
		}
		if err := cfg.normalize(); err != nil {
			emitEvent("done", map[string]any{"run": id, "error": err.Error()})
			return -1
		}

		runMu.Lock()
		r, ok := runMap[id]
		runMu.Unlock()
		if !ok {
			emitEvent("done", map[string]any{"run": id, "error": fmt.Sprintf("no such run: %d", id)})
			return -1
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		r.mu.Lock()
		r.gen++ // supersede the in-flight turn, if any
		gen := r.gen
		prevCancel := r.cancel
		prevDone := r.done
		r.cancel = cancel
		r.done = done
		r.mu.Unlock()

		if prevCancel != nil {
			prevCancel()
		}
		go driveRun(id, ctx, prevDone, done, gen, r, cfg, resolveTools(cfg.Tools), message)
		return id
	})
}

// driveCompact compacts an existing session asynchronously, forwarding system
// notices and finishing with a done event (same generation/supersede rules as
// driveRun).
func driveCompact(id int, ctx context.Context, prevDone <-chan struct{}, done chan struct{}, genSnapshot int, r *run, cfg runConfig, instructions string) {
	defer close(done)

	alive := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.gen == genSnapshot
	}

	emit := func(event string, payload map[string]any) {
		if !alive() {
			return
		}
		payload["run"] = id
		emitEvent(event, payload)
	}

	if prevDone != nil {
		select {
		case <-prevDone:
			if ctx.Err() != nil {
				emit("done", map[string]any{"error": errString(ctx.Err()), "usage": r.usageString()})
				return
			}
		case <-ctx.Done():
			emit("done", map[string]any{"error": errString(ctx.Err()), "usage": r.usageString()})
			<-prevDone
			return
		}
	}

	snapped := false
	defer func() {
		if !snapped {
			r.snapshotSession()
		}
		if rec := recover(); rec != nil {
			emit("done", map[string]any{"error": fmt.Sprintf("panic: %v", rec)})
		}
	}()

	ag := &nemo.Agent{
		Endpoint:      cfg.Endpoint,
		APIKey:        cfg.APIKey,
		Model:         cfg.Model,
		Extra:         cfg.Extra,
		Headers:       cfg.Headers,
		Temperature:   cfg.Temperature,
		MaxTokens:     cfg.MaxTokens,
		ContextWindow: cfg.ContextWindow,
		Compaction:    cfg.Compaction,
		SystemPrompt:  nemo.ResolveSystemPrompt(cfg.SystemPrompt),
	}

	res, err := ag.Compact(ctx, r.session, instructions, func(s string) {
		emit("system", map[string]any{"message": s})
	})
	skipped := res != nil && res.Skipped
	if err == nil && skipped {
		emit("system", map[string]any{"message": "nothing to compact"})
	}
	r.snapshotSession()
	snapped = true
	emit("done", map[string]any{
		"error":   errString(err),
		"usage":   r.usageString(),
		"skipped": skipped,
	})
}

// compact(runID, configJSON, instructions) compacts older history in an
// existing session, superseding any in-flight turn on runID the same way
// send() does. Unknown ids or invalid configs fail with a done event.
func compactJS() js.Func {
	return js.FuncOf(func(this js.Value, args []js.Value) any {
		id := optionalInt(args, 0)
		cfgJSON, instructions := jsString(args, 1), jsString(args, 2)

		var cfg runConfig
		if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
			emitEvent("done", map[string]any{"run": id, "error": fmt.Sprintf("bad config: %v", err)})
			return -1
		}
		if err := cfg.normalize(); err != nil {
			emitEvent("done", map[string]any{"run": id, "error": err.Error()})
			return -1
		}

		runMu.Lock()
		r, ok := runMap[id]
		runMu.Unlock()
		if !ok {
			emitEvent("done", map[string]any{"run": id, "error": fmt.Sprintf("no such run: %d", id)})
			return -1
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		r.mu.Lock()
		r.gen++
		gen := r.gen
		prevCancel := r.cancel
		prevDone := r.done
		r.cancel = cancel
		r.done = done
		r.mu.Unlock()

		if prevCancel != nil {
			prevCancel()
		}
		go driveCompact(id, ctx, prevDone, done, gen, r, cfg, instructions)
		return id
	})
}

// startRun(configJSON, prompt) starts a conversation on a fresh session
// and returns its id; the exchange reports through the event sinks and
// ends with a done event. Invalid config fails fast: the id is -1 and
// the reason arrives as a done event.
func startRunJS() js.Func {
	return js.FuncOf(func(this js.Value, args []js.Value) any {
		return turn(jsString(args, 0), jsString(args, 1))
	})
}

// turn validates the config and starts a new conversation.
func turn(cfgJSON, prompt string) int {
	var cfg runConfig
	if cfgJSON != "" {
		if err := json.Unmarshal([]byte(cfgJSON), &cfg); err != nil {
			emitEvent("done", map[string]any{"run": -1, "error": fmt.Sprintf("bad config: %v", err)})
			return -1
		}
	}
	if err := cfg.normalize(); err != nil {
		emitEvent("done", map[string]any{"run": -1, "error": err.Error()})
		return -1
	}
	return newRun(cfg, resolveTools(cfg.Tools), prompt)
}

// cancelRun(id) cancels a running exchange; its goroutine then finishes
// with a done event carrying the cancellation error.
func cancelRunJS() js.Func {
	return js.FuncOf(func(this js.Value, args []js.Value) any {
		if id := optionalInt(args, 0); id >= 0 {
			runMu.Lock()
			r, ok := runMap[id]
			runMu.Unlock()
			if ok {
				r.mu.Lock()
				cancel := r.cancel
				r.mu.Unlock()
				if cancel != nil {
					cancel()
				}
			}
		}
		return nil
	})
}

// sessionMessages(id) returns the run's latest snapshotted history as a JSON
// string, "" when the id is unknown.
func sessionMessagesJS() js.Func {
	return js.FuncOf(func(this js.Value, args []js.Value) any {
		runMu.Lock()
		r, ok := runMap[optionalInt(args, 0)]
		runMu.Unlock()
		if !ok {
			return ""
		}
		r.mu.Lock()
		msgJSON := r.messagesJSON
		r.mu.Unlock()
		return msgJSON
	})
}

// usage(id) returns the run's latest snapshotted cumulative token/cost usage as JSON.
func usageJS() js.Func {
	return js.FuncOf(func(this js.Value, args []js.Value) any {
		runMu.Lock()
		r, ok := runMap[optionalInt(args, 0)]
		runMu.Unlock()
		if !ok {
			return ""
		}
		r.mu.Lock()
		u := r.usageSnap
		r.mu.Unlock()
		b, err := json.Marshal(map[string]any{
			"prompt_tokens":     u.PromptTokens,
			"completion_tokens": u.CompletionTokens,
			"cached_tokens":     u.CachedTokens,
			"reasoning_tokens":  u.ReasoningTokens,
			"cost":              u.Cost,
		})
		if err != nil {
			return err.Error()
		}
		return string(b)
	})
}

// main installs the nemo API on globalThis.nemo and keeps the instance
// alive. A returned main exits the whole wasm module, and select{} trips
// the deadlock detector on wasm; an ever-rescheduled timer does not (it
// counts as a pending timer, keeping the runtime event loop busy — the
// standard pattern for library-style wasm builds).
func main() {
	n := js.Global().Get("nemo")
	if n.IsUndefined() {
		n = js.Global().Get("Object").New()
		js.Global().Set("nemo", n)
	}
	n.Set("setEvents", setEventsJS())
	n.Set("registerTool", registerToolJS())
	n.Set("unregisterTool", unregisterToolJS())
	n.Set("startRun", startRunJS())
	n.Set("send", sendJS())
	n.Set("compact", compactJS())
	n.Set("cancel", cancelRunJS())
	n.Set("sessionMessages", sessionMessagesJS())
	n.Set("usage", usageJS())

	for {
		time.Sleep(time.Hour)
	}
}
