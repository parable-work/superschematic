package share

import (
	"encoding/json"
	"testing"

	sharedesc "github.com/parable-work/superschematic/ir/descriptor/share"
)

func TestPlBuildMustParse(t *testing.T) {
	d := MustParse(`{"version":1,"links":{"type":"ShareLink","table":"share_link","columns":{"id":"id","tokenHash":"token_hash"},"targets":["Page"]},"targets":{"Page":{"table":"page","key":"id","public":true,"levels":[{"level":"read","field":"audienceNamed","column":"audience_named","resolved":"effective_audience"}]}}}`)
	if d.Links.Columns.TokenHash != "token_hash" || !d.Targets["Page"].Public || d.Targets["Page"].Levels[0].Resolved != "effective_audience" || d.Invitations != nil {
		t.Errorf("read %+v", d)
	}
	defer func() {
		if recover() == nil {
			t.Error("a descriptor of another version is read")
		}
	}()
	MustParse(`{"version":2}`)
}

// A schema with only mentions omits the other tables and the target map.
// The tenant column is optional and the declared column order is stable.
func TestMentionsDescriptorRoundTrip(t *testing.T) {
	const data = `{"version":1,"mentions":{"Page":{"table":"page_mentions",` +
		`"columns":{"row":"page_id","person":"person_id","mentionedAt":"added","removedAt":"removed"},` +
		`"people":"User","queue":"notify"}}}`
	var d *sharedesc.Descriptor = MustParse(data)
	columns := d.Mentions["Page"].Columns
	if columns != (MentionColumns{Row: "page_id", Person: "person_id", MentionedAt: "added", RemovedAt: "removed"}) {
		t.Errorf("unexpected columns %+v", columns)
	}
	got, err := json.Marshal(d)
	if err != nil || string(got) != data {
		t.Errorf("descriptor round trip returned %s, %v", got, err)
	}
}
