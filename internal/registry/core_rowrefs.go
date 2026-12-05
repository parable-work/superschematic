package registry

import (
	"fmt"
	"maps"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// rowFeatureDecorators returns @references and @attachments, from
// @superschematic/db and only in DB schemas (D154): the rows a table's row
// points at, and the files it holds in a bucket, each in a sub-table the
// loader adds. Apply reads each declaration's shape; ir.Schema.Validate
// checks what the declaration alone decides, and the loader's verification
// pass checks the tables and queues it names.
func rowFeatureDecorators() []DecoratorSpec {
	return []DecoratorSpec{
		{
			Name: "references", Packages: []string{pkgDB}, Target: TargetType,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.RowReferences != nil {
					return fmt.Errorf("a class takes one @references")
				}
				def, err := rowReferencesOf(n.Type.Name, args)
				if err != nil {
					return err
				}
				n.Type.RowReferences = def
				return nil
			},
		},
		{
			Name: "attachments", Packages: []string{pkgDB}, Target: TargetType,
			Kinds: []string{string(ir.SchemaKindDB)},
			Apply: func(n Node, args []any, _ Site) error {
				if n.Type.Attachments != nil {
					return fmt.Errorf("a class takes one @attachments")
				}
				def, err := attachmentsOf(n.Type.Name, args)
				if err != nil {
					return err
				}
				n.Type.Attachments = def
				return nil
			},
		},
	}
}

// classOrName reads a class named as a value, or its name as a string.
func classOrName(value any) (string, error) {
	if s, ok := value.(string); ok && s != "" {
		return s, nil
	}
	return DecodeClassRef(value)
}

// rowReferencesOf reads @references<T>({ tables, cleared, maxPerRow }) on
// the class named typeName. No argument is every option's default: any
// table, no cleared queue.
func rowReferencesOf(typeName string, args []any) (*ir.RowReferencesDef, error) {
	const shape = "@references<T>({ tables?, cleared?, maxPerRow? })"
	def := &ir.RowReferencesDef{}
	if len(args) == 0 {
		return def, nil
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("@references on %s takes at most one options object: %s", typeName, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@references on %s takes an options object: %s", typeName, shape)
	}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		value := obj[key]
		switch key {
		case "tables":
			list, ok := value.([]any)
			if !ok || len(list) == 0 {
				return nil, ArgErrorf(0, "@references on %s: tables is a list of one or more tables of the database, as [Ticket, Note]; leave it out for any table", typeName)
			}
			for _, item := range list {
				name, err := classOrName(item)
				if err != nil {
					return nil, ArgErrorf(0, "@references on %s: tables lists a table of the database by its class: %v", typeName, err)
				}
				def.Tables = append(def.Tables, name)
			}
		case "cleared":
			name, err := classOrName(value)
			if err != nil {
				return nil, ArgErrorf(0, "@references on %s: cleared is the @queue class a target's delete enqueues on: %v", typeName, err)
			}
			def.Cleared = name
		case "maxPerRow":
			n, ok := wholeNumber(value)
			if !ok || n < 1 {
				return nil, ArgErrorf(0, "@references on %s: maxPerRow is a whole number above 0; got %v", typeName, value)
			}
			def.MaxPerRow = n
		default:
			return nil, ArgErrorf(0, "@references on %s has no option %q; it takes tables, cleared and maxPerRow", typeName, key)
		}
	}
	return def, nil
}

// attachmentsOf reads @attachments<T>({ released, maxFileBytes,
// maxRowBytes, maxFiles, mediaTypes, verifyMagicBytes, sanitize,
// derivatives }) on the class named typeName (#933, D154).
func attachmentsOf(typeName string, args []any) (*ir.AttachmentsDef, error) {
	const shape = "@attachments<T>({ released, maxFileBytes?, maxRowBytes?, maxFiles?, mediaTypes?, verifyMagicBytes?, sanitize?, derivatives? })"
	if len(args) != 1 {
		return nil, fmt.Errorf("@attachments on %s takes one options object, which names the released queue: %s", typeName, shape)
	}
	obj, ok := args[0].(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@attachments on %s takes an options object: %s", typeName, shape)
	}
	def := &ir.AttachmentsDef{}
	size := func(key string, value any) (int64, error) {
		n, ok := value.(float64)
		if !ok || n < 1 || n != float64(int64(n)) {
			return 0, ArgErrorf(0, "@attachments on %s: %s is a whole number of bytes above 0; got %v", typeName, key, value)
		}
		return int64(n), nil
	}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		value := obj[key]
		var err error
		switch key {
		case "released":
			if def.Released, err = classOrName(value); err != nil {
				return nil, ArgErrorf(0, "@attachments on %s: released is the @queue class a file's delete enqueues on: %v", typeName, err)
			}
		case "maxFileBytes":
			if def.MaxFileBytes, err = size(key, value); err != nil {
				return nil, err
			}
		case "maxRowBytes":
			if def.MaxRowBytes, err = size(key, value); err != nil {
				return nil, err
			}
		case "maxFiles":
			n, ok := wholeNumber(value)
			if !ok || n < 1 {
				return nil, ArgErrorf(0, "@attachments on %s: maxFiles is a whole number above 0; got %v", typeName, value)
			}
			def.MaxFiles = n
		case "mediaTypes":
			if def.MediaTypes, err = stringList(value); err != nil || len(def.MediaTypes) == 0 {
				return nil, ArgErrorf(0, "@attachments on %s: mediaTypes is a list of one or more media types or ranges, as [\"image/*\", \"application/pdf\"]", typeName)
			}
		case "verifyMagicBytes":
			b, ok := value.(bool)
			if !ok {
				return nil, ArgErrorf(0, "@attachments on %s: verifyMagicBytes is a boolean; got %v", typeName, value)
			}
			def.VerifyMagicBytes = &b
		case "sanitize":
			if def.Sanitize, err = attachmentsSanitizeOf(typeName, value); err != nil {
				return nil, err
			}
		case "derivatives":
			if def.Derivatives, err = attachmentsDerivativesOf(typeName, value); err != nil {
				return nil, err
			}
		default:
			return nil, ArgErrorf(0, "@attachments on %s has no option %q; it takes released, maxFileBytes, maxRowBytes, maxFiles, mediaTypes, verifyMagicBytes, sanitize and derivatives", typeName, key)
		}
	}
	if def.Released == "" {
		return nil, ArgErrorf(0, "@attachments on %s names no released queue: %s", typeName, shape)
	}
	return def, nil
}

// attachmentsSanitizeOf reads @attachments' sanitize options (#933).
func attachmentsSanitizeOf(typeName string, value any) (*ir.AttachmentsSanitizeDef, error) {
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@attachments on %s: sanitize is an options object: { stripExif?, canonicalizeMp4?, rejectSvgScripts?, maxImagePixels? }", typeName)
	}
	def := &ir.AttachmentsSanitizeDef{}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		v := obj[key]
		switch key {
		case "stripExif":
			b, ok := v.(bool)
			if !ok {
				return nil, ArgErrorf(0, "@attachments on %s: sanitize.stripExif is a boolean; got %v", typeName, v)
			}
			def.StripExif = b
		case "canonicalizeMp4":
			b, ok := v.(bool)
			if !ok {
				return nil, ArgErrorf(0, "@attachments on %s: sanitize.canonicalizeMp4 is a boolean; got %v", typeName, v)
			}
			def.CanonicalizeMp4 = b
		case "rejectSvgScripts":
			b, ok := v.(bool)
			if !ok {
				return nil, ArgErrorf(0, "@attachments on %s: sanitize.rejectSvgScripts is a boolean; got %v", typeName, v)
			}
			def.RejectSvgScripts = &b
		case "maxImagePixels":
			n, ok := v.(float64)
			if !ok || n < 1 || n != float64(int64(n)) {
				return nil, ArgErrorf(0, "@attachments on %s: sanitize.maxImagePixels is a whole number above 0; got %v", typeName, v)
			}
			def.MaxImagePixels = int64(n)
		default:
			return nil, ArgErrorf(0, "@attachments on %s: sanitize has no option %q; it takes stripExif, canonicalizeMp4, rejectSvgScripts and maxImagePixels", typeName, key)
		}
	}
	return def, nil
}

// attachmentsDerivativesOf reads @attachments' derivatives options (#933).
func attachmentsDerivativesOf(typeName string, value any) (*ir.AttachmentsDerivativesDef, error) {
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, ArgErrorf(0, "@attachments on %s: derivatives is an options object: { queue?, blurhash?, thumbnails? }", typeName)
	}
	def := &ir.AttachmentsDerivativesDef{}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		v := obj[key]
		switch key {
		case "queue":
			name, err := classOrName(v)
			if err != nil {
				return nil, ArgErrorf(0, "@attachments on %s: derivatives.queue is the @queue class async media processing enqueues on: %v", typeName, err)
			}
			def.Queue = name
		case "blurhash":
			b, ok := v.(bool)
			if !ok {
				return nil, ArgErrorf(0, "@attachments on %s: derivatives.blurhash is a boolean; got %v", typeName, v)
			}
			def.Blurhash = b
		case "thumbnails":
			list, ok := v.([]any)
			if !ok || len(list) == 0 {
				return nil, ArgErrorf(0, "@attachments on %s: derivatives.thumbnails is a non-empty list of { name, maxWidth, maxHeight, format }", typeName)
			}
			seen := map[string]bool{}
			for i, item := range list {
				tObj, ok := item.(map[string]any)
				if !ok {
					return nil, ArgErrorf(0, "@attachments on %s: derivatives.thumbnails[%d] is an object: { name, maxWidth, maxHeight, format }", typeName, i)
				}
				var thumb ir.AttachmentThumbnailDef
				for _, tKey := range slices.Sorted(maps.Keys(tObj)) {
					tv := tObj[tKey]
					switch tKey {
					case "name":
						s, ok := tv.(string)
						if !ok || !ir.IsThumbnailName(s) {
							return nil, ArgErrorf(0, "@attachments on %s: derivatives.thumbnails[%d].name must be 1 to 64 ASCII letters, digits, '_' or '-' starting with a letter or digit; got %v", typeName, i, tv)
						}
						thumb.Name = s
					case "maxWidth":
						n, ok := wholeNumber(tv)
						if !ok || n <= 0 || n > ir.MaxThumbnailDimension {
							return nil, ArgErrorf(0, "@attachments on %s: derivatives.thumbnails[%d].maxWidth must be a whole number in (0, %d]; got %v", typeName, i, ir.MaxThumbnailDimension, tv)
						}
						thumb.MaxWidth = n
					case "maxHeight":
						n, ok := wholeNumber(tv)
						if !ok || n <= 0 || n > ir.MaxThumbnailDimension {
							return nil, ArgErrorf(0, "@attachments on %s: derivatives.thumbnails[%d].maxHeight must be a whole number in (0, %d]; got %v", typeName, i, ir.MaxThumbnailDimension, tv)
						}
						thumb.MaxHeight = n
					case "format":
						s, ok := tv.(string)
						if !ok || !ir.IsSupportedThumbnailFormat(s) {
							return nil, ArgErrorf(0, "@attachments on %s: derivatives.thumbnails[%d].format must be one of webp, jpeg, png; got %v", typeName, i, tv)
						}
						thumb.Format = s
					default:
						return nil, ArgErrorf(0, "@attachments on %s: derivatives.thumbnails[%d] has no option %q; it takes name, maxWidth, maxHeight and format", typeName, i, tKey)
					}
				}
				if thumb.Name == "" || thumb.MaxWidth == 0 || thumb.MaxHeight == 0 || thumb.Format == "" {
					return nil, ArgErrorf(0, "@attachments on %s: derivatives.thumbnails[%d] requires name, maxWidth, maxHeight and format", typeName, i)
				}
				if seen[thumb.Name] {
					return nil, ArgErrorf(0, "@attachments on %s: derivatives.thumbnails names %q twice", typeName, thumb.Name)
				}
				seen[thumb.Name] = true
				def.Thumbnails = append(def.Thumbnails, thumb)
			}
		default:
			return nil, ArgErrorf(0, "@attachments on %s: derivatives has no option %q; it takes queue, blurhash and thumbnails", typeName, key)
		}
	}
	return def, nil
}
