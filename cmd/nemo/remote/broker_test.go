package remote

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"nemo"
)

type funcRunner struct {
	fn func(
		ctx context.Context,
		s *nemo.Session,
		message string,
		onReasoning, onContent, onSystem func(string),
		onToolStart func(callID, name, args string),
		onToolEnd func(callID, name, args string, ok bool, detail string),
	) error
}

func (f funcRunner) Run(
	ctx context.Context,
	s *nemo.Session,
	message string,
	onReasoning, onContent, onSystem func(string),
	onToolStart func(callID, name, args string),
	onToolEnd func(callID, name, args string, ok bool, detail string),
) error {
	return f.fn(ctx, s, message, onReasoning, onContent, onSystem, onToolStart, onToolEnd)
}

func collectEvents(t *testing.T, c *Client, until func(Event) bool) []Event {
	t.Helper()
	var out []Event
	deadline := time.After(5 * time.Second)
	for {
		for {
			ev, ok := c.pop()
			if !ok {
				break
			}
			out = append(out, ev)
			if until(ev) {
				return out
			}
		}
		select {
		case <-c.notify:
		case <-c.closeCh:
			t.Fatalf("client closed before expected event; got %d events", len(out))
		case <-deadline:
			t.Fatalf("timed out waiting for event; got %d events", len(out))
		}
	}
}

func waitTurnEnd(t *testing.T, c *Client, turnID string) ([]Event, TurnEndEvent) {
	t.Helper()
	var end TurnEndEvent
	evs := collectEvents(t, c, func(ev Event) bool {
		if ev.Type == "turnEnd" {
			te := ev.Payload.(TurnEndEvent)
			if te.Turn == turnID {
				end = te
				return true
			}
		}
		return false
	})
	return evs, end
}

func TestBrokerLifecycleSnapshotAndUsage(t *testing.T) {
	runNum := 0
	runner := funcRunner{fn: func(
		ctx context.Context, s *nemo.Session, msg string,
		onR, onC, onS func(string),
		onTS func(string, string, string),
		onTE func(string, string, string, bool, string),
	) error {
		runNum++
		if runNum == 1 {
			s.Messages = append(s.Messages, map[string]any{"role": "user", "content": msg})
			s.Usage.PromptTokens += 10
			s.Usage.CompletionTokens += 5
			s.Usage.Cost += 0.01
			onR("think1 ")
			onR("think2")
			onS("notice")
			onTS("call_0", "bash", `{"cmd":"false"}`)
			onTE("call_0", "bash", `{"cmd":"false"}`, false, "exit 1")
			onC("hel")
			onC("lo")
			s.Messages = append(s.Messages, map[string]any{"role": "assistant", "content": "hello"})
			return nil
		}
		// Second turn fails before LLM response (zero delta usage).
		s.Messages = append(s.Messages, map[string]any{"role": "user", "content": msg})
		return errors.New("upstream down")
	}}

	b, err := NewBroker(runner, BrokerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Shutdown(time.Second, 0)

	c, snap, _, err := b.Subscribe(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Unsubscribe(c)
	if snap == nil || snap.Version != ProtocolVersion || snap.Running || len(snap.Turns) != 0 || snap.FirstTurn != "" {
		t.Fatalf("unexpected initial snapshot: %+v", snap)
	}

	// Empty and whitespace prompts rejected.
	if _, err := b.StartTurn(context.Background(), "   \n\t "); !errors.Is(err, ErrEmptyPrompt) {
		t.Fatalf("want ErrEmptyPrompt, got %v", err)
	}

	t1, err := b.StartTurn(context.Background(), "hi")
	if err != nil {
		t.Fatal(err)
	}
	evs, end1 := waitTurnEnd(t, c, t1)
	if end1.Status != TurnOK || !end1.InContext || end1.Usage.PromptTokens != 10 || end1.SessionUsage.PromptTokens != 10 {
		t.Fatalf("unexpected turn1 end: %+v", end1)
	}

	// Verify consecutive reasoning/content share item IDs and system/tool get new ones.
	var rIDs, cIDs []string
	var sysID, toolStartID, toolEndID string
	for _, ev := range evs {
		switch ev.Type {
		case "reasoning":
			rIDs = append(rIDs, ev.Payload.(DeltaEvent).Item)
		case "content":
			cIDs = append(cIDs, ev.Payload.(DeltaEvent).Item)
		case "system":
			sysID = ev.Payload.(TextEvent).Item
		case "toolStart":
			toolStartID = ev.Payload.(ToolStartEvent).Item
		case "toolEnd":
			te := ev.Payload.(ToolEndEvent)
			toolEndID = te.Item
			if te.Status != ToolError {
				t.Fatalf("expected tool status error, got %s", te.Status)
			}
		}
	}
	if len(rIDs) != 2 || rIDs[0] != rIDs[1] {
		t.Fatalf("reasoning item IDs should match: %v", rIDs)
	}
	if len(cIDs) != 2 || cIDs[0] != cIDs[1] {
		t.Fatalf("content item IDs should match: %v", cIDs)
	}
	if sysID == "" || sysID == rIDs[0] || toolStartID == "" || toolStartID != toolEndID {
		t.Fatalf("unexpected item IDs: r=%v sys=%s tool=%s/%s c=%v", rIDs, sysID, toolStartID, toolEndID, cIDs)
	}

	// Turn 2 fails before LLM response -> zero delta usage, cumulative session usage kept, in_context=false.
	t2, err := b.StartTurn(context.Background(), "fail me")
	if err != nil {
		t.Fatal(err)
	}
	_, end2 := waitTurnEnd(t, c, t2)
	if end2.Status != TurnFailed || end2.InContext || end2.Usage.PromptTokens != 0 || end2.SessionUsage.PromptTokens != 10 {
		t.Fatalf("unexpected turn2 end: %+v", end2)
	}

	// Verify rollback cleared backing array entries beyond len(Messages).
	if len(b.session.Messages) != 2 {
		t.Fatalf("expected 2 session messages after rollback, got %d", len(b.session.Messages))
	}
	full := b.session.Messages[:cap(b.session.Messages)]
	for i := len(b.session.Messages); i < len(full); i++ {
		if full[i] != nil {
			t.Fatalf("rolled back slot %d was not cleared", i)
		}
	}

	// New client gets matching snapshot with both turns.
	c2, snap2, _, err := b.Subscribe(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Unsubscribe(c2)
	if len(snap2.Turns) != 2 || snap2.FirstTurn != t1 {
		t.Fatalf("unexpected snapshot: %+v", snap2)
	}
	if snap2.Turns[0].Items[0].Text != "think1 think2" || snap2.Turns[0].Items[2].Status != ToolError {
		t.Fatalf("unexpected turn0 items: %+v", snap2.Turns[0].Items)
	}
	if snap2.Turns[1].InContext == nil || *snap2.Turns[1].InContext || snap2.Turns[1].Usage == nil || snap2.Turns[1].SessionUsage == nil {
		t.Fatalf("unexpected turn1 snapshot metadata: %+v", snap2.Turns[1])
	}
}

func TestBrokerMidTurnSnapshotAndDuplicateCallID(t *testing.T) {
	tool1Started := make(chan struct{})
	releaseTool1 := make(chan struct{})
	runner := funcRunner{fn: func(
		ctx context.Context, s *nemo.Session, msg string,
		onR, onC, onS func(string),
		onTS func(string, string, string),
		onTE func(string, string, string, bool, string),
	) error {
		onTS("call_0", "read", `{"path":"a"}`)
		close(tool1Started)
		<-releaseTool1
		onTE("call_0", "read", `{"path":"a"}`, true, "file a")
		// Second batch reuses synthesized call_0.
		onTS("call_0", "read", `{"path":"b"}`)
		onTE("call_0", "read", `{"path":"b"}`, false, "missing b")
		onC("done")
		return nil
	}}

	b, err := NewBroker(runner, BrokerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Shutdown(time.Second, 0)

	c, _, _, _ := b.Subscribe(context.Background(), "")
	defer b.Unsubscribe(c)

	turnID, err := b.StartTurn(context.Background(), "work")
	if err != nil {
		t.Fatal(err)
	}
	<-tool1Started
	// Wait until toolStart event is processed by actor.
	collectEvents(t, c, func(ev Event) bool { return ev.Type == "toolStart" })

	// Snapshot mid-turn must show running tool with status="running".
	cMid, snapMid, _, err := b.Subscribe(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Unsubscribe(cMid)
	if !snapMid.Running || len(snapMid.Turns) != 1 || len(snapMid.Turns[0].Items) != 1 {
		t.Fatalf("unexpected mid-turn snapshot: %+v", snapMid)
	}
	it := snapMid.Turns[0].Items[0]
	if it.Status != ToolRunning || it.Detail != "" {
		t.Fatalf("expected running tool without detail, got %+v", it)
	}
	if snapMid.Turns[0].Usage != nil || snapMid.Turns[0].SessionUsage != nil || snapMid.Turns[0].InContext != nil {
		t.Fatalf("running turn must omit finished-only fields: %+v", snapMid.Turns[0])
	}

	close(releaseTool1)
	waitTurnEnd(t, c, turnID)

	cEnd, snapEnd, _, _ := b.Subscribe(context.Background(), "")
	defer b.Unsubscribe(cEnd)
	items := snapEnd.Turns[0].Items
	if len(items) != 3 {
		t.Fatalf("expected 3 items (tool1, tool2, content), got %+v", items)
	}
	if items[0].ID == items[1].ID || items[0].Status != ToolOK || items[0].Detail != "file a" {
		t.Fatalf("first tool clobbered: %+v", items[0])
	}
	if items[1].Status != ToolError || items[1].Detail != "missing b" {
		t.Fatalf("second tool wrong: %+v", items[1])
	}
}

func TestBrokerCancelRacesDeadlineAndLateCallbacks(t *testing.T) {
	t.Run("cancel blocking tool and idempotent second cancel", func(t *testing.T) {
		started := make(chan struct{})
		allowExit := make(chan struct{})
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			s.Messages = append(s.Messages, map[string]any{"role": "user", "content": msg})
			close(started)
			<-ctx.Done()
			<-allowExit
			// Simulate a late callback after returning by spawning a goroutine
			// that fires after Run returns.
			go func() {
				time.Sleep(20 * time.Millisecond)
				onC("late ghost chunk")
			}()
			return ctx.Err()
		}}
		b, _ := NewBroker(runner, BrokerOptions{})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		turnID, err := b.StartTurn(context.Background(), "block")
		if err != nil {
			t.Fatal(err)
		}
		<-started

		// Busy check.
		if _, err := b.StartTurn(context.Background(), "second"); !errors.Is(err, ErrBusy) {
			t.Fatalf("want ErrBusy, got %v", err)
		}
		// Wrong turn / wrong epoch rejected.
		if err := b.CancelTurn(context.Background(), "00000000000000000000000000000000:t1"); !errors.Is(err, ErrConflict) {
			t.Fatalf("want ErrConflict for wrong epoch, got %v", err)
		}
		// First cancel + duplicate cancel both succeed while turn is still active.
		if err := b.CancelTurn(context.Background(), turnID); err != nil {
			t.Fatalf("first cancel failed: %v", err)
		}
		if err := b.CancelTurn(context.Background(), turnID); err != nil {
			t.Fatalf("duplicate cancel should be idempotent, got %v", err)
		}
		close(allowExit)

		_, end := waitTurnEnd(t, c, turnID)
		if end.Status != TurnCancelled || end.InContext {
			t.Fatalf("want cancelled + !in_context, got %+v", end)
		}
		// Cancel after completion returns conflict.
		if err := b.CancelTurn(context.Background(), turnID); !errors.Is(err, ErrConflict) {
			t.Fatalf("want ErrConflict after completion, got %v", err)
		}

		// Wait past late callback and confirm no event emitted after turnEnd.
		time.Sleep(50 * time.Millisecond)
		if ev, ok := c.pop(); ok {
			t.Fatalf("unexpected late event after turnEnd: %+v", ev)
		}
	})

	t.Run("cancel racing with nil return stays ok", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			close(started)
			<-release
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		turnID, _ := b.StartTurn(context.Background(), "race")
		<-started
		_ = b.CancelTurn(context.Background(), turnID)
		close(release)
		_, end := waitTurnEnd(t, c, turnID)
		if end.Status != TurnOK || !end.InContext {
			t.Fatalf("nil return after cancel must remain ok + in_context, got %+v", end)
		}
	})

	t.Run("turn deadline fails and rolls back", func(t *testing.T) {
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			<-ctx.Done()
			return ctx.Err()
		}}
		b, _ := NewBroker(runner, BrokerOptions{TurnDeadline: 40 * time.Millisecond})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		turnID, _ := b.StartTurn(context.Background(), "slow")
		_, end := waitTurnEnd(t, c, turnID)
		if end.Status != TurnFailed || end.InContext {
			t.Fatalf("deadline expiry must be failed + !in_context, got %+v", end)
		}
	})
}

func TestBrokerCursorBoundariesAndAtomicReplay(t *testing.T) {
	runner := funcRunner{fn: func(
		ctx context.Context, s *nemo.Session, msg string,
		onR, onC, onS func(string),
		onTS func(string, string, string),
		onTE func(string, string, string, bool, string),
	) error {
		for i := 0; i < 6; i++ {
			onC(fmt.Sprintf("chunk-%d ", i))
		}
		return nil
	}}
	b, _ := NewBroker(runner, BrokerOptions{MaxReplayEvents: 5})
	defer b.Shutdown(time.Second, 0)

	c0, snap0, _, _ := b.Subscribe(context.Background(), "")
	defer b.Unsubscribe(c0)

	// Empty buffer: resumable only at head (0).
	cEmptyHead, snapEmptyHead, backEmpty, err := b.Subscribe(context.Background(), snap0.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Unsubscribe(cEmptyHead)
	if snapEmptyHead != nil || len(backEmpty) != 0 {
		t.Fatalf("cursor at head on empty buffer should replay nothing, got snap=%v back=%d", snapEmptyHead != nil, len(backEmpty))
	}

	turnID, _ := b.StartTurn(context.Background(), "go")
	evs, _ := waitTurnEnd(t, c0, turnID)
	head := evs[len(evs)-1].Seq // 8 events total (turnStart + 6 content + turnEnd)
	// Replay holds last 5 events: oldest = head - 4.
	oldest := head - 4

	cases := []struct {
		name       string
		cursor     string
		wantSnap   bool
		wantReplay int
	}{
		{"head", fmt.Sprintf("%s:%d", b.Epoch(), head), false, 0},
		{"oldest-1", fmt.Sprintf("%s:%d", b.Epoch(), oldest-1), false, 5},
		{"expired", fmt.Sprintf("%s:%d", b.Epoch(), oldest-2), true, 0},
		{"above-head", fmt.Sprintf("%s:%d", b.Epoch(), head+1), true, 0},
		{"malformed", "not-a-cursor", true, 0},
		{"wrong-epoch", "deadbeef:1", true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cl, sp, bl, err := b.Subscribe(context.Background(), tc.cursor)
			if err != nil {
				t.Fatal(err)
			}
			defer b.Unsubscribe(cl)
			if (sp != nil) != tc.wantSnap || len(bl) != tc.wantReplay {
				t.Fatalf("cursor=%q got snap=%v replay=%d; want snap=%v replay=%d",
					tc.cursor, sp != nil, len(bl), tc.wantSnap, tc.wantReplay)
			}
		})
	}
}

func TestBrokerTruncationTurnLimitsAndTrimOrdering(t *testing.T) {
	t.Run("system and error capped at 8 KiB including marker", func(t *testing.T) {
		big := strings.Repeat("a", MaxSystemBytes+500)
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			onS(big)
			return errors.New(big)
		}}
		b, _ := NewBroker(runner, BrokerOptions{})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id, _ := b.StartTurn(context.Background(), "caps")
		evs, end := waitTurnEnd(t, c, id)
		var sysText string
		for _, ev := range evs {
			if ev.Type == "system" {
				sysText = ev.Payload.(TextEvent).Text
			}
		}
		if len(sysText) > MaxSystemBytes || !strings.HasSuffix(sysText, TruncationMarker) {
			t.Fatalf("system cap failed: len=%d", len(sysText))
		}
		if len(end.Error) > MaxErrorBytes || !strings.HasSuffix(end.Error, TruncationMarker) {
			t.Fatalf("error cap failed: len=%d", len(end.Error))
		}
	})

	t.Run("content exact cap not truncated and over cap keeps marker inside cap", func(t *testing.T) {
		exact := strings.Repeat("x", MaxContentBytes)
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			if msg == "exact" {
				onC(exact[:MaxContentBytes-4])
				onC(exact[MaxContentBytes-4:])
			} else {
				onC(exact[:MaxContentBytes-4])
				onC("1234567890")
				onC("ignored-after-cap")
			}
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		t1, _ := b.StartTurn(context.Background(), "exact")
		waitTurnEnd(t, c, t1)
		t2, _ := b.StartTurn(context.Background(), "over")
		waitTurnEnd(t, c, t2)

		cSnap, snap, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(cSnap)
		if snap.Turns[0].Items[0].Truncated || len(snap.Turns[0].Items[0].Text) != MaxContentBytes {
			t.Fatalf("exact cap should not truncate: trunc=%v len=%d", snap.Turns[0].Items[0].Truncated, len(snap.Turns[0].Items[0].Text))
		}
		if !snap.Turns[1].Items[0].Truncated || len(snap.Turns[1].Items[0].Text) > MaxContentBytes || !strings.HasSuffix(snap.Turns[1].Items[0].Text, TruncationMarker) {
			t.Fatalf("over cap failed: trunc=%v len=%d", snap.Turns[1].Items[0].Truncated, len(snap.Turns[1].Items[0].Text))
		}
	})

	t.Run("turn cap mid-content completes open tool and suppresses later tools", func(t *testing.T) {
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			onTS("c1", "open_tool", `{}`)
			// Push turn bytes over small test limit using HTML-escaped '<' (6x cost).
			onC("start ")
			onC(strings.Repeat("<", 400))
			onC("dropped")
			// Tool started after cap should have no visible item.
			onTS("c2", "late_tool", `{}`)
			onTE("c2", "late_tool", `{}`, true, "late detail")
			// Earlier open tool must still close with OmittedDetailMarker.
			onTE("c1", "open_tool", `{}`, true, "huge detail")
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{MaxTurnBytes: 2000})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id, _ := b.StartTurn(context.Background(), "limit")
		evs, end := waitTurnEnd(t, c, id)
		if !end.Truncated {
			t.Fatalf("expected turn truncated=true")
		}
		var sawTruncDelta, sawNotice, sawLateTool bool
		for _, ev := range evs {
			switch ev.Type {
			case "content":
				if ev.Payload.(DeltaEvent).Truncated {
					sawTruncDelta = true
				}
			case "system":
				if ev.Payload.(TextEvent).Text == TurnTruncatedNotice {
					sawNotice = true
				}
			case "toolStart":
				if ev.Payload.(ToolStartEvent).Name == "late_tool" {
					sawLateTool = true
				}
			}
		}
		if !sawTruncDelta || !sawNotice || sawLateTool {
			t.Fatalf("sawTruncDelta=%v sawNotice=%v sawLateTool=%v", sawTruncDelta, sawNotice, sawLateTool)
		}

		cSnap, snap, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(cSnap)
		tool := snap.Turns[0].Items[0]
		if tool.Kind != KindTool || tool.Status != ToolOK || tool.Detail != OmittedDetailMarker || !tool.Truncated {
			t.Fatalf("open tool should be closed with omitted marker: %+v", tool)
		}
	})

	t.Run("trim emitted after turnStart when evicting only prior turn", func(t *testing.T) {
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			onC(strings.Repeat("z", 1200))
			return nil
		}}
		// MaxViewTurns=1 forces turn 2 acceptance to evict turn 1 (the only prior turn).
		b, _ := NewBroker(runner, BrokerOptions{MaxViewTurns: 1})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		t1, _ := b.StartTurn(context.Background(), "one")
		waitTurnEnd(t, c, t1)

		t2, _ := b.StartTurn(context.Background(), "two")
		evs, _ := waitTurnEnd(t, c, t2)
		if len(evs) < 2 || evs[0].Type != "turnStart" || evs[1].Type != "trim" {
			t.Fatalf("expected turnStart then trim, got %+v", evs[:min(3, len(evs))])
		}
		tr := evs[1].Payload.(TrimEvent)
		if tr.FirstTurn != t2 || tr.Omitted != 1 {
			t.Fatalf("unexpected trim event: %+v", tr)
		}
	})
}

func TestBrokerSlowClientOverflowAndShutdownDrain(t *testing.T) {
	t.Run("slow client overflows and closes without blocking broker", func(t *testing.T) {
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			for i := 0; i < 10; i++ {
				onC("delta ")
				time.Sleep(2 * time.Millisecond)
			}
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{MaxClientEvents: 3})
		defer b.Shutdown(time.Second, 0)

		slow, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(slow)
		fast, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(fast)

		fastDone := make(chan TurnEndEvent, 1)
		go func() {
			_, end := waitTurnEnd(t, fast, b.Epoch()+":t1")
			fastDone <- end
		}()

		id, _ := b.StartTurn(context.Background(), "burst")
		if id != b.Epoch()+":t1" {
			t.Fatalf("unexpected turn id %s", id)
		}
		select {
		case <-fastDone:
		case <-time.After(3 * time.Second):
			t.Fatal("fast client timed out")
		}

		select {
		case <-slow.closeCh:
		case <-time.After(time.Second):
			t.Fatal("slow client should have been closed on overflow")
		}
	})

	t.Run("shutdown cancels active turn, drains turnEnd, drops late callbacks", func(t *testing.T) {
		started := make(chan struct{})
		var lateSent sync.WaitGroup
		lateSent.Add(1)
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			close(started)
			<-ctx.Done()
			go func() {
				defer lateSent.Done()
				time.Sleep(80 * time.Millisecond)
				onC("after shutdown")
			}()
			return ctx.Err()
		}}
		b, _ := NewBroker(runner, BrokerOptions{})
		c, _, _, _ := b.Subscribe(context.Background(), "")

		id, _ := b.StartTurn(context.Background(), "shutdown-me")
		<-started

		done := make(chan struct{})
		go func() {
			b.Shutdown(time.Second, 40*time.Millisecond)
			close(done)
		}()

		_, end := waitTurnEnd(t, c, id)
		if end.Status != TurnCancelled || end.InContext {
			t.Fatalf("expected cancelled turnEnd on shutdown, got %+v", end)
		}
		<-done
		lateSent.Wait() // must not deadlock on closed actor inbox
	})

	t.Run("mid-turn session shrink rolls back cleanly and /compact runs via StartTurn", func(t *testing.T) {
		var call int
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			call++
			switch call {
			case 1:
				s.Messages = append(s.Messages,
					map[string]any{"role": "user", "content": "u1"},
					map[string]any{"role": "assistant", "content": "a1"},
					map[string]any{"role": "user", "content": "u2"},
					map[string]any{"role": "assistant", "content": "a2"},
				)
				onC("seeded")
				return nil
			case 2:
				// Simulate mid-turn compaction shrinking Messages, then failing.
				s.Messages = []map[string]any{{"role": "user", "content": "shrunk"}}
				return errors.New("boom after shrink")
			default:
				if msg != "/compact focus" {
					return fmt.Errorf("unexpected msg %q", msg)
				}
				onS("compacted 4 messages")
				return nil
			}
		}}
		b, _ := NewBroker(runner, BrokerOptions{})
		defer b.Shutdown(time.Second, 0)

		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id1, _ := b.StartTurn(context.Background(), "seed")
		_, end1 := waitTurnEnd(t, c, id1)
		if end1.Status != TurnOK || !end1.InContext {
			t.Fatalf("turn 1 = %+v", end1)
		}

		id2, _ := b.StartTurn(context.Background(), "shrink-and-fail")
		_, end2 := waitTurnEnd(t, c, id2)
		if end2.Status != TurnFailed || end2.InContext {
			t.Fatalf("turn 2 = %+v", end2)
		}
		if got := len(b.session.Messages); got != 4 {
			t.Fatalf("session length after shrink+rollback = %d, want 4", got)
		}

		id3, _ := b.StartTurn(context.Background(), "/compact focus")
		evs, end3 := waitTurnEnd(t, c, id3)
		if end3.Status != TurnOK {
			t.Fatalf("/compact turn = %+v", end3)
		}
		sawSys := false
		for _, ev := range evs {
			if ev.Type == "system" {
				if te, ok := ev.Payload.(TextEvent); ok && strings.Contains(te.Text, "compacted 4 messages") {
					sawSys = true
				}
			}
		}
		if !sawSys {
			t.Errorf("expected system event for /compact turn")
		}
	})
}

func TestBrokerDisplayLifecycleAndLimits(t *testing.T) {
	t.Run("display via nemo.WithDisplay closes open stream, truncates live and snapshot, ignores late", func(t *testing.T) {
		dir := t.TempDir()
		writeTool := nemo.NewWriteTool()
		bigDisplay := strings.Repeat("中", MaxDisplayBytes/3+100)
		var b *Broker
		var runCtx context.Context
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			runCtx = ctx
			onC("before")
			if _, err := writeTool.Handler(ctx, map[string]any{
				"path":    filepath.Join(dir, "small.txt"),
				"content": "hello display",
			}); err != nil {
				return err
			}
			onC("after")
			// Send an oversized > MaxDisplayBytes display payload via onDisplay.
			b.enqueueCallback(func() {
				if b.active != nil {
					b.onDisplay(b.active.id, bigDisplay)
				}
			})
			return nil
		}}

		var err error
		b, err = NewBroker(runner, BrokerOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Shutdown(time.Second, 0)

		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id, err := b.StartTurn(context.Background(), "show")
		if err != nil {
			t.Fatal(err)
		}
		evs, end := waitTurnEnd(t, c, id)
		if end.Status != TurnOK {
			t.Fatalf("turn end = %+v", end)
		}

		var contentIDs []string
		var displays []TextEvent
		for _, ev := range evs {
			switch ev.Type {
			case "content":
				contentIDs = append(contentIDs, ev.Payload.(DeltaEvent).Item)
			case "display":
				displays = append(displays, ev.Payload.(TextEvent))
			}
		}
		if len(contentIDs) != 2 || contentIDs[0] == contentIDs[1] {
			t.Fatalf("expected display to close open content stream and start new item: %v", contentIDs)
		}
		if len(displays) != 2 {
			t.Fatalf("expected 2 display events, got %d", len(displays))
		}
		if !strings.Contains(displays[0].Text, "hello display") || displays[0].Truncated {
			t.Fatalf("first display = %+v", displays[0])
		}
		if !displays[1].Truncated || len(displays[1].Text) > MaxDisplayBytes ||
			!strings.HasSuffix(displays[1].Text, TruncationMarker) || !utf8.ValidString(displays[1].Text) {
			t.Fatalf("second display live truncation wrong: trunc=%v len=%d valid=%v",
				displays[1].Truncated, len(displays[1].Text), utf8.ValidString(displays[1].Text))
		}

		// Snapshot matches live truncated flags and text.
		c2, snap, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c2)
		items := snap.Turns[0].Items
		if len(items) != 4 {
			t.Fatalf("expected 4 items, got %+v", items)
		}
		if items[1].Kind != KindDisplay || items[1].Text != displays[0].Text || items[1].Truncated {
			t.Fatalf("snapshot display[0] = %+v", items[1])
		}
		if items[3].Kind != KindDisplay || !items[3].Truncated || items[3].Text != displays[1].Text {
			t.Fatalf("snapshot display[1] mismatch with live: snap=%+v live=%+v", items[3], displays[1])
		}

		// Late display after turn end must be ignored (b.do barrier guarantees callback ran).
		_, _ = writeTool.Handler(runCtx, map[string]any{
			"path":    filepath.Join(dir, "late.txt"),
			"content": "late display",
		})
		_ = b.do(context.Background(), func() {})
		if ev, ok := c.pop(); ok {
			t.Fatalf("unexpected late event after turnEnd: %+v", ev)
		}
	})

	t.Run("display exceeding MaxTurnBytes and suppressed after turn truncation", func(t *testing.T) {
		var b *Broker
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			b.enqueueCallback(func() {
				if b.active != nil {
					b.onDisplay(b.active.id, strings.Repeat("d", 1500))
					b.onDisplay(b.active.id, "suppressed-after-truncation")
				}
			})
			return nil
		}}
		b, _ = NewBroker(runner, BrokerOptions{MaxTurnBytes: 1000})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id, _ := b.StartTurn(context.Background(), "big-display")
		evs, end := waitTurnEnd(t, c, id)
		if !end.Truncated {
			t.Fatal("expected turn truncated")
		}
		for _, ev := range evs {
			if ev.Type == "display" {
				t.Fatalf("display should not be emitted when exceeding MaxTurnBytes or after truncation: %+v", ev)
			}
		}
	})

	t.Run("display exceeding MaxTurnItems triggers turn truncation", func(t *testing.T) {
		dir := t.TempDir()
		writeTool := nemo.NewWriteTool()
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			onS("first")
			_, _ = writeTool.Handler(ctx, map[string]any{
				"path":    filepath.Join(dir, "d3.txt"),
				"content": "second-exceeds-items",
			})
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{MaxTurnItems: 1})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id, _ := b.StartTurn(context.Background(), "items")
		evs, end := waitTurnEnd(t, c, id)
		if !end.Truncated {
			t.Fatal("expected turn truncated when display exceeds MaxTurnItems")
		}
		sawNotice := false
		for _, ev := range evs {
			if ev.Type == "display" {
				t.Fatalf("unexpected display event: %+v", ev)
			}
			if ev.Type == "system" && ev.Payload.(TextEvent).Text == TurnTruncatedNotice {
				sawNotice = true
			}
		}
		if !sawNotice {
			t.Fatal("expected TurnTruncatedNotice")
		}
	})
}

func TestBrokerTruncationAndBudgetCaps(t *testing.T) {
	t.Run("MaxPromptBytes truncates view while runner receives full prompt", func(t *testing.T) {
		fullPrompt := strings.Repeat("p", MaxPromptBytes+500)
		var gotPrompt string
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			gotPrompt = msg
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id, err := b.StartTurn(context.Background(), fullPrompt)
		if err != nil {
			t.Fatal(err)
		}
		evs, _ := waitTurnEnd(t, c, id)
		if gotPrompt != fullPrompt {
			t.Fatalf("runner got prompt len %d, want full %d", len(gotPrompt), len(fullPrompt))
		}
		ts := evs[0].Payload.(TurnStartEvent)
		if len(ts.Prompt) > MaxPromptBytes || !strings.HasSuffix(ts.Prompt, TruncationMarker) {
			t.Fatalf("view prompt not truncated properly: len=%d", len(ts.Prompt))
		}
		c2, snap, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c2)
		if snap.Turns[0].Prompt != ts.Prompt {
			t.Fatalf("snapshot prompt != live turnStart prompt")
		}
	})

	t.Run("MaxReasoningBytes, MaxSystemBytes, MaxToolArgsBytes, MaxToolDetailBytes live == snapshot truncated", func(t *testing.T) {
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			onR(strings.Repeat("r", MaxReasoningBytes+50))
			onR("dropped-after-cap")
			onS(strings.Repeat("s", MaxSystemBytes+50))
			onTS("c1", "big_args", strings.Repeat("a", MaxToolArgsBytes+50))
			onTE("c1", "big_args", "", true, "small detail")
			onTS("c2", "big_detail", `{}`)
			onTE("c2", "big_detail", `{}`, true, strings.Repeat("d", MaxToolDetailBytes+50))
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id, _ := b.StartTurn(context.Background(), "caps")
		evs, _ := waitTurnEnd(t, c, id)

		var sawReasonTrunc, sawSysTrunc, sawArgsTrunc, sawArgsEndTrunc, sawDetailStartTrunc, sawDetailEndTrunc bool
		for _, ev := range evs {
			switch ev.Type {
			case "reasoning":
				if ev.Payload.(DeltaEvent).Truncated {
					sawReasonTrunc = true
				}
			case "system":
				if ev.Payload.(TextEvent).Truncated {
					sawSysTrunc = true
				}
			case "toolStart":
				p := ev.Payload.(ToolStartEvent)
				if p.CallID == "c1" {
					sawArgsTrunc = p.Truncated
					if len(p.Args) > MaxToolArgsBytes || !strings.HasSuffix(p.Args, TruncationMarker) {
						t.Fatalf("args cap violated: len=%d", len(p.Args))
					}
				}
				if p.CallID == "c2" {
					sawDetailStartTrunc = p.Truncated
				}
			case "toolEnd":
				p := ev.Payload.(ToolEndEvent)
				if p.CallID == "c1" {
					sawArgsEndTrunc = p.Truncated
				}
				if p.CallID == "c2" {
					sawDetailEndTrunc = p.Truncated
					if len(p.Detail) > MaxToolDetailBytes || !strings.HasSuffix(p.Detail, TruncationMarker) {
						t.Fatalf("detail cap violated: len=%d", len(p.Detail))
					}
				}
			}
		}
		if !sawReasonTrunc || !sawSysTrunc || !sawArgsTrunc || !sawArgsEndTrunc || sawDetailStartTrunc || !sawDetailEndTrunc {
			t.Fatalf("live truncated flags wrong: reason=%v sys=%v argsStart=%v argsEnd=%v detailStart=%v detailEnd=%v",
				sawReasonTrunc, sawSysTrunc, sawArgsTrunc, sawArgsEndTrunc, sawDetailStartTrunc, sawDetailEndTrunc)
		}

		c2, snap, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c2)
		for i, it := range snap.Turns[0].Items {
			if !it.Truncated {
				t.Fatalf("snapshot item %d (%s) expected Truncated=true: %+v", i, it.Kind, it)
			}
		}
	})

	t.Run("MaxTurnItems across onDelta, onSingleTextItem, onToolStart including suppressed toolEnd", func(t *testing.T) {
		for _, kind := range []string{"delta", "system", "tool"} {
			t.Run(kind, func(t *testing.T) {
				runner := funcRunner{fn: func(
					ctx context.Context, s *nemo.Session, msg string,
					onR, onC, onS func(string),
					onTS func(string, string, string),
					onTE func(string, string, string, bool, string),
				) error {
					onC("item-1")
					switch kind {
					case "delta":
						onR("item-2-over-limit")
					case "system":
						onS("item-2-over-limit")
					case "tool":
						onTS("sup1", "tool_over", `{}`)
						onTE("sup1", "tool_over", `{}`, true, "should be dropped")
					}
					return nil
				}}
				b, _ := NewBroker(runner, BrokerOptions{MaxTurnItems: 1})
				defer b.Shutdown(time.Second, 0)
				c, _, _, _ := b.Subscribe(context.Background(), "")
				defer b.Unsubscribe(c)

				id, _ := b.StartTurn(context.Background(), "limit-"+kind)
				evs, end := waitTurnEnd(t, c, id)
				if !end.Truncated {
					t.Fatalf("%s: expected turn truncated", kind)
				}
				for _, ev := range evs {
					if ev.Type == "toolStart" || ev.Type == "toolEnd" || ev.Type == "reasoning" {
						t.Fatalf("%s: suppressed event leaked: %+v", kind, ev)
					}
				}
			})
		}
	})

	t.Run("onToolEnd triggers turn truncation when detail exceeds MaxTurnBytes", func(t *testing.T) {
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			onTS("c1", "runner", `{}`)
			onTE("c1", "runner", `{}`, true, strings.Repeat("x", 1500))
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{MaxTurnBytes: 1000})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id, _ := b.StartTurn(context.Background(), "toolend-trunc")
		evs, end := waitTurnEnd(t, c, id)
		if !end.Truncated {
			t.Fatal("expected turn truncated on large toolEnd detail")
		}
		var sawNotice bool
		var te ToolEndEvent
		for _, ev := range evs {
			if ev.Type == "system" && ev.Payload.(TextEvent).Text == TurnTruncatedNotice {
				sawNotice = true
			}
			if ev.Type == "toolEnd" {
				te = ev.Payload.(ToolEndEvent)
			}
		}
		if !sawNotice || te.Detail != OmittedDetailMarker || !te.Truncated {
			t.Fatalf("unexpected toolEnd truncation: notice=%v te=%+v", sawNotice, te)
		}
		c2, snap, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c2)
		if snap.Turns[0].Items[0].Detail != OmittedDetailMarker || !snap.Turns[0].Items[0].Truncated {
			t.Fatalf("snapshot tool item mismatch: %+v", snap.Turns[0].Items[0])
		}
	})

	t.Run("onDelta multi-byte UTF-8 across streamHold, mid-turn snapshot, and closeOpenStream flush", func(t *testing.T) {
		inHold := make(chan struct{})
		release := make(chan struct{})
		// Build prefix ending just before safeLimit so a 4-byte emoji straddles safeLimit into streamHold.
		safeLimit := MaxContentBytes - len(TruncationMarker)
		prefix := strings.Repeat("a", safeLimit-2)
		tail := "🚀中" // 4 + 3 = 7 bytes; total = safeLimit + 5 <= MaxContentBytes (since len(TruncationMarker)==12)
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			onC(prefix)
			onC(tail)
			close(inHold)
			<-release
			// Closing stream via onSystem flushes streamHold.
			onS("done")
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id, _ := b.StartTurn(context.Background(), "utf8-hold")
		<-inHold
		// Wait until first delta is delivered; second delta entered streamHold without emitting.
		firstEvs := collectEvents(t, c, func(ev Event) bool { return ev.Type == "content" })

		cMid, snapMid, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(cMid)
		midText := snapMid.Turns[0].Items[0].Text
		if !utf8.ValidString(midText) || midText != prefix {
			t.Fatalf("mid-turn snapshot during streamHold wrong: valid=%v len=%d want=%d",
				utf8.ValidString(midText), len(midText), len(prefix))
		}

		close(release)
		restEvs, _ := waitTurnEnd(t, c, id)
		var liveContent strings.Builder
		for _, ev := range append(firstEvs, restEvs...) {
			if ev.Type == "content" {
				d := ev.Payload.(DeltaEvent)
				if !utf8.ValidString(d.Delta) {
					t.Fatalf("invalid UTF-8 delta emitted: %x", d.Delta)
				}
				liveContent.WriteString(d.Delta)
			}
		}
		if liveContent.String() != prefix+tail {
			t.Fatalf("live content len=%d != expected %d", liveContent.Len(), len(prefix+tail))
		}
		cEnd, snapEnd, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(cEnd)
		if snapEnd.Turns[0].Items[0].Text != prefix+tail || snapEnd.Turns[0].Items[0].Truncated {
			t.Fatalf("final snapshot mismatch: len=%d trunc=%v",
				len(snapEnd.Turns[0].Items[0].Text), snapEnd.Turns[0].Items[0].Truncated)
		}
	})

	t.Run("closeOpenStream flushing streamHold exceeding MaxTurnBytes triggers turn truncation", func(t *testing.T) {
		safeLimit := MaxContentBytes - len(TruncationMarker)
		// Compute exact turn budget so prefix fits, streamHold ("<<<<<<<<") exceeds MaxTurnBytes on flush!
		// turnBaseOverhead(384) + len(turnID)(35) + len("h")(1) + itemBaseOverhead(160) + len("i1")(2) + safeLimit
		// streamHold = "<<<<<<<<" (8 bytes, jsonStringCost = 48).
		// Make MaxTurnBytes = estBytesAfterPrefix + 10 so flush fails!
		prefix := strings.Repeat("a", safeLimit)
		holdChunk := "<<<<<<<<" // 8 bytes <= len(TruncationMarker)=12, json cost = 48
		// Approximate base overhead: 384 + 35 + 1 + 160 + 2 = 582.
		// Give 20 bytes headroom over prefix so prefix succeeds, but 48-byte hold flush exceeds budget.
		turnBudget := 582 + safeLimit + 20

		for _, trigger := range []string{"turnEnd", "delta", "system", "tool"} {
			t.Run(trigger, func(t *testing.T) {
				runner := funcRunner{fn: func(
					ctx context.Context, s *nemo.Session, msg string,
					onR, onC, onS func(string),
					onTS func(string, string, string),
					onTE func(string, string, string, bool, string),
				) error {
					onC(prefix)
					onC(holdChunk)
					switch trigger {
					case "delta":
						onR("should-be-suppressed")
					case "system":
						onS("should-be-suppressed")
					case "tool":
						onTS("c1", "should-be-suppressed", `{}`)
						onTE("c1", "should-be-suppressed", `{}`, true, "dropped")
					}
					return nil
				}}
				b, _ := NewBroker(runner, BrokerOptions{MaxTurnBytes: turnBudget})
				defer b.Shutdown(time.Second, 0)
				c, _, _, _ := b.Subscribe(context.Background(), "")
				defer b.Unsubscribe(c)

				id, _ := b.StartTurn(context.Background(), "h")
				evs, end := waitTurnEnd(t, c, id)
				if !end.Truncated {
					t.Fatalf("%s: expected turn truncated when streamHold flush exceeds MaxTurnBytes", trigger)
				}
				var sawTruncDelta, sawNotice bool
				for _, ev := range evs {
					switch ev.Type {
					case "content":
						d := ev.Payload.(DeltaEvent)
						if d.Truncated && d.Delta == TruncationMarker {
							sawTruncDelta = true
						}
					case "system":
						if ev.Payload.(TextEvent).Text == TurnTruncatedNotice {
							sawNotice = true
						} else {
							t.Fatalf("%s: unexpected system item after truncation: %+v", trigger, ev.Payload)
						}
					case "reasoning", "toolStart", "toolEnd":
						t.Fatalf("%s: suppressed event leaked after streamHold truncation: %+v", trigger, ev)
					}
				}
				if !sawTruncDelta || !sawNotice {
					t.Fatalf("%s: sawTruncDelta=%v sawNotice=%v", trigger, sawTruncDelta, sawNotice)
				}
				c2, snap, _, _ := b.Subscribe(context.Background(), "")
				defer b.Unsubscribe(c2)
				it := snap.Turns[0].Items[0]
				if !it.Truncated || !strings.HasSuffix(it.Text, TruncationMarker) {
					t.Fatalf("%s: snapshot item not marked truncated: trunc=%v", trigger, it.Truncated)
				}
			})
		}
	})

	t.Run("new item header cost exceeding MaxTurnBytes triggers turn truncation", func(t *testing.T) {
		for _, kind := range []string{"delta", "system", "tool"} {
			t.Run(kind, func(t *testing.T) {
				runner := funcRunner{fn: func(
					ctx context.Context, s *nemo.Session, msg string,
					onR, onC, onS func(string),
					onTS func(string, string, string),
					onTE func(string, string, string, bool, string),
				) error {
					switch kind {
					case "delta":
						onC("a")
					case "system":
						onS("a")
					case "tool":
						onTS("c1", "t", `{}`)
						onTE("c1", "t", `{}`, true, "ok")
					}
					return nil
				}}
				// Smaller than turnBaseOverhead(384) + itemBaseOverhead(160).
				b, _ := NewBroker(runner, BrokerOptions{MaxTurnBytes: 450})
				defer b.Shutdown(time.Second, 0)
				c, _, _, _ := b.Subscribe(context.Background(), "")
				defer b.Unsubscribe(c)

				id, _ := b.StartTurn(context.Background(), "p")
				evs, end := waitTurnEnd(t, c, id)
				if !end.Truncated {
					t.Fatalf("%s: expected turn truncated on header cost", kind)
				}
				sawNotice := false
				for _, ev := range evs {
					if ev.Type == "system" && ev.Payload.(TextEvent).Text == TurnTruncatedNotice {
						sawNotice = true
					}
				}
				if !sawNotice {
					t.Fatalf("%s: missing TurnTruncatedNotice", kind)
				}
			})
		}
	})
}

func TestBrokerViewBytesEvictionAndActiveTurnProtection(t *testing.T) {
	t.Run("eviction by MaxViewBytes and multi-turn single trim", func(t *testing.T) {
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			if msg == "big" {
				onC(strings.Repeat("b", 4000))
			} else {
				onC("small")
			}
			return nil
		}}
		// Each small turn costs ~384+35+5+160+2+5+1024 ≈ 1615 bytes.
		// 3 small turns ≈ 4845 bytes. MaxViewBytes=5500 fits 3 small turns,
		// then a big turn (~5610 bytes) forces eviction of all 3 in ONE trim!
		b, _ := NewBroker(runner, BrokerOptions{MaxViewTurns: 100, MaxViewBytes: 5500})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		for i := 0; i < 3; i++ {
			id, _ := b.StartTurn(context.Background(), fmt.Sprintf("s%d", i))
			waitTurnEnd(t, c, id)
		}

		bigID, _ := b.StartTurn(context.Background(), "big")
		evs, _ := waitTurnEnd(t, c, bigID)
		var trims []TrimEvent
		for _, ev := range evs {
			if ev.Type == "trim" {
				trims = append(trims, ev.Payload.(TrimEvent))
			}
		}
		if len(trims) == 0 {
			t.Fatal("expected trim events driven by MaxViewBytes")
		}
		lastTrim := trims[len(trims)-1]
		if lastTrim.Omitted != 3 || lastTrim.FirstTurn != bigID {
			t.Fatalf("expected all 3 prior turns omitted and FirstTurn=%s, got %+v", bigID, trims)
		}
		// Verify multi-turn eviction happened in a single trim when big content arrived.
		multiEvict := false
		prevOmitted := 0
		for _, tr := range trims {
			if tr.Omitted-prevOmitted >= 2 {
				multiEvict = true
			}
			prevOmitted = tr.Omitted
		}
		if !multiEvict {
			t.Fatalf("expected multi-turn single trim event, got %+v", trims)
		}
	})

	t.Run("active running turn never evicted even if exceeding MaxViewBytes", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			onC(strings.Repeat("a", 5000))
			close(started)
			<-release
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{MaxViewBytes: 100})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id, _ := b.StartTurn(context.Background(), "huge-active")
		<-started
		collectEvents(t, c, func(ev Event) bool { return ev.Type == "content" })

		cMid, snap, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(cMid)
		if !snap.Running || len(snap.Turns) != 1 || snap.Turns[0].ID != id || snap.Omitted != 0 {
			t.Fatalf("active turn should never be evicted: %+v", snap)
		}
		close(release)
		waitTurnEnd(t, c, id)
	})
}

func TestBrokerReplayBytesAndCursorEdgeCases(t *testing.T) {
	t.Run("MaxReplayBytes eviction and single oversized event drains replay to nil", func(t *testing.T) {
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			if msg == "small" {
				for i := 0; i < 4; i++ {
					onC(strings.Repeat("a", 150))
				}
			} else {
				onC(strings.Repeat("b", 2000))
			}
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{MaxReplayEvents: 100, MaxReplayBytes: 700})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		t1, _ := b.StartTurn(context.Background(), "small")
		evs1, _ := waitTurnEnd(t, c, t1)
		// Early cursor evicted by MaxReplayBytes -> snapshot.
		cl1, sp1, _, _ := b.Subscribe(context.Background(), evs1[0].ID)
		b.Unsubscribe(cl1)
		if sp1 == nil {
			t.Fatal("expected evicted early cursor to fall back to snapshot")
		}
		// Recent cursor replays.
		recent := evs1[len(evs1)-2].ID
		cl2, sp2, bl2, _ := b.Subscribe(context.Background(), recent)
		b.Unsubscribe(cl2)
		if sp2 != nil || len(bl2) != 1 {
			t.Fatalf("expected recent cursor to replay 1 event, got snap=%v bl=%d", sp2 != nil, len(bl2))
		}

		// Oversized event drains replay to nil; Wait until big delta is processed,
		// before turnEnd repopulates replay, OR use MaxReplayBytes smaller than turnEnd!
		b2, _ := NewBroker(runner, BrokerOptions{MaxReplayEvents: 100, MaxReplayBytes: 50})
		defer b2.Shutdown(time.Second, 0)
		c2, _, _, _ := b2.Subscribe(context.Background(), "")
		defer b2.Unsubscribe(c2)
		t2, _ := b2.StartTurn(context.Background(), "oversize")
		evs2, _ := waitTurnEnd(t, c2, t2)
		head := evs2[len(evs2)-1].Seq

		// Replay is nil because every event EstBytes > 50.
		// seq < head falls back to snapshot; seq == head resumes with empty backlog.
		clOld, spOld, _, _ := b2.Subscribe(context.Background(), fmt.Sprintf("%s:%d", b2.Epoch(), head-1))
		b2.Unsubscribe(clOld)
		if spOld == nil {
			t.Fatal("empty replay with seq < b.seq must fall back to snapshot")
		}
		clHead, spHead, blHead, _ := b2.Subscribe(context.Background(), fmt.Sprintf("%s:%d", b2.Epoch(), head))
		b2.Unsubscribe(clHead)
		if spHead != nil || len(blHead) != 0 {
			t.Fatalf("empty replay with seq == b.seq should resume empty, got snap=%v bl=%d", spHead != nil, len(blHead))
		}
	})

	t.Run("replay backing array shrinks and malformed cursors fall back to snapshot", func(t *testing.T) {
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			for i := 0; i < 20; i++ {
				onC("x")
			}
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{MaxReplayEvents: 3})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id, _ := b.StartTurn(context.Background(), "shrink")
		evs, _ := waitTurnEnd(t, c, id)
		// Check backing array capacity stayed bounded via actor.
		var replayLen, replayCap int
		_ = b.do(context.Background(), func() {
			replayLen = len(b.replay)
			replayCap = cap(b.replay)
		})
		if replayLen != 3 || replayCap > 2*3 {
			t.Fatalf("expected replay len=3 cap<=6 after shrink, got len=%d cap=%d", replayLen, replayCap)
		}

		// Malformed cursors all fall back to snapshot.
		malformed := []string{
			"",
			b.Epoch() + ":",
			":-1",
			b.Epoch() + ":-1",
			b.Epoch() + ":abc",
			b.Epoch() + ":1:2",
			":1",
			fmt.Sprintf("%s:%d", b.Epoch(), evs[len(evs)-1].Seq+100),
		}
		for _, cur := range malformed {
			cl, sp, bl, err := b.Subscribe(context.Background(), cur)
			if err != nil {
				t.Fatalf("cursor %q err: %v", cur, err)
			}
			b.Unsubscribe(cl)
			if sp == nil || len(bl) != 0 {
				t.Fatalf("malformed cursor %q should return snapshot, got snap=%v bl=%d", cur, sp != nil, len(bl))
			}
		}
	})
}

func TestBrokerConcurrencyAndLifecycleEdgeCases(t *testing.T) {
	t.Run("MaxClientBytes overflow closes slow client", func(t *testing.T) {
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			onC(strings.Repeat("x", 500))
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{MaxClientBytes: 300, MaxClientEvents: 100})
		defer b.Shutdown(time.Second, 0)

		slow, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(slow)

		_, _ = b.StartTurn(context.Background(), "big")
		select {
		case <-slow.closeCh:
		case <-time.After(2 * time.Second):
			t.Fatal("slow client should close on MaxClientBytes overflow")
		}
	})

	t.Run("concurrent StartTurn race allows exactly one", func(t *testing.T) {
		release := make(chan struct{})
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			<-release
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{})
		defer b.Shutdown(time.Second, 0)

		const n = 12
		var wg sync.WaitGroup
		var mu sync.Mutex
		wins, busy := 0, 0
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				_, err := b.StartTurn(context.Background(), fmt.Sprintf("p%d", i))
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					wins++
				} else if errors.Is(err, ErrBusy) {
					busy++
				} else {
					t.Errorf("unexpected error: %v", err)
				}
			}(i)
		}
		wg.Wait()
		close(release)
		if wins != 1 || busy != n-1 {
			t.Fatalf("concurrent StartTurn: wins=%d busy=%d, want 1 and %d", wins, busy, n-1)
		}
	})

	t.Run("pre-cancelled ctx and post-shutdown calls and unsubscribe edge cases", func(t *testing.T) {
		b, _ := NewBroker(funcRunner{fn: func(
			context.Context, *nemo.Session, string,
			func(string), func(string), func(string),
			func(string, string, string),
			func(string, string, string, bool, string),
		) error {
			return nil
		}}, BrokerOptions{})

		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := b.StartTurn(cancelled, "hi"); !errors.Is(err, context.Canceled) {
			t.Fatalf("StartTurn cancelled: got %v", err)
		}
		if err := b.CancelTurn(cancelled, "t1"); !errors.Is(err, context.Canceled) {
			t.Fatalf("CancelTurn cancelled: got %v", err)
		}
		if _, _, _, err := b.Subscribe(cancelled, ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("Subscribe cancelled: got %v", err)
		}

		// Unsubscribe(nil) and double Unsubscribe are safe.
		b.Unsubscribe(nil)
		c, _, _, err := b.Subscribe(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		b.Unsubscribe(c)
		b.Unsubscribe(c)

		// Idle shutdown + double shutdown.
		b.Shutdown(time.Second, 0)
		b.Shutdown(time.Second, 0)

		if _, err := b.StartTurn(context.Background(), "after"); !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("StartTurn after shutdown: got %v, want ErrShuttingDown", err)
		}
		if err := b.CancelTurn(context.Background(), "t1"); !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("CancelTurn after shutdown: got %v, want ErrShuttingDown", err)
		}
		if _, _, _, err := b.Subscribe(context.Background(), ""); !errors.Is(err, ErrShuttingDown) {
			t.Fatalf("Subscribe after shutdown: got %v, want ErrShuttingDown", err)
		}
	})

	t.Run("Shutdown exceeding grace with uncooperative runner", func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		runnerDone := make(chan struct{})
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			close(started)
			<-release // deliberately ignores ctx.Done()
			onC("too late")
			close(runnerDone)
			return nil
		}}
		b, _ := NewBroker(runner, BrokerOptions{})
		c, _, _, _ := b.Subscribe(context.Background(), "")
		_, _ = b.StartTurn(context.Background(), "hang")
		<-started

		start := time.Now()
		b.Shutdown(40*time.Millisecond, 20*time.Millisecond)
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("Shutdown took too long (%v) for 40ms grace", elapsed)
		}
		select {
		case <-c.closeCh:
		default:
			t.Fatal("client should be closed after Shutdown")
		}
		// Release runner after shutdown; must not block or panic.
		close(release)
		select {
		case <-runnerDone:
		case <-time.After(time.Second):
			t.Fatal("uncooperative runner blocked after Shutdown")
		}
	})

	t.Run("parallel tools out-of-order, duplicate callID FIFO, unmatched toolEnd, empty delta, alternating streams, failed open tool", func(t *testing.T) {
		turn := 0
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			turn++
			if turn == 1 {
				// Empty deltas ignored.
				onR("")
				onC("")
				// Alternating reasoning -> content -> reasoning creates 3 items.
				onR("r1")
				onC("c1")
				onR("r2")
				// Out-of-order parallel tools + duplicate (callID, name) FIFO.
				onTS("p1", "toolA", `{"n":1}`)
				onTS("p2", "toolB", `{"n":2}`)
				onTS("dup", "same", `{"seq":1}`)
				onTS("dup", "same", `{"seq":2}`)
				onTE("p2", "toolB", "", true, "res-p2")
				onTE("p1", "toolA", "", false, "res-p1")
				onTE("dup", "same", "", true, "res-dup-1")
				onTE("dup", "same", "", false, "res-dup-2")
				// Unmatched toolEnd safely ignored.
				onTE("ghost", "unknown", "", true, "ignored")
				return nil
			}
			// Turn 2 fails while a tool is still running.
			onTS("open1", "bash", `{"cmd":"sleep"}`)
			return errors.New("tool crashed mid-flight")
		}}
		b, _ := NewBroker(runner, BrokerOptions{})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		t1, _ := b.StartTurn(context.Background(), "complex")
		waitTurnEnd(t, c, t1)

		t2, _ := b.StartTurn(context.Background(), "fail-open-tool")
		_, end2 := waitTurnEnd(t, c, t2)
		if end2.Status != TurnFailed || end2.InContext {
			t.Fatalf("turn2 end = %+v", end2)
		}

		c2, snap, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c2)

		items1 := snap.Turns[0].Items
		if len(items1) != 7 {
			t.Fatalf("expected 7 items in turn 1 (3 streams + 4 tools), got %d: %+v", len(items1), items1)
		}
		if items1[0].Kind != KindReasoning || items1[0].Text != "r1" ||
			items1[1].Kind != KindContent || items1[1].Text != "c1" ||
			items1[2].Kind != KindReasoning || items1[2].Text != "r2" ||
			items1[0].ID == items1[2].ID {
			t.Fatalf("alternating streams wrong: %+v", items1[:3])
		}
		if items1[3].CallID != "p1" || items1[3].Status != ToolError || items1[3].Detail != "res-p1" ||
			items1[4].CallID != "p2" || items1[4].Status != ToolOK || items1[4].Detail != "res-p2" ||
			items1[5].CallID != "dup" || items1[5].Status != ToolOK || items1[5].Detail != "res-dup-1" ||
			items1[6].CallID != "dup" || items1[6].Status != ToolError || items1[6].Detail != "res-dup-2" {
			t.Fatalf("parallel/duplicate tool matching wrong: %+v", items1[3:])
		}

		items2 := snap.Turns[1].Items
		if len(items2) != 1 || items2[0].Kind != KindTool || items2[0].Status != ToolRunning {
			t.Fatalf("expected open tool to remain running on failed turn, got %+v", items2)
		}
	})

	t.Run("re-entrant triggerTurnTruncation via closeOpenStream emits single notice", func(t *testing.T) {
		var b *Broker
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			onC("hi")
			// Simulate open stream with held tail exceeding maxTurnBytes when
			// triggerTurnTruncation(act, false) runs (e.g. item-cap or tool-end path).
			b.enqueueCallback(func() {
				if b.active != nil {
					b.active.rec.streamHold = "held-tail"
					b.active.rec.estBytes = b.maxTurnBytes
					b.triggerTurnTruncation(b.active, false)
				}
			})
			return nil
		}}
		b, _ = NewBroker(runner, BrokerOptions{MaxTurnBytes: 2048})
		defer b.Shutdown(time.Second, 0)
		c, _, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c)

		id, err := b.StartTurn(context.Background(), "reenter")
		if err != nil {
			t.Fatal(err)
		}
		evs, end := waitTurnEnd(t, c, id)
		if !end.Truncated {
			t.Fatalf("expected truncated turn, got %+v", end)
		}
		notices := 0
		for _, ev := range evs {
			if ev.Type == "system" && ev.Payload.(TextEvent).Text == TurnTruncatedNotice {
				notices++
			}
		}
		if notices != 1 {
			t.Fatalf("expected exactly 1 TurnTruncatedNotice SSE event, got %d", notices)
		}
		c2, snap, _, _ := b.Subscribe(context.Background(), "")
		defer b.Unsubscribe(c2)
		snapNotices := 0
		for _, it := range snap.Turns[0].Items {
			if it.Kind == KindSystem && it.Text == TurnTruncatedNotice {
				snapNotices++
			}
		}
		if snapNotices != 1 {
			t.Fatalf("expected exactly 1 TurnTruncatedNotice item in snapshot, got %d: %+v", snapNotices, snap.Turns[0].Items)
		}
	})
}
