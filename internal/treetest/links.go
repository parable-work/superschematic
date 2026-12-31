package treetest

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// Links is the API of links beyond a relation, which RunLinks runs its
// scenario over.
func Links(sqlite bool) API {
	return API{API: "fixture-links-api", DB: "fixture-links-db", SQLite: sqlite}
}

// RunLinks runs the scenario of links beyond a relation over the servers
// command starts, on a database of ddl's: plain IDs that a foreign key holds
// (ForeignKey), one of them by a value, and pairs of fields that hold the same
// value on both rows (within).
func RunLinks(t *testing.T, a API, ddl string, command func() *exec.Cmd) {
	l := &albums{server: start(t, a, ddl, command), ada: &caller{id: "00000000-0000-4000-8000-0000000000a1", host: hostOne}}
	l.exec(t, "INSERT INTO member (id, name, email) VALUES ('"+l.ada.id+"', 'Ada', 'ada@example.com')")
	for _, c := range []struct {
		name string
		run  func(*testing.T, *albums)
	}{
		{"a write that names no row is refused at its member", namesNone},
		{"the fields a link holds equal cannot part from either side", staysPaired},
		{"a value another row's link holds is still referenced", stillReferenced},
		{"a delete does what onDelete says, and leaves the pairs", onDelete},
		{"a merge moves the pairs together or is refused", mergesPairs},
		{"a list is filtered by a plain ID", filtersByPlainID},
	} {
		t.Run(c.name, func(t *testing.T) { c.run(t, l) })
	}
}

// albums is the running API and the member who writes to it.
type albums struct {
	*server
	ada *caller
}

// comment is a comment as its routes answer it.
type comment struct {
	ID       string  `json:"id"`
	AlbumID  string  `json:"albumId"`
	PhotoID  string  `json:"photoId"`
	ReplyTo  *string `json:"replyTo"`
	Author   string  `json:"author"`
	Reviewer *string `json:"reviewer"`
}

func (l *albums) ask(t testing.TB, method, path string, sent any) answer {
	t.Helper()
	a, err := l.send(request{as: l.ada, method: method, path: path, body: sent})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// create makes a row under the routes of plural, and is its id.
func (l *albums) create(t testing.TB, plural string, sent body) string {
	t.Helper()
	return data[struct {
		ID string `json:"id"`
	}](t, l.ask(t, "POST", plural, sent)).ID
}

// said is a comment's body with the members given over it.
func (l *albums) said(album, photo string, more body) body {
	sent := body{"albumId": album, "photoId": photo, "text": "fine", "author": base62(l.ada.id)}
	for name, value := range more {
		sent[name] = value
	}
	return sent
}

func (l *albums) read(t testing.TB, id string) comment {
	t.Helper()
	return data[comment](t, l.ask(t, "GET", "comments/"+id, nil))
}

// missing holds an answer to the 400 of one member that names no row.
func missing(t testing.TB, a answer, member, related string) {
	t.Helper()
	var sent struct {
		Errors map[string][]struct{ Validator, Message string } `json:"errors"`
	}
	if err := json.Unmarshal([]byte(a.text), &sent); err != nil {
		t.Fatalf("%s: %v: %s", a.asked, err, a.text)
	}
	got := fmt.Sprint(a.status, " ", sent.Errors)
	if want := fmt.Sprintf("400 map[%s:[{reference names no %s}]]", member, related); got != want {
		t.Fatalf("%s: %s, want %s: %s", a.asked, got, want, a.text)
	}
}

// inUse holds an answer to the 409 of a row that others still name.
func inUse(t testing.TB, a answer, name string) {
	t.Helper()
	want(t, a, "409 conflict")
	if !strings.Contains(a.text, name+" is still referenced") {
		t.Fatalf("%s: want %s still referenced: %s", a.asked, name, a.text)
	}
}

// scene is what each step begins with: two albums, a photo of each, a comment
// under the first photo and one that answers it.
type scene struct{ trip, party, pier, cake, first, reply string }

func (l *albums) scene(t testing.TB) scene {
	t.Helper()
	var s scene
	s.trip, s.party = l.create(t, "albums", body{"title": "Trip"}), l.create(t, "albums", body{"title": "Party"})
	s.pier = l.create(t, "photos", body{"albumId": s.trip, "slot": "pier"})
	s.cake = l.create(t, "photos", body{"albumId": s.party, "slot": "cake"})
	s.first = l.create(t, "comments", l.said(s.trip, s.pier, nil))
	s.reply = l.create(t, "comments", l.said(s.trip, s.pier, body{"replyTo": s.first}))
	return s
}

// member makes a member whose address is name's.
func (l *albums) member(t testing.TB, name string) string {
	t.Helper()
	return l.create(t, "members", body{"name": name, "email": name + "@example.com"})
}

// frame hangs a photo on a wall, which no route does.
func (l *albums) frame(t testing.TB, wall, place, photo string) {
	t.Helper()
	l.exec(t, fmt.Sprintf("INSERT INTO frame (id, wall, place, photo) VALUES ('%s', '%s', '%s', '%s')", uuid(photo), wall, place, uuid(photo)))
}

func namesNone(t *testing.T, l *albums) {
	s, nobody := l.scene(t), base62("00000000-0000-4000-8000-0000000000ff")
	for _, c := range []struct {
		sent            body
		member, related string
	}{
		{body{"author": nobody}, "author", "Member"},
		{body{"photoId": nobody}, "photoId", "Photo"},
		{body{"replyTo": nobody}, "replyTo", "Comment"},
		{body{"reviewer": "nobody@example.com"}, "reviewer", "Member"},
	} {
		missing(t, l.ask(t, "POST", "comments", l.said(s.trip, s.pier, c.sent)), c.member, c.related)
	}
	missing(t, l.ask(t, "PATCH", "comments/"+s.reply, body{"replyTo": nobody}), "replyTo", "Comment")
	missing(t, l.ask(t, "PATCH", "comments/"+s.reply, body{"reviewer": "nobody@example.com"}), "reviewer", "Member")
	missing(t, l.ask(t, "POST", "photos", body{"albumId": nobody, "slot": "gone"}), "albumId", "Album")
	missing(t, l.ask(t, "PATCH", "photos/"+s.cake, body{"albumId": nobody}), "albumId", "Album")
	missing(t, l.ask(t, "POST", "members", body{"name": "Bo", "invitedBy": nobody}), "invitedBy", "Member")
	missing(t, l.ask(t, "POST", "labels", body{"wall": "north", "place": "9", "text": "Pier"}), "place", "Frame")
}

func staysPaired(t *testing.T, l *albums) {
	s := l.scene(t)
	missing(t, l.ask(t, "POST", "comments", l.said(s.party, s.pier, nil)), "photoId", "Photo")
	missing(t, l.ask(t, "POST", "comments", l.said(s.party, s.cake, body{"replyTo": s.first})), "replyTo", "Comment")
	missing(t, l.ask(t, "POST", "photos", body{"albumId": s.party, "slot": "crop", "originalId": s.pier}), "originalId", "Photo")
	// The link is refused when the write sets the other field of its pair.
	alone := l.create(t, "comments", l.said(s.trip, s.pier, nil))
	missing(t, l.ask(t, "PATCH", "comments/"+alone, body{"albumId": s.party}), "photoId", "Photo")
	missing(t, l.ask(t, "PATCH", "comments/"+alone, body{"photoId": s.cake}), "photoId", "Photo")
	missing(t, l.ask(t, "PATCH", "comments/"+s.reply, body{"albumId": s.party, "photoId": s.cake}), "replyTo", "Comment")
	want(t, l.ask(t, "PATCH", "comments/"+alone, body{"albumId": s.party, "photoId": s.cake}), "200")
	if got := l.read(t, alone); got.AlbumID != s.party || got.PhotoID != s.cake {
		t.Fatalf("the comment is in album %s under photo %s, want %s and %s", got.AlbumID, got.PhotoID, s.party, s.cake)
	}

	l.frame(t, "west", "1", s.pier)
	missing(t, l.ask(t, "POST", "labels", body{"wall": "east", "place": "1", "text": "Pier"}), "place", "Frame")
	want(t, l.ask(t, "POST", "labels", body{"wall": "west", "place": "1", "text": "Pier"}), "200")
}

func stillReferenced(t *testing.T, l *albums) {
	s := l.scene(t)
	// Another row holds the field equal to its own.
	inUse(t, l.ask(t, "PATCH", "photos/"+s.pier, body{"albumId": s.party}), "Photo")
	inUse(t, l.ask(t, "PATCH", "comments/"+s.first, body{"albumId": s.party, "photoId": s.cake}), "Comment")
	want(t, l.ask(t, "PATCH", "photos/"+s.pier, body{"slot": "dock"}), "200")
	want(t, l.ask(t, "PATCH", "photos/"+s.cake, body{"albumId": s.trip}), "200")

	// Another row names this one by it.
	flo := l.member(t, "flo")
	want(t, l.ask(t, "PATCH", "members/"+flo, body{"email": "flora@example.com"}), "200")
	l.create(t, "comments", l.said(s.trip, s.pier, body{"reviewer": "flora@example.com"}))
	inUse(t, l.ask(t, "PATCH", "members/"+flo, body{"email": "flo@example.com"}), "Member")
	want(t, l.ask(t, "PATCH", "members/"+flo, body{"name": "Flora"}), "200")
}

func onDelete(t *testing.T, l *albums) {
	s := l.scene(t)
	eve := l.member(t, "eve")
	theirs := l.create(t, "comments", l.said(s.trip, s.pier, body{"author": eve}))
	asked := l.create(t, "comments", l.said(s.trip, s.pier, body{"replyTo": s.first, "reviewer": "eve@example.com"}))
	guest := l.create(t, "members", body{"name": "Gil", "invitedBy": eve})

	want(t, l.ask(t, "DELETE", "comments/"+s.first, nil), "200")
	want(t, l.ask(t, "DELETE", "members/"+eve, nil), "200")
	want(t, l.ask(t, "GET", "comments/"+theirs, nil), "404 not_found")
	if got, want := l.read(t, asked), (comment{ID: asked, AlbumID: s.trip, PhotoID: s.pier, Author: base62(l.ada.id)}); !reflect.DeepEqual(got, want) {
		t.Fatalf("the comment is %+v, want %+v", got, want)
	}
	if got := data[struct {
		InvitedBy *string `json:"invitedBy"`
	}](t, l.ask(t, "GET", "members/"+guest, nil)).InvitedBy; got != nil {
		t.Fatalf("the member was invited by %s, want nobody", *got)
	}

	inUse(t, l.ask(t, "DELETE", "members/"+base62(l.ada.id), nil), "Member")
	l.frame(t, "south", "1", s.pier)
	inUse(t, l.ask(t, "DELETE", "photos/"+s.pier, nil), "Photo")
}

func mergesPairs(t *testing.T, l *albums) {
	s := l.scene(t)
	crop := l.create(t, "photos", body{"albumId": s.trip, "slot": "crop"})
	want(t, l.ask(t, "POST", "photos/"+s.pier+"/merge/"+s.cake, nil), "409 conflict")
	want(t, l.ask(t, "GET", "photos/"+s.pier, nil), "200")
	want(t, l.ask(t, "POST", "photos/"+s.pier+"/merge/"+crop, nil), "200")
	want(t, l.ask(t, "POST", "albums/"+s.trip+"/merge/"+s.party, nil), "200")
	if got, want := l.read(t, s.reply), (comment{ID: s.reply, AlbumID: s.party, PhotoID: crop, ReplyTo: &s.first, Author: base62(l.ada.id)}); !reflect.DeepEqual(got, want) {
		t.Fatalf("the comment is %+v, want %+v", got, want)
	}

	hal, ida := l.member(t, "hal"), l.member(t, "ida")
	silent := l.create(t, "members", body{"name": "Jo"})
	asked := l.create(t, "comments", l.said(s.party, s.cake, body{"reviewer": "hal@example.com"}))
	want(t, l.ask(t, "POST", "members/"+hal+"/merge/"+silent, nil), "409 conflict")
	want(t, l.ask(t, "POST", "members/"+hal+"/merge/"+ida, nil), "200")
	if got := l.read(t, asked).Reviewer; got == nil || *got != "ida@example.com" {
		t.Fatalf("the comment waits for %v, want ida@example.com", got)
	}
}

func filtersByPlainID(t *testing.T, l *albums) {
	s := l.scene(t)
	kim := l.member(t, "kim")
	theirs := l.create(t, "comments", l.said(s.trip, s.pier, body{"author": kim}))
	for query, want := range map[string]string{
		"author]=" + kim:      theirs,
		"replyTo]=" + s.first: s.reply,
		"author]=" + s.first:  "",
	} {
		var got []string
		for _, c := range data[struct{ Items []comment }](t, l.ask(t, "GET", "comments?filter["+query, nil)).Items {
			got = append(got, c.ID)
		}
		if strings.Join(got, " ") != want {
			t.Fatalf("filter[%s found %v, want %q", query, got, want)
		}
	}
}
