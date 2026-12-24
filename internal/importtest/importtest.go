// Package importtest runs one set of cases against a generated server of
// fixture-importer-api (#820), in whichever language it is and on either
// database: what an import does is the same in each. A server's test builds
// it, starts it and calls Run.
//
// The server prints "LISTENING <port>" once it serves. Beside the API it
// answers these, each a POST of a JSON body:
//
//	/test/sql      {text}             the rows of a statement
//	/test/person   {subject, now}     what a person holds from here on
//	/test/objects  {}                 the names of the bucket's objects
//	/test/prune    {}                 the worker's sweep
//	/test/handle   {message, last}    one message, whoever claims it
//	/test/drain    {workers}          every message that is due
//
// A request says who sends it: Authorization: Test <subject>:<permissions>.
// The permissions are what a person holds until /test/person says otherwise:
// a list of others, null for one who cannot be looked up, or a string, the
// code of why they may not go on.
package importtest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Start runs cmd, a server, until the test ends, and returns where it
// listens.
func Start(t *testing.T, cmd *exec.Cmd) string {
	t.Helper()
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var problems bytes.Buffer
	cmd.Stderr = &problems
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	listening := make(chan string, 1)
	go func() {
		defer close(done)
		lines := bufio.NewScanner(out)
		for lines.Scan() {
			if port, ok := strings.CutPrefix(lines.Text(), "LISTENING "); ok {
				listening <- port
			}
		}
		_ = cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		if t.Failed() {
			t.Logf("the server wrote:\n%s", problems.String())
		}
	})
	select {
	case port := <-listening:
		return "http://127.0.0.1:" + port
	case <-done:
		t.Fatalf("the server ended before it listened:\n%s", problems.String())
	case <-time.After(5 * time.Minute):
		t.Fatalf("the server does not listen:\n%s", problems.String())
	}
	return ""
}

// Driver is a server under test.
type Driver struct {
	*testing.T
	url string
}

// answer is a response: its status, its headers and its JSON.
type answer struct {
	Status int
	Header http.Header
	Body   map[string]any
}

// data is the body of a success, and the test's failure for any other.
func (a answer) data(d *Driver) map[string]any {
	d.Helper()
	if a.Status != http.StatusOK {
		d.Fatalf("answered %d: %v", a.Status, a.Body)
	}
	value, _ := a.Body["data"].(map[string]any)
	return value
}

func (d *Driver) send(method, path, as string, contentType string, body io.Reader, headers map[string]string) answer {
	d.Helper()
	req, err := http.NewRequest(method, d.url+path, body)
	if err != nil {
		d.Fatal(err)
	}
	if as != "" {
		req.Header.Set("Authorization", "Test "+as)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		d.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		d.Fatalf("%s %s: %v", method, path, err)
	}
	out := answer{Status: res.StatusCode, Header: res.Header}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		// An export's lines.
		out.Body = map[string]any{"text": string(raw)}
	} else if object, ok := decoded.(map[string]any); ok {
		out.Body = object
	} else {
		out.Body = map[string]any{"list": decoded}
	}
	return out
}

func (d *Driver) call(method, path, as string, body any) answer {
	d.Helper()
	if body == nil {
		return d.send(method, "/api/"+path, as, "", nil, nil)
	}
	return d.send(method, "/api/"+path, as, "application/json", jsonBody(d, body), nil)
}

func jsonBody(d *Driver, body any) io.Reader {
	d.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		d.Fatal(err)
	}
	return bytes.NewReader(raw)
}

func (d *Driver) test(path string, body map[string]any) map[string]any {
	d.Helper()
	if body == nil {
		body = map[string]any{}
	}
	out := d.send("POST", "/test/"+path, "", "application/json", jsonBody(d, body), nil)
	if out.Status != http.StatusOK {
		d.Fatalf("/test/%s answered %d: %v", path, out.Status, out.Body)
	}
	return out.Body
}

// sql runs a statement and returns its rows.
func (d *Driver) sql(format string, args ...any) []map[string]any {
	d.Helper()
	var out []map[string]any
	list, _ := d.test("sql", map[string]any{"text": fmt.Sprintf(format, args...)})["list"].([]any)
	for _, row := range list {
		out = append(out, row.(map[string]any))
	}
	return out
}

// count is the number of rows of a table that meet a condition.
func (d *Driver) count(table, where string) int {
	d.Helper()
	rows := d.sql("SELECT CAST(count(*) AS integer) AS n FROM %s WHERE %s", table, where)
	return int(number(rows[0]["n"]))
}

func number(value any) float64 {
	switch v := value.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	}
	return -1
}

func (d *Driver) objects() []any {
	d.Helper()
	list, _ := d.test("objects", nil)["list"].([]any)
	return list
}

// drain settles every message that is due, and returns what the failed ones
// were logged with.
func (d *Driver) drain(workers int) []any {
	d.Helper()
	errors, _ := d.test("drain", map[string]any{"workers": workers})["errors"].([]any)
	return errors
}

// settled is drain, of which nothing fails.
func (d *Driver) settled() {
	d.Helper()
	if errors := d.drain(1); len(errors) > 0 {
		d.Fatalf("the worker failed: %v", errors)
	}
}

// upload is one start of an import.
type upload struct {
	path string
	as   string
	name string
	text string
	// data is the data part, absent when nil.
	data any
	// first puts the data part before the file.
	first   bool
	headers map[string]string
}

func (d *Driver) start(u upload) answer {
	d.Helper()
	if u.path == "" {
		u.path = "contact-imports"
	}
	if u.name == "" {
		u.name = "rows.csv"
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	data := func() {
		if u.data == nil {
			return
		}
		raw, err := json.Marshal(u.data)
		if err != nil {
			d.Fatal(err)
		}
		if err := form.WriteField("data", string(raw)); err != nil {
			d.Fatal(err)
		}
	}
	if u.first {
		data()
	}
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, u.name))
	header.Set("Content-Type", "application/octet-stream")
	part, err := form.CreatePart(header)
	if err != nil {
		d.Fatal(err)
	}
	if _, err := io.WriteString(part, u.text); err != nil {
		d.Fatal(err)
	}
	if !u.first {
		data()
	}
	if err := form.Close(); err != nil {
		d.Fatal(err)
	}
	return d.send("POST", "/api/"+u.path, u.as, form.FormDataContentType(), &body, u.headers)
}

// run starts an import, settles it, and returns it and its lines.
func (d *Driver) run(u upload) (map[string]any, []map[string]any) {
	d.Helper()
	id := d.start(u).data(d)["id"].(string)
	d.settled()
	return d.read(u, id)
}

func (d *Driver) read(u upload, id string) (map[string]any, []map[string]any) {
	d.Helper()
	path := u.path
	if path == "" {
		path = "contact-imports"
	}
	run := d.call("GET", path+"/"+id, u.as, nil).data(d)
	var lines []map[string]any
	for cursor := ""; ; {
		page := d.call("GET", path+"/"+id+"/lines?limit=500"+cursor, u.as, nil).data(d)
		for _, line := range page["items"].([]any) {
			lines = append(lines, line.(map[string]any))
		}
		next, _ := page["nextCursor"].(string)
		if next == "" {
			return run, lines
		}
		cursor = "&cursor=" + next
	}
}

// contact is the contact of a handle, as the caller reads it, or nil.
func (d *Driver) contact(as, handle string) map[string]any {
	d.Helper()
	for _, item := range d.call("GET", "contacts?limit=100", as, nil).data(d)["items"].([]any) {
		if row := item.(map[string]any); row["handle"] == handle {
			return row
		}
	}
	return nil
}

// want holds got to every member want names, and a list to its length.
func (d *Driver) want(what string, got, want any) {
	d.Helper()
	if problem := differs("", got, want); problem != "" {
		raw, _ := json.Marshal(got)
		d.Fatalf("%s: %s\ngot %s", what, problem, raw)
	}
}

func differs(at string, got, want any) string {
	switch w := want.(type) {
	case M:
		g, ok := got.(map[string]any)
		if !ok {
			return fmt.Sprintf("%s is %v, want an object", at, got)
		}
		for _, name := range slices.Sorted(maps.Keys(w)) {
			if problem := differs(at+"."+name, g[name], w[name]); problem != "" {
				return problem
			}
		}
		return ""
	case L:
		var g []any
		switch list := got.(type) {
		case []any:
			g = list
		case []map[string]any:
			for _, item := range list {
				g = append(g, item)
			}
		}
		if len(g) != len(w) {
			return fmt.Sprintf("%s holds %d, want %d", at, len(g), len(w))
		}
		for i := range w {
			if problem := differs(fmt.Sprintf("%s[%d]", at, i), g[i], w[i]); problem != "" {
				return problem
			}
		}
		return ""
	case int:
		if number(got) == float64(w) {
			return ""
		}
	default:
		if reflect.DeepEqual(got, want) {
			return ""
		}
	}
	return fmt.Sprintf("%s is %v, want %v", at, got, want)
}

// M is some members of an object, and L a list.
type (
	M map[string]any
	L []any
)

// Require is the environment a server's process runs in beside env.
func Require(env ...string) []string { return append(os.Environ(), env...) }
