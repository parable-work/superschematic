package importtest

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The people of the cases. Alice and Bob may import contacts, Carol reads
// every import and may write none.
const (
	aliceID = "00000000-0000-4000-8000-0000000000a1"
	bobID   = "00000000-0000-4000-8000-0000000000b2"
	carolID = "00000000-0000-4000-8000-0000000000c3"
	alice   = aliceID + ":contacts.write"
	bob     = bobID + ":contacts.write"
	carol   = carolID + ":imports.read"
)

// Cases are the cases by name, in the order Run runs them. Each uses rows of
// its own, so one says nothing of another.
var Cases = []struct {
	Name string
	Run  func(d *Driver)
}{
	{"a file makes a row of each line, as the person who started it", creates},
	{"a line whose row exists changes it, and running a file twice is safe", updates},
	{"a start may ask to leave the rows that exist", skips},
	{"a line that is refused says why, and the lines after it go on", refuses},
	{"a result repeats no value of its line", repeatsNoValue},
	{"a line that names a row the person may not read is answered as a create of it is", hidden},
	{"a line changes no row the person may not change", readOnly},
	{"an empty cell clears a field that may be empty, and is refused for one that may not", empty},
	{"a cell that is no value of its field is refused", coerces},
	{"a field only a new row takes is left as it is on one that exists", createOnly},
	{"a document is held to its field's rules", documents},
	{"a table's export is a file its importer takes back", exports},
	{"a file larger than a part is settled whole, in order", parts},
	{"a key of two fields and a row rule hold a line to its row", members},
	{"a row whose key is no UUID is found by it", labels},
	{"a column sets the field the start names, and one that sets none is reported", columns},
	{"a file that is refused leaves nothing", refusedFiles},
	{"a start under an Idempotency-Key it has seen answers the first import", idempotent},
	{"only a person starts an import", callers},
	{"an import stops at the line its person may no longer act at", stops},
	{"only who started an import, and who may read every one, reads and cancels it", readers},
	{"a cancelled import settles no more lines", cancels},
	{"a message delivered twice settles a line once", redelivered},
	{"two imports of one file at once make each row once", concurrent},
	{"a dry run says what each line would do, and writes nothing", dryRun},
	{"a failure that is no line's is tried again, and then fails the import", failures},
	{"an import that ended is deleted once its retention passed, and its file before", prunes},
}

// Run runs every case against the server at url.
func Run(t *testing.T, url string) {
	for _, c := range Cases {
		t.Run(c.Name, func(t *testing.T) { c.Run(&Driver{T: t, url: url}) })
	}
}

func creates(d *Driver) {
	start := d.start(upload{as: alice, text: "handle,name,score,vip,kind,birthday,tags\n" +
		"new-1,Ada,3.5,true,person,2001-02-03T04:05:06Z,\"[\"\"a\"\",\"\"b\"\"]\"\n" +
		"new-2,\"Grace, of \"\"H\"\"\",,,,,\n"})
	run := start.data(d)
	d.want("the import", run, M{"state": "queued", "existing": "update", "dryRun": false, "fileName": "rows.csv", "lineCount": 2, "startedBy": aliceID, "created": 0, "finishedAt": nil,
		"columns": M{"handle": "handle", "tags": "tags"}, "ignoredColumns": L{}})
	if len(d.objects()) == 0 {
		d.Fatal("the file is kept nowhere")
	}
	d.settled()
	run, lines := d.read(upload{as: alice}, run["id"].(string))
	d.want("the import", run, M{"state": "done", "created": 2, "updated": 0, "skipped": 0, "refused": 0, "problemCode": nil})
	if run["startedAt"] == nil || run["finishedAt"] == nil {
		d.Fatalf("the import has no times: %v", run)
	}
	d.want("the lines", lines, L{M{"line": 2, "outcome": "created", "status": nil}, M{"line": 3, "outcome": "created"}})
	ada := d.contact(alice, "new-1")
	d.want("the first contact", ada, M{"id": lines[0]["rowId"], "name": "Ada", "score": 3.5, "vip": true, "kind": "person", "tags": L{"a", "b"}, "status": "active", "note": nil})
	if at, err := time.Parse(time.RFC3339, fmt.Sprint(ada["birthday"])); err != nil || !at.Equal(time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)) {
		d.Fatalf("the birthday is %v", ada["birthday"])
	}
	d.want("the second contact", d.contact(alice, "new-2"), M{"name": `Grace, of "H"`, "score": 0, "vip": false, "kind": nil, "tags": nil, "createdBy": ada["createdBy"]})
	if left := d.objects(); len(left) != 0 {
		d.Fatalf("the bucket still holds %v", left)
	}
}

func updates(d *Driver) {
	first := upload{as: alice, text: "handle,name,note\nupd-1,One,kept\nupd-2,Two,\n"}
	_, made := d.run(first)
	run, lines := d.run(first)
	d.want("the second run", run, M{"state": "done", "created": 0, "updated": 2})
	d.want("its lines", lines, L{M{"outcome": "updated", "rowId": made[0]["rowId"]}, M{"outcome": "updated", "rowId": made[1]["rowId"]}})
	run, _ = d.run(upload{as: alice, text: "name,handle\nUno,upd-1\n"})
	d.want("the third run", run, M{"updated": 1})
	// A field the file has no column of is left as it is.
	d.want("the contact", d.contact(alice, "upd-1"), M{"name": "Uno", "note": "kept"})
	// A key repeated in a file names the row its first line made.
	run, lines = d.run(upload{as: alice, text: "handle,name\nupd-3,First\nupd-3,Second\n"})
	d.want("a key repeated", run, M{"created": 1, "updated": 1})
	if lines[0]["rowId"] != lines[1]["rowId"] {
		d.Fatalf("two lines of one key are two rows: %v", lines)
	}
	d.want("the contact", d.contact(alice, "upd-3"), M{"name": "Second"})
}

func skips(d *Driver) {
	d.run(upload{as: alice, text: "handle,name\nskip-1,One\n"})
	run, lines := d.run(upload{as: alice, first: true, data: M{"existing": "skip"}, text: "handle,name\nskip-1,Changed\nskip-2,Two\n"})
	d.want("the import", run, M{"existing": "skip", "created": 1, "updated": 0, "skipped": 1})
	d.want("the lines", lines, L{M{"outcome": "skipped", "status": nil}, M{"outcome": "created"}})
	d.want("the contact", d.contact(alice, "skip-1"), M{"name": "One"})
}

func refuses(d *Driver) {
	run, lines := d.run(upload{as: alice, text: "handle,name\nref-1,One\n" + strings.Repeat("h", 41) + ",Long\nref-3\n,No handle\nref-5,\nref-6,Six\n"})
	d.want("the import", run, M{"state": "done", "lineCount": 6, "created": 2, "refused": 4})
	d.want("the lines", lines, L{
		M{"line": 2, "outcome": "created", "detail": nil, "errors": nil},
		M{"line": 3, "outcome": "refused", "rowId": nil, "status": 400, "detail": "The line does not match the declared input"},
		M{"line": 4, "outcome": "refused", "status": 400, "code": "invalid_line", "detail": "the line has 1 cells, and the header 2"},
		M{"line": 5, "outcome": "refused", "status": 400, "errors": M{"handle": L{M{"validator": "required", "message": "required field"}}}},
		M{"line": 6, "outcome": "refused", "status": 400, "errors": M{"name": L{M{"validator": "required", "message": "required field"}}}},
		M{"line": 7, "outcome": "created"},
	})
	handle, _ := lines[1]["errors"].(map[string]any)["handle"].([]any)
	if len(handle) == 0 {
		d.Fatalf("a handle that is too long names no field: %v", lines[1])
	}
}

// secrets are values no result may repeat.
func (d *Driver) holdsNone(what string, held any, secrets ...string) {
	d.Helper()
	raw, err := json.Marshal(held)
	if err != nil {
		d.Fatal(err)
	}
	for _, secret := range secrets {
		if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(secret)) {
			d.Fatalf("%s repeats %q: %s", what, secret, raw)
		}
	}
}

func repeatsNoValue(d *Driver) {
	d.call("POST", "contacts", bob, M{"handle": "novalue-taken", "name": "Hidden Harriet", "audience": "named", "audienceNamed": []string{}}).data(d)
	run, lines := d.run(upload{as: alice, name: "rows.ndjson", text: `{"handle":"novalue-taken","name":"Priscilla"}` + "\n" +
		`{"handle":"novalue-kind","name":"Priscilla","kind":"wizardly"}` + "\n" +
		`{"handle":"novalue-score","name":"Priscilla","score":"seventeenish"}` + "\n" +
		`{"handle":"novalue-date","name":"Priscilla","birthday":"yesterdayish"}` + "\n" +
		`{"handle":"novalue-team","name":"Priscilla","teamId":"00000000-0000-4000-8000-00000000dead"}` + "\n" +
		`{"handle":"novalue-id","name":"Priscilla","teamId":"teamish"}` + "\n"})
	for _, line := range lines {
		d.want("a line", line, M{"outcome": "refused", "rowId": nil})
	}
	d.want("the import", run, M{"refused": 6})
	d.holdsNone("the results", []any{run, lines}, "novalue-", "Priscilla", "Harriet", "wizardly", "seventeenish", "yesterdayish", "teamish", "dead")
	stored := append(d.sql("SELECT * FROM import_line"), d.sql("SELECT * FROM import_run")...)
	d.holdsNone("the database", stored, "novalue-", "Priscilla", "Harriet", "wizardly", "seventeenish", "yesterdayish", "teamish", "00000000dead")
}

func hidden(d *Driver) {
	d.call("POST", "contacts", bob, M{"handle": "hid-1", "name": "Hidden", "audience": "named", "audienceNamed": []string{}}).data(d)
	asked := d.call("POST", "contacts", alice, M{"handle": "hid-1", "name": "Mine"})
	d.want("a create of it", asked.Status, 409)
	run, lines := d.run(upload{as: alice, text: "handle,name\nhid-1,Mine\nhid-2,Next\n"})
	d.want("the import", run, M{"created": 1, "refused": 1})
	d.want("the line", lines[0], M{"outcome": "refused", "rowId": nil, "status": 409, "code": asked.Body["code"]})
	run, lines = d.run(upload{as: alice, data: M{"existing": "skip"}, text: "handle,name\nhid-1,Mine\n"})
	d.want("the import that skips", run, M{"refused": 1, "skipped": 0})
	d.want("its line", lines[0], M{"outcome": "refused", "rowId": nil, "status": 409})
	d.want("the contact", d.contact(bob, "hid-1"), M{"name": "Hidden"})
}

func readOnly(d *Driver) {
	d.call("POST", "contacts", bob, M{"handle": "ro-1", "name": "Bob's", "audience": "everyone", "audienceEveryone": "read"}).data(d)
	run, lines := d.run(upload{as: alice, text: "handle,name\nro-1,Taken\n"})
	d.want("the import", run, M{"refused": 1, "updated": 0})
	d.want("the line", lines[0], M{"outcome": "refused", "rowId": nil})
	if status := number(lines[0]["status"]); status != 403 && status != 404 {
		d.Fatalf("the line's status is %v", status)
	}
	d.want("the contact", d.contact(bob, "ro-1"), M{"name": "Bob's"})
}

func empty(d *Driver) {
	d.run(upload{as: alice, text: "handle,name,note,score\nemp-1,One,a note,4\n"})
	run, lines := d.run(upload{as: alice, text: "handle,name,note,score\nemp-1,One,,4\nemp-1,,x,4\nemp-1,\"\",x,4\nemp-1,One,x,\nemp-2,Two,,\n"})
	d.want("the import", run, M{"updated": 1, "created": 1, "refused": 3})
	required := L{M{"validator": "required", "message": "required field"}}
	d.want("the lines", lines, L{
		M{"outcome": "updated"},
		M{"outcome": "refused", "status": 400, "errors": M{"name": required}},
		M{"outcome": "refused", "status": 400, "errors": M{"name": required}},
		M{"outcome": "refused", "status": 400, "errors": M{"score": required}},
		M{"outcome": "created"},
	})
	d.want("the contact", d.contact(alice, "emp-1"), M{"name": "One", "note": nil, "score": 4})
	d.want("the new contact", d.contact(alice, "emp-2"), M{"note": nil, "score": 0})
	// JSON tells a text that is empty from one that is not given.
	run, _ = d.run(upload{as: alice, name: "rows.ndjson", text: `{"handle":"emp-1","note":""}` + "\n" + `{"handle":"emp-1","name":null}` + "\n"})
	d.want("the NDJSON import", run, M{"updated": 1, "refused": 1})
	if d.count("contact", "handle = 'emp-1' AND name = 'One' AND note = ''") != 1 {
		d.Fatal("the line's empty text is not the row's")
	}
}

func coerces(d *Driver) {
	_, lines := d.run(upload{as: alice, text: "handle,name,score,vip,tags\n" +
		"coe-1,One, 1e2 ,FALSE,[]\ncoe-2,Two,1,2,yes,\"[\"\ncoe-3,Three,abc,,\ncoe-4,Four,1,maybe,\ncoe-5,Five,1,1,\"[\"\ncoe-6,Six,0x10,0,\n"})
	d.want("the lines", lines, L{
		M{"outcome": "created"},
		M{"outcome": "refused", "code": "invalid_line"},
		M{"outcome": "refused", "errors": M{"score": L{M{"message": "is not a number"}}}},
		M{"outcome": "refused", "errors": M{"vip": L{M{"message": "is neither true nor false"}}}},
		M{"outcome": "refused", "errors": M{"tags": L{M{"message": "is not JSON"}}}},
		M{"outcome": "refused", "errors": M{"score": L{M{"message": "is not a number"}}}},
	})
	d.want("the contact", d.contact(alice, "coe-1"), M{"score": 100, "vip": false, "tags": L{}})
}

func createOnly(d *Driver) {
	run, _ := d.run(upload{as: alice, text: "handle,name,status\nco-1,One,archived\nco-2,Two,\n"})
	d.want("the first import", run, M{"created": 2})
	d.want("the first contact", d.contact(alice, "co-1"), M{"status": "archived"})
	d.want("the second contact", d.contact(alice, "co-2"), M{"status": "active"})
	_, lines := d.run(upload{as: alice, text: "handle,name,status\nco-1,Uno,active\n"})
	d.want("the line", lines[0], M{"outcome": "updated", "detail": "status is set on a new row only, and was left as it is"})
	d.want("the contact", d.contact(alice, "co-1"), M{"name": "Uno", "status": "archived"})
}

func documents(d *Driver) {
	page := func(node string) string {
		return `{"type":"doc","attrs":{"version":1},"content":[` + node + `]}`
	}
	words := page(`{"type":"paragraph","content":[{"type":"text","text":"Met in Oslo"}]}`)
	u := upload{as: alice, name: "rows.ndjson", text: `{"handle":"doc-1","name":"One","about":` + words + "}\n" +
		`{"handle":"doc-1","name":"One","about":` + page(`{"type":"heading","attrs":{"level":1}}`) + "}\n" +
		`{"handle":"doc-1","name":"One","about":` + page(`{"type":"unheardof"}`) + "}\n" +
		`{"handle":"doc-2","name":"Two","about":` + page(`{"type":"unheardof"}`) + "}\n"}
	run, lines := d.run(u)
	d.want("the import", run, M{"created": 1, "updated": 1, "refused": 2})
	for _, line := range lines[2:] {
		d.want("a document no field takes", line, M{"outcome": "refused", "status": 400})
		if _, named := line["errors"].(map[string]any)["about"]; !named {
			d.Errorf("the errors name no about: %v", line["errors"])
		}
	}
	d.holdsNone("the results", []any{run, lines}, "unheardof", "Oslo")
	u = upload{as: alice, text: "handle,name,about\ndoc-3,Three,\"" + strings.ReplaceAll(words, `"`, `""`) + "\"\ndoc-3,Three,\n"}
	run, _ = d.run(u)
	d.want("the import of a sheet", run, M{"created": 1, "updated": 1})
	if d.count("contact", "handle = 'doc-3' AND about IS NULL") != 1 {
		d.Errorf("an empty cell cleared no document")
	}
}

func exports(d *Driver) {
	team := d.call("POST", "teams", alice, M{"name": "Export team"}).data(d)["id"].(string)
	d.run(upload{as: alice, name: "rows.ndjson", text: `{"handle":"exp-1","name":"One","note":"a\nb","score":1.25,"vip":true,"kind":"company","birthday":"2001-02-03T04:05:06Z","tags":["x"],"teamId":"` + team + `"}` + "\n"})
	before := d.contact(alice, "exp-1")
	d.want("the contact", before, M{"teamId": team, "kind": "company"})
	file := d.call("GET", "contacts/export-contacts", alice, nil)
	text, _ := file.Body["text"].(string)
	if !strings.Contains(text, `"$end"`) {
		d.Fatalf("the export is %d %v", file.Status, file.Body)
	}
	run, _ := d.run(upload{as: alice, name: "contacts.ndjson", text: text})
	d.want("the import", run, M{"state": "done", "created": 0})
	if number(run["updated"]) == 0 || number(run["updated"])+number(run["refused"]) != number(run["lineCount"]) {
		d.Fatalf("the import of an export is %v", run)
	}
	after := d.contact(alice, "exp-1")
	d.want("the contact after", after, M{"name": "One", "note": "a\nb", "score": 1.25, "vip": true, "birthday": before["birthday"], "tags": L{"x"}, "teamId": team, "createdBy": before["createdBy"]})
}

func parts(d *Driver) {
	var text strings.Builder
	text.WriteString("code,title\n")
	for n := range 1203 {
		fmt.Fprintf(&text, "part-%d,Title %d\n", n, n)
	}
	id := d.start(upload{path: "label-imports", as: alice, text: text.String()}).data(d)["id"].(string)
	if kept := d.objects(); len(kept) != 3 {
		d.Fatalf("the file is kept as %v", kept)
	}
	d.settled()
	run, lines := d.read(upload{path: "label-imports", as: alice}, id)
	d.want("the import", run, M{"state": "done", "lineCount": 1203, "created": 1203})
	for i, line := range lines {
		d.want("a line", line, M{"line": i + 2, "outcome": "created"})
	}
	if kept := d.objects(); len(kept) != 0 {
		d.Fatalf("the bucket still holds %v", kept)
	}
}

func members(d *Driver) {
	one := d.call("POST", "teams", alice, M{"name": "Members one"}).data(d)["id"].(string)
	two := d.call("POST", "teams", alice, M{"name": "Members two"}).data(d)["id"].(string)
	file := func(title string) string {
		return fmt.Sprintf("teamId,externalId,title\n%s,7,%s\n%s,7,%s\n", one, title, two, title)
	}
	imports := func(as, title string) (map[string]any, []map[string]any) {
		return d.run(upload{path: "member-imports", as: as, text: file(title)})
	}
	run, made := imports(alice, "First")
	d.want("the first import", run, M{"created": 2})
	run, again := imports(alice, "Second")
	d.want("the second import", run, M{"updated": 2})
	if made[0]["rowId"] != again[0]["rowId"] || made[1]["rowId"] != again[1]["rowId"] || made[0]["rowId"] == made[1]["rowId"] {
		d.Fatalf("the lines are of other rows: %v, %v", made, again)
	}
	// The row rule lets who made a member change it, and an administrator.
	run, lines := imports(bobID, "Third")
	d.want("another person's import", run, M{"refused": 2})
	d.want("its line", lines[0], M{"status": 409, "rowId": nil})
	run, _ = imports(bobID+":members.admin", "Fourth")
	d.want("an administrator's import", run, M{"updated": 2})
	found := d.call("GET", "members?limit=100", alice, nil).data(d)["items"].([]any)
	at := slices.IndexFunc(found, func(item any) bool { return item.(map[string]any)["id"] == made[0]["rowId"] })
	d.want("the member", found[at], M{"title": "Fourth", "externalId": "7", "teamId": one})
}

func labels(d *Driver) {
	run, lines := d.run(upload{path: "label-imports", as: alice, text: "code,title\nred-ish,Red\nNot A Slug,No\n"})
	d.want("the import", run, M{"created": 1, "refused": 1})
	d.want("the lines", lines, L{M{"rowId": "red-ish"}, M{"outcome": "refused", "status": 400}})
	run, _ = d.run(upload{path: "label-imports", as: bob, text: "code,title\nred-ish,Crimson\n"})
	d.want("the second import", run, M{"updated": 1})
	d.want("the label", d.call("GET", "labels/red-ish", alice, nil).data(d), M{"title": "Crimson"})
}

func columns(d *Driver) {
	run, _ := d.run(upload{as: alice, data: M{"columns": M{"Full name": "name", "note": "", "score": nil, "Login": "handle"}}, text: "Login,Full name,note,score,extra\ncol-1,One,ignored,7,more\n"})
	d.want("the import", run, M{"created": 1, "columns": M{"Login": "handle", "Full name": "name"}, "ignoredColumns": L{"note", "score", "extra"}})
	d.want("the contact", d.contact(alice, "col-1"), M{"name": "One", "note": nil, "score": 0})
	for name, asked := range map[string]M{
		"a column the file has not":   {"Other": "name"},
		"a field no file sets":        {"name": "createdBy"},
		"two columns of one field":    {"extra": "name"},
		"a key that no column sets":   {"handle": ""},
		"a field that does not exist": {"name": "nonsense"},
	} {
		refused := d.start(upload{as: alice, data: M{"columns": asked}, text: "handle,name,extra\ncol-2,Two,x\n"})
		d.want(name, refused.Body, M{"status": 400, "errors": M{}})
		if len(refused.Body["errors"].(map[string]any)["columns"].([]any)) == 0 {
			d.Fatalf("%s: %v", name, refused.Body)
		}
	}
}

func refusedFiles(d *Driver) {
	runs := d.count("import_run", "1 = 1")
	refused := func(what, validator string, u upload) {
		d.Helper()
		u.as = alice
		got := d.start(u)
		d.want(what, got.Body, M{"status": 400, "errors": M{"file": L{M{"validator": validator}}}})
		if after := d.count("import_run", "1 = 1"); after != runs {
			d.Fatalf("%s: it leaves an import", what)
		}
		if kept := d.objects(); len(kept) != 0 {
			d.Fatalf("%s: it leaves %v", what, kept)
		}
	}
	refused("another extension", "uploadExtension", upload{name: "rows.xlsx", text: "handle,name\n"})
	refused("a file that is too large", "uploadMaxBytes", upload{text: "handle,name\n" + strings.Repeat("a,"+strings.Repeat("b", 1500)+"\n", 150)})
	refused("too many lines", "importMaxLines", upload{text: "handle,name\n" + strings.Repeat("a,b\n", 1001)})
	refused("a line that is too long", "importMaxLineBytes", upload{text: "handle,name\na," + strings.Repeat("b", 2000) + "\n"})
	refused("a file that is no CSV", "importCsv", upload{text: "handle,name\n" + strings.Repeat("a,b\n", 600) + "\"open\n"})
	refused("a file that is no UTF-8", "importText", upload{text: "handle,name\ncaf\xe9,b\n"})
	refused("an export that was cut short", "importEnd", upload{name: "rows.ndjson", text: `{"handle":"a","name":"b"}` + "\n" + `{"$end":{"rows":2}}` + "\n"})

	form := "multipart/form-data; boundary=b"
	for what, sent := range map[string][2]string{
		"a JSON body":           {"application/json", "{}"},
		"a body with no file":   {form, "--b\r\nContent-Disposition: form-data; name=\"data\"\r\n\r\n{}\r\n--b--\r\n"},
		"a body cut short":      {form, "--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.csv\"\r\n\r\nhandle,name\na,b\n"},
		"data that is no JSON":  {form, "--b\r\nContent-Disposition: form-data; name=\"data\"\r\n\r\n{\r\n--b--\r\n"},
		"data it does not take": {form, "--b\r\nContent-Disposition: form-data; name=\"data\"\r\n\r\n{\"existing\":\"drop\"}\r\n--b--\r\n"},
	} {
		got := d.send("POST", "/api/contact-imports", alice, sent[0], strings.NewReader(sent[1]), nil)
		d.want(what, got.Status, 400)
	}
	if after := d.count("import_run", "1 = 1"); after != runs || len(d.objects()) != 0 {
		d.Fatalf("a refused body leaves %d imports and %v", after-runs, d.objects())
	}
	run, _ := d.run(upload{as: alice, text: "handle,name\n"})
	d.want("a file with no rows", run, M{"state": "done", "lineCount": 0})
}

func idempotent(d *Driver) {
	key := map[string]string{"Idempotency-Key": "one"}
	u := upload{as: alice, headers: key, data: M{"existing": "update"}, text: "handle,name\nide-1,One\n"}
	first := d.start(u)
	id := first.data(d)["id"]
	d.want("the first answer's replay header", first.Header.Get("Idempotent-Replay"), "")
	again := d.start(u)
	d.want("a repeat", again.data(d), M{"id": id})
	d.want("its replay header", again.Header.Get("Idempotent-Replay"), "true")
	d.settled()
	// The option it names is the default, and its own order is no matter.
	u.data, u.first = nil, true
	d.want("a repeat once it ended", d.start(u).data(d), M{"id": id, "state": "done", "created": 1})
	if kept := d.objects(); len(kept) != 0 {
		d.Fatalf("a repeat keeps %v", kept)
	}
	other := u
	other.text = "handle,name\nide-1,Two\n"
	d.want("the key with another file", d.start(other).Body, M{"status": 422, "code": "idempotency_key_reused"})
	other = u
	other.data = M{"existing": "skip"}
	d.want("the key with another option", d.start(other).Body, M{"status": 422, "code": "idempotency_key_reused"})
	other = u
	other.as = bob
	if d.start(other).data(d)["id"] == id {
		d.Fatal("another person's key answers the first's import")
	}
	other = u
	other.headers = map[string]string{"Idempotency-Key": strings.Repeat("k", 256)}
	d.want("a key that is too long", d.start(other).Body, M{"status": 400, "code": "idempotency_key_invalid"})
	d.sql("UPDATE import_run SET state = 'uploading' WHERE request_key = 'one' AND started_by = '%s'", aliceID)
	d.want("the key while its first request is read", d.start(u).Body, M{"status": 409, "code": "idempotency_in_flight"})
	d.sql("UPDATE import_run SET state = 'done' WHERE request_key = 'one' AND started_by = '%s'", aliceID)
	d.settled()
}

func callers(d *Driver) {
	file := "handle,name\ncal-1,One\n"
	d.want("no one", d.start(upload{text: file}).Status, 401)
	d.want("a person without the permission", d.start(upload{as: aliceID + ":contacts.read", text: file}).Status, 403)
	for what, principal := range map[string]string{
		"a service":              `{"kind":"service"}`,
		"a party":                `{"kind":"party"}`,
		"an agent run":           `{"kind":"agentRun"}`,
		"a person acted for":     `{"actingFor":{"subject":"` + bobID + `","permissions":["contacts.write"]}}`,
		"a grant":                `{"credential":{"kind":"grant","id":"g"}}`,
		"an app a person allows": `{"credential":{"kind":"oauth","id":"o"}}`,
	} {
		got := d.start(upload{as: alice, text: file, headers: map[string]string{"X-Test-Principal": principal}})
		d.want(what, got.Body, M{"status": 403, "code": "import_caller"})
	}
	dana := "00000000-0000-4000-8000-0000000000d4"
	d.test("person", M{"subject": dana, "now": nil})
	d.want("a person no one can look up", d.start(upload{as: dana + ":contacts.write", text: file}).Body, M{"status": 403, "code": "import_caller"})
	if d.count("contact", "handle = 'cal-1'") != 0 || d.count("import_run", "started_by = '"+dana+"'") != 0 {
		d.Fatal("a refused start leaves an import")
	}
	got := d.start(upload{as: alice, text: file, headers: map[string]string{"X-Test-Principal": `{"credential":{"kind":"apiKey","id":"k"}}`}})
	d.want("a person's API key", got.data(d), M{"state": "queued"})
	d.settled()
}

func stops(d *Driver) {
	for i, stop := range []struct {
		what string
		now  any
		code string
	}{
		{"one who lost the permission", []string{"contacts.read"}, "permission_lost"},
		{"one who is disabled", "person_disabled", "person_disabled"},
		{"one no one can look up", nil, "person_unknown"},
	} {
		what, erin := stop.what, fmt.Sprintf("00000000-0000-4000-8000-00000000e%03d", i)
		u := upload{as: erin + ":contacts.write", text: "handle,name\nstop-1,One\nstop-2,Two\n"}
		id := d.start(u).data(d)["id"].(string)
		d.test("person", M{"subject": erin, "now": stop.now})
		d.settled()
		run, lines := d.read(u, id)
		d.want(what, run, M{"state": "failed", "problemCode": stop.code, "created": 0, "lineCount": 2})
		if run["problemDetail"] == nil || len(lines) != 0 || d.count("contact", "handle = 'stop-1'") != 0 {
			d.Fatalf("%s: %v, %v", what, run, lines)
		}
		if kept := d.objects(); len(kept) != 0 {
			d.Fatalf("%s: the bucket still holds %v", what, kept)
		}
	}
	// What they hold since adds nothing to what they started it with.
	frank := "00000000-0000-4000-8000-0000000000f6"
	team := d.call("POST", "teams", alice, M{"name": "Stop team"}).data(d)["id"].(string)
	file := "teamId,externalId,title\n" + team + ",1,One\n"
	d.run(upload{path: "member-imports", as: alice, text: file})
	u := upload{path: "member-imports", as: frank, text: file}
	id := d.start(u).data(d)["id"].(string)
	d.test("person", M{"subject": frank, "now": []string{"members.admin"}})
	d.settled()
	run, _ := d.read(u, id)
	d.want("one who gained a permission", run, M{"refused": 1, "updated": 0})
}

func readers(d *Driver) {
	run, lines := d.run(upload{as: alice, text: "handle,name\nrea-1,One\n,Two\n"})
	path := "contact-imports/" + run["id"].(string)
	d.want("another person's read", d.call("GET", path, bob, nil).Status, 404)
	d.want("another person's cancel", d.call("POST", path+"/cancel", bob, nil).Status, 404)
	d.want("another person's lines", d.call("GET", path+"/lines", bob, nil).data(d), M{"items": L{}})
	d.want("another importer's read", d.call("GET", "label-imports/"+run["id"].(string), alice, nil).Status, 404)
	for _, item := range d.call("GET", "contact-imports?limit=100", bob, nil).data(d)["items"].([]any) {
		d.want("another person's list", item, M{"startedBy": bobID})
	}
	// Who may read every import sees what came of a line, and not its row.
	d.want("a reader's read", d.call("GET", path, carol, nil).data(d), M{"id": run["id"], "startedBy": aliceID})
	d.want("a reader's lines", d.call("GET", path+"/lines", carol, nil).data(d), M{"items": L{
		M{"line": 2, "outcome": "created", "rowId": nil}, M{"line": 3, "outcome": "refused", "status": 400},
	}})
	d.holdsNone("a reader's export", d.call("GET", path+"/lines/export-lines", carol, nil).Body["text"], lines[0]["rowId"].(string))
	if text, _ := d.call("GET", path+"/lines/export-lines", alice, nil).Body["text"].(string); !strings.Contains(text, lines[0]["rowId"].(string)) {
		d.Fatalf("the export of the lines is %s", text)
	}
	d.want("a reader starts none", d.start(upload{as: carol, text: "handle,name\nrea-2,One\n"}).Status, 403)
}

func cancels(d *Driver) {
	u := upload{as: alice, text: "handle,name\ncan-1,One\n"}
	id := d.start(u).data(d)["id"].(string)
	d.want("the answer", d.call("POST", "contact-imports/"+id+"/cancel", carol, nil).data(d), M{"id": id, "state": "cancelled"})
	d.settled()
	run, lines := d.read(u, id)
	d.want("the import", run, M{"state": "cancelled", "created": 0})
	if len(lines) != 0 || d.count("contact", "handle = 'can-1'") != 0 || len(d.objects()) != 0 {
		d.Fatalf("a cancelled import settles %v and keeps %v", lines, d.objects())
	}
	run, _ = d.run(upload{as: alice, text: "handle,name\ncan-2,One\n"})
	d.want("one that ended", d.call("POST", "contact-imports/"+run["id"].(string)+"/cancel", alice, nil).data(d), M{"state": "done"})
}

func redelivered(d *Driver) {
	var text strings.Builder
	text.WriteString("handle,name\n")
	for n := range 60 {
		fmt.Fprintf(&text, "red-%d,Name\n", n)
	}
	u := upload{as: alice, text: text.String()}
	id := d.start(u).data(d)["id"].(string)
	message := M{"importId": id, "part": 0}
	var wait sync.WaitGroup
	errors := make([]any, 4)
	for i := range errors {
		wait.Go(func() { errors[i] = d.test("handle", M{"message": message})["error"] })
	}
	wait.Wait()
	for _, err := range errors {
		if err != nil {
			d.Fatalf("a delivery failed: %v", err)
		}
	}
	d.settled()
	d.want("one more delivery", d.test("handle", M{"message": message})["error"], nil)
	run, lines := d.read(u, id)
	d.want("the import", run, M{"state": "done", "created": 60, "updated": 0, "refused": 0})
	if len(lines) != 60 || d.count("contact", "handle LIKE 'red-%%'") != 60 {
		d.Fatalf("60 lines are %d results", len(lines))
	}
}

func concurrent(d *Driver) {
	var text strings.Builder
	text.WriteString("handle,name\n")
	for n := range 40 {
		fmt.Fprintf(&text, "con-%d,Name\n", n)
	}
	u := upload{as: alice, text: text.String()}
	one, two := d.start(u).data(d)["id"].(string), d.start(u).data(d)["id"].(string)
	if errors := d.drain(2); len(errors) > 0 {
		d.Fatalf("the workers failed: %v", errors)
	}
	total := 0
	for _, id := range []string{one, two} {
		run, _ := d.read(u, id)
		d.want("an import", run, M{"state": "done", "refused": 0})
		total += int(number(run["created"]))
	}
	if total != 40 || d.count("contact", "handle LIKE 'con-%%'") != 40 {
		d.Fatalf("two imports of 40 rows made %d", total)
	}
}

func dryRun(d *Driver) {
	d.run(upload{as: alice, text: "handle,name\ndry-1,One\n"})
	run, lines := d.run(upload{as: alice, data: M{"dryRun": true}, text: "handle,name\ndry-1,Changed\ndry-2,Two\n,Three\n"})
	d.want("the import", run, M{"state": "done", "dryRun": true, "created": 1, "updated": 1, "refused": 1})
	d.want("the lines", lines, L{M{"outcome": "updated"}, M{"outcome": "created", "rowId": nil}, M{"outcome": "refused"}})
	d.want("the contact", d.contact(alice, "dry-1"), M{"name": "One"})
	if d.contact(alice, "dry-2") != nil {
		d.Fatal("a dry run made a contact")
	}
}

func failures(d *Driver) {
	u := upload{as: alice, text: "handle,name\nfai-1,Confidential Carla\n"}
	id := d.start(u).data(d)["id"].(string)
	d.sql(`ALTER TABLE contact RENAME TO contact_away`)
	message := M{"importId": id, "part": 0}
	first, _ := d.test("handle", M{"message": message})["error"].(string)
	if first == "" {
		d.Fatal("a message whose table is gone is settled")
	}
	d.holdsNone("the failure", first, "fai-1", "Carla")
	run, lines := d.read(u, id)
	d.want("the import", run, M{"state": "running", "refused": 0})
	if len(lines) != 0 {
		d.Fatalf("a line that could not be settled has a result: %v", lines)
	}
	d.sql(`ALTER TABLE contact_away RENAME TO contact`)
	d.settled()
	run, _ = d.read(u, id)
	d.want("the import once it is back", run, M{"state": "done", "created": 1})

	id = d.start(upload{as: alice, text: "handle,name\nfai-2,Two\n"}).data(d)["id"].(string)
	d.sql(`ALTER TABLE contact RENAME TO contact_away`)
	d.test("handle", M{"message": M{"importId": id, "part": 0}, "last": true})
	d.sql(`ALTER TABLE contact_away RENAME TO contact`)
	run, _ = d.read(u, id)
	d.want("the import out of tries", run, M{"state": "failed", "problemCode": "failed"})
	d.settled()
	if kept := d.objects(); len(kept) != 0 {
		d.Fatalf("the bucket still holds %v", kept)
	}
}

func prunes(d *Driver) {
	labels := upload{path: "label-imports", as: alice, text: "code,title\npru-1,One\n"}
	run, _ := d.run(labels)
	held := d.count("import_line", "importer = 'LabelImports'")
	d.test("prune", nil)
	if d.count("import_line", "importer = 'LabelImports'") != held {
		d.Fatal("the sweep deletes an import before its retention")
	}
	// Its retention is an hour.
	d.sql("UPDATE import_run SET finished_at = '2001-01-01T00:00:00.000Z' WHERE importer = 'LabelImports'")
	contacts := d.count("import_run", "importer = 'ContactImports'")
	d.test("prune", nil)
	d.want("the import once its retention passed", d.call("GET", "label-imports/"+run["id"].(string), alice, nil).Status, 404)
	if d.count("import_line", "importer = 'LabelImports'") != 0 || d.count("import_run", "importer = 'ContactImports'") != contacts {
		d.Fatal("the sweep deletes other than the import and its lines")
	}
	// An import that stands still for a day fails, and its file goes.
	id := d.start(labels).data(d)["id"].(string)
	d.sql("UPDATE import_run SET moved_at = '2001-01-01T00:00:00.000Z' WHERE state = 'queued'")
	d.test("prune", nil)
	d.want("an import that stood still", d.call("GET", "label-imports/"+id, alice, nil).data(d), M{"state": "failed", "problemCode": "stalled"})
	if kept := d.objects(); len(kept) != 0 {
		d.Fatalf("the bucket still holds %v", kept)
	}
	d.settled()
	if d.count("label", "code = 'pru-1'") != 1 {
		d.Fatal("the label is gone")
	}
}
