package rules_test

import (
	"context"
	"encoding/json"
	"testing"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/rules/go/internal/rulestest"
)

// A neighbor read (#1316), as Ordered's moveBefore and moveAfter ask it:
// the one live row whose use's field holds the nearest value below or
// above a value, by its bytes (an upper-case letter before every
// lower-case one, whatever the database's collation), never a row that
// holds the value; of rows that hold one value the first by key; a key in
// except aside; among the rows equal keeps; a soft-deleted row and a row
// that holds none left out; none for a value that is no string and for a
// type the layout lacks. A field that is no string column, a field the
// use lacks and a side that is none are the adapter's own failure, and so
// is the read under a lock on a store that fences its reads.
func TestTheCoreReadsARowsNeighborInAFieldsOrder(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		createJobs(t, db)
		insertJob(t, db, "j1", "a", "abe", 1, false)
		insertJob(t, db, "j2", "b", "abe", 2, false)
		insertJob(t, db, "j3", "c", "Zed", 3, false)
		insertJob(t, db, "j4", "d", "bob", 4, false)
		insertJob(t, db, "j5", "e", "", 5, false)
		insertJob(t, db, "j6", "f", "abc", 6, true)
		layout := jobLayout(false, true)
		neighbor := func(members map[string]any) string {
			request := map[string]any{"kind": "neighbor", "type": "Job", "useId": "Lease", "field": "holder"}
			for name, value := range members {
				request[name] = value
			}
			return string(jsonOf(t, request))
		}
		read := func(lock bool, requests ...string) (*scripted, error) {
			steps := []string{}
			if lock {
				steps = append(steps, `{"lock":["Job/x"]}`)
			}
			text := "["
			for i, request := range requests {
				if i > 0 {
					text += ","
				}
				text += request
			}
			steps = append(steps, `{"read":`+text+`]}`, changed(""))
			core := script(t, steps...)
			err := inTx(t, db, jobHost(core, layout), nil, func(host rules.Host, _ *rulestest.Tx) error {
				_, err := rules.Execute(context.Background(), host, "Job", rules.Command{Caller: alice, Now: 1000000, Action: rules.Action{Kind: rules.ActionOperation, Key: "j1", UseID: "Lease", Operation: "expire"}}, nil)
				return err
			})
			return core, err
		}

		cases := []struct {
			members map[string]any
			want    string
		}{
			{map[string]any{"value": "abe", "side": "before"}, "j3"},
			{map[string]any{"value": "abe", "side": "after"}, "j4"},
			{map[string]any{"value": "Zed", "side": "after"}, "j1"},
			{map[string]any{"value": "Zed", "side": "after", "except": []string{"j1"}}, "j2"},
			{map[string]any{"value": "Zed", "side": "after", "except": []string{"j1", "j2"}}, "j4"},
			{map[string]any{"value": "bob", "side": "before"}, "j1"},
			{map[string]any{"value": "bob", "side": "before", "equal": map[string]any{"title": "b"}}, "j2"},
			{map[string]any{"value": "bob", "side": "before", "equal": map[string]any{"title": "d"}}, ""},
			{map[string]any{"value": "a", "side": "before"}, "j3"},
			{map[string]any{"value": "zz", "side": "before"}, "j4"},
			{map[string]any{"value": "Zed", "side": "before"}, ""},
			{map[string]any{"value": "bob", "side": "after"}, ""},
			{map[string]any{"value": 7, "side": "after"}, ""},
			{map[string]any{"type": "Session", "value": "abe", "side": "after"}, ""},
		}
		var requests []string
		for _, c := range cases {
			requests = append(requests, neighbor(c.members))
		}
		core, err := read(false, requests...)
		if err != nil {
			t.Fatal(err)
		}
		reads := core.answers[1].Reads
		if len(reads) != len(cases) {
			t.Fatalf("the core was answered %d reads, want %d", len(reads), len(cases))
		}
		for i, c := range cases {
			answer := reads[i].Answer
			if answer.Kind != rules.ReadKindLinked || answer.Linked == nil || answer.Linked.More {
				t.Fatalf("%s was answered %s", requests[i], jsonOf(t, answer))
			}
			got := ""
			if len(answer.Linked.Rows) == 1 {
				got = answer.Linked.Rows[0].Key
				var holder string
				if err := json.Unmarshal(answer.Linked.Rows[0].Row.Owned["Lease"]["holder"], &holder); err != nil || holder == "" {
					t.Errorf("%s answered a row with no holder: %s", requests[i], jsonOf(t, answer))
				}
			} else if len(answer.Linked.Rows) > 1 {
				t.Errorf("%s answered %d rows", requests[i], len(answer.Linked.Rows))
			}
			if got != c.want {
				t.Errorf("%s answered %q, want %q", requests[i], got, c.want)
			}
		}
		// The request the core is answered is the one it asked, member for
		// member.
		wantJSON(t, "the request", reads[3].Request, `{"kind":"neighbor","type":"Job","useId":"Lease","field":"holder","value":"Zed","side":"after","except":["j1"]}`)

		_, err = read(false, neighbor(map[string]any{"field": "token", "value": "1", "side": "after"}))
		wantRefusal(t, err, rules.Refusal{Code: rules.CodeInternal, Status: 500, Class: "Error", Message: "rules: the adapter reads a neighbor in the order of a string field alone, and Job.leaseToken is Generic.Int64"})
		_, err = read(false, neighbor(map[string]any{"field": "active", "value": "x", "side": "after"}))
		wantRefusal(t, err, rules.Refusal{Code: rules.CodeInternal, Status: 500, Class: "Error", Message: "rules: Job's use Lease (Lease) has no field active in the behaviors' layout"})
		_, err = read(false, neighbor(map[string]any{"value": "abe", "side": "beside"}))
		wantRefusal(t, err, rules.Refusal{Code: rules.CodeInternal, Status: 500, Class: "Error", Message: `rules: a neighbor read of Job names the side "beside", which is neither before nor after`})

		// Under a lock, Postgres answers it under the advisory lock; a
		// store that fences its reads has no check for it and refuses.
		_, err = read(true, neighbor(map[string]any{"value": "abe", "side": "after"}))
		if db.Dialect == rules.DialectSQLite {
			wantRefusal(t, err, rules.Refusal{Code: rules.CodeInternal, Status: 500, Class: "Error", Message: "rules: a neighbor read under a lock of rows of Job cannot be checked when the command writes on a store that holds no lock (D103)"})
		} else if err != nil {
			t.Errorf("a neighbor read under a lock: %v", err)
		}
	})
}

// A neighbor read reads back as the core wrote it: its equal and its
// except absent when it has none, its value the JSON it is.
func TestANeighborReadMarshalsItsMembers(t *testing.T) {
	for _, text := range []string{
		`{"kind":"neighbor","type":"Row","useId":"rank","field":"position","equal":{"sheetId":"s1"},"value":"V","side":"before","except":["r3"]}`,
		`{"kind":"neighbor","type":"Row","useId":"rank","field":"position","value":"V","side":"after"}`,
	} {
		var request rules.ReadRequest
		if err := json.Unmarshal([]byte(text), &request); err != nil {
			t.Fatal(err)
		}
		if got := string(jsonOf(t, request)); got != text {
			t.Errorf("a neighbor read reads back as %s, want %s", got, text)
		}
	}
	if _, err := json.Marshal(rules.ReadRequest{Kind: rules.ReadKindNeighbor, Type: "Row", Value: "{"}); err == nil {
		t.Error("a neighbor read of a value that is no JSON marshalled")
	}
}
