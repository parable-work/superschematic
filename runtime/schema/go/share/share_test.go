package share

import "testing"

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
