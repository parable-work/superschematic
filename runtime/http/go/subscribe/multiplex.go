package subscribe

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/session"
)

// MultiplexOperation registers one @subscribable operation on a MultiplexHandler (#927).
type MultiplexOperation struct {
	Config Config
	// CheckOpen optionally validates rate limits, permissions, and parameters
	// on each SUB open, returning an *ErrorEvent on refusal.
	CheckOpen func(r *http.Request, params map[string]any) *ErrorEvent
	// RecheckAuth runs the route's authentication and permission checks: at
	// the open of each subscription, whose caller it establishes, and again
	// before each run after the first. A caller that no longer passes, or
	// that is another caller than the one the subscription opened with,
	// closes every subscription on the socket.
	RecheckAuth func(r *http.Request) (*http.Request, *ErrorEvent)
	// Run executes the read operation for params and returns the result view.
	Run func(ctx context.Context, r *http.Request, params map[string]any) (any, error)
	// MapError maps Run errors to ErrorEvent (defaults to ErrorEventFromError).
	MapError func(err error) ErrorEvent
	// IsCursorExpired overrides timestamp retention checks when non-nil.
	IsCursorExpired func(cursor string) bool
}

// MultiplexConfig configures a multiplexed WebSocket subscription endpoint (#927).
type MultiplexConfig struct {
	Hub                  Hub
	Operations           map[string]MultiplexOperation
	MaxSubsPerConnection int
	MaxQueueFrames       int
	MaxQueueBytes        int
	PermissionMatcher    func(granted, required []string) bool
	// RecheckConnectionAuth re-validates connection-level auth; on 401/403 all
	// active subscriptions on the socket are closed cleanly.
	RecheckConnectionAuth func(r *http.Request) (*http.Request, *ErrorEvent)
	Now                   func() time.Time
}

// MultiplexHandler serves a single-socket multiplexed WebSocket endpoint
// accepting ["SUB", subId, op, params?, cursor?], ["UNSUB", subId], and ["PING"] (#927).
func MultiplexHandler(cfg MultiplexConfig) http.Handler {
	hub := cfg.Hub
	if hub == nil {
		hub = NewHub()
	}
	maxSubs := cfg.MaxSubsPerConnection
	if maxSubs <= 0 {
		maxSubs = DefaultMaxSubsPerConnection
	}
	maxQueueFrames := cfg.MaxQueueFrames
	if maxQueueFrames <= 0 {
		maxQueueFrames = DefaultMaxQueueFrames
	}
	maxQueueBytes := cfg.MaxQueueBytes
	if maxQueueBytes <= 0 {
		maxQueueBytes = DefaultMaxQueueBytes
	}
	permMatcher := cfg.PermissionMatcher
	if permMatcher == nil {
		permMatcher = session.HasAnyPermission
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := UpgradeWebSocket(w, r)
		if err != nil {
			response.Error(w, http.StatusBadRequest, err.Error(), "bad_request")
			return
		}
		sess := &multiplexSession{
			conn:            conn,
			hub:             hub,
			ops:             cfg.Operations,
			baseReq:         r,
			caller:          CallerFromRequest(r),
			permMatcher:     permMatcher,
			recheckConnAuth: cfg.RecheckConnectionAuth,
			maxSubs:         maxSubs,
			maxQueueFrames:  maxQueueFrames,
			maxQueueBytes:   maxQueueBytes,
			now:             now,
			subs:            make(map[string]*activeMuxSub),
			outCh:           make(chan string, maxQueueFrames),
			doneCh:          make(chan struct{}),
		}
		sess.run()
	})
}

type multiplexSession struct {
	conn            *WSConn
	hub             Hub
	ops             map[string]MultiplexOperation
	baseReq         *http.Request
	caller          Caller
	permMatcher     func(granted, required []string) bool
	recheckConnAuth func(r *http.Request) (*http.Request, *ErrorEvent)
	maxSubs         int
	maxQueueFrames  int
	maxQueueBytes   int
	now             func() time.Time

	mu          sync.Mutex
	subs        map[string]*activeMuxSub
	queuedBytes int
	closed      bool
	closeWSCode uint16
	closeWSMsg  string

	outCh  chan string
	doneCh chan struct{}
}

type activeMuxSub struct {
	subID string
	op    MultiplexOperation
	// subject is the caller's subject when the subscription opened.
	subject     string
	params      map[string]any
	pathParams  map[string]string
	cancel      context.CancelFunc
	releaseSlot func()
	unsubNotice func()
	wakeCh      chan struct{}

	bufMu           sync.Mutex
	buffering       bool
	bufferedPending bool

	mu sync.Mutex
	// req is the request the subscription runs as, carrying its caller,
	// and caller that caller (RecheckAuth refreshes both).
	req          *http.Request
	caller       Caller
	seq          int64
	lastHash     string
	cursor       string
	visibleRows  map[string]string
	visibleOrder []string
	lastRunAt    time.Time
}

func (s *multiplexSession) run() {
	// Dedicated writer goroutine draining the bounded outbound queue.
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for {
			select {
			case msg, ok := <-s.outCh:
				if !ok {
					return
				}
				s.mu.Lock()
				s.queuedBytes -= len(msg)
				s.mu.Unlock()
				if err := s.conn.WriteText(msg); err != nil {
					s.shutdown()
					return
				}
			case <-s.doneCh:
				// Flush every queued terminal frame before sending the WebSocket Close frame.
				for {
					select {
					case msg, ok := <-s.outCh:
						if !ok {
							return
						}
						_ = s.conn.WriteText(msg)
					default:
						s.mu.Lock()
						wsCode := s.closeWSCode
						wsMsg := s.closeWSMsg
						s.mu.Unlock()
						if wsCode != 0 {
							_ = s.conn.WriteClose(wsCode, wsMsg)
						} else {
							_ = s.conn.Close()
						}
						return
					}
				}
			}
		}
	}()

	unregClose := s.hub.OnClose(func() {
		s.closeAll("server_draining", 0, "")
	})
	defer unregClose()

	for {
		text, err := s.conn.ReadText()
		if err != nil {
			break
		}
		s.handleMessage(text)
	}

	s.shutdown()
	writerWG.Wait()
}

func (s *multiplexSession) sendFrame(frame Frame) bool {
	raw, err := json.Marshal(frame)
	if err != nil {
		return false
	}
	return s.enqueue(string(raw), false)
}

func (s *multiplexSession) sendTerminalFrame(frame Frame) {
	raw, err := json.Marshal(frame)
	if err != nil {
		return
	}
	_ = s.enqueue(string(raw), true)
}

func (s *multiplexSession) enqueue(msg string, terminal bool) bool {
	s.mu.Lock()
	if s.closed && !terminal {
		s.mu.Unlock()
		return false
	}
	if !terminal && (s.queuedBytes+len(msg) > s.maxQueueBytes || len(s.outCh) >= s.maxQueueFrames) {
		s.mu.Unlock()
		s.terminateSlowConsumer()
		return false
	}
	select {
	case s.outCh <- msg:
		s.queuedBytes += len(msg)
		s.mu.Unlock()
		return true
	default:
		s.mu.Unlock()
		if !terminal {
			s.terminateSlowConsumer()
		}
		return false
	}
}

func (s *multiplexSession) terminateSlowConsumer() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	ids := make([]string, 0, len(s.subs))
	for id, sub := range s.subs {
		ids = append(ids, id)
		sub.cancel()
		sub.unsubNotice()
		sub.releaseSlot()
	}
	clear(s.subs)
	s.mu.Unlock()

	for _, id := range ids {
		raw, _ := json.Marshal(Frame{Type: "closed", SubID: id, Code: "slow_consumer"})
		_ = s.conn.WriteText(string(raw))
	}
	_ = s.conn.WriteClose(1008, "slow_consumer")
	close(s.doneCh)
}

func (s *multiplexSession) closeAll(code string, status int, message string) {
	wsCode := uint16(1000)
	if code == "unauthorized" || code == "forbidden" {
		wsCode = 4401
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.closeWSCode = wsCode
	s.closeWSMsg = code
	subs := make([]*activeMuxSub, 0, len(s.subs))
	for _, sub := range s.subs {
		subs = append(subs, sub)
	}
	clear(s.subs)
	s.mu.Unlock()

	for _, sub := range subs {
		sub.cancel()
		sub.unsubNotice()
		sub.releaseSlot()
		s.sendTerminalFrame(Frame{
			Type:    "closed",
			SubID:   sub.subID,
			Code:    code,
			Status:  status,
			Message: message,
		})
	}
	close(s.doneCh)
}

func (s *multiplexSession) shutdown() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	subs := make([]*activeMuxSub, 0, len(s.subs))
	for _, sub := range s.subs {
		subs = append(subs, sub)
	}
	clear(s.subs)
	s.mu.Unlock()

	for _, sub := range subs {
		sub.cancel()
		sub.unsubNotice()
		sub.releaseSlot()
	}
	close(s.doneCh)
	_ = s.conn.Close()
}

func (s *multiplexSession) handleMessage(text string) {
	var arr []json.RawMessage
	if err := json.Unmarshal([]byte(text), &arr); err != nil || len(arr) == 0 {
		s.sendFrame(Frame{Type: "closed", Code: "bad_request", Status: http.StatusBadRequest, Message: "Invalid JSON frame"})
		return
	}
	var cmd string
	if err := json.Unmarshal(arr[0], &cmd); err != nil {
		s.sendFrame(Frame{Type: "closed", Code: "bad_request", Status: http.StatusBadRequest, Message: "Frame command must be a string"})
		return
	}
	switch cmd {
	case "PING":
		s.sendFrame(Frame{Type: "pong"})
	case "UNSUB":
		if len(arr) < 2 {
			return
		}
		var subID string
		if err := json.Unmarshal(arr[1], &subID); err != nil || subID == "" {
			return
		}
		s.closeSub(subID, "unsubscribed", 0, "")
	case "SUB":
		if len(arr) < 3 {
			s.sendFrame(Frame{Type: "closed", Code: "bad_request", Status: http.StatusBadRequest, Message: "SUB requires subId and operation"})
			return
		}
		var subID, opName, cursor string
		_ = json.Unmarshal(arr[1], &subID)
		_ = json.Unmarshal(arr[2], &opName)
		params := make(map[string]any)
		if len(arr) >= 4 && string(arr[3]) != "null" {
			_ = json.Unmarshal(arr[3], &params)
		}
		if len(arr) >= 5 && string(arr[4]) != "null" {
			_ = json.Unmarshal(arr[4], &cursor)
		}
		s.openSub(subID, opName, params, cursor)
	default:
		s.sendFrame(Frame{Type: "closed", Code: "bad_request", Status: http.StatusBadRequest, Message: fmt.Sprintf("Unknown command %q", cmd)})
	}
}

func (s *multiplexSession) closeSub(subID, code string, status int, message string) {
	s.mu.Lock()
	sub, ok := s.subs[subID]
	if ok {
		delete(s.subs, subID)
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	sub.cancel()
	sub.unsubNotice()
	sub.releaseSlot()
	s.sendFrame(Frame{
		Type:    "closed",
		SubID:   subID,
		Code:    code,
		Status:  status,
		Message: message,
	})
}

// refuse answers a SUB its open check refused: a 401 or 403 closes the
// SUB and every subscription on the socket, as its credentials are the
// socket's, and any other refusal closes the one subscription.
func (s *multiplexSession) refuse(subID string, errEv *ErrorEvent) {
	if errEv.Status == http.StatusUnauthorized || errEv.Status == http.StatusForbidden {
		code := "unauthorized"
		if errEv.Status == http.StatusForbidden {
			code = "forbidden"
		}
		s.sendTerminalFrame(Frame{Type: "closed", SubID: subID, Code: code, Status: errEv.Status, Message: errEv.Message})
		s.closeAll(code, errEv.Status, errEv.Message)
		return
	}
	s.sendFrame(Frame{Type: "closed", SubID: subID, Code: errEv.Code, Status: errEv.Status, Message: errEv.Message})
}

func (s *multiplexSession) openSub(subID, opName string, params map[string]any, cursor string) {
	if subID == "" {
		s.sendFrame(Frame{Type: "closed", Code: "bad_request", Status: http.StatusBadRequest, Message: "subId is required"})
		return
	}
	s.closeSub(subID, "replaced", 0, "")

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if len(s.subs) >= s.maxSubs {
		s.mu.Unlock()
		s.sendFrame(Frame{
			Type:    "closed",
			SubID:   subID,
			Code:    "too_many_subscriptions",
			Status:  http.StatusTooManyRequests,
			Message: fmt.Sprintf("Maximum concurrent subscriptions per connection (%d) exceeded", s.maxSubs),
		})
		return
	}
	s.mu.Unlock()

	op, ok := s.ops[opName]
	if !ok {
		s.sendFrame(Frame{
			Type:    "closed",
			SubID:   subID,
			Code:    "not_found",
			Status:  http.StatusNotFound,
			Message: fmt.Sprintf("Unknown subscribable operation %q", opName),
		})
		return
	}

	// Step 1: Authenticate & run route open controls (rate limit, permissions).
	if s.recheckConnAuth != nil {
		refreshed, errEv := s.recheckConnAuth(s.baseReq)
		if errEv != nil {
			s.refuse(subID, errEv)
			return
		}
		if refreshed != nil {
			s.mu.Lock()
			s.baseReq = refreshed
			s.caller = CallerFromRequest(refreshed)
			s.mu.Unlock()
		}
	}
	if op.CheckOpen != nil {
		if errEv := op.CheckOpen(s.baseReq, params); errEv != nil {
			s.refuse(subID, errEv)
			return
		}
	}

	// The subscription's caller: the route's own authentication and
	// permission checks, run on the socket's request (#696). A socket
	// carries one set of credentials, so a refusal closes the socket.
	s.mu.Lock()
	subReq := s.baseReq
	caller := s.caller
	s.mu.Unlock()
	if op.RecheckAuth != nil {
		refreshed, errEv := op.RecheckAuth(subReq)
		if errEv != nil {
			s.refuse(subID, errEv)
			return
		}
		if refreshed != nil {
			subReq = refreshed
			caller = CallerFromRequest(refreshed)
		}
	}

	slotCap := max(op.Config.MaxStreamsPerCaller, s.maxSubs)
	releaseSlot, ok := s.hub.AcquireSlot(caller.Key, slotCap)
	if !ok {
		s.sendFrame(Frame{
			Type:    "closed",
			SubID:   subID,
			Code:    "too_many_requests",
			Status:  http.StatusTooManyRequests,
			Message: fmt.Sprintf("Too many concurrent subscription streams (limit %d)", slotCap),
		})
		return
	}

	subCtx, cancel := context.WithCancel(subReq.Context())
	pathParams := make(map[string]string, len(params))
	for k, v := range params {
		if v != nil {
			pathParams[k] = fmt.Sprint(v)
		}
	}

	sub := &activeMuxSub{
		subID:       subID,
		op:          op,
		subject:     caller.Subject,
		req:         subReq,
		caller:      caller,
		params:      params,
		pathParams:  pathParams,
		cancel:      cancel,
		releaseSlot: releaseSlot,
		wakeCh:      make(chan struct{}, 1),
		buffering:   true,
		cursor:      cursor,
		visibleRows: make(map[string]string),
	}

	// Step 2: Register in Hub/Registry in Buffering state BEFORE backfill (#927).
	handleNotice := func(notice *Notice) {
		if notice != nil {
			sub.mu.Lock()
			caller := sub.caller
			sub.mu.Unlock()
			matched := false
			for _, w := range op.Config.Watches {
				if MatchesWatch(*notice, w, pathParams, caller, s.permMatcher) {
					matched = true
					break
				}
			}
			if !matched {
				return
			}
			if notice.Signal != nil {
				// A behavior signal goes to the subscription as a signal
				// frame, and one that is ephemeral runs no read, as the
				// TypeScript runtime's socket sends it (#697).
				signal := *notice.Signal
				s.sendFrame(Frame{Type: "signal", SubID: sub.subID, Signal: &signal})
				if signal.Ephemeral {
					return
				}
			}
		}
		sub.bufMu.Lock()
		if sub.buffering {
			sub.bufferedPending = true
			sub.bufMu.Unlock()
			return
		}
		sub.bufMu.Unlock()
		select {
		case sub.wakeCh <- struct{}{}:
		default:
		}
	}

	if reg, ok := s.hub.(*InProcessHub); ok && len(op.Config.Watches) > 0 {
		var tables []string
		for _, w := range op.Config.Watches {
			if w.SQLTable != "" {
				tables = append(tables, w.SQLTable)
			}
			if w.Table != "" && w.Table != w.SQLTable {
				tables = append(tables, w.Table)
			}
		}
		sub.unsubNotice = reg.Register(tables, "", handleNotice)
	} else {
		sub.unsubNotice = s.hub.Subscribe(handleNotice)
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		cancel()
		sub.unsubNotice()
		releaseSlot()
		return
	}
	s.subs[subID] = sub
	s.mu.Unlock()

	// Step 3 & 4 run in a per-subscription goroutine so multiple SUBs progress concurrently.
	go s.runSubLoop(subCtx, sub)
}

func (s *multiplexSession) runSubLoop(ctx context.Context, sub *activeMuxSub) {
	if !s.executeSub(ctx, sub, true) {
		return
	}

	// Step 4: Drain notices buffered during backfill before entering live state (#927).
	sub.bufMu.Lock()
	hadBuffered := sub.bufferedPending
	sub.bufferedPending = false
	sub.buffering = false
	sub.bufMu.Unlock()

	if hadBuffered {
		if !s.executeSub(ctx, sub, false) {
			return
		}
	}

	maxLifetime := sub.op.Config.MaxLifetime
	if maxLifetime <= 0 {
		maxLifetime = DefaultMaxLifetime
	}
	lifetimeTimer := time.NewTimer(maxLifetime)
	defer lifetimeTimer.Stop()

	minInterval := sub.op.Config.MinInterval
	if minInterval < 0 {
		minInterval = 0
	}

	var debounceTimer *time.Timer
	var debounceCh <-chan time.Time
	defer func() {
		if debounceTimer != nil {
			debounceTimer.Stop()
		}
	}()

	// The run on the clock (#1053): each run that ends starts the wait
	// again, so the clock fires only on a subscription whose last run is a
	// whole interval old, and asks for a run as a notice does.
	rerun := newRerunClock(sub.op.Config.EffectiveRerunInterval())
	defer rerun.stop()
	execute := func() bool {
		defer rerun.reset()
		return s.executeSub(ctx, sub, false)
	}

	// wake asks for a run, a notice's or the clock's: at once when
	// MinInterval has passed since the last run, and at its end otherwise.
	// It reports false when the subscription ended.
	wake := func() bool {
		if minInterval == 0 {
			return execute()
		}
		sub.mu.Lock()
		elapsed := s.now().Sub(sub.lastRunAt)
		sub.mu.Unlock()
		remaining := minInterval - elapsed
		if remaining <= 0 {
			if debounceTimer != nil {
				debounceTimer.Stop()
				debounceTimer = nil
				debounceCh = nil
			}
			return execute()
		}
		if debounceTimer == nil {
			debounceTimer = time.NewTimer(remaining)
			debounceCh = debounceTimer.C
		}
		return true
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.doneCh:
			return
		case <-lifetimeTimer.C:
			s.closeSub(sub.subID, "max_lifetime", 0, "")
			return
		case <-sub.wakeCh:
			if !wake() {
				return
			}
		case <-rerun.C:
			if !wake() {
				return
			}
		case <-debounceCh:
			debounceTimer = nil
			debounceCh = nil
			if !execute() {
				return
			}
		}
	}
}

func (s *multiplexSession) executeSub(ctx context.Context, sub *activeMuxSub, isBackfill bool) bool {
	if ctx.Err() != nil {
		return false
	}

	sub.mu.Lock()
	req := sub.req
	sub.mu.Unlock()

	if !isBackfill {
		if s.recheckConnAuth != nil {
			s.mu.Lock()
			base := s.baseReq
			s.mu.Unlock()
			refreshed, errEv := s.recheckConnAuth(base)
			if errEv != nil {
				if errEv.Status == http.StatusUnauthorized || errEv.Status == http.StatusForbidden {
					code := "unauthorized"
					if errEv.Status == http.StatusForbidden {
						code = "forbidden"
					}
					s.closeAll(code, errEv.Status, errEv.Message)
					return false
				}
				s.closeSub(sub.subID, errEv.Code, errEv.Status, errEv.Message)
				return false
			}
			if refreshed != nil {
				s.mu.Lock()
				s.baseReq = refreshed
				s.caller = CallerFromRequest(refreshed)
				s.mu.Unlock()
				// Without a route check of its own, the subscription runs
				// as the connection's caller.
				if sub.op.RecheckAuth == nil {
					req = refreshed
				}
			}
		}
		if sub.op.RecheckAuth != nil {
			refreshed, errEv := sub.op.RecheckAuth(req)
			if errEv != nil {
				if errEv.Status == http.StatusUnauthorized || errEv.Status == http.StatusForbidden {
					code := "unauthorized"
					if errEv.Status == http.StatusForbidden {
						code = "forbidden"
					}
					s.closeAll(code, errEv.Status, errEv.Message)
					return false
				}
				s.closeSub(sub.subID, errEv.Code, errEv.Status, errEv.Message)
				return false
			}
			if refreshed != nil {
				caller := CallerFromRequest(refreshed)
				// The credentials now name another caller: the
				// subscription's watches and slot were the first one's.
				if caller.Subject != sub.subject {
					s.closeAll("unauthorized", http.StatusUnauthorized, "The subscription's caller changed")
					return false
				}
				req = refreshed
				sub.mu.Lock()
				sub.req = refreshed
				sub.caller = caller
				sub.mu.Unlock()
			}
		}
	}

	isDelta := sub.op.Config.Mode == ModeDelta
	cursorField := sub.op.Config.CursorField
	if cursorField == "" {
		cursorField = "updatedAt"
	}
	maxBackfill := sub.op.Config.MaxBackfillRows
	if maxBackfill <= 0 {
		maxBackfill = DefaultMaxBackfillRows
	}
	mapErr := sub.op.MapError
	if mapErr == nil {
		mapErr = ErrorEventFromError
	}

	sub.mu.Lock()
	resumeFrom := ""
	if isBackfill {
		resumeFrom = sub.cursor
	}
	sub.mu.Unlock()

	if isBackfill && isDelta && resumeFrom != "" {
		expired := false
		if sub.op.IsCursorExpired != nil {
			expired = sub.op.IsCursorExpired(resumeFrom)
		} else if sub.op.Config.RetentionWindow > 0 {
			expired = IsDeltaCursorExpired(resumeFrom, sub.op.Config.RetentionWindow, s.now())
		}
		if expired {
			if !s.sendFrame(Frame{Type: "reset", SubID: sub.subID, Reason: "cursor_expired"}) {
				return false
			}
			sub.mu.Lock()
			clear(sub.visibleRows)
			sub.visibleOrder = sub.visibleOrder[:0]
			sub.cursor = ""
			sub.mu.Unlock()
			resumeFrom = ""
		}
	}

	res, err := sub.op.Run(ctx, req, sub.params)
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		ev := mapErr(err)
		sub.mu.Lock()
		hasVisible := len(sub.visibleRows) > 0
		sub.mu.Unlock()
		if !isBackfill && ev.Status == http.StatusNotFound && hasVisible {
			sub.mu.Lock()
			goneIDs := make([]string, 0, len(sub.visibleRows))
			for id := range sub.visibleRows {
				goneIDs = append(goneIDs, id)
				delete(sub.visibleRows, id)
			}
			sub.visibleOrder = sub.visibleOrder[:0]
			sub.seq++
			goneCursor := sub.cursor
			if goneCursor == "" {
				goneCursor = fmt.Sprintf("%d|%d", s.now().UnixMilli(), sub.seq)
			}
			sub.lastRunAt = s.now()
			sub.mu.Unlock()
			for _, id := range goneIDs {
				if !s.sendFrame(Frame{Type: "gone", SubID: sub.subID, Cursor: goneCursor, ID: id}) {
					return false
				}
			}
			return true
		}
		// A run the route refused for its caller ends the socket, as the
		// TypeScript runtime's does: its credentials are every subscription's.
		if ev.Status == http.StatusUnauthorized || ev.Status == http.StatusForbidden {
			code := "unauthorized"
			if ev.Status == http.StatusForbidden {
				code = "forbidden"
			}
			s.closeAll(code, ev.Status, ev.Message)
			return false
		}
		s.closeSub(sub.subID, ev.Code, ev.Status, ev.Message)
		return false
	}

	if isDelta {
		limit := 0
		if isBackfill {
			limit = maxBackfill
		}
		items, err := ExtractDeltaItems(res, cursorField, limit)
		if err != nil {
			s.closeSub(sub.subID, "internal_error", http.StatusInternalServerError, "Failed to encode delta items")
			return false
		}
		sub.mu.Lock()
		watermark := sub.cursor
		presentIDs := make(map[string]struct{}, len(items))
		maxTracked := max(DefaultMaxTrackedVisibleIDs, maxBackfill*4)
		var toSend []Frame
		for _, item := range items {
			presentIDs[item.ID] = struct{}{}
			if item.Cursor > watermark {
				watermark = item.Cursor
			}
			prevHash, existed := sub.visibleRows[item.ID]
			if !existed {
				if len(sub.visibleRows) >= maxTracked && len(sub.visibleOrder) > 0 {
					oldest := sub.visibleOrder[0]
					sub.visibleOrder = sub.visibleOrder[1:]
					delete(sub.visibleRows, oldest)
				}
				sub.visibleOrder = append(sub.visibleOrder, item.ID)
			}
			sub.visibleRows[item.ID] = item.Hash
			if isBackfill {
				if resumeFrom != "" && CompareDeltaCursors(item.Cursor, resumeFrom) <= 0 {
					continue
				}
				toSend = append(toSend, Frame{Type: "item", SubID: sub.subID, Cursor: item.Cursor, Data: item.Data})
			} else if !existed || prevHash != item.Hash {
				toSend = append(toSend, Frame{Type: "item", SubID: sub.subID, Cursor: item.Cursor, Data: item.Data})
			}
		}
		if !isBackfill {
			for prevID := range sub.visibleRows {
				if _, ok := presentIDs[prevID]; !ok {
					delete(sub.visibleRows, prevID)
					sub.seq++
					goneCursor := watermark
					if goneCursor == "" {
						goneCursor = fmt.Sprintf("%d|%d", s.now().UnixMilli(), sub.seq)
					}
					toSend = append(toSend, Frame{Type: "gone", SubID: sub.subID, Cursor: goneCursor, ID: prevID})
				}
			}
		}
		if watermark != "" {
			sub.cursor = watermark
		}
		if isBackfill {
			if sub.cursor == "" {
				sub.cursor = fmt.Sprintf("%d|0", s.now().UnixMilli())
			}
			toSend = append(toSend, Frame{Type: "eose", SubID: sub.subID, Cursor: sub.cursor})
		}
		sub.lastRunAt = s.now()
		sub.mu.Unlock()

		for _, f := range toSend {
			if !s.sendFrame(f) {
				return false
			}
		}
		return true
	}

	// Snapshot mode over multiplexed WebSocket.
	canonical, err := CanonicalJSON(res)
	if err != nil {
		s.closeSub(sub.subID, "internal_error", http.StatusInternalServerError, "Failed to encode snapshot")
		return false
	}
	hash := HashResult(canonical)
	sub.mu.Lock()
	changed := hash != sub.lastHash
	if changed {
		sub.lastHash = hash
		sub.seq++
		sub.cursor = fmt.Sprintf("%d:%s", sub.seq, hash)
	}
	cursor := sub.cursor
	sub.lastRunAt = s.now()
	sub.mu.Unlock()

	if changed {
		if !s.sendFrame(Frame{Type: "snapshot", SubID: sub.subID, Cursor: cursor, Data: res}) {
			return false
		}
	}
	if isBackfill {
		if !s.sendFrame(Frame{Type: "eose", SubID: sub.subID, Cursor: cursor}) {
			return false
		}
	}
	return true
}
