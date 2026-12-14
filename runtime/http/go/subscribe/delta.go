package subscribe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
)

const (
	// ModeSnapshot emits full view snapshots on change (#696).
	ModeSnapshot = "snapshot"

	// ModeDelta emits cursor-based item diffs with eose and gone frames (#927).
	ModeDelta = "delta"

	// DefaultMaxBackfillRows caps backfill rows emitted before eose (#927).
	DefaultMaxBackfillRows = 500

	// DefaultMaxSubsPerConnection caps active subs per multiplexed WebSocket (#927).
	DefaultMaxSubsPerConnection = 64

	// DefaultMaxQueueFrames caps queued outbound frames per connection (#927).
	DefaultMaxQueueFrames = 256

	// DefaultMaxQueueBytes caps queued outbound bytes per connection (#927).
	DefaultMaxQueueBytes = 1024 * 1024

	// DefaultMaxTrackedVisibleIDs caps tracked visible IDs per delta subscription (#927).
	DefaultMaxTrackedVisibleIDs = 10_000
)

// Frame is one wire frame emitted by delta SSE or multiplexed WebSocket (#927).
type Frame struct {
	Type    string `json:"type,omitempty"`
	SubID   string `json:"subId,omitempty"`
	Cursor  string `json:"cursor,omitempty"`
	ID      string `json:"id,omitempty"`
	Data    any    `json:"data,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Code    string `json:"code,omitempty"`
	Status  int    `json:"status,omitempty"`
	Message string `json:"message,omitempty"`
	// Signal is a signal frame's behavior signal (#697, #1169).
	Signal *Signal `json:"signal,omitempty"`
}

// sseFrameJSON is a frame's data on an SSE stream, whose event line names
// its type: the frame without type, as the TypeScript runtime writes it.
func sseFrameJSON(f Frame) []byte {
	f.Type = ""
	b, _ := json.Marshal(f)
	return b
}

// DeltaItem is one normalized row extracted from a delta subscription read (#927).
type DeltaItem struct {
	ID          string
	Cursor      string
	CursorValue string
	Data        any
	Hash        string
}

// ExtractDeltaItems normalizes an array, `{ items: [...] }`, or single-object
// read result into DeltaItem records capped at maxRows (when maxRows > 0).
func ExtractDeltaItems(val any, cursorField string, maxRows int) ([]DeltaItem, error) {
	raw, err := json.Marshal(val)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return nil, err
	}

	var rows []any
	switch typed := generic.(type) {
	case []any:
		rows = typed
	case map[string]any:
		if items, ok := typed["items"].([]any); ok {
			rows = items
		} else {
			rows = []any{typed}
		}
	default:
		return nil, nil
	}

	limit := len(rows)
	if maxRows > 0 && maxRows < limit {
		limit = maxRows
	}
	out := make([]DeltaItem, 0, limit)
	for i := 0; i < limit; i++ {
		obj, ok := rows[i].(map[string]any)
		if !ok {
			continue
		}
		canonical, err := CanonicalJSON(obj)
		if err != nil {
			continue
		}
		hash := HashResult(canonical)
		id := extractRowID(obj, hash)
		cursorVal := normalizeCursorValue(obj[cursorField])
		cursor := "0|" + id
		if cursorVal != "" {
			cursor = cursorVal + "|" + id
		}
		out = append(out, DeltaItem{
			ID:          id,
			Cursor:      cursor,
			CursorValue: cursorVal,
			Data:        obj,
			Hash:        hash,
		})
	}
	return out, nil
}

func extractRowID(obj map[string]any, fallback string) string {
	for _, key := range []string{"id", "key", "_id"} {
		if v, ok := obj[key]; ok && v != nil {
			s := fmt.Sprint(v)
			if s != "" {
				return s
			}
		}
	}
	return fallback
}

func normalizeCursorValue(val any) string {
	if val == nil {
		return ""
	}
	switch v := val.(type) {
	case json.Number:
		if iv, err := v.Int64(); err == nil {
			return padCursorNumber(strconv.FormatInt(iv, 10))
		}
		if fv, err := v.Float64(); err == nil {
			return padCursorNumber(strconv.FormatFloat(fv, 'f', -1, 64))
		}
		return v.String()
	case float64:
		return padCursorNumber(strconv.FormatFloat(v, 'f', -1, 64))
	case int64:
		return padCursorNumber(strconv.FormatInt(v, 10))
	case int:
		return padCursorNumber(strconv.Itoa(v))
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

// padCursorNumber left-pads a number's text with zeros to 20 characters,
// as the TypeScript runtime's String(n).padStart(20, '0') does, so the
// three runtimes write one cursor for one row.
func padCursorNumber(text string) string {
	if len(text) >= 20 {
		return text
	}
	return strings.Repeat("0", 20-len(text)) + text
}

// CompareDeltaCursors orders two delta cursors lexicographically.
func CompareDeltaCursors(a, b string) int {
	if a == b {
		return 0
	}
	if a < b {
		return -1
	}
	return 1
}

// IsDeltaCursorExpired reports whether cursor predates now - retention (#927).
func IsDeltaCursorExpired(cursor string, retention time.Duration, now time.Time) bool {
	if cursor == "" || retention <= 0 {
		return false
	}
	head := cursor
	if idx := strings.IndexByte(cursor, '|'); idx >= 0 {
		head = cursor[:idx]
	}
	head = strings.TrimSpace(head)
	if head == "" {
		return false
	}
	var ts time.Time
	if n, err := strconv.ParseInt(head, 10, 64); err == nil && len(head) >= 10 {
		if n < 10_000_000_000 {
			ts = time.Unix(n, 0).UTC()
		} else {
			ts = time.UnixMilli(n).UTC()
		}
	} else if parsed, err := time.Parse(time.RFC3339Nano, head); err == nil {
		ts = parsed
	} else if parsed, err := time.Parse(time.RFC3339, head); err == nil {
		ts = parsed
	} else {
		return false
	}
	cutoff := now.Add(-retention)
	return ts.Before(cutoff)
}

// MemoryStoreChannel is the ref of the channel on which the subscription
// hubs over database share their notices through a memory store (#696):
// the core's reserved subscription-changes declaration, whose one part is
// the database's service.
func MemoryStoreChannel(database string) (memorystore.Ref, error) {
	name, err := memorystore.Name(ir.MemoryStoreSubscriptionChanges, database)
	if err != nil {
		return memorystore.Ref{}, err
	}
	return memorystore.Ref{Declaration: ir.MemoryStoreSubscriptionChanges, Name: name}, nil
}

// AttachMemoryStore bridges a memorystore.Store pub/sub channel into hub with
// automatic local-echo deduplication via hub.ReplicaID() (#927).
//
// It subscribes whether or not the store is up yet, since a store that is
// connecting subscribes once it is (D75); a notice the hub hears while the
// store is down reaches this replica alone. A disabled store refuses the
// subscription, which is no error: the hub keeps to its own replica.
func AttachMemoryStore(
	ctx context.Context,
	store memorystore.Store,
	ref memorystore.Ref,
	hub *InProcessHub,
) (func() error, error) {
	unregPub := hub.OnPublish(func(n Notice) {
		if store == nil || !store.Available() {
			return
		}
		raw, err := json.Marshal(n)
		if err != nil {
			return
		}
		_ = store.Publish(context.Background(), ref, raw)
	})

	var sub memorystore.Subscription
	if store != nil {
		var err error
		sub, err = store.Subscribe(ctx, ref, func(_ context.Context, data []byte) {
			if notice, ok := ParseNotice(string(data)); ok {
				hub.Notify(notice)
			}
		})
		if err != nil && !errors.Is(err, memorystore.ErrUnavailable) {
			unregPub()
			return nil, err
		}
	}

	return func() error {
		unregPub()
		if sub != nil {
			return sub.Close()
		}
		return nil
	}, nil
}
