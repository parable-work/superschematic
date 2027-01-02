package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
)

// The TypeScript runtime publishes immutable, run-scoped segments while a
// transcript is live. A finished transcript or a legacy object is an array.
type transcriptSegment struct {
	Version  int             `json:"version"`
	Previous json.RawMessage `json:"previous"`
	Post     json.RawMessage `json:"post"`
	Entries  storedEntries   `json:"entries"`
}

// Keep TranscriptEntry's public string field. A TypeScript model message can
// also hold content blocks, which readers receive as JSON text.
type storedEntries []TranscriptEntry

func (entries *storedEntries) UnmarshalJSON(data []byte) error {
	var rows []struct {
		TranscriptEntry
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return err
	}
	if rows == nil {
		return errors.New("agent transcript: expected an entry array")
	}
	out := make([]TranscriptEntry, len(rows))
	for i, row := range rows {
		out[i] = row.TranscriptEntry
		if len(row.Content) == 0 {
			continue
		}
		if row.Content[0] == '[' {
			out[i].Content = string(row.Content)
		} else if err := json.Unmarshal(row.Content, &out[i].Content); err != nil {
			return err
		}
	}
	*entries = out
	return nil
}

func liveTranscriptPrefix(runID string) string {
	// Match encodeURIComponent, including its unescaped punctuation.
	escape := strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*")
	return "agent-runs/" + escape.Replace(url.QueryEscape(runID)) + "/live/"
}

func liveTranscriptKey(prefix, key string) bool {
	name, ok := strings.CutPrefix(key, prefix)
	if !ok {
		return false
	}
	id, ok := strings.CutSuffix(name, ".json")
	return ok && len(id) == 36 && strings.Trim(id, "0123456789abcdef-") == ""
}

// Follow links only within the run. An array is valid only as the row's own
// object, never as a segment's predecessor.
func readTranscriptObject(ctx context.Context, store TranscriptStore, runID, head string) ([]TranscriptEntry, error) {
	prefix := liveTranscriptPrefix(runID)
	seen := make(map[string]bool)
	var segments []transcriptSegment
	for key := head; key != ""; {
		if seen[key] {
			return nil, errors.New("agent transcript: cyclic segment chain")
		}
		seen[key] = true
		body, err := store.Get(ctx, key)
		if err != nil {
			return nil, err
		}
		if len(segments) == 0 && bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
			var entries storedEntries
			if err := json.Unmarshal(body, &entries); err != nil {
				return nil, err
			}
			return entries, nil
		}
		var segment transcriptSegment
		if !liveTranscriptKey(prefix, key) || json.Unmarshal(body, &segment) != nil || segment.Version != 1 || segment.Entries == nil {
			return nil, errors.New("agent transcript: invalid segment")
		}
		if segment.Post != nil && (string(segment.Post) != "true" || len(segment.Entries) != 1 || segment.Entries[0].Kind != "call") {
			return nil, errors.New("agent transcript: invalid post")
		}
		segments = append(segments, segment)
		if string(segment.Previous) == "null" {
			break
		}
		if json.Unmarshal(segment.Previous, &key) != nil || !liveTranscriptKey(prefix, key) {
			return nil, errors.New("agent transcript: invalid previous key")
		}
	}
	return foldTranscript(segments), nil
}

// Fold newest-first storage in chronological order. An unqualified post
// targets the last running call of that tool, even if it started with a ref.
func foldTranscript(segments []transcriptSegment) []TranscriptEntry {
	type callKey struct{ tool, ref string }
	type approvalKey struct{ tool, ref, args string }
	running := make(map[callKey][]int)
	approvals := make(map[approvalKey]bool)
	out := []TranscriptEntry{}
	for i := len(segments) - 1; i >= 0; i-- {
		segment := segments[i]
		for _, entry := range segment.Entries {
			if entry.Kind != "call" {
				out = append(out, entry)
				continue
			}
			key := callKey{entry.Tool, entry.Ref}
			if segment.Post != nil {
				stack := running[key]
				// A post through the other index may already have closed the call.
				for len(stack) != 0 && out[stack[len(stack)-1]].Outcome != "running" {
					stack = stack[:len(stack)-1]
				}
				running[key] = stack
				if n := len(stack); n > 0 {
					out[stack[n-1]].Outcome = entry.Outcome
					running[key] = stack[:n-1]
					continue
				}
			}
			switch entry.Outcome {
			case "running":
				tool := callKey{tool: entry.Tool}
				running[tool] = append(running[tool], len(out))
				if entry.Ref != "" {
					running[key] = append(running[key], len(out))
				}
			case "approval_required":
				id := approvalKey{tool: entry.Tool, ref: entry.Ref}
				if entry.Ref == "" {
					id.args = CanonicalJSON(entry.Args)
				}
				if approvals[id] {
					continue
				}
				approvals[id] = true
			}
			out = append(out, entry)
		}
	}
	return out
}
