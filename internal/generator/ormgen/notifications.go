package ormgen

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The notifier in the Go ORM (D153, D190): notifications.go holds the
// definitions the HTTP runtime's notify package runs on, the notifier's
// tables by part with their columns and every table's key, events and
// to-one relations, and Notifications, the notifications.Host over the
// database: its pool or a transaction, its dispatch queue, its access
// predicate (D180) and each table's repository, which a recipient reads a
// record through. It is written for a database that uses the notifier
// (ir.Schema.UsesNotifications) and declares its dispatch queue.

// NotificationsModel is what notifications.go is generated from.
type NotificationsModel struct {
	// Definitions are the definitions as the JSON notifications.MustParse
	// reads.
	Definitions string

	// Dispatch is the @notifier("dispatch") queue's class, the message's
	// type in the types package. DispatchTenantScoped is true when
	// tenancy scopes the queue, whose claims carry the tenant a message
	// was raised in, which the notifier routes it in (#1166).
	Dispatch             string
	DispatchTenantScoped bool

	// Tables are the repositories a record is read, found and updated
	// through, by type, sorted.
	Tables []NotificationsTable

	// Roles is the UserRole table's type and Grants the UserRoleGrant
	// table's, whose rows a user's permissions and a role's holders are
	// read from; each empty without one.
	Roles, Grants      string
	GrantsTenantScoped bool

	// Seats is a database one of whose Tables implements Seats, whose
	// seated subjects a route's { seat } recipient reaches (#825).
	Seats bool
}

// NotificationsTable is a repository as the notifier reads it: its type,
// its key's Go type, whether its rows are released (D139), which have no
// update, and its Seats, nil for a table that implements none.
type NotificationsTable struct {
	Type     string
	KeyType  string
	Released bool
	Seats    *NotificationsSeats
}

// NotificationsSeats is a table's Seats as the notifier reads who sits in
// a seat (#825): the repository's method its operations hang under
// (Seats), the struct of listSeats' parameters, and the seats' names,
// sorted.
type NotificationsSeats struct {
	GoName string
	Params string
	Seats  []string
}

// notifierPartDef is a notifier part's JSON (notifications.Part).
type notifierPartDef struct {
	Type    string                       `json:"type"`
	Table   string                       `json:"table"`
	Tenant  string                       `json:"tenant,omitempty"`
	Columns map[string]notifierColumnDef `json:"columns"`
}

type notifierColumnDef struct {
	Name   string `json:"name"`
	UUID   bool   `json:"uuid,omitempty"`
	SQLite string `json:"sqlite,omitempty"`
}

// notifierColumnOf is the column c of one of the notifier's or the
// orchestration's tables as the runtime reads it; for a database that
// lists sqlite, with how a SQLite column holds it (notifications.Column,
// #618): a list of UUIDs, a JSON value or another list, a date-time, a
// boolean, or a UUID the column's type does not name, each as the SQLite
// repositories' columns hold them (D182).
func notifierColumnOf(c sqlutil.ColumnModel, sqlite bool) notifierColumnDef {
	def := notifierColumnDef{Name: c.Quoted, UUID: strings.EqualFold(c.Type, "uuid")}
	if !sqlite {
		return def
	}
	switch {
	case c.Class.List && c.Class.UUIDLike:
		def.SQLite = "uuids"
	case c.Class.List || c.Class.JSON || c.Class.JSONLike || c.Class.AnyJSON:
		def.SQLite = "json"
	case c.Class.DateTimeLike:
		def.SQLite = "time"
	case c.Class.BoolLike:
		def.SQLite = "bool"
	case c.Class.UUIDLike && !def.UUID:
		// A to-one relation's column, which holds its target's UUID key.
		def.SQLite = "uuid"
	}
	return def
}

type notifierEventDef struct {
	Kind    string   `json:"kind"`
	Payload []string `json:"payload,omitempty"`
	Title   string   `json:"title,omitempty"`
	Urgency string   `json:"urgency,omitempty"`
}

type notifierRelationDef struct {
	Target string `json:"target"`
	Member string `json:"member"`
}

type notifierTableDef struct {
	Key       string                         `json:"key"`
	Events    []notifierEventDef             `json:"events,omitempty"`
	Relations map[string]notifierRelationDef `json:"relations,omitempty"`
	Part      string                         `json:"part,omitempty"`
}

type notifierDefinitions struct {
	Parts  map[string]notifierPartDef  `json:"parts"`
	Tables map[string]notifierTableDef `json:"tables"`
}

// notificationsOf is the notifier model of schema, nil for a database
// that does not use the notifier.
func notificationsOf(schema *ir.Schema, tables []sqlutil.TableModel, repositories []Repository, sqlite bool) (*NotificationsModel, error) {
	if !schema.UsesNotifications() {
		return nil, nil
	}
	dispatch := schema.NotifierTable(ir.NotifierDispatch)
	if dispatch == nil {
		// The loader refuses a notifier with no dispatch queue; a schema
		// with an @event alone has no notifier to host.
		return nil, nil
	}
	byType := make(map[string]*sqlutil.TableModel, len(tables))
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}
	defs := notifierDefinitions{Parts: map[string]notifierPartDef{}, Tables: map[string]notifierTableDef{}}
	model := &NotificationsModel{Dispatch: dispatch.Name, DispatchTenantScoped: dispatch.TenantScoped && schema.HasTenancy()}
	for _, repo := range repositories {
		td := schema.Types[repo.TypeName]
		t := byType[repo.TypeName]
		if td == nil || t == nil {
			continue
		}
		def := notifierTableDef{Key: repo.PrimaryKeyField}
		for _, event := range td.Events {
			if event != nil {
				def.Events = append(def.Events, notifierEventDef{Kind: event.Kind, Payload: event.Payload, Title: event.Title, Urgency: event.Urgency})
			}
		}
		for _, rel := range t.ToOne {
			if def.Relations == nil {
				def.Relations = map[string]notifierRelationDef{}
			}
			def.Relations[rel.Field] = notifierRelationDef{Target: rel.Target, Member: rel.Field}
		}
		part := ""
		switch {
		case td.ChannelIdentities != nil:
			part = "channelIdentities"
		case td.Notifier != nil:
			part = td.Notifier.Part
		}
		if part != "" {
			def.Part = part
			columns := map[string]notifierColumnDef{}
			for _, c := range t.Columns {
				if c.Field == "" {
					continue
				}
				columns[c.Field] = notifierColumnOf(c, sqlite)
			}
			if len(columns) == 0 {
				return nil, fmt.Errorf("ormgen: @notifier(%q) on %s: its table has no columns", part, td.Name)
			}
			tenant := ""
			if t.TenantScoped && schema.HasTenancy() {
				tenant = sqlutil.QuoteIdentifier(t.TenantColumn)
			}
			defs.Parts[part] = notifierPartDef{Type: td.Name, Table: t.Quoted, Tenant: tenant, Columns: columns}
		}
		defs.Tables[repo.TypeName] = def
		model.Tables = append(model.Tables, NotificationsTable{Type: repo.TypeName, KeyType: repo.PrimaryKeyType, Released: repo.Released, Seats: notifierSeatsOf(schema, td, repo)})
	}
	sort.Slice(model.Tables, func(i, j int) bool { return model.Tables[i].Type < model.Tables[j].Type })
	for _, table := range model.Tables {
		model.Seats = model.Seats || table.Seats != nil
	}
	if role := schema.UserRoleTable(); role != nil {
		if _, ok := defs.Tables[role.Name]; ok {
			model.Roles = role.Name
		}
	}
	if _, ok := defs.Tables[ir.IdentityRoleGrantTable]; ok && model.Roles != "" {
		model.Grants = ir.IdentityRoleGrantTable
		if g := schema.Types[ir.IdentityRoleGrantTable]; g != nil && g.TenantScoped && schema.HasTenancy() {
			model.GrantsTenantScoped = true
		}
	}
	data, err := json.Marshal(defs)
	if err != nil {
		return nil, err
	}
	model.Definitions = string(data)
	return model, nil
}

// notifierSeatsOf is td's Seats as the notifier reads it (#825): the use
// repo writes its operations under, with listSeats among them, and the
// seats its config names; nil for a table that implements no Seats.
func notifierSeatsOf(schema *ir.Schema, td *ir.TypeDef, repo Repository) *NotificationsSeats {
	seats := sqlutil.SeatsOf(schema, td)
	if seats == nil {
		return nil
	}
	for _, use := range repo.Uses {
		if use.Behavior != "Seats" {
			continue
		}
		for _, op := range use.Operations {
			if op.Name != "listSeats" || op.Table {
				continue
			}
			out := &NotificationsSeats{GoName: use.GoName, Params: op.Params}
			for _, seat := range seats.Seats {
				out.Seats = append(out.Seats, seat.Name)
			}
			return out
		}
	}
	return nil
}

// writeNotifications writes notifications.go for a database that uses the
// notifier; a database that does not has none, so a file an earlier build
// wrote goes.
func writeNotifications(generator *codegen.FileGenerator, outputDir string, output *ORMOutput) error {
	file := filepath.Join(outputDir, "notifications.go")
	if output.Notifications != nil {
		if err := generateFile(generator, "notifications.tmpl", file, output); err != nil {
			return fmt.Errorf("failed to write notifications.go: %w", err)
		}
		return nil
	}
	if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove notifications.go: %w", err)
	}
	return nil
}
