package access

import (
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/runtime/schema/go/share"
)

const (
	person = "10000000-0000-4000-8000-000000000001"
	agent  = "20000000-0000-4000-8000-000000000001"
	team   = "30000000-0000-4000-8000-000000000001"
	link   = "40000000-0000-4000-8000-000000000001"
)

// TestAudienceFor is the table of callers of #1360: whose ids an audience
// compares, and whom a null admits, on each kind of table.
func TestAudienceFor(t *testing.T) {
	tables := map[string]Audience{
		"plain":            {},
		"links":            {Members: true, Links: true},
		"public":           {Members: true, Public: true},
		"public and links": {Members: true, Public: true, Links: true},
	}
	type want struct {
		ids         []string
		read, later bool
	}
	members := share.MembersPrincipal
	for _, c := range []struct {
		name   string
		caller Principal
		want   map[string]want
	}{
		{"nobody", Principal{}, map[string]want{
			"plain": {nil, true, true}, "links": {}, "public": {nil, true, false}, "public and links": {nil, true, false},
		}},
		{"a user", Principal{Subject: person, Teams: []string{team}, Links: []string{link}}, map[string]want{
			"plain":            {[]string{person, team, link}, true, true},
			"links":            {[]string{person, team, link, members}, true, true},
			"public":           {[]string{person, team, link, members}, true, true},
			"public and links": {[]string{person, team, link, members}, true, true},
		}},
		{"a caller of no UUID", Principal{Subject: "svc:reports", Kind: KindExtension}, map[string]want{
			"plain": {nil, true, true}, "links": {[]string{members}, true, true}, "public": {[]string{members}, true, true}, "public and links": {[]string{members}, true, true},
		}},
		{"a guest", Principal{Subject: person, Guest: true, Teams: []string{team}, Links: []string{link}}, map[string]want{
			"plain": {[]string{person, team, link}, false, false}, "links": {[]string{person, team, link}, false, false},
			"public": {[]string{person, team, link}, true, false}, "public and links": {[]string{person, team, link}, true, false},
		}},
		{"a guest's agent run", Principal{Subject: agent, Kind: KindAgent, ActingFor: &ActingFor{Subject: person}, Guest: true}, map[string]want{
			"plain": {[]string{agent, person}, false, false}, "links": {[]string{agent, person}, false, false},
			"public": {[]string{agent, person}, true, false}, "public and links": {[]string{agent, person}, true, false},
		}},
		{"a member's agent run", Principal{Subject: agent, Kind: KindAgent, ActingFor: &ActingFor{Subject: person}}, map[string]want{
			"plain": {[]string{agent, person}, true, true}, "links": {[]string{agent, person, members}, true, true},
			"public": {[]string{agent, person, members}, true, true}, "public and links": {[]string{agent, person, members}, true, true},
		}},
		{"a link alone", Principal{Subject: link, Kind: KindLink, Links: []string{link}}, map[string]want{
			"plain": {}, "links": {[]string{link}, false, false}, "public": {}, "public and links": {[]string{link}, true, false},
		}},
		{"one who claims the members' id", Principal{Subject: members, Teams: []string{members}, Links: []string{UUIDWire(members)}}, map[string]want{
			"plain": {nil, true, true}, "links": {}, "public": {nil, true, false}, "public and links": {nil, true, false},
		}},
	} {
		for name, table := range tables {
			got := table.For(c.caller)
			if w := c.want[name]; !reflect.DeepEqual(got, Terms{IDs: w.ids, NullRead: w.read, NullLater: w.later}) {
				t.Errorf("%s on a table with %s: %+v, want %+v", c.name, name, got, w)
			}
		}
	}
}

// TestNamesMembers refuses the members' id wherever a principal could carry
// it, in either form of a UUID.
func TestNamesMembers(t *testing.T) {
	for name, p := range map[string]Principal{
		"subject":    {Subject: share.MembersPrincipal},
		"upper case": {Subject: "00000000-0000-8000-8000-000000000E01"},
		"wire form":  {Subject: UUIDWire(share.MembersPrincipal)},
		"acting for": {Subject: person, Kind: KindAgent, ActingFor: &ActingFor{Subject: share.MembersPrincipal}},
		"team":       {Subject: person, Teams: []string{team, share.MembersPrincipal}},
		"link":       {Subject: person, Links: []string{share.MembersPrincipal}},
	} {
		if !NamesMembers(p) || p.IsMember() {
			t.Errorf("%s: a principal that claims the members' id passed", name)
		}
	}
	if NamesMembers(Principal{Subject: person, Teams: []string{team}, Links: []string{link}}) {
		t.Error("a principal of its own ids is refused")
	}
}
