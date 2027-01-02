package fileupload

import (
	"bytes"
	"errors"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"testing"
)

func TestCheckFileUploads(t *testing.T) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile("doc", "Report.CSV")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/upload", &body)
	r.Header.Set("Content-Type", w.FormDataContentType())
	if err := r.ParseMultipartForm(4096); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := r.MultipartForm.RemoveAll(); err != nil {
			t.Error(err)
		}
	}()
	fields := []FileUploadFieldConfig{{Name: "doc", Required: true, Config: FileUploadConfig{MaxSize: 4, AllowedExtensions: []string{".csv"}}}}
	parser := Default()
	files, refused, err := parser.CheckFileUploads(r.MultipartForm, fields)
	if err != nil || len(refused) != 0 || files["doc"] == nil {
		t.Fatalf("%v %v %v", files, refused, err)
	}
	got, err := io.ReadAll(files["doc"].Data)
	if err != nil || string(got) != "data" {
		t.Fatalf("data %q, err %v", got, err)
	}
	if err := parser.CloseFileUploads(files); err != nil {
		t.Fatal(err)
	}
	fields[0].Config.MaxSize = 3
	fields = append(fields, FileUploadFieldConfig{Name: "missing", Required: true})
	files, refused, err = parser.CheckFileUploads(r.MultipartForm, fields)
	if err != nil || files != nil || len(refused) != 2 || refused[0].Validator != "uploadMaxBytes" || refused[1].Validator != "required" {
		t.Fatalf("%v %v %v", files, refused, err)
	}
	if _, err := parser.ParseFileUpload(r, "missing", FileUploadConfig{}); !errors.Is(err, ErrFileMissing) {
		t.Fatalf("missing file: %v", err)
	}
}
