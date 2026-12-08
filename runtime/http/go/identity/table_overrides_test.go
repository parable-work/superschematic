package identity_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/identity"
)

// renameIdentityTablesDDL renames the API key, OAuth and role proposal
// tables of the fixture, and a column of each, as the User trait's apiKey,
// oauthClient, oauthGrant, oauthCode and oauthToken options and the
// UserRole trait's proposal name them (#661). The fixture's names are gone
// afterwards, so a statement that still uses one fails.
const renameIdentityTablesDDL = `
ALTER TABLE "user_api_key" RENAME TO "auth_api_keys";
ALTER TABLE "auth_api_keys" RENAME COLUMN "user_id" TO "account_id";
ALTER TABLE "auth_api_keys" RENAME COLUMN "token_hash" TO "key_hash";
ALTER TABLE "oauth_client" RENAME TO "auth_oauth_clients";
ALTER TABLE "auth_oauth_clients" RENAME COLUMN "client_id" TO "client_key";
ALTER TABLE "oauth_grant" RENAME TO "auth_oauth_grants";
ALTER TABLE "auth_oauth_grants" RENAME COLUMN "client_id" TO "client_ref";
ALTER TABLE "auth_oauth_grants" RENAME COLUMN "revoked_at" TO "withdrawn_at";
ALTER TABLE "oauth_code" RENAME TO "auth_oauth_codes";
ALTER TABLE "auth_oauth_codes" RENAME COLUMN "code_hash" TO "code_digest";
ALTER TABLE "oauth_token" RENAME TO "auth_oauth_tokens";
ALTER TABLE "auth_oauth_tokens" RENAME COLUMN "grant_id" TO "grant_ref";
ALTER TABLE "user_role_proposal" RENAME TO "auth_role_proposals";
ALTER TABLE "auth_role_proposals" RENAME COLUMN "proposed_by_id" TO "proposer_id";
`

// renamedIdentityDescriptor is the descriptor of renameIdentityTablesDDL's
// tables, as identitydesc writes it from the trait options.
func renamedIdentityDescriptor(t *testing.T) []byte {
	t.Helper()
	var proposal map[string]any
	if err := json.Unmarshal(roleProposalDescriptorJSON(t), &proposal); err != nil {
		t.Fatal(err)
	}
	return descriptorJSON(t, func(d map[string]any) {
		key := d["apiKey"].(map[string]any)
		key["table"] = "auth_api_keys"
		key["columns"].(map[string]any)["user"] = "account_id"
		key["columns"].(map[string]any)["tokenHash"] = "key_hash"

		oauth := d["oauth"].(map[string]any)
		client := oauth["client"].(map[string]any)
		client["table"] = "auth_oauth_clients"
		client["columns"].(map[string]any)["clientId"] = "client_key"
		grant := oauth["grant"].(map[string]any)
		grant["table"] = "auth_oauth_grants"
		grant["columns"].(map[string]any)["client"] = "client_ref"
		grant["columns"].(map[string]any)["revokedAt"] = "withdrawn_at"
		code := oauth["code"].(map[string]any)
		code["table"] = "auth_oauth_codes"
		code["columns"].(map[string]any)["codeHash"] = "code_digest"
		token := oauth["token"].(map[string]any)
		token["table"] = "auth_oauth_tokens"
		token["columns"].(map[string]any)["grant"] = "grant_ref"

		p := proposal["roleProposal"].(map[string]any)
		p["table"] = "auth_role_proposals"
		p["columns"].(map[string]any)["proposedBy"] = "proposer_id"
		d["roleProposal"] = p
	})
}

// TestRenamedAPIKeyOAuthAndProposalTables: the store reads and writes the
// API key, OAuth and role proposal tables by the names the descriptor
// gives them, on SQLite and, when it is set, Postgres (#661).
func TestRenamedAPIKeyOAuthAndProposalTables(t *testing.T) {
	for _, db := range databases(t) {
		t.Run(string(db.dialect), func(t *testing.T) {
			applyRoleProposalDDL(t, db)
			if _, err := db.db.Exec(renameIdentityTablesDDL); err != nil {
				t.Fatalf("rename identity tables: %v", err)
			}
			s, err := identity.NewSQLStore(db.db, db.dialect, renamedIdentityDescriptor(t))
			if err != nil {
				t.Fatalf("NewSQLStore: %v", err)
			}
			ctx := context.Background()
			alice := mustCreateUser(t, s, "alice@example.com", "Alice")
			bob := mustCreateUser(t, s, "bob@example.com", "Bob")

			// API keys.
			key, err := s.CreateAPIKey(ctx, identity.NewAPIKeyRow{
				UserID: alice.ID, Name: "ci", TokenHash: hashOf(1), TokenHint: "abcd",
				Permissions: []string{"notes.read"}, CreatedAt: at(0), ExpiresAt: at(time.Hour),
			})
			if err != nil {
				t.Fatalf("CreateAPIKey: %v", err)
			}
			rec, err := s.FindAPIKey(ctx, hashOf(1))
			if err != nil || rec.APIKey.ID != key.ID || rec.User.ID != alice.ID {
				t.Fatalf("FindAPIKey = %+v, %v", rec, err)
			}
			if err := s.TouchAPIKey(ctx, key.ID, at(time.Minute), at(0)); err != nil {
				t.Fatalf("TouchAPIKey: %v", err)
			}
			if keys, err := s.ListAPIKeys(ctx, alice.ID); err != nil || len(keys) != 1 || keys[0].ID != key.ID {
				t.Fatalf("ListAPIKeys = %+v, %v", keys, err)
			}
			if _, err := s.RotateAPIKey(ctx, alice.ID, key.ID, hashOf(2), "efgh", at(2*time.Minute)); err != nil {
				t.Fatalf("RotateAPIKey: %v", err)
			}
			if rec, err := s.FindAPIKey(ctx, hashOf(2)); err != nil || rec.APIKey.ID != key.ID {
				t.Fatalf("FindAPIKey after rotate = %+v, %v", rec, err)
			}

			// OAuth: a client, a grant and a token written by hand, read and
			// touched by the store, and revoked when the user is disabled.
			ts := func(t time.Time) any {
				if db.dialect == identity.SQLite {
					return t.UTC().Format(identity.SQLiteTimeLayout)
				}
				return t.UTC()
			}
			redirects := "?"
			if db.dialect == identity.Postgres {
				redirects = "ARRAY(SELECT e FROM json_array_elements_text(CAST(? AS json)) WITH ORDINALITY AS p(e, n) ORDER BY n)"
			}
			var clientID, grantID string
			if err := db.db.QueryRow(db.placeholders(
				`INSERT INTO "auth_oauth_clients" ("client_key", "kind", "name", "redirect_uris", "created_at") VALUES (?, 'registered', 'Claude', `+redirects+`, ?) RETURNING "id"`),
				"dcr_test_client", `["https://claude.ai/callback"]`, ts(at(0)),
			).Scan(&clientID); err != nil {
				t.Fatalf("insert client: %v", err)
			}
			if err := db.db.QueryRow(db.placeholders(
				`INSERT INTO "auth_oauth_grants" ("user_id", "client_ref", "resource", "created_at", "expires_at") VALUES (?, ?, ?, ?, ?) RETURNING "id"`),
				databaseKey(t, alice.ID), clientID, "https://app.example.com/api/mcp", ts(at(0)), ts(at(2*time.Hour)),
			).Scan(&grantID); err != nil {
				t.Fatalf("insert grant: %v", err)
			}
			if _, err := db.db.Exec(db.placeholders(
				`INSERT INTO "auth_oauth_tokens" ("grant_ref", "kind", "token_hash", "created_at", "expires_at") VALUES (?, 'access', ?, ?, ?)`),
				grantID, hashOf(3), ts(at(0)), ts(at(time.Hour)),
			); err != nil {
				t.Fatalf("insert token: %v", err)
			}
			tok, err := s.FindOAuthToken(ctx, hashOf(3))
			if err != nil || tok.User.ID != alice.ID || tok.Grant.RevokedAt != nil {
				t.Fatalf("FindOAuthToken = %+v, %v", tok, err)
			}
			if err := s.TouchOAuthGrant(ctx, tok.Grant.ID, at(time.Minute), at(0)); err != nil {
				t.Fatalf("TouchOAuthGrant: %v", err)
			}

			// Role proposals.
			role, err := s.CreateRole(ctx, "editor", []string{"notes.read"})
			if err != nil {
				t.Fatal(err)
			}
			prop, err := s.CreateRoleProposal(ctx, identity.NewRoleProposal{
				Kind: identity.RoleProposalKindGrantRole, RoleID: role.ID, UserID: alice.ID,
				ProposedBy: alice.ID, ProposedAt: at(time.Minute),
			})
			if err != nil {
				t.Fatalf("CreateRoleProposal: %v", err)
			}
			if props, err := s.ListRoleProposals(ctx, identity.RoleProposalStatusPending); err != nil || len(props) != 1 || props[0].ProposedBy != alice.ID {
				t.Fatalf("ListRoleProposals = %+v, %v", props, err)
			}
			approved, err := s.ApproveRoleProposal(ctx, prop.ID, bob.ID, at(2*time.Minute))
			if err != nil || approved.Status != identity.RoleProposalStatusApproved {
				t.Fatalf("ApproveRoleProposal = %+v, %v", approved, err)
			}
			if roles, err := s.UserRoles(ctx, alice.ID); err != nil || len(roles) != 1 {
				t.Fatalf("UserRoles = %+v, %v", roles, err)
			}

			// Disabling the user revokes the key and the grant.
			if err := s.SetDisabled(ctx, alice.ID, true, at(5*time.Minute)); err != nil {
				t.Fatalf("SetDisabled: %v", err)
			}
			if rec, err := s.FindAPIKey(ctx, hashOf(2)); err != nil || rec.APIKey.RevokedAt == nil {
				t.Fatalf("FindAPIKey after disable = %+v, %v", rec, err)
			}
			if tok, err := s.FindOAuthToken(ctx, hashOf(3)); err != nil || tok.Grant.RevokedAt == nil {
				t.Fatalf("FindOAuthToken after disable = %+v, %v", tok, err)
			}
			if err := s.RevokeAPIKey(ctx, alice.ID, key.ID, at(6*time.Minute)); err == nil {
				t.Error("RevokeAPIKey of a revoked key succeeded")
			}
		})
	}
}
