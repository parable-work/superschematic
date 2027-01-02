package fieldcrypt

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// update rewrites the parity vectors from this package's sealing.
var update = flag.Bool("update", false, "rewrite runtime/schema/testdata/fieldcrypt_parity.json")

// vectorsPath holds the envelopes all runtimes read (D85, #661): this
// package, the TypeScript HTTP runtime's fieldcrypt.test.ts and
// fieldcrypt-web.test.ts, and the Rust HTTP runtime's orm::fieldcrypt.
var vectorsPath = filepath.Join("..", "..", "testdata", "fieldcrypt_parity.json")

type sealVector struct {
	Name      string `json:"name"`
	Keyring   string `json:"keyring"`
	Table     string `json:"table"`
	Field     string `json:"field"`
	Row       string `json:"row"`
	Plaintext string `json:"plaintext"`
	Nonce     string `json:"nonce"`
	Envelope  string `json:"envelope"`
}

type openVector struct {
	Name      string  `json:"name"`
	Keyring   *string `json:"keyring"`
	Table     string  `json:"table"`
	Field     string  `json:"field"`
	Row       string  `json:"row"`
	Envelope  string  `json:"envelope"`
	Plaintext string  `json:"plaintext,omitempty"`
	Error     string  `json:"error,omitempty"`
}

type typedSealVector struct {
	Name     string `json:"name"`
	Keyring  string `json:"keyring"`
	Table    string `json:"table"`
	Field    string `json:"field"`
	Row      string `json:"row"`
	TypeTag  string `json:"typeTag"`
	Payload  string `json:"payload"`
	Nonce    string `json:"nonce"`
	Envelope string `json:"envelope"`
}

type typedOpenVector struct {
	Name            string  `json:"name"`
	Keyring         *string `json:"keyring"`
	Table           string  `json:"table"`
	Field           string  `json:"field"`
	Row             string  `json:"row"`
	ExpectedTypeTag string  `json:"expectedTypeTag"`
	Envelope        string  `json:"envelope"`
	Payload         string  `json:"payload,omitempty"`
	Error           string  `json:"error,omitempty"`
}

type blindIndexVector struct {
	Name    string   `json:"name"`
	Keyring string   `json:"keyring"`
	Table   string   `json:"table"`
	Field   string   `json:"field"`
	TypeTag string   `json:"typeTag,omitempty"`
	Input   string   `json:"input,omitempty"`
	Value   string   `json:"value"`
	Current string   `json:"current"`
	All     []string `json:"all"`
}

type keyringVector struct {
	Keyring string   `json:"keyring"`
	IDs     []string `json:"ids,omitempty"`
	Error   string   `json:"error,omitempty"`
}

type vectors struct {
	Comment      string             `json:"comment"`
	Keyrings     []keyringVector    `json:"keyrings"`
	Seals        []sealVector       `json:"seals"`
	Opens        []openVector       `json:"opens"`
	TypedSeals   []typedSealVector  `json:"typedSeals"`
	TypedOpens   []typedOpenVector  `json:"typedOpens"`
	BlindIndexes []blindIndexVector `json:"blindIndexes"`
}

func fixedKey(start byte) string {
	raw := make([]byte, KeySize)
	for i := range raw {
		raw[i] = start + byte(i)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

func fixedNonce(start byte) []byte {
	nonce := make([]byte, NonceSize)
	for i := range nonce {
		nonce[i] = start + byte(i)
	}
	return nonce
}

// errorKind names err as the vectors do.
func errorKind(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrNoKeys):
		return "no-keys"
	case errors.Is(err, ErrBadKeys):
		return "bad-keys"
	case errors.Is(err, ErrUnknownKey):
		return "unknown-key"
	case errors.Is(err, ErrDecrypt):
		return "decrypt"
	case errors.Is(err, ErrMalformed):
		return "malformed"
	case errors.Is(err, ErrTypeMismatch):
		return "type-mismatch"
	}
	return "other: " + err.Error()
}

// buildVectors seals the vectors' envelopes with this package.
func buildVectors(t *testing.T) vectors {
	current, previous := fixedKey(1), fixedKey(101)
	both := current + ", " + previous
	ring := func(secret string) *Keyring {
		k, err := ParseKeys(secret)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	row := "0b9c4d8e-5f1a-4c2b-9d3e-7a6b5c4d3e2f"
	seal := func(name, secret, table, field, row, plaintext string, nonce []byte) sealVector {
		envelope, err := ring(secret).seal(Cell{table, field, row}, plaintext, nonce)
		if err != nil {
			t.Fatal(err)
		}
		return sealVector{name, secret, table, field, row, plaintext, base64.RawURLEncoding.EncodeToString(nonce), envelope}
	}
	sealTyped := func(name, secret, table, field, row, typeTag, payload string, nonce []byte) typedSealVector {
		envelope, err := ring(secret).sealValue(Cell{table, field, row}, typeTag, payload, nonce)
		if err != nil {
			t.Fatal(err)
		}
		return typedSealVector{name, secret, table, field, row, typeTag, payload, base64.RawURLEncoding.EncodeToString(nonce), envelope}
	}
	bidx := func(name, secret, table, field, typeTag, value string) blindIndexVector {
		r := ring(secret)
		var cur string
		var all []string
		var err error
		if typeTag == "" {
			cur, err = r.BlindIndex(table, field, value)
			if err != nil {
				t.Fatal(err)
			}
			all, err = r.BlindIndexAll(table, field, value)
		} else {
			cur, err = r.BlindIndexValue(table, field, typeTag, value)
			if err != nil {
				t.Fatal(err)
			}
			all, err = r.BlindIndexValueAll(table, field, typeTag, value)
		}
		if err != nil {
			t.Fatal(err)
		}
		return blindIndexVector{name, secret, table, field, typeTag, "", value, cur, all}
	}
	// Keep the source JSON as text. Each reader must serialize the typed
	// value itself, including the spelling of numbers and the order of keys.
	typedBidx := func(name, input, canonical string) blindIndexVector {
		v := bidx(name, both, "Account", "profile", "Profile", canonical)
		v.Input = input
		return v
	}
	token := seal("a Plaid access token", both, "PlaidItem", "accessToken", row, "access-sandbox-8ab976e3-8c64-4ff1-9f71-a3e5f9d1b2c0", fixedNonce(7))
	empty := seal("the empty text", current, "PlaidItem", "accessToken", row, "", fixedNonce(30))
	unicode := seal("text past ASCII", current, "Note", "body", "42", "caf\u00e9 \u2603 \U0001f511", fixedNonce(60))
	old := seal("under the previous key", previous, "PlaidItem", "accessToken", row, "access-sandbox-old", fixedNonce(90))
	tampered := []byte(token.Envelope)
	last := len(tampered) - 1
	if tampered[last] == 'A' {
		tampered[last] = 'B'
	} else {
		tampered[last] = 'A'
	}

	numEnv := sealTyped("a number", both, "Account", "balance", row, "number", "42.5", fixedNonce(110))
	boolEnv := sealTyped("a boolean", current, "Account", "active", row, "boolean", "true", fixedNonce(120))
	listEnv := sealTyped("a string list", current, "Account", "tags", row, "list.string", `["alpha","beta"]`, fixedNonce(130))
	objEnv := sealTyped("an object", both, "Account", "address", row, "Address", `{"city":"NYC","zip":"10001"}`, fixedNonce(140))
	oldNumEnv := sealTyped("a typed value under the previous key", previous, "Account", "balance", row, "number", "99", fixedNonce(150))
	// Rewrite the type tag in the envelope header from "number" to "boolean" to verify AAD binding.
	forgedTag := strings.Replace(numEnv.Envelope, ":number:", ":boolean:", 1)

	none := (*string)(nil)
	str := func(s string) *string { return &s }
	return vectors{
		Comment: "Encrypted<T> envelopes and blind indexes (D85, #661): runtime/schema/go/fieldcrypt writes them (go test -run TestParityVectors -update) and Go, TypeScript (node and web) and Rust read them.",
		Keyrings: []keyringVector{
			{Keyring: current, IDs: []string{ring(current).CurrentID()}},
			{Keyring: both, IDs: []string{ring(current).CurrentID(), ring(previous).CurrentID()}},
			{Keyring: strings.TrimRight(current, "="), IDs: []string{ring(current).CurrentID()}},
			{Keyring: "", Error: "bad-keys"},
			{Keyring: current + ",", Error: "bad-keys"},
			{Keyring: "not base64!", Error: "bad-keys"},
			{Keyring: base64.StdEncoding.EncodeToString(make([]byte, 16)), Error: "bad-keys"},
			{Keyring: current + "," + current, Error: "bad-keys"},
		},
		Seals: []sealVector{token, empty, unicode, old},
		Opens: []openVector{
			{Name: "the current key", Keyring: str(both), Table: "PlaidItem", Field: "accessToken", Row: row, Envelope: token.Envelope, Plaintext: token.Plaintext},
			{Name: "a previous key, listed after the current one", Keyring: str(both), Table: "PlaidItem", Field: "accessToken", Row: row, Envelope: old.Envelope, Plaintext: old.Plaintext},
			{Name: "a key the keyring does not hold", Keyring: str(current), Table: "PlaidItem", Field: "accessToken", Row: row, Envelope: old.Envelope, Error: "unknown-key"},
			{Name: "another row", Keyring: str(both), Table: "PlaidItem", Field: "accessToken", Row: "1b9c4d8e-5f1a-4c2b-9d3e-7a6b5c4d3e2f", Envelope: token.Envelope, Error: "decrypt"},
			{Name: "another field", Keyring: str(both), Table: "PlaidItem", Field: "itemId", Row: row, Envelope: token.Envelope, Error: "decrypt"},
			{Name: "another table", Keyring: str(both), Table: "Account", Field: "accessToken", Row: row, Envelope: token.Envelope, Error: "decrypt"},
			{Name: "a changed ciphertext", Keyring: str(both), Table: "PlaidItem", Field: "accessToken", Row: row, Envelope: string(tampered), Error: "decrypt"},
			{Name: "plaintext", Keyring: str(both), Table: "PlaidItem", Field: "accessToken", Row: row, Envelope: "access-sandbox-plain", Error: "malformed"},
			{Name: "another version", Keyring: str(both), Table: "PlaidItem", Field: "accessToken", Row: row, Envelope: "v2" + strings.TrimPrefix(token.Envelope, "v1"), Error: "malformed"},
			{Name: "a short nonce", Keyring: str(both), Table: "PlaidItem", Field: "accessToken", Row: row, Envelope: "v1:" + ring(current).CurrentID() + ":AAAA:" + strings.Split(token.Envelope, ":")[3], Error: "malformed"},
			{Name: "no keyring", Keyring: none, Table: "PlaidItem", Field: "accessToken", Row: row, Envelope: token.Envelope, Error: "no-keys"},
		},
		TypedSeals: []typedSealVector{numEnv, boolEnv, listEnv, objEnv, oldNumEnv},
		TypedOpens: []typedOpenVector{
			{Name: "typed current key", Keyring: str(both), Table: "Account", Field: "balance", Row: row, ExpectedTypeTag: "number", Envelope: numEnv.Envelope, Payload: numEnv.Payload},
			{Name: "typed previous key", Keyring: str(both), Table: "Account", Field: "balance", Row: row, ExpectedTypeTag: "number", Envelope: oldNumEnv.Envelope, Payload: oldNumEnv.Payload},
			{Name: "typed unknown key", Keyring: str(current), Table: "Account", Field: "balance", Row: row, ExpectedTypeTag: "number", Envelope: oldNumEnv.Envelope, Error: "unknown-key"},
			{Name: "typed mismatched tag", Keyring: str(both), Table: "Account", Field: "balance", Row: row, ExpectedTypeTag: "boolean", Envelope: numEnv.Envelope, Error: "type-mismatch"},
			{Name: "typed forged header tag", Keyring: str(both), Table: "Account", Field: "balance", Row: row, ExpectedTypeTag: "boolean", Envelope: forgedTag, Error: "decrypt"},
			{Name: "typed v1 envelope refused", Keyring: str(both), Table: "PlaidItem", Field: "accessToken", Row: row, ExpectedTypeTag: "string", Envelope: token.Envelope, Error: "malformed"},
			{Name: "typed another row", Keyring: str(both), Table: "Account", Field: "balance", Row: "1b9c4d8e-5f1a-4c2b-9d3e-7a6b5c4d3e2f", ExpectedTypeTag: "number", Envelope: numEnv.Envelope, Error: "decrypt"},
			{Name: "typed no keyring", Keyring: none, Table: "Account", Field: "balance", Row: row, ExpectedTypeTag: "number", Envelope: numEnv.Envelope, Error: "no-keys"},
		},
		BlindIndexes: []blindIndexVector{
			bidx("string single key", current, "Customer", "ssn", "", "123-45-6789"),
			bidx("string rotated keyring", both, "Customer", "ssn", "", "123-45-6789"),
			bidx("string domain separation other field", current, "Customer", "taxId", "", "123-45-6789"),
			bidx("string unicode", both, "Note", "code", "", "caf\u00e9 \u2603"),
			bidx("typed number", both, "Account", "accountNumber", "number", "42"),
			bidx("typed object", both, "Account", "address", "Address", `{"city":"NYC","zip":"10001"}`),
			typedBidx("typed raw separators", `{"\u2029":"a\u2028b\u2029c\\u2028"}`, "{\"\u2029\":\"a\u2028b\u2029c\\\\u2028\"}"),
			typedBidx("typed UTF-8 key order", `[{"\ud83d\udd11":1,"\ue000":2,"a":3}]`, "[{\"a\":3,\"\ue000\":2,\"\U0001f511\":1}]"),
			typedBidx("typed double formatting", `[1e21,1.5e17,1e-6,1e-7,-0.0,1.2500,1000000000000000.2]`, `[1e+21,150000000000000000,0.000001,1e-7,0,1.25,1000000000000000.2]`),
		},
	}
}

// TestParityVectors holds this package to the vectors all runtimes read,
// and rewrites them with -update.
func TestParityVectors(t *testing.T) {
	built := buildVectors(t)
	if *update {
		var buf strings.Builder
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(built); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vectorsPath, asciiJSON([]byte(buf.String())), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("%v; run go test -run TestParityVectors -update", err)
	}
	var v vectors
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	for _, k := range v.Keyrings {
		ring, err := ParseKeys(k.Keyring)
		if kind := errorKind(err); kind != k.Error {
			t.Errorf("keyring %q: error %q, want %q", k.Keyring, kind, k.Error)
			continue
		}
		if err != nil {
			continue
		}
		var ids []string
		for _, part := range strings.Split(k.Keyring, ",") {
			raw, _ := decodeKey(strings.TrimSpace(part))
			ids = append(ids, KeyID(raw))
		}
		if strings.Join(ids, ",") != strings.Join(k.IDs, ",") || ring.CurrentID() != k.IDs[0] {
			t.Errorf("keyring %q: ids %v, current %s, want %v", k.Keyring, ids, ring.CurrentID(), k.IDs)
		}
	}
	for _, s := range v.Seals {
		ring, err := ParseKeys(s.Keyring)
		if err != nil {
			t.Fatal(err)
		}
		nonce, err := base64.RawURLEncoding.DecodeString(s.Nonce)
		if err != nil {
			t.Fatal(err)
		}
		cell := Cell{s.Table, s.Field, s.Row}
		envelope, err := ring.seal(cell, s.Plaintext, nonce)
		if err != nil || envelope != s.Envelope {
			t.Errorf("%s: sealed %q (%v), want %q", s.Name, envelope, err, s.Envelope)
		}
		if plain, err := ring.Open(cell, s.Envelope); err != nil || plain != s.Plaintext {
			t.Errorf("%s: opened %q (%v), want %q", s.Name, plain, err, s.Plaintext)
		}
	}
	for _, o := range v.Opens {
		var ring *Keyring
		if o.Keyring != nil {
			if ring, err = ParseKeys(*o.Keyring); err != nil {
				t.Fatal(err)
			}
		}
		plain, err := ring.Open(Cell{o.Table, o.Field, o.Row}, o.Envelope)
		if kind := errorKind(err); kind != o.Error || plain != o.Plaintext {
			t.Errorf("%s: opened %q, error %q; want %q, error %q", o.Name, plain, kind, o.Plaintext, o.Error)
		}
	}
	for _, s := range v.TypedSeals {
		ring, err := ParseKeys(s.Keyring)
		if err != nil {
			t.Fatal(err)
		}
		nonce, err := base64.RawURLEncoding.DecodeString(s.Nonce)
		if err != nil {
			t.Fatal(err)
		}
		cell := Cell{s.Table, s.Field, s.Row}
		envelope, err := ring.sealValue(cell, s.TypeTag, s.Payload, nonce)
		if err != nil || envelope != s.Envelope {
			t.Errorf("%s: sealed %q (%v), want %q", s.Name, envelope, err, s.Envelope)
		}
		if payload, err := ring.OpenValue(cell, s.TypeTag, s.Envelope); err != nil || payload != s.Payload {
			t.Errorf("%s: opened %q (%v), want %q", s.Name, payload, err, s.Payload)
		}
	}
	for _, o := range v.TypedOpens {
		var ring *Keyring
		if o.Keyring != nil {
			if ring, err = ParseKeys(*o.Keyring); err != nil {
				t.Fatal(err)
			}
		}
		payload, err := ring.OpenValue(Cell{o.Table, o.Field, o.Row}, o.ExpectedTypeTag, o.Envelope)
		if kind := errorKind(err); kind != o.Error || payload != o.Payload {
			t.Errorf("%s: opened %q, error %q; want %q, error %q", o.Name, payload, kind, o.Payload, o.Error)
		}
	}
	for _, b := range v.BlindIndexes {
		if b.Input != "" {
			var value any
			if err := json.Unmarshal([]byte(b.Input), &value); err != nil {
				t.Fatal(err)
			}
			if got, err := CanonicalJSON(value); err != nil || got != b.Value {
				t.Fatalf("%s: canonical JSON %q, error %v; want %q", b.Name, got, err, b.Value)
			}
		}
		ring, err := ParseKeys(b.Keyring)
		if err != nil {
			t.Fatal(err)
		}
		var cur string
		var all []string
		if b.TypeTag == "" {
			cur, err = ring.BlindIndex(b.Table, b.Field, b.Value)
			if err != nil {
				t.Fatal(err)
			}
			all, err = ring.BlindIndexAll(b.Table, b.Field, b.Value)
		} else {
			cur, err = ring.BlindIndexValue(b.Table, b.Field, b.TypeTag, b.Value)
			if err != nil {
				t.Fatal(err)
			}
			all, err = ring.BlindIndexValueAll(b.Table, b.Field, b.TypeTag, b.Value)
		}
		if err != nil {
			t.Fatal(err)
		}
		if cur != b.Current {
			t.Errorf("%s: current blind index %q, want %q", b.Name, cur, b.Current)
		}
		if !slices.Equal(all, b.All) {
			t.Errorf("%s: all blind indexes %v, want %v", b.Name, all, b.All)
		}
		if !ring.IsCurrentBlindIndex(cur) {
			t.Errorf("%s: %q not recognized as current blind index", b.Name, cur)
		}
	}
	if len(v.Seals) != len(built.Seals) || len(v.Opens) != len(built.Opens) || len(v.Keyrings) != len(built.Keyrings) ||
		len(v.TypedSeals) != len(built.TypedSeals) || len(v.TypedOpens) != len(built.TypedOpens) || len(v.BlindIndexes) != len(built.BlindIndexes) {
		t.Errorf("the vectors are not this package's; run go test -run TestParityVectors -update")
	}
}

// asciiJSON escapes every rune of JSON text past ASCII, as \uXXXX.
func asciiJSON(data []byte) []byte {
	var b strings.Builder
	for _, r := range string(data) {
		switch {
		case r < 0x80:
			b.WriteRune(r)
		case r > 0xffff:
			r -= 0x10000
			fmt.Fprintf(&b, "\\u%04x\\u%04x", 0xd800+(r>>10), 0xdc00+(r&0x3ff))
		default:
			fmt.Fprintf(&b, "\\u%04x", r)
		}
	}
	return []byte(b.String())
}

// TestSealIsRandom: two seals of one value differ, and each opens.
func TestSealIsRandom(t *testing.T) {
	ring, err := ParseKeys(fixedKey(1))
	if err != nil {
		t.Fatal(err)
	}
	cell := Cell{"PlaidItem", "accessToken", "row"}
	a, err := ring.Seal(cell, "secret")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ring.Seal(cell, "secret")
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatalf("two seals are the same envelope %q", a)
	}
	if !ring.Current(a) || !strings.HasPrefix(a, strings.TrimSuffix(ring.CurrentPrefix(), "%")) {
		t.Errorf("%q is not current under %s", a, ring.CurrentPrefix())
	}
	for _, e := range []string{a, b} {
		if plain, err := ring.Open(cell, e); err != nil || plain != "secret" {
			t.Errorf("open %q: %q, %v", e, plain, err)
		}
	}
}

// TestTypedResealAndCanonicalJSON checks v2 resealing across key rotation and
// canonical JSON formatting (sorted keys, no HTML escaping).
func TestTypedResealAndCanonicalJSON(t *testing.T) {
	oldKey, newKey := fixedKey(1), fixedKey(101)
	oldRing, err := ParseKeys(oldKey)
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := ParseKeys(newKey + "," + oldKey)
	if err != nil {
		t.Fatal(err)
	}
	cell := Cell{"Account", "address", "row-1"}
	canon, err := CanonicalJSON(map[string]any{"z": "a&b", "a": 42.0, "nested": map[string]any{"b": true, "a": []any{1, 2}}})
	if err != nil {
		t.Fatal(err)
	}
	wantCanon := `{"a":42,"nested":{"a":[1,2],"b":true},"z":"a&b"}`
	if canon != wantCanon {
		t.Fatalf("CanonicalJSON = %q, want %q", canon, wantCanon)
	}
	env, err := oldRing.SealValue(cell, "Address", canon)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.Current(env) {
		t.Fatalf("old v2 envelope %q reported as current", env)
	}
	next, payload, tag, err := rotated.Reseal(cell, env)
	if err != nil {
		t.Fatal(err)
	}
	if !rotated.Current(next) || tag != "Address" || payload != canon {
		t.Fatalf("Reseal = (%q, %q, %q)", next, payload, tag)
	}
	opened, err := rotated.OpenValue(cell, "Address", next)
	if err != nil || opened != canon {
		t.Fatalf("OpenValue = %q, %v", opened, err)
	}
}

// TestErrorNamesTheCellAlone: an error names the table and the field, and
// never the value or the key.
func TestErrorNamesTheCellAlone(t *testing.T) {
	ring, err := ParseKeys(fixedKey(1))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ring.Open(Cell{"PlaidItem", "accessToken", "row"}, "access-sandbox-plain")
	var fe *Error
	if !errors.As(err, &fe) || fe.Table != "PlaidItem" || fe.Field != "accessToken" || !errors.Is(err, ErrMalformed) {
		t.Fatalf("error %#v", err)
	}
	if msg := err.Error(); strings.Contains(msg, "access-sandbox-plain") || !strings.Contains(msg, "PlaidItem.accessToken") {
		t.Errorf("message %q", msg)
	}
	_, err = ParseKeys("not base64!")
	if msg := err.Error(); strings.Contains(msg, "not base64!") {
		t.Errorf("the keys' message holds the key: %q", msg)
	}
}

func TestNewRowKeyV7BeginsWithTheTime(t *testing.T) {
	before := time.Now().UnixMilli()
	a, b := NewRowKeyV7(), NewRowKeyV7()
	after := time.Now().UnixMilli()
	for _, u := range [][16]byte{a, b} {
		var ms int64
		for _, digit := range u[:6] {
			ms = ms<<8 | int64(digit)
		}
		if ms < before || ms > after {
			t.Errorf("%x begins with %d, want a time from %d to %d", u, ms, before, after)
		}
		if u[6]>>4 != 7 || u[8]>>6 != 2 {
			t.Errorf("%x is no version 7 UUID", u)
		}
	}
	if a == b {
		t.Errorf("two keys are both %x", a)
	}
}

func TestNewRowKeyIsAVersion4UUID(t *testing.T) {
	a, b := NewRowKey(), NewRowKey()
	if a == b || a[6]>>4 != 4 || a[8]>>6 != 2 {
		t.Fatalf("row keys %x and %x", a, b)
	}
}
