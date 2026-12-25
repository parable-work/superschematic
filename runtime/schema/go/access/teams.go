package access

import "context"

// TeamAuthority reads the teams a principal belongs to (#735): the
// generated ORM of a database with a @teamMembers table implements it, on
// Postgres and on SQLite. Teams answers the teams ids are members of,
// directly or through another team, once each, read on every call, so a
// member removed from a team is refused the team's rows at its next call;
// a cycle in the membership ends the read.
type TeamAuthority interface {
	Teams(ctx context.Context, ids []string) ([]string, error)
}

// TenantTeamAuthority is a TeamAuthority whose teams are a tenant's (#923):
// Teams reads those of the tenant TeamsTenant names, and none for "".
type TenantTeamAuthority interface {
	TeamAuthority

	// TeamsTenant is the id of the tenant Teams reads in ctx: ctx's own, or
	// the one the database is bound to; "" for none.
	TeamsTenant(ctx context.Context) string
}

// TeamSubjects are the ids p's teams are read from: its own and, for an
// agent run, whom it acts for, whose audience it sees too. None for the
// anonymous caller, and for a share link alone, which is in no team (#1360).
func TeamSubjects(p Principal) []string {
	if p.Subject == "" || p.Kind == KindLink {
		return nil
	}
	ids := []string{p.Subject}
	if p.KindOrUser() == KindAgent && p.ActingFor != nil && p.ActingFor.Subject != "" {
		ids = append(ids, p.ActingFor.Subject)
	}
	return ids
}

// AudienceSubjects are the ids that are p's own (D156, #735): its subject,
// whom an agent run acts for, and the teams it belongs to. An owner is
// compared with them. Whom an audience admits is Audience.For's to say,
// which adds the request's share links and the members' id (#1360).
func AudienceSubjects(p Principal) []string {
	subjects := []string{p.Subject}
	if p.Kind == KindAgent && p.ActingFor != nil {
		subjects = append(subjects, p.ActingFor.Subject)
	}
	return append(subjects, p.Teams...)
}
