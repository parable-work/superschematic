package pgcheck

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestTeamMembersOnPostgres applies fixture-access-db's create.sql and checks
// the @teamMembers foreign key on team (ON DELETE CASCADE), the member
// validation trigger (refusing unknown members, parties, and self-membership
// with SQLSTATE 23503 naming member), delete cleanup triggers on account and
// team, and cycles between teams (#809).
func TestTeamMembersOnPostgres(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	conn := scratchDatabase(t, ctx, "superschematic_team_members")
	execScript(t, ctx, conn, "create.sql", readSQL(t, "create.sql"))

	// Verify the foreign key fk_team_member_team exists with ON DELETE CASCADE.
	var deleteAction string
	if err := conn.QueryRow(ctx, `
		SELECT confdeltype::text FROM pg_constraint
		WHERE conname = 'fk_team_member_team' AND contype = 'f'
	`).Scan(&deleteAction); err != nil || deleteAction != "c" {
		t.Fatalf("fk_team_member_team confdeltype = %q (%v), want 'c' (CASCADE)", deleteAction, err)
	}

	var userID, teamA, teamB string
	if err := conn.QueryRow(ctx, `INSERT INTO account (email) VALUES ('alice@example.com') RETURNING id::text`).Scan(&userID); err != nil {
		t.Fatalf("insert account: %v", err)
	}
	if err := conn.QueryRow(ctx, `INSERT INTO team ("name") VALUES ('Alpha') RETURNING id::text`).Scan(&teamA); err != nil {
		t.Fatalf("insert team A: %v", err)
	}
	if err := conn.QueryRow(ctx, `INSERT INTO team ("name") VALUES ('Beta') RETURNING id::text`).Scan(&teamB); err != nil {
		t.Fatalf("insert team B: %v", err)
	}

	// Valid memberships: user in team, and a cycle teamA <-> teamB.
	var membershipID string
	if err := conn.QueryRow(ctx, `INSERT INTO team_member (team, member) VALUES ($1, $2) RETURNING id::text`, teamA, userID).Scan(&membershipID); err != nil {
		t.Fatalf("insert user membership: %v", err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO team_member (team, member) VALUES ($1, $2), ($2, $1)`, teamA, teamB); err != nil {
		t.Fatalf("insert cyclic team memberships: %v", err)
	}

	expectFK := func(name string, err error, wantColumn string) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error, got nil", name)
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			t.Fatalf("%s: expected PgError, got %T: %v", name, err, err)
		}
		if pgErr.Code != "23503" {
			t.Errorf("%s: SQLSTATE = %q, want 23503 (msg: %s)", name, pgErr.Code, pgErr.Message)
		}
		if !strings.Contains(pgErr.Detail, "Key ("+wantColumn+")=(") {
			t.Errorf("%s: Detail = %q, want Key (%s)=(...)", name, pgErr.Detail, wantColumn)
		}
	}

	missing := "00000000-0000-4000-8000-000000000099"
	// Invalid team fails on FK.
	_, err := conn.Exec(ctx, `INSERT INTO team_member (team, member) VALUES ($1, $2)`, missing, userID)
	expectFK("nonexistent team", err, "team")

	// Nonexistent member fails with 23503 naming member.
	_, err = conn.Exec(ctx, `INSERT INTO team_member (team, member) VALUES ($1, $2)`, teamA, missing)
	expectFK("nonexistent member", err, "member")

	// Self-membership fails with 23503 naming member.
	_, err = conn.Exec(ctx, `INSERT INTO team_member (team, member) VALUES ($1, $1)`, teamA)
	expectFK("self-membership insert", err, "member")

	// UPDATE into nonexistent member or self-membership fails too.
	_, err = conn.Exec(ctx, `UPDATE team_member SET member = $1 WHERE id = $2`, missing, membershipID)
	expectFK("nonexistent member update", err, "member")
	_, err = conn.Exec(ctx, `UPDATE team_member SET member = team WHERE id = $1`, membershipID)
	expectFK("self-membership update", err, "member")

	// Deleting a user deletes its memberships via trg_account_team_members_clear.
	if _, err := conn.Exec(ctx, `DELETE FROM account WHERE id = $1`, userID); err != nil {
		t.Fatalf("delete account: %v", err)
	}
	var count int
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM team_member WHERE member = $1`, userID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("after deleting user, remaining memberships = %d (%v), want 0", count, err)
	}

	// Deleting teamB cascades rows where team = teamB (ON DELETE CASCADE) and
	// clears rows where member = teamB (trg_team_team_members_clear).
	if _, err := conn.Exec(ctx, `DELETE FROM team WHERE id = $1`, teamB); err != nil {
		t.Fatalf("delete teamB: %v", err)
	}
	if err := conn.QueryRow(ctx, `SELECT count(*) FROM team_member`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("after deleting teamB, remaining memberships = %d (%v), want 0", count, err)
	}

	// drop.sql removes triggers, functions, and tables cleanly.
	execScript(t, ctx, conn, "drop.sql", readSQL(t, "drop.sql"))
}
