// Package importer is a declared importer (#820): the start and cancel
// routes of an @importer class, and the worker of its queue.
//
// A start reads its multipart body as it arrives. The file's records are
// kept in the bucket a part at a time (file.go), and once the file is whole
// one transaction marks the import queued and writes the first part's
// message. A file that is refused, for its form, its columns or its size,
// leaves nothing. A start under an Idempotency-Key keeps the key on the
// import: a repeat of it by the same person, with the same file and
// options, answers the import the first one started, and starts none.
//
// The worker settles a part's lines in order, each in a transaction of its
// own that also records the line's result and moves the import past it. So
// a line is settled once, however often its message is delivered, and two
// deliveries at once settle different lines. A line runs as the person who
// started the import, with what they may do when it runs, narrowed to what
// they held when they started it: PersonOf looks them up before each line,
// and an import of a person who is gone, disabled or no longer allowed
// fails, and says why.
//
// A line finds its row by the importer's key, read as the person. A row it
// finds is changed by the table's update, or left as it is; for a key it
// finds no row under it runs the table's create, whose own conflict is what
// a line gets that names a row the person may not read. Each is the
// function its route would run, so a line is held to all a request is held
// to and leaves the events a request leaves. A line that is refused is
// recorded with the status, the code and the field errors its request would
// have been answered, less any words that repeat the line's own values, and
// the lines after it go on. Any other failure is no line's: the message
// fails and is tried again, and an import whose message is out of tries
// fails.
//
// The TypeScript runtime's importer.ts and the Rust runtime's importer
// module do the same.
package importer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"mime/multipart"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/bodyargs"
	"github.com/parable-work/superschematic/runtime/http/go/bucket"
	"github.com/parable-work/superschematic/runtime/http/go/idempotency"
	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/moderation"
	"github.com/parable-work/superschematic/runtime/http/go/requestctx"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/validate"
)

// statements are the statements of one dialect (internal/generator/importplan,
// which says what each takes).
type statements struct {
	Begin, Repeat, Upload, Queue, Discard, Load, Lock, Run, Line, Settle, NextPart string
	Finish, Fail, Cancel, Kept, Stalled, Ended, Forget, Prune                      string
}

// field is a member a file may set.
type field struct {
	Name       string
	Kind       string
	Nullable   bool
	Default    bool
	CreateOnly bool
}

// importerPlan is what an importer takes (importplan.Importer).
type importerPlan struct {
	Name             string
	Type             string
	Bucket           string
	Permissions      []string
	ReadPermission   string
	Key              []string
	Fields           []field
	RetentionSeconds int64
	fileLimits
}

// plan is the plan of an API's importers, as importplan writes it.
type plan struct {
	Tenant    bool
	Postgres  *statements
	SQLite    *statements
	Importers []importerPlan
}

// Caller is who started an import, as its run records them.
type Caller struct {
	Subject     string   `json:"subject"`
	Permissions []string `json:"permissions"`
	// APIKeyID is the API key the import was started with.
	APIKeyID string `json:"apiKeyId,omitempty"`
}

// Person is the person an import acts as, as they are now.
type Person struct {
	// Permissions are what they hold now. The import runs with no more
	// than both these and its start allowed.
	Permissions []string
}

// PersonOf looks up the person an import acts as, as they are when a line
// runs: nil for one who cannot be looked up, whose start is refused; a *Stop
// for one who may no longer act.
type PersonOf func(ctx context.Context, caller Caller) (*Person, error)

// Stop is why an import stops: the person it acts as may not go on, or its
// worker cannot.
type Stop struct{ Code, Detail string }

func (s *Stop) Error() string { return s.Detail }

// Row is the row a line's key names.
type Row[T any] struct {
	// ID is its key, as a view holds it.
	ID string
	// Update runs the table's update on it with a body.
	Update func(ctx context.Context, tx T, body json.RawMessage) error
}

// Operations are an importer's: the read its routes answer with, and those
// its worker runs for a line, which no route serves. Each of these runs in a
// savepoint of the transaction it is handed, and refuses a body as its route
// would, with a *Refusal for one its types refuse.
type Operations[T any] struct {
	// Check reads a start's data part as the input's type.
	Check func(raw json.RawMessage) *bodyargs.InputRefusal
	// Get reads an import as its route answers it.
	Get func(ctx context.Context, id uuid.UUID) (any, error)
	// Find reads the row of a key.
	Find func(ctx context.Context, tx T, key json.RawMessage) (Row[T], error)
	// Create makes a row, and answers its key.
	Create func(ctx context.Context, tx T, body json.RawMessage) (string, error)
}

// Refusal is a body its types refuse, as an error.
type Refusal struct{ Input *bodyargs.InputRefusal }

func (r *Refusal) Error() string { return r.Input.Detail }

// Read reads raw as a body of T's type, whose members are fields, as a
// route reads its own, rawChecks first over the JSON as it is: the error is a
// *Refusal.
func Read[T any](raw json.RawMessage, fields []string, input *T, check func() validate.ValidationErrors, rawChecks ...func(raw []byte) validate.ValidationErrors) error {
	checked, refusal := bodyargs.ReadInput(bytes.NewReader(raw), fields)
	if refusal != nil {
		return &Refusal{refusal}
	}
	for _, rawCheck := range rawChecks {
		if errs := rawCheck(checked); errs.HasErrors() {
			return &Refusal{bodyargs.Mismatch("validation failed", errs)}
		}
	}
	if err := json.Unmarshal(checked, input); err != nil {
		return &Refusal{bodyargs.DecodeRefusal(checked, input, err)}
	}
	if errs := check(); errs.HasErrors() {
		return &Refusal{bodyargs.Mismatch("validation failed", errs)}
	}
	return nil
}

// KeyText is a row's key as an import's result holds it.
func KeyText(key any) string {
	raw, err := json.Marshal(key)
	if err != nil {
		return fmt.Sprint(key)
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return string(raw)
}

// Options build an API's importers over its generated ORM, whose
// transactions are Ts.
type Options[T any] struct {
	// Plan is the plan of the API's importers, a JSON document.
	Plan string
	// SQLite is true over a SQLite database.
	SQLite bool

	Transaction func(ctx context.Context, fn func(tx T) error) error
	// Savepoint is a transaction in tx.
	Savepoint func(ctx context.Context, tx T, fn func(tx T) error) error
	// Enqueue writes the message of a part of an import.
	Enqueue func(ctx context.Context, tx T, importID uuid.UUID, part int) error
	// Respond answers an operation's error, as its route does.
	Respond func(w http.ResponseWriter, r *http.Request, err error)
	// Principal is the caller of a request; nil is session.GetCaller.
	Principal  func(ctx context.Context) session.Caller
	Operations map[string]Operations[T]
	// Buckets are the buckets the importers name, by their service.
	Buckets map[string]bucket.Bucket

	// PersonOf looks the person up. Without it no import starts.
	PersonOf PersonOf
	// Matcher is the project's own permission matcher, when it has one.
	Matcher session.Matcher
	// Teams reads the teams a person is in, and Restrictions what holds
	// them back; nil for a database that keeps none.
	Teams access.TeamAuthority
	// People says whether the person is a guest (#1360), nil for a database
	// without guests.
	People       access.PersonAuthority
	Restrictions moderation.RestrictionReader
}

// Imports is what an API's routes and its worker run of its importers.
type Imports interface {
	// Start starts an import of the importer named: the route's whole
	// answer.
	Start(w http.ResponseWriter, r *http.Request, name string)
	// Cancel stops the import whose id the path names, and answers it.
	Cancel(w http.ResponseWriter, r *http.Request, name string, id uuid.UUID)
	// Handle settles the lines of a part. last says the queue tries the
	// message no more.
	Handle(ctx context.Context, importID uuid.UUID, part int, last bool) error
	// Prune ends imports that stand still, deletes the parts of the ones
	// that ended, and prunes those past their retention.
	Prune(ctx context.Context, limit int) (int, error)
}

type imports[T any] struct {
	Options[T]
	plan       plan
	statements *statements
}

// New builds an API's importers.
func New[T any](options Options[T]) (Imports, error) {
	i := &imports[T]{Options: options}
	if err := json.Unmarshal([]byte(options.Plan), &i.plan); err != nil {
		return nil, fmt.Errorf("importer: read the plan: %w", err)
	}
	i.statements = i.plan.Postgres
	dialect := "postgres"
	if options.SQLite {
		i.statements, dialect = i.plan.SQLite, "sqlite"
	}
	if i.statements == nil {
		return nil, fmt.Errorf("importer: the plan holds no statements for %s; add the dialect to the DB service's outputs.sql.dialects", dialect)
	}
	if i.Principal == nil {
		i.Principal = session.GetCaller
	}
	for _, importer := range i.plan.Importers {
		if _, ok := i.Operations[importer.Name]; !ok {
			return nil, fmt.Errorf("importer: %s has no operations", importer.Name)
		}
		if i.Buckets[importer.Bucket] == nil {
			return nil, fmt.Errorf("importer: %s keeps its files in the bucket %s, which is not open", importer.Name, importer.Bucket)
		}
	}
	return i, nil
}

func (i *imports[T]) importer(name string) (*importerPlan, Operations[T], bucket.Bucket, error) {
	for n := range i.plan.Importers {
		if p := &i.plan.Importers[n]; p.Name == name {
			return p, i.Operations[name], i.Buckets[p.Bucket], nil
		}
	}
	return nil, Operations[T]{}, nil, fmt.Errorf("importer: this API has no importer %s; another API's import is on its queue", name)
}

// run is an import as its statements read it.
type run struct {
	ID            uuid.UUID
	Importer      string
	State         string
	Existing      string
	DryRun        bool
	Columns       map[string]string
	StartedBy     string
	Caller        Caller
	PartCount     int
	NextPart      int
	NextLine      int
	FilesKept     bool
	RequestDigest *string
}

const (
	outcomeCreated = "created"
	outcomeUpdated = "updated"
	outcomeSkipped = "skipped"
	outcomeRefused = "refused"

	stateUploading = "uploading"
	stateQueued    = "queued"
	stateRunning   = "running"

	existingUpdate = "update"
	existingSkip   = "skip"

	filePart = "file"
	dataPart = "data"

	maxDataBytes = 1 << 20
	// maxFramingBytes is what a start's body may hold beside its file and
	// its data part.
	maxFramingBytes = 1 << 20
	maxAttempts     = 5
	// stalledSeconds is how long an import may stand still before a sweep
	// ends it.
	stalledSeconds = 24 * 60 * 60

	notMultipart = "Request body is not multipart/form-data"
	refusedLine  = "The line does not match the declared input"
	brokenLine   = "The line breaks a rule of its table, or names a row that is not there"
)

// problem is a refusal of a start or a line that is no operation's.
type problem struct {
	status  int
	code    string
	detail  string
	details any
}

func (p *problem) Error() string { return p.detail }

// asked is what a start asks for beside its file.
type asked struct {
	Columns  map[string]string `json:"columns"`
	Existing *string           `json:"existing"`
	DryRun   *bool             `json:"dryRun"`
}

// Starting.

func (i *imports[T]) Start(w http.ResponseWriter, r *http.Request, name string) {
	id, replayed, err := i.start(w, r, name)
	if err == nil {
		var view any
		_, operations, _, _ := i.importer(name)
		if view, err = operations.Get(r.Context(), id); err == nil {
			if replayed {
				w.Header().Set(idempotency.ReplayHeader, "true")
			}
			i.answer(w, r, view)
			return
		}
	}
	i.refuse(w, r, err)
}

func (i *imports[T]) answer(w http.ResponseWriter, r *http.Request, view any) {
	response.JSONEnvelope(w, http.StatusOK, view, &response.Meta{RequestID: chimiddleware.GetReqID(r.Context())})
}

// refuse answers a start or a cancel that failed.
func (i *imports[T]) refuse(w http.ResponseWriter, r *http.Request, err error) {
	var own *problem
	var refusal *Refusal
	switch {
	case errors.As(err, &own):
		if own.code == idempotency.CodeInFlight {
			w.Header().Set("Retry-After", "5")
		}
		if own.details != nil {
			response.LoggedErrorWithDetails(w, r, own.status, own.detail, own.code, own.details)
			return
		}
		response.LoggedError(w, r, own.status, own.detail, own.code)
	case errors.As(err, &refusal):
		response.LoggedInputRefusal(w, r, refusal.Input)
	default:
		i.Respond(w, r, err)
	}
}

func (i *imports[T]) start(w http.ResponseWriter, r *http.Request, name string) (id uuid.UUID, replayed bool, err error) {
	ctx := r.Context()
	p, operations, files, err := i.importer(name)
	if err != nil {
		return id, false, err
	}
	if err := requestctx.CheckContext(ctx); err != nil {
		return id, false, err
	}
	caller, err := i.starter(ctx, p)
	if err != nil {
		return id, false, err
	}
	var key *string
	if values, sent := r.Header[idempotency.KeyHeader]; sent {
		if key = &values[0]; !idempotency.IsKey(*key) {
			return id, false, &problem{status: http.StatusBadRequest, code: idempotency.CodeInvalid, detail: idempotency.KeyHeader + " is 1 to 255 printable ASCII characters"}
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, p.MaxBytes+maxDataBytes+maxFramingBytes)
	body, err := r.MultipartReader()
	if err != nil {
		return id, false, refuseBody(notMultipart)
	}

	id = uuid.New()
	recorded, err := json.Marshal(caller)
	if err != nil {
		return id, false, err
	}
	var begun int64
	if err := i.Transaction(ctx, func(tx T) (err error) {
		begun, err = i.exec(ctx, tx, i.statements.Begin, id.String(), name, existingUpdate, 0, "", caller.Subject, string(recorded), key)
		return err
	}); err != nil {
		return id, false, err
	}
	if begun == 0 {
		id, err = i.repeat(ctx, p, operations, body, caller, *key)
		return id, true, err
	}

	kept := 0
	defer func() {
		if err != nil {
			// The request may be gone, and what it kept goes all the same.
			i.discard(context.WithoutCancel(ctx), files, id, kept+1)
		}
	}()
	sent, err := receive(p, operations.Check, body, func(part []byte) error {
		// The count is written before the part, so a sweep finds every one.
		var counted int64
		if err := i.Transaction(ctx, func(tx T) (err error) {
			counted, err = i.exec(ctx, tx, i.statements.Upload, kept+1, id.String())
			return err
		}); err != nil {
			return err
		}
		if counted != 1 {
			return errInterrupted
		}
		if _, err := files.Put(ctx, partName(id, kept), strings.NewReader(string(part)), bucket.PutOptions{ContentType: "application/x-ndjson"}); err != nil {
			return err
		}
		kept++
		return nil
	})
	if err != nil {
		return id, false, err
	}
	columns, err := json.Marshal(sent.columns)
	if err != nil {
		return id, false, err
	}
	ignored, err := json.Marshal(sent.ignored)
	if err != nil {
		return id, false, err
	}
	return id, false, i.Transaction(ctx, func(tx T) error {
		queued, err := i.exec(ctx, tx, i.statements.Queue, sent.fileName, sent.existing, flag(sent.dryRun), string(columns), string(ignored), sent.lines, sent.digest, id.String())
		if err != nil {
			return err
		}
		if queued != 1 {
			return errInterrupted
		}
		return i.Enqueue(ctx, tx, id, 0)
	})
}

var errInterrupted = &problem{status: http.StatusServiceUnavailable, code: "import_interrupted", detail: "The import was ended while its file was read; send it again"}

func flag(on bool) int {
	if on {
		return 1
	}
	return 0
}

// starter is who an import the request starts acts as: a user, by their
// session or their API key, whom PersonOf finds and who may start one. A
// service, a party, an agent run, and a user another acts for or an app
// they granted calls as, are refused: the worker could not say later what
// they may do.
func (i *imports[T]) starter(ctx context.Context, p *importerPlan) (Caller, error) {
	refused := &problem{status: http.StatusForbidden, code: "import_caller", detail: "An import is started by a person, signed in or with their API key"}
	principal := i.Principal(ctx)
	if principal.Subject == "" || principal.KindOrUser() != access.KindUser || principal.ActingFor != nil || principal.Grants != nil {
		return Caller{}, refused
	}
	caller := Caller{Subject: principal.Subject, Permissions: []string{}}
	if credential := principal.Credential; credential != nil {
		if credential.Kind != access.CredentialAPIKey {
			return Caller{}, refused
		}
		caller.APIKeyID = credential.ID
	}
	for _, role := range session.GetRoles(ctx) {
		for _, held := range role.Permissions {
			if !slices.Contains(caller.Permissions, held) {
				caller.Permissions = append(caller.Permissions, held)
			}
		}
	}
	_, err := i.person(ctx, p, caller)
	var stop *Stop
	if errors.As(err, &stop) {
		return Caller{}, refused
	}
	return caller, err
}

// person is ctx as the person caller names, as they are now: a *Stop for one
// who may not go on.
func (i *imports[T]) person(ctx context.Context, p *importerPlan, caller Caller) (context.Context, error) {
	var now *Person
	var err error
	if i.PersonOf != nil {
		if now, err = i.PersonOf(ctx, caller); err != nil {
			return nil, err
		}
	}
	if now == nil {
		return nil, &Stop{"person_unknown", "The person who started the import cannot be looked up"}
	}
	roles := []session.Role{{Name: "import", Permissions: narrowed(caller.Permissions, now.Permissions)}}
	if len(p.Permissions) > 0 {
		covers := session.AnyRoleCoversAny
		if i.Matcher != nil {
			covers = i.Matcher
		}
		if !covers(roles, p.Permissions) {
			return nil, &Stop{"permission_lost", "The person who started the import may no longer import"}
		}
	}
	if i.Restrictions != nil {
		restriction, err := i.Restrictions.ActiveRestriction(ctx, []string{caller.Subject}, "", time.Now())
		if err != nil {
			return nil, fmt.Errorf("importer: the restrictions of a person: %w", err)
		}
		if restriction != nil {
			return nil, &Stop{"person_restricted", "The person who started the import is under a restriction"}
		}
	}
	principal := session.Caller{Subject: caller.Subject, Kind: access.KindUser}
	if i.Teams != nil {
		if principal.Teams, err = i.Teams.Teams(ctx, []string{caller.Subject}); err != nil {
			return nil, fmt.Errorf("importer: the teams of a person: %w", err)
		}
	}
	if i.People != nil {
		if principal, err = i.People.ActsAs(ctx, principal); err != nil {
			return nil, fmt.Errorf("importer: whether a person is a guest: %w", err)
		}
		if principal.Subject == "" {
			return nil, &Stop{"person_disabled", "The person who started the import may no longer sign in"}
		}
	}
	ctx = session.ContextWithRoles(session.ContextWithCaller(ctx, principal), roles)
	if i.Matcher != nil {
		ctx = session.ContextWithMatcher(ctx, i.Matcher)
	}
	return ctx, nil
}

// narrowed are the permissions both lists allow.
func narrowed(started, now []string) []string {
	out := identity.NarrowPermissions(now, started)
	for _, held := range identity.NarrowPermissions(started, now) {
		if !slices.Contains(out, held) {
			out = append(out, held)
		}
	}
	return out
}

// repeat answers a start whose key the person has used: the import it
// started.
func (i *imports[T]) repeat(ctx context.Context, p *importerPlan, operations Operations[T], body *multipart.Reader, caller Caller, key string) (uuid.UUID, error) {
	var first *run
	if err := i.Transaction(ctx, func(tx T) (err error) {
		first, err = i.read(ctx, tx, i.statements.Repeat, p.Name, caller.Subject, key)
		return err
	}); err != nil {
		return uuid.Nil, err
	}
	if first == nil || first.State == stateUploading {
		return uuid.Nil, &problem{
			status: http.StatusConflict, code: idempotency.CodeInFlight, detail: "The first request under this " + idempotency.KeyHeader + " is still running",
			details: map[string]any{"retryAfterSeconds": 5},
		}
	}
	sent, err := receive(p, operations.Check, body, func([]byte) error { return nil })
	if err != nil {
		return uuid.Nil, err
	}
	if first.RequestDigest == nil || sent.digest != *first.RequestDigest {
		return uuid.Nil, &problem{status: http.StatusUnprocessableEntity, code: idempotency.CodeReused, detail: "This " + idempotency.KeyHeader + " was used for another request"}
	}
	return first.ID, nil
}

// sent is a start's body, read.
type sent struct {
	fileName string
	existing string
	dryRun   bool
	columns  map[string]string
	ignored  []string
	lines    int
	digest   string
}

func refuseBody(detail string) error {
	return &Refusal{&bodyargs.InputRefusal{Detail: detail}}
}

func refuseMember(member, validator, message string) error {
	errs := validate.NewValidationErrors()
	errs.AddFieldError(member, validator, message)
	return &Refusal{bodyargs.Mismatch("validation failed", errs)}
}

// receive reads a start's body, handing each part of its file to keep.
func receive(p *importerPlan, check func(json.RawMessage) *bodyargs.InputRefusal, body *multipart.Reader, keep func([]byte) error) (*sent, error) {
	hash := sha256.New()
	var data *asked
	var file *fileReader
	out := &sent{}
	for {
		part, err := body.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, cutShort(err)
		}
		switch {
		case part.FormName() == dataPart && part.FileName() == "" && data == nil:
			raw, err := io.ReadAll(io.LimitReader(part, maxDataBytes+1))
			if err != nil {
				return nil, cutShort(err)
			}
			if len(raw) > maxDataBytes {
				return nil, refuseBody(fmt.Sprintf("The %s part is over the %d bytes allowed", dataPart, maxDataBytes))
			}
			if data, err = askedOf(check, raw); err != nil {
				return nil, err
			}
		case part.FormName() == filePart && part.FileName() != "" && file == nil:
			format := formatOf(part.FileName())
			if format == "" {
				return nil, refuseMember(filePart, "uploadExtension", "file name does not end in .csv, .ndjson, .jsonl")
			}
			out.fileName = part.FileName()
			file = newFileReader(format, p.fileLimits)
			if err := receiveFile(file, io.TeeReader(part, hash), keep); err != nil {
				var refused *fileError
				if errors.As(err, &refused) {
					return nil, refuseMember(filePart, refused.validator, refused.message)
				}
				return nil, err
			}
		}
	}
	if file == nil {
		return nil, refuseMember(filePart, "required", "required file")
	}
	if data == nil {
		var err error
		if data, err = askedOf(check, nil); err != nil {
			return nil, err
		}
	}
	var err error
	if out.columns, out.ignored, err = columnsOf(p, file, data.Columns); err != nil {
		return nil, err
	}
	out.existing, out.lines = existingUpdate, file.lines
	if data.Existing != nil {
		out.existing = *data.Existing
	}
	out.dryRun = data.DryRun != nil && *data.DryRun
	named := []string{}
	for name := range data.Columns {
		named = append(named, name)
	}
	slices.Sort(named)
	lines := make([]string, len(named))
	for n, name := range named {
		lines[n] = "[" + quoted(name) + "," + quoted(data.Columns[name]) + "]"
	}
	_, _ = fmt.Fprintf(hash, "\n%s\n%t\n%s", out.existing, out.dryRun, strings.Join(lines, "\n"))
	out.digest = hex.EncodeToString(hash.Sum(nil))
	return out, nil
}

// cutShort is the answer to a body that cannot be read further.
func cutShort(err error) error {
	var large *http.MaxBytesError
	if errors.As(err, &large) {
		return &problem{status: http.StatusRequestEntityTooLarge, code: "payload_too_large", detail: "Request body exceeds the accepted size"}
	}
	return refuseBody(notMultipart)
}

func receiveFile(file *fileReader, body io.Reader, keep func([]byte) error) error {
	var parts fileParts
	take := func(read record) error {
		header := []string{}
		if file.format == formatCSV {
			header = file.columns
		}
		full, err := parts.add(read, header)
		if err != nil || full == nil {
			return err
		}
		return keep(full)
	}
	chunk := make([]byte, 64<<10)
	for {
		n, err := body.Read(chunk)
		if n > 0 {
			if err := file.read(chunk[:n], take); err != nil {
				return err
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return cutShort(err)
		}
	}
	if err := file.close(take); err != nil {
		return err
	}
	if rest := parts.take(); rest != nil {
		return keep(rest)
	}
	return nil
}

// askedOf is what the data part asks for.
func askedOf(check func(json.RawMessage) *bodyargs.InputRefusal, raw []byte) (*asked, error) {
	if len(raw) == 0 {
		raw = []byte("{}")
	}
	if refusal := check(raw); refusal != nil {
		return nil, &Refusal{refusal}
	}
	out := &asked{}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, refuseBody(bodyargs.BodyNotJSON)
	}
	return out, nil
}

// columnsOf are the field each column of the file sets, and the columns that
// set none.
func columnsOf(p *importerPlan, file *fileReader, asked map[string]string) (columns map[string]string, ignored []string, err error) {
	errs := validate.NewValidationErrors()
	refuse := func(format string, args ...any) {
		errs.AddFieldError("columns", "importColumns", fmt.Sprintf(format, args...))
	}
	fields := make([]string, len(p.Fields))
	for i, f := range p.Fields {
		fields[i] = f.Name
	}
	// An NDJSON file with no rows names no column, and there is none to
	// miss.
	empty := file.format == formatNDJSON && file.lines == 0
	named := []string{}
	for column := range asked {
		named = append(named, column)
	}
	slices.Sort(named)
	for _, column := range named {
		if !empty && !slices.Contains(file.columns, column) {
			refuse("the file has no column %s", quoted(column))
		}
		if to := asked[column]; to != "" && !slices.Contains(fields, to) {
			refuse("%s is no field a file sets: %s", quoted(to), strings.Join(fields, ", "))
		}
	}
	columns, ignored = map[string]string{}, []string{}
	setBy := map[string]string{}
	for _, column := range file.columns {
		to, said := asked[column]
		if !said {
			to = column
		}
		if !slices.Contains(fields, to) {
			ignored = append(ignored, column)
			continue
		}
		if other, set := setBy[to]; set {
			refuse("%s and %s both set %s", quoted(other), quoted(column), to)
		}
		setBy[to] = column
		columns[column] = to
	}
	for _, name := range p.Key {
		if _, set := setBy[name]; !set && !empty {
			refuse("no column of the file sets %s, which a line's row is found by", name)
		}
	}
	if errs.HasErrors() {
		return nil, nil, &Refusal{bodyargs.Mismatch("validation failed", errs)}
	}
	return columns, ignored, nil
}

func (i *imports[T]) discard(ctx context.Context, files bucket.Bucket, id uuid.UUID, parts int) {
	var held *run
	if err := i.Transaction(ctx, func(tx T) (err error) {
		held, err = i.read(ctx, tx, i.statements.Lock, id.String())
		return err
	}); err != nil || held == nil || held.State != stateUploading {
		// An import that was queued, though its commit's answer was lost,
		// keeps its file.
		return
	}
	if err := deleteParts(ctx, files, id, parts); err != nil {
		// The sweep deletes them once the import stood still.
		return
	}
	_ = i.Transaction(ctx, func(tx T) error {
		_, err := i.exec(ctx, tx, i.statements.Discard, id.String())
		return err
	})
}

func (i *imports[T]) Cancel(w http.ResponseWriter, r *http.Request, name string, id uuid.UUID) {
	view, err := i.cancel(r.Context(), name, id)
	if err != nil {
		i.refuse(w, r, err)
		return
	}
	i.answer(w, r, view)
}

func (i *imports[T]) cancel(ctx context.Context, name string, id uuid.UUID) (any, error) {
	_, operations, _, err := i.importer(name)
	if err != nil {
		return nil, err
	}
	// Who may read it may cancel it, and for anyone else it is not there.
	if _, err := operations.Get(ctx, id); err != nil {
		return nil, err
	}
	if err := i.Transaction(ctx, func(tx T) error {
		_, err := i.exec(ctx, tx, i.statements.Cancel, id.String(), name)
		return err
	}); err != nil {
		return nil, err
	}
	return operations.Get(ctx, id)
}

// Settling.

// errEnded: the import was cancelled, or ended, between two lines.
var errEnded = errors.New("importer: the import ended")

func (i *imports[T]) Handle(ctx context.Context, importID uuid.UUID, part int, last bool) error {
	id := importID.String()
	var held *run
	if err := i.Transaction(ctx, func(tx T) (err error) {
		if _, err = i.exec(ctx, tx, i.statements.Run, id); err != nil {
			return err
		}
		held, err = i.read(ctx, tx, i.statements.Load, id)
		return err
	}); err != nil {
		return err
	}
	// A run the retention took, and a part another delivery settled.
	if held == nil || (held.State == stateRunning && held.NextPart != part) {
		return nil
	}
	_, _, files, err := i.importer(held.Importer)
	if err != nil {
		return err
	}
	if held.State == stateRunning {
		at := fmt.Sprintf("part %d", part)
		err := i.settlePart(ctx, held, part, &at)
		var stop *Stop
		switch {
		case err == nil, errors.Is(err, errEnded):
		case errors.As(err, &stop):
			if err := i.fail(ctx, id, stop.Code, stop.Detail); err != nil {
				return err
			}
		case ctx.Err() != nil:
			return ctx.Err()
		default:
			if last {
				if err := i.fail(ctx, id, "failed", "The import stopped at "+at+", which could not be settled"); err != nil {
					return err
				}
			}
			// The database's own words may repeat a value of the line.
			return fmt.Errorf("import %s: %s could not be settled: %s", id, at, kindOfError(err))
		}
	}
	var after *run
	if err := i.Transaction(ctx, func(tx T) (err error) {
		after, err = i.read(ctx, tx, i.statements.Load, id)
		return err
	}); err != nil {
		return err
	}
	if after == nil || !after.FilesKept || slices.Contains([]string{stateUploading, stateQueued, stateRunning}, after.State) {
		return nil
	}
	if err := deleteParts(ctx, files, importID, after.PartCount); err != nil {
		return err
	}
	return i.Transaction(ctx, func(tx T) error {
		_, err := i.exec(ctx, tx, i.statements.Kept, id)
		return err
	})
}

func (i *imports[T]) fail(ctx context.Context, id, code, detail string) error {
	return i.Transaction(ctx, func(tx T) error {
		_, err := i.exec(ctx, tx, i.statements.Fail, code, detail, id)
		return err
	})
}

func (i *imports[T]) settlePart(ctx context.Context, held *run, part int, at *string) error {
	p, operations, files, err := i.importer(held.Importer)
	if err != nil {
		return err
	}
	if part < held.PartCount {
		whole := *at
		object, err := files.Get(ctx, partName(held.ID, part))
		if err != nil {
			return err
		}
		text, err := io.ReadAll(object)
		if closed := object.Close(); err == nil {
			err = closed
		}
		if err != nil {
			return err
		}
		header, records, err := partOf(text)
		if err != nil {
			return err
		}
		for _, read := range records {
			if read.N < held.NextLine {
				continue
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			*at = fmt.Sprintf("line %d", read.N)
			// Looked up outside the line's transaction, as a request's
			// caller is.
			as, err := i.person(ctx, p, held.Caller)
			if err != nil {
				return err
			}
			// A refusal's log would hold the line's values.
			as = requestctx.ContextWithLogger(as, zap.NewNop())
			if err := i.settleLine(ctx, as, held, p, operations, header, read); err != nil {
				return err
			}
		}
		*at = whole
	}
	return i.Transaction(ctx, func(tx T) error {
		moved, err := i.exec(ctx, tx, i.statements.NextPart, part+1, held.ID.String(), part)
		if err != nil || moved != 1 {
			return err
		}
		if part+1 < held.PartCount {
			return i.Enqueue(ctx, tx, held.ID, part+1)
		}
		_, err = i.exec(ctx, tx, i.statements.Finish, held.ID.String())
		return err
	})
}

// result is what came of a line.
type result struct {
	outcome string
	rowID   *string
	status  *int
	code    *string
	detail  *string
	errors  *string
}

func (i *imports[T]) settleLine(ctx, as context.Context, held *run, p *importerPlan, operations Operations[T], header []string, read record) error {
	for attempt := 1; ; attempt++ {
		err := i.Transaction(ctx, func(tx T) error {
			now, err := i.read(ctx, tx, i.statements.Lock, held.ID.String())
			if err != nil {
				return err
			}
			if now == nil || now.State != stateRunning {
				return errEnded
			}
			if now.NextLine > read.N {
				return nil
			}
			came, err := i.tried(ctx, as, tx, held, p, operations, header, read)
			if err != nil {
				return err
			}
			count := func(outcome string) int { return flag(came.outcome == outcome) }
			if _, err := i.exec(ctx, tx, i.statements.Line, uuid.NewString(), held.ID.String(), held.Importer, held.StartedBy, read.N, came.outcome, came.rowID, came.status, came.code, came.detail, came.errors); err != nil {
				return err
			}
			_, err = i.exec(ctx, tx, i.statements.Settle, read.N+1, count(outcomeCreated), count(outcomeUpdated), count(outcomeSkipped), count(outcomeRefused), held.ID.String())
			return err
		})
		if err == nil || !databaseEnded(err) || attempt == maxAttempts {
			return err
		}
		timer := time.NewTimer(rand.N(25 * time.Millisecond << attempt))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// databaseEnded reports whether the database ended the transaction err is of
// so another could go on: serialization_failure or deadlock_detected.
func databaseEnded(err error) bool {
	state := sqlState(err)
	return state == "40001" || state == "40P01"
}

func sqlState(err error) string {
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		return state.SQLState()
	}
	return ""
}

var errTried = errors.New("importer: dry run")

// tried is what comes of a line, whose writes a dry run takes back.
func (i *imports[T]) tried(ctx, as context.Context, tx T, held *run, p *importerPlan, operations Operations[T], header []string, read record) (result, error) {
	if read.E != "" {
		status, code := http.StatusBadRequest, "invalid_line"
		return result{outcome: outcomeRefused, status: &status, code: &code, detail: &read.E}, nil
	}
	given, err := lineOf(p, held.Columns, header, read)
	if err != nil {
		return result{}, err
	}
	settle := func(tx T) (result, error) {
		came, err := i.write(as, tx, held, p, operations, given)
		if err != nil {
			return i.refusalOf(as, err, given)
		}
		return came, nil
	}
	if !held.DryRun {
		return settle(tx)
	}
	var came result
	err = i.Savepoint(ctx, tx, func(tx T) (err error) {
		if came, err = settle(tx); err != nil {
			return err
		}
		return errTried
	})
	if !errors.Is(err, errTried) {
		return came, err
	}
	if came.outcome == outcomeCreated {
		// The row a line would have made is gone with its savepoint.
		came.rowID = nil
	}
	return came, nil
}

func (i *imports[T]) write(ctx context.Context, tx T, held *run, p *importerPlan, operations Operations[T], given *line) (result, error) {
	if given.errors.HasErrors() {
		return result{}, &Refusal{bodyargs.Mismatch("validation failed", given.errors)}
	}
	var missing []string
	for _, name := range p.Key {
		if value, set := given.values[name]; !set || isNull(value) {
			missing = append(missing, name)
		}
	}
	if err := required(missing); err != nil {
		return result{}, err
	}
	key, err := given.body(p.Key)
	if err != nil {
		return result{}, err
	}
	for again := false; ; again = true {
		row, err := operations.Find(ctx, tx, key)
		found := err == nil
		if err != nil {
			if status, _ := i.problemOf(ctx, err); status != http.StatusNotFound {
				return result{}, err
			}
		}
		came, err := i.writeRow(ctx, tx, held, p, operations, given, row, found)
		if err == nil {
			return came, nil
		}
		// Another import, or a person, wrote the row meanwhile: it is read
		// once more, and a conflict that stays is the line's.
		status, _ := i.problemOf(ctx, err)
		if again || (status != http.StatusConflict && (status != http.StatusNotFound || !found)) {
			return result{}, err
		}
	}
}

func (i *imports[T]) writeRow(ctx context.Context, tx T, held *run, p *importerPlan, operations Operations[T], given *line, row Row[T], found bool) (result, error) {
	if !found {
		var blank, all []string
		for _, f := range p.Fields {
			all = append(all, f.Name)
			if _, set := given.values[f.Name]; !set && !f.Default && !slices.Contains(p.Key, f.Name) {
				blank = append(blank, f.Name)
			}
		}
		if err := required(blank); err != nil {
			return result{}, err
		}
		body, err := given.body(all)
		if err != nil {
			return result{}, err
		}
		id, err := operations.Create(ctx, tx, body)
		return result{outcome: outcomeCreated, rowID: &id}, err
	}
	out := result{outcome: outcomeSkipped, rowID: &row.ID}
	if held.Existing == existingSkip {
		return out, nil
	}
	var blank, kept, changes []string
	for _, f := range p.Fields {
		_, set := given.values[f.Name]
		switch {
		case slices.Contains(p.Key, f.Name):
		case f.CreateOnly:
			if set {
				kept = append(kept, f.Name)
			}
		case given.blank[f.Name]:
			// An empty cell cannot empty a column that is never null:
			// leaving it out would answer that a change was made.
			blank = append(blank, f.Name)
		case set:
			changes = append(changes, f.Name)
		}
	}
	if err := required(blank); err != nil {
		return result{}, err
	}
	if len(kept) > 0 {
		detail := strings.Join(kept, ", ") + " is set on a new row only, and was left as it is"
		out.detail = &detail
	}
	if len(changes) == 0 || row.Update == nil {
		return out, nil
	}
	body, err := given.body(changes)
	if err != nil {
		return result{}, err
	}
	out.outcome = outcomeUpdated
	return out, row.Update(ctx, tx, body)
}

func required(names []string) error {
	if len(names) == 0 {
		return nil
	}
	errs := validate.NewValidationErrors()
	for _, name := range names {
		errs.AddFieldError(name, "required", "required field")
	}
	return &Refusal{bodyargs.Mismatch("validation failed", errs)}
}

func (i *imports[T]) Prune(ctx context.Context, limit int) (int, error) {
	ctx = tenancy.WithSystemBypass(ctx)
	sweep := func(query string, args ...any) (changed int64, err error) {
		err = i.Transaction(ctx, func(tx T) (err error) {
			changed, err = i.execute(ctx, tx, query, args)
			return err
		})
		return changed, err
	}
	if _, err := sweep(i.statements.Stalled, "stalled", "The import stood still for a day", stalledSeconds); err != nil {
		return 0, err
	}
	var ended []string
	if err := i.Transaction(ctx, func(tx T) (err error) {
		ended, err = i.texts(ctx, tx, i.statements.Ended, []any{limit})
		return err
	}); err != nil {
		return 0, err
	}
	for _, text := range ended {
		var held run
		if err := json.Unmarshal([]byte(text), &held); err != nil {
			return 0, fmt.Errorf("importer: read an import: %w", err)
		}
		_, _, files, err := i.importer(held.Importer)
		if err != nil {
			continue // another API's
		}
		if err := deleteParts(ctx, files, held.ID, held.PartCount); err != nil {
			return 0, err
		}
		if _, err := sweep(i.statements.Forget, held.ID.String()); err != nil {
			return 0, err
		}
	}
	pruned := 0
	for _, p := range i.plan.Importers {
		changed, err := sweep(i.statements.Prune, p.Name, p.RetentionSeconds, limit)
		if err != nil {
			return pruned, err
		}
		pruned += int(changed)
	}
	return pruned, nil
}

func partName(id uuid.UUID, part int) string {
	return "imports/" + id.String() + "/" + strconv.Itoa(part)
}

func deleteParts(ctx context.Context, files bucket.Bucket, id uuid.UUID, parts int) error {
	for part := range parts {
		if err := files.Delete(ctx, partName(id, part)); err != nil && !errors.Is(err, bucket.ErrNotFound) {
			return err
		}
	}
	return nil
}

// kindOfError is what kind of failure stopped a line, by names that hold
// none of its values.
func kindOfError(err error) string {
	if state := sqlState(err); state != "" {
		return "the database refused it (" + state + ")"
	}
	var app *apperror.AppError
	if errors.As(err, &app) {
		return fmt.Sprintf("it was answered %d", app.HTTPStatus())
	}
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return fmt.Sprintf("%T", err)
		}
		err = next
	}
}
