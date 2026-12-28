package remote

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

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
		runner := funcRunner{fn: func(
			ctx context.Context, s *nemo.Session, msg string,
			onR, onC, onS func(string),
			onTS func(string, string, string),
			onTE func(string, string, string, bool, string),
		) error {
			s.Messages = append(s.Messages, map[string]any{"role": "user", "content": msg})
			close(started)
			<-ctx.Done()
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
		// First cancel + duplicate cancel both succeed.
		if err := b.CancelTurn(context.Background(), turnID); err != nil {
			t.Fatalf("first cancel failed: %v", err)
		}
		if err := b.CancelTurn(context.Background(), turnID); err != nil {
			t.Fatalf("duplicate cancel should be idempotent, got %v", err)
		}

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
			onTE("c2", "late_tool", `{}` , true, "late detail")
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
