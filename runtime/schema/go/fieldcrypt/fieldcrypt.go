// Package fieldcrypt seals and opens the values of a DB table's
// Encrypted<T> fields (D85, #661), which the generated Go ORM stores and
// reads through it, as the TypeScript repositories do through the HTTP
// runtime's fieldcrypt.ts and the Rust repositories through
// orm::fieldcrypt, byte for byte.
//
// A string value is sealed with AES-256-GCM under the keyring's current
// key, with a random 12-byte nonce, and stored as its v1 envelope:
//
//	v1:<key id>:<nonce>:<ciphertext and tag>
//
// A typed (non-string) value is serialized as canonical JSON and sealed
// under a v2 envelope carrying its schema type tag:
//
//	v2:<key id>:<type tag>:<nonce>:<ciphertext and tag>
//
// with the nonce and ciphertext in unpadded base64url. The additional data
// binds the envelope to its cell (the table type, the field, and the row's
// key, plus the type tag for v2), so a ciphertext copied to another row,
// column, or field type does not open.
//
// A @blindIndex field keeps a deterministic keyed digest for equality
// lookups (eq, in) in a companion `<column>_bidx` column:
//
//	b1:<key id>:<hmac-sha256 in unpadded base64url>
//
// derived with HKDF-SHA256 from each key in the keyring, scoped to the
// table type and field name. Writes store the current key's token; equality
// reads match across every key in the keyring so lookups survive rotation.
//
// A keyring is the text of the DB service's key secret: one or more keys,
// each 32 bytes in base64, separated by commas. The first seals; every one
// opens the envelopes that name its id, the first 8 hex digits of a
// SHA-256 over the key, so a rotation puts the new key first and keeps the
// old ones until the ORM's Reencrypt has resealed every row.
package fieldcrypt

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Version is the string envelope's version, its first part.
const Version = "v1"

// VersionTyped is the typed value envelope's version, its first part (#661).
const VersionTyped = "v2"

// BlindIndexVersion is the blind index token's version, its first part (#661).
const BlindIndexVersion = "b1"

// KeySize is the length of a key in bytes, AES-256's.
const KeySize = 32

// NonceSize is the length of a nonce in bytes, GCM's standard one.
const NonceSize = 12

var (
	blindIndexSalt = []byte("superschematic field blind-index v1")
	blindIndexInfo = []byte("superschematic blind-index key\x00")
)

// The errors an operation fails with, which Error wraps: errors.Is tells
// them apart. None carries a value or a key.
var (
	// ErrNoKeys is a seal or an open without a keyring: the ORM was opened
	// without the DB service's field keys.
	ErrNoKeys = errors.New("no field keys: open the ORM with the DB service's key secret")
	// ErrBadKeys is a key secret that is not one or more 32-byte keys in
	// base64, separated by commas.
	ErrBadKeys = errors.New("the field keys are not one or more 32-byte keys in base64, separated by commas")
	// ErrUnknownKey is an envelope sealed under a key the keyring does not
	// hold: a wrong key secret, or an old key rotated out too soon.
	ErrUnknownKey = errors.New("no field key has the envelope's key id")
	// ErrDecrypt is an envelope that does not open under its key for its
	// cell: changed, or copied from another row or column.
	ErrDecrypt = errors.New("the envelope does not open for its row and column")
	// ErrMalformed is a value that is no envelope.
	ErrMalformed = errors.New("the value is no field envelope")
	// ErrTypeMismatch is a typed envelope whose type tag does not match
	// the field's declared type (#661).
	ErrTypeMismatch = errors.New("the envelope's type tag does not match the field's type")
)

// Error is an operation's failure on one cell: the table type and field,
// and one of the errors above.
type Error struct {
	Table string
	Field string
	Err   error
}

func (e *Error) Error() string {
	if e.Table == "" {
		return "fieldcrypt: " + e.Err.Error()
	}
	return fmt.Sprintf("fieldcrypt: %s.%s: %s", e.Table, e.Field, e.Err.Error())
}

func (e *Error) Unwrap() error { return e.Err }

// Cell is what an envelope is bound to: the table type and the field, as
// the schema names them, and the row's key as text (a UUID hyphenated, in
// lower case). A @table or @column override, which renames them in SQL
// alone, leaves every envelope readable.
type Cell struct {
	Table string
	Field string
	Row   string
}

func (c Cell) additionalData() []byte {
	return []byte("superschematic field " + Version + "\x00" + c.Table + "\x00" + c.Field + "\x00" + c.Row)
}

func (c Cell) additionalDataTyped(typeTag string) []byte {
	return []byte("superschematic field " + VersionTyped + "\x00" + c.Table + "\x00" + c.Field + "\x00" + c.Row + "\x00" + typeTag)
}

// validTypeTag reports whether tag is a valid v2 envelope type tag:
// non-empty ASCII characters from [A-Za-z0-9._-].
func validTypeTag(tag string) bool {
	if tag == "" {
		return false
	}
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

type key struct {
	id      string
	aead    cipher.AEAD
	bidxPRK []byte
}

func hmacSHA256(k, data []byte) []byte {
	mac := hmac.New(sha256.New, k)
	mac.Write(data)
	return mac.Sum(nil)
}

func deriveBlindIndexPRK(raw []byte) []byte {
	return hmacSHA256(blindIndexSalt, raw)
}

func (k *key) blindIndexSubkey(table, field string) []byte {
	info := make([]byte, 0, len(blindIndexInfo)+len(table)+1+len(field)+1)
	info = append(info, blindIndexInfo...)
	info = append(info, table...)
	info = append(info, 0)
	info = append(info, field...)
	info = append(info, 0x01)
	return hmacSHA256(k.bidxPRK, info)
}

func (k *key) blindIndex(table, field string, payload []byte) string {
	subkey := k.blindIndexSubkey(table, field)
	digest := hmacSHA256(subkey, payload)
	return BlindIndexVersion + ":" + k.id + ":" + base64.RawURLEncoding.EncodeToString(digest)
}

// Keyring holds the keys a DB service's key secret names: the first
// seals, and each opens the envelopes sealed under it. A nil Keyring
// fails every operation with ErrNoKeys.
type Keyring struct {
	current *key
	keys    map[string]*key
	order   []*key
}

// KeyID is the id of a 32-byte key: the first 8 hex digits of a SHA-256
// over it.
func KeyID(raw []byte) string {
	sum := sha256.Sum256(append([]byte("superschematic field key\x00"), raw...))
	return hex.EncodeToString(sum[:4])
}

// ParseKeys reads a key secret: one or more 32-byte keys in base64, with or
// without padding, separated by commas, the first the current one.
func ParseKeys(secret string) (*Keyring, error) {
	ring := &Keyring{keys: map[string]*key{}}
	for i, part := range strings.Split(secret, ",") {
		text := strings.TrimSpace(part)
		raw, err := decodeKey(text)
		if err != nil {
			return nil, &Error{Err: fmt.Errorf("%w: key %d %s", ErrBadKeys, i+1, err.Error())}
		}
		block, err := aes.NewCipher(raw)
		if err != nil {
			return nil, &Error{Err: fmt.Errorf("%w: key %d: %s", ErrBadKeys, i+1, err.Error())}
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, &Error{Err: fmt.Errorf("%w: key %d: %s", ErrBadKeys, i+1, err.Error())}
		}
		k := &key{id: KeyID(raw), aead: aead, bidxPRK: deriveBlindIndexPRK(raw)}
		if ring.keys[k.id] != nil {
			return nil, &Error{Err: fmt.Errorf("%w: key %d repeats the key id %s", ErrBadKeys, i+1, k.id)}
		}
		ring.keys[k.id] = k
		ring.order = append(ring.order, k)
		if ring.current == nil {
			ring.current = k
		}
	}
	return ring, nil
}

func decodeKey(text string) ([]byte, error) {
	if text == "" {
		return nil, errors.New("is empty")
	}
	encoding := base64.StdEncoding
	if !strings.HasSuffix(text, "=") {
		encoding = base64.RawStdEncoding
	}
	raw, err := encoding.Strict().DecodeString(text)
	if err != nil {
		return nil, errors.New("is not base64")
	}
	if len(raw) != KeySize {
		return nil, fmt.Errorf("is %d bytes, not %d", len(raw), KeySize)
	}
	return raw, nil
}

// CurrentID is the id of the key that seals.
func (k *Keyring) CurrentID() string {
	if k == nil {
		return ""
	}
	return k.current.id
}

// CurrentPrefix is the start of every v1 envelope the current key seals, as a
// LIKE pattern: the rows whose column does not match it hold an envelope
// of another key, which Reencrypt reseals.
func (k *Keyring) CurrentPrefix() string {
	return Version + ":" + k.CurrentID() + ":%"
}

// CurrentValuePrefix is the start of every v2 typed envelope the current key
// seals, as a LIKE pattern (#661).
func (k *Keyring) CurrentValuePrefix() string {
	return VersionTyped + ":" + k.CurrentID() + ":%"
}

// Seal encrypts plaintext for cell under the current key (v1 string envelope).
func (k *Keyring) Seal(cell Cell, plaintext string) (string, error) {
	nonce := make([]byte, NonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return "", &Error{Table: cell.Table, Field: cell.Field, Err: err}
	}
	return k.seal(cell, plaintext, nonce)
}

func (k *Keyring) seal(cell Cell, plaintext string, nonce []byte) (string, error) {
	if k == nil {
		return "", &Error{Table: cell.Table, Field: cell.Field, Err: ErrNoKeys}
	}
	sealed := k.current.aead.Seal(nil, nonce, []byte(plaintext), cell.additionalData())
	return Version + ":" + k.current.id + ":" + base64.RawURLEncoding.EncodeToString(nonce) + ":" + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Open decrypts the v1 string envelope of cell, under the key its id names.
func (k *Keyring) Open(cell Cell, envelope string) (string, error) {
	fail := func(err error) (string, error) {
		return "", &Error{Table: cell.Table, Field: cell.Field, Err: err}
	}
	if k == nil {
		return fail(ErrNoKeys)
	}
	parts := strings.Split(envelope, ":")
	if len(parts) != 4 || parts[0] != Version {
		return fail(ErrMalformed)
	}
	nonce, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if err != nil || len(nonce) != NonceSize {
		return fail(ErrMalformed)
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(parts[3])
	if err != nil {
		return fail(ErrMalformed)
	}
	used := k.keys[parts[1]]
	if used == nil {
		return fail(ErrUnknownKey)
	}
	plain, err := used.aead.Open(nil, nonce, sealed, cell.additionalData())
	if err != nil {
		return fail(ErrDecrypt)
	}
	return string(plain), nil
}

// SealValue encrypts a canonical JSON payload tagged with typeTag for cell
// under the current key as a v2 envelope (#661).
func (k *Keyring) SealValue(cell Cell, typeTag, payload string) (string, error) {
	nonce := make([]byte, NonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return "", &Error{Table: cell.Table, Field: cell.Field, Err: err}
	}
	return k.sealValue(cell, typeTag, payload, nonce)
}

func (k *Keyring) sealValue(cell Cell, typeTag, payload string, nonce []byte) (string, error) {
	if k == nil {
		return "", &Error{Table: cell.Table, Field: cell.Field, Err: ErrNoKeys}
	}
	if !validTypeTag(typeTag) {
		return "", &Error{Table: cell.Table, Field: cell.Field, Err: ErrMalformed}
	}
	sealed := k.current.aead.Seal(nil, nonce, []byte(payload), cell.additionalDataTyped(typeTag))
	return VersionTyped + ":" + k.current.id + ":" + typeTag + ":" + base64.RawURLEncoding.EncodeToString(nonce) + ":" + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// OpenValue decrypts a v2 typed envelope of cell, verifying that its type tag
// matches expectedTypeTag (#661).
func (k *Keyring) OpenValue(cell Cell, expectedTypeTag, envelope string) (string, error) {
	fail := func(err error) (string, error) {
		return "", &Error{Table: cell.Table, Field: cell.Field, Err: err}
	}
	if k == nil {
		return fail(ErrNoKeys)
	}
	if !validTypeTag(expectedTypeTag) {
		return fail(ErrMalformed)
	}
	parts := strings.Split(envelope, ":")
	if len(parts) != 5 || parts[0] != VersionTyped || !validTypeTag(parts[2]) {
		return fail(ErrMalformed)
	}
	nonce, err := base64.RawURLEncoding.Strict().DecodeString(parts[3])
	if err != nil || len(nonce) != NonceSize {
		return fail(ErrMalformed)
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(parts[4])
	if err != nil {
		return fail(ErrMalformed)
	}
	if parts[2] != expectedTypeTag {
		return fail(ErrTypeMismatch)
	}
	used := k.keys[parts[1]]
	if used == nil {
		return fail(ErrUnknownKey)
	}
	plain, err := used.aead.Open(nil, nonce, sealed, cell.additionalDataTyped(expectedTypeTag))
	if err != nil {
		return fail(ErrDecrypt)
	}
	return string(plain), nil
}

// OpenAny decrypts either a v1 string envelope or a v2 typed envelope for
// cell, returning the plaintext/payload and the type tag (empty for v1).
func (k *Keyring) OpenAny(cell Cell, envelope string) (payload, typeTag string, err error) {
	if k == nil {
		return "", "", &Error{Table: cell.Table, Field: cell.Field, Err: ErrNoKeys}
	}
	switch {
	case strings.HasPrefix(envelope, Version+":"):
		plain, err := k.Open(cell, envelope)
		return plain, "", err
	case strings.HasPrefix(envelope, VersionTyped+":"):
		parts := strings.Split(envelope, ":")
		if len(parts) != 5 || !validTypeTag(parts[2]) {
			return "", "", &Error{Table: cell.Table, Field: cell.Field, Err: ErrMalformed}
		}
		plain, err := k.OpenValue(cell, parts[2], envelope)
		return plain, parts[2], err
	default:
		return "", "", &Error{Table: cell.Table, Field: cell.Field, Err: ErrMalformed}
	}
}

// Reseal opens a v1 or v2 envelope and seals it again under the current key,
// returning the new envelope, its plaintext/payload, and its type tag ("" for v1).
func (k *Keyring) Reseal(cell Cell, envelope string) (next, payload, typeTag string, err error) {
	payload, typeTag, err = k.OpenAny(cell, envelope)
	if err != nil {
		return "", "", "", err
	}
	if typeTag == "" {
		next, err = k.Seal(cell, payload)
	} else {
		next, err = k.SealValue(cell, typeTag, payload)
	}
	if err != nil {
		return "", "", "", err
	}
	return next, payload, typeTag, nil
}

// Current reports whether envelope (v1 or v2) was sealed under the current
// key, so a Reencrypt leaves it as it is.
func (k *Keyring) Current(envelope string) bool {
	if k == nil {
		return false
	}
	return strings.HasPrefix(envelope, Version+":"+k.current.id+":") ||
		strings.HasPrefix(envelope, VersionTyped+":"+k.current.id+":")
}

// IsCurrentBlindIndex reports whether token was derived under the current key.
func (k *Keyring) IsCurrentBlindIndex(token string) bool {
	return k != nil && strings.HasPrefix(token, BlindIndexVersion+":"+k.current.id+":")
}

// BlindIndex computes the deterministic blind index token for a string field
// under the current key (#661).
func (k *Keyring) BlindIndex(table, field, value string) (string, error) {
	if k == nil {
		return "", &Error{Table: table, Field: field, Err: ErrNoKeys}
	}
	return k.current.blindIndex(table, field, []byte(value)), nil
}

// BlindIndexAll computes the blind index tokens for a string field across
// every key in the keyring, in keyring order (#661).
func (k *Keyring) BlindIndexAll(table, field, value string) ([]string, error) {
	if k == nil {
		return nil, &Error{Table: table, Field: field, Err: ErrNoKeys}
	}
	payload := []byte(value)
	out := make([]string, len(k.order))
	for i, key := range k.order {
		out[i] = key.blindIndex(table, field, payload)
	}
	return out, nil
}

// BlindIndexValue computes the deterministic blind index token for a typed
// field (typeTag + canonical JSON payload) under the current key (#661).
func (k *Keyring) BlindIndexValue(table, field, typeTag, canonicalJSON string) (string, error) {
	if k == nil {
		return "", &Error{Table: table, Field: field, Err: ErrNoKeys}
	}
	if !validTypeTag(typeTag) {
		return "", &Error{Table: table, Field: field, Err: ErrMalformed}
	}
	payload := []byte(typeTag + "\x00" + canonicalJSON)
	return k.current.blindIndex(table, field, payload), nil
}

// BlindIndexValueAll computes the blind index tokens for a typed field across
// every key in the keyring, in keyring order (#661).
func (k *Keyring) BlindIndexValueAll(table, field, typeTag, canonicalJSON string) ([]string, error) {
	if k == nil {
		return nil, &Error{Table: table, Field: field, Err: ErrNoKeys}
	}
	if !validTypeTag(typeTag) {
		return nil, &Error{Table: table, Field: field, Err: ErrMalformed}
	}
	payload := []byte(typeTag + "\x00" + canonicalJSON)
	out := make([]string, len(k.order))
	for i, key := range k.order {
		out[i] = key.blindIndex(table, field, payload)
	}
	return out, nil
}

// CanonicalJSON marshals value into compact canonical JSON with sorted object
// keys and no HTML escaping, producing identical bytes across Go, TypeScript,
// and Rust (#661).
func CanonicalJSON(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := writeCanonicalJSON(&buf, parsed); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func writeCanonicalJSON(buf *bytes.Buffer, v any) error {
	switch x := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if x {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		s := x.String()
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return fmt.Errorf("non-finite JSON number %q", s)
			}
			if f == 0 {
				buf.WriteByte('0')
				return nil
			}
			if math.Trunc(f) == f && math.Abs(f) < 1e21 && !strings.ContainsAny(s, "eE") {
				if iv, ierr := strconv.ParseInt(s, 10, 64); ierr == nil {
					buf.WriteString(strconv.FormatInt(iv, 10))
					return nil
				}
			}
		}
		buf.WriteString(s)
	case string:
		var tmp bytes.Buffer
		enc := json.NewEncoder(&tmp)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(x); err != nil {
			return err
		}
		b := tmp.Bytes()
		if len(b) > 0 && b[len(b)-1] == '\n' {
			b = b[:len(b)-1]
		}
		buf.Write(b)
	case []any:
		buf.WriteByte('[')
		for i, item := range x {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalJSON(buf, item); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := slices.Sorted(maps.Keys(x))
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalJSON(buf, k); err != nil {
				return err
			}
			buf.WriteByte(':')
			if err := writeCanonicalJSON(buf, x[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("unsupported JSON value type %T", v)
	}
	return nil
}

// NewRowKey is a random version 4 UUID, which the ORM gives a row of a
// table with an encrypted field when its create leaves the key unset: the
// envelope is bound to the key, so the ORM knows it before the insert.
func NewRowKey() [16]byte {
	var u [16]byte
	if _, err := rand.Read(u[:]); err != nil {
		panic("fieldcrypt: no randomness: " + err.Error())
	}
	u[6] = (u[6] & 0x0f) | 0x40
	u[8] = (u[8] & 0x3f) | 0x80
	return u
}

// NewRowKeyV7 is NewRowKey as a version 7 UUID (RFC 9562), which begins with
// the time in milliseconds: the key of a table whose key is
// AutoGenerate<T, { version: 7 }>.
func NewRowKeyV7() [16]byte {
	u := NewRowKey()
	ms := time.Now().UnixMilli()
	for i := range 6 {
		u[i] = byte(ms >> (40 - 8*i))
	}
	u[6] = (u[6] & 0x0f) | 0x70
	return u
}
