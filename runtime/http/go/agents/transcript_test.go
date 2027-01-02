package agents

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// Any attempt to write from the reader is a test failure.
type transcriptObjects struct {
	objects   map[string]string
	keys      []string
	beforeGet func(string)
}

func (s *transcriptObjects) Get(_ context.Context, key string) ([]byte, error) {
	s.keys = append(s.keys, key)
	if s.beforeGet != nil {
		s.beforeGet(key)
	}
	text, ok := s.objects[key]
	if !ok {
		return nil, errors.New("missing object")
	}
	return []byte(text), nil
}

func (*transcriptObjects) Put(context.Context, string, []byte) error {
	panic("unexpected transcript write")
}

func (*transcriptObjects) Delete(context.Context, string) error {
	panic("unexpected transcript delete")
}

func TestTranscriptReadsLiveSegments(t *testing.T) {
	host := newSQLiteAgentTestHost(t)
	store := &transcriptObjects{objects: map[string]string{}}
	a, err := New(host, Options{Endpoint: "http://localhost/api/agents", Transcripts: store, Redact: []string{"hidden"}})
	if err != nil {
		t.Fatal(err)
	}
	runID, _ := seedSQLiteRun(t, host, a, nil, "", nil, map[string]any{"id": "a/b +!'()*"})
	const root = "agent-runs/a%2Fb%20%2B!'()*/"
	segment := func(n int) string { return fmt.Sprintf("%slive/4c000000-0011-4010-8000-%012d.json", root, n) }
	store.objects[segment(1)] = `{"version":1,"previous":null,"entries":[
		{"kind":"completion","providerState":{"token":"Bearer abc123"},"content":[{"type":"text","text":"first hidden"}]},
		{"kind":"call","tool":"search","ref":"one","outcome":"running","args":{"q":"one"}},
		{"kind":"call","tool":"search","ref":"two","outcome":"running","args":{"q":"two"}},
		{"kind":"call","tool":"ask","outcome":"approval_required","args":{"b":2,"a":1}},
		{"kind":"call","tool":"ask","outcome":"approval_required","ref":"p1","args":{"a":1}}
	]}`
	store.objects[segment(2)] = fmt.Sprintf(`{"version":1,"previous":%q,"post":true,"entries":[
		{"kind":"call","tool":"search","ref":"two","outcome":"done","args":{"ignored":true}}
	]}`, segment(1))
	store.objects[segment(3)] = fmt.Sprintf(`{"version":1,"previous":%q,"post":true,"entries":[
		{"kind":"call","tool":"search","outcome":"failed"}
	]}`, segment(2))
	store.objects[segment(4)] = fmt.Sprintf(`{"version":1,"previous":%q,"post":true,"entries":[
		{"kind":"call","tool":"search","ref":"one","outcome":"unmatched"}
	]}`, segment(3))
	store.objects[segment(5)] = fmt.Sprintf(`{"version":1,"previous":%q,"entries":[
		{"kind":"call","tool":"ask","outcome":"approval_required","args":{"a":1,"b":2}},
		{"kind":"call","tool":"ask","outcome":"approval_required","ref":"p1","args":{"a":2}},
		{"kind":"call","tool":"ask","outcome":"approval_required","ref":"p2"},
		{"kind":"note","content":"last grant_0123456789abcdef"}
	]}`, segment(4))
	setHead := func(status, key string) {
		t.Helper()
		if _, err := host.db.Exec(`UPDATE agent_run SET status=?, transcript_object=? WHERE id=?`, status, key, runID); err != nil {
			t.Fatal(err)
		}
	}
	setHead("running", segment(5))
	got, err := a.Transcript(t.Context(), runID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(store.keys, []string{segment(5), segment(4), segment(3), segment(2), segment(1)}) {
		t.Fatalf("read %v", store.keys)
	}
	if len(got) != 8 || got[1].Outcome != "failed" || got[2].Outcome != "done" || CanonicalJSON(got[2].Args) != `{"q":"two"}` ||
		got[3].Ref != "" || got[4].Ref != "p1" || got[5].Outcome != "unmatched" || got[6].Ref != "p2" || got[7].Content != "last [redacted]" {
		t.Fatalf("folded transcript: %+v", got)
	}
	if string(got[0].ProviderState) != `{"token":"[redacted]"}` || got[0].Content != `[{"type":"text","text":"first [redacted]"}]` {
		t.Fatalf("completion: %+v", got[0])
	}

	const legacy = "agent-runs/old.live.json"
	const archive = root + "archive/4c000000-0011-4010-8000-000000000000.json"
	store.objects[legacy] = `[{"kind":"completion","providerState":{"value":"hidden"}}]`
	store.objects[archive] = `[{"kind":"note","content":"archived"}]`
	setHead("running", legacy)
	got, err = a.Transcript(t.Context(), runID)
	if err != nil || len(got) != 1 || string(got[0].ProviderState) != `{"value":"[redacted]"}` {
		t.Fatalf("legacy transcript: %+v %v", got, err)
	}

	// Finish publishes the archive and retires the old head during a read.
	setHead("running", segment(5))
	store.beforeGet = func(key string) {
		if key == segment(4) {
			setHead("done", archive)
			delete(store.objects, key)
		}
	}
	got, err = a.Transcript(t.Context(), runID)
	if err != nil || len(got) != 1 || got[0].Content != "archived" {
		t.Fatalf("archive after finish: %+v %v", got, err)
	}
}

func TestTranscriptRejectsInvalidSegments(t *testing.T) {
	const head = "agent-runs/r/live/00000000-0000-4000-8000-000000000000.json"
	const previous = "agent-runs/r/live/00000000-0000-4000-8000-000000000001.json"
	for label, body := range map[string]string{
		"cycle":             fmt.Sprintf(`{"version":1,"previous":%q,"entries":[]}`, head),
		"cross run":         fmt.Sprintf(`{"version":1,"previous":%q,"entries":[]}`, strings.Replace(head, "/r/", "/other/", 1)),
		"path":              `{"version":1,"previous":"agent-runs/r/live/../test.json","entries":[]}`,
		"version":           `{"version":2,"previous":null,"entries":[]}`,
		"missing previous":  `{"version":1,"entries":[]}`,
		"null entries":      `{"version":1,"previous":null,"entries":null}`,
		"bad post":          `{"version":1,"previous":null,"post":true,"entries":[{"kind":"note"}]}`,
		"post flag":         `{"version":1,"previous":null,"post":false,"entries":[]}`,
		"array predecessor": fmt.Sprintf(`{"version":1,"previous":%q,"entries":[]}`, previous),
	} {
		t.Run(label, func(t *testing.T) {
			store := &transcriptObjects{objects: map[string]string{head: body, previous: "[]"}}
			if got, err := readTranscriptObject(t.Context(), store, "r", head); err == nil || got != nil {
				t.Fatalf("invalid chain returned %+v, %v", got, err)
			}
			if label != "array predecessor" && !slices.Equal(store.keys, []string{head}) {
				t.Errorf("followed invalid link: %v", store.keys)
			}
		})
	}
}
