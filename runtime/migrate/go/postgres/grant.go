package postgres

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
)

var _ migrate.Granter = (*Driver)(nil)

// grantable lists the objects the connection's user may give privileges
// on: the tables, partitioned tables, views, materialized views and
// sequences outside the system schemas, owned by the user or a role it
// inherits, which no extension owns, with the schema of each and whether
// the user may give USAGE on that schema. $1 lists the tables to leave
// out, and $2 the schemas. $3, when it is not empty, is the one schema
// whose objects are listed: the driver's target schema.
const grantable = `
SELECT n.nspname, c.relname, c.relkind::text,
       has_schema_privilege(n.oid, 'USAGE WITH GRANT OPTION')
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S')
  AND n.nspname <> 'information_schema' AND n.nspname NOT LIKE 'pg\_%'
  AND pg_has_role(c.relowner, 'USAGE')
  AND NOT (c.relname = ANY($1::text[]) AND c.relkind IN ('r', 'p'))
  AND NOT n.nspname = ANY($2::text[])
  AND ($3::text = '' OR n.nspname = $3::text)
  AND NOT EXISTS (
    SELECT 1 FROM pg_depend d
    WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')
ORDER BY n.nspname, c.relname`

// grantees lists the roles the connection's user, or a role it inherits,
// gave privileges on the objects grantable lists, or USAGE on a schema it
// owns, other than the owners themselves, PUBLIC and the roles the user
// is granted, directly or through other roles (mine, read from
// pg_auth_members, since pg_has_role makes a superuser a member of every
// role). On Cloud SQL the database's owner, cloudsqlsuperuser, a role the
// migrator is granted, holds CREATE on the public schema from
// pg_database_owner: that grant is the platform's, not one a job gave.
// $1 lists the schemas to leave out, their objects' grants and their own.
// $2, when it is not empty, is the one schema whose grants are listed.
const grantees = `
WITH RECURSIVE mine(oid) AS (
  SELECT oid FROM pg_roles WHERE rolname = current_user
  UNION
  SELECT m.roleid FROM pg_auth_members m JOIN mine ON m.member = mine.oid
)
SELECT r.rolname
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
CROSS JOIN LATERAL aclexplode(c.relacl) a
JOIN pg_roles r ON r.oid = a.grantee
WHERE c.relkind IN ('r', 'p', 'v', 'm', 'S')
  AND n.nspname <> 'information_schema' AND n.nspname NOT LIKE 'pg\_%'
  AND pg_has_role(c.relowner, 'USAGE')
  AND pg_has_role(a.grantor, 'USAGE')
  AND a.grantee <> c.relowner
  AND a.grantee NOT IN (SELECT oid FROM mine)
  AND NOT n.nspname = ANY($1::text[])
  AND ($2::text = '' OR n.nspname = $2::text)
UNION
SELECT r.rolname
FROM pg_namespace n
CROSS JOIN LATERAL aclexplode(n.nspacl) a
JOIN pg_roles r ON r.oid = a.grantee
WHERE n.nspname <> 'information_schema' AND n.nspname NOT LIKE 'pg\_%'
  AND pg_has_role(n.nspowner, 'USAGE')
  AND pg_has_role(a.grantor, 'USAGE')
  AND a.grantee <> n.nspowner
  AND a.privilege_type = 'USAGE'
  AND a.grantee NOT IN (SELECT oid FROM mine)
  AND NOT n.nspname = ANY($1::text[])
  AND ($2::text = '' OR n.nspname = $2::text)
ORDER BY 1`

// GrantReadWrite gives each role USAGE on the schemas that hold the
// database's objects, SELECT, INSERT, UPDATE and DELETE on its tables,
// SELECT on its views and USAGE and SELECT on its sequences, and takes
// every privilege on them back from any other role the connection's user
// gave privileges to, all in one transaction. It leaves out the tables
// and the schemas of except, extensions' objects and objects of system
// schemas, and a schema the user may not give USAGE on, such as one only
// PUBLIC may use. With a target schema (Options.Schema) the objects, the
// schema and the grants taken back are that schema's alone: what another
// schema of the database holds, and who may use it, is left as it is.
func (d *Driver) GrantReadWrite(ctx context.Context, roles []string, except migrate.Except) (*migrate.Grants, error) {
	var out *migrate.Grants
	err := d.Transact(ctx, migrate.TxOptions{}, func(ctx context.Context, c migrate.Conn) error {
		var err error
		out, err = d.GrantReadWriteIn(ctx, c, roles, except)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// readers lists the roles other than the owners, PUBLIC and the
// connection's user's own roles that hold a privilege on one of the tables
// $1 names, and the tables that exist among them, qualified.
const readers = `
WITH RECURSIVE mine(oid) AS (
  SELECT oid FROM pg_roles WHERE rolname = current_user
  UNION
  SELECT m.roleid FROM pg_auth_members m JOIN mine ON m.member = mine.oid
)
SELECT DISTINCT 'role', r.rolname
FROM pg_class c
CROSS JOIN LATERAL aclexplode(c.relacl) a
JOIN pg_roles r ON r.oid = a.grantee
WHERE c.oid IN (SELECT to_regclass(t) FROM unnest($1::text[]) AS t)
  AND a.grantee <> c.relowner
  AND a.grantee NOT IN (SELECT oid FROM mine)
UNION
SELECT 'table', quote_ident(n.nspname) || '.' || quote_ident(c.relname)
FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.oid IN (SELECT to_regclass(t) FROM unnest($1::text[]) AS t)
ORDER BY 1, 2`

// GrantReadWriteIn is GrantReadWrite in the caller's transaction, with the
// tables except.Read names given to the roles to read alone.
func (d *Driver) GrantReadWriteIn(ctx context.Context, c migrate.Conn, roles []string, except migrate.Except) (*migrate.Grants, error) {
	out := &migrate.Grants{}
	err := func() error {
		var tables, views, sequences, schemas []string
		err := c.Query(ctx, grantable, []any{exceptArray(except.Tables), exceptArray(except.Schemas), d.schema}, func(scan func(dest ...any) error) error {
			var schema, name, kind string
			var schemaGrant bool
			if err := scan(&schema, &name, &kind, &schemaGrant); err != nil {
				return err
			}
			qualified := pgx.Identifier{schema, name}.Sanitize()
			switch kind {
			case "r", "p":
				tables = append(tables, qualified)
			case "v", "m":
				views = append(views, qualified)
			case "S":
				sequences = append(sequences, qualified)
			}
			q := pgx.Identifier{schema}.Sanitize()
			if schemaGrant && !slices.Contains(schemas, q) {
				schemas = append(schemas, q)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("postgres: list the objects to grant on: %w", err)
		}
		var others []string
		err = c.Query(ctx, grantees, []any{exceptArray(except.Schemas), d.schema}, func(scan func(dest ...any) error) error {
			var role string
			if err := scan(&role); err != nil {
				return err
			}
			if !slices.Contains(roles, role) {
				others = append(others, role)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("postgres: list the roles granted: %w", err)
		}
		for _, role := range others {
			r := pgx.Identifier{role}.Sanitize()
			for _, revoke := range []struct {
				what    string
				objects []string
			}{
				{"ALL ON TABLE", append(slices.Clone(tables), views...)},
				{"ALL ON SEQUENCE", sequences},
				{"USAGE ON SCHEMA", schemas},
			} {
				if len(revoke.objects) == 0 {
					continue
				}
				if err := c.Exec(ctx, fmt.Sprintf("REVOKE %s %s FROM %s", revoke.what, strings.Join(revoke.objects, ", "), r)); err != nil {
					return fmt.Errorf("postgres: revoke the privileges of %s: %w", role, err)
				}
			}
		}
		for _, role := range roles {
			r := pgx.Identifier{role}.Sanitize()
			for _, grant := range []struct {
				what    string
				objects []string
			}{
				{"USAGE ON SCHEMA", schemas},
				{"SELECT, INSERT, UPDATE, DELETE ON TABLE", tables},
				{"SELECT ON TABLE", views},
				{"USAGE, SELECT ON SEQUENCE", sequences},
			} {
				if len(grant.objects) == 0 {
					continue
				}
				if err := c.Exec(ctx, fmt.Sprintf("GRANT %s %s TO %s", grant.what, strings.Join(grant.objects, ", "), r)); err != nil {
					return fmt.Errorf("postgres: grant %s privileges: %w", role, err)
				}
			}
		}
		out.Objects = len(tables) + len(views) + len(sequences)
		out.Schemas = len(schemas)
		out.Revoked = others
		// The tables read alone are the runner's: in the target schema,
		// named there, whatever else the search_path holds.
		read := except.Read
		if d.schema != "" {
			read = make([]string, len(except.Read))
			for i, name := range except.Read {
				read[i] = pgx.Identifier{d.schema, name}.Sanitize()
			}
		}
		return grantRead(ctx, c, roles, read, out)
	}()
	if err != nil {
		return nil, err
	}
	return out, nil
}

// grantRead gives each role SELECT alone on the tables of read that exist,
// and takes every privilege on them back from any other role.
func grantRead(ctx context.Context, c migrate.Conn, roles, read []string, out *migrate.Grants) error {
	if len(read) == 0 {
		return nil
	}
	var holders, tables []string
	err := c.Query(ctx, readers, []any{read}, func(scan func(dest ...any) error) error {
		var kind, name string
		if err := scan(&kind, &name); err != nil {
			return err
		}
		if kind == "table" {
			tables = append(tables, name)
		} else {
			holders = append(holders, name)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("postgres: list the tables the roles read: %w", err)
	}
	if len(tables) == 0 {
		return nil
	}
	on := strings.Join(tables, ", ")
	for _, role := range holders {
		r := pgx.Identifier{role}.Sanitize()
		if err := c.Exec(ctx, fmt.Sprintf("REVOKE ALL ON TABLE %s FROM %s", on, r)); err != nil {
			return fmt.Errorf("postgres: revoke the reads of %s: %w", role, err)
		}
		if !slices.Contains(roles, role) && !slices.Contains(out.Revoked, role) {
			out.Revoked = append(out.Revoked, role)
		}
	}
	for _, role := range roles {
		r := pgx.Identifier{role}.Sanitize()
		if err := c.Exec(ctx, fmt.Sprintf("GRANT SELECT ON TABLE %s TO %s", on, r)); err != nil {
			return fmt.Errorf("postgres: grant %s reads: %w", role, err)
		}
	}
	out.Objects += len(tables)
	return nil
}

// exceptArray is except as a Postgres text array argument.
func exceptArray(except []string) []string {
	if except == nil {
		return []string{}
	}
	return except
}
