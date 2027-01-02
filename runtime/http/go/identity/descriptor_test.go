package identity_test

import (
	"bytes"
	"reflect"
	"testing"

	identitydesc "github.com/parable-work/superschematic/ir/descriptor/identity"
	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/schema/go/share"
)

func TestDescriptorWireRoundTrip(t *testing.T) {
	fixture := descriptorJSON(t, nil)
	var d identitydesc.Descriptor
	var err error
	d, err = identity.ParseDescriptor(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if d.OAuth == nil {
		t.Fatal("missing OAuth descriptor")
	}
	// Callers can still assign the formerly inline structs to matching
	// named types, including a table that itself contains inline columns.
	type loginColumns identitydesc.UserColumns
	type oauthClient identitydesc.OAuthClient
	var columns loginColumns = d.User.Columns
	var client oauthClient = d.OAuth.Client
	if columns.Login != "email" || client.Columns.ClientID == "" {
		t.Fatalf("missing login or client ID in %+v, %+v", columns, client)
	}
	got, err := d.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, fixture) {
		t.Errorf("descriptor changed on round trip:\n%s", got)
	}

	d.OAuth.Token.Columns.TokenHash = "token\x00hash"
	bad, err := d.JSON()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := identity.ParseDescriptor(bad); err == nil || err.Error() != "identity: descriptor: oauth.token.columns.tokenHash holds a NUL" {
		t.Errorf("bad OAuth column returned %v", err)
	}
}

func TestDescriptorInvitation(t *testing.T) {
	d, err := identity.ParseDescriptor(descriptorJSON(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	d.Invitation = &share.Invitation{
		Table: "invitation",
		Columns: share.InvitationColumns{
			ID: "id", Email: "email", TargetType: "target_type", TargetID: "target_id", Level: "level",
			InvitedBy: "invited_by", CreatedAt: "created_at", EndsAt: "ends_at", AcceptedAt: "accepted_at",
			AcceptedBy: "accepted_by", RevokedAt: "revoked_at", Tenant: "tenant_id",
		},
		Targets: map[string]share.Target{
			"Page": {
				Table: "page", Key: "id", UUID: true, Tenant: "tenant_id",
				Audience: "audience", Everyone: "everyone", Owner: "owner",
				Levels: []share.Level{{Level: "read", Field: "viewers", Column: "viewers", Resolved: "effective_viewers"}},
			},
		},
	}
	parse := func() (identity.Descriptor, error) {
		t.Helper()
		data, err := d.JSON()
		if err != nil {
			t.Fatal(err)
		}
		return identity.ParseDescriptor(data)
	}
	got, err := parse()
	if err != nil || !reflect.DeepEqual(got.Invitation, d.Invitation) {
		t.Fatalf("invitation round trip returned %+v, %v", got.Invitation, err)
	}
	d.Invitation.Targets["Page"].Levels[0].Resolved = ""
	if _, err := parse(); err == nil || err.Error() != "identity: descriptor: invitation.targets.Page.levels.0.resolved is empty" {
		t.Errorf("missing invitation column returned %v", err)
	}
}
