// Command nemo is a turn-based terminal coding assistant built on the
// nemo agent library: it reads prompts, streams the model's reasoning,
// output, and tool activity, and applies the workspace tools in the
// current directory. Model and endpoint come from a flat JSON config
// passed with -config: either a path to a JSON file or the JSON text
// itself; the flag is required, and there are no implicit defaults. An
// optional system_prompt field in the config replaces nemo's default
// standing instructions; when it is empty, the default applies. An optional
// extra object holds any other request-body keys (reasoning, provider
// routing hints, ...) and is merged verbatim, except for the keys nemo
// itself sets. When stdin
// is a terminal nemo runs an interactive TUI (transcript plus live prompt);
// -plain selects the line-based REPL, which is also the fallback for
// non-tty use. Ctrl+C aborts the running turn; "exit" or Ctrl-D quits. With -task <string>
// nemo runs one shot instead: the string is a path to an instruction file
// if it exists on disk, otherwise the instruction text itself; a single
// turn runs and the process exits. In one-shot mode, -output <path> writes
// only the final assistant answer (without reasoning or tool calls) to that
// file once the turn succeeds.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/deepteams/webp"
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"nemo"
	"nemo/cmd/nemo/remote"
	"nemo/cmd/nemo/tui"
	"nemo/terminal"
)

// ---------------------------------------------------------------------------
// Configuration.
// ---------------------------------------------------------------------------

type config struct {
	BaseURL       string                `json:"base_url"` // e.g. "https://api.openai.com/v1"
	Model         string                `json:"model"`
	APIKey        string                `json:"api_key"`
	Temperature   *float64              `json:"temperature"`    // nil = provider default
	MaxTokens     int                   `json:"max_tokens"`     // 0 = provider default
	ContextWindow int                   `json:"context_window"` // 0 = DefaultContextWindow (1M)
	Compaction    nemo.CompactionConfig `json:"compaction"`     // zero value = enabled with defaults
	SystemPrompt  string                `json:"system_prompt"`  // "" = nemo's default standing instructions
	Extra         map[string]any        `json:"extra"`          // other request-body keys, merged verbatim
	Headers       map[string]string     `json:"headers"`        // optional custom HTTP headers; nil enables OpenRouter attribution on openrouter.ai hosts
}

// loadConfig parses the -config value: a path to a JSON config file if one
// exists on disk, otherwise the JSON text itself (mirroring -task). Inline
// parse errors never echo the value, which may hold the API key. The
// returned config is refused when extra reaches into a key nemo itself
// sets (reservedRequestKeys in the library).
func loadConfig(value string) (config, error) {
	data, fromFile := []byte(value), false
	if !strings.HasPrefix(strings.TrimSpace(value), "{") {
		b, err := os.ReadFile(value)
		if err != nil {
			return config{}, fmt.Errorf("config %s: %w", value, err)
		}
		data, fromFile = b, true
	}
	where := "config"
	if fromFile {
		where = "config " + value
	}
	var cfg config
	if err := json.Unmarshal(data, &cfg); err != nil {
		if fromFile {
			return config{}, fmt.Errorf("config %s: %w", value, err)
		}
		return config{}, fmt.Errorf("config: invalid JSON: %w", err)
	}
	if err := nemo.ValidateExtra(&nemo.Agent{Extra: cfg.Extra}); err != nil {
		return config{}, fmt.Errorf("%s: %w", where, err)
	}
	if err := nemo.ValidateHeaders(&nemo.Agent{Headers: cfg.Headers}); err != nil {
		return config{}, fmt.Errorf("%s: %w", where, err)
	}
	return cfg, nil
}

// subagentAddendum is appended to the root agent's standing instructions
// so the subagent knows the delegation contract: only the final reply
// crosses back to the parent, so it has to carry the whole answer.
const subagentAddendum = "You are executing a single delegated task as a subagent.\n" +
	"Work the task directly with your tools; be minimal and brief.\n" +
	"When the task is done, reply with your complete final answer: it is the only part the delegating agent will see."

// subagentMaxIterations is the subagent's leash: the root agent runs
// unbounded, but a delegation works unattended inside one blocked tool
// call, so a stuck subagent gets cut off instead of stalling the turn
// until the delegation timeout.
const subagentMaxIterations = 25

// buildAgent assembles the root agent from a resolved config; all model
// and endpoint data enters the library through Agent fields. The
// delegation tool is appended after construction: it runs delegations in
// a separately constructed subagent agent — same model configuration and
// workspace tools, the delegation contract appended to the standing
// instructions, and a tight leash — used as-is by the tool. The
// subagent's registry is simply DefaultTools without the delegation
// tool itself, so delegation cannot recurse.
func buildAgent(cfg config) *nemo.Agent {
	ag, _ := buildAgents(cfg)
	return ag
}

func buildAgents(cfg config) (root, sub *nemo.Agent) {
	root = &nemo.Agent{
		Name:          "root",
		Endpoint:      cfg.BaseURL,
		APIKey:        cfg.APIKey,
		Model:         cfg.Model,
		Tools:         nemo.DefaultTools(webpImageURL, gitFilter),
		Extra:         cfg.Extra,
		Headers:       cfg.Headers,
		Temperature:   cfg.Temperature,
		MaxTokens:     cfg.MaxTokens,
		ContextWindow: cfg.ContextWindow,
		Compaction:    cfg.Compaction,
		SystemPrompt:  nemo.ResolveSystemPrompt(cfg.SystemPrompt),
	}
	sub = &nemo.Agent{
		Name:              "subagent",
		Endpoint:          cfg.BaseURL,
		APIKey:            cfg.APIKey,
		Model:             cfg.Model,
		Tools:             nemo.DefaultTools(webpImageURL, gitFilter),
		Extra:             cfg.Extra,
		Headers:           cfg.Headers,
		Temperature:       cfg.Temperature,
		MaxTokens:         cfg.MaxTokens,
		MaxToolIterations: subagentMaxIterations,
		ContextWindow:     cfg.ContextWindow,
		Compaction:        cfg.Compaction,
		SystemPrompt:      nemo.ResolveSystemPrompt(cfg.SystemPrompt) + "\n\n" + subagentAddendum,
	}
	root.Tools = append(root.Tools, nemo.NewSubagentTool(sub))
	return root, sub
}

// ---------------------------------------------------------------------------
// Workspace path filter: gitignore + .git, applied to the search tools.
// ---------------------------------------------------------------------------

// gitignoreRule is one parsed .gitignore line.
type gitignoreRule struct {
	negate   bool   // !pattern re-includes
	dirOnly  bool   // trailing slash: matches directories only
	anchored bool   // pattern is rooted at the walk root
	pattern  string // slash-separated glob (* and ? do not cross /)
}

// gitignoreRules is the parsed contents of one .gitignore file. A nil
// *gitignoreRules ignores nothing, so directories without a .gitignore
// need no special casing.
type gitignoreRules struct {
	rules []gitignoreRule
}

// parseGitignore parses the subset of .gitignore syntax nemo honors:
// blank lines and # comments, trailing-slash directory patterns, a slash
// anywhere in the pattern anchoring it to the ignore file's directory,
// ! negation (last matching rule wins), and * ? [ ] globs that do not
// cross "/". Escapes (\# and friends) and ** are not supported.
func parseGitignore(data string) *gitignoreRules {
	var g *gitignoreRules
	for _, line := range strings.Split(data, "\n") {
		line = strings.TrimRight(line, "\r ")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		negate := strings.HasPrefix(line, "!")
		if negate {
			line = line[1:]
		}
		dirOnly := strings.HasSuffix(line, "/")
		line = strings.TrimSuffix(line, "/")
		anchored := strings.Contains(line, "/")
		line = strings.TrimPrefix(line, "/")
		if line == "" {
			continue
		}
		if g == nil {
			g = &gitignoreRules{}
		}
		g.rules = append(g.rules, gitignoreRule{
			negate:   negate,
			dirOnly:  dirOnly,
			anchored: anchored,
			pattern:  line,
		})
	}
	return g
}

// ignored reports whether rel (a path relative to the walk root, in the
// host's separator form) matches the rules; a nil receiver ignores nothing.
func (g *gitignoreRules) ignored(rel string, isDir bool) bool {
	if g == nil {
		return false
	}
	rel = filepath.ToSlash(rel)
	base := path.Base(rel)
	ignored := false
	for _, r := range g.rules {
		if r.dirOnly && !isDir {
			continue
		}
		var ok bool
		if r.anchored {
			ok, _ = path.Match(r.pattern, rel)
		} else {
			ok, _ = path.Match(r.pattern, base)
		}
		if ok {
			ignored = !r.negate
		}
	}
	return ignored
}

// gitFilter builds the workspace PathFilter for this coding assistant:
// the .git directory is skipped wherever it appears, and the .gitignore
// at the walk root is honored (nested .gitignore files are not). Passed
// to nemo.DefaultTools, which wires it into the grep and find tools.
func gitFilter(root string) nemo.PathFilter {
	var rules *gitignoreRules
	if data, err := os.ReadFile(filepath.Join(root, ".gitignore")); err == nil {
		rules = parseGitignore(string(data))
	}
	return func(rel string, isDir bool) bool {
		if isDir && filepath.Base(rel) == ".git" {
			return false
		}
		return !rules.ignored(rel, isDir)
	}
}

// ---------------------------------------------------------------------------
// Image transport: resize + WebP re-encode.
// ---------------------------------------------------------------------------

func webpImageURL(ctx context.Context, path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if nemo.SniffImage(data) == "" {
		return "", fmt.Errorf("%s: not a supported image (png, jpg, gif, webp, bmp)", path)
	}

	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("%s: decode image: %w", path, err)
	}

	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	const maxImageDimension = 2000
	if w > maxImageDimension || h > maxImageDimension {
		scale := float64(maxImageDimension) / float64(max(w, h))
		newW := max(1, int(float64(w)*scale))
		newH := max(1, int(float64(h)*scale))
		dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
		draw.CatmullRom.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
		src = dst
	}

	var out bytes.Buffer
	if err := webp.Encode(&out, src, &webp.EncoderOptions{
		Quality: 80,
		Method:  4,
	}); err != nil {
		return "", fmt.Errorf("%s: encode webp: %w", path, err)
	}

	return "data:image/webp;base64," +
		base64.StdEncoding.EncodeToString(out.Bytes()), nil
}

// writeFinalAnswer writes the closing assistant reply from a one-shot
// -task run to path, creating parent directories as needed.
func writeFinalAnswer(path, answer string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("output %s: %w", path, err)
	}
	if err := os.WriteFile(path, []byte(answer), 0o644); err != nil {
		return fmt.Errorf("output %s: %w", path, err)
	}
	return nil
}

// validateFlags enforces mutually exclusive CLI mode flags before loading
// config or starting a session.
func validateFlags(serveAddr string, noAuth bool, tlsSpec, task, outputPath string, plain bool) error {
	if outputPath != "" && task == "" {
		return fmt.Errorf("--output requires --task")
	}
	if noAuth && serveAddr == "" {
		return fmt.Errorf("--no-auth requires --serve")
	}
	if tlsSpec != "" && serveAddr == "" {
		return fmt.Errorf("--tls requires --serve")
	}
	if serveAddr != "" {
		if task != "" || outputPath != "" || plain {
			return fmt.Errorf("--serve cannot be combined with --task, --output or --plain")
		}
		if err := remote.ValidateListenAddr(serveAddr); err != nil {
			return err
		}
	}
	return nil
}

// resolveTLSFiles maps the -tls value to a certificate and key path. If the
// whole value names an existing file it is treated as a combined PEM file
// holding both certificate and key. Otherwise the value must be
// "cert.pem,key.pem", separated by a comma, naming two existing files.
func resolveTLSFiles(spec string) (certFile, keyFile string, err error) {
	info, statErr := os.Stat(spec)
	if statErr == nil {
		if info.IsDir() {
			return "", "", fmt.Errorf("-tls %q is a directory", spec)
		}
		return spec, spec, nil
	}
	// A comma may separate two paths rather than name a single file. Some
	// filesystems reject the joined "cert,key" string with errors other than
	// ErrNotExist (e.g. ENAMETOOLONG or Windows ERROR_INVALID_NAME), so only
	// surface other stat errors directly for single-file specs. For comma
	// specs, the individual paths are stat'ed below.
	if !errors.Is(statErr, os.ErrNotExist) && !strings.Contains(spec, ",") {
		return "", "", fmt.Errorf("-tls %q: %w", spec, statErr)
	}

	cert, key, ok := strings.Cut(spec, ",")
	if !ok {
		return "", "", fmt.Errorf("TLS file %q does not exist; use -tls cert.pem,key.pem for separate files", spec)
	}
	cert, key = strings.TrimSpace(cert), strings.TrimSpace(key)
	if cert == "" || key == "" {
		return "", "", fmt.Errorf("-tls %q: expected cert.pem,key.pem with both paths non-empty", spec)
	}
	if strings.Contains(key, ",") {
		return "", "", fmt.Errorf("-tls %q: expected exactly two paths separated by one comma", spec)
	}
	for _, f := range []struct{ kind, path string }{
		{"certificate", cert},
		{"key", key},
	} {
		info, statErr := os.Stat(f.path)
		if statErr != nil {
			return "", "", fmt.Errorf("TLS %s file %q: %w", f.kind, f.path, statErr)
		}
		if info.IsDir() {
			return "", "", fmt.Errorf("TLS %s file %q is a directory", f.kind, f.path)
		}
	}
	return cert, key, nil
}

// selfSignedTLSSentinel marks a bare -tls after argument normalization. It
// contains a NUL, which cannot appear in a real path.
const selfSignedTLSSentinel = "\x00self-signed"

// normalizeTLSArgs rewrites a bare -tls (no following path) to
// -tls=<sentinel>, which flag.Parse can accept as a value. It follows the
// flag package's flag/value pairing so a literal "-tls" used as another
// flag's value is left intact, and it leaves all other arguments untouched.
func normalizeTLSArgs(fs *flag.FlagSet, args []string) []string {
	out := make([]string, 0, len(args)+1)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		if len(arg) < 2 || arg[0] != '-' {
			out = append(out, args[i:]...)
			break
		}
		body := arg[1:]
		if strings.HasPrefix(body, "-") {
			body = body[1:]
		}
		if body == "" || body[0] == '-' || body[0] == '=' {
			out = append(out, args[i:]...)
			break
		}
		name, _, hasValue := strings.Cut(body, "=")
		f := fs.Lookup(name)
		if f == nil {
			out = append(out, args[i:]...)
			break
		}
		if name == "tls" {
			if hasValue {
				out = append(out, arg)
				continue
			}
			if i+1 < len(args) && (args[i+1] == "" || args[i+1] == "-" || !strings.HasPrefix(args[i+1], "-")) {
				out = append(out, arg, args[i+1])
				i++
			} else {
				out = append(out, arg+"="+selfSignedTLSSentinel)
			}
			continue
		}
		out = append(out, arg)
		if hasValue {
			continue
		}
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			continue
		}
		// Value-taking flag: keep its argument paired so a literal "-tls"
		// passed as that value is not rewritten.
		if i+1 < len(args) {
			i++
			out = append(out, args[i])
		}
	}
	return out
}

// streamRenderer renders reasoning/output/tool/system/diff blocks to stdout
// and stderr, each starting on a fresh line with its own header so phases are
// unmistakable.
type streamRenderer struct {
	stdout       io.Writer
	stderr       io.Writer
	currentBlock int
	printedAny   bool
	lineOpen     bool
}

const (
	blockNone      = 0
	blockReasoning = 1
	blockOutput    = 2
	blockTool      = 3
	blockSystem    = 4
)

func newStreamRenderer(stdout, stderr io.Writer) *streamRenderer {
	return &streamRenderer{stdout: stdout, stderr: stderr}
}

// emitLine writes a line to stdout; lineOpen tracks whether the last stdout
// write ended with a newline.
func (r *streamRenderer) emitLine(s string) {
	fmt.Fprintln(r.stdout, s)
	r.lineOpen = true
}

func (r *streamRenderer) closeLine() {
	if !r.lineOpen {
		r.emitLine("")
	}
}

// beginStdout starts a reasoning/output/tool block on stdout.
func (r *streamRenderer) beginStdout(kind int, header string) {
	if r.currentBlock == kind {
		return
	}
	r.closeLine()
	if r.printedAny {
		r.emitLine("")
	}
	r.emitLine(header)
	r.printedAny = true
	r.currentBlock = kind
}

func (r *streamRenderer) onReasoning(s string) {
	r.beginStdout(blockReasoning, "[reasoning]")
	fmt.Fprint(r.stdout, s)
	r.lineOpen = false
}

func (r *streamRenderer) onContent(s string) {
	r.beginStdout(blockOutput, "[output]")
	fmt.Fprint(r.stdout, s)
	r.lineOpen = false
}

func (r *streamRenderer) onSystem(s string) {
	if r.currentBlock != blockSystem {
		r.closeLine()
		if r.printedAny {
			fmt.Fprintln(r.stderr, "")
		}
		r.printedAny = true
		r.currentBlock = blockSystem
	}
	oneLine := strings.ReplaceAll(strings.TrimSpace(s), "\n", " ")
	fmt.Fprintf(r.stderr, "[system] %s\n", nemo.TruncateUTF8(oneLine, 1024, " ..."))
}

func (r *streamRenderer) onToolStart(callID, name, args string) {
	label := name
	if callID != "" {
		label = callID + " " + name
	}
	// Each tool call is its own block; force a fresh header per call so
	// parallel calls in one batch stay visually separate.
	r.currentBlock = blockNone
	r.beginStdout(blockTool, "[tool: "+label+"]")
	argOneLine := strings.ReplaceAll(args, "\n", " ")
	r.emitLine(nemo.TruncateUTF8(argOneLine, 128, " ..."))
}

func (r *streamRenderer) onToolEnd(callID, name, args string, ok bool, detail string) {
	label := name
	if callID != "" {
		label = callID + " " + name
	}
	// Re-open the header: a diff preview may have interrupted the block
	// since the start callback, and the label re-anchors the result.
	r.beginStdout(blockTool, "[tool: "+label+"]")
	if ok {
		r.emitLine("ok:")
		r.emitLine(nemo.TruncateUTF8(detail, 128, " ..."))
	} else {
		r.emitLine("error:")
		r.emitLine(nemo.TruncateUTF8(detail, 512, " ..."))
	}
	// Each tool call is its own block; the next phase starts fresh.
	r.currentBlock = blockNone
}

// onDiff renders a write/edit diff block on stdout.
func (r *streamRenderer) onDiff(s string) {
	r.closeLine()
	if r.printedAny {
		fmt.Fprintln(r.stdout, "")
	}
	fmt.Fprint(r.stdout, s)
	if !strings.HasSuffix(s, "\n") {
		fmt.Fprintln(r.stdout, "")
	}
	r.printedAny = true
	// Each diff is its own block; the next phase starts fresh.
	r.currentBlock = blockNone
	r.lineOpen = true
}

// reportUsage prints the token/cost delta for a turn that started when
// session usage stood at uBefore, plus session totals; silent when the
// provider reports no usage.
func reportUsage(stderr io.Writer, s *nemo.Session, uBefore nemo.Usage) {
	if turn := s.Usage.Delta(uBefore); turn.PromptTokens > 0 || turn.CompletionTokens > 0 {
		fmt.Fprintf(stderr, "[usage] turn: %s | session: %s\n", turn, s.Usage)
	}
}

type cliDeps struct {
	stdin   io.Reader
	stdout  io.Writer
	stderr  io.Writer
	sigCh   <-chan os.Signal
	isTTY   func() bool
	runTUI  func(*nemo.Agent) error
	runTurn func(
		ctx context.Context,
		root *nemo.Agent,
		s *nemo.Session,
		input string,
		onReasoning, onContent, onSystem func(string),
		onToolStart func(callID, name, args string),
		onToolEnd func(callID, name, args string, ok bool, detail string),
	) error
}

func main() {
	os.Exit(runCLI(os.Args[1:], cliDeps{
		stdin:  os.Stdin,
		stdout: os.Stdout,
		stderr: os.Stderr,
		isTTY:  func() bool { return terminal.Probe(os.Stdin) },
		runTUI: tui.Run,
	}))
}

func runCLI(args []string, deps cliDeps) int {
	stdin := deps.stdin
	if stdin == nil {
		stdin = strings.NewReader("")
	}
	stdout := deps.stdout
	if stdout == nil {
		stdout = io.Discard
	}
	stderr := deps.stderr
	if stderr == nil {
		stderr = io.Discard
	}

	fs := flag.NewFlagSet("nemo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to a JSON config file, or the JSON config text itself")
	task := fs.String("task", "", "one-shot mode: run a single instruction and exit; "+
		"<string> is a path to an instruction file if it exists on disk, otherwise the instruction text itself")
	outputPath := fs.String("output", "", "write only the final assistant answer to this file (requires -task)")
	plain := fs.Bool("plain", false, "use the plain line-based REPL instead of the TUI")
	serveAddr := fs.String("serve", "", "headless HTTP/SSE remote control listen address (host:port)")
	noAuth := fs.Bool("no-auth", false, "disable built-in bearer token authentication (requires -serve)")
	tlsSpec := fs.String("tls", "", "enable HTTPS for -serve: combined cert+key PEM file, cert.pem,key.pem for separate files, or no value for a self-signed certificate")
	if err := fs.Parse(normalizeTLSArgs(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if err := validateFlags(*serveAddr, *noAuth, *tlsSpec, *task, *outputPath, *plain); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}

	selfSignedTLS := *tlsSpec == selfSignedTLSSentinel
	var tlsCert, tlsKey string
	if *tlsSpec != "" && !selfSignedTLS {
		var err error
		tlsCert, tlsKey, err = resolveTLSFiles(*tlsSpec)
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
	}

	cfg, err := loadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}

	root := buildAgent(cfg)

	if *serveAddr != "" {
		var token string
		if !*noAuth {
			token, err = remote.GenerateToken()
			if err != nil {
				fmt.Fprintln(stderr, "error:", err)
				return 1
			}
		}
		srv, err := remote.NewServer(root, remote.ServerOptions{Token: token})
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		var ctx context.Context
		var stop context.CancelFunc
		if deps.sigCh != nil {
			ctx, stop = context.WithCancel(context.Background())
			go func() {
				select {
				case <-deps.sigCh:
					stop()
				case <-ctx.Done():
				}
			}()
		} else {
			ctx, stop = signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		}
		defer stop()
		var serveErr error
		if selfSignedTLS {
			serveErr = srv.ListenAndServeSelfSignedTLS(ctx, *serveAddr, stdout, stderr)
		} else if tlsCert != "" {
			serveErr = srv.ListenAndServeTLS(ctx, *serveAddr, tlsCert, tlsKey, stdout, stderr)
		} else {
			serveErr = srv.ListenAndServe(ctx, *serveAddr, stdout, stderr)
		}
		if serveErr != nil {
			fmt.Fprintln(stderr, "error:", serveErr)
			return 1
		}
		return 0
	}

	isTTY := deps.isTTY
	if isTTY == nil {
		isTTY = func() bool {
			if f, ok := stdin.(*os.File); ok {
				return terminal.Probe(f)
			}
			return false
		}
	}
	runTUI := deps.runTUI
	if runTUI == nil {
		runTUI = tui.Run
	}

	// TUI when stdin is a terminal (and not -plain/-task); the plain REPL
	// below stays the fallback for non-tty use and other platforms.
	if *task == "" && !*plain && isTTY() {
		if err := runTUI(root); err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 1
		}
		return 0
	}

	renderer := newStreamRenderer(stdout, stderr)
	s := nemo.NewSession()

	runTurn := deps.runTurn
	if runTurn == nil {
		runTurn = func(
			ctx context.Context,
			root *nemo.Agent,
			s *nemo.Session,
			input string,
			onReasoning, onContent, onSystem func(string),
			onToolStart func(callID, name, args string),
			onToolEnd func(callID, name, args string, ok bool, detail string),
		) error {
			return root.Run(ctx, s, input, onReasoning, onContent, onSystem, onToolStart, onToolEnd)
		}
	}

	// Signals: Ctrl-C/SIGTERM during a run cancels just that turn; at the
	// prompt it discards the pending line (the tty does that anyway) and a
	// second consecutive press exits. Default signal disposition is never
	// relied on, so a stray SIGINT cannot kill the session. One-shot mode
	// reuses the channel to cancel its single turn.
	sigCh := deps.sigCh
	if sigCh == nil {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
		defer signal.Stop(ch)
		sigCh = ch
	}

	// One-shot mode: -task <string> names a file on disk (instruction read
	// from it) or is the instruction text itself. A single turn runs, then
	// nemo exits: 0 on success, non-zero on error or interrupt.
	if *task != "" {
		instruction := *task
		if _, err := os.Stat(*task); err == nil {
			data, err := os.ReadFile(*task)
			if err != nil {
				fmt.Fprintln(stderr, "error:", err)
				return 1
			}
			instruction = strings.TrimSpace(string(data))
		}
		if instruction == "" {
			fmt.Fprintln(stderr, "error: --task: instruction is empty")
			return 1
		}

		baseCtx := nemo.WithDisplay(context.Background(), renderer.onDiff)
		// A task turn is unbounded: only a signal (or process exit) can end it.
		turnCtx, cancel := context.WithCancel(baseCtx)
		cp := s.Checkpoint()
		uBefore := s.Usage

		runDone := make(chan error, 1)
		go func() {
			runDone <- runTurn(turnCtx, root, s, instruction,
				renderer.onReasoning, renderer.onContent, renderer.onSystem,
				renderer.onToolStart, renderer.onToolEnd)
		}()

		var err error
		interrupted := false
		select {
		case err = <-runDone:
		case <-sigCh:
			cancel()
			interrupted = true
			err = <-runDone // wait for the run to unwind
		}
		cancel()

		if err != nil || interrupted {
			// Drop a partial exchange (e.g. tool_calls without their
			// results); the process exits anyway, but nothing half-
			// finished is left in the session.
			s.Rollback(cp)
			if interrupted {
				fmt.Fprintln(stderr, "\n[interrupted; turn dropped]")
			} else {
				fmt.Fprintln(stderr, "error:", err)
			}
			return 1
		}
		reportUsage(stderr, s, uBefore)
		fmt.Fprintln(stdout)
		if *outputPath != "" {
			if err := writeFinalAnswer(*outputPath, s.FinalAnswer()); err != nil {
				fmt.Fprintln(stderr, "error:", err)
				return 1
			}
		}
		return 0
	}

	fmt.Fprintln(stdout, "nemo: turn-based coding assistant (Ctrl+C aborts a turn; exit or Ctrl-D to quit)")
	fmt.Fprintf(stdout, "nemo: model=%s base=%s\n", root.Model, root.Endpoint)
	if strings.TrimSpace(cfg.SystemPrompt) != "" {
		fmt.Fprintln(stdout, "nemo: custom system prompt in effect")
	}

	// stdin is read from a goroutine so the prompt can select on input
	// and signals at once.
	lines := make(chan string)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdin)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-done:
				return
			}
		}
	}()

	idleInterrupts := 0
	for {
		fmt.Fprint(stdout, "\n> ")
		var input string
		select {
		case line, ok := <-lines:
			if !ok { // EOF (Ctrl-D)
				fmt.Fprintln(stdout)
				return 0
			}
			input = strings.TrimSpace(line)
		case <-sigCh:
			idleInterrupts++
			if idleInterrupts >= 2 {
				fmt.Fprintln(stdout, "\nbye")
				return 0
			}
			fmt.Fprintln(stderr, "\n(to quit: Ctrl+D or \"exit\"; during a run, Ctrl+C aborts the turn)")
			continue
		}
		if input == "" {
			continue
		}
		if input == "exit" || input == "quit" {
			return 0
		}
		idleInterrupts = 0

		// The turn runs on its own context: a 60-minute turn timeout bounds
		// it, and the select below can cancel it on a signal without touching
		// the session or the process. The display emitter rides in the ctx so
		// write/edit can print diffs without a special result channel.
		baseCtx := nemo.WithDisplay(context.Background(), renderer.onDiff)
		turnCtx, cancel := context.WithTimeout(baseCtx, 60*time.Minute)
		cp := s.Checkpoint()
		uBefore := s.Usage

		runDone := make(chan error, 1)
		go func() {
			runDone <- runTurn(turnCtx, root, s, input,
				renderer.onReasoning, renderer.onContent, renderer.onSystem,
				renderer.onToolStart, renderer.onToolEnd)
		}()

		var err error
		interrupted := false
		select {
		case err = <-runDone:
		case <-sigCh:
			cancel()
			interrupted = true
			err = <-runDone // wait for the run to unwind
			// A second press while unwinding means "really quit".
			select {
			case <-sigCh:
				fmt.Fprintln(stdout, "\nbye")
				return 0
			default:
			}
		}
		cancel()

		if err != nil {
			// Drop a partial exchange (e.g. tool_calls without their
			// results) so the history stays valid for the next turn.
			s.Rollback(cp)
			if interrupted {
				fmt.Fprintln(stderr, "\n[interrupted; turn dropped]")
			} else {
				fmt.Fprintln(stderr, "error:", err)
			}
			reportUsage(stderr, s, uBefore)
			continue
		}
		if interrupted {
			// Race: the turn completed before the cancel took effect.
			fmt.Fprintln(stderr, "\n[turn completed before interrupt; kept]")
		}
		reportUsage(stderr, s, uBefore)

		fmt.Fprintln(stdout)
	}
}
