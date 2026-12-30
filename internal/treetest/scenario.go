package treetest

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// Run runs the scenario over the servers command starts, on a database of
// ddl's.
func Run(t *testing.T, a API, ddl string, command func() *exec.Cmd) {
	s := start(t, a, ddl, command)
	for _, table := range a.Tables {
		w := &tree{server: s, Table: table}
		w.ann = &caller{id: "00000000-0000-4000-8000-0000000000a1", host: hostOne}
		w.ben = &caller{id: "00000000-0000-4000-8000-0000000000a2", host: hostOne}
		w.eve = &caller{id: "00000000-0000-4000-8000-0000000000a3", host: hostTwo}
		t.Run(table.Name, func(t *testing.T) {
			for _, c := range cases {
				if c.when == nil || c.when(table) {
					t.Run(c.name, func(t *testing.T) { c.run(t, w) })
				}
			}
		})
	}
}

// tree is one of the API's trees and who writes it. ann and ben share a
// tenant, and eve is another's.
type tree struct {
	*server
	Table
	ann, ben, eve *caller
}

type body = map[string]any

// row is a row as its routes answer it.
type row struct {
	ID        string  `json:"id"`
	ParentID  *string `json:"parentId"`
	Title     string  `json:"title"`
	DeletedAt *string `json:"deletedAt"`
	DeletedBy *string `json:"deletedBy"`
}

func (r row) parent() string {
	if r.ParentID == nil {
		return ""
	}
	return *r.ParentID
}

var cases = []struct {
	name string
	when func(Table) bool
	run  func(*testing.T, *tree)
}{
	{"a delete takes the rows below and a restore brings them back", nil, wholeRestore},
	{"one row a delete took restores alone, with its own part", nil, partRestore},
	{"a restore names a new parent, and one that is deleted is refused", nil, newParent},
	{"a move takes null for the top, and needs a parent", nil, moves},
	{"a tool's move takes null for the top, and needs a parent", nil, toolMoves},
	{"a copy takes null for the top", nil, copyToTop},
	{"a copy reads its rows and belongs to who makes it", func(t Table) bool { return t.Levels }, copyOfRead},
	{"a purge deletes at its time the row and all deleted below it", nil, purge},
	{"a purge of a row restored meanwhile deletes nothing", nil, purgeOfRestored},
	{"a purge leaves a live row under a deleted one, at the top", nil, purgeOverLive},
	{"a row's id names it in either of its forms", nil, bothForms},
	{"a restore and a purge at once leave the whole tree or none of it", nil, restoreAgainstPurge},
	{"two moves at once never close a cycle", nil, cycles},
	{"a create under a row that is being deleted is never left live", nil, createAgainstDelete},
	{"a delete that would take a row its caller may not write takes none", func(t Table) bool { return t.Levels }, outOfReach},
	{"a restore its caller would lose the row by is refused, and takes a parent", func(t Table) bool { return t.Levels }, lostByRestore},
	{"another tenant's rows are not found and not touched", func(t Table) bool { return t.Tenant }, otherTenant},
	{"the history holds each row a command took", func(t Table) bool { return t.Versioned }, history},
	{"a thousand rows", func(t Table) bool { return !t.Tenant }, thousand},
}

// ask sends the first server ann's request.
func (w *tree) ask(t testing.TB, method, path string, sent any) answer {
	t.Helper()
	return w.asks(t, request{as: w.ann, method: method, path: path, body: sent})
}

func (w *tree) asks(t testing.TB, r request) answer {
	t.Helper()
	a, err := w.send(r)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// want fails the test unless a is refused as said, or answered for "200".
func want(t testing.TB, a answer, refusal string) answer {
	t.Helper()
	if got := strings.TrimSpace(a.refusal()); got != refusal {
		t.Fatalf("%s: %s, want %s: %s", a.asked, got, refusal, a.text)
	}
	return a
}

func data[T any](t testing.TB, a answer) T {
	t.Helper()
	want(t, a, "200")
	var out T
	if err := json.Unmarshal(a.body.Data, &out); err != nil {
		t.Fatalf("%s: %v: %s", a.asked, err, a.text)
	}
	return out
}

// create makes a row, and is its id.
func (w *tree) create(t testing.TB, title, parent string) string {
	t.Helper()
	return w.created(t, w.ann, title, parent, nil)
}

func (w *tree) created(t testing.TB, as *caller, title, parent string, more body) string {
	t.Helper()
	sent := body{"title": title}
	if parent != "" {
		sent["parentId"] = parent
	}
	for name, value := range more {
		sent[name] = value
	}
	return data[row](t, w.asks(t, request{as: as, method: "POST", path: w.Plural, body: sent})).ID
}

func (w *tree) get(t testing.TB, id string) row {
	t.Helper()
	return data[row](t, w.ask(t, "GET", w.Plural+"/"+id, nil))
}

func (w *tree) delete(t testing.TB, id string) {
	t.Helper()
	want(t, w.ask(t, "DELETE", w.Plural+"/"+id, nil), "200")
}

func (w *tree) restore(t testing.TB, id string, patch body) row {
	t.Helper()
	return data[row](t, w.ask(t, "POST", w.Plural+"/"+id+"/restore", orEmpty(patch)))
}

func orEmpty(patch body) body {
	if patch == nil {
		return body{}
	}
	return patch
}

// op is a behavior's operation of a row.
func (w *tree) op(id, operation string) string { return w.Name + "/" + id + "/" + operation }

func (w *tree) list(t testing.TB, as *caller, path string) []row {
	t.Helper()
	return data[struct{ Items []row }](t, w.asks(t, request{as: as, method: "GET", path: path})).Items
}

func titles(rows []row) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Title
	}
	return out
}

// children fails the test unless the live rows under id are those named, in
// their order.
func (w *tree) children(t testing.TB, id string, want ...string) {
	t.Helper()
	rows := w.list(t, w.ann, w.Plural+"?filter[parentId]="+id)
	if got := titles(rows); !slices.Equal(got, want) {
		t.Errorf("the rows under %s are %v, want %v", w.titleOf(t, id), got, want)
	}
}

func (w *tree) titleOf(t testing.TB, id string) string {
	return strings.Join(w.read(t, fmt.Sprintf("SELECT title FROM %s WHERE id = '%s'", w.Name, uuid(id))), "")
}

// trash fails the test unless the case's entries of the trash, those whose
// title starts with prefix, are those named, in their order.
func (w *tree) trash(t testing.TB, prefix string, want ...string) {
	t.Helper()
	got := titles(w.list(t, w.ann, "trash/"+w.Plural))
	got = slices.DeleteFunc(got, func(title string) bool { return !strings.HasPrefix(title, prefix) })
	if !slices.Equal(got, want) {
		t.Errorf("the trash holds %v, want %v", got, want)
	}
}

// rows is what SQL reads of the case's rows, in the order of their titles:
// each title, whether it is live, and the title of the row whose delete took
// it, which the row names by its key as the routes write it.
func (w *tree) rows(t testing.TB, prefix string) string {
	t.Helper()
	read := w.read(t, fmt.Sprintf(`SELECT CAST(id AS TEXT) || '|' || title || CASE WHEN deleted_at IS NULL THEN ' live' ELSE ' deleted' END || '|' || COALESCE(tree_deleted_with, '')
		FROM %s WHERE title LIKE '%s%%' ORDER BY title`, w.Name, prefix))
	names, out := map[string]string{}, make([]string, len(read))
	for _, line := range read {
		fields := strings.Split(line, "|")
		names[base62(fields[0])] = fields[1][:strings.LastIndex(fields[1], " ")]
	}
	for i, line := range read {
		fields := strings.Split(line, "|")
		out[i] = fields[1]
		if with := fields[2]; with != "" {
			out[i] += " with " + names[with]
		}
	}
	return strings.Join(out, "; ")
}

func (w *tree) hold(t testing.TB, prefix, want string) {
	t.Helper()
	if got := w.rows(t, prefix); got != want {
		t.Errorf("the table holds %q, want %q", got, want)
	}
}

// messages is how many deadline messages name the row.
func (w *tree) messages(t testing.TB, id string) string {
	t.Helper()
	return w.count(t, fmt.Sprintf("%s_deadline_queue WHERE CAST(row_key AS TEXT) = '%s'", w.Name, uuid(id)))
}

// ago is SQL's time a second ago.
func (w *tree) ago() string {
	if w.api.SQLite {
		return "strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-1 seconds')"
	}
	return "now() - interval '1 second'"
}

// fallDue makes the row's purge due, as thirty days do.
func (w *tree) fallDue(t testing.TB, id string) {
	t.Helper()
	w.exec(t, fmt.Sprintf("UPDATE %s_deadline_queue SET due_at = %s WHERE CAST(row_key AS TEXT) = '%s'", w.Name, w.ago(), uuid(id)))
}

// until waits for the workers.
func until(t testing.TB, what string, done func() bool) {
	t.Helper()
	for start := time.Now(); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Since(start) > 2*time.Minute {
			t.Fatalf("two minutes passed and %s did not happen", what)
		}
	}
}

func wholeRestore(t *testing.T, w *tree) {
	root := w.create(t, "whole", "")
	a := w.create(t, "whole a", root)
	b := w.create(t, "whole b", root)
	c := w.create(t, "whole c", root)
	aa := w.create(t, "whole aa", a)
	before := w.create(t, "whole early", root)
	w.delete(t, before)
	want(t, w.ask(t, "POST", w.op(c, "tree/move-to"), body{"parent": root, "before": b}), "200")
	w.children(t, root, "whole a", "whole c", "whole b")

	w.delete(t, root)
	for _, id := range []string{root, a, aa, b, c} {
		want(t, w.ask(t, "GET", w.Plural+"/"+id, nil), "404 not_found")
	}
	w.hold(t, "whole", "whole deleted; whole a deleted with whole; whole aa deleted with whole; whole b deleted with whole; whole c deleted with whole; whole early deleted")
	w.trash(t, "whole", "whole", "whole early")
	entry := w.list(t, w.ann, "trash/"+w.Plural)[0]
	if entry.DeletedAt == nil || entry.DeletedBy == nil || *entry.DeletedBy != base62(w.ann.id) {
		t.Errorf("the trash's entry says nothing of who deleted it, or when: %+v", entry)
	}
	if n := w.count(t, fmt.Sprintf("(SELECT DISTINCT deleted_at, deleted_by FROM %s WHERE title LIKE 'whole%%' AND title <> 'whole early') stamps", w.Name)); n != "1" {
		t.Errorf("one delete left %s stamps, want one time and one user", n)
	}
	for id, n := range map[string]string{root: "1", before: "1", a: "0", aa: "0"} {
		if got := w.messages(t, id); got != n {
			t.Errorf("%s has %s purges, want %s", w.titleOf(t, id), got, n)
		}
	}

	if back := w.restore(t, root, nil); back.Title != "whole" || back.DeletedAt != nil || back.DeletedBy != nil {
		t.Errorf("the restore answered %+v", back)
	}
	w.hold(t, "whole", "whole live; whole a live; whole aa live; whole b live; whole c live; whole early deleted")
	w.children(t, root, "whole a", "whole c", "whole b")
	w.children(t, a, "whole aa")
	w.trash(t, "whole", "whole early")
	if got := w.messages(t, root); got != "0" {
		t.Errorf("a restored row has %s purges, want none", got)
	}
	// What is live restores nothing, and what was deleted earlier restores
	// on its own.
	want(t, w.ask(t, "POST", w.Plural+"/"+root+"/restore", body{}), "404 not_found")
	w.restore(t, before, nil)
	w.children(t, root, "whole a", "whole c", "whole b", "whole early")
}

func partRestore(t *testing.T, w *tree) {
	root := w.create(t, "part", "")
	a := w.create(t, "part a", root)
	w.create(t, "part aa", a)
	w.create(t, "part b", root)
	w.delete(t, root)

	// Its parent is still deleted, so it comes back at the top.
	if back := w.restore(t, a, nil); back.parent() != "" {
		t.Errorf("a row whose parent is deleted came back under %s", back.parent())
	}
	w.hold(t, "part", "part deleted; part a live; part aa live; part b deleted with part")
	w.children(t, a, "part aa")
	w.trash(t, "part", "part")
	w.restore(t, root, nil)
	w.hold(t, "part", "part live; part a live; part aa live; part b live")
	w.children(t, root, "part b")

	// The rows inherit their audience, which the top changes: the row comes
	// back there, and those below it with it, though each is written twice.
	if !w.Levels {
		return
	}
	inherits := body{"audience": "inherit"}
	above := w.created(t, w.ann, "heir", "", body{"audience": "everyone"})
	b := w.created(t, w.ann, "heir b", above, inherits)
	bb := w.created(t, w.ann, "heir bb", b, inherits)
	w.created(t, w.ann, "heir bbb", bb, inherits)
	w.delete(t, above)
	if back := w.restore(t, b, nil); back.parent() != "" {
		t.Errorf("a row whose parent is deleted came back under %s", back.parent())
	}
	w.hold(t, "heir", "heir deleted; heir b live; heir bb live; heir bbb live")
	w.children(t, b, "heir bb")
}

func newParent(t *testing.T, w *tree) {
	home := w.create(t, "new home", "")
	gone := w.create(t, "new gone", "")
	root := w.create(t, "new root", gone)
	child := w.create(t, "new root child", root)
	w.delete(t, root)
	w.delete(t, gone)

	want(t, w.ask(t, "POST", w.Plural+"/"+root+"/restore", body{"parentId": gone}), "409 parent_deleted")
	want(t, w.ask(t, "POST", w.Plural+"/"+root+"/restore", body{"parentId": child}), w.noParent())
	w.hold(t, "new", "new gone deleted; new home live; new root deleted; new root child deleted with new root")
	back := w.restore(t, root, body{"parentId": home, "title": "new root moved"})
	if back.parent() != home || back.Title != "new root moved" {
		t.Errorf("the restore answered %+v, want the new parent and title", back)
	}
	// The patch is the restored row's alone.
	w.hold(t, "new", "new gone deleted; new home live; new root child live; new root moved live")
	w.children(t, home, "new root moved")
	w.children(t, root, "new root child")

	// With no patch, a deleted parent leaves the row at the top, its patch
	// of another field too.
	w.delete(t, root)
	w.delete(t, home)
	if back := w.restore(t, root, body{"title": "new root again"}); back.parent() != "" || back.Title != "new root again" {
		t.Errorf("the restore answered %+v, want the top and the new title", back)
	}
	// Null names the top, under a parent that is live.
	w.restore(t, home, nil)
	want(t, w.ask(t, "PATCH", w.Plural+"/"+root, body{"parentId": home}), "200")
	w.delete(t, root)
	if back := w.restore(t, root, body{"parentId": nil}); back.parent() != "" {
		t.Errorf("a restore to the top answered the parent %s", back.parent())
	}
}

func moves(t *testing.T, w *tree) {
	root := w.create(t, "move", "")
	a := w.create(t, "move a", root)
	b := w.create(t, "move b", a)
	moveTo := w.op(b, "tree/move-to")

	want(t, w.ask(t, "POST", moveTo, body{}), "400 invalid_argument")
	want(t, w.ask(t, "POST", moveTo, body{"before": a}), "400 invalid_argument")
	if parent := w.get(t, b).parent(); parent != a {
		t.Fatalf("a refused move moved the row to %q", parent)
	}
	moved := data[struct {
		Parent   *string
		Position string
	}](t, w.ask(t, "POST", moveTo, body{"parent": nil}))
	if parent := w.get(t, b).parent(); parent != "" || moved.Parent != nil || moved.Position == "" {
		t.Errorf("a move to the top answered %+v and left the row under %q", moved, parent)
	}
	want(t, w.ask(t, "POST", moveTo, body{"parent": root, "before": a}), "200")
	w.children(t, root, "move b", "move a")
	want(t, w.ask(t, "POST", w.op(root, "tree/move-to"), body{"parent": a}), "409 cycle")
	want(t, w.ask(t, "PATCH", w.Plural+"/"+root, body{"parentId": a}), "409 cycle")
	want(t, w.ask(t, "POST", w.op(root, "tree/move-to"), body{"parent": root}), "409 cycle")

	above := data[struct{ Ancestors []struct{ ID, Label string } }](t, w.ask(t, "POST", w.op(a, "tree/ancestors"), nil))
	if len(above.Ancestors) != 1 || above.Ancestors[0].ID != root || above.Ancestors[0].Label != "move" {
		t.Errorf("the rows above are %+v", above)
	}
	below := data[struct {
		Rows []struct {
			ID, Parent, Label string
			Depth             int
		}
		Next *string
	}](t, w.ask(t, "POST", w.op(root, "tree/subtree"), body{"limit": 1}))
	if len(below.Rows) != 1 || below.Rows[0].Parent != root || below.Rows[0].Depth != 1 || below.Next == nil {
		t.Errorf("a page of the rows below is %+v", below)
	}
}

// toolMoves holds the API's MCP tool to the route's three states (#1360).
func toolMoves(t *testing.T, w *tree) {
	root := w.create(t, "tool", "")
	a := w.create(t, "tool a", root)
	b := w.create(t, "tool b", a)
	// A tool with no argument for its body sends an empty one.
	below := w.ask(t, "POST", "mcp", body{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": body{
		"name": strings.ToLower(w.Name) + "_tree_subtree", "arguments": body{"id": root},
	}})
	if !strings.Contains(below.text, b) {
		t.Errorf("%s: %s, want both rows below", below.asked, below.text)
	}
	for _, c := range []struct {
		sent    body
		refused string
		parent  string
	}{{body{"id": b}, "invalid_argument", a}, {body{"id": b, "parent": nil}, "", ""}, {body{"id": b, "parent": root}, "", root}} {
		said := w.ask(t, "POST", "mcp", body{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": body{
			"name": strings.ToLower(w.Name) + "_tree_move_to", "arguments": c.sent,
		}})
		var result struct {
			Result *struct {
				IsError bool
			}
		}
		if err := json.Unmarshal([]byte(said.text), &result); err != nil || result.Result == nil {
			t.Fatalf("%s: %v: %s", said.asked, err, said.text)
		}
		if result.Result.IsError != (c.refused != "") || !strings.Contains(said.text, c.refused) {
			t.Errorf("%s: %s, want the refusal %q", said.asked, said.text, c.refused)
		}
		if parent := w.get(t, b).parent(); parent != c.parent {
			t.Errorf("after the tool's move with %v the row is under %q, want %q", c.sent, parent, c.parent)
		}
	}
}

// copyToTop holds the parameter's three states (#1360), and a copy to the
// rows it leaves as they are and the order it keeps.
func copyToTop(t *testing.T, w *tree) {
	root := w.create(t, "copy", "")
	a := w.create(t, "copy a", root)
	b := w.create(t, "copy b", "")
	ab := w.create(t, "copy ab", a)
	aa := w.create(t, "copy aa", a)
	w.create(t, "copy ac", a)
	w.create(t, "copy aaa", aa)
	want(t, w.ask(t, "POST", w.op(aa, "tree/move-to"), body{"parent": a, "before": ab}), "200")
	before := w.stored(t, "copy")
	for _, c := range []struct {
		sent   body
		parent string
	}{{body{}, root}, {body{"parent": nil}, ""}, {body{"parent": b}, b}} {
		made := w.copy(t, w.ann, a, c.sent)
		if parent := w.get(t, made.ID).parent(); parent != c.parent || made.Copied != 1 {
			t.Errorf("a copy with %v is under %q, one of %d rows, want one row under %q", c.sent, parent, made.Copied, c.parent)
		}
		w.children(t, made.ID)
		w.delete(t, made.ID)
	}
	made := w.copy(t, w.ann, root, body{"deep": true, "parent": nil})
	if made.Copied != 6 {
		t.Errorf("a deep copy made %d rows, want 6", made.Copied)
	}
	w.children(t, made.ID, "copy a")
	under := w.list(t, w.ann, w.Plural+"?filter[parentId]="+made.ID)[0].ID
	w.children(t, under, "copy aa", "copy ab", "copy ac")
	var ids []string
	for _, r := range w.subtree(t, made.ID) {
		if r.Position == "" {
			t.Errorf("the row %s below the copy has no position", r.Label)
		}
		ids = append(ids, r.ID)
	}
	// A copy writes nothing to what it copies: no field, stamp or version.
	w.exec(t, fmt.Sprintf("DELETE FROM %s WHERE deleted_at IS NOT NULL AND title LIKE 'copy%%'", w.Name))
	for _, id := range slices.Backward(append([]string{made.ID}, ids...)) {
		w.exec(t, fmt.Sprintf("DELETE FROM %s WHERE id = '%s'", w.Name, uuid(id)))
	}
	if after := w.stored(t, "copy"); !slices.Equal(after, before) {
		t.Errorf("the rows copied are %v, were %v", after, before)
	}
}

// copyOfRead holds a copy to its caller on a table with levels (#1360): one
// who may only read a row copies it and what they may read below it, under a
// parent they may write, and the copies are theirs alone.
func copyOfRead(t *testing.T, w *tree) {
	read := body{"audience": "named", "audienceNamed": []string{base62(w.ben.id)}}
	root := w.created(t, w.ann, "read", "", read)
	w.created(t, w.ann, "read a", root, body{"audience": "inherit"})
	hidden := w.created(t, w.ann, "read hidden", root, body{"audience": "private"})
	w.created(t, w.ann, "read hidden child", hidden, read)
	last := w.created(t, w.ann, "read b", root, read)
	first := w.created(t, w.ann, "read c", root, body{"audience": "inherit"})
	want(t, w.ask(t, "POST", w.op(first, "tree/move-to"), body{"parent": root, "before": last}), "200")
	his := w.created(t, w.ben, "read his", "", nil)
	before := w.stored(t, "read")

	ben := func(id, operation string, sent body) answer {
		return w.asks(t, request{on: 1, as: w.ben, method: "POST", path: w.op(id, operation), body: sent})
	}
	want(t, ben(root, "tree/move-to", body{"parent": his}), "403 forbidden")
	want(t, ben(hidden, "tree/copy", body{"parent": nil}), "404 not_found")
	want(t, ben(last, "tree/copy", body{}), "409 out_of_reach")
	want(t, ben(last, "tree/copy", body{"parent": root}), "409 out_of_reach")
	want(t, ben(root, "tree/copy", body{"parent": hidden}), "404 not_found")
	if after := w.stored(t, "read"); !slices.Equal(after, before) {
		t.Errorf("refused copies left %v, want %v", after, before)
	}

	// What is below a row he may not read is left out with it.
	made := w.copy(t, w.ben, root, body{"deep": true, "parent": his})
	if made.Copied != 4 {
		t.Errorf("a copy of what ben reads made %d rows, want 4", made.Copied)
	}
	under := func(as *caller, id string) []row {
		return w.list(t, as, w.Plural+"?filter[parentId]="+id)
	}
	if got := titles(under(w.ben, made.ID)); !slices.Equal(got, []string{"read a", "read c", "read b"}) {
		t.Errorf("the rows under the copy are %v, want them in their order", got)
	}
	ids := []string{made.ID}
	for _, r := range under(w.ben, made.ID) {
		ids = append(ids, r.ID)
	}
	for _, id := range ids {
		want(t, w.ask(t, "GET", w.Plural+"/"+id, nil), "404 not_found")
		stamps := w.read(t, fmt.Sprintf("SELECT CAST(created_by AS TEXT) || ' ' || CAST(updated_by AS TEXT) FROM %s WHERE id = '%s'", w.Name, uuid(id)))
		if by := w.ben.id + " " + w.ben.id; !slices.Equal(stamps, []string{by}) {
			t.Errorf("a copied row was made and changed by %v, want %s", stamps, by)
		}
	}
	// He writes the copy, and the rows copied are as they were.
	want(t, w.asks(t, request{as: w.ben, method: "PATCH", path: w.Plural + "/" + made.ID, body: body{"title": "his copy"}}), "200")
	for _, id := range slices.Backward(ids) {
		w.exec(t, fmt.Sprintf("DELETE FROM %s WHERE id = '%s'", w.Name, uuid(id)))
	}
	if after := w.stored(t, "read"); !slices.Equal(after, before) {
		t.Errorf("the rows copied are %v, were %v", after, before)
	}
}

type copied struct {
	ID     string
	Copied int
}

func (w *tree) copy(t testing.TB, as *caller, id string, sent body) copied {
	t.Helper()
	return data[copied](t, w.asks(t, request{as: as, method: "POST", path: w.op(id, "tree/copy"), body: sent}))
}

// below is a row of what subtree answers.
type below struct {
	ID, Label, Position string
}

func (w *tree) subtree(t testing.TB, id string) []below {
	t.Helper()
	return data[struct{ Rows []below }](t, w.ask(t, "POST", w.op(id, "tree/subtree"), body{})).Rows
}

// stored is the case's rows as the database holds them, their versions and
// stamps with them.
func (w *tree) stored(t testing.TB, prefix string) []string {
	t.Helper()
	columns := []string{"id", "parent_id", "title", "rank", "_version", "created_at", "deleted_at"}
	if w.Levels {
		columns = append(columns, "created_by", "updated_at", "updated_by", "audience")
	}
	for i, column := range columns {
		columns[i] = "COALESCE(CAST(" + column + " AS TEXT), '')"
	}
	return w.read(t, fmt.Sprintf("SELECT %s FROM %s WHERE title LIKE '%s%%' ORDER BY id", strings.Join(columns, " || '|' || "), w.Name, prefix))
}

func purge(t *testing.T, w *tree) {
	root := w.create(t, "purge", "")
	a := w.create(t, "purge a", root)
	early := w.create(t, "purge early", a)
	w.create(t, "purge early child", early)
	w.create(t, "purge aa", a)
	stays := w.create(t, "purge stays", "")
	w.delete(t, early)
	w.delete(t, root)
	w.delete(t, stays)

	days := "CAST(ROUND(EXTRACT(EPOCH FROM due_at - now()) / 86400) AS INT)"
	if w.api.SQLite {
		days = "CAST(ROUND(julianday(due_at) - julianday('now')) AS INTEGER)"
	}
	if due := w.read(t, fmt.Sprintf("SELECT CAST(%s AS TEXT) FROM %s_deadline_queue WHERE CAST(row_key AS TEXT) = '%s'", days, w.Name, uuid(root))); !slices.Equal(due, []string{"30"}) {
		t.Errorf("the purge falls due in %v days, want 30", due)
	}
	w.fallDue(t, root)
	until(t, "the purge", func() bool { return w.rows(t, "purge") == "purge stays deleted" })
	for _, id := range []string{root, early} {
		if n := w.messages(t, id); n != "0" {
			t.Errorf("a row that is gone has %s purges", n)
		}
	}
	want(t, w.ask(t, "POST", w.Plural+"/"+root+"/restore", body{}), "404 not_found")
	if n := w.messages(t, stays); n != "1" {
		t.Errorf("the other row of the trash has %s purges, want its own", n)
	}
}

// purgeOverLive: a row deleted around the core, or before the table was a
// tree, may have a live one below, which no purge deletes.
func purgeOverLive(t *testing.T, w *tree) {
	root := w.create(t, "over", "")
	around := w.create(t, "over around", root)
	live := w.create(t, "over live", around)
	w.create(t, "over live child", live)
	w.exec(t, fmt.Sprintf("UPDATE %s SET deleted_at = %s WHERE CAST(id AS TEXT) = '%s'", w.Name, w.ago(), uuid(around)))
	w.delete(t, root)
	w.fallDue(t, root)
	until(t, "the purge", func() bool { return w.rows(t, "over") == "over live live; over live child live" })
	if parent := w.get(t, live).parent(); parent != "" {
		t.Errorf("the live row is under %q, want the top", parent)
	}
	w.children(t, live, "over live child")
}

// bothForms sends an id as a hyphenated UUID, which names the row its base62
// does: no row goes under itself, and a delete and a restore meet.
func bothForms(t *testing.T, w *tree) {
	a := w.create(t, "forms a", "")
	b := w.create(t, "forms b", uuid(a))
	c := w.create(t, "forms c", b)
	for _, at := range []string{a, uuid(a)} {
		for _, parent := range []string{a, uuid(a), uuid(b), uuid(c)} {
			want(t, w.ask(t, "POST", w.op(at, "tree/move-to"), body{"parent": parent}), "409 cycle")
			want(t, w.ask(t, "PATCH", w.Plural+"/"+at, body{"parentId": parent}), "409 cycle")
		}
	}
	w.delete(t, uuid(a))
	w.trash(t, "forms", "forms a")
	w.restore(t, a, nil)
	w.delete(t, a)
	w.restore(t, uuid(a), nil)
	w.hold(t, "forms", "forms a live; forms b live; forms c live")
}

func purgeOfRestored(t *testing.T, w *tree) {
	root := w.create(t, "meanwhile", "")
	w.create(t, "meanwhile a", root)
	w.delete(t, root)
	// A worker that claimed the message before the restore holds it still:
	// the message is put back once the restore has cleared it.
	kept, queue := w.Name+"_kept", w.Name+"_deadline_queue"
	w.exec(t, fmt.Sprintf("CREATE TABLE %s AS SELECT * FROM %s WHERE CAST(row_key AS TEXT) = '%s'", kept, queue, uuid(root)))
	w.restore(t, root, nil)
	w.exec(t, fmt.Sprintf("UPDATE %s SET due_at = %s; INSERT INTO %s SELECT * FROM %s; DROP TABLE %s", kept, w.ago(), queue, kept, kept))
	until(t, "the purge that finds a live row", func() bool { return w.messages(t, root) == "0" })
	w.hold(t, "meanwhile", "meanwhile live; meanwhile a live")
}

func restoreAgainstPurge(t *testing.T, w *tree) {
	for i := range 8 {
		title := fmt.Sprintf("race%d", i)
		root := w.create(t, title, "")
		w.create(t, title+" a", root)
		w.delete(t, root)
		w.fallDue(t, root)
		time.Sleep(time.Duration(i*10) * time.Millisecond)
		restore := request{on: 1, as: w.ann, method: "POST", path: w.Plural + "/" + root + "/restore", body: body{}}
		a := w.asks(t, restore)
		// The restore writes a row at a time and the purge deletes its rows in
		// one statement, so Postgres may end either for a deadlock: the
		// restore is then busy, with nothing written, and may be tried again.
		for tries := 0; !w.api.SQLite && a.refusal() == "503 busy" && tries < 5; tries++ {
			a = w.asks(t, restore)
		}
		switch strings.TrimSpace(a.refusal()) {
		case "200":
			w.hold(t, title, title+" live; "+title+" a live")
		case "404 not_found":
			w.hold(t, title, "")
		default:
			t.Errorf("%s: %s", a.asked, a.text)
		}
	}
}

// together sends the requests at once.
func (w *tree) together(t testing.TB, requests ...request) []answer {
	t.Helper()
	out, errs := make([]answer, len(requests)), make([]error, len(requests))
	var all sync.WaitGroup
	for i, r := range requests {
		all.Go(func() { out[i], errs[i] = w.send(r) })
	}
	all.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func cycles(t *testing.T, w *tree) {
	a, b := w.create(t, "cycle a", ""), w.create(t, "cycle b", "")
	aa, bb := w.create(t, "cycle aa", a), w.create(t, "cycle bb", b)
	for range 10 {
		got := w.together(t,
			request{on: 0, as: w.ann, method: "POST", path: w.op(a, "tree/move-to"), body: body{"parent": bb}},
			request{on: 1, as: w.ann, method: "PATCH", path: w.Plural + "/" + b, body: body{"parentId": aa}},
		)
		refusals := []string{strings.TrimSpace(got[0].refusal()), strings.TrimSpace(got[1].refusal())}
		slices.Sort(refusals)
		if !slices.Equal(refusals, []string{"200", "409 cycle"}) {
			t.Fatalf("two moves that would close a cycle answered %s and %s", got[0].text, got[1].text)
		}
		for _, id := range []string{a, b} {
			want(t, w.ask(t, "POST", w.op(id, "tree/move-to"), body{"parent": nil}), "200")
		}
	}
}

// noParent is how a write that puts a row under a deleted one is refused: an
// audience's check of a new parent finds no such row before Tree is asked.
func (w *tree) noParent() string {
	if w.Levels {
		return "400 bad_request"
	}
	return "409 parent_deleted"
}

func createAgainstDelete(t *testing.T, w *tree) {
	for i := range 10 {
		title := fmt.Sprintf("under%d", i)
		root := w.create(t, title, "")
		got := w.together(t,
			request{on: 0, as: w.ann, method: "DELETE", path: w.Plural + "/" + root},
			request{on: 1, as: w.ann, method: "POST", path: w.Plural, body: body{"title": title + " child", "parentId": root}},
		)
		want(t, got[0], "200")
		switch strings.TrimSpace(got[1].refusal()) {
		case "200":
			w.hold(t, title, title+" deleted; "+title+" child deleted with "+title)
		// The delete may commit between an audience's check of the parent and
		// Tree's, so both refusals are right on every table.
		case w.noParent(), "409 parent_deleted":
			w.hold(t, title, title+" deleted")
		default:
			t.Errorf("%s: %s", got[1].asked, got[1].text)
		}
	}
}

func outOfReach(t *testing.T, w *tree) {
	shared := body{"audience": "named", "audienceEdit": []string{base62(w.ben.id)}}
	for name, own := range map[string]body{
		"hidden":   {"audience": "private"},
		"readonly": {"audience": "named", "audienceNamed": []string{base62(w.ben.id)}},
	} {
		root := w.created(t, w.ann, name, "", shared)
		w.created(t, w.ann, name+" plain", root, body{"audience": "inherit"})
		kept := w.created(t, w.ann, name+" kept", root, own)
		ben := func(method, path string, sent any) answer {
			return w.asks(t, request{as: w.ben, method: method, path: path, body: sent})
		}
		refused := want(t, ben("DELETE", w.Plural+"/"+root, nil), "409 out_of_reach")
		for _, told := range []string{kept, uuid(kept), name + " kept"} {
			if strings.Contains(refused.text, told) {
				t.Errorf("the refusal names the row that is out of reach: %s", refused.text)
			}
		}
		w.hold(t, name, fmt.Sprintf("%[1]s live; %[1]s kept live; %[1]s plain live", name))
		// A move under it is refused for the same reason, and as a row that
		// is not there when its caller does not see it.
		mine := w.created(t, w.ben, name+" ben's", "", nil)
		want(t, ben("POST", w.op(mine, "tree/move-to"), body{"parent": kept}), map[string]string{"hidden": "404 not_found", "readonly": "409 out_of_reach"}[name])
		below := data[struct{ Rows []struct{ Label string } }](t, ben("POST", w.op(root, "tree/subtree"), body{}))
		if n := map[string]int{"hidden": 1, "readonly": 2}[name]; len(below.Rows) != n {
			t.Errorf("ben reads %+v below the row, want %d rows", below.Rows, n)
		}

		// ann may write them all. The trash is held to who reads its entry,
		// and ben, who may write the root alone, restores nothing her delete
		// took with it.
		w.delete(t, root)
		if got := titles(w.list(t, w.ben, "trash/"+w.Plural)); !slices.Contains(got, name) {
			t.Errorf("ben's trash holds %v, want %s among them", got, name)
		}
		refused = want(t, ben("POST", w.Plural+"/"+root+"/restore", body{}), "409 out_of_reach")
		for _, told := range []string{kept, uuid(kept), name + " kept"} {
			if strings.Contains(refused.text, told) {
				t.Errorf("the refusal names the row that is out of reach: %s", refused.text)
			}
		}
		w.hold(t, name, fmt.Sprintf("%[1]s deleted; %[1]s ben's live; %[1]s kept deleted with %[1]s; %[1]s plain deleted with %[1]s", name))
		want(t, w.asks(t, request{as: w.ben, method: "POST", path: w.Plural + "/" + kept + "/restore", body: body{}}), map[string]string{"hidden": "404 not_found", "readonly": "403 forbidden"}[name])
		w.restore(t, root, nil)
		w.hold(t, name+" kept", name+" kept live")
	}
}

// lostByRestore: a page that inherits its audience from a parent still in
// the trash would come back at the top, its owner's alone.
func lostByRestore(t *testing.T, w *tree) {
	shared := body{"audience": "named", "audienceEdit": []string{base62(w.ben.id)}}
	root := w.created(t, w.ann, "lost", "", shared)
	child := w.created(t, w.ann, "lost child", root, body{"audience": "inherit"})
	home := w.created(t, w.ann, "lost home", "", shared)
	w.delete(t, child)
	w.delete(t, root)
	ben := func(sent body) answer {
		return w.asks(t, request{as: w.ben, method: "POST", path: w.Plural + "/" + child + "/restore", body: sent})
	}
	want(t, ben(body{}), "403 forbidden")
	want(t, ben(body{"parentId": nil}), "403 forbidden")
	w.hold(t, "lost", "lost deleted; lost child deleted; lost home live")
	want(t, ben(body{"parentId": home}), "200")
	w.children(t, home, "lost child")
}

func otherTenant(t *testing.T, w *tree) {
	root := w.created(t, w.eve, "theirs", "", nil)
	w.created(t, w.eve, "theirs a", root, nil)
	bin := w.created(t, w.eve, "theirs bin", "", nil)
	binned := w.created(t, w.eve, "theirs bin a", bin, nil)
	want(t, w.asks(t, request{as: w.eve, method: "DELETE", path: w.Plural + "/" + bin}), "200")
	state := func() string {
		columns := "title || COALESCE(CAST(parent_id AS TEXT), '-') || CAST(rank AS TEXT) || COALESCE(CAST(deleted_at AS TEXT), '-') || COALESCE(CAST(tree_deleted_with AS TEXT), '-')"
		rows := w.read(t, fmt.Sprintf("SELECT %s FROM %s WHERE title LIKE 'theirs%%' ORDER BY title", columns, w.Name))
		return strings.Join(append(rows, w.messages(t, bin)), "\n")
	}
	before := state()

	mine := w.create(t, "ours", "")
	child := w.create(t, "ours a", mine)
	for _, r := range []request{
		{method: "GET", path: w.Plural + "/" + root},
		{method: "DELETE", path: w.Plural + "/" + root},
		{method: "POST", path: w.Plural + "/" + bin + "/restore", body: body{}},
		{method: "POST", path: w.Plural + "/" + binned + "/restore", body: body{}},
		{method: "POST", path: w.op(root, "tree/move-to"), body: body{"parent": nil}},
		{method: "POST", path: w.op(child, "tree/move-to"), body: body{"parent": root}},
		{method: "POST", path: w.op(root, "tree/subtree"), body: body{}},
	} {
		r.as = w.ann
		want(t, w.asks(t, r), "404 not_found")
	}
	want(t, w.ask(t, "POST", w.Plural, body{"title": "ours b", "parentId": root}), "404 not_found")
	w.trash(t, "theirs")

	w.delete(t, mine)
	w.restore(t, mine, nil)
	w.delete(t, mine)
	w.fallDue(t, mine)
	until(t, "the tenant's purge", func() bool { return w.rows(t, "ours") == "" })
	if after := state(); after != before {
		t.Errorf("the other tenant's rows were\n%s\nand are\n%s", before, after)
	}
	// Their own purge runs in their own tenant.
	w.fallDue(t, bin)
	until(t, "the other tenant's purge", func() bool { return w.rows(t, "theirs") == "theirs live; theirs a live" })
}

func history(t *testing.T, w *tree) {
	root := w.create(t, "history", "")
	w.create(t, "history a", root)
	kept := func() []string {
		return w.read(t, "SELECT operation || ' ' || (data->>'title') || CASE WHEN data->>'deleted_at' IS NULL THEN '' ELSE ' deleted' END FROM "+w.Name+"_history WHERE data->>'title' LIKE 'history%' ORDER BY 1")
	}
	w.delete(t, root)
	w.restore(t, root, nil)
	w.delete(t, root)
	w.fallDue(t, root)
	until(t, "the purge", func() bool { return w.rows(t, "history") == "" })
	// Each row of the two: made, deleted, restored, deleted again, purged.
	var want []string
	for _, title := range []string{"history", "history a"} {
		want = append(want, "INSERT "+title, "UPDATE "+title+" deleted", "UPDATE "+title, "UPDATE "+title+" deleted", "DELETE "+title+" deleted")
	}
	slices.Sort(want)
	got := kept()
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("the history holds %q, want %q", got, want)
	}
	// A tombstone of a purge keeps who deleted the row.
	who := w.read(t, "SELECT DISTINCT COALESCE(data->>'deleted_by', '') FROM "+w.Name+"_history WHERE operation = 'DELETE' AND data->>'title' LIKE 'history%'")
	if !slices.Equal(who, []string{w.ann.id}) {
		t.Errorf("the tombstones name %q, want ann, %s", who, w.ann.id)
	}
}

func thousand(t *testing.T, w *tree) {
	const rows = 1000
	root := w.create(t, "many", "")
	ids := []string{root}
	took := map[string]time.Duration{}
	timed := func(what string, run func()) {
		start := time.Now()
		run()
		took[what] = time.Since(start).Round(time.Millisecond)
	}
	timed("create", func() {
		for i := 1; i < rows; i++ {
			// Ten under each, so the tree is four levels deep.
			ids = append(ids, w.create(t, fmt.Sprintf("many %d", i), ids[(i-1)/10]))
		}
	})
	live := func(n string) {
		t.Helper()
		if got := w.count(t, w.Name+" WHERE title LIKE 'many%' AND deleted_at IS NULL AND tree_deleted_with IS NULL"); got != n {
			t.Fatalf("%s rows are live, want %s", got, n)
		}
	}
	live("1000")
	timed("delete", func() { w.delete(t, root) })
	live("0")
	timed("restore", func() { w.restore(t, root, nil) })
	live("1000")
	w.delete(t, root)
	timed("purge", func() {
		w.fallDue(t, root)
		until(t, "the purge", func() bool { return w.count(t, w.Name+" WHERE title LIKE 'many%'") == "0" })
	})
	t.Logf("%d rows: create %s, delete %s, restore %s, purge %s", rows, took["create"], took["delete"], took["restore"], took["purge"])
}
