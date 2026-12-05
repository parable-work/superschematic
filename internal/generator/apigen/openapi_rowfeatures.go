package apigen

import (
	"slices"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// rowFeatureOperationErrors are the refusals a row feature operation (#723,
// D154) answers beside the 400 and 500 of every route, by status, each code
// with what it means and the operations that answer it; nil means every row
// feature operation.
var rowFeatureOperationErrors = []struct {
	status     int
	code       string
	meaning    string
	operations []string
}{
	{404, "not_found", "no live row holds the key, the row or file is not visible to the caller, or the file belongs to another row.", nil},
	{422, "not_a_holder", "the destination table does not accept attachments.", []string{ir.RowOpFileAttachment}},
	{422, "not_a_target", "the target table does not exist in this database.", []string{ir.RowOpAddReference, ir.RowOpRemoveReference}},
	{422, "table_not_allowed", "the target table is not allowed by the holder's `@references` declaration.", []string{ir.RowOpAddReference}},
	{422, "too_many", "the row already holds the maximum number of references its `@references` declaration allows.", []string{ir.RowOpAddReference}},
	{422, "invalid", "an argument violates the operation's rules (for example a self-reference, an invalid role, an out-of-range limit, a malformed hash or filename, or a caption that is too long).", []string{ir.RowOpAddReference, ir.RowOpRemoveReference, ir.RowOpBacklinks, ir.RowOpBeginUpload, ir.RowOpCaptionAttachment, ir.RowOpFileAttachment}},
	{422, "media_type", "the file's media type is not allowed by the table's `@attachments` declaration.", []string{ir.RowOpBeginUpload, ir.RowOpFileAttachment}},
	{422, "too_large", "the file exceeds the maximum size the table's `@attachments` declaration allows.", []string{ir.RowOpBeginUpload, ir.RowOpFileAttachment}},
	{422, "row_full", "the row already holds the maximum number of files its `@attachments` declaration allows.", []string{ir.RowOpBeginUpload, ir.RowOpFileAttachment}},
	{422, "not_pending", "the upload is no longer pending completion.", []string{ir.RowOpCompleteUpload}},
	{422, "expired", "the upload window has expired before completion.", []string{ir.RowOpCompleteUpload}},
	{422, "not_uploaded", "the uploaded object is not present in the bucket.", []string{ir.RowOpCompleteUpload}},
	{422, "mismatch", "the uploaded object's byte length or SHA-256 digest does not match what `beginUpload` declared.", []string{ir.RowOpCompleteUpload}},
	{422, "media_type_mismatch", "the uploaded object's magic bytes do not match its declared media type or are refused as active or executable content.", []string{ir.RowOpCompleteUpload}},
	{422, "image_too_large", "the image header dimensions exceed the table's maxImagePixels decompression-bomb cap.", []string{ir.RowOpCompleteUpload}},
	{409, "attachment_processing", "the file is currently undergoing media sanitization or derivative generation and is not yet downloadable.", []string{ir.RowOpDownload, ir.RowOpFileAttachment}},
	{422, "not_ready", "the file is not ready to download or file onto another row.", []string{ir.RowOpDownload, ir.RowOpFileAttachment}},
}

// addRowFeatureErrorResponses adds to responses the problems the row feature
// operation op answers with (#723): 404 (not_found) and each 422 refusal code
// that reaches it.
func addRowFeatureErrorResponses(responses map[string]interface{}, op string) {
	var statuses []int
	meanings := map[int][]string{}
	for _, e := range rowFeatureOperationErrors {
		if e.operations != nil && !slices.Contains(e.operations, op) {
			continue
		}
		if _, seen := meanings[e.status]; !seen {
			statuses = append(statuses, e.status)
		}
		meanings[e.status] = append(meanings[e.status], e.code+": "+e.meaning)
	}
	for _, status := range statuses {
		responses[strconv.Itoa(status)] = problemResponse(strings.Join(meanings[status], " "))
	}
}
