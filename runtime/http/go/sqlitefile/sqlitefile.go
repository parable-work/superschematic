// Package sqlitefile opens a database's SQLite file for a generated Go
// server or job (D116): the file a stack's database field names as
// sqlite:<path>, which the local target derives for a database whose DB
// service lists sqlite first. The generated ORM's OpenSQLite opens its
// repositories over what Open answers, and the identity store and the
// idempotency keys run on it in their SQLite dialects.
//
// The driver is modernc.org/sqlite, which needs no C toolchain. Each
// connection of the pool runs in write-ahead logging, so readers read
// beside the one writer; waits up to BusyTimeout for another connection's
// write lock; enforces foreign keys; and begins its transactions
// IMMEDIATE, so a transaction that reads before it writes takes the write
// lock as it begins, rather than failing on a stale snapshot.
package sqlitefile

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	sqlite "modernc.org/sqlite"

	"github.com/parable-work/superschematic/runtime/http/go/search"
	"github.com/parable-work/superschematic/runtime/http/go/stackconfig"
)

var registerLikeOnce sync.Once

func init() {
	RegisterUnicodeLike()
}

// RegisterUnicodeLike overrides SQLite's built-in ASCII-only LIKE(pattern, text)
// and LIKE(pattern, text, escape) scalar functions on modernc.org/sqlite with
// Unicode case-folding via search.Fold (D79). Safe to call multiple times.
func RegisterUnicodeLike() {
	registerLikeOnce.Do(func() {
		_ = sqlite.RegisterDeterministicScalarFunction("like", 2, sqliteUnicodeLike)
		_ = sqlite.RegisterDeterministicScalarFunction("like", 3, sqliteUnicodeLike)
	})
}

func sqliteUnicodeLike(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
	if len(args) < 2 || len(args) > 3 {
		return nil, fmt.Errorf("like expects 2 or 3 arguments, got %d", len(args))
	}
	pattern, ok := likeArgString(args[0])
	if !ok {
		return nil, nil
	}
	text, ok := likeArgString(args[1])
	if !ok {
		return nil, nil
	}
	var escape rune
	if len(args) == 3 {
		escStr, ok := likeArgString(args[2])
		if !ok {
			return nil, nil
		}
		if utf8.RuneCountInString(escStr) != 1 {
			return nil, errors.New("ESCAPE expression must be a single character")
		}
		escape, _ = utf8.DecodeRuneInString(escStr)
	}
	if LikeMatch(pattern, text, escape) {
		return int64(1), nil
	}
	return int64(0), nil
}

func likeArgString(v driver.Value) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "", false
	case string:
		return x, true
	case []byte:
		return string(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64), true
	case bool:
		if x {
			return "1", true
		}
		return "0", true
	default:
		return fmt.Sprint(x), true
	}
}

// LikeMatch reports whether text matches the SQL LIKE pattern using Unicode
// case folding (search.Fold). When escape is non-zero, escape quotes the
// following rune literally. Runs in linear/polynomial time without exponential
// backtracking on repeated '%' wildcards.
func LikeMatch(pattern, text string, escape rune) bool {
	type token struct {
		kind byte // 0=literal, '%'=any-seq, '_'=any-one
		r    rune
	}
	patRunes := []rune(pattern)
	tokens := make([]token, 0, len(patRunes))
	for i := 0; i < len(patRunes); i++ {
		r := patRunes[i]
		if escape != 0 && r == escape {
			if i+1 < len(patRunes) {
				i++
				for _, fr := range search.Fold(string(patRunes[i])) {
					tokens = append(tokens, token{kind: 0, r: fr})
				}
			} else {
				for _, fr := range search.Fold(string(r)) {
					tokens = append(tokens, token{kind: 0, r: fr})
				}
			}
			continue
		}
		switch r {
		case '%':
			if len(tokens) == 0 || tokens[len(tokens)-1].kind != '%' {
				tokens = append(tokens, token{kind: '%'})
			}
		case '_':
			tokens = append(tokens, token{kind: '_'})
		default:
			for _, fr := range search.Fold(string(r)) {
				tokens = append(tokens, token{kind: 0, r: fr})
			}
		}
	}
	textRunes := []rune(search.Fold(text))
	ti, pi := 0, 0
	starIdx, matchIdx := -1, 0
	for ti < len(textRunes) {
		if pi < len(tokens) && (tokens[pi].kind == '_' || (tokens[pi].kind == 0 && tokens[pi].r == textRunes[ti])) {
			ti++
			pi++
		} else if pi < len(tokens) && tokens[pi].kind == '%' {
			starIdx = pi
			matchIdx = ti
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			ti = matchIdx
		} else {
			return false
		}
	}
	for pi < len(tokens) && tokens[pi].kind == '%' {
		pi++
	}
	return pi == len(tokens)
}

// BusyTimeout is how long a statement waits for another connection's
// write lock before it fails as busy.
const BusyTimeout = 5 * time.Second

// Driver is the database/sql driver Open opens the file with.
const Driver = "sqlite"

// DSN is the data source name of the file at path: the pragmas of every
// connection, as modernc.org/sqlite reads them, and IMMEDIATE transactions.
// It is the generated ORM's SQLiteDSN.
func DSN(path string) string {
	return fmt.Sprintf("file:%s?_pragma=busy_timeout(%d)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_txlock=immediate", path, BusyTimeout.Milliseconds())
}

// Path is the file a database's URL names: sqlite:<path>, or
// sqlite://<path>.
func Path(url string) (string, error) {
	path, ok := strings.CutPrefix(url, "sqlite://")
	if !ok {
		path, ok = strings.CutPrefix(url, "sqlite:")
	}
	if !ok || path == "" {
		return "", fmt.Errorf("the database's URL is no sqlite:<path>, and its DB service lists sqlite first, so the API's database is a SQLite file")
	}
	return path, nil
}

// Open opens the file the database field names, which exists: a migration
// creates it before a server opens it, so a missing file is an error rather
// than an empty database. It pings the file once.
func Open(db stackconfig.Database) (*sql.DB, error) {
	if db.CloudSQL != nil {
		return nil, errors.New("the database is a Cloud SQL instance, and its DB service lists sqlite first, so the API's database is a SQLite file")
	}
	path, err := Path(db.URL)
	if err != nil {
		return nil, err
	}
	return OpenFile(path)
}

// OpenFile opens the SQLite file at path, which exists.
func OpenFile(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("the SQLite file: %w", err)
	}
	out, err := sql.Open(Driver, DSN(path))
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if err := out.Ping(); err != nil {
		_ = out.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return out, nil
}
