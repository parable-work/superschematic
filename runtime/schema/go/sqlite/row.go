package sqlite

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	scalars "github.com/parable-work/superscalar/go"
)

type Record map[string]json.RawMessage

// Row carries either a generated scalar row or its JSON members.
// Behavior, merge and encrypted repositories always use the record form.
type Row struct {
	Members Record
	Value   any
}

type planField struct {
	index int
	omit  bool
}

type Plan struct {
	typ     reflect.Type
	fields  map[string]planField
	scalars bool
}

var rowPlans sync.Map // reflect.Type -> *Plan

// planFor resolves JSON tags once. The generated JSON methods
// still handle lists, nested values, normalization of custom scalars
// and tracking absent required fields.
func planFor(t reflect.Type) *Plan {
	if cached, ok := rowPlans.Load(t); ok {
		return cached.(*Plan)
	}
	plan := &Plan{typ: t, fields: make(map[string]planField), scalars: t.Kind() == reflect.Struct}
	if t.Kind() == reflect.Struct {
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			name, options, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "-" {
				continue
			}
			if name == "" || f.Anonymous {
				plan.scalars = false
				continue
			}
			if strings.Contains(options, "string") {
				plan.scalars = false
			}
			kind := f.Type.Kind()
			plan.fields[name] = planField{
				index: i,
				omit: strings.Contains(options, "omitzero") ||
					strings.Contains(options, "omitempty") && kind != reflect.Struct && kind != reflect.Array,
			}
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			switch reflect.Zero(ft).Interface().(type) {
			case string, bool, int, int64, float64, time.Time,
				scalars.GenericBoolean, scalars.GenericInt64, scalars.GenericFloat64,
				scalars.IdentityUUID, scalars.TemporalDateTime:
			default:
				plan.scalars = false
			}
		}
	}
	cached, _ := rowPlans.LoadOrStore(t, plan)
	return cached.(*Plan)
}

// ScalarPlan opts into native reads and writes only for a table
// whose columns all map directly to ordinary scalar fields.
func ScalarPlan[T any]() *Plan {
	plan := planFor(reflect.TypeFor[T]())
	if !plan.scalars {
		return nil
	}
	return plan
}

// assign sets a typed field from a native SQLite value. Other
// representations take the ordinary decoder, including its diagnostics.
func assign(f reflect.Value, cell any) bool {
	if f.Kind() == reflect.Pointer {
		f.Set(reflect.New(f.Type().Elem()))
		f = f.Elem()
	}
	switch f.Kind() {
	case reflect.String:
		if s, ok := cell.(string); ok && utf8.ValidString(s) {
			f.SetString(s)
			return true
		}
	case reflect.Bool:
		if b, ok := cell.(bool); ok {
			f.SetBool(b)
			return true
		}
	case reflect.Int, reflect.Int64:
		if n, ok := cell.(int64); ok && !f.OverflowInt(n) {
			f.SetInt(n)
			return true
		}
	case reflect.Float64:
		switch n := cell.(type) {
		case float64:
			f.SetFloat(n)
			return !math.IsNaN(n) && !math.IsInf(n, 0)
		case int64:
			f.SetFloat(float64(n))
			return true
		}
	}
	switch dst := f.Addr().Interface().(type) {
	case *scalars.IdentityUUID:
		if s, ok := cell.(string); ok {
			id, err := scalars.ParseUUID(s)
			*dst = id
			return err == nil
		}
	case *scalars.TemporalDateTime:
		if s, ok := cell.(string); ok {
			at, err := scalars.ParseDateTime(s)
			*dst = at
			return err == nil
		}
	case *time.Time:
		if s, ok := cell.(string); ok {
			at, err := time.Parse(time.RFC3339Nano, s)
			*dst = at
			return err == nil
		}
	}
	return false
}

// MembersOf is value's JSON form as its members.
func MembersOf(value any) (*Row, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var members Record
	if err := json.Unmarshal(data, &members); err != nil {
		return nil, err
	}
	return &Row{Members: members}, nil
}

// decode reads a row of type T from its members.
func decode[T any](record Record) (*T, error) {
	data, err := json.Marshal(record)
	if err != nil {
		return nil, err
	}
	out := new(T)
	if err := json.Unmarshal(data, out); err != nil {
		return nil, err
	}
	return out, nil
}

// DecodeAll reads the rows of type T from their members, each kept
// to the members keep names, when it is not nil.
func DecodeAll[T any](records []*Row, keep map[string]bool) ([]*T, error) {
	out := make([]*T, 0, len(records))
	for _, result := range records {
		record := result.Members
		if result.Value != nil {
			row := result.Value.(*T)
			if keep == nil {
				out = append(out, row)
				continue
			}
			// A projection must still let the generated decoder observe
			// missing required fields. Preserve even explicit zero values
			// that an omitempty tag on the whole row would drop.
			v := reflect.ValueOf(row).Elem()
			record = make(Record, len(keep))
			for name, field := range planFor(v.Type()).fields {
				if keep[name] {
					f := v.Field(field.index)
					if f.Kind() == reflect.Pointer && f.IsNil() {
						continue
					}
					raw, err := json.Marshal(f.Interface())
					if err != nil {
						return nil, err
					}
					record[name] = raw
				}
			}
		} else if keep != nil {
			for member := range record {
				if !keep[member] {
					delete(record, member)
				}
			}
		}
		row, err := decode[T](record)
		if err != nil {
			return nil, err
		}
		if keep != nil {
			keepOnly(row, keep)
		}
		out = append(out, row)
	}
	return out, nil
}

// keepOnly zeroes each field of row, a pointer to a struct, whose
// JSON member keep does not name: a field a selection leaves out reads as
// its zero value, as the Postgres repository leaves it, and not as the
// default the types' UnmarshalJSON gives a member it lacks.
func keepOnly(row any, keep map[string]bool) {
	v := reflect.ValueOf(row).Elem()
	if v.Kind() != reflect.Struct {
		return
	}
	for name, field := range planFor(v.Type()).fields {
		if !keep[name] {
			v.Field(field.index).SetZero()
		}
	}
}
