package ormaccess

import (
	"reflect"

	"github.com/google/uuid"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

// MembersNamedError is the error of a write that names the members' id
// (access.IsMembersID) as somebody a row is shared with or as its owner
// (#1360): a bad value of Member, a member of the table Type, which the
// database would refuse too. A row is everyone's by its audience, not by a
// list. A generated table operation answers it as the 400 of the member.
type MembersNamedError struct {
	Type, Member string
}

// Error names the member and says what to write in its place.
func (e *MembersNamedError) Error() string {
	return e.Type + " " + e.Member + ": the members' id names nobody; an audience of everyone is how a row says it"
}

// MembersField is a member of a table's writes that holds principals: its
// name, and the fields of a create and of an update that give it.
type MembersField struct {
	Member string
	Fields []string
}

// RefuseMembers is the *MembersNamedError of the first of writes, creates or
// updates of table, that names the members' id in one of fields.
func RefuseMembers[W any](table string, fields []MembersField, writes ...*W) error {
	for _, write := range writes {
		if write == nil {
			continue
		}
		row := reflect.ValueOf(write).Elem()
		for _, field := range fields {
			for _, name := range field.Fields {
				if value := row.FieldByName(name); value.IsValid() && holdsMembers(value) {
					return &MembersNamedError{Type: table, Member: field.Member}
				}
			}
		}
	}
	return nil
}

// holdsMembers reports whether value, a principal's id, a list of them, a
// row's reference to one, or a pointer to any, holds the members' id.
func holdsMembers(value reflect.Value) bool {
	switch value.Kind() {
	case reflect.Pointer, reflect.Interface:
		return !value.IsNil() && holdsMembers(value.Elem())
	case reflect.Slice:
		for i := range value.Len() {
			if holdsMembers(value.Index(i)) {
				return true
			}
		}
		return false
	}
	if id, ok := value.Interface().(interface{ ToUUID() uuid.UUID }); ok {
		return access.IsMembersID(id.ToUUID().String())
	}
	if value.Kind() == reflect.Struct {
		if id := value.FieldByName("Id"); id.IsValid() {
			return holdsMembers(id)
		}
	}
	return false
}
