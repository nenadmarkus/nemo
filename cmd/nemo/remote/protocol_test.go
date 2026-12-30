package remote

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"nemo"
)

func TestTruncateUTF8Included(t *testing.T) {
	// Multi-byte UTF-8 runes: 2-byte 'é' (0xC3 0xA9), 3-byte '中' (0xE4 0xB8 0xAD), 4-byte '🚀' (0xF0 0x9F 0x9A 0x80).
	t.Run("exact and under limit", func(t *testing.T) {
		for _, s := range []string{"", "hello", "héllo", "中文", "a🚀b"} {
			got, trunc := truncateUTF8Included(s, len(s), TruncationMarker)
			if trunc || got != s {
				t.Fatalf("exact len(%q)=%d: got (%q, %v), want (%q, false)", s, len(s), got, trunc, s)
			}
			got, trunc = truncateUTF8Included(s, len(s)+10, TruncationMarker)
			if trunc || got != s {
				t.Fatalf("under limit(%q): got (%q, %v), want (%q, false)", s, got, trunc, s)
			}
		}
	})

	t.Run("limit <= 0", func(t *testing.T) {
		for _, lim := range []int{0, -1, -100} {
			got, trunc := truncateUTF8Included("abc", lim, TruncationMarker)
			if !trunc || got != "" {
				t.Fatalf("limit=%d: got (%q, %v), want (\"\", true)", lim, got, trunc)
			}
		}
		// Empty input with limit 0 fits without truncation.
		got, trunc := truncateUTF8Included("", 0, TruncationMarker)
		if trunc || got != "" {
			t.Fatalf("empty with limit=0: got (%q, %v), want (\"\", false)", got, trunc)
		}
		// Empty input with negative limit truncates.
		got, trunc = truncateUTF8Included("", -1, TruncationMarker)
		if !trunc || got != "" {
			t.Fatalf("empty with limit=-1: got (%q, %v), want (\"\", true)", got, trunc)
		}
	})

	t.Run("multi-byte UTF-8 straddling every boundary", func(t *testing.T) {
		samples := []string{
			strings.Repeat("é", 12),      // 2-byte runes
			strings.Repeat("中", 10),      // 3-byte runes
			strings.Repeat("🚀", 8),       // 4-byte runes
			"a" + "é" + "中" + "🚀" + "z" + "中🚀é" + "end",
		}
		for _, s := range samples {
			for limit := 1; limit < len(s); limit++ {
				got, trunc := truncateUTF8Included(s, limit, TruncationMarker)
				if !trunc {
					t.Fatalf("s=%q limit=%d: expected truncated=true", s, limit)
				}
				if !utf8.ValidString(got) {
					t.Fatalf("s=%q limit=%d: invalid UTF-8 result %x", s, limit, got)
				}
				if len(got) > limit {
					t.Fatalf("s=%q limit=%d: len(got)=%d > limit", s, limit, len(got))
				}
				if limit > len(TruncationMarker) && !strings.HasSuffix(got, TruncationMarker) {
					t.Fatalf("s=%q limit=%d: missing marker suffix in %q", s, limit, got)
				}
			}
		}
	})

	t.Run("marker length >= limit including multi-byte marker", func(t *testing.T) {
		markers := []string{
			TruncationMarker,
			"…[截断]", // 3-byte ellipsis + ASCII + 3-byte CJK
			"🚀[cut]", // 4-byte emoji + ASCII
		}
		input := strings.Repeat("hello world ", 5)
		for _, marker := range markers {
			for limit := 1; limit <= len(marker); limit++ {
				got, trunc := truncateUTF8Included(input, limit, marker)
				if !trunc {
					t.Fatalf("marker=%q limit=%d: expected truncated=true", marker, limit)
				}
				if !utf8.ValidString(got) {
					t.Fatalf("marker=%q limit=%d: invalid UTF-8 %x", marker, limit, got)
				}
				if len(got) > limit {
					t.Fatalf("marker=%q limit=%d: len(got)=%d > limit", marker, limit, len(got))
				}
				if !strings.HasPrefix(marker, got) {
					t.Fatalf("marker=%q limit=%d: got %q is not a prefix of marker", marker, limit, got)
				}
			}
			// Exact len(marker) == limit should return the full marker.
			got, trunc := truncateUTF8Included(input, len(marker), marker)
			if !trunc || got != marker {
				t.Fatalf("marker=%q exact limit: got (%q, %v), want (%q, true)", marker, got, trunc, marker)
			}
		}
	})
}

func TestTruncateUTF8Prefix(t *testing.T) {
	t.Run("maxBytes <= 0", func(t *testing.T) {
		for _, maxBytes := range []int{0, -1, -50} {
			if got := truncateUTF8Prefix("hello🚀", maxBytes); got != "" {
				t.Fatalf("maxBytes=%d: got %q, want \"\"", maxBytes, got)
			}
		}
	})

	t.Run("exact and under limit", func(t *testing.T) {
		s := "é中🚀"
		if got := truncateUTF8Prefix(s, len(s)); got != s {
			t.Fatalf("exact len: got %q, want %q", got, s)
		}
		if got := truncateUTF8Prefix(s, len(s)+5); got != s {
			t.Fatalf("over len: got %q, want %q", got, s)
		}
	})

	t.Run("multi-byte rune boundaries", func(t *testing.T) {
		// "é" (2 bytes) + "中" (3 bytes) + "🚀" (4 bytes) = 9 bytes total.
		s := "é中🚀"
		want := map[int]string{
			1: "",
			2: "é",
			3: "é",
			4: "é",
			5: "é中",
			6: "é中",
			7: "é中",
			8: "é中",
			9: "é中🚀",
		}
		for maxBytes, expected := range want {
			got := truncateUTF8Prefix(s, maxBytes)
			if got != expected || !utf8.ValidString(got) || len(got) > maxBytes {
				t.Fatalf("maxBytes=%d: got %q (valid=%v, len=%d), want %q",
					maxBytes, got, utf8.ValidString(got), len(got), expected)
			}
		}
	})
}

func TestJSONStringCost(t *testing.T) {
	if got := jsonStringCost(""); got != 0 {
		t.Fatalf("jsonStringCost(\"\") = %d, want 0", got)
	}

	var allControls strings.Builder
	for b := byte(0); b < 0x20; b++ {
		allControls.WriteByte(b)
	}

	cases := []struct {
		name string
		s    string
	}{
		{"empty", ""},
		{"plain ascii", "hello world 0123456789!@#$%^*()"},
		{"quotes and backslashes", `a"b\c\"\\`},
		{"all control chars 0x00..0x1f", allControls.String()},
		{"html escapes", `<script>&"'>`},
		{"2-byte UTF-8", "café naïve résumé"},
		{"3-byte UTF-8", "日本語テスト中文"},
		{"4-byte UTF-8", "🚀🎉🧪🌍"},
		{"U+2028 and U+2029", "line\u2028sep\u2029para"},
		{"invalid UTF-8 single 0xff", "\xff"},
		{"invalid UTF-8 sequence", "a\xfe\xff\x80b"},
		{"truncated 3-byte UTF-8", "prefix\xe4\xb8"},
		{"truncated 4-byte UTF-8", "prefix\xf0\x9f\x9a"},
		{"mixed everything", "a\"\\\x00\x1f<>&é中🚀\u2028\u2029\xff\xe4\xb8end"},
	}

	// Also verify every individual control byte 0x00..0x1f.
	for b := byte(0); b < 0x20; b++ {
		s := string([]byte{b})
		marshaled, err := json.Marshal(s)
		if err != nil {
			t.Fatalf("json.Marshal(0x%02x): %v", b, err)
		}
		actual := len(marshaled) - 2
		cost := jsonStringCost(s)
		if cost < actual {
			t.Fatalf("ctrl 0x%02x: jsonStringCost=%d < actual=%d (%s)", b, cost, actual, marshaled)
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			marshaled, err := json.Marshal(tc.s)
			if err != nil {
				t.Fatalf("json.Marshal failed: %v", err)
			}
			actual := len(marshaled) - 2
			cost := jsonStringCost(tc.s)
			if cost < actual {
				t.Fatalf("jsonStringCost(%q) = %d < actual JSON inner len %d (marshaled=%s)",
					tc.s, cost, actual, marshaled)
			}
		})
	}
}

func TestMarshalSSEFrame(t *testing.T) {
	t.Run("unmarshalable payload returns error", func(t *testing.T) {
		if _, err := marshalSSEFrame("ep:1", "bad", make(chan int)); err == nil {
			t.Fatal("expected error for chan payload, got nil")
		}
	})

	t.Run("wire format", func(t *testing.T) {
		payload := TextEvent{
			Turn:      "ep:t1",
			Item:      "i1",
			Text:      "hello",
			Truncated: true,
		}
		frame, err := marshalSSEFrame("ep:42", "display", payload)
		if err != nil {
			t.Fatalf("marshalSSEFrame failed: %v", err)
		}
		wantPrefix := "id: ep:42\nevent: display\ndata: "
		if !strings.HasPrefix(string(frame), wantPrefix) || !strings.HasSuffix(string(frame), "\n\n") {
			t.Fatalf("unexpected SSE wire format: %q", string(frame))
		}
		jsonBody := strings.TrimSuffix(strings.TrimPrefix(string(frame), wantPrefix), "\n\n")
		var got TextEvent
		if err := json.Unmarshal([]byte(jsonBody), &got); err != nil {
			t.Fatalf("unmarshal data line failed: %v (raw=%q)", err, jsonBody)
		}
		if got != payload {
			t.Fatalf("decoded payload = %+v, want %+v", got, payload)
		}
	})
}

func TestUsageToJSON(t *testing.T) {
	u := nemo.Usage{
		PromptTokens:     120,
		CompletionTokens: 45,
		CachedTokens:     80,
		ReasoningTokens:  15,
		Cost:             0.01234,
	}
	uj := usageToJSON(u)
	if uj.PromptTokens != 120 || uj.CompletionTokens != 45 ||
		uj.CachedTokens != 80 || uj.ReasoningTokens != 15 || uj.CostUSD != 0.01234 {
		t.Fatalf("usageToJSON mismatch: %+v", uj)
	}
	raw, err := json.Marshal(uj)
	if err != nil {
		t.Fatalf("json.Marshal(UsageJSON): %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	for _, k := range []string{"prompt_tokens", "completion_tokens", "cached_tokens", "reasoning_tokens", "cost_usd"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("missing key %q in serialized UsageJSON: %s", k, raw)
		}
	}
	if m["cached_tokens"].(float64) != 80 || m["reasoning_tokens"].(float64) != 15 {
		t.Fatalf("unexpected cached/reasoning tokens in JSON: %s", raw)
	}
}
