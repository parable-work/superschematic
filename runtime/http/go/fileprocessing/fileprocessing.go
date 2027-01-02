// Package fileprocessing is the file processor's pass in Go (D154, D159,
// D184, #603): the twin of the TypeScript runtime's processFiles
// (runtime/http/typescript/src/file-processing.ts) and of the Rust
// runtime's file_processing::process_files.
//
// Attachments' pending and processed are its seam. An upload's Complete
// asks a file's text (extraction pending), and a file's first view
// (Download) asks its preview (preview pending). Process takes what is
// pending, oldest first, reads each object's bytes from the bucket, and
// hands them to the file processors the environment's files slots name,
// in slot order: the first that reads the media type and answers wins.
// The text is recorded as the file's extractedText on every file that
// names the object, which search's triggers hear and index with its row
// (D155). The preview is put beside the object, at
// rowrefs.PreviewObjectOf, and recorded as the file's preview.
//
// A file is recorded failed, so it is not asked again, when no processor
// reads it, when it holds more than MaxBytes, when its object is gone, or
// when a processor fails on it. The reason is logged without the file's
// bytes or text. A pass does not retry a file within itself, as the
// TypeScript pass does not: a processor that fails once ends the file
// failed. An error of the database is Process's own, which its caller's
// job or worker retries.
//
// It runs within its caller's invocation: a job's or a worker's, or an
// operation's after a write. Each slot's provider runs as its own
// principal (D159), as providers.Providers binds every call into it.
//
// With tenancy, a pass whose ctx carries a tenant takes that tenant's
// files. A pass with none, as a job's is, reads every tenant's pending
// files under the system bypass and records each file's result inside
// that file's tenant (#1080).
package fileprocessing

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/parable-work/superschematic/runtime/http/go/bucket"
	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// DefaultMaxBytes is the largest object a pass reads unless set: 25 MiB.
const DefaultMaxBytes = 25 * 1024 * 1024

// DefaultLimit is how many objects of each kind one pass takes unless set.
const DefaultLimit = 20

// DefaultPreview is how large a preview may be unless set: 320 by 160.
var DefaultPreview = providers.PreviewOptions{MaxWidth: 320, MaxHeight: 160}

// Attachments are what a pass reads and records of the attachments: a
// generated ORM's Attachments(), on Postgres or on a SQLite file.
type Attachments interface {
	// Pending is the objects whose extraction or preview (kind) a
	// processor has yet to make, each once, oldest first, at most limit.
	Pending(ctx context.Context, kind string, limit int) ([]rowrefs.PendingObject, error)
	// Processed records what a processor made of an object, on every file
	// that names it.
	Processed(ctx context.Context, in rowrefs.ProcessedInput) (int64, error)
}

// Options are what Process reads and writes.
type Options struct {
	// Attachments are the attachments of a database that declares
	// @attachments: its ORM's, or a transaction's.
	Attachments Attachments
	// Providers are the providers the environment configures: every files
	// slot it fills is asked, in slot order.
	Providers *providers.Providers
	// Bucket is the bucket the attachments' objects are in, which a
	// preview is put in too.
	Bucket bucket.Bucket
	// Logger logs each file not processed; nil logs nothing.
	Logger *zap.Logger
	// Preview is how large a preview may be: DefaultPreview unless set.
	Preview providers.PreviewOptions
	// MaxBytes is the largest object read, in bytes: DefaultMaxBytes
	// unless set. A larger one is recorded failed.
	MaxBytes int64
	// Limit is how many objects of each kind a pass takes: DefaultLimit
	// unless set.
	Limit int
}

// Run is what one pass did.
type Run struct {
	// Extracted are the objects whose text was recorded.
	Extracted int `json:"extracted"`
	// Previewed are the objects whose preview was put and recorded.
	Previewed int `json:"previewed"`
	// Failed are the objects recorded failed, of either kind.
	Failed int `json:"failed"`
}

// unprocessable is why an object was not processed, for the log and the
// failed record.
type unprocessable struct{ reason string }

func (u *unprocessable) Error() string { return u.reason }

func refuse(format string, args ...any) error {
	return &unprocessable{reason: fmt.Sprintf(format, args...)}
}

// Process makes one pass over what is pending: up to Limit objects whose
// text has yet to be extracted, then up to Limit whose preview has yet to
// be made.
func Process(ctx context.Context, options Options) (Run, error) {
	var run Run
	if options.Attachments == nil {
		return run, errors.New("fileprocessing: Process needs the attachments of a database that declares @attachments")
	}
	if options.Bucket == nil {
		return run, errors.New("fileprocessing: Process needs the bucket the attachments' objects are in")
	}
	log := options.Logger
	if log == nil {
		log = zap.NewNop()
	}
	limit := options.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	maxBytes := options.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	preview := options.Preview
	if preview == (providers.PreviewOptions{}) {
		preview = DefaultPreview
	}
	var slots []string
	if options.Providers != nil {
		for _, c := range options.Providers.Configured(providers.Files) {
			slots = append(slots, c.Slot)
		}
	}
	processors := func(mediaType string) ([]providers.FileProcessor, error) {
		var out []providers.FileProcessor
		for _, slot := range slots {
			processor, err := options.Providers.Files(ctx, slot)
			if err != nil {
				return nil, err
			}
			if providers.ReadsMediaType(processor.MediaTypes(), mediaType) {
				out = append(out, processor)
			}
		}
		return out, nil
	}
	// With no tenant in ctx, every tenant's files are read under the system
	// bypass, and each result is recorded in its file's tenant (#1080).
	readCtx := ctx
	if _, ok := tenancy.FromContext(ctx); !ok && !tenancy.IsSystemBypass(ctx) {
		readCtx = tenancy.WithSystemBypass(ctx)
	}
	for _, kind := range []string{rowrefs.KindExtraction, rowrefs.KindPreview} {
		pending, err := options.Attachments.Pending(readCtx, kind, limit)
		if err != nil {
			return run, err
		}
		for _, file := range pending {
			fileCtx := readCtx
			if file.TenantID != "" {
				tc, err := tenancy.RestoreForWorker(file.TenantID)
				if err != nil {
					return run, err
				}
				fileCtx = tenancy.WithContext(ctx, tc)
			}
			err := processOne(fileCtx, options, file, kind, maxBytes, preview, processors)
			if err == nil {
				if kind == rowrefs.KindExtraction {
					run.Extracted++
				} else {
					run.Previewed++
				}
				continue
			}
			log.Warn("a file was not processed", zap.String("objectKey", file.ObjectKey), zap.String("mediaType", file.MediaType), zap.String("kind", kind), zap.String("reason", err.Error()))
			failed := &rowrefs.ProcessedPart{State: rowrefs.ProcessingFailed}
			in := rowrefs.ProcessedInput{ObjectKey: file.ObjectKey, Extraction: failed}
			if kind == rowrefs.KindPreview {
				in = rowrefs.ProcessedInput{ObjectKey: file.ObjectKey, Preview: failed}
			}
			if _, err := options.Attachments.Processed(fileCtx, in); err != nil {
				return run, err
			}
			run.Failed++
		}
	}
	return run, nil
}

// processOne makes one object's text or preview and records it: an error
// is why it was not, which Process records failed.
func processOne(ctx context.Context, options Options, file rowrefs.PendingObject, kind string, maxBytes int64, preview providers.PreviewOptions, processors func(string) ([]providers.FileProcessor, error)) error {
	readers, err := processors(file.MediaType)
	if err != nil {
		return err
	}
	if len(readers) == 0 {
		return refuse("no files slot of the environment reads %s", file.MediaType)
	}
	data, err := readObject(ctx, options.Bucket, file.ObjectKey, maxBytes)
	if err != nil {
		return err
	}
	input := providers.FileInput{MediaType: file.MediaType, Bytes: data}
	if kind == rowrefs.KindExtraction {
		var text *string
		for _, processor := range readers {
			answer, err := processor.ExtractText(ctx, input)
			if err != nil {
				return err
			}
			if answer != nil {
				text = &answer.Text
				break
			}
		}
		if text == nil {
			return refuse("no file processor extracts the text of %s", file.MediaType)
		}
		_, err := options.Attachments.Processed(ctx, rowrefs.ProcessedInput{ObjectKey: file.ObjectKey, Extraction: &rowrefs.ProcessedPart{State: rowrefs.ProcessingDone, Text: text}})
		return err
	}
	var made *providers.Preview
	for _, processor := range readers {
		answer, err := processor.Preview(ctx, input, preview)
		if err != nil {
			return err
		}
		if answer != nil {
			made = answer
			break
		}
	}
	if made == nil {
		return refuse("no file processor previews %s", file.MediaType)
	}
	object := rowrefs.PreviewObjectOf(file.ObjectKey)
	if _, err := options.Bucket.Put(ctx, object, bytes.NewReader(made.Bytes), bucket.PutOptions{ContentType: made.MediaType}); err != nil {
		return err
	}
	_, err = options.Attachments.Processed(ctx, rowrefs.ProcessedInput{ObjectKey: file.ObjectKey, Preview: &rowrefs.ProcessedPart{State: rowrefs.ProcessingDone, Object: &object}})
	return err
}

// ProcessAttachmentMessage is one message from an @attachments
// derivatives.queue (#933).
type ProcessAttachmentMessage struct {
	TableName    string `json:"tableName"`
	AttachmentID string `json:"attachmentId"`
	ObjectKey    string `json:"objectKey"`
	MediaType    string `json:"mediaType"`
}

// MediaAttachments is the subset of *rowrefs.Attachments that
// ProcessAttachment needs (#933).
type MediaAttachments interface {
	Holder(table string) (rowrefs.AttachmentsHolder, bool)
	FinishProcessing(ctx context.Context, in rowrefs.FinishProcessingInput) (rowrefs.Attachment, error)
}

// The generated ORM supports ObjectRefs. Leave the source in place when
// an attachments implementation cannot confirm it is safe to delete.
type mediaObjectRefs interface {
	ObjectRefs(ctx context.Context, objectKey string) (int64, error)
}

// ProcessAttachmentOptions configures ProcessAttachment (#933).
type ProcessAttachmentOptions struct {
	Attachments MediaAttachments
	Bucket      bucket.Bucket
	Providers   *providers.Providers
	Processors  []providers.FileProcessor
	Logger      *zap.Logger
	MaxBytes    int64
}

// ProcessAttachment handles one message from an @attachments
// derivatives.queue (#933): sanitizes the raw upload, computes BlurHash and
// dimensions, generates declarative thumbnails, and transitions the attachment
// from processing to ready or failed. It then releases an unused raw object.
func ProcessAttachment(ctx context.Context, msg ProcessAttachmentMessage, opts ProcessAttachmentOptions) (rowrefs.Attachment, error) {
	if opts.Attachments == nil {
		return rowrefs.Attachment{}, errors.New("fileprocessing: ProcessAttachment needs attachments")
	}
	if opts.Bucket == nil {
		return rowrefs.Attachment{}, errors.New("fileprocessing: ProcessAttachment needs bucket")
	}
	log := opts.Logger
	if log == nil {
		log = zap.NewNop()
	}
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	holder, hasHolder := opts.Attachments.Holder(msg.TableName)

	var readers []providers.FileProcessor
	for _, p := range opts.Processors {
		if p != nil && providers.ReadsMediaType(p.MediaTypes(), msg.MediaType) {
			readers = append(readers, p)
		}
	}
	if opts.Providers != nil {
		for _, c := range opts.Providers.Configured(providers.Files) {
			p, err := opts.Providers.Files(ctx, c.Slot)
			if err != nil {
				return rowrefs.Attachment{}, err
			}
			if providers.ReadsMediaType(p.MediaTypes(), msg.MediaType) {
				readers = append(readers, p)
			}
		}
	}

	stripExif := hasHolder && holder.Sanitize != nil && holder.Sanitize.StripExif
	// Only objects this pass created may be discarded on failure. The
	// derivatives belong to their parent and may be shared along with it.
	var staged string
	var thumbnails []string
	release := func(key string, children []string) {
		refs, ok := opts.Attachments.(mediaObjectRefs)
		if !ok {
			return
		}
		held, err := refs.ObjectRefs(ctx, key)
		if err != nil {
			log.Warn("attachment reference check failed", zap.String("objectKey", key), zap.Error(err))
			return
		}
		if held != 0 {
			return
		}
		for _, object := range append(children, key) {
			if err := opts.Bucket.Delete(ctx, object); err != nil && !errors.Is(err, bucket.ErrNotFound) {
				log.Warn("attachment object cleanup failed", zap.String("objectKey", object), zap.Error(err))
			}
		}
	}
	finish := func(in rowrefs.FinishProcessingInput) (rowrefs.Attachment, error) {
		file, err := opts.Attachments.FinishProcessing(ctx, in)
		if staged != "" && (err != nil || in.State != rowrefs.StateReady) {
			release(staged, thumbnails)
		}
		if err == nil && stripExif && (in.ObjectKey == nil || *in.ObjectKey != msg.ObjectKey) {
			release(msg.ObjectKey, nil)
		}
		return file, err
	}

	fail := func(reason error) (rowrefs.Attachment, error) {
		log.Warn("attachment processing failed", zap.String("tableName", msg.TableName), zap.String("attachmentId", msg.AttachmentID), zap.String("objectKey", msg.ObjectKey), zap.String("reason", reason.Error()))
		return finish(rowrefs.FinishProcessingInput{
			Table: msg.TableName,
			ID:    msg.AttachmentID,
			State: rowrefs.StateFailed,
		})
	}

	data, err := readObject(ctx, opts.Bucket, msg.ObjectKey, maxBytes)
	if err != nil {
		return fail(err)
	}
	sniffed := rowrefs.SniffMediaType(data)
	var widthPtr, heightPtr *int64
	if dims, ok := rowrefs.ReadImageDimensions(data); ok {
		w, h := int64(dims.Width), int64(dims.Height)
		widthPtr, heightPtr = &w, &h
		if hasHolder && holder.Sanitize != nil {
			maxPixels := holder.Sanitize.MaxImagePixels
			if maxPixels == 0 {
				maxPixels = rowrefs.DefaultMaxImagePixels
			}
			if w*h > maxPixels {
				return fail(refuse("image dimensions %dx%d exceed maxImagePixels %d", w, h, maxPixels))
			}
		}
	}

	finalKey := msg.ObjectKey
	finalMediaType := msg.MediaType
	finalSize := int64(len(data))
	var finalHashPtr *string
	working := data
	var blurhashPtr *string
	sanitized := false

	if stripExif {
		maxPixels := holder.Sanitize.MaxImagePixels
		if maxPixels == 0 {
			maxPixels = rowrefs.DefaultMaxImagePixels
		}
		var san *providers.SanitizeResult
		for _, p := range readers {
			s, ok := p.(providers.MediaSanitizer)
			if !ok {
				continue
			}
			res, err := s.Sanitize(ctx, providers.FileInput{MediaType: finalMediaType, Bytes: working}, providers.SanitizeOptions{
				StripExif:       holder.Sanitize.StripExif,
				CanonicalizeMp4: holder.Sanitize.CanonicalizeMp4,
				MaxImagePixels:  maxPixels,
			})
			if err != nil {
				return fail(err)
			}
			if res != nil && res.StrippedMetadata {
				san = res
				break
			}
		}
		if san == nil {
			return fail(refuse("no file processor sanitizes %s", finalMediaType))
		}
		newKey := "attachments/" + uuid.NewString()
		// ProcessAttachment receives the raw bucket even for a content
		// bucket. Begin named that upload sha256/<hash>.
		if strings.HasPrefix(msg.ObjectKey, bucket.ContentPrefix) {
			newKey, err = bucket.ContentName(san.SHA256)
			if err != nil {
				return fail(err)
			}
		}
		if newKey != msg.ObjectKey {
			put, err := opts.Bucket.Put(ctx, newKey, bytes.NewReader(san.Bytes), bucket.PutOptions{ContentType: san.MediaType, IfAbsent: true})
			if err != nil {
				return fail(err)
			}
			if put.Created {
				staged = newKey
			}
		}
		finalKey = newKey
		finalMediaType = san.MediaType
		finalSize = int64(len(san.Bytes))
		h := san.SHA256
		finalHashPtr = &h
		working = san.Bytes
		sanitized = true
		if san.Metadata.Width > 0 {
			w := int64(san.Metadata.Width)
			widthPtr = &w
		}
		if san.Metadata.Height > 0 {
			h := int64(san.Metadata.Height)
			heightPtr = &h
		}
		if san.Metadata.Blurhash != "" {
			bh := san.Metadata.Blurhash
			blurhashPtr = &bh
		}
	}

	if hasHolder && holder.Derivatives != nil && holder.Derivatives.Blurhash && blurhashPtr == nil {
		for _, p := range readers {
			insp, ok := p.(providers.MediaInspector)
			if !ok {
				continue
			}
			meta, err := insp.Inspect(ctx, providers.FileInput{MediaType: finalMediaType, Bytes: working}, providers.InspectOptions{Blurhash: true})
			if err != nil {
				return fail(err)
			}
			if meta != nil {
				if meta.Width > 0 {
					w := int64(meta.Width)
					widthPtr = &w
				}
				if meta.Height > 0 {
					h := int64(meta.Height)
					heightPtr = &h
				}
				if meta.Blurhash != "" {
					bh := meta.Blurhash
					blurhashPtr = &bh
				}
				break
			}
		}
	}

	var derivatives map[string]rowrefs.AttachmentDerivative
	if hasHolder && holder.Derivatives != nil && len(holder.Derivatives.Thumbnails) > 0 {
		made := map[string]rowrefs.AttachmentDerivative{}
		for _, thumb := range holder.Derivatives.Thumbnails {
			for _, p := range readers {
				prev, err := p.Preview(ctx, providers.FileInput{MediaType: finalMediaType, Bytes: working}, providers.PreviewOptions{
					MaxWidth:  thumb.MaxWidth,
					MaxHeight: thumb.MaxHeight,
					Format:    thumb.Format,
				})
				if err != nil {
					return fail(err)
				}
				if prev != nil {
					key := rowrefs.DerivativeObjectOf(finalKey, thumb.Name, thumb.Format)
					put, err := opts.Bucket.Put(ctx, key, bytes.NewReader(prev.Bytes), bucket.PutOptions{ContentType: prev.MediaType, IfAbsent: staged != ""})
					if err != nil {
						return fail(err)
					}
					if staged != "" && put.Created {
						thumbnails = append(thumbnails, key)
					}
					made[thumb.Name] = rowrefs.AttachmentDerivative{
						Key:       key,
						Width:     int64(prev.Width),
						Height:    int64(prev.Height),
						MediaType: prev.MediaType,
						Size:      int64(len(prev.Bytes)),
					}
					break
				}
			}
		}
		if len(made) > 0 {
			derivatives = made
		}
	}

	return finish(rowrefs.FinishProcessingInput{
		Table:            msg.TableName,
		ID:               msg.AttachmentID,
		State:            rowrefs.StateReady,
		ObjectKey:        &finalKey,
		MediaType:        &finalMediaType,
		Size:             &finalSize,
		ContentHash:      finalHashPtr,
		SniffedMediaType: &sniffed,
		Width:            widthPtr,
		Height:           heightPtr,
		Blurhash:         blurhashPtr,
		Sanitized:        &sanitized,
		Derivatives:      derivatives,
	})
}

// readObject is the bytes of the object name, refused past maxBytes or
// when it is gone.
func readObject(ctx context.Context, b bucket.Bucket, name string, maxBytes int64) ([]byte, error) {
	r, err := b.Get(ctx, name)
	if errors.Is(err, bucket.ErrNotFound) {
		return nil, refuse("object %s is gone", name)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	if r.Object.Size > maxBytes {
		return nil, refuse("object %s holds %d bytes, more than the %d a pass reads", name, r.Object.Size, maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, refuse("object %s holds more than the %d bytes a pass reads", name, maxBytes)
	}
	return data, nil
}
