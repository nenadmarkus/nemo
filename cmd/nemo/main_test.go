// Tests for the command-level git machinery: .gitignore parsing, the
// gitFilter handed to the library's search tools, and those tools'
// behavior under it. (All of this lived in the library's tests before
// the git logic moved from nemo.go into the command.)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"nemo"
)

// ---------------------------------------------------------------------------
// Small helpers.
// ---------------------------------------------------------------------------

// mustWrite writes content to path, failing the test on error.
func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mustMkdir creates dir (and parents), failing the test on error.
func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// callTool invokes a Tool handler with args.
func callTool(t *testing.T, tool nemo.Tool, args map[string]any) (string, error) {
	t.Helper()
	return tool.Handler(context.Background(), args)
}

// ---------------------------------------------------------------------------
// parseGitignore / gitignoreRules.ignored.
// ---------------------------------------------------------------------------

func TestParseGitignore(t *testing.T) {
	data := "# comment\n\n" +
		"*.log\n" +
		"!keep.log\n" +
		"build/\n" +
		"/docs\n" +
		"data?\n"
	g := parseGitignore(data)

	tests := []struct {
		rel   string
		isDir bool
		want  bool
	}{
		{"x.log", false, true},
		{"dir/x.log", false, true},      // unanchored globs match at any depth
		{"keep.log", false, false},      // ! negation, last match wins
		{"build", true, true},           // trailing slash: dirs only
		{"build", false, false},         // ... so a file named build survives
		{"a/build", true, true},         // unanchored dir pattern matches nested
		{"docs", true, true},            // anchored
		{"docs/file.txt", false, false}, // anchored patterns cover only the exact path (simplified parser)
		{"data1", false, true},          // ? matches one char
		{"data12", false, false},
	}
	for _, tt := range tests {
		if got := g.ignored(tt.rel, tt.isDir); got != tt.want {
			t.Errorf("ignored(%q, isDir=%v) = %v, want %v", tt.rel, tt.isDir, got, tt.want)
		}
	}

	// Comment-only input parses to nil rules, which ignore nothing.
	if g := parseGitignore("# only comments\n\n"); g != nil {
		t.Errorf("parseGitignore of comment-only input = %v, want nil", g)
	}
}

// ---------------------------------------------------------------------------
// gitFilter.
// ---------------------------------------------------------------------------

func TestGitFilter(t *testing.T) {
	tmp := t.TempDir()
	mustWrite(t, filepath.Join(tmp, ".gitignore"), "*.log\n!keep.log\nsub/\n")
	ff := gitFilter(tmp)

	tests := []struct {
		rel   string
		isDir bool
		want  bool
	}{
		{"a.go", false, true},
		{"dir/a.go", false, true},
		{"x.log", false, false},      // gitignored
		{"dir/x.log", false, false},  // unanchored glob matches at any depth
		{"keep.log", false, true},    // ! negation
		{"sub", true, false},         // trailing slash: dir ignored...
		{"sub/c.go", false, true},    // ...its subtree is pruned by the walk, not the rule
		{".git", true, false},        // .git always skipped...
		{"nested/.git", true, false}, // ...wherever it appears
	}
	for _, tt := range tests {
		if got := ff(tt.rel, tt.isDir); got != tt.want {
			t.Errorf("gitFilter(%q, isDir=%v) = %v, want %v", tt.rel, tt.isDir, got, tt.want)
		}
	}

	// No .gitignore at the root: everything but .git is admitted.
	ff = gitFilter(t.TempDir())
	if !ff("anything.log", false) || ff(".git", true) {
		t.Errorf("gitFilter without .gitignore: want everything but .git admitted")
	}
}

// TestGitFilterTools pins the git behavior end to end through the
// library's search tools: .git subtrees and gitignored paths are not
// found by find and not searched by grep.
func TestGitFilterTools(t *testing.T) {
	tmp := t.TempDir()
	mustWrite(t, filepath.Join(tmp, ".gitignore"), "*.log\n")
	mustWrite(t, filepath.Join(tmp, "x.go"), "package x")
	mustMkdir(t, filepath.Join(tmp, "sub"))
	mustWrite(t, filepath.Join(tmp, "sub", "y.go"), "package y")
	mustWrite(t, filepath.Join(tmp, "z.log"), "package ignored")
	mustMkdir(t, filepath.Join(tmp, ".git"))
	mustWrite(t, filepath.Join(tmp, ".git", "g.go"), "package git")

	find := nemo.NewFindTool(gitFilter)
	grep := nemo.NewGrepTool(gitFilter)

	out, err := callTool(t, find, map[string]any{"pattern": "*.go", "path": tmp})
	if err != nil {
		t.Fatal(err)
	}
	// Walk order is lexical: .git and .gitignore come first, then sub/,
	// then the top-level files; z.log is gitignored, .git/g.go pruned.
	if want := "sub/y.go\nx.go"; out != want {
		t.Errorf("find *.go = %q, want %q", out, want)
	}

	out, err = callTool(t, find, map[string]any{"pattern": "*.log", "path": tmp})
	if err != nil {
		t.Fatal(err)
	}
	if out != "no matches" {
		t.Errorf("find *.log = %q, want no matches", out)
	}

	out, err = callTool(t, grep, map[string]any{"pattern": "package", "path": tmp})
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(tmp, "sub", "y.go") + ":1: package y\n" +
		filepath.Join(tmp, "x.go") + ":1: package x"
	if out != want {
		t.Errorf("grep package = %q, want %q", out, want)
	}
}

// ---------------------------------------------------------------------------
// buildAgent: subagent construction and shaping.
// ---------------------------------------------------------------------------

// TestBuildAgentSubagent pins the delegation wiring done here in the
// command (the library's tool uses the agent as-is): the root agent
// carries the delegation tool, the separately constructed subagent agent
// does not (recursion impossible by construction), and the delegation
// contract and leash are baked into it.
func TestBuildAgentSubagent(t *testing.T) {
	cfg := config{BaseURL: "https://example.test/v1", APIKey: "k", Model: "m"}
	ag := buildAgent(cfg)

	var subTool nemo.Tool
	for _, tt := range ag.Tools {
		if tt.Name == "subagent" {
			subTool = tt
		}
	}
	if subTool.Name == "" {
		t.Fatal("root agent lacks the delegation tool")
	}

	// Run one delegation against a fake endpoint and inspect what the
	// child sent: the addendum is in its prompt, not the root's.
	var gotPrompt string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("bad request body: %v", err)
			return
		}
		for _, m := range req["messages"].([]any) {
			if msg, _ := m.(map[string]any); msg["role"] == "system" {
				gotPrompt, _ = msg["content"].(string)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\n"+
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	cfg.BaseURL = srv.URL + "/chat/completions"
	ag = buildAgent(cfg)
	for _, tt := range ag.Tools {
		if tt.Name == "subagent" {
			subTool = tt
		}
	}
	if _, err := subTool.Handler(context.Background(), map[string]any{"task": "t"}); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(gotPrompt, subagentAddendum) {
		t.Errorf("subagent prompt lacks the delegation contract:\n%s", gotPrompt)
	}
	if ag.SystemPrompt == gotPrompt {
		t.Error("root prompt and subagent prompt are identical; the subagent agent must be constructed separately")
	}
	if !strings.Contains(gotPrompt, ag.SystemPrompt) {
		t.Error("subagent prompt dropped the resolved standing instructions")
	}
}

// ---------------------------------------------------------------------------
// config: extra request keys.
// ---------------------------------------------------------------------------

// TestLoadConfigExtra pins that extra is read from the config and that a
// reserved key inside it fails the load, naming the key — rather than
// being dropped silently at request time.
func TestLoadConfigExtra(t *testing.T) {
	// Inline JSON: extra passes through as decoded.
	cfg, err := loadConfig(`{"base_url":"https://example.test/v1","model":"m","api_key":"k",
		"extra":{"reasoning":{"effort":"xhigh"},"provider":{"order":["Google"]}}}`)
	if err != nil {
		t.Fatalf("valid extra: %v", err)
	}
	reasoning, _ := cfg.Extra["reasoning"].(map[string]any)
	if reasoning["effort"] != "xhigh" {
		t.Errorf("extra.reasoning = %#v, want effort xhigh", cfg.Extra["reasoning"])
	}

	// A reserved key is refused, whatever its value.
	for _, key := range []string{"max_tokens", "model", "stream", "stream_options"} {
		_, err := loadConfig(fmt.Sprintf(`{"base_url":"https://example.test/v1","model":"m","api_key":"k","extra":{%q:1}}`, key))
		if err == nil {
			t.Errorf("extra.%s: accepted, want error", key)
			continue
		}
		if !errors.Is(err, nemo.ErrReservedExtraKey) || !strings.Contains(err.Error(), key) {
			t.Errorf("extra.%s: error %q does not name the key / wrap ErrReservedExtraKey", key, err)
		}
	}

	// Same from a file, with the path in front of the message.
	path := filepath.Join(t.TempDir(), "config.json")
	mustWrite(t, path, `{"model":"m","api_key":"k","extra":{"tools":[]}}`)
	_, err = loadConfig(path)
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "tools") {
		t.Errorf("file config with reserved key: got %v, want error naming %s and tools", err, path)
	}

	// The error must never echo the config text (it holds the api key).
	_, err = loadConfig(`{"api_key":"sk-secret-123","extra":{"messages":[]}}`)
	if err != nil && strings.Contains(err.Error(), "sk-secret-123") {
		t.Errorf("error leaks the api key: %v", err)
	}
}

func TestLoadConfigHeaders(t *testing.T) {
	// Omitted headers decodes as nil (so OpenRouter defaults apply).
	cfgNil, err := loadConfig(`{"base_url":"https://openrouter.ai/api/v1","model":"m","api_key":"k"}`)
	if err != nil {
		t.Fatalf("omitted headers: %v", err)
	}
	if cfgNil.Headers != nil {
		t.Errorf("omitted headers = %#v, want nil", cfgNil.Headers)
	}

	// Explicit empty headers decodes as non-nil empty map (suppresses OpenRouter defaults).
	cfgEmpty, err := loadConfig(`{"base_url":"https://openrouter.ai/api/v1","model":"m","api_key":"k","headers":{}}`)
	if err != nil {
		t.Fatalf("empty headers: %v", err)
	}
	if cfgEmpty.Headers == nil || len(cfgEmpty.Headers) != 0 {
		t.Errorf("empty headers = %#v, want non-nil empty map", cfgEmpty.Headers)
	}

	// Custom headers pass through.
	cfg, err := loadConfig(`{"base_url":"https://example.test/v1","model":"m","api_key":"k",
		"headers":{"X-OpenRouter-Title":"custom","X-Custom":"v"}}`)
	if err != nil {
		t.Fatalf("valid headers: %v", err)
	}
	if cfg.Headers["X-OpenRouter-Title"] != "custom" || cfg.Headers["X-Custom"] != "v" {
		t.Errorf("headers = %#v", cfg.Headers)
	}

	// Reserved headers are refused (case-insensitive) without leaking api_key.
	for _, key := range []string{"Authorization", "authorization", "Content-Type", "content-type"} {
		_, err := loadConfig(fmt.Sprintf(`{"base_url":"https://example.test/v1","model":"m","api_key":"sk-secret-hdr","headers":{%q:"x"}}`, key))
		if err == nil {
			t.Errorf("headers.%s: accepted, want error", key)
			continue
		}
		if !errors.Is(err, nemo.ErrReservedHeader) || !strings.Contains(err.Error(), key) {
			t.Errorf("headers.%s: error %q does not wrap ErrReservedHeader / name key", key, err)
		}
		if strings.Contains(err.Error(), "sk-secret-hdr") {
			t.Errorf("headers.%s: error leaks api_key: %v", key, err)
		}
	}
}

// TestBuildAgentExtra pins that extra reaches both agents built here: the
// root and, like every other model knob, the subagent it delegates to.
func TestBuildAgentExtra(t *testing.T) {
	cfg := config{
		BaseURL: "https://example.test/v1", APIKey: "k", Model: "m",
		Extra: map[string]any{"reasoning": map[string]any{"effort": "high"}},
	}
	ag := buildAgent(cfg)
	if !reflect.DeepEqual(ag.Extra, cfg.Extra) {
		t.Errorf("root extra = %#v, want %#v", ag.Extra, cfg.Extra)
	}

	var subTool nemo.Tool
	for _, tt := range ag.Tools {
		if tt.Name == "subagent" {
			subTool = tt
		}
	}
	if subTool.Name == "" {
		t.Fatal("root agent lacks the delegation tool")
	}

	// Run one delegation against a fake endpoint and inspect what the
	// child sent: the extra must be in its request body.
	var gotReasoning any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("bad request body: %v", err)
			return
		}
		gotReasoning = req["reasoning"]
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\n"+
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	cfg.BaseURL = srv.URL + "/chat/completions"
	ag = buildAgent(cfg)
	for _, tt := range ag.Tools {
		if tt.Name == "subagent" {
			subTool = tt
		}
	}
	if _, err := subTool.Handler(context.Background(), map[string]any{"task": "t"}); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"effort": "high"}
	if !reflect.DeepEqual(gotReasoning, want) {
		t.Errorf("subagent request reasoning = %#v, want %#v (extra inherited)", gotReasoning, want)
	}
}

// ---------------------------------------------------------------------------
// --task / --output CLI flow.
// ---------------------------------------------------------------------------

// TestTaskOutputFlag pins the one-shot --output / -output CLI flow end to end:
//   - only the final assistant answer is written (no reasoning, no tool calls,
//     no intermediate text emitted alongside tool calls)
//   - the full trace still streams to stdout
//   - parent directories are created as needed
//   - --output without --task is refused
//   - a failed turn never creates the output file
func TestTaskOutputFlag(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "nemo")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	// Fake upstream: request 1 emits reasoning, intermediate text, and a tool
	// call; request 2 emits reasoning and the closing answer.
	var turn atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch turn.Add(1) {
		case 1:
			fmt.Fprint(w,
				`data: {"choices":[{"delta":{"reasoning":"need to inspect workspace"}}]}`+"\n\n"+
					`data: {"choices":[{"delta":{"content":"Let me check the files first."}}]}`+"\n\n"+
					`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"ls","arguments":"{}"}}]}}]}`+"\n\n"+
					`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`+"\n\n"+
					"data: [DONE]\n\n")
		default:
			fmt.Fprint(w,
				`data: {"choices":[{"delta":{"reasoning":"formatting final table"}}]}`+"\n\n"+
					`data: {"choices":[{"delta":{"content":"| A | B |\n|---|---|\n| 1 | 2 |"}}]}`+"\n\n"+
					`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
					"data: [DONE]\n\n")
		}
	}))
	defer srv.Close()

	cfgJSON := fmt.Sprintf(`{"base_url":%q,"model":"m","api_key":"k"}`, srv.URL+"/chat/completions")

	// 1. --task + --output writes only the final answer, creating parent dirs.
	workDir := t.TempDir()
	outPath := filepath.Join(workDir, "nested", "answer.md")
	cmd := exec.Command(bin, "--config", cfgJSON, "--task", "make a table", "--output", outPath)
	cmd.Dir = workDir
	stdout, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			t.Fatalf("nemo failed: %v\nstderr:\n%s", err, exitErr.Stderr)
		}
		t.Fatal(err)
	}

	gotBytes, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read output file: %v", err)
	}
	wantAnswer := "| A | B |\n|---|---|\n| 1 | 2 |"
	if string(gotBytes) != wantAnswer {
		t.Errorf("output file = %q, want %q", string(gotBytes), wantAnswer)
	}

	// Stdout still carries the full live trace (reasoning, intermediate text,
	// tool activity, and final answer).
	stdoutStr := string(stdout)
	for _, want := range []string{"[reasoning]", "need to inspect workspace", "Let me check the files first.", "[tool: call_1 ls]", wantAnswer} {
		if !strings.Contains(stdoutStr, want) {
			t.Errorf("stdout missing %q:\n%s", want, stdoutStr)
		}
	}

	// 2. Single-dash -task and -output follow the exact same flag convention.
	turn.Store(0)
	outPath2 := filepath.Join(workDir, "single-dash.md")
	cmd = exec.Command(bin, "-config", cfgJSON, "-task", "make a table", "-output", outPath2)
	cmd.Dir = workDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("single-dash flags failed: %v\n%s", err, out)
	}
	gotBytes, err = os.ReadFile(outPath2)
	if err != nil {
		t.Fatalf("read single-dash output file: %v", err)
	}
	if string(gotBytes) != wantAnswer {
		t.Errorf("single-dash output file = %q, want %q", string(gotBytes), wantAnswer)
	}

	// 3. --output without --task is rejected up front and writes nothing.
	missingTaskOut := filepath.Join(workDir, "should-not-exist.md")
	cmd = exec.Command(bin, "--config", cfgJSON, "--output", missingTaskOut)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("--output without --task succeeded, want non-zero exit\n%s", out)
	}
	if !strings.Contains(string(out), "--output requires --task") {
		t.Errorf("stderr = %q, want error mentioning --output requires --task", string(out))
	}
	if _, statErr := os.Stat(missingTaskOut); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("output file should not be created when --task is missing")
	}

	// 4. Failed turn does not create the output file.
	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"boom"}}`, http.StatusBadRequest)
	}))
	defer failSrv.Close()
	failCfg := fmt.Sprintf(`{"base_url":%q,"model":"m","api_key":"k"}`, failSrv.URL+"/chat/completions")
	failOut := filepath.Join(workDir, "failed.md")
	cmd = exec.Command(bin, "--config", failCfg, "--task", "fail", "--output", failOut)
	if _, err := cmd.CombinedOutput(); err == nil {
		t.Fatal("failed upstream returned exit 0, want non-zero")
	}
	if _, statErr := os.Stat(failOut); !errors.Is(statErr, os.ErrNotExist) {
		t.Errorf("output file should not be created on failed turn")
	}

	// 5. writeFinalAnswer reports an error naming the path when writing fails.
	if err := writeFinalAnswer(workDir, "x"); err == nil || !strings.Contains(err.Error(), workDir) {
		t.Errorf("writeFinalAnswer(dir) = %v, want error naming %s", err, workDir)
	}
}

func TestValidateFlags(t *testing.T) {
	if err := validateFlags("127.0.0.1:8787", false, "", "", "", false); err != nil {
		t.Fatalf("valid -serve failed: %v", err)
	}
	if err := validateFlags("127.0.0.1:8787", true, "", "", "", false); err != nil {
		t.Fatalf("valid -serve -no-auth failed: %v", err)
	}
	if err := validateFlags("127.0.0.1:8787", false, "cert.pem,key.pem", "", "", false); err != nil {
		t.Fatalf("valid -serve with TLS files failed: %v", err)
	}
	if err := validateFlags("127.0.0.1:8787", false, selfSignedTLSSentinel, "", "", false); err != nil {
		t.Fatalf("valid -serve with self-signed TLS failed: %v", err)
	}
	cases := []struct {
		name         string
		serve, tls   string
		noAuth       bool
		task, output string
		plain        bool
	}{
		{"no-auth without serve", "", "", true, "", "", false},
		{"serve with task", "127.0.0.1:8787", "", false, "hi", "", false},
		{"serve with output", "127.0.0.1:8787", "", false, "hi", "out.md", false},
		{"serve with plain", "127.0.0.1:8787", "", false, "", "", true},
		{"bare port", ":8787", "", false, "", "", false},
		{"url scheme", "http://127.0.0.1:8787", "", false, "", "", false},
		{"tls without serve", "", "cert.pem", false, "", "", false},
		{"tls pair without serve", "", "cert.pem,key.pem", false, "", "", false},
	}
	for _, tc := range cases {
		if err := validateFlags(tc.serve, tc.noAuth, tc.tls, tc.task, tc.output, tc.plain); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
	if err := validateFlags("", false, selfSignedTLSSentinel, "", "", false); err == nil || strings.Contains(err.Error(), "\x00") {
		t.Fatalf("validateFlags with self-signed TLS and no -serve = %v, want an error without the internal sentinel", err)
	}
}

func TestResolveTLSFiles(t *testing.T) {
	dir := t.TempDir()
	cert := filepath.Join(dir, "cert.pem")
	key := filepath.Join(dir, "key.pem")
	combined := filepath.Join(dir, "combined.pem")
	commaName := filepath.Join(dir, "odd,name.pem")
	for path, content := range map[string]string{
		cert:      "CERT",
		key:       "KEY",
		combined:  "CERT+KEY",
		commaName: "CERT+KEY",
	} {
		mustWrite(t, path, content)
	}
	// Two individually valid filenames whose joined comma-separated form
	// exceeds NAME_MAX. os.Stat on the whole spec may fail with ENAMETOOLONG
	// rather than ErrNotExist; resolution must still split and find both.
	// Relative names are required here: with absolute paths the joined value
	// contains a slash, so each component stays under NAME_MAX and stat
	// reports ENOENT instead, which would not exercise the non-ErrNotExist
	// path.
	longCert := strings.Repeat("c", 130) + ".pem"
	longKey := strings.Repeat("k", 130) + ".pem"
	mustWrite(t, filepath.Join(dir, longCert), "CERT")
	mustWrite(t, filepath.Join(dir, longKey), "KEY")
	t.Chdir(dir)
	longSpec := longCert + "," + longKey

	successCases := []struct {
		name, spec, cert, key string
	}{
		{"combined file", combined, combined, combined},
		{"existing file containing comma", commaName, commaName, commaName},
		{"separate files", cert + "," + key, cert, key},
		{"separate files with spaces", cert + " , " + key, cert, key},
	}
	if _, statErr := os.Stat(longSpec); statErr == nil || errors.Is(statErr, os.ErrNotExist) {
		t.Logf("filesystem does not reject joined long name %q with a non-ErrNotExist error: %v", longSpec, statErr)
	} else {
		successCases = append(successCases, struct {
			name, spec, cert, key string
		}{"separate long filenames", longSpec, longCert, longKey})
	}
	for _, tc := range successCases {
		gotCert, gotKey, err := resolveTLSFiles(tc.spec)
		if err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
			continue
		}
		if gotCert != tc.cert || gotKey != tc.key {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", tc.name, gotCert, gotKey, tc.cert, tc.key)
		}
	}

	for _, tc := range []struct {
		name, spec string
	}{
		{"missing single file", filepath.Join(dir, "missing.pem")},
		{"missing file in pair", cert + "," + filepath.Join(dir, "missing.pem")},
		{"empty cert path", "," + key},
		{"empty key path", cert + ","},
		{"three paths", cert + "," + key + "," + combined},
		{"directory", dir},
		{"directory in pair", dir + "," + key},
		{"directory as key in pair", cert + "," + dir},
	} {
		if _, _, err := resolveTLSFiles(tc.spec); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

func TestNormalizeTLSArgs(t *testing.T) {
	newFlagSet := func() *flag.FlagSet {
		fs := flag.NewFlagSet("nemo", flag.ContinueOnError)
		fs.String("config", "", "")
		fs.String("task", "", "")
		fs.String("output", "", "")
		fs.Bool("plain", false, "")
		fs.String("serve", "", "")
		fs.Bool("no-auth", false, "")
		fs.String("tls", "", "")
		return fs
	}
	fs := newFlagSet()

	selfSigned := "-tls=" + selfSignedTLSSentinel
	cases := []struct {
		name     string
		in, want []string
	}{
		{"bare at end", []string{"-serve", "127.0.0.1:8787", "-tls"}, []string{"-serve", "127.0.0.1:8787", selfSigned}},
		{"bare before another flag", []string{"-tls", "-no-auth"}, []string{selfSigned, "-no-auth"}},
		{"bare double dash", []string{"--tls"}, []string{"--tls=" + selfSignedTLSSentinel}},
		{"bare before terminator", []string{"-tls", "--"}, []string{selfSigned, "--"}},
		{"empty equals", []string{"-tls="}, []string{"-tls="}},
		{"empty argument", []string{"-tls", ""}, []string{"-tls", ""}},
		{"path argument", []string{"-tls", "cert.pem"}, []string{"-tls", "cert.pem"}},
		{"single dash argument", []string{"-tls", "-"}, []string{"-tls", "-"}},
		{"comma pair argument", []string{"-tls", "cert.pem,key.pem"}, []string{"-tls", "cert.pem,key.pem"}},
		{"equals path", []string{"-tls=cert.pem"}, []string{"-tls=cert.pem"}},
		{"literal tls as task value", []string{"-task", "-tls", "-no-auth"}, []string{"-task", "-tls", "-no-auth"}},
		{"bool before bare tls", []string{"-plain", "-tls"}, []string{"-plain", selfSigned}},
		{"after terminator", []string{"--", "-tls"}, []string{"--", "-tls"}},
		{"after positional", []string{"file", "-tls"}, []string{"file", "-tls"}},
	}
	for _, tc := range cases {
		if got := normalizeTLSArgs(fs, tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: normalizeTLSArgs(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"bare at end", []string{"-serve", "127.0.0.1:8787", "-tls"}, selfSignedTLSSentinel},
		{"bare before another flag", []string{"-serve", "127.0.0.1:8787", "-tls", "-no-auth"}, selfSignedTLSSentinel},
		{"empty equals disables TLS", []string{"-tls="}, ""},
		{"empty argument disables TLS", []string{"-serve", "127.0.0.1:8787", "-tls", ""}, ""},
		{"single dash is a path", []string{"-tls", "-"}, "-"},
		{"comma pair", []string{"-tls", "cert.pem,key.pem"}, "cert.pem,key.pem"},
		{"bare before terminator", []string{"-tls", "--"}, selfSignedTLSSentinel},
	} {
		fs := newFlagSet()
		if err := fs.Parse(normalizeTLSArgs(fs, tc.args)); err != nil {
			t.Errorf("%s: Parse failed: %v", tc.name, err)
			continue
		}
		if got := fs.Lookup("tls").Value.String(); got != tc.want {
			t.Errorf("%s: parsed -tls = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestLoadConfigCompaction(t *testing.T) {
	cfg, err := loadConfig(`{
		"base_url": "https://example.test/v1",
		"model": "m",
		"api_key": "k",
		"context_window": 128000,
		"compaction": {
			"enabled": false,
			"reserve_tokens": 8192,
			"keep_recent_tokens": 12000,
			"summary_max_tokens": 2048,
			"model": "fast-model"
		}
	}`)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if cfg.ContextWindow != 128000 {
		t.Errorf("ContextWindow = %d, want 128000", cfg.ContextWindow)
	}
	if cfg.Compaction.Enabled == nil || *cfg.Compaction.Enabled {
		t.Errorf("Compaction.Enabled = %v, want false", cfg.Compaction.Enabled)
	}
	if cfg.Compaction.ReserveTokens != 8192 || cfg.Compaction.KeepRecentTokens != 12000 ||
		cfg.Compaction.SummaryMaxTokens != 2048 || cfg.Compaction.Model != "fast-model" {
		t.Errorf("Compaction = %+v", cfg.Compaction)
	}

	ag := buildAgent(cfg)
	if ag.ContextWindow != 128000 || ag.Compaction.Model != "fast-model" || ag.Compaction.Enabled == nil || *ag.Compaction.Enabled {
		t.Errorf("buildAgent did not wire compaction config: window=%d compaction=%+v", ag.ContextWindow, ag.Compaction)
	}
}
