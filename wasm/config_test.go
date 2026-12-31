package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"nemo"
)

func TestRunConfigNormalize(t *testing.T) {
	tests := []struct {
		name    string
		jsonIn  string
		wantEP  string
		wantErr string
	}{
		{
			name:   "full chat completions endpoint unchanged",
			jsonIn: `{"endpoint":"https://api.example.com/v1/chat/completions"}`,
			wantEP: "https://api.example.com/v1/chat/completions",
		},
		{
			name:   "full chat completions with trailing slash stripped",
			jsonIn: `{"endpoint":"https://api.example.com/v1/chat/completions///"}`,
			wantEP: "https://api.example.com/v1/chat/completions",
		},
		{
			name:   "legacy completions suffix preserved",
			jsonIn: `{"endpoint":"https://api.example.com/v1/completions"}`,
			wantEP: "https://api.example.com/v1/completions",
		},
		{
			name:   "legacy completions trailing slash stripped and preserved",
			jsonIn: `{"endpoint":"https://api.example.com/v1/completions/"}`,
			wantEP: "https://api.example.com/v1/completions",
		},
		{
			name:   "endpoint root gets chat completions appended",
			jsonIn: `{"endpoint":"https://api.example.com/v1"}`,
			wantEP: "https://api.example.com/v1/chat/completions",
		},
		{
			name:   "base_url root gets chat completions appended",
			jsonIn: `{"base_url":"https://api.openai.com/v1"}`,
			wantEP: "https://api.openai.com/v1/chat/completions",
		},
		{
			name:   "base_url trailing slash normalized",
			jsonIn: `{"base_url":"https://api.openai.com/v1/"}`,
			wantEP: "https://api.openai.com/v1/chat/completions",
		},
		{
			name:   "endpoint takes precedence over base_url",
			jsonIn: `{"endpoint":"https://primary.example/v1/chat/completions","base_url":"https://fallback.example/v1"}`,
			wantEP: "https://primary.example/v1/chat/completions",
		},
		{
			name:   "whitespace endpoint falls back to base_url",
			jsonIn: `{"endpoint":"   ","base_url":"https://fallback.example/v1"}`,
			wantEP: "https://fallback.example/v1/chat/completions",
		},
		{
			name:    "missing both endpoint and base_url errors",
			jsonIn:  `{"model":"m","api_key":"k"}`,
			wantErr: "endpoint",
		},
		{
			name:    "whitespace only endpoint and base_url errors",
			jsonIn:  `{"endpoint":"  ","base_url":"   "}`,
			wantErr: "endpoint",
		},
		{
			name:   "valid extra keys allowed",
			jsonIn: `{"endpoint":"https://api.example.com/v1","extra":{"reasoning":{"effort":"high"}}}`,
			wantEP: "https://api.example.com/v1/chat/completions",
		},
		{
			name:    "reserved extra key rejected",
			jsonIn:  `{"endpoint":"https://api.example.com/v1","extra":{"stream":false,"max_tokens":10}}`,
			wantErr: "stream",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var cfg runConfig
			if err := json.Unmarshal([]byte(tc.jsonIn), &cfg); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			err := cfg.normalize()
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.Endpoint != tc.wantEP {
				t.Fatalf("Endpoint = %q, want %q", cfg.Endpoint, tc.wantEP)
			}
		})
	}
}

func TestRunConfigFieldsDecode(t *testing.T) {
	raw := `{
		"base_url": "https://api.example.com/v1",
		"api_key": "sk-test",
		"model": "gpt-test",
		"temperature": 0,
		"max_tokens": 512,
		"context_window": 32000,
		"max_tool_iterations": 7,
		"system_prompt": "be terse",
		"compaction": {
			"enabled": true,
			"reserve_tokens": 2048,
			"keep_recent_tokens": 4096
		},
		"tools": ["clock"],
		"extra": {"top_p": 0.9},
		"headers": {"X-Custom": "abc"}
	}`
	var cfg runConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := cfg.normalize(); err != nil {
		t.Fatalf("normalize: %v", err)
	}
	if cfg.Temperature == nil || *cfg.Temperature != 0 {
		t.Fatalf("Temperature = %v, want non-nil pointer to 0", cfg.Temperature)
	}
	if cfg.MaxTokens != 512 || cfg.ContextWindow != 32000 || cfg.MaxIter != 7 {
		t.Fatalf("numeric fields mismatch: %+v", cfg)
	}
	if cfg.Compaction.Enabled == nil || !*cfg.Compaction.Enabled {
		t.Fatalf("Compaction.Enabled = %v, want true", cfg.Compaction.Enabled)
	}
	if cfg.Compaction.ReserveTokens != 2048 || cfg.Compaction.KeepRecentTokens != 4096 {
		t.Fatalf("Compaction tokens mismatch: %+v", cfg.Compaction)
	}
	if cfg.APIKey != "sk-test" || cfg.Model != "gpt-test" || cfg.SystemPrompt != "be terse" {
		t.Fatalf("string fields mismatch: %+v", cfg)
	}
	if cfg.Headers["X-Custom"] != "abc" {
		t.Fatalf("Headers = %#v, want X-Custom=abc", cfg.Headers)
	}

	// Verify temperature and headers omitted remain nil.
	var cfg2 runConfig
	if err := json.Unmarshal([]byte(`{"endpoint":"https://x.test/v1"}`), &cfg2); err != nil {
		t.Fatalf("unmarshal cfg2: %v", err)
	}
	if cfg2.Temperature != nil {
		t.Fatalf("omitted Temperature = %v, want nil", *cfg2.Temperature)
	}
	if cfg2.Headers != nil {
		t.Fatalf("omitted Headers = %#v, want nil", cfg2.Headers)
	}

	// Reserved headers rejected by normalize.
	var cfgBad runConfig
	if err := json.Unmarshal([]byte(`{"endpoint":"https://x.test/v1","headers":{"Authorization":"Bearer bad"}}`), &cfgBad); err != nil {
		t.Fatalf("unmarshal cfgBad: %v", err)
	}
	if err := cfgBad.normalize(); err == nil || !strings.Contains(err.Error(), "Authorization") {
		t.Fatalf("reserved header normalize = %v, want error naming Authorization", err)
	}
}

func TestOrObject(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", "{}"},
		{`{"a":1}`, `{"a":1}`},
		{`[1,2]`, `[1,2]`},
		{`not json`, `"not json"`},
		{`{bad`, `"{bad"`},
	}
	for _, tc := range tests {
		got := orObject(tc.in)
		if got != tc.want {
			t.Errorf("orObject(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if !json.Valid([]byte(got)) {
			t.Errorf("orObject(%q) produced invalid JSON: %q", tc.in, got)
		}
	}
}

func TestErrString(t *testing.T) {
	if got := errString(nil); got != "" {
		t.Fatalf("errString(nil) = %q, want empty", got)
	}
	if got := errString(errors.New("boom")); got != "boom" {
		t.Fatalf("errString(boom) = %q, want %q", got, "boom")
	}
}

func TestFilterTools(t *testing.T) {
	reg := []nemo.Tool{
		{Name: "alpha"},
		{Name: "beta"},
		{Name: "gamma"},
	}

	names := func(ts []nemo.Tool) []string {
		out := make([]string, len(ts))
		for i, tool := range ts {
			out[i] = tool.Name
		}
		return out
	}

	// Omitted -> all registered tools (independent slice copy).
	got := filterTools(reg, nil)
	if strings.Join(names(got), ",") != "alpha,beta,gamma" {
		t.Fatalf("nil cfgTools = %v, want all", names(got))
	}
	got[0].Name = "mutated"
	if reg[0].Name != "alpha" {
		t.Fatalf("filterTools aliased registered slice")
	}

	// Explicit null -> all registered tools.
	got = filterTools(reg, json.RawMessage(`null`))
	if strings.Join(names(got), ",") != "alpha,beta,gamma" {
		t.Fatalf("null cfgTools = %v, want all", names(got))
	}

	// Named subset + unknown tool dropped.
	got = filterTools(reg, json.RawMessage(`["gamma","unknown","alpha"]`))
	if strings.Join(names(got), ",") != "alpha,gamma" {
		t.Fatalf("subset cfgTools = %v, want [alpha gamma]", names(got))
	}

	// Empty array -> zero tools.
	got = filterTools(reg, json.RawMessage(`[]`))
	if len(got) != 0 {
		t.Fatalf("empty array cfgTools = %v, want empty", names(got))
	}

	// Only unknown names -> zero tools.
	got = filterTools(reg, json.RawMessage(`["ghost"]`))
	if len(got) != 0 {
		t.Fatalf("unknown only cfgTools = %v, want empty", names(got))
	}

	// Malformed JSON -> falls back to all registered tools.
	got = filterTools(reg, json.RawMessage(`{bad`))
	if strings.Join(names(got), ",") != "alpha,beta,gamma" {
		t.Fatalf("malformed cfgTools = %v, want all", names(got))
	}
}

func TestUpsertAndRemoveTool(t *testing.T) {
	var tools []nemo.Tool
	tools = upsertTool(tools, nemo.Tool{Name: "a", Description: "v1"})
	tools = upsertTool(tools, nemo.Tool{Name: "b", Description: "b1"})
	tools = upsertTool(tools, nemo.Tool{Name: "a", Description: "v2"})

	if len(tools) != 2 {
		t.Fatalf("len(tools) = %d, want 2 (duplicate should replace in place)", len(tools))
	}
	if tools[0].Name != "a" || tools[0].Description != "v2" || tools[1].Name != "b" {
		t.Fatalf("unexpected tools after upsert: %+v", tools)
	}

	tools = removeTool(tools, "nonexistent")
	if len(tools) != 2 {
		t.Fatalf("removeTool(nonexistent) changed len to %d", len(tools))
	}
	tools = removeTool(tools, "a")
	if len(tools) != 1 || tools[0].Name != "b" {
		t.Fatalf("unexpected tools after remove(a): %+v", tools)
	}
}
