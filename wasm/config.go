package main

import (
	"encoding/json"
	"errors"
	"strings"

	"nemo"
)

// runConfig mirrors nemo.Agent's knobs plus run shaping. Both key
// schemas are accepted: `endpoint` (a full chat-completions URL) and the
// TUI's `base_url` (an API root like "https://api.openai.com/v1"), so a
// config that works in the terminal client works here unchanged.
type runConfig struct {
	Endpoint      string                `json:"endpoint"`
	BaseURL       string                `json:"base_url"`
	APIKey        string                `json:"api_key"`
	Model         string                `json:"model"`
	Temperature   *float64              `json:"temperature"`
	MaxTokens     int                   `json:"max_tokens"`
	ContextWindow int                   `json:"context_window"`
	Compaction    nemo.CompactionConfig `json:"compaction"`
	SystemPrompt  string                `json:"system_prompt"`
	MaxIter       int                   `json:"max_tool_iterations"`
	Tools         json.RawMessage       `json:"tools"`   // "" or null = all JS-registered tools; otherwise a JSON array of names
	Extra         map[string]any        `json:"extra"`   // other request-body keys, merged verbatim
	Headers       map[string]string     `json:"headers"` // optional custom HTTP headers; nil enables OpenRouter attribution on openrouter.ai hosts
}

// normalize folds base_url into endpoint, appending /chat/completions
// when the base is an API root rather than the full URL. Without an
// endpoint at all, Go's http client would POST to the page's own origin
// — a static server answering 501 — so an empty value fails fast with a
// message naming the field instead. extra reaching into a key nemo itself
// sets is likewise rejected here, before a request is made.
func (c *runConfig) normalize() error {
	if err := nemo.ValidateExtra(&nemo.Agent{Extra: c.Extra}); err != nil {
		return err
	}
	if err := nemo.ValidateHeaders(&nemo.Agent{Headers: c.Headers}); err != nil {
		return err
	}
	c.Endpoint = strings.TrimSpace(c.Endpoint)
	if c.Endpoint == "" {
		c.Endpoint = strings.TrimSpace(c.BaseURL)
	}
	c.Endpoint = strings.TrimRight(c.Endpoint, "/")
	switch {
	case c.Endpoint == "":
		return errors.New(`config needs "endpoint" (chat-completions URL) or "base_url" (API root, e.g. https://api.openai.com/v1)`)
	case strings.HasSuffix(c.Endpoint, "/chat/completions"):
		// already the full URL
	case strings.HasSuffix(c.Endpoint, "/completions"):
		// base like .../v1/completions — leave as-is, provider-specific
	default:
		c.Endpoint += "/chat/completions"
	}
	return nil
}

// filterTools selects the tool subset for a run: all registered tools by
// default (when cfgTools is empty or null), or only the named subset when
// cfgTools is a JSON array of tool names. Unknown names are dropped.
func filterTools(registered []nemo.Tool, cfgTools json.RawMessage) []nemo.Tool {
	if len(cfgTools) > 0 {
		var names []string
		if err := json.Unmarshal(cfgTools, &names); err == nil && names != nil {
			want := make(map[string]bool, len(names))
			for _, n := range names {
				want[n] = true
			}
			out := make([]nemo.Tool, 0, len(names))
			for _, t := range registered {
				if want[t.Name] {
					out = append(out, t)
				}
			}
			return out
		}
	}
	return append([]nemo.Tool(nil), registered...)
}

// upsertTool replaces an existing tool with the same name in place, or
// appends t when no tool with t.Name is registered.
func upsertTool(list []nemo.Tool, t nemo.Tool) []nemo.Tool {
	for i := range list {
		if list[i].Name == t.Name {
			list[i] = t
			return list
		}
	}
	return append(list, t)
}

// removeTool deletes the tool with the given name, preserving order.
func removeTool(list []nemo.Tool, name string) []nemo.Tool {
	for i := range list {
		if list[i].Name == name {
			return append(list[:i], list[i+1:]...)
		}
	}
	return list
}

// orObject passes s through as JSON, falling back to "{}" when empty or
// JSON-encoding s as a string when malformed, so an event's args field
// always decodes.
func orObject(s string) string {
	if s == "" {
		return "{}"
	}
	if !json.Valid([]byte(s)) {
		b, _ := json.Marshal(s)
		return string(b)
	}
	return s
}

// errString renders nil as "" so done events carry a clean field.
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
