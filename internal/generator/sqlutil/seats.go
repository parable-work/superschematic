package sqlutil

import (
	"encoding/json"
	"maps"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

const (
	seatsBehaviorName  = "Seats"
	seatsOccupantsName = "occupants"
)

// SeatsModel describes a table's Seats behavior for row-rule filtering (D104,
// D108): the occupants sub-table, its foreign key column pointing at the parent
// row's key, its seat and subject columns, and each declared seat's optional
// fromField.
type SeatsModel struct {
	// Table is the occupants sub-table, quoted for SQL where it must be.
	Table string
	// RowColumn is the sub-table's FK column pointing at the parent row's key,
	// qualified by the sub-table.
	RowColumn string
	// SeatColumn is the sub-table's seat column, qualified by the sub-table.
	SeatColumn string
	// SubjectColumn is the sub-table's subject column, qualified by the sub-table.
	SubjectColumn string
	// Seats are the declared seats of the table's Seats config, sorted by name.
	Seats []SeatModel
}

// SeatModel is one declared seat of a table's Seats config.
type SeatModel struct {
	Name      string
	FromField string
}

// HasSeat reports whether name is one of the model's declared seats.
func (m *SeatsModel) HasSeat(name string) bool {
	if m == nil {
		return false
	}
	for _, s := range m.Seats {
		if s.Name == name {
			return true
		}
	}
	return false
}

// SeatsOf returns the SeatsModel for td in schema, or nil when td does not
// implement Seats or its occupants sub-table is not present in schema.
func SeatsOf(schema *ir.Schema, td *ir.TypeDef) *SeatsModel {
	if schema == nil || td == nil {
		return nil
	}
	var raw json.RawMessage
	implemented := false
	for _, ref := range td.Behaviors {
		if ref.Implements && ref.Name == seatsBehaviorName {
			raw = ref.Config
			implemented = true
			break
		}
	}
	if !implemented {
		return nil
	}
	var cfg struct {
		Seats map[string]struct {
			FromField string `json:"fromField"`
		} `json:"seats"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &cfg) != nil {
		return nil
	}
	var sub *ir.TypeDef
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		candidate := schema.Types[name]
		if candidate != nil && candidate.BehaviorTable != nil &&
			candidate.BehaviorTable.Row == td.Name &&
			candidate.BehaviorTable.Behavior == seatsBehaviorName &&
			candidate.BehaviorTable.Table == seatsOccupantsName {
			sub = candidate
			break
		}
	}
	if sub == nil {
		return nil
	}
	rowField := FieldNamed(sub, sub.BehaviorTable.RowField)
	seatField := FieldNamed(sub, "seat")
	subjectField := FieldNamed(sub, "subject")
	if rowField == nil || seatField == nil || subjectField == nil {
		return nil
	}
	subTable := TableName(sub)
	fkCol := ColumnNameIn(schema, rowField)
	seatCol := ColumnName(seatField)
	subjectCol := ColumnName(subjectField)

	seats := make([]SeatModel, 0, len(cfg.Seats))
	for _, name := range slices.Sorted(maps.Keys(cfg.Seats)) {
		fromField := cfg.Seats[name].FromField
		if fromField != "" && FieldNamed(td, fromField) == nil {
			fromField = ""
		}
		seats = append(seats, SeatModel{
			Name:      name,
			FromField: fromField,
		})
	}
	return &SeatsModel{
		Table:         QuoteIdentifier(subTable),
		RowColumn:     Qualify(subTable, fkCol),
		SeatColumn:    Qualify(subTable, seatCol),
		SubjectColumn: Qualify(subTable, subjectCol),
		Seats:         seats,
	}
}
