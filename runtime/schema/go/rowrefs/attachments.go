package rowrefs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/parable-work/superschematic/runtime/schema/go/sqldialect"
)

// Bucket is what attachments sign URLs for, read back and delete objects
// in: the HTTP runtime's bucket.Bucket through bucket.ForAttachments, or a
// test's own.
type Bucket interface {
	// SignedURL is a URL that lets whoever holds it GET or PUT the object
	// name until expires passes; a PUT sends contentType, which the
	// signature covers.
	SignedURL(ctx context.Context, name, method string, expires time.Duration, contentType string) (string, error)
	// Open opens the object name for reading; ErrObjectNotFound when there
	// is none.
	Open(ctx context.Context, name string) (io.ReadCloser, error)
	// Delete removes the object name; ErrObjectNotFound when there is
	// none.
	Delete(ctx context.Context, name string) error
}

// ContentBucket is a content-addressed Bucket (D142): its objects are named
// by the SHA-256 of their bytes (sha256/<hex>), and Begin checks Has and Head
// before signing an upload URL. When the bucket already holds the hash with
// matching size, Begin marks the file ready directly and leaves Begun.Upload
// nil; otherwise it signs a PUT to sha256/<hex> on the raw bucket.
type ContentBucket interface {
	Bucket
	// ContentObjectName returns the object name for hash (sha256/<hex>).
	ContentObjectName(hash string) (string, error)
	// Has reports whether the bucket holds the bytes of hash.
	Has(ctx context.Context, hash string) (bool, error)
	// Head reports whether the bucket holds name and its size in bytes.
	Head(ctx context.Context, name string) (size int64, held bool, err error)
}

// ErrObjectNotFound is what a Bucket wraps for an object that is not
// there.
var ErrObjectNotFound = errors.New("rowrefs: no such object")

// PutBucket is an optional extension of Bucket that writes objects, used by
// inline sanitization and derivative generation (#933). bucket.ForAttachments
// implements it.
type PutBucket interface {
	Put(ctx context.Context, name string, data []byte, contentType string) error
}

// The states of a file (D154, #933).
const (
	StatePending    = "pending"
	StateProcessing = "processing"
	StateReady      = "ready"
	StateFailed     = "failed"
)

// The states of a file processor's text or preview of a file (D159): none
// asked, asked, made, or failed.
const (
	ProcessingNone    = "none"
	ProcessingPending = "pending"
	ProcessingDone    = "done"
	ProcessingFailed  = "failed"
)

// The kinds of a processor's work Pending lists.
const (
	KindExtraction = "extraction"
	KindPreview    = "preview"
)

// AttachmentDerivative is one generated derivative variant stored alongside
// an attachment (#933).
type AttachmentDerivative struct {
	Key       string `json:"key"`
	Width     int64  `json:"width"`
	Height    int64  `json:"height"`
	MediaType string `json:"mediaType"`
	Size      int64  `json:"size"`
}

// Attachment is a file of a row.
type Attachment struct {
	ID string `json:"id"`
	// Table and Key are the row that holds it.
	Table     string `json:"table"`
	Key       string `json:"key"`
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	Size      int64  `json:"size"`
	// ContentHash is the SHA-256 of its bytes, 64 lowercase hex digits.
	ContentHash string `json:"contentHash"`
	// ObjectKey is the bucket's object that holds its bytes, which a file
	// filed elsewhere shares.
	ObjectKey string  `json:"objectKey"`
	Caption   *string `json:"caption,omitempty"`
	// State is StatePending, StateProcessing, StateReady, or StateFailed.
	State      string     `json:"state"`
	UploadedBy string     `json:"uploadedBy,omitempty"`
	UploadedAt time.Time  `json:"uploadedAt"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
	// FiledFrom is the file it was filed from, as table:key:id.
	FiledFrom        *string                         `json:"filedFrom,omitempty"`
	Extraction       string                          `json:"extraction"`
	ExtractedText    *string                         `json:"extractedText,omitempty"`
	Preview          string                          `json:"preview"`
	PreviewObject    *string                         `json:"previewObject,omitempty"`
	SniffedMediaType *string                         `json:"sniffedMediaType,omitempty"`
	Width            *int64                          `json:"width,omitempty"`
	Height           *int64                          `json:"height,omitempty"`
	Blurhash         *string                         `json:"blurhash,omitempty"`
	Sanitized        *bool                           `json:"sanitized,omitempty"`
	Derivatives      map[string]AttachmentDerivative `json:"derivatives,omitempty"`
}

// Upload is what a browser sends its upload with: a PUT of the file's
// bytes to URL, with Headers, before ExpiresAt.
type Upload struct {
	URL       string            `json:"url"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers"`
	ExpiresAt time.Time         `json:"expiresAt"`
}

// AttachmentBlock is a Comments attachment block that names a file of the
// row's Attachments by its id.
type AttachmentBlock struct {
	Kind      string `json:"kind"`
	URI       string `json:"uri"`
	Name      string `json:"name"`
	MediaType string `json:"mediaType"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
}

// BlockOf is the Comments attachment block of a ready file: its uri
// attachment:<id>.
func BlockOf(file Attachment) AttachmentBlock {
	return AttachmentBlock{Kind: "attachment", URI: "attachment:" + file.ID, Name: file.Name, MediaType: file.MediaType, Bytes: file.Size, SHA256: file.ContentHash}
}

// PreviewObjectOf is the name of the object that holds an object's
// preview, which a file processor writes and a release deletes with it.
func PreviewObjectOf(objectKey string) string { return "previews/" + objectKey }

// DerivativeObjectOf is the deterministic bucket key for a declarative
// derivative variant (#933), deleted by Release once no attachment references
// the parent object.
func DerivativeObjectOf(objectKey, name, format string) string {
	return "derivatives/" + objectKey + "/" + name + "." + format
}

// FileRef is a file, by the table of its row and its id.
type FileRef struct {
	Table string
	ID    string
}

// BeginInput is the file Begin starts an upload of.
type BeginInput struct {
	To        RowRef
	Name      string
	MediaType string
	Size      int64
	SHA256    string
	Caption   *string
}

// Begun is what Begin answers: the file and, when an upload is needed, the
// signed PUT a browser sends its bytes with. For a ContentBucket that already
// holds the hash with matching size, Attachment is ready and Upload is nil.
type Begun struct {
	Attachment Attachment `json:"attachment"`
	Upload     *Upload    `json:"upload,omitempty"`
}

// Download is what Download answers: a URL that downloads the file's
// bytes until ExpiresAt, and the file, whose preview this first view asked.
type Download struct {
	URL        string     `json:"url"`
	ExpiresAt  time.Time  `json:"expiresAt"`
	Attachment Attachment `json:"attachment"`
	Variant    string     `json:"variant,omitempty"`
}

// InlineSanitizeResult is the output of an inline sanitizer passed via
// CompleteOptions (#933).
type InlineSanitizeResult struct {
	Bytes     []byte
	MediaType string
	SHA256    string
	Width     int64
	Height    int64
	Blurhash  string
}

// InlineDerivativeResult is the output of an inline thumbnail generator (#933).
type InlineDerivativeResult struct {
	Bytes     []byte
	MediaType string
	Width     int64
	Height    int64
}

// CompleteOptions configures optional inline sanitization and derivative
// generation during Attachments.CompleteWithOptions (#933).
type CompleteOptions struct {
	// Sanitize runs inline metadata stripping when stripExif is enabled.
	Sanitize func(ctx context.Context, mediaType string, data []byte, maxPixels int64) (*InlineSanitizeResult, error)
	// Inspect computes dimensions and optional BlurHash inline.
	Inspect func(ctx context.Context, mediaType string, data []byte, blurhash bool) (width, height int64, hash string, err error)
	// Thumbnail generates one resized thumbnail derivative inline.
	Thumbnail func(ctx context.Context, mediaType string, data []byte, thumb AttachmentThumbnail) (*InlineDerivativeResult, error)
	// InlineSanitizeMaxBytes caps the byte size eligible for inline
	// sanitization; defaults to 10 MiB.
	InlineSanitizeMaxBytes int64
}

// FinishProcessingInput transitions a processing attachment to ready or
// failed after async sanitization and derivative generation (#933).
type FinishProcessingInput struct {
	Table            string
	ID               string
	State            string
	ObjectKey        *string
	MediaType        *string
	Size             *int64
	ContentHash      *string
	SniffedMediaType *string
	Width            *int64
	Height           *int64
	Blurhash         *string
	Sanitized        *bool
	Derivatives      map[string]AttachmentDerivative
}

// FileInput files a file onto another row: a copy, or with Move the file
// itself, with Role (filed unless set) as the reference it makes.
type FileInput struct {
	FileRef
	To   RowRef
	Move bool
	Role string
}

// PendingObject is an object whose extraction or preview a processor has
// yet to make.
type PendingObject struct {
	ObjectKey   string `json:"objectKey"`
	MediaType   string `json:"mediaType"`
	ContentHash string `json:"contentHash"`
	// TenantID is the tenant whose files name the object, when Pending
	// read every tenant's under the system bypass (#1080); "" otherwise.
	TenantID string `json:"tenantId,omitempty"`
}

// ProcessedPart is what a processor made of an object's text or preview:
// its state, ProcessingDone or ProcessingFailed, and the text or the
// preview's object.
type ProcessedPart struct {
	State string
	// Text is the extracted text; Object the preview's object.
	Text   *string
	Object *string
}

// ProcessedInput is what a processor made of an object.
type ProcessedInput struct {
	ObjectKey  string
	Extraction *ProcessedPart
	Preview    *ProcessedPart
}

const (
	defaultUploadSeconds          = 60 * 60
	maxUploadSeconds              = 7 * 24 * 60 * 60
	releaseGraceSeconds           = 60 * 60
	defaultInlineSanitizeMaxBytes = 10 * 1024 * 1024
)

var (
	sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)
	mediaType = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]{0,126}/[a-z0-9][a-z0-9!#$&^_.+-]{0,126}$`)
	badName   = regexp.MustCompile(`[/\\\x00-\x1f\x7f]`)
)

// attachmentColumns are the columns a read of a file lists: each "::text"
// one read as text in the host's words, and row_key the holder's row
// column.
var attachmentColumns = []string{
	"id::text",
	"row_key",
	`"name"`,
	`"media_type"`,
	`"size"::text`,
	`"content_hash"`,
	`"object_key"`,
	`"caption"`,
	`"state"`,
	`"uploaded_by"::text`,
	`"uploaded_at"`,
	`"expires_at"`,
	`"filed_from"`,
	`"extraction"`,
	`"extracted_text"`,
	`"preview"`,
	`"preview_object"`,
}

var attachmentMediaColumns = []string{
	`"sniffed_media_type"`,
	`"width"::text`,
	`"height"::text`,
	`"blurhash"`,
	`"sanitized"`,
	`"derivatives"`,
}

// columnsOf is the columns a read of a file of holder lists, in w's
// words.
func columnsOf(w sqlWords, holder AttachmentsHolder) string {
	cols := attachmentColumns
	if holder.MediaColumns {
		cols = make([]string, 0, len(attachmentColumns)+len(attachmentMediaColumns))
		cols = append(cols, attachmentColumns...)
		cols = append(cols, attachmentMediaColumns...)
	}
	out := make([]string, len(cols))
	for i, c := range cols {
		switch {
		case c == "row_key":
			c = w.AsText(holder.Row) + " AS row_key"
		case strings.HasSuffix(c, "::text"):
			column := strings.TrimSuffix(c, "::text")
			c = w.AsText(column) + " AS " + strings.Trim(column, `"`)
		}
		out[i] = c
	}
	return strings.Join(out, ", ")
}

func mediaTypeAllowed(allowed []string, kind string) bool {
	if len(allowed) == 0 {
		return true
	}
	family, _, _ := strings.Cut(kind, "/")
	for _, one := range allowed {
		if one == kind || one == "*/*" || (strings.HasSuffix(one, "/*") && strings.TrimSuffix(one, "/*") == family) {
			return true
		}
	}
	return false
}

// checkName holds a file's name to 1 to 255 code points (D14, amended:
// lengths count code points), none of them /, \ or a control character,
// and not white space alone. TypeScript's isFileName applies the same rule;
// runtime/http/testdata/attachments_parity.json holds the vectors both run.
func checkName(name string) error {
	if n := utf8.RuneCountInString(name); n < 1 || n > 255 || badName.MatchString(name) || strings.TrimSpace(name) == "" {
		return refuse(CodeInvalid, nil, "a file's name is 1 to 255 characters with no /, \\ or control character, not %q", name)
	}
	return nil
}

// Attachments are the attachment operations of an ORM whose database
// declares @attachments (D154). A nil Attachments, a no-op database's,
// answers ErrNoDatabase.
type Attachments struct {
	host       Host
	def        *AttachmentsDefinition
	references *ReferencesDefinition
	now        func() time.Time
	writeGuard func(ctx context.Context, table, key, operation string, fn func(context.Context) error) error
}

// WithWriteGuard returns a shallow copy of Attachments that runs Begin
// (beginUpload) and Complete (completeUpload) inside guard (#926).
func (a *Attachments) WithWriteGuard(guard func(ctx context.Context, table, key, operation string, fn func(context.Context) error) error) *Attachments {
	if a == nil {
		return nil
	}
	copied := *a
	copied.writeGuard = guard
	return &copied
}

// NewAttachments is the attachments of def over host; references, the
// database's, lets File make the reference of a file filed elsewhere.
func NewAttachments(host Host, def *AttachmentsDefinition, references *ReferencesDefinition) *Attachments {
	if host == nil || def == nil {
		return nil
	}
	return &Attachments{host: inDialect(host), def: def, references: references, now: time.Now}
}

// Holds is whether table is an @attachments table, whose rows hold files;
// no other is asked for a file.
func (a *Attachments) Holds(table string) bool {
	_, ok := a.def.Holders[table]
	return ok
}

// Holder returns the AttachmentsHolder configuration for table, if declared (#933).
func (a *Attachments) Holder(table string) (AttachmentsHolder, bool) {
	if a == nil || a.def == nil {
		return AttachmentsHolder{}, false
	}
	h, ok := a.def.Holders[table]
	return h, ok
}

func (a *Attachments) holderOf(table string) (AttachmentsHolder, error) {
	holder, ok := a.def.Holders[table]
	if !ok {
		return AttachmentsHolder{}, refuse(CodeNotAHolder, map[string]any{"table": table}, "%s holds no files: it is no @attachments table", table)
	}
	return holder, nil
}

func attachmentOf(table string, holder AttachmentsHolder, row Row) Attachment {
	out := Attachment{
		ID:            UUIDFromDB(text(row, "id")),
		Table:         table,
		Key:           wireKey(holder.UUID, text(row, "row_key")),
		Name:          text(row, "name"),
		MediaType:     text(row, "media_type"),
		Size:          integer(row, "size"),
		ContentHash:   text(row, "content_hash"),
		ObjectKey:     text(row, "object_key"),
		Caption:       optional(row, "caption"),
		State:         StatePending,
		UploadedAt:    timeOf(row, "uploaded_at"),
		ExpiresAt:     optionalTime(row, "expires_at"),
		FiledFrom:     optional(row, "filed_from"),
		Extraction:    text(row, "extraction"),
		ExtractedText: optional(row, "extracted_text"),
		Preview:       text(row, "preview"),
		PreviewObject: optional(row, "preview_object"),
	}
	switch text(row, "state") {
	case StateReady:
		out.State = StateReady
	case StateProcessing:
		out.State = StateProcessing
	case StateFailed:
		out.State = StateFailed
	}
	if by := text(row, "uploaded_by"); by != "" {
		out.UploadedBy = UUIDFromDB(by)
	}
	if holder.MediaColumns {
		out.SniffedMediaType = optional(row, "sniffed_media_type")
		if row["width"] != nil {
			v := integer(row, "width")
			out.Width = &v
		}
		if row["height"] != nil {
			v := integer(row, "height")
			out.Height = &v
		}
		out.Blurhash = optional(row, "blurhash")
		if row["sanitized"] != nil {
			v := boolValue(row["sanitized"])
			out.Sanitized = &v
		}
		if raw := row["derivatives"]; raw != nil {
			var b []byte
			switch t := raw.(type) {
			case string:
				b = []byte(t)
			case []byte:
				b = t
			default:
				b, _ = json.Marshal(t)
			}
			if len(b) > 0 {
				var parsed map[string]AttachmentDerivative
				if err := json.Unmarshal(b, &parsed); err == nil && len(parsed) > 0 {
					out.Derivatives = parsed
				}
			}
		}
	}
	return out
}

// read is the file, read as the system, once the reader sees its row; not
// found for either.
func (a *Attachments) read(ctx context.Context, h Host, file FileRef, lockRow string) (AttachmentsHolder, Attachment, error) {
	holder, err := a.holderOf(file.Table)
	if err != nil {
		return holder, Attachment{}, err
	}
	tenantID, filterTenant, err := requireTenant(ctx, h, holder.TenantScoped, true)
	if err != nil {
		return holder, Attachment{}, err
	}
	notFound := h.NotFound(fmt.Sprintf("%s holds no file %s", file.Table, file.ID))
	id := UUIDToDB(file.ID)
	if id == "" {
		return holder, Attachment{}, notFound
	}
	q := fmt.Sprintf(`SELECT %s FROM %s WHERE id = $1`, columnsOf(wordsOf(h), holder), holder.Table)
	args := []any{id}
	if filterTenant {
		q += fmt.Sprintf(` AND %s = $2`, holder.tenantCol())
		args = append(args, tenantID)
	}
	q += lockRow
	rows, err := h.Query(ctx, q, args...)
	if err != nil {
		return holder, Attachment{}, err
	}
	if len(rows) == 0 {
		return holder, Attachment{}, notFound
	}
	found := attachmentOf(file.Table, holder, rows[0])
	seen, err := visible(ctx, h, file.Table, []string{found.Key})
	if err != nil {
		return holder, Attachment{}, err
	}
	if !seen[found.Key] {
		return holder, Attachment{}, notFound
	}
	return holder, found, nil
}

// readToWrite is read for a change of the file, which needs its reader to
// be able to write its row.
func (a *Attachments) readToWrite(ctx context.Context, h Host, file FileRef, lockRow string) (AttachmentsHolder, Attachment, error) {
	holder, found, err := a.read(ctx, h, file, lockRow)
	if err != nil {
		return holder, Attachment{}, err
	}
	if err := h.RequireWrite(ctx, file.Table, found.Key); err != nil {
		return holder, Attachment{}, err
	}
	return holder, found, nil
}

// admit holds one more file of size to row's bounds, under the row's
// lock: the declaration's media types and bounds.
func (a *Attachments) admit(ctx context.Context, h Host, holder AttachmentsHolder, row RowRef, kind string, size int64) error {
	if !mediaTypeAllowed(holder.MediaTypes, kind) {
		return refuse(CodeMediaType, map[string]any{"mediaType": kind, "allowed": holder.MediaTypes}, "%s holds files of %s, and not %s", row.Table, strings.Join(holder.MediaTypes, ", "), kind)
	}
	if size > holder.MaxFileBytes {
		return refuse(CodeTooLarge, map[string]any{"size": size, "max": holder.MaxFileBytes}, "a file of %s is at most %d bytes, and this one is %d", row.Table, holder.MaxFileBytes, size)
	}
	key, err := dbKey(holder.UUID, row.Key)
	if err != nil {
		return err
	}
	if err := lock(ctx, h, fmt.Sprintf("attachments:%s:%s", holder.Table, key)); err != nil {
		return err
	}
	tenantID, filterTenant, err := requireTenant(ctx, h, holder.TenantScoped, true)
	if err != nil {
		return err
	}
	w := wordsOf(h)
	heldSQL := fmt.Sprintf(`SELECT %s AS files, %s AS bytes FROM %s WHERE %s = $1 AND ("state" IN ('ready', 'processing') OR "expires_at" > %s)`, w.int("count(*)"), w.AsText(`COALESCE(sum("size"), 0)`), holder.Table, holder.Row, w.Now())
	heldArgs := []any{key}
	if filterTenant {
		heldSQL += fmt.Sprintf(` AND %s = $2`, holder.tenantCol())
		heldArgs = append(heldArgs, tenantID)
	}
	held, err := h.Query(ctx, heldSQL, heldArgs...)
	if err != nil {
		return err
	}
	files, bytes := integer(held[0], "files"), integer(held[0], "bytes")
	if files+1 > int64(holder.MaxFiles) {
		return refuse(CodeRowFull, map[string]any{"files": files, "max": holder.MaxFiles}, "%s %s holds %d files, the most a row may", row.Table, row.Key, files)
	}
	if bytes+size > holder.MaxRowBytes {
		return refuse(CodeRowFull, map[string]any{"bytes": bytes, "size": size, "max": holder.MaxRowBytes}, "%s %s's files hold %d bytes, and %d more would pass its %d", row.Table, row.Key, bytes, size, holder.MaxRowBytes)
	}
	return nil
}

func expiry(seconds int) (time.Duration, error) {
	if seconds == 0 {
		seconds = defaultUploadSeconds
	}
	if seconds < 1 || seconds > maxUploadSeconds {
		return 0, refuse(CodeInvalid, nil, "an upload's URL lives 1 to %d seconds, not %d", maxUploadSeconds, seconds)
	}
	return time.Duration(seconds) * time.Second, nil
}

// Begin starts an upload of a file to in.To: a pending file, held to the
// declaration's bounds with the row's other files and uploads, and a URL
// the browser PUTs the bytes to, which expires after expiresInSeconds (an
// hour when 0).
func (a *Attachments) Begin(ctx context.Context, in BeginInput, bucket Bucket, expiresInSeconds int) (Begun, error) {
	if a == nil {
		return Begun{}, ErrNoDatabase
	}
	if err := refuseLink(ctx, a.host); err != nil {
		return Begun{}, err
	}
	if a.writeGuard != nil {
		var out Begun
		err := a.writeGuard(ctx, in.To.Table, in.To.Key, "attachments.beginUpload", func(gctx context.Context) error {
			var innerErr error
			out, innerErr = a.beginUnwrapped(gctx, in, bucket, expiresInSeconds)
			return innerErr
		})
		return out, err
	}
	return a.beginUnwrapped(ctx, in, bucket, expiresInSeconds)
}

func (a *Attachments) beginUnwrapped(ctx context.Context, in BeginInput, bucket Bucket, expiresInSeconds int) (Begun, error) {
	holder, err := a.holderOf(in.To.Table)
	if err != nil {
		return Begun{}, err
	}
	if err := checkName(in.Name); err != nil {
		return Begun{}, err
	}
	if !mediaType.MatchString(in.MediaType) {
		return Begun{}, refuse(CodeInvalid, nil, "a file's media type is type/subtype in lower case with no parameters, not %q", in.MediaType)
	}
	if in.Size < 0 {
		return Begun{}, refuse(CodeInvalid, nil, "a file's size is a whole number of bytes, not %d", in.Size)
	}
	if !sha256Hex.MatchString(in.SHA256) {
		return Begun{}, refuse(CodeInvalid, nil, "a file's sha256 is the SHA-256 of its bytes, 64 lowercase hex digits")
	}
	lives, err := expiry(expiresInSeconds)
	if err != nil {
		return Begun{}, err
	}
	rowKey, err := dbKey(holder.UUID, in.To.Key)
	if err != nil {
		return Begun{}, err
	}
	cb, isContent := bucket.(ContentBucket)
	objectKey := "attachments/" + newUUID()
	if isContent {
		objectKey, err = cb.ContentObjectName(in.SHA256)
		if err != nil {
			return Begun{}, refuse(CodeInvalid, nil, "%s", err.Error())
		}
	}
	expiresAt := a.now().Add(lives)
	var created Attachment
	ready := false
	err = a.host.Transaction(ctx, func(h Host) error {
		tenantID, scoped, err := requireTenant(ctx, h, holder.TenantScoped, false)
		if err != nil {
			return err
		}
		if err := mustWrite(ctx, h, in.To); err != nil {
			return err
		}
		if err := a.admit(ctx, h, holder, in.To, in.MediaType, in.Size); err != nil {
			return err
		}
		var caption any
		if in.Caption != nil {
			caption = *in.Caption
		}
		needsMediaPipeline := (holder.Sanitize != nil && holder.Sanitize.StripExif) || (holder.Derivatives != nil && (holder.Derivatives.Blurhash || len(holder.Derivatives.Thumbnails) > 0))
		if isContent && !needsMediaPipeline {
			if err := lock(ctx, h, "attachment-object:"+objectKey); err != nil {
				return err
			}
			has, err := cb.Has(ctx, in.SHA256)
			if err != nil {
				return err
			}
			if has {
				size, held, err := cb.Head(ctx, objectKey)
				if err != nil {
					return err
				}
				if held && size == in.Size {
					var rows []Row
					if scoped {
						rows, err = h.Query(ctx, fmt.Sprintf(`INSERT INTO %s (%s, %s, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "expires_at", "extraction")
             VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'ready', $9, NULL, 'pending') RETURNING %s`, holder.Table, holder.tenantCol(), holder.Row, columnsOf(wordsOf(h), holder)),
							tenantID, rowKey, in.Name, in.MediaType, in.Size, in.SHA256, objectKey, caption, userArg(ctx, h))
					} else {
						rows, err = h.Query(ctx, fmt.Sprintf(`INSERT INTO %s (%s, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "expires_at", "extraction")
             VALUES ($1, $2, $3, $4, $5, $6, $7, 'ready', $8, NULL, 'pending') RETURNING %s`, holder.Table, holder.Row, columnsOf(wordsOf(h), holder)),
							rowKey, in.Name, in.MediaType, in.Size, in.SHA256, objectKey, caption, userArg(ctx, h))
					}
					if err != nil {
						return err
					}
					created = attachmentOf(in.To.Table, holder, rows[0])
					ready = true
					return nil
				}
			}
		}
		var rows []Row
		if scoped {
			rows, err = h.Query(ctx, fmt.Sprintf(`INSERT INTO %s (%s, %s, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "expires_at")
             VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'pending', $9, $10) RETURNING %s`, holder.Table, holder.tenantCol(), holder.Row, columnsOf(wordsOf(h), holder)),
				tenantID, rowKey, in.Name, in.MediaType, in.Size, in.SHA256, objectKey, caption, userArg(ctx, h), expiresAt)
		} else {
			rows, err = h.Query(ctx, fmt.Sprintf(`INSERT INTO %s (%s, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "expires_at")
             VALUES ($1, $2, $3, $4, $5, $6, $7, 'pending', $8, $9) RETURNING %s`, holder.Table, holder.Row, columnsOf(wordsOf(h), holder)),
				rowKey, in.Name, in.MediaType, in.Size, in.SHA256, objectKey, caption, userArg(ctx, h), expiresAt)
		}
		if err != nil {
			return err
		}
		// An upload never completed is released once its URL has expired.
		if holder.ReleasedTenantScoped {
			relTenantID := tenantID
			if relTenantID == "" {
				var err error
				relTenantID, _, err = requireTenant(ctx, h, true, false)
				if err != nil {
					return err
				}
			}
			if _, err := h.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (%s, "object_key", "content_hash", "reason", "due_at") VALUES ($1, $2, $3, 'expired', $4)`, holder.Released, sqldialect.TenantColumn(holder.TenantColumn)), relTenantID, objectKey, in.SHA256, expiresAt.Add(releaseGraceSeconds*time.Second)); err != nil {
				return err
			}
		} else {
			if _, err := h.Exec(ctx, fmt.Sprintf(`INSERT INTO %s ("object_key", "content_hash", "reason", "due_at") VALUES ($1, $2, 'expired', $3)`, holder.Released), objectKey, in.SHA256, expiresAt.Add(releaseGraceSeconds*time.Second)); err != nil {
				return err
			}
		}
		created = attachmentOf(in.To.Table, holder, rows[0])
		return nil
	})
	if err != nil {
		return Begun{}, err
	}
	if ready {
		return Begun{Attachment: created}, nil
	}
	url, err := bucket.SignedURL(ctx, objectKey, "PUT", lives, in.MediaType)
	if err != nil {
		return Begun{}, err
	}
	return Begun{Attachment: created, Upload: &Upload{URL: url, Method: "PUT", Headers: map[string]string{"content-type": in.MediaType}, ExpiresAt: expiresAt}}, nil
}

// hashAndCapture reads body, hashing SHA-256 up to limit+1 bytes while
// capturing up to captureBytes leading bytes for magic-byte verification,
// header dimension checks, or inline sanitization (#933).
func hashAndCapture(body io.Reader, limit, captureBytes int64) (string, int64, []byte, error) {
	sum := sha256.New()
	var head []byte
	buf := make([]byte, 32*1024)
	var total int64
	for {
		n, err := body.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > limit {
				return "", total, head, nil
			}
			chunk := buf[:n]
			_, _ = sum.Write(chunk)
			if captureBytes > 0 && int64(len(head)) < captureBytes {
				need := int(captureBytes - int64(len(head)))
				if n < need {
					need = n
				}
				head = append(head, chunk[:need]...)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", total, head, err
		}
	}
	return hex.EncodeToString(sum.Sum(nil)), total, head, nil
}

func liveObjectCountSQL(w sqlWords, table string) string {
	return fmt.Sprintf(`SELECT %s AS n FROM %s WHERE "object_key" = $1 AND "state" <> 'failed'`, w.int("count(*)"), table)
}

// ObjectRefs counts uploads and files that still need objectKey across all
// holders. A failed upload keeps its key for diagnostics but needs no bytes.
func (a *Attachments) ObjectRefs(ctx context.Context, objectKey string) (int64, error) {
	if a == nil {
		return 0, ErrNoDatabase
	}
	var held int64
	w := wordsOf(a.host)
	for _, table := range slices.Sorted(maps.Keys(a.def.Holders)) {
		holder := a.def.Holders[table]
		rows, err := a.host.Query(ctx, liveObjectCountSQL(w, holder.Table), objectKey)
		if err != nil {
			return 0, err
		}
		if len(rows) == 0 || rows[0]["n"] == nil {
			return 0, errors.New("rowrefs: missing attachment object count")
		}
		held += integer(rows[0], "n")
	}
	return held, nil
}

func (a *Attachments) deleteIfUnreferenced(ctx context.Context, b Bucket, objectKey string) {
	if held, err := a.ObjectRefs(ctx, objectKey); err == nil && held == 0 {
		_ = b.Delete(ctx, objectKey)
	}
}

// Complete checks an upload's bytes against the size, SHA-256, magic bytes,
// and pixel caps (#933), and makes the file ready or stages it as processing.
func (a *Attachments) Complete(ctx context.Context, ref FileRef, bucket Bucket) (Attachment, error) {
	return a.CompleteWithOptions(ctx, ref, bucket, CompleteOptions{})
}

// CompleteWithOptions runs upload completion with optional inline
// sanitization and derivative generation callbacks (#933).
func (a *Attachments) CompleteWithOptions(ctx context.Context, ref FileRef, bucket Bucket, opts CompleteOptions) (Attachment, error) {
	if a == nil {
		return Attachment{}, ErrNoDatabase
	}
	if err := refuseLink(ctx, a.host); err != nil {
		return Attachment{}, err
	}
	if a.writeGuard != nil {
		var out Attachment
		err := a.writeGuard(ctx, ref.Table, ref.ID, "attachments.completeUpload", func(gctx context.Context) error {
			var innerErr error
			out, innerErr = a.completeUnwrapped(gctx, ref, bucket, opts)
			return innerErr
		})
		return out, err
	}
	return a.completeUnwrapped(ctx, ref, bucket, opts)
}

func (a *Attachments) completeUnwrapped(ctx context.Context, ref FileRef, bucket Bucket, opts CompleteOptions) (Attachment, error) {
	holder, file, err := a.readToWrite(ctx, a.host, ref, "")
	if err != nil {
		return Attachment{}, err
	}
	if file.State != StatePending {
		return Attachment{}, refuse(CodeNotPending, map[string]any{"state": file.State}, "file %s is %s, not an upload under way", ref.ID, file.State)
	}
	if file.ExpiresAt == nil || !file.ExpiresAt.After(a.now()) {
		at := ""
		if file.ExpiresAt != nil {
			at = file.ExpiresAt.UTC().Format(time.RFC3339)
		}
		return Attachment{}, refuse(CodeExpired, nil, "the upload of file %s expired at %s", ref.ID, at)
	}
	body, err := bucket.Open(ctx, file.ObjectKey)
	if err != nil {
		if errors.Is(err, ErrObjectNotFound) {
			return Attachment{}, refuse(CodeNotUploaded, nil, "the bucket holds no bytes of file %s yet", ref.ID)
		}
		return Attachment{}, err
	}
	needsSanitize := holder.Sanitize != nil && holder.Sanitize.StripExif
	needsDerivatives := holder.Derivatives != nil && (holder.Derivatives.Blurhash || len(holder.Derivatives.Thumbnails) > 0)
	inlineMax := opts.InlineSanitizeMaxBytes
	if inlineMax <= 0 {
		inlineMax = defaultInlineSanitizeMaxBytes
	}
	hasQueue := holder.Derivatives != nil && holder.Derivatives.Queue != ""
	hasInlineCallbacks := (!needsSanitize || opts.Sanitize != nil) &&
		(holder.Derivatives == nil || !holder.Derivatives.Blurhash || opts.Inspect != nil || opts.Sanitize != nil) &&
		(holder.Derivatives == nil || len(holder.Derivatives.Thumbnails) == 0 || opts.Thumbnail != nil)
	putter, canPut := bucket.(PutBucket)
	canInline := (needsSanitize || needsDerivatives) && !hasQueue && hasInlineCallbacks && (!needsSanitize && (holder.Derivatives == nil || len(holder.Derivatives.Thumbnails) == 0) || canPut) && file.Size <= inlineMax
	var capture int64
	if canInline {
		capture = file.Size
	} else if holder.VerifyMagicBytes || holder.Sanitize != nil || holder.MediaColumns {
		capture = SniffHeaderBytes
	}
	hash, size, head, err := hashAndCapture(body, file.Size, capture)
	_ = body.Close()
	if err != nil {
		return Attachment{}, err
	}
	id := UUIDToDB(file.ID)
	tenantID, filterTenant, err := requireTenant(ctx, a.host, holder.TenantScoped, true)
	if err != nil {
		return Attachment{}, err
	}
	// scopeToTenant appends the holder's tenant filter to a statement over
	// this file's row when the holder is tenant scoped (#923).
	scopeToTenant := func(sql string, args []any) (string, []any) {
		if !filterTenant {
			return sql, args
		}
		args = append(args, tenantID)
		return sql + fmt.Sprintf(` AND %s = $%d`, holder.tenantCol(), len(args)), args
	}
	if size != file.Size || hash != file.ContentHash {
		delSQL := fmt.Sprintf(`DELETE FROM %s WHERE id = $1 AND "state" = 'pending'`, holder.Table)
		delArgs := []any{id}
		if filterTenant {
			delSQL += fmt.Sprintf(` AND %s = $2`, holder.tenantCol())
			delArgs = append(delArgs, tenantID)
		}
		if _, err := a.host.Exec(ctx, delSQL, delArgs...); err != nil {
			return Attachment{}, err
		}
		uploaded := any(hash)
		if size > file.Size {
			uploaded = nil
		}
		return Attachment{}, refuse(CodeMismatch, map[string]any{
			"size":   map[string]any{"declared": file.Size, "uploaded": size},
			"sha256": map[string]any{"declared": file.ContentHash, "uploaded": uploaded},
		}, "the bytes uploaded for file %s are not the ones its upload declared", ref.ID)
	}

	// 1. Magic-byte verification (#933).
	var sniffed *string
	if holder.VerifyMagicBytes || holder.Sanitize != nil || holder.MediaColumns {
		s := SniffMediaType(head)
		sniffed = &s
	}
	if holder.VerifyMagicBytes && sniffed != nil {
		compatible := IsSniffedMediaTypeCompatible(file.MediaType, *sniffed, holder.MediaTypes)
		rejectSVG := holder.Sanitize == nil || holder.Sanitize.RejectSvgScripts
		svgBlocked := (file.MediaType == "image/svg+xml" || *sniffed == "image/svg+xml") && rejectSVG && HasSVGActiveContent(head)
		if !compatible || svgBlocked {
			delSQL, delArgs := scopeToTenant(fmt.Sprintf(`DELETE FROM %s WHERE id = $1 AND "state" = 'pending'`, holder.Table), []any{id})
			if _, err := a.host.Exec(ctx, delSQL, delArgs...); err != nil {
				return Attachment{}, err
			}
			a.deleteIfUnreferenced(ctx, bucket, file.ObjectKey)
			details := map[string]any{"declared": file.MediaType, "sniffed": *sniffed}
			if len(holder.MediaTypes) > 0 {
				details["allowed"] = holder.MediaTypes
			}
			if svgBlocked {
				details["reason"] = "svg_script_rejected"
				return Attachment{}, refuse(CodeMediaTypeMismatch, details, "SVG upload for file %s contains active script content and was rejected", ref.ID)
			}
			return Attachment{}, refuse(CodeMediaTypeMismatch, details, "uploaded bytes for file %s sniffed as %s, which does not match declared %s", ref.ID, *sniffed, file.MediaType)
		}
	}

	// 2. Pre-decode header-only decompression-bomb check (#933).
	var widthArg, heightArg any
	if dims, ok := ReadImageDimensions(head); ok {
		widthArg = int64(dims.Width)
		heightArg = int64(dims.Height)
		var maxPixels int64
		if holder.Sanitize != nil {
			maxPixels = holder.Sanitize.MaxImagePixels
			if maxPixels == 0 {
				maxPixels = DefaultMaxImagePixels
			}
		}
		if maxPixels > 0 && int64(dims.Width)*int64(dims.Height) > maxPixels {
			delSQL, delArgs := scopeToTenant(fmt.Sprintf(`DELETE FROM %s WHERE id = $1 AND "state" = 'pending'`, holder.Table), []any{id})
			if _, err := a.host.Exec(ctx, delSQL, delArgs...); err != nil {
				return Attachment{}, err
			}
			a.deleteIfUnreferenced(ctx, bucket, file.ObjectKey)
			return Attachment{}, refuse(CodeImageTooLarge, map[string]any{
				"width":          dims.Width,
				"height":         dims.Height,
				"pixels":         int64(dims.Width) * int64(dims.Height),
				"maxImagePixels": maxPixels,
			}, "image dimensions %dx%d exceed maxImagePixels limit of %d", dims.Width, dims.Height, maxPixels)
		}
	}

	w := wordsOf(a.host)
	finalObjectKey := file.ObjectKey
	finalMediaType := file.MediaType
	finalSize := file.Size
	finalHash := file.ContentHash
	var blurhashArg any
	sanitized := false
	var derivativesArg any
	var replacedObjectKey string

	if needsSanitize || needsDerivatives {
		if canInline {
			working := head
			if needsSanitize && opts.Sanitize != nil {
				maxPixels := DefaultMaxImagePixels
				if holder.Sanitize != nil && holder.Sanitize.MaxImagePixels > 0 {
					maxPixels = holder.Sanitize.MaxImagePixels
				}
				res, err := opts.Sanitize(ctx, finalMediaType, working, maxPixels)
				if err != nil {
					return Attachment{}, err
				}
				if res != nil {
					newKey := "attachments/" + newUUID()
					if cb, ok := bucket.(ContentBucket); ok {
						if ck, err := cb.ContentObjectName(res.SHA256); err == nil {
							newKey = ck
						}
					}
					if err := putter.Put(ctx, newKey, res.Bytes, res.MediaType); err != nil {
						return Attachment{}, err
					}
					oldKey := finalObjectKey
					finalObjectKey = newKey
					finalMediaType = res.MediaType
					finalSize = int64(len(res.Bytes))
					finalHash = res.SHA256
					working = res.Bytes
					sanitized = true
					if res.Width > 0 {
						widthArg = res.Width
					}
					if res.Height > 0 {
						heightArg = res.Height
					}
					if res.Blurhash != "" {
						blurhashArg = res.Blurhash
					}
					if oldKey != newKey {
						replacedObjectKey = oldKey
					}
				}
			}
			if holder.Derivatives != nil && holder.Derivatives.Blurhash && blurhashArg == nil && opts.Inspect != nil {
				iw, ih, bh, err := opts.Inspect(ctx, finalMediaType, working, true)
				if err != nil {
					return Attachment{}, err
				}
				if iw > 0 {
					widthArg = iw
				}
				if ih > 0 {
					heightArg = ih
				}
				if bh != "" {
					blurhashArg = bh
				}
			}
			if holder.Derivatives != nil && len(holder.Derivatives.Thumbnails) > 0 && opts.Thumbnail != nil {
				made := map[string]AttachmentDerivative{}
				for _, thumb := range holder.Derivatives.Thumbnails {
					tr, err := opts.Thumbnail(ctx, finalMediaType, working, thumb)
					if err != nil {
						return Attachment{}, err
					}
					if tr != nil {
						key := DerivativeObjectOf(finalObjectKey, thumb.Name, thumb.Format)
						if err := putter.Put(ctx, key, tr.Bytes, tr.MediaType); err != nil {
							return Attachment{}, err
						}
						made[thumb.Name] = AttachmentDerivative{
							Key:       key,
							Width:     tr.Width,
							Height:    tr.Height,
							MediaType: tr.MediaType,
							Size:      int64(len(tr.Bytes)),
						}
					}
				}
				if len(made) > 0 {
					rawJSON, _ := json.Marshal(made)
					derivativesArg = string(rawJSON)
				}
			}
		} else {
			// Stage into processing state so raw unsanitized bytes are never downloadable.
			var rows []Row
			if holder.MediaColumns {
				var sniffArg any
				if sniffed != nil {
					sniffArg = *sniffed
				}
				updSQL, updArgs := scopeToTenant(fmt.Sprintf(`UPDATE %s SET "state" = 'processing', "expires_at" = NULL, "uploaded_at" = %s, "sniffed_media_type" = $2, "width" = $3, "height" = $4 WHERE id = $1 AND "state" = 'pending'`, holder.Table, w.Now()), []any{id, sniffArg, widthArg, heightArg})
				rows, err = a.host.Query(ctx, updSQL+fmt.Sprintf(` RETURNING %s`, columnsOf(w, holder)), updArgs...)
			} else {
				updSQL, updArgs := scopeToTenant(fmt.Sprintf(`UPDATE %s SET "state" = 'processing', "expires_at" = NULL, "uploaded_at" = %s WHERE id = $1 AND "state" = 'pending'`, holder.Table, w.Now()), []any{id})
				rows, err = a.host.Query(ctx, updSQL+fmt.Sprintf(` RETURNING %s`, columnsOf(w, holder)), updArgs...)
			}
			if err != nil {
				return Attachment{}, err
			}
			if len(rows) == 0 {
				return Attachment{}, refuse(CodeNotPending, nil, "file %s is no longer an upload under way", ref.ID)
			}
			if holder.Derivatives != nil && holder.Derivatives.Queue != "" {
				if _, err := a.host.Exec(ctx, fmt.Sprintf(`INSERT INTO %s ("table_name", "attachment_id", "object_key", "media_type") VALUES ($1, $2, $3, $4)`, holder.Derivatives.Queue), ref.Table, file.ID, file.ObjectKey, file.MediaType); err != nil {
					return Attachment{}, err
				}
				wakeSearch(a.host, holder.Derivatives.QueueName)
			}
			return attachmentOf(ref.Table, holder, rows[0]), nil
		}
	}

	var rows []Row
	if holder.MediaColumns {
		var sniffArg any
		if sniffed != nil {
			sniffArg = *sniffed
		}
		var sanArg any = sanitized
		if w.Dialect == sqldialect.SQLite {
			if sanitized {
				sanArg = 1
			} else {
				sanArg = 0
			}
		}
		updSQL, updArgs := scopeToTenant(fmt.Sprintf(`UPDATE %s SET "state" = 'ready', "expires_at" = NULL, "uploaded_at" = %s, "extraction" = 'pending', "object_key" = $2, "media_type" = $3, "size" = $4, "content_hash" = $5, "sniffed_media_type" = $6, "width" = $7, "height" = $8, "blurhash" = $9, "sanitized" = $10, "derivatives" = $11 WHERE id = $1 AND "state" = 'pending'`, holder.Table, w.Now()),
			[]any{id, finalObjectKey, finalMediaType, finalSize, finalHash, sniffArg, widthArg, heightArg, blurhashArg, sanArg, derivativesArg})
		rows, err = a.host.Query(ctx, updSQL+fmt.Sprintf(` RETURNING %s`, columnsOf(w, holder)), updArgs...)
	} else {
		updSQL, updArgs := scopeToTenant(fmt.Sprintf(`UPDATE %s SET "state" = 'ready', "expires_at" = NULL, "uploaded_at" = %s, "extraction" = 'pending' WHERE id = $1 AND "state" = 'pending'`, holder.Table, w.Now()), []any{id})
		rows, err = a.host.Query(ctx, updSQL+fmt.Sprintf(` RETURNING %s`, columnsOf(w, holder)), updArgs...)
	}
	if err != nil {
		return Attachment{}, err
	}
	if len(rows) == 0 {
		return Attachment{}, refuse(CodeNotPending, nil, "file %s is no longer an upload under way", ref.ID)
	}
	if replacedObjectKey != "" {
		a.deleteIfUnreferenced(ctx, bucket, replacedObjectKey)
	}
	wakeSearch(a.host, holder.SearchQueue)
	return attachmentOf(ref.Table, holder, rows[0]), nil
}

// FinishProcessing transitions a processing attachment to ready or failed
// after async sanitization and derivative generation (#933).
func (a *Attachments) FinishProcessing(ctx context.Context, in FinishProcessingInput) (Attachment, error) {
	if a == nil {
		return Attachment{}, ErrNoDatabase
	}
	if err := refuseLink(ctx, a.host); err != nil {
		return Attachment{}, err
	}
	holder, err := a.holderOf(in.Table)
	if err != nil {
		return Attachment{}, err
	}
	id := UUIDToDB(in.ID)
	if id == "" {
		return Attachment{}, a.host.NotFound(fmt.Sprintf("%s holds no processing file %s", in.Table, in.ID))
	}
	w := wordsOf(a.host)
	sets := []string{`"state" = $2`}
	args := []any{id, in.State}
	if in.State == StateReady {
		sets = append(sets, `"extraction" = 'pending'`)
	}
	push := func(col string, val any) {
		args = append(args, val)
		sets = append(sets, fmt.Sprintf(`%s = $%d`, col, len(args)))
	}
	if in.ObjectKey != nil {
		push(`"object_key"`, *in.ObjectKey)
	}
	if in.MediaType != nil {
		push(`"media_type"`, *in.MediaType)
	}
	if in.Size != nil {
		push(`"size"`, *in.Size)
	}
	if in.ContentHash != nil {
		push(`"content_hash"`, *in.ContentHash)
	}
	if holder.MediaColumns {
		if in.SniffedMediaType != nil {
			push(`"sniffed_media_type"`, *in.SniffedMediaType)
		}
		if in.Width != nil {
			push(`"width"`, *in.Width)
		}
		if in.Height != nil {
			push(`"height"`, *in.Height)
		}
		if in.Blurhash != nil {
			push(`"blurhash"`, *in.Blurhash)
		}
		if in.Sanitized != nil {
			var v any = *in.Sanitized
			if w.Dialect == sqldialect.SQLite {
				if *in.Sanitized {
					v = 1
				} else {
					v = 0
				}
			}
			push(`"sanitized"`, v)
		}
		if len(in.Derivatives) > 0 {
			rawJSON, _ := json.Marshal(in.Derivatives)
			push(`"derivatives"`, string(rawJSON))
		}
	}
	rows, err := a.host.Query(ctx, fmt.Sprintf(`UPDATE %s SET %s WHERE id = $1 AND "state" = 'processing' RETURNING %s`, holder.Table, strings.Join(sets, ", "), columnsOf(w, holder)), args...)
	if err != nil {
		return Attachment{}, err
	}
	if len(rows) == 0 {
		return Attachment{}, a.host.NotFound(fmt.Sprintf("%s holds no processing file %s", in.Table, in.ID))
	}
	if in.State == StateReady {
		wakeSearch(a.host, holder.SearchQueue)
	}
	return attachmentOf(in.Table, holder, rows[0]), nil
}

// List is the ready files of row, oldest first.
func (a *Attachments) List(ctx context.Context, row RowRef) ([]Attachment, error) {
	if a == nil {
		return nil, ErrNoDatabase
	}
	holder, err := a.holderOf(row.Table)
	if err != nil {
		return nil, err
	}
	key, err := dbKey(holder.UUID, row.Key)
	if err != nil {
		return nil, err
	}
	tenantID, filterTenant, err := requireTenant(ctx, a.host, holder.TenantScoped, true)
	if err != nil {
		return nil, err
	}
	if err := mustSee(ctx, a.host, row); err != nil {
		return nil, err
	}
	listSQL := fmt.Sprintf(`SELECT %s FROM %s WHERE %s = $1 AND "state" = 'ready'`, columnsOf(wordsOf(a.host), holder), holder.Table, holder.Row)
	listArgs := []any{key}
	if filterTenant {
		listSQL += fmt.Sprintf(` AND %s = $2`, holder.tenantCol())
		listArgs = append(listArgs, tenantID)
	}
	listSQL += ` ORDER BY "uploaded_at", id`
	rows, err := a.host.Query(ctx, listSQL, listArgs...)
	if err != nil {
		return nil, err
	}
	out := make([]Attachment, len(rows))
	for i, one := range rows {
		out[i] = attachmentOf(row.Table, holder, one)
	}
	return out, nil
}

// Get is one file of a table's row.
func (a *Attachments) Get(ctx context.Context, ref FileRef) (Attachment, error) {
	if a == nil {
		return Attachment{}, ErrNoDatabase
	}
	_, file, err := a.read(ctx, a.host, ref, "")
	return file, err
}

// Download is a URL that downloads the file's bytes until it expires
// (after expiresInSeconds, an hour when 0), and the file, whose preview
// this first view asks: most files are never viewed, so none is made at
// upload (D154).
func (a *Attachments) Download(ctx context.Context, ref FileRef, bucket Bucket, expiresInSeconds int) (Download, error) {
	return a.DownloadVariant(ctx, ref, bucket, "", expiresInSeconds)
}

// DownloadVariant signs a download URL for either the original file (when
// variant is empty) or a named derivative variant such as "thumb" or
// "preview" (#933). Downloads of processing attachments are refused with
// CodeAttachmentProcessing (HTTP 409).
func (a *Attachments) DownloadVariant(ctx context.Context, ref FileRef, bucket Bucket, variant string, expiresInSeconds int) (Download, error) {
	if a == nil {
		return Download{}, ErrNoDatabase
	}
	holder, file, err := a.read(ctx, a.host, ref, "")
	if err != nil {
		return Download{}, err
	}
	if file.State == StateProcessing {
		return Download{}, refuse(CodeAttachmentProcessing, map[string]any{"state": file.State}, "file %s is still being processed and cannot be downloaded yet", ref.ID)
	}
	if file.State != StateReady {
		return Download{}, refuse(CodeNotReady, map[string]any{"state": file.State}, "file %s is still being uploaded", ref.ID)
	}
	lives, err := expiry(expiresInSeconds)
	if err != nil {
		return Download{}, err
	}
	targetKey := file.ObjectKey
	signedVariant := ""
	if variant != "" {
		if deriv, ok := file.Derivatives[variant]; ok {
			targetKey = deriv.Key
			signedVariant = variant
		} else if variant == "preview" && file.PreviewObject != nil && *file.PreviewObject != "" {
			targetKey = *file.PreviewObject
			signedVariant = variant
		} else {
			return Download{}, a.host.NotFound(fmt.Sprintf("file %s has no variant %s", ref.ID, variant))
		}
	}
	url, err := bucket.SignedURL(ctx, targetKey, "GET", lives, "")
	if err != nil {
		return Download{}, err
	}
	viewed := file
	if file.Preview == ProcessingNone {
		tenantID, filterTenant, err := requireTenant(ctx, a.host, holder.TenantScoped, true)
		if err != nil {
			return Download{}, err
		}
		updSQL := fmt.Sprintf(`UPDATE %s SET "preview" = 'pending' WHERE id = $1 AND "preview" = 'none'`, holder.Table)
		updArgs := []any{UUIDToDB(file.ID)}
		if filterTenant {
			updSQL += fmt.Sprintf(` AND %s = $2`, holder.tenantCol())
			updArgs = append(updArgs, tenantID)
		}
		updSQL += fmt.Sprintf(` RETURNING %s`, columnsOf(wordsOf(a.host), holder))
		rows, err := a.host.Query(ctx, updSQL, updArgs...)
		if err != nil {
			return Download{}, err
		}
		if len(rows) > 0 {
			viewed = attachmentOf(ref.Table, holder, rows[0])
		}
	}
	return Download{URL: url, ExpiresAt: a.now().Add(lives), Attachment: viewed, Variant: signedVariant}, nil
}

// Caption sets the file's caption, or clears it with nil.
func (a *Attachments) Caption(ctx context.Context, ref FileRef, caption *string) (Attachment, error) {
	if a == nil {
		return Attachment{}, ErrNoDatabase
	}
	if err := refuseLink(ctx, a.host); err != nil {
		return Attachment{}, err
	}
	if caption != nil && utf8.RuneCountInString(*caption) > 2000 {
		return Attachment{}, refuse(CodeInvalid, nil, "a caption is a string of at most 2000 characters, or null")
	}
	holder, file, err := a.readToWrite(ctx, a.host, ref, "")
	if err != nil {
		return Attachment{}, err
	}
	var value any
	if caption != nil {
		value = *caption
	}
	tenantID, filterTenant, err := requireTenant(ctx, a.host, holder.TenantScoped, true)
	if err != nil {
		return Attachment{}, err
	}
	updSQL := fmt.Sprintf(`UPDATE %s SET "caption" = $2 WHERE id = $1`, holder.Table)
	updArgs := []any{UUIDToDB(file.ID), value}
	if filterTenant {
		updSQL += fmt.Sprintf(` AND %s = $3`, holder.tenantCol())
		updArgs = append(updArgs, tenantID)
	}
	updSQL += fmt.Sprintf(` RETURNING %s`, columnsOf(wordsOf(a.host), holder))
	rows, err := a.host.Query(ctx, updSQL, updArgs...)
	if err != nil {
		return Attachment{}, err
	}
	return attachmentOf(ref.Table, holder, rows[0]), nil
}

// Detach removes the file from its row; its object is released once no
// file names it.
func (a *Attachments) Detach(ctx context.Context, ref FileRef) error {
	if a == nil {
		return ErrNoDatabase
	}
	if err := refuseLink(ctx, a.host); err != nil {
		return err
	}
	holder, file, err := a.readToWrite(ctx, a.host, ref, "")
	if err != nil {
		return err
	}
	tenantID, filterTenant, err := requireTenant(ctx, a.host, holder.TenantScoped, true)
	if err != nil {
		return err
	}
	delSQL := fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, holder.Table)
	delArgs := []any{UUIDToDB(file.ID)}
	if filterTenant {
		delSQL += fmt.Sprintf(` AND %s = $2`, holder.tenantCol())
		delArgs = append(delArgs, tenantID)
	}
	removed, err := a.host.Exec(ctx, delSQL, delArgs...)
	if err == nil && removed > 0 {
		wakeSearch(a.host, holder.SearchQueue)
	}
	return err
}

// File files the file onto another row, which may be of another table,
// with no second upload: a copy that names the same object, or with Move
// the file itself, leaving its row. When the file's table keeps references
// that may point at To's table, its row then points at To, with Role
// (filed unless set), so To lists it in its backlinks.
func (a *Attachments) File(ctx context.Context, in FileInput) (Attachment, error) {
	if a == nil {
		return Attachment{}, ErrNoDatabase
	}
	if err := refuseLink(ctx, a.host); err != nil {
		return Attachment{}, err
	}
	if err := appRole(in.Role); err != nil {
		return Attachment{}, err
	}
	to, err := a.holderOf(in.To.Table)
	if err != nil {
		return Attachment{}, err
	}
	toKey, err := dbKey(to.UUID, in.To.Key)
	if err != nil {
		return Attachment{}, err
	}
	var out Attachment
	var fromQueue string
	err = a.host.Transaction(ctx, func(h Host) error {
		w := wordsOf(h)
		from, file, err := a.readToWrite(ctx, h, in.FileRef, w.forShare())
		if err != nil {
			return err
		}
		fromQueue = from.SearchQueue
		if file.State == StateProcessing {
			return refuse(CodeAttachmentProcessing, map[string]any{"state": file.State}, "file %s is still being processed", in.ID)
		}
		if file.State != StateReady {
			return refuse(CodeNotReady, nil, "file %s is still being uploaded", in.ID)
		}
		if err := mustWrite(ctx, h, in.To); err != nil {
			return err
		}
		if err := a.admit(ctx, h, to, in.To, file.MediaType, file.Size); err != nil {
			return err
		}
		if err := lock(ctx, h, "attachment-object:"+file.ObjectKey); err != nil {
			return err
		}
		filedFrom := fmt.Sprintf("%s:%s:%s", in.Table, file.Key, file.ID)
		id := UUIDToDB(file.ID)
		toTenantID, toScoped, err := requireTenant(ctx, h, to.TenantScoped, false)
		if err != nil {
			return err
		}
		fromTenantID, fromFilter, err := requireTenant(ctx, h, from.TenantScoped, true)
		if err != nil {
			return err
		}
		mediaCols := ""
		if from.MediaColumns && to.MediaColumns {
			mediaCols = `, "sniffed_media_type", "width", "height", "blurhash", "sanitized", "derivatives"`
		}
		var rows []Row
		if toScoped {
			insertArgs := []any{toTenantID, toKey, userArg(ctx, h), filedFrom, id}
			whereFrom := `id = $5`
			if fromFilter {
				insertArgs = append(insertArgs, fromTenantID)
				whereFrom += fmt.Sprintf(` AND %s = $6`, from.tenantCol())
			}
			rows, err = h.Query(ctx, fmt.Sprintf(`INSERT INTO %s (%s, %s, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "filed_from", "extraction", "extracted_text", "preview", "preview_object"%s)
             SELECT $1, $2, "name", "media_type", "size", "content_hash", "object_key", "caption", 'ready', $3, $4, "extraction", "extracted_text", "preview", "preview_object"%s FROM %s WHERE %s
             RETURNING %s`, to.Table, to.tenantCol(), to.Row, mediaCols, mediaCols, from.Table, whereFrom, columnsOf(w, to)), insertArgs...)
		} else {
			insertArgs := []any{toKey, userArg(ctx, h), filedFrom, id}
			whereFrom := `id = $4`
			if fromFilter {
				insertArgs = append(insertArgs, fromTenantID)
				whereFrom += fmt.Sprintf(` AND %s = $5`, from.tenantCol())
			}
			rows, err = h.Query(ctx, fmt.Sprintf(`INSERT INTO %s (%s, "name", "media_type", "size", "content_hash", "object_key", "caption", "state", "uploaded_by", "filed_from", "extraction", "extracted_text", "preview", "preview_object"%s)
             SELECT $1, "name", "media_type", "size", "content_hash", "object_key", "caption", 'ready', $2, $3, "extraction", "extracted_text", "preview", "preview_object"%s FROM %s WHERE %s
             RETURNING %s`, to.Table, to.Row, mediaCols, mediaCols, from.Table, whereFrom, columnsOf(w, to)), insertArgs...)
		}
		if err != nil {
			return err
		}
		if in.Move {
			delSQL := fmt.Sprintf(`DELETE FROM %s WHERE id = $1`, from.Table)
			delArgs := []any{id}
			if fromFilter {
				delSQL += fmt.Sprintf(` AND %s = $2`, from.tenantCol())
				delArgs = append(delArgs, fromTenantID)
			}
			if _, err := h.Exec(ctx, delSQL, delArgs...); err != nil {
				return err
			}
		}
		// The row the file was posted on points at the row it went to, so
		// that row lists it in its backlinks.
		if a.references != nil {
			holder, isHolder := a.references.Holders[in.Table]
			target, isTarget := a.references.Targets[in.To.Table]
			if isHolder && isTarget && (len(holder.Tables) == 0 || slices.Contains(holder.Tables, in.To.Table)) {
				targetKey, err := dbKey(target.UUID, in.To.Key)
				if err != nil {
					return err
				}
				targetTenantID, targetFilter, err := requireTenant(ctx, h, target.TenantScoped, true)
				if err != nil {
					return err
				}
				keySQL := fmt.Sprintf(`SELECT %s AS key FROM %s WHERE %s = $1`, w.AsText(target.Key), target.Table, target.Key)
				keyArgs := []any{targetKey}
				if targetFilter {
					keySQL += fmt.Sprintf(` AND %s = $2`, target.tenantCol())
					keyArgs = append(keyArgs, targetTenantID)
				}
				keys, err := h.Query(ctx, keySQL, keyArgs...)
				if err != nil {
					return err
				}
				var key any
				if len(keys) > 0 {
					key = text(keys[0], "key")
				}
				holderKey, err := dbKey(holder.UUID, file.Key)
				if err != nil {
					return err
				}
				role := in.Role
				if role == "" {
					role = "filed"
				}
				refTenantID, refScoped, err := requireTenant(ctx, h, holder.TenantScoped, false)
				if err != nil {
					return err
				}
				if refScoped {
					if _, err := h.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (%s, %s, "target_table", "target_key", "role", "added_by") VALUES ($1, $2, $3, $4, $5, $6)
             ON CONFLICT (%s, %s, "target_table", "target_key", "role") DO NOTHING`, holder.Table, holder.tenantCol(), holder.Row, holder.tenantCol(), holder.Row), refTenantID, holderKey, in.To.Table, key, role, userArg(ctx, h)); err != nil {
						return err
					}
				} else {
					if _, err := h.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (%s, "target_table", "target_key", "role", "added_by") VALUES ($1, $2, $3, $4, $5)
             ON CONFLICT (%s, "target_table", "target_key", "role") DO NOTHING`, holder.Table, holder.Row, holder.Row), holderKey, in.To.Table, key, role, userArg(ctx, h)); err != nil {
						return err
					}
				}
			}
		}
		out = attachmentOf(in.To.Table, to, rows[0])
		return nil
	})
	if err == nil {
		wakeSearch(a.host, to.SearchQueue)
		if in.Move && fromQueue != "" && fromQueue != to.SearchQueue {
			wakeSearch(a.host, fromQueue)
		}
	}
	return out, err
}

func boolValue(raw any) bool {
	switch v := raw.(type) {
	case bool:
		return v
	case int64:
		return v != 0
	case int:
		return v != 0
	case float64:
		return v != 0
	case string:
		return v == "true" || v == "1" || v == "t"
	default:
		return false
	}
}

// Release is a released message's work, which the released queue's
// worker calls: it deletes the object, and its preview's, once no file
// names it, and answers whether it did; uploads never completed are
// removed first.
func (a *Attachments) Release(ctx context.Context, objectKey string, bucket Bucket) (bool, error) {
	if a == nil {
		return false, ErrNoDatabase
	}
	if objectKey == "" {
		return false, refuse(CodeInvalid, nil, "a released message names its object")
	}
	deleted := false
	err := a.host.Transaction(ctx, func(h Host) error {
		if err := lock(ctx, h, "attachment-object:"+objectKey); err != nil {
			return err
		}
		var held int64
		for _, table := range slices.Sorted(maps.Keys(a.def.Holders)) {
			holder := a.def.Holders[table]
			tenantID, filterTenant, err := requireTenant(ctx, h, holder.TenantScoped, true)
			if err != nil {
				return err
			}
			// An upload never completed goes once its URL has expired.
			w := wordsOf(h)
			delSQL := fmt.Sprintf(`DELETE FROM %s WHERE "object_key" = $1 AND "state" = 'pending' AND "expires_at" <= %s`, holder.Table, w.Now())
			delArgs := []any{objectKey}
			if filterTenant {
				delSQL += fmt.Sprintf(` AND %s = $2`, holder.tenantCol())
				delArgs = append(delArgs, tenantID)
			}
			if _, err := h.Exec(ctx, delSQL, delArgs...); err != nil {
				return err
			}
			cntSQL := liveObjectCountSQL(w, holder.Table)
			cntArgs := []any{objectKey}
			if filterTenant {
				cntSQL += fmt.Sprintf(` AND %s = $2`, holder.tenantCol())
				cntArgs = append(cntArgs, tenantID)
			}
			rows, err := h.Query(ctx, cntSQL, cntArgs...)
			if err != nil {
				return err
			}
			held += integer(rows[0], "n")
		}
		if held > 0 {
			return nil
		}
		seen := map[string]bool{}
		targets := []string{objectKey, PreviewObjectOf(objectKey)}
		for _, table := range slices.Sorted(maps.Keys(a.def.Holders)) {
			holder := a.def.Holders[table]
			if holder.Derivatives != nil {
				for _, thumb := range holder.Derivatives.Thumbnails {
					targets = append(targets, DerivativeObjectOf(objectKey, thumb.Name, thumb.Format))
				}
			}
		}
		for _, name := range targets {
			if seen[name] {
				continue
			}
			seen[name] = true
			if err := bucket.Delete(ctx, name); err != nil && !errors.Is(err, ErrObjectNotFound) {
				return err
			}
		}
		deleted = true
		return nil
	})
	return deleted, err
}

// Pending is the objects whose extraction or preview (kind) a processor
// has yet to make, each once, oldest first, at most limit (100 when 0).
// Under the system bypass with no tenant active, a tenant-scoped table's
// files of every tenant are read, each object once per tenant, with
// TenantID naming the tenant (#1080).
func (a *Attachments) Pending(ctx context.Context, kind string, limit int) ([]PendingObject, error) {
	if a == nil {
		return nil, ErrNoDatabase
	}
	limit, err := limitOf(limit)
	if err != nil {
		return nil, err
	}
	column := `"extraction"`
	if kind == KindPreview {
		column = `"preview"`
	}
	var unions []string
	var queryArgs []any
	for _, table := range slices.Sorted(maps.Keys(a.def.Holders)) {
		holder := a.def.Holders[table]
		tenantID, filterTenant, err := requireTenant(ctx, a.host, holder.TenantScoped, true)
		if err != nil {
			return nil, err
		}
		tenant := `CAST(NULL AS TEXT)`
		if holder.TenantScoped && !filterTenant {
			tenant = fmt.Sprintf(`CAST(%s AS TEXT)`, holder.tenantCol())
		}
		branch := fmt.Sprintf(`SELECT "object_key", "media_type", "content_hash", "uploaded_at", %s AS "tenant" FROM %s WHERE %s = 'pending' AND "state" = 'ready'`, tenant, holder.Table, column)
		if filterTenant {
			if len(queryArgs) == 0 {
				queryArgs = append(queryArgs, tenantID)
			}
			branch += fmt.Sprintf(` AND %s = $1`, holder.tenantCol())
		}
		unions = append(unions, branch)
	}
	rows, err := a.host.Query(ctx, fmt.Sprintf(`SELECT "object_key", min("media_type") AS media_type, min("content_hash") AS content_hash, "tenant" FROM (%s) AS files GROUP BY "object_key", "tenant" ORDER BY min("uploaded_at") LIMIT %d`, strings.Join(unions, " UNION ALL "), limit), queryArgs...)
	if err != nil {
		return nil, err
	}
	out := make([]PendingObject, len(rows))
	for i, one := range rows {
		out[i] = PendingObject{ObjectKey: text(one, "object_key"), MediaType: text(one, "media_type"), ContentHash: text(one, "content_hash"), TenantID: text(one, "tenant")}
	}
	return out, nil
}

// Processed records what a file processor made of an object, on every
// file of the active tenant that names it, and answers how many.
func (a *Attachments) Processed(ctx context.Context, in ProcessedInput) (int64, error) {
	if a == nil {
		return 0, ErrNoDatabase
	}
	var sets []string
	args := []any{in.ObjectKey}
	part := func(p *ProcessedPart, state, value string, v *string) {
		var arg any
		if v != nil {
			arg = *v
		}
		args = append(args, p.State, arg)
		sets = append(sets, fmt.Sprintf(`%s = $%d`, state, len(args)-1), fmt.Sprintf(`%s = $%d`, value, len(args)))
	}
	if in.Extraction != nil {
		part(in.Extraction, `"extraction"`, `"extracted_text"`, in.Extraction.Text)
	}
	if in.Preview != nil {
		part(in.Preview, `"preview"`, `"preview_object"`, in.Preview.Object)
	}
	if len(sets) == 0 {
		return 0, nil
	}
	var n int64
	woken := map[string]bool{}
	for _, table := range slices.Sorted(maps.Keys(a.def.Holders)) {
		holder := a.def.Holders[table]
		tenantID, filterTenant, err := requireTenant(ctx, a.host, holder.TenantScoped, true)
		if err != nil {
			return n, err
		}
		updSQL := fmt.Sprintf(`UPDATE %s SET %s WHERE "object_key" = $1`, holder.Table, strings.Join(sets, ", "))
		updArgs := args
		if filterTenant {
			updArgs = append(append([]any(nil), args...), tenantID)
			updSQL += fmt.Sprintf(` AND %s = $%d`, holder.tenantCol(), len(updArgs))
		}
		touched, err := a.host.Exec(ctx, updSQL, updArgs...)
		if err != nil {
			return n, err
		}
		n += touched
		if touched > 0 && holder.SearchQueue != "" && !woken[holder.SearchQueue] {
			woken[holder.SearchQueue] = true
			wakeSearch(a.host, holder.SearchQueue)
		}
	}
	return n, nil
}
