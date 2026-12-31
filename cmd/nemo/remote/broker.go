package remote

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"nemo"
)

// Sentinel errors returned by Broker operations.
var (
	ErrEmptyPrompt  = errors.New("prompt is empty")
	ErrBusy         = errors.New("a turn is already running")
	ErrConflict     = errors.New("turn is not active")
	ErrStreamLimit  = errors.New("stream limit reached")
	ErrShuttingDown = errors.New("server is shutting down")
)

// Runner executes one agent turn. *nemo.Agent implements Runner directly.
type Runner interface {
	Run(
		ctx context.Context,
		s *nemo.Session,
		message string,
		onReasoning, onContent, onSystem func(string),
		onToolStart func(callID, name, args string),
		onToolEnd func(callID, name, args string, ok bool, detail string),
	) error
}

// BrokerOptions allows tests to override operational timeouts or limits.
// Zero values use the protocol defaults.
type BrokerOptions struct {
	TurnDeadline               time.Duration
	MaxStreams                 int
	MaxTurnBytes               int
	MaxTurnItems               int
	MaxViewTurns               int
	MaxViewBytes               int
	MaxReplayBytes             int
	MaxReplayEvents            int
	MaxClientBytes             int
	MaxClientEvents            int
	MaxAttachmentBytes         int
	MaxImageAttachmentBytes    int
	MaxPendingAttachments      int
	MaxPendingAttachmentBytes  int
	MaxRetainedAttachmentBytes int
	MaxTurnAttachments         int
	AttachmentTTL              time.Duration
}

// Broker owns the single-session turn lifecycle, bounded view, replay buffer
// and SSE subscriptions via one actor goroutine. Only the active turn
// goroutine touches the underlying nemo.Session.
type Broker struct {
	runner      Runner
	session     *nemo.Session
	epoch       string
	attachments *attachmentStore

	turnDeadline    time.Duration
	maxStreams      int
	maxTurnBytes    int
	maxTurnItems    int
	maxViewTurns    int
	maxViewBytes    int
	maxReplayBytes  int
	maxReplayEvents int
	maxClientBytes  int
	maxClientEvents int

	inbox        chan func()
	actorDone    chan struct{}
	sendDone     chan struct{} // closed once actor stops draining late callbacks
	shutdownOnce sync.Once

	baseCtx    context.Context
	baseCancel context.CancelFunc

	// Actor-owned state (never read or written outside the actor goroutine).
	seq          uint64
	nextTurnNum  uint64
	turns        []*turnRecord
	viewBytes    int
	omitted      int
	active       *activeTurn
	replay       []Event
	replayBytes  int
	clients      map[*Client]struct{}
	shuttingDown bool
	turnFinished chan struct{} // closed when active turn completes during shutdown
}

type turnRecord struct {
	turn       Turn
	estBytes   int // incremental upper-bound JSON byte cost (without fixed reserve)
	openStream int // index of open reasoning/content item, or -1
	streamText strings.Builder
	streamHold string // <= len(TruncationMarker) bytes held only in the final marker window
	streamRaw  int    // raw UTF-8 byte count already emitted for open streaming item
	streamCap  bool   // open streaming item hit its own text cap
}

type pendingTool struct {
	callID  string
	name    string
	itemIdx int    // index into turnRecord.turn.Items, or -1 if suppressed by turn cap
	itemID  string // "" if suppressed
}

type activeTurn struct {
	id              string
	rec             *turnRecord
	cancel          context.CancelFunc
	cancelRequested bool
	nextItemNum     int
	openTools       []pendingTool
}

type turnOutcome struct {
	turnID       string
	err          error
	inContext    bool
	usage        nemo.Usage
	sessionUsage nemo.Usage
}

// NewBroker creates a Broker with a fresh nemo.Session and starts its actor.
func NewBroker(runner Runner, opts BrokerOptions) (*Broker, error) {
	var epochBytes [16]byte
	if _, err := rand.Read(epochBytes[:]); err != nil {
		return nil, fmt.Errorf("generate epoch: %w", err)
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	b := &Broker{
		runner:  runner,
		session: nemo.NewSession(),
		epoch:   hex.EncodeToString(epochBytes[:]),
		attachments: newAttachmentStore(
			orDefaultInt(opts.MaxAttachmentBytes, MaxAttachmentBytes),
			orDefaultInt(opts.MaxImageAttachmentBytes, MaxImageAttachmentBytes),
			orDefaultInt(opts.MaxPendingAttachments, MaxPendingAttachments),
			orDefaultInt(opts.MaxPendingAttachmentBytes, MaxPendingAttachmentBytes),
			orDefaultInt(opts.MaxRetainedAttachmentBytes, MaxRetainedAttachmentBytes),
			orDefaultInt(opts.MaxTurnAttachments, MaxTurnAttachments),
			orDefaultDuration(opts.AttachmentTTL, DefaultAttachmentTTL),
		),
		turnDeadline:    orDefaultDuration(opts.TurnDeadline, DefaultTurnDeadline),
		maxStreams:      orDefaultInt(opts.MaxStreams, MaxStreams),
		maxTurnBytes:    orDefaultInt(opts.MaxTurnBytes, MaxTurnBytes),
		maxTurnItems:    orDefaultInt(opts.MaxTurnItems, MaxTurnItems),
		maxViewTurns:    orDefaultInt(opts.MaxViewTurns, MaxViewTurns),
		maxViewBytes:    orDefaultInt(opts.MaxViewBytes, MaxViewBytes),
		maxReplayBytes:  orDefaultInt(opts.MaxReplayBytes, MaxReplayBytes),
		maxReplayEvents: orDefaultInt(opts.MaxReplayEvents, MaxReplayEvents),
		maxClientBytes:  orDefaultInt(opts.MaxClientBytes, MaxClientBytes),
		maxClientEvents: orDefaultInt(opts.MaxClientEvents, MaxClientEvents),
		inbox:           make(chan func(), 1024),
		actorDone:       make(chan struct{}),
		sendDone:        make(chan struct{}),
		baseCtx:         baseCtx,
		baseCancel:      baseCancel,
		clients:         make(map[*Client]struct{}),
	}
	go b.loop()
	return b, nil
}

func orDefaultDuration(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

func orDefaultInt(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// Epoch returns the process epoch hex string.
func (b *Broker) Epoch() string { return b.epoch }

func (b *Broker) loop() {
	defer close(b.actorDone)
	sweepEvery := b.attachments.ttl / 2
	if sweepEvery < 50*time.Millisecond {
		sweepEvery = 50 * time.Millisecond
	}
	if sweepEvery > time.Minute {
		sweepEvery = time.Minute
	}
	ticker := time.NewTicker(sweepEvery)
	defer ticker.Stop()
	for {
		select {
		case fn := <-b.inbox:
			fn()
		case <-ticker.C:
			b.attachments.sweepExpired()
		case <-b.sendDone:
			return
		}
	}
}

// do executes fn on the actor goroutine, respecting ctx and shutdown.
func (b *Broker) do(ctx context.Context, fn func()) error {
	done := make(chan struct{})
	wrapped := func() {
		fn()
		close(done)
	}
	select {
	case b.inbox <- wrapped:
	case <-b.sendDone:
		return ErrShuttingDown
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-done:
		return nil
	case <-b.sendDone:
		return ErrShuttingDown
	case <-ctx.Done():
		return ctx.Err()
	}
}

// enqueueCallback posts a non-RPC callback or completion onto the actor inbox,
// dropping it only after the actor stops draining at shutdown.
func (b *Broker) enqueueCallback(fn func()) {
	select {
	case b.inbox <- fn:
	case <-b.sendDone:
	}
}

// MaxAttachmentBytes returns the configured per-text-attachment byte limit.
func (b *Broker) MaxAttachmentBytes() int { return b.attachments.maxBytes }

// MaxImageAttachmentBytes returns the configured per-image-attachment byte limit.
func (b *Broker) MaxImageAttachmentBytes() int { return b.attachments.maxImageBytes }

// CreateAttachment persists a pending UTF-8 text attachment for later use in a
// turn. Unused attachments expire automatically after AttachmentTTL or when
// deleted via DeleteAttachment.
func (b *Broker) CreateAttachment(data []byte) (AttachmentMeta, error) {
	return b.attachments.create(data)
}

// CreateAttachmentFromReader streams a pending text or image attachment from r
// directly to disk while enforcing per-attachment and pending-storage limits.
func (b *Broker) CreateAttachmentFromReader(ctx context.Context, r io.Reader, contentLength int64, mediaType, name string) (AttachmentMeta, error) {
	return b.attachments.createFromReader(ctx, r, contentLength, mediaType, name)
}

// DeleteAttachment removes a pending (unconsumed) attachment and its temp file.
func (b *Broker) DeleteAttachment(id string) error {
	return b.attachments.delete(id)
}

// StartTurn validates prompt and starts a turn if idle.
func (b *Broker) StartTurn(ctx context.Context, prompt string) (string, error) {
	return b.StartTurnWithAttachments(ctx, prompt, nil)
}

// StartTurnWithAttachments validates prompt and pending attachment IDs,
// atomically consumes those attachments, and starts a turn if idle.
func (b *Broker) StartTurnWithAttachments(ctx context.Context, prompt string, attachmentIDs []string) (string, error) {
	if strings.TrimSpace(prompt) == "" && len(attachmentIDs) == 0 {
		return "", ErrEmptyPrompt
	}
	if len(attachmentIDs) > b.attachments.maxPerTurn {
		return "", ErrTooManyAttachments
	}
	var (
		turnID string
		err    error
	)
	if callErr := b.do(ctx, func() {
		if b.shuttingDown {
			err = ErrShuttingDown
			return
		}
		if b.active != nil {
			err = ErrBusy
			return
		}
		consumed, cErr := b.attachments.consume(attachmentIDs)
		if cErr != nil {
			err = cErr
			return
		}
		fullPrompt := formatPromptWithAttachments(prompt, consumed)
		turnID = b.startTurnLocked(fullPrompt)
	}); callErr != nil {
		return "", callErr
	}
	return turnID, err
}

// CancelTurn requests cancellation for turnID if it is the currently active turn.
func (b *Broker) CancelTurn(ctx context.Context, turnID string) error {
	var err error
	if callErr := b.do(ctx, func() {
		if b.active == nil || b.active.id != turnID {
			err = ErrConflict
			return
		}
		b.active.cancelRequested = true
		b.active.cancel()
	}); callErr != nil {
		return callErr
	}
	return err
}

// Subscribe atomically validates cursor, captures a snapshot or replay backlog,
// and registers a new SSE Client.
func (b *Broker) Subscribe(ctx context.Context, cursor string) (*Client, *Snapshot, []Event, error) {
	var (
		client  *Client
		snap    *Snapshot
		backlog []Event
		err     error
	)
	if callErr := b.do(ctx, func() {
		if b.shuttingDown {
			err = ErrShuttingDown
			return
		}
		if len(b.clients) >= b.maxStreams {
			err = ErrStreamLimit
			return
		}
		client = newClient(b.maxClientBytes, b.maxClientEvents)
		if seq, ok := b.parseResumableCursor(cursor); ok {
			backlog = b.captureBacklog(seq)
		} else {
			s := b.captureSnapshot()
			snap = &s
		}
		b.clients[client] = struct{}{}
	}); callErr != nil {
		return nil, nil, nil, callErr
	}
	return client, snap, backlog, err
}

// Unsubscribe removes client from the broker and closes it.
func (b *Broker) Unsubscribe(c *Client) {
	if c == nil {
		return
	}
	c.close()
	select {
	case b.inbox <- func() {
		delete(b.clients, c)
	}:
	case <-b.sendDone:
	}
}

// Shutdown cancels any active turn, keeps the actor draining for grace so
// clients can receive turnEnd during flush, then closes all streams and stops
// the actor without blocking late callbacks.
func (b *Broker) Shutdown(grace, flush time.Duration) {
	b.shutdownOnce.Do(func() {
		var waitTurn chan struct{}
		_ = b.do(context.Background(), func() {
			b.shuttingDown = true
			if b.active != nil {
				b.active.cancelRequested = true
				b.active.cancel()
				if b.turnFinished == nil {
					b.turnFinished = make(chan struct{})
				}
				waitTurn = b.turnFinished
			}
		})
		b.baseCancel()

		turnEndedInTime := false
		if waitTurn != nil && grace > 0 {
			timer := time.NewTimer(grace)
			select {
			case <-waitTurn:
				turnEndedInTime = true
			case <-timer.C:
			}
			timer.Stop()
		}

		if turnEndedInTime && flush > 0 {
			time.Sleep(flush)
		}

		// Close all SSE clients on the actor so no new events race with closure,
		// then stop the actor loop so late callbacks from an uncooperative tool
		// select on sendDone and drop.
		_ = b.do(context.Background(), func() {
			for c := range b.clients {
				c.close()
				delete(b.clients, c)
			}
		})
		close(b.sendDone)
		<-b.actorDone
		b.attachments.close()
	})
}

// --- Actor-only methods below ---

func (b *Broker) cursorFor(seq uint64) string {
	return b.epoch + ":" + strconv.FormatUint(seq, 10)
}

func (b *Broker) parseResumableCursor(cursor string) (uint64, bool) {
	if cursor == "" {
		return 0, false
	}
	ep, seqStr, ok := strings.Cut(cursor, ":")
	if !ok || ep != b.epoch || seqStr == "" {
		return 0, false
	}
	seq, err := strconv.ParseUint(seqStr, 10, 64)
	if err != nil {
		return 0, false
	}
	if len(b.replay) == 0 {
		return seq, seq == b.seq
	}
	oldest := b.replay[0].Seq
	if seq < oldest-1 || seq > b.seq {
		return 0, false
	}
	return seq, true
}

func (b *Broker) captureBacklog(afterSeq uint64) []Event {
	if len(b.replay) == 0 || afterSeq >= b.seq {
		return nil
	}
	start := 0
	for start < len(b.replay) && b.replay[start].Seq <= afterSeq {
		start++
	}
	if start >= len(b.replay) {
		return nil
	}
	out := make([]Event, len(b.replay)-start)
	copy(out, b.replay[start:])
	return out
}

func (b *Broker) captureSnapshot() Snapshot {
	turns := make([]Turn, len(b.turns))
	for i, rec := range b.turns {
		turns[i] = rec.snapshotTurn()
	}
	firstTurn := ""
	if len(turns) > 0 {
		firstTurn = turns[0].ID
	}
	return Snapshot{
		Version:   ProtocolVersion,
		Epoch:     b.epoch,
		Cursor:    b.cursorFor(b.seq),
		Running:   b.active != nil,
		Omitted:   b.omitted,
		FirstTurn: firstTurn,
		Turns:     turns,
	}
}

func (r *turnRecord) snapshotTurn() Turn {
	t := r.turn
	items := make([]Item, len(r.turn.Items))
	copy(items, r.turn.Items)
	if r.openStream >= 0 && r.openStream < len(items) {
		items[r.openStream].Text = r.streamText.String()
	}
	t.Items = items
	if r.turn.InContext != nil {
		v := *r.turn.InContext
		t.InContext = &v
	}
	if r.turn.Usage != nil {
		v := *r.turn.Usage
		t.Usage = &v
	}
	if r.turn.SessionUsage != nil {
		v := *r.turn.SessionUsage
		t.SessionUsage = &v
	}
	return t
}

func (b *Broker) closeOpenStream(act *activeTurn) {
	rec := act.rec
	if rec.openStream >= 0 && rec.openStream < len(rec.turn.Items) {
		if rec.streamHold != "" && !rec.streamCap && !rec.turn.Truncated {
			hold := rec.streamHold
			rec.streamHold = ""
			cost := jsonStringCost(hold)
			if rec.estBytes+cost <= b.maxTurnBytes {
				idx := rec.openStream
				itemID := rec.turn.Items[idx].ID
				kind := rec.turn.Items[idx].Kind
				rec.streamText.WriteString(hold)
				rec.streamRaw += len(hold)
				rec.estBytes += cost
				b.viewBytes += cost
				b.emit(kind, DeltaEvent{
					Turn:  act.id,
					Item:  itemID,
					Delta: hold,
				}, 96+len(act.id)+len(itemID)+cost)
			} else {
				b.triggerTurnTruncation(act, true)
				return
			}
		}
		rec.turn.Items[rec.openStream].Text = rec.streamText.String()
	}
	rec.openStream = -1
	rec.streamText.Reset()
	rec.streamHold = ""
	rec.streamRaw = 0
	rec.streamCap = false
}

func (r *turnRecord) totalViewCost() int {
	return r.estBytes + turnFixedReserve
}

func (b *Broker) emit(eventType string, payload any, estBytes int) {
	b.seq++
	ev := Event{
		Seq:      b.seq,
		ID:       b.cursorFor(b.seq),
		Type:     eventType,
		Payload:  payload,
		EstBytes: estBytes,
	}
	b.appendReplay(ev)
	for c := range b.clients {
		if !c.enqueue(ev) {
			delete(b.clients, c)
		}
	}
}

func (b *Broker) appendReplay(ev Event) {
	b.replay = append(b.replay, ev)
	b.replayBytes += ev.EstBytes
	for len(b.replay) > 0 && (len(b.replay) > b.maxReplayEvents || b.replayBytes > b.maxReplayBytes) {
		b.replayBytes -= b.replay[0].EstBytes
		b.replay[0] = Event{}
		b.replay = b.replay[1:]
	}
	// Avoid unbounded backing-array growth when elements are shifted off.
	if len(b.replay) == 0 {
		b.replay = nil
	} else if cap(b.replay) > 2*b.maxReplayEvents && len(b.replay) <= b.maxReplayEvents {
		shrunk := make([]Event, len(b.replay))
		copy(shrunk, b.replay)
		b.replay = shrunk
	}
}

func (b *Broker) trimViewIfNeeded() {
	evicted := 0
	for len(b.turns) > 1 && (len(b.turns) > b.maxViewTurns || b.viewBytes > b.maxViewBytes) {
		oldest := b.turns[0]
		if b.active != nil && b.active.rec == oldest {
			break // never evict the running turn
		}
		b.viewBytes -= oldest.totalViewCost()
		b.turns[0] = nil
		b.turns = b.turns[1:]
		b.omitted++
		evicted++
	}
	if evicted > 0 && len(b.turns) > 0 {
		first := b.turns[0].turn.ID
		b.emit("trim", TrimEvent{
			FirstTurn: first,
			Omitted:   b.omitted,
		}, 96+len(first))
	}
}

func (b *Broker) startTurnLocked(prompt string) string {
	b.nextTurnNum++
	turnID := fmt.Sprintf("%s:t%d", b.epoch, b.nextTurnNum)
	viewPrompt, _ := truncateUTF8Included(prompt, MaxPromptBytes, TruncationMarker)

	rec := &turnRecord{
		turn: Turn{
			ID:     turnID,
			Prompt: viewPrompt,
			Status: TurnRunning,
			Items:  []Item{},
		},
		estBytes:   turnBaseOverhead + len(turnID) + jsonStringCost(viewPrompt),
		openStream: -1,
	}

	turnCtx, cancel := context.WithTimeout(b.baseCtx, b.turnDeadline)
	act := &activeTurn{
		id:     turnID,
		rec:    rec,
		cancel: cancel,
	}
	b.active = act
	b.turns = append(b.turns, rec)
	b.viewBytes += rec.totalViewCost()

	// Emit turnStart BEFORE any resulting trim so trim.first_turn is always
	// known to the client and never empty.
	b.emit("turnStart", TurnStartEvent{
		Turn:   turnID,
		Prompt: viewPrompt,
	}, 64+len(turnID)+jsonStringCost(viewPrompt))
	b.trimViewIfNeeded()

	// Launch turn goroutine: it is the ONLY goroutine touching b.session.
	runCtx := nemo.WithDisplay(turnCtx, func(s string) {
		b.enqueueCallback(func() { b.onDisplay(turnID, s) })
	})
	onReasoning := func(s string) { b.enqueueCallback(func() { b.onDelta(turnID, KindReasoning, MaxReasoningBytes, s) }) }
	onContent := func(s string) { b.enqueueCallback(func() { b.onDelta(turnID, KindContent, MaxContentBytes, s) }) }
	onSystem := func(s string) { b.enqueueCallback(func() { b.onSystem(turnID, s) }) }
	onToolStart := func(callID, name, args string) {
		b.enqueueCallback(func() { b.onToolStart(turnID, callID, name, args) })
	}
	onToolEnd := func(callID, name, args string, ok bool, detail string) {
		b.enqueueCallback(func() { b.onToolEnd(turnID, callID, name, ok, detail) })
	}

	go func() {
		cp := b.session.Checkpoint()
		uBefore := b.session.Usage
		err := b.runner.Run(runCtx, b.session, prompt, onReasoning, onContent, onSystem, onToolStart, onToolEnd)
		cancel()

		inContext := true
		if err != nil {
			b.session.Rollback(cp)
			inContext = false
		}
		turnUsage := b.session.Usage.Delta(uBefore)
		sessionUsage := b.session.Usage

		b.enqueueCallback(func() {
			b.onTurnDone(turnOutcome{
				turnID:       turnID,
				err:          err,
				inContext:    inContext,
				usage:        turnUsage,
				sessionUsage: sessionUsage,
			})
		})
	}()

	return turnID
}

func (b *Broker) nextItemID(act *activeTurn) string {
	act.nextItemNum++
	return "i" + strconv.Itoa(act.nextItemNum)
}

// triggerTurnTruncation closes any open streaming item (sending a final
// truncated:true marker delta if cut short), appends the single system notice,
// marks the turn truncated, and stops adding further items/deltas.
func (b *Broker) triggerTurnTruncation(act *activeTurn, cutOpenStream bool) {
	rec := act.rec
	if rec.turn.Truncated {
		return
	}
	if cutOpenStream && rec.openStream >= 0 && !rec.streamCap {
		idx := rec.openStream
		itemID := rec.turn.Items[idx].ID
		kind := rec.turn.Items[idx].Kind
		rec.streamHold = ""
		rec.streamText.WriteString(TruncationMarker)
		rec.streamRaw += len(TruncationMarker)
		rec.streamCap = true
		rec.turn.Items[idx].Truncated = true
		b.emit(kind, DeltaEvent{
			Turn:      act.id,
			Item:      itemID,
			Delta:     TruncationMarker,
			Truncated: true,
		}, 96+len(act.id)+len(itemID)+jsonStringCost(TruncationMarker))
	}
	b.closeOpenStream(act)
	if rec.turn.Truncated {
		return
	}

	rec.turn.Truncated = true
	noticeID := b.nextItemID(act)
	rec.turn.Items = append(rec.turn.Items, Item{
		ID:   noticeID,
		Kind: KindSystem,
		Text: TurnTruncatedNotice,
	})
	b.emit("system", TextEvent{
		Turn: act.id,
		Item: noticeID,
		Text: TurnTruncatedNotice,
	}, 96+len(act.id)+len(noticeID)+len(TurnTruncatedNotice))
}

func (b *Broker) onDelta(turnID, kind string, textCap int, delta string) {
	if b.active == nil || b.active.id != turnID || delta == "" {
		return
	}
	act := b.active
	rec := act.rec
	if rec.turn.Truncated {
		return
	}

	// Continue open item of the same kind, or start a new one.
	if rec.openStream >= 0 && rec.turn.Items[rec.openStream].Kind == kind {
		if rec.streamCap {
			return // already hit per-item text cap; drop further deltas
		}
	} else {
		b.closeOpenStream(act)
		if rec.turn.Truncated {
			return
		}
		if len(rec.turn.Items) >= b.maxTurnItems {
			b.triggerTurnTruncation(act, false)
			return
		}
		itemID := b.nextItemID(act)
		itemCost := itemBaseOverhead + len(itemID)
		if rec.estBytes+itemCost > b.maxTurnBytes {
			b.triggerTurnTruncation(act, false)
			return
		}
		rec.turn.Items = append(rec.turn.Items, Item{
			ID:   itemID,
			Kind: kind,
		})
		rec.openStream = len(rec.turn.Items) - 1
		rec.estBytes += itemCost
		b.viewBytes += itemCost
	}

	idx := rec.openStream
	itemID := rec.turn.Items[idx].ID

	// Combine any bytes held in the final marker window with the incoming delta.
	combined := delta
	if rec.streamHold != "" {
		combined = rec.streamHold + delta
		rec.streamHold = ""
	}

	// Enforce per-item raw UTF-8 cap (with TruncationMarker included inside cap).
	hitItemCap := false
	emitDelta := combined
	safeLimit := textCap - len(TruncationMarker)
	if rec.streamRaw+len(combined) > textCap {
		hitItemCap = true
		avail := safeLimit - rec.streamRaw
		prefix := truncateUTF8Prefix(combined, avail)
		emitDelta = prefix + TruncationMarker
	} else if rec.streamRaw+len(combined) > safeLimit {
		// Hold only the bytes inside the final len(TruncationMarker) window so
		// exact-cap text is never truncated unless more bytes actually arrive.
		avail := safeLimit - rec.streamRaw
		prefix := truncateUTF8Prefix(combined, avail)
		rec.streamHold = combined[len(prefix):]
		emitDelta = prefix
		if emitDelta == "" {
			return
		}
	}

	deltaCost := jsonStringCost(emitDelta)
	if rec.estBytes+deltaCost > b.maxTurnBytes {
		b.triggerTurnTruncation(act, true)
		return
	}

	rec.streamText.WriteString(emitDelta)
	rec.streamRaw += len(emitDelta)
	rec.estBytes += deltaCost
	b.viewBytes += deltaCost
	if hitItemCap {
		rec.streamCap = true
		rec.turn.Items[idx].Truncated = true
	}

	b.emit(kind, DeltaEvent{
		Turn:      act.id,
		Item:      itemID,
		Delta:     emitDelta,
		Truncated: hitItemCap,
	}, 96+len(act.id)+len(itemID)+deltaCost)
	b.trimViewIfNeeded()
}

func (b *Broker) onSystem(turnID, text string) {
	b.onSingleTextItem(turnID, KindSystem, "system", MaxSystemBytes, text)
}

func (b *Broker) onDisplay(turnID, text string) {
	b.onSingleTextItem(turnID, KindDisplay, "display", MaxDisplayBytes, text)
}

func (b *Broker) onSingleTextItem(turnID, kind, eventType string, textCap int, text string) {
	if b.active == nil || b.active.id != turnID {
		return
	}
	act := b.active
	rec := act.rec
	if rec.turn.Truncated {
		return
	}
	b.closeOpenStream(act)
	if rec.turn.Truncated {
		return
	}

	val, truncated := truncateUTF8Included(text, textCap, TruncationMarker)
	if len(rec.turn.Items) >= b.maxTurnItems {
		b.triggerTurnTruncation(act, false)
		return
	}
	itemID := b.nextItemID(act)
	cost := itemBaseOverhead + len(itemID) + jsonStringCost(val)
	if rec.estBytes+cost > b.maxTurnBytes {
		b.triggerTurnTruncation(act, false)
		return
	}

	rec.turn.Items = append(rec.turn.Items, Item{
		ID:        itemID,
		Kind:      kind,
		Truncated: truncated,
		Text:      val,
	})
	rec.estBytes += cost
	b.viewBytes += cost

	b.emit(eventType, TextEvent{
		Turn:      act.id,
		Item:      itemID,
		Text:      val,
		Truncated: truncated,
	}, 96+len(act.id)+len(itemID)+jsonStringCost(val))
	b.trimViewIfNeeded()
}

func (b *Broker) onToolStart(turnID, callID, name, args string) {
	if b.active == nil || b.active.id != turnID {
		return
	}
	act := b.active
	rec := act.rec
	if rec.turn.Truncated {
		// Still track in FIFO so its later toolEnd is consumed and dropped.
		act.openTools = append(act.openTools, pendingTool{
			callID:  callID,
			name:    name,
			itemIdx: -1,
		})
		return
	}
	b.closeOpenStream(act)
	if rec.turn.Truncated {
		act.openTools = append(act.openTools, pendingTool{
			callID:  callID,
			name:    name,
			itemIdx: -1,
		})
		return
	}

	viewArgs, truncated := truncateUTF8Included(args, MaxToolArgsBytes, TruncationMarker)
	if len(rec.turn.Items) >= b.maxTurnItems {
		b.triggerTurnTruncation(act, false)
		act.openTools = append(act.openTools, pendingTool{
			callID:  callID,
			name:    name,
			itemIdx: -1,
		})
		return
	}
	itemID := b.nextItemID(act)
	cost := itemBaseOverhead + len(itemID) + jsonStringCost(callID) + jsonStringCost(name) + jsonStringCost(viewArgs)
	if rec.estBytes+cost > b.maxTurnBytes {
		b.triggerTurnTruncation(act, false)
		act.openTools = append(act.openTools, pendingTool{
			callID:  callID,
			name:    name,
			itemIdx: -1,
		})
		return
	}

	rec.turn.Items = append(rec.turn.Items, Item{
		ID:        itemID,
		Kind:      KindTool,
		Truncated: truncated,
		CallID:    callID,
		Name:      name,
		Args:      viewArgs,
		Status:    ToolRunning,
	})
	idx := len(rec.turn.Items) - 1
	act.openTools = append(act.openTools, pendingTool{
		callID:  callID,
		name:    name,
		itemIdx: idx,
		itemID:  itemID,
	})
	rec.estBytes += cost
	b.viewBytes += cost

	b.emit("toolStart", ToolStartEvent{
		Turn:      act.id,
		Item:      itemID,
		CallID:    callID,
		Name:      name,
		Args:      viewArgs,
		Truncated: truncated,
	}, cost)
	b.trimViewIfNeeded()
}

func (b *Broker) onToolEnd(turnID, callID, name string, ok bool, detail string) {
	if b.active == nil || b.active.id != turnID {
		return
	}
	act := b.active
	rec := act.rec
	b.closeOpenStream(act)

	status := ToolError
	if ok {
		status = ToolOK
	}

	// Consume oldest unresolved call with matching call_id and name.
	matchPos := -1
	for i, pt := range act.openTools {
		if pt.callID == callID && pt.name == name {
			matchPos = i
			break
		}
	}
	if matchPos < 0 {
		// Unmatched completion: ignore if truncated, otherwise drop safely.
		return
	}
	pt := act.openTools[matchPos]
	act.openTools = append(act.openTools[:matchPos], act.openTools[matchPos+1:]...)
	if pt.itemIdx < 0 {
		// Tool started after turn cap; no visible item exists.
		return
	}

	viewDetail, detailTrunc := truncateUTF8Included(detail, MaxToolDetailBytes, TruncationMarker)
	detailCost := jsonStringCost(viewDetail)

	if rec.turn.Truncated || rec.estBytes+detailCost > b.maxTurnBytes {
		if !rec.turn.Truncated {
			b.triggerTurnTruncation(act, false)
		}
		viewDetail = OmittedDetailMarker
		detailTrunc = true
		// Covered by turnFixedReserve; do not exceed maxTurnBytes.
	} else {
		rec.estBytes += detailCost
		b.viewBytes += detailCost
	}

	item := &rec.turn.Items[pt.itemIdx]
	item.Status = status
	item.Detail = viewDetail
	if detailTrunc {
		item.Truncated = true
	}

	b.emit("toolEnd", ToolEndEvent{
		Turn:      act.id,
		Item:      pt.itemID,
		CallID:    callID,
		Name:      name,
		Status:    status,
		Detail:    viewDetail,
		Truncated: item.Truncated,
	}, 128+len(act.id)+len(pt.itemID)+jsonStringCost(callID)+jsonStringCost(name)+jsonStringCost(viewDetail))
	b.trimViewIfNeeded()
}

func (b *Broker) onTurnDone(out turnOutcome) {
	if b.active == nil || b.active.id != out.turnID {
		return
	}
	act := b.active
	rec := act.rec
	b.closeOpenStream(act)

	status := TurnOK
	errText := ""
	if out.err != nil {
		if act.cancelRequested || b.shuttingDown {
			status = TurnCancelled
		} else {
			status = TurnFailed
		}
		errText, _ = truncateUTF8Included(out.err.Error(), MaxErrorBytes, TruncationMarker)
	}

	inCtx := out.inContext
	u := usageToJSON(out.usage)
	su := usageToJSON(out.sessionUsage)

	rec.turn.Status = status
	rec.turn.InContext = &inCtx
	rec.turn.Error = errText
	rec.turn.Usage = &u
	rec.turn.SessionUsage = &su

	errCost := jsonStringCost(errText)
	rec.estBytes += errCost
	b.viewBytes += errCost

	b.active = nil

	b.emit("turnEnd", TurnEndEvent{
		Turn:         act.id,
		Status:       status,
		Error:        errText,
		InContext:    inCtx,
		Usage:        u,
		SessionUsage: su,
		Truncated:    rec.turn.Truncated,
	}, 256+len(act.id)+errCost)
	b.trimViewIfNeeded()

	if b.turnFinished != nil {
		close(b.turnFinished)
		b.turnFinished = nil
	}
}

// Client is a bounded per-connection SSE event queue.
type Client struct {
	mu        sync.Mutex
	maxBytes  int
	maxEvents int
	queue     []Event
	bytes     int
	closed    bool
	notify    chan struct{}
	closeCh   chan struct{}
}

func newClient(maxBytes, maxEvents int) *Client {
	return &Client{
		maxBytes:  maxBytes,
		maxEvents: maxEvents,
		notify:    make(chan struct{}, 1),
		closeCh:   make(chan struct{}),
	}
}

// enqueue appends ev to the client's queue; on overflow it closes the client
// and returns false so the broker drops the subscription.
func (c *Client) enqueue(ev Event) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	if len(c.queue)+1 > c.maxEvents || c.bytes+ev.EstBytes > c.maxBytes {
		c.closeLocked()
		return false
	}
	c.queue = append(c.queue, ev)
	c.bytes += ev.EstBytes
	select {
	case c.notify <- struct{}{}:
	default:
	}
	return true
}

func (c *Client) pop() (Event, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.queue) == 0 {
		return Event{}, false
	}
	ev := c.queue[0]
	c.bytes -= ev.EstBytes
	c.queue[0] = Event{}
	c.queue = c.queue[1:]
	if len(c.queue) == 0 {
		c.queue = nil
	}
	return ev, true
}

func (c *Client) close() {
	c.mu.Lock()
	c.closeLocked()
	c.mu.Unlock()
}

func (c *Client) closeLocked() {
	if c.closed {
		return
	}
	c.closed = true
	c.queue = nil
	c.bytes = 0
	close(c.closeCh)
}
