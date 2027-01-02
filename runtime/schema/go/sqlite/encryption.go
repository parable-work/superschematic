package sqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/fieldcrypt"
)

// TextMember is text as a record's member.
func TextMember(text string) json.RawMessage {
	raw, _ := json.Marshal(text)
	return raw
}

// TakeText takes member, a typed Encrypted<T> field's envelope, out
// of record before the row is read from it: the envelope is text, no value
// of T, and open<Type> decodes the value it seals (#661). It answers nil
// when the record holds none.
func TakeText(row *Row, member string) (*string, error) {
	record := row.Members
	raw, ok := record[member]
	delete(record, member)
	if !ok || IsNull(raw) {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, fmt.Errorf("%s holds no envelope: %w", member, err)
	}
	return &text, nil
}

// BlindIndexMember is the member of a record a create writes beside
// an encrypted member, its @blindIndex token, which cellsOf writes to the
// member's companion column (#661): no field of a type is named so.
func BlindIndexMember(member string) string {
	return "#bidx:" + member
}

// BlindIndexIn is the condition that a @blindIndex companion column,
// qualified, holds the token of one of values under a key of keys, so a
// lookup finds a row a rotation has not resealed yet, each token appended
// to args (#661). It is FALSE, with the failure in *keyErr, when it cannot
// compute one: no keys, or a value with no canonical JSON.
func BlindIndexIn(keys *fieldcrypt.Keyring, keyErr *error, table, field, typeTag, qualified string, values []any, args *[]any) string {
	fail := func(err error) string {
		if keyErr != nil && *keyErr == nil {
			*keyErr = err
		}
		return "FALSE"
	}
	if keys == nil {
		return fail(&fieldcrypt.Error{Table: table, Field: field, Err: fieldcrypt.ErrNoKeys})
	}
	var placeholders []string
	for _, value := range values {
		var tokens []string
		var err error
		if typeTag == "" {
			text, _ := value.(string)
			tokens, err = keys.BlindIndexAll(table, field, text)
		} else {
			canon, canonErr := fieldcrypt.CanonicalJSON(value)
			if canonErr != nil {
				return fail(canonErr)
			}
			tokens, err = keys.BlindIndexValueAll(table, field, typeTag, canon)
		}
		if err != nil {
			return fail(err)
		}
		for _, token := range tokens {
			*args = append(*args, token)
			placeholders = append(placeholders, "?"+strconv.Itoa(len(*args)))
		}
	}
	return qualified + " IN (" + strings.Join(placeholders, ", ") + ")"
}

// staleRow is a row Reencrypt reads: its key as its column holds it,
// each encrypted column's envelope, and each @blindIndex companion's token,
// nil for NULL.
type staleRow struct {
	key    any
	held   []*string
	tokens []*string
}

// textOf is a cell that holds text, or nil for NULL.
func textOf(cell any) *string {
	switch v := cell.(type) {
	case nil:
		return nil
	case []byte:
		text := string(v)
		return &text
	case string:
		return &v
	}
	text := fmt.Sprint(cell)
	return &text
}

// textArg is text as a statement binds it, NULL for nil.
func textArg(text *string) any {
	if text == nil {
		return nil
	}
	return *text
}

// Reencrypt is Reencrypt on q (D85, #661): it reads the rows stale finds,
// batch at a time, whose envelope or @blindIndex token another key of keys
// made, with staleArgs after the current key's prefix and the batch, and
// reseals each under the current key by t.Statements.Reseal, which sets each
// encrypted column and companion when each column still holds what it
// read, so a row a write changed in between keeps the write's envelope. It
// answers how many rows it resealed.
func (t *Table) Reencrypt(ctx context.Context, q Querier, keys *fieldcrypt.Keyring, stale string, batch int, staleArgs ...any) (int, error) {
	var encrypted []*Column
	companions := 0
	for i := range t.Columns {
		if c := &t.Columns[i]; c.Encrypted {
			encrypted = append(encrypted, c)
			if c.BlindIndex != "" {
				companions++
			}
		}
	}
	if len(encrypted) == 0 {
		return 0, nil
	}
	if keys == nil {
		return 0, &fieldcrypt.Error{Table: t.TypeName, Field: encrypted[0].Member, Err: fieldcrypt.ErrNoKeys}
	}
	resealed := 0
	for {
		found, err := t.stale(ctx, q, stale, len(encrypted), companions, append([]any{keys.CurrentPrefix(), batch}, staleArgs...))
		if err != nil {
			return resealed, err
		}
		if len(found) == 0 {
			return resealed, nil
		}
		for _, s := range found {
			row := fmt.Sprint(s.key)
			args := make([]any, 0, 2*len(encrypted)+companions+1)
			var tokens []any
			at := 0
			for i, c := range encrypted {
				held := s.held[i]
				var heldToken *string
				if c.BlindIndex != "" {
					heldToken = s.tokens[at]
					at++
				}
				if held == nil {
					args = append(args, nil)
					if c.BlindIndex != "" {
						tokens = append(tokens, nil)
					}
					continue
				}
				sealAgain := !keys.Current(*held)
				indexAgain := c.BlindIndex != "" && (heldToken == nil || !keys.IsCurrentBlindIndex(*heldToken))
				if !sealAgain && !indexAgain {
					args = append(args, *held)
					if c.BlindIndex != "" {
						tokens = append(tokens, textArg(heldToken))
					}
					continue
				}
				cell := fieldcrypt.Cell{Table: t.TypeName, Field: c.Member, Row: row}
				payload, typeTag, err := keys.OpenAny(cell, *held)
				if err != nil {
					return resealed, err
				}
				envelope := *held
				if sealAgain {
					if typeTag != "" {
						envelope, err = keys.SealValue(cell, typeTag, payload)
					} else {
						envelope, err = keys.Seal(cell, payload)
					}
					if err != nil {
						return resealed, err
					}
				}
				args = append(args, envelope)
				if c.BlindIndex != "" {
					var token string
					if typeTag != "" {
						token, err = keys.BlindIndexValue(t.TypeName, c.Member, typeTag, payload)
					} else {
						token, err = keys.BlindIndex(t.TypeName, c.Member, payload)
					}
					if err != nil {
						return resealed, err
					}
					tokens = append(tokens, token)
				}
			}
			args = append(append(args, tokens...), s.key)
			for _, held := range s.held {
				args = append(args, textArg(held))
			}
			n, err := t.Exec(ctx, q, t.Statements.Reseal, args...)
			if err != nil {
				return resealed, fmt.Errorf("failed to reseal a row: %w", err)
			}
			resealed += n
		}
	}
}

// Stale reads the rows query finds with args, each its key, its
// encrypted columns' envelopes, then its companions' tokens.
func (t *Table) stale(ctx context.Context, q Querier, query string, encrypted, companions int, args []any) ([]staleRow, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to read the stale rows: %w", Failure(err))
	}
	defer func() { _ = rows.Close() }()
	var found []staleRow
	for rows.Next() {
		cells := make([]any, 1+encrypted+companions)
		targets := make([]any, len(cells))
		for i := range cells {
			targets[i] = &cells[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, fmt.Errorf("failed to scan a stale row: %w", Failure(err))
		}
		s := staleRow{key: cells[0]}
		if raw, ok := s.key.([]byte); ok {
			s.key = string(raw)
		}
		for _, cell := range cells[1 : 1+encrypted] {
			s.held = append(s.held, textOf(cell))
		}
		for _, cell := range cells[1+encrypted:] {
			s.tokens = append(s.tokens, textOf(cell))
		}
		found = append(found, s)
	}
	if err := rows.Err(); err != nil {
		return nil, Failure(err)
	}
	return found, nil
}
