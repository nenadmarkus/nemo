// Package remote implements nemo's opt-in headless HTTP/SSE remote control
// server. It acts as another sink for Agent.Run's callbacks alongside the TUI,
// plain REPL and wasm, keeping Session, View and Turn strictly separated.
package remote

import (
	"bytes"
	"encoding/json"
	"time"
	"unicode/utf8"

	"nemo"
)

// Protocol constants. Changing these is a protocol version change.
const (
	ProtocolVersion = 1

	// Visible text caps (raw UTF-8 bytes, including TruncationMarker).
	MaxPromptBytes     = 64 << 10
	MaxReasoningBytes  = 256 << 10
	MaxContentBytes    = 256 << 10
	MaxToolArgsBytes   = 16 << 10
	MaxToolDetailBytes = 64 << 10
	MaxDisplayBytes    = 128 << 10
	MaxSystemBytes     = 8 << 10
	MaxErrorBytes      = 8 << 10

	// Turn, view, replay and connection budgets.
	MaxTurnBytes    = 1 << 20
	MaxTurnItems    = 1024
	MaxViewTurns    = 200
	MaxViewBytes    = 2 << 20
	MaxReplayBytes  = 4 << 20
	MaxReplayEvents = 2048
	MaxClientBytes  = 4 << 20
	MaxClientEvents = 2048
	MaxStreams      = 16

	MaxRequestBodyBytes = 1 << 20

	// Uploaded attachment budgets.
	MaxAttachmentBytes         = 16 << 20
	MaxImageAttachmentBytes    = 4 << 20
	MaxPendingAttachments      = 32
	MaxPendingAttachmentBytes  = 64 << 20
	MaxRetainedAttachmentBytes = 128 << 20
	MaxTurnAttachments         = 16
	DefaultAttachmentTTL       = 30 * time.Minute

	// Attachment kinds.
	AttachmentKindText  = "text"
	AttachmentKindImage = "image"
	AttachmentKindFile  = "file"

	// Markers (fixed strings counted inside caps/reserves).
	TruncationMarker    = " [truncated]"
	OmittedDetailMarker = "[omitted: turn limit reached]"
	TurnTruncatedNotice = "turn output limit reached; further output omitted"

	// Operational defaults.
	DefaultTurnDeadline      = 60 * time.Minute
	DefaultHeartbeatInterval = 15 * time.Second
	DefaultWriteTimeout      = 10 * time.Second
	DefaultShutdownGrace     = 5 * time.Second
	DefaultFlushWindow       = 500 * time.Millisecond
)

// Item kinds.
const (
	KindReasoning = "reasoning"
	KindContent   = "content"
	KindSystem    = "system"
	KindTool      = "tool"
	KindDisplay   = "display"
)

// Turn statuses.
const (
	TurnRunning   = "running"
	TurnOK        = "ok"
	TurnFailed    = "failed"
	TurnCancelled = "cancelled"
)

// Tool item statuses.
const (
	ToolRunning = "running"
	ToolOK      = "ok"
	ToolError   = "error"
)

// Envelope overhead upper bounds (bytes) for incremental JSON size accounting.
const (
	turnBaseOverhead = 384
	itemBaseOverhead = 160
	// Fixed per-turn reserve for the truncation notice, a final truncation
	// marker on an open streaming item, and completion markers on open tools.
	turnFixedReserve = 1024
)

// UsageJSON is the wire representation of nemo.Usage.
type UsageJSON struct {
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	CachedTokens     int64   `json:"cached_tokens"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
	CostUSD          float64 `json:"cost_usd"`
}

func usageToJSON(u nemo.Usage) UsageJSON {
	return UsageJSON{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		CachedTokens:     u.CachedTokens,
		ReasoningTokens:  u.ReasoningTokens,
		CostUSD:          u.Cost,
	}
}

// Item is one visible entry inside a Turn in a snapshot.
type Item struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Truncated bool   `json:"truncated"`
	Text      string `json:"text,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Args      string `json:"args,omitempty"`
	Status    string `json:"status,omitempty"`
	Detail    string `json:"detail,omitempty"`
}

// Turn is one accepted prompt and its visible transcript in a snapshot.
type Turn struct {
	ID           string     `json:"id"`
	Prompt       string     `json:"prompt"`
	Status       string     `json:"status"`
	InContext    *bool      `json:"in_context,omitempty"`
	Error        string     `json:"error,omitempty"`
	Usage        *UsageJSON `json:"usage,omitempty"`
	SessionUsage *UsageJSON `json:"session_usage,omitempty"`
	Truncated    bool       `json:"truncated"`
	Items        []Item     `json:"items"`
}

// Snapshot replaces the client's view on connect or invalid/expired cursor.
type Snapshot struct {
	Version   int    `json:"version"`
	Epoch     string `json:"epoch"`
	Cursor    string `json:"cursor"`
	Running   bool   `json:"running"`
	Omitted   int    `json:"omitted"`
	FirstTurn string `json:"first_turn"`
	Turns     []Turn `json:"turns"`
}

// Stream event payloads.

type TrimEvent struct {
	FirstTurn string `json:"first_turn"`
	Omitted   int    `json:"omitted"`
}

type TurnStartEvent struct {
	Turn   string `json:"turn"`
	Prompt string `json:"prompt"`
}

type DeltaEvent struct {
	Turn      string `json:"turn"`
	Item      string `json:"item"`
	Delta     string `json:"delta"`
	Truncated bool   `json:"truncated"`
}

type TextEvent struct {
	Turn      string `json:"turn"`
	Item      string `json:"item"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitempty"`
}

type ToolStartEvent struct {
	Turn      string `json:"turn"`
	Item      string `json:"item"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Args      string `json:"args"`
	Truncated bool   `json:"truncated,omitempty"`
}

type ToolEndEvent struct {
	Turn      string `json:"turn"`
	Item      string `json:"item"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	Detail    string `json:"detail"`
	Truncated bool   `json:"truncated,omitempty"`
}

type TurnEndEvent struct {
	Turn         string    `json:"turn"`
	Status       string    `json:"status"`
	Error        string    `json:"error,omitempty"`
	InContext    bool      `json:"in_context"`
	Usage        UsageJSON `json:"usage"`
	SessionUsage UsageJSON `json:"session_usage"`
	Truncated    bool      `json:"truncated"`
}

// Event is one immutable broker-sequenced SSE event.
type Event struct {
	Seq      uint64
	ID       string // "<epoch>:<seq>"
	Type     string // SSE event name
	Payload  any    // immutable value serialized by connection writers
	EstBytes int    // upper-bound encoded byte size for replay/client budgets
}

// truncateUTF8Included truncates s so the result fits within limit raw UTF-8
// bytes including marker, without splitting a multi-byte UTF-8 rune.
func truncateUTF8Included(s string, limit int, marker string) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	if limit <= 0 {
		return "", true
	}
	if len(marker) >= limit {
		if len(marker) == limit {
			return marker, true
		}
		cut := limit
		for cut > 0 && !utf8.RuneStart(marker[cut]) {
			cut--
		}
		return marker[:cut], true
	}
	cut := limit - len(marker)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + marker, true
}

// truncateUTF8Prefix returns the longest valid UTF-8 prefix of s whose raw
// byte length is at most maxBytes.
func truncateUTF8Prefix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// jsonStringCost returns an allocation-free upper bound on the UTF-8 JSON
// encoded byte length of s (excluding surrounding quotes), accounting for
// encoding/json's HTML escaping of '<', '>', '&', control characters,
// U+2028/U+2029 and invalid UTF-8 replacement.
func jsonStringCost(s string) int {
	n := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch {
			case c == '"' || c == '\\':
				n += 2
			case c < 0x20 || c == '<' || c == '>' || c == '&':
				n += 6
			default:
				n++
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			n += 6
		} else if r == '\u2028' || r == '\u2029' {
			n += 6
		} else {
			n += size
		}
		i += size
	}
	return n
}

// marshalSSEFrame serializes an SSE frame ("id: ...\nevent: ...\ndata: ...\n\n").
func marshalSSEFrame(id, eventType string, payload any) ([]byte, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.Grow(len(id) + len(eventType) + len(data) + 24)
	buf.WriteString("id: ")
	buf.WriteString(id)
	buf.WriteString("\nevent: ")
	buf.WriteString(eventType)
	buf.WriteString("\ndata: ")
	buf.Write(data)
	buf.WriteString("\n\n")
	return buf.Bytes(), nil
}
