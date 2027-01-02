// Package fileupload handles multipart requests and image metadata for
// generated Go APIs. It registers GIF, JPEG and PNG. Callers that need
// WebP also import golang.org/x/image/webp for its decoder, as generated
// upload APIs do.
package fileupload

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"  // Register GIF decoder
	_ "image/jpeg" // Register JPEG decoder
	_ "image/png"  // Register PNG decoder
	"io"
	"mime"
	"mime/multipart"
	gohttp "net/http"
	"strings"
)

// FileUploadData is one uploaded file: its name, its media type as sent,
// its size and its bytes. This is the default representation (D81).
type FileUploadData struct {
	Filename    string
	ContentType string
	Size        int64
	Data        io.Reader
	// Closer closes the form file Data reads, nil when there is none.
	Closer io.Closer
	// Width and Height are an image's dimensions once
	// ExtractAndSetImageDimensions has read them.
	Width  *int
	Height *int
}

// Close closes the form file the upload reads.
func (f *FileUploadData) Close() error {
	if f == nil || f.Closer == nil {
		return nil
	}
	return f.Closer.Close()
}

// ReadAllBytes reads the rest of the file.
func (f *FileUploadData) ReadAllBytes() ([]byte, error) {
	return io.ReadAll(f.Data)
}

// ResetReader rewinds the file to its start, when its reader can seek.
func (f *FileUploadData) ResetReader() error {
	seeker, ok := f.Data.(io.Seeker)
	if !ok {
		return errors.New("file upload reader cannot seek")
	}
	_, err := seeker.Seek(0, io.SeekStart)
	return err
}

// Pointer describes the methods on a scalar library's upload type.
// Its fields are accessed by Adapter, so a library can add other fields
// or arrange them differently from FileUploadData.
type Pointer[T any] interface {
	*T
	io.Closer
	ReadAllBytes() ([]byte, error)
	ResetReader() error
}

// Adapter binds the parser to the API's FileUploadData type. ReadAllBytes,
// ResetReader and Close always run on the original upload. Only the reader
// and dimensions may be changed by the image helpers.
type Adapter[T any, P Pointer[T]] struct {
	New           func(FileUploadData) P
	Fields        func(P) FileUploadData
	SetReader     func(P, io.Reader)
	SetDimensions func(P, int, int)
}

// Default uses this package's upload type when the scalar library supplies none.
func Default() Adapter[FileUploadData, *FileUploadData] {
	return Adapter[FileUploadData, *FileUploadData]{
		New:           func(file FileUploadData) *FileUploadData { return &file },
		Fields:        func(file *FileUploadData) FileUploadData { return *file },
		SetReader:     func(file *FileUploadData, reader io.Reader) { file.Data = reader },
		SetDimensions: func(file *FileUploadData, w, h int) { file.Width, file.Height = &w, &h },
	}
}

// BodyNotMultipart is the detail of a body that is neither
// multipart/form-data nor JSON, as every generated server answers it (D81).
const BodyNotMultipart = "Request body is not multipart/form-data"

// defaultPartContentType is the media type of a file part without a
// Content-Type (RFC 7578, section 4.4).
const defaultPartContentType = "application/octet-stream"

// FileUploadRefusal is one file its field does not admit (D81): the field,
// and the rule it breaks as the field error every generated server answers
// names it: required, uploadMaxBytes, uploadContentType or uploadExtension.
type FileUploadRefusal struct {
	Field     string
	Validator string
	Message   string
}

// partMediaType is a Content-Type's media type, lowercased, without its
// parameters; application/octet-stream for none.
func partMediaType(contentType string) string {
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" {
		return defaultPartContentType
	}
	return mediaType
}

// RequestMediaType is a request's media type, lowercased, without its
// parameters; "" for none.
func RequestMediaType(r *gohttp.Request) string {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return ""
	}
	return mediaType
}

// CheckFileUploads reads each upload field's file from form, the parsed
// multipart body, or nil for a JSON body, which holds no file, and checks
// it against its field in the fields' order (D81): present when required,
// at most its MaxSize, of an allowed media type and with an allowed
// extension. It returns the files it admits and every file it refuses; err
// is an I/O failure opening one. The TypeScript router checks the same
// rules with the same messages.
func (a Adapter[T, P]) CheckFileUploads(form *multipart.Form, fields []FileUploadFieldConfig) (map[string]P, []FileUploadRefusal, error) {
	files := make(map[string]P)
	var refused []FileUploadRefusal
	for _, field := range fields {
		var header *multipart.FileHeader
		if form != nil && len(form.File[field.Name]) > 0 {
			header = form.File[field.Name][0]
		}
		if header == nil {
			if field.Required {
				refused = append(refused, FileUploadRefusal{Field: field.Name, Validator: "required", Message: "required file"})
			}
			continue
		}
		mediaType := partMediaType(header.Header.Get("Content-Type"))
		switch {
		case header.Size > field.Config.MaxSize:
			refused = append(refused, FileUploadRefusal{Field: field.Name, Validator: "uploadMaxBytes",
				Message: fmt.Sprintf("file is %d bytes, over the %d allowed", header.Size, field.Config.MaxSize)})
			continue
		case !isAllowedContentType(mediaType, field.Config.AllowedTypes):
			refused = append(refused, FileUploadRefusal{Field: field.Name, Validator: "uploadContentType",
				Message: fmt.Sprintf("file is %s, not one of %s", mediaType, strings.Join(field.Config.AllowedTypes, ", "))})
			continue
		case !hasAllowedExtension(header.Filename, field.Config.AllowedExtensions):
			refused = append(refused, FileUploadRefusal{Field: field.Name, Validator: "uploadExtension",
				Message: fmt.Sprintf("file name does not end in %s", strings.Join(field.Config.AllowedExtensions, ", "))})
			continue
		}
		file, err := header.Open()
		if err != nil {
			_ = a.CloseFileUploads(files)
			return nil, nil, fmt.Errorf("open file '%s': %w", field.Name, err)
		}
		files[field.Name] = a.New(FileUploadData{Filename: header.Filename, ContentType: mediaType, Size: header.Size, Data: file, Closer: file})
	}
	if len(refused) > 0 {
		_ = a.CloseFileUploads(files)
		return nil, refused, nil
	}
	return files, nil, nil
}

// hasAllowedExtension reports whether name ends in one of extensions,
// without regard to case; true when extensions is empty.
func hasAllowedExtension(name string, extensions []string) bool {
	if len(extensions) == 0 {
		return true
	}
	lower := strings.ToLower(name)
	for _, extension := range extensions {
		if strings.HasSuffix(lower, strings.ToLower(extension)) {
			return true
		}
	}
	return false
}

// FileUploadConfig specifies validation constraints for file uploads.
type FileUploadConfig struct {
	MaxSize           int64    // Maximum file size in bytes
	AllowedTypes      []string // Allowed MIME types, without parameters
	AllowedExtensions []string // Allowed filename extensions, with the dot (D81)
}

// ErrFileMissing is returned when a required file field is not present in the form.
var ErrFileMissing = errors.New("file field is missing")

// ParseFileUpload extracts a file upload from a multipart request.
// It validates the file against the provided configuration.
func (a Adapter[T, P]) ParseFileUpload(r *gohttp.Request, fieldName string, config FileUploadConfig) (P, error) {
	file, header, err := r.FormFile(fieldName)
	if err != nil {
		if errors.Is(err, gohttp.ErrMissingFile) {
			return nil, fmt.Errorf("file field '%s' is required: %w", fieldName, ErrFileMissing)
		}
		return nil, fmt.Errorf("failed to get file from form: %w", err)
	}

	if header.Size > config.MaxSize {
		_ = file.Close()
		return nil, fmt.Errorf("file size %d exceeds maximum allowed size %d", header.Size, config.MaxSize)
	}

	contentType := header.Header.Get("Content-Type")
	if contentType == "" {
		buffer := make([]byte, 512)
		n, err := file.Read(buffer)
		if err != nil && err != io.EOF {
			_ = file.Close()
			return nil, fmt.Errorf("failed to detect content type: %w", err)
		}
		contentType = gohttp.DetectContentType(buffer[:n])

		if _, err := file.Seek(0, io.SeekStart); err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("failed to reset file reader: %w", err)
		}
	}

	if !isAllowedContentType(contentType, config.AllowedTypes) {
		_ = file.Close()
		return nil, fmt.Errorf("content type '%s' is not allowed; allowed types: %v", contentType, config.AllowedTypes)
	}

	return a.New(FileUploadData{
		Filename:    header.Filename,
		ContentType: contentType,
		Size:        header.Size,
		Data:        file,
		Closer:      file,
	}), nil
}

// ParseFileUploadOptional extracts a file upload from a multipart request if present.
// Returns nil without error if the file is missing.
func (a Adapter[T, P]) ParseFileUploadOptional(r *gohttp.Request, fieldName string, config FileUploadConfig) (P, error) {
	upload, err := a.ParseFileUpload(r, fieldName, config)
	if err != nil {
		if errors.Is(err, ErrFileMissing) {
			return nil, nil
		}
		return nil, err
	}
	return upload, nil
}

// ParseFileUploadFromPart extracts file data from a multipart.Part.
// Useful when iterating over multipart.Reader parts directly.
func (a Adapter[T, P]) ParseFileUploadFromPart(part *multipart.Part, config FileUploadConfig) (P, error) {
	data, err := io.ReadAll(part)
	if err != nil {
		return nil, fmt.Errorf("failed to read part content: %w", err)
	}

	size := int64(len(data))
	if size > config.MaxSize {
		return nil, fmt.Errorf("file size %d exceeds maximum allowed size %d", size, config.MaxSize)
	}

	contentType := part.Header.Get("Content-Type")
	if contentType == "" {
		contentType = gohttp.DetectContentType(data)
	}

	if !isAllowedContentType(contentType, config.AllowedTypes) {
		return nil, fmt.Errorf("content type '%s' is not allowed; allowed types: %v", contentType, config.AllowedTypes)
	}

	return a.New(FileUploadData{
		Filename:    part.FileName(),
		ContentType: contentType,
		Size:        size,
		Data:        bytes.NewReader(data),
	}), nil
}

// ParseMultipleFileUploads extracts multiple file uploads from a multipart request.
// It returns a map of field names to FileUploadData.
// Missing files are silently skipped (nil value in the map).
func (a Adapter[T, P]) ParseMultipleFileUploads(r *gohttp.Request, fields []FileUploadFieldConfig) (map[string]P, error) {
	result := make(map[string]P)

	for _, field := range fields {
		upload, err := a.ParseFileUpload(r, field.Name, field.Config)
		if err != nil {
			if errors.Is(err, ErrFileMissing) {
				if field.Required {
					_ = a.CloseFileUploads(result)
					return nil, fmt.Errorf("required file field '%s' is missing", field.Name)
				}
				continue
			}
			_ = a.CloseFileUploads(result)
			return nil, fmt.Errorf("failed to parse file '%s': %w", field.Name, err)
		}
		result[field.Name] = upload
	}

	return result, nil
}

func (a Adapter[T, P]) CloseFileUploads(files map[string]P) error {
	var firstErr error
	for _, upload := range files {
		if upload == nil {
			continue
		}
		if err := upload.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// FileUploadFieldConfig combines field name, config, and required flag.
type FileUploadFieldConfig struct {
	Name     string           // Form field name
	Config   FileUploadConfig // Validation config
	Required bool             // Whether this field is required
}

// GetImageDimensions extracts width and height from image data.
// Supports JPEG, PNG, GIF, and WebP formats.
func GetImageDimensions(data io.Reader) (width, height int, err error) {
	config, _, err := image.DecodeConfig(data)
	if err != nil {
		return 0, 0, fmt.Errorf("failed to decode image config: %w", err)
	}
	return config.Width, config.Height, nil
}

// GetImageDimensionsFromBytes extracts width and height from image bytes.
func GetImageDimensionsFromBytes(data []byte) (width, height int, err error) {
	return GetImageDimensions(bytes.NewReader(data))
}

// FileUploadMetadata holds pre-extracted metadata for generic file uploads.
// This is populated during multipart form parsing for File-type scalar fields
// before the file is uploaded to storage.
type FileUploadMetadata struct {
	Filename    string // Original filename from upload
	ContentType string // MIME type
	Size        int64  // File size in bytes
}

// ExtractFileUploadMetadata extracts file metadata from a FileUploadData.
// Unlike image extraction, this does not attempt to decode the file or extract dimensions.
// Returns the metadata and any validation errors.
func (a Adapter[T, P]) ExtractFileUploadMetadata(upload P) (*FileUploadMetadata, error) {
	if upload == nil {
		return nil, fmt.Errorf("file upload is nil")
	}

	fields := a.Fields(upload)
	return &FileUploadMetadata{
		Filename:    fields.Filename,
		ContentType: fields.ContentType,
		Size:        fields.Size,
	}, nil
}

// ValidateFileUploadMetadata validates the extracted file metadata.
// Returns a slice of validation errors (empty if valid).
func ValidateFileUploadMetadata(meta *FileUploadMetadata) []string {
	var errs []string

	if meta == nil {
		return []string{"file metadata is required"}
	}

	if meta.ContentType == "" {
		errs = append(errs, "mimeType is required")
	}

	if meta.Size <= 0 {
		errs = append(errs, "size must be greater than 0")
	}

	if meta.Filename == "" {
		errs = append(errs, "filename is required")
	}

	return errs
}

// ValidateFileUploadMetadataWithTypes validates the extracted file metadata with allowed MIME type restrictions.
// If allowedTypes is empty, all MIME types are allowed.
// Returns a slice of validation errors (empty if valid).
func ValidateFileUploadMetadataWithTypes(meta *FileUploadMetadata, allowedTypes []string) []string {
	errs := ValidateFileUploadMetadata(meta)

	if meta != nil && meta.ContentType != "" && len(allowedTypes) > 0 {
		allowed := false
		for _, t := range allowedTypes {
			if meta.ContentType == t {
				allowed = true
				break
			}
		}
		if !allowed {
			errs = append(errs, fmt.Sprintf("mimeType '%s' is not allowed; allowed types: %v", meta.ContentType, allowedTypes))
		}
	}

	return errs
}

// ImageUploadMetadata holds pre-extracted metadata for image file uploads.
// This is populated during multipart form parsing for Image-type scalar fields
// before the file is uploaded to storage.
type ImageUploadMetadata struct {
	Filename    string // Original filename from upload
	ContentType string // MIME type (validated against allowed image types)
	Size        int64  // File size in bytes
	Width       int    // Image width in pixels
	Height      int    // Image height in pixels
}

// ExtractImageUploadMetadata extracts and validates image metadata from a FileUploadData.
// It reads the file data to determine dimensions and validates the image properties.
// Returns the metadata and any validation errors.
func (a Adapter[T, P]) ExtractImageUploadMetadata(upload P) (*ImageUploadMetadata, error) {
	if upload == nil {
		return nil, fmt.Errorf("file upload is nil")
	}

	data, err := upload.ReadAllBytes()
	if err != nil {
		return nil, fmt.Errorf("failed to read file data: %w", err)
	}

	if err := upload.ResetReader(); err != nil {
		a.SetReader(upload, bytes.NewReader(data))
	}

	width, height, err := GetImageDimensionsFromBytes(data)
	if err != nil {
		return nil, fmt.Errorf("failed to extract image dimensions: %w", err)
	}

	fields := a.Fields(upload)
	return &ImageUploadMetadata{
		Filename:    fields.Filename,
		ContentType: fields.ContentType,
		Size:        fields.Size,
		Width:       width,
		Height:      height,
	}, nil
}

// ValidateImageUploadMetadata validates the extracted image metadata.
// Returns a slice of validation errors (empty if valid).
func ValidateImageUploadMetadata(meta *ImageUploadMetadata) []string {
	var errs []string

	if meta == nil {
		return []string{"image metadata is required"}
	}

	allowedTypes := map[string]bool{
		"image/jpeg": true,
		"image/png":  true,
		"image/gif":  true,
		"image/webp": true,
	}

	if meta.ContentType == "" {
		errs = append(errs, "mimeType is required")
	} else if !allowedTypes[meta.ContentType] {
		errs = append(errs, "mimeType must be one of: image/jpeg, image/png, image/gif, image/webp")
	}

	if meta.Size <= 0 {
		errs = append(errs, "size must be greater than 0")
	}

	if meta.Width <= 0 {
		errs = append(errs, "width must be greater than 0")
	}

	if meta.Height <= 0 {
		errs = append(errs, "height must be greater than 0")
	}

	if meta.Filename == "" {
		errs = append(errs, "filename is required")
	}

	return errs
}

// LogoImageUploadMetadata holds pre-extracted metadata for logo image file uploads.
// This is populated during multipart form parsing for LogoImage-type scalar fields
// before the file is uploaded to storage. LogoImage requires PNG format with transparency.
type LogoImageUploadMetadata struct {
	Filename        string // Original filename from upload
	ContentType     string // MIME type (must be image/png)
	Size            int64  // File size in bytes
	Width           int    // Image width in pixels
	Height          int    // Image height in pixels
	HasTransparency bool   // Whether the PNG has an alpha channel
}

// ExtractLogoImageUploadMetadata extracts and validates logo image metadata from a FileUploadData.
// It reads the file data to determine dimensions and check for PNG transparency.
// Returns the metadata and any validation errors.
func (a Adapter[T, P]) ExtractLogoImageUploadMetadata(upload P) (*LogoImageUploadMetadata, error) {
	if upload == nil {
		return nil, fmt.Errorf("file upload is nil")
	}

	data, err := upload.ReadAllBytes()
	if err != nil {
		return nil, fmt.Errorf("failed to read file data: %w", err)
	}

	if err := upload.ResetReader(); err != nil {
		a.SetReader(upload, bytes.NewReader(data))
	}

	width, height, err := GetImageDimensionsFromBytes(data)
	if err != nil {
		return nil, fmt.Errorf("failed to extract image dimensions: %w", err)
	}

	hasTransparency, err := CheckPNGTransparency(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("failed to check PNG transparency: %w", err)
	}

	fields := a.Fields(upload)
	return &LogoImageUploadMetadata{
		Filename:        fields.Filename,
		ContentType:     fields.ContentType,
		Size:            fields.Size,
		Width:           width,
		Height:          height,
		HasTransparency: hasTransparency,
	}, nil
}

// ValidateLogoImageUploadMetadata validates the extracted logo image metadata.
// LogoImage requires PNG format with transparency (alpha channel).
// Returns a slice of validation errors (empty if valid).
func ValidateLogoImageUploadMetadata(meta *LogoImageUploadMetadata) []string {
	var errs []string

	if meta == nil {
		return []string{"logo image metadata is required"}
	}

	if meta.ContentType == "" {
		errs = append(errs, "mimeType is required")
	} else if meta.ContentType != "image/png" {
		errs = append(errs, "mimeType must be image/png for logo images")
	}

	if meta.Size <= 0 {
		errs = append(errs, "size must be greater than 0")
	}

	if meta.Width <= 0 {
		errs = append(errs, "width must be greater than 0")
	}

	if meta.Height <= 0 {
		errs = append(errs, "height must be greater than 0")
	}

	if meta.Filename == "" {
		errs = append(errs, "filename is required")
	}

	if !meta.HasTransparency {
		errs = append(errs, "logo image must have transparency (alpha channel)")
	}

	return errs
}

// ImageConstraints defines configurable validation constraints for image uploads.
// These are derived from the schema's image constraint annotations.
type ImageConstraints struct {
	MaxWidth            *int     // Maximum width in pixels (nil = no constraint)
	MaxHeight           *int     // Maximum height in pixels (nil = no constraint)
	MinAspectRatio      *float64 // Minimum aspect ratio (width/height) (nil = no constraint)
	MaxAspectRatio      *float64 // Maximum aspect ratio (width/height) (nil = no constraint)
	RequireTransparency bool     // Whether transparency (alpha channel) is required
}

// ValidateLogoImageUploadMetadataWithConstraints validates logo image metadata with configurable constraints.
// This is used when the schema specifies additional image validation rules.
// Returns a slice of validation errors (empty if valid).
func ValidateLogoImageUploadMetadataWithConstraints(meta *LogoImageUploadMetadata, constraints ImageConstraints) []string {
	errs := ValidateLogoImageUploadMetadata(meta)

	if meta == nil {
		return errs
	}

	if constraints.MaxWidth != nil && meta.Width > *constraints.MaxWidth {
		errs = append(errs, fmt.Sprintf("image width %d exceeds maximum allowed width %d", meta.Width, *constraints.MaxWidth))
	}

	if constraints.MaxHeight != nil && meta.Height > *constraints.MaxHeight {
		errs = append(errs, fmt.Sprintf("image height %d exceeds maximum allowed height %d", meta.Height, *constraints.MaxHeight))
	}

	if meta.Width > 0 && meta.Height > 0 {
		aspectRatio := float64(meta.Width) / float64(meta.Height)

		if constraints.MinAspectRatio != nil && aspectRatio < *constraints.MinAspectRatio {
			errs = append(errs, fmt.Sprintf("image aspect ratio %.2f is below minimum %.2f", aspectRatio, *constraints.MinAspectRatio))
		}

		if constraints.MaxAspectRatio != nil && aspectRatio > *constraints.MaxAspectRatio {
			errs = append(errs, fmt.Sprintf("image aspect ratio %.2f exceeds maximum %.2f", aspectRatio, *constraints.MaxAspectRatio))
		}
	}

	if constraints.RequireTransparency && !meta.HasTransparency {
		hasTransparencyErr := false
		for _, e := range errs {
			if e == "logo image must have transparency (alpha channel)" {
				hasTransparencyErr = true
				break
			}
		}
		if !hasTransparencyErr {
			errs = append(errs, "image must have transparency (alpha channel)")
		}
	}

	return errs
}

// ValidateImageUploadMetadataWithConstraints validates image metadata with configurable constraints.
// This is used when the schema specifies additional image validation rules.
// Returns a slice of validation errors (empty if valid).
func ValidateImageUploadMetadataWithConstraints(meta *ImageUploadMetadata, constraints ImageConstraints) []string {
	errs := ValidateImageUploadMetadata(meta)

	if meta == nil {
		return errs
	}

	if constraints.MaxWidth != nil && meta.Width > *constraints.MaxWidth {
		errs = append(errs, fmt.Sprintf("image width %d exceeds maximum allowed width %d", meta.Width, *constraints.MaxWidth))
	}

	if constraints.MaxHeight != nil && meta.Height > *constraints.MaxHeight {
		errs = append(errs, fmt.Sprintf("image height %d exceeds maximum allowed height %d", meta.Height, *constraints.MaxHeight))
	}

	if meta.Width > 0 && meta.Height > 0 {
		aspectRatio := float64(meta.Width) / float64(meta.Height)

		if constraints.MinAspectRatio != nil && aspectRatio < *constraints.MinAspectRatio {
			errs = append(errs, fmt.Sprintf("image aspect ratio %.2f is below minimum %.2f", aspectRatio, *constraints.MinAspectRatio))
		}

		if constraints.MaxAspectRatio != nil && aspectRatio > *constraints.MaxAspectRatio {
			errs = append(errs, fmt.Sprintf("image aspect ratio %.2f exceeds maximum %.2f", aspectRatio, *constraints.MaxAspectRatio))
		}
	}

	return errs
}

// CheckPNGTransparency checks if a PNG image has an alpha channel (transparency).
// Returns true if the image has transparency, false otherwise.
func CheckPNGTransparency(data io.Reader) (bool, error) {
	img, _, err := image.Decode(data)
	if err != nil {
		return false, fmt.Errorf("failed to decode image: %w", err)
	}

	switch img.ColorModel() {
	case color.NRGBAModel, color.NRGBA64Model, color.RGBAModel, color.RGBA64Model:
		return true, nil
	default:
		return false, nil
	}
}

// ExtractAndSetImageDimensions extracts image dimensions from a FileUploadData
// and sets the Width/Height fields. Returns an error if the image cannot be decoded.
func (a Adapter[T, P]) ExtractAndSetImageDimensions(upload P) error {
	if upload == nil {
		return fmt.Errorf("file upload is nil")
	}

	data, err := upload.ReadAllBytes()
	if err != nil {
		return fmt.Errorf("failed to read file data: %w", err)
	}

	// Reset the reader with fresh data
	a.SetReader(upload, bytes.NewReader(data))

	width, height, err := GetImageDimensionsFromBytes(data)
	if err != nil {
		return fmt.Errorf("failed to extract image dimensions: %w", err)
	}

	a.SetDimensions(upload, width, height)
	return nil
}

// ValidateImageUpload validates image-specific properties on a FileUploadData.
// This validates that the file is a valid image with proper dimensions.
// Returns a slice of validation errors (empty if valid).
func (a Adapter[T, P]) ValidateImageUpload(upload P) []string {
	var errs []string

	if upload == nil {
		return []string{"file upload is required"}
	}

	allowedTypes := map[string]bool{
		"image/jpeg": true,
		"image/png":  true,
		"image/gif":  true,
		"image/webp": true,
	}

	fields := a.Fields(upload)
	if fields.ContentType == "" {
		errs = append(errs, "mimeType is required")
	} else if !allowedTypes[fields.ContentType] {
		errs = append(errs, "mimeType must be one of: image/jpeg, image/png, image/gif, image/webp")
	}

	if fields.Size <= 0 {
		errs = append(errs, "size must be greater than 0")
	}

	if fields.Width == nil || *fields.Width <= 0 {
		errs = append(errs, "width must be greater than 0")
	}

	if fields.Height == nil || *fields.Height <= 0 {
		errs = append(errs, "height must be greater than 0")
	}

	if fields.Filename == "" {
		errs = append(errs, "filename is required")
	}

	return errs
}

// isAllowedContentType checks if the content type's media type, without
// its parameters, is in the allowed list.
func isAllowedContentType(contentType string, allowedTypes []string) bool {
	if len(allowedTypes) == 0 {
		return true
	}
	mediaType := partMediaType(contentType)
	for _, allowed := range allowedTypes {
		if mediaType == allowed {
			return true
		}
	}
	return false
}

// ValidateFileUpload validates a FileUploadData against the given config.
func (a Adapter[T, P]) ValidateFileUpload(upload P, config FileUploadConfig) error {
	if upload == nil {
		return fmt.Errorf("file upload is nil")
	}

	fields := a.Fields(upload)
	if fields.Size > config.MaxSize {
		return fmt.Errorf("file size %d exceeds maximum allowed size %d", fields.Size, config.MaxSize)
	}

	if !isAllowedContentType(fields.ContentType, config.AllowedTypes) {
		return fmt.Errorf("content type '%s' is not allowed; allowed types: %v", fields.ContentType, config.AllowedTypes)
	}

	if fields.Filename == "" {
		return fmt.Errorf("filename is required")
	}

	return nil
}
