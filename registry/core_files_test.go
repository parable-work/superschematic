package registry

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// TestSearchOverAttachmentsNeedsAFileProcessor (D154, D159, #702): an API
// over a database whose @searchable table indexes its @attachments' text
// uses the files interface, so the stack refuses an environment with no
// files slot set; attachments alone, or a search that leaves the files'
// text out, use none.
func TestSearchOverAttachmentsNeedsAFileProcessor(t *testing.T) {
	off := false
	for name, tc := range map[string]struct {
		task *ir.TypeDef
		want bool
	}{
		"search over attachments": {&ir.TypeDef{Name: "Task", Attachments: &ir.AttachmentsDef{}, Searchable: &ir.SearchableDef{}}, true},
		"attachments alone":       {&ir.TypeDef{Name: "Task", Attachments: &ir.AttachmentsDef{}}, false},
		"search alone":            {&ir.TypeDef{Name: "Task", Searchable: &ir.SearchableDef{}}, false},
		"files left out":          {&ir.TypeDef{Name: "Task", Attachments: &ir.AttachmentsDef{}, Searchable: &ir.SearchableDef{Attachments: &off}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			db := &ir.Schema{Name: "work-db", Types: map[string]*ir.TypeDef{"Task": tc.task}}
			used := New(naming.Naming{}).RuntimeFeaturesUsed(RuntimeFeatureInput{API: &ir.Schema{Name: "work-api"}, Databases: map[string]*ir.Schema{"work-db": db}})
			got := false
			for _, u := range used {
				if u.Interface == ir.RuntimeFiles {
					got = u.Feature == "attachments' text"
				}
			}
			if got != tc.want {
				t.Errorf("uses files = %v, want %v (%v)", got, tc.want, used)
			}
		})
	}
}

// TestMediaProcessingNeedsAFileProcessor (#933, D159): enabling EXIF
// stripping, MP4 canonicalization, BlurHash, or thumbnails requires a
// FileProcessor slot; magic-byte verification alone runs in core runtimes
// with no provider slot.
func TestMediaProcessingNeedsAFileProcessor(t *testing.T) {
	on := true
	for name, tc := range map[string]struct {
		att  *ir.AttachmentsDef
		want bool
	}{
		"verifyMagicBytes alone": {&ir.AttachmentsDef{MediaTypes: []string{"image/*"}, VerifyMagicBytes: &on}, false},
		"rejectSvgScripts alone": {&ir.AttachmentsDef{MediaTypes: []string{"image/*"}, Sanitize: &ir.AttachmentsSanitizeDef{RejectSvgScripts: &on}}, false},
		"stripExif":              {&ir.AttachmentsDef{MediaTypes: []string{"image/*"}, Sanitize: &ir.AttachmentsSanitizeDef{StripExif: true}}, true},
		"canonicalizeMp4":        {&ir.AttachmentsDef{MediaTypes: []string{"video/mp4"}, Sanitize: &ir.AttachmentsSanitizeDef{CanonicalizeMp4: true}}, true},
		"blurhash":               {&ir.AttachmentsDef{MediaTypes: []string{"image/*"}, Derivatives: &ir.AttachmentsDerivativesDef{Blurhash: true}}, true},
		"thumbnails": {&ir.AttachmentsDef{
			MediaTypes: []string{"image/*"},
			Derivatives: &ir.AttachmentsDerivativesDef{
				Thumbnails: []ir.AttachmentThumbnailDef{{Name: "thumb", MaxWidth: 256, MaxHeight: 256, Format: "webp"}},
			},
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			db := &ir.Schema{Name: "work-db", Types: map[string]*ir.TypeDef{"Task": {Name: "Task", Attachments: tc.att}}}
			used := New(naming.Naming{}).RuntimeFeaturesUsed(RuntimeFeatureInput{API: &ir.Schema{Name: "work-api"}, Databases: map[string]*ir.Schema{"work-db": db}})
			got := false
			for _, u := range used {
				if u.Interface == ir.RuntimeFiles && u.Feature == "attachments' media processing" {
					got = true
				}
			}
			if got != tc.want {
				t.Errorf("uses files (media processing) = %v, want %v (%v)", got, tc.want, used)
			}
		})
	}
}
