package ruleshandler

// A batch (#1317) over the Go host's SQLite store: several writes of rows
// as one request, an item at a time in the one transaction, so an item
// reads what the ones before it wrote; the first item refused refuses the
// batch, names the item and takes back what the items before it wrote.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

const sheetType = `{"name":"Sheet","fields":[{"name":"id","typeRef":{"name":"string"},"key":true},{"name":"title","typeRef":{"name":"string"},"required":true,"unique":true}]}`

const rowType = `{"name":"Row","fields":[{"name":"id","typeRef":{"name":"string"},"key":true},{"name":"sheet","typeRef":{"name":"Sheet"},"relation":{"type":"Sheet"}},{"name":"title","typeRef":{"name":"string"}}],"behaviors":[{"name":"Ordered","field":"rank","config":{}}]}`

func TestABatchAppliesItsItemsInOneTransaction(t *testing.T) {
	store := openStore(t, ":memory:")
	for _, request := range []string{
		`{"kind":"define","document":` + sheetType + `}`,
		`{"kind":"publish","type":"Sheet"}`,
		`{"kind":"define","document":` + rowType + `}`,
		`{"kind":"publish","type":"Row"}`,
	} {
		if outcome := serveAs(t, store, 1, request); !outcome.OK() {
			t.Fatalf("%s: %s", request, text(t, outcome.Refused))
		}
	}
	// A sheet, rows on it, which read the sheet the batch made and the
	// rows before them, and a patch of a row the batch made.
	outcome := serveAs(t, store, 1, `{"kind":"batch","items":[
		{"kind":"create","type":"Sheet","data":{"id":"s1","title":"Budget"}},
		{"kind":"create","type":"Row","data":{"id":"a","sheetId":"s1","title":"a"}},
		{"kind":"create","type":"Row","data":{"id":"b","sheetId":"s1","title":"b"}},
		{"kind":"create","type":"Row","data":{"id":"c","sheetId":"s1","title":"c"}},
		{"kind":"update","type":"Row","id":"a","patch":{"title":"A"},"expectedVersion":1}
	]}`)
	if !outcome.OK() {
		t.Fatalf("the batch was refused: %s", text(t, outcome.Refused))
	}
	var answered struct {
		Results []struct {
			ID      string `json:"id"`
			Title   string `json:"title"`
			Version int    `json:"_version"`
		} `json:"results"`
	}
	if err := json.Unmarshal(outcome.Response, &answered); err != nil {
		t.Fatal(err)
	}
	if len(answered.Results) != 5 || answered.Results[4].Title != "A" || answered.Results[4].Version != 2 {
		t.Fatalf("the batch answered %s", outcome.Response)
	}
	titles := func() string {
		listed := serveAs(t, store, 1, `{"kind":"list","type":"Row"}`)
		var page struct {
			Items []struct {
				Title string `json:"title"`
			} `json:"items"`
		}
		if err := json.Unmarshal(listed.Response, &page); err != nil {
			t.Fatal(err)
		}
		var titles []string
		for _, item := range page.Items {
			titles = append(titles, item.Title)
		}
		return strings.Join(titles, ",")
	}
	if got := titles(); got != "A,b,c" {
		t.Fatalf("the rows stand as %s, not in the order of the batch's items", got)
	}

	// The third item holds a title a sheet of the batch holds: it refuses
	// the batch, and the two before it are taken back.
	respond := &Respond{Answer: map[string]string{"kind": "data"}, RequestID: "q7"}
	id, key := fresh()
	refused, err := Serve(context.Background(), store, json.RawMessage(`{"kind":"batch","items":[
		{"kind":"delete","type":"Row","id":"b"},
		{"kind":"create","type":"Sheet","data":{"id":"s2","title":"Plan"}},
		{"kind":"create","type":"Sheet","data":{"id":"s3","title":"Plan"}}
	]}`), Context{Caller: alice, Now: 1, Request: id, ID: key}, ServeOptions{Respond: respond})
	if err != nil {
		t.Fatal(err)
	}
	if refused.OK() || refused.Refused.Code != "conflict" || !strings.HasPrefix(refused.Refused.Message, "batch item 2 (create Sheet): ") {
		t.Fatalf("the batch came to %s", text(t, refused))
	}
	var details struct {
		Item int `json:"item"`
	}
	if err := json.Unmarshal(refused.Refused.Details, &details); err != nil || details.Item != 2 {
		t.Fatalf("the refusal's details are %s (%v)", refused.Refused.Details, err)
	}
	// The response the handler writes it as, asked for.
	if refused.HTTP == nil || refused.HTTP.Status != 409 || !strings.Contains(refused.HTTP.Body, `"item":2`) {
		t.Fatalf("the refusal is written as %s", text(t, refused.HTTP))
	}
	if got := titles(); got != "A,b,c" {
		t.Fatalf("a refused batch left the rows as %s", got)
	}
	if gone := serveAs(t, store, 1, `{"kind":"get","type":"Sheet","id":"s2"}`); gone.OK() || gone.Refused.Code != "not_found" {
		t.Fatalf("a refused batch left s2: %s", text(t, gone))
	}
	// A batch that applies, written as the envelope's data.
	id, key = fresh()
	applied, err := Serve(context.Background(), store, json.RawMessage(`{"kind":"batch","items":[
		{"kind":"delete","type":"Row","id":"b"},
		{"kind":"create","type":"Sheet","data":{"id":"s2","title":"Plan"}}
	]}`), Context{Caller: alice, Now: 1, Request: id, ID: key}, ServeOptions{Respond: respond})
	if err != nil {
		t.Fatal(err)
	}
	if !applied.OK() || applied.HTTP == nil || applied.HTTP.Status != 200 || !strings.Contains(applied.HTTP.Body, `"results":[`) {
		t.Fatalf("the batch came to %s", text(t, applied))
	}
	if got := titles(); got != "A,c" {
		t.Fatalf("the rows stand as %s", got)
	}
}
