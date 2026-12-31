package treetest

import (
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// RunRevisions runs the scenario of a history a person can use (#1360) over
// the servers command starts, on a database of ddl's: the changes that
// follow each other in one revision, a name, a list, a restore, and the
// worker that deletes the revisions whose days are over.
func RunRevisions(t *testing.T, a API, ddl string, command func() *exec.Cmd) {
	m := &memos{
		server: start(t, a, ddl, command),
		ann:    &caller{id: "00000000-0000-4000-8000-0000000000a1", host: hostOne},
		ben:    &caller{id: "00000000-0000-4000-8000-0000000000a2", host: hostOne},
		cat:    &caller{id: "00000000-0000-4000-8000-0000000000a3", host: hostOne},
	}
	for _, c := range []struct {
		name string
		run  func(*testing.T, *memos)
	}{
		{"changes that follow each other make one revision, with each who made them", folds},
		{"a pause, a name, a restore and a proposal each start a new one", ends},
		{"a list reads a page from either end, of the named ones and without data", lists},
		{"a restore puts back a whole version and nobody's access", restores},
		{"a restore of one field, and of one the table does not have", restoresOne},
		{"a revision keeps a memo's secret, a restore puts it back, and no answer shows it", secrets},
		{"who reads a memo reads its history and changes none of it", readers},
		{"two writers at once lose no change and make one revision", atOnce},
		{"a revision whose days are over goes, and a named one and the latest stay", keeps},
	} {
		t.Run(c.name, func(t *testing.T) { c.run(t, m) })
	}
}

// memos is the running API and who writes it: ann makes each memo, ben may
// edit those she shares with them, and cat may read them.
type memos struct {
	*server
	ann, ben, cat *caller
}

// memo is a memo as its routes answer it.
type memo struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Body     any    `json:"body"`
	Audience string `json:"audience"`
}

// revision is one of a memo's revisions.
type revision struct {
	Revision     int             `json:"revision"`
	Data         *map[string]any `json:"data"`
	CreatedBy    string          `json:"createdBy"`
	CreatedAt    int64           `json:"createdAt"`
	UpdatedAt    *int64          `json:"updatedAt"`
	Editors      []string        `json:"editors"`
	Name         string          `json:"name"`
	NamedBy      string          `json:"namedBy"`
	RestoredFrom int             `json:"restoredFrom"`
}

type page struct {
	Items []revision `json:"items"`
	Next  *string    `json:"next"`
}

type restored struct {
	Restored bool     `json:"restored"`
	Revision int      `json:"revision"`
	Fields   []string `json:"fields"`
}

func (m *memos) asks(t testing.TB, r request) answer {
	t.Helper()
	a, err := m.send(r)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// create makes one of ann's memos, which ben may edit and cat may read, and
// is its id.
func (m *memos) create(t testing.TB, title string, content any) string {
	t.Helper()
	return data[memo](t, m.asks(t, request{as: m.ann, method: "POST", path: "memos", body: body{
		"title": title, "body": content,
		"audience": "named", "audienceNamed": []string{base62(m.cat.id)}, "audienceEdit": []string{base62(m.ben.id)},
	}})).ID
}

func (m *memos) update(t testing.TB, as *caller, id string, patch body) {
	t.Helper()
	want(t, m.asks(t, request{as: as, method: "PATCH", path: "memos/" + id, body: patch}), "200")
}

func (m *memos) get(t testing.TB, id string) memo {
	t.Helper()
	return data[memo](t, m.asks(t, request{as: m.ann, method: "GET", path: "memos/" + id}))
}

// op asks the second server for an operation of a memo's Revisions.
func (m *memos) op(t testing.TB, as *caller, id, operation string, params body) answer {
	t.Helper()
	return m.asks(t, request{on: 1, as: as, method: "POST", path: "memo/" + id + "/revisions/" + operation, body: params})
}

// history is a memo's revisions, oldest first, without their data.
func (m *memos) history(t testing.TB, id string) []revision {
	t.Helper()
	return data[page](t, m.op(t, m.ann, id, "list-revisions", body{"data": false})).Items
}

func numbers(revisions []revision) []int {
	out := make([]int, len(revisions))
	for i, r := range revisions {
		out[i] = r.Revision
	}
	return out
}

// holds fails the test unless the memo has the revisions named.
func (m *memos) holds(t testing.TB, id string, want ...int) []revision {
	t.Helper()
	found := m.history(t, id)
	if got := numbers(found); !slices.Equal(got, want) {
		t.Fatalf("the memo has revisions %v, want %v", got, want)
	}
	return found
}

// revisions is the table of the memos' revisions, the memo's own rows of it.
func (m *memos) revisions(id string) string {
	return "memo_revisions_revisions WHERE CAST(memo_id AS TEXT) = '" + uuid(id) + "'"
}

// earlier is SQL's time some minutes ago.
func (m *memos) earlier(minutes int) string {
	if m.api.SQLite {
		return fmt.Sprintf("strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now', '-%d minutes')", minutes)
	}
	return fmt.Sprintf("now() - interval '%d minutes'", minutes)
}

// pause makes the memo's changes minutes old, as waiting does.
func (m *memos) pause(t testing.TB, id string, minutes int) {
	t.Helper()
	at := m.earlier(minutes)
	m.exec(t, "UPDATE memo_revisions_revisions SET created_at = "+at+", updated_at = CASE WHEN updated_at IS NULL THEN NULL ELSE "+at+" END WHERE CAST(memo_id AS TEXT) = '"+uuid(id)+"'")
}

func folds(t *testing.T, m *memos) {
	id := m.create(t, "F", nil)
	for _, title := range []string{"Fo", "Fol", "Fold", "Folds"} {
		m.update(t, m.ann, id, body{"title": title})
	}
	one := m.holds(t, id, 1)[0]
	if one.UpdatedAt == nil || *one.UpdatedAt < one.CreatedAt || !slices.Equal(one.Editors, []string{one.CreatedBy}) {
		t.Errorf("ann's five changes made %+v", one)
	}
	m.update(t, m.ben, id, body{"body": map[string]any{"by": "ben"}})
	one = m.holds(t, id, 1)[0]
	if len(one.Editors) != 2 || one.Editors[0] != one.CreatedBy || one.Editors[1] == one.CreatedBy {
		t.Errorf("the editors are %v, want ann and then ben", one.Editors)
	}
	if one.Data != nil {
		t.Errorf("a list without data holds %v", *one.Data)
	}
	whole := data[revision](t, m.op(t, m.cat, id, "get-revision", body{"revision": 1}))
	if whole.Data == nil || (*whole.Data)["title"] != "Folds" || !reflect.DeepEqual((*whole.Data)["body"], map[string]any{"by": "ben"}) {
		t.Errorf("revision 1 is %+v, want the memo as it is", whole)
	}
}

func ends(t *testing.T, m *memos) {
	id := m.create(t, "Ends", nil)
	m.pause(t, id, 4)
	m.update(t, m.ann, id, body{"title": "Ends 1"})
	m.holds(t, id, 1)
	// A minute past the five, since the database's clock, which pause reads,
	// may be a little ahead of the server's.
	m.pause(t, id, 6)
	m.update(t, m.ann, id, body{"title": "Ends 2"})
	m.holds(t, id, 1, 2)

	named := data[revision](t, m.op(t, m.ben, id, "name-revision", body{"revision": 2, "name": " Sent "}))
	if named.Name != "Sent" || named.NamedBy == "" || named.NamedBy == named.CreatedBy {
		t.Errorf("the named revision is %+v", named)
	}
	m.update(t, m.ann, id, body{"title": "Ends 3"})
	m.holds(t, id, 1, 2, 3)
	// A name of null takes it away.
	want(t, m.op(t, m.ann, id, "name-revision", body{"revision": 1, "name": "First"}), "200")
	if bare := data[revision](t, m.op(t, m.ann, id, "name-revision", body{"revision": 1, "name": nil})); bare.Name != "" || bare.NamedBy != "" {
		t.Errorf("the revision whose name was taken away is %+v", bare)
	}
	want(t, m.op(t, m.ann, id, "name-revision", body{"revision": 1}), "400 invalid_argument")

	if got := data[restored](t, m.op(t, m.ann, id, "restore-revision", body{"revision": 2})); !got.Restored || got.Revision != 4 {
		t.Errorf("the restore answered %+v", got)
	}
	m.update(t, m.ann, id, body{"title": "Ends 5"})
	found := m.holds(t, id, 1, 2, 3, 4, 5)
	if found[3].RestoredFrom != 2 {
		t.Errorf("the restore made %+v", found[3])
	}

	want(t, m.op(t, m.ann, id, "propose", body{"patch": body{"title": "Ends 7"}}), "200")
	m.update(t, m.ann, id, body{"title": "Ends 6"})
	m.holds(t, id, 1, 2, 3, 4, 5, 6)
	// No caller here holds memos.review.
	want(t, m.op(t, m.ann, id, "approve", body{"proposal": 1}), "403 forbidden")
}

func lists(t *testing.T, m *memos) {
	id := m.create(t, "Lists 1", nil)
	for n := 2; n <= 5; n++ {
		m.pause(t, id, 10)
		m.update(t, m.ann, id, body{"title": fmt.Sprintf("Lists %d", n)})
	}
	want(t, m.op(t, m.ann, id, "name-revision", body{"revision": 2, "name": "Second"}), "200")
	want(t, m.op(t, m.ann, id, "name-revision", body{"revision": 4, "name": "Fourth"}), "200")
	for _, c := range []struct {
		params body
		pages  [][]int
	}{
		{body{"limit": 2}, [][]int{{1, 2}, {3, 4}, {5}}},
		{body{"limit": 2, "newest": true}, [][]int{{5, 4}, {3, 2}, {1}}},
		{body{"limit": 2, "newest": true, "data": false}, [][]int{{5, 4}, {3, 2}, {1}}},
		{body{"limit": 1, "named": true}, [][]int{{2}, {4}}},
		{body{"limit": 1, "named": true, "newest": true, "data": false}, [][]int{{4}, {2}}},
	} {
		asked := body{}
		for name, value := range c.params {
			asked[name] = value
		}
		for i, want := range c.pages {
			got := data[page](t, m.op(t, m.cat, id, "list-revisions", asked))
			if !slices.Equal(numbers(got.Items), want) {
				t.Errorf("page %d of %v is %v, want %v", i+1, c.params, numbers(got.Items), want)
			}
			for _, r := range got.Items {
				if held := r.Data != nil; held != (c.params["data"] == nil) {
					t.Errorf("revision %d of %v holds data: %v", r.Revision, c.params, held)
				} else if held && (*r.Data)["title"] != fmt.Sprintf("Lists %d", r.Revision) {
					t.Errorf("revision %d of %v holds %v", r.Revision, c.params, *r.Data)
				}
			}
			if last := i == len(c.pages)-1; last != (got.Next == nil) {
				t.Fatalf("page %d of %v names a next page: %v", i+1, c.params, got.Next != nil)
			} else if !last {
				asked["cursor"] = *got.Next
			}
		}
	}
	first := data[page](t, m.op(t, m.ann, id, "list-revisions", body{"limit": 1}))
	want(t, m.op(t, m.ann, id, "list-revisions", body{"newest": true, "cursor": *first.Next}), "400 invalid_argument")
}

func restores(t *testing.T, m *memos) {
	first := map[string]any{"kind": "doc", "part": map[string]any{"a": 1.0}}
	id := m.create(t, "Restore", first)
	m.pause(t, id, 10)
	// The version to leave adds members at both depths.
	m.update(t, m.ben, id, body{"title": "Changed", "body": map[string]any{"kind": "doc", "part": map[string]any{"a": 2.0, "b": 3.0}, "more": true}})
	m.holds(t, id, 1, 2)
	// ann takes ben's edit away and shares it with everyone, which no
	// restore undoes.
	m.exec(t, "UPDATE memo SET audience = 'everyone' WHERE CAST(id AS TEXT) = '"+uuid(id)+"'")
	got := data[restored](t, m.op(t, m.ann, id, "restore-revision", body{"revision": 1}))
	if !got.Restored || got.Revision != 3 || !slices.Equal(got.Fields, []string{"title", "body"}) {
		t.Errorf("the restore answered %+v", got)
	}
	if row := m.get(t, id); row.Title != "Restore" || !reflect.DeepEqual(row.Body, any(first)) || row.Audience != "everyone" {
		t.Errorf("the restored memo is %+v", row)
	}
	whole := data[revision](t, m.op(t, m.ann, id, "get-revision", body{"revision": 3}))
	if whole.RestoredFrom != 1 || !reflect.DeepEqual((*whole.Data)["body"], any(first)) {
		t.Errorf("the restore's revision is %+v", whole)
	}
	// What the memo holds already writes nothing.
	got = data[restored](t, m.op(t, m.ann, id, "restore-revision", body{"revision": 1}))
	if got.Restored || got.Revision != 3 || len(got.Fields) != 0 {
		t.Errorf("a restore of what the memo holds answered %+v", got)
	}
	m.holds(t, id, 1, 2, 3)
}

func restoresOne(t *testing.T, m *memos) {
	id := m.create(t, "One", map[string]any{"n": 1.0})
	m.pause(t, id, 10)
	m.update(t, m.ann, id, body{"title": "Two", "body": map[string]any{"n": 2.0}})
	got := data[restored](t, m.op(t, m.ben, id, "restore-revision", body{"revision": 1, "fields": []string{"body"}}))
	if !slices.Equal(got.Fields, []string{"body"}) {
		t.Errorf("the restore answered %+v", got)
	}
	if row := m.get(t, id); row.Title != "Two" || !reflect.DeepEqual(row.Body, any(map[string]any{"n": 1.0})) {
		t.Errorf("the memo is %+v, want its title kept and its body back", row)
	}
	want(t, m.op(t, m.ann, id, "restore-revision", body{"revision": 1, "fields": []string{"audience"}}), "409 not_restorable")
	want(t, m.op(t, m.ann, id, "restore-revision", body{"revision": 1, "fields": []string{"colour"}}), "400 invalid_argument")
	want(t, m.op(t, m.ann, id, "restore-revision", body{"revision": 9}), "404 not_found")
}

// secrets: the passcode is in each revision and in a proposal, as the
// database has them, and in no answer about either.
func secrets(t *testing.T, m *memos) {
	id := m.create(t, "Secret", nil)
	m.update(t, m.ann, id, body{"passcode": "tulip-one"})
	m.pause(t, id, 10)
	m.update(t, m.ann, id, body{"title": "Secret 2", "passcode": "tulip-two"})
	m.holds(t, id, 1, 2)
	kept := func(passcode string) {
		t.Helper()
		if n := m.count(t, "memo WHERE CAST(id AS TEXT) = '"+uuid(id)+"' AND passcode = '"+passcode+"'"); n != "1" {
			t.Errorf("the memo's passcode is not %s", passcode)
		}
	}
	kept("tulip-two")
	hides := func(a answer) answer {
		t.Helper()
		if want(t, a, "200"); strings.Contains(a.text, "tulip") {
			t.Errorf("%s answers a passcode: %s", a.asked, a.text)
		}
		return a
	}
	for _, as := range []*caller{m.ann, m.cat} {
		listed := data[page](t, hides(m.op(t, as, id, "list-revisions", body{})))
		if len(listed.Items) != 2 || listed.Items[0].Data == nil || (*listed.Items[0].Data)["title"] != "Secret" {
			t.Errorf("the list is %+v, want both revisions and their titles", listed)
		}
		whole := data[revision](t, hides(m.op(t, as, id, "get-revision", body{"revision": 2})))
		if whole.Data == nil || (*whole.Data)["title"] != "Secret 2" {
			t.Errorf("revision 2 is %+v, want its title", whole)
		}
	}
	hides(m.op(t, m.ann, id, "name-revision", body{"revision": 1, "name": "First"}))

	got := data[restored](t, hides(m.op(t, m.ann, id, "restore-revision", body{"revision": 1})))
	if !got.Restored || !slices.Equal(got.Fields, []string{"title", "passcode"}) {
		t.Errorf("the restore answered %+v", got)
	}
	kept("tulip-one")

	type proposal struct {
		Patch   map[string]any `json:"patch"`
		Secrets []string       `json:"secrets"`
	}
	shown := func(p proposal) {
		t.Helper()
		if !reflect.DeepEqual(p, proposal{Patch: map[string]any{"title": "Secret 3"}, Secrets: []string{"passcode"}}) {
			t.Errorf("the proposal is %+v, want its title and the name of the secret it changes", p)
		}
	}
	shown(data[proposal](t, hides(m.op(t, m.ann, id, "propose", body{"patch": body{"title": "Secret 3", "passcode": "tulip-three"}}))))
	listed := data[struct {
		Items []proposal `json:"items"`
	}](t, hides(m.op(t, m.cat, id, "list-proposals", body{})))
	if len(listed.Items) != 1 {
		t.Fatalf("the memo has %d proposals, want 1", len(listed.Items))
	}
	shown(listed.Items[0])
	kept("tulip-one")
}

func readers(t *testing.T, m *memos) {
	id := m.create(t, "Read", nil)
	if got := data[page](t, m.op(t, m.cat, id, "list-revisions", body{})); !slices.Equal(numbers(got.Items), []int{1}) {
		t.Errorf("cat reads %+v", got)
	}
	want(t, m.op(t, m.cat, id, "name-revision", body{"revision": 1, "name": "Mine"}), "403 forbidden")
	want(t, m.op(t, m.cat, id, "restore-revision", body{"revision": 1}), "403 forbidden")
	if named := m.holds(t, id, 1)[0]; named.Name != "" {
		t.Errorf("cat named the revision: %+v", named)
	}
}

// atOnce: each server folds under the row's lock, so neither writes a
// revision the other has read.
func atOnce(t *testing.T, m *memos) {
	id := m.create(t, "At once", nil)
	const each = 10
	failed := make(chan error, 2)
	for i, as := range []*caller{m.ann, m.ben} {
		go func() {
			for n := range each {
				patch := body{"title": fmt.Sprintf("At once %d", n)}
				if as == m.ben {
					patch = body{"body": map[string]any{"n": n}}
				}
				sent := request{on: i, as: as, method: "PATCH", path: "memos/" + id, body: patch}
				got, err := m.send(sent)
				// The TypeScript route holds a write to the version it
				// read, so one that lost writes nothing and is sent again.
				for err == nil && got.refusal() == "409 conflict" {
					got, err = m.send(sent)
				}
				if err == nil && got.status != 200 {
					err = fmt.Errorf("%s: %s", got.asked, got.text)
				}
				if err != nil {
					failed <- err
					return
				}
			}
			failed <- nil
		}()
	}
	for range 2 {
		if err := <-failed; err != nil {
			t.Fatal(err)
		}
	}
	one := m.holds(t, id, 1)[0]
	if len(one.Editors) != 2 {
		t.Errorf("the editors are %v, want both", one.Editors)
	}
	whole := data[revision](t, m.op(t, m.ann, id, "get-revision", body{"revision": 1}))
	if (*whole.Data)["title"] != "At once 9" || !reflect.DeepEqual((*whole.Data)["body"], any(map[string]any{"n": 9.0})) {
		t.Errorf("the revision is %v, want the last change of each", *whole.Data)
	}
}

func keeps(t *testing.T, m *memos) {
	id, other := m.create(t, "Keeps 1", nil), m.create(t, "Keeps other", nil)
	for n := 2; n <= 5; n++ {
		m.pause(t, id, 10)
		m.update(t, m.ann, id, body{"title": fmt.Sprintf("Keeps %d", n)})
	}
	want(t, m.op(t, m.ann, id, "name-revision", body{"revision": 2, "name": "Second"}), "200")
	queue := "memo_deadline_queue WHERE CAST(row_key AS TEXT) = '" + uuid(id) + "'"
	if n := m.count(t, queue); n != "1" {
		t.Fatalf("the memo has %s deadlines, want 1", n)
	}
	// Thirty-one days pass for all but revision 5, so 4 is as old as the
	// others and was replaced just now: its days start there.
	m.exec(t, "UPDATE memo_revisions_revisions SET created_at = "+m.earlier(31*24*60)+" WHERE CAST(memo_id AS TEXT) = '"+uuid(id)+"' AND revision <= '0000000004'")
	due := func() {
		// A deadline fires no earlier than the time it was armed for, so
		// that moves the thirty-one days too.
		m.exec(t, "UPDATE memo_deadline_queue SET \"at\" = \"at\" - 2678400000, due_at = "+m.earlier(1)+" WHERE CAST(row_key AS TEXT) = '"+uuid(id)+"'")
	}
	due()
	until(t, "the worker's delete", func() bool { return m.count(t, m.revisions(id)) == "3" })
	m.holds(t, id, 2, 4, 5)
	refused := want(t, m.op(t, m.ann, id, "get-revision", body{"revision": 1}), "404 not_found")
	if !strings.Contains(refused.text, "no longer keeps revision 1") {
		t.Errorf("a revision that is gone answers %s", refused.text)
	}
	// Thirty-one more days, and the latest stays with the named one.
	m.exec(t, "UPDATE memo_revisions_revisions SET created_at = "+m.earlier(31*24*60)+" WHERE CAST(memo_id AS TEXT) = '"+uuid(id)+"'")
	until(t, "the next deadline", func() bool { return m.count(t, queue) == "1" })
	due()
	until(t, "the worker's second delete", func() bool { return m.count(t, m.revisions(id)) == "2" })
	m.holds(t, id, 2, 5)
	m.holds(t, other, 1)
	if row := m.get(t, id); row.Title != "Keeps 5" {
		t.Errorf("the memo is %+v after its history went", row)
	}
}
