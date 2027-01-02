// Package ormaccess implements the per-record access checks shared by
// generated PostgreSQL and SQLite repositories (D156, D180).
package ormaccess

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

// Step is one relation of a grant path. Probe accepts the condition
// applied to the target, including its soft-delete predicate.
type Step struct{ Target, Probe, Live string }

// Table describes a table's audience, access levels, key and grants.
type Table struct {
	Effective, Agents, Probe string
	Key, KeyKind             string
	Steps                    map[string]Step
	Levels                   []Level
	Owner, SharePermission   string
	Members, Public, Links   bool
}

// Access levels in order of increasing privilege.
const (
	Read    = "read"
	Comment = "comment"
	Edit    = "edit"
)

// Level is a level of a table whose @audience lists some: its name,
// and the resolved column of the principals who hold it or a later one,
// null for everyone.
type Level struct {
	Name, Effective string
}

// Need is the level a read asks of a row, or with write a write,
// which needs the last a table lists.
func Need(write bool) string {
	if write {
		return Edit
	}
	return Read
}

// Needed is the level of the table need asks for: the first it lists at
// need or above, or its last when it lists none that high. false for a
// table with no levels, whose readers are its writers.
func (def Table) Needed(need string) (Level, bool) {
	if len(def.Levels) == 0 {
		return Level{}, false
	}
	order := []string{Read, Comment, Edit}
	for _, level := range def.Levels {
		if slices.Index(order, level.Name) >= slices.Index(order, need) {
			return level, true
		}
	}
	return def.Levels[len(def.Levels)-1], true
}

// audiences are the resolved columns a condition for need compares: the
// table's audience, and for a level after read that level's too. Whoever
// holds a later level holds read, and a row whose level a migration has
// yet to resolve holds a null there and so stays with those who see it.
func (def Table) audiences(need string) []string {
	if level, ok := def.Needed(need); ok && level.Effective != def.Effective {
		return []string{def.Effective, level.Effective}
	}
	return []string{def.Effective}
}

// RowAccess is what a caller may do with a row of a table whose @audience
// lists levels (#1400): Level, the last of the table's they hold on it, which
// includes those before it, and Shares, whether they may change whom the row
// is shared with.
type RowAccess struct {
	Level  string `json:"level"`
	Shares bool   `json:"shares"`
}

// RowAccess returns the highest level on a visible row. A link alone
// never allows edit or share. The error values belong to the calling ORM.
func (t Table) RowAccess(alone bool, reaches func(need string) (bool, error), share func() error, refused, notFound error) (RowAccess, error) {
	levels := t.Levels
	for i := len(levels) - 1; i >= 0; i-- {
		level := levels[i].Name
		if alone && level == Edit {
			continue
		}
		held, err := reaches(level)
		if err != nil {
			return RowAccess{}, err
		}
		if !held {
			continue
		}
		out := RowAccess{Level: level}
		if i == len(levels)-1 && !alone {
			err := share()
			if out.Shares = err == nil; err != nil && !errors.Is(err, refused) {
				return RowAccess{}, err
			}
		}
		return out, nil
	}
	return RowAccess{}, notFound
}

// Dialect supplies a backend's binding rules and generated schema
// descriptors. A nil parameter counter means number by position in args.
type Dialect struct {
	Tables    map[string]Table
	HasSeats  bool
	ParseUUID func(string) (any, bool)
	// SQLite uses text IDs and a JSON array for its audience. An empty
	// Contains selects Postgres and binds UUIDs as the scalar library does.
	Contains, Placeholder string
}

// Key binds a grant's target ID as the table's key type.
func (d Dialect) Key(def Table, text string) (any, bool) {
	switch def.KeyKind {
	case "uuid":
		return d.ParseUUID(text)
	case "int":
		n, err := strconv.ParseInt(text, 10, 64)
		return n, err == nil
	}
	return text, true
}

// Conditions binds the requested audience level, then adds the caller's
// grant predicates. A nil grant list is unrestricted, an empty one denies.
func (d Dialect) Conditions(table string, caller access.Principal, args *[]any, paramNum *int, need string) []string {
	def := d.Tables[table]
	if caller.Kind == access.KindLink && (def.Effective == "" || !def.Links) {
		return []string{"FALSE"}
	}
	if d.HasSeats && table == "seatOccupant" {
		return nil
	}
	if paramNum == nil {
		offset := len(*args)
		paramNum = &offset
	}
	var out []string
	if def.Effective != "" {
		out = append(out, d.AudienceCondition(def, caller, args, paramNum, need))
	}
	if caller.Grants == nil {
		return out
	}
	start, startNum := len(*args), *paramNum
	var branches []string
	for _, grant := range caller.Grants {
		if grant.TargetType == table {
			if value, ok := d.Key(def, grant.TargetID); ok {
				*paramNum++
				*args = append(*args, value)
				branches = append(branches, def.Key+" = "+fmt.Sprintf(d.Placeholder, *paramNum))
			}
		}
		for _, path := range grant.Reaches[table] {
			if path == "*" {
				// Every row of the table: the other branches go, and their
				// values with them.
				*args, *paramNum = (*args)[:start], startNum
				return out
			}
			if condition, ok := d.reachCondition(table, path, grant.TargetType, grant.TargetID, args, paramNum); ok {
				branches = append(branches, condition)
			}
		}
	}
	if len(branches) == 0 {
		// No grant reaches a row of the table: none is there.
		return append(out, "FALSE")
	}
	return append(out, "("+strings.Join(branches, " OR ")+")")
}

// AudienceCondition binds a table or query alias to whom its audience
// admits. The same placeholders apply to read and any higher level.
func (d Dialect) AudienceCondition(def Table, caller access.Principal, args *[]any, paramNum *int, need string) string {
	audience := access.Audience{Members: def.Members, Public: def.Public, Links: def.Links}
	whom := audience.For(caller)
	if paramNum == nil {
		offset := len(*args)
		paramNum = &offset
	}
	var placeholders []string
	for _, text := range whom.IDs {
		var id any = text
		if d.Contains == "" {
			var ok bool
			id, ok = d.ParseUUID(text)
			if !ok {
				continue
			}
		}
		*paramNum++
		*args = append(*args, id)
		placeholders = append(placeholders, fmt.Sprintf(d.Placeholder, *paramNum))
	}
	ids := strings.Join(placeholders, ", ")
	var parts []string
	for i, effective := range def.audiences(need) {
		holds := effective + " && ARRAY[" + ids + "]::uuid[]"
		if d.Contains != "" {
			holds = fmt.Sprintf(d.Contains, effective, ids)
		}
		parts = append(parts, audiencePart(effective, whom.Null(i > 0), len(placeholders) > 0, holds))
	}
	if caller.Kind == access.KindAgent {
		if need != Read {
			parts = append(parts, def.Agents+" = 'followRole'")
		} else {
			parts = append(parts, def.Agents+" <> 'none'")
		}
	}
	text := strings.Join(parts, " AND ")
	if def.Probe != "" {
		return fmt.Sprintf(def.Probe, " WHERE "+text)
	}
	return text
}

func audiencePart(effective string, null, ids bool, holds string) string {
	switch {
	case null && ids:
		return "(" + effective + " IS NULL OR " + holds + ")"
	case null:
		return effective + " IS NULL"
	case ids:
		return "(" + holds + ")"
	}
	return "FALSE"
}

func (d Dialect) reachCondition(table, path, targetType, targetID string, args *[]any, paramNum *int) (string, bool) {
	var chain []Step
	at := table
	for _, name := range strings.Split(path, ".") {
		step, ok := d.Tables[at].Steps[name]
		if !ok {
			return "", false
		}
		chain = append(chain, step)
		at = step.Target
	}
	if at != targetType {
		return "", false
	}
	target := d.Tables[at]
	value, ok := d.Key(target, targetID)
	if !ok {
		return "", false
	}
	*paramNum++
	*args = append(*args, value)
	condition := target.Key + " = " + fmt.Sprintf(d.Placeholder, *paramNum)
	for i := len(chain) - 1; i >= 0; i-- {
		where := " WHERE " + condition
		if chain[i].Live != "" {
			where += " AND " + chain[i].Live
		}
		condition = fmt.Sprintf(chain[i].Probe, where)
	}
	return condition, true
}
