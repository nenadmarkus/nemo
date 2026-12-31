// Package nemo is a minimal coding-agent library: an OpenAI-compatible
// streaming chat client with a tool-use loop, a default workspace tool
// set, and system-prompt assembly (workspace grounding plus
// AGENTS.md/CLAUDE.md context files). The nemo command (cmd/nemo) wires
// it into a terminal REPL.
package nemo

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

/*
stolen from the picoclaw repo
*/
var (
	// Pre-compiled regexes for HTML text extraction
	reScript     = regexp.MustCompile(`<script[\s\S]*?</script>`)
	reStyle      = regexp.MustCompile(`<style[\s\S]*?</style>`)
	reTags       = regexp.MustCompile(`<[^>]+>`)
	reWhitespace = regexp.MustCompile(`[^\S\n]+`)
	reBlankLines = regexp.MustCompile(`\n{3,}`)
	// DuckDuckGo result extraction
	reDDGLink    = regexp.MustCompile(`<a[^>]*class="[^"]*result__a[^"]*"[^>]*href="([^"]+)"[^>]*>([\s\S]*?)</a>`)
	reDDGSnippet = regexp.MustCompile(`<a class="result__snippet[^"]*".*?>([\s\S]*?)</a>`)
)

func extractText(htmlContent string) string {
	result := reScript.ReplaceAllLiteralString(htmlContent, "")
	result = reStyle.ReplaceAllLiteralString(result, "")
	result = reTags.ReplaceAllLiteralString(result, "")

	result = strings.TrimSpace(result)

	result = reWhitespace.ReplaceAllString(result, " ")
	result = reBlankLines.ReplaceAllString(result, "\n\n")

	lines := strings.Split(result, "\n")
	var cleanLines []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line != "" {
			cleanLines = append(cleanLines, line)
		}
	}

	return strings.Join(cleanLines, "\n")
}

// Timeouts and size limits for outbound requests.
const (
	// llmTimeout caps one LLM round trip.
	llmTimeout = 32 * time.Second
	// llmStreamTimeout caps one streaming LLM round trip. Streaming needs more
	// headroom than a one-shot call: thinking models can emit nothing for a
	// while before the first token, and [DONE] only arrives at the very end.
	llmStreamTimeout = 5 * time.Minute
	// fetchTimeout caps one tool fetch.
	fetchTimeout = 15 * time.Second

	// maxLLMResponseBytes caps one LLM response body.
	maxLLMResponseBytes int64 = 1 << 20
	// maxToolResponseBytes is the hard cap (and default) for tool fetch
	// bodies; model-supplied max_bytes can only lower it.
	maxToolResponseBytes int64 = 2 << 20
	// maxToolResultBytes caps a tool result fed back into the conversation.
	maxToolResultBytes = 64 << 10

	// maxReadLines and maxReadBytes cap read output so a huge file cannot
	// flood the context; maxReadBytes leaves room for the continuation
	// footer under maxToolResultBytes. (Explicit types: inside a const
	// block an omitted type would inherit int64 from maxToolResultBytes.)
	maxReadLines int   = 2000
	maxReadBytes int64 = 48 << 10

	// maxImageBytes caps one image attachment (raw bytes, before the
	// ~4/3 base64 inflation in the request): 4 MiB encodes to ~5.5 MiB,
	// inside the tightest provider limit (Anthropic accepts ~5 MiB).
	maxImageBytes int64 = 4 << 20

	// maxAgentsBytes caps the combined AGENTS.md/CLAUDE.md project
	// instructions injected into the system prompt.
	maxAgentsBytes int = 32 << 10

	// maxRedirects bounds redirect chains.
	maxRedirects = 10

	// maxRetries bounds transient LLM call attempts (network errors, 429/5xx).
	maxRetries = 3
	// maxBackoff caps the sleep between LLM retries.
	maxBackoff = 5 * time.Second

	// maxConcurrentToolCalls bounds how many handlers from one tool-call
	// batch execute at once, so a model gone wild with a huge parallel
	// batch cannot open an unbounded pile of sockets or file handles.
	// Mutating calls run inline (one at a time) outside the pool.
	maxConcurrentToolCalls = 8
)

/*
tool defs
*/

// nemo's default standing instruction to the model.
const DefaultSystemPrompt = "You are an expert assistant operating inside `nemo`, a minimal yet capable agent harness. " +
	"You help users by doing research, reading files, executing commands, editing code, and writing new files.\n\n" +
	"Guidelines:\n" +
	"* be minimal and brief\n" +
	"* take action with available tools rather than merely describing what the user could do\n" +
	"* show file paths clearly when working with files\n" +
	"* be mindful with destructive and irreversible actions\n" +
	"* when several tool calls are independent, issue them all in one message so they run in parallel\n" +
	"* ask the user to clarify only when their intent is materially uncertain"

// GroundedPrompt appends workspace facts (cwd, platform, today's date) to
// the base instructions so the model knows where and when it operates.
// Computed once per process; a multi-hour session may see a stale date.
func GroundedPrompt(base string) string {
	cwd, err := os.Getwd()
	if err != nil {
		cwd = fmt.Sprintf("(unknown: %v)", err)
	}
	return base +
		"\n\nCurrent working directory: " + cwd +
		"\nPlatform: " + runtime.GOOS + "/" + runtime.GOARCH +
		"\nDate: " + time.Now().Format("Monday, January 2, 2006")
}

// ResolveSystemPrompt returns the system prompt to run with: base when it
// carries actual text, nemo's DefaultSystemPrompt otherwise, grounded with
// workspace facts either way. Callers that let the standing instructions
// be configured can pass their value through unchanged and get the default
// for free when it is unset (or blank).
func ResolveSystemPrompt(base string) string {
	if strings.TrimSpace(base) == "" {
		base = DefaultSystemPrompt
	}
	return GroundedPrompt(base)
}

// Tool is a function the model may call; ctx carries the run's deadline
// and cancellation.
type Tool struct {
	Name        string
	Description string
	Parameters  map[string]any
	// Mutating marks a tool that changes state (write, edit, delete).
	// When one assistant message carries several tool calls, non-mutating
	// handlers run in parallel while mutating ones execute one at a time
	// in issue order, so independent reads overlap but read-modify-write
	// tools cannot race each other.
	Mutating bool
	Handler  func(ctx context.Context, args map[string]any) (string, error)
}

// PathFilter decides which paths a tree walk visits: rel is the path
// relative to the walk root (in the host's separator form), isDir
// distinguishes directories from files, and a false return excludes the
// path — a rejected directory takes its whole subtree with it. A nil
// PathFilter admits everything.
type PathFilter func(rel string, isDir bool) bool

// FilterFactory generates the PathFilter for a walk of root right before
// it starts, so root-dependent policies (reading a config file at the
// root, for instance) re-evaluate on every traversal. A nil
// FilterFactory admits everything.
type FilterFactory func(root string) PathFilter

// walkTree walks root (a file or directory), calling fn for each file
// admitted by filter (nil admits everything). The filter sees every path
// below the root — excluding a directory excludes its subtree — but never
// the root itself. Unreadable entries are skipped.
func walkTree(root string, filter PathFilter, fn func(path string)) error {
	info, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		fn(root)
		return nil
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // skip unreadable entries
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == "." {
			return nil
		}
		if filter != nil && !filter(rel, d.IsDir()) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		fn(p)
		return nil
	})
}

// displayKey keys the console emitter carried in the run context; write
// and edit use it to show diffs to the user without echoing them back
// into the model's context.
type displayKey struct{}

// WithDisplay returns a context carrying f as the display emitter.
func WithDisplay(ctx context.Context, f func(string)) context.Context {
	return context.WithValue(ctx, displayKey{}, f)
}

// displayFrom returns the display emitter in ctx, or nil when absent.
func displayFrom(ctx context.Context) func(string) {
	f, _ := ctx.Value(displayKey{}).(func(string))
	return f
}

// attachmentKey keys the attachment collector carried in the run context;
// the read tool uses it to hand image URLs to processToolCalls without
// changing the Tool handler signature — the same trick as the display
// emitter.
type attachmentKey struct{}

// WithAttachments returns a context carrying sink as the attachment
// collector: handlers call it with an image URL that processToolCalls
// encodes into the tool message as an image_url content part.
func WithAttachments(ctx context.Context, sink func(imageURL string)) context.Context {
	return context.WithValue(ctx, attachmentKey{}, sink)
}

// attachFrom returns the attachment collector in ctx, or nil when absent.
func attachFrom(ctx context.Context) func(string) {
	f, _ := ctx.Value(attachmentKey{}).(func(string))
	return f
}

// ImageTransport turns an image file into a URL the model can see
type ImageTransport func(ctx context.Context, path string) (string, error)

// imageMediaTypes are the raster formats providers accept as vision
// input; SVG is deliberately excluded (no provider renders it).
var imageMediaTypes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/gif":  true,
	"image/webp": true,
	"image/bmp":  true,
}

// SniffImage returns the media type when data begins with a supported
// raster image signature, "" otherwise. Sniffing the actual bytes (rather
// than trusting the extension) keeps a text file named .png readable as
// text and catches extension-less images. Exported so custom
// ImageTransport implementations can apply the same admission check.
func SniffImage(data []byte) string {
	ct := http.DetectContentType(data) // considers at most the first 512 bytes
	if imageMediaTypes[ct] {
		return ct
	}
	return ""
}

// DefaultImageURL is the built-in image transport: read the file, sniff
// the media type, enforce maxImageBytes, and return a base64 data: URL
// for an image_url content part. Nothing is wired implicitly — pass it
// to NewReadTool (or DefaultTools) to enable image attachments, or
// supply a custom transport instead, e.g. one that uploads the file and
// returns a hosted link (prefer long-lived links: tool messages persist
// in the session history and are re-sent every turn).
func DefaultImageURL(ctx context.Context, path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	media := SniffImage(data)
	if media == "" {
		return "", fmt.Errorf("%s: not a supported image (png, jpg, gif, webp, bmp)", path)
	}
	if int64(len(data)) > maxImageBytes {
		return "", fmt.Errorf("%s: %s image is %d bytes; image attachments are capped at %d bytes",
			path, media, len(data), maxImageBytes)
	}
	return "data:" + media + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

// diffOp is one rendered diff line: ' ' context, '-' removed, '+' added.
type diffOp struct {
	mark byte
	line string
}

// lcsOps computes a minimal edit script turning a into b (LCS dynamic
// programming; callers keep the inputs small).
func lcsOps(a, b []string) []diffOp {
	n, m := len(a), len(b)
	dp := make([][]int, n+1)
	for i := range dp {
		dp[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			switch {
			case a[i] == b[j]:
				dp[i][j] = dp[i+1][j+1] + 1
			case dp[i+1][j] >= dp[i][j+1]:
				dp[i][j] = dp[i+1][j]
			default:
				dp[i][j] = dp[i][j+1]
			}
		}
	}
	var ops []diffOp
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case a[i] == b[j]:
			ops = append(ops, diffOp{' ', a[i]})
			i++
			j++
		case dp[i+1][j] >= dp[i][j+1]:
			ops = append(ops, diffOp{'-', a[i]})
			i++
		default:
			ops = append(ops, diffOp{'+', b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{'-', a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{'+', b[j]})
	}
	return ops
}

// diffLines renders a compact human-readable diff of old → nw for the
// console: the shared prefix/suffix is trimmed, the changed middle is
// diffed via LCS, and up to three context lines frame each side. Output
// is capped so a pathological change cannot flood the screen.
func diffLines(path string, old, nw []string, isNewFile bool) string {
	const (
		contextLines = 3   // framing lines on each side
		maxMiddle    = 300 // LCS input cap per side
		maxOutput    = 80  // rendered line cap
	)

	var b strings.Builder
	if isNewFile {
		fmt.Fprintf(&b, "[diff: %s] (new file, %d lines)\n", path, len(nw))
	} else {
		fmt.Fprintf(&b, "[diff: %s] (%d -> %d lines)\n", path, len(old), len(nw))
	}

	// Shared prefix, then shared suffix of what remains.
	p := 0
	for p < len(old) && p < len(nw) && old[p] == nw[p] {
		p++
	}
	s := 0
	for s < min(len(old), len(nw))-p {
		if old[len(old)-1-s] != nw[len(nw)-1-s] {
			break
		}
		s++
	}
	aMid := old[p : len(old)-s]
	bMid := nw[p : len(nw)-s]
	if len(aMid)+len(bMid) == 0 {
		b.WriteString("  (unchanged)\n")
		return b.String()
	}

	pre := old[max(0, p-contextLines):p]
	post := old[len(old)-s : min(len(old)-s+contextLines, len(old))]

	var body []diffOp
	if len(aMid) > maxMiddle || len(bMid) > maxMiddle {
		for _, l := range pre {
			body = append(body, diffOp{' ', l})
		}
		body = append(body, diffOp{'-', fmt.Sprintf("[...%d lines removed...]", len(aMid))})
		body = append(body, diffOp{'+', fmt.Sprintf("[...%d lines added...]", len(bMid))})
		for _, l := range post {
			body = append(body, diffOp{' ', l})
		}
	} else {
		for _, l := range pre {
			body = append(body, diffOp{' ', l})
		}
		body = append(body, lcsOps(aMid, bMid)...)
		for _, l := range post {
			body = append(body, diffOp{' ', l})
		}
	}

	for i, op := range body {
		if i == maxOutput {
			b.WriteString("[...diff truncated...]\n")
			break
		}
		fmt.Fprintf(&b, "%c %s\n", op.mark, TruncateUTF8(op.line, 200, " ..."))
	}
	return b.String()
}

// containsCwd reports whether dir is the working directory itself or an
// ancestor of it — i.e. removing dir would take the workspace with it.
// filepath.Rel(dir, cwd) names the walk from dir to cwd: it is ".." or
// starts with "../" only when cwd lies outside dir, so anything else
// (including "." itself) means cwd is at or inside dir. Fails closed:
// if the relationship cannot be established, dir is treated as dangerous.
func containsCwd(dir string) bool {
	cwd, err := os.Getwd()
	if err != nil {
		return true
	}
	rel, err := filepath.Rel(dir, cwd)
	if err != nil {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Default tool constructors. Each returns one ready-to-use Tool; the
// agent itself is tool-agnostic, so embedders compose all of them
// (DefaultTools), a subset (the individual constructors), or none (their
// own tools) into the Agent.Tools slice.

// NewFetchTool returns the outbound-HTTP fetch tool.
func NewFetchTool() Tool {
	return Tool{
		Name:        "fetch",
		Description: "make an HTTP request to a URL and return the response body or extracted readable content",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{
					"type": "string",
				},
				"method": map[string]any{
					"type":    "string",
					"default": "GET",
				},
				"headers": map[string]any{
					"type": "object",
					"additionalProperties": map[string]any{
						"type": "string",
					},
				},
				"body": map[string]any{
					"type": "string",
				},
				"max_bytes": map[string]any{
					"type":        "integer",
					"description": "maximum response size in bytes (default 2097152)",
				},
				"readable": map[string]any{
					"type":        "boolean",
					"description": "light postprocessing to extract readable content by removing script and style tags, etc.",
				},
			},
			"required": []string{"url"},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {

			urlStr, ok := args["url"].(string)
			if !ok || urlStr == "" {
				return "", fmt.Errorf("url is required")
			}

			// http/https only.
			u, err := url.Parse(urlStr)
			if err != nil {
				return "", fmt.Errorf("invalid url: %w", err)
			}
			if u.Scheme != "http" && u.Scheme != "https" {
				return "", fmt.Errorf("scheme %q not allowed (http/https only)", u.Scheme)
			}

			method := "GET"
			if m, ok := args["method"].(string); ok && m != "" {
				method = strings.ToUpper(m)
			}

			var body io.Reader
			if b, ok := args["body"].(string); ok && b != "" {
				body = strings.NewReader(b)
			}

			reqCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
			defer cancel()

			req, err := http.NewRequestWithContext(reqCtx, method, urlStr, body)
			if err != nil {
				return "", err
			}

			req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")

			if h, ok := args["headers"].(map[string]any); ok {
				for k, v := range h {
					if vs, ok := v.(string); ok {
						req.Header.Set(k, vs)
					}
				}
			}

			res, err := httpClient.Do(req)
			if err != nil {
				return "", err
			}
			defer res.Body.Close()

			// Clamp the model-supplied cap; only values below the hard cap
			// are honored.
			maxBytes := maxToolResponseBytes
			if mb, ok := args["max_bytes"].(float64); ok && mb > 0 && mb < float64(maxToolResponseBytes) {
				maxBytes = int64(mb)
			}

			data, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
			if err != nil {
				return "", err
			}

			readable := false
			if r, ok := args["readable"].(bool); ok {
				readable = r
			}

			out := string(data)
			if int64(len(data)) > maxBytes {
				out = TruncateUTF8(out, int(maxBytes), "\n...[truncated]")
			}
			if readable {
				out = extractText(out)
			}

			return out, nil
		},
	}
}

// NewReadTool returns the file-reading tool; imageURL attaches images the
// model can see, nil = text-only summaries (attachments disabled).
func NewReadTool(imageURL ImageTransport) Tool {
	return Tool{
		Name: "read",
		Description: "read a text file; lines are prefixed with 1-indexed line numbers like \"123| text\" " +
			"(strip that prefix when quoting file text elsewhere, e.g. in edit's old_text); " +
			"offset is the 1-indexed first line, limit caps the line count; " +
			"image files (png, jpg, gif, webp, bmp) are returned as image attachments you can see (offset/limit do not apply)",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":   map[string]any{"type": "string"},
				"offset": map[string]any{"type": "integer", "description": "1-indexed line to start from"},
				"limit":  map[string]any{"type": "integer", "description": "maximum number of lines to return"},
			},
			"required": []string{"path"},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			path, ok := args["path"].(string)
			if !ok || path == "" {
				return "", fmt.Errorf("path is required")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			// Images ride along as multimodal attachments instead of numbered
			// text; the summary line is all the console (and the onToolEnd report)
			// ever sees of them. Sniffing happens before the binary check below
			// because image formats trip it (PNG, GIF, BMP, WebP carry NUL
			// bytes; a NUL-free JPEG would still sniff here first). The URL
			// comes from the transport captured when the tool was built: the
			// built-in base64 data URL, an upload returning a hosted link,
			// or none at all (nil = disabled).
			if media := SniffImage(data); media != "" {
				if int64(len(data)) > maxImageBytes {
					return "", fmt.Errorf("%s: %s image is %d bytes; image attachments are capped at %d bytes",
						path, media, len(data), maxImageBytes)
				}
				summary := fmt.Sprintf("%s: %s image, %d bytes", path, media, len(data))
				attach := attachFrom(ctx)
				if imageURL == nil || attach == nil {
					return summary + " (image attachments not supported here)", nil
				}
				url, err := imageURL(ctx, path)
				if err != nil {
					return "", fmt.Errorf("image transport failed for %s: %w", path, err)
				}
				attach(url)
				return summary + " (image attached)", nil
			}
			if bytes.IndexByte(data, 0) >= 0 {
				return "", fmt.Errorf("%s: binary file", path)
			}
			if len(data) == 0 {
				return fmt.Sprintf("%s: empty file", path), nil
			}
			lines := strings.Split(string(data), "\n")
			total := len(lines)

			start := 0
			if o, ok := args["offset"].(float64); ok && int(o) > 1 {
				start = int(o) - 1
			}
			if start >= total {
				return "", fmt.Errorf("offset %d beyond end of file (%d lines)", start+1, total)
			}
			limit := total - start
			if l, ok := args["limit"].(float64); ok && int(l) > 0 && int(l) < limit {
				limit = int(l)
			}
			if limit > maxReadLines {
				limit = maxReadLines
			}

			// Numbered output, byte-capped below maxToolResultBytes so the
			// continuation footer survives intact. At least one line is
			// always emitted; a pathologically long single line falls
			// through to Run's hard truncation.
			width := len(strconv.Itoa(total))
			var b strings.Builder
			fmt.Fprintf(&b, "%s: %d lines, %d bytes", path, total, len(data))
			if start > 0 {
				fmt.Fprintf(&b, " (from line %d)", start+1)
			}
			b.WriteByte('\n')

			last := start // 0-indexed; will hold the last line written
			for i := start; i < start+limit && i < total; i++ {
				entry := fmt.Sprintf("%*d| %s\n", width, i+1, lines[i])
				if i > start && b.Len()+len(entry) > int(maxReadBytes) {
					break
				}
				b.WriteString(entry)
				last = i
			}
			if last+1 < total {
				fmt.Fprintf(&b, "...[showing lines %d-%d of %d; use offset=%d to continue]\n",
					start+1, last+1, total, last+2)
			}
			return b.String(), nil
		},
	}
}

// NewWriteTool returns the file-writing tool.
func NewWriteTool() Tool {
	return Tool{
		Name:        "write",
		Description: "write content to a file, creating or overwriting it (makes parent directories)",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":    map[string]any{"type": "string"},
				"content": map[string]any{"type": "string"},
			},
			"required": []string{"path", "content"},
		},
		Mutating: true,
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			path, ok := args["path"].(string)
			if !ok || path == "" {
				return "", fmt.Errorf("path is required")
			}
			content, ok := args["content"].(string)
			if !ok {
				return "", fmt.Errorf("content is required")
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return "", err
			}
			// Diff preview against the previous content (if any); shown to
			// the user only, the tool result stays short.
			prev, rerr := os.ReadFile(path)
			if display := displayFrom(ctx); display != nil {
				var oldLines []string
				if rerr == nil {
					oldLines = strings.Split(string(prev), "\n")
				}
				display(diffLines(path, oldLines, strings.Split(content, "\n"), rerr != nil))
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				return "", err
			}
			return fmt.Sprintf("wrote %d bytes to %s", len(content), path), nil
		},
	}
}

// NewEditTool returns the exact-replace editing tool.
func NewEditTool() Tool {
	return Tool{
		Name:        "edit",
		Description: "replace text in a file; old_text must occur exactly once",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":     map[string]any{"type": "string"},
				"old_text": map[string]any{"type": "string"},
				"new_text": map[string]any{"type": "string"},
			},
			"required": []string{"path", "old_text", "new_text"},
		},
		Mutating: true,
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			path, _ := args["path"].(string)
			oldText, _ := args["old_text"].(string)
			newText, _ := args["new_text"].(string)
			if path == "" || oldText == "" {
				return "", fmt.Errorf("path and old_text are required")
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			n := strings.Count(string(data), oldText)
			if n == 0 {
				return "", fmt.Errorf("old_text not found in %s", path)
			}
			if n > 1 {
				return "", fmt.Errorf("old_text matches %d locations in %s; make it unique", n, path)
			}
			out := strings.Replace(string(data), oldText, newText, 1)
			if display := displayFrom(ctx); display != nil {
				display(diffLines(path, strings.Split(string(data), "\n"), strings.Split(out, "\n"), false))
			}
			if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
				return "", err
			}
			return "ok", nil
		},
	}
}

// NewDeleteTool returns the file/directory deletion tool.
func NewDeleteTool() Tool {
	return Tool{
		Name:        "delete",
		Description: "delete a file or directory (irreversible); directories require recursive=true",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path":      map[string]any{"type": "string"},
				"recursive": map[string]any{"type": "boolean", "description": "delete a directory and all of its contents"},
			},
			"required": []string{"path"},
		},
		Mutating: true,
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			path, ok := args["path"].(string)
			if !ok || path == "" {
				return "", fmt.Errorf("path is required")
			}
			// Lstat (not Stat) so a symlink is deleted as a link, never
			// followed into its target.
			info, err := os.Lstat(path)
			if err != nil {
				return "", err
			}
			recursive, _ := args["recursive"].(bool)
			if info.IsDir() {
				if !recursive {
					return "", fmt.Errorf("%s is a directory; pass recursive=true to delete it and its contents", path)
				}
				// Refuse to delete the working directory or any of its
				// ancestors: an ancestor of cwd contains the workspace.
				abs, aerr := filepath.Abs(path)
				if aerr != nil {
					return "", fmt.Errorf("refusing to delete %s: cannot resolve path: %w", path, aerr)
				}
				if containsCwd(abs) {
					return "", fmt.Errorf("refusing to delete %s: it is the working directory or contains it", path)
				}
				if err := os.RemoveAll(path); err != nil {
					return "", err
				}
				return fmt.Sprintf("deleted directory %s", path), nil
			}
			if err := os.Remove(path); err != nil {
				return "", err
			}
			return fmt.Sprintf("deleted %s", path), nil
		},
	}
}

// NewGrepTool returns the regex content-search tool. filterFactory
// generates the filter deciding which paths a search visits; nil searches
// everything. Binary files are always skipped. The nemo command passes
// its workspace filter factory; other domains supply their own.
func NewGrepTool(filterFactory FilterFactory) Tool {
	skipped := "binary files are skipped"
	if filterFactory != nil {
		skipped = "binary files and filtered paths are skipped"
	}
	return Tool{
		Name:        "grep",
		Description: "search file contents for a regex; returns matching lines as path:line: text; " + skipped,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern":     map[string]any{"type": "string"},
				"path":        map[string]any{"type": "string", "description": "file or directory (default .)"},
				"ignore_case": map[string]any{"type": "boolean"},
			},
			"required": []string{"pattern"},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			pattern, _ := args["pattern"].(string)
			if pattern == "" {
				return "", fmt.Errorf("pattern is required")
			}
			if ic, ok := args["ignore_case"].(bool); ok && ic {
				pattern = "(?i)" + pattern
			}
			re, err := regexp.Compile(pattern)
			if err != nil {
				return "", fmt.Errorf("invalid pattern: %w", err)
			}
			root := "."
			if p, ok := args["path"].(string); ok && p != "" {
				root = p
			}
			var pf PathFilter
			if filterFactory != nil {
				pf = filterFactory(root)
			}
			const maxMatches = 100
			var out []string
			truncated := false
			err = walkTree(root, pf, func(path string) {
				if truncated {
					return
				}
				f, err := os.Open(path)
				if err != nil {
					return
				}
				defer f.Close()
				// Skip binary files: a NUL byte in the first 8KB is the
				// classic heuristic (read applies the same check to whole
				// files). Peek does not consume, so the scanner still sees
				// the sniffed bytes.
				br := bufio.NewReaderSize(f, 8192)
				head, _ := br.Peek(8192)
				if bytes.IndexByte(head, 0) >= 0 {
					return
				}
				sc := bufio.NewScanner(br)
				sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
				for i := 1; sc.Scan(); i++ {
					if re.MatchString(sc.Text()) {
						if len(out) >= maxMatches {
							truncated = true
							break
						}
						out = append(out, fmt.Sprintf("%s:%d: %s", path, i, TruncateUTF8(sc.Text(), 500, " ...")))
					}
				}
			})
			if err != nil {
				return "", err
			}
			if len(out) == 0 {
				return "no matches", nil
			}
			if truncated {
				out = append(out, "...[truncated at 100 matches]")
			}
			return strings.Join(out, "\n"), nil
		},
	}
}

// NewFindTool returns the glob file-finding tool. filterFactory generates
// the filter deciding which paths a search visits; nil searches
// everything. The nemo command passes its workspace filter factory;
// other domains supply their own.
func NewFindTool(filterFactory FilterFactory) Tool {
	skipped := ""
	if filterFactory != nil {
		skipped = "; filtered paths are skipped"
	}
	return Tool{
		Name:        "find",
		Description: "find files whose name or path matches a glob pattern (e.g. *.go, **/*_test.go)" + skipped,
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"pattern": map[string]any{"type": "string"},
				"path":    map[string]any{"type": "string", "description": "directory to search (default .)"},
			},
			"required": []string{"pattern"},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			pattern, _ := args["pattern"].(string)
			if pattern == "" {
				return "", fmt.Errorf("pattern is required")
			}
			root := "."
			if p, ok := args["path"].(string); ok && p != "" {
				root = p
			}
			trim := strings.TrimPrefix(pattern, "**/")
			match := func(pat, name string) bool {
				ok, err := filepath.Match(pat, name)
				return err == nil && ok
			}
			var pf PathFilter
			if filterFactory != nil {
				pf = filterFactory(root)
			}
			const maxResults = 1000
			var out []string
			truncated := false
			err := walkTree(root, pf, func(p string) {
				if truncated {
					return
				}
				rel, err := filepath.Rel(root, p)
				if err != nil {
					return
				}
				rel = filepath.ToSlash(rel)
				base := filepath.Base(p)
				if match(pattern, base) || match(pattern, rel) ||
					match(trim, base) || match(trim, rel) {
					if len(out) >= maxResults {
						truncated = true
						return
					}
					out = append(out, rel)
				}
			})
			if err != nil {
				return "", err
			}
			if len(out) == 0 {
				return "no matches", nil
			}
			if truncated {
				out = append(out, "...[truncated at 1000 results]")
			}
			return strings.Join(out, "\n"), nil
		},
	}
}

// NewLsTool returns the directory-listing tool.
func NewLsTool() Tool {
	return Tool{
		Name:        "ls",
		Description: "list directory entries (directories get a trailing /)",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string", "description": "directory (default .)"},
			},
		},
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			root := "."
			if p, ok := args["path"].(string); ok && p != "" {
				root = p
			}
			entries, err := os.ReadDir(root)
			if err != nil {
				return "", err
			}
			const maxEntries = 500
			var out []string
			truncated := false
			for _, e := range entries {
				if len(out) >= maxEntries {
					truncated = true
					break
				}
				name := e.Name()
				if e.IsDir() {
					name += "/"
				}
				out = append(out, name)
			}
			if truncated {
				out = append(out, "...[truncated at 500 entries]")
			}
			return strings.Join(out, "\n"), nil
		},
	}
}

// ExecResult is the exec tool's output.
type ExecResult struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// shellCommand builds the platform shell invocation for command:
// powershell.exe on Windows, plain sh elsewhere. -NoProfile keeps
// PowerShell from loading startup scripts; -NonInteractive stops it
// from blocking on prompts.
func shellCommand(ctx context.Context, command string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		cmd := exec.CommandContext(ctx,
			"powershell.exe",
			"-NoProfile",
			"-NonInteractive",
			"-Command",
			command,
		)
		configureShellCommand(cmd)
		return cmd
	}

	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	configureShellCommand(cmd)
	return cmd
}

// NewExecTool returns the shell-execution tool: one command under the
// platform shell (sh on Unix, powershell.exe on Windows) with an
// optional timeout (default 30s, further capped by
// the run context's own deadline). The result — stdout, stderr, and
// exit code as JSON — is a successful tool result even on a nonzero
// exit, so the model can see the failure and react; timeouts and spawn
// failures come back as errors.
func NewExecTool() Tool {
	return Tool{
		Name:        "exec",
		Description: "execute a shell command (sh on unix, powershell on windows) and return stdout, stderr, and the exit code",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command":    map[string]any{"type": "string", "description": "shell command to run"},
				"timeout_ms": map[string]any{"type": "integer", "description": "timeout in milliseconds (default 30000)"},
			},
			"required": []string{"command"},
		},
		// Mutating: a command can change state, so within one batch exec
		// calls run inline in issue order instead of racing other calls.
		Mutating: true,
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			command, _ := args["command"].(string)
			if command == "" {
				return "", fmt.Errorf("command is required")
			}

			timeout := 30 * time.Second
			if t, ok := args["timeout_ms"].(float64); ok && t > 0 {
				timeout = time.Duration(t) * time.Millisecond
			}
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()

			cmd := shellCommand(ctx, command)
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			err := cmd.Run()

			exitCode := 0
			if err != nil {
				// CommandContext kills the process on expiry, and that
				// surfaces as an ExitError; check the context first so
				// timeouts read as timeouts, not as nonzero exits.
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					return "", err
				}
				exitCode = exitErr.ExitCode()
			}

			out, err := json.Marshal(ExecResult{
				Stdout:   stdout.String(),
				Stderr:   stderr.String(),
				ExitCode: exitCode,
			})
			if err != nil {
				return "", err
			}
			return string(out), nil
		},
	}
}

// DefaultTools returns nemo's standard tool set, wiring the image
// transport into read and the filter factory into grep and find. imageURL
// may be nil (attachments disabled), filterFactory nil (search
// everything); the nemo command passes its workspace filter factory.
// Embedders wanting a subset (or none) of these tools compose the
// New*Tool constructors, or their own, into Agent.Tools directly.
func DefaultTools(imageURL ImageTransport, filterFactory FilterFactory) []Tool {
	return []Tool{
		NewFetchTool(),
		NewReadTool(imageURL),
		NewWriteTool(),
		NewEditTool(),
		NewDeleteTool(),
		NewGrepTool(filterFactory),
		NewFindTool(filterFactory),
		NewLsTool(),
		NewExecTool(),
	}
}

// buildToolSpecs renders tools as OpenAI-style function specs, preserving
// the caller's order.
func buildToolSpecs(tools []Tool) []map[string]any {
	specs := make([]map[string]any, 0, len(tools))

	for _, t := range tools {
		specs = append(specs, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Parameters,
			},
		})
	}

	return specs
}

// Outbound request policy: redirect rules and shared client.

// checkRedirect applies the outbound policy to every redirect hop:
// http/https only, bounded chain length. (Go itself strips Authorization
// on cross-host redirects.)
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return fmt.Errorf("blocked redirect to scheme %q", req.URL.Scheme)
	}
	return nil
}

// httpClient is shared by all outbound traffic (LLM calls and fetches).
var httpClient = &http.Client{
	CheckRedirect: checkRedirect,
}

// Small helpers.

// readCapped reads up to limit bytes, erroring if the body is larger
// (rather than truncating it into invalid JSON).
func readCapped(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d byte limit", limit)
	}
	return data, nil
}

// TruncateUTF8 cuts s to at most limit bytes without splitting a multi-byte
// rune, appending marker when something was cut.
func TruncateUTF8(s string, limit int, marker string) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + marker
}

// extractUpstreamError pulls a human-readable message out of an OpenAI-style
// error body: {"error": "msg"} or {"error": {"message": "msg", ...}}.
func extractUpstreamError(result map[string]any) string {
	switch e := result["error"].(type) {
	case string:
		return e
	case map[string]any:
		if msg, _ := e["message"].(string); msg != "" {
			return msg
		}
	}
	return ""
}

// sleepCtx sleeps for d, returning early with the context's error if the run
// is cancelled meanwhile.
func sleepCtx(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// llmCall sends a JSON payload to the LLM endpoint and returns the status and
// body. Transient failures (network/read errors, 429 and 5xx) are retried up
// to maxRetries times with capped exponential backoff, honoring Retry-After
// when present.
func llmCall(ctx context.Context, url, apiKey string, headers map[string]string, payload []byte) (int, []byte, error) {
	for attempt := 0; ; attempt++ {
		var resp *http.Response

		// Per-attempt deadline within the run context.
		reqCtx, cancel := context.WithTimeout(ctx, llmTimeout)

		req, err := http.NewRequestWithContext(
			reqCtx,
			http.MethodPost,
			url,
			bytes.NewReader(payload),
		)
		if err != nil {
			cancel()
			return 0, nil, err
		}
		applyLLMHeaders(req, apiKey, headers)

		var respBody []byte
		resp, err = httpClient.Do(req)
		if err == nil {
			var readErr error
			respBody, readErr = readCapped(resp.Body, maxLLMResponseBytes)
			resp.Body.Close() // close immediately after reading, saves memory
			cancel()

			if readErr != nil {
				err = readErr
			} else if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
				return resp.StatusCode, respBody, nil
			} else {
				err = fmt.Errorf("upstream %s: %s", resp.Status,
					TruncateUTF8(strings.TrimSpace(string(respBody)), 1024, " ...[truncated]"))
			}
		} else {
			cancel()
		}

		if attempt >= maxRetries || ctx.Err() != nil {
			return 0, nil, err
		}

		delay := time.Second << attempt
		if resp != nil {
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				if secs, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && secs >= 0 {
					delay = time.Duration(secs) * time.Second
				}
			}
		}
		if delay > maxBackoff {
			delay = maxBackoff
		}
		if err := sleepCtx(ctx, delay); err != nil {
			return 0, nil, err
		}
	}
}

// Usage is token/cost accounting for one LLM request, following the
// OpenAI/OpenRouter "usage" object: prompt_tokens / completion_tokens
// (total = sum), with prompt_tokens_details.cached_tokens counted inside
// prompt tokens and completion_tokens_details.reasoning_tokens inside
// completion tokens. OpenRouter adds cost (USD). JSON numbers arrive as
// float64 and are converted; fields the provider omits stay zero.
type Usage struct {
	PromptTokens     int64
	CompletionTokens int64
	CachedTokens     int64 // subset of PromptTokens
	ReasoningTokens  int64 // subset of CompletionTokens
	Cost             float64
}

// parseUsage extracts a usage object; a nil map yields the zero value.
func parseUsage(m map[string]any) Usage {
	var u Usage
	if m == nil {
		return u
	}
	u.PromptTokens = numAs(m, "prompt_tokens")
	u.CompletionTokens = numAs(m, "completion_tokens")
	if d, ok := m["prompt_tokens_details"].(map[string]any); ok {
		u.CachedTokens = numAs(d, "cached_tokens")
	}
	if d, ok := m["completion_tokens_details"].(map[string]any); ok {
		u.ReasoningTokens = numAs(d, "reasoning_tokens")
	}
	if c, ok := m["cost"].(float64); ok {
		u.Cost = c
	}
	return u
}

// numAs reads a JSON number field as int64.
func numAs(m map[string]any, key string) int64 {
	if f, ok := m[key].(float64); ok {
		return int64(f)
	}
	return 0
}

// add accumulates other into u.
func (u *Usage) add(other Usage) {
	u.PromptTokens += other.PromptTokens
	u.CompletionTokens += other.CompletionTokens
	u.CachedTokens += other.CachedTokens
	u.ReasoningTokens += other.ReasoningTokens
	u.Cost += other.Cost
}

// Delta returns how much u has grown relative to an earlier snapshot.
func (u Usage) Delta(base Usage) Usage {
	return Usage{
		PromptTokens:     u.PromptTokens - base.PromptTokens,
		CompletionTokens: u.CompletionTokens - base.CompletionTokens,
		CachedTokens:     u.CachedTokens - base.CachedTokens,
		ReasoningTokens:  u.ReasoningTokens - base.ReasoningTokens,
		Cost:             u.Cost - base.Cost,
	}
}

// String renders a compact report; details are included only when present.
func (u Usage) String() string {
	s := fmt.Sprintf("%d in / %d out", u.PromptTokens, u.CompletionTokens)
	if u.CachedTokens > 0 {
		s += fmt.Sprintf(" (%d cached)", u.CachedTokens)
	}
	if u.ReasoningTokens > 0 {
		s += fmt.Sprintf(" (%d reasoning)", u.ReasoningTokens)
	}
	if u.Cost > 0 {
		s += fmt.Sprintf(" $%.5f", u.Cost)
	}
	return s
}

// sseResult carries the assembled assistant message plus how the stream ended:
// whether any token streamed, the last finish_reason seen, and the usage
// object from the final chunk (zero when the provider sends none).
type sseResult struct {
	assistant    map[string]any
	streamed     bool
	finishReason string
	usage        Usage
}

// reasoningDetailsAccumulator collects the reasoning_details extension that
// OpenRouter (and gateways mirroring it) streams alongside the legacy
// reasoning string. Entries are keyed by index (then id, then the latest
// block of the same type) and their text-like fields are concatenated across
// chunks; identity fields (type, format, id, index, signature) keep their
// latest value. Entries that share a stream slot but differ in type or id are
// kept as separate blocks (parallel signatures), and keyless encrypted
// payloads are never merged. Encrypted blocks are preserved verbatim:
// OpenRouter requires the whole sequence, signatures included, to be replayed
// unmodified on later tool-loop requests.
type reasoningDetailsAccumulator struct {
	items []map[string]any
	byKey map[string]int
}

// add merges one streamed reasoning_details array (one delta chunk's worth)
// and reports whether it actually carried a detail object. The return value
// lets the caller count the key as handled only when something was consumed:
// a null or empty array must not hide an unknown sibling key.
func (a *reasoningDetailsAccumulator) add(raw any) bool {
	entries, ok := raw.([]any)
	if !ok {
		return false
	}
	added := false
	for _, e := range entries {
		entry, ok := e.(map[string]any)
		if !ok || len(entry) == 0 {
			continue
		}
		a.addOne(entry)
		added = true
	}
	return added
}

func (a *reasoningDetailsAccumulator) addOne(entry map[string]any) {
	key := reasoningDetailKey(entry)
	if key != "" {
		if pos, ok := a.byKey[key]; ok {
			if !reasoningDetailConflict(a.items[pos], entry) {
				mergeReasoningDetail(a.items[pos], entry)
				return
			}
			// The slot's primary block is a different block. A sibling in
			// the same slot may still be the one this delta continues (its
			// id/type may have been omitted on this chunk); reuse it when
			// compatible, otherwise give the newcomer its own slot.
			for _, item := range a.items {
				if reasoningDetailKey(item) == key && !reasoningDetailConflict(item, entry) {
					mergeReasoningDetail(item, entry)
					return
				}
			}
			// Same stream slot, different block: parallel encrypted
			// signatures can share an index, and a summary/text can share
			// one with an encrypted block. Give the newcomer its own slot
			// instead of folding two payloads together.
			key += "\x00" + reasoningDetailDiscriminator(entry)
		}
		if pos, ok := a.byKey[key]; ok {
			mergeReasoningDetail(a.items[pos], entry)
			return
		}
		if a.byKey == nil {
			a.byKey = map[string]int{}
		}
		a.items = append(a.items, cloneReasoningDetail(entry))
		a.byKey[key] = len(a.items) - 1
		return
	}
	// A delta without an index/id continues the latest block when it has
	// the same type. Encrypted payloads are opaque, so two keyless ones are
	// kept apart: concatenating independent signatures would corrupt both.
	// An encrypted block is also never continued by a type-less entry.
	entryType, _ := entry["type"].(string)
	if entryType != "reasoning.encrypted" {
		if n := len(a.items); n > 0 {
			last := a.items[n-1]
			lastType, _ := last["type"].(string)
			if lastType != "reasoning.encrypted" &&
				(entryType == "" || lastType == "" || entryType == lastType) {
				mergeReasoningDetail(last, entry)
				return
			}
		}
	}
	a.items = append(a.items, cloneReasoningDetail(entry))
}

// any returns the accumulated blocks as []any (nil when none arrived), the
// shape that survives a round trip through map[string]any.
func (a *reasoningDetailsAccumulator) any() []any {
	if len(a.items) == 0 {
		return nil
	}
	out := make([]any, len(a.items))
	for i, item := range a.items {
		out[i] = item
	}
	return out
}

// reasoningDetailKey identifies the stream slot an entry continues. Index is
// the stable streaming position (OpenRouter details are indexed sequentially);
// id is the fallback when the index is absent. An empty key means "attach to
// the latest block of the same type". Entries that share a slot but are
// distinct blocks are separated by reasoningDetailConflict, not by the key.
func reasoningDetailKey(entry map[string]any) string {
	if idx, ok := entry["index"]; ok {
		switch v := idx.(type) {
		case float64:
			return fmt.Sprintf("index:%d", int(v))
		case string:
			if v != "" {
				return "index:" + v
			}
		}
	}
	if id, ok := entry["id"].(string); ok && id != "" {
		return "id:" + id
	}
	return ""
}

// reasoningDetailConflict reports whether src is a different block than dst
// even though both mapped to the same stream slot. Different types never
// merge (summary vs encrypted vs text); an encrypted payload never merges
// with a non-encrypted one, even when a type was omitted; and two non-empty
// ids that differ identify independent blocks (parallel signatures).
func reasoningDetailConflict(dst, src map[string]any) bool {
	dstType, _ := dst["type"].(string)
	srcType, _ := src["type"].(string)
	if dstType != "" && srcType != "" && dstType != srcType {
		return true
	}
	if (dstType == "reasoning.encrypted") != (srcType == "reasoning.encrypted") {
		return true
	}
	dstID, _ := dst["id"].(string)
	srcID, _ := src["id"].(string)
	return dstID != "" && srcID != "" && dstID != srcID
}

// reasoningDetailDiscriminator builds the suffix that gives a conflicting
// entry its own slot, keyed by the attributes that distinguish it.
func reasoningDetailDiscriminator(entry map[string]any) string {
	typ, _ := entry["type"].(string)
	id, _ := entry["id"].(string)
	return "type:" + typ + "\x00id:" + id
}

func cloneReasoningDetail(entry map[string]any) map[string]any {
	clone := make(map[string]any, len(entry))
	for k, v := range entry {
		clone[k] = v
	}
	return clone
}

// mergeReasoningDetail folds one streamed delta into a detail block: text,
// summary, and encrypted data are incremental and concatenate; everything
// else keeps its latest non-nil value.
func mergeReasoningDetail(dst, src map[string]any) {
	for k, v := range src {
		if v == nil {
			continue
		}
		switch k {
		case "text", "summary", "data":
			if s, ok := v.(string); ok {
				if prev, ok := dst[k].(string); ok {
					dst[k] = prev + s
					continue
				}
			}
		}
		dst[k] = v
	}
}

// reasoningDetailsText returns the displayable text carried by one streamed
// reasoning_details chunk: a reasoning.text entry's text, falling back to a
// reasoning.summary entry's summary. Encrypted data has no text to show.
func reasoningDetailsText(raw any) string {
	entries, ok := raw.([]any)
	if !ok {
		return ""
	}
	var b strings.Builder
	for _, e := range entries {
		entry, ok := e.(map[string]any)
		if !ok {
			continue
		}
		if t, ok := entry["text"].(string); ok && t != "" {
			b.WriteString(t)
			continue
		}
		if s, ok := entry["summary"].(string); ok && s != "" {
			b.WriteString(s)
		}
	}
	return b.String()
}

// readSSEStream reads an OpenAI-style SSE response, calling onReasoning and
// onContent for streamed deltas and assembling tool_call fragments across
// chunks. reasoning_details blocks are accumulated too (and displayed when the
// provider does not also send the legacy reasoning string) so a tool-call turn
// can replay them upstream. A clean EOF or [DONE] ends the stream normally;
// anything else (a dropped connection, a timeout) is returned as an error so
// callers can see what went wrong instead of silently succeeding with a
// partial reply. Chunks that carry neither tokens nor tool calls are tolerated
// (providers emit a final empty-choices usage chunk before [DONE]).
func readSSEStream(r io.Reader, onReasoning, onContent, onSystem func(string)) (sseResult, error) {
	assistant := map[string]any{"role": "assistant"}
	var content []string
	// []any (of map[string]any entries) so the value survives a round trip
	// through map[string]any and can be asserted back as []any by callers.
	var toolCalls []any
	var reasoningDetails reasoningDetailsAccumulator
	streamed := false
	// sawLegacyReasoning suppresses the reasoning_details text fallback once
	// the provider has used the legacy reasoning field: a trailing detail
	// chunk carrying the same text (or a summary) must not be shown twice.
	sawLegacyReasoning := false
	finishReason := ""
	var streamUsage Usage

	addToolCall := func(tc any) {
		tcm, ok := tc.(map[string]any)
		if !ok {
			return
		}
		const maxToolCallIndex = 1024
		idx := 0
		if i, ok := tcm["index"].(float64); ok {
			if !(i >= 0 && i < maxToolCallIndex) {
				if onSystem != nil {
					onSystem(fmt.Sprintf("skipped tool_call with out-of-range index: %v", i))
				}
				return
			}
			idx = int(i)
		}
		for len(toolCalls) <= idx {
			toolCalls = append(toolCalls, map[string]any{})
		}
		call, _ := toolCalls[idx].(map[string]any)
		if id, ok := tcm["id"].(string); ok && id != "" {
			call["id"] = id
		}
		// Preserve the tool-call type when the upstream sends one, and
		// default it to "function" otherwise. Strict OpenAI-compatible
		// backends (e.g. Zhipu GLM, error 1214 "Tool type cannot be
		// empty") reject an assistant message whose echoed tool_calls
		// entries lack a type; permissive ones (OpenAI, DeepSeek) accept
		// its omission, which is why this only surfaced on GLM.
		if t, ok := tcm["type"].(string); ok && t != "" {
			call["type"] = t
		} else if _, ok := call["type"]; !ok {
			call["type"] = "function"
		}
		if fn, ok := tcm["function"].(map[string]any); ok {
			fnObj, _ := call["function"].(map[string]any)
			if fnObj == nil {
				fnObj = map[string]any{}
			}
			if name, ok := fn["name"].(string); ok && name != "" {
				fnObj["name"] = name
			}
			if args, ok := fn["arguments"].(string); ok && args != "" {
				prev, _ := fnObj["arguments"].(string)
				fnObj["arguments"] = prev + args
			}
			call["function"] = fnObj
		}
		toolCalls[idx] = call
	}

	processLine := func(line string) (done bool) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" || !strings.HasPrefix(line, "data:") {
			return false
		}
		data := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		if data == "[DONE]" {
			return true
		}

		var chunk map[string]any
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			if onSystem != nil {
				onSystem(fmt.Sprintf("skipped malformed stream chunk: %s",
					TruncateUTF8(data, 256, " ...")))
			}
			return false
		}

		// The final chunk (empty choices) usually carries the usage
		// object; keep the last one seen.
		if u, ok := chunk["usage"].(map[string]any); ok {
			streamUsage = parseUsage(u)
		}

		choices, ok := chunk["choices"].([]any)
		if !ok || len(choices) == 0 {
			// Empty-choices chunk (e.g. the final usage chunk): nothing else to do.
			return false
		}
		first, ok := choices[0].(map[string]any)
		if !ok {
			return false
		}

		if fr, ok := first["finish_reason"].(string); ok && fr != "" {
			// Some upstreams repeat finish_reason on several trailing
			// chunks (last delta + final empty chunk); announce it once.
			if finishReason == "" && onSystem != nil {
				onSystem("finish_reason: " + fr)
			}
			finishReason = fr
		}

		// Standard streaming shape is delta.tool_calls / delta.content; some
		// providers emit a full message object instead (message.tool_calls),
		// so accept both.
		delta, hasDelta := first["delta"].(map[string]any)
		msgObj, hasMsg := first["message"].(map[string]any)
		handled := false
		reasoningShown := false

		if hasDelta {
			reasoning := ""
			if r, ok := delta["reasoning"].(string); ok && r != "" {
				reasoning = r
			} else if r, ok := delta["reasoning_content"].(string); ok && r != "" {
				reasoning = r
			}
			if reasoning != "" {
				sawLegacyReasoning = true
			}
			// reasoning_details is OpenRouter's structured form (text,
			// summary, encrypted signature). Accumulate it for replay and,
			// for providers that never send the legacy string, display its
			// text. Count the key as handled only when an entry was actually
			// consumed, so a null/empty array cannot hide an unknown
			// sibling key.
			if r, ok := delta["reasoning_details"]; ok {
				if reasoningDetails.add(r) {
					handled = true
				}
				if reasoning == "" && !sawLegacyReasoning {
					reasoning = reasoningDetailsText(r)
				}
			}
			if reasoning != "" {
				handled = true
				streamed = true
				reasoningShown = true
				if onReasoning != nil {
					onReasoning(reasoning)
				}
			}
			if c, ok := delta["content"].(string); ok && c != "" {
				handled = true
				streamed = true
				if onContent != nil {
					onContent(c)
				}
				content = append(content, c)
			}
			if calls, ok := delta["tool_calls"].([]any); ok && len(calls) > 0 {
				handled = true
				streamed = true
				for _, tc := range calls {
					addToolCall(tc)
				}
			}
			if !handled {
				var unknown []string
				for k := range delta {
					switch k {
					case "role", "content", "reasoning", "reasoning_content", "reasoning_details", "tool_calls":
					default:
						unknown = append(unknown, k)
					}
				}
				if len(unknown) > 0 {
					if onSystem != nil {
						onSystem("unhandled delta keys: " + strings.Join(unknown, ","))
					}
				}
			}
		}
		if hasMsg {
			// Some providers stream the full message object; accept its
			// content too so answers are never silently dropped.
			if r, ok := msgObj["reasoning_details"]; ok {
				if reasoningDetails.add(r) {
					handled = true
				}
				if !reasoningShown && !sawLegacyReasoning {
					if t := reasoningDetailsText(r); t != "" {
						reasoningShown = true
						streamed = true
						if onReasoning != nil {
							onReasoning(t)
						}
					}
				}
			}
			if c, ok := msgObj["content"].(string); ok && c != "" {
				handled = true
				streamed = true
				if onContent != nil {
					onContent(c)
				}
				content = append(content, c)
			}
			if calls, ok := msgObj["tool_calls"].([]any); ok && len(calls) > 0 {
				handled = true
				streamed = true
				for _, tc := range calls {
					addToolCall(tc)
				}
			}
		}
		return false
	}

	reader := bufio.NewReader(r)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				if line != "" {
					processLine(line)
				}
				break
			}
			return sseResult{streamed: streamed}, fmt.Errorf("stream read error: %v", err)
		}
		if processLine(line) {
			break
		}
	}

	if len(content) > 0 {
		assistant["content"] = strings.Join(content, "")
	}
	if len(toolCalls) > 0 {
		assistant["tool_calls"] = toolCalls
		// Replay reasoning only on tool-call turns: that is where the model
		// pauses and resumes (and where signed/encrypted blocks are
		// required). Plain answers need not pay the extra input tokens.
		if details := reasoningDetails.any(); details != nil {
			assistant["reasoning_details"] = details
		}
	}
	return sseResult{assistant: assistant, streamed: streamed, finishReason: finishReason, usage: streamUsage}, nil
}

// APIError is a non-200 HTTP error returned by the LLM endpoint.
type APIError struct {
	StatusCode int
	Status     string
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("upstream %s: %s", e.Status,
		TruncateUTF8(e.Body, 1024, " ...[truncated]"))
}

// llmCallStream posts a streaming chat request (stream: true) and feeds
// reasoning and content tokens to the callbacks as they arrive. It returns the
// assembled assistant message plus stream-end metadata. Connect errors and
// 429/5xx statuses are retried with capped exponential backoff; non-429 4xx
// responses fail fast with *APIError; a mid-stream failure that already
// delivered tokens is surfaced with res.streamed preserved.
func llmCallStream(
	ctx context.Context,
	url, apiKey string,
	headers map[string]string,
	reqBody map[string]any,
	onReasoning, onContent, onSystem func(string),
) (sseResult, error) {

	reqBody["stream"] = true
	// Ask strict OpenAI-compatible backends to include the usage object in
	// the stream's final chunk (OpenRouter includes it regardless).
	reqBody["stream_options"] = map[string]any{"include_usage": true}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return sseResult{}, err
	}

	for attempt := 0; ; attempt++ {
		var resp *http.Response

		reqCtx, cancel := context.WithTimeout(ctx, llmStreamTimeout)

		req, err := http.NewRequestWithContext(
			reqCtx,
			http.MethodPost,
			url,
			bytes.NewReader(payload),
		)
		if err != nil {
			cancel()
			return sseResult{}, err
		}
		applyLLMHeaders(req, apiKey, headers)

		resp, err = httpClient.Do(req)
		if err == nil {
			if resp.StatusCode != http.StatusOK {
				nonRetryable := resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500
				var respBody []byte
				if nonRetryable {
					respBody, err = io.ReadAll(io.LimitReader(resp.Body, maxLLMResponseBytes+1))
					resp.Body.Close()
					cancel()
					if err == nil {
						bodyStr := string(respBody)
						if int64(len(respBody)) > maxLLMResponseBytes {
							bodyStr = TruncateUTF8(bodyStr, int(maxLLMResponseBytes), " ...[truncated]")
						}
						apiErr := &APIError{
							StatusCode: resp.StatusCode,
							Status:     resp.Status,
							Body:       strings.TrimSpace(bodyStr),
						}
						if onSystem != nil {
							onSystem(apiErr.Error())
						}
						return sseResult{}, apiErr
					}
					if onSystem != nil {
						onSystem(fmt.Sprintf("upstream %s: %v", resp.Status, err))
					}
				} else {
					respBody, err = readCapped(resp.Body, maxLLMResponseBytes)
					resp.Body.Close()
					cancel()
					if err == nil {
						apiErr := &APIError{
							StatusCode: resp.StatusCode,
							Status:     resp.Status,
							Body:       strings.TrimSpace(string(respBody)),
						}
						if onSystem != nil {
							onSystem(apiErr.Error())
						}
						err = apiErr
					} else if onSystem != nil {
						onSystem(fmt.Sprintf("upstream %s: %v", resp.Status, err))
					}
				}
			} else {
				res, readErr := readSSEStream(resp.Body, onReasoning, onContent, onSystem)
				resp.Body.Close()
				cancel()

				if readErr == nil {
					// Finished cleanly, or broke off after tokens already
					// streamed (nothing to retry: the caller saw partial text).
					return res, nil
				}
				if res.streamed {
					return res, readErr
				}
				// Stream died before delivering anything; treat as transient.
				err = readErr
			}
		} else {
			cancel()
		}

		if attempt >= maxRetries || ctx.Err() != nil {
			return sseResult{}, err
		}

		delay := time.Second << attempt
		if resp != nil {
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				if secs, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && secs >= 0 {
					delay = time.Duration(secs) * time.Second
				}
			}
		}
		if delay > maxBackoff {
			delay = maxBackoff
		}
		if onSystem != nil && ctx.Err() == nil {
			onSystem(fmt.Sprintf("attempt %d/%d failed: %v; retrying in %.0fs",
				attempt+1, maxRetries, err, delay.Seconds()))
		}
		if err := sleepCtx(ctx, delay); err != nil {
			return sseResult{}, err
		}
	}
}

// handleToolCall runs one tool call for the model, returning the call ID
// (synthesized when missing), the result text, and an error when the call
// itself failed. Malformed entries are reported back to the model instead of
// being forwarded as an empty message.
func handleToolCall(ctx context.Context, registry map[string]Tool, i int, tci any) (callID string, out string, callErr error) {
	callID = toolCallID(tci, i)
	call, ok := tci.(map[string]any)
	if !ok {
		if raw, err := json.Marshal(tci); err == nil {
			return callID, fmt.Sprintf("invalid tool call: %s", TruncateUTF8(string(raw), 512, " ...")), nil
		}
		return callID, "invalid tool call: expected an object with id and function", nil
	}

	fn, ok := call["function"].(map[string]any)
	if !ok {
		return callID, "invalid tool call: function missing or not an object", nil
	}

	name, _ := fn["name"].(string)
	argStr, _ := fn["arguments"].(string)

	args := map[string]any{}
	if err := json.Unmarshal([]byte(argStr), &args); err != nil {
		// Report bad arguments back to the model.
		return callID, fmt.Sprintf("invalid tool arguments: %v", err), nil
	}

	tool, ok := registry[name]
	if !ok {
		return callID, "unknown tool", nil
	}

	result, err := tool.Handler(ctx, args)
	if err != nil {
		return callID, err.Error(), err
	}
	return callID, result, nil
}

// Parallel tool-call execution.

// toolCallResult carries the outcome of one call in a tool-call batch:
// the pieces needed to report it (onToolEnd) and append its tool message in
// call order, plus any display output (diff previews) the handler
// emitted, buffered for ordered replay.
type toolCallResult struct {
	callID   string
	name     string // function name the model called ("" when malformed)
	argStr   string // raw arguments JSON the model sent
	out      string // result text, or the error text when callErr != nil
	callErr  error  // non-nil when the handler itself failed
	displays []string
	images   []string // image URLs attached by the handler, sent back as content parts
}

// toolCallID returns the id carried by a tool_calls entry, synthesizing
// call_<i> when missing (malformed entries included) — the same ID
// handleToolCall reports, so the start and end callbacks for one call can
// be correlated.
func toolCallID(tci any, i int) string {
	if call, ok := tci.(map[string]any); ok {
		if id, _ := call["id"].(string); id != "" {
			return id
		}
	}
	return fmt.Sprintf("call_%d", i)
}

// toolCallMeta extracts the function name and raw arguments string from
// a tool_calls entry ("" when malformed).
func toolCallMeta(tci any) (name, argStr string) {
	call, ok := tci.(map[string]any)
	if !ok {
		return "", ""
	}
	fn, ok := call["function"].(map[string]any)
	if !ok {
		return "", ""
	}
	name, _ = fn["name"].(string)
	argStr, _ = fn["arguments"].(string)
	return name, argStr
}

// lookupTool returns the registered tool a tool_calls entry names; the
// zero Tool (not Mutating) when the entry is malformed or the tool is
// unknown — either way handleToolCall reports it, no side effects.
func lookupTool(registry map[string]Tool, tci any) Tool {
	name, _ := toolCallMeta(tci)
	return registry[name]
}

// runOneToolCall executes a single call from a batch. The handler runs
// with per-call display and attachment collectors in its context instead
// of the caller's emitter: parallel handlers must not share the emitter
// (the CLI's callback mutates console state), and buffered previews can be
// replayed in call order once the batch is done. Collected image URLs
// ride with the result into the tool message, never into the console
// output.
func runOneToolCall(ctx context.Context, registry map[string]Tool, i int, tci any) toolCallResult {
	var mu sync.Mutex
	var displays []string
	var images []string
	callCtx := WithAttachments(WithDisplay(ctx, func(s string) {
		mu.Lock()
		defer mu.Unlock()
		displays = append(displays, s)
	}), func(url string) {
		mu.Lock()
		defer mu.Unlock()
		images = append(images, url)
	})
	callID, out, callErr := handleToolCall(callCtx, registry, i, tci)
	name, argStr := toolCallMeta(tci)
	return toolCallResult{
		callID:   callID,
		name:     name,
		argStr:   argStr,
		out:      out,
		callErr:  callErr,
		displays: displays,
		images:   images,
	}
}

// toolMessage builds the tool message for one result: plain string
// content normally, or OpenAI-style content parts (text summary plus
// image_url parts) when the call attached images. The URLs pass through
// verbatim — a base64 data: URL from the built-in transport or an https:
// link from a custom one (providers fetch remote links themselves).
// Keeping the shape decision here confines the wire format to one place,
// so a provider that rejects parts in tool messages can be handled
// locally.
func toolMessage(callID, text string, imageURLs []string) map[string]any {
	text = TruncateUTF8(text, maxToolResultBytes, "\n[...truncated...]")
	if len(imageURLs) == 0 {
		return map[string]any{
			"role":         "tool",
			"tool_call_id": callID,
			"content":      text,
		}
	}
	parts := make([]any, 0, len(imageURLs)+1)
	parts = append(parts, map[string]any{"type": "text", "text": text})
	for _, url := range imageURLs {
		parts = append(parts, map[string]any{
			"type":      "image_url",
			"image_url": map[string]any{"url": url},
		})
	}
	return map[string]any{
		"role":         "tool",
		"tool_call_id": callID,
		"content":      parts,
	}
}

// processToolCalls executes the tool calls the model issued in one
// assistant message and reports them. onToolStart fires as each call is
// dispatched — in issue order, from one goroutine, so callbacks need no
// locking — while onToolEnd fires with the result once the batch has
// finished, also in call order. Non-mutating calls run concurrently,
// bounded by maxConcurrentToolCalls; mutating calls (write/edit/delete)
// wait for earlier non-mutating calls and execute inline, one at a time in
// issue order (so later reads are also deferred until the mutating call
// completes), preventing read-modify-write races — two concurrent edits
// could otherwise lose an update. Tool messages are appended, and
// buffered previews replayed through the caller's display emitter, in
// call order regardless of completion order, keeping the history
// deterministic (tool_call_ids stay paired in sequence) and the console
// coherent. A handler error is reported as that call's tool message, not
// a batch failure. A handler that attached images gets them encoded as
// image_url content parts in its tool message (see toolMessage) while the
// reported text stays a one-line summary.
func processToolCalls(
	ctx context.Context,
	registry map[string]Tool,
	toolCalls []any,
	onToolStart func(callID, name, args string),
	onToolEnd func(callID, name, args string, ok bool, detail string),
	addMessage func(msg map[string]any),
) {
	results := make([]toolCallResult, len(toolCalls))
	sem := make(chan struct{}, maxConcurrentToolCalls)
	var wg sync.WaitGroup
	for i, tci := range toolCalls {
		if onToolStart != nil {
			name, argStr := toolCallMeta(tci)
			onToolStart(toolCallID(tci, i), name, argStr)
		}
		if lookupTool(registry, tci).Mutating {
			// Wait for any earlier in-flight non-mutating calls before
			// running a mutating call inline, so [read(f), write(f)] in
			// one batch cannot race.
			wg.Wait()
			results[i] = runOneToolCall(ctx, registry, i, tci)
			continue
		}
		wg.Add(1)
		go func(i int, tci any) {
			defer wg.Done()
			sem <- struct{}{} // bound concurrent handlers
			defer func() { <-sem }()
			results[i] = runOneToolCall(ctx, registry, i, tci)
		}(i, tci)
	}
	wg.Wait()

	display := displayFrom(ctx)
	attach := attachFrom(ctx)
	for _, r := range results {
		for _, d := range r.displays {
			if display != nil {
				display(d)
			}
		}
		if attach != nil {
			for _, img := range r.images {
				attach(img)
			}
		}
		if onToolEnd != nil {
			onToolEnd(r.callID, r.name, r.argStr, r.callErr == nil, r.out)
		}
		addMessage(toolMessage(r.callID, r.out, r.images))
	}
}

// Default context-compaction budgets.
const (
	// DefaultContextWindow is assumed when Agent.ContextWindow is unset (0);
	// API overflow errors still trigger reactive compaction for smaller models.
	DefaultContextWindow = 1_000_000
	// DefaultCompactionReserve is the headroom kept below the context window.
	DefaultCompactionReserve = 16_384
	// DefaultCompactionKeepRecent is the recent-token suffix preserved verbatim.
	DefaultCompactionKeepRecent = 20_000
)

// CompactionConfig configures automatic and manual context compaction.
// Zero values enable compaction with default budgets.
type CompactionConfig struct {
	Enabled          *bool  `json:"enabled,omitempty"`            // nil = true (enabled by default)
	ReserveTokens    int    `json:"reserve_tokens,omitempty"`     // 0 = DefaultCompactionReserve
	KeepRecentTokens int    `json:"keep_recent_tokens,omitempty"` // 0 = DefaultCompactionKeepRecent
	SummaryMaxTokens int    `json:"summary_max_tokens,omitempty"` // 0 = omit max_tokens (does not inherit Agent.MaxTokens)
	Model            string `json:"model,omitempty"`              // "" = use Agent.Model
}

// CompactionState holds cumulative state carried across compactions in a Session.
type CompactionState struct {
	Summary        string
	ReadFiles      []string
	ModifiedFiles  []string
	Count          int
	PostCompactLen int // len(Messages) immediately after the most recent compaction
}

// Session is one ongoing conversation: the running user/assistant/tool
// history, so context persists across turns, plus cumulative token/cost
// accounting as reported by the provider and compaction tracking state.
type Session struct {
	Messages          []map[string]any
	Usage             Usage
	LastContextTokens int64           // PromptTokens + CompletionTokens from the last LLM response
	LastUsageMsgCount int             // len(Messages) when LastContextTokens was recorded
	Compaction        CompactionState // cumulative state across repeated compactions
}

// SessionCheckpoint is an opaque snapshot of Session conversation state
// captured by Checkpoint and restored by Rollback.
type SessionCheckpoint struct {
	messages          []map[string]any
	lastContextTokens int64
	lastUsageMsgCount int
	compaction        CompactionState
}

func cloneStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func cloneCompactionState(c CompactionState) CompactionState {
	c.ReadFiles = cloneStrings(c.ReadFiles)
	c.ModifiedFiles = cloneStrings(c.ModifiedFiles)
	return c
}

// Checkpoint captures the session's conversation state so a failed or
// cancelled turn can be rolled back cleanly even if compaction shrank
// Messages mid-turn. It allocates a fresh backing slice for Messages and
// clones Compaction file lists; individual message maps are treated as
// immutable once appended to Session.Messages.
func (s *Session) Checkpoint() SessionCheckpoint {
	if s == nil {
		return SessionCheckpoint{}
	}
	msgs := make([]map[string]any, len(s.Messages))
	copy(msgs, s.Messages)
	return SessionCheckpoint{
		messages:          msgs,
		lastContextTokens: s.LastContextTokens,
		lastUsageMsgCount: s.LastUsageMsgCount,
		compaction:        cloneCompactionState(s.Compaction),
	}
}

// Rollback restores the session's conversation state to cp. Cumulative Usage
// is intentionally preserved because spent tokens were already billed. A
// checkpoint can be rolled back safely more than once.
func (s *Session) Rollback(cp SessionCheckpoint) {
	if s == nil {
		return
	}
	if cp.messages == nil {
		s.Messages = nil
	} else {
		msgs := make([]map[string]any, len(cp.messages))
		copy(msgs, cp.messages)
		s.Messages = msgs
	}
	s.LastContextTokens = cp.lastContextTokens
	s.LastUsageMsgCount = cp.lastUsageMsgCount
	s.Compaction = cloneCompactionState(cp.compaction)
}

// NewSession returns an empty Session.
func NewSession() *Session {
	return &Session{}
}

// Agent is the static configuration of one assistant loop: where to call,
// with which model, tools and system prompt, and how long the leash is.
// Sessions hold the dynamic part (history); Run drives an exchange.
type Agent struct {
	Name              string // label for logging, e.g. "root"
	Endpoint          string // chat-completions URL
	APIKey            string
	Model             string
	Tools             []Tool
	Extra             map[string]any    // nil/empty = omit; other request keys, see ValidateExtra
	Headers           map[string]string // nil = OpenRouter attribution defaults on openrouter.ai hosts; non-nil = custom HTTP headers, see ValidateHeaders
	Temperature       *float64          // nil = omit from the request
	MaxTokens         int               // 0 = omit from the request
	MaxToolIterations int               // 0 = unbounded; >0 caps iterations per turn
	ContextWindow     int               // 0 = DefaultContextWindow (1_000_000)
	Compaction        CompactionConfig
	SystemPrompt      string
}

// reservedRequestKeys are the top-level request-body keys nemo itself
// writes. Extra may carry any other key; these are refused, because an
// override would be either silently ignored (later writes win: stream,
// stream_options) or would quietly undo a typed field (model, messages,
// tools, ...). ValidateExtra enforces it; buildRequestBody also skips
// them, so an embedder that skips validation gets omission, never a
// clobbered request.
var reservedRequestKeys = map[string]bool{
	"model":          true,
	"messages":       true,
	"tools":          true,
	"tool_choice":    true,
	"temperature":    true,
	"max_tokens":     true,
	"stream":         true,
	"stream_options": true,
}

// ErrReservedExtraKey is wrapped into the error ValidateExtra returns for
// an Extra key that nemo owns; the message names the offending keys.
var ErrReservedExtraKey = errors.New("extra: reserved request key")

// ValidateExtra reports whether ag.Extra holds only keys nemo does not
// itself set on the request. Callers that build an agent from external
// configuration call it once, up front, so a bad key fails the config
// instead of being silently dropped at request time.
func ValidateExtra(ag *Agent) error {
	if ag == nil {
		return nil
	}
	var bad []string
	for k := range ag.Extra {
		if reservedRequestKeys[k] {
			bad = append(bad, k)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	return fmt.Errorf("%w: %s", ErrReservedExtraKey, strings.Join(bad, ", "))
}

const (
	defaultReferer        = "https://github.com/nenadmarkus/nemo"
	defaultOpenRouterName = "nemo"
)

// reservedHeaders are HTTP headers nemo owns (auth and JSON framing).
// ValidateHeaders rejects them up front; applyLLMHeaders also skips them.
var reservedHeaders = map[string]bool{
	"Authorization": true,
	"Content-Type":  true,
}

// ErrReservedHeader is wrapped into the error ValidateHeaders returns for a
// header nemo owns; the message names the offending headers.
var ErrReservedHeader = errors.New("headers: reserved header")

func isReservedHeader(k string) bool {
	return reservedHeaders[http.CanonicalHeaderKey(strings.TrimSpace(k))]
}

// ValidateHeaders reports whether ag.Headers holds only headers nemo does not
// itself own. Callers building an agent from external config call it up front.
func ValidateHeaders(ag *Agent) error {
	if ag == nil {
		return nil
	}
	var bad []string
	for k := range ag.Headers {
		if isReservedHeader(k) {
			bad = append(bad, k)
		}
	}
	if len(bad) == 0 {
		return nil
	}
	sort.Strings(bad)
	return fmt.Errorf("%w: %s", ErrReservedHeader, strings.Join(bad, ", "))
}

func isOpenRouterHost(host string) bool {
	host = strings.ToLower(host)
	return host == "openrouter.ai" || strings.HasSuffix(host, ".openrouter.ai")
}

// applyLLMHeaders attaches auth, framing, the RFC 9110 Referer header, and
// either the caller's custom headers or — when headers is nil and the target
// is OpenRouter — OpenRouter's public app-attribution headers.
func applyLLMHeaders(req *http.Request, apiKey string, headers map[string]string) {
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Referer", defaultReferer)
	if headers == nil {
		if req.URL != nil && isOpenRouterHost(req.URL.Hostname()) {
			req.Header.Set("HTTP-Referer", defaultReferer)
			req.Header.Set("X-OpenRouter-Title", defaultOpenRouterName)
		}
		return
	}
	for k, v := range headers {
		if strings.TrimSpace(k) == "" || isReservedHeader(k) {
			continue
		}
		req.Header.Set(k, v)
	}
}

// ErrMaxIterations is wrapped into the error Run returns when the agent
// hits its MaxToolIterations cap before the model produces a plain
// reply; callers (such as the subagent tool) can match it with errors.Is.
var ErrMaxIterations = errors.New("max iterations reached")

// normalizeToolCallTypes returns messages with every assistant tool_calls
// entry carrying an explicit type, defaulting to "function". Entries can
// lack one when they were assembled by older versions or by other
// frontends; strict backends (Zhipu GLM, error 1214 "Tool type cannot be
// empty") reject the whole request over it. Copy-on-write: untouched
// messages stay shared and the caller's session is never mutated.
func normalizeToolCallTypes(messages []map[string]any) []map[string]any {
	out := messages
	cloned := false
	for i, m := range messages {
		calls, ok := m["tool_calls"].([]any)
		if !ok || len(calls) == 0 {
			continue
		}
		var newCalls []any
		changed := false
		for _, tc := range calls {
			call, ok := tc.(map[string]any)
			if !ok {
				newCalls = append(newCalls, tc)
				continue
			}
			if t, _ := call["type"].(string); t != "" {
				newCalls = append(newCalls, tc)
				continue
			}
			clone := make(map[string]any, len(call)+1)
			for k, v := range call {
				clone[k] = v
			}
			clone["type"] = "function"
			newCalls = append(newCalls, clone)
			changed = true
		}
		if !changed {
			continue // nothing needed patching; message stays shared
		}
		if !cloned {
			out = make([]map[string]any, len(messages))
			copy(out, messages)
			cloned = true
		}
		msgClone := make(map[string]any, len(m))
		for k, v := range m {
			msgClone[k] = v
		}
		msgClone["tool_calls"] = newCalls
		out[i] = msgClone
	}
	return out
}

// buildRequestBody assembles the chat-completions request payload from the
// agent's static configuration: model, history, and tool specs are always
// present, while optional knobs (Extra request keys, temperature,
// max_tokens) ride along only when set. Extra is merged last and cannot
// replace the keys nemo writes itself (see reservedRequestKeys).
func buildRequestBody(ag *Agent, messages []map[string]any, specs []map[string]any) map[string]any {
	reqBody := map[string]any{
		"model":       ag.Model,
		"messages":    normalizeToolCallTypes(messages),
		"tools":       specs,
		"tool_choice": "auto",
	}
	if ag.Temperature != nil {
		reqBody["temperature"] = *ag.Temperature
	}
	if ag.MaxTokens > 0 {
		reqBody["max_tokens"] = ag.MaxTokens
	}
	// Values pass through verbatim; the map itself is never mutated, so
	// Extra stays reusable across iterations and agents.
	for k, v := range ag.Extra {
		if !reservedRequestKeys[k] {
			reqBody[k] = v
		}
	}
	return reqBody
}

// Run appends the user's message to the session, streams the assistant reply
// through the callbacks while running the tool-use loop, and leaves the full
// exchange in the history. It returns nil once the assistant answers with
// plain content. A message starting with "/compact" (followed by EOF or
// whitespace) short-circuits the loop to compact the session instead. A reply
// with neither content nor tool calls (a quirk of some reasoning models after
// a long CoT) is retried once with a nudge before the turn fails. On an empty
// session the agent's system prompt is seeded, so the first agent to run on a
// session defines its standing instructions.
func (ag *Agent) Run(
	ctx context.Context,
	s *Session,
	message string,
	onReasoning, onContent, onSystem func(string),
	onToolStart func(callID, name, args string),
	onToolEnd func(callID, name, args string, ok bool, detail string),
) error {
	if instructions, ok := parseCompactCommand(message); ok {
		if !ag.compactionEnabled() {
			if onSystem != nil {
				onSystem("compaction is disabled")
			}
			return nil
		}
		res, err := ag.compact(ctx, s, compactOptions{
			instructions:     instructions,
			keepRecentTokens: -1,
			allowFullCompact: true,
		}, onSystem)
		if err != nil {
			return err
		}
		if res.Skipped && onSystem != nil {
			onSystem("nothing to compact")
		}
		return nil
	}

	addMessage := func(msg map[string]any) {
		s.Messages = append(s.Messages, msg)
	}

	if len(s.Messages) == 0 && ag.SystemPrompt != "" {
		addMessage(map[string]any{"role": "system", "content": ag.SystemPrompt})
	}
	addMessage(map[string]any{
		"role":    "user",
		"content": message,
	})

	// Index the tools by name for dispatch; the specs sent upstream keep
	// the caller's order.
	registry := make(map[string]Tool, len(ag.Tools))
	for _, t := range ag.Tools {
		registry[t.Name] = t
	}
	specs := buildToolSpecs(ag.Tools)

	// maxIter <= 0 (the default) means unbounded: the loop runs until the
	// model replies without tool calls, the context is cancelled, or the
	// LLM call fails. A positive value still caps iterations per turn.
	maxIter := ag.MaxToolIterations
	// Empty replies (neither content nor tool calls) are retried once with
	// a nudge instead of failing the turn; the turn's earlier, valid tool
	// exchanges are kept.
	nudges := 0
	const maxNudges = 1
	compactedThisIter := false
	overflowRetried := false
	for iter := 0; maxIter <= 0 || iter < maxIter; iter++ {
		if err := ctx.Err(); err != nil {
			return err
		}

		// Proactive threshold compaction before building the request.
		if ag.compactionEnabled() && !compactedThisIter {
			if s.EstimateContextTokens() > ag.compactionThreshold() {
				compactedThisIter = true
				if _, cerr := ag.compact(ctx, s, compactOptions{
					keepRecentTokens: -1,
					allowFullCompact: false,
				}, onSystem); cerr != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					if onSystem != nil {
						onSystem(fmt.Sprintf("auto-compaction failed: %v", cerr))
					}
				}
			}
		}

		reqBody := buildRequestBody(ag, s.Messages, specs)

		// Stream the assistant reply through the caller's callbacks.
		res, err := llmCallStream(ctx, ag.Endpoint, ag.APIKey, ag.Headers, reqBody, onReasoning, onContent, onSystem)

		// Step A: record billed usage for any response that arrived cleanly
		// (including silent overflow).
		if err == nil {
			s.Usage.add(res.usage)
		}

		// Step B: reactive overflow detection before addMessage, nudge, or
		// tool execution. Restricted to !res.streamed so partial output is
		// never duplicated.
		var toolCalls []any
		if err == nil {
			toolCalls, _ = res.assistant["tool_calls"].([]any)
		}
		msgEmpty := err == nil && res.assistant["content"] == nil && len(toolCalls) == 0
		if !res.streamed && isContextOverflow(err, res.finishReason, res.usage, msgEmpty, ag.effectiveContextWindow()) {
			if ag.compactionEnabled() && !overflowRetried {
				overflowRetried = true
				compactedThisIter = true
				if onSystem != nil {
					onSystem("context overflow detected; compacting and retrying")
				}
				if plan := ag.planOverflowCompaction(s); plan != nil {
					if _, cerr := ag.executeCompaction(ctx, s, plan, "", onSystem); cerr == nil {
						continue
					} else if ctx.Err() != nil {
						return ctx.Err()
					} else if onSystem != nil {
						onSystem(fmt.Sprintf("overflow compaction failed: %v", cerr))
					}
				}
			}
			if err != nil {
				return err
			}
			return fmt.Errorf("context overflow (finish_reason: %q, prompt_tokens: %d)",
				res.finishReason, res.usage.PromptTokens)
		}

		// Step C: non-overflow error.
		if err != nil {
			return err
		}

		// Step D: normal path.
		compactedThisIter = false
		overflowRetried = false
		msg := res.assistant
		addMessage(msg)
		if res.usage.PromptTokens > 0 {
			s.LastContextTokens = res.usage.PromptTokens + res.usage.CompletionTokens
			s.LastUsageMsgCount = len(s.Messages)
		}

		// No (or malformed) tool_calls: the streamed content is the answer.
		if len(toolCalls) == 0 {
			if msg["content"] == nil {
				// Drop the empty assistant message so history never keeps
				// an empty assistant stub (whether nudging or failing), and
				// keep LastUsageMsgCount aligned with len(s.Messages).
				s.Messages = s.Messages[:len(s.Messages)-1]
				if s.LastUsageMsgCount > len(s.Messages) {
					s.LastUsageMsgCount = len(s.Messages)
				}
				if nudges < maxNudges {
					nudges++
					if onSystem != nil {
						onSystem(fmt.Sprintf("empty reply (finish_reason: %q); nudging the model to answer",
							res.finishReason))
					}
					addMessage(map[string]any{
						"role":    "user",
						"content": "Your previous reply contained no visible output. Provide your final answer now.",
					})
					continue
				}
				if onSystem != nil {
					onSystem(fmt.Sprintf("stream ended with no content and no tool calls (finish_reason: %q)",
						res.finishReason))
				}
				return fmt.Errorf("empty assistant reply (no content, no tool calls; finish_reason: %q)",
					res.finishReason)
			}
			return nil
		}

		// Execute the model's tool calls: independent calls issued in one
		// message run concurrently (mutating ones serialize among
		// themselves); reporting and history stay in call order.
		processToolCalls(ctx, registry, toolCalls, onToolStart, onToolEnd, addMessage)
	}

	return fmt.Errorf("%w (%d)", ErrMaxIterations, maxIter)
}

// ---------------------------------------------------------------------------
// Subagent tool: delegation to a configured agent.
// ---------------------------------------------------------------------------
// ---------------------------------------------------------------------------

// The subagent tool is one synchronous Tool whose handler runs the task
// in the agent it was constructed with — used as given, never modified —
// and blocks until it finishes. Constructing and shaping the agent
// (model, tools, system prompt, iteration leash) is the caller's job:
// the nemo command builds it next to the root agent (see buildAgent);
// embedders build their own. The delegating (parent) agent gets the
// subagent's final answer back as the tool result, and nothing of the
// subagent's conversation leaks into the parent's session or vice versa:
// each delegation runs on a fresh Session. Failures are plain errors
// naming the phase in the message ("subagent init: ...", "subagent
// run: ...", "subagent timeout: ..."); run/timeout errors wrap the
// underlying one so errors.Is still matches through them.

// subagentContextKey marks the context a subagent runs under. The
// subagent tool checks it before running a child, so a subagent trying
// to delegate again fails fast (before spending a model call) even if
// the caller left the tool in its registry.
type subagentContextKey struct{}

// subagentTimeout bounds one delegation. Agent.Run has no deadline of
// its own (it runs until the model stops calling tools, the context is
// cancelled, or the LLM call fails); a subagent works unattended inside
// a blocked tool call, so the tool applies this cap — itself bounded by
// the parent run's own deadline/cancellation, whichever comes first.
const subagentTimeout = 10 * time.Minute

// NewSubagentTool returns the delegation tool: it runs the task in sub,
// the agent to run delegations in, and blocks until it finishes. sub is
// used exactly as constructed — the tool sets nothing and mutates
// nothing — so the caller owns the whole configuration: the model and
// endpoint, the tool registry (leave the delegation tool out of it and
// delegation cannot recurse), the system prompt, and the iteration
// leash. Each delegation runs on a fresh session of its own. On success
// the tool result is the subagent's final reply; failures come back as
// plain errors naming the phase, and cancelling the parent run cancels
// the child.
//
// The tool is Mutating because a subagent typically carries write/edit/
// delete/exec: delegations run inline with other mutating calls instead
// of racing them. The subagent runs on a context derived from the parent
// tool call's, so display output (diffs) and image attachments from the
// child's tools are buffered and replayed into the parent's console and
// tool result, like any other tool's.
func NewSubagentTool(sub *Agent) Tool {
	return Tool{
		Name: "subagent",
		Description: "delegate a task to an independent subagent that runs synchronously with its own model and tools " +
			"and returns its final answer; " +
			"use it for self-contained work such as research, exploration, or verification; " +
			"the call blocks until the subagent finishes",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"task": map[string]any{
					"type":        "string",
					"description": "the task assigned to the subagent",
				},
				"context": map[string]any{
					"type":        "string",
					"description": "additional information needed to complete the task (findings so far, constraints, file paths)",
				},
			},
			"required": []string{"task"},
		},
		Mutating: true,
		Handler: func(ctx context.Context, args map[string]any) (string, error) {
			task, ok := args["task"].(string)
			if !ok || strings.TrimSpace(task) == "" {
				return "", fmt.Errorf("task is required")
			}
			contextInfo, _ := args["context"].(string) // optional

			// No recursive delegation.
			if ctx.Value(subagentContextKey{}) != nil {
				return "", errors.New("subagent init: recursive delegation is not supported")
			}
			if sub == nil {
				return "", errors.New("subagent init: agent is nil")
			}
			if sub.Endpoint == "" {
				return "", errors.New("subagent init: no endpoint configured")
			}
			if sub.Model == "" {
				return "", errors.New("subagent init: no model configured")
			}

			// Run to completion on a fresh session: the delegation
			// shares nothing with the parent's conversation.
			// Cancellation propagates (ctx is the parent run's
			// context); the timeout rides on top of it. The child
			// context carries the marker even though a properly
			// wired registry lacks this tool — defense in depth. All
			// streaming callbacks are nil: nothing of the child's
			// exchange is echoed to the parent's console, and the
			// answer is read from the child session afterwards.
			runCtx, cancel := context.WithTimeout(
				context.WithValue(ctx, subagentContextKey{}, true),
				subagentTimeout,
			)
			defer cancel()

			var b strings.Builder
			b.WriteString("Task: ")
			b.WriteString(task)
			if strings.TrimSpace(contextInfo) != "" {
				b.WriteString("\n\nContext: ")
				b.WriteString(contextInfo)
			}

			session := NewSession()
			if err := sub.Run(runCtx, session, b.String(), nil, nil, nil, nil, nil); err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					return "", fmt.Errorf("subagent timeout: %w", err)
				}
				return "", fmt.Errorf("subagent run: %w", err)
			}

			// The final reply: the last assistant message without tool calls,
			// not intermediate text streamed beside tool calls.
			final := strings.TrimSpace(session.FinalAnswer())
			if final == "" {
				return "", errors.New("subagent run: empty final answer")
			}
			return final, nil
		},
	}
}

// FinalAnswer returns the text of the last assistant message that carries
// content without tool calls — the closing reply of a finished run.
// Intermediate assistant messages (text emitted alongside tool calls) and
// synthetic compaction acknowledgments are skipped, so only the final answer
// is surfaced.
func (s *Session) FinalAnswer() string {
	if s == nil {
		return ""
	}
	for i := len(s.Messages) - 1; i >= 0; i-- {
		m := s.Messages[i]
		if m["role"] != "assistant" {
			continue
		}
		if isCompactionAckAt(s.Messages, i) {
			continue
		}
		if calls, _ := m["tool_calls"].([]any); len(calls) > 0 {
			continue
		}
		if c, ok := m["content"].(string); ok {
			return c
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// Context compaction: overflow detection, token estimation, cut-point
// planning, transcript serialization, file-ops tracking, and summarization.
// ---------------------------------------------------------------------------

const (
	compactionSummaryPrefix = "The conversation history before this point was compacted into the following summary:\n\n<summary>\n"
	compactionSummarySuffix = "\n</summary>"
	compactionAckContent    = "Understood. I have the compacted context and will continue from here."

	compactionImageTokens        = 1200
	compactionMaxTextBytes       = 16 << 10
	compactionMaxToolArgsBytes   = 2 << 10
	compactionMaxToolResultBytes = 8 << 10
	compactionMaxPrevSummary     = 32 << 10
)

const compactionSystemPrompt = "You are a context summarization assistant. " +
	"Your task is to read the conversation transcript inside <conversation>...</conversation> and produce a structured, faithful handoff summary so another assistant can seamlessly continue the work.\n" +
	"Do NOT continue the conversation, do NOT answer questions asked inside the transcript, and do NOT call tools. Output only the markdown summary."

const compactionSummaryPrompt = "Summarize the conversation inside <conversation>...</conversation> using this exact markdown structure:\n\n" +
	"## Goal\n[What the user is trying to accomplish]\n\n" +
	"## Constraints & Preferences\n- [Requirements, restrictions, or preferences stated by the user]\n\n" +
	"## Progress\n### Done\n- [x] [Completed items]\n### In Progress\n- [ ] [Active work]\n### Blocked\n- [Blockers or open issues, if any]\n\n" +
	"## Key Decisions\n- **[Decision]**: [Brief rationale]\n\n" +
	"## Next Steps\n1. [Immediate next actions]\n\n" +
	"## Critical Context\n- [Exact file paths, symbol names, commands, errors, or facts needed to continue]\n\n" +
	"Be concise, factual, and preserve exact identifiers and paths."

const compactionUpdatePrompt = "Update the existing summary in <previous-summary>...</previous-summary> by incorporating the new conversation transcript in <conversation>...</conversation>.\n" +
	"Preserve still-relevant goals, constraints, decisions, and critical context; move newly completed work to Done; update In Progress, Blocked, and Next Steps; drop obsolete details.\n" +
	"Use the exact same markdown structure (## Goal, ## Constraints & Preferences, ## Progress, ## Key Decisions, ## Next Steps, ## Critical Context). Output only the updated markdown summary."

const compactionTurnPrefixPrompt = "The conversation was split mid-turn. Summarize the earlier portion of the current turn inside <conversation>...</conversation> using this exact markdown structure:\n\n" +
	"### Original Request\n[What the user asked in this turn]\n\n" +
	"### Progress So Far\n- [Tool calls, findings, and changes made before the split]\n\n" +
	"### Context Needed to Continue\n- [Exact paths, identifiers, or state needed for the remaining tool calls]\n\n" +
	"Be concise and factual. Output only this markdown section."

var (
	nonOverflowPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?is)throttl`),
		regexp.MustCompile(`(?is)rate.?limit`),
		regexp.MustCompile(`(?is)tokens per minute`),
		regexp.MustCompile(`(?is)requests per minute`),
		regexp.MustCompile(`(?is)too many tokens.{0,40}wait`),
		regexp.MustCompile(`(?is)quota exceeded`),
	}
	overflowPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?is)context_length_exceeded`),
		regexp.MustCompile(`(?is)maximum context length`),
		regexp.MustCompile(`(?is)prompt (?:is )?too long`),
		regexp.MustCompile(`(?is)input (?:is )?too long`),
		regexp.MustCompile(`(?is)exceeds the (?:maximum|available) (?:context|token)`),
		regexp.MustCompile(`(?is)input (?:length|token count).*exceeds`),
		regexp.MustCompile(`(?is)token count.*exceeds`),
		regexp.MustCompile(`(?is)exceeds.*context (?:window|length|size|limit)`),
		regexp.MustCompile(`(?is)decoded body exceeds \d+ bytes`),
		regexp.MustCompile(`(?is)request (?:body |payload )?(?:is )?too large`),
		regexp.MustCompile(`(?is)kv cache.*(?:full|exceeded|insufficient|out of)`),
	}
)

// CompactionResult reports the outcome of a Compact call. When Skipped is
// true, all other fields are zero-valued and no LLM call was made.
type CompactionResult struct {
	Skipped       bool
	Summary       string
	TokensBefore  int64
	TokensAfter   int64
	CompactedMsgs int
	KeptMsgs      int
}

type compactOptions struct {
	instructions     string
	keepRecentTokens int  // < 0 = ag.effectiveKeepRecentTokens(); >= 0 = explicit override
	allowFullCompact bool // true for manual compaction; false for auto/reactive
}

type compactionPlan struct {
	systemMsg      map[string]any
	historyMsgs    []map[string]any
	turnPrefixMsgs []map[string]any
	keptMsgs       []map[string]any
	isSplitTurn    bool
	tokensBefore   int64
}

func (ag *Agent) compactionEnabled() bool {
	return ag.Compaction.Enabled == nil || *ag.Compaction.Enabled
}

func (ag *Agent) effectiveContextWindow() int {
	if ag.ContextWindow > 0 {
		return ag.ContextWindow
	}
	return DefaultContextWindow
}

func (ag *Agent) effectiveReserveTokens() int {
	window := ag.effectiveContextWindow()
	reserve := ag.Compaction.ReserveTokens
	if reserve <= 0 {
		reserve = DefaultCompactionReserve
	}
	if maxReserve := window / 4; reserve > maxReserve {
		reserve = maxReserve
	}
	return reserve
}

func (ag *Agent) effectiveKeepRecentTokens() int {
	window := ag.effectiveContextWindow()
	reserve := ag.effectiveReserveTokens()
	keep := ag.Compaction.KeepRecentTokens
	if keep <= 0 {
		keep = DefaultCompactionKeepRecent
	}
	if maxKeep := (window - reserve) / 2; keep > maxKeep {
		keep = maxKeep
	}
	return keep
}

func (ag *Agent) compactionThreshold() int64 {
	t := ag.effectiveContextWindow() - ag.effectiveReserveTokens()
	if t < 1 {
		t = 1
	}
	return int64(t)
}

// isContextOverflow reports whether a single LLM call failed due to context
// window exhaustion. respUsage is the usage of that single response (never
// cumulative Session.Usage); on HTTP/stream errors respUsage is zero.
func isContextOverflow(err error, finishReason string, respUsage Usage, msgEmpty bool, contextWindow int) bool {
	if err == nil {
		return finishReason == "length" &&
			msgEmpty &&
			respUsage.CompletionTokens == 0 &&
			contextWindow > 0 &&
			respUsage.PromptTokens >= int64(contextWindow)
	}

	var apiErr *APIError
	text := err.Error()
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusTooManyRequests {
			return false
		}
		if apiErr.StatusCode == http.StatusRequestEntityTooLarge {
			return true
		}
		text = apiErr.Status + "\n" + apiErr.Body
	}

	for _, re := range nonOverflowPatterns {
		if re.MatchString(text) {
			return false
		}
	}
	for _, re := range overflowPatterns {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// parseCompactCommand detects a manual "/compact [instructions]" command.
// Only exact "/compact" or "/compact" followed by ASCII whitespace matches,
// so paths like "/compact/file.go" or words like "/compaction" pass through.
func parseCompactCommand(message string) (string, bool) {
	trimmed := strings.TrimSpace(message)
	if trimmed == "/compact" {
		return "", true
	}
	if strings.HasPrefix(trimmed, "/compact") && len(trimmed) > len("/compact") {
		switch trimmed[len("/compact")] {
		case ' ', '\t', '\n', '\r':
			return strings.TrimSpace(trimmed[len("/compact"):]), true
		}
	}
	return "", false
}

func isCompactionSummaryMessage(m map[string]any) bool {
	if m == nil || m["role"] != "user" {
		return false
	}
	c, ok := m["content"].(string)
	return ok && strings.HasPrefix(c, compactionSummaryPrefix) && strings.HasSuffix(c, compactionSummarySuffix)
}

func isCompactionAckAt(msgs []map[string]any, i int) bool {
	if i <= 0 || i >= len(msgs) {
		return false
	}
	m := msgs[i]
	if m == nil || m["role"] != "assistant" {
		return false
	}
	c, ok := m["content"].(string)
	return ok && c == compactionAckContent && isCompactionSummaryMessage(msgs[i-1])
}

// estimateMessageTokens returns a fast heuristic token count for one message
// (~1 token per 4 bytes of text, fixed estimate for image attachments).
func estimateMessageTokens(m map[string]any) int64 {
	if m == nil {
		return 0
	}
	var tokens int64 = 4
	switch c := m["content"].(type) {
	case string:
		tokens += int64((len(c) + 3) / 4)
	case []any:
		for _, p := range c {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			switch pm["type"] {
			case "text":
				if t, ok := pm["text"].(string); ok {
					tokens += int64((len(t) + 3) / 4)
				}
			case "image_url":
				tokens += compactionImageTokens
			}
		}
	}
	if calls, ok := m["tool_calls"].([]any); ok {
		for _, tc := range calls {
			name, args := toolCallMeta(tc)
			tokens += int64((len(name) + len(args) + 3) / 4)
		}
	}
	return tokens
}

// EstimateContextTokens estimates the session's current prompt context size.
// When provider usage was recorded for an earlier message count, it uses that
// baseline plus heuristic estimates only for trailing messages appended since;
// otherwise it sums heuristic estimates across all messages.
func (s *Session) EstimateContextTokens() int64 {
	if s == nil {
		return 0
	}
	if s.LastContextTokens > 0 && s.LastUsageMsgCount > 0 && s.LastUsageMsgCount <= len(s.Messages) {
		total := s.LastContextTokens
		for _, m := range s.Messages[s.LastUsageMsgCount:] {
			total += estimateMessageTokens(m)
		}
		return total
	}
	var total int64
	for _, m := range s.Messages {
		total += estimateMessageTokens(m)
	}
	return total
}

func isValidCutPoint(m map[string]any) bool {
	if m == nil {
		return false
	}
	role, _ := m["role"].(string)
	return role == "user" || role == "assistant"
}

// planCompaction determines how to split s.Messages into compacted history
// (plus an optional split-turn prefix) and verbatim kept recent messages.
// Returns nil when there is nothing meaningful to compact.
func planCompaction(s *Session, keepRecentTokens int, allowFullCompact bool) *compactionPlan {
	if s == nil || len(s.Messages) == 0 {
		return nil
	}
	msgs := s.Messages

	var systemMsg map[string]any
	startIdx := 0
	if msgs[0]["role"] == "system" {
		systemMsg = msgs[0]
		startIdx = 1
	}

	historyStart := startIdx
	if historyStart < len(msgs) && isCompactionSummaryMessage(msgs[historyStart]) {
		historyStart++
		if historyStart < len(msgs) && isCompactionAckAt(msgs, historyStart) {
			historyStart++
		}
	}
	if historyStart >= len(msgs) {
		return nil
	}
	if s.Compaction.Count > 0 && len(msgs) == s.Compaction.PostCompactLen {
		return nil
	}

	// Walk backward accumulating suffix tokens until crossing keepRecentTokens.
	var acc int64
	crossIdx := -1
	for i := len(msgs) - 1; i >= historyStart; i-- {
		acc += estimateMessageTokens(msgs[i])
		if acc >= int64(keepRecentTokens) {
			crossIdx = i
			break
		}
	}

	var cutIdx int
	if crossIdx >= 0 {
		// Choose the largest valid cut point <= crossIdx so tool-call batches
		// stay paired atomically and suffix size is at least keepRecentTokens.
		cutIdx = -1
		for i := crossIdx; i >= historyStart; i-- {
			if isValidCutPoint(msgs[i]) {
				cutIdx = i
				break
			}
		}
		if cutIdx <= historyStart {
			if !allowFullCompact {
				return nil
			}
			cutIdx = len(msgs)
		}
	} else {
		if !allowFullCompact {
			return nil
		}
		cutIdx = len(msgs)
	}

	plan := &compactionPlan{
		systemMsg:    systemMsg,
		keptMsgs:     msgs[cutIdx:],
		tokensBefore: s.EstimateContextTokens(),
	}

	if cutIdx < len(msgs) && msgs[cutIdx]["role"] == "assistant" {
		turnStartIdx := historyStart
		for i := cutIdx - 1; i >= historyStart; i-- {
			if msgs[i]["role"] == "user" {
				turnStartIdx = i
				break
			}
		}
		plan.isSplitTurn = true
		plan.historyMsgs = msgs[historyStart:turnStartIdx]
		plan.turnPrefixMsgs = msgs[turnStartIdx:cutIdx]
	} else {
		plan.historyMsgs = msgs[historyStart:cutIdx]
	}

	if len(plan.historyMsgs) == 0 && len(plan.turnPrefixMsgs) == 0 {
		return nil
	}
	return plan
}

func (ag *Agent) planOverflowCompaction(s *Session) *compactionPlan {
	keep := ag.effectiveKeepRecentTokens()
	candidates := []int{keep, keep / 2, keep / 4, 0}
	prev := -1
	for _, c := range candidates {
		if c == prev {
			continue
		}
		prev = c
		if plan := planCompaction(s, c, false); plan != nil {
			return plan
		}
	}
	return nil
}

func extractMessageText(m map[string]any, limit int) string {
	switch c := m["content"].(type) {
	case string:
		return TruncateUTF8(c, limit, " ...[truncated]")
	case []any:
		var textParts []string
		imageCount := 0
		for _, p := range c {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			switch pm["type"] {
			case "text":
				if t, ok := pm["text"].(string); ok && t != "" {
					textParts = append(textParts, t)
				}
			case "image_url":
				imageCount++
			}
		}
		var out []string
		if len(textParts) > 0 {
			textBudget := limit
			if imageCount > 0 {
				reserve := imageCount * (len("\n[image omitted]"))
				if textBudget > reserve {
					textBudget -= reserve
				} else {
					textBudget = 0
				}
			}
			if textBudget > 0 {
				out = append(out, TruncateUTF8(strings.Join(textParts, "\n"), textBudget, " ...[truncated]"))
			}
		}
		for i := 0; i < imageCount; i++ {
			out = append(out, "[image omitted]")
		}
		return strings.Join(out, "\n")
	}
	return ""
}

// serializeMessages flattens messages into a bounded plain-text transcript
// for summarization, stripping reasoning_details and image payloads.
func serializeMessages(msgs []map[string]any, maxBytes int) string {
	entries := make([]string, 0, len(msgs))
	for _, m := range msgs {
		role, _ := m["role"].(string)
		switch role {
		case "user":
			if text := extractMessageText(m, compactionMaxTextBytes); text != "" {
				entries = append(entries, "[User]: "+text)
			}
		case "assistant":
			if text := extractMessageText(m, compactionMaxTextBytes); text != "" {
				entries = append(entries, "[Assistant]: "+text)
			}
			if calls, ok := m["tool_calls"].([]any); ok && len(calls) > 0 {
				var cs []string
				for _, tc := range calls {
					name, args := toolCallMeta(tc)
					if name == "" {
						name = "(malformed)"
					}
					args = TruncateUTF8(args, compactionMaxToolArgsBytes, " ...[truncated]")
					cs = append(cs, fmt.Sprintf("%s(%s)", name, args))
				}
				entries = append(entries, "[Assistant tool calls]: "+strings.Join(cs, "; "))
			}
		case "tool":
			id, _ := m["tool_call_id"].(string)
			text := extractMessageText(m, compactionMaxToolResultBytes)
			if id != "" {
				entries = append(entries, fmt.Sprintf("[Tool result (%s)]: %s", id, text))
			} else {
				entries = append(entries, "[Tool result]: "+text)
			}
		}
	}
	if len(entries) == 0 {
		return ""
	}
	if maxBytes <= 0 {
		return strings.Join(entries, "\n\n")
	}

	const omittedBanner = "[...earlier transcript omitted due to size...]\n\n"
	// Select as many newest entries as fit within maxBytes.
	total := 0
	start := len(entries)
	for i := len(entries) - 1; i >= 0; i-- {
		add := len(entries[i])
		if start < len(entries) {
			add += 2 // "\n\n"
		}
		budget := maxBytes
		if i > 0 {
			budget -= len(omittedBanner)
		}
		if total+add > budget {
			break
		}
		total += add
		start = i
	}
	if start == 0 {
		return strings.Join(entries, "\n\n")
	}
	if start == len(entries) {
		// Even the single newest entry exceeds maxBytes: hard-truncate it.
		last := entries[len(entries)-1]
		if len(entries) > 1 && maxBytes > len(omittedBanner)+32 {
			avail := maxBytes - len(omittedBanner) - len(" ...[truncated]")
			if avail < 0 {
				avail = 0
			}
			return omittedBanner + TruncateUTF8(last, avail, " ...[truncated]")
		}
		const marker = " ...[truncated]"
		if maxBytes <= len(marker) {
			return TruncateUTF8(last, maxBytes, "")
		}
		return TruncateUTF8(last, maxBytes-len(marker), marker)
	}
	return omittedBanner + strings.Join(entries[start:], "\n\n")
}

// extractFileOps collects read/modified file paths from assistant tool calls
// in msgs (only the messages being compacted) and merges them with prev.
func extractFileOps(msgs []map[string]any, prev CompactionState) (readOnly, modified []string) {
	readSet := make(map[string]bool, len(prev.ReadFiles))
	modSet := make(map[string]bool, len(prev.ModifiedFiles))
	for _, p := range prev.ReadFiles {
		if p != "" {
			readSet[p] = true
		}
	}
	for _, p := range prev.ModifiedFiles {
		if p != "" {
			modSet[p] = true
		}
	}

	for _, m := range msgs {
		if m == nil || m["role"] != "assistant" {
			continue
		}
		calls, ok := m["tool_calls"].([]any)
		if !ok {
			continue
		}
		for _, tc := range calls {
			name, argStr := toolCallMeta(tc)
			if name != "read" && name != "write" && name != "edit" && name != "delete" {
				continue
			}
			var args map[string]any
			if err := json.Unmarshal([]byte(argStr), &args); err != nil {
				continue
			}
			p, _ := args["path"].(string)
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if name == "read" {
				readSet[p] = true
			} else {
				modSet[p] = true
			}
		}
	}

	for p := range modSet {
		delete(readSet, p)
		modified = append(modified, p)
	}
	for p := range readSet {
		readOnly = append(readOnly, p)
	}
	sort.Strings(readOnly)
	sort.Strings(modified)
	return readOnly, modified
}

func formatFileOps(readOnly, modified []string) string {
	var b strings.Builder
	if len(readOnly) > 0 {
		b.WriteString("\n\n<read-files>\n")
		b.WriteString(strings.Join(readOnly, "\n"))
		b.WriteString("\n</read-files>")
	}
	if len(modified) > 0 {
		b.WriteString("\n\n<modified-files>\n")
		b.WriteString(strings.Join(modified, "\n"))
		b.WriteString("\n</modified-files>")
	}
	return b.String()
}

func (ag *Agent) summarizeCall(ctx context.Context, s *Session, userPrompt string, onSystem func(string)) (string, error) {
	model := ag.Model
	if ag.Compaction.Model != "" {
		model = ag.Compaction.Model
	}
	reqBody := map[string]any{
		"model": model,
		"messages": []map[string]any{
			{"role": "system", "content": compactionSystemPrompt},
			{"role": "user", "content": userPrompt},
		},
	}
	if ag.Compaction.SummaryMaxTokens > 0 {
		reqBody["max_tokens"] = ag.Compaction.SummaryMaxTokens
	}
	for k, v := range ag.Extra {
		if !reservedRequestKeys[k] {
			reqBody[k] = v
		}
	}

	res, err := llmCallStream(ctx, ag.Endpoint, ag.APIKey, ag.Headers, reqBody, nil, nil, onSystem)
	if err != nil {
		return "", err
	}
	s.Usage.add(res.usage)
	summary, _ := res.assistant["content"].(string)
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return "", errors.New("compaction summary was empty")
	}
	return summary, nil
}

func buildHistorySummaryPrompt(prevSummary, transcript, instructions string, prevCap int) string {
	var b strings.Builder
	if prevSummary != "" {
		b.WriteString(compactionUpdatePrompt)
		b.WriteString("\n\n<previous-summary>\n")
		b.WriteString(TruncateUTF8(prevSummary, prevCap, "\n[...previous summary truncated...]"))
		b.WriteString("\n</previous-summary>")
	} else {
		b.WriteString(compactionSummaryPrompt)
	}
	b.WriteString("\n\n<conversation>\n")
	b.WriteString(transcript)
	b.WriteString("\n</conversation>")
	if strings.TrimSpace(instructions) != "" {
		b.WriteString("\n\n<additional-focus>\n")
		b.WriteString(strings.TrimSpace(instructions))
		b.WriteString("\n</additional-focus>")
	}
	return b.String()
}

func buildTurnPrefixPrompt(transcript, instructions string) string {
	var b strings.Builder
	b.WriteString(compactionTurnPrefixPrompt)
	b.WriteString("\n\n<conversation>\n")
	b.WriteString(transcript)
	b.WriteString("\n</conversation>")
	if strings.TrimSpace(instructions) != "" {
		b.WriteString("\n\n<additional-focus>\n")
		b.WriteString(strings.TrimSpace(instructions))
		b.WriteString("\n</additional-focus>")
	}
	return b.String()
}

func formatCompactTokens(n int64) string {
	if n >= 1000 {
		return fmt.Sprintf("~%dk", (n+500)/1000)
	}
	return fmt.Sprintf("~%d", n)
}

func (ag *Agent) executeCompaction(
	ctx context.Context,
	s *Session,
	plan *compactionPlan,
	instructions string,
	onSystem func(string),
) (*CompactionResult, error) {
	maxBytes := (ag.effectiveContextWindow() - ag.effectiveReserveTokens()) * 3
	if maxBytes < 4096 {
		maxBytes = 4096
	}
	prevCap := maxBytes / 4
	if prevCap > compactionMaxPrevSummary {
		prevCap = compactionMaxPrevSummary
	}
	if prevCap < 1024 {
		prevCap = 1024
	}

	var baseSummary string
	if !plan.isSplitTurn {
		transcript := serializeMessages(plan.historyMsgs, maxBytes)
		prompt := buildHistorySummaryPrompt(s.Compaction.Summary, transcript, instructions, prevCap)
		sum, err := ag.summarizeCall(ctx, s, prompt, onSystem)
		if err != nil {
			return nil, err
		}
		baseSummary = sum
	} else if len(plan.historyMsgs) > 0 {
		histTranscript := serializeMessages(plan.historyMsgs, maxBytes)
		histPrompt := buildHistorySummaryPrompt(s.Compaction.Summary, histTranscript, instructions, prevCap)
		histSum, err := ag.summarizeCall(ctx, s, histPrompt, onSystem)
		if err != nil {
			return nil, err
		}
		prefixTranscript := serializeMessages(plan.turnPrefixMsgs, maxBytes)
		prefixPrompt := buildTurnPrefixPrompt(prefixTranscript, instructions)
		prefixSum, err := ag.summarizeCall(ctx, s, prefixPrompt, onSystem)
		if err != nil {
			return nil, err
		}
		baseSummary = histSum + "\n\n## Current Turn Context\n\n" + prefixSum
	} else {
		prefixTranscript := serializeMessages(plan.turnPrefixMsgs, maxBytes)
		prefixPrompt := buildTurnPrefixPrompt(prefixTranscript, instructions)
		prefixSum, err := ag.summarizeCall(ctx, s, prefixPrompt, onSystem)
		if err != nil {
			return nil, err
		}
		if s.Compaction.Summary != "" {
			baseSummary = s.Compaction.Summary + "\n\n## Current Turn Context\n\n" + prefixSum
		} else {
			baseSummary = prefixSum
		}
	}

	compacted := make([]map[string]any, 0, len(plan.historyMsgs)+len(plan.turnPrefixMsgs))
	compacted = append(compacted, plan.historyMsgs...)
	compacted = append(compacted, plan.turnPrefixMsgs...)
	readOnly, modified := extractFileOps(compacted, s.Compaction)
	wireSummary := baseSummary + formatFileOps(readOnly, modified)

	// Atomically rewrite s.Messages only after all summarization calls succeed.
	newMsgs := make([]map[string]any, 0, 3+len(plan.keptMsgs))
	if plan.systemMsg != nil {
		newMsgs = append(newMsgs, plan.systemMsg)
	}
	newMsgs = append(newMsgs, map[string]any{
		"role":    "user",
		"content": compactionSummaryPrefix + wireSummary + compactionSummarySuffix,
	})
	if len(plan.keptMsgs) == 0 || plan.keptMsgs[0]["role"] == "user" {
		newMsgs = append(newMsgs, map[string]any{
			"role":    "assistant",
			"content": compactionAckContent,
		})
	}
	newMsgs = append(newMsgs, plan.keptMsgs...)

	s.Messages = newMsgs
	s.Compaction = CompactionState{
		Summary:        baseSummary,
		ReadFiles:      readOnly,
		ModifiedFiles:  modified,
		Count:          s.Compaction.Count + 1,
		PostCompactLen: len(newMsgs),
	}
	s.LastContextTokens = 0
	s.LastUsageMsgCount = 0

	tokensAfter := s.EstimateContextTokens()
	if onSystem != nil {
		onSystem(fmt.Sprintf("compacted %d messages (%s -> %s est. tokens)",
			len(compacted), formatCompactTokens(plan.tokensBefore), formatCompactTokens(tokensAfter)))
	}
	return &CompactionResult{
		Summary:       wireSummary,
		TokensBefore:  plan.tokensBefore,
		TokensAfter:   tokensAfter,
		CompactedMsgs: len(compacted),
		KeptMsgs:      len(plan.keptMsgs),
	}, nil
}

func (ag *Agent) compact(
	ctx context.Context,
	s *Session,
	opts compactOptions,
	onSystem func(string),
) (*CompactionResult, error) {
	if s == nil {
		return &CompactionResult{Skipped: true}, nil
	}
	keep := opts.keepRecentTokens
	if keep < 0 {
		keep = ag.effectiveKeepRecentTokens()
	}
	plan := planCompaction(s, keep, opts.allowFullCompact)
	if plan == nil {
		return &CompactionResult{Skipped: true}, nil
	}
	return ag.executeCompaction(ctx, s, plan, opts.instructions, onSystem)
}

// Compact summarizes older messages in s while preserving recent context.
// instructions optionally steers what the summary emphasizes. When there is
// nothing meaningful to compact, Compact returns Skipped=true with nil error
// and makes no LLM call.
func (ag *Agent) Compact(ctx context.Context, s *Session, instructions string, onSystem func(string)) (*CompactionResult, error) {
	return ag.compact(ctx, s, compactOptions{
		instructions:     instructions,
		keepRecentTokens: -1,
		allowFullCompact: true,
	}, onSystem)
}
